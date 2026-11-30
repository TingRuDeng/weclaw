package messaging

import (
	"bytes"
	"context"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func TestHandlePlatformMessageUsesPlatformReplier(t *testing.T) {
	h := NewHandler(nil, nil)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform:  platform.PlatformWeChat,
		AccountID: "bot-1",
		UserID:    "user-1",
		ChatID:    "user-1",
		MessageID: "9001",
		Text:      "/status",
	}, "user-1"), reply)

	if len(reply.Texts) != 1 || !strings.Contains(reply.Texts[0], "agent:") {
		t.Fatalf("platform reply texts=%#v, want status reply", reply.Texts)
	}
}

func TestHandleMessageUsesPlatformDefaultAgent(t *testing.T) {
	codex := &fakeAgent{reply: "codex reply", info: agent.AgentInfo{Name: "codex", Type: "test"}}
	claude := &fakeAgent{reply: "claude reply", info: agent.AgentInfo{Name: "claude", Type: "test"}}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		switch name {
		case "claude":
			return claude
		case "codex":
			return codex
		default:
			return nil
		}
	}, nil)
	h.SetDefaultAgent("codex", codex)
	h.SetPlatformDefaultAgents(map[string]string{
		string(platform.PlatformFeishu): "claude",
	})

	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "user-1",
		Text:     "hello",
	}, reply)
	waitForHandlerTasksIdle(t, h)

	if !claude.wasChatCalled() {
		t.Fatal("claude was not called for feishu platform default agent")
	}
	if codex.chatCallCount() != 0 {
		t.Fatalf("codex calls=%d, want 0", codex.chatCallCount())
	}
}

func TestHandleMessageUsesFeishuAccountDefaultAgent(t *testing.T) {
	codex := &fakeAgent{reply: "codex reply", info: agent.AgentInfo{Name: "codex", Type: "test"}}
	claude := &fakeAgent{reply: "claude reply", info: agent.AgentInfo{Name: "claude", Type: "test"}}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		switch name {
		case "claude":
			return claude
		case "codex":
			return codex
		default:
			return nil
		}
	}, nil)
	h.SetDefaultAgent("codex", codex)
	h.SetPlatformDefaultAgents(map[string]string{
		PlatformAccountConfigKey(platform.PlatformFeishu, "cli_b"): "claude",
	})

	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_b",
		UserID:    "user-1",
		Text:      "hello",
	}, reply)
	waitForHandlerTasksIdle(t, h)

	if !claude.wasChatCalled() {
		t.Fatal("claude was not called for feishu account default agent")
	}
	if codex.chatCallCount() != 0 {
		t.Fatalf("codex calls=%d, want 0", codex.chatCallCount())
	}
}

func TestHandleMessageUsesPersistedSessionDefaultAgent(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "agent-sessions.json")
	codex := &fakeAgent{reply: "codex reply", info: agent.AgentInfo{Name: "codex", Type: "test"}}
	claude := &fakeAgent{reply: "claude reply", info: agent.AgentInfo{Name: "claude", Type: "test"}}
	newHandler := func() *Handler {
		h := NewHandler(func(_ context.Context, name string) agent.Agent {
			switch name {
			case "claude":
				return claude
			case "codex":
				return codex
			default:
				return nil
			}
		}, nil)
		h.SetDefaultAgent("codex", codex)
		h.SetAgentMetas([]AgentMeta{{Name: "claude"}, {Name: "codex"}})
		h.SetPlatformDefaultAgents(map[string]string{
			PlatformAccountConfigKey(platform.PlatformFeishu, "cli_a"): "codex",
		})
		h.SetAgentSessionFile(stateFile)
		return h
	}
	sessionA := platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_a",
		UserID:    "user-1",
		MessageID: "switch-a",
		Text:      "/cc",
		Metadata:  map[string]string{"feishu_session_key": "feishu:tenant:dm:chat-a:user-1"},
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	newHandler().handleMessageForTest(context.Background(), sessionA, reply)
	if len(reply.Texts) != 1 || !strings.Contains(reply.Texts[0], "当前会话已切换到 claude") {
		t.Fatalf("switch reply=%#v", reply.Texts)
	}

	restored := newHandler()
	sessionA.MessageID = "message-a"
	sessionA.Text = "hello"
	restored.handleMessageForTest(context.Background(), sessionA, reply)
	waitForHandlerTasksIdle(t, restored)
	if !claude.wasChatCalled() {
		t.Fatal("当前会话重启恢复后应调用 claude")
	}

	sessionB := sessionA
	sessionB.MessageID = "message-b"
	sessionB.Metadata = map[string]string{"feishu_session_key": "feishu:tenant:dm:chat-b:user-1"}
	restored.handleMessageForTest(context.Background(), sessionB, reply)
	waitForHandlerTasksIdle(t, restored)
	if codex.chatCallCount() != 1 {
		t.Fatalf("其他会话 codex 调用次数=%d，期望 1", codex.chatCallCount())
	}
}

