package types

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"naiveswitcher/pkg/redact"
)

type PersistedState struct {
	AutoSwitchPaused bool       `json:"auto_switch_paused"`
	LockedServer     string     `json:"locked_server"`
	NodePolicy       NodePolicy `json:"node_policy,omitzero"`
}

// NodePolicy applies to individual opaque entry IDs, including separate A
// and AAAA pins. The zero value preserves the original all-enabled behavior.
type NodePolicy struct {
	ManualByDefault bool            `json:"manual_by_default,omitempty"`
	Overrides       map[string]bool `json:"overrides,omitempty"`
}

func (p NodePolicy) Enabled(id string) bool {
	if enabled, ok := p.Overrides[id]; ok {
		return enabled
	}
	return !p.ManualByDefault
}

func (p *NodePolicy) Set(id string, enabled bool) {
	if enabled == !p.ManualByDefault {
		delete(p.Overrides, id)
		return
	}
	if p.Overrides == nil {
		p.Overrides = make(map[string]bool)
	}
	p.Overrides[id] = enabled
}

// Settings returns an immutable snapshot. Writers copy the overrides before
// editing so neither status reads nor a probe round need to hold the lock.
func (s *GlobalState) Settings() PersistedState {
	s.AutoSwitchMutex.RLock()
	defer s.AutoSwitchMutex.RUnlock()
	return s.settingsLocked()
}

func (s *GlobalState) settingsLocked() PersistedState {
	return PersistedState{AutoSwitchPaused: s.AutoSwitchPaused, LockedServer: s.LockedServer, NodePolicy: s.NodePolicy}
}

// UpdateSettings serializes the entire read-modify-rename, including changes
// to the locked server, so concurrent saves cannot undo a node preference.
func (s *GlobalState) UpdateSettings(base string, edit func(*PersistedState) error) error {
	s.AutoSwitchMutex.Lock()
	defer s.AutoSwitchMutex.Unlock()
	next := s.settingsLocked()
	next.NodePolicy.Overrides = maps.Clone(next.NodePolicy.Overrides)
	if err := edit(&next); err != nil {
		return err
	}
	if err := SavePersistedState(base, next); err != nil {
		return err
	}
	s.AutoSwitchPaused, s.LockedServer, s.NodePolicy = next.AutoSwitchPaused, next.LockedServer, next.NodePolicy
	return nil
}

const persistedStateFile = "switcher_state.json"

func persistedStatePath(basePath string) string {
	return filepath.Join(basePath, persistedStateFile)
}

func LoadPersistedState(basePath string) (PersistedState, error) {
	path := persistedStatePath(basePath)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return PersistedState{}, nil
		}
		return PersistedState{}, err
	}
	var ps PersistedState
	if err := json.Unmarshal(data, &ps); err != nil {
		return PersistedState{}, err
	}
	return ps, nil
}

