package messaging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func newAgyTestCardReply() *platformtest.Replier {
	return platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
}

type agyFailingChoiceReplier struct {
	*platformtest.Replier
}

func (r *agyFailingChoiceReplier) AskChoices(context.Context, string, []platform.Choice) error {
	return errors.New("card unavailable")
}

type agyRevokingChoiceReplier struct {
	*platformtest.Replier
	revoke func()
}

func (r *agyRevokingChoiceReplier) AskChoices(context.Context, string, []platform.Choice) error {
	if r.revoke != nil {
		r.revoke()
	}
	return errors.New("card unavailable")
}

func agyTestFeishuRegistry(users ...string) *platform.Registry {
	return platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(users),
	}})
}

func lastAgyChoiceRequest(t *testing.T, reply *platformtest.Replier) platformtest.ChoiceRequest {
	t.Helper()
	requests := reply.ChoicesSnapshot()
	if len(requests) == 0 {
		t.Fatalf("no choice request recorded, texts=%#v", reply.TextsSnapshot())
	}
	return requests[len(requests)-1]
}

func agyChoiceMetadataValue(choice platform.Choice, key string) string {
	return strings.TrimSpace(choice.Metadata[key])
}

func assertAgyCardHasNoLocalPath(t *testing.T, choices []platform.Choice) {
	t.Helper()
	for _, choice := range choices {
		values := []string{choice.ID, choice.Label}
		for key, value := range choice.Metadata {
			values = append(values, key, value)
		}
		for _, value := range values {
			if strings.Contains(value, agyTestLocalCwd) || strings.Contains(value, "%E6%97%A5") {
				t.Fatalf("card leaked local path or percent-encoded path: %q in %#v", value, choice)
			}
		}
	}
}

func TestAgyFeishuFirstLsSendsOpaqueWorkspaceCard(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd,
		Title: "日报会话", UpdatedAt: "2026-12-13T01:00:00Z",
	})
	reply := newAgyTestCardReply()

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)

	request := lastAgyChoiceRequest(t, reply)
	if !strings.Contains(request.Prompt, "Agy 工作空间") {
		t.Fatalf("prompt=%q, want workspace card", request.Prompt)
	}
	workspaceButtons := 0
	decodedWorkspaceButtons := 0
	newButton := false
	for _, choice := range request.Choices {
		if got := agyChoiceMetadataValue(choice, agyBindingRevisionMetadataKey); got != "0" {
			t.Fatalf("choice %q revision=%q, want 0", choice.ID, got)
		}
		switch {
		case strings.HasPrefix(choice.ID, "/agy cd @ws_"):
			workspaceButtons++
			if !strings.Contains(choice.Label, "日报") {
				continue
			}
			decodedWorkspaceButtons++
		case choice.ID == "/agy new":
			newButton = true
		}
	}
	if workspaceButtons == 0 || decodedWorkspaceButtons == 0 {
		t.Fatalf("choices=%#v, want opaque workspace buttons with decoded name", request.Choices)
	}
	if !newButton {
		t.Fatalf("choices=%#v, want /agy new button", request.Choices)
	}
	assertAgyCardHasNoLocalPath(t, request.Choices)
}

func TestAgyFeishuWorkspaceTokenOpensSessionCardAndIsSingleUse(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd,
		Title: "日报会话", UpdatedAt: "2026-12-13T01:00:00Z",
	})
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	workspaceChoice := findAgyWorkspaceChoice(t, lastAgyChoiceRequest(t, reply), "日报")

	click := agyFeishuPrivateMessage(workspaceChoice.ID)
	click.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      workspaceChoice.ID,
		agyBindingRevisionMetadataKey: "0",
	}}
	clickReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, click, clickReply)

	sessionCard := lastAgyChoiceRequest(t, clickReply)
	if !strings.Contains(sessionCard.Prompt, "日报") {
		t.Fatalf("session prompt=%q, want decoded workspace name", sessionCard.Prompt)
	}
	if got := agyChoiceMetadataValue(sessionCard.Choices[0], agyBindingRevisionMetadataKey); got != "1" {
		t.Fatalf("session card revision=%q, want 1", got)
	}
	foundSwitch := false
	for _, choice := range sessionCard.Choices {
		if choice.ID == "/agy switch session-1" {
			foundSwitch = true
		}
	}
	if !foundSwitch {
		t.Fatalf("choices=%#v, want /agy switch session-1", sessionCard.Choices)
	}
	assertAgyCardHasNoLocalPath(t, sessionCard.Choices)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.Revision != 1 || binding.State != agyBindingUnbound || binding.WorkspaceRoot != agyTestLocalCwd {
		t.Fatalf("binding=%+v ok=%v, want unbound workspace after token switch", binding, ok)
	}

	repeat := agyFeishuPrivateMessage(workspaceChoice.ID)
	repeat.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      workspaceChoice.ID,
		agyBindingRevisionMetadataKey: "1",
	}}
	repeatReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, repeat, repeatReply)
	if !containsAgyText(repeatReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("repeat reply=%#v, want expired token rejection", repeatReply.TextsSnapshot())
	}
	after, ok := fixture.binding(t, route)
	if !ok || after.Revision != binding.Revision {
		t.Fatalf("binding changed after repeated token: before=%+v after=%+v", binding, after)
	}
}

