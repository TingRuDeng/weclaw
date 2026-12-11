package ilink

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// queuedWeixinMessage 是一条已入队消息。started 在分发开始时关闭，供同批
// “正文 → 命令”建立开始顺序；accept 幂等标记业务接管；after 是控制命令
// 在开始前需要等待的同批前一有效消息开始信号。
type queuedWeixinMessage struct {
	message WeixinMessage
	control bool
	started chan struct{}
	after   <-chan struct{}
	accept  func()
}

// monitorMessageQueue 是单用户的无界待处理队列。普通消息进入 normal 并保持 FIFO，
// /stop 进入 controls 由独立协程调度；normalReady/controlReady 只负责唤醒，
// controlArrived 用于截断正在等待的聚合窗口。
type monitorMessageQueue struct {
	mu             sync.Mutex
	normal         []queuedWeixinMessage
	controls       []queuedWeixinMessage
	processing     int
	pendingSenders int
	closed         bool
	done           chan struct{}
	normalReady    chan struct{}
	controlReady   chan struct{}
	controlArrived chan struct{}
}

func newMonitorMessageQueue() *monitorMessageQueue {
	return &monitorMessageQueue{
		done:           make(chan struct{}),
		normalReady:    make(chan struct{}, 1),
		controlReady:   make(chan struct{}, 1),
		controlArrived: make(chan struct{}, 1),
	}
}

// processUpdateResponse 先按过滤谓词剔除无效消息，再立即推进内存拉取游标并异步入队。
// 它不等待业务接管，避免单个用户的慢媒体下载阻塞下一次 GetUpdates；持久化游标
// 由待提交批次按响应顺序提交。过滤项直接计为已处理，全无效批可立即推进游标。
func (m *Monitor) processUpdateResponse(ctx context.Context, resp *GetUpdatesResponse) error {
	sortMessagesForDispatch(resp.Msgs)
	valid := make([]WeixinMessage, 0, len(resp.Msgs))
	for _, msg := range resp.Msgs {
		if m.acceptsMessage(msg) {
			valid = append(valid, msg)
		}
	}

	batch := &pendingCursorBatch{
		buf:       resp.GetUpdatesBuf,
		remaining: len(valid),
		tracked:   resp.GetUpdatesBuf != "",
	}
	m.stateMu.Lock()
	if batch.tracked {
		m.pendingBatches = append(m.pendingBatches, batch)
		m.fetchBuf = batch.buf
	}
	var commitErr error
	if batch.tracked && batch.remaining == 0 {
		commitErr = m.commitReadyLocked()
	}
	m.stateMu.Unlock()
	if commitErr != nil {
		m.reportCommitError(commitErr)
		return commitErr
	}

	var precedingStarted <-chan struct{}
	for _, msg := range valid {
		queued, ok := m.enqueueQueuedMessage(ctx, msg, batch, precedingStarted)
		if !ok {
			return ctx.Err()
		}
		precedingStarted = queued.started
	}
	return nil
}

func sortMessagesForDispatch(messages []WeixinMessage) {
	sort.SliceStable(messages, func(i, j int) bool {
		left, right := messages[i], messages[j]
		if left.Seq != 0 && right.Seq != 0 && left.Seq != right.Seq {
			return left.Seq < right.Seq
		}
		if left.MessageID != 0 && right.MessageID != 0 && left.MessageID != right.MessageID {
			return left.MessageID < right.MessageID
		}
		return false
	})
}

func (m *Monitor) enqueueMessage(ctx context.Context, msg WeixinMessage) {
	_, _ = m.enqueueQueuedMessage(ctx, msg, nil, nil)
}

