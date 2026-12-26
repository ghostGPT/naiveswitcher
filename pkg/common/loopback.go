package common

import (
	"net"
	"sync"
)

// Naive and every SOCKS consumer must use the same address family. Never
// substitute a wildcard for a missing loopback address.
var LoopbackHost = sync.OnceValue(func() string {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return "127.0.0.1"
	}
	_ = l.Close()
	return "::1"
})

func UpstreamListenPort() string {
	return net.JoinHostPort(LoopbackHost(), "10790")
}
