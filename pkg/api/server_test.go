package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/switcher"
)

func jsonRequest(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestSwitchAPIRejectsInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unknown type", `{"type":"unknown"}`},
		{"missing target", `{"type":"select"}`},
		{"unknown target", `{"type":"select","target_id":"000000000000"}`},
		{"raw URL target", `{"type":"select","target_id":"https://known.example"}`},
		{"missing avoided server", `{"type":"avoid"}`},
		{"avoid non-current server", `{"type":"avoid","avoid_id":"000000000000"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &types.GlobalState{HostUrls: []string{"https://known.example"}}
			requests := make(chan types.SwitchRequest, 1)
			r := jsonRequest("/api/switch", tc.body)
			w := httptest.NewRecorder()
			handleSwitchAPI(state, w, r, requests)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
			}
			if len(requests) != 0 {
				t.Fatal("invalid request was queued")
			}
		})
	}
}

func TestStatusWhileServersChange(t *testing.T) {
	state := &types.GlobalState{StartTime: time.Now().Unix(), ServerDownPriority: make(map[string]int)}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			state.SetCurrentServer("https://one.example")
			state.SetServers([]string{"https://one.example"})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			w := httptest.NewRecorder()
			handleStatusAPI(state, &config.Config{}, w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			if w.Code != http.StatusOK {
				t.Errorf("status = %d", w.Code)
				return
			}
		}
	}()
	wg.Wait()
}

func TestSwitchAPIReportsSwitcherFailure(t *testing.T) {
	state := &types.GlobalState{HostUrls: []string{"https://known.example"}}
	state.SetCurrentServer("https://known.example")
	requests := make(chan types.SwitchRequest)
	done := make(chan struct{})
	go func() {
		switcher.Switcher(state, &config.Config{}, requests)
		close(done)
	}()
	r := jsonRequest("/api/switch", `{"type":"select","target_id":"`+redact.ServerID("https://known.example")+`"}`)
	w := httptest.NewRecorder()
	handleSwitchAPI(state, w, r, requests)
	close(requests)
	<-done
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}
}

func TestSwitchAPIReturnsExecutionError(t *testing.T) {
	state := &types.GlobalState{HostUrls: []string{"https://known.example"}}
	requests := make(chan types.SwitchRequest)
	go func() {
		req := <-requests
		req.Result <- context.Canceled
	}()
	r := jsonRequest("/api/switch", `{"type":"select","target_id":"`+redact.ServerID("https://known.example")+`"}`)
	w := httptest.NewRecorder()
	handleSwitchAPI(state, w, r, requests)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}
}

func TestStatusHidesNodeCredentialsAndDomains(t *testing.T) {
	const node = "https://user:account-key@gia.edcshanghai.com:443"
	state := &types.GlobalState{StartTime: time.Now().Unix(), ServerDownPriority: map[string]int{"gia.edcshanghai.com": 2}}
	state.SetServers([]string{node, "https://u:p@ojp.wall.zgc.io"})
	state.SetCurrentServer(node)
	w := httptest.NewRecorder()
	handleStatusAPI(state, &config.Config{}, w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	body := w.Body.String()
	for _, leaked := range []string{"account-key", "user:", "edcshanghai", "wall.zgc"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("status leaked %q: %s", leaked, body)
		}
	}
	for _, want := range []string{`"current_server":"gia.e***.com"`, `"current_server_id":"` + redact.ServerID(node) + `"`, `"name":"ojp.w***.z***.io"`, `"gia.e***.com":2`} {
		if !strings.Contains(body, want) {
			t.Fatalf("status missing %s: %s", want, body)
		}
	}
}

func TestSwitchAPIResolvesOpaqueIDs(t *testing.T) {
	const current, target = "https://u:p@a.example", "https://u:p@b.example"
	for _, tc := range []struct {
		body      string
		wantType  string
		wantField func(types.SwitchRequest) string
		want      string
	}{
		{`{"type":"select","target_id":"` + redact.ServerID(target) + `"}`, "select", func(r types.SwitchRequest) string { return r.TargetServer }, target},
		{`{"type":"avoid","avoid_id":"` + redact.ServerID(current) + `"}`, "avoid", func(r types.SwitchRequest) string { return r.AvoidServer }, current},
	} {
		state := &types.GlobalState{}
		state.SetServers([]string{current, target})
		state.SetCurrentServer(current)
		requests := make(chan types.SwitchRequest, 1)
		go func() {
			req := <-requests
			if req.Type != tc.wantType || tc.wantField(req) != tc.want {
				t.Errorf("queued %+v", req)
			}
			req.Result <- nil
		}()
		w := httptest.NewRecorder()
		handleSwitchAPI(state, w, jsonRequest("/api/switch", tc.body), requests)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
	}
}

