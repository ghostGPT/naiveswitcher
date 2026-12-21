package naive

import (
	"io"
	"strings"
	"testing"
)

func TestListenWatcherMatchesOnlyExpectedAddress(t *testing.T) {
	ready := make(chan struct{})
	w := &listenWatcher{marker: []byte("Listening on socks://127.0.0.1:1234\n"), ready: ready}
	for _, s := range []string{strings.Repeat("x", 1024), "Listening on socks://127.0.0.1:12345\n", "Failed to listen on socks://127.0.0.1:1234\n", "[info] Listening on socks://127.", "0.0.1:1234\r"} {
		io.WriteString(w, s)
		select {
		case <-ready:
			t.Fatal("early readiness")
		default:
		}
	}
	io.WriteString(w, "\n")
	select {
	case <-ready:
	default:
		t.Fatal("missed split readiness message")
	}
	io.WriteString(w, "Listening on socks://127.0.0.1:1234\n")
}
