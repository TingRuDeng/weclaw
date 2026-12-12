package messaging

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/internal/securefile"
)

const piSessionStateVersion = 1

type piBindingState string

const (
	piBindingPendingNew  piBindingState = "pending_new"
	piBindingBound       piBindingState = "bound"
	piBindingUnavailable piBindingState = "unavailable"
	piBindingDetached    piBindingState = "detached"
)

// piRouteMeta 是绑定持久化所需的窗口与授权快照。
type piRouteMeta struct {
	RouteUserID        string
	AgentName          string
	Platform           string
	AccountID          string
	AuthorizedIdentity string
}

// piSessionBinding 描述一个窗口绑定到的原生 Pi 会话。
type piSessionBinding struct {
	BindingKey         string         `json:"binding_key"`
	RouteUserID        string         `json:"route_user_id"`
	AgentName          string         `json:"agent_name"`
	Platform           string         `json:"platform,omitempty"`
	AccountID          string         `json:"account_id,omitempty"`
	AuthorizedIdentity string         `json:"authorized_identity,omitempty"`
	WorkspaceRoot      string         `json:"workspace_root"`
	SessionPath        string         `json:"session_path,omitempty"`
	SessionID          string         `json:"session_id,omitempty"`
	BindingRevision    uint64         `json:"binding_revision"`
	State              piBindingState `json:"state"`
	UpdatedAt          string         `json:"updated_at"`
}

type piSessionState struct {
	Version  int                         `json:"version"`
	Bindings map[string]piSessionBinding `json:"bindings"`
	Updated  string                      `json:"updated"`
}

type piSessionStore struct {
	mu       sync.Mutex
	saveMu   sync.Mutex
	filePath string
	bindings map[string]piSessionBinding
	persist  func(piSessionState) error
}

func newPiSessionStore() *piSessionStore {
	return &piSessionStore{bindings: make(map[string]piSessionBinding)}
}

// DefaultPiSessionFile 返回原生 Pi route/session 绑定的默认持久化路径。
func DefaultPiSessionFile() string {
	return filepath.Join(defaultDataDir(), "pi-session-bindings.json")
}

// SetFilePath 设置持久化文件并只加载内存状态；不会启动任何 Pi 子进程。
func (s *piSessionStore) SetFilePath(filePath string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	s.filePath = strings.TrimSpace(filePath)
	path := s.filePath
	s.persist = func(state piSessionState) error {
		return persistPiSessionState(path, state)
	}
	s.mu.Unlock()
	return s.loadLocked()
}

func (s *piSessionStore) loadLocked() error {
	s.mu.Lock()
	path := s.filePath
	s.mu.Unlock()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("读取 Pi 会话绑定失败: %w", err)
		}
		return nil
	}
	bindings, err := decodePiSessionState(data)
	if err != nil {
		return fmt.Errorf("解析 Pi 会话绑定失败: %w", err)
	}
	s.mu.Lock()
	s.bindings = bindings
	s.mu.Unlock()
	return nil
}

func decodePiSessionState(data []byte) (map[string]piSessionBinding, error) {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return nil, err
	}
	if header.Version != piSessionStateVersion {
		return nil, fmt.Errorf("不支持的 Pi 会话绑定版本: %d", header.Version)
	}
	var state piSessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	bindings := make(map[string]piSessionBinding, len(state.Bindings))
	for key, binding := range state.Bindings {
		normalized, ok := normalizePiSessionBinding(key, binding)
		if !ok {
			continue
		}
		bindings[normalized.BindingKey] = normalized
	}
	return bindings, nil
}

// normalizePiSessionBinding 丢弃不完整记录，并保证 revision 至少为 1。
func normalizePiSessionBinding(key string, binding piSessionBinding) (piSessionBinding, bool) {
	binding.BindingKey = strings.TrimSpace(firstNonBlank(binding.BindingKey, key))
	binding.RouteUserID = strings.TrimSpace(binding.RouteUserID)
	binding.AgentName = strings.TrimSpace(binding.AgentName)
	binding.WorkspaceRoot = normalizeCodexWorkspaceRoot(binding.WorkspaceRoot)
	if binding.BindingKey == "" || binding.RouteUserID == "" || binding.AgentName == "" || binding.WorkspaceRoot == "" {
		return piSessionBinding{}, false
	}
	if binding.BindingRevision == 0 {
		binding.BindingRevision = 1
	}
	switch binding.State {
	case piBindingPendingNew, piBindingBound, piBindingUnavailable, piBindingDetached:
	default:
		return piSessionBinding{}, false
	}
	if binding.State == piBindingBound && strings.TrimSpace(binding.SessionPath) == "" {
		return piSessionBinding{}, false
	}
	return binding, true
}

func persistPiSessionState(path string, state piSessionState) error {
	if path == "" {
		return nil
	}
	state.Updated = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 Pi 会话绑定失败: %w", err)
	}
	if err := securefile.Write(path, data); err != nil {
		return fmt.Errorf("替换 Pi 会话绑定文件失败: %w", err)
	}
	return nil
}

