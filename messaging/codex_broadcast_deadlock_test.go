package messaging

import (
	"context"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func TestCodexBroadcastAndFirstTurnReplacementDoNotDeadlock(t *testing.T) {
	h, ag, _, route := liveMessageFixture(t, false)
	bindingKey := codexBindingKey("user-1", "codex")
	bindingLockKey := codexBindingExecutionKey(bindingKey)

	execHeld := make(chan struct{})
	tryBinding := make(chan struct{})
	bindingAcquired := make(chan struct{})
	releaseExec := make(chan struct{})
	replacementDone := make(chan struct{})
	go func() {
		defer close(replacementDone)
		unlockExec := h.lockAgentExecution(route.conversationID)
		defer unlockExec()
		close(execHeld)
		<-tryBinding
		// 首轮 thread 替换顺序：先持会话 execution 锁，再取 binding 锁。
		unlockBinding := h.lockAgentExecution(bindingLockKey)
		unlockBinding()
		close(bindingAcquired)
		<-releaseExec
	}()
	<-execHeld

	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	results := make(chan broadcastAgentResult, 4)
	started := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runtime, ok := h.beginCodexBroadcastRuntime(broadcastAgentsRequest{
			ctx: context.Background(), platformName: platform.PlatformFeishu,
			userID: "user-1", routeUserID: "user-1", message: "并发广播", input: agent.MessageInput{Text: "并发广播"},
		}, "codex", ag, context.Background(), reply, results)
		close(started)
		if ok {
			runtime.finish()
		}
	}()
	// 等广播完成准入（此时它已持有 binding 并即将获取 execution 锁），
	// 再让首轮替换尝试 binding；修复前两者会互相等待形成 AB-BA。
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 1 })
	waitUntil(t, func() bool {
		unlock, ok := h.tryLockAgentExecution(codexThreadControlExecutionPrefix + route.threadID)
		if ok {
			unlock()
		}
		return ok
	})
	close(tryBinding)
	select {
	case <-bindingAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("广播持有 binding 导致首轮替换无法推进（AB-BA 死锁）")
	}
	close(releaseExec)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("广播在首轮替换结束后仍未取得 execution 锁")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("广播收尾未完成")
	}
	<-replacementDone
}

func TestCodexStartNoActiveTurnWaitsOutsideLocksAndRetriesOnce(t *testing.T) {
	h, ag, opts, route := liveMessageFixture(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts.ctx = ctx

	oldTask, _ := newActiveAgentTask(ctx, activeTaskMeta{
		owner: opts.userID, routeUserID: opts.routeUserID, agentName: opts.agentName,
		codexThreadID: route.threadID,
	})
	h.tasks.mu.Lock()
	h.ensureActiveTasksLocked()
	h.tasks.active[route.conversationID] = oldTask
	h.tasks.mu.Unlock()

	ag.mu.Lock()
	ag.steerInputErr = agent.ErrCodexNoActiveTurn
	ag.mu.Unlock()

	done := make(chan struct{})
	go func() {
		h.startCodexAgentTask(opts)
		close(done)
	}()
	waitUntil(t, func() bool { return ag.steerInputCallCount() == 1 })

	bindingKey := codexBindingKey(opts.routeUserID, opts.agentName)
	if unlock, ok := h.tryLockAgentExecution(codexBindingExecutionKey(bindingKey)); !ok {
		t.Fatal("等待旧任务期间仍持有 binding 锁")
	} else {
		unlock()
	}
	if unlock, ok := h.tryLockAgentExecution(codexThreadControlExecutionPrefix + route.threadID); !ok {
		t.Fatal("等待旧任务期间仍持有 thread-control 锁")
	} else {
		unlock()
	}
	registry := h.ensureWorkspaceRegistry()
	if !registry.control.TryLock() {
		t.Fatal("等待旧任务期间仍持有 workspace registry 锁")
	}
	registry.control.Unlock()

	// 旧任务退出时首轮 thread 已替换为 thread-2；重试必须使用最新 thread。
	h.ensureCodexSessions().setThread(bindingKey, route.workspaceRoot, "thread-2")
	ag.setThreadBinding("thread-2", agent.CodexThreadBinding{
		Runtime: agent.CodexRuntimeWeClaw,
		State:   agent.CodexThreadState{ThreadID: "thread-2"},
	})
	h.tasks.mu.Lock()
	delete(h.tasks.active, route.conversationID)
	h.tasks.mu.Unlock()
	close(oldTask.done)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("旧任务退出后启动流程未重试")
	}
	waitUntil(t, func() bool {
		calls, _ := ag.runCallSnapshot()
		return calls == 1
	})
	calls, lastTurn := ag.runCallSnapshot()
	if calls != 1 || lastTurn.Runtime.Ref.ThreadID != "thread-2" {
		t.Fatalf("runCalls=%d thread=%q, want one retry on refreshed thread", calls, lastTurn.Runtime.Ref.ThreadID)
	}
	if ag.steerInputCallCount() != 1 {
		t.Fatalf("steerInputCalls=%d, wait must not resubmit accepted input", ag.steerInputCallCount())
	}
	task, active := h.activeTask(route.conversationID)
	if !active {
		// 新任务已正常完成也合法，但不得有遗留 pending。
		return
	}
	if pending := task.pendingGuide(); pending != "" {
		t.Fatalf("pending=%q, retry must not queue a duplicate input", pending)
	}
}

