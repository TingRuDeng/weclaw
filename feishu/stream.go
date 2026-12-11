package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/google/uuid"
)

const (
	cardkitThrottle                = 500 * time.Millisecond
	feishuPresentationFlushTimeout = 10 * time.Second
	feishuCardJSONSoftLimitBytes   = 28 * 1024
)

type feishuStream struct {
	mu                      sync.Mutex
	ioMu                    sync.Mutex
	cardKit                 cardKitClient
	taskCards               *taskCardRegistry
	cardOps                 *cardKitOperationCoordinator
	cardID                  string
	title                   string
	sequence                int
	lastUpdate              time.Time
	lastContent             string
	lastSummary             string
	structured              bool
	closed                  bool
	throttle                time.Duration
	now                     func() time.Time
	pendingCtx              context.Context
	pendingText             string
	hasPending              bool
	pendingTimer            *time.Timer
	pendingGeneration       uint64
	pendingPresentation     platform.StreamPresentation
	pendingPresentationCtx  context.Context
	hasPendingPresentation  bool
	presentationTimer       *time.Timer
	presentationGeneration  uint64
	cardJSONSoftLimitBytes  int
	preserveTerminalContent bool
	inlineActiveStatus      bool
	preservedApprovals      []string
	terminal                *platform.TerminalCheckpoint
	terminalDelivered       bool
	// handoffFrozen 标记旧流已被交接点冻结但尚未落盘；持久化失败时允许回滚。
	handoffFrozen     bool
	handoffCheckpoint *platform.SupersedeCheckpoint
	handoffPending    *handoffPendingSnapshot
}

// handoffPendingSnapshot 保存交接冻结前尚未刷出的节流内容，持久化失败时原样恢复。
type handoffPendingSnapshot struct {
	pendingCtx             context.Context
	pendingText            string
	hasPending             bool
	pendingPresentation    platform.StreamPresentation
	pendingPresentationCtx context.Context
	hasPendingPresentation bool
}

// takeHandoffPendingLocked 冻结并清空待刷新内容；调用方持有 s.mu。
func (s *feishuStream) takeHandoffPendingLocked() *handoffPendingSnapshot {
	if !s.hasPending && !s.hasPendingPresentation {
		return nil
	}
	snapshot := &handoffPendingSnapshot{
		pendingCtx:             s.pendingCtx,
		pendingText:            s.pendingText,
		hasPending:             s.hasPending,
		pendingPresentation:    s.pendingPresentation,
		pendingPresentationCtx: s.pendingPresentationCtx,
		hasPendingPresentation: s.hasPendingPresentation,
	}
	s.cancelPendingUpdate()
	s.cancelPendingPresentation()
	return snapshot
}

// restoreHandoffPendingLocked 恢复被冻结的节流内容并重新调度刷新；调用方持有 s.mu。
func (s *feishuStream) restoreHandoffPendingLocked() {
	snapshot := s.handoffPending
	s.handoffPending = nil
	if snapshot == nil {
		return
	}
	if snapshot.hasPending {
		s.pendingCtx = snapshot.pendingCtx
		s.pendingText = snapshot.pendingText
		s.hasPending = true
		s.schedulePendingUpdate(0)
	}
	if snapshot.hasPendingPresentation {
		s.pendingPresentation = snapshot.pendingPresentation
		s.pendingPresentationCtx = snapshot.pendingPresentationCtx
		s.hasPendingPresentation = true
		s.schedulePendingPresentation(0)
	}
}

func (s *feishuStream) withCardOperation(fn func() error) error {
	if fn == nil {
		return nil
	}
	if s == nil {
		return fn()
	}
	if s.taskCards != nil {
		return s.taskCards.withCardOperation(s.cardID, fn)
	}
	if s.cardOps != nil {
		return s.cardOps.with(s.cardID, fn)
	}
	// 直接构造、未挂接 Replier/registry 的测试或兼容 stream 只有自身的
	// ioMu；不把无共享状态的网络调用扩大成跨更新阻塞。
	return fn()
}

type feishuStreamUpdateOp struct {
	content       string
	detailsSeq    int
	streamSeq     int
	taskCardJSON  string
	taskUpdateSeq int
}

func (s *feishuStream) PreflightPresentation(p platform.StreamPresentation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	content := presentationVisibleContent(p)
	opts := cardOptions{Status: cardStatusThinking, Title: s.title, Summary: p.Summary, Content: content, InlineActiveStatus: s.inlineActiveStatus}
	if s.taskCards != nil {
		if snap, ok := s.taskCards.snapshot(s.cardID); ok {
			opts = snap
			opts.Summary = p.Summary
			opts.Content = content
		}
	}
	raw, err := buildCardV2(opts)
	if err != nil {
		return err
	}
	limit := s.cardJSONSoftLimitBytes
	if limit <= 0 {
		limit = feishuCardJSONSoftLimitBytes
	}
	if len([]byte(raw)) > limit {
		return fmt.Errorf("%w: rendered=%d bytes soft_limit=%d bytes", platform.ErrStreamContentTooLarge, len([]byte(raw)), limit)
	}
	return nil
}

func (s *feishuStream) UpdatePresentation(ctx context.Context, p platform.StreamPresentation) error {
	if err := s.PreflightPresentation(p); err != nil {
		return err
	}
	return s.withCardOperation(func() error {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		now := s.now()
		if delay := s.throttleDelay(now); delay > 0 {
			s.queuePendingPresentation(ctx, p, delay)
			s.mu.Unlock()
			return nil
		}
		s.cancelPendingPresentation()
		op, err := s.preparePresentationNowLocked(p, now)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		return s.runPresentationNow(ctx, op)
	})
}

func (s *feishuStream) queuePendingPresentation(ctx context.Context, p platform.StreamPresentation, delay time.Duration) {
	s.pendingPresentation = p
	s.pendingPresentationCtx = ctx
	s.hasPendingPresentation = true
	if s.presentationTimer != nil {
		return
	}
	s.schedulePendingPresentation(delay)
}

func (s *feishuStream) schedulePendingPresentation(delay time.Duration) {
	s.presentationGeneration++
	generation := s.presentationGeneration
	s.presentationTimer = time.AfterFunc(delay, func() {
		s.flushPresentationForGeneration(generation)
	})
}

func (s *feishuStream) flushPresentation() {
	s.flushPresentationInternal(0, false)
}

func (s *feishuStream) flushPresentationForGeneration(generation uint64) {
	s.flushPresentationInternal(generation, true)
}