func TestStatusUsesFeishuSessionSelectedAgent(t *testing.T) {
	codex := &fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Model: "gpt-test"}}
	claude := &fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "cli", Model: "claude-test"}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("codex", codex)
	h.agents["claude"] = claude
	h.SetAgentMetas([]AgentMeta{{Name: "codex"}, {Name: "claude"}})
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	sessionKey := "feishu:tenant:dm:chat-status:user-1"
	message := platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "user-1",
		Metadata: map[string]string{"feishu_session_key": sessionKey},
	}

	message.MessageID = "status-switch"
	message.Text = "/cc"
	h.handleMessageForTest(context.Background(), message, reply)
	message.MessageID = "status-read"
	message.Text = "/status"
	h.handleMessageForTest(context.Background(), message, reply)

	if len(reply.Texts) != 2 {
		t.Fatalf("回复数量=%d，期望切换和状态各一条：%#v", len(reply.Texts), reply.Texts)
	}
	status := reply.Texts[1]
	if !strings.Contains(status, "agent: claude (cli)") || !strings.Contains(status, "默认模型: claude-test") {
		t.Fatalf("会话状态未展示当前 Claude Agent：%q", status)
	}
	if strings.Contains(status, "agent: codex") {
		t.Fatalf("会话状态不应回退到全局 Codex：%q", status)
	}
}

func TestNamedAgentMessageDoesNotChangeSessionDefaultAgent(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "agent-sessions.json")
	codex := &fakeAgent{reply: "codex reply", info: agent.AgentInfo{Name: "codex", Type: "test"}}
	claude := &fakeAgent{reply: "claude reply", info: agent.AgentInfo{Name: "claude", Type: "test"}}
	h := NewHandler(func(_ context.Context, name string) agent.Agent {
		if name == "claude" {
			return claude
		}
		return codex
	}, nil)
	h.SetDefaultAgent("codex", codex)
	h.SetAgentMetas([]AgentMeta{{Name: "claude"}, {Name: "codex"}})
	if err := h.SetAgentSessionFile(stateFile); err != nil {
		t.Fatalf("设置状态文件失败：%v", err)
	}
	message := platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_a",
		UserID:    "user-1",
		MessageID: "named-message",
		Text:      "/cc 仅本次使用 Claude",
		Metadata:  map[string]string{"feishu_session_key": "feishu:tenant:dm:chat-a:user-1"},
	}
	h.handleMessageForTest(context.Background(), message, platformtest.NewReplier(platform.Capabilities{Text: true}))
	waitForHandlerTasksIdle(t, h)
	if _, ok := h.ensureAgentSessions().Get(platformMessageRouteUserID(message)); ok {
		t.Fatal("带内容的 Agent 命令不应修改会话默认 Agent")
	}
}

func TestAgentSwitchFailureDoesNotChangeSessionDefaultAgent(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "agent-sessions.json")
	h := NewHandler(func(context.Context, string) agent.Agent { return nil }, nil)
	h.SetAgentMetas([]AgentMeta{{Name: "claude"}})
	if err := h.SetAgentSessionFile(stateFile); err != nil {
		t.Fatalf("设置状态文件失败：%v", err)
	}
	message := platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_a",
		UserID:    "user-1",
		MessageID: "failed-switch",
		Text:      "/cc",
		Metadata:  map[string]string{"feishu_session_key": "feishu:tenant:dm:chat-a:user-1"},
	}
	h.handleMessageForTest(context.Background(), message, platformtest.NewReplier(platform.Capabilities{Text: true}))
	waitForHandlerTasksIdle(t, h)
	if _, ok := h.ensureAgentSessions().Get(platformMessageRouteUserID(message)); ok {
		t.Fatal("Agent 启动失败时不应修改会话默认 Agent")
	}
}

