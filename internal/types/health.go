package types

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	FailureWindow      = 30 * time.Second
	FailureThreshold   = 11
	AutoSwitchCooldown = 30 * time.Second
)

type FailureReason uint8

const (
	FailureTCP FailureReason = iota
	FailureUDP
	FailureSOCKS
	failureConfirmedEmpty
)

// HealthSnapshot describes the current process only. Unconfirmed responses
// and probes never contribute to Failures until a check has failed.
type HealthSnapshot struct {
	Targets        TargetStats `json:"targets"`
	Failures       int         `json:"-"`
	TCP            int         `json:"tcp_dial"`
	UDP            int         `json:"udp_tunnel"`
	SOCKS          int         `json:"socks"`
	ConfirmedEmpty int         `json:"confirmed_empty"`
	Unconfirmed    int         `json:"unconfirmed"`
	Probing        bool        `json:"probing"`
}

type failure struct {
	at     time.Time
	reason FailureReason
	target TargetKind
}

type observations struct {
	items [FailureThreshold]failure
	n     int
}

// Keep the newest samples in order, including older observations confirmed
// after a newer dial failure. No per-connection allocation during outages.
func (w *observations) add(sample failure) {
	if w.n == len(w.items) {
		if sample.at.Before(w.items[0].at) {
			return
		}
		copy(w.items[:], w.items[1:])
		w.n--
	}
	i := w.n
	for i > 0 && sample.at.Before(w.items[i-1].at) {
		w.items[i] = w.items[i-1]
		i--
	}
	w.items[i] = sample
	w.n++
}

func (w *observations) prune(now time.Time) {
	i := 0
	for i < w.n && now.Sub(w.items[i].at) >= FailureWindow {
		i++
	}
	if i != 0 {
		w.n = copy(w.items[:], w.items[i:w.n])
	}
}

type healthState struct {
	targets      TargetStats
	mu           sync.Mutex
	generation   uint64
	failures     observations
	empty        observations
	probing      bool
	lastProbe    time.Time
	pending      bool
	lastAttempt  time.Time
	lastRecovery time.Time
}

func (s *GlobalState) Generation() uint64 {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	return s.health.generation
}

// AdvanceGeneration invalidates observations from every previous process, even
// when the replacement uses the same server.
func (s *GlobalState) AdvanceGeneration() {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	s.health.generation++
	s.health.targets = TargetStats{}
	s.health.probing = false
	s.health.lastProbe = time.Time{}
	s.health.lastAttempt = time.Now()
	s.health.failures.n = 0
	s.health.empty.n = 0
	atomic.StoreInt32(&s.ErrorCount, 0)
}

// RecordFailure counts failures in a bounded sliding window. Completed healthy
// long-lived connections must not cancel recent failures from new connections.
func (s *GlobalState) RecordFailure(generation uint64, now time.Time) bool {
	return s.RecordFailureReason(generation, now, FailureTCP)
}

func (s *GlobalState) RecordFailureReason(generation uint64, now time.Time, reason FailureReason) bool {
	return s.RecordTargetFailure(generation, now, reason, TargetUnknown)
}

func (s *GlobalState) RecordTargetFailure(generation uint64, now time.Time, reason FailureReason, target TargetKind) bool {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	if generation != s.health.generation || atomic.LoadInt32(&s.Switching) != 0 {
		return false
	}
	s.health.failures.prune(now)
	s.health.failures.add(failure{now, reason, target})
	atomic.StoreInt32(&s.ErrorCount, int32(s.health.failures.n))
	return s.health.failures.n >= FailureThreshold
}

// RecordEmptyResponse reserves at most one check per burst, even if many
// client connections end concurrently. Successful SOCKS CONNECT alone cannot
// establish whether the node or just the destination was unavailable.
func (s *GlobalState) RecordEmptyResponse(generation uint64, now time.Time, target TargetKind) bool {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation || atomic.LoadInt32(&s.Switching) != 0 {
		return false
	}
	h.empty.prune(now)
	h.empty.add(failure{now, failureConfirmedEmpty, target})
	if h.empty.n < FailureThreshold || h.probing || (!h.lastProbe.IsZero() && now.Sub(h.lastProbe) < 10*time.Second) {
		return false
	}
	h.probing = true
	h.lastProbe = now
	return true
}

// FinishProbe discards a healthy or interrupted burst. Failed checks promote
// only unexpired observations, preserving their original timestamps.
func (s *GlobalState) FinishProbe(generation uint64, now time.Time, healthy bool) bool {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation || !h.probing {
		return false
	}
	h.probing = false
	defer func() { h.empty.n = 0 }()
	if healthy || atomic.LoadInt32(&s.Switching) != 0 {
		return false
	}
	h.empty.prune(now)
	h.failures.prune(now)
	for _, sample := range h.empty.items[:h.empty.n] {
		h.failures.add(sample)
	}
	atomic.StoreInt32(&s.ErrorCount, int32(h.failures.n))
	return h.failures.n >= FailureThreshold
}

// QueueAutoSwitch coalesces requests while queued AND while being processed.
// A full queue does not leave the pending flag stuck.
func (s *GlobalState) QueueAutoSwitch(ch chan<- SwitchRequest, req SwitchRequest) bool {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	if s.health.pending || req.Generation != s.health.generation {
		return false
	}
	req.Coalesced = true
	select {
	case ch <- req:
		s.health.pending = true
		return true
	default:
		return false
	}
}

func (s *GlobalState) FinishAutoSwitch() {
	s.health.mu.Lock()
	s.health.pending = false
	s.health.mu.Unlock()
}

func (s *GlobalState) BeginAutoSwitch(now time.Time) bool {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	if !s.health.lastAttempt.IsZero() && now.Sub(s.health.lastAttempt) < AutoSwitchCooldown {
		return false
	}
	s.health.lastAttempt = now
	s.health.failures.n = 0
	s.health.empty.n = 0
	atomic.StoreInt32(&s.ErrorCount, 0)
	return true
}

// Recovery is independently throttled: a dead local process bypasses node cooldown.
func (s *GlobalState) BeginRecovery(now time.Time) bool {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	if !s.health.lastRecovery.IsZero() && now.Sub(s.health.lastRecovery) < 5*time.Second {
		return false
	}
	s.health.lastRecovery = now
	return true
}

// RecentFailureCount also expires idle counters used by status and retry checks.
func (s *GlobalState) RecentFailureCount(now time.Time) int {
	return s.RecentHealth(now).Failures
}

func (s *GlobalState) RecentHealth(now time.Time) HealthSnapshot {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures.prune(now)
	h.empty.prune(now)
	atomic.StoreInt32(&s.ErrorCount, int32(h.failures.n))
	out := HealthSnapshot{Targets: h.targets, Failures: h.failures.n, Unconfirmed: h.empty.n, Probing: h.probing}
	for _, sample := range h.empty.items[:h.empty.n] {
		out.Targets.counts(sample.target).Unconfirmed++
	}
	for _, sample := range h.failures.items[:h.failures.n] {
		out.Targets.counts(sample.target).Failures++
		switch sample.reason {
		case FailureTCP:
			out.TCP++
		case FailureUDP:
			out.UDP++
		case FailureSOCKS:
			out.SOCKS++
		case failureConfirmedEmpty:
			out.ConfirmedEmpty++
		}
	}
	return out
}
