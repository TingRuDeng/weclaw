package messaging

import (
	"context"
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/observability"
	"github.com/google/uuid"
)

const (
	controlCodexWatchPoll        = 300 * time.Millisecond
	controlCodexIdlePoll         = 800 * time.Millisecond
	controlCodexProgressLimit    = 24
	controlCodexStateReadTimeout = 5 * time.Second
)

var controlCodexAcceptTimeout = 30 * time.Second

type codexControlTarget struct {
	ThreadID       string
	ConversationID string
	WorkspaceRoot  string
	RouteUserID    string
	AgentName      string
	Agent          agent.Agent
}

type codexControlEntry struct {
	ThreadID       string
	ConversationID string
	WorkspaceRoot  string
	RouteUserID    string
	AgentName      string
	UpdatedAt      string
	Title          string
}

func (h *Handler) codexControlAgentName(threadID string) string {
	threadID = strings.TrimSpace(threadID)
	if threadID != "" {
		for _, entry := range h.codexControlEntries() {
			if entry.ThreadID == threadID && strings.TrimSpace(entry.AgentName) != "" {
				return entry.AgentName
			}
		}
	}
	if name, ok := h.codexAgentName(); ok {
		return name
	}
	return ""
}

func (h *Handler) retainMobileCodexThreadReferenceWithAgent(ctx context.Context, threadID string, agentName string) (func(), error) {
	threadID = strings.TrimSpace(threadID)
	if h == nil || threadID == "" {
		return func() {}, nil
	}
	if strings.TrimSpace(agentName) == "" {
		agentName = h.codexControlAgentName(threadID)
	}
	lockCtx, cancel := context.WithTimeout(normalizeContext(ctx), h.codexThreadControlTimeoutValue())
	defer cancel()
	unlock, err := h.lockCodexThreadControlContext(lockCtx, threadID)
	if err != nil {
		return nil, err
	}
	release := h.retainMobileCodexThreadReferenceLocked(threadID, agentName)
	unlock()
	return release, nil
}

func (h *Handler) retainMobileCodexThreadReferenceLocked(threadID string, agentName string) func() {
	threadID = strings.TrimSpace(threadID)
	if h == nil || threadID == "" {
		return func() {}
	}
	h.mobileCodexRefsMu.Lock()
	if h.mobileCodexRefs == nil {
		h.mobileCodexRefs = make(map[string]int)
	}
	h.mobileCodexRefs[threadID]++
	if strings.TrimSpace(agentName) != "" {
		if h.mobileCodexRefAgents == nil {
			h.mobileCodexRefAgents = make(map[string]string)
		}
		h.mobileCodexRefAgents[threadID] = strings.TrimSpace(agentName)
	}
	h.mobileCodexRefsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.releaseMobileCodexThreadReference(threadID)
		})
	}
}

func (h *Handler) releaseMobileCodexThreadReference(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if h == nil || threadID == "" {
		return
	}
	ctx, cancel := h.codexThreadControlContext(context.Background())
	defer cancel()
	unlock, err := h.lockCodexThreadControlContext(ctx, threadID)
	if err != nil {
		log.Printf("[mobile] 等待手机 Codex 观察引用释放锁失败 thread=%q: %v", threadID, err)
		h.mobileCodexRefsMu.Lock()
		count := h.mobileCodexRefs[threadID]
		if count <= 1 {
			delete(h.mobileCodexRefs, threadID)
			delete(h.mobileCodexRefAgents, threadID)
		} else {
			h.mobileCodexRefs[threadID] = count - 1
		}
		h.mobileCodexRefsMu.Unlock()
		return
	}
	defer unlock()
	last := false
	agentName := ""
	h.mobileCodexRefsMu.Lock()
	count := h.mobileCodexRefs[threadID]
	if count <= 1 {
		delete(h.mobileCodexRefs, threadID)
		agentName = h.mobileCodexRefAgents[threadID]
		delete(h.mobileCodexRefAgents, threadID)
		last = true
	} else {
		h.mobileCodexRefs[threadID] = count - 1
	}
	h.mobileCodexRefsMu.Unlock()
	if !last {
		return
	}
	if strings.TrimSpace(agentName) == "" {
		agentName = h.codexControlAgentName(threadID)
	}
	if strings.TrimSpace(agentName) == "" {
		return
	}
	ag := h.AgentByName(agentName)
	subscription, ok := ag.(agent.CodexThreadSubscriptionAgent)
	if !ok {
		return
	}
	expectedVersion := uint64(0)
	if versioned, ok := subscription.(agent.CodexThreadVersionedSubscriptionAgent); ok {
		expectedVersion = versioned.CodexThreadSubscriptionVersion(threadID)
	}
	if _, err := h.unsubscribeCodexThreadIfUnusedLocked(ctx, subscription, threadID, expectedVersion, ""); err != nil {
		log.Printf("[mobile] 手机 Codex 观察引用释放后退订失败 thread=%q: %v", threadID, err)
	}
}

func (h *Handler) hasMobileCodexThreadReference(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if h == nil || threadID == "" {
		return false
	}
	h.mobileCodexRefsMu.Lock()
	defer h.mobileCodexRefsMu.Unlock()
	return h.mobileCodexRefs[threadID] > 0
}

// RetainMobileCodexThreadReference 供测试与调用方显式模拟手机观察引用。
func (h *Handler) RetainMobileCodexThreadReference(threadID string) func() {
	ctx, cancel := context.WithTimeout(context.Background(), h.codexThreadControlTimeoutValue())
	defer cancel()
	release, err := h.retainMobileCodexThreadReferenceWithAgent(ctx, threadID, h.codexControlAgentName(threadID))
	if err != nil {
		log.Printf("[mobile] 获取手机 Codex 观察引用失败 thread=%q: %v", threadID, err)
		return func() {}
	}
	return release
}

// HasMobileCodexThreadReference 报告当前是否存在手机端对指定 thread 的活跃观察引用。
func (h *Handler) HasMobileCodexThreadReference(threadID string) bool {
	return h.hasMobileCodexThreadReference(threadID)
}

func codexControlCapabilities(ag agent.Agent) Capabilities {
	if provider, ok := ag.(interface{ CodexMobileControlCapability() (bool, string) }); ok {
		allowed, reason := provider.CodexMobileControlCapability()
		if !allowed {
			return Capabilities{Reason: firstNonBlank(reason, "runtime_not_controllable")}
		}
	}
	return FullMobileCapabilities()
}