func TestAgyFeishuWorkspaceTokenRejectsCrossUserClick(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	workspaceChoice := findAgyWorkspaceChoice(t, lastAgyChoiceRequest(t, reply), "日报")

	other := platform.IncomingMessage{
		Platform: platform.PlatformFeishu, AccountID: "bot", UserID: "other", ChatID: "other-chat",
		MessageID: nextAgyTestMessageID(),
		Route:     platform.SessionRoute{Key: "feishu:bot:tenant:dm:other-chat:other"},
		RawCommand: &platform.CardAction{Action: "choice", Value: map[string]string{
			"choice":                      workspaceChoice.ID,
			agyBindingRevisionMetadataKey: "0",
		}},
	}
	otherReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, other, otherReply)
	if !containsAgyText(otherReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("cross-user reply=%#v, want token rejection", otherReply.TextsSnapshot())
	}
	if _, ok := fixture.binding(t, "feishu:bot:tenant:dm:other-chat:other"); ok {
		t.Fatal("cross-user click created a binding")
	}
	if _, ok := fixture.binding(t, platformMessageRouteUserID(agyFeishuPrivateMessage(""))); ok {
		t.Fatal("cross-user click modified the original binding")
	}
}

func TestAgyFeishuWorkspaceTokenFallsBackToTextWithoutRepeatingSwitch(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	workspaceChoice := findAgyWorkspaceChoice(t, lastAgyChoiceRequest(t, reply), "日报")

	click := agyFeishuPrivateMessage(workspaceChoice.ID)
	click.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      workspaceChoice.ID,
		agyBindingRevisionMetadataKey: "0",
	}}
	failingReply := &agyFailingChoiceReplier{Replier: platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})}
	runAgyTestMessage(t, fixture, click, failingReply)

	if !containsAgyText(failingReply.Replier, "已切换 Agy 工作空间") {
		t.Fatalf("fallback texts=%#v", failingReply.TextsSnapshot())
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.Revision != 1 {
		t.Fatalf("binding=%+v ok=%v, want one switch without replay", binding, ok)
	}
}

func findAgyWorkspaceChoice(t *testing.T, request platformtest.ChoiceRequest, labelPart string) platform.Choice {
	t.Helper()
	for _, choice := range request.Choices {
		if strings.HasPrefix(choice.ID, "/agy cd @ws_") && strings.Contains(choice.Label, labelPart) {
			return choice
		}
	}
	t.Fatalf("no workspace choice containing %q in %#v", labelPart, request.Choices)
	return platform.Choice{}
}

func TestAgyFeishuSwitchAndNewBrowserFlow(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	setAgyTestSessions(fixture,
		agent.ACPSessionEntry{ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话"},
		agent.ACPSessionEntry{ID: "session-new", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "新会话"},
	)

	switchReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch session-1"), switchReply)
	if !containsAgyText(switchReply, "已切换 Agy 会话") {
		t.Fatalf("switch reply=%#v", switchReply.TextsSnapshot())
	}
	if calls := fixture.ag.useCallsSnapshot(); len(calls) != 1 || calls[0].sessionID != "session-1" {
		t.Fatalf("UseAgySession calls=%#v", calls)
	}

	newReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newReply)
	if calls := fixture.ag.newCallsSnapshot(); len(calls) == 0 {
		t.Fatal("/agy new did not create a session")
	}
}

