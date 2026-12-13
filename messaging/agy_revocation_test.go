package messaging

import (
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestAgyRevocationCancelsTaskDetachesApprovalAndClearsState(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	bindingKey := agyBindingKey(route, "agy")
	binding, ok := fixture.binding(t, route)
	if !ok {
		t.Fatal("missing Agy binding")
	}
	entered := make(chan struct{})
	block := make(chan struct{})
	fixture.ag.mu.Lock()
	fixture.ag.chatEntered = entered
	fixture.ag.chatBlock = block
	fixture.ag.mu.Unlock()

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("hello"), newAgyTestReply())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Agy task did not enter chat")
	}
	fixture.h.tasks.mu.Lock()
	var task *activeAgentTask
	for _, candidate := range fixture.h.tasks.active {
		if candidate != nil && candidate.agentName == "agy" {
			task = candidate
			break
		}
	}
	fixture.h.tasks.mu.Unlock()
	if task == nil {
		t.Fatal("Agy task was not registered")
	}
	navToken := fixture.h.feishuNavSnapshots.issueWithPrompt(feishuNavigationSnapshotScope{
		AccountID: "bot", ActorUserID: "user", BindingKey: bindingKey,
		AgentKind: feishuWorkspaceChoiceAgy, Section: feishuNavigationSectionSessions,
		WorkspaceRoot: binding.WorkspaceRoot,
	}, nil, "Agy sessions")
	choiceToken := fixture.h.feishuWorkspaceChoices.issue(
		feishuWorkspaceChoiceAgy, "user", bindingKey, binding.WorkspaceRoot,
	)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})

	fixture.h.detachUnauthorizedAgyBindings(registry, platform.PlatformFeishu, "bot")

	if !task.interactionLease.isDetached() {
		t.Fatal("revocation did not detach pending interaction lease")
	}
	task.mu.Lock()
	detached := task.detached
	task.mu.Unlock()
	if !detached {
		t.Fatal("revocation did not mark task detached")
	}
	if task.shouldSendFinal() {
		t.Fatal("revoked task would still deliver its final reply")
	}
	if calls := fixture.ag.clearCallCount(); calls == 0 {
		t.Fatal("revocation did not clear Agy runtime session")
	}
	if _, ok := fixture.binding(t, route); ok {
		t.Fatal("revocation did not remove persisted Agy binding")
	}
	if _, ok := fixture.h.feishuNavSnapshots.load(navToken, feishuNavigationSnapshotScope{
		AccountID: "bot", ActorUserID: "user", BindingKey: bindingKey,
		AgentKind: feishuWorkspaceChoiceAgy, Section: feishuNavigationSectionSessions,
		WorkspaceRoot: binding.WorkspaceRoot,
	}); ok {
		t.Fatal("revocation did not clear Agy navigation snapshot")
	}
	if _, ok := fixture.h.feishuWorkspaceChoices.consume(
		choiceToken, feishuWorkspaceChoiceAgy, "user", bindingKey,
	); ok {
		t.Fatal("revocation did not clear Agy workspace choice token")
	}
	close(block)
	waitForAgyTaskIdle(t, fixture.h)
}

func TestAgyRevocationOnlyRemovesUnauthorizedAccount(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})

	fixture.h.detachUnauthorizedAgyBindings(registry, platform.PlatformFeishu, "bot")

	if _, ok := fixture.binding(t, route); !ok {
		t.Fatal("authorized Agy binding was removed")
	}
}