// piBindingKey 以窗口路由与 Agent 名共同定位绑定。
func piBindingKey(routeUserID string, agentName string) string {
	return normalizeConversationUserKey(routeUserID) + "\x00" + strings.TrimSpace(agentName)
}

// piBindingExecutionKey 串行化同一窗口的绑定读取、提交与任务登记。
func piBindingExecutionKey(bindingKey string) string {
	return "pi-binding:" + bindingKey
}

// buildPiConversationID 固定同一窗口/Agent/工作空间对应一个 Pi worker 会话。
func buildPiConversationID(routeUserID string, agentName string, workspaceRoot string) string {
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	return strings.Join([]string{"pi", normalizeConversationUserKey(routeUserID), strings.TrimSpace(agentName), workspaceRoot}, "\x00")
}

func (s *piSessionStore) bindingSnapshot(bindingKey string) (piSessionBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	binding, ok := s.bindings[bindingKey]
	return binding, ok
}

// bindingsSnapshot 返回稳定排序的绑定副本，供撤权与诊断遍历。
func (s *piSessionStore) bindingsSnapshot() []piSessionBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]piSessionBinding, 0, len(s.bindings))
	for _, binding := range s.bindings {
		out = append(out, binding)
	}
	return out
}

// ensureWorkspaceBinding 在无绑定时以 pending_new 建立；已有绑定只刷新路由元数据。
func (s *piSessionStore) ensureWorkspaceBinding(meta piRouteMeta, workspaceRoot string) error {
	_, err := s.ensureWorkspaceBindingSnapshot(meta, workspaceRoot)
	return err
}

