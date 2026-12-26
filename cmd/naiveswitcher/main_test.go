package main

import (
	"context"
	"net"
	"testing"
	"time"

	"naiveswitcher/internal/types"
)

func TestAutoSwitchLoopStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	switches := make(chan types.SwitchRequest, 1)
	updates := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		autoSwitchLoop(ctx, &types.GlobalState{}, time.Millisecond, switches, updates)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("auto switch loop did not stop")
	}
}

func TestIPv6ResolverHonorsTransport(t *testing.T) {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	r := dnsResolver(l.Addr().String())
	for _, network := range []string{"udp", "tcp"} {
		c, err := r.Dial(t.Context(), network, "unused")
		if err != nil {
			t.Fatal(err)
		}
		if c.RemoteAddr().Network() != network || c.RemoteAddr().String() != l.Addr().String() {
			t.Errorf("unexpected DNS target %s %s", c.RemoteAddr().Network(), c.RemoteAddr())
		}
		c.Close()
	}
}
