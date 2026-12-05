package subscription

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func stubProbe(t testing.TB, probe func(*url.URL) error) {
	previous := ProbeNode
	ProbeNode = func(_ context.Context, node *url.URL) error { return probe(node) }
	t.Cleanup(func() { ProbeNode = previous })
}

func TestSubscriptionReportsOversizedLine(t *testing.T) {
	line := "http2://" + strings.Repeat("A", 70<<10)
	body := base64.StdEncoding.EncodeToString([]byte(line))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(body))
	}))
	defer server.Close()
	if _, err := Subscription(server.URL); err == nil {
		t.Fatal("expected scanner error for oversized line")
	}
}

func TestPeriodicSelectionKeepsHealthyCurrentNode(t *testing.T) {
	stubProbe(t, func(node *url.URL) error {
		// Different ports on one IP: current must still be measured separately.
		if node.Port() == "2" {
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	})
	current := "https://127.0.0.1:2"
	got, err := FastestWithCurrent([]string{"https://127.0.0.1:1", current}, map[string]int{}, current)
	if err != nil || got != current {
		t.Fatalf("got %s, %v; expected healthy current node", got, err)
	}
}

func TestPeriodicSelectionRequiresMeaningfulImprovement(t *testing.T) {
	for _, tc := range []struct {
		current, candidate time.Duration
		want               bool
	}{
		{100 * time.Millisecond, 60 * time.Millisecond, false},
		{time.Second, 900 * time.Millisecond, false},
		{time.Second, 700 * time.Millisecond, true},
		{time.Second, 2 * time.Second, false},
	} {
		if got := worthSwitching(tc.current, tc.candidate); got != tc.want {
			t.Fatalf("current=%s candidate=%s got=%v", tc.current, tc.candidate, got)
		}
	}
}

func TestPeriodicSelectionReplacesUnreachableCurrentNode(t *testing.T) {
	stubProbe(t, func(node *url.URL) error {
		if node.Port() == "2" {
			return errors.New("offline")
		}
		return nil
	})
	candidate, current := "https://127.0.0.1:1", "https://127.0.0.2:2"
	got, err := FastestWithCurrent([]string{candidate, current}, map[string]int{}, current)
	if err != nil || got != candidate {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

// connectProxy is a minimal HTTPS proxy that, like forwardproxy, requires
// Basic credentials on CONNECT.
func connectProxy(t *testing.T, wantAuth string, connects *atomic.Int32) *httptest.Server {
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.NotFound(w, r) // cover site: what fetching a path from the node returns
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(wantAuth)) {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		connects.Add(1)
		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		go func() { io.Copy(upstream, buf); upstream.Close() }()
		io.Copy(conn, upstream)
		conn.Close()
	}))
	t.Cleanup(proxy.Close)
	return proxy
}

func useLocalProbe(t *testing.T, target *httptest.Server, path string) {
	previousTarget, previousTransport := ProbeTarget, probeTransport
	ProbeTarget = target.URL + path
	probeTransport = func() *http.Transport { return target.Client().Transport.(*http.Transport).Clone() }
	t.Cleanup(func() { ProbeTarget, probeTransport = previousTarget, previousTransport })
}

func TestProbeTunnelsThroughNodeWithCredentials(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/generate_204" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Write(make([]byte, 4096)) // a large non-204 page must not count as healthy
	}))
	defer target.Close()
	var connects atomic.Int32
	proxy := connectProxy(t, "user:key", &connects)
	node, _ := url.Parse(strings.Replace(proxy.URL, "https://", "https://user:key@", 1))
	wrongKey, _ := url.Parse(strings.Replace(proxy.URL, "https://", "https://user:bad@", 1))

	useLocalProbe(t, target, "/generate_204")
	if err := ProbeNode(context.Background(), node); err != nil {
		t.Fatalf("healthy node failed: %v", err)
	}
	if connects.Load() != 1 {
		t.Fatalf("probe did not tunnel through the node (connects=%d)", connects.Load())
	}
	if err := ProbeNode(context.Background(), wrongKey); err == nil {
		t.Fatal("node rejecting the account must fail the probe")
	}

	useLocalProbe(t, target, "/cover-page")
	if err := ProbeNode(context.Background(), node); err == nil {
		t.Fatal("a non-204 response must fail the probe")
	}
}
