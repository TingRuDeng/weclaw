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

const agySessionStateVersion = 1

type agyBindingState string

const (
	agyBindingUnbound       agyBindingState = "unbound"
	agyBindingBound         agyBindingState = "bound"
	agyBindingPendingResume agyBindingState = "pending_resume"
	agyBindingResumeFailed  agyBindingState = "resume_failed"
	agyBindingPendingNew    agyBindingState = "pending_new"
)

// agyRouteMeta 是 Agy 绑定持久化所需的窗口与授权快照。
type agyRouteMeta struct {
	RouteUserID        string
	AgentName          string
	Platform           string
	AccountID          string
	AuthorizedIdentity string
}

// agySessionBinding 只保存恢复 Agy 会话所需的最小元数据。
type agySessionBinding struct {
	BindingKey         string          `json:"binding_key"`
	Platform           string          `json:"platform,omitempty"`
	AccountID          string          `json:"account_id,omitempty"`
	RouteUserID        string          `json:"route_user_id"`
	AgentName          string          `json:"agent_name"`
	AuthorizedIdentity string          `json:"authorized_identity,omitempty"`
	WorkspaceRoot      string          `json:"workspace_root,omitempty"`
	ProtocolCwd        string          `json:"protocol_cwd,omitempty"`
	SessionID          string          `json:"session_id,omitempty"`
	State              agyBindingState `json:"state"`
	Revision           uint64          `json:"revision"`
	UpdatedAt          string          `json:"updated_at"`
}

type agySessionState struct {
	Version  int                          `json:"version"`
	Bindings map[string]agySessionBinding `json:"bindings"`
	Updated  string                       `json:"updated"`
}

type agySessionStore struct {
	mu       sync.Mutex
	saveMu   sync.Mutex
	filePath string
	bindings map[string]agySessionBinding
	persist  func(agySessionState) error
}

func newAgySessionStore() *agySessionStore {
	return &agySessionStore{bindings: make(map[string]agySessionBinding)}
}

// DefaultAgySessionFile 返回 Agy 窗口绑定的默认持久化路径。
func DefaultAgySessionFile() string {
	return filepath.Join(defaultDataDir(), "agy-sessions.json")
}

// SetFilePath 设置持久化文件并只加载内存状态；不会启动 Agy 子进程。
func (s *agySessionStore) SetFilePath(filePath string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	s.filePath = strings.TrimSpace(filePath)
	path := s.filePath
	s.persist = func(state agySessionState) error {
		return persistAgySessionState(path, state)
	}
	s.mu.Unlock()
	bindings, changed, err := loadAgySessionState(path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.bindings = bindings
	persist := s.persist
	s.mu.Unlock()
	if changed && persist != nil {
		return persist(agySessionState{Version: agySessionStateVersion, Bindings: bindings})
	}
	return nil
}

func loadAgySessionState(path string) (map[string]agySessionBinding, bool, error) {
	if strings.TrimSpace(path) == "" {
		return make(map[string]agySessionBinding), false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]agySessionBinding), false, nil
		}
		return nil, false, fmt.Errorf("读取 Agy 会话绑定失败: %w", err)
	}
	var state agySessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, false, fmt.Errorf("解析 Agy 会话绑定失败: %w", err)
	}
	if state.Version != agySessionStateVersion {
		return nil, false, fmt.Errorf("不支持的 Agy 会话绑定版本: %d", state.Version)
	}
	bindings := make(map[string]agySessionBinding, len(state.Bindings))
	changed := false
	for key, binding := range state.Bindings {
		normalized, ok := normalizeAgySessionBinding(key, binding)
		if !ok {
			changed = true
			continue
		}
		if strings.TrimSpace(normalized.SessionID) != "" {
			normalized.State = agyBindingPendingResume
			normalized.Revision++
			normalized.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			changed = true
		}
		bindings[normalized.BindingKey] = normalized
	}
	return bindings, changed, nil
}

