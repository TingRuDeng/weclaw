package messaging

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/TingRuDeng/weclaw/observability"
	"github.com/google/uuid"
)

const (
	controlAntigravityActivePoll = 200 * time.Millisecond
	controlAntigravityIdlePoll   = 800 * time.Millisecond
	antigravityConversationLock  = "antigravity-conversation\x00"
)

func (h *Handler) lockAntigravityConversation(ctx context.Context, conversationID string) (func(), error) {
	waitCtx, cancel := context.WithTimeout(normalizeContext(ctx), 10*time.Second)
	defer cancel()
	return h.lockAgentExecutionContext(waitCtx, antigravityConversationLock+strings.TrimSpace(conversationID))
}

func (c *ControlFacade) antigravityClient() (AntigravityClient, bool) {
	if c == nil || c.h == nil {
		return nil, false
	}
	return c.h.antigravityClientSnapshot()
}

func (c *ControlFacade) antigravityInbox(ctx context.Context) ([]InboxItem, SourceHealth) {
	client, ok := c.antigravityClient()
	if !ok || client == nil {
		return nil, SourceHealth{Status: ControlStateUnavailable, Available: false, ErrorCode: "sidecar_unavailable"}
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conversations, err := client.ListConversations(listCtx)
	if err != nil {
		return nil, SourceHealth{Status: ControlStateUnavailable, Available: false, ErrorCode: "sidecar_unavailable"}
	}
	items := make([]InboxItem, 0, len(conversations))
	for _, conversation := range conversations {
		if strings.TrimSpace(conversation.ID) == "" || conversation.Archived ||
			strings.TrimSpace(conversation.ParentConversationID) != "" {
			continue
		}
		state := antigravityState(conversation.RunState)
		attention := ControlAttentionNone
		if conversation.AwaitDesktop {
			attention = ControlAttentionDesktop
		}
		items = append(items, InboxItem{
			Kind: ControlKindAntigravity, ID: conversation.ID, Title: conversation.Title,
			Workspace: conversation.ProjectName, State: state, Attention: attention,
			UpdatedAt: conversation.UpdatedAt,
		})
	}
	return items, SourceHealth{Status: "ok", Available: true}
}

func antigravityState(runState string) string {
	switch strings.TrimSpace(runState) {
	case "RUN_STATE_RUNNING":
		return ControlStateRunning
	case "RUN_STATE_CANCELLING":
		return ControlStateCancelling
	default:
		return ControlStateIdle
	}
}

func antigravitySnapshotFromConversation(conversation antigravity.Conversation, baseline antigravity.Baseline) SessionSnapshot {
	runState := strings.TrimSpace(conversation.RunState)
	state := antigravityState(runState)
	if state == ControlStateIdle && antigravity.HasBlockingTasks(baseline.ActiveTasks) {
		state = ControlStateRunning
	}
	attention := ControlAttentionNone
	if conversation.AwaitDesktop {
		attention = ControlAttentionDesktop
	}
	progress := progressFromAntigravityEvents(baseline.PendingEvents)
	return SessionSnapshot{
		Kind: ControlKindAntigravity, ID: conversation.ID, Title: conversation.Title,
		Workspace: conversation.ProjectName, State: state, Attention: attention,
		RunState: runState, UpdatedAt: conversation.UpdatedAt, LatestReply: baseline.LatestReply,
		Messages: antigravitySessionMessages(baseline.RecentMessages),
		Progress: progress, Capabilities: Capabilities{Send: true, Interrupt: false, Respond: false},
		AwaitDesktop: conversation.AwaitDesktop, Respondable: false,
	}
}

func antigravitySessionMessageID(offset int64) string {
	if offset <= 0 {
		return ""
	}
	return "ag-" + strconv.FormatInt(offset, 10)
}

func antigravitySessionMessages(messages []antigravity.TranscriptMessage) []SessionMessage {
	if len(messages) == 0 {
		return nil
	}
	result := make([]SessionMessage, 0, len(messages))
	for _, message := range messages {
		result = appendSessionMessage(result, SessionMessage{
			ID:   antigravitySessionMessageID(message.Offset),
			Role: message.Role,
			Text: message.Text,
		})
	}
	return result
}

// antigravityToolProgressText 只根据工具名生成固定中文状态，绝不携带参数、命令或输出。
func antigravityToolProgressText(tool string) string {
	raw := strings.TrimSpace(tool)
	name := sanitizeAntigravityToolName(tool)
	if name == "" {
		return ""
	}
	switch name {
	case "read_file", "view_file", "view_file_outline":
		return "正在读取文件"
	case "edit_file", "write_file", "multi_replace_file_content", "replace_file_content":
		return "正在修改文件"
	case "run_command":
		return "正在执行命令"
	case "grep_search", "find_by_name", "list_dir":
		return "正在检索代码"
	case "search_web", "read_url_content":
		return "正在查阅资料"
	case "invoke_subagent", "call_mcp_tool":
		return "正在调用协作工具"
	default:
		return "正在执行：" + raw
	}
}

func sanitizeAntigravityToolName(tool string) string {
	tool = strings.ToLower(strings.TrimSpace(tool))
	if tool == "" || len(tool) > 64 {
		return ""
	}
	for _, char := range tool {
		switch {
		case char >= 'a' && char <= 'z':
		case char >= '0' && char <= '9':
		case char == '_' || char == '-' || char == '.':
		default:
			return ""
		}
	}
	return tool
}

func progressFromAntigravityEvents(events []antigravity.Event) []string {
	progress := make([]string, 0, len(events))
	for _, event := range events {
		switch event.Kind {
		case antigravity.EventProgress:
			if text := strings.TrimSpace(event.Text); text != "" {
				progress = append(progress, text)
			}
		case antigravity.EventFocus:
			if text := strings.TrimSpace(event.Focus); text != "" {
				progress = append(progress, "聚焦："+text)
			}
		case antigravity.EventAwaitDesktop:
			progress = append(progress, "等待桌面端回答")
		case antigravity.EventError:
			if text := humanizeAntigravityMobileError(event.Text, false); text != "" {
				progress = appendAntigravityErrorProgress(progress, text)
			}
		}
	}
	return progress
}

const antigravityMobileRetryHintPrefix = "桌面端连接波动，正在自动重试"

var antigravityMobileAttemptPattern = regexp.MustCompile(`(?i)(?:attempt\s*#?\s*|第\s*)(\d+)`)

// humanizeAntigravityMobileError 将底层连接/API 错误转为手机端可读提示，
// 中间重试提示保持稳定文案，终态按网络、限流、鉴权分类收敛。
func humanizeAntigravityMobileError(raw string, terminal bool) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if !terminal {
		if attempt := antigravityMobileAttemptNumber(text); attempt > 0 {
			return fmt.Sprintf("%s（第 %d 次）…", antigravityMobileRetryHintPrefix, attempt)
		}
		return antigravityMobileRetryHintPrefix + "…"
	}
	lower := strings.ToLower(text)
	switch {
	case containsAnyAntigravityErrorHint(lower, []string{
		"401", "403", "unauthorized", "forbidden", "permission", "access denied",
		"authentication", "invalid api key", "鉴权", "权限", "登录状态",
	}):
		return "桌面端登录状态或权限异常，请到桌面端确认"
	case containsAnyAntigravityErrorHint(lower, []string{
		"429", "rate limit", "rate_limit", "ratelimit", "too many requests",
		"quota", "限流", "配额",
	}):
		return "桌面端模型请求限流或配额不足，请稍后再试"
	case containsAnyAntigravityErrorHint(lower, []string{
		"api error", "eof", "timeout", "timed out", "deadline exceeded",
		"connection reset", "connection refused", "broken pipe", "stream read",
		"overloaded", "unavailable", "bad gateway", "gateway timeout",
		"service unavailable", "network", "socket", "fetch failed", "tls handshake",
		"500", "502", "503", "504",
	}):
		return "桌面端连接中断或超时，请稍后重试或到桌面端查看"
	default:
		if isFriendlyAntigravityChineseError(text) {
			return text
		}
		return "桌面端执行遇到异常，请稍后重试或到桌面端查看"
	}
}

