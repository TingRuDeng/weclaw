package messaging

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
)

func denyOnlyApprovalOptions() []agent.ApprovalOption {
	return []agent.ApprovalOption{
		{ID: "deny_once", Name: "拒绝", Kind: "deny"},
	}
}

// TestYoloWithOnlyDenyOptionFallsBackToManualApproval 验证进入审批前已开启 yolo
// 但请求没有 allow 选项时，仍必须展示人工审批而不是提交空决策。
func TestYoloWithOnlyDenyOptionFallsBackToManualApproval(t *testing.T) {
	h := NewHandler(nil, nil)
	h.setYoloMode(approvalModeKey("ou_user", "ou_user"), true)
	reply := newChoiceRequestCaptureReplier()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result := startApprovalForTest(ctx, h, reply, agent.ApprovalRequest{
		RequestID: "deny-only-before-yolo", Options: denyOnlyApprovalOptions(),
	})
	request := reply.waitChoiceRequest(t, ctx)
	key := approvalKeyFromChoices(request.choices)
	if key == "" {
		t.Fatal("人工审批卡缺少 approval key")
	}
	if !h.consumePendingApprovalForKey("ou_user", key, "deny_once") {
		t.Fatal("人工审批未能消费拒绝选项")
	}
	select {
	case got := <-result:
		if got != "deny_once" {
			t.Fatalf("approval result=%q, want deny_once", got)
		}
	case <-ctx.Done():
		t.Fatal("拒绝选项提交后审批未返回")
	}
}

// TestYoloSwitchDuringRegistrationWithOnlyDenyOptionStaysManual 覆盖初始检查后、
// 注册完成后恰好切到 yolo 的窗口；空 allow 决策仍不能绕过人工审批。
func TestYoloSwitchDuringRegistrationWithOnlyDenyOptionStaysManual(t *testing.T) {
	h := NewHandler(nil, nil)
	reply := newChoiceRequestCaptureReplier()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	registered := make(chan struct{})
	release := make(chan struct{})
	pendingApprovalRegistrationHook = func() {
		close(registered)
		<-release
	}
	t.Cleanup(func() { pendingApprovalRegistrationHook = nil })

	result := startApprovalForTest(ctx, h, reply, agent.ApprovalRequest{
		RequestID: "deny-only-switch", Options: denyOnlyApprovalOptions(),
	})
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("审批未完成注册")
	}
	h.setYoloMode(approvalModeKey("ou_user", "ou_user"), true)
	close(release)

	request := reply.waitChoiceRequest(t, ctx)
	key := approvalKeyFromChoices(request.choices)
	if key == "" {
		t.Fatal("切换到 yolo 后仍应展示人工审批卡")
	}
	if !h.consumePendingApprovalForKey("ou_user", key, "deny_once") {
		t.Fatal("人工审批未能消费拒绝选项")
	}
	select {
	case got := <-result:
		if got != "deny_once" {
			t.Fatalf("approval result=%q, want deny_once", got)
		}
	case <-ctx.Done():
		t.Fatal("拒绝选项提交后审批未返回")
	}
}

// TestPendingApprovalPublishesCompleteStateBeforeReview 验证发布后并发 review
// 第一次读取就能拿到状态探测函数，而不是看到半初始化的 pending。
func TestPendingApprovalPublishesCompleteStateBeforeReview(t *testing.T) {
	h := NewHandler(nil, nil)
	reply := newChoiceRequestCaptureReplier()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	registered := make(chan struct{})
	release := make(chan struct{})
	pendingApprovalRegistrationHook = func() {
		close(registered)
		<-release
	}
	t.Cleanup(func() { pendingApprovalRegistrationHook = nil })

	var probeCalls atomic.Int32
	result := startApprovalForTest(ctx, h, reply, agent.ApprovalRequest{
		RequestID: "complete-before-review",
		Options: []agent.ApprovalOption{
			{ID: "allow_once", Name: "允许", Kind: "allow"},
			{ID: "deny_once", Name: "拒绝", Kind: "deny"},
		},
		StateProbe: func(context.Context) (agent.ApprovalRequestState, error) {
			probeCalls.Add(1)
			return agent.ApprovalRequestStatePending, nil
		},
	})
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("审批未完成注册")
	}

	if state := h.reviewPendingApprovalForRoute(ctx, "ou_user", "ou_user"); state != pendingApprovalRouteWaiting {
		t.Fatalf("review state=%v, want waiting with complete probe", state)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("probe calls=%d, want one probe on first review", got)
	}

	close(release)
	request := reply.waitChoiceRequest(t, ctx)
	key := approvalKeyFromChoices(request.choices)
	if !h.consumePendingApprovalForKey("ou_user", key, "allow_once") {
		t.Fatal("审批未能消费允许选项")
	}
	select {
	case got := <-result:
		if got != "allow_once" {
			t.Fatalf("approval result=%q, want allow_once", got)
		}
	case <-ctx.Done():
		t.Fatal("允许选项提交后审批未返回")
	}
}

// TestYoloSwitchAfterRegistrationUsesConcurrentDenial 验证注册后切到 YOLO 时，
// 若用户或状态探针已抢先解决该审批，必须返回实际拒绝结果而不是强行 allow。
func TestYoloSwitchAfterRegistrationUsesConcurrentDenial(t *testing.T) {
	h := NewHandler(nil, nil)
	reply := newChoiceRequestCaptureReplier()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pendingApprovalRegistrationHook = func() {
		h.setYoloMode(approvalModeKey("ou_user", "ou_user"), true)
		h.pendingApprovalsMu.Lock()
		var pending *pendingApproval
		for _, item := range h.pendingApprovals {
			pending = item
			break
		}
		h.pendingApprovalsMu.Unlock()
		if pending == nil {
			t.Error("registered pending approval not found")
			return
		}
		if !deliverPendingApprovalChoice(pending, "deny_once") {
			t.Error("concurrent denial was not delivered")
		}
	}
	t.Cleanup(func() { pendingApprovalRegistrationHook = nil })

	result := startApprovalForTest(ctx, h, reply, agent.ApprovalRequest{
		RequestID: "yolo-concurrent-denial",
		Options: []agent.ApprovalOption{
			{ID: "allow_once", Name: "允许", Kind: "allow"},
			{ID: "deny_once", Name: "拒绝", Kind: "deny"},
		},
	})
	select {
	case got := <-result:
		if got != "deny_once" {
			t.Fatalf("approval result=%q, want actual concurrent denial", got)
		}
	case <-ctx.Done():
		t.Fatal("approval did not return the concurrent denial")
	}
}
