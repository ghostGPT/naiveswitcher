package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	proping "github.com/prometheus-community/pro-bing"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
	"naiveswitcher/util"
)

func handleBenchmark(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		// Snapshots never launch a probe, resolve a hostname, or change the pool.
	case http.MethodPost:
		if !requireJSON(w, r) {
			return
		}
		current, servers := state.Servers()
		if len(servers) == 0 {
			writeJSONError(w, "节点列表为空，请先刷新订阅", http.StatusConflict)
			return
		}
		state.ServerDownPriorityMutex.RLock()
		priority := maps.Clone(state.ServerDownPriority)
		state.ServerDownPriorityMutex.RUnlock()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if state.AppContext != nil {
			stop := context.AfterFunc(state.AppContext, cancel)
			defer stop()
		}
		_, err := subscription.MeasureWithPolicy(ctx, &state.Probes, servers, priority, "", current, "preview", state.Settings().NodePolicy)
		switch {
		case errors.Is(err, subscription.ErrProbeBusy):
			writeJSONError(w, "已有测试正在进行", http.StatusConflict)
			return
		case errors.Is(err, context.Canceled):
			writeJSONError(w, "测试已中止，请稍后重试", http.StatusConflict)
			return
		}
		// A completed round with no successful nodes is still a useful report.
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSONSuccess(w, state.Probes.Snapshot())
}

// Keep the peer label from the original URL. Looking up a pin and then
// formatting only its IP loses the node identity and all sibling aliases.
func handleSubscription(state *types.GlobalState, config *config.Config, w http.ResponseWriter, r *http.Request) {
	if err := subscription.RefreshPool(r.Context(), state, config.SubscribeURL); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintln(w, redact.Text(err.Error()))
	}
	_, servers := state.Servers()
	fmt.Fprintf(w, "%d servers in pool\n", len(servers))
	hosts := util.BatchLookupURLsIP(r.Context(), servers)
	for _, raw := range servers {
		u, err := url.Parse(raw)
		if err == nil {
			fmt.Fprintf(w, "%s: %v\n", redact.Server(raw), hosts[u.Hostname()].IPs)
		}
	}
	fmt.Fprint(w, "\n\n\n")
	for _, ip := range slices.Sorted(maps.Keys(util.UniqueIPs(hosts))) {
		fmt.Fprintln(w, ip)
	}
}

type pingStats struct {
	Status   string  `json:"status"`
	Received int     `json:"received"`
	Sent     int     `json:"sent"`
	MS       float64 `json:"ms"`
}
type pingRow struct {
	serverView
	pingStats
}

type pingReport struct {
	At   time.Time `json:"at"`
	Rows []pingRow `json:"rows"`
}

// Both the text export and the console publish to the same in-memory slot.
// Readers see the previous complete round until the replacement is ready.
type pingHistory struct {
	last atomic.Pointer[pingReport]
}

func (p *pingHistory) run(ctx context.Context, state *types.GlobalState) *pingReport {
	rows := pingNodes(ctx, state)
	report := &pingReport{At: time.Now(), Rows: rows}
	if ctx.Err() == nil && len(rows) != 0 {
		p.last.Store(report)
	}
	return report
}

func (p *pingHistory) serveAPI(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		writeJSONSuccess(w, p.last.Load())
	case http.MethodPost:
		if !requireJSON(w, r) {
			return
		}
		report := p.run(r.Context(), state)
		if r.URL.Query().Get("format") == "report" {
			writeJSONSuccess(w, report)
		} else {
			writeJSONSuccess(w, report.Rows)
		}
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func pingNodes(parent context.Context, state *types.GlobalState) []pingRow {
	_, servers := state.Servers()
	hosts := util.BatchLookupURLsIP(parent, servers)
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	results := make(map[string]*pingStats)
ping:
	for ip := range util.UniqueIPs(hosts) {
		select {
		case <-ctx.Done():
			break ping
		case slots <- struct{}{}:
		}
		result := new(pingStats)
		results[ip] = result
		wg.Go(func() {
			defer func() { <-slots }()
			p := proping.New(ip)
			p.Count = 3
			p.Timeout = 3 * time.Second
			err := p.RunWithContext(ctx)
			stats := p.Statistics()
			result.Received = stats.PacketsRecv
			result.Sent = stats.PacketsSent
			switch {
			case stats.PacketsRecv > 0:
				result.Status = "ok"
				result.MS = float64(stats.AvgRtt.Microseconds()) / 1000
			case err != nil && ctx.Err() == nil:
				result.Status = "failed"
			default:
				result.Status = "timeout"
			}
		})
	}
	wg.Wait()
	rows := make([]pingRow, 0, len(servers))
	for _, raw := range servers {
		view := newServerView(raw)
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		ips := hosts[u.Hostname()].IPs
		if len(ips) == 0 {
			rows = append(rows, pingRow{view, pingStats{Status: "unresolved"}})
		}
		for _, ip := range ips {
			row := pingRow{view, pingStats{Status: "skipped"}}
			if view.Family == "domain" {
				row.Family = "IPv6"
				if addr, err := netip.ParseAddr(ip); err == nil && addr.Unmap().Is4() {
					row.Family = "IPv4"
				}
				row.Name += " · " + row.Family + " #" + redact.ServerID(ip)[:6]
			}
			if stats := results[ip]; stats != nil {
				row.pingStats = *stats
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func (p *pingHistory) serveText(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	for _, row := range p.run(r.Context(), state).Rows {
		if row.Status == "ok" {
			fmt.Fprintf(w, "%s, avg: %v, err: <nil>\n", row.Name, time.Duration(row.MS*float64(time.Millisecond)))
		} else {
			fmt.Fprintf(w, "%s, avg: --, err: %s\n", row.Name, row.Status)
		}
	}
}
