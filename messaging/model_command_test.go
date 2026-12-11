package messaging

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

// fakeCodexModelAgent 实现 CodexModelControlAgent，用于测试 /model /reasoning。
type fakeCodexModelAgent struct {
	fakeAgent
	model       string
	effort      string
	serviceTier string
	models      []agent.CodexModel
}

func (f *fakeCodexModelAgent) CodexModelStatus() agent.CodexModelStatus {
	return agent.CodexModelStatus{Model: f.model, Effort: f.effort, ServiceTier: f.serviceTier}
}
func (f *fakeCodexModelAgent) SetCodexServiceTier(serviceTier string) {
	f.serviceTier = serviceTier
}
func (f *fakeCodexModelAgent) ListCodexModels(context.Context) ([]agent.CodexModel, error) {
	return f.models, nil
}
func (f *fakeCodexModelAgent) SetCodexModel(model, effort string) {
	if model != "" {
		f.model = model
	}
	if effort != "" {
		f.effort = effort
	}
}

func newModelHandler(ag agent.Agent) *Handler {
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("codex", ag)
	return h
}

func TestModelCommandShowsAndSwitches(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5",
		models:    []agent.CodexModel{{ID: "gpt-5", EffortOptions: []string{"low", "high"}}, {ID: "gpt-5-codex"}},
	}
	h := newModelHandler(ag)

	overview := h.handleModelCommand(context.Background(), platform.PlatformWeChat, "")
	if !strings.Contains(overview, "gpt-5") || !strings.Contains(overview, "可用模型") {
		t.Fatalf("overview should list models: %q", overview)
	}
	out := h.handleModelCommand(context.Background(), platform.PlatformWeChat, "gpt-5-codex")
	if !strings.Contains(out, "gpt-5-codex") || ag.model != "gpt-5-codex" {
		t.Fatalf("model not switched: out=%q model=%q", out, ag.model)
	}
}

func TestReasoningCommandShowsAndSwitches(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5",
		effort:    "medium",
		models:    []agent.CodexModel{{ID: "gpt-5", EffortOptions: []string{"low", "medium", "high"}}},
	}
	h := newModelHandler(ag)

	overview := h.handleReasoningCommand(context.Background(), platform.PlatformWeChat, "")
	if !strings.Contains(overview, "medium") || !strings.Contains(overview, "可选") {
		t.Fatalf("reasoning overview should show options: %q", overview)
	}
	out := h.handleReasoningCommand(context.Background(), platform.PlatformWeChat, "high")
	if !strings.Contains(out, "high") || ag.effort != "high" {
		t.Fatalf("effort not switched: out=%q effort=%q", out, ag.effort)
	}
}

func TestFastCommandShowsAndSwitchesNewThreadDefault(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5.5",
		models: []agent.CodexModel{{
			ID: "gpt-5.5", Default: true,
			ServiceTiers: []agent.CodexServiceTier{{ID: agent.CodexServiceTierFast, Name: "Fast"}},
		}},
	}
	h := newModelHandler(ag)

	overview := h.handleFastCommandForRoute(context.Background(), modelAgentRoute{platform: platform.PlatformWeChat}, "")
	if !strings.Contains(overview, "新会话默认速度") || !strings.Contains(overview, "Fast") {
		t.Fatalf("overview=%q, want Fast capability", overview)
	}
	if out := h.handleFastCommandForRoute(context.Background(), modelAgentRoute{platform: platform.PlatformWeChat}, "on"); !strings.Contains(out, "Fast") ||
		ag.serviceTier != agent.CodexServiceTierFast {
		t.Fatalf("out=%q serviceTier=%q, want Fast default", out, ag.serviceTier)
	}
	if out := h.handleFastCommandForRoute(context.Background(), modelAgentRoute{platform: platform.PlatformWeChat}, "off"); !strings.Contains(out, "标准") ||
		ag.serviceTier != agent.CodexServiceTierStandard {
		t.Fatalf("out=%q serviceTier=%q, want standard default", out, ag.serviceTier)
	}
}

func TestFastCommandRejectsUnsupportedModelAndClaude(t *testing.T) {
	codex := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-legacy",
		models:    []agent.CodexModel{{ID: "gpt-legacy"}},
	}
	h := newModelHandler(codex)
	out := h.handleFastCommandForRoute(context.Background(), modelAgentRoute{platform: platform.PlatformWeChat}, "on")
	if !strings.Contains(out, "不支持 Fast") || codex.serviceTier != "" {
		t.Fatalf("out=%q serviceTier=%q, unsupported model must not change", out, codex.serviceTier)
	}

	claude := &fakeClaudeModelAgent{}
	h = NewHandler(nil, nil)
	h.SetDefaultAgent("claude", claude)
	out = h.handleFastCommandForRoute(context.Background(), modelAgentRoute{platform: platform.PlatformWeChat}, "on")
	if !strings.Contains(out, "仅支持 Codex") {
		t.Fatalf("out=%q, Claude must reject Fast", out)
	}
}

