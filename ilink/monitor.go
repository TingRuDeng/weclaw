package ilink

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

const (
	maxConsecutiveFailures = 5
	sessionExpiredBackoff  = 5 * time.Second
	fatalSessionBackoff    = 60 * time.Second
	errCodeSessionExpired  = -14
)

var steppedBackoffs = []time.Duration{
	3 * time.Second,
	5 * time.Second,
	10 * time.Second,
	20 * time.Second,
	30 * time.Second,
}

// MessageHandler 处理一条已入队消息。accept 标记业务已经接管该消息并允许提交
// 持久化游标；handler 返回标记该消息生命周期结束，同一用户的后续普通消息在返回后才继续。
type MessageHandler func(ctx context.Context, client *Client, msg WeixinMessage, accept func())

// pendingCursorBatch 表示一次 GetUpdates 响应产生的待提交游标。
// remaining 是尚未被业务接管的有效消息数；只有连续前缀批次全部归零后才落盘。
type pendingCursorBatch struct {
	buf       string
	remaining int
	tracked   bool
}

// Monitor manages the long-poll loop for receiving messages.
type Monitor struct {
	client        *Client
	handler       MessageHandler
	getUpdates    func(ctx context.Context, buf string) (*GetUpdatesResponse, error)
	filterMu      sync.RWMutex
	messageFilter func(WeixinMessage) bool

	// stateMu 保护拉取游标、持久化游标和待提交批次；提交写者按批次顺序做原子落盘。
	stateMu        sync.Mutex
	fetchBuf       string
	committedBuf   string
	pendingBatches []*pendingCursorBatch
	commitErr      error
	persistHook    func(buf string) error

	bufPath         string
	failures        int
	activityMu      sync.RWMutex
	lastActivity    time.Time
	queuesMu        sync.Mutex
	queues          map[string]*monitorMessageQueue
	aggregateWindow time.Duration
	dispatchAsync   bool
	runMu           sync.Mutex
	runCancel       context.CancelFunc
}

// NewMonitor creates a new long-poll monitor.
func NewMonitor(client *Client, handler MessageHandler) (*Monitor, error) {
	if client == nil || NormalizeAccountID(client.BotID()) == "" {
		return nil, fmt.Errorf("create monitor: empty bot id")
	}
	home, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	accountID := NormalizeAccountID(client.BotID())
	bufPath := filepath.Join(home, "accounts", accountID+".sync.json")

	m := &Monitor{
		client:        client,
		handler:       handler,
		bufPath:       bufPath,
		lastActivity:  time.Now(),
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
	}
	m.loadBuf()
	return m, nil
}

// SetMessageFilter 设置入队前的消息过滤谓词。返回 false 的消息不进入聚合或分发，
// 直接计为已处理；谓词只影响后续响应，调用方在 Run 开始前设置。
func (m *Monitor) SetMessageFilter(filter func(WeixinMessage) bool) {
	m.filterMu.Lock()
	m.messageFilter = filter
	m.filterMu.Unlock()
}

func (m *Monitor) acceptsMessage(msg WeixinMessage) bool {
	m.filterMu.RLock()
	filter := m.messageFilter
	m.filterMu.RUnlock()
	return filter == nil || filter(msg)
}

// Run starts the long-poll loop. It blocks until ctx is cancelled.
// Automatically recovers from errors with exponential backoff.
func (m *Monitor) Run(ctx context.Context) error {
	log.Println("[monitor] starting long-poll loop")

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.runMu.Lock()
	m.runCancel = cancel
	m.runMu.Unlock()
	defer func() {
		m.runMu.Lock()
		m.runCancel = nil
		m.runMu.Unlock()
	}()

	for {
		if runCtx.Err() != nil {
			return m.finishRun(ctx)
		}

		resp, err := m.fetchUpdates(runCtx, m.fetchCursor())
		if err != nil {
			if runCtx.Err() != nil {
				return m.finishRun(ctx)
			}
			backoff := m.recordFailureBackoff()
			log.Printf("[monitor] GetUpdates error (%d/%d, backoff=%s): %v",
				m.failures, maxConsecutiveFailures, backoff, err)
			if err := waitForRetry(runCtx, backoff); err != nil {
				return m.finishRun(ctx)
			}
			continue
		}

		// Session expired — reset sync buf and reconnect silently
		if resp.ErrCode == errCodeSessionExpired {
			backoff := m.recoverExpiredSession()
			if err := waitForRetry(runCtx, backoff); err != nil {
				return m.finishRun(ctx)
			}
			continue
		}

		// Other server errors
		if resp.Ret != 0 || resp.ErrCode != 0 {
			backoff := m.recordFailureBackoff()
			log.Printf("[monitor] server error (%d/%d, backoff=%s): ret=%d errcode=%d errmsg=%s",
				m.failures, maxConsecutiveFailures, backoff, resp.Ret, resp.ErrCode, resp.ErrMsg)
			if err := waitForRetry(runCtx, backoff); err != nil {
				return m.finishRun(ctx)
			}
			continue
		}

		// 只有业务成功响应才刷新健康活动时间并清空连续失败计数。
		m.failures = 0
		m.setLastActivity(time.Now())

		if err := m.processUpdateResponse(runCtx, resp); err != nil {
			if runCtx.Err() != nil {
				return m.finishRun(ctx)
			}
			return err
		}
	}
}