func TestStateChangingAPIsRejectCrossSiteSimpleRequests(t *testing.T) {
	state := &types.GlobalState{}
	requests := make(chan types.SwitchRequest, 1)
	updates := make(chan struct{}, 1)
	handlers := map[string]http.HandlerFunc{
		"/api/switch":      func(w http.ResponseWriter, r *http.Request) { handleSwitchAPI(state, w, r, requests) },
		"/api/auto-switch": func(w http.ResponseWriter, r *http.Request) { handleAutoSwitchAPI(state, w, r) },
		"/api/update":      func(w http.ResponseWriter, r *http.Request) { handleUpdateAPI(updates, w, r) },
	}
	for path, handler := range handlers {
		for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"type":"auto","action":"pause"}`))
			if contentType != "" {
				r.Header.Set("Content-Type", contentType)
			}
			w := httptest.NewRecorder()
			handler(w, r)
			if w.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("%s with %q: status = %d", path, contentType, w.Code)
			}
		}
	}
	if len(requests) != 0 || len(updates) != 0 || state.AutoSwitchPaused {
		t.Fatal("rejected request changed state")
	}
}

func TestStatusReportsAvailableNaiveUpdate(t *testing.T) {
	state := &types.GlobalState{StartTime: time.Now().Unix(), ServerDownPriority: map[string]int{}}
	state.SetNaiveUpdate("v155.0.1-1", "https://github.com/klzgrad/naiveproxy/releases/tag/v155.0.1-1")
	w := httptest.NewRecorder()
	handleStatusAPI(state, &config.Config{}, w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if !strings.Contains(w.Body.String(), `"naive_latest_version":"v155.0.1-1"`) {
		t.Fatalf("status = %s", w.Body.String())
	}
}

func TestNaiveUpdateRunsInBackgroundOneAtATime(t *testing.T) {
	state := &types.GlobalState{StartTime: time.Now().Unix(), ServerDownPriority: map[string]int{}}
	release := make(chan struct{})
	upgrade := func(context.Context, *types.GlobalState) (string, error) {
		<-release
		return "", errors.New("boom")
	}
	w := httptest.NewRecorder()
	handleNaiveUpdateAPI(state, w, jsonRequest("/api/naive-update", ""), upgrade)
	if w.Code != http.StatusOK {
		t.Fatalf("first click = %d", w.Code)
	}
	w = httptest.NewRecorder()
	handleNaiveUpdateAPI(state, w, jsonRequest("/api/naive-update", ""), upgrade)
	if w.Code != http.StatusConflict {
		t.Fatalf("second click while updating = %d", w.Code)
	}
	if updating, _ := state.NaiveUpgradeStatus(); !updating {
		t.Fatal("status does not report the running update")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		updating, lastErr := state.NaiveUpgradeStatus()
		if !updating && lastErr == "boom" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("updating=%v err=%q", updating, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	w = httptest.NewRecorder()
	handleNaiveUpdateAPI(state, w, httptest.NewRequest(http.MethodPost, "/api/naive-update", nil), upgrade)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON click = %d", w.Code)
	}
}

func TestFailedSubscriptionKeepsPool(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		defer server.Close()
		const old = "https://user:secret@127.0.0.1:443"
		state := &types.GlobalState{HostUrls: []string{old}}
		w := httptest.NewRecorder()
		handleSubscription(state, &config.Config{SubscribeURL: server.URL + "/secret"}, w, httptest.NewRequest("GET", "/s", nil))
		_, nodes := state.Servers()
		if w.Code != http.StatusBadGateway || len(nodes) != 1 || nodes[0] != old || strings.Contains(w.Body.String(), "secret") {
			t.Fatalf("HTTP %d pool size=%d response=%s", w.Code, len(nodes), w.Body)
		}
	}
}

func TestStatusAndManualSelectionDistinguishAddresses(t *testing.T) {
	nodes := []string{"https://u:secret@[2001:db8::1]:8443?peer=hk.private.test", "https://u:secret@[2001:db8::2]:8443?peer=hk.private.test", "https://u:secret@192.0.2.1:8443?peer=hk.private.test"}
	state := &types.GlobalState{StartTime: time.Now().Unix(), ServerDownPriority: map[string]int{
		"[2001:db8::1]:8443?peer=hk.private.test": 2,
		"[2001:db8::2]:8443?peer=hk.private.test": 1,
	}}
	state.SetServers(nodes)
	state.SetCurrentServer(nodes[0])
	w := httptest.NewRecorder()
	handleStatusAPI(state, &config.Config{}, w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	body := w.Body.String()
	for _, secret := range []string{"private", "secret", "2001:db8", "192.0.2.1"} {
		if strings.Contains(body, secret) {
			t.Fatalf("unmasked status: %s", body)
		}
	}
	names := make(map[string]bool)
	for i, raw := range nodes {
		view := newServerView(raw)
		family := "IPv6"
		if i == 2 {
			family = "IPv4"
		}
		if names[view.Name] || !strings.Contains(view.Name, family) || !strings.Contains(body, view.Name) || findServer(state, view.ID) != raw {
			t.Fatalf("indistinguishable candidate %+v in %s", view, body)
		}
		names[view.Name] = true
	}
}

func TestStatusSeparatesEmptyResponsesFromFailures(t *testing.T) {
	state := &types.GlobalState{}
	now := time.Now()
	state.RecordFailureReason(0, now, types.FailureTCP)
	state.RecordFailureReason(0, now, types.FailureUDP)
	state.RecordEmptyResponse(0, now, types.TargetIPv6)
	w := httptest.NewRecorder()
	handleStatusAPI(state, &config.Config{}, w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	for _, want := range []string{`"error_count":2`, `"tcp_dial":1`, `"udp_tunnel":1`, `"unconfirmed":1`, `"confirmed_empty":0`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("missing %s in %s", want, w.Body.String())
		}
	}
}
