package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// isClaudeACP 只使用显式配置名或标准握手身份判断 Claude，不依赖命令路径。
func (a *ACPAgent) isClaudeACP() bool {
	if a.protocol != protocolLegacyACP {
		return false
	}
	snapshot := a.acpCapabilitiesSnapshot()
	return requiresClaudeSessionCapabilities(a.configuredName, snapshot.AgentInfo)
}

// requireSession 返回普通聊天已经绑定的 ACP session，不承担创建职责。
func (a *ACPAgent) requireSession(conversationID string) (string, error) {
	a.mu.Lock()
	sessionID, exists := a.sessions[conversationID]
	a.mu.Unlock()
	if !exists || strings.TrimSpace(sessionID) == "" {
		return "", fmt.Errorf("%w: conversation=%s", ErrAgentSessionNotBound, conversationID)
	}
	return sessionID, nil
}

// hasLegacySessionCandidate 判断聊天能否先启动 runtime 完成 ACP 身份识别。
func (a *ACPAgent) hasLegacySessionCandidate(conversationID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.TrimSpace(a.sessions[conversationID]) != "" ||
		strings.TrimSpace(a.pendingPersistedSessions[conversationID]) != ""
}

// createSession 创建并保存一个由用户显式请求的新标准 ACP session。
func (a *ACPAgent) createSession(ctx context.Context, conversationID string) (string, error) {
	revision := a.beginBindingIntent(conversationID)
	cwd := a.cwdForConversation(conversationID)
	result, sequence, err := a.rpcWithSequence(ctx, "session/new", newSessionParams{
		Cwd:        cwd,
		McpServers: []interface{}{},
	})
	if err != nil {
		return "", err
	}
	session, err := parseNewACPSession(result)
	if err != nil {
		return "", err
	}
	if a.IsAgyACP() {
		bootstrap := agySessionBootstrap{sessionID: session.SessionID, options: session.ConfigOptions, sequence: sequence}
		if err := a.configureAgySession(ctx, bootstrap); err != nil {
			return "", err
		}
		a.markManagedACPSessionLoaded(session.SessionID, cwd)
	} else if a.isClaudeACP() || supportsClaudeSessionConfig(session.ConfigOptions) {
		bootstrap := claudeSessionBootstrap{sessionID: session.SessionID, options: session.ConfigOptions, sequence: sequence}
		if err := a.configureClaudeSession(ctx, bootstrap); err != nil {
			return "", err
		}
	}
	if a.isClaudeACP() {
		a.markClaudeSessionLoaded(session.SessionID, cwd)
	}
	commit := conversationBindingCommit{sessionID: session.SessionID, cwd: cwd}
	if a.IsAgyACP() {
		commit.protocolCwd = cwd
	}
	if err := a.commitBindingIntent(conversationID, revision, commit); err != nil {
		return "", err
	}
	a.persistState()
	return session.SessionID, nil
}

type conversationBindingCommit struct {
	sessionID   string
	cwd         string
	protocolCwd string
}

// beginBindingIntent 在任何绑定 RPC 前登记操作顺序，后发操作拥有更高 revision。
func (a *ACPAgent) beginBindingIntent(conversationID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.advanceBindingRevisionLocked(conversationID)
}

// advanceBindingRevisionLocked 分配进程内不复用的 revision，避免清表后的 ABA。
func (a *ACPAgent) advanceBindingRevisionLocked(conversationID string) uint64 {
	a.bindingRevisionCounter++
	a.bindingRevisions[conversationID] = a.bindingRevisionCounter
	return a.bindingRevisionCounter
}

// commitBindingIntent 仅允许当前 revision 提交完整绑定状态。
func (a *ACPAgent) commitBindingIntent(conversationID string, revision uint64, commit conversationBindingCommit) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.bindingRevisions[conversationID] != revision {
		return fmt.Errorf("Claude 会话绑定已变化，当前操作已过期")
	}
	a.sessions[conversationID] = commit.sessionID
	a.conversationCwds[conversationID] = commit.cwd
	a.sessionGenerations[conversationID] = a.legacyRuntimeGeneration
	if commit.protocolCwd != "" {
		a.agyProtocolCwds[conversationID] = commit.protocolCwd
	}
	return nil
}

type legacySessionGenerationState struct {
	sessionID         string
	cwd               string
	protocolCwd       string
	runtimeGeneration uint64
	bindingRevision   uint64
}

// resumeClaudeSessionIfStale 保留 Claude 专用入口，内部复用通用懒恢复。
func (a *ACPAgent) resumeClaudeSessionIfStale(ctx context.Context, conversationID string, sessionID string) error {
	return a.resumeManagedACPSessionIfStale(ctx, conversationID, sessionID)
}

