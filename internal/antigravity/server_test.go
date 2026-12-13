package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeService struct {
	mu            sync.Mutex
	conversations []UpstreamConversation
	created       []CreateConversationRequest
	getErr        error
}

func (f *fakeService) ListConversations(context.Context) ([]UpstreamConversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]UpstreamConversation(nil), f.conversations...), nil
}

func (f *fakeService) GetConversation(_ context.Context, id string) (UpstreamConversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return UpstreamConversation{}, f.getErr
	}
	for _, conversation := range f.conversations {
		if conversation.ID == id {
			return conversation, nil
		}
	}
	return UpstreamConversation{ID: id, Title: "Remote", RunState: "RUN_STATE_IDLE"}, nil
}

func (f *fakeService) CreateConversation(_ context.Context, req CreateConversationRequest) (UpstreamConversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	return UpstreamConversation{ID: "new-conversation", Title: req.Title, ProjectID: req.ProjectID, RunState: "RUN_STATE_RUNNING"}, nil
}

type fakeRunner struct {
	mu       sync.Mutex
	messages []string
	err      error
}

func (f *fakeRunner) SendMessage(_ context.Context, id string, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.messages = append(f.messages, id+"\x00"+content)
	return nil
}

func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func startTestServer(t *testing.T, opts ServerOptions) (*Server, *Client, context.CancelFunc, <-chan error) {
	t.Helper()
	if opts.SocketPath == "" {
		opts.SocketPath = shortSocketPath(t)
	}
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	client, err := NewClient(opts.SocketPath)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, healthErr := client.Health(probeCtx)
		probeCancel()
		if healthErr == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("sidecar did not become healthy: %v", healthErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return server, client, cancel, done
}

func TestSidecarSocketPermissionsAndGracefulCleanup(t *testing.T) {
	socketPath := shortSocketPath(t)
	_, client, cancel, done := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	info, err := os.Lstat(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(socketPath))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	health, err := client.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if health.ProtocolVersion != ProtocolVersion || health.InstanceID == "" {
		t.Fatalf("health = %+v", health)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sidecar did not stop")
	}
	if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("socket must be removed on shutdown: %v", err)
	}
}

