package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestIgnoreCardKitUpdateErrorDoesNotSwallowStaleSequence(t *testing.T) {
	err := formatFeishuAPIError("app", 300317, "sequence is stale")
	if got := ignoreCardKitUpdateError(err); got == nil {
		t.Fatal("stale CardKit sequence error was swallowed")
	}
}

type cardKitWrite struct {
	cardID   string
	kind     string
	sequence int
}

type fakeCardKitClient struct {
	cardID              string
	cardIDs             []string
	createErrors        []error
	createdCards        []string
	streamingSeqs       []int
	streamSeqs          []int
	streamTexts         []string
	streamCardIDs       []string
	streamElementIDs    []string
	updateSeqs          []int
	updateCards         []string
	updateCardIDs       []string
	destroyed           []string
	streamErrors        []error
	streamingErrors     []error
	updateErrors        []error
	updateCardCh        chan string
	streamStarted       chan struct{}
	streamBlock         <-chan struct{}
	writes              []cardKitWrite
	rejectStaleSequence bool
	lastCardSequence    map[string]int
}

// recordWrite 模拟 CardKit 的 300317 冲突检测：同卡序号必须严格递增。
func (f *fakeCardKitClient) recordWrite(cardID string, kind string, sequence int) error {
	f.writes = append(f.writes, cardKitWrite{cardID: cardID, kind: kind, sequence: sequence})
	if !f.rejectStaleSequence {
		return nil
	}
	if f.lastCardSequence == nil {
		f.lastCardSequence = make(map[string]int)
	}
	if last, ok := f.lastCardSequence[cardID]; ok && sequence <= last {
		return formatFeishuAPIError("app", 300317, "sequence is stale")
	}
	f.lastCardSequence[cardID] = sequence
	return nil
}

type fakeIdempotentCardKitClient struct {
	fakeCardKitClient
	streamOperations []string
	updateOperations []string
	seen             map[string]bool
}

func (f *fakeIdempotentCardKitClient) SetStreamingIdempotent(ctx context.Context, cardID string, enabled bool, sequence int, operationID string) error {
	f.streamOperations = append(f.streamOperations, operationID)
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	if f.seen[operationID] {
		return nil
	}
	f.seen[operationID] = true
	return f.SetStreaming(ctx, cardID, enabled, sequence)
}

func (f *fakeIdempotentCardKitClient) UpdateCardIdempotent(ctx context.Context, cardID string, cardJSON string, sequence int, operationID string) error {
	f.updateOperations = append(f.updateOperations, operationID)
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	if f.seen[operationID] {
		return nil
	}
	f.seen[operationID] = true
	return f.UpdateCard(ctx, cardID, cardJSON, sequence)
}

// CreateCard 记录创建卡片 JSON 并返回固定 card_id。
func (f *fakeCardKitClient) CreateCard(ctx context.Context, cardJSON string) (string, error) {
	f.createdCards = append(f.createdCards, cardJSON)
	if len(f.createErrors) > 0 {
		err := f.createErrors[0]
		f.createErrors = f.createErrors[1:]
		if err != nil {
			return "", err
		}
	}
	if len(f.cardIDs) > 0 {
		cardID := f.cardIDs[0]
		f.cardIDs = f.cardIDs[1:]
		return cardID, nil
	}
	if f.cardID == "" {
		return "card-1", nil
	}
	return f.cardID, nil
}

// SetStreaming 记录 streaming_mode 更新顺序号。
func (f *fakeCardKitClient) SetStreaming(ctx context.Context, cardID string, enabled bool, sequence int) error {
	f.streamingSeqs = append(f.streamingSeqs, sequence)
	if err := f.recordWrite(cardID, "streaming", sequence); err != nil {
		return err
	}
	if len(f.streamingErrors) > 0 {
		err := f.streamingErrors[0]
		f.streamingErrors = f.streamingErrors[1:]
		return err
	}
	return nil
}

func (f *fakeCardKitClient) SetStreamingIdempotent(ctx context.Context, cardID string, enabled bool, sequence int, _ string) error {
	return f.SetStreaming(ctx, cardID, enabled, sequence)
}

// StreamContent 记录增量更新顺序号并按需返回错误。
func (f *fakeCardKitClient) StreamContent(ctx context.Context, cardID string, elementID string, content string, sequence int) error {
	f.streamSeqs = append(f.streamSeqs, sequence)
	f.streamTexts = append(f.streamTexts, content)
	f.streamCardIDs = append(f.streamCardIDs, cardID)
	f.streamElementIDs = append(f.streamElementIDs, elementID)
	if err := f.recordWrite(cardID, "content", sequence); err != nil {
		return err
	}
	if f.streamStarted != nil {
		select {
		case f.streamStarted <- struct{}{}:
		default:
		}
	}
	if f.streamBlock != nil {
		select {
		case <-f.streamBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(f.streamErrors) == 0 {
		return nil
	}
	err := f.streamErrors[0]
	f.streamErrors = f.streamErrors[1:]
	return err
}

func TestTaskCardStreamUpdatesOnlyCompleteProgressWithoutReplacingCard(t *testing.T) {
	kit := &fakeCardKitClient{cardID: "card-task"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", kit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "初始", InitialPresentation: &platform.StreamPresentation{Summary: "开始", Details: "初始"}})
	if err != nil {
		t.Fatal(err)
	}
	structured, ok := stream.(platform.StructuredProgressStream)
	if !ok {
		t.Fatal("missing StructuredProgressStream")
	}
	stream.(*feishuStream).throttle = 0
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "正在运行测试", Details: "读取代码\n\n运行测试\n\n思考中....."}); err != nil {
		t.Fatal(err)
	}
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "测试完成", Details: "读取代码\n\n运行测试\n\n完成"}); err != nil {
		t.Fatal(err)
	}
	if len(kit.updateCardIDs) != 0 {
		t.Fatalf("UpdateCard calls=%d, want 0 without collapse control binding", len(kit.updateCardIDs))
	}
	if len(kit.streamElementIDs) != 2 {
		t.Fatalf("element ids=%#v", kit.streamElementIDs)
	}
	want := []string{cardMainContentID, cardMainContentID}
	for i, got := range kit.streamElementIDs {
		if got != want[i] {
			t.Fatalf("element[%d]=%q want %q", i, got, want[i])
		}
	}
	for i := 1; i < len(kit.streamSeqs); i++ {
		if kit.streamSeqs[i] <= kit.streamSeqs[i-1] {
			t.Fatalf("sequences=%#v", kit.streamSeqs)
		}
	}
}

func TestTaskCardFirstStructuredPresentationUpgradesInitialCard(t *testing.T) {
	kit := &fakeCardKitClient{cardID: "card-upgrade"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", kit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialContent: platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatal(err)
	}
	stream.(*feishuStream).throttle = 0

	err = stream.(platform.StructuredProgressStream).UpdatePresentation(context.Background(), platform.StreamPresentation{
		Summary: "正在读取代码", Details: "读取代码\n\n" + platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.updateCards) != 1 {
		t.Fatalf("UpdateCard calls=%d, want 1 layout upgrade", len(kit.updateCards))
	}
	if len(kit.streamElementIDs) != 0 {
		t.Fatalf("stream element ids=%#v, want no component update before layout upgrade", kit.streamElementIDs)
	}
	card := decodeCardJSON(t, kit.updateCards[0])
	elements := card["body"].(map[string]any)["elements"].([]any)
	if len(elements) != 1 || elements[0].(map[string]any)["element_id"] != cardMainContentID ||
		elements[0].(map[string]any)["content"] != "读取代码\n\n"+platform.TaskStreamThinkingIndicator {
		t.Fatalf("upgraded body=%#v, want full progress without expand control", card["body"])
	}

	err = stream.(platform.StructuredProgressStream).UpdatePresentation(context.Background(), platform.StreamPresentation{
		Summary: "正在运行测试", Details: "读取代码\n\n运行测试\n\n" + platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.updateCards) != 1 {
		t.Fatalf("UpdateCard calls=%d, want only the initial layout upgrade", len(kit.updateCards))
	}
	wantElementIDs := []string{cardMainContentID}
	if len(kit.streamElementIDs) != len(wantElementIDs) {
		t.Fatalf("stream element ids=%#v, want %#v after layout upgrade", kit.streamElementIDs, wantElementIDs)
	}
	for i, want := range wantElementIDs {
		if kit.streamElementIDs[i] != want {
			t.Fatalf("stream element id[%d]=%q, want %q", i, kit.streamElementIDs[i], want)
		}
	}
}

func TestTaskCardInitialStructuredPresentationShowsDetailsWithoutCollapseControl(t *testing.T) {
	kit := &fakeCardKitClient{cardID: "card-initial-progress"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", kit, newTaskCardRegistry())
	_, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex",
		InitialPresentation: &platform.StreamPresentation{
			Summary: "正在读取代码", Details: "读取代码\n\n" + platform.TaskStreamThinkingIndicator,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.updateCards) != 0 {
		t.Fatalf("UpdateCard calls=%d, want 0 without collapse control binding", len(kit.updateCards))
	}
	card := decodeCardJSON(t, kit.createdCards[0])
	elements := card["body"].(map[string]any)["elements"].([]any)
	if len(elements) != 1 || elements[0].(map[string]any)["element_id"] != cardMainContentID ||
		elements[0].(map[string]any)["content"] != "读取代码\n\n"+platform.TaskStreamThinkingIndicator {
		t.Fatalf("elements=%#v, want full progress without collapse control", elements)
	}
}

func TestTaskCardStructuredPresentationThrottleKeepsLatestSnapshot(t *testing.T) {
	kit := &fakeCardKitClient{cardID: "card-throttle"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", kit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialPresentation: &platform.StreamPresentation{Summary: "初始", Details: "初始"}})
	if err != nil {
		t.Fatal(err)
	}
	s := stream.(*feishuStream)
	s.throttle = time.Hour
	structured := stream.(platform.StructuredProgressStream)
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "第一", Details: "第一详情"}); err != nil {
		t.Fatal(err)
	}
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "最后", Details: "最后详情"}); err != nil {
		t.Fatal(err)
	}
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "最终", Details: "最终详情"}); err != nil {
		t.Fatal(err)
	}
	if len(kit.streamElementIDs) != 1 {
		t.Fatalf("throttled streams=%#v, want only first presentation", kit.streamElementIDs)
	}
	s.flushPresentation()
	if len(kit.updateCardIDs) != 0 || len(kit.streamElementIDs) != 2 {
		t.Fatalf("updates=%d streams=%#v", len(kit.updateCardIDs), kit.streamElementIDs)
	}
	if kit.streamTexts[0] != "第一详情" || kit.streamTexts[1] != "最终详情" {
		t.Fatalf("texts=%#v", kit.streamTexts)
	}
	if kit.streamSeqs[1] <= kit.streamSeqs[0] {
		t.Fatalf("sequences=%#v", kit.streamSeqs)
	}
}

