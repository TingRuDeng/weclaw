package messaging

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/TingRuDeng/weclaw/platform"
)

type antigravityTurnKey struct {
	fileID string
	offset int64
}

type antigravityObserver struct {
	h                  *Handler
	key                string
	generation         uint64
	accountID          string
	routeUserID        string
	authorizedIdentity string
	deliveryRoute      platform.DeliveryRoute
	fallbackReply      platform.Replier
	conversationID     string
	projectName        string
	title              string
	ctx                context.Context
	cancelFn           context.CancelFunc
	done               chan struct{}

	deliveryMu  sync.RWMutex
	mu          sync.Mutex
	stream      platform.Stream
	delivered   map[antigravityTurnKey]bool
	deliveredMu sync.Mutex
}

func newAntigravityObserver(
	h *Handler,
	key string,
	generation uint64,
	accountID, routeUserID, authorizedIdentity string,
	deliveryRoute platform.DeliveryRoute,
	fallbackReply platform.Replier,
	conversationID, projectName, title string,
) *antigravityObserver {
	ctx, cancel := context.WithCancel(context.Background())
	return &antigravityObserver{
		h: h, key: key, generation: generation, accountID: accountID, routeUserID: routeUserID,
		authorizedIdentity: authorizedIdentity, deliveryRoute: deliveryRoute, fallbackReply: fallbackReply,
		conversationID: conversationID, projectName: projectName, title: title,
		ctx: ctx, cancelFn: cancel, done: make(chan struct{}), delivered: make(map[antigravityTurnKey]bool),
	}
}

func (o *antigravityObserver) cancel() {
	if o == nil {
		return
	}
	o.cancelFn()
}

func (o *antigravityObserver) closed() bool {
	if o == nil {
		return true
	}
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

func (o *antigravityObserver) active() bool {
	o.h.antigravityMu.Lock()
	defer o.h.antigravityMu.Unlock()
	binding := o.h.antigravityBindings[o.key]
	return binding != nil && binding.generation == o.generation && binding.observer == o
}

func (o *antigravityObserver) hasOpenStream() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stream != nil
}

