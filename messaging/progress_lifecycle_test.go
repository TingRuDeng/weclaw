package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/platform"
)

// handoffTestStream 模拟同时支持交接点冻结、回滚和重放的 adapter stream。
type handoffTestStream struct {
	*reanchorTestStream
	sequence           int
	content            string
	frozen             bool
	handoffCalls       int
	detachCalls        int
	abortCalls         int
	referenceCalls     int
	commitHandoffCalls int
	commitDetachCalls  int
	approvalSuccessor  string
	handoff            platform.SupersedeCheckpoint
	detach             platform.SupersedeCheckpoint
	deliveries         []platform.SupersedeCheckpoint
	deliverErr         error
	events             *reanchorEventRecorder
}

func (s *handoffTestStream) DurableReference() (platform.DurableStreamReference, error) {
	s.mu.Lock()
	s.referenceCalls++
	frozen := s.frozen
	s.mu.Unlock()
	if frozen {
		return platform.DurableStreamReference{}, errors.New("test stream is already frozen")
	}
	payload, err := json.Marshal(map[string]any{"card_id": s.cardID})
	if err != nil {
		return platform.DurableStreamReference{}, err
	}
	return platform.DurableStreamReference{Kind: "test.stream.v1", Payload: payload}, nil
}

func (s *handoffTestStream) Update(_ context.Context, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen {
		return errors.New("test stream is frozen")
	}
	s.updates = append(s.updates, content)
	return nil
}

// advance 模拟旧流在引用导出后、新卡交接前又完成一次进度刷新。
func (s *handoffTestStream) advance(content string) {
	s.mu.Lock()
	s.sequence++
	s.content = content
	s.updates = append(s.updates, content)
	s.mu.Unlock()
	if s.events != nil {
		s.events.record("old-stream-advance")
	}
}

func (s *handoffTestStream) prepareHandoff(notice, operationID, status string) (platform.SupersedeCheckpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == "superseded" {
		s.handoffCalls++
		if s.handoff.Kind != "" {
			return s.handoff, nil
		}
	} else {
		s.detachCalls++
		if s.detach.Kind != "" {
			return s.detach, nil
		}
	}
	if s.frozen {
		return platform.SupersedeCheckpoint{}, errors.New("test stream is already frozen")
	}
	s.frozen = true
	disable := s.sequence + 1
	update := s.sequence + 2
	s.sequence = update
	payload, err := json.Marshal(map[string]any{
		"notice": notice, "operation_id": operationID, "status": status,
		"disable_sequence": disable, "update_sequence": update, "content": s.content,
	})
	if err != nil {
		return platform.SupersedeCheckpoint{}, err
	}
	checkpoint := platform.SupersedeCheckpoint{Kind: "test.supersede.v1", Payload: payload}
	if status == "superseded" {
		s.handoff = checkpoint
	} else {
		s.detach = checkpoint
	}
	return checkpoint, nil
}

func (s *handoffTestStream) PrepareSupersedeAtHandoff(notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	checkpoint, err := s.prepareHandoff(notice, operationID, "superseded")
	if err == nil && s.events != nil {
		s.events.record("handoff-freeze-old")
	}
	return checkpoint, err
}

func (s *handoffTestStream) PrepareDetachAtHandoff(notice string, operationID string) (platform.SupersedeCheckpoint, error) {
	checkpoint, err := s.prepareHandoff(notice, operationID, "detached")
	if err == nil && s.events != nil {
		s.events.record("handoff-detach-old")
	}
	return checkpoint, err
}

func (s *handoffTestStream) CommitSupersedeAtHandoff(notice string, operationID string, successorCardID string, commit func(platform.SupersedeCheckpoint) error) error {
	s.mu.Lock()
	s.commitHandoffCalls++
	s.approvalSuccessor = successorCardID
	s.mu.Unlock()
	checkpoint, err := s.PrepareSupersedeAtHandoff(notice, operationID)
	if err != nil {
		return err
	}
	if err := commit(checkpoint); err != nil {
		s.AbortHandoffFreeze()
		return err
	}
	return nil
}

