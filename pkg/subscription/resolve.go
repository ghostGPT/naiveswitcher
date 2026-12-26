package subscription

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/naive"
	"naiveswitcher/pkg/redact"
)

// DNS has its own shared deadline. A stuck AAAA query must not discard
// successful A answers or consume the time reserved for tunnel probes.
const (
	resolveTimeout = 3 * time.Second
	maxLookups     = 16
)

type lookupFunc func(context.Context, string, string) ([]netip.Addr, error)

type dnsAnswer struct {
	ips []netip.Addr
	// A temporary error or an expired round can reuse the last pins.
	// An authoritative empty response must retire a removed family.
	answered bool
}

type hostAnswers [2]dnsAnswer // AAAA, A

func resolveHosts(parent context.Context, hosts map[string]*hostAnswers, lookup lookupFunc) {
	ctx, cancel := context.WithTimeout(parent, resolveTimeout)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, maxLookups)
	for host, answers := range hosts {
		for i, network := range [...]string{"ip6", "ip4"} {
			select {
			case <-ctx.Done():
				return
			case slots <- struct{}{}:
			}
			wg.Go(func() {
				defer func() { <-slots }()
				ips, err := lookup(ctx, network, host)
				var dnsErr *net.DNSError
				a := &answers[i]
				a.answered = err == nil || errors.As(err, &dnsErr) && dnsErr.IsNotFound
				for _, ip := range ips {
					ip = ip.Unmap()
					if ip.IsValid() && ip.Zone() == "" && !ip.IsUnspecified() && ip.Is6() == (i == 0) {
						a.ips = append(a.ips, ip)
					}
				}
				slices.SortFunc(a.ips, netip.Addr.Compare)
				a.ips = slices.Compact(a.ips)
			})
		}
	}
}

func normalizedName(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// ResolveCandidates expands each hostname into independently selectable
// addresses. Literal subscription pins are authoritative, even if they carry
// a DNS peer. Keep the source list separately for the next refresh.
func ResolveCandidates(ctx context.Context, sources, previous []string) ([]string, error) {
	return resolveCandidates(ctx, sources, previous, net.DefaultResolver.LookupNetIP)
}

func resolveCandidates(ctx context.Context, sources, previous []string, lookup lookupFunc) ([]string, error) {
	hosts := make(map[string]*hostAnswers)
	nodes := make([]*url.URL, len(sources))
	for i, raw := range sources {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		if _, err := netip.ParseAddr(u.Hostname()); err == nil {
			continue
		}
		host := strings.ToLower(u.Hostname())
		if hosts[host] == nil {
			hosts[host] = new(hostAnswers)
		}
		nodes[i] = u
	}
	resolveHosts(ctx, hosts, lookup)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Only reuse previous pins for the same account, peer and port when a
	// lookup fails. A successful DNS change replaces the old addresses.
	old := make(map[string][]*candidate)
	for _, raw := range previous {
		if c := parseCandidate(raw); c != nil && c.group != "" {
			old[c.group] = append(old[c.group], c)
		}
	}

	out := make([]string, 0, len(sources))
	seen := make(map[string]bool)
	add := func(raw string) {
		if !seen[raw] {
			seen[raw] = true
			out = append(out, raw)
		}
	}
	for i, node := range nodes {
		if node == nil {
			add(sources[i])
			continue
		}
		host := strings.ToLower(node.Hostname())
		found := false
		for family, answer := range hosts[host] {
			if len(answer.ips) == 0 && !answer.answered {
				for _, c := range old[nodeGroup(node, host)] {
					if c.v6 == (family == 0) {
						add(c.raw)
						found = true
					}
				}
			}
			for _, ip := range answer.ips {
				pin := *node
				pin.Host = ip.String()
				if port := node.Port(); port != "" {
					pin.Host = net.JoinHostPort(pin.Host, port)
				} else if ip.Is6() {
					pin.Host = "[" + pin.Host + "]"
				}
				if raw, err := naive.WithPeer(&pin, host); err == nil {
					add(raw)
					found = true
				}
			}
		}
		if !found {
			// On first startup the official client may still have a usable resolver.
			add(sources[i])
		}
	}
	redact.Register(out...)
	return out, nil
}

// RefreshPool is also used by the dashboard and paused startup. It never
// changes the active proxy or a manually locked address.
func RefreshPool(ctx context.Context, state *types.GlobalState, subscribeURL string) error {
	sources, err := SubscriptionContext(ctx, subscribeURL)
	if err != nil {
		return err
	}
	_, previous := state.Servers()
	candidates, err := ResolveCandidates(ctx, sources, previous)
	if err != nil {
		return err
	}
	state.SetServerPool(sources, candidates)
	return nil
}
