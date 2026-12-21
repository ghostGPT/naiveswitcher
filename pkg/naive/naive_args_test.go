package naive

import (
	"slices"
	"testing"

	"naiveswitcher/pkg/common"
)

func TestNaiveArgs(t *testing.T) {
	base := []string{"--listen=socks://" + common.UpstreamListenPort, "--proxy=https://a:b@example.com"}
	if got := naiveArgs(common.UpstreamListenPort, "https://a:b@example.com", 1); !slices.Equal(got, base) {
		t.Fatalf("concurrency 1: %v", got)
	}
	want := append(slices.Clone(base), "--insecure-concurrency=3")
	if got := naiveArgs(common.UpstreamListenPort, "https://a:b@example.com", 3); !slices.Equal(got, want) {
		t.Fatalf("concurrency 3: %v", got)
	}
}
