package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/subscription"
	"naiveswitcher/util"
)

// SOCKS method reply plus a CONNECT success with an unspecified bind
// address and no payload. Naive may encode either address family.
var emptyIPv4Reply = [12]byte{5, 0, 5, 0, 0, 1}
var emptyIPv6Reply = [24]byte{5, 0, 5, 0, 0, 4}

// DataServerDown also retains the historical CONNECT-only buffer pattern
// used by callers of HandleConnection.
var DataServerDown = map[[12]byte]struct{}{
	{5, 0, 0, 1}:   {},
	emptyIPv4Reply: {},
}

const forwardBufferSize = 64 * 1024

// ServeTCP serves the shared SOCKS TCP/UDP entry point.
func ServeTCP(state *types.GlobalState, l net.Listener, doSwitch chan<- types.SwitchRequest) {
	bufPool := &sync.Pool{New: func() any { return make([]byte, forwardBufferSize) }}
	ctx := state.AppContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := serveSOCKS(ctx, l, common.UpstreamListenPort(), func(ctx context.Context, conn net.Conn) {
		handleConnectionContext(ctx, state, conn, bufPool, doSwitch, common.UpstreamListenPort())
	}, udpFailureObserver(state, doSwitch)); err != nil && ctx.Err() == nil {
		log.DebugF("SOCKS listener stopped: %v\n", err)
	}
}

// HandleConnection 处理单个连接
func HandleConnection(state *types.GlobalState, conn net.Conn, bufPool *sync.Pool, doSwitch chan<- types.SwitchRequest) {
	handleConnection(state, conn, bufPool, doSwitch, common.UpstreamListenPort())
}

func handleConnection(state *types.GlobalState, conn net.Conn, bufPool *sync.Pool, doSwitch chan<- types.SwitchRequest, upstreamAddress string) {
	ctx := state.AppContext
	if ctx == nil {
		ctx = context.Background()
	}
	handleConnectionContext(ctx, state, conn, bufPool, doSwitch, upstreamAddress)
}

func handleConnectionContext(ctx context.Context, state *types.GlobalState, conn net.Conn, bufPool *sync.Pool, doSwitch chan<- types.SwitchRequest, upstreamAddress string) {
	defer func() {
		conn.SetDeadline(time.Now())
		conn.Close()
	}()

	server, generation, running := state.ProxySnapshot()
	if !running {
		log.DebugF("No naive running\n")
		state.QueueAutoSwitch(doSwitch, types.SwitchRequest{Type: "recover", Generation: generation})
		return
	}

	shouldSwitch := false
	naiveConn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", upstreamAddress)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		state.RecordFlow(generation, types.TargetUnknown, false)
		shouldSwitch = state.RecordFailureReason(generation, time.Now(), types.FailureTCP)
	} else {
		stop := context.AfterFunc(ctx, func() { naiveConn.Close() })
		uploadDone := make(chan int64, 1)
		go func() {
			n, _ := io.Copy(naiveConn, conn)
			closeWrite(naiveConn)
			uploadDone <- n
		}()
		buf := bufPool.Get()
		written, copyErr := io.CopyBuffer(util.NewDowngradeReaderWriter(conn), util.NewDowngradeReaderWriter(naiveConn), buf.([]byte))
		closeWrite(conn)
		closeRead(conn)
		uploaded := <-uploadDone
		stop()
		naiveConn.Close()
		socks, shared := conn.(*socksTCPConn)
		reply := buf.([]byte)
		if shared {
			reply = socks.response[:]
		}
		empty := isServerDown(int(written), reply)
		bufPool.Put(buf)
		if ctx.Err() != nil {
			return
		}
		if shared {
			state.RecordFlow(generation, socks.target, false)
		}
		switch {
		case shared && socks.responseN >= 2 && socks.response[0] == 5 && socks.response[1] == 255:
			shouldSwitch = state.RecordTargetFailure(generation, time.Now(), types.FailureSOCKS, socks.target)
		case !shared && empty:
			// Retain the legacy HandleConnection failure signature.
			shouldSwitch = state.RecordFailureReason(generation, time.Now(), types.FailureSOCKS)
		case shared && empty && copyErr == nil && socks.hasPayload(uploaded):
			if state.RecordEmptyResponse(generation, time.Now(), socks.target) {
				// Both directions are closed. Check through the same Naive
				// process, bypassing the shared SOCKS listener and its counters.
				conn.Close()
				healthy := checkUpstream(ctx, upstreamAddress, subscription.ProbeSOCKS)
				shouldSwitch = state.FinishProbe(generation, time.Now(), healthy || ctx.Err() != nil)
			}
		}
	}

	if shouldSwitch && ctx.Err() == nil {
		state.QueueAutoSwitch(doSwitch, types.SwitchRequest{Type: "avoid_auto", AvoidServer: server, Generation: generation})
	}
}

func checkUpstream(ctx context.Context, address string, probe func(context.Context, string) error) bool {
	for attempt := 0; attempt < 2 && ctx.Err() == nil; attempt++ {
		check, cancel := context.WithTimeout(ctx, 4*time.Second)
		err := probe(check, address)
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}

func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	} else {
		conn.Close()
	}
}

func closeRead(conn net.Conn) {
	if c, ok := conn.(interface{ CloseRead() error }); ok {
		c.CloseRead()
	} else {
		conn.SetReadDeadline(time.Now())
	}
}

func isServerDown(written int, data []byte) bool {
	if len(data) < written {
		return false
	}
	switch written {
	case len(emptyIPv4Reply):
		_, down := DataServerDown[[12]byte(data)]
		return down
	case len(emptyIPv6Reply):
		return [24]byte(data) == emptyIPv6Reply
	default:
		return false
	}
}

type udpObserver func(types.TargetKind) func(error)

func udpFailureObserver(state *types.GlobalState, doSwitch chan<- types.SwitchRequest) udpObserver {
	return func(target types.TargetKind) func(error) {
		server, generation, running := state.ProxySnapshot()
		if !running {
			state.QueueAutoSwitch(doSwitch, types.SwitchRequest{Type: "recover", Generation: generation})
			return nil
		}
		state.RecordFlow(generation, target, true)
		return func(err error) {
			var upstreamErr upstreamConnectError
			if errors.As(err, &upstreamErr) && !errors.Is(upstreamErr.error, context.Canceled) && state.RecordTargetFailure(generation, time.Now(), types.FailureUDP, target) {
				state.QueueAutoSwitch(doSwitch, types.SwitchRequest{Type: "avoid_auto", AvoidServer: server, Generation: generation})
			}
		}
	}
}
