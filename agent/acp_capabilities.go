package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	canonicalClaudeConfiguredName = "claude"
	claudeACPAgentName            = "claude-agent-acp"
	claudeACPScopedAgentName      = "@agentclientprotocol/claude-agent-acp"
	canonicalAgyConfiguredName    = "agy"
	agyACPAgentName               = "Antigravity ACP Server"
)

type acpCapabilitySnapshot struct {
	ProtocolVersion int
	AgentInfo       acpInitializeAgentInfo
	Session         acpSessionCapabilitySnapshot
	Prompt          acpPromptCapabilitySnapshot
}

type acpPromptCapabilitySnapshot struct {
	Image bool
}

type acpSessionCapabilitySnapshot struct {
	List   bool
	Resume bool
	Load   bool
}

// cacheAndValidateACPCapabilities 解析并缓存标准 ACP initialize 能力声明。
func (a *ACPAgent) cacheAndValidateACPCapabilities(result json.RawMessage) error {
	snapshot, err := parseACPCapabilitySnapshot(result)
	if err != nil {
		return err
	}
	if requiresClaudeSessionCapabilities(a.configuredName, snapshot.AgentInfo) {
		if err := validateClaudeACPCapabilities(snapshot.Session); err != nil {
			return err
		}
	}
	if requiresAgySessionCapabilities(a.configuredName) {
		if err := validateAgyACPCapabilities(snapshot.AgentInfo, snapshot.Session); err != nil {
			return err
		}
	}
	a.mu.Lock()
	identityChanged := a.legacyRuntimeGeneration > 0 &&
		a.identityClassLocked() != classifyACPIdentity(a.configuredName, snapshot.AgentInfo, snapshot.Session)
	if identityChanged {
		a.clearLegacyBindingsLocked()
	}
	a.capabilities = snapshot
	a.resetClaudeHostSessionStateLocked()
	a.legacyRuntimeGeneration++
	a.resolvePersistedSessionsLocked()
	a.mu.Unlock()
	return nil
}

// clearLegacyBindingsLocked 清理身份切换后不再可信的运行时会话状态。
func (a *ACPAgent) clearLegacyBindingsLocked() {
	clear(a.sessions)
	clear(a.sessionGenerations)
	clear(a.bindingRevisions)
	clear(a.claudeSessionConfigs)
	clear(a.claudeConfigRevisions)
	clear(a.agySessionConfigs)
	clear(a.agyConfigRevisions)
	clear(a.agyModels)
	clear(a.agyProtocolCwds)
}

// resolvePersistedSessionsLocked 在握手身份确定后一次性恢复或丢弃旧标准 ACP session。
func (a *ACPAgent) resolvePersistedSessionsLocked() {
	if a.isClaudeACPIdentityLocked() || a.isAgyACPIdentityLocked() {
		clear(a.pendingPersistedSessions)
		return
	}
	for conversationID, sessionID := range a.pendingPersistedSessions {
		if strings.TrimSpace(a.sessions[conversationID]) == "" {
			a.sessions[conversationID] = sessionID
		}
	}
	clear(a.pendingPersistedSessions)
}

// requiresClaudeSessionCapabilities 合并显式配置身份与标准握手身份。
func requiresClaudeSessionCapabilities(configuredName string, info acpInitializeAgentInfo) bool {
	if strings.EqualFold(strings.TrimSpace(configuredName), canonicalClaudeConfiguredName) {
		return true
	}
	return isClaudeACPAgentInfo(info)
}

// requiresAgySessionCapabilities 只按配置名触发 Agy 校验，避免任意 ACP
// 命令通过握手名称冒充 Agy。
func requiresAgySessionCapabilities(configuredName string) bool {
	return strings.EqualFold(strings.TrimSpace(configuredName), canonicalAgyConfiguredName)
}

// validateAgyACPCapabilities 同时校验官方握手身份与目录/恢复能力。
func validateAgyACPCapabilities(info acpInitializeAgentInfo, session acpSessionCapabilitySnapshot) error {
	if strings.TrimSpace(info.Name) != agyACPAgentName {
		return fmt.Errorf(
			"agy ACP 身份校验失败：agentInfo.name=%q，要求精确等于 %q；请确认 command 是官方 agy acp",
			strings.TrimSpace(info.Name), agyACPAgentName,
		)
	}
	missing := make([]string, 0, 2)
	if !session.List {
		missing = append(missing, "agentCapabilities.sessionCapabilities.list")
	}
	if !session.Resume {
		missing = append(missing, "agentCapabilities.sessionCapabilities.resume")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"Agy ACP 缺少必需能力 %s；WeClaw 要求 sessionCapabilities.list 和 sessionCapabilities.resume",
		strings.Join(missing, "、"),
	)
}

// isClaudeACPAgentInfo 接受官方 scoped 名，并兼容既有 unscoped 名。
func isClaudeACPAgentInfo(info acpInitializeAgentInfo) bool {
	name := strings.ToLower(strings.TrimSpace(info.Name))
	return name == claudeACPAgentName || name == claudeACPScopedAgentName
}

type acpIdentityClass int

const (
	acpIdentityGeneric acpIdentityClass = iota
	acpIdentityClaude
	acpIdentityAgy
)

