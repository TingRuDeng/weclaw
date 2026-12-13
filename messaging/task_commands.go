package messaging

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

const queuedAgentMessage = "已排队，将在当前任务结束后自动执行。"

const sharedCodexStopAccepted = "已发送停止请求；这会同时停止本地 Codex 和当前消息窗口中的共享任务，正在等待任务结束。"

type taskCommandRequest struct {
	ctx                context.Context
	platformName       platform.PlatformName
	accountID          string
	authorizedIdentity string
	actorUserID        string
	routeUserID        string
	agyPrivate         bool
	reply              platform.Replier
	clientID           string
	messageKey         string
	targetKey          string
	targetAgentName    string
	expectation        pendingTaskControlExpectation
}

type taskCommandTarget struct {
	name  string
	agent agent.Agent
	key   string
}

type externalCodexTaskCommand struct {
	ctx         context.Context
	key         string
	agentName   string
	agent       agent.Agent
	actor       string
	reply       platform.Replier
	messageKey  string
	expectation pendingTaskControlExpectation
}

// previewPendingCodexMessage 限制微信提示里的消息预览长度，避免长输入刷屏。
func previewPendingCodexMessage(message string) string {
	runes := []rune(strings.TrimSpace(message))
	if len(runes) <= pendingCodexPreviewRunes {
		return string(runes)
	}
	return string(runes[:pendingCodexPreviewRunes]) + "..."
}

func (h *Handler) handleGuideCommand(req taskCommandRequest) {
	target, err := h.resolveTaskCommandTarget(req)
	if err != nil {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, err.Error())
		return
	}
	if isClaudeAgent(target.name, target.agent.Info()) {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Claude 当前不支持 /guide；消息可排队并在当前任务结束后自动执行。")
		return
	}
	if isPiRPCAgent(target.name, target.agent) {
		h.handlePiGuideCommand(req, target)
		return
	}
	external, _, denied := h.externalCodexControlState(target.key, req.actorUserID)
	if denied {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "只有任务发起人可以发送引导消息。")
		return
	}
	if external {
		text, handled := h.steerPendingGuideToExternalCodex(externalCodexTaskCommand{
			ctx: req.ctx, key: target.key, agentName: target.name, actor: req.actorUserID,
			reply: req.reply, messageKey: req.messageKey,
			expectation: req.expectation,
		})
		if handled && text != "" {
			sendPlatformText(req.ctx, req.reply, req.actorUserID, text)
		} else if !handled {
			sendPlatformText(req.ctx, req.reply, req.actorUserID, "当前没有可发送的引导对话。")
		}
		return
	}
	pending, task, ok, denied := h.detachPendingGuideExpected(target.key, req.actorUserID, req.expectation)
	if denied {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "只有任务发起人可以发送引导消息。")
		return
	}
	if !ok {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "当前没有可发送的引导对话。")
		return
	}
	if !waitForActiveTask(req.ctx, task) {
		pending.discard()
		return
	}
	// 原 pending 已从任务槽位移除；新任务在入口 retain 后会持有独立引用，
	// 因此这里发送完成即可释放本次替换前的租约。
	h.sendToNamedAgent(agentMessageRequest{ctx: req.ctx, platformName: req.platformName, accountID: req.accountID, userID: req.actorUserID, routeUserID: req.routeUserID, agyPrivate: req.agyPrivate, authorizedIdentity: req.authorizedIdentity, reply: req.reply, name: target.name, message: pending.message, input: pendingTaskInput(pending), imageLease: pending.imageLease, clientID: req.clientID, messageKey: req.messageKey})
	pending.discard()

}

func (h *Handler) handleCancelPendingGuide(req taskCommandRequest) string {
	target, err := h.resolveTaskCommandTarget(req)
	if err != nil {
		return err.Error()
	}
	cleared, guideDenied := h.clearPendingGuideExpected(target.key, req.actorUserID, req.expectation)
	if guideDenied {
		return "只有任务发起人可以撤回暂存消息。"
	}
	if !cleared {
		return "当前没有可撤回的暂存消息。/cancel 仅撤回暂存输入；如需停止正在执行的任务，请发送 /stop。"
	}
	return "已撤回该消息。"
}