func TestSidecarRejectsSecondInstance(t *testing.T) {
	socketPath := shortSocketPath(t)
	_, _, cancel, done := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	defer func() {
		cancel()
		<-done
	}()
	second, err := NewServer(ServerOptions{SocketPath: socketPath, ConversationService: &fakeService{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second instance error = %v, want ErrAlreadyRunning", err)
	}
}

func TestSidecarLockPersistsAndRejectsLiveInstance(t *testing.T) {
	socketPath := shortSocketPath(t)
	_, _, cancel, done := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	lockPath := socketPath + ".lock"
	info, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 600", info.Mode().Perm())
	}
	second, err := NewServer(ServerOptions{SocketPath: socketPath, ConversationService: &fakeService{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second instance error = %v, want ErrAlreadyRunning", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatalf("lock file must persist after shutdown: %v", err)
	}
	_, client, cancelAgain, doneAgain := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	defer func() {
		cancelAgain()
		<-doneAgain
	}()
	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("restart after lock release failed: %v", err)
	}
}

func TestSidecarDoesNotRemoveReplacedSocketOnExit(t *testing.T) {
	socketPath := shortSocketPath(t)
	_, _, cancel, done := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	replacement := filepath.Join(filepath.Dir(socketPath), "replacement")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, socketPath); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(socketPath)
	if err != nil {
		t.Fatalf("replacement path was removed: %v", err)
	}
	if string(data) != "replacement" {
		t.Fatalf("replacement content = %q", data)
	}
}

func TestSidecarRejectsSymlinkSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socketPath := filepath.Join(dir, "s.sock")
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, socketPath); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerOptions{SocketPath: socketPath, ConversationService: &fakeService{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Run(context.Background()); !errors.Is(err, ErrUnsafeSocket) {
		t.Fatalf("symlink error = %v, want ErrUnsafeSocket", err)
	}
	if _, err := os.Lstat(socketPath); err != nil {
		t.Fatalf("symlink must be left untouched: %v", err)
	}
}

func TestSidecarReplacesStaleSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socketPath := filepath.Join(dir, "s.sock")
	address, err := net.ResolveUnixAddr("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := net.ListenUnix("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socketPath); err != nil {
		t.Fatalf("stale socket file missing: %v", err)
	}
	_, client, cancel, done := startTestServer(t, ServerOptions{
		SocketPath: socketPath, ConversationService: &fakeService{},
	})
	defer func() {
		cancel()
		<-done
	}()
	if _, err := client.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarConversationEndpoints(t *testing.T) {
	appData := t.TempDir()
	projectsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectsDir, "p1.json"), []byte(`{"name":"Alpha"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conversationID := "conv-1"
	transcript, err := TranscriptPath(appData, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{\"type\":\"PLANNER_RESPONSE\",\"content\":\"previous\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := &fakeService{conversations: []UpstreamConversation{
		{ID: "conv-1", Title: "First", ProjectID: "p1", RunState: "RUN_STATE_RUNNING"},
		{ID: "conv-1", Title: "Duplicate", ProjectID: "p1"},
		{ID: "archived", Title: "Archived", ProjectID: "p1", Archived: true},
		{ID: "child", Title: "Child", ProjectID: "p1", ParentConversationID: "conv-1"},
	}}
	runner := &fakeRunner{}
	_, client, cancel, done := startTestServer(t, ServerOptions{
		AppDataDir: appData, ProjectsDir: projectsDir, ConversationService: service, Runner: runner,
	})
	defer func() {
		cancel()
		<-done
	}()

	conversations, err := client.ListConversations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(conversations) != 1 || conversations[0].ID != "conv-1" || conversations[0].ProjectName != "Alpha" {
		t.Fatalf("conversations = %+v", conversations)
	}

	conversation, baseline, err := client.GetConversation(context.Background(), conversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conversation.RunState != "RUN_STATE_RUNNING" || !baseline.HasHistory || baseline.LatestReply != "previous" || baseline.Offset == 0 {
		t.Fatalf("get = %+v baseline = %+v", conversation, baseline)
	}

	created, createdBaseline, err := client.CreateConversation(context.Background(), CreateConversationRequest{
		ProjectID: "p1", Title: "New", Prompt: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "new-conversation" || createdBaseline.Offset != 0 {
		t.Fatalf("create = %+v baseline = %+v", created, createdBaseline)
	}
	if len(service.created) != 1 || service.created[0].Prompt != "hello" {
		t.Fatalf("created requests = %+v", service.created)
	}

	if err := client.SendMessage(context.Background(), conversationID, "[WeClaw/飞书] hi"); err != nil {
		t.Fatal(err)
	}
	if len(runner.messages) != 1 || runner.messages[0] != conversationID+"\x00[WeClaw/飞书] hi" {
		t.Fatalf("runner messages = %q", runner.messages)
	}

	observed, err := client.Observe(context.Background(), conversationID, baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if observed.Discontinuous || len(observed.Events) != 0 {
		t.Fatalf("observe at baseline = %+v", observed)
	}
}

func TestSidecarRejectsOversizedBody(t *testing.T) {
	_, client, cancel, done := startTestServer(t, ServerOptions{ConversationService: &fakeService{}})
	defer func() {
		cancel()
		<-done
	}()
	// The private protocol limits every request body to 1 MiB.
	body := strings.Repeat("x", maxRequestBodyBytes+1)
	request, err := http.NewRequest(http.MethodPost, "http://antigravity/v1/conversations", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.httpClient.Do(request)
	if err != nil {
		// The server rejects the oversized body before reading it fully and may
		// close the connection while the client is still writing.
		return
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 400 {
		t.Fatalf("oversized body status = %d", response.StatusCode)
	}
}

func TestSidecarRejectsLongSocketPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("a", 120)+".sock")
	server, err := NewServer(ServerOptions{SocketPath: path, ConversationService: &fakeService{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("long path error = %v", err)
	}
}

func TestServerResponseCarriesEnvelope(t *testing.T) {
	service := &fakeService{conversations: []UpstreamConversation{{ID: "a", RunState: "RUN_STATE_IDLE"}}}
	server, client, cancel, done := startTestServer(t, ServerOptions{ConversationService: service})
	defer func() {
		cancel()
		<-done
	}()
	health, err := client.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if health.InstanceID != server.InstanceID() {
		t.Fatalf("instance id = %q, want %q", health.InstanceID, server.InstanceID())
	}
}

func TestClientRejectsTraversalAndReadsLargeObservePayload(t *testing.T) {
	appData := t.TempDir()
	conversationID := "conv-large"
	transcript, err := TranscriptPath(appData, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	largeBody := strings.Repeat("a", maxRequestBodyBytes+256*1024)
	line, err := json.Marshal(map[string]any{"type": "PLANNER_RESPONSE", "content": largeBody})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	service := &fakeService{conversations: []UpstreamConversation{
		{ID: conversationID, Title: "Large", ProjectID: "p1", RunState: "RUN_STATE_IDLE"},
	}}
	_, client, cancel, done := startTestServer(t, ServerOptions{
		AppDataDir: appData, ConversationService: service,
	})
	defer func() {
		cancel()
		<-done
	}()

	for _, badID := range []string{"../health", ".", "-flag"} {
		if _, _, err := client.GetConversation(context.Background(), badID); err == nil {
			t.Fatalf("GetConversation(%q) must fail", badID)
		}
		if err := client.SendMessage(context.Background(), badID, "hi"); err == nil {
			t.Fatalf("SendMessage(%q) must fail", badID)
		}
		if _, err := client.Observe(context.Background(), badID, "", 0); err == nil {
			t.Fatalf("Observe(%q) must fail", badID)
		}
	}

	observed, err := client.Observe(context.Background(), conversationID, "", 0)
	if err != nil {
		t.Fatalf("Observe(>1MiB) error = %v", err)
	}
	if len(observed.Events) != 1 || len(observed.Events[0].Text) != len(largeBody) {
		t.Fatalf("observed events = %d, text len = %d", len(observed.Events), len(observed.Events[0].Text))
	}
}

func TestSidecarReturnsActiveTasksAndCachesIncrementalReads(t *testing.T) {
	appData := t.TempDir()
	conversationID := "conv-tasks"
	transcript, err := TranscriptPath(appData, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, transcript,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}),
	)
	service := &fakeService{conversations: []UpstreamConversation{
		{ID: conversationID, Title: "Tasks", RunState: "RUN_STATE_IDLE"},
	}}
	_, client, cancel, done := startTestServer(t, ServerOptions{
		AppDataDir: appData, ConversationService: service,
	})
	defer func() {
		cancel()
		<-done
	}()
	ctx := context.Background()

	_, baseline, err := client.GetConversation(ctx, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.ActiveTasks) != 1 || baseline.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("baseline active tasks = %+v", baseline.ActiveTasks)
	}
	first, err := client.Observe(ctx, conversationID, baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if first.Discontinuous || len(first.Events) != 0 ||
		len(first.ActiveTasks) != 1 || first.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("first observe = %+v", first)
	}

	appendTranscript(t, transcript, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "content": "> ⏳ 正在执行...",
	}))
	second, err := client.Observe(ctx, conversationID, first.NextFileID, first.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if second.Discontinuous || len(second.Events) != 1 || second.Events[0].Kind != EventProgress {
		t.Fatalf("incremental events = %+v", second.Events)
	}
	if len(second.ActiveTasks) != 1 {
		t.Fatalf("incremental active tasks = %+v", second.ActiveTasks)
	}

	appendTranscript(t, transcript, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Task id \"task-a\" finished with result: ok",
	}))
	third, err := client.Observe(ctx, conversationID, second.NextFileID, second.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if len(third.Events) != 0 || len(third.ActiveTasks) != 0 {
		t.Fatalf("finished observe = %+v", third)
	}

	appendTranscript(t, transcript, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "content": "后台任务完成",
	}))
	fourth, err := client.Observe(ctx, conversationID, third.NextFileID, third.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if len(fourth.Events) != 1 || fourth.Events[0].Kind != EventReply {
		t.Fatalf("final events = %+v", fourth.Events)
	}
	if len(fourth.ActiveTasks) != 0 {
		t.Fatalf("final active tasks = %+v", fourth.ActiveTasks)
	}

	replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
	writeTranscript(t, replacement, transcriptJSONLine(t, map[string]any{
		"type": "GENERIC", "status": "RUNNING",
		"content": "Tool is running as a background task with task id: task-b",
	}))
	if err := os.Rename(replacement, transcript); err != nil {
		t.Fatal(err)
	}
	rotated, err := client.Observe(ctx, conversationID, fourth.NextFileID, fourth.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.Discontinuous || len(rotated.ActiveTasks) != 1 || rotated.ActiveTasks[0].ID != "task-b" {
		t.Fatalf("rotated observe = %+v", rotated)
	}

	writeTranscript(t, transcript, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "content": "短文件",
	}))
	truncated, err := client.Observe(ctx, conversationID, rotated.NextFileID, rotated.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated.Discontinuous || len(truncated.ActiveTasks) != 0 ||
		len(truncated.Events) != 1 || truncated.Events[0].Text != "短文件" {
		t.Fatalf("truncated observe = %+v", truncated)
	}
}

func TestClientDecodesLegacyResponsesWithoutActiveTasks(t *testing.T) {
	if ProtocolVersion != 1 {
		t.Fatalf("protocol version = %d, want 1", ProtocolVersion)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/conversations/legacy-conv", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"protocol_version":1,"instance_id":"legacy",`+
			`"conversation":{"id":"legacy-conv","run_state":"RUN_STATE_IDLE"},`+
			`"baseline":{"file_id":"f1","offset":10,"has_history":true}}`)
	})
	mux.HandleFunc("POST /v1/conversations/legacy-conv/observe", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"protocol_version":1,"instance_id":"legacy",`+
			`"conversation":{"id":"legacy-conv","run_state":"RUN_STATE_IDLE"},`+
			`"events":[],"next_file_id":"f1","next_offset":10,"discontinuous":false}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &Client{httpClient: server.Client(), baseURL: server.URL}
	ctx := context.Background()

	conversation, baseline, err := client.GetConversation(ctx, "legacy-conv")
	if err != nil {
		t.Fatal(err)
	}
	if conversation.ID != "legacy-conv" || baseline.FileID != "f1" || baseline.Offset != 10 {
		t.Fatalf("legacy get = %+v baseline = %+v", conversation, baseline)
	}
	if len(baseline.ActiveTasks) != 0 {
		t.Fatalf("legacy baseline active tasks = %+v", baseline.ActiveTasks)
	}
	observed, err := client.Observe(ctx, "legacy-conv", "f1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(observed.ActiveTasks) != 0 || observed.NextOffset != 10 {
		t.Fatalf("legacy observe = %+v", observed)
	}
}

