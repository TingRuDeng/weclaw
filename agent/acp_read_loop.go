package agent

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/observability"
)

// readLoop reads NDJSON lines from stdout and dispatches to pending requests or notification channels.
// scanner/cmd/processDone/epoch 由启动方在持锁时捕获，循环内不再回读 ACPAgent 字段，
// 避免旧 loop 在重启后清空新连接或使用新进程资源。
func (a *ACPAgent) readLoop(scanner *bufio.Scanner, cmd *exec.Cmd, processDone chan error, epoch uint64) {
	if scanner == nil {
		return
	}

	for scanner.Scan() {
		if !a.handleCurrentACPWireLine(scanner, epoch, scanner.Text()) {
			break
		}
	}
	var waitErr error
	if cmd != nil && processDone != nil {
		waitErr = reapACPProcess(cmd)
		processDone <- waitErr
		close(processDone)
	}
	a.finishReadLoop(scanner, epoch, waitErr)
	log.Println("[acp] read loop ended")
}

// reapACPProcess 是标准 ACP 子进程唯一调用 Cmd.Wait 的位置。正常退出先给
// Wait 一个很短的收敛窗口；若进程只关闭 stdout 却仍存活，再按优雅终止、
// 进程组清理的顺序回收。
func reapACPProcess(cmd *exec.Cmd) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(50 * time.Millisecond):
	}
	if cmd.Cancel != nil {
		_ = cmd.Cancel()
	} else if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case err := <-done:
		return err
	case <-time.After(acpKillGrace):
	}
	sweepProcessGroup(cmd)
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case err := <-done:
		return err
	case <-time.After(acpKillGrace):
		return fmt.Errorf("ACP process did not exit after kill")
	}
}

// handleCurrentACPWireLine 在同一临界区核对 reader generation 并完成分发。
// 任何同步回包都延迟到释放 wireDispatchMu 后写入，避免阻塞写入时与 Stop/断连互斥锁死锁。
func (a *ACPAgent) handleCurrentACPWireLine(scanner *bufio.Scanner, epoch uint64, line string) bool {
	a.wireDispatchMu.Lock()
	a.mu.Lock()
	current := a.scanner == scanner && a.wireEpoch == epoch
	a.mu.Unlock()
	if !current {
		a.wireDispatchMu.Unlock()
		return false
	}
	replyFn := a.processACPWireLine(line)
	a.wireDispatchMu.Unlock()
	if replyFn != nil {
		replyFn()
	}
	return true
}

// handleACPWireLine 解析单条 NDJSON，并区分响应、服务端请求与主动通知。
func (a *ACPAgent) handleACPWireLine(line string) {
	if replyFn := a.processACPWireLine(line); replyFn != nil {
		replyFn()
	}
}

func (a *ACPAgent) processACPWireLine(line string) func() {
	if line == "" {
		return nil
	}
	msg, kind, err := unmarshalRPCMessage(line)
	if err != nil {
		log.Printf("[acp] failed to parse message: %v", err)
		return nil
	}
	msg.Sequence = a.wireSequence.Add(1)
	a.mu.Lock()
	epoch := a.wireEpoch
	a.mu.Unlock()
	a.recordProtocolTrace("inbound", epoch, msg.Sequence, observability.TraceContext{}, []byte(line))
	if kind == rpcMessageResponse {
		a.dispatchACPResponse(&msg)
		return nil
	}
	if kind == rpcMessageRequest {
		replyFn, reqErr := a.prepareACPServerRequest(msg, line)
		if reqErr != nil {
			log.Printf("[acp] failed to respond to server request %q: %v", msg.Method, reqErr)
		}
		return replyFn
	}
	if handled, replyFn := a.dispatchACPNotificationWithReply(msg, line); handled {
		return replyFn
	}
	if a.shouldLogUnhandledMethod(msg.Method, time.Now()) {
		log.Printf("[acp] unhandled method: %s", msg.Method)
	}
	return nil
}

func (a *ACPAgent) recordProtocolTrace(direction string, epoch uint64, sequence uint64, trace observability.TraceContext, raw []byte) {
	if a == nil || a.protocolTrace == nil || len(raw) == 0 {
		return
	}
	_ = a.protocolTrace.RecordProtocol(observability.ProtocolRecord{
		Trace: trace, Direction: direction, AgentName: a.configuredName,
		Protocol: a.protocol, WireEpoch: epoch, Sequence: sequence, Raw: raw,
	})
}

// dispatchACPResponse 将响应投递给对应 RPC 等待者。
func (a *ACPAgent) dispatchACPResponse(msg *rpcResponse) {
	a.pending.deliver(msg)
}