func normalizeAgySessionBinding(key string, binding agySessionBinding) (agySessionBinding, bool) {
	binding.BindingKey = strings.TrimSpace(firstNonBlank(binding.BindingKey, key))
	binding.RouteUserID = strings.TrimSpace(binding.RouteUserID)
	binding.AgentName = strings.TrimSpace(binding.AgentName)
	binding.Platform = strings.TrimSpace(binding.Platform)
	binding.AccountID = strings.TrimSpace(binding.AccountID)
	binding.AuthorizedIdentity = strings.TrimSpace(binding.AuthorizedIdentity)
	binding.WorkspaceRoot = normalizeCodexWorkspaceRoot(binding.WorkspaceRoot)
	binding.ProtocolCwd = strings.TrimSpace(binding.ProtocolCwd)
	binding.SessionID = strings.TrimSpace(binding.SessionID)
	if binding.BindingKey == "" || binding.RouteUserID == "" || binding.AgentName == "" {
		return agySessionBinding{}, false
	}
	switch binding.State {
	case agyBindingUnbound, agyBindingBound, agyBindingPendingResume, agyBindingResumeFailed, agyBindingPendingNew:
	default:
		return agySessionBinding{}, false
	}
	if binding.State != agyBindingUnbound && binding.State != agyBindingPendingNew && binding.WorkspaceRoot == "" {
		return agySessionBinding{}, false
	}
	if binding.State != agyBindingUnbound && binding.State != agyBindingPendingNew &&
		(binding.SessionID == "" || binding.ProtocolCwd == "") {
		return agySessionBinding{}, false
	}
	if binding.Revision == 0 {
		binding.Revision = 1
	}
	if strings.TrimSpace(binding.UpdatedAt) == "" {
		binding.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return binding, true
}

func persistAgySessionState(path string, state agySessionState) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	state.Version = agySessionStateVersion
	state.Updated = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 Agy 会话绑定失败: %w", err)
	}
	if err := securefile.Write(path, data); err != nil {
		return fmt.Errorf("替换 Agy 会话绑定文件失败: %w", err)
	}
	return nil
}

// agyBindingKey 以窗口路由与 Agent 名共同定位绑定。
func agyBindingKey(routeUserID string, agentName string) string {
	return "agy:" + normalizeConversationUserKey(routeUserID) + ":" + strings.TrimSpace(agentName)
}

// buildAgyConversationID 使用与持久化绑定一致的稳定窗口键作为 Agent 会话 ID。
func buildAgyConversationID(routeUserID string, agentName string) string {
	return agyBindingKey(routeUserID, agentName)
}

// agyBindingExecutionKey 串行化同一窗口的绑定读取、提交与任务登记。
func agyBindingExecutionKey(bindingKey string) string {
	return "agy-binding:" + strings.TrimSpace(bindingKey)
}

// agySessionExecutionKey 串行化同一 Agy session 的模型控制与任务执行。
func agySessionExecutionKey(sessionID string) string {
	return "agy-session:" + strings.TrimSpace(sessionID)
}

func agyRouteExecutionKey(routeUserID string, agentName string) string {
	return "agy-route:" + normalizeConversationUserKey(routeUserID) + "\x00" + strings.TrimSpace(agentName)
}

func (s *agySessionStore) bindingSnapshot(bindingKey string) (agySessionBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	binding, ok := s.bindings[strings.TrimSpace(bindingKey)]
	return binding, ok
}

func (s *agySessionStore) bindingsSnapshot() []agySessionBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agySessionBinding, 0, len(s.bindings))
	for _, binding := range s.bindings {
		out = append(out, binding)
	}
	return out
}

