package messaging

import (
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
)

func setAgyTestModels(fixture *agyTestFixture) {
	fixture.ag.mu.Lock()
	fixture.ag.models = []agent.AgyModel{
		{ID: "gemini-4-neon", Name: "Gemini 4 Neon", EffortOptions: []string{"low", "medium", "high", "xhigh"}},
		{ID: "gemini-4-pro", Name: "Gemini 4 Pro", EffortOptions: []string{"low", "medium", "high", "xhigh"}},
	}
	fixture.ag.mu.Unlock()
}

func bindAgyTestSession(t *testing.T, fixture *agyTestFixture) {
	t.Helper()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newAgyTestReply())
}

func TestAgyCommandFamilyAndStatusKeepModeReadOnly(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	if selected, ok := fixture.h.ensureAgentSessions().Get(route); !ok || selected != "agy" {
		t.Fatalf("default selection=(%q,%v), want agy", selected, ok)
	}

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy status"), reply)
	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, "当前会话模式（只读）: plan") {
		t.Fatalf("status=%q, want read-only mode", text)
	}
	if strings.Contains(text, "全局 /mode") {
		t.Fatalf("status must not map Agy mode to global /mode: %q", text)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy hello"), reply)
	waitForAgyTaskIdle(t, fixture.h)
	if calls := fixture.ag.chatCallsSnapshot(); len(calls) != 1 || calls[0].text != "hello" {
		t.Fatalf("chat calls=%#v, want /agy <text> passthrough", calls)
	}
}

func TestAgyModelAndReasoningControlBoundSession(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model"), reply)
	if !containsAgyText(reply, "Agy 当前会话模型: gemini-4-neon") {
		t.Fatalf("model overview=%#v", reply.TextsSnapshot())
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-pro"), reply)
	if !containsAgyText(reply, "已将当前 Agy 会话模型切换为: gemini-4-pro") {
		t.Fatalf("model set=%#v", reply.TextsSnapshot())
	}
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/reasoning high"), reply)
	if !containsAgyText(reply, "已将当前 Agy 会话思考强度切换为: high") {
		t.Fatalf("reasoning set=%#v", reply.TextsSnapshot())
	}
	calls := fixture.ag.setConfigSnapshot()
	if len(calls) != 2 || calls[0].Model != "gemini-4-pro" || calls[1].Effort != "high" {
		t.Fatalf("SetAgySessionConfig calls=%#v", calls)
	}
	if strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "Claude") {
		t.Fatalf("Agy response fell back to Claude: %#v", reply.TextsSnapshot())
	}
}

func TestAgyModelRejectsUnknownValuesWithoutClaudeFallback(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-neon-high"), reply)
	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, "不支持") || !strings.Contains(text, "可选") {
		t.Fatalf("unknown model reply=%q", text)
	}
	if strings.Contains(text, "Claude") || strings.Contains(text, "sonnet") || strings.Contains(text, "opus") {
		t.Fatalf("unknown model reply used Claude defaults: %q", text)
	}
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 0 {
		t.Fatalf("invalid model reached SetAgySessionConfig: %#v", calls)
	}
}

func TestAgyModelUnboundSessionSetsExplicitDefaults(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-pro"), reply)
	if !containsAgyText(reply, "已将 Agy 模型切换为: gemini-4-pro") {
		t.Fatalf("default model reply=%#v", reply.TextsSnapshot())
	}
	if defaults := fixture.ag.AgyModelStatus(); defaults.Model != "gemini-4-pro" {
		t.Fatalf("defaults=%+v, want explicit model", defaults)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/reasoning medium"), reply)
	if !containsAgyText(reply, "已将 Agy 思考强度切换为: medium") {
		t.Fatalf("default effort reply=%#v", reply.TextsSnapshot())
	}
	if defaults := fixture.ag.AgyModelStatus(); defaults.Effort != "medium" {
		t.Fatalf("defaults=%+v, want explicit effort", defaults)
	}
}

func TestAgyModelPendingResumeDoesNotSilentlyChangeDefaults(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	bindingKey := agyBindingKey(route, "agy")
	if err := fixture.h.ensureAgySessions().updateBindings(func(bindings map[string]agySessionBinding) error {
		binding := bindings[bindingKey]
		binding.State = agyBindingPendingResume
		binding.Revision++
		bindings[bindingKey] = binding
		return nil
	}); err != nil {
		t.Fatalf("set pending_resume: %v", err)
	}
	before := fixture.ag.AgyModelStatus()

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-pro"), reply)
	if !containsAgyText(reply, "尚未恢复") {
		t.Fatalf("pending resume reply=%#v", reply.TextsSnapshot())
	}
	if after := fixture.ag.AgyModelStatus(); after != before {
		t.Fatalf("pending resume changed defaults: before=%+v after=%+v", before, after)
	}
}