// resumeManagedACPSessionIfStale 在新 runtime 首次 prompt 前恢复已有
// Claude 或 Agy session，并原样回传目录保存的 ProtocolCwd。
func (a *ACPAgent) resumeManagedACPSessionIfStale(ctx context.Context, conversationID string, sessionID string) error {
	state, stale := a.staleManagedACPSessionState(conversationID, sessionID)
	if !stale {
		return nil
	}
	a.claudeHostControlMu.Lock()
	defer a.claudeHostControlMu.Unlock()
	state, stale = a.staleManagedACPSessionState(conversationID, sessionID)
	if !stale {
		return nil
	}
	if reusable, reuseErr := a.reusableManagedACPSession(state.sessionID, state.protocolCwd); reuseErr != nil {
		return reuseErr
	} else if reusable {
		return a.commitManagedACPSessionGeneration(conversationID, state)
	}
	params := acpSessionResumeParams{SessionID: state.sessionID, Cwd: state.protocolCwd, McpServers: []interface{}{}}
	result, sequence, err := a.rpcWithSequence(ctx, "session/resume", params)
	if err != nil {
		return fmt.Errorf("session/resume 懒恢复失败: %w", err)
	}
	if err := validateACPObjectResult(result, "session/resume"); err != nil {
		return err
	}
	if err := a.cacheManagedResumeConfig(state.sessionID, result, sequence); err != nil {
		return err
	}
	a.markManagedACPSessionLoaded(state.sessionID, state.protocolCwd)
	return a.commitManagedACPSessionGeneration(conversationID, state)
}

// staleManagedACPSessionState 在同一锁区读取绑定、cwd 与 runtime 代次。
func (a *ACPAgent) staleManagedACPSessionState(conversationID string, sessionID string) (legacySessionGenerationState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	managed := a.isClaudeACPIdentityLocked() || a.isAgyACPIdentityLocked()
	if !managed || a.sessions[conversationID] != sessionID {
		return legacySessionGenerationState{}, false
	}
	generation := a.legacyRuntimeGeneration
	if a.sessionGenerations[conversationID] >= generation {
		return legacySessionGenerationState{}, false
	}
	return legacySessionGenerationState{
		sessionID: sessionID, cwd: a.legacySessionCwdLocked(conversationID),
		protocolCwd: a.legacySessionProtocolCwdLocked(conversationID), runtimeGeneration: generation,
		bindingRevision: a.bindingRevisions[conversationID],
	}, true
}

// commitManagedACPSessionGeneration 仅在绑定和 runtime 未并发变化时提交恢复代次。
func (a *ACPAgent) commitManagedACPSessionGeneration(conversationID string, state legacySessionGenerationState) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	unchanged := a.sessions[conversationID] == state.sessionID &&
		a.legacySessionCwdLocked(conversationID) == state.cwd &&
		a.legacySessionProtocolCwdLocked(conversationID) == state.protocolCwd &&
		a.legacyRuntimeGeneration == state.runtimeGeneration &&
		a.bindingRevisions[conversationID] == state.bindingRevision
	if !unchanged {
		return fmt.Errorf("session/resume 完成前 ACP 会话绑定或 runtime 已变化")
	}
	a.sessionGenerations[conversationID] = state.runtimeGeneration
	return nil
}

// legacySessionCwdLocked 返回 conversation 固定 cwd，未设置时使用 Agent 默认值。
func (a *ACPAgent) legacySessionCwdLocked(conversationID string) string {
	if cwd := strings.TrimSpace(a.conversationCwds[conversationID]); cwd != "" {
		return cwd
	}
	return a.cwd
}

// legacySessionProtocolCwdLocked 返回 resume 应原样回传的协议 cwd；Agy
// 优先使用 session/list 的编码值，Claude 与本地路径一致。
func (a *ACPAgent) legacySessionProtocolCwdLocked(conversationID string) string {
	if a.isAgyACPIdentityLocked() {
		if cwd := strings.TrimSpace(a.agyProtocolCwds[conversationID]); cwd != "" {
			return cwd
		}
	}
	return a.legacySessionCwdLocked(conversationID)
}

// supportsClaudeSessionConfig 依据 session/new 的显式配置契约决定是否应用模型配置。
func supportsClaudeSessionConfig(options []acpSessionConfigOption) bool {
	for _, option := range options {
		if option.ID == claudeModelConfigID || option.ID == claudeEffortConfigID {
			return true
		}
	}
	return false
}

func parseNewACPSession(result json.RawMessage) (newSessionResult, error) {
	var session newSessionResult
	if err := json.Unmarshal(result, &session); err != nil {
		return newSessionResult{}, fmt.Errorf("parse session result: %w", err)
	}
	if strings.TrimSpace(session.SessionID) == "" {
		return newSessionResult{}, fmt.Errorf("session/new returned empty session id")
	}
	return session, nil
}