func (h *Handler) codexControlEntries() []codexControlEntry {
	entries := make(map[string]codexControlEntry)
	store := h.ensureCodexSessions()
	store.mu.Lock()
	for bindingKey, binding := range store.bindings {
		routeUserID := routeUserIDFromCodexBindingKey(bindingKey)
		agentName := agentNameFromBindingKey(bindingKey)
		if agentName == "" {
			continue
		}
		for workspaceRoot, session := range binding.Workspaces {
			threadID := strings.TrimSpace(session.ThreadID)
			if threadID == "" || session.PendingNewThread || codexWorkspaceReleaseIntent(session) {
				continue
			}
			if _, archived := store.archived[threadID]; archived {
				continue
			}
			workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
			if workspaceRoot == "" {
				continue
			}
			if _, exists := entries[threadID]; exists {
				continue
			}
			entries[threadID] = codexControlEntry{
				ThreadID: threadID, ConversationID: buildCodexConversationID(routeUserID, agentName, workspaceRoot),
				WorkspaceRoot: workspaceRoot, RouteUserID: routeUserID, AgentName: agentName,
				UpdatedAt: strings.TrimSpace(session.UpdatedAt), Title: threadID,
			}
		}
	}
	store.mu.Unlock()

	h.tasks.mu.Lock()
	for _, task := range h.tasks.active {
		task.mu.Lock()
		threadID := strings.TrimSpace(task.codexThreadID)
		entry := codexControlEntry{
			ThreadID: threadID, ConversationID: strings.TrimSpace(task.conversationID),
			WorkspaceRoot: strings.TrimSpace(task.workspaceRoot),
			RouteUserID:   strings.TrimSpace(task.routeUserID),
			AgentName:     strings.TrimSpace(task.agentName),
			UpdatedAt:     task.startedAt.UTC().Format(time.RFC3339),
			Title:         previewPendingCodexMessage(task.preview),
		}
		task.mu.Unlock()
		if threadID == "" {
			continue
		}
		if existing, ok := entries[threadID]; ok {
			if existing.ConversationID == "" {
				existing.ConversationID = entry.ConversationID
			}
			if existing.AgentName == "" {
				existing.AgentName = entry.AgentName
			}
			if existing.WorkspaceRoot == "" {
				existing.WorkspaceRoot = entry.WorkspaceRoot
			}
			if entry.Title != "" && (existing.Title == "" || existing.Title == threadID) {
				existing.Title = entry.Title
			}
			if entry.UpdatedAt > existing.UpdatedAt {
				existing.UpdatedAt = entry.UpdatedAt
			}
			entries[threadID] = existing
			continue
		}
		entries[threadID] = entry
	}
	h.tasks.mu.Unlock()

	result := make([]codexControlEntry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].UpdatedAt == result[j].UpdatedAt {
			return result[i].ThreadID < result[j].ThreadID
		}
		return result[i].UpdatedAt > result[j].UpdatedAt
	})
	return result
}

func (h *Handler) codexAgentForControl(ctx context.Context, preferred string) (string, agent.Agent, error) {
	name := strings.TrimSpace(preferred)
	if name == "" {
		if configured, ok := h.codexAgentName(); ok {
			name = configured
		}
	}
	if name == "" {
		return "", nil, ErrControlDaemonUnavailable
	}
	if ag := h.AgentByName(name); ag != nil {
		return name, ag, nil
	}
	startCtx, cancel := context.WithTimeout(ctx, controlCodexStateReadTimeout)
	defer cancel()
	ag, err := h.EnsureAgentStarted(startCtx, name)
	if err != nil || ag == nil {
		return name, nil, ErrControlDaemonUnavailable
	}
	return name, ag, nil
}

func (h *Handler) resolveCodexControlTarget(ctx context.Context, threadID string) (codexControlTarget, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return codexControlTarget{}, ErrControlInvalidRequest
	}
	var found *codexControlEntry
	for _, entry := range h.codexControlEntries() {
		if entry.ThreadID == threadID {
			copy := entry
			found = &copy
			break
		}
	}
	if found == nil {
		return codexControlTarget{}, ErrControlSessionNotFound
	}
	agentName, ag, err := h.codexAgentForControl(ctx, found.AgentName)
	if err != nil {
		return codexControlTarget{}, err
	}
	if found.AgentName == "" {
		found.AgentName = agentName
	}
	if found.RouteUserID == "" {
		found.RouteUserID = "mobile"
	}
	if found.WorkspaceRoot == "" {
		found.WorkspaceRoot = h.codexWorkspaceRoot(agentName)
	}
	if found.ConversationID == "" {
		found.ConversationID = buildCodexConversationID(found.RouteUserID, found.AgentName, found.WorkspaceRoot)
	}
	return codexControlTarget{
		ThreadID: found.ThreadID, ConversationID: found.ConversationID,
		WorkspaceRoot: found.WorkspaceRoot, RouteUserID: found.RouteUserID,
		AgentName: found.AgentName, Agent: ag,
	}, nil
}

func readCodexControlState(ctx context.Context, ag agent.Agent, target codexControlTarget) (agent.CodexThreadState, []agent.ProgressEvent, error) {
	callCtx, cancel := context.WithTimeout(ctx, controlCodexStateReadTimeout)
	defer cancel()
	if snapshotAgent, ok := ag.(agent.CodexThreadProgressSnapshotAgent); ok {
		state, progress, err := snapshotAgent.ReadCodexThreadProgressSnapshot(callCtx, target.ConversationID, target.ThreadID)
		if err == nil {
			return state, progress, nil
		}
		if _, validation := ag.(agent.CodexThreadValidationAgent); !validation {
			return agent.CodexThreadState{}, nil, err
		}
	}
	if runtimeAgent, ok := ag.(agent.CodexThreadRuntimeAgent); ok {
		state, err := runtimeAgent.ReadCodexThreadState(callCtx, target.ConversationID, target.ThreadID)
		return state, nil, err
	}
	if validation, ok := ag.(agent.CodexThreadValidationAgent); ok {
		state, err := validation.ValidateCodexThread(callCtx, target.ConversationID, target.ThreadID)
		return state, nil, err
	}
	return agent.CodexThreadState{}, nil, ErrControlDaemonUnavailable
}

func codexStateValue(state agent.CodexThreadState) string {
	if strings.EqualFold(strings.TrimSpace(state.ThreadStatus), "systemError") ||
		strings.EqualFold(strings.TrimSpace(state.LastTurnStatus), "failed") {
		return ControlStateFailed
	}
	if state.Active {
		return ControlStateRunning
	}
	return ControlStateIdle
}

