package updater

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/github"
)

func TestOnlyUpgrade(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		want            bool
	}{
		{"v1.11.0", "1.12.0", true}, {"1.11.0", "v1.11.0", false}, {"888.888.888", "1.12.0", false}, {"dev", "v1.12.0", false}, {"1.12.0", "broken", false},
	} {
		if got := newerVersion(tc.current, tc.latest); got != tc.want {
			t.Errorf("%+v got %v", tc, got)
		}
	}
}

func TestUpdaterCoalescesWhileSelfCheckRunsAndCancels(t *testing.T) {
	oldNaive, oldSelf := checkLatestNaive, checkSelf
	defer func() { checkLatestNaive, checkSelf = oldNaive, oldSelf }()
	var checks atomic.Int32
	naiveDone := make(chan struct{}, 2)
	checkLatestNaive = func(context.Context) (*github.NaiveRelease, error) { naiveDone <- struct{}{}; return nil, nil }
	checkSelf = func(ctx context.Context, _ *config.Config) (bool, error) {
		checks.Add(1)
		<-ctx.Done()
		return false, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	signal := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		Updater(&types.GlobalState{AppContext: ctx}, &config.Config{}, cancel, signal)
	}()
	signal <- struct{}{}
	<-naiveDone
	signal <- struct{}{}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updater didn't stop")
	}
	if checks.Load() != 1 || len(naiveDone) != 0 {
		t.Fatal("overlapping checks")
	}
}