// enqueueQueuedMessage 只在 ctx 已取消时失败。追加本身不阻塞；pendingSenders
// 覆盖“已取到队列、尚未追加完成”的窗口，使空闲回收不会删除正在接收消息的队列。
func (m *Monitor) enqueueQueuedMessage(ctx context.Context, msg WeixinMessage, batch *pendingCursorBatch, after <-chan struct{}) (*queuedWeixinMessage, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	queued := m.newQueuedWeixinMessage(msg, batch, after)
	key := firstNonEmptyString(msg.FromUserID, msg.ToUserID)

	m.queuesMu.Lock()
	if m.queues == nil {
		m.queues = make(map[string]*monitorMessageQueue)
	}
	entry := m.queues[key]
	if entry == nil || entry.closed {
		entry = newMonitorMessageQueue()
		m.queues[key] = entry
		go m.runMessageQueue(ctx, key, entry)
		go m.runControlMessageQueue(ctx, key, entry)
	}
	entry.pendingSenders++
	m.queuesMu.Unlock()

	entry.mu.Lock()
	if queued.control {
		entry.controls = append(entry.controls, queued)
	} else {
		entry.normal = append(entry.normal, queued)
	}
	entry.mu.Unlock()

	m.queuesMu.Lock()
	entry.pendingSenders--
	m.queuesMu.Unlock()

	if queued.control {
		signalQueue(entry.controlReady)
		signalQueue(entry.controlArrived)
	} else {
		signalQueue(entry.normalReady)
	}
	return &queued, true
}

func (m *Monitor) newQueuedWeixinMessage(msg WeixinMessage, batch *pendingCursorBatch, after <-chan struct{}) queuedWeixinMessage {
	var once sync.Once
	queued := queuedWeixinMessage{
		message: msg,
		control: isStopWeixinMessage(msg),
		started: make(chan struct{}),
		after:   after,
	}
	queued.accept = func() {
		once.Do(func() {
			if err := m.acceptPendingBatch(batch); err != nil {
				m.reportCommitError(err)
			}
		})
	}
	return queued
}

func signalQueue(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (m *Monitor) runMessageQueue(ctx context.Context, key string, entry *monitorMessageQueue) {
	for {
		if m.removeIdleMessageQueue(key, entry) {
			return
		}
		first, ok := entry.nextNormal(ctx)
		if !ok {
			m.removeMessageQueue(key, entry)
			return
		}
		m.processNormalMessages(ctx, entry, first)
		entry.endProcessing()
	}
}

// processNormalMessages 串行处理同一用户的普通消息。聚合窗口只合并有效普通消息，
// 遇到命令或控制命令到达时先截断窗口；每条普通消息的分发返回后才继续下一条。
func (m *Monitor) processNormalMessages(ctx context.Context, entry *monitorMessageQueue, first queuedWeixinMessage) {
	if m.aggregateWindow <= 0 || isCommandWeixinMessage(first.message) || entry.hasControl() {
		finished := m.dispatchQueuedBatch(ctx, []queuedWeixinMessage{first})
		waitDispatchFinished(ctx, entry, finished)
		return
	}

	batch := []queuedWeixinMessage{first}
	timer := time.NewTimer(m.aggregateWindow)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-entry.done:
			return
		case <-entry.controlArrived:
			// /stop 到达时先截断聚合窗口，保证其前正文已经开始分发。
			finished := m.dispatchQueuedBatch(ctx, batch)
			waitDispatchFinished(ctx, entry, finished)
			return
		case <-entry.normalReady:
			next, ok := entry.popNormal()
			if !ok {
				continue
			}
			if isCommandWeixinMessage(next.message) {
				batchFinished := m.dispatchQueuedBatch(ctx, batch)
				// 同批正文后的普通命令必须等正文进入 handler 后再启动；跨批命令也等待
				// 当前批最后一个 started，避免命令 goroutine 抢先执行。
				after := next.after
				if after == nil && len(batch) > 0 {
					after = batch[len(batch)-1].started
				}
				if !waitQueuedStarted(ctx, entry, after) {
					return
				}
				commandFinished := m.dispatchQueuedBatch(ctx, []queuedWeixinMessage{next})
				waitDispatchFinished(ctx, entry, batchFinished)
				waitDispatchFinished(ctx, entry, commandFinished)
				return
			}
			batch = append(batch, next)
		case <-timer.C:
			finished := m.dispatchQueuedBatch(ctx, batch)
			waitDispatchFinished(ctx, entry, finished)
			return
		}
	}
}