func codexAttentionValue(state agent.CodexThreadState) string {
	switch {
	case state.WaitingOnApproval:
		return ControlAttentionApproval
	case state.WaitingOnUserInput:
		return ControlAttentionInput
	default:
		return ControlAttentionNone
	}
}

func progressFromCodexEvents(events []agent.ProgressEvent) []string {
	progress := make([]string, 0, len(events))
	for _, event := range events {
		if text := strings.TrimSpace(event.DisplayText()); text != "" {
			progress = appendControlProgress(progress, text)
		}
	}
	return progress
}

func codexSessionMessages(messages []agent.CodexThreadMessage) []SessionMessage {
	if len(messages) == 0 {
		return nil
	}
	result := make([]SessionMessage, 0, len(messages))
	for _, message := range messages {
		result = appendSessionMessage(result, SessionMessage{
			ID: message.ID, Role: message.Role, Text: message.Text, TurnID: message.TurnID,
		})
	}
	return result
}

// mergeCodexSessionMessages 按稳定 ID 合并多轮历史；ID 为空时回退到 (TurnID, Role)。
func mergeCodexSessionMessages(existing []SessionMessage, incoming []SessionMessage) []SessionMessage {
	result := copySessionMessages(existing)
	for _, raw := range incoming {
		message := SessionMessage{
			ID:     strings.TrimSpace(raw.ID),
			Role:   strings.TrimSpace(raw.Role),
			Text:   strings.TrimSpace(raw.Text),
			TurnID: strings.TrimSpace(raw.TurnID),
		}
		if message.Role == "" || message.Text == "" {
			continue
		}
		match := -1
		if message.ID != "" {
			for index := range result {
				if strings.TrimSpace(result[index].ID) == message.ID {
					match = index
					break
				}
			}
		}
		if match < 0 && message.TurnID != "" {
			for index := range result {
				if strings.TrimSpace(result[index].TurnID) == message.TurnID &&
					strings.EqualFold(strings.TrimSpace(result[index].Role), message.Role) {
					match = index
					break
				}
			}
		}
		if match >= 0 {
			result[match].Text = message.Text
			if message.ID != "" {
				result[match].ID = message.ID
			}
			if message.TurnID != "" {
				result[match].TurnID = message.TurnID
			}
			if message.Role != "" {
				result[match].Role = message.Role
			}
			continue
		}
		result = append(result, message)
	}
	return trimSessionMessages(result)
}

func upsertAssistantSessionMessage(messages []SessionMessage, turnID string, text string) []SessionMessage {
	turnID = strings.TrimSpace(turnID)
	text = strings.TrimSpace(text)
	if text == "" {
		return messages
	}
	result := copySessionMessages(messages)
	if turnID != "" {
		for index := range result {
			if result[index].Role == "assistant" && strings.TrimSpace(result[index].TurnID) == turnID {
				result[index].Text = text
				return result
			}
		}
	} else if len(result) > 0 {
		last := result[len(result)-1]
		if last.Role == "assistant" && strings.TrimSpace(last.Text) == text {
			return result
		}
	}
	return appendSessionMessage(result, SessionMessage{Role: "assistant", Text: text, TurnID: turnID})
}

func appendControlProgress(progress []string, text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return progress
	}
	progress = append(progress, text)
	if len(progress) > controlCodexProgressLimit {
		progress = progress[len(progress)-controlCodexProgressLimit:]
	}
	return progress
}

func (c *ControlFacade) refreshCodexSnapshot(ctx context.Context, session *controlSession) (SessionSnapshot, error) {
	target, err := c.h.resolveCodexControlTarget(ctx, session.key.ID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	state, progressEvents, err := readCodexControlState(ctx, target.Agent, target)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return SessionSnapshot{}, ErrControlDaemonUnavailable
		}
		return SessionSnapshot{}, ErrControlDaemonUnavailable
	}
	caps := codexControlCapabilities(target.Agent)
	session.mu.Lock()
	previous := session.snapshot
	previousMessages := copySessionMessages(previous.Messages)
	session.mu.Unlock()

	var historyMessages []SessionMessage
	if len(previousMessages) == 0 {
		if historyAgent, ok := target.Agent.(agent.CodexThreadHistoryAgent); ok {
			historyCtx, cancelHistory := context.WithTimeout(ctx, controlCodexStateReadTimeout)
			messages, historyErr := historyAgent.ReadCodexThreadRecentMessages(
				historyCtx, target.ConversationID, target.ThreadID, 10,
			)
			cancelHistory()
			if historyErr == nil {
				historyMessages = codexSessionMessages(messages)
			}
		}
	}

	session.mu.Lock()
	previous = session.snapshot
	previousMessages = copySessionMessages(previous.Messages)
	baseMessages := mergeCodexSessionMessages(previousMessages, historyMessages)
	snapshot := SessionSnapshot{
		Kind: ControlKindCodex, ID: target.ThreadID, Title: target.ThreadID,
		Workspace: target.WorkspaceRoot, State: codexStateValue(state),
		Attention: codexAttentionValue(state), RunState: state.ThreadStatus,
		UpdatedAt: previous.UpdatedAt, LatestReply: firstNonBlank(state.LastAgentMessageText, previous.LatestReply),
		Progress: progressFromCodexEvents(progressEvents), ActiveTurnID: state.ActiveTurnID,
		Capabilities: caps, Respondable: caps.Respond,
	}
	if len(state.RecentMessages) > 0 {
		snapshot.Messages = mergeCodexSessionMessages(
			baseMessages, codexSessionMessages(state.RecentMessages),
		)
	} else if len(baseMessages) > 0 {
		if len(historyMessages) > 0 || !state.LastTurnBodyLoaded {
			snapshot.Messages = copySessionMessages(baseMessages)
		}
	}
	if snapshot.Progress == nil && len(previous.Progress) > 0 && state.Active {
		snapshot.Progress = append([]string(nil), previous.Progress...)
	}
	if len(session.interactions) > 0 {
		for _, pending := range session.interactions {
			if pending.Kind == "approval" {
				snapshot.Attention = ControlAttentionApproval
				break
			}
			if pending.Kind == "user_input" {
				snapshot.Attention = ControlAttentionInput
			}
		}
	}
	if snapshot.State == ControlStateFailed && snapshot.Attention == ControlAttentionNone {
		snapshot.Attention = ControlAttentionNone
	}
	session.setSnapshotLocked(snapshot)
	current := session.snapshot
	session.mu.Unlock()
	return current, nil
}