// ensureUnbound 切换工作空间并清空会话目标，保留可继续新建的窗口绑定。
func (s *agySessionStore) ensureUnbound(meta agyRouteMeta, workspaceRoot string) (agySessionBinding, error) {
	meta, workspaceRoot, err := normalizeAgyRouteMeta(meta, workspaceRoot, true)
	if err != nil {
		return agySessionBinding{}, err
	}
	key := agyBindingKey(meta.RouteUserID, meta.AgentName)
	var result agySessionBinding
	err = s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current := bindings[key]
		if current.BindingKey == "" {
			result = newAgySessionBinding(meta, workspaceRoot, agyBindingUnbound)
			bindings[key] = result
			return nil
		}
		current.Platform = meta.Platform
		current.AccountID = meta.AccountID
		current.AuthorizedIdentity = meta.AuthorizedIdentity
		current.WorkspaceRoot = workspaceRoot
		current.ProtocolCwd = ""
		current.SessionID = ""
		current.State = agyBindingUnbound
		current.Revision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[key] = current
		result = current
		return nil
	})
	return result, err
}

// resetUnbound 回到工作空间列表视角。
func (s *agySessionStore) resetUnbound(meta agyRouteMeta) (agySessionBinding, error) {
	meta, _, err := normalizeAgyRouteMeta(meta, "", false)
	if err != nil {
		return agySessionBinding{}, err
	}
	key := agyBindingKey(meta.RouteUserID, meta.AgentName)
	var result agySessionBinding
	err = s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current := bindings[key]
		if current.BindingKey == "" {
			current = newAgySessionBinding(meta, "", agyBindingUnbound)
		} else {
			current.Platform = meta.Platform
			current.AccountID = meta.AccountID
			current.AuthorizedIdentity = meta.AuthorizedIdentity
			current.WorkspaceRoot = ""
			current.ProtocolCwd = ""
			current.SessionID = ""
			current.State = agyBindingUnbound
			current.Revision++
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		bindings[key] = current
		result = current
		return nil
	})
	return result, err
}

// commitBound 仅在 revision 与工作空间匹配时提交真实会话。
func (s *agySessionStore) commitBound(
	bindingKey string,
	expectedRevision uint64,
	workspaceRoot string,
	protocolCwd string,
	sessionID string,
) (uint64, error) {
	bindingKey = strings.TrimSpace(bindingKey)
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	protocolCwd = strings.TrimSpace(protocolCwd)
	sessionID = strings.TrimSpace(sessionID)
	if bindingKey == "" || workspaceRoot == "" || protocolCwd == "" || sessionID == "" {
		return 0, fmt.Errorf("Agy 会话提交参数不完整")
	}
	var committed uint64
	err := s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok {
			return fmt.Errorf("Agy 绑定不存在")
		}
		if current.Revision != expectedRevision {
			return fmt.Errorf("Agy 绑定已变化，请重新读取")
		}
		if current.WorkspaceRoot != workspaceRoot {
			return fmt.Errorf("Agy 绑定工作空间已变化")
		}
		current.WorkspaceRoot = workspaceRoot
		current.ProtocolCwd = protocolCwd
		current.SessionID = sessionID
		current.State = agyBindingBound
		current.Revision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = current
		committed = current.Revision
		return nil
	})
	return committed, err
}

// markResumeFailed 保留失效目标并阻止普通消息隐式新建。
func (s *agySessionStore) markResumeFailed(bindingKey string, expectedRevision uint64) error {
	bindingKey = strings.TrimSpace(bindingKey)
	if bindingKey == "" {
		return fmt.Errorf("Agy binding key 不能为空")
	}
	return s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok {
			return fmt.Errorf("Agy 绑定不存在")
		}
		if current.Revision != expectedRevision {
			return fmt.Errorf("Agy 绑定已变化，请重新读取")
		}
		current.State = agyBindingResumeFailed
		current.Revision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = current
		return nil
	})
}