// dispatchQueuedBatch 在分发开始时关闭全部 started 信号，并在 handler 调用 accept
// 时接管整批消息。finished 只在 handler 返回后关闭，用于普通消息串行与临时附件生命周期。
func (m *Monitor) dispatchQueuedBatch(ctx context.Context, batch []queuedWeixinMessage) <-chan struct{} {
	msg := aggregateQueuedMessages(batch)
	finished := make(chan struct{})
	dispatch := func() {
		defer close(finished)
		for _, queued := range batch {
			close(queued.started)
		}
		m.handler(ctx, m.client, msg, func() {
			for _, queued := range batch {
				queued.accept()
			}
		})
	}
	if m.dispatchAsync {
		go dispatch()
		return finished
	}
	dispatch()
	return finished
}

func waitDispatchFinished(ctx context.Context, entry *monitorMessageQueue, finished <-chan struct{}) {
	select {
	case <-finished:
	case <-ctx.Done():
	case <-entry.done:
	}
}

// waitQueuedStarted 等待前序消息进入 handler；started 为 nil 表示没有前序依赖。
func waitQueuedStarted(ctx context.Context, entry *monitorMessageQueue, started <-chan struct{}) bool {
	if started == nil {
		return true
	}
	select {
	case <-started:
		return true
	case <-ctx.Done():
		return false
	case <-entry.done:
		return false
	}
}

// runControlMessageQueue 独立调度 /stop。它不等待同一用户前面的普通消息完成，
// 只在 after 指定的同批前一有效消息开始后才调用 handler，从而保留同批因果顺序。
func (m *Monitor) runControlMessageQueue(ctx context.Context, key string, entry *monitorMessageQueue) {
	for {
		if m.removeIdleMessageQueue(key, entry) {
			return
		}
		item, ok := entry.nextControl(ctx)
		if !ok {
			m.removeMessageQueue(key, entry)
			return
		}
		m.dispatchControlMessage(ctx, entry, item)
		entry.endProcessing()
	}
}

func (m *Monitor) dispatchControlMessage(ctx context.Context, entry *monitorMessageQueue, item queuedWeixinMessage) {
	if item.after != nil {
		select {
		case <-item.after:
		case <-ctx.Done():
			return
		case <-entry.done:
			return
		}
	}
	finished := m.dispatchQueuedBatch(ctx, []queuedWeixinMessage{item})
	waitDispatchFinished(ctx, entry, finished)
}

func (entry *monitorMessageQueue) nextNormal(ctx context.Context) (queuedWeixinMessage, bool) {
	for {
		entry.mu.Lock()
		if len(entry.normal) > 0 {
			queued := entry.normal[0]
			entry.normal = entry.normal[1:]
			entry.processing++
			more := len(entry.normal) > 0
			entry.mu.Unlock()
			if more {
				signalQueue(entry.normalReady)
			}
			return queued, true
		}
		entry.mu.Unlock()
		select {
		case <-ctx.Done():
			return queuedWeixinMessage{}, false
		case <-entry.done:
			return queuedWeixinMessage{}, false
		case <-entry.normalReady:
		}
	}
}

func (entry *monitorMessageQueue) nextControl(ctx context.Context) (queuedWeixinMessage, bool) {
	for {
		entry.mu.Lock()
		if len(entry.controls) > 0 {
			queued := entry.controls[0]
			entry.controls = entry.controls[1:]
			entry.processing++
			more := len(entry.controls) > 0
			entry.mu.Unlock()
			if more {
				signalQueue(entry.controlReady)
			}
			return queued, true
		}
		entry.mu.Unlock()
		select {
		case <-ctx.Done():
			return queuedWeixinMessage{}, false
		case <-entry.done:
			return queuedWeixinMessage{}, false
		case <-entry.controlReady:
		}
	}
}

