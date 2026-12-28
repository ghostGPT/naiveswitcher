package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"runtime"
	"runtime/metrics"
	"strings"
	"time"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/internal/updater"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
)

//go:embed static/*
var embeddedFiles embed.FS

// ServeWeb 启动 Web 管理界面
func ServeWeb(state *types.GlobalState, config *config.Config, doSwitch chan<- types.SwitchRequest, doCheckUpdate chan<- struct{}) {
	http.ListenAndServe(config.WebPort, webHandler(state, config, doSwitch, doCheckUpdate))
}

func webHandler(state *types.GlobalState, config *config.Config, doSwitch chan<- types.SwitchRequest, doCheckUpdate chan<- struct{}) http.Handler {
	mux := http.NewServeMux()
	// API 端点
	mux.HandleFunc("/api/switch", func(w http.ResponseWriter, r *http.Request) {
		handleSwitchAPI(state, w, r, doSwitch)
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		handleStatusAPI(state, config, w, r)
	})

	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		handleLogsAPI(w, r)
	})

	mux.HandleFunc("/api/auto-switch", func(w http.ResponseWriter, r *http.Request) {
		handleAutoSwitchAPI(state, w, r)
	})
	mux.HandleFunc("/api/auto-switch/nodes", func(w http.ResponseWriter, r *http.Request) {
		handleNodePolicy(state, w, r)
	})

	mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		handleUpdateAPI(doCheckUpdate, w, r)
	})

	mux.HandleFunc("/api/naive-update", func(w http.ResponseWriter, r *http.Request) {
		handleNaiveUpdateAPI(state, w, r, updater.UpgradeNaive)
	})

	mux.HandleFunc("/api/benchmark", func(w http.ResponseWriter, r *http.Request) {
		handleBenchmark(state, w, r)
	})
	var pings pingHistory
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		pings.serveAPI(state, w, r)
	})
	mux.HandleFunc("/api/subscription", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireJSON(w, r) {
			return
		}
		if err := subscription.RefreshPool(r.Context(), state, config.SubscribeURL); err != nil {
			writeJSONError(w, "刷新失败，已保留上次的节点列表", http.StatusBadGateway)
			return
		}
		writeJSONSuccess(w, nil)
	})

	webFS, err := fs.Sub(embeddedFiles, "static")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(webFS))
	page := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		view := r.Clone(r.Context())
		view.URL.Path = "/"
		static.ServeHTTP(w, view)
	}
	// HTML navigation is read-only. Keep the original plain-text endpoints
	// for scripts and explicit exports, without any automatic ping or refresh.
	for _, path := range []string{"/s", "/p", "/b"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Vary", "Accept")
			w.Header().Set("Cache-Control", "no-store")
			if path == "/b" || (strings.Contains(r.Header.Get("Accept"), "text/html") && r.URL.Query().Get("format") != "text") {
				page(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if path == "/s" {
				handleSubscription(state, config, w, r)
			} else {
				pings.serveText(state, w, r)
			}
		})
	}
	mux.Handle("/", static)
	return mux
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

	settings := state.Settings()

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
	type availableServer struct {
		serverView
		AutoSwitch bool `json:"auto_switch"`
	}
	available := make([]availableServer, 0, len(servers))
	for _, server := range servers {
		view := newServerView(server)
		available = append(available, availableServer{view, settings.NodePolicy.Enabled(view.ID)})
	}
	currentID := ""
	if current != "" {
		currentID = redact.ServerID(current)
	}
	naiveLatest, naiveReleaseURL := state.NaiveUpdate()
	naiveUpdating, naiveUpdateErr := state.NaiveUpgradeStatus()
	health := state.RecentHealth(time.Now())
	data := map[string]interface{}{
		"naive_latest_version": naiveLatest,
		"naive_release_url":    naiveReleaseURL,
		"naive_updating":       naiveUpdating,
		"naive_update_error":   redact.Text(naiveUpdateErr),
		"current_server":       redact.Server(current),
		"current_server_id":    currentID,
		"error_count":          health.Failures,
		"connection_health":    health,
		"down_stats":           downStatsCopy,
		"naive_version":        common.GetNaive(),
		"switcher_version":     config.Version,
		"auto_switch_paused":   settings.AutoSwitchPaused,
		"auto_switch_default":  !settings.NodePolicy.ManualByDefault,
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

	if req.Action != "pause" && req.Action != "resume" {
		writeJSONError(w, "Invalid action. Use 'pause' or 'resume'", http.StatusBadRequest)
		return
	}
	paused := req.Action == "pause"
	if err := state.UpdateSettings(common.BasePath, func(ps *types.PersistedState) error {
		ps.AutoSwitchPaused = paused
		if !paused {
			ps.LockedServer = ""
		} else if current := state.CurrentServer(); current != "" {
			ps.LockedServer = current
		}
		return nil
	}); err != nil {
		log.DebugF("Save persisted state error: %v\n", err)
		writeJSONError(w, "保存设置失败，请重试", http.StatusInternalServerError)
		return
	}

	writeJSONSuccess(w, map[string]interface{}{
		"message": "Auto switch " + req.Action + "d",
		"paused":  paused,
	})
}

func handleNodePolicy(state *types.GlobalState, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var req struct {
		ID             string `json:"id"`
		Enabled        *bool  `json:"enabled"`
		DefaultEnabled *bool  `json:"default_enabled"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil ||
		(req.DefaultEnabled == nil && (req.ID == "" || req.Enabled == nil)) ||
		(req.DefaultEnabled != nil && (req.ID != "" || req.Enabled != nil)) {
		writeJSONError(w, "无效的入口设置", http.StatusBadRequest)
		return
	}
	missing := errors.New("入口已变更，请刷新节点列表")
	last := errors.New("请至少保留一个自动切换入口，或在概览中暂停自动切换")
	err := state.UpdateSettings(common.BasePath, func(ps *types.PersistedState) error {
		_, servers := state.Servers()
		if req.DefaultEnabled != nil {
			// Changing the default must leave every visible checkbox intact.
			old := ps.NodePolicy
			if *req.DefaultEnabled != !old.ManualByDefault {
				ps.NodePolicy = types.NodePolicy{ManualByDefault: !*req.DefaultEnabled}
				for _, raw := range servers {
					id := redact.ServerID(raw)
					ps.NodePolicy.Set(id, old.Enabled(id))
				}
			}
			return nil
		}
		found, anyEnabled := false, false
		for _, raw := range servers {
			id := redact.ServerID(raw)
			if id == req.ID {
				found = true
				ps.NodePolicy.Set(id, *req.Enabled)
			}
			anyEnabled = anyEnabled || ps.NodePolicy.Enabled(id)
		}
		if !found {
			return missing
		}
		if !anyEnabled {
			return last
		}
		return nil
	})
	switch err {
	case missing, last:
		writeJSONError(w, err.Error(), http.StatusConflict)
	case nil:
		writeJSONSuccess(w, nil)
	default:
		log.DebugF("Save node policy error: %v\n", err)
		writeJSONError(w, "保存设置失败，请重试", http.StatusInternalServerError)
	}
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
	ID     string `json:"id"`
	Name   string `json:"name"`
	Family string `json:"family"`
}

func newServerView(server string) serverView {
	return serverView{ID: redact.ServerID(server), Name: redact.Server(server), Family: redact.Family(server)}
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
