package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

type acpSessionListParams struct {
	Cursor string `json:"cursor,omitempty"`
}

type acpSessionListResult struct {
	Sessions   []acpSessionListEntry `json:"sessions"`
	NextCursor json.RawMessage       `json:"nextCursor"`
}

type acpSessionListEntry struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type acpSessionResumeParams struct {
	SessionID  string        `json:"sessionId"`
	Cwd        string        `json:"cwd"`
	McpServers []interface{} `json:"mcpServers"`
}

// listACPSessionEntries 遍历标准 ACP session/list 的全部分页，并为每条
// 记录保留原始 ProtocolCwd 与解码后的 LocalCwd。
func (a *ACPAgent) listACPSessionEntries(
	ctx context.Context,
	decodeLocalCwd func(string) (string, error),
) ([]ACPSessionEntry, error) {
	cursor := ""
	seen := make(map[string]struct{})
	seenSessions := make(map[string]struct{})
	entries := make([]ACPSessionEntry, 0)
	for {
		page, err := a.listACPSessionPage(ctx, cursor)
		if err != nil {
			return nil, err
		}
		for index, session := range page.Sessions {
			if _, exists := seenSessions[session.SessionID]; exists {
				return nil, fmt.Errorf("session/list 返回重复 sessionId %q", session.SessionID)
			}
			seenSessions[session.SessionID] = struct{}{}
			localCwd, err := decodeLocalCwd(session.Cwd)
			if err != nil {
				return nil, fmt.Errorf("session/list sessions[%d].cwd 无效: %w", index, err)
			}
			entries = append(entries, ACPSessionEntry{
				ID: session.SessionID, ProtocolCwd: session.Cwd, LocalCwd: localCwd,
				Title: session.Title, UpdatedAt: session.UpdatedAt,
			})
		}
		if page.NextCursor == "" {
			return entries, nil
		}
		if _, exists := seen[page.NextCursor]; exists {
			return nil, fmt.Errorf("session/list 返回重复游标 %q", page.NextCursor)
		}
		seen[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
}

// ListClaudeSessions 遍历标准 ACP session/list 的全部分页。
func (a *ACPAgent) ListClaudeSessions(ctx context.Context) ([]ClaudeSession, error) {
	if err := a.ensureClaudeSessionCatalogReady(ctx); err != nil {
		return nil, err
	}
	entries, err := a.listACPSessionEntries(ctx, func(cwd string) (string, error) { return cwd, nil })
	if err != nil {
		return nil, err
	}
	sessions := make([]ClaudeSession, 0, len(entries))
	for _, entry := range entries {
		sessions = append(sessions, ClaudeSession{
			ID: entry.ID, Cwd: entry.LocalCwd, Title: entry.Title, UpdatedAt: entry.UpdatedAt,
		})
	}
	return sessions, nil
}

type acpSessionCatalogPage struct {
	Sessions   []acpSessionListEntry
	NextCursor string
}

func (a *ACPAgent) listACPSessionPage(ctx context.Context, cursor string) (acpSessionCatalogPage, error) {
	result, err := a.rpc(ctx, "session/list", acpSessionListParams{Cursor: cursor})
	if err != nil {
		return acpSessionCatalogPage{}, fmt.Errorf("session/list 请求失败: %w", err)
	}
	var page acpSessionListResult
	if err := json.Unmarshal(result, &page); err != nil {
		return acpSessionCatalogPage{}, fmt.Errorf("解析 session/list 响应失败: %w", err)
	}
	if page.Sessions == nil {
		return acpSessionCatalogPage{}, fmt.Errorf("session/list 响应缺少 sessions 数组")
	}
	sessions, err := validateACPSessionListEntries(page.Sessions)
	if err != nil {
		return acpSessionCatalogPage{}, err
	}
	nextCursor, err := validateNextCursor(page.NextCursor)
	if err != nil {
		return acpSessionCatalogPage{}, err
	}
	return acpSessionCatalogPage{Sessions: sessions, NextCursor: nextCursor}, nil
}

// validateACPSessionListEntries 校验目录记录的身份与原始 cwd。
func validateACPSessionListEntries(entries []acpSessionListEntry) ([]acpSessionListEntry, error) {
	sessions := make([]acpSessionListEntry, 0, len(entries))
	for index, entry := range entries {
		trimmedID := strings.TrimSpace(entry.SessionID)
		if trimmedID == "" {
			return nil, fmt.Errorf("session/list sessions[%d].sessionId 不能为空", index)
		}
		if trimmedID != entry.SessionID {
			return nil, fmt.Errorf("session/list sessions[%d].sessionId 不能包含首尾空白", index)
		}
		if err := validateACPSessionCwd(entry.Cwd); err != nil {
			return nil, fmt.Errorf("session/list sessions[%d].cwd 无效: %w", index, err)
		}
		sessions = append(sessions, entry)
	}
	return sessions, nil
}

func validateACPSessionCwd(cwd string) error {
	if strings.TrimSpace(cwd) == "" {
		return fmt.Errorf("cwd 不能为空")
	}
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("cwd 必须是当前平台绝对路径")
	}
	if strings.TrimSpace(cwd) != cwd || filepath.Clean(cwd) != cwd {
		return fmt.Errorf("cwd 必须是当前平台绝对干净路径")
	}
	return nil
}

func validateNextCursor(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var cursor string
	if err := json.Unmarshal(raw, &cursor); err != nil || cursor == "" {
		return "", fmt.Errorf("session/list nextCursor 存在时必须是非空 string")
	}
	return cursor, nil
}

func (a *ACPAgent) ensureClaudeSessionCatalogReady(ctx context.Context) error {
	if err := a.ensureStarted(ctx); err != nil {
		return err
	}
	if !a.isClaudeACP() {
		return fmt.Errorf("当前 Agent 不是 Claude ACP")
	}
	return nil
}

// ensureAgySessionCatalogReady 只允许已完成官方 Agy 握手后访问目录。
func (a *ACPAgent) ensureAgySessionCatalogReady(ctx context.Context) error {
	if err := a.ensureStarted(ctx); err != nil {
		return err
	}
	if !a.IsAgyACP() {
		return fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	return nil
}

// ListAgySessions 遍历 Agy 目录分页，并保留原始 cwd 供 resume 原样回传。
func (a *ACPAgent) ListAgySessions(ctx context.Context) ([]ACPSessionEntry, error) {
	if err := a.ensureAgySessionCatalogReady(ctx); err != nil {
		return nil, err
	}
	return a.listACPSessionEntries(ctx, decodeAgyLocalCwd)
}

// decodeAgyLocalCwd 把 Agy 返回的百分号编码 cwd 解码为本地路径；
// 任何不合法结果都 fail-closed，避免把错误路径用于展示或工作区匹配。
func decodeAgyLocalCwd(protocolCwd string) (string, error) {
	decoded, err := url.PathUnescape(protocolCwd)
	if err != nil {
		return "", fmt.Errorf("百分号解码失败: %w", err)
	}
	if strings.TrimSpace(decoded) == "" {
		return "", fmt.Errorf("解码后 cwd 不能为空")
	}
	if strings.TrimSpace(decoded) != decoded {
		return "", fmt.Errorf("解码后 cwd 不能包含首尾空白")
	}
	if !utf8.ValidString(decoded) {
		return "", fmt.Errorf("解码后 cwd 必须是合法 UTF-8")
	}
	if !filepath.IsAbs(decoded) {
		return "", fmt.Errorf("解码后 cwd 必须是当前平台绝对路径")
	}
	return filepath.Clean(decoded), nil
}

// UseClaudeSession 先从目录确认 session 与 cwd，再恢复并原子更新运行时绑定。
func (a *ACPAgent) UseClaudeSession(ctx context.Context, conversationID string, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionId 不能为空")
	}
	revision := a.beginBindingIntent(conversationID)
	sessions, err := a.ListClaudeSessions(ctx)
	if err != nil {
		return err
	}
	selected, ok := findClaudeSession(sessions, sessionID)
	if !ok {
		return fmt.Errorf("session/list 中不存在 sessionId %q", sessionID)
	}
	a.claudeHostControlMu.Lock()
	defer a.claudeHostControlMu.Unlock()
	if reusable, reuseErr := a.reusableClaudeSession(selected.ID, selected.Cwd); reuseErr != nil {
		return reuseErr
	} else if reusable {
		return a.commitBindingIntent(conversationID, revision, conversationBindingCommit{
			sessionID: selected.ID,
			cwd:       selected.Cwd,
		})
	}
	params := acpSessionResumeParams{SessionID: selected.ID, Cwd: selected.Cwd, McpServers: []interface{}{}}
	result, sequence, err := a.rpcWithSequence(ctx, "session/resume", params)
	if err != nil {
		return fmt.Errorf("session/resume 失败: %w", err)
	}
	if err := validateACPObjectResult(result, "session/resume"); err != nil {
		return err
	}
	if err := a.cacheClaudeResumeConfig(selected.ID, result, sequence); err != nil {
		return err
	}
	a.markClaudeSessionLoaded(selected.ID, selected.Cwd)
	commit := conversationBindingCommit{sessionID: selected.ID, cwd: selected.Cwd}
	return a.commitBindingIntent(conversationID, revision, commit)
}

// UseAgySession 先从目录确认 session 与原始 cwd，再恢复并原子更新绑定。
func (a *ACPAgent) UseAgySession(ctx context.Context, conversationID string, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionId 不能为空")
	}
	revision := a.beginBindingIntent(conversationID)
	sessions, err := a.ListAgySessions(ctx)
	if err != nil {
		return err
	}
	selected, ok := findACPSessionEntry(sessions, sessionID)
	if !ok {
		return fmt.Errorf("session/list 中不存在 sessionId %q", sessionID)
	}
	a.claudeHostControlMu.Lock()
	defer a.claudeHostControlMu.Unlock()
	if reusable, reuseErr := a.reusableManagedACPSession(selected.ID, selected.ProtocolCwd); reuseErr != nil {
		return reuseErr
	} else if reusable {
		return a.commitBindingIntent(conversationID, revision, conversationBindingCommit{
			sessionID: selected.ID, cwd: selected.LocalCwd, protocolCwd: selected.ProtocolCwd,
		})
	}
	params := acpSessionResumeParams{SessionID: selected.ID, Cwd: selected.ProtocolCwd, McpServers: []interface{}{}}
	result, sequence, err := a.rpcWithSequence(ctx, "session/resume", params)
	if err != nil {
		return fmt.Errorf("session/resume 失败: %w", err)
	}
	if err := validateACPObjectResult(result, "session/resume"); err != nil {
		return err
	}
	if err := a.cacheManagedResumeConfig(selected.ID, result, sequence); err != nil {
		return err
	}
	a.markManagedACPSessionLoaded(selected.ID, selected.ProtocolCwd)
	commit := conversationBindingCommit{
		sessionID: selected.ID, cwd: selected.LocalCwd, protocolCwd: selected.ProtocolCwd,
	}
	return a.commitBindingIntent(conversationID, revision, commit)
}

