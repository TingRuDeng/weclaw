package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// 最近历史消息只保留尾部窗口，避免长篇 thread 历史撑大状态快照。
const (
	maxCodexRecentMessages = 20
	maxCodexRecentBytes    = 256 << 10
)

type codexThreadReadResponse struct {
	Thread codexThreadSnapshot `json:"thread"`
}

type codexThreadSnapshot struct {
	ID     string              `json:"id"`
	Name   string              `json:"name"`
	Status codexThreadStatus   `json:"status"`
	Turns  []codexTurnSnapshot `json:"turns"`
}

type codexThreadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags"`
}

type codexTurnSnapshot struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Error  json.RawMessage   `json:"error"`
	Items  []codexThreadItem `json:"items"`
}

type codexThreadItem struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Phase   string          `json:"phase"`
	Text    string          `json:"text"`
	Content json.RawMessage `json:"content"`
}

type codexThreadTurnsListResponse struct {
	Data       []codexTurnSnapshot `json:"data"`
	NextCursor string              `json:"nextCursor"`
}

type codexThreadItemEntry struct {
	TurnID string          `json:"turnId"`
	Item   codexThreadItem `json:"item"`
}

type codexThreadItemsListResponse struct {
	Data       []codexThreadItemEntry `json:"data"`
	NextCursor string                 `json:"nextCursor"`
}

// ValidateCodexThread performs the lightweight pre-commit selection check. A
// private Desktop Host is queried only through verified IPC; every app-server
// topology uses thread/read without resuming, subscribing, or loading turns.
func (a *ACPAgent) ValidateCodexThread(ctx context.Context, conversationID string, threadID string) (CodexThreadState, error) {
	if a.protocol != protocolCodexAppServer {
		return CodexThreadState{}, fmt.Errorf("agent is not codex app-server")
	}
	conversationID = strings.TrimSpace(conversationID)
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return CodexThreadState{}, fmt.Errorf("empty thread id")
	}
	if a.codexDesktopHostSelection && a.codexRuntimeModeSnapshot() == CodexRuntimeDesktop {
		if a.desktopProbe == nil || a.desktopRuntime == nil {
			return CodexThreadState{}, ErrCodexRuntimeUnavailable
		}
		if err := a.desktopProbe.LoadHistory(ctx, CodexThreadRef{
			ConversationID: conversationID, ThreadID: threadID,
		}); err != nil {
			return CodexThreadState{}, err
		}
		state, err := a.desktopRuntime.threadState(threadID)
		return validateCodexThreadSelectionState(threadID, state, err)
	}
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok {
		switch binding.Runtime {
		case CodexRuntimeDesktop:
			if a.desktopProbe == nil || a.desktopRuntime == nil {
				return CodexThreadState{}, ErrCodexRuntimeUnavailable
			}
			if err := a.desktopProbe.LoadHistory(ctx, CodexThreadRef{
				ConversationID: conversationID, ThreadID: threadID,
			}); err != nil {
				return CodexThreadState{}, err
			}
			state, err := a.desktopRuntime.threadState(threadID)
			return validateCodexThreadSelectionState(threadID, state, err)
		case CodexRuntimeUnknown:
			if !a.officialDaemonIsAuthoritativeForUnknownBinding() {
				return CodexThreadState{}, ErrCodexRuntimeUnavailable
			}
		case CodexRuntimeConflict:
			return CodexThreadState{}, ErrCodexRuntimeConflict
		}
	}
	thread, _, _, err := a.readCodexAppServerThreadMetadata(ctx, threadID)
	return validateCodexThreadSelectionState(threadID, codexThreadStateFromSnapshot(thread), err)
}

func validateCodexThreadSelectionState(threadID string, state CodexThreadState, err error) (CodexThreadState, error) {
	if err != nil {
		return CodexThreadState{}, err
	}
	if got := strings.TrimSpace(state.ThreadID); got != "" && got != strings.TrimSpace(threadID) {
		return CodexThreadState{}, fmt.Errorf("Codex Host returned thread %q for target %q", got, threadID)
	}
	if strings.EqualFold(state.ThreadStatus, "systemError") {
		return CodexThreadState{}, &CodexThreadNotWritableError{
			ThreadID:     strings.TrimSpace(threadID),
			ThreadStatus: state.ThreadStatus,
			Phase:        CodexThreadRejectPhaseSelectionValidate,
		}
	}
	return state, nil
}

