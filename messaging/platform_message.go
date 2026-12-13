package messaging

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/observability"
	"github.com/fastclaw-ai/weclaw/platform"
)

type platformMessageRuntime struct {
	ctx                  context.Context
	msg                  platform.IncomingMessage
	reply                platform.Replier
	routeUserID          string
	routeIsGroup         bool
	text                 string
	clientID             string
	messageKey           string
	trace                observability.TraceContext
	textDedupReservation string
	input                agent.MessageInput
	imageLease           *stagedImageLease
}

// sendText 向真实发送者回复文本，不使用会话路由键替代用户 ID。
func (runtime platformMessageRuntime) sendText(text string) {
	sendPlatformText(runtime.ctx, runtime.reply, runtime.msg.UserID, text)
}

// releaseImageLease 释放本消息持有的默认图片副本引用。
func (runtime platformMessageRuntime) releaseImageLease() {
	if runtime.imageLease != nil {
		runtime.imageLease.release()
	}
}

// agentRequest 将平台消息上下文转换为统一 Agent 请求。
func (runtime platformMessageRuntime) agentRequest(message string) agentMessageRequest {
	input := runtime.input
	input.Text = message
	authorizedIdentity, _ := runtime.msg.AuthorizedIdentity()
	return agentMessageRequest{
		ctx: runtime.ctx, platformName: runtime.msg.Platform, accountID: runtime.msg.AccountID,
		userID: runtime.msg.UserID, routeUserID: runtime.routeUserID, routeIsGroup: runtime.routeIsGroup,
		agyPrivate:         isAgyPrivateMessage(runtime.msg, runtime.routeUserID),
		authorizedIdentity: authorizedIdentity,
		reply:              runtime.reply, message: agentTaskDisplayMessage(message, input), input: input,
		imageLease: runtime.imageLease, clientID: runtime.clientID, messageKey: runtime.messageKey, trace: runtime.trace,
	}
}

// normalizeAgentInput 兼容仅携带 message 的旧调用方；纯图片摘要不会变成用户文本。
func normalizeAgentInput(input agent.MessageInput, message string) agent.MessageInput {
	if strings.TrimSpace(input.Text) != "" {
		return input
	}
	if input.HasImages() && message == fmt.Sprintf("用户发送了 %d 张图片", len(input.Images)) {
		return input
	}
	input.Text = message
	return input
}

// agentTaskDisplayMessage 为纯图片消息提供非空任务摘要，避免排队槽位被当成空消息。
func agentTaskDisplayMessage(message string, input agent.MessageInput) string {
	if strings.TrimSpace(message) != "" {
		return message
	}
	if input.HasImages() {
		return fmt.Sprintf("用户发送了 %d 张图片", len(input.Images))
	}
	return message
}

func platformMessageText(msg platform.IncomingMessage) string {
	if msg.RawCommand != nil && msg.RawCommand.Action == "choice" {
		return strings.TrimSpace(msg.RawCommand.Value["choice"])
	}
	return msg.Text
}

// platformMessageSessionKey 返回平台 adapter 明确传入的会话 key。
func platformMessageSessionKey(msg platform.IncomingMessage) string {
	if sessionKey := msg.SessionRouteKey(); sessionKey != "" {
		return sessionKey
	}
	if msg.Platform == platform.PlatformFeishu && msg.Metadata != nil {
		return strings.TrimSpace(msg.Metadata[feishuSessionMetadataKey])
	}
	return ""
}

// platformMessageRouteUserID 返回 agent 会话路由使用的用户维度，不改变真实发送者 ID。
func platformMessageRouteUserID(msg platform.IncomingMessage) string {
	if sessionKey := platformMessageSessionKey(msg); sessionKey != "" {
		return sessionKey
	}
	return msg.UserID
}

func platformMessageDedupKey(msg platform.IncomingMessage) string {
	return strings.TrimSpace(string(msg.Platform)) + "\x00" + strings.TrimSpace(msg.AccountID) + "\x00" + strings.TrimSpace(msg.MessageID)
}

func platformMessageIdentityKey(msg platform.IncomingMessage, clientID string) string {
	if msg.MessageID != "" && msg.MessageID != "0" {
		return platformMessageDedupKey(msg)
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = NewClientID()
	}
	return strings.TrimSpace(string(msg.Platform)) + "\x00" + strings.TrimSpace(msg.AccountID) + "\x00client:" + clientID
}

