package subscription

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/naive"
	"naiveswitcher/pkg/redact"
)

func Subscription(subscribeURL string) ([]string, error) {
	return SubscriptionContext(context.Background(), subscribeURL)
}

func SubscriptionContext(parent context.Context, subscribeURL string) ([]string, error) {
	const maxSubscriptionBytes = 16 << 20
	var hostUrls []string
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	subscribeURL = strings.Replace(subscribeURL, "http2://", "https://", 1)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, subscribeURL, nil)
	if err != nil {
		return nil, errors.New("invalid subscription URL")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.New("subscription request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("subscription returned HTTP %d", resp.StatusCode)
	}
	limited := &io.LimitedReader{R: resp.Body, N: maxSubscriptionBytes + 1}
	scanner := bufio.NewScanner(base64.NewDecoder(base64.StdEncoding, limited))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		scheme, encoded, ok := strings.Cut(line, "://")
		if !ok || (scheme != "http2" && scheme != "https") {
			return nil, errors.New("invalid subscription entry")
		}
		// Standard base64 can contain '/', so split off metadata before parsing the decoded authority.
		encoded, _, _ = strings.Cut(encoded, "#")
		encoded, metadata, _ := strings.Cut(encoded, "?")
		peer := (&url.URL{RawQuery: metadata}).Query().Get("peer")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, errors.New("invalid subscription encoding")
		}
		node := "https://" + string(decoded)
		u, err := url.Parse(node)
		if err != nil || u.Hostname() == "" || strings.ContainsAny(string(decoded), "/?#") || strings.HasSuffix(u.Host, ":") {
			return nil, errors.New("invalid subscription node")
		}
		if u.Port() != "" {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return nil, errors.New("invalid subscription port")
			}
		}
		if strings.Contains(u.Hostname(), ":") || strings.HasPrefix(u.Host, "[") {
			ip, err := netip.ParseAddr(u.Hostname())
			if err != nil || !ip.Is6() || ip.Zone() != "" || !strings.HasPrefix(u.Host, "[") {
				return nil, errors.New("invalid IPv6 subscription endpoint")
			}
		}
		node, err = naive.WithPeer(u, peer)
		if err != nil {
			return nil, err
		}
		hostUrls = append(hostUrls, node)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if limited.N == 0 {
		return nil, fmt.Errorf("subscription exceeds %d bytes", maxSubscriptionBytes)
	}
	if len(hostUrls) == 0 {
		return nil, errors.New("empty subscription")
	}
	// Register before any probe can log these hosts.
	redact.Register(hostUrls...)

	return hostUrls, nil
}

// ProbeTarget answers 204 to the request tunnelled through each node.
var ProbeTarget = "https://www.gstatic.com/generate_204"

// probeTransport is replaceable so tests can trust local certificates.
var probeTransport = func() *http.Transport {
	return http.DefaultTransport.(*http.Transport).Clone()
}

// Let the installed NaiveProxy handle all node-facing connections. Go only
// sends the target request over the isolated loopback SOCKS endpoint.
var ProbeNode = func(ctx context.Context, node *url.URL) error {
	return naive.WithProbe(ctx, node.String(), requestProbe)
}

// ProbeSOCKS checks an existing Naive process without starting a new client.
func ProbeSOCKS(ctx context.Context, address string) error {
	return requestProbe(ctx, &url.URL{Scheme: "socks5", Host: address})
}

func requestProbe(ctx context.Context, socks *url.URL) error {
	transport := probeTransport()
	transport.Proxy = http.ProxyURL(socks)
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ProbeTarget, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("probe through node returned status %d", resp.StatusCode)
	}
	return nil
}

func Fastest(hostUrls []string, serverPriority map[string]int, deadServer string) (string, error) {
	return FastestContext(context.Background(), hostUrls, serverPriority, deadServer, "")
}

