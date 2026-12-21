package subscription

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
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
		if i := strings.IndexAny(encoded, "?#"); i >= 0 {
			encoded = encoded[:i]
		}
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
	type result struct {
		node    *url.URL
		err     error
		elapsed time.Duration
	}
	ctx, cancel := context.WithTimeout(parent, roundTimeout)
	deadline, _ := ctx.Deadline()
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	// Different accounts or ports can share a hostname.
	seen := make(map[string]bool)
	hosts := make(map[string]bool)
	var nodes []*url.URL
	for _, raw := range hostUrls {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if seen[raw] {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		seen[raw] = true
		hosts[u.Host] = true
		nodes = append(nodes, u)
		if raw == current {
			nodes[0], nodes[len(nodes)-1] = u, nodes[0]
		}
	}
	if len(nodes) == 0 {
		return "", errors.New("no hosts")
	}

	// A slow prefix must not starve later entries on every bounded round.
	candidates := nodes
	if seen[current] {
		candidates = nodes[1:]
	}
	rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })

	results := make(chan result, maxConcurrentProbes)
	probe := ProbeNode
	var successes []result
	var currentLatency time.Duration
	var currentHealthy bool
	var running int
	for len(nodes) > 0 || running > 0 {
		// A node timer may fire just before the round timer with the same deadline.
		for running < maxConcurrentProbes && len(nodes) > 0 && ctx.Err() == nil && time.Now().Before(deadline) {
			u := nodes[0]
			nodes = nodes[1:]
			running++
			wg.Go(func() {
				nodeCtx, stop := context.WithTimeout(ctx, nodeProbeTimeout)
				defer stop()
				start := time.Now()
				err := probe(nodeCtx, u)
				if err == nil {
					err = nodeCtx.Err()
				}
				results <- result{u, err, time.Since(start)}
			})
		}
		if running == 0 {
			break
		}
		res := <-results
		running--
		if res.err != nil {
			log.DebugF("check activity failed, host: %s, error: %v\n", redact.Server(res.node.String()), res.err)
			continue
		}
		successes = append(successes, res)
		if res.node.String() == current {
			currentLatency, currentHealthy = res.elapsed, true
		}
		if current == "" && len(successes) >= 3 {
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
	slices.SortFunc(successes, func(a, b result) int {
		if (a.node.String() == deadServer) != (b.node.String() == deadServer) {
			if a.node.String() == deadServer {
				return 1
			}
			return -1
		}
		if priority := cmp.Compare(serverPriority[a.node.Host], serverPriority[b.node.Host]); priority != 0 {
			return priority
		}
		return cmp.Compare(a.elapsed, b.elapsed)
	})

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
	if currentHealthy && !worthSwitching(currentLatency, successes[0].elapsed) {
		return current, nil
	}
	return successes[0].node.String(), nil
}