func TestCodexBroadcastWaitsOutsideThreadControlForStaleTask(t *testing.T) {
	h, ag, opts, route := liveMessageFixture(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bindingKey := codexBindingKey(opts.routeUserID, opts.agentName)

	oldTask, _ := newActiveAgentTask(ctx, activeTaskMeta{
		owner: opts.userID, routeUserID: opts.routeUserID, agentName: opts.agentName,
		codexThreadID: route.threadID,
	})
	h.tasks.mu.Lock()
	h.ensureActiveTasksLocked()
	h.tasks.active[route.conversationID] = oldTask
	h.tasks.mu.Unlock()
	ag.mu.Lock()
	ag.steerInputErr = agent.ErrCodexNoActiveTurn
	ag.mu.Unlock()

	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	results := make(chan broadcastAgentResult, 4)
	type runtimeResult struct {
		runtime broadcastAgentRuntime
		ok      bool
	}
	done := make(chan runtimeResult, 1)
	go func() {
		runtime, ok := h.beginCodexBroadcastRuntime(broadcastAgentsRequest{
			ctx: ctx, platformName: platform.PlatformWeChat,
			userID: opts.userID, routeUserID: opts.routeUserID,
			message: "并发广播", input: agent.MessageInput{Text: "并发广播"},
		}, "codex", ag, ctx, reply, results)
		done <- runtimeResult{runtime: runtime, ok: ok}
	}()
	waitUntil(t, func() bool { return ag.steerInputCallCount() == 1 })

	// 旧任务断线收敛需要 thread-control 锁；广播必须在锁外等待。
	controlAcquired := make(chan struct{})
	go func() {
		unlock, err := h.lockCodexThreadControlContext(ctx, route.threadID)
		if err == nil {
			unlock()
		}
		close(controlAcquired)
	}()
	select {
	case <-controlAcquired:
	case <-time.After(time.Second):
		t.Fatal("广播在等待旧任务时仍持有 thread-control 锁")
	}
	if unlock, ok := h.tryLockAgentExecution(codexBindingExecutionKey(bindingKey)); !ok {
		t.Fatal("广播在等待旧任务时仍持有 binding 锁")
	} else {
		unlock()
	}

	// 旧任务退出并发生首轮 thread 替换；广播应重读最新 route 后仅准入一次。
	h.ensureCodexSessions().setThread(bindingKey, route.workspaceRoot, "thread-2")
	ag.setThreadBinding("thread-2", agent.CodexThreadBinding{
		Runtime: agent.CodexRuntimeWeClaw,
		State:   agent.CodexThreadState{ThreadID: "thread-2"},
	})
	h.tasks.mu.Lock()
	delete(h.tasks.active, route.conversationID)
	h.tasks.mu.Unlock()
	close(oldTask.done)

	var result runtimeResult
	select {
	case result = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("旧任务退出后广播未重试")
	}
	if !result.ok {
		t.Fatalf("broadcast admission failed, results=%+v", results)
	}
	task, active := h.activeTask(route.conversationID)
	if !active {
		t.Fatal("broadcast retry did not admit a task")
	}
	if task.codexThreadID != "thread-2" {
		t.Fatalf("admitted thread=%q, want refreshed thread-2", task.codexThreadID)
	}
	if ag.steerInputCallCount() != 1 {
		t.Fatalf("steerInputCalls=%d, wait must not resubmit", ag.steerInputCallCount())
	}
	if pending := task.pendingGuide(); pending != "" {
		t.Fatalf("pending=%q, retry must not queue a duplicate input", pending)
	}
	result.runtime.finish()
}
