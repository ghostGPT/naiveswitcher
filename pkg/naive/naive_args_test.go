package naive

import (
	"slices"
	"testing"

	"naiveswitcher/pkg/common"
)

func TestNaiveArgs(t *testing.T) {
	base := []string{"--listen=socks://" + common.UpstreamListenPort(), "--proxy=https://a:b@example.com"}
	if got := naiveArgs(common.UpstreamListenPort(), "https://a:b@example.com", 1); !slices.Equal(got, base) {
		t.Fatalf("concurrency 1: %v", got)
	}
	want := append(slices.Clone(base), "--insecure-concurrency=3")
	if got := naiveArgs(common.UpstreamListenPort(), "https://a:b@example.com", 3); !slices.Equal(got, want) {
		t.Fatalf("concurrency 3: %v", got)
	}
}

func TestPinnedProxyTarget(t *testing.T) {
	for _, tc := range []struct{ raw, proxy, rule string }{
		{"https://u:p@[::1]:8443?peer=proxy.example", "https://u:p@proxy.example:8443", "--host-resolver-rules=MAP proxy.example [::1]"},
		{"https://u:p@192.0.2.1?peer=proxy.example", "https://u:p@proxy.example", "--host-resolver-rules=MAP proxy.example 192.0.2.1"},
		{"https://[::1]:443", "https://[::1]:443", ""},
	} {
		p, rule, err := proxyTarget(tc.raw)
		if err != nil || p != tc.proxy || rule != tc.rule {
			t.Errorf("%q, %q, %v", p, rule, err)
		}
	}
	for _, peer := range []string{"*", "foo,bar", "a+b", "foo%3A443", "a%0Ab"} {
		if _, _, err := proxyTarget("https://[::1]:443?peer=" + peer); err == nil {
			t.Errorf("accepted %q", peer)
		}
	}
}
