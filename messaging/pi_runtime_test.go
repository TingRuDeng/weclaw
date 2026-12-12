package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func newPiRuntimeAgent(t *testing.T, scenario string, workspace string, sessionRoot string) *agent.PiRPCAgent {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "pi-runtime.log")
	t.Setenv(piRuntimeHelperEnv, "1")
	t.Setenv(piRuntimeScenarioEnv, scenario)
	t.Setenv(piRuntimeWorkspaceEnv, workspace)
	t.Setenv(piRuntimeSessionEnv, filepath.Join(sessionRoot, "runtime-session.jsonl"))
	t.Setenv(piRuntimeLogEnv, logPath)
	if os.Getenv(piRuntimeMarkerEnv) == "" {
		t.Setenv(piRuntimeMarkerEnv, filepath.Join(t.TempDir(), "marker"))
	}
	runtime := agent.NewPiRPCAgent(agent.PiRPCConfig{
		Name: "pi", Command: os.Args[0],
		Args: []string{"-test.run=^TestPiRuntimeHelperProcess$", "--"},
		Cwd:  workspace, SessionDir: sessionRoot, Env: map[string]string{
			piRuntimeHelperEnv:          "1",
			piRuntimeScenarioEnv:        scenario,
			piRuntimeWorkspaceEnv:       workspace,
			piRuntimeSessionEnv:         filepath.Join(sessionRoot, "runtime-session.jsonl"),
			piRuntimeLogEnv:             logPath,
			piRuntimeMarkerEnv:          os.Getenv(piRuntimeMarkerEnv),
			"WECLAW_TEST_PI_RPC_HELPER": "0",
		},
	})
	t.Cleanup(func() { _ = runtime.Stop() })
	return runtime
}

func TestPiRuntimeLazyResumeAndStopThroughMessaging(t *testing.T) {
	workspace := t.TempDir()
	sessionRoot := filepath.Join(t.TempDir(), "sessions")
	runtime := newPiRuntimeAgent(t, "normal", workspace, sessionRoot)
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", runtime)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello",
	})
	waitPiRuntimeTask(t, h, h.agentExecutionKeyForRoute("user-1", "route-1", "pi", runtime))
	binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey("route-1", "pi"))
	if !ok || binding.State != piBindingBound || binding.SessionPath == "" {
		t.Fatalf("binding=%+v ok=%v", binding, ok)
	}
	stopRuntime := newPiRuntimeAgent(t, "stop", workspace, sessionRoot)
	stopHandler := NewHandler(nil, nil)
	stopHandler.SetDefaultAgent("pi", stopRuntime)
	stopHandler.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := stopHandler.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	stopReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	stopHandler.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: stopReply, name: "pi", message: "hold",
	})
	waitUntil(t, func() bool { return stopHandler.ActiveTaskCount() == 1 })
	result := stopHandler.handleStopActiveTask(taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-1", routeUserID: "route-1", reply: stopReply,
	})
	if !strings.Contains(result, "停止") {
		t.Fatalf("stop result=%q", result)
	}
	waitPiRuntimeTask(t, stopHandler, stopHandler.agentExecutionKeyForRoute("user-1", "route-1", "pi", stopRuntime))
}

// waitPiRuntimeTask 等待任务 done channel，为真实子进程终态投递留出预算。
func waitPiRuntimeTask(t *testing.T, h *Handler, key string) {
	t.Helper()
	task, ok := h.activeTask(key)
	if !ok {
		t.Fatal("Pi task missing before wait")
	}
	select {
	case <-task.done:
	case <-time.After(10 * time.Second):
		t.Fatal("Pi task did not finish before timeout")
	}
}

func TestPiRuntimeBindingsFileDoesNotStartProcessOnLoad(t *testing.T) {
	workspace := t.TempDir()
	sessionRoot := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(sessionRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(sessionRoot, "existing.jsonl")
	header := []byte(`{"type":"session","version":3,"id":"existing","cwd":"` + workspace + `","timestamp":"2024-12-03T14:00:00.000Z"}` + "\n")
	if err := os.WriteFile(sessionPath, header, 0o644); err != nil {
		t.Fatal(err)
	}
	bindingFile := filepath.Join(t.TempDir(), "pi-session-bindings.json")
	store := newPiSessionStore()
	if err := store.SetFilePath(bindingFile); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_user"}
	binding, err := store.ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, sessionPath, "existing"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	t.Setenv(piRuntimeMarkerEnv, marker)
	runtime := newPiRuntimeAgent(t, "normal", workspace, sessionRoot)
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", runtime)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(bindingFile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("loading bindings must not start a Pi process: %v", err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "resume",
	})
	waitPiRuntimeTask(t, h, h.agentExecutionKeyForRoute("user-1", "route-1", "pi", runtime))
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("first message must lazily start Pi and resume the bound session: %v", err)
	}
}

func TestPiRuntimeExtensionUIApprovalAndQuestion(t *testing.T) {
	workspace := t.TempDir()
	runtime := newPiRuntimeAgent(t, "ui", workspace, t.TempDir())
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", runtime)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "ou_user", routeUserID: "ou_user", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "interact",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	approval := waitPiChoice(t, ctx, reply, platform.ChoiceInteractionApproval)
	h.handleMessageForTest(ctx, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user",
		RawCommand: &platform.CardAction{Action: "choice", Value: map[string]string{
			"choice": "accept", "approval_key": approval.Choices[0].Metadata["approval_key"],
			platform.ChoiceMetadataInteractionKind: platform.ChoiceInteractionApproval,
		}},
	}, reply)
	question := waitPiChoice(t, ctx, reply, platform.ChoiceInteractionUserInput)
	h.handleMessageForTest(ctx, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user",
		RawCommand: &platform.CardAction{Action: "choice", Value: map[string]string{
			"choice": "A", "approval_key": question.Choices[0].Metadata["approval_key"],
			platform.ChoiceMetadataInteractionKind: platform.ChoiceInteractionUserInput,
		}},
	}, reply)
	waitPiRuntimeTask(t, h, h.agentExecutionKeyForRoute("ou_user", "ou_user", "pi", runtime))
}
