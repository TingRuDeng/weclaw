package messaging

import (
	"context"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func TestExternalCodexWatcherEarlyExitReleasesTask(t *testing.T) {
	t.Run("observer ends without terminal", func(t *testing.T) {
		h := NewHandler(nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		task, taskCtx, started := h.beginActiveTask(ctx, "conversation-1", activeTaskMeta{
			owner: "user-1", agentName: "codex", codexThreadID: "thread-1", codexTurnID: "turn-1",
		})
		if !started {
			t.Fatal("failed to register active task")
		}
		pendingRan := make(chan struct{}, 1)
		if !h.storePendingGuide("conversation-1", pendingAgentTask{
			message: "下一条", run: func() { pendingRan <- struct{}{} },
		}) {
			t.Fatal("failed to store pending task")
		}
		runtime := externalTaskRuntimeForEarlyExitTest(task, taskCtx,
			func(context.Context, func(agent.CodexThreadObserverReady) error, func(agent.ProgressEvent)) (string, error) {
				cancel()
				return "", agent.ErrCodexDesktopDisconnected
			})
		h.runExternalCodexTaskWatcher(runtime)
		assertExternalTaskReleased(t, h, task)
		assertPendingNotRun(t, pendingRan)
	})

	t.Run("detached task suppresses final", func(t *testing.T) {
		h := NewHandler(nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		task, taskCtx, started := h.beginActiveTask(ctx, "conversation-1", activeTaskMeta{
			owner: "user-1", agentName: "codex", codexThreadID: "thread-1", codexTurnID: "turn-1",
		})
		if !started {
			t.Fatal("failed to register active task")
		}
		task.mu.Lock()
		task.detached = true
		task.mu.Unlock()
		reply := platformtest.NewReplier(platform.Capabilities{Text: true})
		runtime := externalTaskRuntimeForEarlyExitTest(task, taskCtx,
			func(context.Context, func(agent.CodexThreadObserverReady) error, func(agent.ProgressEvent)) (string, error) {
				return "不应发送的终态", nil
			})
		runtime.opts.reply = reply
		h.runExternalCodexTaskWatcher(runtime)
		assertExternalTaskReleased(t, h, task)
		if len(reply.TextsSnapshot()) != 0 {
			t.Fatalf("detached task sent final reply: %#v", reply.TextsSnapshot())
		}
	})

	t.Run("claim lost to another observer", func(t *testing.T) {
		h := NewHandler(nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		task, taskCtx, started := h.beginActiveTask(ctx, "conversation-1", activeTaskMeta{
			owner: "user-1", agentName: "codex", codexThreadID: "thread-1", codexTurnID: "turn-1",
		})
		if !started {
			t.Fatal("failed to register active task")
		}
		pendingRan := make(chan struct{}, 2)
		if !h.storePendingGuide("conversation-1", pendingAgentTask{
			message: "下一条", run: func() { pendingRan <- struct{}{} },
		}) {
			t.Fatal("failed to store pending task")
		}
		winner := externalTaskRuntimeForEarlyExitTest(task, taskCtx,
			func(context.Context, func(agent.CodexThreadObserverReady) error, func(agent.ProgressEvent)) (string, error) {
				return "终态", nil
			})
		h.runExternalCodexTaskWatcher(winner)
		assertExternalTaskReleased(t, h, task)
		assertPendingRanOnce(t, pendingRan)

		loser := externalTaskRuntimeForEarlyExitTest(task, taskCtx,
			func(context.Context, func(agent.CodexThreadObserverReady) error, func(agent.ProgressEvent)) (string, error) {
				return "迟到终态", nil
			})
		h.runExternalCodexTaskWatcher(loser)
		assertExternalTaskReleased(t, h, task)
		assertPendingNotRun(t, pendingRan)
	})

	t.Run("authoritative terminal still runs pending", func(t *testing.T) {
		h := NewHandler(nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		task, taskCtx, started := h.beginActiveTask(ctx, "conversation-1", activeTaskMeta{
			owner: "user-1", agentName: "codex", codexThreadID: "thread-1", codexTurnID: "turn-1",
		})
		if !started {
			t.Fatal("failed to register active task")
		}
		pendingRan := make(chan struct{}, 2)
		if !h.storePendingGuide("conversation-1", pendingAgentTask{
			message: "下一条", run: func() { pendingRan <- struct{}{} },
		}) {
			t.Fatal("failed to store pending task")
		}
		reply := platformtest.NewReplier(platform.Capabilities{Text: true})
		runtime := externalTaskRuntimeForEarlyExitTest(task, taskCtx,
			func(context.Context, func(agent.CodexThreadObserverReady) error, func(agent.ProgressEvent)) (string, error) {
				return "任务完成", nil
			})
		runtime.opts.reply = reply
		h.runExternalCodexTaskWatcher(runtime)
		assertExternalTaskReleased(t, h, task)
		assertPendingRanOnce(t, pendingRan)
		if !containsText(reply.TextsSnapshot(), "任务完成") {
			t.Fatalf("texts=%#v, missing final reply", reply.TextsSnapshot())
		}
	})
}

func externalTaskRuntimeForEarlyExitTest(
	task *activeAgentTask,
	taskCtx context.Context,
	watch externalCodexTaskWatch,
) externalCodexTaskRuntime {
	progressCfg := config.DefaultProgressConfig()
	progressCfg.Mode = progressModeOff
	return externalCodexTaskRuntime{
		opts: externalCodexTaskOptions{
			ctx: taskCtx, actorUserID: "user-1", routeUserID: "user-1", agentName: "codex",
			conversationID: "conversation-1", threadID: "thread-1", progressCfg: progressCfg,
			reply: platformtest.NewReplier(platform.Capabilities{Text: true}),
		},
		state: agentStateForExternalTest(),
		watch: watch,
		task:  task,
		ctx:   taskCtx,
	}
}

func assertExternalTaskReleased(t *testing.T, h *Handler, task *activeAgentTask) {
	t.Helper()
	if _, active := h.activeTask("conversation-1"); active {
		t.Fatal("early exit left active task registered")
	}
	select {
	case <-task.done:
	default:
		t.Fatal("early exit did not close task.done")
	}
}

func assertPendingRanOnce(t *testing.T, ran chan struct{}) {
	t.Helper()
	select {
	case <-ran:
	default:
		t.Fatal("pending task was not resumed")
	}
	assertPendingNotRun(t, ran)
}

func assertPendingNotRun(t *testing.T, ran chan struct{}) {
	t.Helper()
	select {
	case <-ran:
		t.Fatal("pending task must not run on early exit")
	default:
	}
}
