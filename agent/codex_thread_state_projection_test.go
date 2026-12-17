package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCodexThreadStatePreservesLatestTurnFailure(t *testing.T) {
	for _, test := range []struct {
		name      string
		rawError  string
		wantError string
	}{
		{
			name:      "model requires newer Codex",
			rawError:  `{"message":"The 'gpt-6-astra' model requires a newer version of Codex. Please upgrade to the latest app or CLI and try again.","codexErrorInfo":"other"}`,
			wantError: "model requires a newer version of Codex",
		},
		{
			name:      "failure without details",
			rawError:  `null`,
			wantError: "Codex 任务执行失败",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var response codexThreadReadResponse
			payload := fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":"idle"},"turns":[{"id":"turn-new","status":"failed","error":%s,"items":[]}]}}`, test.rawError)
			if err := json.Unmarshal([]byte(payload), &response); err != nil {
				t.Fatal(err)
			}
			state := codexThreadStateFromSnapshot(response.Thread)
			err := failedCodexThreadStateError(state)
			if !errors.Is(err, ErrCodexTurnTerminal) || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("failure=%v, want terminal error containing %q", err, test.wantError)
			}
		})
	}
}

func TestCodexThreadStateDoesNotReusePreviousTurnError(t *testing.T) {
	var response codexThreadReadResponse
	payload := `{"thread":{"id":"thread-1","status":{"type":"idle"},"turns":[{"id":"turn-old","status":"failed","error":{"message":"previous failure"}},{"id":"turn-new","status":"completed","error":null}]}}`
	if err := json.Unmarshal([]byte(payload), &response); err != nil {
		t.Fatal(err)
	}
	state := codexThreadStateFromSnapshot(response.Thread)
	if state.LastTurnID != "turn-new" || state.LastTurnError != "" || failedCodexThreadStateError(state) != nil {
		t.Fatalf("state=%#v, latest turn must not reuse the previous failure", state)
	}
}

func TestCodexThreadStateDoesNotReusePreviousTurnFinalText(t *testing.T) {
	state := codexThreadStateFromSnapshot(codexThreadSnapshot{
		ID: "thread-1",
		Turns: []codexTurnSnapshot{
			{ID: "turn-old", Status: "completed", Items: []codexThreadItem{
				{ID: "old-final", Type: "agentMessage", Phase: "final_answer", Text: "旧回答"},
			}},
			{ID: "turn-new", Status: "completed", Items: []codexThreadItem{
				{ID: "new-user", Type: "userMessage", Text: "新问题"},
			}},
		},
	})
	if state.LastTurnID != "turn-new" || state.LastAgentMessageText != "" {
		t.Fatalf("state=%#v, latest turn must not reuse the previous answer", state)
	}
}

func TestCodexDesktopStateUsesOnlyLatestTurnFinalAnswer(t *testing.T) {
	projection := codexDesktopProjectionState{
		order: []string{"turn-old", "turn-new"},
		turns: map[string]codexDesktopProjectedTurn{
			"turn-old": {
				id: "turn-old", status: "completed", order: []string{"old-final"},
				items: map[string]codexDesktopProjectedItem{
					"old-final": {id: "old-final", itemType: "agentMessage", phase: "final_answer", text: "旧回答"},
				},
			},
			"turn-new": {
				id: "turn-new", status: "completed", order: []string{"commentary"},
				items: map[string]codexDesktopProjectedItem{
					"commentary": {id: "commentary", itemType: "agentMessage", phase: "commentary", text: "处理中"},
				},
			},
		},
	}
	state := buildCodexDesktopThreadState(codexDesktopThreadStateSpec{
		threadID: "thread-1", raw: map[string]any{}, projection: projection,
	})
	if state.LastTurnID != "turn-new" || state.LastAgentMessageText != "" {
		t.Fatalf("state=%#v, commentary/previous answer must not become the new final", state)
	}
}

func TestCodexAppServerActiveTurnReplayShowsOnlyVisibleMessages(t *testing.T) {
	items := []codexThreadItem{
		{ID: "commentary", Type: "agentMessage", Phase: "commentary", Text: "正在复核当前实现。"},
		{ID: "command", Type: "commandExecution", Text: "不应展示的命令输出"},
		{ID: "reasoning", Type: "reasoning", Text: "不应展示的推理"},
		{ID: "final", Type: "agentMessage", Phase: "final_answer", Text: "最终回答不应进入进度"},
	}
	events := projectCodexAppServerActiveTurnEvents(codexThreadSnapshot{
		ID: "thread-1", Turns: []codexTurnSnapshot{{ID: "turn-1", Status: "inProgress", Items: items}},
	}, "turn-1")
	if len(events) != 3 {
		t.Fatalf("events=%#v, want commentary, hidden activity, and final candidate", events)
	}
	if events[0].Kind != "item_completed" || events[0].MessagePhase != "commentary" || events[0].Text != "正在复核当前实现。" {
		t.Fatalf("commentary=%#v", events[0])
	}
	if events[1].Kind != "activity" || events[1].Text != "" {
		t.Fatalf("command activity=%#v", events[1])
	}
	if events[2].Kind != "item_completed" || events[2].MessagePhase != "final_answer" {
		t.Fatalf("final candidate=%#v", events[2])
	}
}