func TestAgyFeishuStaleAndGroupCardsRejectedWithoutSideEffects(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok {
		t.Fatal("missing binding")
	}
	setAgyTestSessions(fixture,
		agent.ACPSessionEntry{ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话"},
	)

	stale := agyFeishuPrivateMessage("/agy switch session-1")
	stale.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy switch session-1",
		agyBindingRevisionMetadataKey: "0",
	}}
	staleReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, stale, staleReply)
	if !containsAgyText(staleReply, "已过期") {
		t.Fatalf("stale reply=%#v", staleReply.TextsSnapshot())
	}

	group := agyFeishuGroupMessage("/agy switch session-1")
	group.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy switch session-1",
		agyBindingRevisionMetadataKey: formatAgyRevision(binding.Revision),
	}}
	groupReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, group, groupReply)
	if !containsAgyText(groupReply, agyPrivateOnlyText) {
		t.Fatalf("group reply=%#v, want private-only rejection", groupReply.TextsSnapshot())
	}
	if calls := fixture.ag.useCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("UseAgySession calls=%#v, want none", calls)
	}
	after, ok := fixture.binding(t, route)
	if !ok || after.Revision != binding.Revision || after.SessionID != binding.SessionID {
		t.Fatalf("binding changed after rejected cards: before=%+v after=%+v", binding, after)
	}
}

func formatAgyRevision(revision uint64) string {
	return strconv.FormatUint(revision, 10)
}

func TestAgyFeishuModelAndReasoningCardsBindCurrentSession(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.SessionID == "" {
		t.Fatalf("binding=%+v ok=%v", binding, ok)
	}

	for _, setting := range []string{"/model", "/reasoning"} {
		reply := newAgyTestCardReply()
		runAgyTestMessage(t, fixture, agyFeishuPrivateMessage(setting), reply)
		request := lastAgyChoiceRequest(t, reply)
		for _, choice := range request.Choices {
			if got := agyChoiceMetadataValue(choice, modelSettingAgyRevisionMetadataKey); got != formatAgyRevision(binding.Revision) {
				t.Fatalf("%s choice revision=%q, want %d", setting, got, binding.Revision)
			}
			if got := agyChoiceMetadataValue(choice, modelSettingAgySessionIDMetadataKey); got != binding.SessionID {
				t.Fatalf("%s choice session=%q, want %q", setting, got, binding.SessionID)
			}
		}
	}

	modelReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model"), modelReply)
	modelCard := lastAgyChoiceRequest(t, modelReply)
	if len(modelCard.Choices) == 0 {
		t.Fatal("model card has no choices")
	}
	modelChoice := modelCard.Choices[0].ID
	click := agyFeishuPrivateMessage(modelChoice)
	click.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                            modelChoice,
		modelSettingAgentMetadataKey:        "agy",
		modelSettingAgyRevisionMetadataKey:  formatAgyRevision(binding.Revision),
		modelSettingAgySessionIDMetadataKey: binding.SessionID,
	}}
	clickReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	runAgyTestMessage(t, fixture, click, clickReply)
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 1 || calls[0].Model == "" {
		t.Fatalf("SetAgySessionConfig calls=%#v, want one current-session update", calls)
	}

	reasoningReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/reasoning"), reasoningReply)
	reasoningChoices := lastAgyChoiceRequest(t, reasoningReply).Choices
	if len(reasoningChoices) == 0 {
		t.Fatal("reasoning card has no choices")
	}
	reasoningChoice := reasoningChoices[len(reasoningChoices)-1].ID
	reasoningClick := agyFeishuPrivateMessage(reasoningChoice)
	reasoningClick.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                            reasoningChoice,
		modelSettingAgentMetadataKey:        "agy",
		modelSettingAgyRevisionMetadataKey:  formatAgyRevision(binding.Revision),
		modelSettingAgySessionIDMetadataKey: binding.SessionID,
	}}
	runAgyTestMessage(t, fixture, reasoningClick, platformtest.NewReplier(platform.Capabilities{Text: true}))
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 2 || calls[1].Effort == "" {
		t.Fatalf("SetAgySessionConfig calls=%#v, want reasoning update", calls)
	}

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newAgyTestReply())
	stale := agyFeishuPrivateMessage(modelChoice)
	stale.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                            modelChoice,
		modelSettingAgentMetadataKey:        "agy",
		modelSettingAgyRevisionMetadataKey:  formatAgyRevision(binding.Revision),
		modelSettingAgySessionIDMetadataKey: binding.SessionID,
	}}
	staleReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	runAgyTestMessage(t, fixture, stale, staleReply)
	if !containsAgyText(staleReply, "会话设置卡片已失效") {
		t.Fatalf("stale model card reply=%#v", staleReply.TextsSnapshot())
	}
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 2 {
		t.Fatalf("stale model card changed session config: %#v", calls)
	}

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd .."), newAgyTestReply())
	unbound := agyFeishuPrivateMessage(modelChoice)
	unbound.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                            modelChoice,
		modelSettingAgentMetadataKey:        "agy",
		modelSettingAgyRevisionMetadataKey:  formatAgyRevision(binding.Revision),
		modelSettingAgySessionIDMetadataKey: binding.SessionID,
	}}
	unboundReply := platformtest.NewReplier(platform.Capabilities{Text: true})
	runAgyTestMessage(t, fixture, unbound, unboundReply)
	if !containsAgyText(unboundReply, "会话设置卡片已失效") {
		t.Fatalf("unbound model card reply=%#v", unboundReply.TextsSnapshot())
	}
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 2 {
		t.Fatalf("unbound model card changed session config: %#v", calls)
	}
	if defaults := fixture.ag.AgyModelStatus(); defaults.Model != "" || defaults.Effort != "" {
		t.Fatalf("old model card changed defaults: %+v", defaults)
	}
}

