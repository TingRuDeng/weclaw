package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

type codexTurnMetrics struct {
	startedAt    time.Time
	firstEventAt time.Time
}

const codexTurnEventBufferSize = 256

type codexAppServerTurnOptions struct {
	ctx             context.Context
	conversationID  string
	message         string
	images          []ImageInput
	onProgress      func(string)
	onProgressEvent func(ProgressEvent)
	onStarted       func(string) error
	permit          *codexAppServerPermit
}

type codexAppServerTurnRuntime struct {
	opts            codexAppServerTurnOptions
	threadID        string
	pid             int
	turnCh          chan *codexTurnEvent
	turnIDCh        chan string
	startResultCh   chan error
	activeTurnID    string
	startIssued     chan struct{}
	startIssuedOnce sync.Once
	metrics         codexTurnMetrics
	assembler       *codexFinalAssembler
	diagnostics     *codexTurnDiagnostics
	messageProgress codexMessageProgressBuffer
	reconcileError  string
	reconcileCount  uint64
}

func newCodexTurnMetrics(startedAt time.Time) codexTurnMetrics {
	return codexTurnMetrics{startedAt: startedAt}
}

func (m *codexTurnMetrics) markFirstEvent(now time.Time) (time.Duration, bool) {
	if !m.firstEventAt.IsZero() {
		return 0, false
	}
	m.firstEventAt = now
	return now.Sub(m.startedAt), true
}

func (m codexTurnMetrics) elapsed(now time.Time) time.Duration {
	return now.Sub(m.startedAt)
}

func (a *ACPAgent) chatCodexAppServer(opts codexAppServerTurnOptions) (string, error) {
	return a.chatCodexAppServerControlledTurn(opts)
}

func (a *ACPAgent) chatCodexAppServerControlledTurn(opts codexAppServerTurnOptions) (string, error) {
	permit := opts.permit
	if permit == nil {
		var err error
		permit, err = a.ensureCodexAppServerGate().acquire(opts.ctx)
		if err != nil {
			return "", err
		}
		defer permit.release()
	}
	if err := a.ensureCodexAppServerStartedForTurn(opts.ctx, opts.conversationID); err != nil {
		return "", err
	}
	if err := a.validateCodexAccountForWrite(opts.ctx); err != nil {
		return "", err
	}
	threadID, err := a.requireThread(opts.ctx, opts.conversationID)
	if err != nil {
		return "", fmt.Errorf("thread error: %w", err)
	}
	runtime := &codexAppServerTurnRuntime{
		opts: opts, threadID: threadID, pid: a.runtimePID(),
		turnCh: make(chan *codexTurnEvent, codexTurnEventBufferSize), turnIDCh: make(chan string, 1),
		startResultCh: make(chan error, 1), startIssued: make(chan struct{}),
		metrics: newCodexTurnMetrics(time.Now()), assembler: newCodexFinalAssembler(),
		diagnostics: newCodexTurnDiagnostics(codexTurnDiagnosticsLimit),
	}
	if !a.registerTurnChannel(threadID, runtime.turnCh) {
		return "", fmt.Errorf("thread %s already has an active turn", threadID)
	}
	defer a.unregisterTurnChannel(threadID, runtime.turnCh)
	log.Printf("[acp] reusing thread (pid=%d, thread=%s, conversation=%s)", runtime.pid, threadID, opts.conversationID)
	a.startCodexAppServerTurn(runtime)
	return a.collectCodexAppServerTurn(runtime)
}