func (o *antigravityObserver) run(baseline antigravity.Baseline, initialRunState string) {
	defer close(o.done)
	defer o.detachStream()
	client, ok := o.h.antigravityClientSnapshot()
	if !ok || client == nil {
		return
	}
	cursorFileID, cursorOffset := baseline.FileID, baseline.Offset
	turnFileID, turnStart := baseline.FileID, baseline.Offset
	hadBlockingTasks := hasBlockingAntigravityTasks(baseline.ActiveTasks)
	awaitingWakeup := false
	var progress []string
	replyText := ""
	activity := false
	cancelling := false
	lastError := ""
	// initialPlaceholder marks a card opened only to acknowledge a binding in
	// progress. It has not rendered a real event of the current turn yet.
	initialPlaceholder := false
	applyEvents := func(events []antigravity.Event, eventFileID string) {
		for _, event := range events {
			if event.Kind != antigravity.EventTurnInput {
				initialPlaceholder = false
			}
			switch event.Kind {
			case antigravity.EventTurnInput:
				if initialPlaceholder {
					// The placeholder belongs to the turn this input starts, so
					// reuse it instead of reporting an unconfirmed prior turn.
					initialPlaceholder = false
				} else if activity {
					if strings.TrimSpace(replyText) != "" && !cancelling && (turnFileID != eventFileID || turnStart != event.Offset) {
						o.deliverTurnWithFile(replyText, turnFileID, turnStart)
					} else if turnFileID != eventFileID || turnStart != event.Offset {
						if !cancelling && lastError != "" {
							o.finishUnconfirmed("本轮未获得回复，Antigravity 错误：" + lastError)
						} else {
							o.finishUnconfirmed("桌面端开始了新一轮，上一轮结果未确认。")
						}
					}
				} else if o.hasOpenStream() {
					o.finishUnconfirmed("桌面端开始了新一轮，上一轮结果未确认。")
				}
				turnFileID = eventFileID
				turnStart = event.Offset
				progress = nil
				replyText = ""
				activity = false
				cancelling = false
				awaitingWakeup = false
				lastError = ""
			case antigravity.EventProgress:
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = ""
				progress = appendAntigravityProgress(progress, event.Text)
			case antigravity.EventFocus:
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = ""
				if strings.TrimSpace(event.Focus) != "" {
					progress = appendAntigravityProgress(progress, "聚焦："+event.Focus)
				}
			case antigravity.EventTool:
				// 工具名属于底层实现细节，不进入飞书进度卡片；
				// 这里只把本轮标记为活跃，保证纯工具轮次仍能投递最终回复。
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = ""
			case antigravity.EventAwaitDesktop:
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = ""
				progress = appendAntigravityProgress(progress, "等待桌面端回答，请回到 Antigravity 或官方 Remote Control 处理。")
			case antigravity.EventError:
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = strings.TrimSpace(event.Text)
			case antigravity.EventReply:
				if !activity && turnFileID == "" {
					turnFileID = eventFileID
				}
				activity = true
				lastError = ""
				replyText = event.Text
			}
		}
	}
	// syncActiveTasks folds one observe result into the blocking-task state and
	// reports whether idle is still explained by an unfinished background task.
	syncActiveTasks := func(result antigravity.ObserveResult) bool {
		blockingNow := hasBlockingAntigravityTasks(result.ActiveTasks)
		if blockingNow {
			hadBlockingTasks = true
			awaitingWakeup = false
			return true
		}
		if hadBlockingTasks {
			hadBlockingTasks = false
			if activity && strings.TrimSpace(replyText) == "" && !cancelling {
				awaitingWakeup = true
			}
		}
		return false
	}
	// Replay the unfinished turn captured at bind time before the first poll so
	// the user immediately sees where the desktop already is. Empty /ag new
	// baselines stay untouched and open their card on the first real event.
	existingBinding := baseline.FileID != "" || baseline.HasHistory ||
		len(baseline.PendingEvents) > 0 || hadBlockingTasks
	if antigravity.IsConversationActive(initialRunState, baseline.ActiveTasks) && existingBinding {
		if len(baseline.PendingEvents) > 0 {
			if baseline.FileID != "" {
				turnStart = baseline.CurrentTurnStart
			}
			applyEvents(baseline.PendingEvents, baseline.FileID)
			if hadBlockingTasks && strings.TrimSpace(replyText) != "" {
				progress = appendAntigravityProgress(progress, replyText)
				replyText = ""
				activity = true
			}
		}
		switch {
		case strings.TrimSpace(initialRunState) == "RUN_STATE_CANCELLING":
			// Without replayed progress the cancelling card is only an
			// acknowledgement placeholder, so the next turn may reuse it.
			initialPlaceholder = !activity
			cancelling = true
			activity = true
			o.updateStream("桌面端正在取消本轮…")
		case len(progress) > 0:
			o.updateStream(antigravityProgressText(progress))
		case hadBlockingTasks:
			initialPlaceholder = !activity
			activity = true
			o.updateStream("桌面端正在等待后台任务完成，等待后续进度…")
		case strings.TrimSpace(initialRunState) == "RUN_STATE_RUNNING" && !activity:
			activity = true
			initialPlaceholder = true
			o.updateStream("桌面端正在运行，等待后续进度…")
		}
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-timer.C:
		}
		if !o.active() {
			return
		}
		ctx, cancel := context.WithTimeout(o.ctx, 4*time.Second)
		result, err := client.Observe(ctx, o.conversationID, cursorFileID, cursorOffset)
		cancel()
		if err != nil {
			if !o.active() {
				return
			}
			timer.Reset(antigravityObserveIdle)
			continue
		}
		if result.Discontinuous {
			// A placeholder has no real turn data to settle; let the events
			// that follow the reset decide the card's outcome.
			if !initialPlaceholder {
				o.finishUnconfirmed("会话日志已重置，本轮结果未确认。")
			}
			cursorFileID, cursorOffset = result.NextFileID, result.NextOffset
			turnFileID, turnStart = result.NextFileID, 0
			progress = nil
			replyText = ""
			activity = false
			cancelling = false
			hadBlockingTasks = false
			awaitingWakeup = false
			lastError = ""
			if len(result.Events) == 0 {
				turnStart = cursorOffset
				syncActiveTasks(result)
				timer.Reset(antigravityObserveIdle)
				continue
			}
		}
		applyEvents(result.Events, result.NextFileID)
		if len(result.Events) > 0 && activity {
			o.updateStream(antigravityProgressText(progress))
		}
		cursorFileID, cursorOffset = result.NextFileID, result.NextOffset
		blockingNow := syncActiveTasks(result)
		switch strings.TrimSpace(result.Conversation.RunState) {
		case "RUN_STATE_CANCELLING":
			cancelling = true
			o.updateStream("桌面端正在取消本轮…")
			timer.Reset(antigravityObserveRunning)
		case "RUN_STATE_RUNNING":
			timer.Reset(antigravityObserveRunning)
		default:
			if blockingNow {
				// An idle conversation with an unfinished background task must
				// keep the turn open and fold any stray reply into progress.
				if strings.TrimSpace(replyText) != "" {
					progress = appendAntigravityProgress(progress, replyText)
					replyText = ""
					activity = true
					o.updateStream(antigravityProgressText(progress))
				}
				timer.Reset(antigravityObserveRunning)
				continue
			}
			if activity {
				// One tail read confirms the final reply belongs to this turn.
				callCtx, tailCancel := context.WithTimeout(o.ctx, 3*time.Second)
				extra, extraErr := client.Observe(callCtx, o.conversationID, cursorFileID, cursorOffset)
				tailCancel()
				if extraErr != nil {
					if !o.active() {
						return
					}
					timer.Reset(antigravityObserveIdle)
					continue
				}
				if extra.Discontinuous {
					if !initialPlaceholder {
						o.finishUnconfirmed("会话日志已重置，本轮结果未确认。")
					}
					cursorFileID, cursorOffset = extra.NextFileID, extra.NextOffset
					turnFileID, turnStart = extra.NextFileID, 0
					progress = nil
					replyText = ""
					activity = false
					cancelling = false
					hadBlockingTasks = false
					awaitingWakeup = false
					lastError = ""
					if len(extra.Events) > 0 {
						applyEvents(extra.Events, extra.NextFileID)
					}
				} else {
					applyEvents(extra.Events, extra.NextFileID)
					cursorFileID, cursorOffset = extra.NextFileID, extra.NextOffset
				}
				blockingNow = syncActiveTasks(extra)
				extraState := strings.TrimSpace(extra.Conversation.RunState)
				if extraState == "RUN_STATE_CANCELLING" {
					awaitingWakeup = false
					cancelling = true
					o.updateStream("桌面端正在取消本轮…")
					timer.Reset(antigravityObserveRunning)
					continue
				}
				if extraState == "RUN_STATE_RUNNING" {
					awaitingWakeup = false
					if activity {
						o.updateStream(antigravityProgressText(progress))
					}
					timer.Reset(antigravityObserveRunning)
					continue
				}
				if blockingNow {
					if strings.TrimSpace(replyText) != "" {
						progress = appendAntigravityProgress(progress, replyText)
						replyText = ""
						activity = true
						o.updateStream(antigravityProgressText(progress))
					}
					timer.Reset(antigravityObserveRunning)
					continue
				}
				if activity {
					if strings.TrimSpace(replyText) != "" && !cancelling {
						o.deliverTurnWithFile(replyText, turnFileID, turnStart)
					} else if !cancelling && awaitingWakeup {
						// Give Antigravity one short passive-wakeup window
						// before settling the turn as unconfirmed.
						awaitingWakeup = false
						timer.Reset(1500 * time.Millisecond)
						continue
					} else if !cancelling && lastError != "" {
						o.finishUnconfirmed("本轮未获得回复，Antigravity 错误：" + lastError)
					} else {
						o.finishUnconfirmed("会话已空闲，本轮结果未确认。")
					}
					progress = nil
					replyText = ""
					activity = false
					cancelling = false
					awaitingWakeup = false
					lastError = ""
				}
				turnFileID = cursorFileID
				turnStart = cursorOffset
			}
			timer.Reset(antigravityObserveIdle)
		}
	}
}

