package proxy

import (
	"context"
	"io"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"naiveswitcher/internal/types"
)

func TestServeTCPReturnsWhenListenerCloses(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		ServeTCP(&types.GlobalState{}, listener, make(chan types.SwitchRequest, 1))
		close(done)
	}()
	listener.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ServeTCP did not return after listener closed")
	}
}

func TestHandleConnectionReturnsWhenSwitchQueueIsFull(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	requests := make(chan types.SwitchRequest, 1)
	requests <- types.SwitchRequest{Type: "auto"}
	done := make(chan struct{})
	go func() {
		HandleConnection(&types.GlobalState{}, server, nil, requests)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("connection blocked on a full switch queue")
	}
}

func TestTCPForwardCountsNaiveFailurePacket(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var request [1]byte
		io.ReadFull(conn, request[:])
		conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0})
	}()
	state := &types.GlobalState{NaiveCmd: &exec.Cmd{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := front.Accept()
		if err != nil {
			return
		}
		pool := &sync.Pool{New: func() any { return make([]byte, 32*1024) }}
		handleConnection(state, conn, pool, make(chan types.SwitchRequest, 1), upstream.Addr().String())
	}()
	client, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if len(response) != 12 || atomic.LoadInt32(&state.ErrorCount) != 1 {
		t.Fatalf("response length = %d, error count = %d", len(response), atomic.LoadInt32(&state.ErrorCount))
	}
}

func TestTCPForwardPreservesHalfClose(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	upstreamDone := make(chan struct{})
	go func() {
		defer close(upstreamDone)
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn)
		conn.Write([]byte("reply"))
	}()
	state := &types.GlobalState{NaiveCmd: &exec.Cmd{}}
	proxyDone := make(chan struct{})
	go func() {
		defer close(proxyDone)
		conn, err := front.Accept()
		if err != nil {
			return
		}
		pool := &sync.Pool{New: func() any { return make([]byte, 32*1024) }}
		handleConnection(state, conn, pool, make(chan types.SwitchRequest, 1), upstream.Addr().String())
	}()
	client, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	if string(response) != "reply" {
		t.Fatalf("response = %q, want reply", response)
	}
	<-proxyDone
	<-upstreamDone
}

func TestUDPFailureObserverIgnoresOldFlowsAndNonTunnelErrors(t *testing.T) {
	state := &types.GlobalState{NaiveCmd: &exec.Cmd{}}
	state.SetCurrentServer("https://one.example")
	requests := make(chan types.SwitchRequest, 10)
	observe := udpFailureObserver(state, requests)
	oldFlow := observe(types.TargetIPv4)
	state.AdvanceGeneration()
	for i := 0; i < types.FailureThreshold; i++ {
		oldFlow(upstreamConnectError{io.EOF})
	}
	if len(requests) != 0 || atomic.LoadInt32(&state.ErrorCount) != 0 {
		t.Fatal("old UDP flow counted against replacement")
	}
	for i := 0; i < types.FailureThreshold; i++ {
		observe(types.TargetIPv4)(io.EOF)
		observe(types.TargetIPv4)(upstreamConnectError{context.Canceled})
	}
	if atomic.LoadInt32(&state.ErrorCount) != 0 {
		t.Fatal("UDP destination/idle error counted as tunnel failure")
	}
	for i := 0; i < types.FailureThreshold*2; i++ {
		observe(types.TargetIPv4)(upstreamConnectError{io.EOF})
	}
	if got := state.RecentHealth(time.Now()); got.UDP != types.FailureThreshold || got.TCP != 0 || got.Targets.IPv4.Failures != types.FailureThreshold {
		t.Fatalf("UDP reasons: %+v", got)
	}
	if len(requests) != 1 {
		t.Fatalf("expected one coalesced switch, got %d", len(requests))
	}
	req := <-requests
	if req.AvoidServer != "https://one.example" || req.Generation != state.Generation() {
		t.Fatalf("incorrect failure owner: %+v", req)
	}
}

func TestHealthCheckRetriesOnceAndHonorsCancellation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancel       bool
		wantAttempts int
	}{
		{"recovers", false, 2},
		{"canceled", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := 0
			ok := checkUpstream(ctx, "[::1]:10790", func(probe context.Context, address string) error {
				attempts++
				if d, ok := probe.Deadline(); !ok || time.Until(d) > 4*time.Second || address != "[::1]:10790" {
					t.Fatal("missing timeout or incorrect loopback")
				}
				if attempts == 1 {
					if tc.cancel {
						cancel()
					}
					return io.EOF
				}
				return nil
			})
			if ok == tc.cancel || attempts != tc.wantAttempts {
				t.Fatalf("healthy=%v attempts=%d", ok, attempts)
			}
		})
	}
}