func (a *ACPAgent) startCodexAppServerTurn(runtime *codexAppServerTurnRuntime) {
	go func() {
		// turn/start 不会恢复已取消的订阅。先注册收集器，再恢复订阅，才能接住
		// resume/start 响应前到达的进度和审批；与 unsubscribe 串行到输入提交结束。
		// 当前 turn 已持有 gate permit，不能反向获取可能正在等待排空的 admission 锁。
		a.codexSubscriptionMu.Lock()
		defer a.codexSubscriptionMu.Unlock()
		if a.codexThreadSubscriptionPending(runtime.opts.conversationID, runtime.threadID) {
			if err := a.resumeThread(runtime.opts.ctx, runtime.opts.conversationID, runtime.threadID); err != nil {
				log.Printf("[acp] turn subscription degraded (thread=%s): %v", runtime.threadID, err)
				dispatchCodexTurnEvent(runtime.turnCh, &codexTurnEvent{Progress: codexSubscriptionDegradedProgress()})
			}
		}
		err := a.callCodexAppServerTurnStart(runtime)
		if err != nil && isMissingThreadError(err) {
			log.Printf("[acp] turn/start failed with missing thread, attempting thread/resume (thread=%s): %v", runtime.threadID, err)
			if resumeErr := a.resumeThread(runtime.opts.ctx, runtime.opts.conversationID, runtime.threadID); resumeErr == nil {
				err = a.callCodexAppServerTurnStart(runtime)
			} else {
				err = fmt.Errorf("%w (resume failed: %v)", err, resumeErr)
			}
		}
		runtime.startResultCh <- err
	}()
}

func (a *ACPAgent) callCodexAppServerTurnStart(runtime *codexAppServerTurnRuntime) error {
	runtime.startIssuedOnce.Do(func() {
		if runtime.startIssued != nil {
			close(runtime.startIssued)
		}
	})
	startedAt := time.Now()
	result, rpcErr := a.rpc(runtime.opts.ctx, "turn/start", codexTurnStartParams{
		ThreadID: runtime.threadID, ApprovalPolicy: a.approvalPolicyForContext(runtime.opts.ctx),
		ApprovalsReviewer: a.approvalReviewerForCodex(),
		Input:             buildCodexUserInputs(runtime.opts.message, runtime.opts.images),
		SandboxPolicy:     map[string]interface{}{"type": a.sandboxPolicyTypeForCodex()},
		Cwd:               a.cwdForConversation(runtime.opts.conversationID),
	})
	err := classifyCodexRejectedTurnStateRace("turn/start", rpcErr)
	if turnID := codexTurnIDFromStartResult(result); turnID != "" {
		if runtime.opts.onStarted != nil {
			if acceptErr := runtime.opts.onStarted(turnID); acceptErr != nil {
				return a.rejectStartedCodexTurn(runtime.threadID, turnID, acceptErr)
			}
		}
		runtime.turnIDCh <- turnID
	} else if runtime.opts.onStarted != nil && err == nil {
		err = fmt.Errorf("Codex turn/start 响应缺少 turn ID")
	}
	a.logCodexTurnStart(runtime, time.Since(startedAt), err)
	return err
}

func (a *ACPAgent) logCodexTurnStart(runtime *codexAppServerTurnRuntime, elapsed time.Duration, err error) {
	if err != nil {
		log.Printf("[acp] turn/start failed (pid=%d, thread=%s, conversation=%s, elapsed=%s): %v", runtime.pid, runtime.threadID, runtime.opts.conversationID, elapsed, err)
		return
	}
	log.Printf("[acp] turn/start accepted (pid=%d, thread=%s, conversation=%s, elapsed=%s)", runtime.pid, runtime.threadID, runtime.opts.conversationID, elapsed)
}

func (a *ACPAgent) collectCodexAppServerTurn(runtime *codexAppServerTurnRuntime) (string, error) {
	detach := codexObserverDetachFromContext(runtime.opts.ctx)
	startResultCh := runtime.startResultCh
	reconcileTicker := time.NewTicker(codexThreadWatchReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-detach:
			return detachCodexAppServerTurn(runtime)
		case <-runtime.opts.ctx.Done():
			return a.cancelCodexAppServerTurn(runtime)
		case err := <-startResultCh:
			startResultCh = nil
			if err != nil {
				return a.handleCodexAppServerTurnStartError(runtime, err)
			}
		case runtime.activeTurnID = <-runtime.turnIDCh:
		case <-reconcileTicker.C:
			if startResultCh != nil || strings.TrimSpace(runtime.activeTurnID) == "" {
				continue
			}
			result, done, err := a.reconcileCodexAppServerTurn(runtime)
			if !done && err != nil {
				runtime.recordReconcileFailure(err)
				continue
			}
			runtime.clearReconcileFailure()
			if done {
				return result, err
			}
		case evt := <-runtime.turnCh:
			result, done, err := a.handleCodexAppServerEvent(runtime, evt)
			if !done && err == nil {
				continue
			}
			// app-server 可以在 turn/start 响应到达前投递进度、审批甚至终态。
			// 非终态必须立即处理，避免服务端等待审批响应；但本地生命周期
			// 只有在 OnTurnStarted 已提交后才能结束，否则迟到的 accept 会失败。
			if startResultCh != nil {
				select {
				case <-detach:
					return detachCodexAppServerTurn(runtime)
				case <-runtime.opts.ctx.Done():
					return a.cancelCodexAppServerTurn(runtime)
				case startErr := <-startResultCh:
					startResultCh = nil
					if startErr != nil {
						return a.handleCodexAppServerTurnStartError(runtime, startErr)
					}
				}
			}
			return result, err
		}
	}
}

