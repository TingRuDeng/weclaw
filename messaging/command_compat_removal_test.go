package messaging

import (
	"context"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func TestRemovedCompatibilityRoutesAreNotBuiltinCommands(t *testing.T) {
	h := NewHandler(nil, nil)
	for _, trimmed := range []string{
		"/info",
		"/clear",
		"/sw reload",
		"/upgrade",
		"/codex ls",
		"/claude ls",
	} {
		handled := h.handleBuiltInPlatformCommand(context.Background(), platformCommandRequest{
			Message: platform.IncomingMessage{
				Platform: platform.PlatformWeChat,
				UserID:   "user-1",
				Text:     trimmed,
			},
			RouteUserID: "user-1",
			Reply:       platformtest.NewReplier(platform.Capabilities{Text: true}),
			Trimmed:     trimmed,
		})
		if handled {
			t.Fatalf("%q 不应再被内置命令消费", trimmed)
		}
	}
}

func TestRemovedModeAliasesAreRejected(t *testing.T) {
	h := NewHandler(nil, nil)
	userID := "user-1"
	h.setYoloMode(userID, true)

	for _, trimmed := range []string{"/mode ask", "/mode off"} {
		reply := h.handleModeCommand(userID, trimmed)
		if !strings.Contains(reply, "用法") {
			t.Fatalf("%q 回复=%q，期望返回用法", trimmed, reply)
		}
		if !h.isYoloMode(userID) {
			t.Fatalf("%q 不应改变 yolo 模式", trimmed)
		}
	}
}

func TestRemovedModelListAliasIsRejected(t *testing.T) {
	h := NewHandler(nil, nil)
	codex := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		models:    []agent.CodexModel{{ID: "gpt-5"}},
	}
	claude := &fakeClaudeModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "cli", Command: "claude"}},
		models:    []agent.ClaudeModel{{ID: "claude-sonnet-5"}},
	}

	codexReply := h.handleCodexModelCommand(context.Background(), codex, []string{"list"})
	if !strings.Contains(codexReply, "用法") || strings.Contains(codexReply, "Codex 可用模型") {
		t.Fatalf("codex model list 回复=%q，期望返回用法", codexReply)
	}
	claudeReply := h.handleClaudeModelCommand(context.Background(), claude, []string{"list"})
	if !strings.Contains(claudeReply, "用法") || strings.Contains(claudeReply, "Claude 可用模型") {
		t.Fatalf("claude model list 回复=%q，期望返回用法", claudeReply)
	}
}

func TestClaudeModelStatusShowsCompleteNewSessionDefaults(t *testing.T) {
	h := NewHandler(nil, nil)
	claude := &fakeClaudeModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "acp", Command: "claude-agent-acp"}},
		model:     "claude-sonnet-5",
		effort:    "high",
	}

	reply := h.handleClaudeModelCommand(context.Background(), claude, []string{"status"})
	for _, want := range []string{"Claude 新会话默认模型配置", "model: claude-sonnet-5", "effort: high"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("Claude model status=%q, want %q", reply, want)
		}
	}
}

type fakeClaudeModelAgent struct {
	fakeAgent
	model  string
	effort string
	models []agent.ClaudeModel
}

func (f *fakeClaudeModelAgent) ClaudeModelStatus() agent.ClaudeModelStatus {
	return agent.ClaudeModelStatus{Model: f.model, Effort: f.effort}
}

func (f *fakeClaudeModelAgent) ListClaudeModels(context.Context) ([]agent.ClaudeModel, error) {
	return f.models, nil
}

func (f *fakeClaudeModelAgent) SetClaudeModel(model string, effort string) {
	if model != "" {
		f.model = model
	}
	if effort != "" {
		f.effort = effort
	}
}

func (f *fakeClaudeModelAgent) ResetClaudeModel() {
	f.model = ""
	f.effort = ""
}

func TestClaudeModelResetClearsNewSessionDefaults(t *testing.T) {
	h := NewHandler(nil, nil)
	claude := &fakeClaudeModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "acp", Command: "claude-agent-acp"}},
		model:     "fable",
		effort:    "max",
	}

	reply := h.handleClaudeModelCommand(context.Background(), claude, []string{"reset"})

	if claude.model != "" || claude.effort != "" {
		t.Fatalf("model=%q effort=%q，期望清除新会话默认配置", claude.model, claude.effort)
	}
	for _, want := range []string{"已清除", "下一次 /cc new", "Claude Code 默认配置"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply=%q, want %q", reply, want)
		}
	}
}

func TestClaudeModelResetInGroupRequiresPrivateChat(t *testing.T) {
	h := NewHandler(nil, nil)
	claude := &fakeClaudeModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "acp", Command: "claude-agent-acp"}},
		model:     "fable",
		effort:    "max",
	}
	h.SetDefaultAgent("claude", claude)

	result := h.handleClaudeSessionCommandForRouteRequest(context.Background(), claudeSessionCommandRequest{
		ActorUserID: "ou_user",
		RouteUserID: "feishu:tenant:group:oc_chat",
		Trimmed:     "/cc model reset",
		Platform:    platform.PlatformFeishu,
		Private:     false,
	})

	if !strings.Contains(result.Reply, "私聊") {
		t.Fatalf("reply=%q, want private-chat gate", result.Reply)
	}
	if claude.model != "fable" || claude.effort != "max" {
		t.Fatalf("group reset mutated defaults: model=%q effort=%q", claude.model, claude.effort)
	}
}