// UseAgySessionWithLatestReply 通过标准 ACP session/load 绑定会话，并在
// 回放期间归约最新一轮助手最终答复。任何失败都不提交绑定或返回正文。
func (a *ACPAgent) UseAgySessionWithLatestReply(
	ctx context.Context,
	conversationID string,
	sessionID string,
) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", fmt.Errorf("sessionId 不能为空")
	}
	revision := a.beginBindingIntent(conversationID)
	sessions, err := a.ListAgySessions(ctx)
	if err != nil {
		return "", err
	}
	selected, ok := findACPSessionEntry(sessions, sessionID)
	if !ok {
		return "", fmt.Errorf("session/list 中不存在 sessionId %q", sessionID)
	}
	if !a.acpCapabilitiesSnapshot().Session.Load {
		return "", a.UseAgySession(ctx, conversationID, sessionID)
	}

	a.claudeHostControlMu.Lock()
	collector := &agyReplayLatestReplyCollector{}
	unregister, ok := a.registerLoadReplayObserver(selected.ID, collector.Observe)
	if !ok {
		a.claudeHostControlMu.Unlock()
		return "", a.UseAgySession(ctx, conversationID, sessionID)
	}
	defer a.claudeHostControlMu.Unlock()
	defer unregister()

	params := acpSessionResumeParams{
		SessionID: selected.ID, Cwd: selected.ProtocolCwd, McpServers: []interface{}{},
	}
	result, sequence, err := a.rpcWithSequence(ctx, "session/load", params)
	if err != nil {
		return "", fmt.Errorf("session/load 失败: %w", err)
	}
	if err := validateACPObjectResult(result, "session/load"); err != nil {
		return "", err
	}
	if err := a.cacheAgySessionConfigResult(selected.ID, "session/load", result, sequence); err != nil {
		return "", err
	}
	a.markManagedACPSessionLoaded(selected.ID, selected.ProtocolCwd)
	commit := conversationBindingCommit{
		sessionID: selected.ID, cwd: selected.LocalCwd, protocolCwd: selected.ProtocolCwd,
	}
	if err := a.commitBindingIntent(conversationID, revision, commit); err != nil {
		return "", err
	}
	return collector.LatestReply(), nil
}

