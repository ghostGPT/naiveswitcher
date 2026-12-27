package types

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFailuresExpireAndOldGenerationIsIgnored(t *testing.T) {
	s := &GlobalState{}
	now := time.Now()
	for i := 0; i < FailureThreshold-1; i++ {
		if s.RecordFailure(0, now) {
			t.Fatal("switched before threshold")
		}
	}
	if s.RecordFailure(0, now.Add(FailureWindow)) {
		t.Fatal("expired failures triggered switch")
	}
	if got := atomic.LoadInt32(&s.ErrorCount); got != 1 {
		t.Fatalf("count=%d", got)
	}
	for i := 0; i < FailureThreshold-1; i++ {
		s.RecordFailure(0, now.Add(FailureWindow))
	}
	if !s.RecordFailure(0, now.Add(FailureWindow)) {
		t.Fatal("recent failures did not trigger switch")
	}
	s.AdvanceGeneration()
	for i := 0; i < FailureThreshold*2; i++ {
		s.RecordFailure(0, now.Add(FailureWindow))
	}
	if atomic.LoadInt32(&s.ErrorCount) != 0 {
		t.Fatal("old process poisoned replacement")
	}
	atomic.StoreInt32(&s.Switching, 1)
	s.RecordFailure(s.Generation(), now)
	if atomic.LoadInt32(&s.ErrorCount) != 0 {
		t.Fatal("planned restart counted as failure")
	}
}

func TestAutoRequestsCoalesceUntilCompleted(t *testing.T) {
	s := &GlobalState{}
	ch := make(chan SwitchRequest, 100)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.QueueAutoSwitch(ch, SwitchRequest{Type: "avoid_auto"}) }()
	}
	wg.Wait()
	if len(ch) != 1 {
		t.Fatalf("queued %d duplicate requests", len(ch))
	}
	req := <-ch
	if !req.Coalesced {
		t.Fatal("request not marked managed")
	}
	if s.QueueAutoSwitch(ch, SwitchRequest{Type: "auto"}) {
		t.Fatal("duplicate accepted while processing")
	}
	s.AdvanceGeneration()
	s.FinishAutoSwitch()
	if s.QueueAutoSwitch(ch, req) {
		t.Fatal("old generation queued")
	}
	if !s.QueueAutoSwitch(ch, SwitchRequest{Type: "recover", Generation: s.Generation()}) {
		t.Fatal("new recovery not accepted")
	}
}

func TestFullQueueDoesNotBlockFutureRecovery(t *testing.T) {
	s := &GlobalState{}
	ch := make(chan SwitchRequest, 1)
	ch <- SwitchRequest{Type: "select"}
	if s.QueueAutoSwitch(ch, SwitchRequest{Type: "auto"}) {
		t.Fatal("full queue accepted request")
	}
	<-ch
	if !s.QueueAutoSwitch(ch, SwitchRequest{Type: "recover"}) {
		t.Fatal("pending flag stuck")
	}
}

func TestCooldownAndIndependentRecovery(t *testing.T) {
	s := &GlobalState{}
	now := time.Now()
	if !s.BeginAutoSwitch(now) || s.BeginAutoSwitch(now.Add(time.Second)) {
		t.Fatal("auto cooldown not enforced")
	}
	if !s.BeginRecovery(now) {
		t.Fatal("node cooldown blocked process recovery")
	}
	if s.BeginRecovery(now.Add(time.Second)) {
		t.Fatal("crash loop not throttled")
	}
	if !s.BeginRecovery(now.Add(5*time.Second)) || !s.BeginAutoSwitch(now.Add(AutoSwitchCooldown)) {
		t.Fatal("retry did not resume")
	}
}

func TestStatusExpiresFailuresWithoutNewTraffic(t *testing.T) {
	s := &GlobalState{}
	now := time.Now()
	s.RecordFailure(0, now)
	if s.RecentFailureCount(now) != 1 {
		t.Fatal("recent failure missing")
	}
	if s.RecentFailureCount(now.Add(FailureWindow)) != 0 || atomic.LoadInt32(&s.ErrorCount) != 0 {
		t.Fatal("idle failure count did not expire")
	}
}

func TestFailureWindowRetainsNewestSamplesAtCapacity(t *testing.T) {
	state := &GlobalState{}
	now := time.Now()
	for i := 0; i < FailureThreshold; i++ {
		state.RecordFailure(0, now)
	}
	state.RecordFailure(0, now.Add(FailureWindow/2))
	// All initial samples expire; the newest one must survive compaction.
	if got := state.RecentFailureCount(now.Add(FailureWindow)); got != 1 {
		t.Fatalf("recent failures=%d, want 1", got)
	}
	// Warm the bounded buffer before checking steady-state allocation pressure.
	for i := 0; i < FailureThreshold; i++ {
		state.RecordFailure(0, now.Add(FailureWindow))
	}
	if allocs := testing.AllocsPerRun(1000, func() { state.RecordFailure(0, now.Add(FailureWindow)) }); allocs != 0 {
		t.Fatalf("steady-state failures allocate: %f", allocs)
	}
}