func TestTaskCardStructuredPresentationRetriesCompleteProgressAfterStreamingDisabled(t *testing.T) {
	kit := &fakeCardKitClient{cardID: "card-summary-retry", streamErrors: []error{formatFeishuAPIError("cli_a", 200850, "disabled")}}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", kit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialPresentation: &platform.StreamPresentation{Summary: "初始", Details: "初始"}})
	if err != nil {
		t.Fatal(err)
	}
	err = stream.(platform.StructuredProgressStream).UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "摘要", Details: "详情"})
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.streamingSeqs) < 2 || len(kit.streamElementIDs) != 2 {
		t.Fatalf("streaming=%#v elements=%#v", kit.streamingSeqs, kit.streamElementIDs)
	}
	if kit.streamElementIDs[0] != cardMainContentID || kit.streamElementIDs[1] != cardMainContentID {
		t.Fatalf("elements=%#v", kit.streamElementIDs)
	}
}

// UpdateCard 记录全量更新顺序号。
func (f *fakeCardKitClient) UpdateCard(ctx context.Context, cardID string, cardJSON string, sequence int) error {
	f.updateCardIDs = append(f.updateCardIDs, cardID)
	f.updateSeqs = append(f.updateSeqs, sequence)
	f.updateCards = append(f.updateCards, cardJSON)
	if err := f.recordWrite(cardID, "update", sequence); err != nil {
		return err
	}
	if f.updateCardCh != nil {
		f.updateCardCh <- cardJSON
	}
	if len(f.updateErrors) == 0 {
		return nil
	}
	err := f.updateErrors[0]
	f.updateErrors = f.updateErrors[1:]
	return err
}

func (f *fakeCardKitClient) UpdateCardIdempotent(ctx context.Context, cardID string, cardJSON string, sequence int, _ string) error {
	return f.UpdateCard(ctx, cardID, cardJSON, sequence)
}

func (f *fakeCardKitClient) updateCountFor(cardID string) int {
	count := 0
	for _, got := range f.updateCardIDs {
		if got == cardID {
			count++
		}
	}
	return count
}

// DestroyCard 记录生命周期销毁调用。
func (f *fakeCardKitClient) DestroyCard(ctx context.Context, cardID string) error {
	f.destroyed = append(f.destroyed, cardID)
	return nil
}

func TestOpenStreamCreatesCardAndEnablesStreaming(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardID: "card-1"}
	reply := NewReplier(sender, "ou_user", cardKit)

	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"})

	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	if stream == nil || len(cardKit.createdCards) != 1 {
		t.Fatalf("stream=%#v created=%d, want created stream", stream, len(cardKit.createdCards))
	}
	if len(sender.cards) != 1 || sender.cards[0] != "ou_user:card-1" {
		t.Fatalf("cards=%#v, want sent card", sender.cards)
	}
	if len(cardKit.streamingSeqs) != 1 || cardKit.streamingSeqs[0] != 1 {
		t.Fatalf("streaming seqs=%#v, want enable seq 1", cardKit.streamingSeqs)
	}
}

func TestFeishuTaskStreamPlacesThinkingAtBottomUntilTerminal(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeCardKitClient{cardID: "card-thinking"}
	reply := newReplierWithTaskCards(sender, "ou_user", cardKit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialContent: "思考中.....",
	})
	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	created := decodeCardJSON(t, cardKit.createdCards[0])
	createdElements := created["body"].(map[string]any)["elements"].([]any)
	if len(createdElements) != 1 || createdElements[0].(map[string]any)["content"] != "思考中....." {
		t.Fatalf("created body=%#v, want only inline thinking content", created["body"])
	}

	const active = "我正在检查当前实现。\n\n思考中....."
	if err := stream.Update(context.Background(), active); err != nil {
		t.Fatalf("Update error: %v", err)
	}
	activeCard := decodeCardJSON(t, cardKit.updateCards[len(cardKit.updateCards)-1])
	activeElements := activeCard["body"].(map[string]any)["elements"].([]any)
	if len(activeElements) != 1 || activeElements[0].(map[string]any)["content"] != active {
		t.Fatalf("active body=%#v, want reply followed by inline thinking", activeCard["body"])
	}
	reference, err := stream.(platform.DurableStreamReferenceExporter).DurableReference()
	if err != nil {
		t.Fatalf("DurableReference error: %v", err)
	}
	var referencePayload feishuStreamReferencePayload
	if err := json.Unmarshal(reference.Payload, &referencePayload); err != nil {
		t.Fatalf("decode durable reference: %v", err)
	}
	if referencePayload.Content != "我正在检查当前实现。" || strings.Contains(referencePayload.Content, "思考中.....") {
		t.Fatalf("durable content=%q, want process content without active thinking", referencePayload.Content)
	}

	const terminal = "我正在检查当前实现。"
	if err := stream.Complete(context.Background(), terminal); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	doneCard := decodeCardJSON(t, cardKit.updateCards[len(cardKit.updateCards)-1])
	doneElements := doneCard["body"].(map[string]any)["elements"].([]any)
	if len(doneElements) != 1 || doneElements[0].(map[string]any)["content"] != terminal {
		t.Fatalf("done body=%#v, want preserved reply without redundant terminal text or thinking", doneCard["body"])
	}
	if doneCard["header"].(map[string]any)["template"] != "green" {
		t.Fatalf("done header=%#v, want green terminal header", doneCard["header"])
	}
	if strings.Contains(cardKit.updateCards[len(cardKit.updateCards)-1], "思考中.....") {
		t.Fatalf("terminal card must not retain active thinking indicator: %s", cardKit.updateCards[len(cardKit.updateCards)-1])
	}
}

func TestFeishuTaskStreamWithoutAgentReplyKeepsOnlyGreenTerminalHeader(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-no-reply"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialContent: platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	if err := stream.Complete(context.Background(), ""); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	doneCard := decodeCardJSON(t, cardKit.updateCards[len(cardKit.updateCards)-1])
	body, ok := doneCard["body"].(map[string]any)
	if !ok || len(body["elements"].([]any)) != 0 {
		t.Fatalf("done body=%#v, want compact terminal card with required empty body", body)
	}
	if doneCard["header"].(map[string]any)["template"] != "green" {
		t.Fatalf("done header=%#v, want green terminal header", doneCard["header"])
	}
	if strings.Contains(cardKit.updateCards[len(cardKit.updateCards)-1], platform.TaskStreamThinkingIndicator) {
		t.Fatalf("terminal card must remove thinking without Agent reply: %s", cardKit.updateCards[len(cardKit.updateCards)-1])
	}
}

func TestFeishuTaskStreamWithoutProgressKeepsApprovalRecordsInCompactTerminal(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-approval-only"}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, registry)
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialContent: platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatalf("OpenStream error: %v", err)
	}
	registry.addApproval("card-approval-only", parsedCardAction{Choice: "accept", Label: "accept", Summary: "命令：date"})
	if err := stream.Complete(context.Background(), ""); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	doneCard := decodeCardJSON(t, cardKit.updateCards[len(cardKit.updateCards)-1])
	elements := doneCard["body"].(map[string]any)["elements"].([]any)
	if len(elements) != 1 || !strings.Contains(elements[0].(map[string]any)["content"].(string), "命令：date") {
		t.Fatalf("done body=%#v, want preserved approval without redundant terminal text", doneCard["body"])
	}
}

func TestOpenTaskStreamDoesNotBindCardBeforeStreamingIsEnabled(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-failed", streamingErrors: []error{errors.New("streaming unavailable")}}
	reply := NewReplier(&fakeMessageSender{}, "ou_user", cardKit)

	if _, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "thinking"}); err == nil {
		t.Fatal("OpenStream error=nil, want streaming enable failure")
	}
	if got := reply.CurrentTaskCardID(); got != "" {
		t.Fatalf("current task card=%q, want previous binding unchanged", got)
	}
	if _, ok := reply.taskCards.snapshot("card-failed"); ok {
		t.Fatal("failed stream card was published to task card registry")
	}
}

func TestFeishuTaskStreamPreflightsCompleteCardJSONSize(t *testing.T) {
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "初始内容"})
	stream := &feishuStream{
		cardKit:   &fakeCardKitClient{},
		taskCards: registry,
		cardID:    "card-1",
		title:     "Codex",
		sequence:  1,
		now:       time.Now,
	}
	smallJSON, err := buildCardV2(cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "短进展"})
	if err != nil {
		t.Fatal(err)
	}
	stream.cardJSONSoftLimitBytes = len([]byte(smallJSON)) + 8
	if err := stream.PreflightUpdate("短进展"); err != nil {
		t.Fatalf("short content preflight error: %v", err)
	}
	if err := stream.PreflightUpdate(strings.Repeat("长", 100)); !errors.Is(err, platform.ErrStreamContentTooLarge) {
		t.Fatalf("large content preflight error=%v, want ErrStreamContentTooLarge", err)
	}

	registry.addApproval("card-1", parsedCardAction{Choice: "allow", Label: strings.Repeat("审批", 40)})
	if err := stream.PreflightUpdate("短进展"); !errors.Is(err, platform.ErrStreamContentTooLarge) {
		t.Fatalf("preflight must include approval records, error=%v", err)
	}
}

func TestInitialStructuredTaskCardPreflightsExpandedDetails(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-1"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, newTaskCardRegistry())
	_, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex",
		InitialPresentation: &platform.StreamPresentation{
			Summary: "最新摘要",
			Preview: "最近五条",
			Details: strings.Repeat("x", feishuCardJSONSoftLimitBytes),
		},
	})
	if !errors.Is(err, platform.ErrStreamContentTooLarge) {
		t.Fatalf("OpenStream error=%v, want expanded details capacity failure", err)
	}
	if len(cardKit.createdCards) != 0 {
		t.Fatalf("created cards=%d, oversized complete timeline must fail before creation", len(cardKit.createdCards))
	}
}

