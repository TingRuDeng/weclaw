package feishu

import (
	"strings"
	"sync"
	"time"
)

const taskCardRecordTTL = 30 * time.Minute

type taskCardRegistry struct {
	mu      sync.Mutex
	opsMu   sync.Mutex
	cards   map[string]*taskCardState
	now     func() time.Time
	cardOps *cardKitOperationCoordinator
}

type taskCardState struct {
	taskCardID         string
	title              string
	status             string
	content            string
	summary            string
	approvals          []string
	waitingApprovals   map[string]bool
	resolvedApprovals  map[string]bool
	approvalSuccessor  string
	approvalFrozen     bool
	sequence           int
	approvalPanelID    string
	approvalPanelSeq   int
	approvalPanelRows  []approvalPanelItem
	inlineActiveStatus bool
	recoveryChanged    func()
	updatedAt          time.Time
}

func newTaskCardRegistry() *taskCardRegistry {
	return &taskCardRegistry{
		cards:   make(map[string]*taskCardState),
		now:     time.Now,
		cardOps: newCardKitOperationCoordinator(),
	}
}

func (r *taskCardRegistry) withCardOperation(cardID string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if r == nil {
		return fn()
	}
	r.opsMu.Lock()
	if r.cardOps == nil {
		r.cardOps = newCardKitOperationCoordinator()
	}
	ops := r.cardOps
	r.opsMu.Unlock()
	return ops.with(cardID, fn)
}

func (r *taskCardRegistry) record(cardID string, opts cardOptions) {
	r.recordWithSequence(cardID, opts, 0)
}

func (r *taskCardRegistry) recordWithSequence(cardID string, opts cardOptions, sequence int) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return
	}
	if sequence < 0 {
		sequence = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.purgeLocked()
	r.cards[cardID] = &taskCardState{
		taskCardID:         cardID,
		title:              opts.Title,
		status:             normalizeCardStatus(opts.Status),
		content:            opts.Content,
		summary:            opts.Summary,
		approvals:          append([]string(nil), opts.Approvals...),
		sequence:           sequence,
		inlineActiveStatus: opts.InlineActiveStatus,
		updatedAt:          r.nowOrDefault(),
	}
}

func (r *taskCardRegistry) upsertTerminalWithSequence(cardID string, opts cardOptions, sequence int) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return
	}
	if sequence < 0 {
		sequence = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.purgeLocked()
	state := r.cards[cardID]
	if state == nil {
		r.cards[cardID] = &taskCardState{
			taskCardID:         cardID,
			title:              opts.Title,
			status:             normalizeCardStatus(opts.Status),
			content:            opts.Content,
			summary:            opts.Summary,
			approvals:          append([]string(nil), opts.Approvals...),
			sequence:           sequence,
			inlineActiveStatus: opts.InlineActiveStatus,
			updatedAt:          r.nowOrDefault(),
		}
		return
	}
	if strings.TrimSpace(opts.Title) != "" {
		state.title = opts.Title
	}
	if strings.TrimSpace(opts.Status) != "" {
		state.status = normalizeCardStatus(opts.Status)
	}
	state.content = opts.Content
	state.summary = opts.Summary
	state.approvals = append([]string(nil), opts.Approvals...)
	state.inlineActiveStatus = opts.InlineActiveStatus
	state.waitingApprovals = nil
	state.recoveryChanged = nil
	if sequence > state.sequence {
		state.sequence = sequence
	}
	state.updatedAt = r.nowOrDefault()
}

func (r *taskCardRegistry) updateContent(cardID string, content string) {
	r.update(cardID, "", content)
}

func (r *taskCardRegistry) snapshot(cardID string) (cardOptions, bool) {
	opts, _, ok := r.snapshotWithSequence(cardID)
	return opts, ok
}

func (r *taskCardRegistry) snapshotWithSequence(cardID string) (cardOptions, int, bool) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return cardOptions{}, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return cardOptions{}, 0, false
	}
	return state.cardOptions(), state.sequence, true
}

func (r *taskCardRegistry) setDurableReferenceChangeHandler(cardID string, handler func()) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return
	}
	r.mu.Lock()
	if state := r.cards[cardID]; state != nil {
		state.recoveryChanged = handler
	}
	r.mu.Unlock()
}

func (r *taskCardRegistry) notifyDurableReferenceChange(cardID string) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return
	}
	r.mu.Lock()
	state := r.cards[cardID]
	var handler func()
	if state != nil {
		handler = state.recoveryChanged
	}
	r.mu.Unlock()
	if handler != nil {
		handler()
	}
}

func (r *taskCardRegistry) updateContentWithSequence(cardID string, content string) (cardOptions, int, bool) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return cardOptions{}, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return cardOptions{}, 0, false
	}
	state.content = content
	state.sequence++
	state.updatedAt = r.nowOrDefault()
	return state.cardOptions(), state.sequence, true
}

