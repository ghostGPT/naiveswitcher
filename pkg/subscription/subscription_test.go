package subscription

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/naive"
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

// connectHandler is a minimal proxy that, like forwardproxy, requires
// Basic credentials on CONNECT.
func connectHandler(wantAuth, targetAddr string, connects *atomic.Int32) http.Handler {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.NotFound(w, r) // cover site: what fetching a path from the node returns
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(wantAuth)) {
			w.Header().Set("Proxy-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Host != targetAddr {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		connects.Add(1)
		upstream, err := net.Dial("tcp", targetAddr)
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
	})
	return handler
}

func connectProxy(t *testing.T, wantAuth, targetAddr string, connects *atomic.Int32) *httptest.Server {
	handler := connectHandler(wantAuth, targetAddr, connects)
	var proxy *httptest.Server
	if runtime.GOOS == "linux" {
		proxy = httptest.NewTLSServer(handler)
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})
		ca := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(ca, cert, 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSL_CERT_FILE", ca)
	} else {
		// The macOS and Windows clients use the OS trust store. Keep the
		// CONNECT fixture on loopback and test target TLS on every platform.
		proxy = httptest.NewServer(handler)
	}
	t.Cleanup(proxy.Close)
	return proxy
}

func useLocalProbe(t *testing.T, target *httptest.Server, path string) {
	previousTarget, previousTransport := ProbeTarget, probeTransport
	ProbeTarget = target.URL + path
	probeTransport = func() *http.Transport { return target.Client().Transport.(*http.Transport).Clone() }
	t.Cleanup(func() { ProbeTarget, probeTransport = previousTarget, previousTransport })
}

func useNaive(t *testing.T) {
	t.Helper()
	path := os.Getenv("NAIVE_BIN")
	if path == "" {
		t.Skip("set NAIVE_BIN to the official NaiveProxy binary")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	oldBase, oldName := common.BasePath, common.GetNaive()
	common.BasePath = filepath.Dir(path)
	common.SetNaive(filepath.Base(path))
	t.Cleanup(func() { common.BasePath = oldBase; common.SetNaive(oldName) })
}

func TestProbeTunnelsThroughNodeWithCredentials(t *testing.T) {
	useNaive(t)
	var requests atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/generate_204" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Write(make([]byte, 4096)) // a large non-204 page must not count as healthy
	}))
	defer target.Close()
	var connects atomic.Int32
	proxy := connectProxy(t, "user:key", target.Listener.Addr().String(), &connects)
	node, _ := url.Parse(proxy.URL)
	node.User = url.UserPassword("user", "key")
	wrongKey := *node
	wrongKey.User = url.UserPassword("user", "bad")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	useLocalProbe(t, target, "/generate_204")
	if err := ProbeNode(ctx, node); err != nil {
		t.Fatalf("healthy node failed: %v", err)
	}
	// The official client may open multiple CONNECTs for a single request.
	// Count actual requests at the target and require an authenticated tunnel.
	if connects.Load() == 0 || requests.Load() != 1 {
		t.Fatalf("authenticated connects=%d, target requests=%d", connects.Load(), requests.Load())
	}
	if err := ProbeNode(ctx, &wrongKey); err == nil || requests.Load() != 1 {
		t.Fatal("node rejecting the account must fail the probe")
	}

	useLocalProbe(t, target, "/cover-page")
	if err := ProbeNode(ctx, node); err == nil || requests.Load() != 2 {
		t.Fatal("a non-204 response must fail the probe")
	}
}

func TestSubscriptionMetadataAndInvalidEntries(t *testing.T) {
	const authority = "u:~@host.example:8443"
	valid := "http2://" + base64.StdEncoding.EncodeToString([]byte(authority)) + "?peer=host.example&padding=1#node"
	for _, line := range []string{valid, valid + "\nhttp2://" + base64.StdEncoding.EncodeToString([]byte("user:secret@host:99999")), "https://", "http2://invalid%"} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, base64.StdEncoding.EncodeToString([]byte(line)))
		}))
		nodes, err := Subscription(s.URL)
		s.Close()
		if line == valid {
			if err != nil || len(nodes) != 1 || nodes[0] != "https://"+authority {
				t.Fatalf("valid subscription: %v %v", nodes, err)
			}
		} else if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("bad entry: %v", err)
		}
	}
}