// reconcileCodexAppServerTurn 用指定 turn 的权威快照弥补实时终态通知丢失。
// 读取失败只降低同步能力；未知状态不能被猜测成终态，也不能触发自动重试输入。
func (a *ACPAgent) reconcileCodexAppServerTurn(runtime *codexAppServerTurnRuntime) (string, bool, error) {
	state, _, pendingFirstTurn, _, err := a.readCodexAppServerThreadSnapshotResultWithItems(
		runtime.opts.ctx, runtime.threadID, runtime.activeTurnID, false,
	)
	if err != nil {
		return "", false, err
	}
	if pendingFirstTurn || strings.TrimSpace(state.LastTurnID) != strings.TrimSpace(runtime.activeTurnID) {
		return "", false, nil
	}
	if state.Active {
		return "", false, nil
	}
	if interrupted := interruptedCodexThreadStateError(state, runtime.threadID, runtime.activeTurnID); interrupted != nil {
		log.Printf("[acp] turn terminal reconciled (pid=%d, thread=%s, turn=%s, conversation=%s, status=%s, elapsed=%s)",
			runtime.pid, runtime.threadID, runtime.activeTurnID, runtime.opts.conversationID,
			state.LastTurnStatus, runtime.metrics.elapsed(time.Now()))
		return "", true, interrupted
	}
	if failed := failedCodexThreadStateError(state); failed != nil {
		return "", true, failed
	}
	if !isCodexDesktopTerminalStatus(state.LastTurnStatus) {
		return "", false, nil
	}
	log.Printf("[acp] turn terminal reconciled (pid=%d, thread=%s, turn=%s, conversation=%s, status=%s, elapsed=%s)",
		runtime.pid, runtime.threadID, runtime.activeTurnID, runtime.opts.conversationID,
		state.LastTurnStatus, runtime.metrics.elapsed(time.Now()))
	if result := runtime.assembler.finalText(); result != "" {
		return result, true, nil
	}
	state, _, _, _, err = a.readCodexAppServerThreadSnapshotResult(
		runtime.opts.ctx, runtime.threadID, runtime.activeTurnID,
	)
	if err != nil {
		return "", false, err
	}
	if result := strings.TrimSpace(state.LastAgentMessageText); result != "" {
		return result, true, nil
	}
	return "", true, fmt.Errorf("agent returned empty response")
}

func (runtime *codexAppServerTurnRuntime) recordReconcileFailure(err error) {
	summary := err.Error()
	if runtime.reconcileError != summary {
		runtime.reconcileError = summary
		runtime.reconcileCount = 0
	}
	runtime.reconcileCount++
	if runtime.reconcileCount&(runtime.reconcileCount-1) != 0 {
		return
	}
	log.Printf("[acp] turn terminal reconciliation degraded (pid=%d, thread=%s, turn=%s, conversation=%s, attempts=%d): %v",
		runtime.pid, runtime.threadID, runtime.activeTurnID, runtime.opts.conversationID,
		runtime.reconcileCount, err)
}

func (runtime *codexAppServerTurnRuntime) clearReconcileFailure() {
	runtime.reconcileError = ""
	runtime.reconcileCount = 0
}