func (m *Monitor) fetchUpdates(ctx context.Context, buf string) (*GetUpdatesResponse, error) {
	if m.getUpdates != nil {
		return m.getUpdates(ctx, buf)
	}
	if m.client == nil {
		return nil, fmt.Errorf("monitor has no client")
	}
	return m.client.GetUpdates(ctx, buf)
}

// finishRun 优先返回提交失败，其次返回调用方取消原因；提交失败会主动取消 runCtx
// 以打断阻塞中的长轮询，让 Run 能把落盘错误交还给上层。
func (m *Monitor) finishRun(parent context.Context) error {
	if err := m.commitError(); err != nil {
		return err
	}
	if parent != nil && parent.Err() != nil {
		return parent.Err()
	}
	return context.Canceled
}

func (m *Monitor) fetchCursor() string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.fetchBuf
}

func (m *Monitor) committedCursor() string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.committedBuf
}

func (m *Monitor) commitError() error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.commitErr
}

// reportCommitError 记录首个提交失败并取消当前 Run，避免游标持久化失败被静默忽略。
func (m *Monitor) reportCommitError(err error) {
	if err == nil {
		return
	}
	m.stateMu.Lock()
	if m.commitErr != nil {
		m.stateMu.Unlock()
		return
	}
	m.commitErr = err
	m.stateMu.Unlock()
	log.Printf("[monitor] failed to commit sync buf: %v", err)

	m.runMu.Lock()
	cancel := m.runCancel
	m.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Monitor) recordFailureBackoff() time.Duration {
	m.failures++
	if m.failures == maxConsecutiveFailures {
		log.Printf("[monitor] WARNING: %d consecutive failures. If this persists, run `weclaw wechat login` to re-authenticate.", maxConsecutiveFailures)
	}
	return m.calcBackoff()
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// recoverExpiredSession 根据清空前的拉取游标选择恢复退避，并持久化游标重置。
// 待提交批次随服务端会话一起丢弃；落盘失败按提交失败处理。
func (m *Monitor) recoverExpiredSession() time.Duration {
	m.stateMu.Lock()
	recoverable := m.fetchBuf != ""
	var saveErr error
	if recoverable {
		m.fetchBuf = ""
		m.committedBuf = ""
		m.pendingBatches = nil
		saveErr = m.persistCommittedLocked("")
	}
	m.stateMu.Unlock()

	if !recoverable {
		log.Printf("[monitor] WARNING: WeChat session expired and cannot be auto-recovered. Run `weclaw wechat login` to re-authenticate.")
		return fatalSessionBackoff
	}
	log.Printf("[monitor] session expired, resetting sync buf")
	if saveErr != nil {
		m.reportCommitError(fmt.Errorf("reset sync buf: %w", saveErr))
	}
	return sessionExpiredBackoff
}

// LastActivity 返回最近一次成功 GetUpdates 的时间，用于外部看门狗判断长轮询是否卡住。
func (m *Monitor) LastActivity() time.Time {
	m.activityMu.RLock()
	defer m.activityMu.RUnlock()
	return m.lastActivity
}

func (m *Monitor) setLastActivity(t time.Time) {
	m.activityMu.Lock()
	m.lastActivity = t
	m.activityMu.Unlock()
}

// calcBackoff 返回固定阶梯退避，避免指数退避在微信短暂抖动时过慢恢复。
func (m *Monitor) calcBackoff() time.Duration {
	index := m.failures - 1
	if index < 0 {
		index = 0
	}
	if index >= len(steppedBackoffs) {
		index = len(steppedBackoffs) - 1
	}
	return steppedBackoffs[index]
}

// FormatMessageSummary returns a short description of a message for logging.
func FormatMessageSummary(msg WeixinMessage) string {
	text := ""
	for _, item := range msg.ItemList {
		if item.Type == ItemTypeText && item.TextItem != nil {
			text = item.TextItem.Text
			break
		}
	}
	if len(text) > 50 {
		text = text[:50] + "..."
	}
	return fmt.Sprintf("from=%s type=%d state=%d text=%q", msg.FromUserID, msg.MessageType, msg.MessageState, text)
}