// dispatchACPNotificationWithReply 处理标准 ACP 通知并转交 Codex 专属分组，返回锁外执行的回复回调。
func (a *ACPAgent) dispatchACPNotificationWithReply(msg rpcResponse, line string) (bool, func()) {
	switch msg.Method {
	case "session/update":
		a.handleSessionUpdateAt(msg.Params, msg.Sequence)
		return true, nil
	case "session/request_permission":
		return true, a.preparePermissionRequestAt(line, msg.Sequence)
	default:
		return a.dispatchCodexNotificationWithReply(msg, line)
	}
}

// dispatchCodexNotification 按职责分组处理 Codex app-server 事件。
func (a *ACPAgent) dispatchCodexNotification(msg rpcResponse, line string) bool {
	handled, replyFn := a.dispatchCodexNotificationWithReply(msg, line)
	if replyFn != nil {
		replyFn()
	}
	return handled
}

func (a *ACPAgent) dispatchCodexNotificationWithReply(msg rpcResponse, line string) (bool, func()) {
	if a.dispatchCodexMessageNotification(msg) ||
		a.dispatchCodexTurnNotification(msg) ||
		a.dispatchCodexProgressNotification(msg) {
		return true, nil
	}
	return a.dispatchCodexKnownNotificationWithReply(msg, line)
}

// dispatchCodexMessageNotification 处理消息增量和 item 生命周期事件。
func (a *ACPAgent) dispatchCodexMessageNotification(msg rpcResponse) bool {
	switch msg.Method {
	case "codex/event/agent_message_delta":
		a.handleCodexDeltaAt(msg.Params, msg.Sequence)
	case "item/agentMessage/delta":
		a.handleCodexItemDeltaAt(msg.Params, msg.Sequence)
	case "item/started":
		a.handleCodexItemStartedAt(msg.Params, msg.Sequence)
	case "item/completed":
		a.handleCodexItemCompletedAt(msg.Params, msg.Sequence)
	default:
		return false
	}
	return true
}

// dispatchCodexTurnNotification 处理 turn 终态、warning 和 error。
func (a *ACPAgent) dispatchCodexTurnNotification(msg rpcResponse) bool {
	switch msg.Method {
	case "turn/started", "turn/completed", "turn/failed":
		a.handleCodexTurnEventAt(msg.Method, msg.Params, msg.Sequence)
	case "turn/plan/updated":
		a.handleCodexTurnPlanUpdatedAt(msg.Params, msg.Sequence)
	case "warning":
		a.handleCodexWarning(msg.Params)
	case "error":
		a.handleCodexErrorAt(msg.Params, msg.Sequence)
	default:
		return false
	}
	return true
}

// dispatchCodexProgressNotification 消费 Codex 内部执行通知，避免将其合成为用户进度。
func (a *ACPAgent) dispatchCodexProgressNotification(msg rpcResponse) bool {
	switch msg.Method {
	case "item/autoApprovalReview/started", "item/autoApprovalReview/completed", "guardianWarning",
		"item/commandExecution/outputDelta", "item/commandExecution/terminalInteraction",
		"item/fileChange/outputDelta", "item/fileChange/patchUpdated", "turn/diff/updated",
		// Codex 0.149+ emits reasoning summaries as internal projection events.
		// They are useful to the App UI but must not become user-visible progress
		// or trigger the legacy ACP unhandled-method warning.
		"item/reasoning/summaryPartAdded", "item/reasoning/summaryTextDelta":
	default:
		return false
	}
	return true
}

// dispatchCodexKnownNotification 消费已知状态事件和 Codex 审批请求。
func (a *ACPAgent) dispatchCodexKnownNotification(msg rpcResponse, line string) bool {
	handled, replyFn := a.dispatchCodexKnownNotificationWithReply(msg, line)
	if replyFn != nil {
		replyFn()
	}
	return handled
}

func (a *ACPAgent) dispatchCodexKnownNotificationWithReply(msg rpcResponse, line string) (bool, func()) {
	switch msg.Method {
	case "codex/event/agent_message", "codex/event/task_complete",
		"codex/event/item_completed", "codex/event/token_count", "thread/tokenUsage/updated",
		"account/rateLimits/updated", "thread/status/changed", "mcpServer/startupStatus/updated",
		"remoteControl/status/changed":
		return true, nil
	case "thread/settings/updated":
		a.handleCodexThreadSettingsUpdated(msg.Params, msg.Sequence)
		return true, nil
	case "thread/archived":
		a.handleCodexThreadArchivedNotification(msg.Params)
		return true, nil
	case "thread/unarchived":
		a.handleCodexThreadUnarchivedNotification(msg.Params)
		return true, nil
	case "serverRequest/resolved":
		a.handleCodexServerRequestResolved(msg.Params)
		return true, nil
	case "turn/approval/request", "item/fileChange/requestApproval",
		"item/commandExecution/requestApproval", "item/permissions/requestApproval":
		return true, a.preparePermissionRequestAt(line, msg.Sequence)
	default:
		return false, nil
	}
}