func (h *Handler) handleStopActiveTask(req taskCommandRequest) string {
	target, err := h.resolveTaskCommandTarget(req)
	if err != nil {
		return err.Error()
	}
	if isPiRPCAgent(target.name, target.agent) {
		return h.stopPiAgentTask(req, target)
	}
	if isCodexAgent(target.name, target.agent.Info()) {
		if reply, handled := h.interruptExternalCodexTask(externalCodexTaskCommand{
			ctx: req.ctx, key: target.key, agent: target.agent, actor: req.actorUserID,
			expectation: req.expectation,
		}); handled {
			if taskStopAuditAccepted(reply) {
				h.auditAcceptedTaskStop(req, target.name)
			}
			return reply
		}
	}
	cancelled, denied := h.cancelActiveTaskExpected(target.key, req.actorUserID, req.expectation)
	if denied {
		return "只有任务发起人可以停止当前任务。"
	}
	if !cancelled {
		return "当前没有可停止的任务。"
	}
	h.auditAcceptedTaskStop(req, target.name)
	return "已停止当前任务。"
}

func (h *Handler) auditAcceptedTaskStop(req taskCommandRequest, agentName string) {
	h.auditRecord(auditEntry{
		Platform: string(req.platformName), User: req.actorUserID, Agent: strings.TrimSpace(agentName),
		Action: "task_stop", Summary: "outcome=accepted",
	})
}

func taskStopAuditAccepted(reply string) bool {
	return reply == "已停止当前任务。" || strings.HasPrefix(reply, "已发送停止请求")
}

// steerPendingGuideToExternalCodex 将暂存消息发送到 Codex App 的活动 turn。
func (h *Handler) steerPendingGuideToExternalCodex(req externalCodexTaskCommand) (string, bool) {
	ag, err := h.getAgent(req.ctx, req.agentName)
	if err != nil {
		return fmt.Sprintf("Codex Agent 不可用: %v", err), true
	}
	steeringAg, ok := ag.(agent.CodexInputSteeringAgent)
	if !ok {
		return "", false
	}
	controlReq := externalCodexControlRequest{
		ctx: req.ctx, key: req.key, ag: ag, actor: req.actor, action: "guide",
	}
	target, handled, resolveErr := h.resolveCachedExternalCodexControl(controlReq)
	if handled && resolveErr != nil {
		return resolveErr.Error(), true
	}
	if !handled {
		return "", false
	}
	controlCtx, cancel := h.codexThreadControlContext(req.ctx)
	defer cancel()
	unlock, err := h.lockCodexThreadControlContext(controlCtx, target.threadID)
	if err != nil {
		return fmt.Sprintf("等待 Codex 会话控制超时: %v", err), true
	}
	defer unlock()
	target, resolveErr = h.resolveExternalCodexControlLocked(controlCtx, controlReq, target)
	if resolveErr != nil {
		return resolveErr.Error(), true
	}
	pending, _, _, task, ok, denied := h.takeExternalCodexGuideExpected(req.key, req.actor, req.expectation)
	if denied {
		return "只有任务发起人可以发送引导消息。", true
	}
	if !ok {
		if !req.expectation.empty() {
			return "该暂存消息已处理，或操作卡片已经过期。", true
		}
		return "", false
	}
	task.mu.Lock()
	routeUserID, taskAgentName := task.routeUserID, task.agentName
	task.mu.Unlock()
	bindingKey := codexBindingKey(routeUserID, taskAgentName)
	workspaceRoot, _ := h.ensureCodexSessions().getActiveWorkspace(bindingKey)
	route := codexConversationRoute{
		bindingKey: bindingKey, workspaceRoot: workspaceRoot,
		conversationID: req.key, threadID: target.threadID,
	}
	_, err = steeringAg.SteerCodexInput(controlCtx, h.codexSteerInputRequest(
		route, task, pendingTaskInput(pending), req.messageKey,
	))
	if err != nil {
		// Once a guide submission is attempted it must never remain queued: an
		// unknown write could otherwise execute the same input again later.
		h.finishExternalCodexGuide(req.key, task, true)
		if errors.Is(err, agent.ErrCodexNoActiveTurn) {
			return "当前任务刚刚结束，引导未发送且不会自动补发；请作为新消息重新发送。", true
		}
		return "发送到当前共享 Codex 任务失败: " + friendlyAgentError(err), true
	}
	h.finishExternalCodexGuide(req.key, task, true)
	delivery := h.completeAcceptedCodexGuide(
		controlCtx, task, req.reply, req.messageKey, "已发送引导对话。",
	)
	return delivery.ReplyText, true
}

