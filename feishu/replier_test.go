package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/platform"
)

type fakeMessageSender struct {
	texts          []string
	images         []string
	files          []string
	cards          []string
	patchCards     []string
	sendCardErrors []error
}

type fakeIdempotentMessageSender struct {
	fakeMessageSender
	sendOperations     []string
	sendCardOperations []string
	sendCardJSONs      []string
	seen               map[string]bool
}

func (f *fakeIdempotentMessageSender) SendTextIdempotent(ctx context.Context, openID string, text string, operationID string) error {
	f.sendOperations = append(f.sendOperations, operationID)
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	if f.seen[operationID] {
		return nil
	}
	f.seen[operationID] = true
	return f.SendText(ctx, openID, text)
}

func (f *fakeIdempotentMessageSender) SendCardJSONIdempotent(_ context.Context, openID string, cardJSON string, operationID string) error {
	f.sendCardOperations = append(f.sendCardOperations, operationID)
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	if f.seen[operationID] {
		return nil
	}
	f.seen[operationID] = true
	f.sendCardJSONs = append(f.sendCardJSONs, openID+":"+cardJSON)
	return nil
}

func TestReplierCapabilitiesRequireCardKitForStreaming(t *testing.T) {
	withoutCardKit := NewReplier(nil, "ou_user").Capabilities()
	if withoutCardKit.Streaming || withoutCardKit.FinalReplyOutsideStream || withoutCardKit.StreamCompletionNotification {
		t.Fatalf("capabilities without CardKit = %#v", withoutCardKit)
	}

	withCardKit := NewReplier(nil, "ou_user", &fakeCardKitClient{}).Capabilities()
	if !withCardKit.Streaming || !withCardKit.FinalReplyOutsideStream {
		t.Fatalf("capabilities with CardKit = %#v", withCardKit)
	}
	if withCardKit.StreamCompletionNotification {
		t.Fatalf("independent final result must replace redundant completion notification: %#v", withCardKit)
	}
}

// SendText 记录测试发送的文本。
func (f *fakeMessageSender) SendText(ctx context.Context, openID string, text string) error {
	f.texts = append(f.texts, openID+":"+text)
	return nil
}

// SendImage 记录测试发送的图片路径。
func (f *fakeMessageSender) SendImage(ctx context.Context, openID string, localPath string) error {
	f.images = append(f.images, openID+":"+localPath)
	return nil
}

func (f *fakeMessageSender) SendFile(ctx context.Context, openID string, localPath string) error {
	f.files = append(f.files, openID+":"+localPath)
	return nil
}

// SendCard 记录测试发送的卡片 ID。
func (f *fakeMessageSender) SendCard(ctx context.Context, openID string, cardID string) error {
	f.cards = append(f.cards, openID+":"+cardID)
	if len(f.sendCardErrors) > 0 {
		err := f.sendCardErrors[0]
		f.sendCardErrors = f.sendCardErrors[1:]
		return err
	}
	return nil
}

// PatchCard 记录原消息卡片更新。
func (f *fakeMessageSender) PatchCard(_ context.Context, messageID string, cardJSON string) error {
	f.patchCards = append(f.patchCards, messageID+":"+cardJSON)
	return nil
}

func TestReplierSendTextSplitsLongText(t *testing.T) {
	sender := &fakeMessageSender{}
	reply := NewReplier(sender, "ou_user")
	text := strings.Repeat("你", feishuTextChunkRunes+1)

	if err := reply.SendText(context.Background(), text); err != nil {
		t.Fatalf("SendText error: %v", err)
	}
	if len(sender.texts) != 2 {
		t.Fatalf("texts=%d, want 2 chunks", len(sender.texts))
	}
}

