package feishu

import (
	"log"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// discardStaleMessage 记录已跳过的消息，避免重投或重启后重复处理，不发送聊天提示。
func (a *Adapter) discardStaleMessage(event *larkim.P2MessageReceiveV1) error {
	if _, valid := feishuMessageCreateTimeValue(event); !valid {
		return nil
	}
	if ExtractFeishuSessionScope(event).ChatType != "p2p" {
		return nil
	}
	// 沿用已授权私聊消息的持久去重边界。
	a.accessMu.RLock()
	configured := a.accessSet
	a.accessMu.RUnlock()
	if !configured {
		return nil
	}
	msg, _, reservation, ok := a.toIncomingEnvelopeFromMessage(event)
	if !ok {
		return nil
	}
	if !a.allowIncomingMessage(msg) {
		reservation.release()
		return nil
	}
	if err := completeFeishuDedupReservation(reservation); err != nil {
		reservation.release()
		return err
	}

	return nil
}

// DefaultMessageMaxAge 是飞书普通消息默认允许的最大投递延迟。
const DefaultMessageMaxAge = 2 * time.Minute

const (
	staleReasonBeforeRun = "created_before_run"
	staleReasonMaxAge    = "max_age_exceeded"
)

// SetMaxMessageAge 设置普通消息最大年龄，0 表示显式关闭时效保护。
func (a *Adapter) SetMaxMessageAge(maxAge time.Duration) {
	a.messageAgeMu.Lock()
	a.maxMessageAge = maxAge
	a.messageAgeMu.Unlock()
}

// beginMessageAcceptance 建立本次 Adapter.Run 运行周期的消息接收水位。
// 重连沿用同一水位，只有重新进入 Run 才允许建立新水位。
func (a *Adapter) beginMessageAcceptance() {
	a.messageAgeMu.Lock()
	defer a.messageAgeMu.Unlock()
	if a.maxMessageAge <= 0 {
		a.messageAcceptAfter = time.Time{}
		return
	}
	a.messageAcceptAfter = a.now()
}

// messageFreshnessSnapshot 一次读出时效比较与日志共用的边界，避免逐字段加锁造成不一致。
type messageFreshnessSnapshot struct {
	maxAge      time.Duration
	acceptAfter time.Time
}

func (a *Adapter) messageFreshness() messageFreshnessSnapshot {
	a.messageAgeMu.RLock()
	defer a.messageAgeMu.RUnlock()
	return messageFreshnessSnapshot{maxAge: a.maxMessageAge, acceptAfter: a.messageAcceptAfter}
}

// shouldIgnoreStaleMessage 在消息进入解析和命令路由前执行时效校验。
func (a *Adapter) shouldIgnoreStaleMessage(event *larkim.P2MessageReceiveV1) bool {
	freshness := a.messageFreshness()
	if freshness.maxAge <= 0 || freshness.acceptAfter.IsZero() {
		return false
	}
	receivedAt := a.now()
	createdAt, ok := feishuMessageCreateTimeValue(event)
	if !ok {
		a.logInvalidMessageTime(event, receivedAt)
		return true
	}
	return a.rejectStaleMessage(event, freshness, createdAt, receivedAt)
}

// staleMessageReason 返回消息过期原因，空字符串表示消息仍可处理。
func (a *Adapter) staleMessageReason(freshness messageFreshnessSnapshot, createdAt time.Time, receivedAt time.Time) string {
	if createdAt.Before(freshness.acceptAfter) {
		return staleReasonBeforeRun
	}
	if receivedAt.Sub(createdAt) > freshness.maxAge {
		return staleReasonMaxAge
	}
	return ""
}

// logInvalidMessageTime 记录非法时间戳，但不记录消息正文。
func (a *Adapter) logInvalidMessageTime(event *larkim.P2MessageReceiveV1, receivedAt time.Time) {
	scope := ExtractFeishuSessionScope(event)
	log.Printf("[feishu] ignored message with invalid create time: account=%s chat=%s message=%s create_time=%q received_at=%s",
		a.creds.AppID, scope.ChatID, scope.MessageID, feishuMessageCreateTime(event), receivedAt.Format(time.RFC3339Nano))
}

// rejectStaleMessage 使用同一份时效快照记录时间边界，并返回拦截结果。
func (a *Adapter) rejectStaleMessage(event *larkim.P2MessageReceiveV1, freshness messageFreshnessSnapshot, createdAt time.Time, receivedAt time.Time) bool {
	reason := a.staleMessageReason(freshness, createdAt, receivedAt)
	if reason == "" {
		return false
	}
	scope := ExtractFeishuSessionScope(event)
	log.Printf("[feishu] ignored stale message event: account=%s chat=%s message=%s created_at=%s received_at=%s age=%s accept_after=%s max_age=%s reason=%s",
		a.creds.AppID, scope.ChatID, scope.MessageID, createdAt.Format(time.RFC3339Nano), receivedAt.Format(time.RFC3339Nano),
		receivedAt.Sub(createdAt), freshness.acceptAfter.Format(time.RFC3339Nano), freshness.maxAge, reason)
	return true
}
