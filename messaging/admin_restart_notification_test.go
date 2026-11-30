package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestServiceAdminRestartPersistsCompletionNotice(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	h := NewHandler(nil, nil)
	h.SetServiceAdminCommandExecutor(func(ctx context.Context, command string, args []string) (string, error) {
		return "restart scheduled", nil
	})
	reply := newAdminCommandTestReplier()

	h.handleMessageForTest(context.Background(), authorizedAdminCommandMessage(t, platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_a",
		UserID:    "ou_admin",
		ChatID:    "oc_chat",
		Text:      "/restart --force",
		Metadata:  privateFeishuAdminMetadata("on_admin"),
	}), reply)

	texts := reply.waitTexts(t, 2)
	if !strings.Contains(texts[1], "重启完成后会自动发送通知") {
		t.Fatalf("reply texts=%#v, want restart completion notification hint", texts)
	}
	notifications := readAdminRestartNotifications(t, path)
	if len(notifications) != 1 {
		t.Fatalf("notifications=%#v, want one pending restart notification", notifications)
	}
	got := notifications[0]
	if got.Platform != platform.PlatformFeishu || got.AccountID != "cli_a" || got.ChatID != "oc_chat" || got.UserID != "ou_admin" {
		t.Fatalf("notification=%#v, want original feishu route", got)
	}
}

func TestDeliverPendingRestartNotificationsSendsCompletionNotice(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	writeAdminRestartNotificationsForTest(t, path, []adminRestartNotification{
		{
			Platform:  platform.PlatformFeishu,
			AccountID: "cli_a",
			ChatID:    "oc_chat",
			UserID:    "ou_admin",
			CreatedAt: time.Now(),
		},
	})
	reply := newAdminCommandTestReplier()
	fakePlatform := &adminRestartNotifyPlatform{
		platformName: platform.PlatformFeishu,
		accountID:    "cli_a",
		reply:        reply,
	}
	registry := platform.NewRegistry([]platform.RegistryEntry{
		{Platform: fakePlatform, Access: platform.NewAccessControl([]string{"ou_admin"})},
	})

	DeliverPendingRestartNotifications(context.Background(), registry, "v0.1.test")

	if fakePlatform.chatID != "oc_chat" {
		t.Fatalf("chatID=%q, want oc_chat", fakePlatform.chatID)
	}
	texts := reply.waitTexts(t, 1)
	if !strings.Contains(texts[0], "WeClaw 已重启完成") || !strings.Contains(texts[0], "版本：v0.1.test") {
		t.Fatalf("reply texts=%#v, want restart completion notice with version", texts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending notification file still exists, stat err=%v", err)
	}
}

func TestServiceAdminRestartCompletesOriginalStreamingCardAfterRestart(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	h := NewHandler(nil, nil)
	h.SetServiceAdminCommandExecutor(func(context.Context, string, []string) (string, error) {
		return "restart scheduled", nil
	})
	accepted := newAdminStreamingCommandTestReplier()

	h.handleMessageForTest(context.Background(), authorizedAdminCommandMessage(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, AccountID: "cli_a", UserID: "ou_admin", ChatID: "oc_chat",
		Text: "/restart --force", Metadata: privateFeishuAdminMetadata("on_admin"),
	}), accepted)

	notifications := waitForAdminRestartNotifications(t, path, 1)
	if notifications[0].Stream == nil || notifications[0].Stream.Kind != "admin.test.stream.v1" {
		t.Fatalf("notification=%#v, want durable stream reference", notifications[0])
	}
	if accepted.options.Title != "WeClaw · 重启" {
		t.Fatalf("title=%q, want restart card", accepted.options.Title)
	}
	accepted.stream.mu.Lock()
	completed, failed := accepted.stream.completed, accepted.stream.failed
	accepted.stream.mu.Unlock()
	if completed != "" || failed != "" {
		t.Fatalf("old process terminal completed=%q failed=%q, want card left pending", completed, failed)
	}

	recovered := newAdminStreamingCommandTestReplier()
	fakePlatform := &adminRestartNotifyPlatform{
		platformName: platform.PlatformFeishu, accountID: "cli_a", reply: recovered,
	}
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: fakePlatform, Access: platform.NewAccessControl([]string{"ou_admin"}),
	}})

	DeliverPendingRestartNotifications(context.Background(), registry, "v0.1.test")

	recovered.mu.Lock()
	prepared, preparedText, delivered := recovered.prepared, recovered.preparedText, recovered.delivered
	recovered.mu.Unlock()
	if prepared == nil || delivered == nil || !strings.Contains(preparedText, "版本：v0.1.test") {
		t.Fatalf("prepared=%#v delivered=%#v text=%q", prepared, delivered, preparedText)
	}
	if texts := recovered.snapshotTexts(); len(texts) != 0 {
		t.Fatalf("texts=%#v, want original card update only", texts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending notification file still exists, stat err=%v", err)
	}
}

