package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const codexInputDeliveryConfirmTimeout = 5 * time.Second

type codexInputDeliveryKind uint8

const (
	codexInputDeliveryStart codexInputDeliveryKind = iota + 1
	codexInputDeliverySteer
)

type codexInputDeliveryBaseline struct {
	kind              codexInputDeliveryKind
	threadID          string
	lastTurnID        string
	expectedTurnID    string
	messageDigest     string
	matchingUserItems int
	previewDigest     string
}

func newCodexStartDeliveryBaseline(req CodexTurnRequest, state CodexThreadState) codexInputDeliveryBaseline {
	return codexInputDeliveryBaseline{
		kind: codexInputDeliveryStart, threadID: strings.TrimSpace(req.Runtime.Ref.ThreadID),
		lastTurnID: strings.TrimSpace(state.LastTurnID), messageDigest: codexTurnInputDigest(req.Message, req.Images),
		previewDigest: codexInputMessageDigest(state.Preview),
	}
}

func (a *ACPAgent) captureCodexSteerDeliveryBaseline(
	ctx context.Context,
	req CodexTurnRequest,
	state CodexThreadState,
) (codexInputDeliveryBaseline, error) {
	baseline := codexInputDeliveryBaseline{
		kind: codexInputDeliverySteer, threadID: strings.TrimSpace(req.Runtime.Ref.ThreadID),
		lastTurnID: strings.TrimSpace(state.LastTurnID), expectedTurnID: strings.TrimSpace(state.ActiveTurnID),
		messageDigest: codexTurnInputDigest(req.Message, req.Images), previewDigest: codexInputMessageDigest(state.Preview),
	}
	if binding, ok := a.runtimeBindingForThread(req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID); ok &&
		binding.Runtime == CodexRuntimeDesktop {
		return baseline, nil
	}
	_, snapshot, _, _, err := a.readCodexAppServerThreadSnapshotResult(
		ctx, req.Runtime.Ref.ThreadID, baseline.expectedTurnID,
	)
	if err != nil {
		return codexInputDeliveryBaseline{}, err
	}
	baseline.matchingUserItems = countCodexInputDigest(snapshot, baseline.expectedTurnID, baseline.messageDigest)
	return baseline, nil
}

func (a *ACPAgent) confirmCodexInputDelivery(
	ctx context.Context,
	req CodexTurnRequest,
	baseline codexInputDeliveryBaseline,
) (string, error) {
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexInputDeliveryConfirmTimeout)
	defer cancel()
	if binding, ok := a.runtimeBindingForThread(req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID); ok &&
		binding.Runtime == CodexRuntimeDesktop {
		state, err := a.ReadCodexThreadState(confirmCtx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID)
		if err != nil {
			return "", unconfirmedCodexInputDelivery(err)
		}
		turnID := firstNonEmpty(strings.TrimSpace(state.ActiveTurnID), strings.TrimSpace(state.LastTurnID))
		previewDigest := codexInputMessageDigest(state.Preview)
		accepted := previewDigest != "" && previewDigest == baseline.messageDigest && previewDigest != baseline.previewDigest
		if baseline.kind == codexInputDeliveryStart {
			accepted = accepted && turnID != "" && turnID != baseline.lastTurnID
		} else {
			accepted = accepted && turnID == baseline.expectedTurnID
		}
		if accepted {
			return turnID, nil
		}
		return "", unconfirmedCodexInputDelivery(nil)
	}
	targetTurnID := ""
	if baseline.kind == codexInputDeliverySteer {
		targetTurnID = baseline.expectedTurnID
	}
	state, snapshot, _, _, err := a.readCodexAppServerThreadSnapshotResult(
		confirmCtx, req.Runtime.Ref.ThreadID, targetTurnID,
	)
	if err != nil {
		return "", unconfirmedCodexInputDelivery(err)
	}
	turnID := firstNonEmpty(strings.TrimSpace(state.ActiveTurnID), strings.TrimSpace(state.LastTurnID))
	matching := countCodexInputDigest(snapshot, turnID, baseline.messageDigest)
	accepted := false
	if baseline.kind == codexInputDeliveryStart {
		accepted = turnID != "" && turnID != baseline.lastTurnID && matching > 0
	} else {
		accepted = turnID == baseline.expectedTurnID && matching > baseline.matchingUserItems
	}
	if !accepted {
		return "", unconfirmedCodexInputDelivery(nil)
	}
	return turnID, nil
}

func countCodexInputDigest(snapshot codexThreadSnapshot, turnID string, digest string) int {
	turnID = strings.TrimSpace(turnID)
	count := 0
	for _, turn := range snapshot.Turns {
		if turnID != "" && strings.TrimSpace(turn.ID) != turnID {
			continue
		}
		for _, item := range turn.Items {
			if !strings.EqualFold(strings.TrimSpace(item.Type), "userMessage") {
				continue
			}
			itemDigests, ok := codexThreadItemInputDigests(item)
			if !ok {
				continue
			}
			for _, itemDigest := range itemDigests {
				if itemDigest == digest {
					count++
					break
				}
			}
		}
	}
	return count
}

