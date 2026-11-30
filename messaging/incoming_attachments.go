package messaging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/internal/securefile"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/google/uuid"
)

const maxIncomingAttachmentBytes int64 = 32 * 1024 * 1024

const (
	maxIncomingImageCount      = 4
	maxIncomingImageBytes      = 8 * 1024 * 1024
	maxIncomingImageTotalBytes = 24 * 1024 * 1024
)

var allowedIncomingImageMIMETypes = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// stagedImageLease 以共享引用计数管理一次入站消息的任务私有图片副本。
// HandlePlatformMessage 默认持有一个引用；每个异步任务在转交时 retain，
// 在终态 release，广播场景因此不会提前删除其他任务仍在读取的图片。
type stagedImageLease struct {
	mu       sync.Mutex
	refs     int
	dir      string
	paths    []string
	released bool
}

func newStagedImageLease(dir string, paths []string) *stagedImageLease {
	return &stagedImageLease{refs: 1, dir: dir, paths: append([]string(nil), paths...)}
}

func (l *stagedImageLease) retain() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return
	}
	l.refs++
}

func (l *stagedImageLease) release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return
	}
	l.refs--
	if l.refs > 0 {
		l.mu.Unlock()
		return
	}
	l.released = true
	paths := append([]string(nil), l.paths...)
	dir := l.dir
	l.mu.Unlock()
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("[handler] failed to remove staged image %s: %v", path, err)
		}
	}
	if dir != "" {
		if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
			log.Printf("[handler] failed to remove staged image directory %s: %v", dir, err)
		}
	}
}

type stagedIncomingImage struct {
	input agent.ImageInput
	data  []byte
}

func (item stagedIncomingImage) leasePath() string {
	return item.input.Path
}

type savedIncomingFile struct {
	name string
	path string
}

func firstAttachment(attachments []platform.Attachment, kind platform.AttachmentKind) (platform.Attachment, bool) {
	for _, attachment := range attachments {
		if attachment.Kind == kind {
			return attachment, true
		}
	}
	return platform.Attachment{}, false
}

func (h *Handler) handleFileAttachment(ctx context.Context, userID string, reply platform.Replier, file platform.Attachment, text string) (string, bool) {
	saved, err := h.saveIncomingAttachment(file)
	if err != nil {
		log.Printf("[handler] failed to save incoming file from %s: %v", userID, err)
		sendPlatformText(ctx, reply, userID, fmt.Sprintf("文件保存失败：%v", err))
		return "", false
	}
	log.Printf("[handler] saved incoming file from %s: %s", userID, saved.path)
	return buildFileAgentMessage(text, saved), true
}

func (h *Handler) saveIncomingAttachment(file platform.Attachment) (savedIncomingFile, error) {
	if file.Metadata["temporary"] == "true" && file.Path != "" {
		defer os.Remove(file.Path)
	}
	data, err := h.readAttachmentData(file)
	if err != nil {
		return savedIncomingFile{}, err
	}
	fileName := safeIncomingFileName(file.FileName)
	dir := h.incomingFileDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return savedIncomingFile{}, fmt.Errorf("创建保存目录失败：%w", err)
	}
	path, err := writeIncomingAttachment(dir, fileName, data)
	if err != nil {
		return savedIncomingFile{}, err
	}
	return savedIncomingFile{name: fileName, path: path}, nil
}

func (h *Handler) readAttachmentData(attachment platform.Attachment) ([]byte, error) {
	if attachment.Path != "" {
		return readLocalAttachment(attachment.Path)
	}
	if downloadErr := strings.TrimSpace(attachment.Metadata["download_error"]); downloadErr != "" {
		return nil, fmt.Errorf("%s", downloadErr)
	}
	return nil, fmt.Errorf("文件缺少下载信息")
}

