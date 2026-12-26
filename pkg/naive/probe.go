package naive

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/url"
	"time"

	"naiveswitcher/pkg/common"
)

// WithProbe runs one short-lived, single-tunnel NaiveProxy. It never touches
// the selected server, the main process or its fixed SOCKS port.
func WithProbe(parent context.Context, node string, request func(context.Context, *url.URL) error) error {
	if err := parent.Err(); err != nil {
		return err
	}
	l, err := net.Listen("tcp", net.JoinHostPort(common.LoopbackHost(), "0"))
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	auth := url.UserPassword("probe", rand.Text())
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd, err := newCommand(ctx, auth.String()+"@"+addr, node, 1)
	if closeErr := l.Close(); closeErr != nil {
		return closeErr
	}
	if err != nil {
		return err
	}
	// Naive logs the requested port, including zero. Reserve a real port,
	// then require confirmation from this child that its bind succeeded.
	ready := make(chan struct{})
	cmd.Args = append(cmd.Args, "--log")
	// Chromium versions log IPv6 as either ::1:port or [::1]:port.
	host, port, _ := net.SplitHostPort(addr)
	cmd.Stderr = &listenWatcher{marker: []byte("Listening on socks://" + addr + "\n"), alternate: []byte("Listening on socks://" + host + ":" + port + "\n"), ready: ready}
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		cancel()
		close(done)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ctx.Done():
		if err := parent.Err(); err != nil {
			return err
		}
		return errors.New("naive probe exited before listening")
	case <-ready:
	}
	return request(ctx, &url.URL{Scheme: "socks5", Host: addr, User: auth})
}

// Only retain enough of stderr to match a split startup message. Never log
// the child's output because it can contain node information.
type listenWatcher struct {
	marker    []byte
	alternate []byte
	ready     chan struct{}
	tail      []byte
}

func (w *listenWatcher) Write(p []byte) (int, error) {
	if w.ready == nil {
		return len(p), nil
	}
	w.tail = append(w.tail, bytes.ReplaceAll(p, []byte("\r"), nil)...)
	if bytes.Contains(w.tail, w.marker) || (len(w.alternate) > 0 && bytes.Contains(w.tail, w.alternate)) {
		close(w.ready)
		w.ready = nil
		w.tail = nil
	} else if len(w.tail) > len(w.marker) {
		w.tail = w.tail[len(w.tail)-len(w.marker):]
	}
	return len(p), nil
}