func TestReplierSendTextIdempotentUsesStableFeishuUUID(t *testing.T) {
	sender := &fakeIdempotentMessageSender{}
	reply := NewReplier(sender, "oc_group")
	for attempt := 0; attempt < 2; attempt++ {
		if err := reply.SendTextIdempotent(context.Background(), "终态通知", "delivery-1:notification"); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if len(sender.sendOperations) != 2 || sender.sendOperations[0] == "" || sender.sendOperations[0] != sender.sendOperations[1] {
		t.Fatalf("send operations=%#v", sender.sendOperations)
	}
	if len(sender.texts) != 1 || sender.texts[0] != "oc_group:终态通知" {
		t.Fatalf("texts=%#v, want one deduplicated message", sender.texts)
	}
}

func TestReplierSendTextIdempotentRejectsNonIdempotentSender(t *testing.T) {
	sender := &fakeMessageSender{}
	reply := NewReplier(sender, "oc_group")

	err := reply.SendTextIdempotent(context.Background(), "终态通知", "delivery-1:notification")

	if !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("err=%v, want ErrUnsupported", err)
	}
	if len(sender.texts) != 0 {
		t.Fatalf("non-idempotent sender must not be called: texts=%#v", sender.texts)
	}
}

func TestFeishuPrepareSupersedeFromLegacyReferenceUsesContentFallback(t *testing.T) {
	reply := NewReplier(nil, "oc_chat", &fakeIdempotentCardKitClient{})
	reference := platform.DurableStreamReference{
		Kind:    feishuStreamReferenceKind,
		Payload: json.RawMessage(`{"card_id":"card-legacy","title":"Codex","sequence":3,"content":"旧版已展示进度","approvals":["允许本次：命令：date"]}`),
	}
	checkpoint, err := reply.PrepareSupersedeFromReference(reference, "已在下方新卡继续展示。", "reanchor-legacy")
	if err != nil {
		t.Fatalf("PrepareSupersedeFromReference: %v", err)
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if op.CardID != "card-legacy" || op.DisableSeq != 4 || op.UpdateSeq != 5 {
		t.Fatalf("operation=%#v", op)
	}
	if !strings.Contains(op.CardJSON, "旧版已展示进度") || !strings.Contains(op.CardJSON, "命令：date") {
		t.Fatalf("card=%q, want legacy content fallback and approvals", op.CardJSON)
	}
}

func TestReplierSendResultIdempotentUsesStableMarkdownCardUUID(t *testing.T) {
	sender := &fakeIdempotentMessageSender{}
	reply := NewReplier(sender, "oc_group")
	result := platform.TerminalResult{
		Title: "Codex · jumpserver",
		Text:  "### 次级问题 #11\n\n请检查结论。",
		State: platform.StreamTerminalCompleted,
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := reply.SendResultIdempotent(context.Background(), result, "delivery-1:result"); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if len(sender.sendCardOperations) != 2 || sender.sendCardOperations[0] == "" ||
		sender.sendCardOperations[0] != sender.sendCardOperations[1] {
		t.Fatalf("send card operations=%#v", sender.sendCardOperations)
	}
	if len(sender.sendCardJSONs) != 1 {
		t.Fatalf("send cards=%d, want one deduplicated card", len(sender.sendCardJSONs))
	}
	raw := strings.TrimPrefix(sender.sendCardJSONs[0], "oc_group:")
	card := parseResultCard(t, raw)
	if got := resultCardHeaderTitle(t, card); got != "Codex · jumpserver · 最终结果" {
		t.Fatalf("title=%q", got)
	}
	if markdown := resultCardMainMarkdown(t, card); !strings.Contains(markdown, "### 次级问题 #11") {
		t.Fatalf("markdown=%q", markdown)
	}
}

func TestReplierSendResultIdempotentRejectsNonIdempotentSender(t *testing.T) {
	sender := &fakeMessageSender{}
	reply := NewReplier(sender, "oc_group")

	err := reply.SendResultIdempotent(context.Background(), platform.TerminalResult{
		Title: "Codex", Text: "结果", State: platform.StreamTerminalCompleted,
	}, "delivery-1:result")

	if !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("err=%v, want ErrUnsupported", err)
	}
	if len(sender.texts) != 0 || len(sender.cards) != 0 {
		t.Fatalf("non-idempotent sender must not be called: %#v", sender)
	}
}

func TestReplierSendImageUsesSender(t *testing.T) {
	sender := &fakeMessageSender{}
	reply := NewReplier(sender, "ou_user")

	if err := reply.SendImage(context.Background(), "/tmp/a.png"); err != nil {
		t.Fatalf("SendImage error: %v", err)
	}
	if len(sender.images) != 1 || sender.images[0] != "ou_user:/tmp/a.png" {
		t.Fatalf("images=%#v, want image path", sender.images)
	}
}

func TestReplierAskChoicesSendsCardWhenCardKitAvailable(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardID: "card-choice"}
	reply := NewReplier(sender, "ou_user", cardKit)

	err := reply.AskChoices(context.Background(), "请选择", []platform.Choice{{ID: "1", Label: "继续"}})

	if err != nil {
		t.Fatalf("AskChoices error: %v", err)
	}
	if len(cardKit.createdCards) != 1 {
		t.Fatalf("createdCards=%d, want 1", len(cardKit.createdCards))
	}
	if len(sender.cards) != 1 || sender.cards[0] != "ou_user:card-choice" {
		t.Fatalf("cards=%#v, want sent choice card", sender.cards)
	}
	if len(sender.texts) != 0 {
		t.Fatalf("texts=%#v, want no text fallback", sender.texts)
	}
}