func (s *handoffTestStream) CommitDetachAtHandoff(notice string, operationID string, commit func(platform.SupersedeCheckpoint) error) error {
	s.mu.Lock()
	s.commitDetachCalls++
	s.mu.Unlock()
	checkpoint, err := s.PrepareDetachAtHandoff(notice, operationID)
	if err != nil {
		return err
	}
	if err := commit(checkpoint); err != nil {
		s.AbortHandoffFreeze()
		return err
	}
	return nil
}

func (s *handoffTestStream) AbortHandoffFreeze() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abortCalls++
	s.frozen = false
	s.handoff = platform.SupersedeCheckpoint{}
	s.detach = platform.SupersedeCheckpoint{}
}

func (s *handoffTestStream) DeliverPreparedSupersede(_ context.Context, checkpoint platform.SupersedeCheckpoint) error {
	s.mu.Lock()
	s.deliveries = append(s.deliveries, checkpoint)
	s.frozen = true
	err := s.deliverErr
	s.mu.Unlock()
	if s.events != nil {
		s.events.record("deliver-old-supersede")
	}
	return err
}

func (s *handoffTestStream) checkpointSnapshot() (platform.SupersedeCheckpoint, platform.SupersedeCheckpoint, bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handoff, s.detach, s.frozen, s.sequence
}

func (s *handoffTestStream) deliverySnapshot() []platform.SupersedeCheckpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]platform.SupersedeCheckpoint(nil), s.deliveries...)
}

func (s *handoffTestStream) callCounts() (handoff, detach, abort, reference int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handoffCalls, s.detachCalls, s.abortCalls, s.referenceCalls
}

func (s *handoffTestStream) commitCallCounts() (supersede, detach int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commitHandoffCalls, s.commitDetachCalls
}

func (s *handoffTestStream) resetCallCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handoffCalls, s.detachCalls, s.abortCalls, s.referenceCalls = 0, 0, 0, 0
	s.commitHandoffCalls, s.commitDetachCalls = 0, 0
}

// handoffTestReplier 让 OpenStream 返回固定的测试 stream，并暴露打开新卡的时机。
type handoffTestReplier struct {
	*reanchorTestReplier
	nextStream platform.Stream
	afterOpen  func()
}

func (r *handoffTestReplier) OpenStream(_ context.Context, opts platform.StreamOptions) (platform.Stream, error) {
	r.mu.Lock()
	r.openCalls++
	r.lastOptions = opts
	if stream, ok := r.nextStream.(*reanchorTestStream); ok && stream.cardID != "" {
		// 与真实 flyweight 一致：新卡创建后立即发布候选卡 ID。
		r.cardID = stream.cardID
	}
	r.mu.Unlock()
	if r.events != nil {
		r.events.record("open-new-card")
	}
	if r.afterOpen != nil {
		r.afterOpen()
	}
	return r.nextStream, nil
}

func newHandoffReanchorFixture(t *testing.T) (*Handler, *terminalOutbox, string, *handoffTestReplier, *handoffTestReplier, func(string, bool) bool, *progressSession) {
	t.Helper()
	h := NewHandler(nil, nil)
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}
	outbox, path := attachTestTerminalOutbox(t, h)
	oldStream := &handoffTestStream{reanchorTestStream: &reanchorTestStream{}}
	oldStream.cardID = "card-old"
	oldStream.sequence = 1
	oldReply := &handoffTestReplier{reanchorTestReplier: newReanchorTestReplier(), nextStream: oldStream}
	oldReply.route = route
	oldReply.cardID = "card-old"
	newReply := &handoffTestReplier{
		reanchorTestReplier: newReanchorTestReplier(),
		nextStream:          &reanchorTestStream{cardID: "card-new"},
	}
	newReply.route = route
	newReply.cardID = "card-new"
	cfg := config.DefaultProgressConfig()
	cfg.Mode = progressModeStream
	cfg.SendAcceptance = boolPtr(false)
	cfg.InitialDelaySeconds = 0
	_, finish, session := h.startProgressSessionForWorkspaceAgentWithHandle(
		context.Background(), oldReply, "", "codex", "/workspace/project-a", "执行任务", cfg,
	)
	if session.recoveryReservation == "" {
		t.Fatal("initial stream recovery reservation was not created")
	}
	oldStream.resetCallCounts()
	return h, outbox, path, oldReply, newReply, finish, session
}