func TestEmptyResponseNeedsConfirmation(t *testing.T) {
	now := time.Now()
	s := &GlobalState{}
	s.RecordFailureReason(0, now, FailureUDP)
	for i := 0; i < FailureThreshold; i++ {
		if probe := s.RecordEmptyResponse(0, now, TargetIPv6); probe != (i == FailureThreshold-1) {
			t.Fatalf("probe after %d empty replies = %v", i+1, probe)
		}
	}
	if s.RecordEmptyResponse(0, now, TargetIPv6) || s.RecentFailureCount(now) != 1 {
		t.Fatal("duplicate probe or premature failure")
	}
	if s.FinishProbe(0, now, true) {
		t.Fatal("healthy node triggered switch")
	}
	if got := s.RecentHealth(now); got.Failures != 1 || got.UDP != 1 || got.Unconfirmed != 0 || got.Probing {
		t.Fatalf("healthy probe lost real failures: %+v", got)
	}
	for i := 0; i < FailureThreshold; i++ {
		if s.RecordEmptyResponse(0, now.Add(time.Second), TargetIPv6) {
			t.Fatal("rechecked during cooldown")
		}
	}
	later := now.Add(15 * time.Second)
	if !s.RecordEmptyResponse(0, later, TargetIPv6) || !s.FinishProbe(0, later, false) {
		t.Fatal("failed probe should confirm a recent burst")
	}
	if got := s.RecentHealth(later); got.Failures != FailureThreshold || got.ConfirmedEmpty != FailureThreshold || got.Probing {
		t.Fatalf("failed probe: %+v", got)
	}
	if got := s.RecentHealth(now.Add(FailureWindow + time.Second)); got.Failures != 1 || got.ConfirmedEmpty != 1 {
		t.Fatalf("probe changed sample timestamps: %+v", got)
	}
}

func TestEmptyResponsesCannotPoisonReplacement(t *testing.T) {
	now := time.Now()
	s := &GlobalState{}
	burst := func(generation uint64) bool {
		var probe bool
		for i := 0; i < FailureThreshold; i++ {
			probe = s.RecordEmptyResponse(generation, now, TargetIPv6)
		}
		return probe
	}
	if !burst(0) {
		t.Fatal("no probe")
	}
	s.AdvanceGeneration()
	if burst(0) || !burst(1) || s.FinishProbe(0, now, false) || !s.RecentHealth(now).Probing {
		t.Fatal("stale generation affected new probe")
	}
	atomic.StoreInt32(&s.Switching, 1)
	if s.FinishProbe(1, now, false) || burst(1) || s.RecentHealth(now).Failures != 0 {
		t.Fatal("planned restart counted")
	}
	atomic.StoreInt32(&s.Switching, 0)
	s.AdvanceGeneration()
	if !burst(2) || s.FinishProbe(2, now.Add(FailureWindow), false) || s.RecentHealth(now.Add(FailureWindow)).Failures != 0 {
		t.Fatal("expired samples promoted")
	}
}

func TestTargetTotalsAndSlidingWindows(t *testing.T) {
	var s GlobalState
	now := time.Now()
	s.RecordFlow(0, TargetIPv4, false)
	s.RecordFlow(0, TargetIPv6, true)
	s.RecordFlow(0, TargetDomain, false)
	s.RecordFailure(0, now)
	for i := range FailureThreshold {
		kind := TargetIPv6
		if i == 0 {
			kind = TargetDomain
		}
		s.RecordEmptyResponse(0, now, kind)
	}
	before := s.RecentHealth(now).Targets
	if before.IPv4.TCP != 1 || before.IPv6.UDP != 1 || before.Domain.TCP != 1 || before.Unknown.Failures != 1 || before.IPv6.Unconfirmed != 10 || before.Domain.Unconfirmed != 1 {
		t.Fatalf("before probe: %+v", before)
	}
	s.FinishProbe(0, now, false)
	after := s.RecentHealth(now).Targets
	if after.IPv6.Failures != 10 || after.Domain.Failures != 1 || after.IPv6.Unconfirmed != 0 || after.Unknown.Failures != 0 {
		t.Fatalf("wrong classification after promotion: %+v", after)
	}
	expired := s.RecentHealth(now.Add(FailureWindow)).Targets
	if expired.Domain.TCP != 1 || expired.IPv6.UDP != 1 || expired.IPv6.Failures != 0 {
		t.Fatalf("expired: %+v", expired)
	}
	s.AdvanceGeneration()
	s.RecordFlow(0, TargetIPv6, false)
	if got := s.RecentHealth(now).Targets; got != (TargetStats{}) {
		t.Fatalf("stale counters: %+v", got)
	}
}

func BenchmarkRecordTargetFlow(b *testing.B) {
	var state GlobalState
	b.ReportAllocs()
	for b.Loop() {
		state.RecordFlow(0, TargetIPv6, false)
	}
}