// markBound 在懒恢复成功后提交最新协议 cwd。
func (s *agySessionStore) markBound(bindingKey string, expectedRevision uint64, protocolCwd string) error {
	bindingKey = strings.TrimSpace(bindingKey)
	protocolCwd = strings.TrimSpace(protocolCwd)
	if bindingKey == "" || protocolCwd == "" {
		return fmt.Errorf("Agy 恢复提交参数不完整")
	}
	return s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok {
			return fmt.Errorf("Agy 绑定不存在")
		}
		if current.Revision != expectedRevision {
			return fmt.Errorf("Agy 绑定已变化，请重新读取")
		}
		current.ProtocolCwd = protocolCwd
		current.State = agyBindingBound
		current.Revision++
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = current
		return nil
	})
}

// restoreBindingIfMatches 只在绑定仍处于预期 revision 时回滚；撤权或并发变更
// 已删除/改写绑定时不复活旧记录。恢复旧绑定时递增 revision，防止旧卡片复放。
func (s *agySessionStore) restoreBindingIfMatches(
	bindingKey string,
	expectedRevision uint64,
	oldBinding agySessionBinding,
	existed bool,
) (bool, error) {
	bindingKey = strings.TrimSpace(bindingKey)
	if bindingKey == "" {
		return false, fmt.Errorf("Agy 回滚缺少 binding key")
	}
	applied := false
	err := s.updateBindings(func(bindings map[string]agySessionBinding) error {
		current, ok := bindings[bindingKey]
		if !ok || current.Revision != expectedRevision {
			return nil
		}
		if !existed {
			delete(bindings, bindingKey)
			applied = true
			return nil
		}
		restored := oldBinding
		restored.BindingKey = bindingKey
		restored.Revision = current.Revision + 1
		restored.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		bindings[bindingKey] = restored
		applied = true
		return nil
	})
	return applied, err
}

// removeBinding 删除指定窗口绑定；调用方持有该窗口的执行锁。
func (s *agySessionStore) removeBinding(bindingKey string) error {
	bindingKey = strings.TrimSpace(bindingKey)
	if bindingKey == "" {
		return fmt.Errorf("Agy 绑定 key 不能为空")
	}
	return s.updateBindings(func(bindings map[string]agySessionBinding) error {
		delete(bindings, bindingKey)
		return nil
	})
}

func newAgySessionBinding(meta agyRouteMeta, workspaceRoot string, state agyBindingState) agySessionBinding {
	return agySessionBinding{
		BindingKey:         agyBindingKey(meta.RouteUserID, meta.AgentName),
		Platform:           meta.Platform,
		AccountID:          meta.AccountID,
		RouteUserID:        meta.RouteUserID,
		AgentName:          meta.AgentName,
		AuthorizedIdentity: meta.AuthorizedIdentity,
		WorkspaceRoot:      workspaceRoot,
		State:              state,
		Revision:           1,
		UpdatedAt:          time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func normalizeAgyRouteMeta(meta agyRouteMeta, workspaceRoot string, requireWorkspace bool) (agyRouteMeta, string, error) {
	meta.RouteUserID = strings.TrimSpace(meta.RouteUserID)
	meta.AgentName = strings.TrimSpace(meta.AgentName)
	meta.Platform = strings.TrimSpace(meta.Platform)
	meta.AccountID = strings.TrimSpace(meta.AccountID)
	meta.AuthorizedIdentity = strings.TrimSpace(meta.AuthorizedIdentity)
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	if meta.RouteUserID == "" || meta.AgentName == "" || (requireWorkspace && workspaceRoot == "") {
		return agyRouteMeta{}, "", fmt.Errorf("Agy 绑定缺少窗口、Agent 或工作空间")
	}
	return meta, workspaceRoot, nil
}

// updateBindings 先持久化克隆状态，成功后才发布内存；mutation 返回错误时不落盘。
func (s *agySessionStore) updateBindings(mutate func(map[string]agySessionBinding) error) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	bindings := make(map[string]agySessionBinding, len(s.bindings))
	for key, binding := range s.bindings {
		bindings[key] = binding
	}
	if err := mutate(bindings); err != nil {
		s.mu.Unlock()
		return err
	}
	state := agySessionState{Version: agySessionStateVersion, Bindings: bindings}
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