func TestModelCommandNonCodexAgentInforms(t *testing.T) {
	ag := &fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "cli", Command: "claude"}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("claude", ag)
	out := h.handleModelCommand(context.Background(), platform.PlatformWeChat, "opus")
	if !strings.Contains(out, "由配置固定") {
		t.Fatalf("non-codex agent should report fixed-by-config: %q", out)
	}
}

func TestFeishuModelCommandUsesChoiceCard(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5.6-sol",
		models: []agent.CodexModel{
			{ID: "gpt-5.6-sol", Name: "GPT-5.6 Sol"},
			{ID: "gpt-5.6-terra", Name: "GPT-5.6 Terra"},
		},
	}
	h := newModelHandler(ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_main",
		UserID:    "ou_user",
		MessageID: "model-card",
		Text:      "/model",
	}, reply)

	if len(reply.Texts) != 0 || len(reply.Choices) != 1 {
		t.Fatalf("texts=%#v choices=%#v，期望只发送一张模型卡片", reply.Texts, reply.Choices)
	}
	card := reply.Choices[0]
	if !strings.Contains(card.Prompt, "新会话默认模型: gpt-5.6-sol") {
		t.Fatalf("prompt=%q，期望显示新会话默认模型", card.Prompt)
	}
	if len(card.Choices) != 2 || card.Choices[0].ID != "/model gpt-5.6-sol" || card.Choices[1].ID != "/model gpt-5.6-terra" {
		t.Fatalf("choices=%#v，期望使用模型切换命令", card.Choices)
	}
	if !strings.Contains(card.Choices[0].Label, "当前") || strings.Contains(card.Choices[1].Label, "当前") {
		t.Fatalf("choices=%#v，期望只标记当前模型", card.Choices)
	}
}

func TestFeishuReasoningCommandUsesCurrentModelEffortChoices(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5.6-sol",
		effort:    "medium",
		models: []agent.CodexModel{
			{ID: "gpt-5.6-sol", EffortOptions: []string{"low", "medium", "high"}},
			{ID: "gpt-5.6-terra", EffortOptions: []string{"low", "high"}},
		},
	}
	h := newModelHandler(ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_main",
		UserID:    "ou_user",
		MessageID: "reasoning-card",
		Text:      "/reasoning",
	}, reply)

	if len(reply.Texts) != 0 || len(reply.Choices) != 1 {
		t.Fatalf("texts=%#v choices=%#v，期望只发送一张推理强度卡片", reply.Texts, reply.Choices)
	}
	card := reply.Choices[0]
	if !strings.Contains(card.Prompt, "新会话默认推理强度: medium") {
		t.Fatalf("prompt=%q，期望显示新会话默认推理强度", card.Prompt)
	}
	wantIDs := []string{"/reasoning low", "/reasoning medium", "/reasoning high"}
	if len(card.Choices) != len(wantIDs) {
		t.Fatalf("choices=%#v，期望只展示当前模型支持的强度", card.Choices)
	}
	for index, want := range wantIDs {
		if card.Choices[index].ID != want {
			t.Fatalf("choices[%d].ID=%q，期望 %q", index, card.Choices[index].ID, want)
		}
	}
	if !strings.Contains(card.Choices[1].Label, "当前") {
		t.Fatalf("choices=%#v，期望标记当前推理强度", card.Choices)
	}
}

func TestFeishuFastCommandUsesChoiceCard(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent:   fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:       "gpt-5.5",
		serviceTier: agent.CodexServiceTierStandard,
		models: []agent.CodexModel{{
			ID: "gpt-5.5", Default: true,
			ServiceTiers: []agent.CodexServiceTier{{ID: agent.CodexServiceTierFast, Name: "Fast"}},
		}},
	}
	h := newModelHandler(ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "fast-card", Text: "/fast",
	}, reply)

	if len(reply.Texts) != 0 || len(reply.Choices) != 1 {
		t.Fatalf("texts=%#v choices=%#v, want one Fast card", reply.Texts, reply.Choices)
	}
	card := reply.Choices[0]
	if !strings.Contains(card.Prompt, "新会话默认速度: 标准") || len(card.Choices) != 2 ||
		card.Choices[0].ID != "/fast off" || card.Choices[1].ID != "/fast on" ||
		!strings.Contains(card.Choices[0].Label, "当前") {
		t.Fatalf("card=%#v, want Standard/Fast choices", card)
	}
}

func TestFeishuModelCommandFallsBackToTextWithoutChoices(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5.6-sol",
	}
	h := newModelHandler(ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_main",
		UserID:    "ou_user",
		MessageID: "model-card-fallback",
		Text:      "/model",
	}, reply)

	if len(reply.Choices) != 0 || len(reply.Texts) != 1 || !strings.Contains(reply.Texts[0], "新会话默认模型: gpt-5.6-sol") {
		t.Fatalf("texts=%#v choices=%#v，期望回退为模型文本概览", reply.Texts, reply.Choices)
	}
}