func (o *antigravityObserver) writeContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(o.ctx, timeout)
}

func (o *antigravityObserver) updateStream(content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	o.deliveryMu.RLock()
	defer o.deliveryMu.RUnlock()
	if o.ctx.Err() != nil {
		return
	}
	o.mu.Lock()
	stream := o.stream
	o.mu.Unlock()
	if stream != nil {
		if _, ok := o.h.antigravityDelivery(o); !ok {
			return
		}
		ctx, cancel := o.writeContext(5 * time.Second)
		defer cancel()
		if err := stream.Update(ctx, content); err != nil {
			log.Printf("[handler] failed to update antigravity progress card: %v", err)
		}
		return
	}
	reply, ok := o.h.antigravityDelivery(o)
	if !ok {
		return
	}
	ctx, cancel := o.writeContext(5 * time.Second)
	opened, err := reply.OpenStream(ctx, platform.StreamOptions{
		Title: antigravityProgressTitle(o.projectName, o.title), InitialContent: content,
	})
	cancel()
	if err != nil {
		log.Printf("[handler] failed to open antigravity progress card: %v", err)
		return
	}
	if o.ctx.Err() != nil {
		detachAntigravityStream(opened)
		return
	}
	if _, ok := o.h.antigravityDelivery(o); !ok {
		detachAntigravityStream(opened)
		return
	}
	o.mu.Lock()
	if o.stream != nil {
		o.mu.Unlock()
		detachAntigravityStream(opened)
		return
	}
	o.stream = opened
	o.mu.Unlock()
}