func TestSameHostPortsAreProbedIndependently(t *testing.T) {
	var calls atomic.Int32
	stubProbe(t, func(u *url.URL) error {
		calls.Add(1)
		if u.Port() == "8100" {
			return errors.New("offline")
		}
		return nil
	})
	const dead = "https://127.0.0.1:8100"
	const alive = "https://127.0.0.1:8101"
	got, err := Fastest([]string{dead, dead, alive}, map[string]int{}, dead)
	if err != nil || got != alive || calls.Load() != 2 {
		t.Fatalf("got %q, %v, calls=%d", got, err, calls.Load())
	}
}

func TestProbesBoundedAndCanceledOnEarlySelection(t *testing.T) {
	var nodes []string
	for i := 0; i < 100; i++ {
		nodes = append(nodes, fmt.Sprintf("https://127.0.0.1:%d", 8000+i))
	}
	var active, started atomic.Int32
	ready := make(chan struct{})
	prev := ProbeNode
	defer func() { ProbeNode = prev }()
	ProbeNode = func(ctx context.Context, u *url.URL) error {
		if active.Add(1) > maxConcurrentProbes {
			t.Error("too many concurrent probes")
		}
		defer active.Add(-1)
		n := started.Add(1)
		if n == maxConcurrentProbes {
			close(ready)
		}
		if n <= 3 {
			select {
			case <-ready:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}
	_, err := Fastest(nodes, nil, "")
	if err != nil || active.Load() != 0 || started.Load() > maxConcurrentProbes+2 {
		t.Fatalf("err=%v active=%d started=%d", err, active.Load(), started.Load())
	}
}

func TestProbeProcessesIsolatedAndReapedOnCancel(t *testing.T) {
	useNaive(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan *url.URL, 3)
	done := make(chan error, 3)
	for range 3 {
		go func() {
			done <- naive.WithProbe(ctx, "https://user:key@127.0.0.1:1", func(ctx context.Context, socks *url.URL) error {
				ready <- socks
				<-ctx.Done()
				return ctx.Err()
			})
		}()
	}
	addresses := make(map[string]bool)
	passwords := make(map[string]bool)
	for range 3 {
		select {
		case endpoint := <-ready:
			password, ok := endpoint.User.Password()
			if endpoint.Hostname() != common.LoopbackHost() || endpoint.Host == common.UpstreamListenPort() || addresses[endpoint.Host] || !ok || password == "" || passwords[password] {
				t.Error("probe must have a distinct protected loopback listener")
			}
			addresses[endpoint.Host] = true
			passwords[password] = true
			c, err := net.DialTimeout("tcp", endpoint.Host, time.Second)
			if err != nil {
				t.Error(err)
				continue
			}
			c.SetDeadline(time.Now().Add(time.Second))
			_, err = c.Write([]byte{5, 2, 0, 2})
			var reply [2]byte
			if err == nil {
				_, err = io.ReadFull(c, reply[:])
			}
			c.Close()
			if err != nil || reply != [2]byte{5, 2} {
				t.Errorf("SOCKS authentication %x: %v", reply, err)
			}
		case <-ctx.Done():
			t.Error("probe startup timed out")
		}
	}
	cancel()
	for range 3 {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("cancellation: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("child not reaped")
		}
	}
	for addr := range addresses {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			c.Close()
			t.Error("temporary listener survived cancellation")
		}
	}
}

func TestProbeBudgetAndParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prev := ProbeNode
	defer func() { ProbeNode = prev }()
	var active atomic.Int32
	ProbeNode = func(ctx context.Context, u *url.URL) error {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > 5*time.Second || left < 4*time.Second {
			t.Errorf("per-node deadline: %v", left)
		}
		if active.Add(1) == 3 {
			cancel()
		}
		<-ctx.Done()
		active.Add(-1)
		return ctx.Err()
	}
	nodes := []string{"https://example.test:1", "https://example.test:2", "https://example.test:3", "https://example.test:4"}
	if _, err := FastestContext(ctx, nodes, nil, "", ""); !errors.Is(err, context.Canceled) || active.Load() != 0 {
		t.Fatalf("selection err=%v active=%d", err, active.Load())
	}
}

func TestNoDirectFallbackWithoutNaive(t *testing.T) {
	old := common.GetNaive()
	common.SetNaive("")
	t.Cleanup(func() { common.SetNaive(old) })
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	useLocalProbe(t, server, "/")
	node, _ := url.Parse(server.URL)
	if err := ProbeNode(t.Context(), node); err == nil || requests.Load() != 0 {
		t.Fatalf("fallback request, err=%v", err)
	}
}

