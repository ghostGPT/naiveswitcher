package subscription

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	dualSource = "https://u:p@hk.node.test:8443"
	dualV6     = "https://u:p@[2001:db8::1]:8443?peer=hk.node.test"
	dualV4     = "https://u:p@192.0.2.1:8443?peer=hk.node.test"
)

func TestExpandAllAddressesAndRetainExplicitPins(t *testing.T) {
	var calls atomic.Int32
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		if host != "hk.node.test" {
			t.Errorf("literal sent to DNS: %s", host)
		}
		if network == "ip6" {
			return []netip.Addr{netip.MustParseAddr("2001:db8::2"), netip.IPv6Unspecified(), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("::ffff:192.0.2.1"), netip.MustParseAddr("192.0.2.1")}, nil
	}
	const explicit = "https://user:pw@[::1]:443?peer=fixed.node.test"
	sources := []string{dualSource, dualSource, explicit, dualV4, "https://other:pw@HK.node.test", "https://[::1]:443"}
	got, err := resolveCandidates(t.Context(), sources, nil, lookup)
	want := []string{dualV6, "https://u:p@[2001:db8::2]:8443?peer=hk.node.test", dualV4, explicit,
		"https://other:pw@[2001:db8::1]?peer=hk.node.test", "https://other:pw@[2001:db8::2]?peer=hk.node.test", "https://other:pw@192.0.2.1?peer=hk.node.test", "https://[::1]:443"}
	if err != nil || calls.Load() != 2 || !slices.Equal(got, want) {
		t.Fatalf("got=%v calls=%d err=%v", got, calls.Load(), err)
	}
}

func TestRefreshKeepsOnlyTransientlyUnavailableFamily(t *testing.T) {
	const changed = "https://u:p@192.0.2.2:8443?peer=hk.node.test"
	for _, tc := range []struct {
		err  error
		want []string
	}{
		{context.DeadlineExceeded, []string{dualV6, changed}},
		{&net.DNSError{IsNotFound: true}, []string{changed}},
		{nil, []string{changed}},
	} {
		got, err := resolveCandidates(t.Context(), []string{dualSource}, []string{dualV6, dualV4, "https://other:p@[::1]:8443?peer=hk.node.test"}, func(_ context.Context, network, _ string) ([]netip.Addr, error) {
			if network == "ip6" {
				return nil, tc.err
			}
			return []netip.Addr{netip.MustParseAddr("192.0.2.2")}, nil
		})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("got %v, err %v, want %v", got, err, tc.want)
		}
	}
}

func TestResolutionBoundedWithPartialAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		got, err := resolveCandidates(t.Context(), []string{dualSource}, nil, func(ctx context.Context, network, _ string) ([]netip.Addr, error) {
			if network == "ip4" {
				return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if err != nil || !slices.Equal(got, []string{dualV4}) || time.Since(start) != resolveTimeout {
			t.Fatalf("%v %v %s", got, err, time.Since(start))
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var active atomic.Int32
	var sources []string
	for i := range 100 {
		sources = append(sources, fmt.Sprintf("https://host-%d.test", i))
	}
	_, err := resolveCandidates(ctx, sources, nil, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		n := active.Add(1)
		defer active.Add(-1)
		if n > maxLookups {
			t.Error("DNS concurrency exceeded")
		}
		if n == maxLookups {
			cancel()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || active.Load() != 0 {
		t.Fatalf("%v active=%d", err, active.Load())
	}
}

func TestFamilyChoiceLatencyAndPriority(t *testing.T) {
	v4, v6 := parseCandidate(dualV4), parseCandidate(dualV6)
	other := parseCandidate("https://u:p@[2001:db8::1]:8443?peer=other.node.test")
	if v4.key == v6.key || v6.key == other.key || other.alternate(v4) || parseCandidate("https://other:p@[::1]:8443?peer=hk.node.test").alternate(v4) {
		t.Fatal("unrelated candidates grouped together")
	}
	for _, tc := range []struct {
		extra   time.Duration
		penalty int
		want    *candidate
	}{
		{ipv6Margin, 0, v6},
		{ipv6Margin + time.Nanosecond, 0, v4},
		{-15 * time.Millisecond, 1, v4},
	} {
		results := []probeResult{{v4, nil, 30 * time.Millisecond}, {v6, nil, 30*time.Millisecond + tc.extra}}
		for range 2 {
			if r := bestProbe(results, map[string]int{v6.key: tc.penalty}, nil); r.candidate != tc.want {
				t.Fatalf("wrong winner %s", r.raw)
			}
			slices.Reverse(results)
		}
	}
}

func TestRecoveryWaitsForOtherFamily(t *testing.T) {
	for _, tc := range []struct{ dead, alternate string }{{dualV6, dualV4}, {dualV4, dualV6}} {
		nodes := []string{tc.dead, tc.alternate}
		for i := range 10 {
			nodes = append(nodes, fmt.Sprintf("https://192.0.2.33:%d", i+1))
		}
		// Three unrelated probes finish first. A pending alternate must not be canceled.
		synctest.Test(t, func(t *testing.T) {
			stubProbe(t, func(u *url.URL) error {
				if u.String() == tc.alternate {
					time.Sleep(100 * time.Millisecond)
				}
				return nil
			})
			got, err := Fastest(nodes, nil, tc.dead)
			if err != nil || got != tc.alternate {
				t.Fatalf("got %s err=%v", got, err)
			}
		})
	}
}

func TestPeriodicRetainsHealthyPinAndRecoversFromFailure(t *testing.T) {
	for _, failed := range []bool{false, true} {
		stubProbe(t, func(u *url.URL) error {
			if failed && u.String() == dualV4 {
				return errors.New("unreachable")
			}
			return nil
		})
		got, err := FastestWithCurrent([]string{dualV4, dualV6, "https://other.example"}, nil, dualV4)
		want := dualV4
		if failed {
			want = dualV6
		}
		if err != nil || got != want {
			t.Fatalf("got=%s err=%v want=%s", got, err, want)
		}
	}
}
