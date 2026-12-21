package main

import (
	"context"
	"flag"
	"net"
	"net/http"
	"strings"
	"time"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/internal/updater"
	"naiveswitcher/pkg/api"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/naive"
	"naiveswitcher/pkg/proxy"
	"naiveswitcher/pkg/redact"
	"naiveswitcher/pkg/subscription"
	"naiveswitcher/pkg/switcher"
)

const (
	dnsResolverProto     = "udp" // Protocol to use for the DNS resolver
	dnsResolverTimeoutMs = 5000  // Timeout (ms) for the DNS resolver (optional)
)

var (
	version string = "888.888.888"
	cfg            = config.NewConfig(version)
)

func init() {
	dialer := &net.Dialer{
		Resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := net.Dialer{
					Timeout: time.Duration(dnsResolverTimeoutMs) * time.Millisecond,
				}
				return d.DialContext(ctx, dnsResolverProto, cfg.DNSResolverIP)
			},
		},
	}
	dialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}
	http.DefaultTransport.(*http.Transport).DialContext = dialContext
}

func main() {
	// 创建应用程序上下文
	ctxWithCancel, gracefulShutdown := context.WithCancel(context.Background())
	ctx, stop := setupSignalHandler(ctxWithCancel)
	defer stop()

	state := &types.GlobalState{
		ServerDownPriority: make(map[string]int),
		AppContext:         ctx, // 设置应用程序上下文
		StartTime:          time.Now().Unix(),
	}

	// 解析命令行参数
	flag.BoolVar(&common.Debug, "d", false, "Debug mode")
	if cfg.ParseFlags() {
		return // 显示版本后退出
	}

	redact.RegisterSecret(cfg.SubscribeURL, "<订阅链接>")
	redact.RegisterSecret(strings.Replace(cfg.SubscribeURL, "http2://", "https://", 1), "<订阅链接>")
	common.Init()
	if err := naive.Init(); err != nil {
		panic(err)
	}

	// 验证配置
	if err := cfg.Validate(); err != nil {
		println(err.Error())
		return
	}
	common.NaiveConcurrency = cfg.NaiveConcurrency

	// 尝试加载持久化状态
	ps, err := types.LoadPersistedState(common.BasePath)
	if err != nil {
		log.DebugF("Load persisted state error: %v\n", err)
	} else {
		state.AutoSwitchMutex.Lock()
		state.AutoSwitchPaused = ps.AutoSwitchPaused
		state.LockedServer = ps.LockedServer
		state.AutoSwitchMutex.Unlock()
		redact.Register(ps.LockedServer)
	}

	// 初始化服务器列表
	if cfg.BootstrapNode != "" {
		state.SetServers([]string{cfg.BootstrapNode})
	}

	state.AutoSwitchMutex.RLock()
	paused := state.AutoSwitchPaused
	locked := state.LockedServer
	state.AutoSwitchMutex.RUnlock()

	if paused && locked != "" {
		if hostUrls, subErr := subscription.SubscriptionContext(ctx, cfg.SubscribeURL); subErr == nil {
			state.SetServers(hostUrls)
		} else {
			log.DebugF("Error updating subscription: %v\n", subErr)
		}
		if restartErr := switcher.RestartNaive(state, locked); restartErr != nil {
			log.DebugF("Locked start error: %v\n", restartErr)
		} else {
			state.SetCurrentServer(locked)
		}
	} else {
		_, servers := state.Servers()
		servers, err = switcher.HandleSwitch(state, cfg, servers, "")
		if err != nil {
			log.DebugF("Bootstrap error: %v (will auto retry)\n", err)
		} else {
			state.SetServers(servers)
		}
	}

	if ctx.Err() != nil && state.NaiveCmd == nil {
		return
	}
	// 启动统一 SOCKS5 TCP/UDP 入口
	l, err := net.Listen("tcp", cfg.ListenPort)
	if err != nil {
		panic(err)
	}

	// Note: service.DebugF has been replaced by log.DebugF throughout the codebase
	// This line is removed to avoid import cycle

	doSwitch := make(chan types.SwitchRequest, 100)
	doCheckUpdate := make(chan struct{}, 10)

	switchDone := make(chan struct{})
	go func() {
		defer close(switchDone)
		switcher.Switcher(state, cfg, doSwitch)
	}()
	go switcher.MonitorProcess(state, doSwitch)

	go updater.Updater(state, cfg, gracefulShutdown, doCheckUpdate)

	doCheckUpdate <- struct{}{}

	go autoSwitchLoop(ctx, state, time.Duration(cfg.AutoSwitchDuration)*time.Minute, doSwitch, doCheckUpdate)

	go proxy.ServeTCP(state, l, doSwitch)

	go api.ServeWeb(state, cfg, doSwitch, doCheckUpdate)

	<-ctx.Done()
	println("Shutting down")

	// 1. 先触发 gracefulShutdown 取消所有子 context
	gracefulShutdown()

	// 停止接收连接；通道由发送方使用，不能在这里关闭
	l.Close()
	// Wait for canceled probe processes to be reaped before exiting.
	<-switchDone

	// 最后安全地停止 naive 进程
	state.NaiveCmdLock.Lock()
	defer state.NaiveCmdLock.Unlock()

	if state.NaiveCmd != nil {
		// 先取消 context
		if state.NaiveCmdCancel != nil {
			state.NaiveCmdCancel()
			state.NaiveCmdCancel = nil
		}

		// 尝试优雅终止进程
		if state.NaiveCmd.Process != nil {
			pid := state.NaiveCmd.Process.Pid
			println("Terminating naive process (PID:", pid, ")")
			naive.KillProcessGroup(state, pid)
		}

		state.NaiveCmd = nil
	}

	println("Shutdown complete")
}

func autoSwitchLoop(ctx context.Context, state *types.GlobalState, interval time.Duration, doSwitch chan<- types.SwitchRequest, doCheckUpdate chan<- struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		state.AutoSwitchMutex.RLock()
		paused := state.AutoSwitchPaused
		state.AutoSwitchMutex.RUnlock()
		if paused {
			continue
		}
		state.QueueAutoSwitch(doSwitch, types.SwitchRequest{Type: "auto", Generation: state.Generation()})
		select {
		case doCheckUpdate <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}
}
