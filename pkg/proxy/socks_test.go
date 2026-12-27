package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"naiveswitcher/internal/types"
	"naiveswitcher/internal/uot"
	"naiveswitcher/pkg/subscription"
)

func mixedListener(t testing.TB, upstream string, useSwitcher bool) (string, *types.GlobalState, context.CancelFunc, <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	state := &types.GlobalState{NaiveCmd: &exec.Cmd{}, AppContext: ctx}
	done := make(chan error, 1)
	go func() {
		if !useSwitcher {
			done <- ServeSOCKS(ctx, l, upstream)
			return
		}
		pool := &sync.Pool{New: func() any { return make([]byte, forwardBufferSize) }}
		requests := make(chan types.SwitchRequest, 1)
		done <- serveSOCKS(ctx, l, upstream, func(ctx context.Context, c net.Conn) {
			handleConnectionContext(ctx, state, c, pool, requests, upstream)
		}, udpFailureObserver(state, requests))
	}()
	return l.Addr().String(), state, cancel, done
}

func TestSharedSOCKSTCPAndUDP(t *testing.T) {
	for _, switcher := range []bool{false, true} {
		name := "standalone"
		if switcher {
			name = "switcher"
		}
		t.Run(name, func(t *testing.T) {
			upstream, _ := fakeNaive(t)
			address, _, cancel, done := mixedListener(t, upstream, switcher)
			control, udp, relay := associate(t, address)
			defer control.Close()
			// Keep UDP active while TCP connects on the exact same port.
			frame := []byte{0, 0, 0, 1, 1, 2, 3, 4, 0, 53, 42}
			udp.SetDeadline(time.Now().Add(3 * time.Second))
			udp.WriteToUDP(frame, relay)
			var b [100]byte
			if n, _, err := udp.ReadFromUDP(b[:]); err != nil || !bytes.Equal(b[:n], frame) {
				t.Fatalf("UDP response %x: %v", b[:n], err)
			}
			c, err := net.Dial("tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			dest, _ := uot.Address("tcp.test", 443)
			// Pipeline greeting, CONNECT, and payload; response waits for EOF.
			request := append([]byte{5, 2, 2, 0, 5, 1, 0}, dest...)
			c.Write(append(request, []byte("half-close reply")...))
			c.(*net.TCPConn).CloseWrite()
			response, err := io.ReadAll(c)
			want := append([]byte{5, 0, 5, 0, 0, 1, 0, 0, 0, 0, 0, 0}, []byte("half-close reply")...)
			if err != nil || !bytes.Equal(response, want) {
				t.Fatalf("TCP response %x: %v", response, err)
			}
			udp.WriteToUDP(frame, relay)
			if n, _, err := udp.ReadFromUDP(b[:]); err != nil || !bytes.Equal(b[:n], frame) {
				t.Fatalf("UDP after TCP response %x: %v", b[:n], err)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("shared listener leaked connections")
			}
		})
	}
}

func TestSOCKSPreconnectIsNotFailure(t *testing.T) {
	upstream, _ := fakeNaive(t)
	address, state, cancel, done := mixedListener(t, upstream, true)
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	dest, _ := uot.Address("failure.test", 443)
	c.Write(append([]byte{5, 1, 0, 5, 1, 0}, dest...))
	response, err := io.ReadAll(c)
	if err != nil || len(response) != 12 {
		t.Fatalf("failure response %x: %v", response, err)
	}
	cancel()
	<-done
	if atomic.LoadInt32(&state.ErrorCount) != 0 || state.RecentHealth(time.Now()).Unconfirmed != 0 {
		t.Fatal("CONNECT without client payload counted as a failure")
	}
}

func TestSharedSOCKSRejectsAndCancels(t *testing.T) {
	address, _, cancel, done := mixedListener(t, "127.0.0.1:1", false)
	for _, tc := range []struct{ request, response []byte }{
		{[]byte{5, 1, 2}, []byte{5, 255}},
		{[]byte{5, 1, 0, 5, 2, 0}, []byte{5, 0, 5, 7, 0, 1, 0, 0, 0, 0, 0, 0}},
	} {
		c, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(time.Second))
		c.Write(tc.request)
		response, err := io.ReadAll(c)
		c.Close()
		if err != nil || !bytes.Equal(response, tc.response) {
			t.Fatalf("response %x: %v", response, err)
		}
	}
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte{5})
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("partial handshake blocked shutdown")
	}
}

func TestSOCKSTCPFragmentedGreeting(t *testing.T) {
	front, client := net.Pipe()
	defer front.Close()
	defer client.Close()
	c := &socksTCPConn{Conn: front}
	for _, p := range [][]byte{{5}, {0}} {
		if n, err := c.Write(p); n != 1 || err != nil {
			t.Fatalf("greeting %d %v", n, err)
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); c.Write([]byte("reply")) }()
	client.SetDeadline(time.Now().Add(time.Second))
	var b [5]byte
	if _, err := io.ReadFull(client, b[:]); err != nil || string(b[:]) != "reply" {
		t.Fatalf("response %q %v", b, err)
	}
	<-done
}