func TestAgyFeishuGroupModelCardRejectedBeforeGetAgent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	msg := agyFeishuGroupMessage("/model gemini-4-pro")
	msg.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                           "/model gemini-4-pro",
		modelSettingAgentMetadataKey:       "agy",
		modelSettingAgyRevisionMetadataKey: "1",
	}}
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, msg, reply)
	if !containsAgyText(reply, agyPrivateOnlyText) {
		t.Fatalf("group model card reply=%#v", reply.TextsSnapshot())
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("factory calls=%d, want zero before getAgent", calls)
	}
}

func TestAgyFeishuPrivateApprovalCardConsumesOnce(t *testing.T) {
	fixture := newAgyTestFixture(t)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	pending, err := fixture.h.registerPendingApprovalForRoute(
		"user", route, "approval-agy",
		[]agent.ApprovalOption{
			{ID: "allow_once", Name: "允许", Kind: "allow"},
			{ID: "deny_once", Name: "拒绝", Kind: "deny"},
		},
		"allow_once", platform.ChoiceInteractionApproval,
	)
	if err != nil {
		t.Fatal(err)
	}
	action := func(messageID string) platform.IncomingMessage {
		msg := agyFeishuPrivateMessage("")
		msg.MessageID = messageID
		msg.Text = ""
		msg.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
			"choice":                               "allow_once",
			"approval_key":                         "approval-agy",
			platform.ChoiceMetadataInteractionKind: platform.ChoiceInteractionApproval,
		}}
		return msg
	}
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, action("agy-approval-1"), reply)
	select {
	case got := <-pending.choices:
		if got != "allow_once" {
			t.Fatalf("approval choice=%q, want allow_once", got)
		}
	case <-time.After(time.Second):
		t.Fatal("first approval card click did not resolve")
	}
	runAgyTestMessage(t, fixture, action("agy-approval-2"), reply)
	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "已处理") && !strings.Contains(texts, "已过期") {
		t.Fatalf("second reply=%#v, want expired or already handled", reply.TextsSnapshot())
	}
	select {
	case got := <-pending.choices:
		t.Fatalf("duplicate approval card click submitted %q", got)
	case <-time.After(taskQueueProbeDelay):
	}
}

func TestAgyFeishuRevocationDetachesApprovalLeaseImmediately(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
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
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})

	fixture.h.detachUnauthorizedAgyBindings(registry, platform.PlatformFeishu, "bot")

	if !task.interactionLease.isDetached() {
		t.Fatal("revocation did not detach pending interaction lease immediately")
	}
	if _, ok := fixture.binding(t, platformMessageRouteUserID(agyFeishuPrivateMessage(""))); ok {
		t.Fatal("revocation did not remove Agy binding")
	}
	close(block)
	waitForAgyTaskIdle(t, fixture.h)
}

