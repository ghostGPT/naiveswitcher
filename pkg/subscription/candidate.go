package subscription

import (
	"cmp"
	"math/rand/v2"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"naiveswitcher/internal/types"
)

// A group identifies one subscription endpoint across IP families.
// Userinfo is only used for matching in memory, never for reporting failures.
func nodeGroup(u *url.URL, peer string) string {
	g := *u
	g.RawQuery = ""
	g.Host = normalizedName(peer)
	if port := u.Port(); port != "" && port != "443" {
		g.Host += ":" + port
	}
	return g.String()
}

// PriorityKey keeps address failures separate even when two domains share an IP.
func PriorityKey(u *url.URL) string {
	if peer := u.Query().Get("peer"); peer != "" {
		return u.Host + "?peer=" + url.QueryEscape(peer)
	}
	return u.Host
}

type candidate struct {
	row             *types.ProbeRow
	node            *url.URL
	raw, group, key string
	v6              bool
	order           int
}

func parseCandidate(raw string) *candidate {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	c := &candidate{node: u, raw: raw, key: PriorityKey(u)}
	if peer := u.Query().Get("peer"); peer != "" {
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
			c.group = nodeGroup(u, peer)
			c.v6 = ip.Unmap().Is6()
		}
	}
	return c
}

func (c *candidate) alternate(other *candidate) bool {
	return other != nil && c.group != "" && c.group == other.group && c.v6 != other.v6
}

// Keep the active address and its other family near the front of the
// bounded probe queue. On startup randomize endpoints, not individual IPs.
func orderProbes(nodes []*candidate, current, dead *candidate) {
	rand.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
	// Start one pair per endpoint before probing additional addresses of
	// the same family. A large RRset should not consume the whole round.
	type group struct {
		first int
		count [2]int
	}
	groups := make(map[string]*group)
	for i, c := range nodes {
		c.order = i
		if c.group != "" {
			g := groups[c.group]
			if g == nil {
				g = &group{first: i}
				groups[c.group] = g
			}
			family := 0
			if c.v6 {
				family = 1
			}
			c.order = g.first + len(nodes)*g.count[family]
			g.count[family]++
		}
		switch {
		case current != nil && c.raw == current.raw:
			c.order = -3
		case c.alternate(dead), c.alternate(current):
			c.order = -2
		case dead != nil && c.raw == dead.raw:
			c.order = len(nodes) * len(nodes)
		}
	}
	slices.SortStableFunc(nodes, func(a, b *candidate) int { return cmp.Compare(a.order, b.order) })
}

type probeResult struct {
	*candidate
	err     error
	elapsed time.Duration
}

// Apply the small IPv6 preference only to peers of the fastest eligible
// IPv4 address. Comparing with a fixed winner keeps sorting transitive.
const ipv6Margin = 10 * time.Millisecond

func bestProbe(results []probeResult, priority map[string]int, failed *candidate) probeResult {
	rank := func(c *candidate) int {
		if failed != nil && c.raw == failed.raw {
			return 2
		}
		if c.alternate(failed) {
			return 0
		}
		return 1
	}
	best := slices.MinFunc(results, func(a, b probeResult) int {
		return cmp.Or(cmp.Compare(rank(a.candidate), rank(b.candidate)),
			cmp.Compare(priority[a.key], priority[b.key]), cmp.Compare(a.elapsed, b.elapsed))
	})
	if best.v6 || best.group == "" {
		return best
	}
	winner := best
	for _, r := range results {
		if !r.alternate(best.candidate) || rank(r.candidate) != rank(best.candidate) || priority[r.key] != priority[best.key] {
			continue
		}
		if r.elapsed <= best.elapsed+ipv6Margin && (!winner.v6 || r.elapsed < winner.elapsed) {
			winner = r
		}
	}
	return winner
}