func padTranscriptLine(line string, width int) string {
	line = strings.TrimSuffix(line, "\n")
	if len(line) < width {
		line += strings.Repeat(" ", width-len(line))
	}
	return line + "\n"
}

// writePendingBaselineTranscript writes one completed turn followed by an
// unfinished turn. The optional background task makes an idle conversation
// still active, matching the desktop's passive-wakeup window.
func writePendingBaselineTranscript(t *testing.T, appData, conversationID string, withBlockingTask bool) int64 {
	t.Helper()
	transcript, err := TranscriptPath(appData, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "上一轮"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "上一轮答复"}),
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "当前轮"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "处理中",
			"tool_calls": []any{map[string]any{"name": "update_focus", "args": map[string]any{"focus": "梳理结构"}}},
		}),
	}
	if withBlockingTask {
		lines = append(lines, transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}))
	}
	writeTranscript(t, transcript, lines...)
	return int64(len(lines[0]) + len(lines[1]))
}

func TestGetConversationClearsOrPreservesPendingEventsByActivity(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		runState      string
		blockingTask  bool
		wantPreserved bool
	}{
		{name: "idle without blocking clears", runState: "RUN_STATE_IDLE"},
		{name: "idle with blocking task preserves", runState: "RUN_STATE_IDLE", blockingTask: true, wantPreserved: true},
		{name: "running preserves", runState: "RUN_STATE_RUNNING", wantPreserved: true},
		{name: "cancelling preserves", runState: "RUN_STATE_CANCELLING", wantPreserved: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			appData := t.TempDir()
			conversationID := "conv-pending"
			wantTurnStart := writePendingBaselineTranscript(t, appData, conversationID, testCase.blockingTask)
			service := &fakeService{conversations: []UpstreamConversation{
				{ID: conversationID, Title: "Pending", RunState: testCase.runState},
			}}
			_, client, cancel, done := startTestServer(t, ServerOptions{
				AppDataDir: appData, ConversationService: service,
			})
			defer func() {
				cancel()
				<-done
			}()

			_, baseline, err := client.GetConversation(context.Background(), conversationID)
			if err != nil {
				t.Fatal(err)
			}
			if !testCase.wantPreserved {
				if len(baseline.PendingEvents) != 0 || baseline.CurrentTurnStart != 0 {
					t.Fatalf("idle baseline kept stale progress: %+v", baseline)
				}
				return
			}
			if baseline.CurrentTurnStart != wantTurnStart {
				t.Fatalf("current turn start = %d, want %d", baseline.CurrentTurnStart, wantTurnStart)
			}
			if len(baseline.PendingEvents) != 2 {
				t.Fatalf("pending events = %+v", baseline.PendingEvents)
			}
			if testCase.blockingTask && (len(baseline.ActiveTasks) != 1 || baseline.ActiveTasks[0].Daemon) {
				t.Fatalf("active tasks = %+v", baseline.ActiveTasks)
			}
		})
	}
}

