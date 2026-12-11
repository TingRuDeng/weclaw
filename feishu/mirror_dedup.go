package feishu

import (
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

const feishuMirrorDedupWindow = time.Second

type mirrorPendingOutcome int

const (
	mirrorPendingMatched mirrorPendingOutcome = iota
	mirrorPendingReleased
)

// pendingGroupMirror 表示一条等待 thread 判定结果的群消息。
// result 只承载一次最终结果；queued、match 与 resolved 由 feishuEventDeduper.mu 保护。
type pendingGroupMirror struct {
	base     string
	eventAt  time.Time
	result   chan mirrorPendingOutcome
	queued   bool
	match    *threadMirrorMatch
	resolved bool
}

// threadMirrorMatch 持有一次 thread 事件的镜像判定权，业务准入完成后才允许确认或释放。
// pending 只由 feishuEventDeduper.mu 修改，最终结果在锁外发送。
type threadMirrorMatch struct {
	deduper *feishuEventDeduper
	pending []*pendingGroupMirror
	once    sync.Once
}

type feishuMirrorFingerprint struct {
	base    string
	eventAt time.Time
}

type feishuMirrorStamp struct {
	eventAt   time.Time
	seenAt    time.Time
	admission *threadMirrorMatch
}

type feishuMirrorTimer interface {
	C() <-chan time.Time
	Stop()
}

type feishuMirrorRealTimer struct {
	timer *time.Timer
}

func (t *feishuMirrorRealTimer) C() <-chan time.Time { return t.timer.C }
func (t *feishuMirrorRealTimer) Stop()               { t.timer.Stop() }

// newFeishuMirrorTimer 创建镜像窗口计时器；测试可以替换为手动计时器。
var newFeishuMirrorTimer = func(window time.Duration) feishuMirrorTimer {
	return &feishuMirrorRealTimer{timer: time.NewTimer(window)}
}

// beginThreadMirrorMatch 记录 thread 指纹，并取得同一意图群镜像的判定权。
// 调用方必须在业务准入成功后调用 confirm，失败则调用 release。
func (d *feishuEventDeduper) beginThreadMirrorMatch(event *larkim.P2MessageReceiveV1, scope FeishuSessionScope, content string) *threadMirrorMatch {
	if d == nil || !hasThreadFields(scope) {
		return nil
	}
	fp, ok := feishuMirrorFingerprintFor(event, scope, content)
	if !ok {
		return nil
	}
	now := d.now()
	match := &threadMirrorMatch{deduper: d}
	d.mu.Lock()
	d.cleanupMirrorLocked(now)
	match.pending = d.claimMatchingPendingMirrorsLocked(fp)
	d.mirrorThreadSeen[fp.base] = append(d.mirrorThreadSeen[fp.base], feishuMirrorStamp{
		eventAt:   fp.eventAt,
		seenAt:    now,
		admission: match,
	})
	d.mu.Unlock()
	return match
}

// confirm 在 thread 业务准入成功后提交指纹，并通知等待中的群回调丢弃镜像。
func (m *threadMirrorMatch) confirm() {
	m.resolve(mirrorPendingMatched)
}

// release 在 thread 业务准入失败后撤销指纹，并通知等待中的群回调继续自己的准入。
func (m *threadMirrorMatch) release() {
	m.resolve(mirrorPendingReleased)
}

func (m *threadMirrorMatch) resolve(outcome mirrorPendingOutcome) {
	if m == nil || m.deduper == nil {
		return
	}
	m.once.Do(func() {
		d := m.deduper
		d.mu.Lock()
		for base, stamps := range d.mirrorThreadSeen {
			kept := stamps[:0]
			for _, stamp := range stamps {
				if stamp.admission != m {
					kept = append(kept, stamp)
					continue
				}
				if outcome != mirrorPendingMatched {
					continue
				}
				stamp.admission = nil
				kept = append(kept, stamp)
			}
			if len(kept) == 0 {
				delete(d.mirrorThreadSeen, base)
			} else {
				d.mirrorThreadSeen[base] = kept
			}
		}
		pending := m.pending
		m.pending = nil
		for _, item := range pending {
			item.match = nil
			item.resolved = true
		}
		d.mu.Unlock()
		for _, item := range pending {
			item.result <- outcome
		}
	})
}

// deferPossibleGroupMirror 在短窗口内等待 thread 判定，窗口到期后放行原群消息准入。
// 等待、消费与附件清理都在 deduper.mu 之外执行；匹配成功时 cleanup 只调用一次。
func (d *feishuEventDeduper) deferPossibleGroupMirror(event *larkim.P2MessageReceiveV1, scope FeishuSessionScope, content string, consume func() error, cleanup func()) (bool, error) {
	if d == nil || !isPossibleGroupMirror(scope, content) {
		return false, nil
	}
	fp, ok := feishuMirrorFingerprintFor(event, scope, content)
	if !ok {
		return false, nil
	}
	now := d.now()
	d.mu.Lock()
	d.cleanupMirrorLocked(now)
	if d.hasMatchingThreadLocked(fp) {
		d.mu.Unlock()
		return consumeMirror(consume, cleanup)
	}
	pending := &pendingGroupMirror{
		base:    fp.base,
		eventAt: fp.eventAt,
		result:  make(chan mirrorPendingOutcome, 1),
	}
	if waiting := d.pendingThreadMatchLocked(fp); waiting != nil {
		pending.match = waiting
		waiting.pending = append(waiting.pending, pending)
	} else {
		d.pendingMirrors[fp.base] = append(d.pendingMirrors[fp.base], pending)
		pending.queued = true
	}
	d.mu.Unlock()
	log.Printf("[feishu] pending possible group mirror")

	timer := newFeishuMirrorTimer(d.mirrorWindow)
	defer timer.Stop()
	select {
	case outcome := <-pending.result:
		return consumeMirrorOutcome(outcome, consume, cleanup)
	case <-timer.C():
		if d.claimPendingMirrorForTimeout(pending) {
			log.Printf("[feishu] dispatching pending group message")
			return false, nil
		}
		return consumeMirrorOutcome(<-pending.result, consume, cleanup)
	}
}

// claimPendingMirrorForTimeout 在窗口到期时取得群消息的处理权。
// 返回 false 表示 thread 已先取得判定权，调用方必须等待其最终结果。
func (d *feishuEventDeduper) claimPendingMirrorForTimeout(pending *pendingGroupMirror) bool {
	if d == nil || pending == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if pending.resolved {
		return false
	}
	if pending.match != nil {
		// 已匹配的群消息只能等待 topic 的最终判定，计时器不得放行。
		return false
	}
	if !pending.queued {
		return false
	}
	pending.queued = false
	d.removePendingMirrorLocked(pending)
	return true
}

func (d *feishuEventDeduper) removePendingMirrorLocked(pending *pendingGroupMirror) {
	items := d.pendingMirrors[pending.base]
	kept := items[:0]
	for _, item := range items {
		if item != pending {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		delete(d.pendingMirrors, pending.base)
	} else {
		d.pendingMirrors[pending.base] = kept
	}
}

func consumeMirrorOutcome(outcome mirrorPendingOutcome, consume func() error, cleanup func()) (bool, error) {
	if outcome != mirrorPendingMatched {
		return false, nil
	}
	return consumeMirror(consume, cleanup)
}

func consumeMirror(consume func() error, cleanup func()) (bool, error) {
	if err := consume(); err != nil {
		cleanup()
		return true, err
	}
	cleanup()
	log.Printf("[feishu] dropped group mirror after thread event")
	return true, nil
}

// claimMatchingPendingMirrorsLocked 取得同一意图、短窗口内群镜像的判定权。
func (d *feishuEventDeduper) claimMatchingPendingMirrorsLocked(fp feishuMirrorFingerprint) []*pendingGroupMirror {
	items := d.pendingMirrors[fp.base]
	if len(items) == 0 {
		return nil
	}
	kept := items[:0]
	claimed := make([]*pendingGroupMirror, 0, len(items))
	for _, pending := range items {
		if withinFeishuMirrorWindow(fp.eventAt, pending.eventAt, d.mirrorWindow) {
			pending.queued = false
			claimed = append(claimed, pending)
			continue
		}
		kept = append(kept, pending)
	}
	if len(kept) == 0 {
		delete(d.pendingMirrors, fp.base)
	} else {
		d.pendingMirrors[fp.base] = kept
	}
	return claimed
}

// hasMatchingThreadLocked 判断是否已有完成业务准入的同一意图 thread 消息。
func (d *feishuEventDeduper) hasMatchingThreadLocked(fp feishuMirrorFingerprint) bool {
	for _, stamp := range d.mirrorThreadSeen[fp.base] {
		if stamp.admission == nil && withinFeishuMirrorWindow(fp.eventAt, stamp.eventAt, d.mirrorWindow) {
			return true
		}
	}
	return false
}

// pendingThreadMatchLocked 返回仍在等待业务准入的同一意图 thread 判定权。
func (d *feishuEventDeduper) pendingThreadMatchLocked(fp feishuMirrorFingerprint) *threadMirrorMatch {
	for _, stamp := range d.mirrorThreadSeen[fp.base] {
		if stamp.admission != nil && withinFeishuMirrorWindow(fp.eventAt, stamp.eventAt, d.mirrorWindow) {
			return stamp.admission
		}
	}
	return nil
}

// cleanupMirrorLocked 清理短窗口外的 thread 指纹。
func (d *feishuEventDeduper) cleanupMirrorLocked(now time.Time) {
	cutoff := now.Add(-d.ttl)
	for base, times := range d.mirrorThreadSeen {
		kept := times[:0]
		for _, stamp := range times {
			if !stamp.seenAt.Before(cutoff) {
				kept = append(kept, stamp)
			}
		}
		if len(kept) == 0 {
			delete(d.mirrorThreadSeen, base)
		} else {
			d.mirrorThreadSeen[base] = kept
		}
	}
}

// feishuMirrorFingerprintFor 生成不含 message_id/thread_key 的镜像指纹。
func feishuMirrorFingerprintFor(event *larkim.P2MessageReceiveV1, scope FeishuSessionScope, content string) (feishuMirrorFingerprint, bool) {
	eventAt, ok := feishuMessageCreateTimeValue(event)
	if !ok {
		return feishuMirrorFingerprint{}, false
	}
	parts := []string{
		strings.TrimSpace(scope.TenantID),
		strings.TrimSpace(scope.ChatID),
		strings.TrimSpace(scope.SenderOpenID),
		hashString(strings.TrimSpace(content)),
	}
	for _, part := range parts {
		if part == "" {
			return feishuMirrorFingerprint{}, false
		}
	}
	return feishuMirrorFingerprint{base: strings.Join(parts, "\x00"), eventAt: eventAt}, true
}

// feishuMessageCreateTimeValue 将飞书毫秒时间戳转为时间值。
func feishuMessageCreateTimeValue(event *larkim.P2MessageReceiveV1) (time.Time, bool) {
	value := feishuMessageCreateTime(event)
	if value == "" {
		return time.Time{}, false
	}
	millis, err := strconv.ParseInt(value, 10, 64)
	if err != nil || millis <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(millis), true
}

// isPossibleGroupMirror 只延迟满足镜像特征的无 thread 群消息。
func isPossibleGroupMirror(scope FeishuSessionScope, content string) bool {
	return isFeishuGroupChat(scope.ChatType) &&
		!hasThreadFields(scope) &&
		strings.TrimSpace(scope.SenderOpenID) != "" &&
		strings.TrimSpace(scope.ChatID) != "" &&
		strings.TrimSpace(content) != ""
}

// withinFeishuMirrorWindow 判断两个事件是否处于同一个短镜像窗口。
func withinFeishuMirrorWindow(left time.Time, right time.Time, window time.Duration) bool {
	if window <= 0 {
		window = feishuMirrorDedupWindow
	}
	delta := left.Sub(right)
	if delta < 0 {
		delta = -delta
	}
	return delta <= window
}
