package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func codexTestTurnsList(t *testing.T, turns []map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(map[string]any{"data": turns, "nextCursor": nil})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func codexTestItemsList(t *testing.T, turnID string, items []codexThreadItem) json.RawMessage {
	t.Helper()
	entries := make([]map[string]any, 0, len(items))
	for _, item := range items {
		entries = append(entries, map[string]any{"turnId": turnID, "item": item})
	}
	data, err := json.Marshal(map[string]any{"data": entries, "nextCursor": nil})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCodexReadRecentMessagesUsesTurnsAndItemsList(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, Cwd: t.TempDir(),
	})
	itemsByTurn := map[string][]codexThreadItem{
		"turn-3": {
			{ID: "u3", Type: "userMessage", Text: "问3"},
			{ID: "c3", Type: "agentMessage", Phase: "commentary", Text: "注释3"},
			{ID: "a3", Type: "agentMessage", Phase: "final_answer", Text: "答3"},
		},
		"turn-2": {
			{ID: "u2", Type: "userMessage", Text: "问2"},
			{ID: "a2", Type: "agentMessage", Text: "答2"},
		},
		"turn-1": {
			{ID: "u1", Type: "userMessage", Text: "问1"},
			{ID: "a1", Type: "agentMessage", Phase: "final_answer", Text: "答1"},
		},
	}
	var metadataParams map[string]interface{}
	var itemCalls []string
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		request, _ := params.(map[string]interface{})
		switch method {
		case "thread/turns/list":
			metadataParams = request
			return codexTestTurnsList(t, []map[string]any{
				{"id": "turn-3", "status": "completed", "items": []any{}},
				{"id": "turn-2", "status": "completed", "items": []any{}},
				{"id": "turn-1", "status": "completed", "items": []any{}},
			}), nil
		case "thread/items/list":
			turnID := fmt.Sprint(request["turnId"])
			itemCalls = append(itemCalls, turnID)
			return codexTestItemsList(t, turnID, itemsByTurn[turnID]), nil
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
	}

	messages, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 10)
	if err != nil {
		t.Fatalf("ReadCodexThreadRecentMessages() error=%v", err)
	}
	if metadataParams["itemsView"] != "notLoaded" || metadataParams["sortDirection"] != "desc" ||
		metadataParams["limit"] != 10 {
		t.Fatalf("metadata params=%#v, want desc notLoaded limit=10", metadataParams)
	}
	want := []struct{ role, text, turnID, id string }{
		{"user", "问1", "turn-1", "u1"},
		{"assistant", "答1", "turn-1", "a1"},
		{"user", "问2", "turn-2", "u2"},
		{"assistant", "答2", "turn-2", "a2"},
		{"user", "问3", "turn-3", "u3"},
		{"assistant", "答3", "turn-3", "a3"},
	}
	if len(messages) != len(want) {
		t.Fatalf("messages=%+v, want %d", messages, len(want))
	}
	for index, entry := range want {
		got := messages[index]
		if got.Role != entry.role || got.Text != entry.text || got.TurnID != entry.turnID || got.ID != entry.id {
			t.Fatalf("message %d=%+v, want %+v", index, got, entry)
		}
	}
	if strings.Join(itemCalls, ",") != "turn-3,turn-2,turn-1" {
		t.Fatalf("item calls=%v, want newest to oldest", itemCalls)
	}
}

