package messaging

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func newPiModelControlFixture(t *testing.T) (*Handler, *fakePiRPCAgent, string, piSessionBinding) {
	t.Helper()
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	ag.models = []agent.PiRPCModel{
		{Provider: "google-ai-ultra", ID: "gemini-4-neon", Name: "Gemini 4 Neon", Reasoning: true},
		{Provider: "google-ai-ultra", ID: "gemini-4-pro", Name: "Gemini 4 Pro", Reasoning: true},
		{Provider: "openai", ID: "unique-id", Name: "Unique", Reasoning: true},
		{Provider: "provider-a", ID: "dup-id", Name: "Dup A", Reasoning: true},
		{Provider: "provider-b", ID: "dup-id", Name: "Dup B", Reasoning: true},
	}
	for index := 0; index < 24; index++ {
		ag.models = append(ag.models, agent.PiRPCModel{
			Provider: "bulk", ID: "model-" + string(rune('a'+index)), Name: "Bulk " + string(rune('A'+index)),
		})
	}
	ag.thinkingLevels = []string{"off", "low", "medium", "high"}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", ag)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{
		RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct",
		AuthorizedIdentity: "ou_user",
	}
	binding, err := h.ensurePiSessions().ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(t.TempDir(), "session.jsonl")
	if err := h.ensurePiSessions().commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, sessionPath, "session-pi"); err != nil {
		t.Fatal(err)
	}
	binding, _ = h.ensurePiSessions().bindingSnapshot(binding.BindingKey)
	ag.states[buildPiConversationID("route-1", "pi", binding.WorkspaceRoot)] = agent.PiRPCSessionState{
		SessionID: "session-pi", SessionFile: sessionPath, Cwd: binding.WorkspaceRoot,
		ModelProvider: "google-ai-ultra", ModelID: "gemini-4-neon", ThinkingLevel: "high",
	}
	return h, ag, workspace, binding
}

func piModelCommandRequest(reply platform.Replier, trimmed string, routeGroup bool) platformCommandRequest {
	return platformCommandRequest{
		Message: platform.IncomingMessage{
			Platform: platform.PlatformFeishu, AccountID: "acct", UserID: "ou_user", ChatID: "chat-1",
		},
		RouteUserID: "route-1", Reply: reply, Trimmed: trimmed,
	}
}

func TestPiModelCardPaginationAndExactSwitch(t *testing.T) {
	h, ag, _, _ := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/model", false))
	if len(reply.ChoicesSnapshot()) != 1 {
		t.Fatalf("model card choices=%d", len(reply.ChoicesSnapshot()))
	}
	card := reply.ChoicesSnapshot()[0]
	if !strings.Contains(card.Prompt, "第 1/") || len(card.Choices) > 10 {
		t.Fatalf("model card=%+v", card)
	}
	var next platform.Choice
	for _, choice := range card.Choices {
		if strings.Contains(choice.Label, "下一页") {
			next = choice
		}
	}
	if next.ID == "" {
		t.Fatalf("next button missing: %+v", card.Choices)
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	pageReq := piModelCommandRequest(reply2, next.ID, false)
	pageReq.Message.RawCommand = &platform.CardAction{Action: "choice", Value: next.Metadata}
	h.handleModelSettingPlatformCommand(context.Background(), pageReq)
	if len(reply2.ChoicesSnapshot()) != 1 || !strings.Contains(reply2.ChoicesSnapshot()[0].Prompt, "第 2/") {
		t.Fatalf("page2 card=%+v", reply2.ChoicesSnapshot())
	}
	reply3 := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply3, "/model google-ai-ultra/gemini-4-neon", false))
	ag.mu.Lock()
	setModels := append([]string(nil), ag.setModels...)
	ag.mu.Unlock()
	if len(setModels) != 1 || setModels[0] != "google-ai-ultra/gemini-4-neon" {
		t.Fatalf("set models=%v", setModels)
	}
	if !strings.Contains(strings.Join(reply3.TextsSnapshot(), "\n"), "google-ai-ultra/gemini-4-neon") {
		t.Fatalf("texts=%v", reply3.TextsSnapshot())
	}
}

func TestPiModelUniqueAndAmbiguousCompletion(t *testing.T) {
	h, ag, _, _ := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/model unique-id", false))
	ag.mu.Lock()
	setModels := append([]string(nil), ag.setModels...)
	ag.mu.Unlock()
	if len(setModels) != 1 || setModels[0] != "openai/unique-id" {
		t.Fatalf("set models=%v", setModels)
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply2, "/model dup-id", false))
	texts := strings.Join(reply2.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "多个 provider") || !strings.Contains(texts, "provider-a/dup-id") || !strings.Contains(texts, "provider-b/dup-id") {
		t.Fatalf("ambiguous texts=%q", texts)
	}
}

func TestPiModelUnknownProviderModelIsRejected(t *testing.T) {
	h, ag, _, _ := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/model fake-provider/unknown-model", false))
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "未找到 Pi 模型") {
		t.Fatalf("texts=%v", reply.TextsSnapshot())
	}
	ag.mu.Lock()
	setModels := append([]string(nil), ag.setModels...)
	ag.mu.Unlock()
	if len(setModels) != 0 {
		t.Fatalf("unknown model must not reach SetPiModel, got %v", setModels)
	}
}