// finishReadLoop 清理当前 runtime，关闭旧 transport，并唤醒所有仍在等待的调用者。
func (a *ACPAgent) finishReadLoop(scanner *bufio.Scanner, epoch uint64, waitErr error) {
	exitReason := "ACP runtime exited"
	var cause error
	if err := scanner.Err(); err != nil {
		exitReason = fmt.Sprintf("ACP runtime read error: %v", err)
		if isACPFrameTooLargeReadError(err) {
			cause = ErrACPFrameTooLarge
		}
		log.Printf("[acp] read loop error: %v", err)
	} else if waitErr != nil {
		exitReason = fmt.Sprintf("ACP runtime exited: %v", waitErr)
	}
	if cause == nil {
		// A clean EOF is still ambiguous for an in-flight turn/start or
		// turn/steer: the shared Host may have accepted the request before
		// its response was lost.
		cause = errACPRuntimeExited
	}
	var oldStdin io.Closer
	a.wireDispatchMu.Lock()
	a.mu.Lock()
	currentScanner := a.scanner == scanner && a.wireEpoch == epoch
	if currentScanner {
		oldStdin = a.stdin
		a.started = false
		a.stdin = nil
		a.cmd = nil
		a.scanner = nil
		a.acpProcessDone = nil
	}
	a.mu.Unlock()
	a.wireDispatchMu.Unlock()
	if oldStdin != nil {
		_ = oldStdin.Close()
	}
	if currentScanner {
		a.failRuntimeWaitersUncertainWithCause(exitReason, cause)
	}
}

func isACPFrameTooLargeReadError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "token too long")
}

func (a *ACPAgent) shouldLogUnhandledMethod(method string, now time.Time) bool {
	method = strings.TrimSpace(method)
	if method == "" {
		return false
	}

	a.unhandledLogMu.Lock()
	defer a.unhandledLogMu.Unlock()
	if a.unhandledLogAt == nil {
		a.unhandledLogAt = make(map[string]time.Time)
	}
	last, ok := a.unhandledLogAt[method]
	if ok && now.Sub(last) < acpUnhandledMethodLogInterval {
		return false
	}
	a.unhandledLogAt[method] = now
	return true
}

func (a *ACPAgent) failRuntimeWaiters(reason string) {
	a.failPendingRequests(reason)
	a.failActiveTurns(reason)
}

// failRuntimeWaitersUncertain wakes turn observers before pending RPCs. A
// turn/start request may already have reached the shared app-server even when
// its response was lost, so the observer must enter reconciliation instead of
// reporting a confirmed failure and releasing the writer lease.
func (a *ACPAgent) failRuntimeWaitersUncertain(reason string) {
	a.failRuntimeWaitersUncertainWithCause(reason, nil)
}

func (a *ACPAgent) failRuntimeWaitersUncertainWithCause(reason string, cause error) {
	if cause == nil {
		cause = errACPRuntimeExited
	}
	a.interruptActiveTurns(reason)
	a.pending.failAllWithCause(reason, cause)
}

func (a *ACPAgent) failPendingRequests(reason string) {
	a.pending.failAll(reason)
}

func (a *ACPAgent) failActiveTurns(reason string) {
	evt := &codexTurnEvent{Kind: "error", Text: reason}
	a.dispatchActiveTurnControlEvent(evt)
}

func (a *ACPAgent) interruptActiveTurns(reason string) {
	type turnTarget struct {
		channel chan *codexTurnEvent
		turnID  string
	}
	a.notifyMu.Lock()
	targets := make([]turnTarget, 0, len(a.turnCh))
	for threadID, channel := range a.turnCh {
		turnID := ""
		if a.codexOwners != nil {
			if binding, ok := a.codexOwners.threadBinding(threadID); ok {
				turnID = binding.State.ActiveTurnID
			}
		}
		targets = append(targets, turnTarget{channel: channel, turnID: turnID})
	}
	a.notifyMu.Unlock()
	for _, target := range targets {
		dispatchCodexTurnControlEvent(target.channel, &codexTurnEvent{
			Kind: "interrupted", TurnID: target.turnID, Text: reason,
		})
	}
}

func (a *ACPAgent) dispatchActiveTurnControlEvent(evt *codexTurnEvent) {
	a.notifyMu.Lock()
	channels := make([]chan *codexTurnEvent, 0, len(a.turnCh))
	for _, ch := range a.turnCh {
		channels = append(channels, ch)
	}
	a.notifyMu.Unlock()

	for _, ch := range channels {
		dispatchCodexTurnControlEvent(ch, evt)
	}
}