func TestCodexReadRecentMessagesFallsBackToFullTurnView(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, Cwd: t.TempDir(),
	})
	fullCalls := 0
	itemCalls := 0
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		request, _ := params.(map[string]interface{})
		switch method {
		case "thread/turns/list":
			switch request["itemsView"] {
			case "notLoaded":
				return codexTestTurnsList(t, []map[string]any{
					{"id": "turn-2", "status": "completed", "items": []any{}},
					{"id": "turn-1", "status": "completed", "items": []any{}},
				}), nil
			case "full":
				fullCalls++
				if request["sortDirection"] != "desc" || request["limit"] != 10 {
					t.Fatalf("full params=%#v", request)
				}
				return codexTestTurnsList(t, []map[string]any{
					{"id": "turn-2", "status": "completed", "items": []codexThreadItem{
						{ID: "u2", Type: "userMessage", Text: "问2"},
						{ID: "c2", Type: "agentMessage", Phase: "commentary", Text: "注释2"},
						{ID: "a2", Type: "agentMessage", Phase: "final_answer", Text: "答2"},
					}},
					{"id": "turn-1", "status": "completed", "items": []codexThreadItem{
						{ID: "u1", Type: "userMessage", Text: "问1"},
						{ID: "a1", Type: "agentMessage", Phase: "final_answer", Text: "答1"},
					}},
				}), nil
			default:
				t.Fatalf("unexpected itemsView=%v", request["itemsView"])
			}
		case "thread/items/list":
			itemCalls++
			return nil, fmt.Errorf("agent error: thread/items/list is not supported yet")
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
		return nil, fmt.Errorf("unreachable")
	}

	messages, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 10)
	if err != nil {
		t.Fatalf("ReadCodexThreadRecentMessages() error=%v", err)
	}
	if fullCalls != 1 || itemCalls != 1 {
		t.Fatalf("fullCalls=%d itemCalls=%d, want one items attempt and one full fallback", fullCalls, itemCalls)
	}
	got := make([]string, 0, len(messages))
	for _, message := range messages {
		got = append(got, message.Role+":"+message.Text)
	}
	want := "user:问1,assistant:答1,user:问2,assistant:答2"
	if strings.Join(got, ",") != want {
		t.Fatalf("messages=%v, want %s", got, want)
	}
}

func TestCodexReadRecentMessagesRespectsCountAndByteBudgets(t *testing.T) {
	t.Run("stops loading older turns after 20 messages", func(t *testing.T) {
		a := NewACPAgent(ACPAgentConfig{
			Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, Cwd: t.TempDir(),
		})
		turnsDesc := make([]map[string]any, 0, 12)
		for index := 12; index >= 1; index-- {
			turnsDesc = append(turnsDesc, map[string]any{
				"id": fmt.Sprintf("turn-%d", index), "status": "completed", "items": []any{},
			})
		}
		itemCalls := 0
		a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
			request, _ := params.(map[string]interface{})
			switch method {
			case "thread/turns/list":
				return codexTestTurnsList(t, turnsDesc), nil
			case "thread/items/list":
				itemCalls++
				turnID := fmt.Sprint(request["turnId"])
				index := strings.TrimPrefix(turnID, "turn-")
				return codexTestItemsList(t, turnID, []codexThreadItem{
					{ID: "u" + index, Type: "userMessage", Text: "问" + index},
					{ID: "a" + index, Type: "agentMessage", Phase: "final_answer", Text: "答" + index},
				}), nil
			default:
				return nil, fmt.Errorf("unexpected method %s", method)
			}
		}
		messages, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 12)
		if err != nil {
			t.Fatalf("ReadCodexThreadRecentMessages() error=%v", err)
		}
		if len(messages) != maxCodexRecentMessages {
			t.Fatalf("messages=%d, want %d", len(messages), maxCodexRecentMessages)
		}
		if messages[0].Text != "问3" || messages[len(messages)-1].Text != "答12" {
			t.Fatalf("message window=%q .. %q, want 问3 .. 答12", messages[0].Text, messages[len(messages)-1].Text)
		}
		if itemCalls != 10 {
			t.Fatalf("item calls=%d, want 10 newest turns only", itemCalls)
		}
	})

	t.Run("trims full fallback to 256 KiB", func(t *testing.T) {
		a := NewACPAgent(ACPAgentConfig{
			Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, Cwd: t.TempDir(),
		})
		chunk := strings.Repeat("x", 100<<10)
		a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
			request, _ := params.(map[string]interface{})
			switch method {
			case "thread/turns/list":
				if request["itemsView"] == "notLoaded" {
					return codexTestTurnsList(t, []map[string]any{
						{"id": "turn-3", "status": "completed", "items": []any{}},
						{"id": "turn-2", "status": "completed", "items": []any{}},
						{"id": "turn-1", "status": "completed", "items": []any{}},
					}), nil
				}
				return codexTestTurnsList(t, []map[string]any{
					{"id": "turn-3", "status": "completed", "items": []codexThreadItem{
						{ID: "u3", Type: "userMessage", Text: "问3" + chunk},
						{ID: "a3", Type: "agentMessage", Phase: "final_answer", Text: "答3" + chunk},
					}},
					{"id": "turn-2", "status": "completed", "items": []codexThreadItem{
						{ID: "u2", Type: "userMessage", Text: "问2" + chunk},
						{ID: "a2", Type: "agentMessage", Phase: "final_answer", Text: "答2" + chunk},
					}},
					{"id": "turn-1", "status": "completed", "items": []codexThreadItem{
						{ID: "u1", Type: "userMessage", Text: "问1" + chunk},
						{ID: "a1", Type: "agentMessage", Phase: "final_answer", Text: "答1" + chunk},
					}},
				}), nil
			case "thread/items/list":
				return nil, fmt.Errorf("agent error: thread/items/list is not supported yet")
			default:
				return nil, fmt.Errorf("unexpected method %s", method)
			}
		}
		messages, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 10)
		if err != nil {
			t.Fatalf("ReadCodexThreadRecentMessages() error=%v", err)
		}
		if len(messages) == 0 {
			t.Fatal("byte budget must keep latest message")
		}
		total := 0
		for _, message := range messages {
			total += len(message.Text)
		}
		if total > maxCodexRecentBytes {
			t.Fatalf("recent bytes=%d, want <= %d", total, maxCodexRecentBytes)
		}
		if last := messages[len(messages)-1]; !strings.HasPrefix(last.Text, "答3") {
			t.Fatalf("latest message was not kept: %+v", last)
		}
	})
}

