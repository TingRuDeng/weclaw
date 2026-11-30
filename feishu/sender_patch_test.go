package feishu

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSDKMessageSenderPatchCardUsesOriginalMessage(t *testing.T) {
	var gotMessageID, gotContent string
	sender := &sdkMessageSender{patch: func(_ context.Context, messageID string, content string) (int, string, error) {
		gotMessageID, gotContent = messageID, content
		return 0, "", nil
	}}
	if err := sender.PatchCard(context.Background(), "om_card", `{"schema":"2.0"}`); err != nil {
		t.Fatal(err)
	}
	if gotMessageID != "om_card" || gotContent != `{"schema":"2.0"}` {
		t.Fatalf("patch=(%q,%q)", gotMessageID, gotContent)
	}
}

func TestSDKMessageSenderRejectsInvalidUploadFilesBeforeNetwork(t *testing.T) {
	sender := newSDKMessageSender(nil, "cli_a")
	dir := t.TempDir()
	if err := sender.SendFile(context.Background(), "ou_user", dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("dir upload err=%v, want regular file error", err)
	}
	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendImage(context.Background(), "ou_user", emptyPath); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty image err=%v, want empty error", err)
	}
	bigPath := filepath.Join(dir, "big.png")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxFeishuImageUploadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if err := sender.SendImage(context.Background(), "ou_user", bigPath); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized image err=%v, want size limit error", err)
	}
}
