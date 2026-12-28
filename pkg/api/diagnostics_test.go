package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
)

func TestDiagnosticPagesPassiveAndPreviewKeepsLockedNode(t *testing.T) {
	previous := subscription.ProbeNode
	defer func() { subscription.ProbeNode = previous }()
	var probes atomic.Int32
	subscription.ProbeNode = func(_ context.Context, node *url.URL) error { probes.Add(1); return errors.New(node.String()) }
	hosts := []string{"https://user:secret@[2001:db8::1]:443?peer=one.private.test", "https://user:secret@192.0.2.1:443?peer=one.private.test"}
	state := &types.GlobalState{AutoSwitchPaused: true, LockedServer: hosts[0], ServerDownPriority: map[string]int{"extra": 3}}
	state.SetServers(hosts)
	state.SetCurrentServer(hosts[0])
	mux := webHandler(state, &config.Config{}, nil, nil)
	for _, path := range []string{"/", "/s", "/p", "/b"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `href="/b"`) || !strings.Contains(w.Body.String(), `href="/s"`) || !strings.Contains(w.Body.String(), `href="/p"`) {
			t.Fatalf("navigation %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{"/api/benchmark", "/api/ping", "/api/subscription"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("unchecked POST %s", path)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/benchmark", nil))
	if w.Code != 200 || probes.Load() != 0 {
		t.Fatal("dashboard read launched probes")
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, jsonRequest("/api/benchmark", "{}"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"failed"`) || probes.Load() != 2 {
		t.Fatalf("benchmark: %s", w.Body)
	}
	for _, s := range []string{"secret", "private", "2001:db8", "192.0.2."} {
		if strings.Contains(w.Body.String(), s) {
			t.Fatalf("leaked %q", s)
		}
	}
	if state.CurrentServer() != hosts[0] || !state.AutoSwitchPaused || state.LockedServer != hosts[0] || state.ServerDownPriority["extra"] != 3 || state.Switching != 0 {
		t.Fatal("preview changed selection")
	}
}

func TestPingHistorySharedPassiveAndRedacted(t *testing.T) {
	state := &types.GlobalState{}
	mux := webHandler(state, &config.Config{}, nil, nil)
	do := func(r *http.Request) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("ping response %d %s", w.Code, w.Body)
		}
		for _, s := range []string{"secret", "private", "127.0.0.1", "user:"} {
			if strings.Contains(w.Body.String(), s) {
				t.Fatalf("leaked %s in %s", s, w.Body)
			}
		}
		return w.Body.String()
	}
	get := func() string { return do(httptest.NewRequest("GET", "/api/ping", nil)) }
	// An empty hostname produces a deterministic unresolved row without ICMP.
	state.SetServers([]string{"https://user:secret@"})
	if !strings.Contains(get(), `"data":null`) {
		t.Fatal("read ran a ping")
	}
	if !strings.Contains(do(jsonRequest("/api/ping", "{}")), `"data":[`) {
		t.Fatal("original POST format changed")
	}
	first := get()
	if !strings.Contains(first, `"at":`) || !strings.Contains(first, `"status":"unresolved"`) {
		t.Fatal(first)
	}
	state.SetServers([]string{"https://user:secret@127.0.0.1?peer=hk.private.test"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	do(jsonRequest("/api/ping", "{}").WithContext(ctx))
	if get() != first {
		t.Fatal("cancelled round or read replaced the snapshot")
	}
	state.SetServers([]string{"https://other:secret@"})
	text := do(httptest.NewRequest("GET", "/p?format=text", nil))
	second := get()
	if !strings.Contains(text, "err: unresolved") || !strings.Contains(second, redact.ServerID("https://other:secret@")) {
		t.Fatal("text and API do not share a history")
	}
	if fresh := do(jsonRequest("/api/ping?format=report", "{}")); fresh != get() {
		t.Fatal("dashboard POST and GET reports differ")
	}
	state.SetServers(nil)
	fresh := get()
	do(jsonRequest("/api/ping", "{}"))
	if get() != fresh {
		t.Fatal("an empty pool discarded the last useful result")
	}
}
