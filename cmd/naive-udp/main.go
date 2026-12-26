// naive-udp runs the optional UoT SOCKS endpoint against an existing Naive
// client, allowing deployment and testing without restarting TCP sessions.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"

	"naiveswitcher/pkg/proxy"
)

func main() {
	listen := flag.String("listen", "", "SOCKS5 TCP/UDP listener (default: both loopbacks on port 1082)")
	upstream := flag.String("upstream", "localhost:10790", "Existing Naive SOCKS5 listener")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	addresses := []string{*listen}
	if *listen == "" {
		// A wildcard would also expose this unauthenticated endpoint on LAN.
		addresses = []string{"[::1]:1082", "127.0.0.1:1082"}
	}
	var listeners []net.Listener
	for _, addr := range addresses {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			log.Print(err)
			continue
		}
		listeners = append(listeners, l)
	}
	if len(listeners) == 0 {
		log.Fatal("no SOCKS5 listener available")
	}
	done := make(chan error, len(listeners))
	for _, l := range listeners {
		log.Printf("UDP-over-Naive listening on %s via %s", l.Addr(), *upstream)
		go func() { done <- proxy.ServeSOCKS(ctx, l, *upstream) }()
	}
	if err := <-done; err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
	stop()
	for range len(listeners) - 1 {
		<-done
	}
}