func TestSharedSOCKSListenerCloseCancelsUpstream(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	ready := make(chan struct{})
	go func() {
		c, err := upstream.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		var b [3]byte
		io.ReadFull(c, b[:])
		close(ready)
		// Simulate an upstream which never answers the SOCKS handshake.
		io.Copy(io.Discard, c)
	}()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	done := make(chan error, 1)
	go func() { done <- ServeSOCKS(context.Background(), front, upstream.Addr().String()) }()
	c, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte{5, 1, 0, 5, 1, 0, 1, 1, 2, 3, 4, 0, 80})
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("upstream not connected")
	}
	front.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("listener close retained upstream TCP connection")
	}
}

func TestIPv6EmptyConnectReplyAcrossReads(t *testing.T) {
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()
	c := &socksTCPConn{Conn: w}
	go io.Copy(io.Discard, r)
	for _, b := range emptyIPv6Reply {
		if _, err := c.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if !isServerDown(24, c.response[:]) || isServerDown(12, c.response[:]) || isServerDown(25, c.response[:]) {
		t.Fatal("misclassified empty IPv6 response")
	}
	c.response[21] = 1
	if isServerDown(24, c.response[:]) {
		t.Fatal("a real IPv6 bind address is not an empty response")
	}
}

func TestSOCKSRequestLengthAcrossReads(t *testing.T) {
	for host, kind := range map[string]types.TargetKind{"203.0.113.1": types.TargetIPv4, "2001:db8::1": types.TargetIPv6, "a.example": types.TargetDomain, "longer.domain.example": types.TargetDomain} {
		dest, err := uot.Address(host, 443)
		if err != nil {
			t.Fatal(err)
		}
		r, w := net.Pipe()
		c := &socksTCPConn{Conn: r, prefix: []byte{5, 1, 0, 5, 1, 0}}
		go func() { defer w.Close(); w.Write(append(dest, 42)) }()
		var b [1]byte
		for i := 0; i < len(dest)+7; i++ {
			if _, err := io.ReadFull(c, b[:]); err != nil {
				t.Fatal(err)
			}
			if c.hasPayload(int64(i+1)) != (i == len(dest)+6) {
				t.Fatalf("%s: wrong payload classification at byte %d", host, i+1)
			}
		}
		c.Close()
		if c.target != kind {
			t.Fatalf("got target %v for %s", c.target, host)
		}
	}
}

func TestSOCKSPayloadWithoutResponseIsUnconfirmed(t *testing.T) {
	upstream, _ := fakeNaive(t)
	address, state, cancel, done := mixedListener(t, upstream, true)
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	dest, _ := uot.Address("empty.test", 443)
	req := append([]byte{5, 1, 0, 5, 1, 0}, dest...)
	c.Write(append(req, 42))
	c.(*net.TCPConn).CloseWrite()
	if response, err := io.ReadAll(c); err != nil || len(response) != 12 {
		t.Fatalf("response %x: %v", response, err)
	}
	deadline := time.Now().Add(time.Second)
	for state.RecentHealth(time.Now()).Unconfirmed == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if got := state.RecentHealth(time.Now()); got.Failures != 0 || got.Unconfirmed != 1 || got.Targets.Domain.Unconfirmed != 1 || got.Targets.Domain.TCP != 1 {
		t.Fatalf("health = %+v", got)
	}
}

func TestEmptyResponseBurstUsesCurrentSOCKS(t *testing.T) {
	for _, tc := range []struct {
		target           string
		probes, failures int
	}{
		{"healthy.test", 1, 0}, {"unhealthy.test", 2, types.FailureThreshold},
	} {
		t.Run(tc.target, func(t *testing.T) {
			old := subscription.ProbeTarget
			subscription.ProbeTarget = "http://" + tc.target + "/generate_204"
			t.Cleanup(func() { subscription.ProbeTarget = old })
			upstream, targets := fakeNaive(t)
			address, state, cancel, done := mixedListener(t, upstream, true)
			defer func() { cancel(); <-done }()
			dest, _ := uot.Address("empty.test", 443)
			req := append(append([]byte{5, 1, 0, 5, 1, 0}, dest...), 42)
			for i := 0; i < types.FailureThreshold; i++ {
				c, err := net.Dial("tcp", address)
				if err != nil {
					t.Fatal(err)
				}
				c.SetDeadline(time.Now().Add(3 * time.Second))
				c.Write(req)
				c.(*net.TCPConn).CloseWrite()
				response, err := io.ReadAll(c)
				c.Close()
				if err != nil || len(response) != 12 {
					t.Fatalf("response %x: %v", response, err)
				}
			}
			for i := 0; i < tc.probes; i++ {
				select {
				case host := <-targets:
					if host != tc.target {
						t.Fatalf("probe host %q", host)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("health request did not use the current SOCKS process")
				}
			}
			deadline := time.Now().Add(time.Second)
			for state.RecentHealth(time.Now()).Probing && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := state.RecentHealth(time.Now()); got.Probing || got.Failures != tc.failures || got.ConfirmedEmpty != tc.failures || got.Unconfirmed != 0 || len(targets) != 0 {
				t.Fatalf("unexpected health after %d probes: %+v", tc.probes, got)
			}
		})
	}
}