func TestProgressSessionReanchorUsesHandoffCheckpointAndReplaysIt(t *testing.T) {
	_, outbox, _, oldReply, newReply, _, session := newHandoffReanchorFixture(t)
	defer session.stopBackground()
	old := oldReply.nextStream.(*handoffTestStream)
	newStream := newReply.nextStream.(*reanchorTestStream)
	events := &reanchorEventRecorder{}
	old.events = events
	oldReply.events = events
	newReply.events = events

	// 新卡创建成功后才推进旧流，交接冻结必须看到这次最新进度。
	newReply.afterOpen = func() { old.advance("交接前最新进度") }
	const transitionID = "00000000-0000-4000-8000-000000000401"
	result, err := session.reanchor(context.Background(), newReply, progressCardSnapshot{
		summary: "进展 A", text: "进展 A", withPrefix: true,
	}, transitionID)
	if err != nil || !result.Moved || result.SupersedePending {
		t.Fatalf("reanchor result=%#v err=%v", result, err)
	}
	checkpoint, detach, frozen, sequence := old.checkpointSnapshot()
	if checkpoint.Kind == "" || detach.Kind != "" || !frozen {
		t.Fatalf("handoff checkpoint=%#v detach=%#v frozen=%v", checkpoint, detach, frozen)
	}
	var op struct {
		Notice      string `json:"notice"`
		OperationID string `json:"operation_id"`
		Status      string `json:"status"`
		DisableSeq  int    `json:"disable_sequence"`
		UpdateSeq   int    `json:"update_sequence"`
		Content     string `json:"content"`
	}
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if sequence != 4 || op.DisableSeq != 3 || op.UpdateSeq != 4 {
		t.Fatalf("sequence=%d disable=%d update=%d, want final handoff 3/4 after old stream advanced to 2",
			sequence, op.DisableSeq, op.UpdateSeq)
	}
	if op.OperationID != transitionID || !strings.Contains(op.Content, "交接前最新进度") {
		t.Fatalf("checkpoint operation=%#v, want same transition and latest progress", op)
	}
	handoff, detachCalls, abortCalls, referenceCalls := old.callCounts()
	if handoff != 1 || detachCalls != 0 || abortCalls != 0 || referenceCalls != 0 {
		t.Fatalf("handoff=%d detach=%d abort=%d reference=%d, handoff must not export a stale reference",
			handoff, detachCalls, abortCalls, referenceCalls)
	}
	commitSupersede, commitDetach := old.commitCallCounts()
	if commitSupersede != 1 || commitDetach != 0 {
		t.Fatalf("commit supersede=%d detach=%d, want one atomic handoff commit", commitSupersede, commitDetach)
	}
	if old.approvalSuccessor != "card-new" {
		t.Fatalf("approval successor=%q, want candidate card-new inside handoff", old.approvalSuccessor)
	}
	if newStream.supersededCount() != 0 || newStream.completedCount() != 0 {
		t.Fatalf("new stream superseded=%d completed=%d", newStream.supersededCount(), newStream.completedCount())
	}
	deliveries := old.deliverySnapshot()
	if len(deliveries) != 1 || deliveries[0].Kind != checkpoint.Kind || string(deliveries[0].Payload) != string(checkpoint.Payload) {
		t.Fatalf("deliveries=%#v, want exact persisted handoff checkpoint", deliveries)
	}
	if entry := outbox.entryLocked(session.recoveryReservation); entry == nil || len(entry.PendingSupersedes) != 0 {
		t.Fatalf("outbox entry=%#v, delivered supersede should be cleared", entry)
	}

	wantEvents := []string{
		"open-new-card", "old-stream-advance", "handoff-freeze-old",
		"bind-new-card", "deliver-old-supersede",
	}
	gotEvents := events.snapshot()
	if strings.Join(gotEvents, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("events=%#v, want %#v", gotEvents, wantEvents)
	}

	// 重启 worker 与内存交接共用同一 payload；再次重放不得重新冻结或生成新序号。
	repeated, err := old.PrepareSupersedeAtHandoff(progressSupersededNotice, transitionID)
	if err != nil {
		t.Fatalf("repeat handoff checkpoint: %v", err)
	}
	if repeated.Kind != checkpoint.Kind || string(repeated.Payload) != string(checkpoint.Payload) {
		t.Fatalf("repeated checkpoint=%#v, want %#v", repeated, checkpoint)
	}
	if err := old.DeliverPreparedSupersede(context.Background(), repeated); err != nil {
		t.Fatalf("second DeliverPreparedSupersede: %v", err)
	}
	deliveries = old.deliverySnapshot()
	if len(deliveries) != 2 || string(deliveries[1].Payload) != string(deliveries[0].Payload) {
		t.Fatalf("deliveries=%#v, want same payload replayed", deliveries)
	}
	if _, _, _, afterSequence := old.checkpointSnapshot(); afterSequence != 4 {
		t.Fatalf("sequence=%d after replay, want 4 without allocating new operations", afterSequence)
	}
}

