package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/redact"
)

func TestPreviewMeasuresAllAndPreservesSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var book types.ProbeBook
		stubProbe(t, func(u *url.URL) error {
			switch u.Hostname() {
			case "192.0.2.1":
				time.Sleep(75 * time.Millisecond)
			case "2001:db8::1":
				time.Sleep(80 * time.Millisecond)
			case "192.0.2.9":
				return fmt.Errorf("sensitive %s", u)
			default:
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		})
		nodes := []string{dualV4, dualV6, dualV4}
		for i := 2; i <= 9; i++ {
			nodes = append(nodes, fmt.Sprintf("https://account:secret@192.0.2.%d:443", i))
		}
		priority := map[string]int{"preserved": 5}
		got, err := Measure(t.Context(), &book, nodes, priority, "", dualV4, "preview")
		if err != nil || got != dualV6 || priority["preserved"] != 5 {
			t.Fatalf("winner=%q err=%v priority=%v", got, err, priority)
		}
		h := book.Snapshot()
		if h.Selection != nil || h.Running != "" || len(h.Preview.Rows) != 10 || h.Preview.BestID != redact.ServerID(dualV6) {
			t.Fatalf("report: %+v", h)
		}
		ok, failed := 0, 0
		for _, row := range h.Preview.Rows {
			switch row.Status {
			case "ok":
				ok++
			case "failed":
				failed++
			}
		}
		if ok != 9 || failed != 1 {
			t.Fatalf("statuses: %+v", h.Preview.Rows)
		}
		data, _ := json.Marshal(h)
		for _, s := range []string{"account", "secret", "sensitive", "hk.node.test", "192.0.2.", "2001:db8"} {
			if strings.Contains(string(data), s) {
				t.Fatalf("leaked %q in report", s)
			}
		}
		got, err = Measure(t.Context(), &book, nodes, nil, "", dualV4, "periodic")
		last := book.Snapshot()
		if err != nil || got != dualV4 || last.Selection.Reason != "threshold" || last.Selection.SelectedID != redact.ServerID(dualV4) || last.Selection.BestID != h.Preview.BestID || last.Preview != h.Preview {
			t.Fatalf("selection or preview lost: %v %+v", err, last)
		}
	})
}

func TestSelectionPreemptsPreview(t *testing.T) {
	old := ProbeNode
	defer func() { ProbeNode = old }()
	var book types.ProbeBook
	start := make(chan struct{})
	ProbeNode = func(ctx context.Context, u *url.URL) error {
		if u.String() == dualV4 {
			close(start)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := Measure(t.Context(), &book, []string{dualV4}, nil, "", "", "preview"); done <- err }()
	select {
	case <-start:
	case <-time.After(2 * time.Second):
		t.Fatal("preview did not start")
	}
	if _, err := Measure(t.Context(), &book, []string{dualV6}, nil, "", "", "preview"); !errors.Is(err, ErrProbeBusy) {
		t.Fatalf("second preview: %v", err)
	}
	got, err := Measure(t.Context(), &book, []string{dualV6}, nil, dualV4, "", "avoid")
	if err != nil || got != dualV6 || !errors.Is(<-done, context.Canceled) {
		t.Fatalf("preemption: %q %v", got, err)
	}
	h := book.Snapshot()
	if h.Preview != nil || h.Selection.Reason != "alternate" || h.Running != "" {
		t.Fatalf("unexpected report: %+v", h)
	}
}

func TestStartupReportLabelsEarlyExit(t *testing.T) {
	var book types.ProbeBook
	stubProbe(t, func(*url.URL) error { return nil })
	var nodes []string
	for i := 1; i <= 10; i++ {
		nodes = append(nodes, fmt.Sprintf("https://192.0.2.%d", i))
	}
	if _, err := Measure(t.Context(), &book, nodes, nil, "", "", "startup"); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, row := range book.Snapshot().Selection.Rows {
		counts[row.Status]++
	}
	if counts["ok"] != 3 || counts["skipped"]+counts["interrupted"] != 7 {
		t.Fatalf("early exit mislabeled: %v", counts)
	}
}

func TestNodePolicyAppliesBeforeProbingAndRanking(t *testing.T) {
	for _, mode := range []string{"startup", "periodic", "avoid", "preview"} {
		t.Run(mode, func(t *testing.T) {
			var policy types.NodePolicy
			policy.Set(redact.ServerID(dualV6), false)
			var book types.ProbeBook
			var v6Calls atomic.Int32
			stubProbe(t, func(u *url.URL) error {
				if u.String() == dualV6 {
					v6Calls.Add(1)
				}
				return nil
			})
			var current, dead string
			switch mode {
			case "periodic":
				current = dualV6
			case "avoid":
				dead = dualV4 // Even the preferred sibling must be excluded.
			}
			priority := map[string]int{"[2001:db8::1]:8443?peer=hk.node.test": 2, "192.0.2.1:8443?peer=hk.node.test": 4}
			got, err := MeasureWithPolicy(t.Context(), &book, []string{dualV4, dualV6}, priority, dead, current, mode, policy)
			if err != nil || got != dualV4 {
				t.Fatalf("winner=%q err=%v", got, err)
			}
			h := book.Snapshot()
			report, status, calls := h.Selection, "excluded", int32(0)
			if mode == "preview" {
				report, status, calls = h.Preview, "ok", 1
			}
			if v6Calls.Load() != calls || len(report.Rows) != 2 || !report.Rows[1].ManualOnly || report.Rows[1].Status != status || report.BestID != redact.ServerID(dualV4) || report.SelectedID != report.BestID {
				t.Fatalf("v6 calls=%d, report=%+v", v6Calls.Load(), report)
			}
			if len(priority) != 2 {
				t.Fatal("exclusion erased historical failures")
			}
		})
	}
}

func TestNoEligibleResultNeverFallsBackToManualOnly(t *testing.T) {
	var book types.ProbeBook
	policy := types.NodePolicy{ManualByDefault: true}
	stubProbe(t, func(u *url.URL) error {
		if u.String() == dualV4 {
			return errors.New("offline")
		}
		return nil
	})
	if got, err := MeasureWithPolicy(t.Context(), &book, []string{dualV6}, nil, "", "", "startup", policy); got != "" || !errors.Is(err, ErrNoEligible) {
		t.Fatalf("empty allowlist got %q, %v", got, err)
	}
	policy.Set(redact.ServerID(dualV4), true)
	for _, mode := range []string{"periodic", "preview"} {
		if got, err := MeasureWithPolicy(t.Context(), &book, []string{dualV4, dualV6}, nil, "", dualV6, mode, policy); got != "" || err == nil {
			t.Fatalf("eligible node offline: %q, %v", got, err)
		}
	}
	if book.Snapshot().Preview.BestID != "" || book.Snapshot().Selection.SelectedID != "" {
		t.Fatal("recommended excluded entry")
	}
}