// isDuplicatePlatformMessage 使用稳定消息 ID 拦截平台重复投递。
func (h *Handler) isDuplicatePlatformMessage(msg platform.IncomingMessage) bool {
	if msg.MessageID == "" || msg.MessageID == "0" {
		return false
	}
	if _, loaded := h.seenMsgs.LoadOrStore(platformMessageDedupKey(msg), time.Now()); loaded {
		return true
	}
	h.maybeCleanSeenMsgs(time.Now())
	return false
}

// handlePlatformRawCommand 优先处理停止按钮和审批卡片动作。
func (h *Handler) handlePlatformRawCommand(runtime platformMessageRuntime) bool {
	command := runtime.msg.RawCommand
	if command == nil {
		return false
	}
	if command.Action == "stop" {
		authorizedIdentity, _ := runtime.msg.AuthorizedIdentity()
		req := taskCommandRequest{
			ctx: runtime.ctx, platformName: runtime.msg.Platform, accountID: runtime.msg.AccountID,
			actorUserID: runtime.msg.UserID, routeUserID: runtime.routeUserID, reply: runtime.reply,
			agyPrivate:         isAgyPrivateMessage(runtime.msg, runtime.routeUserID),
			authorizedIdentity: authorizedIdentity,
			messageKey:         platformMessageIdentityKey(runtime.msg, runtime.clientID),
		}
		runtime.sendText(h.handleStopActiveTask(req))
		return true
	}
	if command.Action != "choice" {
		return false
	}
	if h.handlePendingTaskControlChoice(runtime) {
		return true
	}
	if isPendingApprovalChoiceCommand(command) {
		switch h.reviewPendingApprovalForRoute(runtime.ctx, runtime.msg.UserID, runtime.routeUserID) {
		case pendingApprovalRouteResolvedExternally:
			reportCardActionResult(command, platform.CardActionResultResolvedExternally)
			return true
		case pendingApprovalRouteTerminal:
			reportCardActionResult(command, platform.CardActionResultTurnTerminal)
			return true
		case pendingApprovalRouteUnavailable:
			reportCardActionResult(command, platform.CardActionResultStateUnavailable)
			return true
		}
	}
	if isPendingInteractionChoiceCommand(command) && h.consumePendingInteractionForKey(
		runtime.msg.UserID, runtime.routeUserID,
		command.Value[platform.ChoiceMetadataInteractionKind],
		command.Value["approval_key"], command.Value["choice"],
	) {
		h.auditApprovalDecision(runtime, "approval_card_decision", command.Value["choice"])
		reportCardActionResult(command, platform.CardActionResultConsumed)
		return true
	}
	if !isPendingInteractionChoiceCommand(command) {
		return false
	}
	if !reportCardActionResult(command, platform.CardActionResultExpired) {
		runtime.sendText(staleApprovalReply())
	}
	return true
}

// preparePlatformMessage 依次消费审批、附件和文本去重，并创建客户端请求 ID。
func (h *Handler) preparePlatformMessage(runtime platformMessageRuntime) (platformMessageRuntime, bool) {
	approvalState := pendingApprovalRouteNone
	if !strings.HasPrefix(strings.TrimSpace(runtime.text), "/") {
		approvalState = h.reviewPendingApprovalForRoute(runtime.ctx, runtime.msg.UserID, runtime.routeUserID)
		switch approvalState {
		case pendingApprovalRouteTerminal:
			runtime.sendText("当前任务已经结束，正在同步最终结果，请稍后重试。")
			return runtime, false
		case pendingApprovalRouteUnavailable:
			runtime.sendText("暂时无法确认当前授权状态，请稍后重试；会话绑定和待审批请求均已保留。")
			return runtime, false
		}
	}
	switch h.consumePendingApprovalText(runtime.msg.UserID, runtime.routeUserID, runtime.text) {
	case approvalTextConsumed:
		h.auditApprovalDecision(runtime, "approval_text_decision", runtime.text)
		return runtime, false
	case approvalTextAmbiguous:
		runtime.sendText("当前有多个待审批操作，无法判断这条回复对应哪一个。请点击目标审批卡片中的按钮。")
		return runtime, false
	}
	if approvalState == pendingApprovalRouteWaiting {
		runtime.sendText("当前任务正在等待授权，请先处理审批后重新发送这条消息。")
		return runtime, false
	}
	prepared, ok := h.preparePlatformAttachments(runtime)
	if !ok || !h.acceptPreparedPlatformText(&prepared) {
		return prepared, false
	}
	prepared.clientID = NewClientID()
	prepared.messageKey = platformMessageIdentityKey(prepared.msg, prepared.clientID)
	prepared.trace = prepared.trace.WithClientID(prepared.clientID)
	prepared.ctx = observability.ContextWithTrace(prepared.ctx, prepared.trace)
	if setter, ok := prepared.reply.(platform.ClientIDSetter); ok {
		setter.SetClientID(prepared.clientID)
	}
	log.Printf("[handler] received from %s: %s", prepared.msg.UserID, traceSummaryForPreparedIncoming(prepared.msg, prepared.text, prepared.input.Images))
	h.recordTraceStage(prepared.trace, "message.accepted", "accepted", traceSummaryForPreparedIncoming(prepared.msg, prepared.text, prepared.input.Images))
	return prepared, true
}