func TestFeishuStreamUpdateThrottlesAndIncrementsSequence(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 1, throttle: cardkitThrottle, now: func() time.Time { return now }}

	if err := stream.Update(context.Background(), "one"); err != nil {
		t.Fatalf("Update one error: %v", err)
	}
	if err := stream.Update(context.Background(), "two"); err != nil {
		t.Fatalf("Update two error: %v", err)
	}
	now = now.Add(cardkitThrottle)
	if err := stream.Update(context.Background(), "three"); err != nil {
		t.Fatalf("Update three error: %v", err)
	}

	if len(cardKit.streamSeqs) != 2 || cardKit.streamSeqs[0] != 2 || cardKit.streamSeqs[1] != 3 {
		t.Fatalf("stream seqs=%#v, want [2 3]", cardKit.streamSeqs)
	}
}

type presentationContextCardKitClient struct {
	fakeCardKitClient
	ctxErr chan error
}

func (c *presentationContextCardKitClient) UpdateCard(ctx context.Context, cardID string, cardJSON string, sequence int) error {
	c.ctxErr <- ctx.Err()
	return ctx.Err()
}

func TestFeishuPresentationFlushUsesOriginalContext(t *testing.T) {
	kit := &presentationContextCardKitClient{ctxErr: make(chan error, 1)}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: kit, cardID: "card-1", throttle: time.Hour, now: func() time.Time { return now }, lastUpdate: now}
	ctx, cancel := context.WithCancel(context.Background())
	if err := stream.UpdatePresentation(ctx, platform.StreamPresentation{Summary: "queued", Details: "details"}); err != nil {
		t.Fatalf("UpdatePresentation error: %v", err)
	}
	cancel()
	stream.flushPresentation()
	select {
	case err := <-kit.ctxErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("flush context error=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("presentation flush did not call CardKit")
	}
}

type presentationDeadlineCardKitClient struct {
	fakeCardKitClient
	deadlineCh chan time.Time
	hasDLCh    chan bool
}

func (c *presentationDeadlineCardKitClient) UpdateCard(ctx context.Context, cardID string, cardJSON string, sequence int) error {
	dl, ok := ctx.Deadline()
	c.hasDLCh <- ok
	c.deadlineCh <- dl
	return nil
}

func TestFeishuPresentationFlushEnforcesBoundedDeadline(t *testing.T) {
	kit := &presentationDeadlineCardKitClient{
		deadlineCh: make(chan time.Time, 1),
		hasDLCh:    make(chan bool, 1),
	}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: kit, cardID: "card-1", throttle: time.Hour, now: func() time.Time { return now }, lastUpdate: now}
	if err := stream.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "queued", Details: "details"}); err != nil {
		t.Fatalf("UpdatePresentation error: %v", err)
	}
	stream.flushPresentation()
	select {
	case hasDeadline := <-kit.hasDLCh:
		if !hasDeadline {
			t.Fatal("flushPresentation 必须设置有限超时上下文，防止后台刷新无限挂起")
		}
		dl := <-kit.deadlineCh
		if remaining := time.Until(dl); remaining <= 0 || remaining > feishuPresentationFlushTimeout+time.Second {
			t.Fatalf("flush deadline remaining=%s, want within (0, %s]", remaining, feishuPresentationFlushTimeout)
		}
	case <-time.After(time.Second):
		t.Fatal("presentation flush did not call CardKit")
	}
}

func TestFeishuCardSoftLimitTriggersUnder30KB(t *testing.T) {
	if feishuCardJSONSoftLimitBytes != 28*1024 {
		t.Fatalf("feishuCardJSONSoftLimitBytes=%d, want %d", feishuCardJSONSoftLimitBytes, 28*1024)
	}
	stream := &feishuStream{cardKit: &fakeCardKitClient{}, cardID: "card-1", title: "Codex", sequence: 1, now: time.Now}
	if err := stream.PreflightPresentation(platform.StreamPresentation{
		Summary: "摘要",
		Details: strings.Repeat("a", 29*1024),
	}); !errors.Is(err, platform.ErrStreamContentTooLarge) {
		t.Fatalf("29 KiB card preflight error=%v, want ErrStreamContentTooLarge", err)
	}
}

func TestFeishuStreamUpdateDoesNotHoldStateLockDuringNetwork(t *testing.T) {
	started := make(chan struct{}, 1)
	block := make(chan struct{})
	cardKit := &fakeCardKitClient{streamStarted: started, streamBlock: block}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 1, throttle: time.Hour, now: func() time.Time { return now }}

	firstDone := make(chan error, 1)
	go func() { firstDone <- stream.Update(context.Background(), "one") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first update did not enter cardKit call")
	}

	secondDone := make(chan error, 1)
	go func() { secondDone <- stream.Update(context.Background(), "two") }()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second Update error: %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("second Update blocked on stream state lock while first network call was pending")
	}
	close(block)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Update error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first Update did not finish after network unblock")
	}
	if err := stream.Complete(context.Background(), "done"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
}

func TestFeishuStreamReenablesStreamingOnInvalidState(t *testing.T) {
	cardKit := &fakeCardKitClient{
		streamErrors: []error{formatFeishuAPIError("cli_a", 200850, "invalid streaming")},
	}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 1, throttle: cardkitThrottle, now: func() time.Time { return now }}

	if err := stream.Update(context.Background(), "one"); err != nil {
		t.Fatalf("Update error: %v", err)
	}
	if len(cardKit.streamingSeqs) != 1 || cardKit.streamingSeqs[0] != 3 {
		t.Fatalf("streaming seqs=%#v, want re-enable seq 3", cardKit.streamingSeqs)
	}
	if len(cardKit.streamSeqs) != 2 || cardKit.streamSeqs[1] != 4 {
		t.Fatalf("stream seqs=%#v, want retry seq 4", cardKit.streamSeqs)
	}
}

func TestTaskCardStreamUpdateReplacesProgressContent(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "打包发布", Content: "正在分析任务，请稍候。"})
	now := time.Date(2026, 7, 8, 15, 28, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "打包发布", sequence: 1, throttle: cardkitThrottle, now: func() time.Time { return now }}

	first := "进展：Codex 正在执行命令并产生输出。"
	second := "进展：Codex 正在运行测试。"
	if err := stream.Update(context.Background(), first); err != nil {
		t.Fatalf("Update first error: %v", err)
	}
	now = now.Add(cardkitThrottle)
	if err := stream.Update(context.Background(), second); err != nil {
		t.Fatalf("Update second error: %v", err)
	}

	if len(cardKit.streamTexts) != 0 {
		t.Fatalf("task card progress should not use append-style stream content, got %#v", cardKit.streamTexts)
	}
	if len(cardKit.updateCards) != 2 {
		t.Fatalf("update cards=%d, want replacing updates", len(cardKit.updateCards))
	}
	card := decodeCardJSON(t, cardKit.updateCards[1])
	body := card["body"].(map[string]any)
	main := body["elements"].([]any)[1].(map[string]any)
	if main["content"] != second {
		t.Fatalf("main content=%q, want latest progress only", main["content"])
	}
	if strings.Contains(main["content"].(string), first) {
		t.Fatalf("main content=%q should not keep previous progress", main["content"])
	}
}

func TestTaskCardStreamCoalescesThrottledUpdatesAndFlushesLatest(t *testing.T) {
	cardKit := &fakeCardKitClient{updateCardCh: make(chan string, 3)}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	stream := &feishuStream{
		cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex",
		sequence: 1, throttle: 20 * time.Millisecond, now: time.Now,
	}

	if err := stream.Update(context.Background(), "进展一"); err != nil {
		t.Fatalf("Update first error: %v", err)
	}
	select {
	case <-cardKit.updateCardCh:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("first progress update was not written")
	}
	if err := stream.Update(context.Background(), "进展二"); err != nil {
		t.Fatalf("Update second error: %v", err)
	}
	if err := stream.Update(context.Background(), "进展三"); err != nil {
		t.Fatalf("Update third error: %v", err)
	}

	var latestCard string
	select {
	case latestCard = <-cardKit.updateCardCh:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("latest throttled progress was never flushed")
	}
	card := decodeCardJSON(t, latestCard)
	body := card["body"].(map[string]any)
	main := body["elements"].([]any)[1].(map[string]any)
	if got := main["content"]; got != "进展三" {
		t.Fatalf("coalesced progress=%q, want latest progress", got)
	}
}

