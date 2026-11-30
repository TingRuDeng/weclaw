package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"path/filepath"
	"strings"
)

var _ MultimodalAgent = (*ACPAgent)(nil)
var _ MultimodalProgressAgent = (*ACPAgent)(nil)

// ChatInput 使用标准 ACP 原生 image content block 提交本轮文本与本地图片。
func (a *ACPAgent) ChatInput(ctx context.Context, conversationID string, input MessageInput) (string, error) {
	return a.chatMultimodalInput(ctx, conversationID, input, progressCallbacks{})
}

// ChatInputWithProgressEvents 在原生图片输入期间继续转发结构化进度。
func (a *ACPAgent) ChatInputWithProgressEvents(
	ctx context.Context,
	conversationID string,
	input MessageInput,
	onProgress func(ProgressEvent),
) (string, error) {
	return a.chatMultimodalInput(ctx, conversationID, input, progressCallbacks{onEvent: onProgress})
}

func (a *ACPAgent) chatMultimodalInput(
	ctx context.Context,
	conversationID string,
	input MessageInput,
	progress progressCallbacks,
) (string, error) {
	if a.protocol == protocolCodexAppServer {
		return "", fmt.Errorf("Codex app-server 必须通过受控 turn 执行: %w", ErrCodexControlRequired)
	}
	if !input.HasImages() {
		return a.chat(ctx, conversationID, input.Text, progress)
	}
	if err := a.ensureLegacyChatRuntime(ctx, conversationID); err != nil {
		return "", err
	}
	if !a.acpCapabilitiesSnapshot().Prompt.Image {
		log.Printf("[acp] image_delivery=path_fallback conversation=%s images=%d reason=prompt_image_capability_missing",
			conversationID, len(input.Images))
		return a.chat(ctx, conversationID, input.FormatPathFallbackText(), progress)
	}
	prompt, err := buildACPImagePromptEntries(input)
	if err != nil {
		log.Printf("[acp] image_delivery=path_fallback conversation=%s images=%d reason=%v",
			conversationID, len(input.Images), err)
		return a.chat(ctx, conversationID, input.FormatPathFallbackText(), progress)
	}
	return a.chatWithPromptEntries(ctx, conversationID, prompt, progress)
}

// buildACPImagePromptEntries 按文本在前、图片按发送顺序构造原生内容块。
func buildACPImagePromptEntries(input MessageInput) ([]promptEntry, error) {
	entries := make([]promptEntry, 0, len(input.Images)+1)
	if strings.TrimSpace(input.Text) != "" {
		entries = append(entries, promptEntry{Type: "text", Text: input.Text})
	}
	var totalBytes int64
	for _, image := range input.Images {
		data, mimeType, err := readInlineImageFile(image.Path, maxInlineImageBytes)
		if err != nil {
			return nil, fmt.Errorf("image %q: %w", inlineImageDisplayName(image), err)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxInlineImageTotalBytes {
			return nil, fmt.Errorf("inline image total exceeds %d bytes", maxInlineImageTotalBytes)
		}
		entries = append(entries, promptEntry{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(data),
			MIMEType: mimeType,
		})
	}
	return entries, nil
}

func inlineImageDisplayName(image ImageInput) string {
	if name := strings.TrimSpace(image.Name); name != "" {
		return name
	}
	if name := filepath.Base(strings.TrimSpace(image.Path)); name != "" && name != "." {
		return name
	}
	return "image"
}