func TestAgyFeishuDirectoryQueryRevocationDropsCard(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture,
		agent.ACPSessionEntry{ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话"},
		agent.ACPSessionEntry{ID: "session-b", ProtocolCwd: "/tmp/other", LocalCwd: "/tmp/other", Title: "其他会话"},
	)
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), newAgyTestReply())
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	fixture.ag.mu.Lock()
	fixture.ag.listHook = func() {
		fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)

	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("revoked directory query sent cards: %#v", requests)
	}
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked directory query fell back to text: %#v", texts)
	}
	fixture.h.feishuNavSnapshots.mu.Lock()
	snapshots := len(fixture.h.feishuNavSnapshots.records)
	fixture.h.feishuNavSnapshots.mu.Unlock()
	if snapshots != 0 {
		t.Fatalf("revoked directory query issued %d snapshots", snapshots)
	}
}

func TestAgyFeishuWorkspaceQueryRevocationDropsCardAndTokens(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	fixture.ag.mu.Lock()
	fixture.ag.listHook = func() {
		fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked workspace query fell back to text: %#v", texts)
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("revoked workspace query sent cards: %#v", requests)
	}
	fixture.h.feishuWorkspaceChoices.mu.Lock()
	tokens := len(fixture.h.feishuWorkspaceChoices.records)
	fixture.h.feishuWorkspaceChoices.mu.Unlock()
	if tokens != 0 {
		t.Fatalf("revoked workspace query issued %d tokens", tokens)
	}
}

func TestAgyFeishuDirectoryQueryRevisionChangeReportsExpired(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), newAgyTestReply())
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	bindingKey := agyBindingKey(route, "agy")
	fixture.ag.mu.Lock()
	fixture.ag.listHook = func() {
		_ = fixture.h.ensureAgySessions().removeBinding(bindingKey)
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if !containsAgyText(reply, "Agy 会话卡片已过期") {
		t.Fatalf("reply=%#v, want expired after binding change", reply.TextsSnapshot())
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("stale directory query sent cards: %#v", requests)
	}
}

func TestAgyVisibleSessionsForWorkspaceKeepsCapturedFilter(t *testing.T) {
	sessions := []agent.ACPSessionEntry{
		{ID: "session-a", LocalCwd: agyTestLocalCwd, Title: "日报会话"},
		{ID: "session-b", LocalCwd: "/tmp/other", Title: "其他会话"},
	}
	visible := agyVisibleSessionsForWorkspace(agyTestLocalCwd, sessions)
	if len(visible) != 1 || visible[0].ID != "session-a" {
		t.Fatalf("visible=%#v, want captured workspace only", visible)
	}
}

func TestAgyFeishuSessionButtonLabelStripsPaths(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), newAgyTestReply())
	fixture.ag.mu.Lock()
	fixture.ag.sessions[0].Title = "日报会话 " + agyTestLocalCwd + " " + agyTestEncodedCwd
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	request := lastAgyChoiceRequest(t, reply)
	assertAgyCardHasNoLocalPath(t, request.Choices)
	found := false
	for _, choice := range request.Choices {
		if strings.Contains(choice.Label, "日报会话") {
			found = true
		}
	}
	if !found {
		t.Fatalf("session label lost title: %#v", request.Choices)
	}
}

func TestAgyFeishuRevocationClearsUnboundNavigationCache(t *testing.T) {
	fixture := newAgyTestFixture(t)
	root := t.TempDir()
	sessions := make([]agent.ACPSessionEntry, 0, 8)
	for index := 0; index < 8; index++ {
		local := filepath.Join(root, fmt.Sprintf("workspace-%d", index))
		sessions = append(sessions, agent.ACPSessionEntry{
			ID: fmt.Sprintf("session-%d", index), ProtocolCwd: local, LocalCwd: local, Title: fmt.Sprintf("会话 %d", index),
		})
	}
	setAgyTestSessions(fixture, sessions...)
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	request := lastAgyChoiceRequest(t, reply)
	var workspaceChoice platform.Choice
	var pageChoice platform.Choice
	for _, choice := range request.Choices {
		if strings.HasPrefix(choice.ID, "/agy cd @ws_") && workspaceChoice.ID == "" {
			workspaceChoice = choice
		}
		if strings.HasPrefix(choice.ID, "/agy page workspaces ") &&
			strings.TrimSpace(choice.Metadata[platform.ChoiceMetadataNavigationSnapshot]) != "" {
			pageChoice = choice
		}
	}
	if workspaceChoice.ID == "" || pageChoice.ID == "" {
		t.Fatalf("choices=%#v, want token and paged snapshot", request.Choices)
	}

	fixture.h.detachUnauthorizedAgyBindings(agyTestFeishuRegistry(), platform.PlatformFeishu, "bot")
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))

	click := agyFeishuPrivateMessage(workspaceChoice.ID)
	click.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      workspaceChoice.ID,
		agyBindingRevisionMetadataKey: "0",
	}}
	clickReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, click, clickReply)
	if !containsAgyText(clickReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("old token reply=%#v", clickReply.TextsSnapshot())
	}

	page := agyFeishuPrivateMessage(pageChoice.ID)
	page.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      pageChoice.ID,
		agyBindingRevisionMetadataKey: "0",
		platform.ChoiceMetadataNavigationSnapshot: pageChoice.Metadata[platform.ChoiceMetadataNavigationSnapshot],
	}}
	pageReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, page, pageReply)
	if !containsAgyText(pageReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("old page reply=%#v", pageReply.TextsSnapshot())
	}
	if _, ok := fixture.binding(t, platformMessageRouteUserID(agyFeishuPrivateMessage(""))); ok {
		t.Fatal("revoked navigation cache created a new binding")
	}
}