func antigravityMobileAttemptNumber(text string) int {
	match := antigravityMobileAttemptPattern.FindStringSubmatch(text)
	if len(match) < 2 {
		return 0
	}
	attempt, err := strconv.Atoi(match[1])
	if err != nil || attempt <= 0 {
		return 0
	}
	return attempt
}

func containsAnyAntigravityErrorHint(text string, hints []string) bool {
	for _, hint := range hints {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func isFriendlyAntigravityChineseError(text string) bool {
	if !strings.ContainsFunc(text, func(r rune) bool {
		return r >= 0x3400 && r <= 0x9fff
	}) {
		return false
	}
	if strings.Contains(text, "\n    at ") || strings.Contains(text, "{") ||
		strings.Contains(text, "API error") || strings.Contains(text, "sidecar") ||
		strings.Contains(text, "daemon") || strings.Contains(text, "goroutine") {
		return false
	}
	return len([]rune(text)) <= 200
}

func isAntigravityRetryProgress(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), antigravityMobileRetryHintPrefix)
}

func appendAntigravityErrorProgress(lines []string, text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return lines
	}
	if len(lines) > 0 &&
		isAntigravityRetryProgress(lines[len(lines)-1]) &&
		isAntigravityRetryProgress(text) {
		lines[len(lines)-1] = text
		return lines
	}
	return appendAntigravityProgress(lines, text)
}