func TestHandleMessageUsesFeishuSessionMetadataForRouting(t *testing.T) {
	ag := &fakeAgent{reply: "ok", info: agent.AgentInfo{Name: "mock", Type: "test"}}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		if name == "mock" {
			return ag
		}
		return nil
	}, nil)
	h.SetDefaultAgent("mock", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "ou_sender",
		Text:     "hello",
		Metadata: map[string]string{"feishu_session_key": "feishu:tenant_1:group:oc_1:om_root"},
	}, reply)
	waitForHandlerTasksIdle(t, h)

	if got := ag.lastChatConversationID(); got != "feishu:tenant_1:group:oc_1:om_root" {
		t.Fatalf("conversationID=%q, want feishu metadata session key", got)
	}
}

func TestHandleMessageKeepsFeishuChoiceLikeFinalReplyAsText(t *testing.T) {
	ag := &fakeAgent{
		reply: "请选择下一步：\n1. 确认计划\n2. 取消",
		info:  agent.AgentInfo{Name: "mock", Type: "test"},
	}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		if name == "mock" {
			return ag
		}
		return nil
	}, nil)
	h.SetDefaultAgent("mock", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	sessionKey := "feishu:tenant_1:dm:oc_1:ou_sender"

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "ou_sender",
		Text:     "开始",
		Metadata: map[string]string{"feishu_session_key": sessionKey},
	}, reply)
	waitForHandlerTasksIdle(t, h)

	if len(reply.Texts) != 1 || reply.Texts[0] != ag.reply {
		t.Fatalf("texts=%#v, want original final reply", reply.Texts)
	}
	if len(reply.Choices) != 0 {
		t.Fatalf("choices=%#v, want no auto choice card", reply.Choices)
	}
}

func TestHandleMessageKeepsFeishuSenderUserIDForLogs(t *testing.T) {
	ag := &fakeAgent{reply: "ok", info: agent.AgentInfo{Name: "mock", Type: "test"}}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		if name == "mock" {
			return ag
		}
		return nil
	}, nil)
	h.SetDefaultAgent("mock", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "ou_user",
		Text:     "top-secret-message",
		Metadata: map[string]string{"feishu_session_key": "feishu:tenant_1:group:oc_1:om_root"},
	}, reply)
	waitForHandlerTasksIdle(t, h)

	output := logs.String()
	if !strings.Contains(output, "received from ou_user") {
		t.Fatalf("logs=%q, want true sender open_id", output)
	}
	if strings.Contains(output, "received from feishu:tenant_1:group:oc_1:om_root") {
		t.Fatalf("logs=%q, should not expose session key as sender", output)
	}
	if strings.Contains(output, "top-secret-message") {
		t.Fatalf("logs=%q, should not expose message body", output)
	}
	if !strings.Contains(output, "text_runes=18") {
		t.Fatalf("logs=%q, want bounded message metadata", output)
	}
}

func TestHandleMessageUsesFeishuSessionKeyForWorkspaceCommands(t *testing.T) {
	ag := &fakeCodexThreadAgent{
		fakeAgent: fakeAgent{
			reply: "ok",
			info:  agent.AgentInfo{Name: "codex", Type: "test"},
		},
	}
	h := NewHandler(func(ctx context.Context, name string) agent.Agent {
		if name == "codex" {
			return ag
		}
		return nil
	}, nil)
	h.SetDefaultAgent("codex", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	workspaceRoot := t.TempDir()

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu,
		UserID:   "ou_user",
		ChatID:   "oc_1",
		Text:     "/cwd " + workspaceRoot,
		Metadata: map[string]string{"feishu_session_key": "feishu:tenant_1:dm:oc_1:ou_user", "feishu_chat_type": "p2p"},
	}, reply)

	sessionKey := "feishu:tenant_1:dm:oc_1:ou_user"
	sessionWorkspace, ok := h.ensureCodexSessions().getActiveWorkspace(codexBindingKey(sessionKey, "codex"))
	wantWorkspace := canonicalTestPath(t, workspaceRoot)
	if !ok || sessionWorkspace != normalizeCodexWorkspaceRoot(wantWorkspace) {
		t.Fatalf("session workspace=%q ok=%v, want %q for Feishu route", sessionWorkspace, ok, workspaceRoot)
	}
	if actorWorkspace, ok := h.ensureCodexSessions().getActiveWorkspace(codexBindingKey("ou_user", "codex")); ok {
		t.Fatalf("actor workspace=%q, should not bind /cwd to bare sender", actorWorkspace)
	}
}