func TestCodexDesktopThreadStateBuildsRecentMessagesFromAllTurns(t *testing.T) {
	projection := codexDesktopProjectionState{
		order: []string{"turn-1", "turn-2"},
		turns: map[string]codexDesktopProjectedTurn{
			"turn-1": {
				id: "turn-1", status: "completed", order: []string{"u1", "c1", "a1"},
				items: map[string]codexDesktopProjectedItem{
					"u1": {id: "u1", itemType: "userMessage", text: "问1"},
					"c1": {id: "c1", itemType: "agentMessage", phase: "commentary", text: "注释1"},
					"a1": {id: "a1", itemType: "agentMessage", phase: "final_answer", text: "答1"},
				},
			},
			"turn-2": {
				id: "turn-2", status: "completed", order: []string{"u2", "a2"},
				items: map[string]codexDesktopProjectedItem{
					"u2": {id: "u2", itemType: "userMessage", text: "问2"},
					"a2": {id: "a2", itemType: "agentMessage", phase: "", text: "答2"},
				},
			},
		},
	}
	state := buildCodexDesktopThreadState(codexDesktopThreadStateSpec{
		threadID: "thread-1", raw: map[string]any{}, projection: projection,
	})
	want := []struct{ id, role, text, turnID string }{
		{"u1", "user", "问1", "turn-1"},
		{"a1", "assistant", "答1", "turn-1"},
		{"u2", "user", "问2", "turn-2"},
		{"a2", "assistant", "答2", "turn-2"},
	}
	if len(state.RecentMessages) != len(want) {
		t.Fatalf("recent messages=%+v, want %d", state.RecentMessages, len(want))
	}
	for index, entry := range want {
		got := state.RecentMessages[index]
		if got.ID != entry.id || got.Role != entry.role || got.Text != entry.text || got.TurnID != entry.turnID {
			t.Fatalf("recent message %d=%+v, want %+v", index, got, entry)
		}
	}

	t.Run("count cap keeps latest 20", func(t *testing.T) {
		capped := codexDesktopProjectionState{
			turns: make(map[string]codexDesktopProjectedTurn),
		}
		for index := 1; index <= 15; index++ {
			turnID := fmt.Sprintf("turn-%d", index)
			capped.order = append(capped.order, turnID)
			capped.turns[turnID] = codexDesktopProjectedTurn{
				id: turnID, status: "completed",
				order: []string{fmt.Sprintf("u%d", index), fmt.Sprintf("a%d", index)},
				items: map[string]codexDesktopProjectedItem{
					fmt.Sprintf("u%d", index): {itemType: "userMessage", text: fmt.Sprintf("问-%d", index)},
					fmt.Sprintf("a%d", index): {itemType: "agentMessage", phase: "final_answer", text: fmt.Sprintf("答-%d", index)},
				},
			}
		}
		cappedState := buildCodexDesktopThreadState(codexDesktopThreadStateSpec{
			threadID: "thread-1", raw: map[string]any{}, projection: capped,
		})
		if len(cappedState.RecentMessages) != maxCodexRecentMessages {
			t.Fatalf("capped messages=%d, want %d", len(cappedState.RecentMessages), maxCodexRecentMessages)
		}
		if cappedState.RecentMessages[0].Text != "问-6" ||
			cappedState.RecentMessages[len(cappedState.RecentMessages)-1].Text != "答-15" {
			t.Fatalf("capped window=%+v", cappedState.RecentMessages)
		}
	})

	t.Run("byte budget trims oldest", func(t *testing.T) {
		chunk := strings.Repeat("z", 100<<10)
		huge := codexDesktopProjectionState{
			order: []string{"turn-1", "turn-2"},
			turns: map[string]codexDesktopProjectedTurn{
				"turn-1": {
					id: "turn-1", status: "completed", order: []string{"u1", "a1"},
					items: map[string]codexDesktopProjectedItem{
						"u1": {itemType: "userMessage", text: "问1" + chunk},
						"a1": {itemType: "agentMessage", phase: "final_answer", text: "答1" + chunk},
					},
				},
				"turn-2": {
					id: "turn-2", status: "completed", order: []string{"u2", "a2"},
					items: map[string]codexDesktopProjectedItem{
						"u2": {itemType: "userMessage", text: "问2" + chunk},
						"a2": {itemType: "agentMessage", phase: "final_answer", text: "答2" + chunk},
					},
				},
			},
		}
		hugeState := buildCodexDesktopThreadState(codexDesktopThreadStateSpec{
			threadID: "thread-1", raw: map[string]any{}, projection: huge,
		})
		if len(hugeState.RecentMessages) == 0 {
			t.Fatal("byte budget must keep latest message")
		}
		total := 0
		for _, message := range hugeState.RecentMessages {
			total += len(message.Text)
		}
		if total > maxCodexRecentBytes {
			t.Fatalf("recent bytes=%d, want <= %d", total, maxCodexRecentBytes)
		}
		if last := hugeState.RecentMessages[len(hugeState.RecentMessages)-1]; !strings.HasPrefix(last.Text, "答2") {
			t.Fatalf("latest message was not kept: %+v", last)
		}
	})
}

