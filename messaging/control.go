package messaging

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/TingRuDeng/weclaw/internal/antigravity"
)

const (
	controlSubscriberBuffer  = 64
	controlResolvedLimit     = 128
	controlDedupeLimit       = 256
	controlRecentMessageMax  = 20
	controlRecentMessageByte = 256 << 10
)

type controlSessionKey struct {
	Kind string
	ID   string
}

type controlSendRecord struct {
	Result SendResult
	Err    error
	At     time.Time
}

type controlInflight struct {
	done     chan struct{}
	result   SendResult
	err      error
	resolved bool
}

type controlInteractionAttempt struct {
	response InteractionResponse
	result   chan error
}

type controlPendingInteraction struct {
	Interaction
	RequestID     string
	Options       map[string]bool
	Response      chan *controlInteractionAttempt
	Resolving     bool
	ActiveAttempt *controlInteractionAttempt
}

type controlMobileTask struct {
	h        *Handler
	key      string
	task     *activeAgentTask
	once     sync.Once
	finished chan struct{}
}

func (m *controlMobileTask) finish() {
	if m == nil {
		return
	}
	m.once.Do(func() {
		close(m.finished)
		m.task.cancel()
		m.h.finishActiveTask(m.key, m.task)
	})
}

func (c *ControlFacade) beginMobileTask(parent context.Context, key string, meta activeTaskMeta) (*controlMobileTask, context.Context, error) {
	if c == nil || c.h == nil {
		return nil, parent, ErrControlSessionNotFound
	}
	if c.ctx.Err() != nil {
		return nil, parent, ErrControlRuntimeDraining
	}
	task, taskCtx, started := c.h.beginActiveTask(c.ctx, key, meta)
	if !started {
		if c.h.tasksDraining() {
			return nil, parent, ErrControlRuntimeDraining
		}
		return nil, parent, ErrConversationBusy
	}
	handle := &controlMobileTask{h: c.h, key: key, task: task, finished: make(chan struct{})}
	go func() {
		select {
		case <-taskCtx.Done():
			handle.finish()
		case <-handle.finished:
		}
	}()
	return handle, taskCtx, nil
}

type sessionSubscriber struct {
	mu     sync.Mutex
	events chan SessionEvent
	closed bool
}

func (s *sessionSubscriber) trySend(event SessionEvent) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.events <- event:
		return true
	default:
		s.closed = true
		close(s.events)
		return false
	}
}

func (s *sessionSubscriber) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	s.mu.Unlock()
}

// ControlFacade 是手机控制面的会话共享观察与热接管入口，挂在 Handler 上但独立于平台消息路由。
type ControlFacade struct {
	h        *Handler
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	sessions map[controlSessionKey]*controlSession
}

type controlSession struct {
	facade *ControlFacade
	key    controlSessionKey

	mu                       sync.Mutex
	subscribers              map[uint64]*sessionSubscriber
	nextSubscriber           uint64
	observerRunning          bool
	observerDone             chan struct{}
	wake                     chan struct{}
	snapshot                 SessionSnapshot
	interactions             map[string]*controlPendingInteraction
	resolved                 map[string]string
	dedupe                   map[string]controlSendRecord
	dedupeOrder              []string
	inflight                 map[string]*controlInflight
	mobileActive             bool
	agCursorFileID           string
	agCursorOffset           int64
	agBaselineReady          bool
	agHasBlocking            bool
	agActivity               bool
	agCancelling             bool
	agSawCancelling          bool
	agLastError              string
	agTurnReply              string
	agProgress               []string
	agLatestReply            string
	agTurnStarted            bool
	agMessages               []SessionMessage
	codexWatcherBusy         bool
	mobileTask               *controlMobileTask
	agyLoadMu                sync.Mutex
	agyInitMu                sync.Mutex
	agySyncMu                sync.Mutex
	agyObserver              *antigravity.TranscriptObserver
	agyPath                  string
	agyVisible               bool
	agyActive                bool
	agyCancelling            bool
	agyTurnCancel            context.CancelFunc
	agyTurnID                string
	agyTurnText              string
	agyWorkspace             string
	agyAgentName             string
	agyCursorFileID          string
	agyCursorOffset          int64
	agyBaselineReady         bool
	agyExternalRunning       bool
	agyExternalProgress      []string
	agyExternalReply         string
	agyExternalError         string
	agyACPFrontierFileID     string
	agyACPFrontierOffset     int64
	agyACPBound              bool
	agyActiveUserTranscript  string
	agyActiveUserOffset      int64
	agyActiveReplyTranscript string
	agyActiveReplyText       string
	agyActiveTranscriptOpen  bool
	agyOwnTranscriptPending  bool
	agyOwnTranscriptOffset   int64
	agyOwnTranscriptText     string
	agyOwnTranscriptReply    string
	agyOwnTranscriptDeadline time.Time
}

