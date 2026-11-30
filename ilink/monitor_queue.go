package ilink

import (
	"context"
	"sort"
	"strings"
	"time"
)

type queuedWeixinMessage struct {
	message WeixinMessage
	done    chan struct{}
}

type monitorMessageQueue struct {
	ch             chan queuedWeixinMessage
	pendingSenders int
	closed         bool
}

// processUpdateResponse 等待本批消息完成分发后再提交 cursor，避免进程退出时丢失已确认消息。
func (m *Monitor) processUpdateResponse(ctx context.Context, resp *GetUpdatesResponse) bool {
	sortMessagesForDispatch(resp.Msgs)
	done := make([]<-chan struct{}, 0, len(resp.Msgs))
	for _, msg := range resp.Msgs {
		ack, ok := m.enqueueMessageWithAck(ctx, msg)
		if !ok {
			return false
		}
		done = append(done, ack)
	}
	for _, ack := range done {
		select {
		case <-ack:
		case <-ctx.Done():
			return false
		}
	}
	if resp.GetUpdatesBuf != "" {
		m.getUpdatesBuf = resp.GetUpdatesBuf
		m.saveBuf()
	}
	return true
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
	_, _ = m.enqueueQueuedMessage(ctx, msg, nil)
}

func (m *Monitor) enqueueMessageWithAck(ctx context.Context, msg WeixinMessage) (<-chan struct{}, bool) {
	done := make(chan struct{})
	return m.enqueueQueuedMessage(ctx, msg, done)
}

func (m *Monitor) enqueueQueuedMessage(ctx context.Context, msg WeixinMessage, done chan struct{}) (<-chan struct{}, bool) {
	key := firstNonEmptyString(msg.FromUserID, msg.ToUserID)
	m.queuesMu.Lock()
	if m.queues == nil {
		m.queues = make(map[string]*monitorMessageQueue)
	}
	entry := m.queues[key]
	if entry == nil || entry.closed {
		entry = &monitorMessageQueue{ch: make(chan queuedWeixinMessage, 64)}
		m.queues[key] = entry
		go m.runMessageQueue(ctx, key, entry)
	}
	queued := queuedWeixinMessage{message: msg, done: done}
	// 快路径在持锁时入队，保持与 idle queue 删除互斥；队列满时先增加等待计数
	// 再释放全局 map 锁，避免阻塞其他用户队列的同时防止当前队列被空闲淘汰。
	select {
	case entry.ch <- queued:
		m.queuesMu.Unlock()
		return done, true
	default:
		entry.pendingSenders++
		m.queuesMu.Unlock()
	}
	var enqueued bool
	select {
	case entry.ch <- queued:
		enqueued = true
	case <-ctx.Done():
	}
	m.queuesMu.Lock()
	entry.pendingSenders--
	m.queuesMu.Unlock()
	return done, enqueued
}

func (m *Monitor) runMessageQueue(ctx context.Context, key string, entry *monitorMessageQueue) {
	for {
		select {
		case <-ctx.Done():
			m.removeMessageQueue(key, entry)
			return
		case queued := <-entry.ch:
			m.dispatchQueuedMessage(ctx, entry.ch, queued)
			if m.removeIdleMessageQueue(key, entry) {
				return
			}
		}
	}
}

func (m *Monitor) dispatchQueuedMessage(ctx context.Context, queue <-chan queuedWeixinMessage, first queuedWeixinMessage) {
	if m.aggregateWindow <= 0 || isCommandWeixinMessage(first.message) {
		finished := m.dispatchMessage(ctx, first.message)
		completeQueuedMessages([]queuedWeixinMessage{first})
		<-finished
		return
	}
	batch := []queuedWeixinMessage{first}
	timer := time.NewTimer(m.aggregateWindow)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case queued := <-queue:
			if isCommandWeixinMessage(queued.message) {
				m.dispatchQueuedBatch(ctx, batch, &queued)
				return
			}
			batch = append(batch, queued)
		case <-timer.C:
			m.dispatchQueuedBatch(ctx, batch, nil)
			return
		}
	}
}

func (m *Monitor) dispatchQueuedBatch(ctx context.Context, batch []queuedWeixinMessage, command *queuedWeixinMessage) {
	finished := []<-chan struct{}{m.dispatchMessage(ctx, aggregateQueuedMessages(batch))}
	completeQueuedMessages(batch)
	if command != nil {
		finished = append(finished, m.dispatchMessage(ctx, command.message))
		completeQueuedMessages([]queuedWeixinMessage{*command})
	}
	for _, done := range finished {
		<-done
	}
}

func (m *Monitor) dispatchMessage(ctx context.Context, msg WeixinMessage) <-chan struct{} {
	done := make(chan struct{})
	if m.dispatchAsync {
		go func() {
			defer close(done)
			m.handler(ctx, m.client, msg)
		}()
		return done
	}
	m.handler(ctx, m.client, msg)
	close(done)
	return done
}

func aggregateQueuedMessages(batch []queuedWeixinMessage) WeixinMessage {
	messages := make([]WeixinMessage, 0, len(batch))
	for _, queued := range batch {
		messages = append(messages, queued.message)
	}
	return aggregateWeixinMessages(messages)
}

func completeQueuedMessages(batch []queuedWeixinMessage) {
	for _, queued := range batch {
		if queued.done != nil {
			close(queued.done)
		}
	}
}

func (m *Monitor) removeIdleMessageQueue(key string, entry *monitorMessageQueue) bool {
	m.queuesMu.Lock()
	defer m.queuesMu.Unlock()
	if entry == nil || len(entry.ch) != 0 || entry.pendingSenders > 0 || m.queues[key] != entry {
		return false
	}
	entry.closed = true
	delete(m.queues, key)
	return true
}

func (m *Monitor) removeMessageQueue(key string, entry *monitorMessageQueue) {
	m.queuesMu.Lock()
	if entry != nil && m.queues[key] == entry {
		entry.closed = true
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