func readLocalAttachment(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("附件不是普通文件")
	}
	if info.Size() > maxIncomingAttachmentBytes {
		return nil, fmt.Errorf("文件超过 %d MiB 限制", maxIncomingAttachmentBytes/(1024*1024))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxIncomingAttachmentBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxIncomingAttachmentBytes {
		return nil, fmt.Errorf("文件超过 %d MiB 限制", maxIncomingAttachmentBytes/(1024*1024))
	}
	return data, nil
}

func writeIncomingAttachment(dir string, fileName string, data []byte) (string, error) {
	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	pattern := time.Now().Format("20060102-150405") + "-" + base + "-*" + ext
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("创建文件失败：%w", err)
	}
	path := file.Name()
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(path)
		return "", fmt.Errorf("写入文件失败：%w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("关闭文件失败：%w", err)
	}
	return path, nil
}

func (h *Handler) incomingFileDir() string {
	if saveDir := strings.TrimSpace(h.saveDirectory()); saveDir != "" {
		return saveDir
	}
	return defaultAttachmentWorkspace()
}

func safeIncomingFileName(fileName string) string {
	fileName = filepath.Base(strings.TrimSpace(fileName))
	if fileName == "." || fileName == string(filepath.Separator) || fileName == "" {
		return "wechat-file"
	}
	return fileName
}

func buildFileAgentMessage(userText string, file savedIncomingFile) string {
	userText = strings.TrimSpace(userText)
	fileInfo := "用户发送了一个文件，请查看并分析：\n文件名：" + file.name + "\n本地路径：" + file.path
	if userText == "" {
		return fileInfo
	}
	return userText + "\n\n" + fileInfo
}

// stageIncomingImages 同步读取全部图片、校验格式与限额，并创建任务私有副本。
// 任意一张图片失败都会清理本次已创建的副本并返回错误，绝不静默丢弃部分图片。
func (h *Handler) stageIncomingImages(attachments []platform.Attachment) ([]stagedIncomingImage, *stagedImageLease, error) {
	images := make([]platform.Attachment, 0, len(attachments))
	for _, attachment := range attachments {
		if attachment.Kind == platform.AttachmentImage {
			images = append(images, attachment)
		}
	}
	if len(images) == 0 {
		return nil, nil, nil
	}
	if len(images) > maxIncomingImageCount {
		return nil, nil, fmt.Errorf("单条消息最多支持 %d 张图片", maxIncomingImageCount)
	}
	dir, err := h.newIncomingImageStagingDir()
	if err != nil {
		return nil, nil, err
	}
	lease := newStagedImageLease(dir, nil)
	items := make([]stagedIncomingImage, 0, len(images))
	var totalBytes int64
	fail := func(cause error) ([]stagedIncomingImage, *stagedImageLease, error) {
		lease.paths = append(lease.paths, itemLeasePaths(items)...)
		lease.release()
		return nil, nil, cause
	}
	for index, attachment := range images {
		data, err := readIncomingImageSource(attachment)
		if err != nil {
			return fail(err)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxIncomingImageTotalBytes {
			return fail(fmt.Errorf("单条消息图片总量不能超过 %d MiB", maxIncomingImageTotalBytes/(1024*1024)))
		}
		mimeType := incomingImageMIMEType(data)
		ext, ok := allowedIncomingImageMIMETypes[mimeType]
		if !ok {
			return fail(fmt.Errorf("不支持的文件格式（仅支持 PNG/JPEG/GIF/WebP）"))
		}
		name := safeIncomingFileName(attachment.FileName)
		if name == "wechat-file" || filepath.Ext(name) == "" {
			name = fmt.Sprintf("image-%d%s", index+1, ext)
		}
		path := filepath.Join(dir, fmt.Sprintf("image-%d-%s%s", index+1, safeStagedImageStem(name), ext))
		if err := securefile.Write(path, data); err != nil {
			return fail(fmt.Errorf("创建图片副本失败：%w", err))
		}
		sum := sha256.Sum256(data)
		items = append(items, stagedIncomingImage{
			input: agent.ImageInput{
				Path: path, Name: name, MIMEType: mimeType,
				SizeBytes: int64(len(data)), Digest: "sha256:" + hex.EncodeToString(sum[:]),
			},
			data: data,
		})
		if attachment.Metadata["temporary"] == "true" && strings.TrimSpace(attachment.Path) != "" {
			if err := os.Remove(attachment.Path); err != nil && !os.IsNotExist(err) {
				log.Printf("[handler] failed to remove temporary image source %s: %v", attachment.Path, err)
			}
		}
	}
	lease.paths = append(lease.paths, itemLeasePaths(items)...)
	return items, lease, nil
}

func itemLeasePaths(items []stagedIncomingImage) []string {
	paths := make([]string, 0, len(items))
	for _, item := range items {
		paths = append(paths, item.leasePath())
	}
	return paths
}

func safeStagedImageStem(name string) string {
	base := strings.TrimSuffix(filepath.Base(strings.TrimSpace(name)), filepath.Ext(name))
	var builder strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteRune('_')
		}
	}
	stem := strings.Trim(builder.String(), "_")
	if stem == "" {
		return "image"
	}
	if len(stem) > 48 {
		stem = stem[:48]
	}
	return stem
}

