package api

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"time"

	proping "github.com/prometheus-community/pro-bing"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/internal/updater"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
	"naiveswitcher/util"
)

//go:embed static/*
var embeddedFiles embed.FS

// ServeWeb 启动 Web 管理界面
func ServeWeb(state *types.GlobalState, config *config.Config, doSwitch chan<- types.SwitchRequest, doCheckUpdate chan<- struct{}) {
	// API 端点
	http.HandleFunc("/api/switch", func(w http.ResponseWriter, r *http.Request) {
		handleSwitchAPI(state, w, r, doSwitch)
	})

	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		handleStatusAPI(state, config, w, r)
	})

	http.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		handleLogsAPI(w, r)
	})

	http.HandleFunc("/api/auto-switch", func(w http.ResponseWriter, r *http.Request) {
		handleAutoSwitchAPI(state, w, r)
	})

	http.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		handleUpdateAPI(doCheckUpdate, w, r)
	})

	http.HandleFunc("/api/naive-update", func(w http.ResponseWriter, r *http.Request) {
		handleNaiveUpdateAPI(state, w, r, updater.UpgradeNaive)
	})

	// 保留原有的 /s 和 /p 端点
	http.HandleFunc("/s", func(w http.ResponseWriter, r *http.Request) {
		handleSubscription(state, config, w, r)
	})

	http.HandleFunc("/p", func(w http.ResponseWriter, r *http.Request) {
		handlePing(state, w, r)
	})

	// 静态文件服务 - 提供所有前端文件（HTML, CSS, JS）
	// 必须放在最后，这样 API 路由才能优先匹配
	// 创建子文件系统，移除 "static" 前缀
	webFS, err := fs.Sub(embeddedFiles, "static")
	if err != nil {
		panic("Failed to create sub filesystem: " + err.Error())
	}
	http.Handle("/", http.FileServer(http.FS(webFS)))

	http.ListenAndServe(config.WebPort, nil)
}

func handleSubscription(state *types.GlobalState, config *config.Config, w http.ResponseWriter, r *http.Request) {
	newHostUrls, err := subscription.SubscriptionContext(r.Context(), config.SubscribeURL)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(redact.Text(err.Error()) + "\n"))
	} else {
		state.SetServers(newHostUrls)
	}
	_, servers := state.Servers()
	w.Write([]byte(fmt.Sprintf("%d servers in pool\n", len(servers))))
	hostIps := util.BatchLookupURLsIP(r.Context(), servers)

	for host, ips := range hostIps {
		w.Write([]byte(fmt.Sprintf("%s: %+v\n", redact.Host(host), ips.IPs)))
	}

	w.Write([]byte("\n\n\n"))

	uniqueIPs := util.UniqueIPs(hostIps)
	for ip := range uniqueIPs {
		w.Write([]byte(fmt.Sprintf("%s\n", ip)))
	}
}

func handlePing(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	_, servers := state.Servers()
	hostIps := util.BatchLookupURLsIP(r.Context(), servers)
	uniqueIps := util.UniqueIPs(hostIps)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var sb strings.Builder
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
ping:
	for ip, hosts := range uniqueIps {
		select {
		case <-ctx.Done():
			break ping
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			p := proping.New(ip)
			p.Count = 3
			p.Timeout = 3 * time.Second
			pingErr := p.RunWithContext(ctx)
			avg := p.Statistics().AvgRtt
			mu.Lock()
			fmt.Fprintf(&sb, "%s, avg: %v, err: %v\n", redact.Host(hosts[0]), avg, pingErr)
			mu.Unlock()
		})
	}
	wg.Wait()
	w.Write([]byte(sb.String()))
}

// API 处理函数

// handleSwitchAPI 处理服务器切换 API
func handleSwitchAPI(state *types.GlobalState, w http.ResponseWriter, r *http.Request, doSwitch chan<- types.SwitchRequest) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}

	var req struct {
		Type     string `json:"type"`      // "auto", "avoid", "select"
		TargetID string `json:"target_id"` // for "select" type
		AvoidID  string `json:"avoid_id"`  // for "avoid" type
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	switchReq := types.SwitchRequest{Type: req.Type}
	switch req.Type {
	case "auto":
	case "avoid":
		current := state.CurrentServer()
		if req.AvoidID == "" || current == "" || redact.ServerID(current) != req.AvoidID {
			writeJSONError(w, "Invalid avoid server", http.StatusBadRequest)
			return
		}
		switchReq.AvoidServer = current
	case "select":
		target := findServer(state, req.TargetID)
		if target == "" {
			writeJSONError(w, "Invalid target server", http.StatusBadRequest)
			return
		}
		switchReq.TargetServer = target
	default:
		writeJSONError(w, "Invalid switch type", http.StatusBadRequest)
		return
	}
	switchReq.Result = make(chan error, 1)

	select {
	case doSwitch <- switchReq:
	case <-r.Context().Done():
		return
	}
	select {
	case err := <-switchReq.Result:
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusConflict)
			return
		}
	case <-r.Context().Done():
		return
	}

	writeJSONSuccess(w, map[string]interface{}{
		"message": "Switch request sent",
		"type":    req.Type,
	})
}