func TestReplierApprovalCardStillSendsToOwner(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardID: "card-approval"}
	reply := NewReplier(sender, "oc_group", cardKit)

	err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), []platform.Choice{{
		ID:    "accept",
		Label: "允许",
		Metadata: map[string]string{
			"approval_key":        "approval-1",
			approvalOwnerValueKey: "ou_owner",
		},
	}})

	if err != nil {
		t.Fatalf("AskChoices error: %v", err)
	}
	if len(sender.cards) != 1 || sender.cards[0] != "ou_owner:card-approval" {
		t.Fatalf("cards=%#v, want approval owner card", sender.cards)
	}
}

func TestReplierAskChoicesIncludesCurrentTaskCardID(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardIDs: []string{"card-task-1", "card-panel-1"}}
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, newTaskCardRegistry())

	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"})
	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	if stream == nil || reply.CurrentTaskCardID() != "card-task-1" {
		t.Fatalf("current task card=%q, want card-task-1", reply.CurrentTaskCardID())
	}
	err = reply.AskChoices(context.Background(), "Codex 请求执行敏感操作，请确认：\n\n{\"cmd\":\"date\"}", []platform.Choice{{ID: "accept", Label: "accept"}})
	if err != nil {
		t.Fatalf("AskChoices error: %v", err)
	}
	if len(cardKit.createdCards) != 2 {
		t.Fatalf("createdCards=%d, want task card and approval card", len(cardKit.createdCards))
	}
	card := decodeCardJSON(t, cardKit.createdCards[1])
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	value := elements[2].(map[string]any)["value"].(map[string]any)
	if value["task_card_id"] != "card-task-1" {
		t.Fatalf("button value=%#v, want task card id", value)
	}
	if value["approval_panel"] != "1" {
		t.Fatalf("button value=%#v, want approval panel marker", value)
	}
}

func TestReplierAskChoicesSendsApprovalToOwner(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardIDs: []string{"card-task-1", "card-panel-1"}}
	reply := newReplierWithTaskCards(sender, "oc_group", cardKit, newTaskCardRegistry())
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}

	err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), []platform.Choice{{
		ID:       "accept",
		Label:    "允许本次",
		Metadata: map[string]string{"approval_key": "approval-1", "approval_owner": "ou_user"},
	}})

	if err != nil {
		t.Fatalf("AskChoices error: %v", err)
	}
	if len(sender.cards) != 2 || sender.cards[1] != "ou_user:card-panel-1" {
		t.Fatalf("sent cards=%#v, want approval panel sent to owner", sender.cards)
	}
	panel := decodeCardJSON(t, cardKit.createdCards[1])
	body := panel["body"].(map[string]any)
	elements := body["elements"].([]any)
	value := elements[2].(map[string]any)["value"].(map[string]any)
	if value["approval_owner"] != "ou_user" {
		t.Fatalf("button value=%#v, want approval owner", value)
	}
}