func TestProbeRoundStopsAfterTwentySeconds(t *testing.T) {
	prev := ProbeNode
	defer func() { ProbeNode = prev }()
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		ProbeNode = func(ctx context.Context, u *url.URL) error {
			attempts.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}
		nodes := make([]string, 100)
		for i := range nodes {
			nodes[i] = fmt.Sprintf("https://example.test:%d", i+1)
		}
		start := time.Now()
		_, err := Fastest(nodes, nil, "")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 20*time.Second || attempts.Load() != 12 {
			t.Fatalf("duration=%v attempts=%d err=%v", time.Since(start), attempts.Load(), err)
		}
	})
}

func TestIPv6SubscriptionAndPeer(t *testing.T) {
	encode := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	body := encode("http2://" + encode("u:p@[2001:db8::1]:8443") + "?peer=node.example&padding=1#IPv6\nhttp2://" + encode("u:p@[::1]:443") + "?peer=::1")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
	defer s.Close()
	nodes, err := Subscription(s.URL)
	if err != nil || len(nodes) != 2 || nodes[0] != "https://u:p@[2001:db8::1]:8443?peer=node.example" || nodes[1] != "https://u:p@[::1]:443" {
		t.Fatalf("nodes=%v err=%v", nodes, err)
	}
}

func TestOfficialIPv6PinnedProbe(t *testing.T) {
	useNaive(t)
	loop := func(handler http.Handler, tls bool) *httptest.Server {
		l, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skip(err)
		}
		s := httptest.NewUnstartedServer(handler)
		s.Listener.Close()
		s.Listener = l
		if tls {
			s.StartTLS()
		} else {
			s.Start()
		}
		t.Cleanup(s.Close)
		return s
	}
	origin := loop(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), true)
	var connects atomic.Int32
	proxy := loop(connectHandler("user:demo", origin.Listener.Addr().String(), &connects), false)
	node, _ := url.Parse(proxy.URL + "?peer=pinned.invalid")
	node.User = url.UserPassword("user", "demo")
	useLocalProbe(t, origin, "/probe")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := ProbeNode(ctx, node); err != nil || connects.Load() == 0 {
		t.Fatalf("IPv6 probe: %v, connections=%d", err, connects.Load())
	}
}

// The child uses the OS trust store on macOS. Observe its actual TLS
// ClientHello and require rejection of the untrusted loopback certificate.
func TestOfficialIPv6PinnedSNI(t *testing.T) {
	useNaive(t)
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	names := make(chan string, 1)
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("untrusted TLS proxy received an HTTP request")
	}))
	proxy.Listener.Close()
	proxy.Listener = l
	proxy.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		select {
		case names <- hello.ServerName:
		default:
		}
		return nil, nil
	}}
	proxy.StartTLS()
	defer proxy.Close()
	node, _ := url.Parse(proxy.URL + "?peer=pinned.invalid")
	node.User = url.UserPassword("user", "demo")
	useLocalProbe(t, proxy, "/probe")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := ProbeNode(ctx, node); err == nil {
		t.Fatal("expected certificate verification to fail")
	}
	select {
	case name := <-names:
		if name != "pinned.invalid" {
			t.Fatalf("unexpected SNI %q", name)
		}
	default:
		t.Fatal("no TLS ClientHello received over IPv6")
	}
}

func TestOfficialDualStackProbesBothIPsAtSamePort(t *testing.T) {
	useNaive(t)
	l6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	defer l6.Close()
	_, port, _ := net.SplitHostPort(l6.Addr().String())
	l4, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		t.Skip(err)
	}
	defer l4.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer origin.Close()
	useLocalProbe(t, origin, "/probe")
	var counts [2]atomic.Int32
	for i, l := range []net.Listener{l6, l4} {
		s := httptest.NewUnstartedServer(connectHandler("user:demo", origin.Listener.Addr().String(), &counts[i]))
		s.Listener.Close()
		s.Listener = l
		s.Start()
		defer s.Close()
	}
	nodes, err := resolveCandidates(t.Context(), []string{"http://user:demo@dual.invalid:" + port}, nil,
		func(_ context.Context, network, _ string) ([]netip.Addr, error) {
			if network == "ip6" {
				return []netip.Addr{netip.IPv6Loopback()}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		})
	if err != nil || len(nodes) != 2 {
		t.Fatalf("expansion %v, %v", nodes, err)
	}
	winner, err := FastestContext(t.Context(), nodes, nil, "", "")
	if err != nil || (winner != nodes[0] && winner != nodes[1]) || counts[0].Load() == 0 || counts[1].Load() == 0 {
		t.Fatalf("dual-stack probes v6=%d v4=%d winner=%s err=%v", counts[0].Load(), counts[1].Load(), winner, err)
	}
}