// handleStatusAPI 返回当前状态的 JSON
func handleStatusAPI(state *types.GlobalState, config *config.Config, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	state.AutoSwitchMutex.RLock()
	paused := state.AutoSwitchPaused
	state.AutoSwitchMutex.RUnlock()

	uptime := formatUptime(time.Since(time.Unix(state.StartTime, 0)))

	// 复制 ServerDownPriority map 需要加锁
	state.ServerDownPriorityMutex.RLock()
	downStatsCopy := make(map[string]int, len(state.ServerDownPriority))
	for host, v := range state.ServerDownPriority {
		downStatsCopy[redact.Server("https://"+host)] += v
	}
	state.ServerDownPriorityMutex.RUnlock()

	// runtime/metrics 避免每次状态请求都触发 ReadMemStats 的全局统计停顿。
	memorySamples := [...]metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
	}
	metrics.Read(memorySamples[:])
	memoryTotal := memorySamples[0].Value.Uint64()
	memoryAlloc := memorySamples[1].Value.Uint64()

	current, servers := state.Servers()
	available := make([]serverView, 0, len(servers))
	for _, server := range servers {
		available = append(available, newServerView(server))
	}
	currentID := ""
	if current != "" {
		currentID = redact.ServerID(current)
	}
	naiveLatest, naiveReleaseURL := state.NaiveUpdate()
	naiveUpdating, naiveUpdateErr := state.NaiveUpgradeStatus()
	data := map[string]interface{}{
		"naive_latest_version": naiveLatest,
		"naive_release_url":    naiveReleaseURL,
		"naive_updating":       naiveUpdating,
		"naive_update_error":   redact.Text(naiveUpdateErr),
		"current_server":       redact.Server(current),
		"current_server_id":    currentID,
		"error_count":          state.RecentFailureCount(time.Now()),
		"down_stats":           downStatsCopy,
		"naive_version":        common.GetNaive(),
		"switcher_version":     config.Version,
		"auto_switch_paused":   paused,
		"available_servers":    available,
		"uptime":               uptime,
		"start_time":           state.StartTime,
		"goroutine_count":      runtime.NumGoroutine(),
		"memory_usage_mb":      fmt.Sprintf("%.2f", float64(memoryTotal)/1024/1024),
		"memory_alloc_mb":      fmt.Sprintf("%.2f", float64(memoryAlloc)/1024/1024),
	}

	writeJSONSuccess(w, data)
}

// handleLogsAPI 返回日志
func handleLogsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	log.WriteLog(w)
}

// handleAutoSwitchAPI 处理自动切换的暂停/恢复
func handleAutoSwitchAPI(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}

	var req struct {
		Action string `json:"action"` // "pause" or "resume"
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	state.AutoSwitchMutex.Lock()
	switch req.Action {
	case "pause":
		state.AutoSwitchPaused = true
		if state.CurrentServer() != "" {
			state.LockedServer = state.CurrentServer()
		}
	case "resume":
		state.AutoSwitchPaused = false
		state.LockedServer = ""
	default:
		state.AutoSwitchMutex.Unlock()
		writeJSONError(w, "Invalid action. Use 'pause' or 'resume'", http.StatusBadRequest)
		return
	}
	paused := state.AutoSwitchPaused
	ps := types.PersistedState{
		AutoSwitchPaused: state.AutoSwitchPaused,
		LockedServer:     state.LockedServer,
	}
	state.AutoSwitchMutex.Unlock()

	if err := types.SavePersistedState(common.BasePath, ps); err != nil {
		log.DebugF("Save persisted state error: %v\n", err)
	}

	writeJSONSuccess(w, map[string]interface{}{
		"message": "Auto switch " + req.Action + "d",
		"paused":  paused,
	})
}

// handleUpdateAPI 触发更新检查
func handleUpdateAPI(doCheckUpdate chan<- struct{}, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}

	select {
	case doCheckUpdate <- struct{}{}:
	default: // A request is already queued.
	}

	writeJSONSuccess(w, map[string]interface{}{
		"message": "Update check triggered",
	})
}

// handleNaiveUpdateAPI starts a manual naiveproxy upgrade in the background;
// the console follows progress through /api/status.
func handleNaiveUpdateAPI(state *types.GlobalState, w http.ResponseWriter, r *http.Request, upgrade func(context.Context, *types.GlobalState) (string, error)) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	if !state.BeginNaiveUpgrade() {
		writeJSONError(w, "Naive update already in progress", http.StatusConflict)
		return
	}
	parent := state.AppContext
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
		defer cancel()
		tag, err := upgrade(ctx, state)
		if err != nil {
			log.DebugF("Naive update failed: %v\n", err)
		} else {
			log.DebugF("Naive updated to %s\n", tag)
		}
		state.FinishNaiveUpgrade(err)
	}()
	writeJSONSuccess(w, map[string]interface{}{"message": "Naive update started"})
}

// 辅助函数

// serverView is all the console needs: node URLs carry account credentials
// and the console is reachable from the LAN without authentication.
type serverView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func newServerView(server string) serverView {
	return serverView{ID: redact.ServerID(server), Name: redact.Server(server)}
}

func findServer(state *types.GlobalState, id string) string {
	if id == "" {
		return ""
	}
	_, servers := state.Servers()
	for _, server := range servers {
		if redact.ServerID(server) == id {
			return server
		}
	}
	return ""
}

// requireJSON blocks cross-site form and no-cors posts: browsers must send a
// CORS preflight for application/json, which this server never approves.
func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSONError(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// formatUptime 格式化运行时长
func formatUptime(d time.Duration) string {
	days := int(d.Hours() / 24)
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	seconds := int(d.Seconds()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm %ds", days, hours, minutes, seconds)
	} else if hours > 0 {
		return fmt.Sprintf("%dh %dm %ds", hours, minutes, seconds)
	} else if minutes > 0 {
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	}
	return fmt.Sprintf("%ds", seconds)
}

// writeJSONSuccess 写入成功的 JSON 响应
func writeJSONSuccess(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"data":    data,
	})
}

// writeJSONError 写入错误的 JSON 响应
func writeJSONError(w http.ResponseWriter, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": false,
		"error":   message,
	})
}