// interruptExternalCodexTask 停止共享 host 中由当前任务发起人控制的活动 turn。
func (h *Handler) interruptExternalCodexTask(req externalCodexTaskCommand) (string, bool) {
	runtimeAg, ok := req.agent.(agent.CodexThreadRuntimeAgent)
	if !ok {
		return "", false
	}
	target, handled, err := h.resolveExternalCodexControl(externalCodexControlRequest{
		ctx: req.ctx, key: req.key, ag: req.agent, actor: req.actor, action: "停止",
	})
	if !handled {
		return "", false
	}
	if err != nil {
		return err.Error(), true
	}
	if target.task == nil {
		if !req.expectation.empty() {
			return "该暂存消息已处理，或操作卡片已经过期。", true
		}
		if err := runtimeAg.InterruptCodexThread(req.ctx, req.key, target.threadID, target.turnID); err != nil {
			return fmt.Sprintf("停止当前共享 Codex 任务失败: %v", err), true
		}
		return sharedCodexStopAccepted, true
	}
	target.task.mu.Lock()
	matches := target.task.matchesPendingTaskControlLocked(req.expectation)
	target.task.mu.Unlock()
	if !matches {
		return "该暂存消息已处理，或操作卡片已经过期。", true
	}
	stop := target.task.beginStopRequest(taskStopRequest{actor: req.actor, mode: taskStopRemote})
	switch stop.status {
	case taskStopDenied:
		return "只有任务发起人可以控制当前任务", true
	case taskStopTerminal:
		return "当前任务已经结束，无需停止。", true
	case taskStopAlreadyRequested:
		return sharedCodexStopAccepted, true
	}
	if err := runtimeAg.InterruptCodexThread(req.ctx, req.key, target.threadID, target.turnID); err != nil {
		target.task.rollbackRemoteStop()
		return fmt.Sprintf("停止当前共享 Codex 任务失败: %v", err), true
	}
	if target.task.commitRemoteStop() == taskStopTerminal {
		return "当前任务已经结束，无需停止。", true
	}
	return sharedCodexStopAccepted, true
}

// handleCancelCommand 已并入 /cancel(撤回暂存) 与 /stop(停止运行) 两个独立命令，保留占位以便检索历史语义。

func (h *Handler) cancelActiveTask(key string, actor string) (bool, bool) {
	return h.cancelActiveTaskExpected(key, actor, pendingTaskControlExpectation{})
}

func (h *Handler) cancelActiveTaskExpected(key string, actor string, expectation pendingTaskControlExpectation) (bool, bool) {
	h.tasks.mu.Lock()
	task := h.tasks.active[key]
	if task == nil {
		h.tasks.mu.Unlock()
		return false, false
	}
	task.mu.Lock()
	matches := task.matchesPendingTaskControlLocked(expectation)
	task.mu.Unlock()
	if !matches {
		h.tasks.mu.Unlock()
		return false, false
	}
	stop := task.beginStopRequest(taskStopRequest{
		actor: strings.TrimSpace(actor), mode: taskStopLocal,
	})
	h.tasks.mu.Unlock()
	switch stop.status {
	case taskStopDenied:
		return false, true
	case taskStopTerminal:
		return false, false
	case taskStopAlreadyRequested:
		return true, false
	default:
		stop.cancel()
		return true, false
	}
}

// resolveTaskCommandTarget 按当前窗口 Agent 定位任务，避免 Claude 控制命令误发给 Codex。
func (h *Handler) resolveTaskCommandTarget(req taskCommandRequest) (taskCommandTarget, error) {
	if strings.TrimSpace(req.targetKey) != "" && strings.TrimSpace(req.targetAgentName) != "" {
		if h.agyNamePrivateBlocked(req.targetAgentName, req.agyPrivate) {
			return taskCommandTarget{}, errors.New(agyPrivateOnlyText)
		}
		ag, err := h.getAgent(req.ctx, req.targetAgentName)
		if err != nil {
			return taskCommandTarget{}, fmt.Errorf("%s Agent 不可用: %w", req.targetAgentName, err)
		}
		if !req.agyPrivate && isAgyACPAgent(req.targetAgentName, ag) {
			return taskCommandTarget{}, errors.New(agyPrivateOnlyText)
		}
		return taskCommandTarget{name: req.targetAgentName, agent: ag, key: req.targetKey}, nil
	}
	name := h.defaultAgentNameForRoute(req.routeUserID, req.platformName, req.accountID)
	if strings.TrimSpace(name) == "" {
		return taskCommandTarget{}, fmt.Errorf("当前窗口没有可控制的 Agent")
	}
	if h.agyNamePrivateBlocked(name, req.agyPrivate) {
		return taskCommandTarget{}, errors.New(agyPrivateOnlyText)
	}
	ag, err := h.getAgent(req.ctx, name)
	if err != nil {
		return taskCommandTarget{}, fmt.Errorf("Agent %q 不可用: %v", name, err)
	}
	if !req.agyPrivate && isAgyACPAgent(name, ag) {
		return taskCommandTarget{}, errors.New(agyPrivateOnlyText)
	}
	key := h.agentExecutionKeyForRoute(req.actorUserID, req.routeUserID, name, ag)
	return taskCommandTarget{name: name, agent: ag, key: key}, nil
}