func (s *feishuStream) flushPresentationInternal(generation uint64, checkTimer bool) {
	_ = s.withCardOperation(func() error {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		if checkTimer && (generation != s.presentationGeneration || s.presentationTimer == nil) {
			s.mu.Unlock()
			return nil
		}
		if s.presentationTimer != nil {
			s.presentationTimer.Stop()
			s.presentationTimer = nil
		}
		if !s.hasPendingPresentation {
			s.mu.Unlock()
			return nil
		}
		now := s.now()
		if checkTimer {
			if delay := s.throttleDelay(now); delay > 0 {
				s.schedulePendingPresentation(delay)
				s.mu.Unlock()
				return nil
			}
		}
		p := s.pendingPresentation
		ctx := s.pendingPresentationCtx
		if ctx == nil {
			ctx = context.Background()
		}
		s.pendingPresentation = platform.StreamPresentation{}
		s.hasPendingPresentation = false
		s.pendingPresentationCtx = nil
		op, err := s.preparePresentationNowLocked(p, now)
		s.mu.Unlock()
		if err != nil {
			log.Printf("[feishu] failed to build throttled presentation: %v", err)
			return nil
		}
		flushCtx, cancel := context.WithTimeout(ctx, feishuPresentationFlushTimeout)
		defer cancel()
		if err := s.runPresentationNow(flushCtx, op); err != nil {
			log.Printf("[feishu] failed to flush presentation: %v", err)
		}
		return nil
	})
}

func (s *feishuStream) preparePresentationNowLocked(p platform.StreamPresentation, now time.Time) (feishuStreamUpdateOp, error) {
	content := presentationVisibleContent(p)
	op := feishuStreamUpdateOp{content: content}
	if !s.structured {
		opts := cardOptions{
			Status: cardStatusThinking, Title: s.title, Summary: p.Summary, Content: content,
			InlineActiveStatus: s.inlineActiveStatus,
			Approvals:          append([]string(nil), s.preservedApprovals...),
		}
		if s.taskCards != nil {
			if snapshot, sequence, ok := s.taskCards.updatePresentationWithSequence(s.cardID, p.Summary, content); ok {
				opts = snapshot
				op.taskUpdateSeq = sequence
				s.sequence = sequence
			}
		}
		if op.taskUpdateSeq == 0 {
			op.taskUpdateSeq = s.nextSequence()
		}
		cardJSON, err := buildCardV2(opts)
		if err != nil {
			return feishuStreamUpdateOp{}, err
		}
		op.taskCardJSON = cardJSON
	} else if s.taskCards != nil {
		if snapshot, sequence, ok := s.taskCards.updatePresentationWithSequence(s.cardID, p.Summary, content); ok {
			s.sequence = sequence
			op.content = snapshot.Content
			op.detailsSeq = sequence
		} else {
			op.detailsSeq = s.nextSequence()
		}
	} else {
		op.detailsSeq = s.nextSequence()
	}
	s.lastSummary = p.Summary
	s.lastContent = content
	s.lastUpdate = now
	return op, nil
}

func (s *feishuStream) runPresentationNow(ctx context.Context, op feishuStreamUpdateOp) error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	if op.taskCardJSON != "" {
		err := s.cardKit.UpdateCard(ctx, s.cardID, op.taskCardJSON, op.taskUpdateSeq)
		if ignored := ignoreCardKitUpdateError(err); ignored != nil {
			return ignored
		}
		if err != nil {
			log.Printf("[feishu] ignored non-fatal structured layout update error: %v", err)
		}
		s.mu.Lock()
		s.structured = true
		s.mu.Unlock()
		return nil
	}
	if op.detailsSeq == 0 {
		return nil
	}
	return s.streamComponentWithRetry(ctx, cardMainContentID, op.content, op.detailsSeq)
}

func presentationVisibleContent(p platform.StreamPresentation) string {
	if strings.TrimSpace(p.Details) != "" {
		return p.Details
	}
	return p.Preview
}

func (s *feishuStream) streamComponentWithRetry(ctx context.Context, elementID, content string, sequence int) error {
	err := s.cardKit.StreamContent(ctx, s.cardID, elementID, content, sequence)
	if shouldReenableStreaming(err) {
		s.mu.Lock()
		enable, retry := s.nextSequence(), s.nextSequence()
		s.mu.Unlock()
		if e := s.cardKit.SetStreaming(ctx, s.cardID, true, enable); e != nil {
			return ignoreCardKitUpdateError(e)
		}
		err = s.cardKit.StreamContent(ctx, s.cardID, elementID, content, retry)
	}
	return err
}

type feishuStreamTerminalOp struct {
	CardID           string                    `json:"card_id"`
	Status           string                    `json:"status,omitempty"`
	DisableSeq       int                       `json:"disable_sequence"`
	DisableOperation string                    `json:"disable_operation"`
	UpdateSeq        int                       `json:"update_sequence"`
	UpdateOperation  string                    `json:"update_operation"`
	CardJSON         string                    `json:"card_json"`
	TaskCard         *feishuTaskCardCheckpoint `json:"task_card,omitempty"`
}

type feishuTaskCardCheckpoint struct {
	Title              string   `json:"title"`
	Status             string   `json:"status"`
	Content            string   `json:"content,omitempty"`
	Summary            string   `json:"summary,omitempty"`
	Approvals          []string `json:"approvals,omitempty"`
	InlineActiveStatus bool     `json:"inline_active_status,omitempty"`
}

const feishuTerminalCheckpointKind = "feishu.cardkit.terminal.v1"
const feishuSupersedeCheckpointKind = "feishu.cardkit.supersede.v1"
const feishuStreamReferenceKind = "feishu.cardkit.stream.v1"