// agyReplayLatestReplyCollector 以不累积历史的方式消费 session/load 的无界回放流。
// 它只保留最新 user turn 当前工具段之后的助手文本；工具后没有新文本时，
// lastTurnReply 会保留工具前旁白，避免丢失唯一可见答复。
type agyReplayLatestReplyCollector struct {
	mu             sync.Mutex
	currentSegment strings.Builder
	lastTurnReply  string
}

func (c *agyReplayLatestReplyCollector) Observe(update *sessionUpdate) {
	if update == nil {
		return
	}
	switch update.SessionUpdate {
	case "user_message_chunk":
		c.mu.Lock()
		c.currentSegment.Reset()
		c.lastTurnReply = ""
		c.mu.Unlock()
	case "agent_message_chunk":
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if len(update.Content) == 0 || json.Unmarshal(update.Content, &content) != nil {
			return
		}
		if (content.Type != "" && content.Type != "text") || content.Text == "" {
			return
		}
		c.mu.Lock()
		c.currentSegment.WriteString(content.Text)
		c.lastTurnReply = strings.TrimSpace(c.currentSegment.String())
		c.mu.Unlock()
	case "tool_call", "tool_call_update":
		c.mu.Lock()
		c.currentSegment.Reset()
		c.mu.Unlock()
	}
}