func (c *ControlFacade) refreshAntigravitySnapshot(ctx context.Context, session *controlSession) (SessionSnapshot, error) {
	client, ok := c.antigravityClient()
	if !ok || client == nil {
		return SessionSnapshot{}, ErrControlSidecarUnavailable
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conversation, baseline, err := client.GetConversation(callCtx, session.key.ID)
	if err != nil {
		if isNotFoundControlError(err) {
			return SessionSnapshot{}, ErrControlSessionNotFound
		}
		return SessionSnapshot{}, ErrControlSidecarUnavailable
	}
	snapshot := antigravitySnapshotFromConversation(conversation, baseline)
	session.mu.Lock()
	if len(session.agProgress) > 0 && snapshot.State != ControlStateIdle {
		snapshot.Progress = append([]string(nil), session.agProgress...)
	}
	if strings.TrimSpace(snapshot.LatestReply) == "" && strings.TrimSpace(session.agLatestReply) != "" {
		snapshot.LatestReply = session.agLatestReply
	}
	if len(snapshot.Messages) == 0 && len(session.agMessages) > 0 {
		snapshot.Messages = copySessionMessages(session.agMessages)
	} else if len(snapshot.Messages) > 0 {
		session.agMessages = copySessionMessages(snapshot.Messages)
	}
	if !session.agBaselineReady {
		session.agCursorFileID = baseline.FileID
		session.agCursorOffset = baseline.Offset
		session.agHasBlocking = antigravity.HasBlockingTasks(baseline.ActiveTasks)
		session.agBaselineReady = true
		session.agTurnReply = ""
		session.agLastError = ""
		session.agSawCancelling = false
		session.agCancelling = false
		session.agLatestReply = baseline.LatestReply
	}
	session.setSnapshotLocked(snapshot)
	current := session.snapshot
	session.mu.Unlock()
	return current, nil
}

func isNotFoundControlError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrControlSessionNotFound) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "404") || strings.Contains(message, "not found") ||
		strings.Contains(message, "no such") || strings.Contains(message, "不存在")
}