// ReadCodexThreadState 读取 Codex app-server thread 当前状态，用于接管本地 App 运行中任务。
func (a *ACPAgent) ReadCodexThreadState(ctx context.Context, conversationID string, threadID string) (CodexThreadState, error) {
	if a.protocol != protocolCodexAppServer {
		return CodexThreadState{}, fmt.Errorf("agent is not codex app-server")
	}
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok {
		switch binding.Runtime {
		case CodexRuntimeDesktop:
			if a.desktopRuntime == nil {
				return CodexThreadState{}, ErrCodexRuntimeUnavailable
			}
			return a.desktopRuntime.threadState(threadID)
		case CodexRuntimeUnknown:
			if !a.officialDaemonIsAuthoritativeForUnknownBinding() {
				return CodexThreadState{}, ErrCodexRuntimeUnavailable
			}
		case CodexRuntimeConflict:
			return CodexThreadState{}, ErrCodexRuntimeConflict
		}
	}
	return a.readCodexAppServerThreadState(ctx, threadID)
}

// ReadCodexThreadProgressSnapshot 原子读取活动 turn 状态和当前可见进度，
// 供消息前端在启动长期 watcher 前初始化首张任务卡。
func (a *ACPAgent) ReadCodexThreadProgressSnapshot(ctx context.Context, conversationID string, threadID string) (CodexThreadState, []ProgressEvent, error) {
	if a.protocol != protocolCodexAppServer {
		return CodexThreadState{}, nil, fmt.Errorf("agent is not codex app-server")
	}
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok {
		switch binding.Runtime {
		case CodexRuntimeDesktop:
			if a.desktopRuntime == nil {
				return CodexThreadState{}, nil, ErrCodexRuntimeUnavailable
			}
			state, batch, err := a.desktopRuntime.activeWatchSnapshot(threadID)
			if err == nil && !state.Active {
				// 完整 history 的 revision 屏障成功后，才把空正文解释为真实空结果。
				if err := a.desktopRuntime.LoadHistory(ctx, CodexThreadRef{ThreadID: threadID}); err != nil {
					return CodexThreadState{}, nil, err
				}
				state, batch, err = a.desktopRuntime.activeWatchSnapshot(threadID)
				state.LastTurnBodyLoaded = err == nil
			}
			return state, projectCodexVisibleProgressEvents(batch.Events), err
		case CodexRuntimeUnknown:
			if !a.officialDaemonIsAuthoritativeForUnknownBinding() {
				return CodexThreadState{}, nil, ErrCodexRuntimeUnavailable
			}
		case CodexRuntimeConflict:
			return CodexThreadState{}, nil, ErrCodexRuntimeConflict
		}
	}
	state, snapshot, _, _, err := a.readCodexAppServerThreadSnapshotResult(ctx, threadID, "")
	if err != nil || !state.Active || strings.TrimSpace(state.ActiveTurnID) == "" {
		return state, nil, err
	}
	events := projectCodexAppServerActiveTurnEvents(snapshot, state.ActiveTurnID)
	return state, projectCodexVisibleProgressEvents(events), nil
}

// officialDaemonIsAuthoritativeForUnknownBinding distinguishes a stale
// frontend/runtime cache from an unknown private Desktop Host. In daemon mode
// there is exactly one app-server authority, so thread/read itself is the
// safe source of truth and does not create a second Host or a subscription.
func (a *ACPAgent) officialDaemonIsAuthoritativeForUnknownBinding() bool {
	return (a.usesOfficialCodexDaemon() || a.codexHostMode == codexHostModeShared) && !a.codexDesktopHostSelection
}

func projectCodexVisibleProgressEvents(events []*codexTurnEvent) []ProgressEvent {
	result := make([]ProgressEvent, 0, len(events))
	callbacks := progressCallbacks{onEvent: func(event ProgressEvent) {
		result = append(result, event)
	}}
	messageProgress := codexMessageProgressBuffer{}
	for _, event := range events {
		if event == nil {
			continue
		}
		messageProgress.beforeEvent(event, callbacks)
		if event.Progress != nil {
			callbacks.emit(*event.Progress)
			continue
		}
		messageProgress.observeCompleted(event, callbacks)
	}
	return result
}

func isCodexThreadPendingFirstTurn(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "includeTurns is unavailable before first user message") ||
		strings.Contains(message, "thread/turns/list is unavailable before first user message")
}

// SteerCodexThread 把用户补充输入追加到当前 active turn。
func (a *ACPAgent) SteerCodexThread(ctx context.Context, conversationID string, threadID string, turnID string, message string) error {
	return a.steerCodexThreadInput(ctx, conversationID, threadID, turnID, message, nil)
}