func newControlFacade(h *Handler) *ControlFacade {
	ctx, cancel := context.WithCancel(context.Background())
	return &ControlFacade{
		h: h, ctx: ctx, cancel: cancel,
		sessions: make(map[controlSessionKey]*controlSession),
	}
}

// ControlFacade 返回与 Handler 同生命周期的手机控制门面。
func (h *Handler) ControlFacade() *ControlFacade {
	if h == nil {
		return nil
	}
	h.controlOnce.Do(func() {
		h.controlFacade = newControlFacade(h)
	})
	return h.controlFacade
}

// Close 取消共享观察上下文；已启动的底层 Agent turn 不受手机连接生命周期影响。
func (c *ControlFacade) Close() {
	if c != nil && c.cancel != nil {
		c.cancel()
	}
}

func normalizeControlKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case ControlKindCodex:
		return ControlKindCodex
	case ControlKindAntigravity:
		return ControlKindAntigravity
	case ControlKindAgy:
		return ControlKindAgy
	default:
		return ""
	}
}

func (c *ControlFacade) session(key controlSessionKey) *controlSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	session := c.sessions[key]
	if session == nil {
		session = &controlSession{
			facade: c, key: key,
			subscribers:  make(map[uint64]*sessionSubscriber),
			wake:         make(chan struct{}, 1),
			snapshot:     SessionSnapshot{Kind: key.Kind, ID: key.ID, State: ControlStateIdle, Attention: ControlAttentionNone},
			interactions: make(map[string]*controlPendingInteraction),
			resolved:     make(map[string]string),
			dedupe:       make(map[string]controlSendRecord),
			inflight:     make(map[string]*controlInflight),
		}
		c.sessions[key] = session
	}
	return session
}

// existingSession 只读取已存在的控制会话，不在收件箱轮询时创建空会话。
func (c *ControlFacade) existingSession(key controlSessionKey) *controlSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessions[key]
}

func (s *controlSession) wakeObserver() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *controlSession) shouldObserveLocked() bool {
	return len(s.subscribers) > 0 || s.mobileActive || s.agyActive
}

func (s *controlSession) setSnapshotLocked(snapshot SessionSnapshot) {
	if snapshot.Kind == "" {
		snapshot.Kind = s.key.Kind
	}
	if snapshot.ID == "" {
		snapshot.ID = s.key.ID
	}
	if snapshot.State == "" {
		snapshot.State = ControlStateIdle
	}
	if snapshot.Attention == "" {
		snapshot.Attention = ControlAttentionNone
	}
	snapshot.Interactions = s.interactionSnapshotsLocked()
	s.snapshot = snapshot
}

// appendSessionMessage 追加单条会话消息并保留尾部窗口，同 ID 视为同一条消息更新。
func appendSessionMessage(messages []SessionMessage, message SessionMessage) []SessionMessage {
	message.Role = strings.TrimSpace(message.Role)
	message.Text = strings.TrimSpace(message.Text)
	message.ID = strings.TrimSpace(message.ID)
	message.TurnID = strings.TrimSpace(message.TurnID)
	if message.Role == "" || message.Text == "" {
		return messages
	}
	if message.ID != "" {
		for index := range messages {
			if messages[index].ID == message.ID {
				messages[index] = message
				return messages
			}
		}
	}
	messages = append(messages, message)
	return trimSessionMessages(messages)
}

func trimSessionMessages(messages []SessionMessage) []SessionMessage {
	if len(messages) > controlRecentMessageMax {
		messages = messages[len(messages)-controlRecentMessageMax:]
	}
	totalBytes := 0
	for _, entry := range messages {
		totalBytes += len(entry.Text)
	}
	for len(messages) > 1 && totalBytes > controlRecentMessageByte {
		totalBytes -= len(messages[0].Text)
		messages = messages[1:]
	}
	return messages
}

