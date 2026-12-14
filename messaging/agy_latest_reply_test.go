package messaging

import (
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

func TestAgySwitchIncludesLatestReplyWithoutPersistingBody(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话",
	})
	fixture.ag.mu.Lock()
	fixture.ag.latestReply = "最新答复正文"
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)

	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, "已切换 Agy 会话：") {
		t.Fatalf("reply=%q, want switch confirmation", text)
	}
	if !strings.Contains(text, "\n\n最近答复：\n最新答复正文") {
		t.Fatalf("reply=%q, want latest reply preview", text)
	}
	if calls := fixture.ag.historyCallsSnapshot(); len(calls) != 1 || calls[0].sessionID != "session-1" {
		t.Fatalf("history calls=%#v, want one load-backed switch", calls)
	}
	data, err := os.ReadFile(fixture.stateFile)
	if err != nil {
		t.Fatalf("read agy state: %v", err)
	}
	if strings.Contains(string(data), "最新答复正文") {
		t.Fatalf("agy state leaked reply body: %s", data)
	}
	if !strings.Contains(string(data), "session-1") {
		t.Fatalf("agy state=%s, want binding only", data)
	}
}

func TestAgyLatestReplyPreviewTruncatesChineseByRune(t *testing.T) {
	const suffix = "\n……（回复较长已截断）"
	text := strings.Repeat("长", agyLatestReplyMaxRunes+10)

	preview := formatAgyLatestReplyPreview(text)

	if !strings.HasSuffix(preview, suffix) {
		t.Fatalf("preview suffix=%q, want %q", preview[len(preview)-20:], suffix)
	}
	if !utf8.ValidString(preview) || strings.ContainsRune(preview, utf8.RuneError) {
		t.Fatal("truncated preview is not valid UTF-8")
	}
	body := strings.TrimSuffix(preview, suffix)
	if got := len([]rune(body)); got != agyLatestReplyMaxRunes {
		t.Fatalf("preview runes=%d, want %d", got, agyLatestReplyMaxRunes)
	}
	if !strings.HasPrefix(body, "长长长") {
		t.Fatal("preview did not preserve Chinese prefix")
	}
}

func TestAgySwitchOmitsLatestReplySectionWhenEmpty(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话",
	})

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)

	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, "已切换 Agy 会话：") {
		t.Fatalf("reply=%q, want switch confirmation", text)
	}
	if strings.Contains(text, "最近答复：") {
		t.Fatalf("reply=%q, must omit empty latest reply", text)
	}
}

func TestAgySwitchSkipsLoadWhenTargetSessionBusy(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话",
	})
	fixture.ag.mu.Lock()
	fixture.ag.latestReply = "不能展示"
	fixture.ag.mu.Unlock()
	targetKey := agySessionExecutionKey("session-1")
	fixture.h.tasks.mu.Lock()
	fixture.h.tasks.ensureLocked()
	fixture.h.tasks.active[targetKey] = &activeAgentTask{}
	fixture.h.tasks.mu.Unlock()
	t.Cleanup(func() {
		fixture.h.tasks.mu.Lock()
		delete(fixture.h.tasks.active, targetKey)
		fixture.h.tasks.mu.Unlock()
	})

	reply := newAgyTestCardReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)

	text := strings.Join(reply.TextsSnapshot(), "\n")
	if strings.Contains(text, "最近答复：") || strings.Contains(text, "不能展示") {
		t.Fatalf("reply=%q, busy target must skip latest reply load", text)
	}
	if calls := fixture.ag.historyCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("history calls=%#v, want none for busy target", calls)
	}
	if calls := fixture.ag.useCallsSnapshot(); len(calls) != 1 || calls[0].sessionID != "session-1" {
		t.Fatalf("UseAgySession calls=%#v, want ordinary switch", calls)
	}
}

func TestAgySwitchRevokedDuringLatestReplyLoadDoesNotLeakBody(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestSessions(fixture, agent.ACPSessionEntry{
		ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "日报会话",
	})
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})
	fixture.h.SetPlatformRegistry(registry)
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.ag.mu.Lock()
	fixture.ag.latestReply = "撤权后不能出现的答复"
	fixture.ag.historyHook = func() {
		close(entered)
		<-release
	}
	fixture.ag.mu.Unlock()

	reply := newAgyTestCardReply()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("UseAgySessionWithLatestReply did not block")
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, "bot", nil)
	close(release)
	<-done

	text := strings.Join(reply.TextsSnapshot(), "\n")
	if strings.Contains(text, "撤权后不能出现的答复") {
		t.Fatalf("reply=%q, revoked switch leaked latest reply", text)
	}
	if !strings.Contains(text, agyAuthorizationRevokedText) {
		t.Fatalf("reply=%q, want authorization revoked", text)
	}
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	if _, ok := fixture.binding(t, route); ok {
		t.Fatal("revoked switch committed a binding")
	}
	if calls := fixture.ag.clearCallCount(); calls == 0 {
		t.Fatal("revoked switch did not clear runtime session")
	}
	if calls := fixture.ag.historyCallsSnapshot(); len(calls) != 1 {
		t.Fatalf("history calls=%#v, want one load-backed switch before revocation", calls)
	}
}