// steerCodexThreadInput 在补充输入中按顺序附加本地图片。
func (a *ACPAgent) steerCodexThreadInput(
	ctx context.Context,
	conversationID string,
	threadID string,
	turnID string,
	message string,
	images []ImageInput,
) error {
	if a.protocol != protocolCodexAppServer {
		return fmt.Errorf("agent is not codex app-server")
	}
	inputs := buildCodexUserInputs(message, images)
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok {
		switch binding.Runtime {
		case CodexRuntimeUnknown:
			return ErrCodexRuntimeUnavailable
		case CodexRuntimeConflict:
			return ErrCodexRuntimeConflict
		case CodexRuntimeDesktop:
			if a.desktopRuntime == nil {
				return ErrCodexRuntimeUnavailable
			}
			return a.desktopRuntime.steerTurn(ctx, codexDesktopSteerTurnSpec{
				ConversationID: threadID, ExpectedTurnID: turnID, Message: message, Input: inputs,
			})
		}
	}
	params := map[string]interface{}{
		"threadId":       strings.TrimSpace(threadID),
		"expectedTurnId": strings.TrimSpace(turnID),
		"input":          inputs,
	}
	_, err := a.rpc(ctx, "turn/steer", params)
	return classifyCodexRejectedTurnStateRace("turn/steer", err)
}

// InterruptCodexThread 中断当前 active turn，用于远程 /stop 接管本地 App 任务。
func (a *ACPAgent) InterruptCodexThread(ctx context.Context, conversationID string, threadID string, turnID string) error {
	if a.protocol != protocolCodexAppServer {
		return fmt.Errorf("agent is not codex app-server")
	}
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok {
		switch binding.Runtime {
		case CodexRuntimeUnknown:
			return ErrCodexRuntimeUnavailable
		case CodexRuntimeConflict:
			return ErrCodexRuntimeConflict
		case CodexRuntimeDesktop:
			if a.desktopRuntime == nil {
				return ErrCodexRuntimeUnavailable
			}
			return a.desktopRuntime.interruptTurn(ctx, threadID, turnID)
		}
	}
	params := map[string]interface{}{
		"threadId": strings.TrimSpace(threadID),
		"turnId":   strings.TrimSpace(turnID),
	}
	_, err := a.rpc(ctx, "turn/interrupt", params)
	return err
}

func codexThreadStateFromSnapshot(thread codexThreadSnapshot) CodexThreadState {
	state := CodexThreadState{
		ThreadID:     strings.TrimSpace(thread.ID),
		ThreadStatus: strings.TrimSpace(thread.Status.Type),
	}
	state.Active = thread.Status.Type == "active"
	state.WaitingOnApproval = codexStatusHasFlag(thread.Status.ActiveFlags, "waitingOnApproval")
	state.WaitingOnUserInput = codexStatusHasFlag(thread.Status.ActiveFlags, "waitingOnUserInput")
	state.ActiveTurnID = activeCodexTurnID(thread.Turns)
	state.LastTurnID, state.LastTurnStatus, state.LastTurnError = latestCodexTurnState(thread.Turns)
	state.Preview = latestCodexUserPreview(thread.Turns)
	state.LastAgentMessageText = latestCodexAgentText(thread.Turns)
	state.RecentMessages = recentCodexMessages(thread.Turns)
	return state
}

// recentCodexMessages 按时间顺序提取用户可见的对话消息，跳过 commentary 等中间注释。
func recentCodexMessages(turns []codexTurnSnapshot) []CodexThreadMessage {
	var messages []CodexThreadMessage
	for _, turn := range turns {
		turnID := strings.TrimSpace(turn.ID)
		for _, item := range turn.Items {
			switch strings.ToLower(strings.TrimSpace(item.Type)) {
			case "usermessage":
				text := strings.TrimSpace(codexItemText(item))
				if text == "" {
					continue
				}
				messages = appendCodexRecentMessage(messages, CodexThreadMessage{
					ID: strings.TrimSpace(item.ID), Role: "user", Text: text, TurnID: turnID,
				})
			case "agentmessage":
				phase := strings.ToLower(strings.TrimSpace(item.Phase))
				if phase != "" && phase != "final_answer" {
					continue
				}
				text := strings.TrimSpace(codexItemText(item))
				if text == "" {
					continue
				}
				messages = appendCodexRecentMessage(messages, CodexThreadMessage{
					ID: strings.TrimSpace(item.ID), Role: "assistant", Text: text, TurnID: turnID,
				})
			}
		}
	}
	return messages
}

