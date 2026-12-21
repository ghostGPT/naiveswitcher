package subscription

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/redact"
)

func Subscription(subscribeURL string) ([]string, error) {
	const maxSubscriptionBytes = 16 << 20
	var hostUrls []string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

// ProbeNode measures the real proxy path: TLS to the node, an authenticated
// CONNECT, and a small HTTPS request through it. Fetching a path from the node
// directly only reaches its probe-resistance cover site, which says nothing
// about whether this account can proxy through the node.
var ProbeNode = func(ctx context.Context, node *url.URL) error {
	transport := probeTransport()
	transport.Proxy = http.ProxyURL(node)
	transport.DisableKeepAlives = true
	// Go speaks HTTP/1.1 CONNECT; never negotiate h2 with the node.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	tlsConfig := transport.TLSClientConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	}
	tlsConfig = tlsConfig.Clone()
	tlsConfig.NextProtos = []string{"http/1.1"}
	transport.TLSClientConfig = tlsConfig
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
	return fastest(hostUrls, serverPriority, deadServer, "")
}

// FastestWithCurrent requires a meaningful improvement before disrupting sessions.
func FastestWithCurrent(hostUrls []string, serverPriority map[string]int, current string) (string, error) {
	return fastest(hostUrls, serverPriority, "", current)
}

func worthSwitching(current, candidate time.Duration) bool {
	return current-candidate >= 50*time.Millisecond && candidate <= current*4/5
}

const maxConcurrentProbes = 16

func fastest(hostUrls []string, serverPriority map[string]int, deadServer, current string) (string, error) {
	type result struct {
		node    *url.URL
		err     error
		elapsed time.Duration
	}
	// Probe the complete proxy URL. The transport resolves it using the configured DNS.
	seen := make(map[string]bool)
	hosts := make(map[string]bool)
	var nodes []*url.URL
	for _, raw := range hostUrls {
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

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	results := make(chan result, maxConcurrentProbes)
	probe := ProbeNode
	var successes []result
	var currentLatency time.Duration
	var currentHealthy bool
	var running int
	for len(nodes) > 0 || running > 0 {
		for running < maxConcurrentProbes && len(nodes) > 0 && ctx.Err() == nil {
			u := nodes[0]
			nodes = nodes[1:]
			running++
			wg.Go(func() {
				start := time.Now()
				err := probe(ctx, u)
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
	if len(successes) == 0 {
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
