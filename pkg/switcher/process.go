package switcher

import (
	"errors"
	"fmt"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/naive"
	"naiveswitcher/pkg/redact"
)

// StopNaive 安全地停止 naive 进程（需要外部已获取锁）
func stopNaiveUnsafe(state *types.GlobalState) {
	if state.NaiveCmd == nil {
		return
	}

	// 1. 先取消 context，触发进程优雅退出
	if state.NaiveCmdCancel != nil {
		state.NaiveCmdCancel()
		state.NaiveCmdCancel = nil
	}

	// 2. 如果进程还在运行，尝试终止
	if state.NaiveCmd.Process != nil {
		pid := state.NaiveCmd.Process.Pid
		naive.KillProcessGroup(state, pid)
	}

	state.NaiveCmd = nil
}

// StartNaive 安全地启动 naive 进程（需要外部已获取锁）
func startNaiveUnsafe(state *types.GlobalState, targetServer string) error {
	// 检查应用程序上下文是否已经取消
	select {
	case <-state.AppContext.Done():
		log.DebugF("Application is shutting down, not starting naive process\n")
		return state.AppContext.Err()
	default:
		// 继续启动进程
	}

	var err error
	state.NaiveCmd, state.NaiveCmdCancel, err = naive.NaiveCmd(state, targetServer)
	if err != nil {
		log.DebugF("Error creating naive command: %v\n", err)
		return err
	}
	if err := naive.StartProcess(state); err != nil {
		log.DebugF("Error starting naive: %v\n", err)
		// 如果启动失败，取消 context 释放资源
		if state.NaiveCmdCancel != nil {
			state.NaiveCmdCancel()
			state.NaiveCmdCancel = nil
		}
		state.NaiveCmd = nil
		return err
	}
	log.DebugF("Successfully started naive process (PID: %d) for server: %s\n", state.NaiveCmd.Process.Pid, redact.Server(targetServer))
	state.SetCurrentServer(targetServer)
	return nil
}

// RestartNaive 重启 naive 进程到指定服务器
func RestartNaive(state *types.GlobalState, targetServer string) error {
	state.NaiveCmdLock.Lock()
	defer state.NaiveCmdLock.Unlock()
	previous := state.CurrentServer()

	// 停止当前进程
	stopNaiveUnsafe(state)

	// 启动新进程
	if err := startNaiveUnsafe(state, targetServer); err != nil {
		if previous != "" && state.AppContext.Err() == nil {
			if rollbackErr := startNaiveUnsafe(state, previous); rollbackErr == nil {
				return err
			} else {
				state.SetCurrentServer("")
				return errors.Join(err, fmt.Errorf("restoring previous server: %w", rollbackErr))
			}
		}
		state.SetCurrentServer("")
		return err
	}
	return nil
}

// ProcessSelectRequest 处理直接选择服务器的请求
func ProcessSelectRequest(state *types.GlobalState, req types.SwitchRequest) error {
	if req.TargetServer == "" {
		return errors.New("target server cannot be empty")
	}

	// 验证目标服务器是否在可用列表中
	var found bool
	found = state.HasServer(req.TargetServer)

	if !found {
		return errors.New("target server not found in available servers")
	}

	if state.CurrentServer() == req.TargetServer {
		return errors.New("already connected to target server")
	}

	log.DebugF("Switching to selected server: %s\n", redact.Server(req.TargetServer))

	if err := RestartNaive(state, req.TargetServer); err != nil {
		return err
	}

	state.AutoSwitchMutex.Lock()
	state.LockedServer = state.CurrentServer()
	ps := types.PersistedState{
		AutoSwitchPaused: state.AutoSwitchPaused,
		LockedServer:     state.LockedServer,
	}
	state.AutoSwitchMutex.Unlock()
	if err := types.SavePersistedState(common.BasePath, ps); err != nil {
		log.DebugF("Save persisted state error: %v\n", err)
	}

	return nil
}
