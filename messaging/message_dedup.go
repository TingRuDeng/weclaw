package messaging

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
)

type textDedupEntry struct {
	seenAt   time.Time
	reserved bool
}

// cleanSeenMsgs 清理超过 TTL 的消息去重缓存。
func (h *Handler) cleanSeenMsgs(ttl time.Duration) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	cutoff := time.Now().Add(-ttl)
	h.seenMsgs.Range(func(key, value any) bool {
		if t, ok := value.(time.Time); ok && t.Before(cutoff) {
			h.seenMsgs.Delete(key)
		}
		return true
	})
	h.seenTextMsgs.Range(func(key, value any) bool {
		entry, ok := value.(textDedupEntry)
		if ok && !entry.reserved && entry.seenAt.Before(cutoff) {
			h.seenTextMsgs.Delete(key)
		}
		return true
	})
}

// maybeCleanSeenMsgs 每个 TTL 窗口最多清理一次，避免为每条消息创建后台 goroutine。
func (h *Handler) maybeCleanSeenMsgs(now time.Time) {
	ttl := h.duplicateTTL()
	last := h.lastDedupCleanup.Load()
	if last > 0 && now.Sub(time.Unix(0, last)) < ttl {
		return
	}
	if !h.lastDedupCleanup.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	h.cleanSeenMsgs(ttl)
}

func (h *Handler) duplicateTTL() time.Duration {
	cfg := h.resolveProgressConfig("")
	return durationSeconds(cfg.DuplicateTTLSeconds, 5*time.Minute)
}

func (h *Handler) isDuplicateTextMessage(userID string, contextToken string, routeUserID string, text string) bool {
	_, duplicate := h.reserveTextMessage(userID, contextToken, routeUserID, text)
	return duplicate
}

// reserveTextMessage 在 prepare 阶段原子占住无稳定 MessageID 的文本。reservation
// 持续到 dispatch 返回，覆盖文本去重检查与 active task 登记之间的准入窗口。
func (h *Handler) reserveTextMessage(userID string, contextToken string, routeUserID string, text string) (string, bool) {
	return h.reserveTextMessageWithImages(userID, contextToken, routeUserID, text, nil)
}

// reserveTextMessageWithImages 把图片摘要纳入去重键，连续不同截图不会被误判为重复。
func (h *Handler) reserveTextMessageWithImages(
	userID string,
	contextToken string,
	routeUserID string,
	text string,
	images []agent.ImageInput,
) (string, bool) {
	key := buildTextDedupKeyWithImages(userID, contextToken, text, images)
	if key == "" {
		return "", false
	}
	now := time.Now()
	reserved := textDedupEntry{seenAt: now, reserved: true}
	for {
		seen, loaded := h.seenTextMsgs.LoadOrStore(key, reserved)
		if !loaded {
			h.maybeCleanSeenMsgs(now)
			return key, false
		}
		entry, ok := seen.(textDedupEntry)
		if !ok {
			if h.seenTextMsgs.CompareAndSwap(key, seen, reserved) {
				h.maybeCleanSeenMsgs(now)
				return key, false
			}
			continue
		}
		if entry.reserved {
			return "", true
		}
		if now.Sub(entry.seenAt) <= h.duplicateTTL() && h.hasMatchingActiveTextTask(userID, routeUserID, dedupTaskText(text, images)) {
			return "", true
		}
		if h.seenTextMsgs.CompareAndSwap(key, entry, reserved) {
			h.maybeCleanSeenMsgs(now)
			return key, false
		}
	}
}

func dedupTaskText(text string, images []agent.ImageInput) string {
	if strings.TrimSpace(text) == "" && len(images) > 0 {
		return fmt.Sprintf("用户发送了 %d 张图片", len(images))
	}
	return text
}

func (h *Handler) releaseTextMessageReservation(key string) {
	if key == "" {
		return
	}
	for {
		seen, ok := h.seenTextMsgs.Load(key)
		if !ok {
			return
		}
		entry, ok := seen.(textDedupEntry)
		if !ok || !entry.reserved {
			return
		}
		released := textDedupEntry{seenAt: time.Now()}
		if h.seenTextMsgs.CompareAndSwap(key, entry, released) {
			return
		}
	}
}

// hasMatchingActiveTextTask 只在同一用户的对应任务仍运行时拦截无消息 ID 的重复投递。
func (h *Handler) hasMatchingActiveTextTask(userID string, routeUserID string, text string) bool {
	owner := strings.TrimSpace(userID)
	route := strings.TrimSpace(routeUserID)
	fingerprint := normalizedTextFingerprint(text)
	h.tasks.mu.Lock()
	defer h.tasks.mu.Unlock()
	for _, task := range h.tasks.active {
		task.mu.Lock()
		matched := task.owner == owner && task.routeUserID == route && task.messageFingerprint == fingerprint && task.phase != codexTaskTerminal
		task.mu.Unlock()
		if matched {
			return true
		}
	}
	return false
}

func normalizedTextFingerprint(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func buildTextDedupKey(userID string, contextToken string, text string) string {
	return buildTextDedupKeyWithImages(userID, contextToken, text, nil)
}

func buildTextDedupKeyWithImages(userID string, contextToken string, text string, images []agent.ImageInput) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if userID == "" || (normalized == "" && len(images) == 0) {
		return ""
	}
	key := userID + "\x00" + contextToken + "\x00" + normalized
	for _, image := range images {
		key += "\x00img:" + strings.TrimSpace(image.Digest)
	}
	return key
}

func duplicateTaskReply() string {
	return "这条任务已经收到，正在处理中。\n\n完成后我会发送完整结果。"
}