func (h *Handler) auditApprovalDecision(runtime platformMessageRuntime, action string, choice string) {
	h.auditRecord(auditEntry{
		Platform: string(runtime.msg.Platform), User: runtime.msg.UserID, Action: action,
		Summary: "decision=" + approvalDecisionAuditValue(choice),
	})
}

func approvalDecisionAuditValue(choice string) string {
	normalized := strings.ToLower(strings.TrimSpace(choice))
	switch {
	case strings.Contains(normalized, "deny"), strings.Contains(normalized, "decline"),
		strings.Contains(normalized, "reject"), strings.Contains(normalized, "拒绝"):
		return "deny"
	case strings.Contains(normalized, "allow"), strings.Contains(normalized, "approve"),
		strings.Contains(normalized, "accept"), strings.Contains(normalized, "允许"):
		return "allow"
	default:
		return "other"
	}
}

// preparePlatformAttachments 先转换文件附件，再同步转存全部图片并可选归档。
// 图片失败时整条消息终止，已创建的任务副本与默认引用会立即释放。
func (h *Handler) preparePlatformAttachments(runtime platformMessageRuntime) (platformMessageRuntime, bool) {
	if file, ok := firstAttachment(runtime.msg.Attachments, platform.AttachmentFile); ok {
		text, handled := h.handleFileAttachment(runtime.ctx, runtime.msg.UserID, runtime.reply, file, runtime.text)
		if !handled {
			return runtime, false
		}
		runtime.text = strings.TrimSpace(text)
	}
	images, lease, err := h.stageIncomingImages(runtime.msg.Attachments)
	if err != nil {
		log.Printf("[handler] failed to prepare incoming images from %s: %v", runtime.msg.UserID, err)
		runtime.sendText("图片处理失败：" + err.Error())
		return runtime, false
	}
	if len(images) > 0 {
		runtime.input.Images = make([]agent.ImageInput, 0, len(images))
		for _, image := range images {
			runtime.input.Images = append(runtime.input.Images, image.input)
		}
		runtime.imageLease = lease
		if saveDir := strings.TrimSpace(h.saveDirectory()); saveDir != "" {
			if err := h.archiveIncomingImages(saveDir, images); err != nil {
				log.Printf("[handler] failed to archive incoming images from %s: %v", runtime.msg.UserID, err)
				lease.release()
				runtime.imageLease = nil
				runtime.sendText("图片保存失败：" + err.Error())
				return runtime, false
			}
		}
	}
	runtime.input.Text = runtime.text
	return runtime, true
}

// acceptPreparedPlatformText 放行纯图片消息，并把图片摘要纳入无消息 ID 去重。
func (h *Handler) acceptPreparedPlatformText(runtime *platformMessageRuntime) bool {
	if runtime.text == "" && !runtime.input.HasImages() {
		log.Printf("[handler] received non-text message from %s, skipping", runtime.msg.UserID)
		return false
	}
	if runtime.msg.MessageID != "" && runtime.msg.MessageID != "0" {
		return true
	}
	reservation, duplicate := h.reserveTextMessageWithImages(
		runtime.msg.UserID, runtime.msg.ContextToken, runtime.routeUserID, runtime.text, runtime.input.Images,
	)
	if !duplicate {
		runtime.textDedupReservation = reservation
		return true
	}
	runtime.sendText(duplicateTaskReply())
	return false
}