func waitForActiveTask(ctx context.Context, task *activeAgentTask) bool {
	if task == nil {
		return true
	}
	select {
	case <-task.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// handlePiGuideCommand 把暂存消息原子转交为 Pi steer，不取消当前运行任务。
func (h *Handler) handlePiGuideCommand(req taskCommandRequest, target taskCommandTarget) {
	pending, task, ok, denied := h.takePendingGuideExpected(target.key, req.actorUserID, req.expectation)
	if denied {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "只有任务发起人可以发送引导消息。")
		return
	}
	if !ok {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "当前没有可发送的引导对话。")
		return
	}
	defer h.finishPiGuide(target.key, task, pending)
	control, ok := target.agent.(agent.PiRPCTaskControlAgent)
	if !ok {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "当前 Pi Agent 不支持引导消息。")
		return
	}
	conversationID := piTaskConversationID(task, req.routeUserID, target.name, h.piWorkspaceRootForRoute(req.routeUserID, target.name, target.agent))
	if err := control.SteerPi(req.ctx, conversationID, pendingTaskInput(pending)); err != nil {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "发送引导消息失败："+friendlyAgentError(err))
		return
	}
	sendPlatformText(req.ctx, req.reply, req.actorUserID, "已将引导消息发送给当前 Pi 任务。")
}

// stopPiAgentTask 先走 clear_queue → abort → agent_settled，失败时回退取消 taskCtx。
func (h *Handler) stopPiAgentTask(req taskCommandRequest, target taskCommandTarget) string {
	control, ok := target.agent.(agent.PiRPCTaskControlAgent)
	if !ok {
		return "当前 Pi Agent 不支持停止任务。"
	}
	h.tasks.mu.Lock()
	task := h.tasks.active[target.key]
	if task == nil {
		h.tasks.mu.Unlock()
		return "当前没有可停止的任务。"
	}
	task.mu.Lock()
	matches := task.matchesPendingTaskControlLocked(req.expectation)
	task.mu.Unlock()
	if !matches {
		h.tasks.mu.Unlock()
		return "该操作卡片已经过期。"
	}
	stop, pending := task.beginStopRequestAndClearPending(taskStopRequest{
		actor: strings.TrimSpace(req.actorUserID), mode: taskStopRemote,
	})
	h.tasks.mu.Unlock()
	pending.discard()
	switch stop.status {
	case taskStopDenied:
		return "只有任务发起人可以停止当前任务。"
	case taskStopTerminal:
		return "当前任务已经结束，无需停止。"
	case taskStopAlreadyRequested:
		return "已发送停止请求，正在等待任务结束。"
	}
	conversationID := piTaskConversationID(task, req.routeUserID, target.name, h.piWorkspaceRootForRoute(req.routeUserID, target.name, target.agent))
	if err := control.StopPi(req.ctx, conversationID); err != nil {
		task.mu.Lock()
		cancel := task.cancel
		task.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		task.rollbackRemoteStop()
		return "停止 Pi 任务失败，已回退取消当前任务：" + friendlyAgentError(err)
	}
	if task.commitRemoteStop() == taskStopTerminal {
		return "当前任务已经结束，无需停止。"
	}
	// StopPi 可能在 worker 尚未创建时返回；取消 taskCtx 保证后续启动立即收敛。
	task.mu.Lock()
	cancel := task.cancel
	task.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.auditAcceptedTaskStop(req, target.name)
	return "已停止当前任务。"
}
