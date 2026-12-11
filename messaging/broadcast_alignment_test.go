package messaging

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

// TestBroadcastCodexPreflightCarriesImageInputWithEmptyText 验证广播复用已有
// Codex turn 时，preflight taskOpts 携带图片和空文本而不是展示摘要。
func TestBroadcastCodexPreflightCarriesImageInputWithEmptyText(t *testing.T) {
	h, base, _, route := liveMessageFixture(t, true)
	ag := &imageReadingGuideAgent{fakeCodexLiveAgent: base}
	h.agents["codex"] = ag
	h.defaultName = "codex"

	task, _, started := h.beginActiveTask(context.Background(), route.conversationID, activeTaskMeta{
		owner: "user-1", routeUserID: "user-1", agentName: "codex",
		runtimeOwner: agent.CodexRuntimeWeClaw, codexThreadID: route.threadID, codexTurnID: "turn-1",
	})
	if !started {
		t.Fatal("broadcast preflight task was not started")
	}
	defer h.finishActiveTask(route.conversationID, task)

	lease, path := newQueuedImageLeaseFixture(t)
	defer lease.release()
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	results := make(chan broadcastAgentResult, 2)
	if _, ok := h.beginCodexBroadcastRuntime(broadcastAgentsRequest{
		ctx: context.Background(), platformName: platform.PlatformWeChat,
		userID: "user-1", routeUserID: "user-1", routeIsGroup: true, replyWriter: reply,
		names: []string{"codex"}, message: "用户发送了 1 张图片",
		input: testImageInput(path), imageLease: lease,
	}, "codex", ag, context.Background(), reply, results); ok {
		t.Fatal("broadcast preflight should consume the input")
	}
	select {
	case result := <-results:
		if !result.skip {
			t.Fatalf("preflight result=%+v, want skip", result)
		}
	default:
		t.Fatal("preflight did not report a skip result")
	}
	message, images, readErr := ag.snapshot()
	if readErr != nil {
		t.Fatalf("广播 preflight 时图片不可读: %v", readErr)
	}
	if message != "" {
		t.Fatalf("纯图片广播 preflight message=%q, want empty", message)
	}
	if len(images) != 1 || images[0].Path != path {
		t.Fatalf("broadcast preflight images=%#v, want %q", images, path)
	}
}

// TestCodexBroadcastQueuedGroupSendsTaskControlButtons 验证群聊广播排队后
// 发送带群路由的任务控制按钮，而不是只发纯文本。
func TestCodexBroadcastQueuedGroupSendsTaskControlButtons(t *testing.T) {
	h := NewHandler(nil, nil)
	ag := newBlockingProgressAgent()
	h.agents["codex"] = ag
	h.SetProgressConfig(progressOffConfig())
	routeUserID := "feishu:tenant:group:chat-1"
	replyA := platformtest.NewReplier(platform.Capabilities{Text: true})
	replyB := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	firstDone := make(chan struct{})
	go func() {
		h.broadcastToAgents(broadcastAgentsRequest{
			ctx: context.Background(), platformName: platform.PlatformFeishu,
			userID: "user-1", routeUserID: routeUserID, routeIsGroup: true, replyWriter: replyA,
			names: []string{"codex"}, message: "第一条",
		})
		close(firstDone)
	}()
	waitForAgentEnter(t, ag)

	h.broadcastToAgents(broadcastAgentsRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		userID: "user-1", routeUserID: routeUserID, routeIsGroup: true, replyWriter: replyB,
		names: []string{"codex"}, message: "第二条",
	})
	if len(replyB.Choices) != 1 {
		t.Fatalf("broadcast queued choices=%#v, want one control card", replyB.Choices)
	}
	card := replyB.Choices[0]
	seen := map[string]bool{}
	for _, choice := range card.Choices {
		seen[choice.ID] = true
		if !choice.Route.IsGroup || choice.Route.Key != routeUserID {
			t.Fatalf("choice %q route=%+v, want group route %q", choice.ID, choice.Route, routeUserID)
		}
	}
	for _, want := range []string{"/guide", "/cancel", "/stop"} {
		if !seen[want] {
			t.Fatalf("broadcast queued card choices=%#v, missing %q", card.Choices, want)
		}
	}

	ag.release <- struct{}{}
	waitForAgentEnter(t, ag)
	ag.release <- struct{}{}
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcast did not finish")
	}
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
}