func (o *antigravityObserver) deliverTurn(text string, turnStart int64) {
	o.deliverTurnWithFile(text, "", turnStart)
}

func (o *antigravityObserver) deliverTurnWithFile(text string, turnFileID string, turnStart int64) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	turnKey := antigravityTurnKey{fileID: turnFileID, offset: turnStart}
	o.deliveredMu.Lock()
	if o.delivered[turnKey] {
		o.deliveredMu.Unlock()
		return
	}
	o.delivered[turnKey] = true
	o.deliveredMu.Unlock()
	o.deliveryMu.RLock()
	defer o.deliveryMu.RUnlock()
	if o.ctx.Err() != nil {
		return
	}
	reply, ok := o.h.antigravityDelivery(o)
	if !ok {
		return
	}
	o.mu.Lock()
	stream := o.stream
	o.stream = nil
	o.mu.Unlock()
	if stream != nil {
		ctx, cancel := o.writeContext(5 * time.Second)
		if err := stream.Complete(ctx, "本轮已完成"); err != nil {
			log.Printf("[handler] failed to complete antigravity progress card: %v", err)
		}
		cancel()
		if o.ctx.Err() != nil {
			return
		}
		// 收敛旧卡后重新取最新回复器，避免使用较早取得的 reply。
		reply, ok = o.h.antigravityDelivery(o)
		if !ok {
			return
		}
	}
	title := antigravityProgressTitle(o.projectName, o.title)
	deliveryKey := fmt.Sprintf("antigravity:%s:%s:%s:%d", o.accountID, o.routeUserID, o.conversationID, turnStart)
	if strings.TrimSpace(turnFileID) != "" {
		deliveryKey = fmt.Sprintf("%s:%s", deliveryKey, strings.TrimSpace(turnFileID))
	}
	if idempotent, supported := optionalIdempotentResultReplier(reply); supported {
		ctx, cancel := o.writeContext(10 * time.Second)
		defer cancel()
		err := idempotent.SendResultIdempotent(ctx, platform.TerminalResult{
			Title: title, Text: text, State: platform.StreamTerminalCompleted,
		}, deliveryKey)
		if err != nil {
			log.Printf("[handler] failed to deliver antigravity result: %v", err)
		}
		return
	}
	ctx, cancel := o.writeContext(10 * time.Second)
	defer cancel()
	if err := reply.SendText(ctx, text); err != nil {
		log.Printf("[handler] failed to deliver antigravity result: %v", err)
	}
}