func (c *ControlFacade) codexInbox(ctx context.Context) ([]InboxItem, SourceHealth, error) {
	entries := c.h.codexControlEntries()
	configured := ""
	if name, ok := c.h.codexAgentName(); ok {
		configured = name
	}
	if configured == "" && len(entries) > 0 {
		configured = entries[0].AgentName
	}
	_, ag, err := c.h.codexAgentForControl(ctx, configured)
	if err != nil {
		return nil, SourceHealth{Status: ControlStateUnavailable, Available: false, ErrorCode: "daemon_unavailable"}, nil
	}
	items := make([]InboxItem, 0, len(entries))
	failures := 0
	for _, entry := range entries {
		target := codexControlTarget{
			ThreadID: entry.ThreadID, ConversationID: entry.ConversationID,
			WorkspaceRoot: entry.WorkspaceRoot, RouteUserID: entry.RouteUserID,
			AgentName: entry.AgentName, Agent: ag,
		}
		state, _, readErr := readCodexControlState(ctx, ag, target)
		item := InboxItem{
			Kind: ControlKindCodex, ID: entry.ThreadID, Title: firstNonBlank(entry.Title, entry.ThreadID),
			Workspace: entry.WorkspaceRoot, State: ControlStateIdle, Attention: ControlAttentionNone,
			UpdatedAt: entry.UpdatedAt,
		}
		if readErr != nil {
			failures++
			item.State = ControlStateUnavailable
		} else {
			item.State = codexStateValue(state)
			item.Attention = codexAttentionValue(state)
			if state.LastAgentMessageText != "" && (item.Title == "" || item.Title == entry.ThreadID) {
				item.Title = previewPendingCodexMessage(state.LastAgentMessageText)
			}
		}
		items = append(items, item)
	}
	health := SourceHealth{Status: "ok", Available: true}
	if len(items) > 0 && failures == len(items) {
		health = SourceHealth{Status: ControlStateUnavailable, Available: false, ErrorCode: "daemon_unavailable"}
	} else if failures > 0 {
		health = SourceHealth{Status: "degraded", Available: true, ErrorCode: "daemon_unavailable"}
	}
	return items, health, nil
}

func (c *ControlFacade) ListInbox(ctx context.Context) InboxSnapshot {
	result := InboxSnapshot{Sources: map[string]SourceHealth{}}
	antigravityItems, antigravityHealth := c.antigravityInbox(ctx)
	result.Sources[ControlKindAntigravity] = antigravityHealth
	codexItems, codexHealth, _ := c.codexInbox(ctx)
	result.Sources[ControlKindCodex] = codexHealth
	agyItems, agyHealth := c.agyInbox(ctx)
	result.Sources[ControlKindAgy] = agyHealth
	result.Items = append(result.Items, codexItems...)
	result.Items = append(result.Items, antigravityItems...)
	result.Items = append(result.Items, agyItems...)
	sort.SliceStable(result.Items, func(i, j int) bool {
		left, right := result.Items[i], result.Items[j]
		leftPriority, rightPriority := inboxItemPriority(left), inboxItemPriority(right)
		if leftPriority != rightPriority {
			return leftPriority < rightPriority
		}
		leftTime, leftErr := time.Parse(time.RFC3339, left.UpdatedAt)
		rightTime, rightErr := time.Parse(time.RFC3339, right.UpdatedAt)
		if leftErr == nil && rightErr == nil {
			if !leftTime.Equal(rightTime) {
				return leftTime.After(rightTime)
			}
		} else if left.UpdatedAt != right.UpdatedAt {
			return left.UpdatedAt > right.UpdatedAt
		}
		if left.Kind != right.Kind {
			return left.Kind < right.Kind
		}
		return left.ID < right.ID
	})
	if result.Items == nil {
		result.Items = []InboxItem{}
	}
	return result
}

func inboxItemPriority(item InboxItem) int {
	if item.Attention != "" && item.Attention != ControlAttentionNone {
		return 0
	}
	if item.State == ControlStateRunning || item.State == ControlStateCancelling {
		return 1
	}
	return 2
}

func (c *ControlFacade) runCodexObserver(session *controlSession) {
	for {
		if c.ctx.Err() != nil {
			return
		}
		session.mu.Lock()
		observe := session.shouldObserveLocked()
		busy := session.codexWatcherBusy
		session.mu.Unlock()
		if !observe {
			return
		}
		if busy {
			if _, err := session.refreshSnapshot(c.ctx); err != nil {
				session.publish("sync.degraded", map[string]any{"code": "daemon_unavailable"})
			}
			if !waitControlObserver(c, session, controlCodexWatchPoll) {
				return
			}
			continue
		}
		snapshot, err := session.refreshSnapshot(c.ctx)
		if err != nil {
			session.publish("sync.degraded", map[string]any{"code": "daemon_unavailable"})
			if !waitControlObserver(c, session, controlCodexIdlePoll) {
				return
			}
			continue
		}
		if !snapshot.Capabilities.Send {
			if !waitControlObserver(c, session, controlCodexIdlePoll) {
				return
			}
			continue
		}
		if snapshot.State == ControlStateRunning && snapshot.ActiveTurnID != "" {
			c.watchCodexActiveTurn(session, snapshot.ActiveTurnID)
			continue
		}
		if !waitControlObserver(c, session, controlCodexIdlePoll) {
			return
		}
	}
}