func TestExplicitUnavailableRouteAgentDoesNotFallbackToPlatformDefault(t *testing.T) {
	codex := &fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("codex", codex)
	route := "feishu:tenant:dm:chat-a:user-a"
	if err := h.ensureAgentSessions().Set(route, "removed-agent"); err != nil {
		t.Fatalf("set route agent: %v", err)
	}

	if got := h.defaultAgentNameForRoute(route, platform.PlatformFeishu, "main"); got != "removed-agent" {
		t.Fatalf("route agent=%q, want explicit unavailable selection", got)
	}
	status := h.buildStatusForRoute("user-a", route, platform.PlatformFeishu, "main")
	if !strings.Contains(status, "agent: removed-agent（未启动）") || strings.Contains(status, "agent: codex") {
		t.Fatalf("status=%q, must not silently fall back to codex", status)
	}
}

func TestWeChatMultiAccountIsolatesSessionsForSameUser(t *testing.T) {
	codex := &fakeAgent{reply: "codex reply", info: agent.AgentInfo{Name: "codex", Type: "test"}}
	claude := &fakeAgent{reply: "claude reply", info: agent.AgentInfo{Name: "claude", Type: "test"}}
	h := NewHandler(func(_ context.Context, name string) agent.Agent {
		if name == "claude" {
			return claude
		}
		return codex
	}, nil)
	h.SetDefaultAgent("codex", codex)
	h.agents["claude"] = claude
	h.SetAgentMetas([]AgentMeta{{Name: "codex"}, {Name: "claude"}})

	replyA := platformtest.NewReplier(platform.Capabilities{Text: true})
	replyB := platformtest.NewReplier(platform.Capabilities{Text: true})
	// 同一微信用户在 bot-a 切到 claude，不应影响其在 bot-b 的默认 codex 会话。
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformWeChat, AccountID: "bot-a", UserID: "user-1", ChatID: "user-1",
		Route: platform.SessionRoute{Key: "wechat:bot-a:user-1"}, MessageID: "m-a-1", Text: "/cc",
	}, replyA)
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformWeChat, AccountID: "bot-a", UserID: "user-1", ChatID: "user-1",
		Route: platform.SessionRoute{Key: "wechat:bot-a:user-1"}, MessageID: "m-a-2", Text: "hello from a",
	}, replyA)
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformWeChat, AccountID: "bot-b", UserID: "user-1", ChatID: "user-1",
		Route: platform.SessionRoute{Key: "wechat:bot-b:user-1"}, MessageID: "m-b-1", Text: "hello from b",
	}, replyB)

	waitForFakeAgentCalls(t, claude, 1)
	waitForFakeAgentCalls(t, codex, 1)
	wantClaudeConv := buildClaudeConversationID("wechat:bot-a:user-1", "claude", defaultAttachmentWorkspace())
	if claude.lastChatConversationID() != wantClaudeConv {
		t.Fatalf("claude conversationID=%q, want %q", claude.lastChatConversationID(), wantClaudeConv)
	}
	wantCodexConv := buildCodexConversationID("wechat:bot-b:user-1", "codex", defaultAttachmentWorkspace())
	if codex.lastChatConversationID() != wantCodexConv {
		t.Fatalf("codex conversationID=%q, want %q", codex.lastChatConversationID(), wantCodexConv)
	}
	if got := h.defaultAgentNameForRoute("wechat:bot-a:user-1", platform.PlatformWeChat, "bot-a"); got != "claude" {
		t.Fatalf("bot-a agent=%q, want claude", got)
	}
	if got := h.defaultAgentNameForRoute("wechat:bot-b:user-1", platform.PlatformWeChat, "bot-b"); got != "codex" {
		t.Fatalf("bot-b agent=%q, want codex", got)
	}
}

func TestWeChatMultiAccountRouteMatchesActorAndGlobalWorkspaceSync(t *testing.T) {
	if !codexRouteUserMatchesActor("wechat:bot-a:user-1", "user-1") {
		t.Fatal("多账号微信路由应匹配对应发送者")
	}
	if !codexRouteUserMatchesActor("wechat:user-1", "user-1") {
		t.Fatal("旧单账号微信路由应继续匹配发送者")
	}
	if codexRouteUserMatchesActor("wechat:bot-a:user-2", "user-1") {
		t.Fatal("其他用户的微信路由不得匹配当前发送者")
	}
	if codexRouteUserMatchesActor("feishu:tenant:dm:chat:user-1", "user-1") {
		t.Fatal("飞书窗口路由不得误匹配为微信用户直连路由")
	}
	if !shouldSyncCodexGlobalWorkspace("user-1", "wechat:bot-a:user-1") {
		t.Fatal("微信私聊路由应允许同步默认工作目录")
	}
	if shouldSyncCodexGlobalWorkspace("user-1", "feishu:tenant:dm:chat:user-1") {
		t.Fatal("飞书窗口路由不得同步修改全局工作目录")
	}
}