func TestPiReasoningSwitchAndUnsupported(t *testing.T) {
	h, ag, _, _ := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/reasoning high", false))
	ag.mu.Lock()
	setThinking := append([]string(nil), ag.setThinking...)
	ag.mu.Unlock()
	if len(setThinking) != 1 || setThinking[0] != "high" {
		t.Fatalf("set thinking=%v", setThinking)
	}
	ag.mu.Lock()
	ag.setThinkingErr = agent.ErrPiRPCWorkerUnusable
	ag.mu.Unlock()
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply2, "/reasoning max", false))
	texts := strings.Join(reply2.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "当前可用") || !strings.Contains(texts, "off, low, medium, high") {
		t.Fatalf("unsupported texts=%q", texts)
	}
}

func TestPiModelCardExpiryAndGroupBindingRules(t *testing.T) {
	h, ag, _, binding := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	expired := piModelCommandRequest(reply, "/model google-ai-ultra/gemini-4-neon", false)
	expired.Message.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		modelSettingAgentMetadataKey:       "pi",
		modelSettingPiRevisionMetadataKey:  "999",
		modelSettingPiSessionIDMetadataKey: binding.SessionID,
	}}
	h.handleModelSettingPlatformCommand(context.Background(), expired)
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "失效") {
		t.Fatalf("expired texts=%v", reply.TextsSnapshot())
	}

	groupHandler := NewHandler(nil, nil)
	groupAg := newFakePiRPCAgent()
	groupAg.models = ag.models
	groupAg.waitForRelease = false
	groupHandler.SetDefaultAgent("pi", groupAg)
	groupHandler.SetAgentWorkDirs(map[string]string{"pi": t.TempDir()})
	if err := groupHandler.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	groupReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	groupReq := piModelCommandRequest(groupReply, "/model openai/unique-id", true)
	groupReq.Message.Route = platform.SessionRoute{Key: "feishu:chat:group-1", IsGroup: true}
	groupHandler.handleModelSettingPlatformCommand(context.Background(), groupReq)
	if !strings.Contains(strings.Join(groupReply.TextsSnapshot(), "\n"), "群聊中只能修改当前窗口已绑定的会话配置") {
		t.Fatalf("group texts=%v", groupReply.TextsSnapshot())
	}

	boundGroupReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	boundGroupReq := piModelCommandRequest(boundGroupReply, "/model openai/unique-id", true)
	boundGroupReq.Message.Route = platform.SessionRoute{Key: "feishu:chat:group-1", IsGroup: true}
	h.handleModelSettingPlatformCommand(context.Background(), boundGroupReq)
	ag.mu.Lock()
	setModels := append([]string(nil), ag.setModels...)
	ag.mu.Unlock()
	if len(setModels) != 1 || setModels[0] != "openai/unique-id" {
		t.Fatalf("bound group set models=%v", setModels)
	}
}

func TestPiModelActiveTaskRejected(t *testing.T) {
	h, ag, _, _ := newPiModelControlFixture(t)
	key := h.agentExecutionKeyForRoute("route-1", "route-1", "pi", ag)
	task, _, started := h.beginActiveTask(context.Background(), key, activeTaskMeta{owner: "route-1", agentName: "pi"})
	if !started {
		t.Fatal("prepare active task failed")
	}
	defer h.finishActiveTask(key, task)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/model openai/unique-id", false))
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "正在运行") {
		t.Fatalf("texts=%v", reply.TextsSnapshot())
	}
}

func TestPiReasoningCardCarriesSessionMetadata(t *testing.T) {
	h, ag, _, binding := newPiModelControlFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.handleModelSettingPlatformCommand(context.Background(), piModelCommandRequest(reply, "/reasoning", false))
	choices := reply.ChoicesSnapshot()
	if len(choices) != 1 || len(choices[0].Choices) == 0 {
		t.Fatalf("reasoning card=%+v", choices)
	}
	var target platform.Choice
	for _, choice := range choices[0].Choices {
		if choice.ID == "/reasoning high" {
			target = choice
		}
	}
	if target.ID == "" {
		t.Fatalf("high choice missing: %+v", choices[0].Choices)
	}
	if target.Metadata[modelSettingPiRevisionMetadataKey] != "2" || target.Metadata[modelSettingPiSessionIDMetadataKey] != binding.SessionID {
		t.Fatalf("metadata=%+v", target.Metadata)
	}
	if !strings.Contains(target.Metadata[modelSettingAgentMetadataKey], "pi") {
		t.Fatalf("agent metadata=%q", target.Metadata[modelSettingAgentMetadataKey])
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true})
	req := piModelCommandRequest(reply2, target.ID, false)
	req.Message.RawCommand = &platform.CardAction{Action: "choice", Value: target.Metadata}
	h.handleModelSettingPlatformCommand(context.Background(), req)
	ag.mu.Lock()
	setThinking := append([]string(nil), ag.setThinking...)
	ag.mu.Unlock()
	if len(setThinking) != 1 || setThinking[0] != "high" {
		t.Fatalf("set thinking=%v", setThinking)
	}
}