func (c *ControlFacade) watchCodexActiveTurn(session *controlSession, turnID string) {
	target, err := c.h.resolveCodexControlTarget(c.ctx, session.key.ID)
	if err != nil {
		session.publish("sync.degraded", map[string]any{"code": "daemon_unavailable"})
		_ = waitControlObserver(c, session, controlCodexIdlePoll)
		return
	}
	session.mu.Lock()
	if session.codexWatcherBusy {
		session.mu.Unlock()
		return
	}
	session.codexWatcherBusy = true
	if session.snapshot.ActiveTurnID != turnID {
		session.snapshot.ActiveTurnID = turnID
		session.broadcastLocked("turn.started", map[string]any{"turnId": turnID})
	}
	session.snapshot.State = ControlStateRunning
	session.mu.Unlock()
	defer func() {
		session.mu.Lock()
		if session.codexWatcherBusy {
			session.codexWatcherBusy = false
		}
		session.mu.Unlock()
	}()

	watchCtx, watchCancel := context.WithCancel(c.ctx)
	defer watchCancel()
	interactionCtx := c.codexInteractionContext(watchCtx, session)
	resultCh := make(chan codexWatchOutcome, 1)
	go func() {
		text, watchErr := watchCodexThreadTurn(interactionCtx, target, turnID, func(event agent.ProgressEvent) {
			c.recordCodexProgress(session, event)
		})
		resultCh <- codexWatchOutcome{text: text, err: watchErr}
	}()
	ticker := time.NewTicker(controlCodexWatchPoll)
	defer ticker.Stop()
	for {
		select {
		case outcome := <-resultCh:
			var interrupted *agent.CodexTurnInterruptedError
			if errors.As(outcome.err, &interrupted) {
				c.handleInterruptedCodexRun(session, turnID, interrupted, c.ctx)
			} else {
				c.finishCodexWatch(session, turnID, outcome)
			}
			return
		case <-ticker.C:
			session.mu.Lock()
			observe := session.shouldObserveLocked()
			session.mu.Unlock()
			if !observe {
				watchCancel()
				return
			}
		case <-session.wake:
			session.mu.Lock()
			observe := session.shouldObserveLocked()
			session.mu.Unlock()
			if !observe {
				watchCancel()
				return
			}
		case <-c.ctx.Done():
			watchCancel()
			return
		}
	}
}

type codexWatchOutcome struct {
	text string
	err  error
}

func watchCodexThreadTurn(
	ctx context.Context,
	target codexControlTarget,
	turnID string,
	onProgress func(agent.ProgressEvent),
) (string, error) {
	if structured, ok := target.Agent.(agent.CodexExpectedStructuredThreadRuntimeAgent); ok {
		return structured.WatchCodexThreadEventsForTurn(ctx, target.ConversationID, target.ThreadID, turnID, onProgress)
	}
	if structured, ok := target.Agent.(agent.CodexStructuredThreadRuntimeAgent); ok {
		return structured.WatchCodexThreadEvents(ctx, target.ConversationID, target.ThreadID, onProgress)
	}
	if expected, ok := target.Agent.(agent.CodexExpectedThreadRuntimeAgent); ok {
		return expected.WatchCodexThreadForTurn(ctx, target.ConversationID, target.ThreadID, turnID, textProgressCallback(onProgress))
	}
	if runtimeAgent, ok := target.Agent.(agent.CodexThreadRuntimeAgent); ok {
		return runtimeAgent.WatchCodexThread(ctx, target.ConversationID, target.ThreadID, textProgressCallback(onProgress))
	}
	return "", ErrControlDaemonUnavailable
}

func (c *ControlFacade) recordCodexProgress(session *controlSession, event agent.ProgressEvent) {
	text := strings.TrimSpace(event.DisplayText())
	if text == "" {
		return
	}
	session.mu.Lock()
	progress := appendControlProgress(session.snapshot.Progress, text)
	session.snapshot.Progress = progress
	session.broadcastLocked("turn.progress", map[string]any{
		"text": text, "progress": append([]string(nil), progress...),
	})
	session.mu.Unlock()
}

func (c *ControlFacade) finishCodexWatch(session *controlSession, turnID string, outcome codexWatchOutcome) {
	session.mu.Lock()
	session.codexWatcherBusy = false
	session.mobileActive = false
	snapshot := session.snapshot
	snapshot.ActiveTurnID = ""
	if outcome.err == nil {
		if strings.TrimSpace(outcome.text) != "" {
			snapshot.LatestReply = outcome.text
			snapshot.Messages = upsertAssistantSessionMessage(snapshot.Messages, turnID, outcome.text)
			session.broadcastLocked("turn.reply", map[string]any{"turnId": turnID, "text": outcome.text})
		}
		snapshot.State = ControlStateIdle
		snapshot.Attention = ControlAttentionNone
		snapshot.Progress = nil
		session.setSnapshotLocked(snapshot)
		session.resolveAllInteractionsLocked("turn_terminal")
		session.broadcastLocked("turn.terminal", map[string]any{
			"turnId": turnID, "state": ControlStateIdle, "reply": outcome.text,
		})
	} else if errors.Is(outcome.err, context.Canceled) || errors.Is(outcome.err, agent.ErrCodexObserverDetached) {
		snapshot.State = ControlStateIdle
		session.setSnapshotLocked(snapshot)
	} else {
		code := "daemon_unavailable"
		if errors.Is(outcome.err, agent.ErrCodexInputDeliveryUnknown) || errors.Is(outcome.err, agent.ErrCodexInputDeliveryUnconfirmed) {
			code = "delivery_unknown"
		} else if errors.Is(outcome.err, agent.ErrCodexRuntimeConflict) || errors.Is(outcome.err, agent.ErrCodexWriterBusy) {
			code = "conversation_busy"
		}
		snapshot.State = ControlStateFailed
		snapshot.Attention = ControlAttentionNone
		session.setSnapshotLocked(snapshot)
		session.resolveAllInteractionsLocked("turn_terminal")
		session.broadcastLocked("turn.terminal", map[string]any{
			"turnId": turnID, "state": ControlStateFailed, "code": code,
		})
	}
	session.mu.Unlock()
}

func (s *controlSession) resolveAllInteractionsLocked(status string) {
	for id, pending := range s.interactions {
		if pending != nil && pending.ActiveAttempt != nil {
			select {
			case pending.ActiveAttempt.result <- ErrInteractionResolved:
			default:
			}
			pending.ActiveAttempt = nil
			pending.Resolving = false
		}
		delete(s.interactions, id)
		s.resolved[id] = status
		s.broadcastLocked("interaction.resolved", map[string]any{"interactionId": id, "status": status})
	}
	if len(s.interactions) == 0 {
		s.snapshot.Attention = ControlAttentionNone
	}
}