func copySessionMessages(messages []SessionMessage) []SessionMessage {
	if len(messages) == 0 {
		return nil
	}
	return append([]SessionMessage(nil), messages...)
}

func (s *controlSession) interactionSnapshotsLocked() []Interaction {
	if len(s.interactions) == 0 {
		return nil
	}
	result := make([]Interaction, 0, len(s.interactions))
	for _, pending := range s.interactions {
		result = append(result, pending.Interaction)
	}
	return result
}

func (s *controlSession) broadcastLocked(eventType string, data any) {
	event := SessionEvent{Type: eventType, Data: data}
	for id, subscriber := range s.subscribers {
		if !subscriber.trySend(event) {
			delete(s.subscribers, id)
		}
	}
}

func (s *controlSession) publish(eventType string, data any) {
	s.mu.Lock()
	s.broadcastLocked(eventType, data)
	s.mu.Unlock()
}

func (s *controlSession) recordDedupeLocked(clientMessageID string, result SendResult) {
	s.recordDedupeWithErrorLocked(clientMessageID, result, nil)
}

func (s *controlSession) recordDedupeWithErrorLocked(clientMessageID string, result SendResult, err error) {
	key := strings.TrimSpace(clientMessageID)
	if key == "" {
		return
	}
	if _, exists := s.dedupe[key]; !exists {
		s.dedupeOrder = append(s.dedupeOrder, key)
	}
	s.dedupe[key] = controlSendRecord{Result: result, Err: err, At: time.Now()}
	for len(s.dedupeOrder) > controlDedupeLimit {
		oldest := s.dedupeOrder[0]
		s.dedupeOrder = s.dedupeOrder[1:]
		delete(s.dedupe, oldest)
	}
}