func TestCodexReadRecentMessagesDesktopPathUsesProjectedHistory(t *testing.T) {
	store := newCodexDesktopStateStore(codexDesktopStateOptions{})
	raw := desktopProjectionFixture("thread-1", []any{
		desktopTurnFixture("turn-1", "completed", []any{
			map[string]any{"id": "u1", "type": "userMessage", "text": "问1"},
			map[string]any{"id": "c1", "type": "agentMessage", "phase": "commentary", "text": "注释1"},
			map[string]any{"id": "a1", "type": "agentMessage", "phase": "final_answer", "text": "答1"},
		}),
		desktopTurnFixture("turn-2", "completed", []any{
			map[string]any{"id": "u2", "type": "userMessage", "text": "问2"},
			map[string]any{"id": "a2", "type": "agentMessage", "phase": "", "text": "答2"},
		}),
	})
	if _, err := store.applySnapshot(codexDesktopSnapshotSpec{
		threadID: "thread-1", epoch: 1, revision: 1, raw: raw,
	}); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, Cwd: t.TempDir(),
	})
	a.desktopRuntime = &codexDesktopRuntime{state: store}
	a.setCodexRuntimeMode(CodexRuntimeDesktop)

	all, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 0)
	if err != nil {
		t.Fatalf("ReadCodexThreadRecentMessages(default) error=%v", err)
	}
	wantAll := []string{"user:问1", "assistant:答1", "user:问2", "assistant:答2"}
	if got := codexRecentMessageStrings(all); strings.Join(got, "|") != strings.Join(wantAll, "|") {
		t.Fatalf("all messages=%v, want %v", got, wantAll)
	}
	latest, err := a.ReadCodexThreadRecentMessages(context.Background(), "conversation-1", "thread-1", 1)
	if err != nil {
		t.Fatalf("ReadCodexThreadRecentMessages(maxTurns=1) error=%v", err)
	}
	wantLatest := []string{"user:问2", "assistant:答2"}
	if got := codexRecentMessageStrings(latest); strings.Join(got, "|") != strings.Join(wantLatest, "|") {
		t.Fatalf("latest turn messages=%v, want %v", got, wantLatest)
	}
}

func codexRecentMessageStrings(messages []CodexThreadMessage) []string {
	result := make([]string, 0, len(messages))
	for _, message := range messages {
		result = append(result, message.Role+":"+message.Text)
	}
	return result
}