func (c *ControlFacade) SendCodexMessage(ctx context.Context, id string, text string, clientMessageID string) (SendResult, error) {
	id = strings.TrimSpace(id)
	text = strings.TrimSpace(text)
	if id == "" || text == "" {
		return SendResult{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindCodex, ID: id})
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}
	if c.h.tasksDraining() {
		return SendResult{}, ErrControlRuntimeDraining
	}
	if flight := session.lookupInflight(clientMessageID); flight != nil {
		return waitControlInflight(ctx, flight)
	}
	target, err := c.h.resolveCodexControlTarget(ctx, id)
	if err != nil {
		return SendResult{}, err
	}
	caps := codexControlCapabilities(target.Agent)
	if !caps.Send {
		return SendResult{}, ErrRuntimeNotControllable
	}
	liveAgent, ok := target.Agent.(agent.CodexLiveRuntimeAgent)
	if !ok {
		return SendResult{}, ErrRuntimeNotControllable
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, 10*time.Second)
	unlock, err := c.h.lockCodexThreadControlContext(lockCtx, id)
	cancelLock()
	if err != nil {
		return SendResult{}, ErrConversationBusy
	}
	unlockHeld := true
	defer func() {
		if unlockHeld {
			unlock()
		}
	}()
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}
	if flight := session.lookupInflight(clientMessageID); flight != nil {
		unlock()
		unlockHeld = false
		return waitControlInflight(ctx, flight)
	}
	state, _, stateErr := readCodexControlState(ctx, target.Agent, target)
	if stateErr != nil {
		return SendResult{}, ErrControlDaemonUnavailable
	}
	_ = state
	route := codexConversationRoute{
		bindingKey:    codexBindingKey(target.RouteUserID, target.AgentName),
		workspaceRoot: target.WorkspaceRoot, conversationID: target.ConversationID, threadID: target.ThreadID,
	}
	request := c.h.buildCodexRuntimeRequestForTurn(route, target.ThreadID)
	taskHandle, taskCtx, err := c.beginMobileTask(ctx, "mobile:codex:"+id+"\x00"+uuid.NewString(), activeTaskMeta{
		owner: "mobile", routeUserID: target.RouteUserID, agentName: target.AgentName,
		message: text, codexThreadID: id, trace: observability.TraceContext{ConversationID: target.ConversationID},
		workspaceRoot: target.WorkspaceRoot,
	})
	if err != nil {
		return SendResult{}, err
	}
	refRelease := c.h.retainMobileCodexThreadReferenceLocked(id, target.AgentName)
	var refOnce sync.Once
	releaseRef := func() { refOnce.Do(refRelease) }
	serviceCtx := c.codexInteractionContext(taskCtx, session)
	session.mu.Lock()
	flight, owned := session.beginInflightLocked(clientMessageID)
	if !owned {
		session.mu.Unlock()
		taskHandle.finish()
		releaseRef()
		return waitControlInflight(ctx, flight)
	}
	session.mobileActive = true
	session.codexWatcherBusy = true
	session.snapshot.State = ControlStateRunning
	session.snapshot.Attention = ControlAttentionNone
	session.snapshot.Progress = nil
	startObserver := !session.observerRunning
	if startObserver {
		session.observerRunning = true
		session.observerDone = make(chan struct{})
	}
	session.broadcastLocked("turn.input_accepted", map[string]any{
		"clientMessageId": strings.TrimSpace(clientMessageID), "action": "pending",
	})
	session.mu.Unlock()
	if startObserver {
		go session.runObserver()
	}
	unlock()
	unlockHeld = false

	go func() {
		accepted := false
		acceptedTurnID := ""
		accept := func(thread agent.CodexThreadRef, turnID string, action string) error {
			if accepted {
				return nil
			}
			accepted = true
			acceptedTurnID = turnID
			result := SendResult{
				Accepted: true, Action: action, TurnID: turnID,
				ClientMessageID: strings.TrimSpace(clientMessageID),
			}
			session.resolveInflight(clientMessageID, flight, result, nil, true)
			session.mu.Lock()
			session.snapshot.ActiveTurnID = turnID
			session.snapshot.State = ControlStateRunning
			session.setSnapshotLocked(session.snapshot)
			session.broadcastLocked("turn.started", map[string]any{"turnId": turnID, "action": action})
			session.broadcastLocked("turn.input_accepted", map[string]any{
				"clientMessageId": result.ClientMessageID, "action": action, "turnId": turnID,
			})
			session.mu.Unlock()
			return nil
		}
		reply, runErr := liveAgent.RunCodexTurn(serviceCtx, agent.CodexTurnRequest{
			Runtime: request, Message: text,
			OnProgressEvent: func(event agent.ProgressEvent) {
				c.recordCodexProgress(session, event)
			},
			AttemptID: uuid.NewString(), MessageKey: strings.TrimSpace(clientMessageID),
			OnInputAttempt: c.h.ensureCodexInputAttempts().record,
			OnTurnStarted: func(thread agent.CodexThreadRef, turnID string) error {
				return accept(thread, turnID, "start")
			},
			OnTurnSteered: func(thread agent.CodexThreadRef, turnID string) error {
				return accept(thread, turnID, "steer")
			},
		})
		if !accepted {
			mappedErr := mapCodexControlError(runErr)
			retain := errors.Is(runErr, agent.ErrCodexInputDeliveryUnknown) ||
				errors.Is(runErr, agent.ErrCodexInputDeliveryUnconfirmed) ||
				errors.Is(runErr, context.DeadlineExceeded)
			session.resolveInflight(clientMessageID, flight, SendResult{}, mappedErr, retain)
			session.mu.Lock()
			session.codexWatcherBusy = false
			session.mobileActive = false
			session.snapshot.State = ControlStateIdle
			session.setSnapshotLocked(session.snapshot)
			session.mu.Unlock()
			taskHandle.finish()
			releaseRef()
			return
		}
		turnID := firstNonBlank(acceptedTurnID, func() string {
			session.mu.Lock()
			defer session.mu.Unlock()
			return session.snapshot.ActiveTurnID
		}())
		var interrupted *agent.CodexTurnInterruptedError
		if errors.As(runErr, &interrupted) {
			c.handleInterruptedCodexRun(session, turnID, interrupted, taskCtx)
			taskHandle.finish()
			releaseRef()
			return
		}
		c.finishCodexWatch(session, turnID, codexWatchOutcome{text: reply, err: runErr})
		taskHandle.finish()
		releaseRef()
	}()

	timer := time.NewTimer(controlCodexAcceptTimeout)
	defer timer.Stop()
	for {
		select {
		case <-flight.done:
			return flight.result, flight.err
		case <-ctx.Done():
			select {
			case <-flight.done:
				return flight.result, flight.err
			default:
			}
			session.resolveInflight(clientMessageID, flight, SendResult{}, ErrDeliveryUnknown, true)
			return SendResult{}, ErrDeliveryUnknown
		case <-taskCtx.Done():
			select {
			case <-flight.done:
				return flight.result, flight.err
			default:
			}
			session.resolveInflight(clientMessageID, flight, SendResult{}, ErrDeliveryUnknown, true)
			return SendResult{}, ErrDeliveryUnknown
		case <-timer.C:
			select {
			case <-flight.done:
				return flight.result, flight.err
			default:
			}
			session.resolveInflight(clientMessageID, flight, SendResult{}, ErrDeliveryUnknown, true)
			return SendResult{}, ErrDeliveryUnknown
		}
	}
}

