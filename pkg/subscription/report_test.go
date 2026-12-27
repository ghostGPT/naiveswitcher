package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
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