func (c *ControlFacade) SendAntigravityMessage(ctx context.Context, id string, text string, clientMessageID string) (SendResult, error) {
	id = strings.TrimSpace(id)
	text = strings.TrimSpace(text)
	if id == "" || text == "" {
		return SendResult{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindAntigravity, ID: id})
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}
	if c.h.tasksDraining() {
		return SendResult{}, ErrControlRuntimeDraining
	}
	client, ok := c.antigravityClient()
	if !ok || client == nil {
		return SendResult{}, ErrControlSidecarUnavailable
	}
	unlock, err := c.h.lockAntigravityConversation(ctx, id)
	if err != nil {
		return SendResult{}, ErrConversationBusy
	}
	defer unlock()
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}

	meta := activeTaskMeta{
		owner: "mobile", routeUserID: "mobile", agentName: "antigravity",
		message: text, workspaceRoot: "", codexThreadID: "",
	}
	taskMeta := activeTaskMeta{
		owner: meta.owner, routeUserID: meta.routeUserID, agentName: meta.agentName,
		message: meta.message, trace: observability.TraceContext{ConversationID: id},
	}
	mobileTask, taskCtx, err := c.beginMobileTask(ctx, "mobile:antigravity:"+id+"\x00"+uuid.NewString(), taskMeta)
	if err != nil {
		return SendResult{}, err
	}
	taskFinished := false
	finishTask := func() {
		if !taskFinished {
			taskFinished = true
			mobileTask.finish()
		}
	}
	defer func() {
		if !taskFinished {
			finishTask()
		}
	}()

	getCtx, cancelGet := context.WithTimeout(taskCtx, 5*time.Second)
	conversation, baseline, err := client.GetConversation(getCtx, id)
	cancelGet()
	if err != nil {
		if isNotFoundControlError(err) {
			return SendResult{}, ErrControlSessionNotFound
		}
		return SendResult{}, ErrControlSidecarUnavailable
	}
	if antigravity.IsConversationActive(conversation.RunState, baseline.ActiveTasks) ||
		conversation.AwaitDesktop || strings.TrimSpace(conversation.RunState) == "RUN_STATE_CANCELLING" {
		return SendResult{}, ErrConversationBusy
	}
	session.mu.Lock()
	if session.mobileActive {
		session.mu.Unlock()
		return SendResult{}, ErrConversationBusy
	}
	session.agCursorFileID = baseline.FileID
	session.agCursorOffset = baseline.Offset
	session.agBaselineReady = true
	session.agHasBlocking = false
	session.agCancelling = false
	session.agSawCancelling = false
	session.agLastError = ""
	session.agTurnReply = ""
	session.agActivity = false
	session.agProgress = nil
	session.mu.Unlock()

	sendCtx, cancelSend := context.WithTimeout(taskCtx, 10*time.Second)
	err = client.SendMessage(sendCtx, id, text)
	cancelSend()
	if err != nil {
		return SendResult{}, ErrDeliveryUnknown
	}
	result := SendResult{Accepted: true, Action: "send", ClientMessageID: strings.TrimSpace(clientMessageID)}
	session.mu.Lock()
	session.mobileActive = true
	session.mobileTask = mobileTask
	session.recordDedupeLocked(clientMessageID, result)
	snapshot := session.snapshot
	snapshot.State = ControlStateRunning
	snapshot.Attention = ControlAttentionNone
	snapshot.AwaitDesktop = false
	session.setSnapshotLocked(snapshot)
	startObserver := !session.observerRunning
	if startObserver {
		session.observerRunning = true
		session.observerDone = make(chan struct{})
	}
	session.broadcastLocked("turn.input_accepted", map[string]any{
		"clientMessageId": result.ClientMessageID, "action": result.Action,
	})
	session.mu.Unlock()
	taskFinished = true
	go func() {
		<-mobileTask.finished
		session.clearMobileActiveTask(mobileTask)
	}()
	if startObserver {
		go session.runObserver()
	}
	return result, nil
}

func (s *controlSession) clearMobileActiveTask(handle *controlMobileTask) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.mobileTask == handle {
		s.mobileTask = nil
		s.mobileActive = false
		s.wakeObserver()
	}
	s.mu.Unlock()
}

