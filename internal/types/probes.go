package types

import (
	"context"
	"sync"
	"time"
)

// ProbeReport is immutable after publication. Only opaque IDs, masked
// labels and fixed result codes cross the boundary into the dashboard.
type ProbeReport struct {
	Mode       string     `json:"mode"`
	At         time.Time  `json:"at"`
	DurationMS int64      `json:"duration_ms"`
	BestID     string     `json:"best_id"`
	SelectedID string     `json:"selected_id"`
	Reason     string     `json:"reason"`
	Rows       []ProbeRow `json:"rows"`
}

type ProbeRow struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Family     string  `json:"family"`
	Status     string  `json:"status"`
	ElapsedMS  float64 `json:"elapsed_ms"`
	Avoidances int     `json:"avoidances"`
	ManualOnly bool    `json:"manual_only,omitempty"`
}

type ProbeHistory struct {
	Selection *ProbeReport `json:"selection"`
	Preview   *ProbeReport `json:"preview"`
	Running   string       `json:"running"`
}

// ProbeBook serializes diagnostics with selection. A real selection can
// interrupt a preview without waiting for its 20-second round deadline.
type ProbeBook struct {
	mu      sync.Mutex
	history ProbeHistory
	done    chan struct{}
	cancel  context.CancelFunc
}

func (b *ProbeBook) Snapshot() ProbeHistory {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.history
}

func (b *ProbeBook) Begin(parent context.Context, mode string) (context.Context, func(*ProbeReport)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.done != nil {
		if mode == "preview" {
			return nil, nil
		}
		done := b.done
		if b.history.Running == "preview" {
			b.cancel()
		}
		b.mu.Unlock()
		select {
		case <-done:
		case <-parent.Done():
			b.mu.Lock()
			return nil, nil
		}
		b.mu.Lock()
	}
	ctx, cancel := context.WithCancel(parent)
	b.cancel, b.done, b.history.Running = cancel, make(chan struct{}), mode
	return ctx, func(r *ProbeReport) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if ctx.Err() == nil && r != nil {
			if mode == "preview" {
				b.history.Preview = r
			} else {
				b.history.Selection = r
			}
		}
		cancel()
		close(b.done)
		b.done, b.cancel, b.history.Running = nil, nil, ""
	}
}