// newIncomingImageStagingDir 在受控 0700 目录下创建本次消息独占的副本目录。
func (h *Handler) newIncomingImageStagingDir() (string, error) {
	base := filepath.Join(h.incomingFileDir(), "incoming-images")
	if err := securefile.EnsureDir(base); err != nil {
		return "", fmt.Errorf("创建图片暂存目录失败：%w", err)
	}
	dir, err := os.MkdirTemp(base, "message-*")
	if err != nil {
		return "", fmt.Errorf("创建图片暂存目录失败：%w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("设置图片暂存目录权限失败：%w", err)
	}
	return dir, nil
}

// readIncomingImageSource 在读取前核验源路径是普通文件且不是符号链接。
func readIncomingImageSource(attachment platform.Attachment) ([]byte, error) {
	path := strings.TrimSpace(attachment.Path)
	if path == "" {
		if downloadErr := strings.TrimSpace(attachment.Metadata["download_error"]); downloadErr != "" {
			return nil, fmt.Errorf("图片下载失败：%s", downloadErr)
		}
		return nil, fmt.Errorf("图片缺少本地路径")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败：%w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("图片不是普通文件或为符号链接")
	}
	if info.Size() > maxIncomingImageBytes {
		return nil, fmt.Errorf("单张图片不能超过 %d MiB", maxIncomingImageBytes/(1024*1024))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败：%w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxIncomingImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取图片失败：%w", err)
	}
	if int64(len(data)) > maxIncomingImageBytes {
		return nil, fmt.Errorf("单张图片不能超过 %d MiB", maxIncomingImageBytes/(1024*1024))
	}
	return data, nil
}

func incomingImageMIMEType(data []byte) string {
	detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(data)))
	if index := strings.IndexByte(detected, ';'); index >= 0 {
		detected = strings.TrimSpace(detected[:index])
	}
	return detected
}

func (h *Handler) archiveIncomingImages(saveDir string, items []stagedIncomingImage) error {
	if err := os.MkdirAll(saveDir, 0o700); err != nil {
		return fmt.Errorf("创建保存目录失败：%w", err)
	}
	for _, item := range items {
		ext, ok := allowedIncomingImageMIMETypes[item.input.MIMEType]
		if !ok {
			return fmt.Errorf("不支持的文件格式（仅支持 PNG/JPEG/GIF/WebP）")
		}
		sidecar := []byte(fmt.Sprintf("---\nid: %s\n---\n", uuid.NewString()))
		if _, err := writeUniqueArtifactPair(
			saveDir, time.Now().Format("20060102-150405"), ext, item.data, sidecar,
		); err != nil {
			return err
		}
	}
	return nil
}