func (a *ACPAgent) handleCodexAppServerTurnStartError(runtime *codexAppServerTurnRuntime, err error) (string, error) {
	if errors.Is(err, ErrCodexInputDeliveryUnknown) || isCodexRejectedTurnStateRace(err) ||
		errors.Is(err, errCodexTurnStartAcceptanceFailed) {
		// 明确未接受的写入竞态必须保留结构化分类，交给上层决定是否重读重试。
		return "", err
	}
	result, _, handledErr := a.handleCodexAppServerEvent(runtime, &codexTurnEvent{Kind: "error", Text: err.Error()})
	return result, handledErr
}

func detachCodexAppServerTurn(runtime *codexAppServerTurnRuntime) (string, error) {
	runtime.messageProgress.flush(progressCallbacks{
		onText: runtime.opts.onProgress, onEvent: runtime.opts.onProgressEvent,
	})
	log.Printf("[acp] turn observer detached without interrupt (pid=%d, thread=%s, conversation=%s, elapsed=%s)",
		runtime.pid, runtime.threadID, runtime.opts.conversationID, runtime.metrics.elapsed(time.Now()))
	return "", ErrCodexObserverDetached
}

func (a *ACPAgent) cancelCodexAppServerTurn(runtime *codexAppServerTurnRuntime) (string, error) {
	runtime.messageProgress.flush(progressCallbacks{
		onText: runtime.opts.onProgress, onEvent: runtime.opts.onProgressEvent,
	})
	err := runtime.opts.ctx.Err()
	log.Printf("[acp] turn context done (pid=%d, thread=%s, conversation=%s, elapsed=%s): %v", runtime.pid, runtime.threadID, runtime.opts.conversationID, runtime.metrics.elapsed(time.Now()), err)
	if interruptErr := a.interruptCancelledCodexTurn(
		runtime.threadID, runtime.activeTurnID, runtime.turnIDCh, runtime.startIssued, runtime.startResultCh,
	); interruptErr != nil {
		return "", fmt.Errorf("%w: remote turn interrupt failed: %w", err, interruptErr)
	}
	return "", err
}

func (a *ACPAgent) handleCodexAppServerEvent(runtime *codexAppServerTurnRuntime, evt *codexTurnEvent) (string, bool, error) {
	if latency, ok := runtime.metrics.markFirstEvent(time.Now()); ok {
		log.Printf("[acp] first turn event (pid=%d, thread=%s, conversation=%s, kind=%s, elapsed=%s)", runtime.pid, runtime.threadID, runtime.opts.conversationID, evt.Kind, latency)
	}
	callbacks := progressCallbacks{onText: runtime.opts.onProgress, onEvent: runtime.opts.onProgressEvent}
	runtime.messageProgress.beforeEvent(evt, callbacks)
	if handled, err := a.handleCodexAppServerInteraction(runtime, evt); handled {
		return "", false, err
	}
	if result, done, err := handleCodexAppServerTerminal(runtime, evt); done {
		return result, true, err
	}
	if evt.Progress != nil {
		runtime.diagnostics.remember(codexProgressPrefix + evt.Progress.DisplayText())
		callbacks.emit(*evt.Progress)
		return "", false, nil
	}
	if evt.Kind == "progress" {
		// 兼容无法提供结构化摘要的旧 watcher 事件。
		return "", false, nil
	}
	collectCodexAppServerContent(runtime, evt)
	if evt.Kind != "completed" {
		return "", false, nil
	}
	return finishCodexAppServerTurn(runtime)
}