func (s *controlSession) lookupDedupe(clientMessageID string) (SendResult, error, bool) {
	key := strings.TrimSpace(clientMessageID)
	if key == "" {
		return SendResult{}, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.dedupe[key]
	if !ok {
		return SendResult{}, nil, false
	}
	if record.Err != nil {
		return SendResult{}, record.Err, true
	}
	result := record.Result
	result.Duplicate = true
	return result, nil, true
}

func (s *controlSession) beginInflightLocked(clientMessageID string) (*controlInflight, bool) {
	key := strings.TrimSpace(clientMessageID)
	if key == "" {
		return nil, true
	}
	if existing := s.inflight[key]; existing != nil {
		return existing, false
	}
	flight := &controlInflight{done: make(chan struct{})}
	s.inflight[key] = flight
	return flight, true
}

func (s *controlSession) lookupInflight(clientMessageID string) *controlInflight {
	key := strings.TrimSpace(clientMessageID)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inflight[key]
}

func (s *controlSession) resolveInflight(clientMessageID string, flight *controlInflight, result SendResult, err error, retain bool) {
	if flight == nil {
		return
	}
	key := strings.TrimSpace(clientMessageID)
	s.mu.Lock()
	if !flight.resolved {
		flight.result = result
		flight.err = err
		flight.resolved = true
		close(flight.done)
		if retain {
			s.recordDedupeWithErrorLocked(clientMessageID, result, err)
		}
	}
	if s.inflight[key] == flight {
		delete(s.inflight, key)
	}
	s.mu.Unlock()
}

func waitControlInflight(ctx context.Context, flight *controlInflight) (SendResult, error) {
	if flight == nil {
		return SendResult{}, nil
	}
	select {
	case <-flight.done:
		return flight.result, flight.err
	case <-ctx.Done():
		return SendResult{}, ErrDeliveryUnknown
	}
}

func (s *controlSession) registerInteraction(pending *controlPendingInteraction) error {
	if pending == nil || strings.TrimSpace(pending.ID) == "" {
		return ErrControlInvalidRequest
	}
	s.mu.Lock()
	if _, resolved := s.resolved[pending.ID]; resolved {
		s.mu.Unlock()
		return ErrInteractionResolved
	}
	s.interactions[pending.ID] = pending
	if pending.Interaction.TurnID == "" {
		pending.Interaction.TurnID = s.snapshot.ActiveTurnID
	}
	s.snapshot.Attention = interactionAttention(pending.Kind)
	interaction := pending.Interaction
	s.broadcastLocked("interaction.pending", interaction)
	s.mu.Unlock()
	return nil
}

func interactionAttention(kind string) string {
	switch strings.TrimSpace(kind) {
	case "approval":
		return ControlAttentionApproval
	case "user_input":
		return ControlAttentionInput
	default:
		return ControlAttentionNone
	}
}

func (s *controlSession) resolveInteraction(id string, status string) bool {
	s.mu.Lock()
	pending := s.interactions[id]
	if pending == nil {
		s.mu.Unlock()
		return false
	}
	if pending.ActiveAttempt != nil {
		select {
		case pending.ActiveAttempt.result <- ErrInteractionResolved:
		default:
		}
		pending.ActiveAttempt = nil
	}
	pending.Resolving = false
	delete(s.interactions, id)
	s.resolved[id] = status
	if len(s.resolved) > controlResolvedLimit {
		for key := range s.resolved {
			if key != id {
				delete(s.resolved, key)
				if len(s.resolved) <= controlResolvedLimit {
					break
				}
			}
		}
	}
	if len(s.interactions) == 0 {
		s.snapshot.Attention = ControlAttentionNone
		s.snapshot.Respondable = s.snapshot.Capabilities.Respond && s.snapshot.State != ControlStateUnavailable
	}
	s.broadcastLocked("interaction.resolved", map[string]any{"interactionId": id, "status": status})
	s.mu.Unlock()
	return true
}

func (s *controlSession) beginInteractionAttempt(id string, response InteractionResponse) (*controlInteractionAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.interactions[id]
	if pending == nil {
		return nil, ErrInteractionResolved
	}
	if pending.Resolving {
		return nil, ErrInteractionResolved
	}
	if err := validateInteractionResponse(pending, response); err != nil {
		return nil, err
	}
	if pending.Kind == "approval" {
		response.OptionID = strings.TrimSpace(response.OptionID)
	}
	attempt := &controlInteractionAttempt{response: response, result: make(chan error, 1)}
	pending.Resolving = true
	pending.ActiveAttempt = attempt
	select {
	case pending.Response <- attempt:
		return attempt, nil
	default:
		pending.Resolving = false
		pending.ActiveAttempt = nil
		return nil, ErrInteractionResolved
	}
}

func (s *controlSession) completeInteractionAttempt(id string, attempt *controlInteractionAttempt, interaction Interaction) {
	s.mu.Lock()
	pending := s.interactions[id]
	if pending == nil || pending.ActiveAttempt != attempt {
		s.mu.Unlock()
		select {
		case attempt.result <- ErrInteractionResolved:
		default:
		}
		return
	}
	delete(s.interactions, id)
	s.resolved[id] = "resolved"
	pending.Resolving = false
	pending.ActiveAttempt = nil
	if len(s.interactions) == 0 {
		s.snapshot.Attention = ControlAttentionNone
		s.snapshot.Respondable = s.snapshot.Capabilities.Respond
	}
	s.setSnapshotLocked(s.snapshot)
	s.broadcastLocked("interaction.resolved", map[string]any{
		"interactionId": id, "status": "resolved", "interaction": interaction,
	})
	s.mu.Unlock()
	select {
	case attempt.result <- nil:
	default:
	}
}

func (s *controlSession) failInteractionAttempt(id string, attempt *controlInteractionAttempt, err error) {
	s.mu.Lock()
	if pending := s.interactions[id]; pending != nil && pending.ActiveAttempt == attempt {
		pending.Resolving = false
		pending.ActiveAttempt = nil
	}
	s.mu.Unlock()
	select {
	case attempt.result <- err:
	default:
	}
}

func (s *controlSession) clearInteractionWithoutBroadcast(id string) {
	s.mu.Lock()
	if pending := s.interactions[id]; pending != nil && pending.ActiveAttempt != nil {
		select {
		case pending.ActiveAttempt.result <- ErrInteractionResolved:
		default:
		}
		pending.ActiveAttempt = nil
		pending.Resolving = false
	}
	delete(s.interactions, id)
	s.mu.Unlock()
}

func (c *ControlFacade) SubscribeSession(ctx context.Context, kind string, id string) (SessionSnapshot, <-chan SessionEvent, func(), error) {
	if c == nil || c.h == nil {
		return SessionSnapshot{}, nil, nil, ErrControlSessionNotFound
	}
	kind = normalizeControlKind(kind)
	id = strings.TrimSpace(id)
	if kind == "" || id == "" {
		return SessionSnapshot{}, nil, nil, ErrControlInvalidRequest
	}
	key := controlSessionKey{Kind: kind, ID: id}
	session := c.session(key)
	var codexRelease func()
	var codexReleaseOnce sync.Once
	releaseCodexRef := func() {
		codexReleaseOnce.Do(func() {
			if codexRelease != nil {
				codexRelease()
			}
		})
	}
	if kind == ControlKindCodex {
		release, err := c.h.retainMobileCodexThreadReferenceWithAgent(ctx, id, c.h.codexControlAgentName(id))
		if err != nil {
			return SessionSnapshot{}, nil, nil, ErrConversationBusy
		}
		codexRelease = release
	}
	snapshot, err := session.refreshSnapshot(ctx)
	if err != nil {
		releaseCodexRef()
		return SessionSnapshot{}, nil, nil, err
	}

	subscriber := &sessionSubscriber{events: make(chan SessionEvent, controlSubscriberBuffer)}
	session.mu.Lock()
	session.nextSubscriber++
	subscriberID := session.nextSubscriber
	session.subscribers[subscriberID] = subscriber
	session.setSnapshotLocked(snapshot)
	currentSnapshot := session.snapshot
	startObserver := !session.observerRunning
	if startObserver {
		session.observerRunning = true
		session.observerDone = make(chan struct{})
	}
	session.mu.Unlock()
	if startObserver {
		go session.runObserver()
	}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			session.mu.Lock()
			delete(session.subscribers, subscriberID)
			subscriber.close()
			shouldStop := !session.shouldObserveLocked()
			session.mu.Unlock()
			if shouldStop {
				session.signalObserver()
			}
			releaseCodexRef()
		})
	}
	return currentSnapshot, subscriber.events, unsubscribe, nil
}

