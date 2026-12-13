package messaging

import (
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestAgyBroadcastRejectsNonPrivateWithoutBlockingOtherAgents(t *testing.T) {
	fixture := newAgyTestFixture(t)
	reply := newAgyTestReply()

	runAgyTestMessage(t, fixture, agyFeishuGroupMessage("@agy @cx hello"), reply)
	waitForAgyTaskIdle(t, fixture.h)

	texts := reply.TextsSnapshot()
	if !containsAgyText(reply, agyPrivateOnlyText) {
		t.Fatalf("broadcast reply=%#v, want Agy private-only notice", texts)
	}
	if !containsAgyText(reply, "cx reply") {
		t.Fatalf("broadcast reply=%#v, want non-Agy agent still executed", texts)
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero on rejected broadcast", calls)
	}
}

func TestAgyBroadcastPrivateRunsAgyTask(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	reply := newAgyTestReply()

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("@agy @cx hello"), reply)
	waitForAgyTaskIdle(t, fixture.h)

	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "agy reply") || !strings.Contains(texts, "cx reply") {
		t.Fatalf("private broadcast reply=%q, want both agents", texts)
	}
}

func TestAgyNewUsesLocalWorkspaceAndRejectsActiveTask(t *testing.T) {
	fixture := newAgyTestFixture(t)
	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), reply)

	calls := fixture.ag.newCallsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("NewAgySession calls=%#v", calls)
	}
	if calls[0].localCwd != fixture.workspace {
		t.Fatalf("NewAgySession cwd=%q, want local workspace %q", calls[0].localCwd, fixture.workspace)
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.WorkspaceRoot != fixture.workspace || binding.ProtocolCwd != fixture.workspace {
		t.Fatalf("binding=%+v ok=%v, want local workspace for both cwds", binding, ok)
	}
}

func TestAgyCardMetadataRevisionZeroIsStaleNotError(t *testing.T) {
	binding := agySessionBinding{Revision: 3, SessionID: "session-1", State: agyBindingBound}
	route := modelAgentRoute{
		modelSettingAgyRevision:  "0",
		modelSettingAgySessionID: "session-1",
	}
	if agyCardMatchesSettingRoute(route, binding) {
		t.Fatal("revision 0 must be rejected as stale")
	}
	route.modelSettingAgyRevision = "3"
	if !agyCardMatchesSettingRoute(route, binding) {
		t.Fatal("matching revision and session must be accepted")
	}
	route.modelSettingAgySessionID = "session-2"
	if agyCardMatchesSettingRoute(route, binding) {
		t.Fatal("different session must be rejected")
	}
	route.modelSettingAgyRevision = "not-a-number"
	if agyCardMatchesSettingRoute(route, binding) {
		t.Fatal("invalid revision must be rejected")
	}
}

func TestAgyOutdatedSessionCardIsRejectedBeforeCommand(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	msg := agyFeishuPrivateMessage("/agy switch 1")
	msg.RawCommand = &platform.CardAction{
		Action: "choice",
		Value: map[string]string{
			"choice":                      "/agy switch 1",
			agyBindingRevisionMetadataKey: "1",
			agySessionIDMetadataKey:       "session-old",
		},
	}
	msg.Text = ""

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, msg, reply)

	if !containsAgyText(reply, "已过期") {
		t.Fatalf("reply=%#v, want expired card rejection", reply.TextsSnapshot())
	}
	if calls := fixture.ag.useCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("UseAgySession calls=%#v, want none for stale card", calls)
	}
}