func TestExplicitReasoningCommandAndWechatOverviewStayText(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "gpt-5.6-sol",
		effort:    "medium",
		models:    []agent.CodexModel{{ID: "gpt-5.6-sol", EffortOptions: []string{"low", "medium", "high"}}},
	}
	h := newModelHandler(ag)
	feishuReply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})

	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		UserID:    "ou_user",
		MessageID: "reasoning-explicit",
		Text:      "/reasoning high",
	}, feishuReply)

	if len(feishuReply.Choices) != 0 || len(feishuReply.Texts) != 1 || ag.model != "gpt-5.6-sol" || ag.effort != "high" {
		t.Fatalf("texts=%#v choices=%#v model=%q effort=%q，推理命令不能修改模型", feishuReply.Texts, feishuReply.Choices, ag.model, ag.effort)
	}
	wechatReply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.handleMessageForTest(context.Background(), platform.IncomingMessage{
		Platform:  platform.PlatformWeChat,
		UserID:    "wx_user",
		MessageID: "reasoning-wechat",
		Text:      "/reasoning",
	}, wechatReply)
	if len(wechatReply.Choices) != 0 || len(wechatReply.Texts) != 1 {
		t.Fatalf("texts=%#v choices=%#v，微信概览应保持文本", wechatReply.Texts, wechatReply.Choices)
	}
}

func TestReasoningSettingCardRejectsEffortsFromDifferentModel(t *testing.T) {
	ag := &fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "custom-model",
		models:    []agent.CodexModel{{ID: "gpt-5.6-sol", EffortOptions: []string{"low", "medium", "high"}}},
	}
	control, ok := newModelSettingController("codex", ag)
	if !ok {
		t.Fatal("期望创建 Codex 模型控制适配器")
	}

	_, choices := modelSettingCard(context.Background(), control, modelSettingReasoning)

	if len(choices) != 0 {
		t.Fatalf("choices=%#v，未知当前模型不能借用其他模型的推理强度", choices)
	}
}

func TestGroupModelSettingsRejectUnboundGlobalDefault(t *testing.T) {
	codex := &fakeCurrentCodexModelAgent{fakeCodexModelAgent: fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "new-thread-default",
		effort:    "medium",
		models: []agent.CodexModel{{
			ID: "gpt-5.5", Default: true,
			ServiceTiers: []agent.CodexServiceTier{{ID: agent.CodexServiceTierFast, Name: "Fast"}},
		}},
	}}
	h := newModelHandler(codex)
	groupKey := "feishu:tenant:group:chat-model:user-1"

	for index, command := range []string{"/model gpt-next", "/reasoning high", "/fast on"} {
		reply := handleModelCardMessage(t, h, modelCardTestRequest{groupKey, command, fmt.Sprintf("group-unbound-%d", index)})
		if !containsText(reply.Texts, "群聊中只能修改当前窗口已绑定的会话配置") {
			t.Fatalf("command=%q texts=%#v, want group binding rejection", command, reply.Texts)
		}
	}
	if codex.model != "new-thread-default" || codex.effort != "medium" || codex.serviceTier != "" || len(codex.updates) != 0 {
		t.Fatalf("group command mutated global defaults: model=%q effort=%q tier=%q updates=%#v",
			codex.model, codex.effort, codex.serviceTier, codex.updates)
	}
}

func TestGroupModelSettingsUpdateBoundSession(t *testing.T) {
	codex := &fakeCurrentCodexModelAgent{fakeCodexModelAgent: fakeCodexModelAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		model:     "new-thread-default",
		effort:    "medium",
		models: []agent.CodexModel{{
			ID: "gpt-current", EffortOptions: []string{"medium", "high"},
			ServiceTiers: []agent.CodexServiceTier{{ID: agent.CodexServiceTierFast, Name: "Fast"}},
		}, {
			ID: "gpt-next", EffortOptions: []string{"medium", "high"},
			ServiceTiers: []agent.CodexServiceTier{{ID: agent.CodexServiceTierFast, Name: "Fast"}},
		}},
	}, config: agent.CodexThreadConfig{Model: "gpt-current", Effort: "medium"}}
	h := newClaudeModelHandler(codex, &fakeClaudeModelAgent{})
	groupKey := "feishu:tenant:group:chat-model-bound:user-1"
	workspace := t.TempDir()
	seedCurrentCodexModelSession(t, h, groupKey, workspace, "thread-group")

	for index, command := range []string{"/model gpt-next", "/reasoning high", "/fast on"} {
		reply := handleModelCardMessage(t, h, modelCardTestRequest{groupKey, command, fmt.Sprintf("group-bound-%d", index)})
		if !containsText(reply.Texts, "当前 Codex 会话") {
			t.Fatalf("command=%q texts=%#v, want bound session update", command, reply.Texts)
		}
	}
	if len(codex.updates) != 3 {
		t.Fatalf("updates=%#v, want three bound session updates", codex.updates)
	}
	wantConversationID := buildCodexConversationID(groupKey, "codex", workspace)
	for _, update := range codex.updates {
		if update.ConversationID != wantConversationID || update.ThreadID != "thread-group" {
			t.Fatalf("update=%#v, want current route bound thread", update)
		}
	}
	if codex.model != "new-thread-default" || codex.effort != "medium" || codex.serviceTier != "" {
		t.Fatalf("bound session update leaked into new-thread defaults: model=%q effort=%q tier=%q",
			codex.model, codex.effort, codex.serviceTier)
	}
}
