package feishu

import (
	"context"
	"errors"
	"log"

	"github.com/fastclaw-ai/weclaw/platform"
)

var errApprovalCardFrozen = errors.New("approval task card is frozen")

// freezeApprovalRouting 在旧卡操作锁内切换或冻结审批写入路径。
// to 非空时把旧卡的等待/已决审批迁移到后继卡；to 为空时旧卡不再接受审批写入。
func (r *taskCardRegistry) freezeApprovalRouting(from string, to string) {
	if r == nil || from == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.cards[from]
	if old == nil {
		return
	}
	if to == "" || to == from {
		old.approvalFrozen = true
		return
	}
	next := r.cards[to]
	if next == nil {
		old.approvalFrozen = true
		return
	}
	old.approvalSuccessor = to
	if next.waitingApprovals == nil {
		next.waitingApprovals = make(map[string]bool)
	}
	for key := range old.waitingApprovals {
		next.waitingApprovals[key] = true
	}
	if next.resolvedApprovals == nil {
		next.resolvedApprovals = make(map[string]bool)
	}
	for key := range old.resolvedApprovals {
		next.resolvedApprovals[key] = true
		delete(next.waitingApprovals, key)
	}
	old.waitingApprovals = nil
}

func (r *Replier) refreshApprovalWaiting(ctx context.Context, cardID string) {
	if r.taskCards == nil || r.cardKit == nil {
		return
	}
	if err := r.taskCards.withApprovalCardOperation(cardID, func(target string) error {
		opts, ok := r.taskCards.snapshot(target)
		if !ok || opts.WaitingApprovals == 0 || (opts.Status != cardStatusThinking && opts.Status != cardStatusStreaming) {
			return nil
		}
		card, err := buildCardV2(opts)
		if err != nil {
			return err
		}
		return r.cardKit.UpdateCard(ctx, target, card, r.taskCards.nextSequence(target, 0))
	}); err != nil {
		log.Printf("[feishu] failed to refresh private approval wait: %v", err)
	}
}

func (r *Replier) recordPrivateApprovalWaiting(ctx context.Context, choices []platform.Choice, target string) {
	if r.taskCards == nil || target == r.openID || len(choices) == 0 {
		return
	}
	choice := choices[0]
	if !choice.Route.IsGroup || choice.Metadata["approval_key"] == "" {
		return
	}
	err := r.taskCards.withApprovalCardOperation(r.CurrentTaskCardID(), func(cardID string) error {
		opts, sequence, ok := r.taskCards.setApprovalWaiting(cardID, choice.Metadata["approval_key"])
		if !ok {
			return nil
		}
		card, err := buildCardV2(opts)
		if err != nil {
			return err
		}
		return r.cardKit.UpdateCard(ctx, cardID, card, sequence)
	})
	if err != nil {
		log.Printf("[feishu] failed to display private approval wait: %v", err)
	}
}

func (r *taskCardRegistry) setApprovalWaiting(cardID, key string) (cardOptions, int, bool) {
	if r == nil || key == "" {
		return cardOptions{}, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cards[cardID]
	if s == nil || s.resolvedApprovals[key] || (s.status != cardStatusThinking && s.status != cardStatusStreaming) {
		return cardOptions{}, 0, false
	}
	if s.waitingApprovals == nil {
		s.waitingApprovals = make(map[string]bool)
	}
	s.waitingApprovals[key] = true
	s.sequence++
	s.updatedAt = r.nowOrDefault()
	return s.cardOptions(), s.sequence, true
}

func (r *taskCardRegistry) moveApprovalWaiting(from, to string) {
	if r == nil || from == "" || from == to {
		return
	}
	_ = r.withCardOperation(from, func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		old, next := r.cards[from], r.cards[to]
		if old == nil || next == nil || next.approvalSuccessor != "" || (old.status != cardStatusThinking && old.status != cardStatusStreaming && old.status != cardStatusSuperseded) {
			return nil
		}
		old.approvalSuccessor = to
		if next.waitingApprovals == nil {
			next.waitingApprovals = make(map[string]bool)
		}
		for key := range old.waitingApprovals {
			next.waitingApprovals[key] = true
		}
		if next.resolvedApprovals == nil {
			next.resolvedApprovals = make(map[string]bool)
		}
		for key := range old.resolvedApprovals {
			next.resolvedApprovals[key] = true
			delete(next.waitingApprovals, key)
		}
		old.waitingApprovals = nil
		return nil
	})
}

func (r *taskCardRegistry) approvalCardID(cardID string) string {
	if r == nil {
		return cardID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		s := r.cards[cardID]
		if s == nil || s.approvalSuccessor == "" {
			return cardID
		}
		cardID = s.approvalSuccessor
	}
}

// withApprovalCardOperation 解析后继卡后在同一卡操作锁内复核目标。
// 旧卡被冻结且没有后继时拒绝写入，避免交接 checkpoint 落盘后追加更大序号。
func (r *taskCardRegistry) withApprovalCardOperation(cardID string, fn func(string) error) error {
	for {
		target := r.approvalCardID(cardID)
		retry := false
		err := r.withCardOperation(target, func() error {
			if r.approvalCardID(cardID) != target {
				retry = true
				return nil
			}
			if r.approvalCardFrozen(target) {
				return errApprovalCardFrozen
			}
			return fn(target)
		})
		if !retry {
			return err
		}
	}
}

func (r *taskCardRegistry) approvalCardFrozen(cardID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.cards[cardID]
	return state != nil && state.approvalFrozen
}