// classifyACPIdentity 把握手结果收敛为三类互斥身份，用于检测切换并清缓存。
func classifyACPIdentity(configuredName string, info acpInitializeAgentInfo, session acpSessionCapabilitySnapshot) acpIdentityClass {
	if requiresClaudeSessionCapabilities(configuredName, info) {
		return acpIdentityClaude
	}
	if requiresAgySessionCapabilities(configuredName) &&
		strings.TrimSpace(info.Name) == agyACPAgentName &&
		session.List && session.Resume {
		return acpIdentityAgy
	}
	return acpIdentityGeneric
}

// acpCapabilitiesSnapshot 返回不可变的初始化能力快照。
func (a *ACPAgent) acpCapabilitiesSnapshot() acpCapabilitySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.capabilities
}

// parseACPCapabilitySnapshot 将标准 initialize result 收敛为运行时布尔能力。
func parseACPCapabilitySnapshot(result json.RawMessage) (acpCapabilitySnapshot, error) {
	var initialized acpInitializeResult
	if err := json.Unmarshal(result, &initialized); err != nil {
		return acpCapabilitySnapshot{}, fmt.Errorf("解析 ACP initialize result 失败: %w", err)
	}
	if initialized.ProtocolVersion != acpProtocolVersion {
		return acpCapabilitySnapshot{}, fmt.Errorf(
			"ACP initialize protocolVersion=%d，与客户端版本 %d 不匹配",
			initialized.ProtocolVersion, acpProtocolVersion,
		)
	}
	session, err := parseACPSessionCapabilities(initialized.AgentCapabilities.Session, initialized.AgentCapabilities.SessionSnake)
	if err != nil {
		return acpCapabilitySnapshot{}, err
	}
	return acpCapabilitySnapshot{
		ProtocolVersion: initialized.ProtocolVersion,
		AgentInfo:       initialized.AgentInfo,
		Session: acpSessionCapabilitySnapshot{
			List:   session.List,
			Resume: session.Resume,
			Load: session.Load ||
				initialized.AgentCapabilities.LoadSession ||
				initialized.AgentCapabilities.LoadSessionSnake,
		},
		Prompt: acpPromptCapabilitySnapshot{Image: initialized.AgentCapabilities.Prompt.Image},
	}, nil
}

// parseACPSessionCapabilities 优先使用 sessionCapabilities；该字段缺失时
// 回退解析 Agy 的 session_capabilities 下划线键。
func parseACPSessionCapabilities(raw json.RawMessage, fallback json.RawMessage) (acpSessionCapabilitySnapshot, error) {
	source, err := decodeACPSessionCapabilities(raw, fallback)
	if err != nil {
		return acpSessionCapabilitySnapshot{}, err
	}
	list, err := parseACPObjectCapability(source.List, "agentCapabilities.sessionCapabilities.list")
	if err != nil {
		return acpSessionCapabilitySnapshot{}, err
	}
	resume, err := parseACPObjectCapability(source.Resume, "agentCapabilities.sessionCapabilities.resume")
	if err != nil {
		return acpSessionCapabilitySnapshot{}, err
	}
	load, err := parseOptionalACPObjectCapability(source.Load, "agentCapabilities.sessionCapabilities.load")
	if err != nil {
		return acpSessionCapabilitySnapshot{}, err
	}
	return acpSessionCapabilitySnapshot{List: list, Resume: resume, Load: load}, nil
}

// decodeACPSessionCapabilities 只接受 JSON object，显式 null 视为未声明。
func decodeACPSessionCapabilities(raw json.RawMessage, fallback json.RawMessage) (acpInitializeSessionCapabilities, error) {
	selected := raw
	if len(selected) == 0 || string(selected) == "null" {
		selected = fallback
	}
	if len(selected) == 0 || string(selected) == "null" {
		return acpInitializeSessionCapabilities{}, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(selected, &object); err != nil || object == nil {
		return acpInitializeSessionCapabilities{}, fmt.Errorf("agentCapabilities.sessionCapabilities 必须是 JSON object")
	}
	var source acpInitializeSessionCapabilities
	if err := json.Unmarshal(selected, &source); err != nil {
		return acpInitializeSessionCapabilities{}, fmt.Errorf("解析 agentCapabilities.sessionCapabilities 失败: %w", err)
	}
	return source, nil
}

// parseACPObjectCapability 区分字段缺失与显式但格式错误的能力声明。
func parseACPObjectCapability(raw json.RawMessage, path string) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return false, fmt.Errorf("%s 必须是 JSON object", path)
	}
	return true, nil
}

// parseOptionalACPObjectCapability 将缺失或显式 null 视为未声明；其他非
// object 值仍 fail-closed，避免把错误的能力声明误判为支持。
func parseOptionalACPObjectCapability(raw json.RawMessage, path string) (bool, error) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return false, nil
	}
	return parseACPObjectCapability(raw, path)
}

// validateClaudeACPCapabilities 阻止缺少目录或恢复能力的 Claude adapter 启动。
func validateClaudeACPCapabilities(session acpSessionCapabilitySnapshot) error {
	missing := make([]string, 0, 2)
	if !session.List {
		missing = append(missing, "agentCapabilities.sessionCapabilities.list")
	}
	if !session.Resume {
		missing = append(missing, "agentCapabilities.sessionCapabilities.resume")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"Claude ACP 缺少必需能力 %s；请升级 claude-agent-acp，WeClaw 要求 sessionCapabilities.list 和 sessionCapabilities.resume",
		strings.Join(missing, "、"),
	)
}