// codexTurnInputDigest 保持纯文本算法不变；含图片时使用文本与图片顺序组成的结构化摘要。
func codexTurnInputDigest(message string, images []ImageInput) string {
	if len(images) == 0 {
		return codexInputMessageDigest(message)
	}
	normalized := strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	var builder strings.Builder
	fmt.Fprintf(&builder, "text:%d:%s\n", len([]byte(normalized)), normalized)
	for _, image := range images {
		fmt.Fprintf(&builder, "image:%s:%s:%d\n",
			strings.TrimSpace(image.Digest), strings.TrimSpace(image.MIMEType), image.SizeBytes)
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return fmt.Sprintf("sha256:%x", sum[:])
}

// codexThreadItemInputDigests 只信任能从快照内容重建文本与可验证本地图片的 userMessage。
// 服务端只返回文本而不带可证实图片项时，digest 不匹配，写后核对保持 fail-closed。
func codexThreadItemInputDigests(item codexThreadItem) ([]string, bool) {
	images, ok := codexThreadItemImages(item)
	if !ok {
		return nil, false
	}
	texts := make([]string, 0, 2)
	if text := strings.TrimSpace(item.Text); text != "" {
		texts = append(texts, text)
	}
	if text, parsed := codexThreadItemContentText(item); parsed && (text != "" || len(images) > 0) {
		texts = append(texts, text)
	}
	if len(texts) == 0 {
		texts = append(texts, "")
	}
	seen := make(map[string]bool, len(texts))
	digests := make([]string, 0, len(texts))
	for _, text := range texts {
		digest := codexTurnInputDigest(text, images)
		if seen[digest] {
			continue
		}
		seen[digest] = true
		digests = append(digests, digest)
	}
	return digests, true
}

func codexThreadItemImages(item codexThreadItem) ([]ImageInput, bool) {
	if len(item.Content) == 0 || string(item.Content) == "null" {
		return nil, true
	}
	var parts []struct {
		Type string `json:"type"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(item.Content, &parts); err != nil {
		return nil, true
	}
	images := make([]ImageInput, 0, len(parts))
	for _, part := range parts {
		if !strings.EqualFold(strings.TrimSpace(part.Type), "localImage") {
			continue
		}
		image, ok := codexSnapshotImageInput(part.Path)
		if !ok {
			return nil, false
		}
		images = append(images, image)
	}
	return images, true
}

func codexThreadItemContentText(item codexThreadItem) (string, bool) {
	if len(item.Content) == 0 || string(item.Content) == "null" {
		return "", false
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(item.Content, &parts); err != nil {
		return "", false
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part.Type), "text") && strings.TrimSpace(part.Text) != "" {
			texts = append(texts, strings.TrimSpace(part.Text))
		}
	}
	return strings.Join(texts, "\n"), true
}

const maxCodexSnapshotImageBytes int64 = 8 * 1024 * 1024

var allowedCodexSnapshotImageMIME = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
}

// codexSnapshotImageInput 从快照路径重建图片摘要；任何不可验证情况都返回 false。
func codexSnapshotImageInput(path string) (ImageInput, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return ImageInput{}, false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Size() > maxCodexSnapshotImageBytes {
		return ImageInput{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil || int64(len(data)) > maxCodexSnapshotImageBytes {
		return ImageInput{}, false
	}
	mimeType := strings.ToLower(strings.TrimSpace(http.DetectContentType(data)))
	if index := strings.IndexByte(mimeType, ';'); index >= 0 {
		mimeType = strings.TrimSpace(mimeType[:index])
	}
	if !allowedCodexSnapshotImageMIME[mimeType] {
		return ImageInput{}, false
	}
	sum := sha256.Sum256(data)
	return ImageInput{
		Path: path, Name: filepath.Base(path), MIMEType: mimeType,
		SizeBytes: int64(len(data)), Digest: "sha256:" + hex.EncodeToString(sum[:]),
	}, true
}

func codexInputMessageDigest(message string) string {
	message = strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	if message == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(message))
	return fmt.Sprintf("sha256:%x", sum[:])
}

func unconfirmedCodexInputDelivery(cause error) error {
	message := "请先在 Codex App 核对该会话；若未出现这条输入，再手工重发"
	if cause == nil {
		return fmt.Errorf("%w: %s", ErrCodexInputDeliveryUnconfirmed, message)
	}
	return fmt.Errorf("%w: %s: %v", ErrCodexInputDeliveryUnconfirmed, message, cause)
}

func isCodexInputDeliveryUnknown(err error) bool {
	return errors.Is(err, ErrCodexInputDeliveryUnknown) || errors.Is(err, ErrCodexDesktopDeliveryUnknown)
}

func codexInputAttemptFromBaseline(
	req CodexTurnRequest,
	baseline codexInputDeliveryBaseline,
	status CodexInputAttemptStatus,
) CodexInputAttempt {
	return CodexInputAttempt{
		AttemptID: strings.TrimSpace(req.AttemptID), MessageKey: strings.TrimSpace(req.MessageKey),
		ThreadID: baseline.threadID, BaselineTurnID: baseline.lastTurnID,
		ExpectedTurnID: baseline.expectedTurnID, MessageDigest: baseline.messageDigest, Status: status,
	}
}

func notifyCodexInputAttempt(
	req CodexTurnRequest,
	baseline codexInputDeliveryBaseline,
	status CodexInputAttemptStatus,
) error {
	if req.OnInputAttempt == nil {
		return nil
	}
	return req.OnInputAttempt(codexInputAttemptFromBaseline(req, baseline, status))
}