func (c *ControlFacade) handleInterruptedCodexRun(
	session *controlSession,
	fallbackTurnID string,
	interrupted *agent.CodexTurnInterruptedError,
	ctx context.Context,
) {
	if interrupted == nil {
		return
	}
	turnID := firstNonBlank(interrupted.TurnID, fallbackTurnID)
	session.publish("sync.degraded", map[string]any{
		"code": "observation_interrupted", "turnId": turnID,
	})
	result := c.h.reconcileInterruptedCodexTurn(ctx, interrupted, func(event agent.ProgressEvent) {
		c.recordCodexProgress(session, event)
	})
	confirmInterruptedCodexTerminal(interrupted, result)
	if result.Terminal && result.ConfirmedTerminal {
		if result.Failed {
			c.finishCodexWatch(session, turnID, codexWatchOutcome{err: result.Err})
		} else {
			c.finishCodexWatch(session, turnID, codexWatchOutcome{text: result.Final})
		}
		return
	}
	session.publish("sync.degraded", map[string]any{
		"code": "observation_unconfirmed", "turnId": turnID,
	})
	session.mu.Lock()
	session.codexWatcherBusy = false
	session.mobileActive = false
	session.mu.Unlock()
}

func mapCodexControlError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, agent.ErrCodexInputDeliveryUnknown), errors.Is(err, agent.ErrCodexInputDeliveryUnconfirmed):
		return ErrDeliveryUnknown
	case errors.Is(err, agent.ErrCodexWriterBusy), errors.Is(err, agent.ErrCodexRuntimeConflict):
		return ErrConversationBusy
	case errors.Is(err, agent.ErrCodexRuntimeUnavailable), errors.Is(err, ErrControlDaemonUnavailable):
		return ErrControlDaemonUnavailable
	default:
		return ErrDeliveryUnknown
	}
}

func (h *Handler) tasksDraining() bool {
	if h == nil {
		return false
	}
	h.tasks.mu.Lock()
	defer h.tasks.mu.Unlock()
	return h.tasks.draining
}

func (c *ControlFacade) InterruptCodex(ctx context.Context, id string, expectedTurnID string) error {
	id = strings.TrimSpace(id)
	expectedTurnID = strings.TrimSpace(expectedTurnID)
	if id == "" || expectedTurnID == "" {
		return ErrControlInvalidRequest
	}
	target, err := c.h.resolveCodexControlTarget(ctx, id)
	if err != nil {
		return err
	}
	caps := codexControlCapabilities(target.Agent)
	if !caps.Interrupt {
		return ErrRuntimeNotControllable
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, 10*time.Second)
	unlock, err := c.h.lockCodexThreadControlContext(lockCtx, id)
	cancelLock()
	if err != nil {
		return ErrConversationBusy
	}
	defer unlock()
	state, _, err := readCodexControlState(ctx, target.Agent, target)
	if err != nil {
		return ErrControlDaemonUnavailable
	}
	activeTurnID := strings.TrimSpace(state.ActiveTurnID)
	if !state.Active || activeTurnID == "" || activeTurnID != expectedTurnID {
		return ErrTurnChanged
	}
	runtimeAgent, ok := target.Agent.(agent.CodexThreadRuntimeAgent)
	if !ok {
		return ErrRuntimeNotControllable
	}
	if err := runtimeAgent.InterruptCodexThread(ctx, target.ConversationID, target.ThreadID, expectedTurnID); err != nil {
		if errors.Is(err, agent.ErrCodexNoActiveTurn) {
			return ErrTurnChanged
		}
		return ErrControlDaemonUnavailable
	}
	session := c.session(controlSessionKey{Kind: ControlKindCodex, ID: id})
	session.publish("turn.terminal", map[string]any{
		"turnId": expectedTurnID, "state": ControlStateCancelling,
	})
	return nil
}

func (c *ControlFacade) RespondInteraction(ctx context.Context, id string, interactionID string, response InteractionResponse) error {
	return c.RespondSessionInteraction(ctx, ControlKindCodex, id, interactionID, response)
}

// RespondCodexInteraction 保留 Codex 专用调用名，语义与 RespondInteraction 一致。
func (c *ControlFacade) RespondCodexInteraction(ctx context.Context, id string, interactionID string, response InteractionResponse) error {
	return c.RespondSessionInteraction(ctx, ControlKindCodex, id, interactionID, response)
}