func TestTaskCardStreamCompleteCancelsPendingProgress(t *testing.T) {
	cardKit := &fakeCardKitClient{updateCardCh: make(chan string, 3)}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	stream := &feishuStream{
		cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex",
		sequence: 1, throttle: 20 * time.Millisecond, now: time.Now,
	}

	if err := stream.Update(context.Background(), "进展一"); err != nil {
		t.Fatalf("Update first error: %v", err)
	}
	<-cardKit.updateCardCh
	if err := stream.Update(context.Background(), "待补发进展"); err != nil {
		t.Fatalf("Update pending error: %v", err)
	}
	if err := stream.Complete(context.Background(), "最终结果"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}

	finalCard := <-cardKit.updateCardCh
	card := decodeCardJSON(t, finalCard)
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	main := elements[0].(map[string]any)
	if got := main["content"]; got != "进展一" {
		t.Fatalf("final content=%q, want preserved latest delivered progress", got)
	}
	if strings.Contains(finalCard, "最终结果") || strings.Contains(finalCard, "待补发进展") {
		t.Fatalf("terminal card=%s, want no final answer or cancelled pending progress", finalCard)
	}
	select {
	case lateCard := <-cardKit.updateCardCh:
		t.Fatalf("pending progress overwrote completed card: %s", lateCard)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestTaskCardStreamSupersedeStopsOldCardWithoutCompletingTask(t *testing.T) {
	cardKit := &fakeCardKitClient{updateCardCh: make(chan string, 4)}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex · project-a", Content: "处理中"})
	stream := &feishuStream{
		cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex · project-a",
		sequence: 1, throttle: 20 * time.Millisecond, now: time.Now,
	}

	if err := stream.Update(context.Background(), "进展 A"); err != nil {
		t.Fatalf("Update first error: %v", err)
	}
	<-cardKit.updateCardCh
	if err := stream.Update(context.Background(), "待补发进展"); err != nil {
		t.Fatalf("Update pending error: %v", err)
	}
	if err := stream.Supersede(context.Background(), "已在新位置继续展示"); err != nil {
		t.Fatalf("Supersede error: %v", err)
	}

	cardJSON := <-cardKit.updateCardCh
	card := decodeCardJSON(t, cardJSON)
	config := card["config"].(map[string]any)
	if streaming, _ := config["streaming_mode"].(bool); streaming {
		t.Fatalf("superseded card must stop streaming: %#v", config)
	}
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	if got := elements[0].(map[string]any)["content"]; got != "**已转移**" {
		t.Fatalf("status=%q, want 已转移", got)
	}
	if got, _ := elements[1].(map[string]any)["content"].(string); !strings.Contains(got, "待补发进展") || !strings.Contains(got, "已在新位置继续展示") {
		t.Fatalf("content=%q, want pending progress and transfer notice", got)
	}
	if stream.terminal != nil || len(cardKit.destroyed) != 0 {
		t.Fatalf("supersede must not create terminal checkpoint or destroy card: terminal=%#v destroyed=%#v", stream.terminal, cardKit.destroyed)
	}

	if err := stream.Update(context.Background(), "迟到进展"); err != nil {
		t.Fatalf("late Update error: %v", err)
	}
	if err := stream.Complete(context.Background(), "错误终态"); err != nil {
		t.Fatalf("late Complete error: %v", err)
	}
	select {
	case late := <-cardKit.updateCardCh:
		t.Fatalf("superseded card received late update: %s", late)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestTaskCardStreamDoesNotFlushStaleProgressAfterRevert(t *testing.T) {
	cardKit := &fakeCardKitClient{updateCardCh: make(chan string, 3)}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	stream := &feishuStream{
		cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex",
		sequence: 1, throttle: 20 * time.Millisecond, now: time.Now,
	}

	if err := stream.Update(context.Background(), "进展 A"); err != nil {
		t.Fatalf("Update A error: %v", err)
	}
	<-cardKit.updateCardCh
	if err := stream.Update(context.Background(), "进展 B"); err != nil {
		t.Fatalf("Update B error: %v", err)
	}
	if err := stream.Update(context.Background(), "进展 A"); err != nil {
		t.Fatalf("Update reverted A error: %v", err)
	}

	select {
	case staleCard := <-cardKit.updateCardCh:
		t.Fatalf("stale pending progress was flushed after reverting to displayed content: %s", staleCard)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFeishuStreamCompleteUpdatesDoneAndDestroys(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 4, throttle: cardkitThrottle, now: time.Now}

	if err := stream.Complete(context.Background(), "done"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	if len(cardKit.streamingSeqs) != 1 || cardKit.streamingSeqs[0] != 5 {
		t.Fatalf("streaming seqs=%#v, want disable seq 5", cardKit.streamingSeqs)
	}
	if len(cardKit.updateSeqs) != 1 || cardKit.updateSeqs[0] != 6 {
		t.Fatalf("update seqs=%#v, want update seq 6", cardKit.updateSeqs)
	}
	if len(cardKit.destroyed) != 1 || cardKit.destroyed[0] != "card-1" {
		t.Fatalf("destroyed=%#v, want card-1", cardKit.destroyed)
	}
	card := decodeCardJSON(t, cardKit.updateCards[0])
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	main := elements[0].(map[string]any)
	if main["content"] != "done" {
		t.Fatalf("final content=%#v, want done", main["content"])
	}
}

func TestFeishuStreamStopUpdatesNeutralStoppedCard(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 4, throttle: cardkitThrottle, now: time.Now}

	if err := stream.Stop(context.Background(), "任务已按请求停止。"); err != nil {
		t.Fatalf("Stop error: %v", err)
	}
	if len(cardKit.updateCards) != 1 {
		t.Fatalf("update cards=%d, want one stopped terminal update", len(cardKit.updateCards))
	}
	card := decodeCardJSON(t, cardKit.updateCards[0])
	header := card["header"].(map[string]any)
	if header["template"] != "grey" {
		t.Fatalf("template=%v, want grey", header["template"])
	}
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	if got := elements[0].(map[string]any)["content"]; got != "**已停止**" {
		t.Fatalf("status=%q, want 已停止", got)
	}
	if got := elements[1].(map[string]any)["content"]; got != "任务已按请求停止。" {
		t.Fatalf("content=%q, want stopped explanation", got)
	}
	if strings.Contains(cardKit.updateCards[0], "执行失败") {
		t.Fatalf("stopped card must not contain failure wording: %s", cardKit.updateCards[0])
	}
}

func TestFeishuStreamCompleteKeepsApprovalRecords(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	registry.addApproval("card-1", parsedCardAction{Choice: "accept", Label: "accept", Summary: "命令：date"})
	stream := &feishuStream{cardKit: cardKit, taskCards: registry, cardID: "card-1", sequence: 4, throttle: cardkitThrottle, now: time.Now}

	if err := stream.Complete(context.Background(), "最终结果"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	card := decodeCardJSON(t, cardKit.updateCards[0])
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 2 {
		t.Fatalf("elements=%d, want preserved progress and approval record", len(elements))
	}
	if got := elements[0].(map[string]any)["content"]; got != "处理中" {
		t.Fatalf("content=%q, want preserved progress", got)
	}
	approval := elements[1].(map[string]any)
	if !strings.Contains(approval["content"].(string), "命令：date") {
		t.Fatalf("approval content=%q, want approval record", approval["content"])
	}
	if strings.Contains(cardKit.updateCards[0], "最终结果") {
		t.Fatalf("terminal card must not contain final answer: %s", cardKit.updateCards[0])
	}
}

func TestFeishuStreamCompleteWithEmptyContentPreservesTaskCardProgress(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	registry.updateContent("card-1", "进展：任务仍在执行中，连接正常。")
	stream := &feishuStream{cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex", sequence: 4, throttle: cardkitThrottle, now: time.Now}

	if err := stream.Complete(context.Background(), ""); err != nil {
		t.Fatalf("Complete error: %v", err)
	}

	card := decodeCardJSON(t, cardKit.updateCards[0])
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 1 || elements[0].(map[string]any)["content"] != "进展：任务仍在执行中，连接正常。" {
		t.Fatalf("done card body=%#v, want preserved progress without redundant status", card["body"])
	}
	header := card["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("template=%v, want green", header["template"])
	}
}

func TestFeishuStructuredTerminalRemovesThinkingIndicator(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{cardID: "card-1"}}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, registry)
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex",
		InitialPresentation: &platform.StreamPresentation{
			Summary: "第六步",
			Details: "第一步\n\n第二步\n\n第三步\n\n第四步\n\n第五步\n\n第六步\n\n" + platform.TaskStreamThinkingIndicator,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Complete(context.Background(), "第一步\n\n第二步\n\n第三步\n\n第四步\n\n第五步\n\n第六步"); err != nil {
		t.Fatal(err)
	}

	opts, ok := registry.snapshot("card-1")
	if !ok || strings.Contains(opts.Content, platform.TaskStreamThinkingIndicator) {
		t.Fatalf("terminal task card=%#v, want full progress without active indicator", opts)
	}
	card := cardKit.updateCards[len(cardKit.updateCards)-1]
	if strings.Contains(card, platform.TaskStreamThinkingIndicator) {
		t.Fatalf("terminal card=%q, must remove active indicator", card)
	}
}

func TestFeishuStreamFailurePreservesTaskCardTimeline(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	registry := newTaskCardRegistry()
	const timeline = "**执行进度**\n- ✅ 定位问题\n- • 运行测试"
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: timeline})
	stream := &feishuStream{cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex", sequence: 4, throttle: cardkitThrottle, now: time.Now}

	if err := stream.Fail(context.Background(), "boom"); err != nil {
		t.Fatalf("Fail error: %v", err)
	}
	card := decodeCardJSON(t, cardKit.updateCards[0])
	body := card["body"].(map[string]any)
	elements := body["elements"].([]any)
	if len(elements) != 2 || elements[0].(map[string]any)["content"] != "**执行失败**" ||
		elements[1].(map[string]any)["content"] != timeline {
		t.Fatalf("failed card body=%#v, want status and preserved timeline", card["body"])
	}
	if strings.Contains(cardKit.updateCards[0], "boom") {
		t.Fatalf("failure result must stay outside task card: %s", cardKit.updateCards[0])
	}
}

func TestTaskCardApprovalUpdateKeepsStreamSequenceMonotonic(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "处理中"})
	stream := &feishuStream{cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex", sequence: 4, throttle: cardkitThrottle, now: time.Now}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.cardKit = cardKit
	adapter.taskCards = registry
	adapter.now = func() time.Time { return time.Date(2026, 7, 3, 10, 40, 0, 0, time.UTC) }

	if !adapter.updateTaskCardWithApproval(context.Background(), parsedCardAction{TaskCard: "card-1", Choice: "accept", Label: "允许本次", Summary: "命令：date"}) {
		t.Fatal("approval update should update task card")
	}
	if err := stream.Complete(context.Background(), "最终结果"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}

	if len(cardKit.updateSeqs) != 2 {
		t.Fatalf("update seqs=%#v, want approval update and final update", cardKit.updateSeqs)
	}
	if cardKit.updateSeqs[1] <= cardKit.updateSeqs[0] {
		t.Fatalf("update seqs=%#v, final update must be greater than approval update", cardKit.updateSeqs)
	}
}

func TestTaskCardApprovalRefreshesDurableReferenceAfterStreamEnable(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-1"}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, registry)
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{Title: "Codex", InitialContent: "处理中"})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	notifier, ok := stream.(interface{ SetDurableReferenceChangeHandler(func()) })
	if !ok {
		t.Fatalf("stream=%T, want durable reference change notifier", stream)
	}
	notified := 0
	notifier.SetDurableReferenceChangeHandler(func() { notified++ })

	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.cardKit = cardKit
	adapter.taskCards = registry
	if !adapter.updateTaskCardWithApproval(context.Background(), parsedCardAction{
		TaskCard: "card-1", Choice: "accept", Label: "允许本次", Summary: "命令：date",
	}) {
		t.Fatal("approval update should update task card")
	}
	if notified != 1 {
		t.Fatalf("durable reference notifications=%d, want 1", notified)
	}
	if len(cardKit.streamingSeqs) != 1 || len(cardKit.updateSeqs) != 1 || cardKit.updateSeqs[0] <= cardKit.streamingSeqs[0] {
		t.Fatalf("streaming seqs=%#v update seqs=%#v, approval must advance past stream enable", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
	reference, err := stream.(platform.DurableStreamReferenceExporter).DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}
	var payload feishuStreamReferencePayload
	if err := json.Unmarshal(reference.Payload, &payload); err != nil {
		t.Fatalf("decode durable reference: %v", err)
	}
	if payload.Sequence != cardKit.updateSeqs[0] || len(payload.Approvals) != 1 || !strings.Contains(payload.Approvals[0], "命令：date") {
		t.Fatalf("payload=%#v, want latest approval and sequence", payload)
	}
}

func TestFeishuStructuredDurableReferencePreservesPresentation(t *testing.T) {
	cardKit := &fakeCardKitClient{cardID: "card-1"}
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, newTaskCardRegistry())
	stream, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialPresentation: &platform.StreamPresentation{Summary: "开始", Preview: "初始预览", Details: "初始详情"},
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	structured := stream.(platform.StructuredProgressStream)
	s := stream.(*feishuStream)
	s.throttle = time.Hour
	t.Cleanup(func() {
		s.mu.Lock()
		s.cancelPendingPresentation()
		s.mu.Unlock()
	})
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "第一步", Details: "第一步详情"}); err != nil {
		t.Fatalf("first presentation: %v", err)
	}
	if err := structured.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "最新摘要", Details: "最新详情\n\n思考中....."}); err != nil {
		t.Fatalf("pending presentation: %v", err)
	}
	reference, err := stream.(platform.DurableStreamReferenceExporter).DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}
	var payload feishuStreamReferencePayload
	if err := json.Unmarshal(reference.Payload, &payload); err != nil {
		t.Fatalf("decode durable reference: %v", err)
	}
	if payload.Summary != "最新摘要" || payload.Details != "最新详情" ||
		payload.Content != payload.Details || payload.LegacyPreview != "" {
		t.Fatalf("payload=%#v", payload)
	}
}