// dispatchPlatformMessage 先处理内置能力，再执行普通 Agent 消息。
func (h *Handler) dispatchPlatformMessage(runtime platformMessageRuntime) {
	trimmed := strings.TrimSpace(runtime.text)
	if h.trySavePlatformURL(runtime, trimmed) {
		return
	}
	// 仅含 Agent 前缀的图片消息表示把图片发给该 Agent，而不是切换默认 Agent。
	if !(runtime.input.HasImages() && h.isAgentPrefixOnlyMessage(trimmed)) {
		if h.handleBuiltInPlatformCommand(runtime.ctx, platformCommandRequest{
			Message: runtime.msg, RouteUserID: runtime.routeUserID, Reply: runtime.reply,
			Trimmed: trimmed, ClientID: runtime.clientID, MessageKey: runtime.messageKey,
		}) {
			return
		}
		if command := h.unknownSlashCommand(trimmed); command != "" {
			runtime.sendText("命令不存在：" + command + "。请发送 /help 查看可用命令。")
			return
		}
	}
	if !h.allowAgentInvocation(runtime.msg.Platform, runtime.msg.AccountID, runtime.msg.UserID) {
		log.Printf("[handler] rate limit exceeded for %s", agentRateLimitKey(runtime.msg.Platform, runtime.msg.AccountID, runtime.msg.UserID))
		runtime.sendText("请求过于频繁，请稍后再试。")
		return
	}
	h.auditRecord(auditEntry{
		Platform: string(runtime.msg.Platform), User: runtime.msg.UserID,
		Action: "agent_message", Summary: auditMessageSummaryWithImages(runtime.text, runtime.input.Images),
	})
	h.dispatchParsedAgentMessage(runtime)
}

func (h *Handler) unknownSlashCommand(text string) string {
	if !strings.HasPrefix(text, "/") {
		return ""
	}
	for _, field := range strings.Fields(text) {
		if !strings.HasPrefix(field, "/") && !strings.HasPrefix(field, "@") {
			break
		}
		name, ok := h.parseAgentToken(field)
		if !ok {
			break
		}
		if strings.HasPrefix(field, "/") && !h.isKnownAgent(name) {
			return field
		}
	}
	return ""
}

// trySavePlatformURL 在配置保存目录时优先收录单独发送的链接。
func (h *Handler) trySavePlatformURL(runtime platformMessageRuntime, trimmed string) bool {
	saveDir := h.saveDirectory()
	if saveDir == "" || !IsURL(trimmed) {
		return false
	}
	rawURL := ExtractURL(trimmed)
	if rawURL == "" {
		return false
	}
	log.Printf("[handler] saving URL to linkhoard")
	title, err := SaveLinkToLinkhoard(runtime.ctx, saveDir, rawURL)
	if err != nil {
		log.Printf("[handler] link save failed: %v", err)
		runtime.sendText(fmt.Sprintf("保存失败: %v", err))
		return true
	}
	runtime.sendText(fmt.Sprintf("已保存: %s", title))
	return true
}