// TestClaudeBroadcastHiddenWorkspaceRejectedBeforeAdmission 验证 Claude 广播
// 在创建任务前就拒绝隐藏工作空间。
func TestClaudeBroadcastHiddenWorkspaceRejectedBeforeAdmission(t *testing.T) {
	h, ag := newClaudeAgentTaskFixture()
	h.SetProgressConfig(progressOffConfig())
	workspace := t.TempDir()
	seedClaudeBinding(t, h, "route-1", "claude", workspace, "session-a", 1)
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatalf("set workspace registry: %v", err)
	}
	if _, err := h.ensureWorkspaceRegistry().Remove("claude", workspace); err != nil {
		t.Fatalf("hide workspace: %v", err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.broadcastToAgents(broadcastAgentsRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		userID: "user-1", routeUserID: "route-1", replyWriter: reply,
		names: []string{"claude"}, message: "隐藏空间广播",
	})
	if h.ActiveTaskCount() != 0 {
		t.Fatalf("隐藏工作空间广播仍登记了任务: %d", h.ActiveTaskCount())
	}
	if started, _ := ag.stats(); started != 0 {
		t.Fatalf("隐藏工作空间广播仍启动 Agent: %d", started)
	}
	rejected := false
	for _, text := range reply.TextsSnapshot() {
		rejected = rejected || containsText([]string{text}, "已从 WeClaw 导航中移除")
	}
	if !rejected {
		t.Fatalf("broadcast texts=%#v, want hidden workspace rejection", reply.TextsSnapshot())
	}
}

type blockingDetachedBroadcastAgent struct {
	fakeAgent
	mu       sync.Mutex
	calls    int
	entered  chan int
	releases []chan struct{}
}

func newBlockingDetachedBroadcastAgent() *blockingDetachedBroadcastAgent {
	return &blockingDetachedBroadcastAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		entered:   make(chan int, 2),
		releases:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
}

func (a *blockingDetachedBroadcastAgent) ChatWithProgress(context.Context, string, string, func(string)) (string, error) {
	a.mu.Lock()
	index := a.calls
	a.calls++
	release := a.releases[index]
	a.mu.Unlock()
	a.entered <- index
	<-release
	return "", agent.ErrCodexObserverDetached
}

func (a *blockingDetachedBroadcastAgent) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// TestBroadcastObserverDetachedSkipsFailureAndPendingPromotion 验证广播观察端
// 脱离时不发失败卡、不提升本地 pending，并向汇总回报一次 skip。
func TestBroadcastObserverDetachedSkipsFailureAndPendingPromotion(t *testing.T) {
	h := NewHandler(nil, nil)
	ag := newBlockingDetachedBroadcastAgent()
	h.agents["codex"] = ag
	h.SetProgressConfig(progressOffConfig())
	replyA := platformtest.NewReplier(platform.Capabilities{Text: true})
	replyB := platformtest.NewReplier(platform.Capabilities{Text: true})
	t.Cleanup(func() { close(ag.releases[1]) })

	firstDone := make(chan struct{})
	go func() {
		h.broadcastToAgents(broadcastAgentsRequest{
			ctx: context.Background(), platformName: platform.PlatformWeChat,
			userID: "user-1", routeUserID: "user-1", replyWriter: replyA,
			names: []string{"codex"}, message: "第一条",
		})
		close(firstDone)
	}()
	select {
	case <-ag.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("广播任务未进入 Agent")
	}

	h.broadcastToAgents(broadcastAgentsRequest{
		ctx: context.Background(), platformName: platform.PlatformWeChat,
		userID: "user-1", routeUserID: "user-1", replyWriter: replyB,
		names: []string{"codex"}, message: "第二条",
	})
	close(ag.releases[0])
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("观察端脱离后广播未收尾")
	}
	route := h.codexConversationRouteForSession("user-1", "user-1", "codex", ag)
	if _, ok := h.activeTask(route.conversationID); ok {
		t.Fatal("观察端脱离后本地 pending 不应被提升为新任务")
	}
	if got := ag.callCount(); got != 1 {
		t.Fatalf("agent calls=%d, want 1", got)
	}
	if texts := replyA.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("观察端脱离后发送了失败卡: %#v", texts)
	}
	if texts := replyB.TextsSnapshot(); !containsText(texts, queuedAgentMessage) {
		t.Fatalf("pending reply=%#v, want queued notice", texts)
	}
}