func TestFeishuStreamCompleteIsIdempotentAndIgnoresLateUpdate(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	stream := &feishuStream{cardKit: cardKit, cardID: "card-1", sequence: 1, throttle: cardkitThrottle, now: func() time.Time { return now }}

	if err := stream.Update(context.Background(), "过程"); err != nil {
		t.Fatalf("Update error: %v", err)
	}
	if err := stream.Complete(context.Background(), "最终结果"); err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	if err := stream.Update(context.Background(), "迟到片段"); err != nil {
		t.Fatalf("late Update error: %v", err)
	}
	if err := stream.Complete(context.Background(), "重复完成"); err != nil {
		t.Fatalf("second Complete error: %v", err)
	}

	if len(cardKit.streamTexts) != 1 || cardKit.streamTexts[0] != "过程" {
		t.Fatalf("stream texts=%#v, want only first update", cardKit.streamTexts)
	}
	if len(cardKit.updateCards) != 1 {
		t.Fatalf("update cards=%d, want one terminal update", len(cardKit.updateCards))
	}
}

func TestFeishuTerminalCheckpointKeepsOperationIDsAcrossRestartRetry(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{}
	stream := &feishuStream{
		cardKit: cardKit, cardID: "card-1", title: "Codex", sequence: 4,
		throttle: cardkitThrottle, now: time.Now,
	}
	checkpoint, err := stream.PrepareTerminal("最终结果", false)
	if err != nil {
		t.Fatalf("PrepareTerminal: %v", err)
	}
	restarted := NewReplier(nil, "oc_chat", cardKit)
	for attempt := 0; attempt < 2; attempt++ {
		if err := restarted.DeliverTerminal(context.Background(), checkpoint); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if len(cardKit.streamOperations) != 2 || cardKit.streamOperations[0] == "" || cardKit.streamOperations[0] != cardKit.streamOperations[1] {
		t.Fatalf("stream operations=%#v", cardKit.streamOperations)
	}
	if len(cardKit.updateOperations) != 2 || cardKit.updateOperations[0] == "" || cardKit.updateOperations[0] != cardKit.updateOperations[1] {
		t.Fatalf("update operations=%#v", cardKit.updateOperations)
	}
	if len(cardKit.streamingSeqs) != 1 || len(cardKit.updateSeqs) != 1 || cardKit.updateSeqs[0] <= cardKit.streamingSeqs[0] {
		t.Fatalf("stream seqs=%#v update seqs=%#v", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
}

func TestFeishuPrepareSupersedeFromReferencePreservesFullProgress(t *testing.T) {
	payload, err := json.Marshal(feishuStreamReferencePayload{
		CardID: "card-1", Title: "Codex · project-a", Sequence: 7,
		Content: "旧兼容进度", Summary: "已完成代码检查", Details: "1. 已读取实现\n2. 已补充测试",
		Approvals: []string{"允许本次：命令：date"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := NewReplier(nil, "oc_chat", &fakeIdempotentCardKitClient{})
	checkpoint, err := reply.PrepareSupersedeFromReference(platform.DurableStreamReference{
		Kind: feishuStreamReferenceKind, Payload: payload,
	}, "已在下方新卡继续展示。", "reanchor-1")
	if err != nil {
		t.Fatalf("PrepareSupersedeFromReference: %v", err)
	}
	if checkpoint.Kind != feishuSupersedeCheckpointKind {
		t.Fatalf("kind=%q", checkpoint.Kind)
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if op.DisableSeq != 8 || op.UpdateSeq != 9 || op.DisableOperation == "" || op.UpdateOperation == "" {
		t.Fatalf("operation=%#v", op)
	}

	card := decodeCardJSON(t, op.CardJSON)
	elements := card["body"].(map[string]any)["elements"].([]any)
	var status, approval, mainContent string
	for _, raw := range elements {
		element := raw.(map[string]any)
		if element["tag"] == "button" {
			t.Fatalf("unexpected button element in superseded card: %#v", element)
		}
		switch element["element_id"] {
		case "status":
			status, _ = element["content"].(string)
		case cardMainContentID:
			mainContent, _ = element["content"].(string)
		case "approval_records":
			approval, _ = element["content"].(string)
		}
	}
	if status != "**已转移**" || !strings.Contains(mainContent, "1. 已读取实现") || !strings.Contains(mainContent, "已在下方新卡继续展示。") {
		t.Fatalf("status=%q main=%q", status, mainContent)
	}
	if op.TaskCard == nil || op.TaskCard.Summary != "已完成代码检查" ||
		!strings.Contains(op.TaskCard.Content, "1. 已读取实现") ||
		!strings.Contains(op.TaskCard.Content, "已在下方新卡继续展示。") {
		t.Fatalf("task card=%#v, want preserved progress and transfer notice", op.TaskCard)
	}
	if !strings.Contains(approval, "命令：date") {
		t.Fatalf("approval=%q", approval)
	}
}

func TestFeishuDeliverSupersedeCheckpointIsIdempotent(t *testing.T) {
	payload, err := json.Marshal(feishuStreamReferencePayload{
		CardID: "card-1", Title: "Codex", Sequence: 4, Content: "当前进度",
	})
	if err != nil {
		t.Fatal(err)
	}
	cardKit := &fakeIdempotentCardKitClient{}
	reply := NewReplier(nil, "oc_chat", cardKit)
	checkpoint, err := reply.PrepareSupersedeFromReference(platform.DurableStreamReference{
		Kind: feishuStreamReferenceKind, Payload: payload,
	}, "已在下方新卡继续展示。", "reanchor-1")
	if err != nil {
		t.Fatalf("PrepareSupersedeFromReference: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := reply.DeliverSupersede(context.Background(), checkpoint); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if len(cardKit.streamOperations) != 2 || cardKit.streamOperations[0] == "" || cardKit.streamOperations[0] != cardKit.streamOperations[1] {
		t.Fatalf("stream operations=%#v", cardKit.streamOperations)
	}
	if len(cardKit.updateOperations) != 2 || cardKit.updateOperations[0] == "" || cardKit.updateOperations[0] != cardKit.updateOperations[1] {
		t.Fatalf("update operations=%#v", cardKit.updateOperations)
	}
	if len(cardKit.streamingSeqs) != 1 || len(cardKit.updateSeqs) != 1 {
		t.Fatalf("effective streaming=%#v updates=%#v", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
	if len(cardKit.destroyed) != 0 {
		t.Fatalf("supersede must preserve historical card: destroyed=%#v", cardKit.destroyed)
	}
}

func TestFeishuSupersedeCheckpointRestoresProgressControlStateAfterRestart(t *testing.T) {
	payload, err := json.Marshal(feishuStreamReferencePayload{
		CardID: "card-1", Title: "Codex", Sequence: 4,
		Summary: "检查实现", Details: "第一步\n\n第二步",
	})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := prepareFeishuSupersedeFromReference(platform.DurableStreamReference{
		Kind: feishuStreamReferenceKind, Payload: payload,
	}, "已在新位置继续展示", "supersede-restart-1")
	if err != nil {
		t.Fatal(err)
	}
	cardKit := &fakeIdempotentCardKitClient{}
	afterCards := newTaskCardRegistry()
	afterRestart := newReplierWithTaskCards(nil, "ou_user", cardKit, afterCards)
	if err := afterRestart.DeliverSupersede(context.Background(), checkpoint); err != nil {
		t.Fatal(err)
	}
	opts, ok := afterCards.snapshot("card-1")
	if !ok || opts.Status != cardStatusSuperseded ||
		!strings.Contains(opts.Content, "第一步") || !strings.Contains(opts.Content, "已在新位置继续展示") {
		t.Fatalf("restored superseded task card=%#v ok=%v", opts, ok)
	}
}

func TestStructuredTaskCardPreflightChecksCompleteProgress(t *testing.T) {
	registry := newTaskCardRegistry()
	registry.record("card-1", cardOptions{
		Status: cardStatusStreaming, Title: "Codex", Summary: "摘要", Content: "旧进度",
	})
	stream := &feishuStream{
		taskCards: registry, cardID: "card-1", title: "Codex",
		structured: true, cardJSONSoftLimitBytes: 1_000,
	}
	err := stream.PreflightUpdate(strings.Repeat("完整进度", 1_000))
	if !errors.Is(err, platform.ErrStreamContentTooLarge) {
		t.Fatalf("PreflightUpdate error=%v, want complete progress capacity failure", err)
	}
}

func TestFeishuTerminalCheckpointRestoresProgressStateAfterRestart(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{cardID: "card-1"}}
	beforeRestart := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, newTaskCardRegistry())
	stream, err := beforeRestart.OpenStream(context.Background(), platform.StreamOptions{
		Title:               "Codex",
		InitialPresentation: &platform.StreamPresentation{Summary: "检查实现", Details: "第一步\n\n第二步"},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := stream.(platform.StatefulDurableTerminalStream).PrepareTerminalWithState("", platform.StreamTerminalCompleted)
	if err != nil {
		t.Fatal(err)
	}

	afterCards := newTaskCardRegistry()
	afterRestart := newReplierWithTaskCards(nil, "ou_user", cardKit, afterCards)
	if err := afterRestart.DeliverTerminal(context.Background(), checkpoint); err != nil {
		t.Fatal(err)
	}
	opts, ok := afterCards.snapshot("card-1")
	if !ok || opts.Status != cardStatusDone || opts.Content != "第一步\n\n第二步" {
		t.Fatalf("restored task card=%#v ok=%v", opts, ok)
	}
	card := decodeCardJSON(t, cardKit.updateCards[len(cardKit.updateCards)-1])
	elements := card["body"].(map[string]any)["elements"].([]any)
	if len(elements) != 1 || elements[0].(map[string]any)["element_id"] != cardMainContentID ||
		elements[0].(map[string]any)["content"] != "第一步\n\n第二步" {
		t.Fatalf("terminal elements=%#v, want full progress without collapse control", elements)
	}
}

func TestFeishuDeliverPreparedSupersedeCancelsPendingState(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{}
	registry := newTaskCardRegistry()
	registry.recordWithSequence("card-1", cardOptions{
		Status: cardStatusThinking, Title: "Codex", Summary: "摘要", Content: "详情",
	}, 3)
	stream := &feishuStream{
		cardKit: cardKit, taskCards: registry, cardID: "card-1", title: "Codex", sequence: 3,
		lastSummary: "摘要", lastContent: "详情", structured: true, now: time.Now,
		hasPending: true, pendingText: "待补发文本", pendingTimer: time.AfterFunc(time.Hour, func() {}),
		hasPendingPresentation: true, pendingPresentation: platform.StreamPresentation{Summary: "待补发摘要", Details: "待补发详情"},
		presentationTimer: time.AfterFunc(time.Hour, func() {}),
	}
	notified := 0
	stream.SetDurableReferenceChangeHandler(func() { notified++ })
	reference, err := stream.DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}
	checkpoint, err := prepareFeishuSupersedeFromReference(reference, "已在下方新卡继续展示。", "reanchor-1")
	if err != nil {
		t.Fatalf("prepare checkpoint: %v", err)
	}
	if err := stream.DeliverPreparedSupersede(context.Background(), checkpoint); err != nil {
		t.Fatalf("DeliverPreparedSupersede: %v", err)
	}
	stream.mu.Lock()
	closed := stream.closed
	hasPending := stream.hasPending || stream.pendingTimer != nil || stream.hasPendingPresentation || stream.presentationTimer != nil
	stream.mu.Unlock()
	if !closed || hasPending {
		t.Fatalf("closed=%v pending=%v", closed, hasPending)
	}
	registry.addApproval("card-1", parsedCardAction{Choice: "accept", Label: "允许本次", Summary: "命令：date"})
	if notified != 0 {
		t.Fatalf("recovery callback fired after supersede: %d", notified)
	}
}

func TestFeishuStreamReferenceCompletesOriginalCardAfterRestart(t *testing.T) {
	sender := &fakeMessageSender{}
	cardKit := &fakeIdempotentCardKitClient{}
	beforeCards := newTaskCardRegistry()
	beforeRestart := newReplierWithTaskCards(sender, "oc_chat", cardKit, beforeCards)
	stream, err := beforeRestart.OpenStream(context.Background(), platform.StreamOptions{
		Title: "WeClaw · 重启", InitialContent: "正在重启",
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	exporter, ok := stream.(platform.DurableStreamReferenceExporter)
	if !ok {
		t.Fatalf("stream=%T, want DurableStreamReferenceExporter", stream)
	}
	if err := stream.Update(context.Background(), "已完成验证，正在收尾"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	beforeCards.addApproval("card-1", parsedCardAction{Choice: "accept", Label: "允许本次", Summary: "命令：date"})
	reference, err := exporter.DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}

	afterRestart := newReplierWithTaskCards(nil, "oc_chat", cardKit, newTaskCardRegistry())
	checkpoint, err := afterRestart.PrepareTerminalFromReference(reference, "WeClaw 已重启完成。\n版本：v0.1.test", false)
	if err != nil {
		t.Fatalf("PrepareTerminalFromReference: %v", err)
	}
	if err := afterRestart.DeliverTerminal(context.Background(), checkpoint); err != nil {
		t.Fatalf("DeliverTerminal: %v", err)
	}

	if len(cardKit.updateCardIDs) < 2 || cardKit.updateCardIDs[len(cardKit.updateCardIDs)-1] != "card-1" {
		t.Fatalf("updated card IDs=%#v, want original card", cardKit.updateCardIDs)
	}
	if len(cardKit.streamingSeqs) != 2 || cardKit.streamingSeqs[0] != 1 ||
		len(cardKit.updateSeqs) < 2 || cardKit.streamingSeqs[1] <= cardKit.updateSeqs[len(cardKit.updateSeqs)-2] {
		t.Fatalf("streaming seqs=%#v update seqs=%#v, terminal disable must follow progress and approval updates", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
	if cardKit.updateSeqs[len(cardKit.updateSeqs)-1] <= cardKit.streamingSeqs[1] {
		t.Fatalf("streaming seqs=%#v update seqs=%#v, terminal update must follow disable", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
	terminalCard := cardKit.updateCards[len(cardKit.updateCards)-1]
	if strings.Contains(terminalCard, "**已完成**") || !strings.Contains(terminalCard, "已完成验证，正在收尾") ||
		!strings.Contains(terminalCard, "命令：date") || strings.Contains(terminalCard, "v0.1.test") {
		t.Fatalf("terminal card=%q, want preserved progress and approval without final answer", terminalCard)
	}
}

func TestFeishuStreamReferenceStopsInterruptedOriginalCardAfterRestart(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{}
	beforeRestart := NewReplier(&fakeMessageSender{}, "oc_chat", cardKit)
	stream, err := beforeRestart.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Claude · jumpserver", InitialContent: platform.TaskStreamThinkingIndicator,
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	reference, err := stream.(platform.DurableStreamReferenceExporter).DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}
	afterRestart := NewReplier(nil, "oc_chat", cardKit)
	checkpoint, err := afterRestart.PrepareTerminalFromReferenceWithState(
		reference, "任务已中断。WeClaw 服务在任务执行期间发生重启。", platform.StreamTerminalStopped,
	)
	if err != nil {
		t.Fatalf("PrepareTerminalFromReferenceWithState: %v", err)
	}
	if err := afterRestart.DeliverTerminal(context.Background(), checkpoint); err != nil {
		t.Fatalf("DeliverTerminal: %v", err)
	}
	if len(cardKit.updateCardIDs) != 1 || cardKit.updateCardIDs[0] != "card-1" {
		t.Fatalf("updated card IDs=%#v, want original card", cardKit.updateCardIDs)
	}
	if card := cardKit.updateCards[0]; !strings.Contains(card, "已停止") || strings.Contains(card, "思考中") ||
		strings.Contains(card, "未产生结构化进度") || strings.Contains(card, "任务已中断") {
		t.Fatalf("terminal card=%q, want compact stopped state without synthetic progress", card)
	}
}

func TestFeishuTerminalCheckpointRejectsNonIdempotentClient(t *testing.T) {
	base := &fakeCardKitClient{}
	stream := &feishuStream{
		cardKit: base, cardID: "card-1", title: "Codex", sequence: 4,
		throttle: cardkitThrottle, now: time.Now,
	}
	checkpoint, err := stream.PrepareTerminal("最终结果", false)
	if err != nil {
		t.Fatalf("PrepareTerminal: %v", err)
	}
	nonIdempotent := struct{ cardKitClient }{cardKitClient: base}
	restarted := NewReplier(nil, "oc_chat", nonIdempotent)

	err = restarted.DeliverTerminal(context.Background(), checkpoint)

	if !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("err=%v, want ErrUnsupported", err)
	}
	if len(base.streamingSeqs) != 0 || len(base.updateSeqs) != 0 {
		t.Fatalf("non-idempotent CardKit client must not be called: streaming=%#v updates=%#v", base.streamingSeqs, base.updateSeqs)
	}
}

func TestFeishuTaskCardRegistryPreservesActiveAndApprovalMetadataAcrossTerminalReplay(t *testing.T) {
	now := time.Unix(1000, 0)
	reg := newTaskCardRegistry()
	reg.now = func() time.Time { return now }
	reg.recordWithSequence("card-active", cardOptions{
		Status: cardStatusThinking, Title: "Codex", Content: "running",
	}, 2)
	reg.mu.Lock()
	state := reg.cards["card-active"]
	state.approvalSuccessor = "card-next"
	state.approvalPanelID = "panel-1"
	state.resolvedApprovals = map[string]bool{"req-1": true}
	reg.mu.Unlock()

	// Exceed TTL; active thinking card must NOT be purged.
	now = now.Add(taskCardRecordTTL + time.Minute)
	reg.recordWithSequence("card-other", cardOptions{Status: cardStatusDone, Title: "Other"}, 1)
	if _, ok := reg.snapshot("card-active"); !ok {
		t.Fatal("active thinking card was purged after TTL")
	}

	// Upsert terminal state on DeliverTerminal must preserve approval metadata and monotonic sequence.
	kit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{cardID: "card-active"}}
	stream := &feishuStream{
		cardKit: kit, taskCards: reg, cardID: "card-active", title: "Codex", sequence: 2,
		throttle: cardkitThrottle, now: func() time.Time { return now },
	}
	checkpoint, err := stream.PrepareTerminal("done", false)
	if err != nil {
		t.Fatal(err)
	}
	replier := newReplierWithTaskCards(&fakeMessageSender{}, "oc_chat", kit, reg)
	if err := replier.DeliverTerminal(context.Background(), checkpoint); err != nil {
		t.Fatal(err)
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	updated := reg.cards["card-active"]
	if updated == nil || updated.approvalSuccessor != "card-next" || updated.approvalPanelID != "panel-1" || !updated.resolvedApprovals["req-1"] {
		t.Fatalf("terminal replay wiped approval metadata: %#v", updated)
	}
}

func TestFeishuStreamStructuredFallbackAndAtomicSupersedeSequences(t *testing.T) {
	kit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{cardID: "card-seq"}}
	// Structured stream without taskCards registry must still advance sequence and not drop updates.
	stream := &feishuStream{
		cardKit: kit, cardID: "card-seq", title: "Codex", sequence: 1,
		structured: true, throttle: cardkitThrottle, now: time.Now,
	}
	if err := stream.UpdatePresentation(context.Background(), platform.StreamPresentation{
		Summary: "Step 1", Details: "details-1",
	}); err != nil {
		t.Fatal(err)
	}
	if len(kit.streamSeqs) != 1 || kit.streamSeqs[0] != 2 {
		t.Fatalf("streamSeqs=%#v, want [2] fallback sequence without registry", kit.streamSeqs)
	}
	if err := stream.Supersede(context.Background(), "switched elsewhere"); err != nil {
		t.Fatal(err)
	}
	if len(kit.streamingSeqs) != 1 || kit.streamingSeqs[0] != 3 || len(kit.updateSeqs) != 1 || kit.updateSeqs[0] != 4 {
		t.Fatalf("supersede seqs disable=%v update=%v, want [3]/[4]", kit.streamingSeqs, kit.updateSeqs)
	}
}

func TestFeishuStreamPresentationGenerationCancelsStaleFlush(t *testing.T) {
	now := time.Unix(1000, 0)
	kit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{cardID: "card-gen"}}
	stream := &feishuStream{
		cardKit: kit, cardID: "card-gen", title: "Codex", sequence: 1,
		structured: true, throttle: time.Second, now: func() time.Time { return now },
		lastUpdate: now,
	}
	if err := stream.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "stale", Details: "stale"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if err := stream.UpdatePresentation(context.Background(), platform.StreamPresentation{Summary: "fresh", Details: "fresh"}); err != nil {
		t.Fatal(err)
	}
	// Stale generation=1 timer firing late must be ignored.
	stream.flushPresentationForGeneration(1)
	if len(kit.streamTexts) != 1 || kit.streamTexts[0] != "fresh" {
		t.Fatalf("streamTexts=%#v, want [fresh] only", kit.streamTexts)
	}
}

// TestFeishuPrepareSupersedeAtHandoffUsesLatestSequenceAndReplays 复现旧流在引用导出后
// 继续推进的情形：交接点必须基于最新进度/审批分配序号，且重放不得撞号。
func TestFeishuPrepareSupersedeAtHandoffUsesLatestSequenceAndReplays(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{
		cardID: "card-task", rejectStaleSequence: true,
	}}
	registry := newTaskCardRegistry()
	reply := newReplierWithTaskCards(&fakeMessageSender{}, "ou_user", cardKit, registry)
	streamValue, err := reply.OpenStream(context.Background(), platform.StreamOptions{
		Title: "Codex", InitialContent: "初始",
		InitialPresentation: &platform.StreamPresentation{Summary: "开始", Details: "初始"},
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	stream := streamValue.(*feishuStream)
	stream.throttle = 0

	reference, err := stream.DurableReference()
	if err != nil {
		t.Fatalf("DurableReference: %v", err)
	}
	var referencePayload feishuStreamReferencePayload
	if err := json.Unmarshal(reference.Payload, &referencePayload); err != nil || referencePayload.Sequence != 1 {
		t.Fatalf("reference payload=%#v err=%v, want early sequence 1", referencePayload, err)
	}

	// 用 channel barrier 让旧流在导出引用之后、交接冻结之前完成一次真实进度刷新。
	streamStarted := make(chan struct{}, 1)
	releaseStream := make(chan struct{})
	cardKit.streamStarted = streamStarted
	cardKit.streamBlock = releaseStream
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- stream.Update(context.Background(), "交接前最新进度")
	}()
	<-streamStarted
	registry.addApproval("card-task", parsedCardAction{
		Choice: "accept", Approval: "req-1", Label: "允许本次", Summary: "命令：date",
	})
	close(releaseStream)
	if err := <-updateDone; err != nil {
		t.Fatalf("Update: %v", err)
	}
	latest, latestSequence, ok := registry.snapshotWithSequence("card-task")
	if !ok || latestSequence != 3 {
		t.Fatalf("latest registry snapshot=%#v seq=%d ok=%v, want approval sequence 3", latest, latestSequence, ok)
	}

	checkpoint, err := stream.PrepareSupersedeAtHandoff("已在下方新卡继续展示。", "reanchor-handoff-1")
	if err != nil {
		t.Fatalf("PrepareSupersedeAtHandoff: %v", err)
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if op.DisableSeq != latestSequence+1 || op.UpdateSeq != latestSequence+2 {
		t.Fatalf("disable=%d update=%d, want %d/%d based on latest sequence %d (reference was %d)",
			op.DisableSeq, op.UpdateSeq, latestSequence+1, latestSequence+2, latestSequence, referencePayload.Sequence)
	}
	if op.UpdateOperation == "" || op.DisableOperation == "" || op.DisableOperation == op.UpdateOperation {
		t.Fatalf("operation ids=%q/%q", op.DisableOperation, op.UpdateOperation)
	}
	if op.TaskCard == nil || !strings.Contains(op.TaskCard.Content, "交接前最新进度") ||
		!strings.Contains(strings.Join(op.TaskCard.Approvals, "\n"), "命令：date") {
		t.Fatalf("task card=%#v, want latest progress and approval正文", op.TaskCard)
	}
	if _, err := stream.DurableReference(); err == nil {
		t.Fatal("handoff must freeze the old stream")
	}

	repeated, err := stream.PrepareSupersedeAtHandoff("已在下方新卡继续展示。", "reanchor-handoff-1")
	if err != nil {
		t.Fatalf("repeated handoff: %v", err)
	}
	if repeated.Kind != checkpoint.Kind || string(repeated.Payload) != string(checkpoint.Payload) {
		t.Fatalf("repeated handoff changed checkpoint: %#v -> %#v", checkpoint, repeated)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := stream.DeliverPreparedSupersede(context.Background(), checkpoint); err != nil {
			t.Fatalf("DeliverPreparedSupersede attempt %d: %v", attempt, err)
		}
	}
	if len(cardKit.streamOperations) != 2 || cardKit.streamOperations[0] != cardKit.streamOperations[1] {
		t.Fatalf("stream operation ids=%#v, want one idempotent operation replayed twice", cardKit.streamOperations)
	}
	if len(cardKit.updateOperations) != 2 || cardKit.updateOperations[0] != cardKit.updateOperations[1] {
		t.Fatalf("update operation ids=%#v, want one idempotent operation replayed twice", cardKit.updateOperations)
	}
	seen := make(map[int]bool)
	last := 0
	for _, write := range cardKit.writes {
		if write.cardID != "card-task" {
			continue
		}
		if write.sequence <= last {
			t.Fatalf("card writes=%#v, sequences must strictly increase", cardKit.writes)
		}
		if seen[write.sequence] {
			t.Fatalf("card writes=%#v, duplicate sequence %d would trigger 300317", cardKit.writes, write.sequence)
		}
		seen[write.sequence] = true
		last = write.sequence
	}
	if last != op.UpdateSeq {
		t.Fatalf("last write sequence=%d, want final supersede update %d", last, op.UpdateSeq)
	}
}

// TestFeishuAbortHandoffFreezeRestoresProgressUpdates 确认持久化失败回滚后旧流仍可更新。
func TestFeishuAbortHandoffFreezeRestoresProgressUpdates(t *testing.T) {
	cardKit := &fakeCardKitClient{}
	stream := &feishuStream{
		cardKit: cardKit, cardID: "card-1", title: "Codex", sequence: 1,
		throttle: 0, now: time.Now,
	}
	if err := stream.Update(context.Background(), "进展 A"); err != nil {
		t.Fatalf("Update A: %v", err)
	}
	if _, err := stream.PrepareSupersedeAtHandoff("已转移", "handoff-abort-1"); err != nil {
		t.Fatalf("PrepareSupersedeAtHandoff: %v", err)
	}
	if err := stream.Update(context.Background(), "冻结中的迟到更新"); err != nil {
		t.Fatalf("frozen Update must be a no-op, got %v", err)
	}
	if len(cardKit.streamSeqs) != 1 {
		t.Fatalf("stream seqs=%#v, frozen stream must not write", cardKit.streamSeqs)
	}
	stream.AbortHandoffFreeze()
	if err := stream.Update(context.Background(), "恢复后的更新"); err != nil {
		t.Fatalf("Update after abort: %v", err)
	}
	if len(cardKit.streamTexts) != 2 || cardKit.streamTexts[1] != "恢复后的更新" {
		t.Fatalf("stream texts=%#v, want resumed progress update", cardKit.streamTexts)
	}
	if _, err := stream.DurableReference(); err != nil {
		t.Fatalf("aborted handoff must leave stream exportable: %v", err)
	}
}

// TestFeishuPrepareDetachAtHandoffSharesCheckpointSequenceAllocation 核对 detach 与 supersede
// 共用同一套交接冻结与序号分配逻辑。
func TestFeishuPrepareDetachAtHandoffSharesCheckpointSequenceAllocation(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{fakeCardKitClient: fakeCardKitClient{rejectStaleSequence: true}}
	stream := &feishuStream{
		cardKit: cardKit, cardID: "card-1", title: "Codex", sequence: 4,
		lastSummary: "摘要", lastContent: "详情", throttle: 0, now: time.Now,
	}
	checkpoint, err := stream.PrepareDetachAtHandoff("已解除当前窗口的会话绑定。", "detach-handoff-1")
	if err != nil {
		t.Fatalf("PrepareDetachAtHandoff: %v", err)
	}
	var op feishuStreamTerminalOp
	if err := json.Unmarshal(checkpoint.Payload, &op); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if op.CardID != "card-1" || op.Status != cardStatusDetached || op.DisableSeq != 5 || op.UpdateSeq != 6 {
		t.Fatalf("operation=%#v, want detached checkpoint at sequence 5/6", op)
	}
	if op.TaskCard == nil || op.TaskCard.Status != cardStatusDetached {
		t.Fatalf("task card=%#v, want detached status", op.TaskCard)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := stream.DeliverPreparedSupersede(context.Background(), checkpoint); err != nil {
			t.Fatalf("DeliverPreparedSupersede attempt %d: %v", attempt, err)
		}
	}
	if len(cardKit.streamingSeqs) != 1 || cardKit.streamingSeqs[0] != 5 ||
		len(cardKit.updateSeqs) != 1 || cardKit.updateSeqs[0] != 6 {
		t.Fatalf("streaming=%#v updates=%#v, want one idempotent replay of 5/6", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
}

// TestFeishuCommitSupersedeAtHandoffRollsBackFailedPersistAndReplaysSuccess 确认
// outbox 提交在旧卡临界区内完成，失败后旧流恢复，成功后的 checkpoint 可直接重放。
func TestFeishuCommitSupersedeAtHandoffRollsBackFailedPersistAndReplaysSuccess(t *testing.T) {
	cardKit := &fakeIdempotentCardKitClient{}
	stream := &feishuStream{
		cardKit: cardKit, cardID: "card-1", title: "Codex", sequence: 1,
		lastSummary: "摘要", lastContent: "进展 A", throttle: 0, now: time.Now,
	}
	persistErr := errors.New("outbox write failed")
	var failed platform.SupersedeCheckpoint
	err := stream.CommitSupersedeAtHandoff("已转移", "commit-handoff-1", "", func(checkpoint platform.SupersedeCheckpoint) error {
		failed = checkpoint
		return persistErr
	})
	if !errors.Is(err, persistErr) {
		t.Fatalf("CommitSupersedeAtHandoff error=%v, want persist failure", err)
	}
	var failedOp feishuStreamTerminalOp
	if err := json.Unmarshal(failed.Payload, &failedOp); err != nil {
		t.Fatalf("decode failed checkpoint: %v", err)
	}
	if failedOp.DisableSeq != 2 || failedOp.UpdateSeq != 3 {
		t.Fatalf("failed checkpoint seqs=%d/%d, want 2/3", failedOp.DisableSeq, failedOp.UpdateSeq)
	}
	if _, err := stream.DurableReference(); err != nil {
		t.Fatalf("failed persist must restore old stream: %v", err)
	}
	if err := stream.Update(context.Background(), "恢复后的进度"); err != nil {
		t.Fatalf("Update after failed persist: %v", err)
	}

	var committed platform.SupersedeCheckpoint
	if err := stream.CommitSupersedeAtHandoff("已转移", "commit-handoff-1", "", func(checkpoint platform.SupersedeCheckpoint) error {
		committed = checkpoint
		return nil
	}); err != nil {
		t.Fatalf("CommitSupersedeAtHandoff: %v", err)
	}
	var committedOp feishuStreamTerminalOp
	if err := json.Unmarshal(committed.Payload, &committedOp); err != nil {
		t.Fatalf("decode committed checkpoint: %v", err)
	}
	if committedOp.DisableSeq != 5 || committedOp.UpdateSeq != 6 {
		t.Fatalf("committed checkpoint seqs=%d/%d, want 5/6 after resumed progress", committedOp.DisableSeq, committedOp.UpdateSeq)
	}
	if err := stream.DeliverPreparedSupersede(context.Background(), committed); err != nil {
		t.Fatalf("DeliverPreparedSupersede: %v", err)
	}
	if len(cardKit.streamingSeqs) != 1 || cardKit.streamingSeqs[0] != 5 ||
		len(cardKit.updateSeqs) != 1 || cardKit.updateSeqs[0] != 6 {
		t.Fatalf("streaming=%#v updates=%#v, want committed 5/6", cardKit.streamingSeqs, cardKit.updateSeqs)
	}
}

// TestFeishuCommitHandoffFreezesApprovalRoutingBeforeDelivery 验证 checkpoint 落盘后、
// 释放旧卡锁前，审批写入已切换到后继卡（supersede）或被拒绝（detach），
// 不会在旧卡上追加更大序号导致投递 300317。
func TestFeishuCommitHandoffFreezesApprovalRoutingBeforeDelivery(t *testing.T) {
	for _, detach := range []bool{false, true} {
		name := "supersede"
		if detach {
			name = "detach"
		}
		t.Run(name, func(t *testing.T) {
			cardKit := &fakeIdempotentCardKitClient{
				fakeCardKitClient: fakeCardKitClient{rejectStaleSequence: true},
			}
			registry := newTaskCardRegistry()
			registry.recordWithSequence("card-old", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "进展"}, 1)
			registry.recordWithSequence("card-new", cardOptions{Status: cardStatusThinking, Title: "Codex", Content: "新卡"}, 0)
			stream := &feishuStream{
				cardKit: cardKit, taskCards: registry,
				cardID: "card-old", title: "Codex", sequence: 1,
				lastContent: "进展", throttle: 0, now: time.Now,
			}

			approvalStarted := make(chan struct{})
			releaseApproval := make(chan struct{})
			approvalDone := make(chan struct{})
			var approvalTarget string
			var approvalErr error
			go func() {
				close(approvalStarted)
				<-releaseApproval
				approvalErr = registry.withApprovalCardOperation("card-old", func(target string) error {
					approvalTarget = target
					_, sequence, ok := registry.addApprovalWithSequence(target, parsedCardAction{
						Approval: "req-2", Label: "拒绝", Choice: "deny_once", Status: approvalStatusArchived,
					})
					if !ok {
						return nil
					}
					return cardKit.UpdateCard(context.Background(), target, "{}", sequence)
				})
				close(approvalDone)
			}()
			<-approvalStarted

			var checkpoint platform.SupersedeCheckpoint
			var err error
			if detach {
				err = stream.CommitDetachAtHandoff("已解除", "handoff-approval-detach", func(cp platform.SupersedeCheckpoint) error {
					checkpoint = cp
					return nil
				})
			} else {
				err = stream.CommitSupersedeAtHandoff("已转移", "handoff-approval-supersede", "card-new", func(cp platform.SupersedeCheckpoint) error {
					checkpoint = cp
					return nil
				})
			}
			if err != nil {
				t.Fatalf("commit handoff: %v", err)
			}
			close(releaseApproval)
			select {
			case <-approvalDone:
			case <-time.After(time.Second):
				t.Fatal("approval did not finish")
			}

			if detach {
				if !errors.Is(approvalErr, errApprovalCardFrozen) {
					t.Fatalf("detach approval error=%v, want frozen", approvalErr)
				}
				if approvalTarget != "" {
					t.Fatalf("detach approval target=%q, want no write target", approvalTarget)
				}
			} else {
				if approvalErr != nil {
					t.Fatalf("supersede approval error=%v", approvalErr)
				}
				if approvalTarget != "card-new" {
					t.Fatalf("supersede approval target=%q, want card-new", approvalTarget)
				}
			}

			if err := stream.DeliverPreparedSupersede(context.Background(), checkpoint); err != nil {
				t.Fatalf("deliver checkpoint: %v", err)
			}
			if got := cardKit.updateCountFor("card-old"); got != 1 {
				t.Fatalf("old card update count=%d, want only checkpoint update", got)
			}
			if len(cardKit.updateSeqs) == 0 || cardKit.updateSeqs[len(cardKit.updateSeqs)-1] != 3 {
				t.Fatalf("update seqs=%#v, want checkpoint update 3 last", cardKit.updateSeqs)
			}
		})
	}
}

// TestFeishuHandoffFailureRestoresPendingThrottledUpdate 验证交接落盘失败后，
// 冻结前尚未刷出的节流内容会重新调度并写入旧卡，且序号继续单调递增。
func TestFeishuHandoffFailureRestoresPendingThrottledUpdate(t *testing.T) {
	var clockMu sync.Mutex
	current := time.Unix(1700000000, 0)
	advanceClock := func(delay time.Duration) {
		clockMu.Lock()
		current = current.Add(delay)
		clockMu.Unlock()
	}
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	cardKit := &fakeCardKitClient{streamStarted: make(chan struct{}, 1)}
	stream := &feishuStream{
		cardKit: cardKit, cardID: "card-old", title: "Codex", sequence: 1,
		lastContent: "初始进展", lastUpdate: current, throttle: time.Second, now: now,
	}
	if err := stream.Update(context.Background(), "挂起进度"); err != nil {
		t.Fatalf("queue pending update: %v", err)
	}
	advanceClock(2 * time.Second)

	persistErr := errors.New("outbox write failed")
	err := stream.CommitSupersedeAtHandoff("已转移", "handoff-pending-1", "", func(platform.SupersedeCheckpoint) error {
		return persistErr
	})
	if !errors.Is(err, persistErr) {
		t.Fatalf("CommitSupersedeAtHandoff error=%v, want persist failure", err)
	}

	select {
	case <-cardKit.streamStarted:
	case <-time.After(time.Second):
		t.Fatal("pending throttled update was not restored and flushed")
	}
	if len(cardKit.streamTexts) == 0 || cardKit.streamTexts[len(cardKit.streamTexts)-1] != "挂起进度" {
		t.Fatalf("stream texts=%#v, want restored pending content", cardKit.streamTexts)
	}
	if len(cardKit.streamSeqs) == 0 || cardKit.streamSeqs[len(cardKit.streamSeqs)-1] <= 3 {
		t.Fatalf("stream seqs=%#v, want monotonic sequence after 3", cardKit.streamSeqs)
	}
}
