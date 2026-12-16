package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestConversationViewFillsUpdatedAtAndAwaitDesktopFromTranscript(t *testing.T) {
	appDataDir := t.TempDir()
	conversationID := "conv-summary"
	path, err := TranscriptPath(appDataDir, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, path,
		"{\"type\":\"USER_INPUT\",\"content\":\"开始任务\"}\n",
		"{\"type\":\"PLANNER_RESPONSE\",\"tool_calls\":[{\"name\":\"ask_question\",\"args\":{\"question\":\"选哪个\"}}]}\n",
	)
	server, err := NewServer(ServerOptions{AppDataDir: appDataDir, ProjectsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	view := server.conversationView(UpstreamConversation{ID: conversationID, RunState: "RUN_STATE_IDLE"})
	if view.UpdatedAt == "" {
		t.Fatal("UpdatedAt must be filled from transcript mtime")
	}
	if !view.AwaitDesktop {
		t.Fatalf("AwaitDesktop = false, want unresolved ask_question evidence: %+v", view)
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("{\"type\":\"USER_INPUT\",\"content\":\"选择 A\"}\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	next := server.conversationView(UpstreamConversation{ID: conversationID, RunState: "RUN_STATE_IDLE"})
	if next.AwaitDesktop {
		t.Fatal("AwaitDesktop must clear after a new user input")
	}
}

func TestConversationSummaryIsBackwardCompatibleJSON(t *testing.T) {
	payload, err := json.Marshal(Conversation{ID: "conv-1"})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["updated_at"]; ok {
		t.Fatal("empty updated_at must be omitted")
	}
	if _, ok := decoded["await_desktop"]; ok {
		t.Fatal("false await_desktop must be omitted")
	}
	_ = context.Background()
}

func TestConversationViewMissingTranscriptIsEmpty(t *testing.T) {
	server, err := NewServer(ServerOptions{AppDataDir: filepath.Join(t.TempDir(), "missing"), ProjectsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	view := server.conversationView(UpstreamConversation{ID: "conv-missing", RunState: "RUN_STATE_IDLE"})
	if view.UpdatedAt != "" || view.AwaitDesktop {
		t.Fatalf("missing transcript summary = %+v, want empty", view)
	}
}
