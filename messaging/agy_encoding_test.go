package messaging

import (
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
)

const (
	agyTestEncodedCwd = "/Users/u/Desktop/%E6%97%A5%E6%8A%A5"
	agyTestLocalCwd   = "/Users/u/Desktop/日报"
)

func setAgyTestSessions(fixture *agyTestFixture, sessions ...agent.ACPSessionEntry) {
	fixture.ag.mu.Lock()
	fixture.ag.sessions = append([]agent.ACPSessionEntry(nil), sessions...)
	fixture.ag.mu.Unlock()
}

func TestAgyChinesePercentCwdIsDecodedForDisplayAndPreservedForResume(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd,
		Title: "日报会话", UpdatedAt: "2026-12-13T01:00:00Z",
	})

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if !containsAgyText(reply, agyTestLocalCwd) || containsAgyText(reply, "%E6%97%A5") {
		t.Fatalf("reply=%#v, want decoded local path only", reply.TextsSnapshot())
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), reply)
	if !containsAgyText(reply, "已切换 Agy 工作空间："+agyTestLocalCwd) {
		t.Fatalf("cd reply=%#v", reply.TextsSnapshot())
	}
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy pwd"), reply)
	if !containsAgyText(reply, agyTestLocalCwd) || containsAgyText(reply, "%E6%97%A5") {
		t.Fatalf("pwd reply=%#v", reply.TextsSnapshot())
	}
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy status"), reply)
	if !containsAgyText(reply, agyTestLocalCwd) || containsAgyText(reply, "%E6%97%A5") {
		t.Fatalf("status reply=%#v", reply.TextsSnapshot())
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)
	if !containsAgyText(reply, "已切换 Agy 会话") {
		t.Fatalf("switch reply=%#v", reply.TextsSnapshot())
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.ProtocolCwd != agyTestEncodedCwd || binding.WorkspaceRoot != agyTestLocalCwd {
		t.Fatalf("binding=%+v ok=%v, want original protocol cwd preserved", binding, ok)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), reply)
	calls := fixture.ag.newCallsSnapshot()
	if len(calls) != 1 || calls[0].localCwd != agyTestLocalCwd {
		t.Fatalf("NewAgySession calls=%#v, want decoded local path", calls)
	}
}

func TestAgyHiddenWorkspaceAndSessionUseDecodedLocalCwd(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture,
		agent.ACPSessionEntry{ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话"},
		agent.ACPSessionEntry{ID: "session-2", ProtocolCwd: "/tmp/other", LocalCwd: "/tmp/other", Title: "其他"},
	)
	if _, err := fixture.h.ensureWorkspaceRegistry().Remove("agy", agyTestLocalCwd); err != nil {
		t.Fatalf("hide workspace: %v", err)
	}

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if containsAgyText(reply, agyTestLocalCwd) {
		t.Fatalf("hidden workspace leaked in reply=%#v", reply.TextsSnapshot())
	}
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy cd 日报"), reply)
	if !containsAgyText(reply, "已从 WeClaw 导航中移除") {
		t.Fatalf("hidden cd reply=%#v", reply.TextsSnapshot())
	}

	fixture = newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: agyTestEncodedCwd, LocalCwd: agyTestLocalCwd, Title: "日报会话",
	})
	if _, err := fixture.h.ensureWorkspaceRegistry().HideSession("agy", "session-1"); err != nil {
		t.Fatalf("hide session: %v", err)
	}
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), reply)
	if strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "session-1") {
		t.Fatalf("hidden session leaked in reply=%#v", reply.TextsSnapshot())
	}
}