func (s *piSessionStore) ensureWorkspaceBindingSnapshot(meta piRouteMeta, workspaceRoot string) (piSessionBinding, error) {
	meta, workspaceRoot, err := normalizePiRouteMeta(meta, workspaceRoot)
	if err != nil {
		return piSessionBinding{}, err
	}
	key := piBindingKey(meta.RouteUserID, meta.AgentName)
	var result piSessionBinding
	err = s.updateBindings(func(bindings map[string]piSessionBinding) error {
		current, exists := bindings[key]
		if !exists {
			result = newPiSessionBinding(meta, workspaceRoot, piBindingPendingNew)
			bindings[key] = result
			return nil
		}
		current.RouteUserID = meta.RouteUserID
		current.AgentName = meta.AgentName
		current.Platform = meta.Platform
		current.AccountID = meta.AccountID
		current.AuthorizedIdentity = meta.AuthorizedIdentity
		if current.WorkspaceRoot != workspaceRoot {
			current.WorkspaceRoot = workspaceRoot
			current.SessionPath = ""
			current.SessionID = ""
			current.State = piBindingPendingNew
			current.BindingRevision++
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		bindings[key] = current
		result = current
		return nil
	})
	return result, err
}

// setWorkspace 切换工作空间并进入 pending_new，释放旧会话目标。
func (s *piSessionStore) setWorkspace(meta piRouteMeta, workspaceRoot string) error {
	_, err := s.setWorkspaceSnapshot(meta, workspaceRoot)
	return err
}

func (s *piSessionStore) setWorkspaceSnapshot(meta piRouteMeta, workspaceRoot string) (piSessionBinding, error) {
	meta, workspaceRoot, err := normalizePiRouteMeta(meta, workspaceRoot)
	if err != nil {
		return piSessionBinding{}, err
	}
	key := piBindingKey(meta.RouteUserID, meta.AgentName)
	var result piSessionBinding
	err = s.updateBindings(func(bindings map[string]piSessionBinding) error {
		current := bindings[key]
		if current.BindingKey == "" {
			current = newPiSessionBinding(meta, workspaceRoot, piBindingPendingNew)
		} else {
			current.Platform = meta.Platform
			current.AccountID = meta.AccountID
			current.AuthorizedIdentity = meta.AuthorizedIdentity
			current.WorkspaceRoot = workspaceRoot
			current.SessionPath = ""
			current.SessionID = ""
			current.State = piBindingPendingNew
			current.BindingRevision++
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		bindings[key] = current
		result = current
		return nil
	})
	return result, err
}

// markPendingNew 显式进入待建会话状态并递增 revision。
func (s *piSessionStore) markPendingNew(meta piRouteMeta, workspaceRoot string) (piSessionBinding, error) {
	meta, workspaceRoot, err := normalizePiRouteMeta(meta, workspaceRoot)
	if err != nil {
		return piSessionBinding{}, err
	}
	key := piBindingKey(meta.RouteUserID, meta.AgentName)
	var result piSessionBinding
	err = s.updateBindings(func(bindings map[string]piSessionBinding) error {
		current := bindings[key]
		if current.BindingKey == "" {
			current = newPiSessionBinding(meta, workspaceRoot, piBindingPendingNew)
		} else {
			current.Platform = meta.Platform
			current.AccountID = meta.AccountID
			current.AuthorizedIdentity = meta.AuthorizedIdentity
			current.WorkspaceRoot = workspaceRoot
			current.SessionPath = ""
			current.SessionID = ""
			current.State = piBindingPendingNew
			current.BindingRevision++
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		bindings[key] = current
		result = current
		return nil
	})
	return result, err
}

// commitBoundSession 仅在 revision 与工作空间匹配时提交真实会话。
func (s *piSessionStore) commitBoundSession(bindingKey string, expectedRevision uint64, workspaceRoot string, sessionPath string, sessionID string) error {
	bindingKey = strings.TrimSpace(bindingKey)
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	sessionPath = strings.TrimSpace(sessionPath)
	sessionID = strings.TrimSpace(sessionID)
	if bindingKey == "" || workspaceRoot == "" || sessionPath == "" {
		return fmt.Errorf("Pi 会话提交参数不完整")
	}
	return s.updateBindings(func(bindings map[string]piSessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok {
			return fmt.Errorf("Pi 绑定不存在")
		}
		if current.BindingRevision != expectedRevision {
			return fmt.Errorf("Pi 绑定已变化，请重新读取")
		}
		if current.WorkspaceRoot != workspaceRoot {
			return fmt.Errorf("Pi 绑定工作空间已变化")
		}
		current.SessionPath = sessionPath
		current.SessionID = sessionID
		current.State = piBindingBound
		current.BindingRevision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = current
		return nil
	})
}

// markUnavailable 保留失效目标并阻止普通消息隐式新建。
func (s *piSessionStore) markUnavailable(bindingKey string, expectedRevision uint64) error {
	bindingKey = strings.TrimSpace(bindingKey)
	if bindingKey == "" {
		return fmt.Errorf("Pi binding key 不能为空")
	}
	return s.updateBindings(func(bindings map[string]piSessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok {
			return fmt.Errorf("Pi 绑定不存在")
		}
		if current.BindingRevision != expectedRevision {
			return fmt.Errorf("Pi 绑定已变化，请重新读取")
		}
		current.State = piBindingUnavailable
		current.BindingRevision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = current
		return nil
	})
}

// clearBindingsForRevocation 删除满足条件的绑定并原子落盘。
func (s *piSessionStore) clearBindingsForRevocation(predicate func(piSessionBinding) bool) (int, error) {
	if predicate == nil {
		return 0, nil
	}
	removed := 0
	err := s.updateBindings(func(bindings map[string]piSessionBinding) error {
		for key, binding := range bindings {
			if !predicate(binding) {
				continue
			}
			delete(bindings, key)
			removed++
		}
		return nil
	})
	return removed, err
}

func newPiSessionBinding(meta piRouteMeta, workspaceRoot string, state piBindingState) piSessionBinding {
	return piSessionBinding{
		BindingKey:         piBindingKey(meta.RouteUserID, meta.AgentName),
		RouteUserID:        meta.RouteUserID,
		AgentName:          meta.AgentName,
		Platform:           meta.Platform,
		AccountID:          meta.AccountID,
		AuthorizedIdentity: meta.AuthorizedIdentity,
		WorkspaceRoot:      workspaceRoot,
		BindingRevision:    1,
		State:              state,
		UpdatedAt:          time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func normalizePiRouteMeta(meta piRouteMeta, workspaceRoot string) (piRouteMeta, string, error) {
	meta.RouteUserID = strings.TrimSpace(meta.RouteUserID)
	meta.AgentName = strings.TrimSpace(meta.AgentName)
	meta.Platform = strings.TrimSpace(meta.Platform)
	meta.AccountID = strings.TrimSpace(meta.AccountID)
	meta.AuthorizedIdentity = strings.TrimSpace(meta.AuthorizedIdentity)
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	if meta.RouteUserID == "" || meta.AgentName == "" || workspaceRoot == "" {
		return piRouteMeta{}, "", fmt.Errorf("Pi 绑定缺少窗口、Agent 或工作空间")
	}
	return meta, workspaceRoot, nil
}

// updateBindings 先持久化克隆状态，成功后才发布内存；mutation 返回错误时不落盘。
func (s *piSessionStore) updateBindings(mutate func(map[string]piSessionBinding) error) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	bindings := make(map[string]piSessionBinding, len(s.bindings))
	for key, binding := range s.bindings {
		bindings[key] = binding
	}
	if err := mutate(bindings); err != nil {
		s.mu.Unlock()
		return err
	}
	state := piSessionState{Version: piSessionStateVersion, Bindings: bindings}
	persist := s.persist
	s.mu.Unlock()
	if persist != nil {
		if err := persist(state); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.bindings = bindings
	s.mu.Unlock()
	return nil
}