func TestReplierAskChoicesAggregatesApprovalsIntoOnePanel(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardIDs: []string{"card-task-1", "card-panel-1"}}
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, newTaskCardRegistry())
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}

	err := reply.AskChoices(context.Background(), "Codex 请求执行敏感操作，请确认：\n\n{\"cmd\":\"date\"}", []platform.Choice{{
		ID:       "accept",
		Label:    "允许本次",
		Metadata: map[string]string{"approval_key": "approval-1"},
	}})
	if err != nil {
		t.Fatalf("first AskChoices error: %v", err)
	}
	err = reply.AskChoices(context.Background(), "Codex 请求执行敏感操作，请确认：\n\n{\"cmd\":\"pwd\"}", []platform.Choice{{
		ID:       "accept",
		Label:    "允许本次",
		Metadata: map[string]string{"approval_key": "approval-2"},
	}})
	if err != nil {
		t.Fatalf("second AskChoices error: %v", err)
	}

	if len(sender.cards) != 2 || sender.cards[1] != "ou_user:card-panel-1" {
		t.Fatalf("sent cards=%#v, want task card and one approval panel", sender.cards)
	}
	if cardKit.updateCountFor("card-panel-1") != 1 {
		t.Fatalf("updated card ids=%#v, want update existing approval panel", cardKit.updateCardIDs)
	}
	panel := decodeCardJSON(t, cardKit.updateCards[0])
	body := panel["body"].(map[string]any)
	content := body["elements"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "待处理审批：2 个") {
		t.Fatalf("panel content=%q, want two pending approvals", content)
	}
}

func TestReplierAskChoicesRollsBackPanelItemWhenUpdateFails(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{
		cardIDs:      []string{"card-task-1", "card-panel-1", "card-fallback-1"},
		updateErrors: []error{context.Canceled},
	}
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, newTaskCardRegistry())
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	if err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), approvalChoiceForTest("approval-1")); err != nil {
		t.Fatalf("first AskChoices error: %v", err)
	}
	if err := reply.AskChoices(context.Background(), approvalPromptForTest("pwd"), approvalChoiceForTest("approval-2")); err != nil {
		t.Fatalf("second AskChoices error: %v", err)
	}
	if err := reply.AskChoices(context.Background(), approvalPromptForTest("whoami"), approvalChoiceForTest("approval-3")); err != nil {
		t.Fatalf("third AskChoices error: %v", err)
	}

	if len(sender.cards) != 3 || sender.cards[2] != "ou_user:card-fallback-1" {
		t.Fatalf("sent cards=%#v, want fallback independent approval card", sender.cards)
	}
	if cardKit.updateCountFor("card-panel-1") != 2 {
		t.Fatalf("updated card ids=%#v, want failed update plus later success", cardKit.updateCardIDs)
	}
	panel := decodeCardJSON(t, cardKit.updateCards[1])
	body := panel["body"].(map[string]any)
	content := approvalPanelContentForTest(body)
	if !strings.Contains(content, "待处理审批：2 个") || strings.Contains(content, "pwd") {
		t.Fatalf("panel content=%q, want rollback of failed second approval", content)
	}
}

func TestReplierApprovalPanelCreateFailureDoesNotBindGhostCard(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{
		cardIDs: []string{"card-task-1", "card-fallback-1"},
	}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, registry)
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	cardKit.createErrors = []error{errors.New("create card failed")}

	if err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), approvalChoiceForTest("approval-1")); err != nil {
		t.Fatalf("AskChoices error: %v", err)
	}

	registry.mu.Lock()
	state := registry.cards["card-task-1"]
	panelID := state.approvalPanelID
	rows := len(state.approvalPanelRows)
	registry.mu.Unlock()
	if panelID != "" {
		t.Fatalf("approval panel id=%q, want no bound ghost card", panelID)
	}
	if rows != 0 {
		t.Fatalf("approval panel rows=%d, want failed row removed", rows)
	}
	if len(sender.cards) != 2 || sender.cards[1] != "ou_user:card-fallback-1" {
		t.Fatalf("sent cards=%#v, want independent fallback approval card", sender.cards)
	}
}