func (c *ControlFacade) runAntigravityObserver(session *controlSession) {
	for {
		if c.ctx.Err() != nil {
			return
		}
		session.mu.Lock()
		if !session.shouldObserveLocked() {
			session.mu.Unlock()
			return
		}
		session.mu.Unlock()
		client, ok := c.antigravityClient()
		if !ok || client == nil {
			session.publish("sync.degraded", map[string]any{"code": "sidecar_unavailable"})
			if !waitControlObserver(c, session, controlAntigravityIdlePoll) {
				return
			}
			continue
		}
		session.mu.Lock()
		baselineReady := session.agBaselineReady
		fileID, offset := session.agCursorFileID, session.agCursorOffset
		session.mu.Unlock()
		if !baselineReady {
			callCtx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
			conversation, baseline, err := client.GetConversation(callCtx, session.key.ID)
			cancel()
			if err != nil {
				session.publish("sync.degraded", map[string]any{"code": "sidecar_unavailable"})
				if !waitControlObserver(c, session, controlAntigravityIdlePoll) {
					return
				}
				continue
			}
			snapshot := antigravitySnapshotFromConversation(conversation, baseline)
			session.mu.Lock()
			session.agCursorFileID, session.agCursorOffset = baseline.FileID, baseline.Offset
			session.agHasBlocking = antigravity.HasBlockingTasks(baseline.ActiveTasks)
			session.agBaselineReady = true
			session.agTurnReply = ""
			session.agLastError = ""
			session.agSawCancelling = false
			session.agCancelling = false
			session.agLatestReply = baseline.LatestReply
			session.agMessages = copySessionMessages(snapshot.Messages)
			session.setSnapshotLocked(snapshot)
			fileID, offset = baseline.FileID, baseline.Offset
			session.mu.Unlock()
		}
		callCtx, cancel := context.WithTimeout(c.ctx, 4*time.Second)
		result, err := client.Observe(callCtx, session.key.ID, fileID, offset)
		cancel()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			session.publish("sync.degraded", map[string]any{"code": "sidecar_unavailable"})
			if !waitControlObserver(c, session, controlAntigravityIdlePoll) {
				return
			}
			continue
		}
		if result.Discontinuous {
			authCtx, authCancel := context.WithTimeout(c.ctx, 5*time.Second)
			authConversation, authBaseline, authErr := client.GetConversation(authCtx, session.key.ID)
			authCancel()
			if authErr != nil {
				session.publish("sync.degraded", map[string]any{"code": "sidecar_unavailable"})
				if !waitControlObserver(c, session, controlAntigravityIdlePoll) {
					return
				}
				continue
			}
			emptyNewLog := len(result.Events) == 0 && authBaseline.Offset == 0 &&
				!authBaseline.HasHistory && len(authBaseline.PendingEvents) == 0 &&
				!antigravity.IsConversationActive(authConversation.RunState, authBaseline.ActiveTasks) &&
				!authConversation.AwaitDesktop
			session.mu.Lock()
			session.agCursorFileID, session.agCursorOffset = authBaseline.FileID, authBaseline.Offset
			session.agProgress = nil
			session.agActivity = false
			session.agCancelling = false
			session.agSawCancelling = false
			session.agLastError = ""
			session.agTurnReply = ""
			session.agLatestReply = authBaseline.LatestReply
			session.agMessages = antigravitySessionMessages(authBaseline.RecentMessages)
			session.agHasBlocking = antigravity.HasBlockingTasks(authBaseline.ActiveTasks)
			session.agTurnStarted = false
			session.agBaselineReady = true
			snapshot := session.snapshot
			snapshot.State = antigravityState(authConversation.RunState)
			snapshot.RunState = strings.TrimSpace(authConversation.RunState)
			snapshot.AwaitDesktop = authConversation.AwaitDesktop
			snapshot.LatestReply = authBaseline.LatestReply
			snapshot.Messages = copySessionMessages(session.agMessages)
			snapshot.Attention = ControlAttentionNone
			if authConversation.AwaitDesktop {
				snapshot.Attention = ControlAttentionDesktop
			}
			snapshot.Progress = nil
			var task *controlMobileTask
			if emptyNewLog {
				task = session.mobileTask
				session.mobileTask = nil
				session.mobileActive = false
			}
			session.setSnapshotLocked(snapshot)
			session.mu.Unlock()
			if task != nil {
				task.finish()
			}
			resetData := map[string]any{"reason": "transcript_reset"}
			if emptyNewLog {
				resetData["unconfirmed"] = true
			}
			session.publish("sync.reset", resetData)
			if emptyNewLog {
				session.mu.Lock()
				observe := session.shouldObserveLocked()
				session.mu.Unlock()
				if !observe {
					return
				}
				session.wakeObserver()
				continue
			}
			result.Conversation = authConversation
			result.ActiveTasks = authBaseline.ActiveTasks
			result.NextFileID = authBaseline.FileID
			result.NextOffset = authBaseline.Offset
		}
		state := c.applyAntigravityObserve(session, result)
		if !state.terminal {
			poll := controlAntigravityIdlePoll
			if state.active {
				poll = controlAntigravityActivePoll
			}
			if !waitControlObserver(c, session, poll) {
				return
			}
		}
	}
}