func appendCodexRecentMessage(messages []CodexThreadMessage, message CodexThreadMessage) []CodexThreadMessage {
	if strings.TrimSpace(message.Role) == "" || strings.TrimSpace(message.Text) == "" {
		return messages
	}
	messages = append(messages, message)
	if len(messages) > maxCodexRecentMessages {
		messages = messages[len(messages)-maxCodexRecentMessages:]
	}
	totalBytes := 0
	for _, entry := range messages {
		totalBytes += len(entry.Text)
	}
	for len(messages) > 1 && totalBytes > maxCodexRecentBytes {
		totalBytes -= len(messages[0].Text)
		messages = messages[1:]
	}
	return messages
}

// projectCodexAppServerActiveTurnEvents 从 thread/read 快照恢复用户可见的
// Agent 消息。命令只作为隐藏活动边界，推理和未知协议项不进入消息进度。
func projectCodexAppServerActiveTurnEvents(thread codexThreadSnapshot, targetTurnID string) []*codexTurnEvent {
	targetTurnID = strings.TrimSpace(targetTurnID)
	for index := len(thread.Turns) - 1; index >= 0; index-- {
		turn := thread.Turns[index]
		if strings.TrimSpace(turn.ID) != targetTurnID || turn.Status != "inProgress" {
			continue
		}
		events := make([]*codexTurnEvent, 0, len(turn.Items))
		for _, item := range turn.Items {
			itemID := strings.TrimSpace(item.ID)
			switch strings.ToLower(strings.TrimSpace(item.Type)) {
			case "agentmessage":
				phase := strings.ToLower(strings.TrimSpace(item.Phase))
				if phase != "" && phase != "commentary" && phase != "final_answer" {
					continue
				}
				text := strings.TrimSpace(codexItemText(item))
				if text == "" {
					continue
				}
				events = append(events, &codexTurnEvent{
					Kind: "item_completed", TurnID: targetTurnID, ItemID: itemID,
					MessagePhase: phase, Text: text,
				})
			case "commandexecution":
				events = append(events, &codexTurnEvent{
					Kind: "activity", TurnID: targetTurnID, ItemID: itemID,
				})
			}
		}
		return events
	}
	return nil
}

// latestCodexTurnState 返回 thread/read 中最近 turn 的身份、权威状态和失败原因。
func latestCodexTurnState(turns []codexTurnSnapshot) (string, string, string) {
	if len(turns) == 0 {
		return "", "", ""
	}
	latest := turns[len(turns)-1]
	return strings.TrimSpace(latest.ID), strings.TrimSpace(latest.Status), formatCodexTurnError(latest.Error)
}

func activeCodexTurnID(turns []codexTurnSnapshot) string {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Status == "inProgress" {
			return strings.TrimSpace(turns[i].ID)
		}
	}
	return ""
}

func latestCodexUserPreview(turns []codexTurnSnapshot) string {
	for i := len(turns) - 1; i >= 0; i-- {
		for j := len(turns[i].Items) - 1; j >= 0; j-- {
			if turns[i].Items[j].Type == "userMessage" {
				return strings.TrimSpace(codexItemText(turns[i].Items[j]))
			}
		}
	}
	return ""
}

func latestCodexAgentText(turns []codexTurnSnapshot) string {
	if len(turns) == 0 {
		return ""
	}
	latest := turns[len(turns)-1]
	fallback := ""
	for j := len(latest.Items) - 1; j >= 0; j-- {
		item := latest.Items[j]
		if item.Type != "agentMessage" {
			continue
		}
		phase := strings.ToLower(strings.TrimSpace(item.Phase))
		if phase == "final_answer" {
			return strings.TrimSpace(codexItemText(item))
		}
		if phase == "" && fallback == "" {
			fallback = strings.TrimSpace(codexItemText(item))
		}
	}
	return fallback
}

func codexStatusHasFlag(flags []string, target string) bool {
	for _, flag := range flags {
		if flag == target {
			return true
		}
	}
	return false
}

func codexItemText(item codexThreadItem) string {
	if text := strings.TrimSpace(item.Text); text != "" {
		return text
	}
	var content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(item.Content, &content); err != nil {
		return ""
	}
	var parts []string
	for _, part := range content {
		if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
			parts = append(parts, strings.TrimSpace(part.Text))
		}
	}
	return strings.Join(parts, "\n")
}