// dispatchParsedAgentMessage 解析 Agent 别名并选择默认、单播或广播路径。
func (h *Handler) dispatchParsedAgentMessage(runtime platformMessageRuntime) {
	agentNames, message := h.parseCommand(runtime.text)
	if len(agentNames) == 0 {
		h.dispatchDefaultOrAntigravity(runtime)
		return
	}
	private := isAgyPrivateMessage(runtime.msg, runtime.routeUserID)
	if message == "" && runtime.input.HasImages() {
		knownNames := h.knownAgentNames(agentNames)
		if len(knownNames) > 0 {
			agyBlocked := h.agyNamesContainBlocked(knownNames, private)
			if len(knownNames) == 1 && agyBlocked {
				runtime.sendText(agyPrivateOnlyText)
				return
			}
			if !agyBlocked {
				h.clearAntigravityBinding(runtime.msg.AccountID, runtime.routeUserID)
			}
			if len(knownNames) == 1 {
				req := runtime.agentRequest("")
				req.name = knownNames[0]
				h.sendToNamedAgent(req)
				return
			}
			h.broadcastToAgents(newBroadcastAgentsRequest(runtime, knownNames, ""))
			return
		}
	}
	if message == "" {
		knownNames := h.knownAgentNames(agentNames)
		if len(knownNames) > 0 && !h.agyNamesContainBlocked(knownNames, private) {
			h.clearAntigravityBinding(runtime.msg.AccountID, runtime.routeUserID)
		}
		h.handleAgentSwitchMessage(runtime, agentNames)
		return
	}
	knownNames := h.knownAgentNames(agentNames)
	if len(knownNames) == 0 {
		h.dispatchDefaultOrAntigravity(runtime)
		return
	}
	agyBlocked := h.agyNamesContainBlocked(knownNames, private)
	if len(knownNames) == 1 && agyBlocked {
		runtime.sendText(agyPrivateOnlyText)
		return
	}
	if !agyBlocked {
		h.clearAntigravityBinding(runtime.msg.AccountID, runtime.routeUserID)
	}
	if len(knownNames) == 1 {
		req := runtime.agentRequest(message)
		req.name = knownNames[0]
		h.sendToNamedAgent(req)
		return
	}
	h.broadcastToAgents(newBroadcastAgentsRequest(runtime, knownNames, message))
}

func (h *Handler) dispatchDefaultOrAntigravity(runtime platformMessageRuntime) {
	if isFeishuPrivateMessage(runtime.msg, runtime.routeUserID) && h.hasAntigravityBinding(runtime.msg.AccountID, runtime.routeUserID) {
		h.handleAntigravityMessage(runtime)
		return
	}
	h.sendToDefaultAgent(runtime.agentRequest(runtime.text))
}

// isAgentPrefixOnlyMessage 判断文本是否只由已知 Agent 前缀组成。
func (h *Handler) isAgentPrefixOnlyMessage(trimmed string) bool {
	names, message := h.parseCommand(trimmed)
	if len(names) == 0 || strings.TrimSpace(message) != "" {
		return false
	}
	return len(h.knownAgentNames(names)) > 0
}

// handleAgentSwitchMessage 处理仅包含 Agent 名称的窗口切换消息。
func (h *Handler) handleAgentSwitchMessage(runtime platformMessageRuntime, names []string) {
	if len(names) != 1 {
		runtime.sendText("请指定一个 Agent 进行切换，或附上消息内容以广播。")
		return
	}
	if !h.isKnownAgent(names[0]) {
		h.dispatchDefaultOrAntigravity(runtime)
		return
	}
	if h.agyNamePrivateBlocked(names[0], isAgyPrivateMessage(runtime.msg, runtime.routeUserID)) {
		runtime.sendText(agyPrivateOnlyText)
		return
	}
	runtime.sendText(h.switchDefaultWithPrivate(
		runtime.ctx, runtime.routeUserID, names[0],
		isAgyPrivateMessage(runtime.msg, runtime.routeUserID),
	))
}

// knownAgentNames 过滤未配置的 Agent 名称，保持原始顺序。
func (h *Handler) knownAgentNames(names []string) []string {
	known := make([]string, 0, len(names))
	for _, name := range names {
		if h.isKnownAgent(name) {
			known = append(known, name)
		}
	}
	return known
}

// newBroadcastAgentsRequest 组装多 Agent 广播请求。
func newBroadcastAgentsRequest(runtime platformMessageRuntime, names []string, message string) broadcastAgentsRequest {
	input := runtime.input
	input.Text = message
	authorizedIdentity, _ := runtime.msg.AuthorizedIdentity()
	return broadcastAgentsRequest{
		ctx: runtime.ctx, platformName: runtime.msg.Platform, accountID: runtime.msg.AccountID,
		userID: runtime.msg.UserID, routeUserID: runtime.routeUserID, routeIsGroup: runtime.routeIsGroup,
		agyPrivate:         isAgyPrivateMessage(runtime.msg, runtime.routeUserID),
		authorizedIdentity: authorizedIdentity,
		replyWriter:        runtime.reply, names: names, message: agentTaskDisplayMessage(message, input),
		input: input, imageLease: runtime.imageLease,
		clientID: runtime.clientID, messageKey: runtime.messageKey, trace: runtime.trace,
	}
}