func TestReplierApprovalPanelSendFailureDoesNotBindCard(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardIDs: []string{"card-task-1", "card-panel-1"}}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, registry)
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	sender.sendCardErrors = []error{errors.New("send result unknown")}

	err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), approvalChoiceForTest("approval-1"))
	if err == nil {
		t.Fatal("AskChoices must surface unknown send result")
	}

	registry.mu.Lock()
	state := registry.cards["card-task-1"]
	panelID := state.approvalPanelID
	rows := len(state.approvalPanelRows)
	registry.mu.Unlock()
	if panelID != "" {
		t.Fatalf("approval panel id=%q, want no bind after unknown send result", panelID)
	}
	if rows != 0 {
		t.Fatalf("approval panel rows=%d, want failed row removed", rows)
	}
	if len(cardKit.createdCards) != 2 {
		t.Fatalf("created cards=%d, want task card and one panel create without retry", len(cardKit.createdCards))
	}
}

type approvalPanelBindFailSender struct {
	fakeMessageSender
	registry   *taskCardRegistry
	taskCardID string
	armed      bool
}

func (s *approvalPanelBindFailSender) SendCard(ctx context.Context, openID string, cardID string) error {
	if err := s.fakeMessageSender.SendCard(ctx, openID, cardID); err != nil {
		return err
	}
	if s.armed {
		s.registry.mu.Lock()
		delete(s.registry.cards, s.taskCardID)
		s.registry.mu.Unlock()
	}
	return nil
}

func TestReplierApprovalPanelBindFailureDoesNotSendFallbackCard(t *testing.T) {
	registry := newTaskCardRegistry()
	sender := &approvalPanelBindFailSender{registry: registry, taskCardID: "card-task-1"}
	cardKit := &fakeCardKitClient{cardIDs: []string{"card-task-1", "card-panel-1", "card-fallback-1"}}
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, registry)
	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	sender.armed = true

	err := reply.AskChoices(context.Background(), approvalPromptForTest("date"), approvalChoiceForTest("approval-1"))
	if err == nil {
		t.Fatal("bind failure must surface an error")
	}
	if len(sender.cards) != 2 {
		t.Fatalf("sent cards=%#v, want task card and panel without fallback", sender.cards)
	}
}

func approvalPromptForTest(command string) string {
	return "Codex 请求执行敏感操作，请确认：\n\n{\"cmd\":\"" + command + "\"}"
}

func approvalChoiceForTest(key string) []platform.Choice {
	return []platform.Choice{{
		ID:       "accept",
		Label:    "允许本次",
		Metadata: map[string]string{"approval_key": key},
	}}
}

func approvalPanelContentForTest(body map[string]any) string {
	elements := body["elements"].([]any)
	parts := make([]string, 0, len(elements))
	for _, element := range elements {
		if content, ok := element.(map[string]any)["content"].(string); ok {
			parts = append(parts, content)
		}
	}
	return strings.Join(parts, "\n")
}

func TestReplierTypingUsesThinkingCard(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardID: "card-typing"}
	reply := NewReplier(sender, "ou_user", cardKit)

	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("Typing true error: %v", err)
	}
	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("Typing true again error: %v", err)
	}
	if err := reply.Typing(context.Background(), false); err != nil {
		t.Fatalf("Typing false error: %v", err)
	}

	if len(cardKit.createdCards) != 1 {
		t.Fatalf("createdCards=%d, want one thinking card", len(cardKit.createdCards))
	}
	if len(sender.cards) != 1 || sender.cards[0] != "ou_user:card-typing" {
		t.Fatalf("cards=%#v, want one sent typing card", sender.cards)
	}
	if len(cardKit.updateSeqs) != 1 {
		t.Fatalf("updateSeqs=%#v, want done update", cardKit.updateSeqs)
	}
}

func TestTextFinalStreamSendsOnlyFinalContent(t *testing.T) {
	sender := &fakeMessageSender{}
	reply := NewReplier(sender, "ou_user")
	stream, err := reply.OpenStream(context.Background(), platformStreamOptions())
	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}

	if err := stream.Update(context.Background(), "partial"); err != nil {
		t.Fatalf("Update error: %v", err)
	}
	if err := stream.Complete(context.Background(), "done"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	if len(sender.texts) != 1 || sender.texts[0] != "ou_user:done" {
		t.Fatalf("texts=%#v, want only final content", sender.texts)
	}
}

// platformStreamOptions 返回空流选项，避免测试直接依赖业务含义。
func platformStreamOptions() platform.StreamOptions {
	return platform.StreamOptions{}
}