type feishuStreamReferencePayload struct {
	CardID        string   `json:"card_id"`
	Title         string   `json:"title"`
	Sequence      int      `json:"sequence"`
	Content       string   `json:"content,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	Details       string   `json:"details,omitempty"`
	LegacyPreview string   `json:"preview,omitempty"` // 仅兼容读取旧版本持久化引用，不再写入新引用
	Approvals     []string `json:"approvals,omitempty"`
}

const defaultSupersededTaskCardNotice = "已在新位置继续展示；后续结构化进展将更新到新卡片，最终结果会另发独立结果卡片。"

// openCardKitStream 创建并发送 CardKit 卡片，然后开启流式模式。
func (r *Replier) openCardKitStream(ctx context.Context, opts platform.StreamOptions) (platform.Stream, error) {
	return r.openCardKitStreamWithMode(ctx, opts, false)
}

func (r *Replier) openTaskCardKitStream(ctx context.Context, opts platform.StreamOptions) (platform.Stream, error) {
	return r.openCardKitStreamWithMode(ctx, opts, true)
}

func (r *Replier) openCardKitStreamWithMode(ctx context.Context, opts platform.StreamOptions, trackTask bool) (platform.Stream, error) {
	initialSummary, initialDetails := "", opts.InitialContent
	if opts.InitialPresentation != nil {
		initialSummary = opts.InitialPresentation.Summary
		initialDetails = presentationVisibleContent(*opts.InitialPresentation)
	}
	cardOpts := cardOptions{
		Status:             cardStatusThinking,
		Title:              opts.Title,
		Content:            initialDetails,
		Summary:            initialSummary,
		InlineActiveStatus: trackTask,
	}
	cardJSON, err := buildCardV2(cardOpts)
	if err != nil {
		return nil, err
	}
	if len([]byte(cardJSON)) > feishuCardJSONSoftLimitBytes {
		return nil, fmt.Errorf("%w: rendered=%d bytes soft_limit=%d bytes", platform.ErrStreamContentTooLarge, len([]byte(cardJSON)), feishuCardJSONSoftLimitBytes)
	}
	cardID, err := r.cardKit.CreateCard(ctx, cardJSON)
	if err != nil {
		return nil, err
	}
	if err := r.sendCard(ctx, r.openID, cardID); err != nil {
		return nil, err
	}
	stream := &feishuStream{
		cardKit:                 r.cardKit,
		taskCards:               r.taskCards,
		cardOps:                 r.cardOps,
		cardID:                  cardID,
		title:                   opts.Title,
		throttle:                cardkitThrottle,
		now:                     time.Now,
		lastContent:             initialDetails,
		lastSummary:             initialSummary,
		structured:              trackTask && opts.InitialPresentation != nil,
		cardJSONSoftLimitBytes:  feishuCardJSONSoftLimitBytes,
		preserveTerminalContent: trackTask,
		inlineActiveStatus:      trackTask,
	}
	if err := r.withCardOperation(cardID, func() error {
		if err := stream.cardKit.SetStreaming(ctx, stream.cardID, true, stream.nextSequence()); err != nil {
			return err
		}
		if trackTask && r.taskCards != nil {
			r.taskCards.recordWithSequence(cardID, cardOptions{
				Status:             cardStatusThinking,
				Title:              opts.Title,
				Content:            initialDetails,
				Summary:            initialSummary,
				InlineActiveStatus: trackTask,
			}, stream.sequence)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if trackTask {
		r.setCurrentTaskCardID(cardID)
	}
	return stream, nil
}

// PreflightUpdate 使用将要提交的完整卡片 JSON 做保守字节上限检查。
func (s *feishuStream) PreflightUpdate(content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	opts := cardOptions{
		Status: cardStatusThinking, Title: s.title, Content: content,
		InlineActiveStatus: s.inlineActiveStatus,
	}
	if s.taskCards != nil {
		if snapshot, ok := s.taskCards.snapshot(s.cardID); ok {
			snapshot.Content = content
			opts = snapshot
		}
	}
	cardJSON, err := buildCardV2(opts)
	if err != nil {
		return err
	}
	limit := s.cardJSONSoftLimitBytes
	if limit <= 0 {
		limit = feishuCardJSONSoftLimitBytes
	}
	if len([]byte(cardJSON)) > limit {
		return fmt.Errorf("%w: rendered=%d bytes soft_limit=%d bytes", platform.ErrStreamContentTooLarge, len([]byte(cardJSON)), limit)
	}
	return nil
}

// Update 节流更新主内容组件，触发飞书打字机效果。
func (s *feishuStream) Update(ctx context.Context, content string) error {
	if err := s.PreflightUpdate(content); err != nil {
		return err
	}
	return s.updateNowSerialized(ctx, content)
}

func (s *feishuStream) updateNowSerialized(ctx context.Context, content string) error {
	return s.withCardOperation(func() error {
		s.mu.Lock()
		if s.closed || content == s.lastContent {
			if content == s.lastContent && s.hasPending {
				s.cancelPendingUpdate()
			}
			s.mu.Unlock()
			return nil
		}
		now := s.now()
		if delay := s.throttleDelay(now); delay > 0 {
			s.queuePendingUpdate(ctx, content, delay)
			s.mu.Unlock()
			return nil
		}
		s.cancelPendingUpdate()
		op, err := s.prepareUpdateNowLocked(content, now)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		return s.runUpdateNow(ctx, op)
	})
}

func (s *feishuStream) prepareUpdateNowLocked(content string, now time.Time) (feishuStreamUpdateOp, error) {
	op := feishuStreamUpdateOp{content: content}
	if s.structured {
		s.lastUpdate = now
		s.lastContent = content
		if s.taskCards != nil {
			if _, sequence, ok := s.taskCards.updateContentWithSequence(s.cardID, content); ok {
				s.sequence = sequence
				op.streamSeq = sequence
			} else {
				op.streamSeq = s.nextSequence()
			}
		} else {
			op.streamSeq = s.nextSequence()
		}
		return op, nil
	}
	if s.taskCards != nil {
		opts, sequence, ok := s.taskCards.updateContentWithSequence(s.cardID, content)
		if ok {
			cardJSON, err := buildCardV2(opts)
			if err != nil {
				return feishuStreamUpdateOp{}, err
			}
			op.taskCardJSON = cardJSON
			op.taskUpdateSeq = sequence
			s.sequence = sequence
		} else {
			op.streamSeq = s.nextSequence()
		}
	} else {
		op.streamSeq = s.nextSequence()
	}
	s.lastUpdate = now
	s.lastContent = content
	return op, nil
}

func (s *feishuStream) runUpdateNow(ctx context.Context, op feishuStreamUpdateOp) error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	if op.taskCardJSON != "" {
		err := s.cardKit.UpdateCard(ctx, s.cardID, op.taskCardJSON, op.taskUpdateSeq)
		if ignored := ignoreCardKitUpdateError(err); ignored != nil {
			return ignored
		}
		if err != nil {
			log.Printf("[feishu] ignored non-fatal task card update error: %v", err)
		}
		return nil
	}
	if op.streamSeq == 0 {
		return nil
	}
	if s.structured {
		return s.cardKit.StreamContent(ctx, s.cardID, cardMainContentID, op.content, op.streamSeq)
	}
	err := s.cardKit.StreamContent(ctx, s.cardID, cardMainContentID, op.content, op.streamSeq)
	if shouldReenableStreaming(err) {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		enableSeq := s.nextSequence()
		retrySeq := s.nextSequence()
		s.mu.Unlock()
		if enableErr := s.cardKit.SetStreaming(ctx, s.cardID, true, enableSeq); enableErr != nil {
			return ignoreCardKitUpdateError(enableErr)
		}
		err = s.cardKit.StreamContent(ctx, s.cardID, cardMainContentID, op.content, retrySeq)
	}
	if ignored := ignoreCardKitUpdateError(err); ignored != nil {
		return ignored
	}
	if err != nil {
		log.Printf("[feishu] ignored non-fatal card stream update error: %v", err)
	}
	return nil
}

func (s *feishuStream) throttleDelay(now time.Time) time.Duration {
	if s.throttle <= 0 || s.lastUpdate.IsZero() {
		return 0
	}
	elapsed := now.Sub(s.lastUpdate)
	if elapsed >= s.throttle {
		return 0
	}
	if elapsed < 0 {
		return s.throttle
	}
	return s.throttle - elapsed
}

func (s *feishuStream) queuePendingUpdate(ctx context.Context, content string, delay time.Duration) {
	s.pendingCtx = ctx
	s.pendingText = content
	s.hasPending = true
	if s.pendingTimer != nil {
		return
	}
	s.schedulePendingUpdate(delay)
}

func (s *feishuStream) schedulePendingUpdate(delay time.Duration) {
	s.pendingGeneration++
	generation := s.pendingGeneration
	s.pendingTimer = time.AfterFunc(delay, func() {
		s.flushPendingUpdate(generation)
	})
}

func (s *feishuStream) flushPendingUpdate(generation uint64) {
	_ = s.withCardOperation(func() error {
		s.mu.Lock()
		if s.closed || generation != s.pendingGeneration || s.pendingTimer == nil {
			s.mu.Unlock()
			return nil
		}
		s.pendingTimer = nil
		if !s.hasPending {
			s.mu.Unlock()
			return nil
		}
		now := s.now()
		if delay := s.throttleDelay(now); delay > 0 {
			s.schedulePendingUpdate(delay)
			s.mu.Unlock()
			return nil
		}
		ctx := s.pendingCtx
		if ctx == nil {
			ctx = context.Background()
		}
		content := s.pendingText
		s.pendingCtx = nil
		s.pendingText = ""
		s.hasPending = false
		op, err := s.prepareUpdateNowLocked(content, now)
		s.mu.Unlock()
		if err != nil {
			log.Printf("[feishu] failed to build latest throttled card update: %v", err)
			return nil
		}
		if err := s.runUpdateNow(ctx, op); err != nil {
			log.Printf("[feishu] failed to flush latest throttled card update: %v", err)
		}
		return nil
	})
}

func (s *feishuStream) cancelPendingUpdate() {
	s.pendingGeneration++
	if s.pendingTimer != nil {
		s.pendingTimer.Stop()
	}
	s.pendingTimer = nil
	s.pendingCtx = nil
	s.pendingText = ""
	s.hasPending = false
}

func (s *feishuStream) cancelPendingPresentation() {
	s.presentationGeneration++
	if s.presentationTimer != nil {
		s.presentationTimer.Stop()
	}
	s.presentationTimer = nil
	s.pendingPresentation = platform.StreamPresentation{}
	s.pendingPresentationCtx = nil
	s.hasPendingPresentation = false
}

// Complete 关闭流式并全量更新为完成卡片。
func (s *feishuStream) Complete(ctx context.Context, finalContent string) error {
	checkpoint, err := s.PrepareTerminalWithState(finalContent, platform.StreamTerminalCompleted)
	if err != nil || checkpoint.Kind == "" {
		return err
	}
	return s.deliverPreparedTerminal(ctx, checkpoint)
}

// DurableReference 导出仍在进行中的 CardKit 卡片，供新进程生成同卡终态。
func (s *feishuStream) DurableReference() (platform.DurableStreamReference, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.terminal != nil || s.terminalDelivered {
		return platform.DurableStreamReference{}, fmt.Errorf("Feishu stream is already terminal")
	}
	if s.cardID == "" || s.title == "" || s.sequence <= 0 {
		return platform.DurableStreamReference{}, fmt.Errorf("Feishu stream reference is incomplete")
	}
	summary, details, approvals, ok := s.latestFreezePresentationLocked()
	if !ok {
		return platform.DurableStreamReference{}, fmt.Errorf("Feishu stream reference is incomplete")
	}
	summary, details = normalizeFeishuReferencePresentation(summary, details, details, "")
	payload, err := json.Marshal(feishuStreamReferencePayload{
		CardID: s.cardID, Title: s.title, Sequence: s.sequence,
		Content: details, Summary: summary, Details: details,
		Approvals: approvals,
	})
	if err != nil {
		return platform.DurableStreamReference{}, err
	}
	return platform.DurableStreamReference{Kind: feishuStreamReferenceKind, Payload: payload}, nil
}

// SetDurableReferenceChangeHandler 绑定审批等旁路状态变化的持久化刷新通知。
func (s *feishuStream) SetDurableReferenceChangeHandler(handler func()) {
	s.mu.Lock()
	taskCards := s.taskCards
	cardID := s.cardID
	closed := s.closed
	s.mu.Unlock()
	if taskCards == nil {
		return
	}
	if closed {
		handler = nil
	}
	taskCards.setDurableReferenceChangeHandler(cardID, handler)
}

// Fail 关闭流式并全量更新为失败卡片。
func (s *feishuStream) Fail(ctx context.Context, errText string) error {
	checkpoint, err := s.PrepareTerminalWithState(errText, platform.StreamTerminalFailed)
	if err != nil || checkpoint.Kind == "" {
		return err
	}
	return s.deliverPreparedTerminal(ctx, checkpoint)
}

// Stop 关闭流式并全量更新为用户主动停止卡片。
func (s *feishuStream) Stop(ctx context.Context, finalContent string) error {
	checkpoint, err := s.PrepareTerminalWithState(finalContent, platform.StreamTerminalStopped)
	if err != nil || checkpoint.Kind == "" {
		return err
	}
	return s.deliverPreparedTerminal(ctx, checkpoint)
}

// PrepareTerminalFromReference 在新进程中恢复卡片定位与序列，并生成同卡终态操作。
func (r *Replier) PrepareTerminalFromReference(reference platform.DurableStreamReference, finalContent string, failed bool) (platform.TerminalCheckpoint, error) {
	state := platform.StreamTerminalCompleted
	if failed {
		state = platform.StreamTerminalFailed
	}
	return r.PrepareTerminalFromReferenceWithState(reference, finalContent, state)
}

// PrepareTerminalFromReferenceWithState 在新进程中恢复原卡并保留停止终态样式。
func (r *Replier) PrepareTerminalFromReferenceWithState(reference platform.DurableStreamReference, finalContent string, state platform.StreamTerminalState) (platform.TerminalCheckpoint, error) {
	payload, err := decodeFeishuStreamReference(reference)
	if err != nil {
		return platform.TerminalCheckpoint{}, err
	}
	summary, details := normalizeFeishuReferencePresentation(payload.Summary, payload.Details, payload.Content, payload.LegacyPreview)
	stream := &feishuStream{
		cardKit: r.cardKit, taskCards: r.taskCards,
		cardID: payload.CardID, title: payload.Title, sequence: payload.Sequence,
		lastContent: details, lastSummary: summary, structured: true,
		preserveTerminalContent: true, inlineActiveStatus: true,
		preservedApprovals: append([]string(nil), payload.Approvals...),
		now:                time.Now,
	}
	if r.taskCards != nil {
		r.taskCards.recordWithSequence(payload.CardID, cardOptions{
			Status: cardStatusThinking, Title: payload.Title, Summary: summary, Content: details,
			Approvals: payload.Approvals, InlineActiveStatus: true,
		}, payload.Sequence)
	}
	// 恢复引用已经携带最后一次安全进度快照；finalContent 属于独立结果消息，不得写回任务卡。
	return stream.PrepareTerminalWithState("", state)
}

// PrepareSupersedeFromReference 根据已持久化的旧卡引用生成可幂等重放的收敛操作。
func (r *Replier) PrepareSupersedeFromReference(reference platform.DurableStreamReference, notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return prepareFeishuSupersedeFromReference(reference, notice, operationID)
}

// PrepareDetachFromReference 生成“解除当前窗口同步”的可重放卡片冻结操作。
func (r *Replier) PrepareDetachFromReference(reference platform.DurableStreamReference, notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return prepareFeishuDetachFromReference(reference, notice, operationID)
}

// PrepareSupersedeAtHandoff 在候选新卡创建成功、准备提交 outbox 的交接点冻结旧流。
// 它按旧卡操作锁 → ioMu → s.mu → registry 的顺序取最新正文与审批，并用 nextSequence
// 连续分配 DisableSeq/UpdateSeq，避免使用引用中的过期序号触发 CardKit 300317。
func (s *feishuStream) PrepareSupersedeAtHandoff(notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return s.prepareHandoffFreeze(notice, operationID, cardStatusSuperseded, "", nil)
}

// PrepareDetachAtHandoff 与 supersede 共用交接冻结逻辑，只改变旧卡最终样式。
func (s *feishuStream) PrepareDetachAtHandoff(notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return s.prepareHandoffFreeze(notice, operationID, cardStatusDetached, "", nil)
}

// CommitSupersedeAtHandoff 在旧卡操作锁与 ioMu 内冻结旧流、分配最终序号，并在
// 同一临界区调用 commit 持久化 outbox；成功后立即把审批写入切换到 successorCardID，
// commit 失败会恢复旧流可更新状态。
func (s *feishuStream) CommitSupersedeAtHandoff(notice string, operationID string, successorCardID string, commit func(platform.SupersedeCheckpoint) error) error {
	_, err := s.prepareHandoffFreeze(notice, operationID, cardStatusSuperseded, successorCardID, commit)
	return err
}

// CommitDetachAtHandoff 与 supersede 共用同一原子交接边界；没有后继卡时冻结旧卡审批写入。
func (s *feishuStream) CommitDetachAtHandoff(notice string, operationID string, commit func(platform.SupersedeCheckpoint) error) error {
	_, err := s.prepareHandoffFreeze(notice, operationID, cardStatusDetached, "", commit)
	return err
}

// AbortHandoffFreeze 在 outbox 持久化失败时恢复旧流可更新状态与未刷出的节流内容。
func (s *feishuStream) AbortHandoffFreeze() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.handoffFrozen {
		s.handoffFrozen = false
		s.handoffCheckpoint = nil
		s.closed = false
		s.restoreHandoffPendingLocked()
	}
	s.mu.Unlock()
}

func (s *feishuStream) prepareHandoffFreeze(notice string, operationID string, status string, successorCardID string, commit func(platform.SupersedeCheckpoint) error) (platform.SupersedeCheckpoint, error) {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return platform.SupersedeCheckpoint{}, fmt.Errorf("Feishu supersede operation ID is required")
	}
	if s == nil {
		return platform.SupersedeCheckpoint{}, fmt.Errorf("Feishu stream is unavailable")
	}
	var checkpoint platform.SupersedeCheckpoint
	var resultErr error
	err := s.withCardOperation(func() error {
		s.ioMu.Lock()
		defer s.ioMu.Unlock()

		s.mu.Lock()
		if s.handoffCheckpoint != nil {
			checkpoint = *s.handoffCheckpoint
			s.mu.Unlock()
			if commit != nil {
				if commitErr := commit(checkpoint); commitErr != nil {
					resultErr = commitErr
					return nil
				}
				s.taskCards.freezeApprovalRouting(s.cardID, successorCardID)
			}
			return nil
		}
		if s.closed || s.terminal != nil || s.terminalDelivered {
			s.mu.Unlock()
			resultErr = fmt.Errorf("Feishu stream is already terminal")
			return nil
		}
		summary, details, approvals, ok := s.latestFreezePresentationLocked()
		if !ok {
			s.mu.Unlock()
			resultErr = fmt.Errorf("Feishu stream reference is incomplete")
			return nil
		}
		s.closed = true
		s.handoffFrozen = true
		s.handoffPending = s.takeHandoffPendingLocked()
		disableSeq := s.nextSequence()
		updateSeq := s.nextSequence()
		cardID, title := s.cardID, s.title
		s.mu.Unlock()

		summary, details = normalizeFeishuReferencePresentation(summary, details, details, "")
		freezeCheckpoint, _, buildErr := buildFeishuFreezeCheckpoint(
			cardID, title, status, notice, summary, details, approvals, disableSeq, updateSeq, operationID, true,
		)
		if buildErr != nil {
			s.mu.Lock()
			s.closed = false
			s.handoffFrozen = false
			s.restoreHandoffPendingLocked()
			s.mu.Unlock()
			resultErr = buildErr
			return nil
		}
		if commit != nil {
			if commitErr := commit(freezeCheckpoint); commitErr != nil {
				s.mu.Lock()
				s.closed = false
				s.handoffFrozen = false
				s.restoreHandoffPendingLocked()
				s.mu.Unlock()
				resultErr = commitErr
				return nil
			}
			// 释放旧卡操作锁前切换审批写入路径，避免并发审批在 checkpoint 后追加更大序号。
			s.taskCards.freezeApprovalRouting(cardID, successorCardID)
			s.mu.Lock()
			s.handoffPending = nil
			s.mu.Unlock()
		}
		s.mu.Lock()
		stored := freezeCheckpoint
		s.handoffCheckpoint = &stored
		s.mu.Unlock()
		checkpoint = freezeCheckpoint
		return nil
	})
	if err != nil {
		return platform.SupersedeCheckpoint{}, err
	}
	if resultErr != nil {
		return platform.SupersedeCheckpoint{}, resultErr
	}
	return checkpoint, nil
}

// latestFreezePresentationLocked 读取旧卡当前真实的进度、审批与序号；调用方持有 s.mu。
func (s *feishuStream) latestFreezePresentationLocked() (string, string, []string, bool) {
	if s.cardID == "" || s.title == "" || s.sequence <= 0 {
		return "", "", nil, false
	}
	summary := strings.TrimSpace(s.lastSummary)
	details := trimTaskStreamThinkingIndicator(s.lastContent)
	approvals := append([]string(nil), s.preservedApprovals...)
	if s.taskCards != nil {
		if snapshot, sequence, ok := s.taskCards.snapshotWithSequence(s.cardID); ok {
			summary = strings.TrimSpace(snapshot.Summary)
			details = trimTaskStreamThinkingIndicator(snapshot.Content)
			approvals = append([]string(nil), snapshot.Approvals...)
			if sequence > s.sequence {
				s.sequence = sequence
			}
		}
	}
	if s.hasPending && strings.TrimSpace(s.pendingText) != "" {
		details = trimTaskStreamThinkingIndicator(s.pendingText)
	}
	if s.hasPendingPresentation {
		summary = strings.TrimSpace(s.pendingPresentation.Summary)
		details = trimTaskStreamThinkingIndicator(presentationVisibleContent(s.pendingPresentation))
	}
	return summary, details, approvals, true
}

// Supersede 保留为没有 outbox 编排时的兼容路径，在卡片操作锁内原子冻结并分配单调顺序号。
func (s *feishuStream) Supersede(ctx context.Context, notice string) error {
	return s.freezeStream(ctx, notice, cardStatusSuperseded)
}

// Detach 冻结当前窗口的任务卡，但不把共享任务标记为终态或迁移到新卡。
func (s *feishuStream) Detach(ctx context.Context, notice string) error {
	return s.freezeStream(ctx, notice, cardStatusDetached)
}

func (s *feishuStream) freezeStream(ctx context.Context, notice string, status string) error {
	return s.withCardOperation(func() error {
		s.ioMu.Lock()
		defer s.ioMu.Unlock()

		s.mu.Lock()
		if s.closed || s.terminal != nil || s.terminalDelivered {
			s.mu.Unlock()
			return nil
		}
		summary, details, approvals, ok := s.latestFreezePresentationLocked()
		if !ok {
			s.mu.Unlock()
			return fmt.Errorf("Feishu stream reference is incomplete")
		}
		s.closed = true
		s.cancelPendingUpdate()
		s.cancelPendingPresentation()
		disableSeq := s.nextSequence()
		updateSeq := s.nextSequence()
		cardID, title, taskCards := s.cardID, s.title, s.taskCards
		s.mu.Unlock()

		summary, details = normalizeFeishuReferencePresentation(summary, details, details, "")
		checkpoint, registryOpts, err := buildFeishuFreezeCheckpoint(
			cardID, title, status, notice, summary, details, approvals, disableSeq, updateSeq, "", false,
		)
		if err != nil {
			return err
		}
		if taskCards != nil {
			taskCards.upsertTerminalWithSequence(cardID, registryOpts, updateSeq)
		}
		return deliverFeishuSupersedeCheckpoint(ctx, s.cardKit, checkpoint)
	})
}

// DeliverPreparedSupersede 先冻结旧 stream，再投递已经持久化的收敛操作。
func (s *feishuStream) DeliverPreparedSupersede(ctx context.Context, checkpoint platform.SupersedeCheckpoint) error {
	return s.withCardOperation(func() error {
		s.ioMu.Lock()
		defer s.ioMu.Unlock()

		s.mu.Lock()
		if s.terminal != nil || s.terminalDelivered {
			s.mu.Unlock()
			return nil
		}
		s.closed = true
		s.handoffFrozen = false
		s.handoffPending = nil
		s.cancelPendingUpdate()
		s.cancelPendingPresentation()
		taskCards, cardID := s.taskCards, s.cardID
		var op feishuStreamTerminalOp
		if json.Unmarshal(checkpoint.Payload, &op) == nil && op.UpdateSeq > s.sequence {
			s.sequence = op.UpdateSeq
		}
		s.mu.Unlock()

		if taskCards != nil {
			if op.TaskCard != nil {
				taskCards.upsertTerminalWithSequence(cardID, op.TaskCard.cardOptions(cardID), op.UpdateSeq)
			} else {
				status := cardStatusSuperseded
				if op.Status == cardStatusDetached {
					status = cardStatusDetached
				}
				taskCards.updateAndSnapshot(cardID, status, "", false)
				taskCards.setDurableReferenceChangeHandler(cardID, nil)
			}
		}
		return deliverFeishuSupersedeCheckpoint(ctx, s.cardKit, checkpoint)
	})
}

func (s *feishuStream) deliverPreparedTerminal(ctx context.Context, checkpoint platform.TerminalCheckpoint) error {
	return s.withCardOperation(func() error {
		s.ioMu.Lock()
		defer s.ioMu.Unlock()
		s.mu.Lock()
		if s.terminalDelivered {
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		if err := deliverFeishuTerminalCheckpoint(ctx, s.cardKit, checkpoint); err != nil {
			return err
		}
		s.mu.Lock()
		s.terminalDelivered = true
		s.mu.Unlock()
		return nil
	})
}

// PrepareTerminal 冻结流并导出可跨进程重放的 CardKit 终态操作。
func (s *feishuStream) PrepareTerminal(finalContent string, failed bool) (platform.TerminalCheckpoint, error) {
	state := platform.StreamTerminalCompleted
	if failed {
		state = platform.StreamTerminalFailed
	}
	return s.PrepareTerminalWithState(finalContent, state)
}

// PrepareTerminalWithState 冻结流并保留完成、失败、停止三种终态语义。
func (s *feishuStream) PrepareTerminalWithState(finalContent string, state platform.StreamTerminalState) (platform.TerminalCheckpoint, error) {
	var checkpoint platform.TerminalCheckpoint
	var resultErr error
	err := s.withCardOperation(func() error {
		s.ioMu.Lock()
		defer s.ioMu.Unlock()
		s.mu.Lock()
		if s.terminal != nil {
			checkpoint = *s.terminal
			s.mu.Unlock()
			return nil
		}
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		status := cardStatusDone
		switch state {
		case platform.StreamTerminalCompleted:
		case platform.StreamTerminalFailed:
			status = cardStatusError
		case platform.StreamTerminalStopped:
			status = cardStatusStopped
		default:
			s.mu.Unlock()
			resultErr = fmt.Errorf("unsupported stream terminal state %q", state)
			return nil
		}
		s.closed = true
		s.cancelPendingUpdate()
		s.cancelPendingPresentation()
		s.mu.Unlock()
		op, err := s.prepareTerminalUpdate(status, finalContent)
		if err != nil {
			resultErr = err
			return nil
		}
		payload, err := json.Marshal(op)
		if err != nil {
			resultErr = err
			return nil
		}
		checkpoint = platform.TerminalCheckpoint{Kind: feishuTerminalCheckpointKind, Payload: payload}
		s.mu.Lock()
		s.terminal = &checkpoint
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return platform.TerminalCheckpoint{}, err
	}
	if resultErr != nil {
		return platform.TerminalCheckpoint{}, resultErr
	}
	return checkpoint, nil
}

func (s *feishuStream) prepareTerminalUpdate(status string, content string) (feishuStreamTerminalOp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	opts := cardOptions{
		Status: status, Title: s.title, Summary: s.lastSummary, Content: content,
		InlineActiveStatus: s.inlineActiveStatus,
	}
	if s.preserveTerminalContent {
		opts.Content = strings.TrimSpace(content)
		if opts.Content == "" {
			opts.Content = trimTaskStreamThinkingIndicator(s.lastContent)
		}
		opts.Approvals = append([]string(nil), s.preservedApprovals...)
	}
	if s.taskCards != nil {
		if snapshot, ok := s.taskCards.updateAndSnapshot(s.cardID, status, opts.Content, s.preserveTerminalContent); ok {
			opts = snapshot
		}
	}
	if strings.TrimSpace(opts.Content) == "" && isCompactTerminalStatus(status) {
		opts.Summary = ""
	}
	cardJSON, err := buildCardV2(opts)
	if err != nil {
		return feishuStreamTerminalOp{}, err
	}
	return feishuStreamTerminalOp{
		CardID:           s.cardID,
		DisableSeq:       s.nextSequence(),
		DisableOperation: uuid.NewString(),
		UpdateSeq:        s.nextSequence(),
		UpdateOperation:  uuid.NewString(),
		CardJSON:         cardJSON,
		TaskCard:         taskCardCheckpointFromOptions(opts),
	}, nil
}

func taskCardCheckpointFromOptions(opts cardOptions) *feishuTaskCardCheckpoint {
	if strings.TrimSpace(opts.taskCardID) == "" {
		return nil
	}
	return &feishuTaskCardCheckpoint{
		Title: opts.Title, Status: opts.Status, Content: opts.Content, Summary: opts.Summary,
		Approvals: append([]string(nil), opts.Approvals...), InlineActiveStatus: opts.InlineActiveStatus,
	}
}

func (checkpoint *feishuTaskCardCheckpoint) cardOptions(cardID string) cardOptions {
	if checkpoint == nil {
		return cardOptions{}
	}
	return cardOptions{
		Status: checkpoint.Status, Title: checkpoint.Title, Content: checkpoint.Content,
		Summary: checkpoint.Summary, Approvals: append([]string(nil), checkpoint.Approvals...),
		InlineActiveStatus: checkpoint.InlineActiveStatus, taskCardID: cardID,
	}
}

func trimTaskStreamThinkingIndicator(content string) string {
	content = strings.TrimSpace(content)
	content = strings.TrimSpace(strings.TrimSuffix(content, platform.TaskStreamThinkingIndicator))
	return content
}

func decodeFeishuStreamReference(reference platform.DurableStreamReference) (feishuStreamReferencePayload, error) {
	if reference.Kind != feishuStreamReferenceKind {
		return feishuStreamReferencePayload{}, fmt.Errorf("unsupported Feishu stream reference %q", reference.Kind)
	}
	var payload feishuStreamReferencePayload
	if err := json.Unmarshal(reference.Payload, &payload); err != nil {
		return feishuStreamReferencePayload{}, fmt.Errorf("decode Feishu stream reference: %w", err)
	}
	if strings.TrimSpace(payload.CardID) == "" || strings.TrimSpace(payload.Title) == "" || payload.Sequence <= 0 {
		return feishuStreamReferencePayload{}, fmt.Errorf("invalid Feishu stream reference")
	}
	return payload, nil
}

func normalizeFeishuReferencePresentation(summary, details, legacyContent, legacyPreview string) (string, string) {
	legacyContent = trimTaskStreamThinkingIndicator(legacyContent)
	legacyPreview = trimTaskStreamThinkingIndicator(legacyPreview)
	summary = strings.TrimSpace(summary)
	details = trimTaskStreamThinkingIndicator(details)
	if details == "" {
		details = legacyContent
	}
	if details == "" {
		details = legacyPreview
	}
	if summary == "" {
		summary = legacyContent
	}
	if summary == "" {
		summary = details
	}
	return summary, details
}

func prepareFeishuSupersedeFromReference(reference platform.DurableStreamReference, notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return prepareFeishuStreamFreezeFromReference(reference, notice, operationID, cardStatusSuperseded)
}

func prepareFeishuDetachFromReference(reference platform.DurableStreamReference, notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	return prepareFeishuStreamFreezeFromReference(reference, notice, operationID, cardStatusDetached)
}

func prepareFeishuStreamFreezeFromReference(reference platform.DurableStreamReference, notice string, operationID string, status string) (platform.SupersedeCheckpoint, error) {
	payload, err := decodeFeishuStreamReference(reference)
	if err != nil {
		return platform.SupersedeCheckpoint{}, err
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return platform.SupersedeCheckpoint{}, fmt.Errorf("Feishu supersede operation ID is required")
	}
	summary, details := normalizeFeishuReferencePresentation(payload.Summary, payload.Details, payload.Content, payload.LegacyPreview)
	checkpoint, _, err := buildFeishuFreezeCheckpoint(
		payload.CardID, payload.Title, status, notice,
		summary, details, payload.Approvals,
		payload.Sequence+1, payload.Sequence+2, operationID, true,
	)
	return checkpoint, err
}

// buildFeishuFreezeCheckpoint 统一生成 supersede/detach 的卡片正文与操作号。
// operationID 为空时用于非 durable 兼容路径，操作号保持随机；非空时使用确定性
// 派生，保证内存交接与重启 worker 重放同一 payload 和操作 ID。
func buildFeishuFreezeCheckpoint(cardID string, title string, status string, notice string, summary string, details string, approvals []string, disableSeq int, updateSeq int, operationID string, includeNoticeInTaskCard bool) (platform.SupersedeCheckpoint, cardOptions, error) {
	notice = strings.TrimSpace(notice)
	if notice == "" {
		if status == cardStatusDetached {
			notice = "已解除当前窗口的会话绑定；本地 Codex 任务继续运行。"
		} else {
			notice = defaultSupersededTaskCardNotice
		}
	}
	registryDetails := details
	if !strings.Contains(details, notice) {
		if details == "" {
			details = notice
		} else {
			details += "\n\n---\n\n" + notice
		}
	}
	registryOpts := cardOptions{
		Status: status, Title: title,
		Summary: summary, Content: registryDetails, Approvals: approvals,
		taskCardID: cardID,
	}
	taskCardOpts := registryOpts
	if includeNoticeInTaskCard {
		taskCardOpts.Content = details
	}
	cardOpts := registryOpts
	cardOpts.Content = details
	cardJSON, err := buildCardV2(cardOpts)
	if err != nil {
		return platform.SupersedeCheckpoint{}, cardOptions{}, err
	}
	op := feishuStreamTerminalOp{
		CardID:           cardID,
		Status:           status,
		DisableSeq:       disableSeq,
		DisableOperation: freezeOperationID(operationID, "disable"),
		UpdateSeq:        updateSeq,
		UpdateOperation:  freezeOperationID(operationID, "update"),
		CardJSON:         cardJSON,
		TaskCard:         taskCardCheckpointFromOptions(taskCardOpts),
	}
	checkpointPayload, err := json.Marshal(op)
	if err != nil {
		return platform.SupersedeCheckpoint{}, cardOptions{}, err
	}
	return platform.SupersedeCheckpoint{Kind: feishuSupersedeCheckpointKind, Payload: checkpointPayload}, registryOpts, nil
}

func freezeOperationID(operationID string, phase string) string {
	if strings.TrimSpace(operationID) == "" {
		return uuid.NewString()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(operationID+":"+phase)).String()
}

func deliverFeishuSupersedeCheckpoint(ctx context.Context, client cardKitClient, checkpoint platform.SupersedeCheckpoint) error {
	if checkpoint.Kind != feishuSupersedeCheckpointKind {
		return fmt.Errorf("unsupported Feishu supersede checkpoint %q", checkpoint.Kind)
	}
	if client == nil {
		return fmt.Errorf("CardKit client is unavailable")
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		return fmt.Errorf("decode Feishu supersede checkpoint: %w", err)
	}
	if op.CardID == "" || op.DisableSeq <= 0 || op.UpdateSeq <= op.DisableSeq || op.DisableOperation == "" || op.UpdateOperation == "" || op.CardJSON == "" {
		return fmt.Errorf("invalid Feishu supersede checkpoint")
	}
	idempotent, ok := client.(idempotentCardKitClient)
	if !ok {
		return platform.ErrUnsupported
	}
	disableErr := idempotent.SetStreamingIdempotent(ctx, op.CardID, false, op.DisableSeq, op.DisableOperation)
	updateErr := idempotent.UpdateCardIdempotent(ctx, op.CardID, op.CardJSON, op.UpdateSeq, op.UpdateOperation)
	return firstErr(ignoreCardKitUpdateError(updateErr), ignoreCardKitUpdateError(disableErr))
}

func deliverFeishuTerminalCheckpoint(ctx context.Context, client cardKitClient, checkpoint platform.TerminalCheckpoint) error {
	if checkpoint.Kind != feishuTerminalCheckpointKind {
		return fmt.Errorf("unsupported Feishu terminal checkpoint %q", checkpoint.Kind)
	}
	if client == nil {
		return fmt.Errorf("CardKit client is unavailable")
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		return fmt.Errorf("decode Feishu terminal checkpoint: %w", err)
	}
	if op.CardID == "" || op.DisableSeq <= 0 || op.UpdateSeq <= op.DisableSeq || op.DisableOperation == "" || op.UpdateOperation == "" || op.CardJSON == "" {
		return fmt.Errorf("invalid Feishu terminal checkpoint")
	}
	idempotent, ok := client.(idempotentCardKitClient)
	if !ok {
		return platform.ErrUnsupported
	}
	disableErr := idempotent.SetStreamingIdempotent(ctx, op.CardID, false, op.DisableSeq, op.DisableOperation)
	updateErr := idempotent.UpdateCardIdempotent(ctx, op.CardID, op.CardJSON, op.UpdateSeq, op.UpdateOperation)
	destroyErr := client.DestroyCard(ctx, op.CardID)
	return firstErr(ignoreCardKitUpdateError(updateErr), ignoreCardKitUpdateError(disableErr), destroyErr)
}

func (s *feishuStream) nextSequence() int {
	if s.taskCards != nil {
		s.sequence = s.taskCards.nextSequence(s.cardID, s.sequence)
		return s.sequence
	}
	s.sequence++
	return s.sequence
}

func shouldReenableStreaming(err error) bool {
	code, ok := feishuErrorCode(err)
	return ok && (code == 200850 || code == 300309)
}

func ignoreCardKitUpdateError(err error) error {
	code, ok := feishuErrorCode(err)
	if !ok {
		return err
	}
	switch code {
	case 200400, 200740, 200810, 200937:
		return nil
	default:
		return err
	}
}

func firstErr(errors ...error) error {
	for _, err := range errors {
		if err != nil {
			return err
		}
	}
	return nil
}
