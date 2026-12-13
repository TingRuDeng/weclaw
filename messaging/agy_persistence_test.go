package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgySessionPersistenceUses0600AndRestoresPendingResume(t *testing.T) {
	fixture := newAgyTestFixture(t)
	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), reply)
	if !containsAgyText(reply, "已新建 Agy 会话") {
		t.Fatalf("reply=%#v, want new session", reply.TextsSnapshot())
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok || binding.State != agyBindingBound || binding.SessionID != "session-new" {
		t.Fatalf("binding=%+v ok=%v, want bound session-new", binding, ok)
	}
	info, err := os.Stat(fixture.stateFile)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode=%o, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(fixture.stateFile)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if strings.Contains(string(data), "prompt") || strings.Contains(string(data), "hello") {
		t.Fatalf("state file contains conversation data: %s", data)
	}

	oldRevision := binding.Revision
	fixture.ag.mu.Lock()
	fixture.ag.current = make(map[string]string)
	fixture.ag.mu.Unlock()
	restarted := newAgyTestFixtureWithState(t, fixture.stateFile, fixture.ag)
	pending, ok := restarted.binding(t, route)
	if !ok || pending.State != agyBindingPendingResume || pending.Revision <= oldRevision {
		t.Fatalf("restarted binding=%+v ok=%v, want pending_resume with bumped revision", pending, ok)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, restarted, agyFeishuPrivateMessage("hello"), reply)
	waitForAgyTaskIdle(t, restarted.h)
	if !containsAgyText(reply, "agy reply") {
		t.Fatalf("reply=%#v, want resumed Agy reply", reply.TextsSnapshot())
	}
	bound, ok := restarted.binding(t, route)
	if !ok || bound.State != agyBindingBound || bound.ProtocolCwd != fixture.workspace {
		t.Fatalf("binding after resume=%+v ok=%v", bound, ok)
	}
	if calls := restarted.ag.useCallsSnapshot(); len(calls) != 1 || calls[0].sessionID != "session-new" {
		t.Fatalf("UseAgySession calls=%#v, want one resume", calls)
	}
}

func TestAgyResumeMissingSessionMarksFailedWithoutNewSession(t *testing.T) {
	fixture := newAgyTestFixture(t)
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newAgyTestReply())
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	newCallsBefore := len(fixture.ag.newCallsSnapshot())
	fixture.ag.mu.Lock()
	fixture.ag.sessions = nil
	fixture.ag.current = make(map[string]string)
	fixture.ag.mu.Unlock()

	restarted := newAgyTestFixtureWithState(t, fixture.stateFile, fixture.ag)
	reply := newAgyTestReply()
	runAgyTestMessage(t, restarted, agyFeishuPrivateMessage("hello"), reply)
	waitForAgyTaskIdle(t, restarted.h)

	binding, ok := restarted.binding(t, route)
	if !ok || binding.State != agyBindingResumeFailed {
		t.Fatalf("binding=%+v ok=%v, want resume_failed", binding, ok)
	}
	if !containsAgyText(reply, "请发送 /agy ls") {
		t.Fatalf("reply=%#v, want re-selection guidance", reply.TextsSnapshot())
	}
	if calls := len(fixture.ag.newCallsSnapshot()); calls != newCallsBefore {
		t.Fatalf("NewAgySession calls=%d, want no silent new session", calls)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, restarted, agyFeishuPrivateMessage("second"), reply)
	waitForAgyTaskIdle(t, restarted.h)
	if !containsAgyText(reply, "不可用") || !containsAgyText(reply, "/agy new") {
		t.Fatalf("resume_failed reply=%#v, want blocked ordinary message", reply.TextsSnapshot())
	}
	if chats := len(fixture.ag.chatCallsSnapshot()); chats != 0 {
		t.Fatalf("chat calls=%d, resume_failed must not reach Agy prompt", chats)
	}
}

func TestAgyResumeWorkspaceDriftMarksFailed(t *testing.T) {
	fixture := newAgyTestFixture(t)
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newAgyTestReply())
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	fixture.ag.mu.Lock()
	fixture.ag.current = make(map[string]string)
	fixture.ag.sessions[0].LocalCwd = "/tmp/another-workspace"
	fixture.ag.mu.Unlock()

	restarted := newAgyTestFixtureWithState(t, fixture.stateFile, fixture.ag)
	reply := newAgyTestReply()
	runAgyTestMessage(t, restarted, agyFeishuPrivateMessage("hello"), reply)
	waitForAgyTaskIdle(t, restarted.h)

	binding, ok := restarted.binding(t, route)
	if !ok || binding.State != agyBindingResumeFailed {
		t.Fatalf("binding=%+v ok=%v, want resume_failed on workspace drift", binding, ok)
	}
}

func TestAgySessionFileSurvivesSwitchingAwayAndAgySwitchClearsDesktopBinding(t *testing.T) {
	fixture := newAgyTestFixture(t)
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), newAgyTestReply())
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	if _, err := os.Stat(fixture.stateFile); err != nil {
		t.Fatalf("state file missing before switch: %v", err)
	}
	if reply := fixture.h.switchDefault(context.Background(), route, "codex"); !strings.Contains(reply, "已切换") {
		t.Fatalf("switch to codex reply=%q", reply)
	}
	if _, err := os.Stat(fixture.stateFile); err != nil {
		t.Fatalf("Agy state file removed on switch away: %v", err)
	}
	if _, ok := fixture.binding(t, route); !ok {
		t.Fatal("Agy binding removed on switch away")
	}

	fixture.h.antigravityMu.Lock()
	fixture.h.antigravityBindings = map[string]*antigravityBinding{
		antigravityBindingKey("bot", route): {},
	}
	fixture.h.antigravityMu.Unlock()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy ls"), newAgyTestReply())
	fixture.h.antigravityMu.Lock()
	_, exists := fixture.h.antigravityBindings[antigravityBindingKey("bot", route)]
	fixture.h.antigravityMu.Unlock()
	if exists {
		t.Fatal("Agy private switch did not clear desktop /ag binding")
	}
}

func TestAgyStateFileRejectsUnknownVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agy-sessions.json")
	if err := os.WriteFile(path, []byte(`{"version":2,"bindings":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newAgySessionStore().SetFilePath(path); err == nil {
		t.Fatal("unknown Agy state version must fail closed")
	}
}