// CurrentClaudeSession 返回 conversation 当前进程内绑定的 Claude ACP session。
func (a *ACPAgent) CurrentClaudeSession(conversationID string) (string, bool) {
	if !a.isClaudeACP() {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sessionID := strings.TrimSpace(a.sessions[conversationID])
	return sessionID, sessionID != ""
}

// ClearClaudeSession 仅清理进程内 session 绑定，保留 conversation 工作目录。
func (a *ACPAgent) ClearClaudeSession(conversationID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.isClaudeACPIdentityLocked() {
		return
	}
	a.advanceBindingRevisionLocked(conversationID)
	delete(a.sessions, conversationID)
	delete(a.sessionGenerations, conversationID)
}

// IsAgyACP 只在配置名、官方握手身份与 list/resume 能力同时成立时返回 true。
func (a *ACPAgent) IsAgyACP() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.isAgyACPIdentityLocked()
}

// CurrentAgySession 返回 conversation 当前进程内绑定的 Agy session。
func (a *ACPAgent) CurrentAgySession(conversationID string) (string, bool) {
	if !a.IsAgyACP() {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sessionID := strings.TrimSpace(a.sessions[conversationID])
	return sessionID, sessionID != ""
}

// ClearAgySession 仅清理进程内 Agy 绑定，保留 conversation 本地工作目录。
func (a *ACPAgent) ClearAgySession(conversationID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.isAgyACPIdentityLocked() {
		return
	}
	a.advanceBindingRevisionLocked(conversationID)
	delete(a.sessions, conversationID)
	delete(a.sessionGenerations, conversationID)
	delete(a.agyProtocolCwds, conversationID)
}

// RestoreAgySessionBinding 供重启后的 pending_resume 恢复绑定；session
// 代次归零，确保首次 prompt 前触发一次 session/resume 懒恢复。
func (a *ACPAgent) RestoreAgySessionBinding(conversationID string, sessionID string, protocolCwd string) error {
	conversationID = strings.TrimSpace(conversationID)
	sessionID = strings.TrimSpace(sessionID)
	protocolCwd = strings.TrimSpace(protocolCwd)
	if conversationID == "" || sessionID == "" {
		return fmt.Errorf("Agy 会话恢复参数不能为空")
	}
	if err := validateACPSessionCwd(protocolCwd); err != nil {
		return fmt.Errorf("Agy 会话恢复 cwd 无效: %w", err)
	}
	localCwd, err := decodeAgyLocalCwd(protocolCwd)
	if err != nil {
		return fmt.Errorf("Agy 会话恢复 cwd 无效: %w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// 允许在 initialize 握手前恢复配置名为 agy 的绑定；握手失败时启动
	// 仍会被身份校验阻断，不会把恢复结果当成已验证身份。
	if a.protocol != protocolLegacyACP || !requiresAgySessionCapabilities(a.configuredName) {
		return fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	a.advanceBindingRevisionLocked(conversationID)
	a.sessions[conversationID] = sessionID
	a.conversationCwds[conversationID] = localCwd
	a.agyProtocolCwds[conversationID] = protocolCwd
	a.sessionGenerations[conversationID] = 0
	return nil
}

// NewAgySession 使用真实本地目录创建 Agy session，并只应用显式配置的默认值。
func (a *ACPAgent) NewAgySession(ctx context.Context, conversationID string, localCwd string) (string, error) {
	if err := a.ensureStarted(ctx); err != nil {
		return "", err
	}
	if !a.IsAgyACP() {
		return "", fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	cwd := strings.TrimSpace(localCwd)
	if cwd == "" {
		cwd = a.cwdForConversation(conversationID)
	}
	if err := validateACPSessionCwd(cwd); err != nil {
		return "", fmt.Errorf("Agy session/new cwd 无效: %w", err)
	}
	revision := a.beginBindingIntent(conversationID)
	result, sequence, err := a.rpcWithSequence(ctx, "session/new", newSessionParams{
		Cwd:        cwd,
		McpServers: []interface{}{},
	})
	if err != nil {
		return "", err
	}
	session, err := parseNewACPSession(result)
	if err != nil {
		return "", err
	}
	bootstrap := agySessionBootstrap{sessionID: session.SessionID, options: session.ConfigOptions, sequence: sequence}
	if err := a.configureAgySession(ctx, bootstrap); err != nil {
		return "", err
	}
	a.markManagedACPSessionLoaded(session.SessionID, cwd)
	commit := conversationBindingCommit{sessionID: session.SessionID, cwd: cwd, protocolCwd: cwd}
	if err := a.commitBindingIntent(conversationID, revision, commit); err != nil {
		return "", err
	}
	return session.SessionID, nil
}
