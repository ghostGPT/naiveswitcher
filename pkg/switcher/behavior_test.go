package switcher

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
)

func TestHandleSwitchKeepsServersWhenProbesFail(t *testing.T) {
	old := []string{"https://127.0.0.1:1"}
	state := &types.GlobalState{AppContext: context.Background(), ServerDownPriority: make(map[string]int)}
	cfg := &config.Config{SubscribeURL: "not a URL"}
	got, err := HandleSwitch(state, cfg, old, "")
	if err == nil {
		t.Fatal("expected probe failure")
	}
	if !reflect.DeepEqual(got, old) {
		t.Fatalf("servers = %v, want %v", got, old)
	}
}

func TestSwitcherRefreshesServersWhenCurrentRemainsBest(t *testing.T) {
	var target string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sub" {
			encodedHost := base64.StdEncoding.EncodeToString([]byte(strings.TrimPrefix(target, "https://")))
			w.Write([]byte(base64.StdEncoding.EncodeToString([]byte("http2://" + encodedHost))))
			return
		}
		w.Write(make([]byte, 1024))
	}))
	defer server.Close()
	target = server.URL
	previousClient := http.DefaultClient
	http.DefaultClient = server.Client()
	defer func() { http.DefaultClient = previousClient }()
	previousProbe := subscription.ProbeNode
	subscription.ProbeNode = func(context.Context, *url.URL) error { return nil }
	defer func() { subscription.ProbeNode = previousProbe }()

	state := &types.GlobalState{AppContext: context.Background(), ServerDownPriority: make(map[string]int)}
	state.NaiveCmd = &exec.Cmd{} // The existing process is still alive.
	state.SetCurrentServer(target)
	state.SetServers([]string{"https://old.example"})
	requests := make(chan types.SwitchRequest, 1)
	requests <- types.SwitchRequest{Type: "auto"}
	close(requests)
	Switcher(state, &config.Config{SubscribeURL: server.URL + "/sub"}, requests)
	_, got := state.Servers()
	if !reflect.DeepEqual(got, []string{target}) {
		t.Fatalf("servers = %v, want [%s]", got, target)
	}
}

func TestRestartNaiveClearsCurrentWhenStartAndRollbackFail(t *testing.T) {
	previous := common.GetNaive()
	common.SetNaive("")
	t.Cleanup(func() { common.SetNaive(previous) })
	state := &types.GlobalState{AppContext: context.Background()}
	state.SetCurrentServer("https://old.example")
	if err := RestartNaive(state, "https://new.example"); err == nil {
		t.Fatal("expected restart failure")
	}
	if got := state.CurrentServer(); got != "" {
		t.Fatalf("current server = %q, want empty when no process is running", got)
	}
}

func TestRestartNaiveRejectsCanceledApplication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := &types.GlobalState{AppContext: ctx}
	if err := RestartNaive(state, "https://example.com"); err == nil {
		t.Fatal("restart reported success after shutdown")
	}
}

func TestStaleAutomaticRequestDoesNotProbeOrSwitch(t *testing.T) {
	state := &types.GlobalState{AppContext: context.Background(), ServerDownPriority: make(map[string]int)}
	state.SetCurrentServer("https://new.example")
	state.AdvanceGeneration()
	req := types.SwitchRequest{Type: "avoid_auto", AvoidServer: "https://old.example", Coalesced: true, Generation: 0}
	if err := processRequest(state, &config.Config{SubscribeURL: "invalid"}, req); err != nil {
		t.Fatal(err)
	}
	if len(state.ServerDownPriority) != 0 || state.CurrentServer() != "https://new.example" {
		t.Fatal("stale event affected current node")
	}
}

func TestMonitorRetriesRecentFailuresWithoutNewTraffic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	state := &types.GlobalState{AppContext: ctx, NaiveCmd: &exec.Cmd{}}
	state.SetCurrentServer("https://failed.example")
	for i := 0; i < types.FailureThreshold; i++ {
		state.RecordFailure(state.Generation(), time.Now())
	}
	requests := make(chan types.SwitchRequest, 10)
	done := make(chan struct{})
	go func() { defer close(done); monitorProcess(state, requests, time.Millisecond) }()
	defer func() { cancel(); <-done }()
	select {
	case req := <-requests:
		if req.Type != "avoid_auto" || req.AvoidServer != "https://failed.example" {
			t.Fatalf("unexpected retry: %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("recent failure retry required new traffic")
	}
}

func TestStatusCanReadPriorityDuringProbe(t *testing.T) {
	state := &types.GlobalState{ServerDownPriority: make(map[string]int)}
	prev := subscription.ProbeNode
	defer func() { subscription.ProbeNode = prev }()
	subscription.ProbeNode = func(context.Context, *url.URL) error {
		if !state.ServerDownPriorityMutex.TryRLock() {
			t.Error("status blocked by probe")
		} else {
			state.ServerDownPriorityMutex.RUnlock()
		}
		return context.Canceled
	}
	const node = "https://127.0.0.1:8100"
	_, _ = HandleSwitch(state, &config.Config{}, []string{node}, node)
	if state.ServerDownPriority["127.0.0.1:8100"] != 1 {
		t.Fatal(state.ServerDownPriority)
	}
}

func TestEmptyAllowlistKeepsFullPoolForManualSelection(t *testing.T) {
	state := &types.GlobalState{NodePolicy: types.NodePolicy{ManualByDefault: true}}
	nodes := []string{"https://192.0.2.1:443", "https://[2001:db8::1]:443"}
	_, err := HandleSwitch(state, &config.Config{}, nodes, "")
	if !errors.Is(err, subscription.ErrNoEligible) || state.CurrentServer() != "" || !state.HasServer(nodes[0]) || !state.HasServer(nodes[1]) {
		t.Fatalf("lost manual entries at startup: %v", err)
	}
}

func TestPolicyChangedDuringProbeCannotSelectExcludedWinner(t *testing.T) {
	const active = "https://192.0.2.1:443"
	const winner = "https://192.0.2.2:443"
	state := &types.GlobalState{AppContext: t.Context(), NaiveCmd: &exec.Cmd{}}
	state.SetCurrentServer(active)
	before := subscription.ProbeNode
	defer func() { subscription.ProbeNode = before }()
	base := t.TempDir()
	subscription.ProbeNode = func(_ context.Context, u *url.URL) error {
		if u.String() == active {
			return errors.New("unreachable")
		}
		return state.UpdateSettings(base, func(ps *types.PersistedState) error {
			ps.NodePolicy.Set(redact.ServerID(winner), false)
			return nil
		})
	}
	_, err := handleSwitch(state, &config.Config{}, []string{active, winner}, "", true)
	if err == nil || state.CurrentServer() != active || !state.IsNaiveRunning() || state.Settings().NodePolicy.Enabled(redact.ServerID(winner)) {
		t.Fatalf("stale result replaced active server: %v", err)
	}
}