func (o *antigravityObserver) finishUnconfirmed(notice string) {
	o.deliveryMu.RLock()
	defer o.deliveryMu.RUnlock()
	if o.ctx.Err() != nil {
		return
	}
	reply, ok := o.h.antigravityDelivery(o)
	if !ok {
		return
	}
	o.mu.Lock()
	stream := o.stream
	o.stream = nil
	o.mu.Unlock()
	ctx, cancel := o.writeContext(5 * time.Second)
	defer cancel()
	if stream != nil {
		if err := stream.Fail(ctx, notice); err != nil {
			log.Printf("[handler] failed to fail antigravity progress card: %v", err)
		}
		return
	}
	_ = reply.SendText(ctx, notice)
}

func detachAntigravityStream(stream platform.Stream) {
	if stream == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), antigravityDetachTimeout)
	defer cancel()
	if detachable, ok := stream.(platform.DetachableStream); ok {
		_ = detachable.Detach(ctx, "此窗口已停止跟踪 Antigravity 会话")
		return
	}
	if supersedable, ok := stream.(platform.SupersedableStream); ok {
		_ = supersedable.Supersede(ctx, "此窗口已停止跟踪 Antigravity 会话")
	}
}

func (o *antigravityObserver) detachStream() {
	o.mu.Lock()
	stream := o.stream
	o.stream = nil
	o.mu.Unlock()
	detachAntigravityStream(stream)
}

func appendAntigravityProgress(lines []string, text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return lines
	}
	if len(lines) > 0 && lines[len(lines)-1] == text {
		return lines
	}
	lines = append(lines, text)
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	return lines
}

func antigravityProgressText(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n\n")
}

// handleAntigravityMessage forwards one plain text message to the bound
// conversation. Any failure consumes the message; it never falls back to the
// default Agent.
func (h *Handler) handleAntigravityMessage(runtime platformMessageRuntime) {
	binding, ok := h.antigravityBindingSnapshot(runtime.msg.AccountID, runtime.routeUserID)
	if !ok {
		return
	}
	client, ok := h.antigravityClientSnapshot()
	if !ok || client == nil {
		runtime.sendText("Antigravity Sidecar 未连接，消息未发送。")
		return
	}
	unlock, lockErr := h.lockAntigravityConversation(runtime.ctx, binding.conversationID)
	if lockErr != nil {
		runtime.sendText("Antigravity 桌面端正在运行，请等本轮结束后重新发送。")
		return
	}
	reply := func() string {
		defer unlock()
		conversation, baseline, err := client.GetConversation(runtime.ctx, binding.conversationID)
		if err != nil {
			return "Antigravity 会话不可用，消息未发送：" + err.Error()
		}
		switch strings.TrimSpace(conversation.RunState) {
		case "RUN_STATE_RUNNING":
			return "Antigravity 桌面端正在运行，请等本轮结束后重新发送。"
		case "RUN_STATE_CANCELLING":
			return "Antigravity 桌面端正在取消本轮，请稍后重新发送。"
		}
		if !baseline.HasHistory {
			return "Antigravity 会话还没有历史轮次，请先在桌面端发送首句，或使用 /ag new。"
		}
		current, ok := h.antigravityBindingSnapshot(runtime.msg.AccountID, runtime.routeUserID)
		if !ok || current.generation != binding.generation {
			return "Antigravity 窗口绑定已变化，消息未发送。"
		}
		if err := client.SendMessage(runtime.ctx, binding.conversationID, antigravityFeishuPrefix+runtime.text); err != nil {
			return "提交结果待核对：消息可能未送达 Antigravity。请先在桌面端确认本轮是否收到消息，WeClaw 不会自动重发。"
		}
		return "已提交到 Antigravity，正在同步本轮进展。"
	}()
	runtime.sendText(reply)
}