func TestProgressSessionReanchorHandoffPersistenceFailureRestoresOldStream(t *testing.T) {
	_, outbox, path, oldReply, newReply, finish, session := newHandoffReanchorFixture(t)
	defer session.stopBackground()
	old := oldReply.nextStream.(*handoffTestStream)
	newStream := newReply.nextStream.(*reanchorTestStream)
	originalPath := outbox.path
	outbox.path = path + "/blocked"
	result, err := session.reanchor(context.Background(), newReply, progressCardSnapshot{
		summary: "进展 A", text: "进展 A", withPrefix: true,
	}, "00000000-0000-4000-8000-000000000402")
	outbox.path = originalPath
	if err == nil || result.Moved {
		t.Fatalf("reanchor result=%#v err=%v, want persistence failure without move", result, err)
	}
	_, _, frozen, _ := old.checkpointSnapshot()
	handoff, detachCalls, abortCalls, referenceCalls := old.callCounts()
	if handoff != 1 || detachCalls != 0 || abortCalls != 1 || frozen {
		t.Fatalf("handoff=%d detach=%d abort=%d frozen=%v, failed persistence must abort the handoff freeze",
			handoff, detachCalls, abortCalls, frozen)
	}
	if referenceCalls != 0 {
		t.Fatalf("reference calls=%d, handoff path must not export a stale reference", referenceCalls)
	}
	if commitSupersede, _ := old.commitCallCounts(); commitSupersede != 1 {
		t.Fatalf("commit calls=%d, want failed atomic handoff persist", commitSupersede)
	}
	if newStream.supersededCount() != 1 {
		t.Fatalf("candidate new card supersede calls=%d, want cleanup", newStream.supersededCount())
	}
	if session.stream != oldReply.nextStream || session.reply != oldReply {
		t.Fatalf("authority moved after failed persistence: stream=%T reply=%T", session.stream, session.reply)
	}
	if !session.send("进展 B") {
		t.Fatal("old stream must accept progress after failed handoff persistence")
	}
	if !finish("最终结果", false) {
		t.Fatal("old stream must accept terminal after failed handoff persistence")
	}
	if updates := old.updateSnapshot(); len(updates) == 0 || !strings.Contains(updates[len(updates)-1], "进展 B") {
		t.Fatalf("old updates=%#v, want resumed progress", updates)
	}
	if old.completedCount() != 1 || newStream.completedCount() != 0 || len(newStream.updateSnapshot()) != 0 {
		t.Fatalf("old completed=%d new completed=%d new updates=%#v",
			old.completedCount(), newStream.completedCount(), newStream.updateSnapshot())
	}
}