func SavePersistedState(basePath string, ps PersistedState) error {
	path := persistedStatePath(basePath)
	tmp := path + ".tmp"
	data, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// SwitchRequest 定义切换请求的类型
// Type: "auto", "avoid", "avoid_auto", "select", "recover"
type SwitchRequest struct {
	Generation   uint64     // 连接所属的进程代次
	Coalesced    bool       // 由 QueueAutoSwitch 管理的自动请求
	Type         string     // "auto", "avoid", "select", "avoid_auto"
	TargetServer string     // 目标服务器（用于select类型）
	AvoidServer  string     // 避免的服务器（用于avoid类型）
	Result       chan error // API 请求等待实际切换结果；内部请求可留空
}

// GlobalState 包含全局状态
// LockedServer: 锁定模式下持久化的节点
type GlobalState struct {
	Probes                  ProbeBook
	ErrorCount              int32 // 使用 int32 以便使用 atomic 操作
	NaiveCmd                *exec.Cmd
	NaiveCmdCancel          context.CancelFunc // naive进程的取消函数
	NaiveDone               <-chan struct{}    // 唯一的 Wait goroutine 关闭此通道
	NaiveCmdLock            sync.Mutex
	FastestUrl              string
	HostUrls                []string
	serverSources           []string     // Original subscription, before resolving DNS pins.
	ServersMutex            sync.RWMutex // 保护 FastestUrl、HostUrls 和 serverSources
	ServerDownPriority      map[string]int
	ServerDownPriorityMutex sync.RWMutex // 保护ServerDownPriority的并发访问
	AutoSwitchPaused        bool
	NodePolicy              NodePolicy
	AutoSwitchMutex         sync.RWMutex
	LockedServer            string
	AppContext              context.Context // 应用程序上下文，用于控制进程启动
	StartTime               int64           // 启动时间戳
	Switching               int32           // 切换中标志，使用 atomic 操作
	health                  healthState
	naiveUpdate             naiveUpdateState
}

type naiveUpdateState struct {
	mu       sync.Mutex
	tag      string
	url      string
	updating bool
	lastErr  string
}

// BeginNaiveUpgrade allows one manual upgrade at a time.
func (s *GlobalState) BeginNaiveUpgrade() bool {
	s.naiveUpdate.mu.Lock()
	defer s.naiveUpdate.mu.Unlock()
	if s.naiveUpdate.updating {
		return false
	}
	s.naiveUpdate.updating, s.naiveUpdate.lastErr = true, ""
	return true
}

func (s *GlobalState) FinishNaiveUpgrade(err error) {
	s.naiveUpdate.mu.Lock()
	defer s.naiveUpdate.mu.Unlock()
	s.naiveUpdate.updating = false
	if err != nil {
		s.naiveUpdate.lastErr = err.Error()
	}
}

func (s *GlobalState) NaiveUpgradeStatus() (updating bool, lastErr string) {
	s.naiveUpdate.mu.Lock()
	defer s.naiveUpdate.mu.Unlock()
	return s.naiveUpdate.updating, s.naiveUpdate.lastErr
}

// SetNaiveUpdate records the newest naiveproxy release; an empty tag clears it.
func (s *GlobalState) SetNaiveUpdate(tag, url string) {
	s.naiveUpdate.mu.Lock()
	s.naiveUpdate.tag, s.naiveUpdate.url = tag, url
	s.naiveUpdate.mu.Unlock()
}

func (s *GlobalState) NaiveUpdate() (tag, url string) {
	s.naiveUpdate.mu.Lock()
	defer s.naiveUpdate.mu.Unlock()
	return s.naiveUpdate.tag, s.naiveUpdate.url
}

func (s *GlobalState) Servers() (string, []string) {
	s.ServersMutex.RLock()
	defer s.ServersMutex.RUnlock()
	return s.FastestUrl, append([]string(nil), s.HostUrls...)
}

func (s *GlobalState) CurrentServer() string {
	s.ServersMutex.RLock()
	defer s.ServersMutex.RUnlock()
	return s.FastestUrl
}

func (s *GlobalState) SetCurrentServer(server string) {
	redact.Register(server)
	s.ServersMutex.Lock()
	s.FastestUrl = server
	s.ServersMutex.Unlock()
}

func (s *GlobalState) SetServers(servers []string) {
	s.SetServerPool(servers, servers)
}

func (s *GlobalState) ServerSources() []string {
	s.ServersMutex.RLock()
	defer s.ServersMutex.RUnlock()
	return append([]string(nil), s.serverSources...)
}

func (s *GlobalState) SetServerPool(sources, servers []string) {
	redact.Register(servers...)
	s.ServersMutex.Lock()
	s.serverSources = append([]string(nil), sources...)
	s.HostUrls = append([]string(nil), servers...)
	s.ServersMutex.Unlock()
}

func (s *GlobalState) HasServer(server string) bool {
	s.ServersMutex.RLock()
	defer s.ServersMutex.RUnlock()
	for _, available := range s.HostUrls {
		if available == server {
			return true
		}
	}
	return false
}

func (s *GlobalState) IsNaiveRunning() bool {
	s.NaiveCmdLock.Lock()
	defer s.NaiveCmdLock.Unlock()
	return s.naiveRunningLocked()
}

func (s *GlobalState) naiveRunningLocked() bool {
	if s.NaiveCmd == nil {
		return false
	}
	select {
	case <-s.NaiveDone:
		return false
	default:
		return true
	}
}

// ProxySnapshot binds a connection to a process while restart holds NaiveCmdLock.
func (s *GlobalState) ProxySnapshot() (string, uint64, bool) {
	s.NaiveCmdLock.Lock()
	defer s.NaiveCmdLock.Unlock()
	return s.CurrentServer(), s.Generation(), s.naiveRunningLocked()
}