// RespondSessionInteraction 按控制面类型提交审批或问答响应。
func (c *ControlFacade) RespondSessionInteraction(
	ctx context.Context,
	kind string,
	id string,
	interactionID string,
	response InteractionResponse,
) error {
	kind = normalizeControlKind(kind)
	id = strings.TrimSpace(id)
	interactionID = strings.TrimSpace(interactionID)
	if kind == "" || id == "" || interactionID == "" {
		return ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: kind, ID: id})
	attempt, err := session.beginInteractionAttempt(interactionID, response)
	if err != nil {
		return err
	}
	select {
	case submitErr := <-attempt.result:
		return submitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InterruptSession 按控制面类型中断当前活动任务。
func (c *ControlFacade) InterruptSession(ctx context.Context, kind string, id string, expectedTurnOrSessionID string) error {
	kind = normalizeControlKind(kind)
	id = strings.TrimSpace(id)
	if kind == "" || id == "" {
		return ErrControlInvalidRequest
	}
	switch kind {
	case ControlKindCodex:
		if strings.TrimSpace(expectedTurnOrSessionID) == "" {
			return ErrControlInvalidRequest
		}
		return c.InterruptCodex(ctx, id, expectedTurnOrSessionID)
	case ControlKindAgy:
		return c.interruptAgy(ctx, id, expectedTurnOrSessionID)
	default:
		return ErrRuntimeNotControllable
	}
}

func validateInteractionResponse(pending *controlPendingInteraction, response InteractionResponse) error {
	if pending == nil {
		return ErrInteractionResolved
	}
	switch pending.Kind {
	case "approval":
		optionID := strings.TrimSpace(response.OptionID)
		if optionID == "" || !pending.Options[optionID] {
			return ErrControlInvalidRequest
		}
		response.OptionID = optionID
	case "user_input":
		if len(response.Answers) == 0 || len(pending.Questions) == 0 {
			return ErrControlInvalidRequest
		}
		for _, question := range pending.Questions {
			values, ok := response.Answers[question.ID]
			if !ok || len(values) == 0 {
				return ErrControlInvalidRequest
			}
			nonEmpty := false
			for _, value := range values {
				if strings.TrimSpace(value) != "" {
					nonEmpty = true
					break
				}
			}
			if !nonEmpty {
				return ErrControlInvalidRequest
			}
			if len(question.Options) > 0 {
				valid := false
				for _, value := range values {
					for _, option := range question.Options {
						if value == option.ID || value == option.Label {
							valid = true
							break
						}
					}
				}
				if !valid {
					return ErrControlInvalidRequest
				}
			}
		}
	default:
		return ErrInteractionResolved
	}
	return nil
}

func (c *ControlFacade) codexInteractionContext(ctx context.Context, session *controlSession) context.Context {
	ctx = agent.ContextWithApprovalHandler(ctx, c.codexApprovalHandler(session))
	return agent.ContextWithUserInputHandler(ctx, c.codexUserInputHandler(session))
}

func (c *ControlFacade) codexApprovalHandler(session *controlSession) agent.ApprovalHandler {
	return func(ctx context.Context, req agent.ApprovalRequest) (string, error) {
		id := uuid.NewString()
		options := make([]InteractionOption, 0, len(req.Options))
		allowed := make(map[string]bool, len(req.Options))
		for _, option := range req.Options {
			options = append(options, InteractionOption{
				ID: option.ID, Label: approvalChoiceLabel(option), Kind: option.Kind,
			})
			allowed[option.ID] = true
		}
		prompt := "Codex 请求审批"
		if operation := strings.TrimSpace(req.Context.Operation); operation != "" {
			prompt = "Codex 请求审批: " + operation
		}
		pending := &controlPendingInteraction{
			Interaction: Interaction{
				ID: id, Kind: "approval", Prompt: prompt, Options: options,
			},
			RequestID: strings.TrimSpace(req.RequestID),
			Options:   allowed,
			Response:  make(chan *controlInteractionAttempt, 1),
		}
		if err := session.registerInteraction(pending); err != nil {
			return "", err
		}
		var resolutionDone <-chan struct{}
		var resolutionErr func() error
		if req.Resolution != nil {
			resolutionDone = req.Resolution.Done()
			resolutionErr = req.Resolution.Err
		}
		for {
			select {
			case attempt := <-pending.Response:
				optionID := strings.TrimSpace(attempt.response.OptionID)
				if req.Submit == nil {
					session.completeInteractionAttempt(id, attempt, pending.Interaction)
					return optionID, nil
				}
				submitErr := req.Submit(ctx, optionID)
				if submitErr == nil {
					session.completeInteractionAttempt(id, attempt, pending.Interaction)
					return optionID, nil
				}
				if errors.Is(submitErr, agent.ErrCodexInteractionResolvedExternally) ||
					errors.Is(submitErr, agent.ErrCodexTurnTerminal) {
					session.resolveInteraction(id, "resolved_externally")
					return "", submitErr
				}
				session.failInteractionAttempt(id, attempt, ErrInteractionSubmitFailed)
			case <-resolutionDone:
				session.resolveInteraction(id, "resolved_externally")
				if resolutionErr != nil {
					if err := resolutionErr(); err != nil {
						return "", err
					}
				}
				return "", agent.ErrCodexInteractionResolvedExternally
			case <-ctx.Done():
				session.clearInteractionWithoutBroadcast(id)
				return "", ctx.Err()
			case <-c.ctx.Done():
				session.clearInteractionWithoutBroadcast(id)
				return "", c.ctx.Err()
			}
		}
	}
}

func (c *ControlFacade) codexUserInputHandler(session *controlSession) agent.UserInputHandler {
	return func(ctx context.Context, req agent.UserInputRequest) (agent.UserInputAnswers, error) {
		id := uuid.NewString()
		questions := make([]InteractionQuestion, 0, len(req.Questions))
		for _, question := range req.Questions {
			options := make([]InteractionOption, 0, len(question.Options))
			for _, option := range question.Options {
				options = append(options, InteractionOption{ID: option.Label, Label: option.Label})
			}
			questions = append(questions, InteractionQuestion{
				ID: question.ID, Header: question.Header, Prompt: question.Prompt, Options: options,
			})
		}
		pending := &controlPendingInteraction{
			Interaction: Interaction{
				ID: id, Kind: "user_input", Prompt: firstNonBlank(questionsPrompt(questions), "Codex 请求回答"),
				Questions: questions,
			},
			RequestID: strings.TrimSpace(req.RequestID),
			Response:  make(chan *controlInteractionAttempt, 1),
		}
		if err := session.registerInteraction(pending); err != nil {
			return nil, err
		}
		var resolutionDone <-chan struct{}
		var resolutionErr func() error
		if req.Resolution != nil {
			resolutionDone = req.Resolution.Done()
			resolutionErr = req.Resolution.Err
		}
		for {
			select {
			case attempt := <-pending.Response:
				answers := make(agent.UserInputAnswers, len(attempt.response.Answers))
				for key, values := range attempt.response.Answers {
					answers[key] = append([]string(nil), values...)
				}
				if req.Submit == nil {
					session.completeInteractionAttempt(id, attempt, pending.Interaction)
					return answers, nil
				}
				submitErr := req.Submit(ctx, answers)
				if submitErr == nil {
					session.completeInteractionAttempt(id, attempt, pending.Interaction)
					return answers, nil
				}
				if errors.Is(submitErr, agent.ErrCodexInteractionResolvedExternally) ||
					errors.Is(submitErr, agent.ErrCodexTurnTerminal) {
					session.resolveInteraction(id, "resolved_externally")
					return nil, submitErr
				}
				session.failInteractionAttempt(id, attempt, ErrInteractionSubmitFailed)
			case <-resolutionDone:
				session.resolveInteraction(id, "resolved_externally")
				if resolutionErr != nil {
					if err := resolutionErr(); err != nil {
						return nil, err
					}
				}
				return nil, agent.ErrCodexInteractionResolvedExternally
			case <-ctx.Done():
				session.clearInteractionWithoutBroadcast(id)
				return nil, ctx.Err()
			case <-c.ctx.Done():
				session.clearInteractionWithoutBroadcast(id)
				return nil, c.ctx.Err()
			}
		}
	}
}

func questionsPrompt(questions []InteractionQuestion) string {
	for _, question := range questions {
		if prompt := strings.TrimSpace(question.Prompt); prompt != "" {
			return prompt
		}
		if header := strings.TrimSpace(question.Header); header != "" {
			return header
		}
	}
	return ""
}