// FastestWithCurrent requires a meaningful improvement before disrupting sessions.
func FastestWithCurrent(hostUrls []string, serverPriority map[string]int, current string) (string, error) {
	return FastestContext(context.Background(), hostUrls, serverPriority, "", current)
}

func worthSwitching(current, candidate time.Duration) bool {
	return current-candidate >= 50*time.Millisecond && candidate <= current*4/5
}

const (
	maxConcurrentProbes = 3
	nodeProbeTimeout    = 5 * time.Second
	roundTimeout        = 20 * time.Second
)

// FastestContext probes the current node first on periodic checks. Recovery
// can finish as soon as three healthy candidates have responded.
func FastestContext(parent context.Context, hostUrls []string, serverPriority map[string]int, deadServer, current string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, roundTimeout)
	deadline, _ := ctx.Deadline()
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	// Different accounts or ports can share a hostname.
	seen := make(map[string]bool)
	hosts := make(map[string]bool)
	var nodes []*candidate
	for _, raw := range hostUrls {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if seen[raw] {
			continue
		}
		c := parseCandidate(raw)
		if c == nil {
			continue
		}
		seen[raw] = true
		hosts[c.key] = true
		nodes = append(nodes, c)
	}
	if len(nodes) == 0 {
		return "", errors.New("no hosts")
	}
	active, failed := parseCandidate(current), parseCandidate(deadServer)
	orderProbes(nodes, active, failed)
	results := make(chan probeResult, maxConcurrentProbes)
	probe := ProbeNode
	var successes []probeResult
	var currentLatency time.Duration
	var currentHealthy bool
	var running, pendingAlternates int
	for len(nodes) > 0 || running > 0 {
		// A node timer may fire just before the round timer with the same deadline.
		for running < maxConcurrentProbes && len(nodes) > 0 && ctx.Err() == nil && time.Now().Before(deadline) {
			u := nodes[0]
			if current == "" && len(successes) >= 3 && !u.alternate(failed) {
				break
			}
			if u.alternate(failed) {
				pendingAlternates++
			}
			nodes = nodes[1:]
			running++
			wg.Go(func() {
				nodeCtx, stop := context.WithTimeout(ctx, nodeProbeTimeout)
				defer stop()
				start := time.Now()
				err := probe(nodeCtx, u.node)
				if err == nil {
					err = nodeCtx.Err()
				}
				results <- probeResult{u, err, time.Since(start)}
			})
		}
		if running == 0 {
			break
		}
		res := <-results
		running--
		if res.alternate(failed) {
			pendingAlternates--
		}
		if res.err != nil {
			log.DebugF("check activity failed, host: %s, error: %v\n", redact.Server(res.raw), res.err)
			continue
		}
		successes = append(successes, res)
		if res.raw == current {
			currentLatency, currentHealthy = res.elapsed, true
		}
		// Do not let unrelated fast probes cancel an in-flight alternate.
		if res.alternate(failed) || current == "" && len(successes) >= 3 && pendingAlternates == 0 {
			break
		}
	}
	if err := parent.Err(); err != nil {
		return "", err
	}
	if len(successes) == 0 {
		if !time.Now().Before(deadline) {
			return "", context.DeadlineExceeded
		}
		return "", errors.New("no valid hosts found")
	}
	if !currentHealthy && failed == nil {
		failed = active
	}
	best := bestProbe(successes, serverPriority, failed)

	var minCount int
	for k, v := range serverPriority {
		if !hosts[k] {
			delete(serverPriority, k)
			continue
		}
		if minCount == 0 || v < minCount {
			minCount = v
		}
	}
	if minCount > 100 {
		for k, v := range serverPriority {
			if v <= minCount {
				delete(serverPriority, k)
			} else {
				serverPriority[k] -= minCount
			}
		}
	}
	if currentHealthy && !worthSwitching(currentLatency, best.elapsed) {
		return current, nil
	}
	return best.raw, nil
}