type antigravityObserveState struct {
	active   bool
	terminal bool
}

func (c *ControlFacade) applyAntigravityObserve(session *controlSession, result antigravity.ObserveResult) antigravityObserveState {
	session.mu.Lock()
	snapshot := session.snapshot
	if strings.TrimSpace(result.NextFileID) != "" {
		session.agCursorFileID = result.NextFileID
	}
	session.agCursorOffset = result.NextOffset
	events := result.Events
	if len(session.agMessages) == 0 && len(snapshot.Messages) > 0 {
		session.agMessages = copySessionMessages(snapshot.Messages)
	}
	for _, event := range events {
		switch event.Kind {
		case antigravity.EventTurnInput:
			session.agActivity = true
			session.agTurnStarted = true
			session.agProgress = nil
			session.agCancelling = false
			session.agSawCancelling = false
			session.agLastError = ""
			session.agTurnReply = ""
			session.agMessages = appendSessionMessage(session.agMessages, SessionMessage{
				ID: antigravitySessionMessageID(event.Offset), Role: "user", Text: event.Text,
			})
			snapshot.Messages = copySessionMessages(session.agMessages)
			snapshot.Attention = ControlAttentionNone
			snapshot.State = ControlStateRunning
			session.setSnapshotLocked(snapshot)
			session.broadcastLocked("turn.started", map[string]any{
				"offset": event.Offset, "fromFeishu": event.FromFeishu, "text": event.Text,
			})
		case antigravity.EventProgress:
			session.agActivity = true
			session.agLastError = ""
			if text := strings.TrimSpace(event.Text); text != "" {
				session.agProgress = appendAntigravityProgress(session.agProgress, text)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), session.agProgress...),
				})
			}
		case antigravity.EventFocus:
			session.agActivity = true
			session.agLastError = ""
			if focus := strings.TrimSpace(event.Focus); focus != "" {
				text := "聚焦：" + focus
				session.agProgress = appendAntigravityProgress(session.agProgress, text)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), session.agProgress...),
				})
			}
		case antigravity.EventAwaitDesktop:
			session.agActivity = true
			session.agLastError = ""
			snapshot.AwaitDesktop = true
			snapshot.Attention = ControlAttentionDesktop
			text := "等待桌面端回答"
			session.agProgress = appendAntigravityProgress(session.agProgress, text)
			session.broadcastLocked("turn.progress", map[string]any{
				"text": text, "awaitDesktop": true,
				"progress": append([]string(nil), session.agProgress...),
			})
		case antigravity.EventTool:
			session.agActivity = true
			session.agLastError = ""
			if text := antigravityToolProgressText(event.Tool); text != "" &&
				(len(session.agProgress) == 0 || session.agProgress[len(session.agProgress)-1] != text) {
				session.agProgress = appendAntigravityProgress(session.agProgress, text)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), session.agProgress...),
				})
			}
		case antigravity.EventError:
			session.agActivity = true
			if raw := strings.TrimSpace(event.Text); raw != "" {
				session.agLastError = raw
				if text := humanizeAntigravityMobileError(raw, false); text != "" {
					session.agProgress = appendAntigravityErrorProgress(session.agProgress, text)
					session.broadcastLocked("turn.progress", map[string]any{
						"text": text, "error": true,
						"progress": append([]string(nil), session.agProgress...),
					})
				}
			}
		case antigravity.EventReply:
			session.agActivity = true
			session.agLastError = ""
			if text := strings.TrimSpace(event.Text); text != "" {
				session.agTurnReply = text
				session.agLatestReply = text
				snapshot.LatestReply = text
				session.agMessages = appendSessionMessage(session.agMessages, SessionMessage{
					ID: antigravitySessionMessageID(event.Offset), Role: "assistant", Text: text,
				})
				snapshot.Messages = copySessionMessages(session.agMessages)
				session.broadcastLocked("turn.reply", map[string]any{"text": text})
			}
		}
	}
	runState := strings.TrimSpace(result.Conversation.RunState)
	snapshot.RunState = runState
	snapshot.AwaitDesktop = result.Conversation.AwaitDesktop
	blockingTasks := antigravity.HasBlockingTasks(result.ActiveTasks)
	if blockingTasks {
		session.agHasBlocking = true
	} else if runState != "RUN_STATE_RUNNING" && runState != "RUN_STATE_CANCELLING" {
		session.agHasBlocking = false
	}
	active := antigravity.IsConversationActive(runState, result.ActiveTasks)
	currentlyCancelling := runState == "RUN_STATE_CANCELLING"
	if currentlyCancelling {
		session.agSawCancelling = true
		session.agActivity = true
	}
	session.agCancelling = session.agSawCancelling
	if session.agActivity {
		if currentlyCancelling {
			snapshot.State = ControlStateCancelling
		} else if active || session.agHasBlocking {
			snapshot.State = ControlStateRunning
			snapshot.Attention = ControlAttentionNone
		}
	}
	if result.Conversation.AwaitDesktop {
		snapshot.State = ControlStateIdle
		snapshot.Attention = ControlAttentionDesktop
		snapshot.AwaitDesktop = true
	}
	terminal := false
	var finishedTask *controlMobileTask
	if !active && !session.agHasBlocking && session.agActivity && !currentlyCancelling {
		terminal = true
		session.agActivity = false
		session.agProgress = nil
		session.mobileActive = false
		finishedTask = session.mobileTask
		session.mobileTask = nil
		snapshot.State = antigravityState(runState)
		if result.Conversation.AwaitDesktop {
			snapshot.State = ControlStateIdle
			snapshot.Attention = ControlAttentionDesktop
		} else {
			snapshot.Attention = ControlAttentionNone
		}
		snapshot.Progress = nil
		session.setSnapshotLocked(snapshot)
		data := map[string]any{
			"state": snapshot.State, "reply": session.agTurnReply,
			"cancelled": session.agSawCancelling,
		}
		if session.agLastError != "" {
			data["error"] = humanizeAntigravityMobileError(session.agLastError, true)
		}
		session.broadcastLocked("turn.terminal", data)
		session.agCancelling = false
		session.agSawCancelling = false
		session.agTurnReply = ""
		session.agLastError = ""
	} else {
		snapshot.Progress = append([]string(nil), session.agProgress...)
		snapshot.LatestReply = firstNonBlank(snapshot.LatestReply, session.agLatestReply)
		snapshot.Capabilities = Capabilities{Send: true, Interrupt: false, Respond: false}
		snapshot.Respondable = false
		session.setSnapshotLocked(snapshot)
	}
	activeState := active || currentlyCancelling || session.agHasBlocking
	session.mu.Unlock()
	if finishedTask != nil {
		finishedTask.finish()
	}
	return antigravityObserveState{active: activeState, terminal: terminal}
}

func waitControlObserver(c *ControlFacade, session *controlSession, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return false
	case <-session.wake:
		session.mu.Lock()
		observe := session.shouldObserveLocked()
		session.mu.Unlock()
		return observe
	case <-timer.C:
		session.mu.Lock()
		observe := session.shouldObserveLocked()
		session.mu.Unlock()
		return observe
	}
}
