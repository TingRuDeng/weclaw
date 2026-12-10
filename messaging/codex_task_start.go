package messaging

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/google/uuid"
)

type codexTaskPreflightOptions struct {
	ctx      context.Context
	taskOpts codexAgentTaskOptions
	route    codexConversationRoute
	cancel   context.CancelFunc
	// noActiveTurn 控制 ErrCodexNoActiveTurn 时的等待方式：广播与既有调用保持原地等待，
	// 单聊首次启动在锁外等待，重试路径不再等待。
	noActiveTurn codexPreflightNoActiveTurn
}

type codexPreflightNoActiveTurn int

const (
	codexPreflightWaitInline codexPreflightNoActiveTurn = iota
	codexPreflightWaitOutsideLocks
	codexPreflightDoNotWait
)

// preflightCodexTaskStart only intercepts a message when this frontend already
// has a progress lifecycle for the same thread. A new frontend task always
// proceeds through RunCodexTurn, which performs the authoritative read and
// start/steer dispatch itself.
func (h *Handler) preflightCodexTaskStart(opts codexTaskPreflightOptions) (bool, <-chan struct{}) {
	if opts.route.threadID == "" {
		return false, nil
	}
	if _, ok := opts.taskOpts.agent.(agent.CodexInputSteeringAgent); !ok {
		return false, nil
	}
	task, ok := h.activeTask(opts.route.conversationID)
	if !ok {
		return false, nil
	}
	// 飞书需要先把可控任务的补充输入暂存，并展示“引导 / 撤回 / 停止”操作卡；
	// 只读镜像没有可用的控制入口，继续走原有不可接收提示。
	if opts.taskOpts.platform == platform.PlatformFeishu && !codexTaskUsesReadOnlySynchronization(task) {
		return false, nil
	}
	task.mu.Lock()
	sameThread := strings.TrimSpace(task.codexThreadID) == strings.TrimSpace(opts.route.threadID)
	task.mu.Unlock()
	if !sameThread {
		return false, nil
	}
	return h.steerMessageIntoLiveTask(opts, task)
}

// steerMessageIntoLiveTask submits accepted input directly to the canonical
// app-server turn. No WeClaw-private pending queue sits between equal frontends.
// 返回的 done 通道非空时表示需由调用方在释放自身锁后等待旧任务结束。
func (h *Handler) steerMessageIntoLiveTask(opts codexTaskPreflightOptions, task *activeAgentTask) (bool, <-chan struct{}) {
	taskOpts := opts.taskOpts
	steeringAgent, ok := taskOpts.agent.(agent.CodexInputSteeringAgent)
	if !ok {
		return false, nil
	}
	submitCtx := opts.ctx
	if submitCtx == nil {
		submitCtx = taskOpts.ctx
	}
	_, err := steeringAgent.SteerCodexInput(submitCtx, h.codexSteerInputRequest(
		opts.route, task, taskOpts.input, taskOpts.messageKey,
	))
	if errors.Is(err, agent.ErrCodexNoActiveTurn) {
		if codexTaskUsesReadOnlySynchronization(task) {
			opts.cancel()
			sendPlatformText(taskOpts.ctx, taskOpts.reply, taskOpts.userID,
				"当前仅能同步 Codex 任务进度，输入未发送且不会排队。请在运行通道恢复后重新发送。")
			return true, nil
		}
		switch opts.noActiveTurn {
		case codexPreflightWaitOutsideLocks:
			return false, task.done
		case codexPreflightDoNotWait:
			return false, nil
		}
		select {
		case <-task.done:
			return false, nil
		case <-submitCtx.Done():
			opts.cancel()
			sendPlatformText(taskOpts.ctx, taskOpts.reply, taskOpts.userID,
				"Codex Host 已空闲，但本地上一任务的终态同步尚未完成；输入未发送且不会排队，请重新发送。")
			return true, nil
		}
	}
	opts.cancel()
	if err != nil {
		sendPlatformText(taskOpts.ctx, taskOpts.reply, taskOpts.userID,
			"发送到当前共享 Codex 任务失败: "+friendlyAgentError(err))
		return true, nil
	}
	delivery := codexGuideDeliveryResult{ReplyText: codexGuideAcceptedReply}
	if task != nil {
		delivery = h.completeAcceptedCodexGuide(
			taskOpts.ctx, task, taskOpts.reply, taskOpts.messageKey, "已接收新的补充输入。",
		)
	}
	if delivery.ReplyText != "" {
		sendPlatformText(taskOpts.ctx, taskOpts.reply, taskOpts.userID, delivery.ReplyText)
	}
	return true, nil
}

func codexTaskUsesReadOnlySynchronization(task *activeAgentTask) bool {
	if task == nil {
		return false
	}
	task.mu.Lock()
	control := task.externalReservation
	task.mu.Unlock()
	if control == nil {
		return false
	}
	control.mu.Lock()
	readOnly := !control.runtime.state.Controllable
	control.mu.Unlock()
	return readOnly
}

func (h *Handler) codexSteerInputRequest(
	route codexConversationRoute,
	task *activeAgentTask,
	input agent.MessageInput,
	messageKey string,
) agent.CodexTurnRequest {
	request := h.buildCodexRuntimeRequestForTurn(route, route.threadID)
	return agent.CodexTurnRequest{
		Runtime: request, Message: input.Text, Images: input.Images,
		AttemptID: uuid.NewString(), MessageKey: messageKey,
		OnInputAttempt: h.ensureCodexInputAttempts().record,
		OnTurnSteered: func(thread agent.CodexThreadRef, turnID string) error {
			trace, traceErr := task.setTraceThreadTurn(thread.ThreadID, turnID)
			h.recordTraceStage(trace, "task.input_accepted", "running", "input steered to active Codex turn")
			if traceErr != nil {
				log.Printf("[codex-task] 补充输入 trace 同步降级 thread=%q: %v", thread.ThreadID, traceErr)
			}
			if claimErr := h.claimCodexFollowerTurnForTask(
				route.bindingKey, route.conversationID, thread.ThreadID, turnID, task,
			); claimErr != nil {
				h.recordCodexFollowerSyncFailure(route.bindingKey, thread.ThreadID, claimErr)
				log.Printf("[codex-task] 补充输入 follower 同步降级 thread=%q: %v", thread.ThreadID, claimErr)
			}
			return nil
		},
	}
}