func (a *ACPAgent) handleCodexAppServerInteraction(runtime *codexAppServerTurnRuntime, evt *codexTurnEvent) (bool, error) {
	progressText := ""
	progressKind := ProgressKindApproval
	progressID := ""
	var handle func() error
	if evt.Approval != nil {
		progressText = "进展：Codex 请求权限审批。"
		progressID = strings.TrimSpace(evt.Approval.Request.RequestID)
		handle = func() error { return a.handleCodexApprovalEvent(runtime.opts.ctx, evt) }
	} else if evt.UserInput != nil {
		progressText = "进展：Codex 请求补充信息。"
		progressKind = ProgressKindUserInput
		progressID = strings.TrimSpace(evt.UserInput.Request.RequestID)
		handle = func() error { return a.handleCodexUserInputEvent(runtime.opts.ctx, evt) }
	} else {
		return false, nil
	}
	runtime.diagnostics.remember(progressText)
	progressCallbacks{onText: runtime.opts.onProgress, onEvent: runtime.opts.onProgressEvent}.emit(ProgressEvent{
		ID: progressID, Kind: progressKind, State: ProgressStateRunning, Sequence: evt.Sequence,
		Summary: strings.TrimSpace(strings.TrimPrefix(progressText, codexProgressPrefix)), Text: progressText,
	})
	if err := handle(); err != nil {
		a.abandonCodexTurnEvent(runtime.threadID, evt)
		return true, fmt.Errorf("%w: Codex 交互响应失败: %w", errCodexInteractionResponseFailed, err)
	}
	return true, nil
}

func handleCodexAppServerTerminal(runtime *codexAppServerTurnRuntime, evt *codexTurnEvent) (string, bool, error) {
	if evt.Kind == "interrupted" {
		turnID := firstNonEmpty(evt.TurnID, runtime.activeTurnID)
		log.Printf("[acp] turn observation interrupted (pid=%d, thread=%s, turn=%s, conversation=%s, elapsed=%s)", runtime.pid, runtime.threadID, turnID, runtime.opts.conversationID, runtime.metrics.elapsed(time.Now()))
		return "", true, &CodexTurnInterruptedError{ThreadID: runtime.threadID, TurnID: turnID}
	}
	if evt.Kind != "error" {
		return "", false, nil
	}
	errorText := runtime.diagnostics.withError(evt.Text)
	log.Printf("[acp] turn failed (pid=%d, thread=%s, conversation=%s, elapsed=%s): %.200s", runtime.pid, runtime.threadID, runtime.opts.conversationID, runtime.metrics.elapsed(time.Now()), errorText)
	return "", true, fmt.Errorf("turn error: %s", errorText)
}

func collectCodexAppServerContent(runtime *codexAppServerTurnRuntime, evt *codexTurnEvent) {
	if evt.Delta != "" {
		runtime.assembler.addDelta(evt.ItemID, evt.MessagePhase, evt.Delta)
	}
	if evt.Text == "" {
		return
	}
	if evt.Kind == "item_completed" {
		runtime.assembler.addCompleted(evt.ItemID, evt.MessagePhase, evt.Text)
		runtime.messageProgress.observeCompleted(evt, progressCallbacks{
			onText: runtime.opts.onProgress, onEvent: runtime.opts.onProgressEvent,
		})
		return
	}
	runtime.assembler.addSnapshot(evt.ItemID, evt.MessagePhase, evt.Text)
}

func finishCodexAppServerTurn(runtime *codexAppServerTurnRuntime) (string, bool, error) {
	log.Printf("[acp] turn completed (pid=%d, thread=%s, conversation=%s, elapsed=%s)", runtime.pid, runtime.threadID, runtime.opts.conversationID, runtime.metrics.elapsed(time.Now()))
	result := runtime.assembler.finalText()
	if result == "" {
		return "", true, fmt.Errorf("agent returned empty response")
	}
	return result, true, nil
}

func (a *ACPAgent) rejectStartedCodexTurn(threadID string, turnID string, cause error) error {
	interruptCtx, cancel := context.WithTimeout(context.Background(), codexInterruptTimeout)
	defer cancel()
	_, err := a.rpc(interruptCtx, "turn/interrupt", map[string]interface{}{
		"threadId": threadID, "turnId": turnID,
	})
	if err != nil {
		return fmt.Errorf("%w；中断已启动 turn 失败: %v", cause, err)
	}
	return cause
}

// clearCodexThread 清理指定 conversation 的 thread 映射，仅供用户显式切换或新建会话。
func (a *ACPAgent) clearCodexThread(conversationID string) string {
	_, oldThreadID := a.invalidateCodexThreadBinding(conversationID)
	a.persistState()
	return oldThreadID
}