func TestSidecarInvalidatesCacheOnSameSizeInPlaceOverwrite(t *testing.T) {
	appData := t.TempDir()
	conversationID := "conv-overwrite"
	transcript, err := TranscriptPath(appData, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	activeLine := transcriptJSONLine(t, map[string]any{
		"type": "GENERIC", "status": "RUNNING",
		"content": "Tool is running as a background task with task id: task-a",
	})
	finishedLine := transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Task id \"task-a\" finished with result: ok",
	})
	width := len(strings.TrimSuffix(activeLine, "\n"))
	if finishedWidth := len(strings.TrimSuffix(finishedLine, "\n")); finishedWidth > width {
		width = finishedWidth
	}
	activeLine = padTranscriptLine(activeLine, width)
	finishedLine = padTranscriptLine(finishedLine, width)
	writeTranscript(t, transcript, activeLine)

	service := &fakeService{conversations: []UpstreamConversation{
		{ID: conversationID, Title: "Overwrite", RunState: "RUN_STATE_IDLE"},
	}}
	_, client, cancel, done := startTestServer(t, ServerOptions{
		AppDataDir: appData, ConversationService: service,
	})
	defer func() {
		cancel()
		<-done
	}()
	ctx := context.Background()

	_, baseline, err := client.GetConversation(ctx, conversationID)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := client.Observe(ctx, conversationID, baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached.ActiveTasks) != 1 || cached.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("cached active tasks = %+v", cached.ActiveTasks)
	}
	before, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}

	file, err := os.OpenFile(transcript, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(finishedLine); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("test rewrite must keep the same inode")
	}
	if after.Size() != before.Size() || len(finishedLine) != len(activeLine) {
		t.Fatalf("test rewrite must keep the same size: before=%d after=%d", before.Size(), after.Size())
	}
	if err := os.Chtimes(transcript, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	restamped, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if !restamped.ModTime().Equal(before.ModTime()) {
		t.Fatalf("test rewrite must keep the same mtime: before=%v after=%v", before.ModTime(), restamped.ModTime())
	}

	cleared, err := client.Observe(ctx, conversationID, cached.NextFileID, cached.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Discontinuous {
		t.Fatal("same-inode same-size rewrite must not report discontinuity")
	}
	if len(cleared.ActiveTasks) != 0 {
		t.Fatalf("stale task cache survived in-place rewrite: %+v", cleared.ActiveTasks)
	}
	if len(cleared.Events) != 0 {
		t.Fatalf("overwrite observe events = %+v", cleared.Events)
	}

	appendTranscript(t, transcript, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "content": "覆写后继续追加",
	}))
	final, err := client.Observe(ctx, conversationID, cleared.NextFileID, cleared.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if final.Discontinuous || len(final.Events) != 1 || final.Events[0].Kind != EventReply {
		t.Fatalf("append after rewrite = %+v", final)
	}
	if final.Events[0].Text != "覆写后继续追加" || len(final.ActiveTasks) != 0 {
		t.Fatalf("append after rewrite = %+v", final)
	}
}
