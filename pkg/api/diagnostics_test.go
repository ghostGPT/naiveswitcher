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