func TestAgyStaleDeferredCardsKeepDesktopBinding(t *testing.T) {
	fixture := newAgyTestFixture(t)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	key := antigravityBindingKey("bot", route)
	fixture.h.antigravityMu.Lock()
	fixture.h.antigravityBindings = map[string]*antigravityBinding{key: {conversationID: "ag-1"}}
	fixture.h.antigravityMu.Unlock()

	tokenClick := agyFeishuPrivateMessage("/agy cd @ws_0123456789abcdef0123456789abcdef")
	tokenClick.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy cd @ws_0123456789abcdef0123456789abcdef",
		agyBindingRevisionMetadataKey: "0",
	}}
	tokenReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, tokenClick, tokenReply)
	if !containsAgyText(tokenReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("stale token reply=%#v", tokenReply.TextsSnapshot())
	}
	if !fixture.h.hasAntigravityBinding("bot", route) {
		t.Fatal("stale token cleared desktop /ag binding")
	}

	pageClick := agyFeishuPrivateMessage("/agy page workspaces 2")
	pageClick.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy page workspaces 2",
		agyBindingRevisionMetadataKey: "0",
		platform.ChoiceMetadataNavigationSnapshot: "@nav_missing",
	}}
	pageReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, pageClick, pageReply)
	if !containsAgyText(pageReply, "Agy 工作空间卡片已过期") {
		t.Fatalf("stale page reply=%#v", pageReply.TextsSnapshot())
	}
	if !fixture.h.hasAntigravityBinding("bot", route) {
		t.Fatal("stale page snapshot cleared desktop /ag binding")
	}

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), newAgyTestReply())
	if fixture.h.hasAntigravityBinding("bot", route) {
		t.Fatal("ordinary /agy text command did not clear desktop /ag binding")
	}
}

func TestAgyFeishuListErrorIsNotReportedAsExpired(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.ag.mu.Lock()
	fixture.ag.listErr = errors.New("boom")
	fixture.ag.mu.Unlock()
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "读取 Agy 工作空间失败") || strings.Contains(texts, "卡片已过期") {
		t.Fatalf("reply=%q, want explicit list error", texts)
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("list error sent cards: %#v", requests)
	}
}

func TestAgyFeishuEmptyWorkspaceIsNotReportedAsExpired(t *testing.T) {
	fixture := newAgyTestFixture(t)
	configured := filepath.Join(t.TempDir(), "configured")
	if err := os.MkdirAll(configured, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.h.SetAgentWorkDirs(map[string]string{"agy": configured})
	if _, err := fixture.h.ensureWorkspaceRegistry().Remove("agy", configured); err != nil {
		t.Fatal(err)
	}
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "当前没有可用的 Agy 工作空间") ||
		!strings.Contains(texts, "/agy cd <路径>") ||
		strings.Contains(texts, "卡片已过期") {
		t.Fatalf("reply=%q, want explicit empty workspace", texts)
	}
}

func TestAgyFeishuSessionListErrorDuringRevocationIsSilent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), newAgyTestReply())
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	fixture.ag.mu.Lock()
	fixture.ag.listErr = errors.New("boom")
	fixture.ag.listHook = func() {
		fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked list error leaked text: %#v", texts)
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("revoked list error sent cards: %#v", requests)
	}
}