func TestServiceAdminRestartStartFailureFailsPendingCardAndClearsNotification(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	oldExecutable := currentExecutablePathFunc
	currentExecutablePathFunc = func() (string, error) {
		return "/bin/echo", nil
	}
	oldStart := startDelayedRestartCommandFunc
	startDelayedRestartCommandFunc = func(string, []string) error {
		return errors.New("process start rejected")
	}
	t.Cleanup(func() {
		currentExecutablePathFunc = oldExecutable
		startDelayedRestartCommandFunc = oldStart
	})

	h := NewHandler(nil, nil)
	reply := newAdminStreamingCommandTestReplier()

	h.handleMessageForTest(context.Background(), authorizedAdminCommandMessage(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, AccountID: "cli_a", UserID: "ou_admin", ChatID: "oc_chat",
		Text: "/restart --force", Metadata: privateFeishuAdminMetadata("on_admin"),
	}), reply)

	checkpoint := waitForAdminRestartTerminal(t, reply)
	var payload struct {
		Content string `json:"content"`
		Failed  bool   `json:"failed"`
	}
	if err := json.Unmarshal(checkpoint.Payload, &payload); err != nil {
		t.Fatalf("decode terminal checkpoint: %v", err)
	}
	if !payload.Failed || !strings.Contains(payload.Content, "重启进程启动失败") ||
		!strings.Contains(payload.Content, "process start rejected") {
		t.Fatalf("terminal payload=%+v, want delayed start failure", payload)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending notification should be removed after start failure, stat err=%v", err)
	}
}

func TestRestartCardDeliveryFailureMovesCheckpointToTerminalOutbox(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	writeAdminRestartNotificationsForTest(t, path, []adminRestartNotification{{
		Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat", UserID: "ou_admin",
		CreatedAt: time.Now(), Stream: &platform.DurableStreamReference{
			Kind: "admin.test.stream.v1", Payload: json.RawMessage(`{"card_id":"card-restart","sequence":1}`),
		},
	}})
	recovered := newAdminStreamingCommandTestReplier()
	recovered.deliverErr = errors.New("cardkit unavailable")
	fakePlatform := &adminRestartNotifyPlatform{
		platformName: platform.PlatformFeishu, accountID: "cli_a", reply: recovered,
	}
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: fakePlatform, Access: platform.NewAccessControl([]string{"ou_admin"}),
	}})
	outbox, err := newTerminalOutbox(filepath.Join(t.TempDir(), "terminal-outbox.json"), registry)
	if err != nil {
		t.Fatalf("newTerminalOutbox: %v", err)
	}
	h := NewHandler(nil, nil)
	h.terminalOutbox = outbox

	h.DeliverPendingRestartNotifications(context.Background(), registry, "v0.1.test")

	status := outbox.status()
	if status.Pending != 1 || len(outbox.entries) != 1 || outbox.entries[0].Checkpoint == nil || outbox.entries[0].Text != "" {
		t.Fatalf("status=%#v entries=%#v, want one checkpoint-only retry", status, outbox.entries)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("restart notification should be handed off to outbox, stat err=%v", err)
	}
}

