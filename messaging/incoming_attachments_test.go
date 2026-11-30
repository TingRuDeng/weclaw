package messaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

func TestReadAttachmentDataRejectsOversizedLocalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.bin")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxIncomingAttachmentBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	_, err = NewHandler(nil, nil).readAttachmentData(platform.Attachment{Path: path})
	if err == nil {
		t.Fatal("oversized attachment should be rejected")
	}
}

func TestReadAttachmentDataReportsDownloadErrorOrMissingPath(t *testing.T) {
	_, err := NewHandler(nil, nil).readAttachmentData(platform.Attachment{
		Metadata: map[string]string{"download_error": "cdn failed"},
	})
	if err == nil || !strings.Contains(err.Error(), "cdn failed") {
		t.Fatalf("err=%v, want propagated adapter download error", err)
	}
	_, err = NewHandler(nil, nil).readAttachmentData(platform.Attachment{})
	if err == nil || !strings.Contains(err.Error(), "文件缺少下载信息") {
		t.Fatalf("err=%v, want missing download info error", err)
	}
}

func TestArchiveIncomingImagesReportsDirectoryCreationFailure(t *testing.T) {
	h := NewHandler(nil, nil)
	invalidDir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(invalidDir, []byte("占位"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := h.archiveIncomingImages(filepath.Join(invalidDir, "child"), []stagedIncomingImage{{
		input: agent.ImageInput{MIMEType: "image/png", Name: "input.png"},
		data:  []byte{0x89, 0x50, 0x4e, 0x47},
	}})
	if err == nil || !strings.Contains(err.Error(), "创建保存目录失败") {
		t.Fatalf("err=%v，期望目录创建失败", err)
	}
}

func TestSaveIncomingAttachmentUsesUniquePrivateFileAndCleansTemporarySource(t *testing.T) {
	h := NewHandler(nil, nil)
	h.saveDir = t.TempDir()
	source := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(source, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	attachment := platform.Attachment{
		Path: source, FileName: "report.txt", Metadata: map[string]string{"temporary": "true"},
	}

	first, err := h.saveIncomingAttachment(attachment)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("temporary source still exists: %v", err)
	}
	secondSource := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(secondSource, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	attachment.Path = secondSource
	second, err := h.saveIncomingAttachment(attachment)
	if err != nil {
		t.Fatal(err)
	}
	if first.path == second.path {
		t.Fatalf("attachments reused path %q", first.path)
	}
	info, err := os.Stat(first.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("saved mode=%v, want 0600", info.Mode().Perm())
	}
}