func TestCodexAppServerActiveTurnReplayHasNoFixedEventLimit(t *testing.T) {
	items := make([]codexThreadItem, 300)
	for index := range items {
		items[index] = codexThreadItem{
			ID: fmt.Sprintf("commentary-%03d", index), Type: "agentMessage",
			Phase: "commentary", Text: fmt.Sprintf("进度 %03d", index),
		}
	}
	events := projectCodexAppServerActiveTurnEvents(codexThreadSnapshot{
		ID: "thread-1", Turns: []codexTurnSnapshot{{ID: "turn-1", Status: "inProgress", Items: items}},
	}, "turn-1")
	if len(events) != len(items) || events[len(events)-1].ItemID != "commentary-299" {
		t.Fatalf("replayed=%d last=%#v, want all %d messages", len(events), events[len(events)-1], len(items))
	}
}

func TestCodexThreadStateExtractsRecentMessagesSkippingCommentary(t *testing.T) {
	state := codexThreadStateFromSnapshot(codexThreadSnapshot{
		ID: "thread-1",
		Turns: []codexTurnSnapshot{
			{ID: "turn-1", Status: "completed", Items: []codexThreadItem{
				{ID: "u1", Type: "userMessage", Text: "第一问"},
				{ID: "commentary", Type: "agentMessage", Phase: "commentary", Text: "中间注释"},
				{ID: "a1", Type: "agentMessage", Phase: "final_answer", Text: "第一答"},
			}},
			{ID: "turn-2", Status: "completed", Items: []codexThreadItem{
				{ID: "u2", Type: "userMessage", Content: json.RawMessage(`[{"type":"text","text":"第二问"}]`)},
				{ID: "a2", Type: "agentMessage", Text: "第二答"},
			}},
		},
	})
	if len(state.RecentMessages) != 4 {
		t.Fatalf("recent messages=%+v, want 4", state.RecentMessages)
	}
	want := []struct {
		id, role, text, turnID string
	}{
		{"u1", "user", "第一问", "turn-1"},
		{"a1", "assistant", "第一答", "turn-1"},
		{"u2", "user", "第二问", "turn-2"},
		{"a2", "assistant", "第二答", "turn-2"},
	}
	for index, entry := range want {
		got := state.RecentMessages[index]
		if got.ID != entry.id || got.Role != entry.role || got.Text != entry.text || got.TurnID != entry.turnID {
			t.Fatalf("recent message %d=%+v, want %+v", index, got, entry)
		}
	}
}

func TestCodexThreadStateCapsRecentMessagesAndBytes(t *testing.T) {
	var turns []codexTurnSnapshot
	for index := 1; index <= 15; index++ {
		turns = append(turns, codexTurnSnapshot{
			ID: fmt.Sprintf("turn-%d", index),
			Items: []codexThreadItem{
				{ID: fmt.Sprintf("u-%d", index), Type: "userMessage", Text: fmt.Sprintf("问-%d", index)},
				{ID: fmt.Sprintf("a-%d", index), Type: "agentMessage", Phase: "final_answer", Text: fmt.Sprintf("答-%d", index)},
			},
		})
	}
	state := codexThreadStateFromSnapshot(codexThreadSnapshot{ID: "thread-1", Turns: turns})
	if len(state.RecentMessages) != maxCodexRecentMessages {
		t.Fatalf("recent messages=%d, want %d", len(state.RecentMessages), maxCodexRecentMessages)
	}
	first := state.RecentMessages[0]
	last := state.RecentMessages[len(state.RecentMessages)-1]
	if first.Text != "问-6" || last.Text != "答-15" {
		t.Fatalf("recent window=%q .. %q, want 问-6 .. 答-15", first.Text, last.Text)
	}

	chunk := strings.Repeat("b", 100<<10)
	var largeTurns []codexTurnSnapshot
	for index := 1; index <= 3; index++ {
		largeTurns = append(largeTurns, codexTurnSnapshot{
			ID: fmt.Sprintf("turn-large-%d", index),
			Items: []codexThreadItem{
				{ID: fmt.Sprintf("ul-%d", index), Type: "userMessage", Text: fmt.Sprintf("问-%d", index) + chunk},
				{ID: fmt.Sprintf("al-%d", index), Type: "agentMessage", Phase: "final_answer", Text: fmt.Sprintf("答-%d", index) + chunk},
			},
		})
	}
	large := codexThreadStateFromSnapshot(codexThreadSnapshot{ID: "thread-large", Turns: largeTurns})
	if len(large.RecentMessages) == 0 {
		t.Fatal("byte budget must keep at least the latest message")
	}
	total := 0
	for _, message := range large.RecentMessages {
		total += len(message.Text)
	}
	if total > maxCodexRecentBytes {
		t.Fatalf("recent bytes=%d, want <= %d", total, maxCodexRecentBytes)
	}
	if last := large.RecentMessages[len(large.RecentMessages)-1]; !strings.HasPrefix(last.Text, "答-3") {
		t.Fatalf("latest message was not kept: %+v", last)
	}
}