func (c *agyReplayLatestReplyCollector) LatestReply() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastTurnReply
}

// reusableClaudeSession reports whether this process-resident ClaudeHost has
// already resumed the session in the current runtime generation. Frontend
// bindings then reuse that one host-side session instead of issuing a second
// session/resume for the same durable session.
func (a *ACPAgent) reusableClaudeSession(sessionID string, cwd string) (bool, error) {
	return a.reusableManagedACPSession(sessionID, cwd)
}

// reusableManagedACPSession reports whether this process-resident host has
// already resumed the session in the current runtime generation.
func (a *ACPAgent) reusableManagedACPSession(sessionID string, protocolCwd string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	generation := a.legacyRuntimeGeneration
	if generation == 0 {
		return false, nil
	}
	loaded, ok := a.claudeLoadedSessions[sessionID]
	if !ok || loaded.Generation != generation {
		return false, nil
	}
	if loaded.Cwd != protocolCwd {
		return false, fmt.Errorf(
			"ACP Host 中 sessionId %q 的工作目录不一致: %q != %q",
			sessionID, loaded.Cwd, protocolCwd,
		)
	}
	return true, nil
}

// validateACPObjectResult 要求事务型 ACP 调用返回非 null JSON object。
func validateACPObjectResult(result json.RawMessage, method string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(result, &object); err != nil || object == nil {
		return fmt.Errorf("%s result 必须是非 null JSON object", method)
	}
	return nil
}

func findClaudeSession(sessions []ClaudeSession, sessionID string) (ClaudeSession, bool) {
	for _, session := range sessions {
		if session.ID == sessionID {
			return session, true
		}
	}
	return ClaudeSession{}, false
}

func findACPSessionEntry(sessions []ACPSessionEntry, sessionID string) (ACPSessionEntry, bool) {
	for _, session := range sessions {
		if session.ID == sessionID {
			return session, true
		}
	}
	return ACPSessionEntry{}, false
}