func TestDeliverPendingRestartNotificationsKeepsRecordWithoutReplier(t *testing.T) {
	path := useAdminRestartNotificationPath(t)
	writeAdminRestartNotificationsForTest(t, path, []adminRestartNotification{
		{
			Platform:  platform.PlatformFeishu,
			AccountID: "cli_a",
			ChatID:    "oc_chat",
			UserID:    "ou_admin",
			CreatedAt: time.Now(),
		},
	})
	registry := platform.NewRegistry([]platform.RegistryEntry{
		{
			Platform: &adminRestartNotifyPlatform{
				platformName: platform.PlatformFeishu,
				accountID:    "cli_b",
				reply:        newAdminCommandTestReplier(),
			},
			Access: platform.NewAccessControl([]string{"ou_admin"}),
		},
	})

	DeliverPendingRestartNotifications(context.Background(), registry, "v0.1.test")

	notifications := readAdminRestartNotifications(t, path)
	if len(notifications) != 1 || notifications[0].AccountID != "cli_a" {
		t.Fatalf("notifications=%#v, want original notification kept", notifications)
	}
}

func useAdminRestartNotificationPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "admin-restart-notifications.json")
	old := adminRestartNotificationPathFunc
	adminRestartNotificationPathFunc = func() (string, error) {
		return path, nil
	}
	t.Cleanup(func() {
		adminRestartNotificationPathFunc = old
	})
	return path
}

func readAdminRestartNotifications(t *testing.T, path string) []adminRestartNotification {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pending notification file: %v", err)
	}
	var notifications []adminRestartNotification
	if err := json.Unmarshal(data, &notifications); err != nil {
		t.Fatalf("decode pending notification file: %v", err)
	}
	return notifications
}

func waitForAdminRestartNotifications(t *testing.T, path string, count int) []adminRestartNotification {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		notifications, err := loadAdminRestartNotifications()
		if err == nil && len(notifications) == count {
			return notifications
		}
		time.Sleep(10 * time.Millisecond)
	}
	return readAdminRestartNotifications(t, path)
}

func waitForAdminRestartTerminal(t *testing.T, reply *adminCommandTestReplier) platform.TerminalCheckpoint {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		reply.mu.Lock()
		delivered := reply.delivered
		reply.mu.Unlock()
		if delivered != nil {
			return *delivered
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for restart terminal checkpoint")
	return platform.TerminalCheckpoint{}
}

func writeAdminRestartNotificationsForTest(t *testing.T, path string, notifications []adminRestartNotification) {
	t.Helper()
	data, err := json.Marshal(notifications)
	if err != nil {
		t.Fatalf("encode pending notification file: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create pending notification dir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write pending notification file: %v", err)
	}
}

type adminRestartNotifyPlatform struct {
	platformName platform.PlatformName
	accountID    string
	reply        platform.Replier
	chatID       string
}

func (p *adminRestartNotifyPlatform) Name() platform.PlatformName {
	return p.platformName
}

func (p *adminRestartNotifyPlatform) AccountID() string {
	return p.accountID
}

func (p *adminRestartNotifyPlatform) Capabilities() platform.Capabilities {
	return platform.Capabilities{Text: true}
}

func (p *adminRestartNotifyPlatform) Run(ctx context.Context, dispatch platform.DispatchFunc) error {
	return nil
}

func (p *adminRestartNotifyPlatform) NewReplier(chatID string) platform.Replier {
	p.chatID = chatID
	return p.reply
}

func TestWriteAdminRestartNotificationsUsesAtomic0600AndRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", adminRestartNotificationFile)
	origPathFn := adminRestartNotificationPathFunc
	adminRestartNotificationPathFunc = func() (string, error) { return path, nil }
	defer func() { adminRestartNotificationPathFunc = origPathFn }()

	if err := writeAdminRestartNotifications([]adminRestartNotification{{
		Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "chat-1",
	}}); err != nil {
		t.Fatalf("writeAdminRestartNotifications() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("notification mode=%o, want 0600", info.Mode().Perm())
	}

	target := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := writeAdminRestartNotifications([]adminRestartNotification{{ChatID: "evil"}}); err == nil {
		t.Fatal("writeAdminRestartNotifications() accepted symlink")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "keep" {
		t.Fatalf("symlink target modified: data=%q err=%v", data, err)
	}
}