func (r *taskCardRegistry) updatePresentationWithSequence(cardID, summary, content string) (cardOptions, int, bool) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return cardOptions{}, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return cardOptions{}, 0, false
	}
	state.summary, state.content = summary, content
	state.sequence++
	state.updatedAt = r.nowOrDefault()
	return state.cardOptions(), state.sequence, true
}

func (r *taskCardRegistry) update(cardID string, status string, content string) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return
	}
	if strings.TrimSpace(status) != "" {
		state.status = normalizeCardStatus(status)
		if isCompactTerminalStatus(state.status) || state.status == cardStatusDetached {
			state.waitingApprovals = nil
		}
	}
	if strings.TrimSpace(content) != "" {
		state.content = content
	}
	state.updatedAt = r.nowOrDefault()
}

func (r *taskCardRegistry) updateAndSnapshot(cardID string, status string, content string, replaceContent bool) (cardOptions, bool) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return cardOptions{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return cardOptions{}, false
	}
	if strings.TrimSpace(status) != "" {
		normalized := normalizeCardStatus(status)
		state.status = normalized
		if isCompactTerminalStatus(normalized) || normalized == cardStatusDetached {
			state.waitingApprovals = nil
		}
		terminalDisplay := normalized == cardStatusDone || normalized == cardStatusError || normalized == cardStatusStopped ||
			normalized == cardStatusSuperseded || normalized == cardStatusDetached
		if terminalDisplay {
			state.content = trimTaskStreamThinkingIndicator(state.content)
		}
		if replaceContent && (normalized == cardStatusDone || normalized == cardStatusError || normalized == cardStatusStopped) {
			state.content = strings.TrimSpace(content)
			if state.content == "" {
				state.summary = ""
			}
		} else if normalized == cardStatusSuperseded && strings.TrimSpace(content) != "" {
			state.content = content
		}
		if terminalDisplay {
			state.recoveryChanged = nil
		}
	} else if strings.TrimSpace(content) != "" {
		state.content = content
	}
	state.updatedAt = r.nowOrDefault()
	return state.cardOptions(), true
}

func (r *taskCardRegistry) addApproval(cardID string, action parsedCardAction) (cardOptions, bool) {
	opts, _, ok := r.addApprovalWithSequence(cardID, action)
	if ok {
		r.notifyDurableReferenceChange(cardID)
	}
	return opts, ok
}

// addApprovalWithSequence 只修改 registry；调用方必须在同卡 CardKit 操作锁
// 释放后通知 recovery 变化，否则回调进入 progressSession 时会与并发进度更新形成反向锁序。
func (r *taskCardRegistry) addApprovalWithSequence(cardID string, action parsedCardAction) (cardOptions, int, bool) {
	if r == nil || strings.TrimSpace(cardID) == "" {
		return cardOptions{}, 0, false
	}
	r.mu.Lock()
	state := r.cards[cardID]
	if state == nil {
		r.mu.Unlock()
		return cardOptions{}, 0, false
	}
	if action.Approval == "" || !state.resolvedApprovals[action.Approval] {
		state.approvals = append(state.approvals, approvalRecordLine(action))
	}
	if action.Approval != "" {
		if state.resolvedApprovals == nil {
			state.resolvedApprovals = make(map[string]bool)
		}
		state.resolvedApprovals[action.Approval] = true
	}
	delete(state.waitingApprovals, action.Approval)
	state.sequence++
	state.updatedAt = r.nowOrDefault()
	opts := state.cardOptions()
	sequence := state.sequence
	r.mu.Unlock()
	return opts, sequence, true
}

func (r *taskCardRegistry) nextSequence(cardID string, current int) int {
	next := current + 1
	if r == nil || strings.TrimSpace(cardID) == "" {
		return next
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	if state == nil {
		return next
	}
	if state.sequence < current {
		state.sequence = current
	}
	state.sequence++
	state.updatedAt = r.nowOrDefault()
	return state.sequence
}

func (s *taskCardState) cardOptions() cardOptions {
	return cardOptions{
		Status:             s.status,
		Title:              s.title,
		Content:            s.content,
		Summary:            s.summary,
		Approvals:          append([]string(nil), s.approvals...),
		WaitingApprovals:   len(s.waitingApprovals),
		InlineActiveStatus: s.inlineActiveStatus,
		taskCardID:         s.taskCardID,
	}
}

func (r *taskCardRegistry) purgeLocked() {
	now := r.nowOrDefault()
	for cardID, state := range r.cards {
		if state.status == cardStatusThinking || state.status == cardStatusStreaming {
			continue
		}
		if now.Sub(state.updatedAt) > taskCardRecordTTL {
			delete(r.cards, cardID)
		}
	}
}

func (r *taskCardRegistry) nowOrDefault() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func approvalRecordLine(action parsedCardAction) string {
	status, _ := approvalHandledStatus(action)
	label := strings.TrimSpace(action.Label)
	if label == "" {
		label = strings.TrimSpace(action.Choice)
	}
	line := status
	if label != "" {
		line += "：" + label
	}
	if summary := strings.TrimSpace(action.Summary); summary != "" {
		line += "\n" + summary
	}
	return line
}