func (s *controlSession) signalObserver() {
	s.mu.Lock()
	if s.observerRunning && s.shouldObserveLocked() {
		s.mu.Unlock()
		return
	}
	s.wakeObserver()
	s.mu.Unlock()
}

func (s *controlSession) runObserver() {
	restart := false
	defer func() {
		s.mu.Lock()
		s.observerRunning = false
		done := s.observerDone
		if s.facade.ctx.Err() == nil && s.shouldObserveLocked() {
			s.observerRunning = true
			s.observerDone = make(chan struct{})
			restart = true
		}
		s.mu.Unlock()
		if done != nil {
			close(done)
		}
		if restart {
			go s.runObserver()
		}
	}()
	switch s.key.Kind {
	case ControlKindAntigravity:
		s.facade.runAntigravityObserver(s)
	case ControlKindCodex:
		s.facade.runCodexObserver(s)
	case ControlKindAgy:
		s.facade.runAgyObserver(s)
	}
}

func (c *ControlFacade) SessionSnapshot(ctx context.Context, kind string, id string) (SessionSnapshot, error) {
	if c == nil || c.h == nil {
		return SessionSnapshot{}, ErrControlSessionNotFound
	}
	kind = normalizeControlKind(kind)
	id = strings.TrimSpace(id)
	if kind == "" || id == "" {
		return SessionSnapshot{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: kind, ID: id})
	return session.refreshSnapshot(ctx)
}

func (s *controlSession) refreshSnapshot(ctx context.Context) (SessionSnapshot, error) {
	switch s.key.Kind {
	case ControlKindAntigravity:
		return s.facade.refreshAntigravitySnapshot(ctx, s)
	case ControlKindCodex:
		return s.facade.refreshCodexSnapshot(ctx, s)
	case ControlKindAgy:
		return s.facade.refreshAgySnapshot(ctx, s)
	default:
		return SessionSnapshot{}, ErrControlInvalidRequest
	}
}

// SendMessage 将手机端输入路由到对应会话的热接管实现。
func (c *ControlFacade) SendMessage(ctx context.Context, kind string, id string, text string, clientMessageID string) (SendResult, error) {
	if c == nil {
		return SendResult{}, ErrControlSessionNotFound
	}
	switch normalizeControlKind(kind) {
	case ControlKindAntigravity:
		return c.SendAntigravityMessage(ctx, id, text, clientMessageID)
	case ControlKindCodex:
		return c.SendCodexMessage(ctx, id, text, clientMessageID)
	case ControlKindAgy:
		return c.SendAgyMessage(ctx, id, text, clientMessageID)
	default:
		return SendResult{}, ErrControlInvalidRequest
	}
}