func (entry *monitorMessageQueue) popNormal() (queuedWeixinMessage, bool) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if len(entry.normal) == 0 {
		return queuedWeixinMessage{}, false
	}
	queued := entry.normal[0]
	entry.normal = entry.normal[1:]
	if len(entry.normal) > 0 {
		signalQueue(entry.normalReady)
	}
	return queued, true
}

func (entry *monitorMessageQueue) hasControl() bool {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return len(entry.controls) > 0
}

func (entry *monitorMessageQueue) endProcessing() {
	entry.mu.Lock()
	entry.processing--
	entry.mu.Unlock()
}

func (m *Monitor) removeIdleMessageQueue(key string, entry *monitorMessageQueue) bool {
	m.queuesMu.Lock()
	defer m.queuesMu.Unlock()
	if entry == nil || entry.closed || entry.pendingSenders > 0 || m.queues[key] != entry {
		return false
	}
	entry.mu.Lock()
	idle := len(entry.normal) == 0 && len(entry.controls) == 0 && entry.processing == 0
	entry.mu.Unlock()
	if !idle {
		return false
	}
	entry.closed = true
	close(entry.done)
	delete(m.queues, key)
	return true
}

func (m *Monitor) removeMessageQueue(key string, entry *monitorMessageQueue) {
	m.queuesMu.Lock()
	if entry != nil && m.queues[key] == entry {
		entry.closed = true
		close(entry.done)
		delete(m.queues, key)
	}
	m.queuesMu.Unlock()
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return "unknown"
}

func (m *Monitor) SetAggregationWindow(window time.Duration) { m.aggregateWindow = window }

func isCommandWeixinMessage(msg WeixinMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(weixinMessageText(msg)), "/")
}

// isStopWeixinMessage 只识别独立 /stop 命令；/guide、/cancel 等依赖前条消息
// 进入普通 FIFO，这里不做旁路。
func isStopWeixinMessage(msg WeixinMessage) bool {
	return strings.TrimSpace(weixinMessageText(msg)) == "/stop"
}

func aggregateQueuedMessages(batch []queuedWeixinMessage) WeixinMessage {
	messages := make([]WeixinMessage, 0, len(batch))
	for _, queued := range batch {
		messages = append(messages, queued.message)
	}
	return aggregateWeixinMessages(messages)
}

func aggregateWeixinMessages(messages []WeixinMessage) WeixinMessage {
	if len(messages) == 0 {
		return WeixinMessage{}
	}
	if len(messages) == 1 {
		return messages[0]
	}
	result := messages[len(messages)-1]
	texts := make([]string, 0, len(messages))
	items := make([]MessageItem, 0, len(result.ItemList)+1)
	for _, msg := range messages {
		appendAggregatedMessage(&texts, &items, msg)
	}
	if len(texts) > 0 {
		textItem := MessageItem{Type: ItemTypeText, TextItem: &TextItem{Text: strings.Join(texts, "\n")}}
		items = append([]MessageItem{textItem}, items...)
	}
	result.ItemList = items
	result.ClientID = ""
	return result
}

func appendAggregatedMessage(texts *[]string, items *[]MessageItem, msg WeixinMessage) {
	for _, item := range msg.ItemList {
		switch {
		case item.Type == ItemTypeText && item.TextItem != nil:
			if text := strings.TrimSpace(item.TextItem.Text); text != "" {
				*texts = append(*texts, text)
			}
		case item.Type == ItemTypeVoice && item.VoiceItem != nil && strings.TrimSpace(item.VoiceItem.Text) != "":
			*texts = append(*texts, strings.TrimSpace(item.VoiceItem.Text))
			*items = append(*items, item)
		default:
			*items = append(*items, item)
		}
	}
}

func weixinMessageText(msg WeixinMessage) string {
	for _, item := range msg.ItemList {
		if item.Type == ItemTypeText && item.TextItem != nil {
			return item.TextItem.Text
		}
	}
	for _, item := range msg.ItemList {
		if item.Type == ItemTypeVoice && item.VoiceItem != nil {
			return item.VoiceItem.Text
		}
	}
	return ""
}