func TestAgyFeishuEmptyWorkspaceDuringRevocationIsSilent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	configured := filepath.Join(t.TempDir(), "configured")
	if err := os.MkdirAll(configured, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.h.SetAgentWorkDirs(map[string]string{"agy": configured})
	if _, err := fixture.h.ensureWorkspaceRegistry().Remove("agy", configured); err != nil {
		t.Fatal(err)
	}
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	fixture.ag.mu.Lock()
	fixture.ag.listHook = func() {
		fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked empty workspace leaked text: %#v", texts)
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("revoked empty workspace sent cards: %#v", requests)
	}
}

func TestAgyFeishuAskChoicesFailureDuringRevocationIsSilent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	reply := &agyRevokingChoiceReplier{
		Replier: newAgyTestCardReply(),
		revoke: func() {
			fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
		},
	}
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked card failure leaked text: %#v", texts)
	}
}

func TestAgyFeishuSessionCardAskChoicesFailureDuringRevocationIsSilent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), newAgyTestReply())
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry("user"))
	reply := &agyRevokingChoiceReplier{
		Replier: newAgyTestCardReply(),
		revoke: func() {
			fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
		},
	}
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked session card failure leaked text: %#v", texts)
	}
}

func TestAgyFeishuTextFallbackAfterRevocationIsSilent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.SetPlatformRegistry(agyTestFeishuRegistry())
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy page invalid"), reply)
	if texts := reply.TextsSnapshot(); len(texts) != 0 {
		t.Fatalf("revoked text fallback leaked text: %#v", texts)
	}
	if requests := reply.ChoicesSnapshot(); len(requests) != 0 {
		t.Fatalf("revoked text fallback sent cards: %#v", requests)
	}
}

func TestAgyFeishuRevocationClearsTokensOnlyForAccount(t *testing.T) {
	fixture := newAgyTestFixture(t)
	tokenA := fixture.h.feishuWorkspaceChoices.issueForAccount(
		feishuWorkspaceChoiceAgy, "bot", "user", "binding-a", "/workspace/a",
	)
	tokenB := fixture.h.feishuWorkspaceChoices.issueForAccount(
		feishuWorkspaceChoiceAgy, "bot-b", "user", "binding-b", "/workspace/b",
	)

	fixture.h.detachUnauthorizedAgyBindings(agyTestFeishuRegistry(), platform.PlatformFeishu, "bot")

	if _, ok := fixture.h.feishuWorkspaceChoices.consume(
		tokenA, feishuWorkspaceChoiceAgy, "user", "binding-a",
	); ok {
		t.Fatal("revoked account token was not cleared")
	}
	if root, ok := fixture.h.feishuWorkspaceChoices.consume(
		tokenB, feishuWorkspaceChoiceAgy, "user", "binding-b",
	); !ok || root != "/workspace/b" {
		t.Fatalf("other account token root=%q ok=%v, want valid", root, ok)
	}
}

func TestAgyFeishuCdKeepsSwitchSuccessWhenSessionListFails(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-a", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	workspaceChoice := findAgyWorkspaceChoice(t, lastAgyChoiceRequest(t, reply), "日报")

	var listCalls atomic.Int32
	fixture.ag.mu.Lock()
	fixture.ag.listErr = errors.New("boom")
	fixture.ag.listHook = func() { listCalls.Add(1) }
	fixture.ag.mu.Unlock()
	click := agyFeishuPrivateMessage(workspaceChoice.ID)
	click.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      workspaceChoice.ID,
		agyBindingRevisionMetadataKey: "0",
	}}
	clickReply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, click, clickReply)
	texts := strings.Join(clickReply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "已切换 Agy 工作空间："+agyTestLocalCwd) ||
		!strings.Contains(texts, "读取 Agy 会话列表失败") ||
		strings.Contains(texts, "卡片已过期") {
		t.Fatalf("reply=%q, want switch success plus list error", texts)
	}
	if calls := listCalls.Load(); calls != 1 {
		t.Fatalf("ListAgySessions calls=%d, want one without replay", calls)
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	if binding, ok := fixture.binding(t, route); !ok || binding.Revision != 1 {
		t.Fatalf("binding=%+v ok=%v, want one committed workspace switch", binding, ok)
	}
}