func TestProgressSessionDetachUsesHandoffCheckpointForRetry(t *testing.T) {
	_, outbox, _, oldReply, _, _, session := newHandoffReanchorFixture(t)
	defer session.stopBackground()
	old := oldReply.nextStream.(*handoffTestStream)
	old.deliverErr = errors.New("temporary CardKit failure")
	reservationID := session.recoveryReservation
	const notice = "已解除当前窗口的会话绑定；本地 Codex 任务继续运行。"
	if err := session.detachWithoutTerminal(context.Background(), notice); err != nil {
		t.Fatalf("detach: %v", err)
	}
	checkpoint, detachCheckpoint, frozen, _ := old.checkpointSnapshot()
	if checkpoint.Kind != "" || detachCheckpoint.Kind == "" || !frozen {
		t.Fatalf("supersede checkpoint=%#v detach=%#v frozen=%v", checkpoint, detachCheckpoint, frozen)
	}
	handoff, detachCalls, abortCalls, referenceCalls := old.callCounts()
	if handoff != 0 || detachCalls != 1 || abortCalls != 0 || referenceCalls != 0 {
		t.Fatalf("handoff=%d detach=%d abort=%d reference=%d, detach must use handoff without exporting a reference",
			handoff, detachCalls, abortCalls, referenceCalls)
	}
	if commitSupersede, commitDetach := old.commitCallCounts(); commitSupersede != 0 || commitDetach != 1 {
		t.Fatalf("commit supersede=%d detach=%d, want atomic detach handoff", commitSupersede, commitDetach)
	}
	entry := outbox.entryLocked(reservationID)
	if entry == nil || entry.Stream != nil || entry.Checkpoint != nil || len(entry.PendingSupersedes) != 1 {
		t.Fatalf("outbox entry=%#v, want supersede-only retry", entry)
	}
	pending := entry.PendingSupersedes[0]
	if pending.Checkpoint.Kind != detachCheckpoint.Kind || string(pending.Checkpoint.Payload) != string(detachCheckpoint.Payload) {
		t.Fatalf("pending checkpoint=%#v, want persisted handoff checkpoint %#v", pending.Checkpoint, detachCheckpoint)
	}
	var op struct {
		Notice string `json:"notice"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(pending.Checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode pending checkpoint: %v", err)
	}
	if op.Status != "detached" || !strings.Contains(op.Notice, "本地 Codex 任务继续运行") {
		t.Fatalf("detach checkpoint=%#v", op)
	}

	old.deliverErr = nil
	if err := old.DeliverPreparedSupersede(context.Background(), pending.Checkpoint); err != nil {
		t.Fatalf("replay persisted detach checkpoint: %v", err)
	}
	deliveries := old.deliverySnapshot()
	if len(deliveries) != 2 || string(deliveries[0].Payload) != string(deliveries[1].Payload) {
		t.Fatalf("deliveries=%#v, want failed attempt plus identical retry", deliveries)
	}
}

// TestProgressSessionReanchorFailureRestoresReplierTaskCard 验证自动续卡 outbox
// 落盘失败清理候选新卡后，复用同一 replier 的 AskChoices 仍指向原旧卡。
func TestProgressSessionReanchorFailureRestoresReplierTaskCard(t *testing.T) {
	_, outbox, path, _, newReply, _, session := newHandoffReanchorFixture(t)
	defer session.stopBackground()
	originalPath := outbox.path
	outbox.path = path + "/blocked"
	_, err := session.reanchor(context.Background(), newReply, progressCardSnapshot{
		summary: "进展 A", text: "进展 A", withPrefix: true,
	}, "00000000-0000-4000-8000-000000000403")
	outbox.path = originalPath
	if err == nil {
		t.Fatal("reanchor should fail when the outbox cannot persist")
	}
	if got := newReply.CurrentTaskCardID(); got != "card-old" {
		t.Fatalf("current task card=%q, want restored card-old", got)
	}
	if err := newReply.AskChoices(context.Background(), "审批", []platform.Choice{{ID: "allow", Label: "允许"}}); err != nil {
		t.Fatalf("AskChoices: %v", err)
	}
	newReply.mu.Lock()
	asked := newReply.askedCardID
	newReply.mu.Unlock()
	if asked != "card-old" {
		t.Fatalf("AskChoices target=%q, want card-old", asked)
	}
}
