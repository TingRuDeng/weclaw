package messaging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func newPiSessionCommandFixture(t *testing.T) (*Handler, *fakePiRPCAgent, *platformtest.Replier, string, piSessionBinding) {
	t.Helper()
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", ag)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{
		RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct",
		AuthorizedIdentity: "ou_user",
	}
	binding, err := h.ensurePiSessions().ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	return h, ag, reply, workspace, binding
}

func piCommandRequest(h *Handler, reply platform.Replier, trimmed string) platformCommandRequest {
	return platformCommandRequest{
		Message: platform.IncomingMessage{
			Platform: platform.PlatformFeishu, AccountID: "acct", UserID: "ou_user", ChatID: "chat-1",
		},
		RouteUserID: "route-1", Reply: reply, Trimmed: trimmed,
	}
}

func TestPiSessionCommandsTextFlow(t *testing.T) {
	h, ag, reply, workspace, binding := newPiSessionCommandFixture(t)
	sessionPath := filepath.Join(t.TempDir(), "session-a.jsonl")
	ag.sessions = []agent.PiRPCSessionSummary{{
		SessionID: "session-a", SessionFile: sessionPath, Cwd: workspace,
		Name: "Alpha", Preview: "hello", UpdatedAt: time.Now(), Readable: true,
	}}
	ag.states[buildPiConversationID("route-1", "pi", workspace)] = agent.PiRPCSessionState{
		SessionID: "session-a", SessionFile: sessionPath, Cwd: workspace,
		ModelProvider: "provider", ModelID: "model-a", ThinkingLevel: "high", MessageCount: 3,
	}
	if err := h.ensurePiSessions().commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, sessionPath, "session-a"); err != nil {
		t.Fatal(err)
	}

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi ls"), "route-1")
	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "Alpha") || !strings.Contains(texts, "（当前）") {
		t.Fatalf("ls texts=%q", texts)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi status"), "route-1")
	status := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(status, "provider/model-a") || !strings.Contains(status, "high") || !strings.Contains(status, "消息数: 3") {
		t.Fatalf("status=%q", status)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi pwd"), "route-1")
	pwd := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(pwd, workspace) || !strings.Contains(pwd, "bound") {
		t.Fatalf("pwd=%q", pwd)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi rename New Name"), "route-1")
	ag.mu.Lock()
	renamed := append([]string(nil), ag.renamed...)
	ag.mu.Unlock()
	if len(renamed) != 1 || renamed[0] != "New Name" {
		t.Fatalf("renamed=%v", renamed)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi compact focus"), "route-1")
	ag.mu.Lock()
	compacted := append([]string(nil), ag.compacted...)
	ag.mu.Unlock()
	if len(compacted) != 1 || compacted[0] != "focus" {
		t.Fatalf("compacted=%v", compacted)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi help"), "route-1")
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "/pi switch") {
		t.Fatalf("help missing")
	}
}

func TestPiSwitchByIndexIDAndPath(t *testing.T) {
	h, ag, reply, workspace, binding := newPiSessionCommandFixture(t)
	sessionA := filepath.Join(t.TempDir(), "a.jsonl")
	sessionB := filepath.Join(t.TempDir(), "b.jsonl")
	ag.sessions = []agent.PiRPCSessionSummary{
		{SessionID: "id-a", SessionFile: sessionA, Cwd: workspace, Name: "A", UpdatedAt: time.Now()},
		{SessionID: "id-b", SessionFile: sessionB, Cwd: workspace, Name: "B", UpdatedAt: time.Now()},
	}
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch 1"), "route-1")
	ag.mu.Lock()
	if len(ag.switchedPaths) != 1 || ag.switchedPaths[0] != sessionA {
		t.Fatalf("switch paths=%v", ag.switchedPaths)
	}
	ag.mu.Unlock()
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch id-b"), "route-1")
	ag.mu.Lock()
	if len(ag.switchedPaths) != 2 || ag.switchedPaths[1] != sessionB {
		t.Fatalf("switch paths=%v", ag.switchedPaths)
	}
	ag.mu.Unlock()
	reply.Texts = nil

	root := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", root)
	encoded, err := agent.PiRPCSessionDirName(workspace)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, encoded, "offline.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","version":3,"id":"offline","cwd":"` + workspace + `","timestamp":"2024-12-03T14:00:00.000Z"}` + "\n"
	if err := os.WriteFile(path, []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch "+path), "route-1")
	ag.mu.Lock()
	if len(ag.switchedPaths) != 3 || ag.switchedPaths[2] != filepath.Clean(path) {
		t.Fatalf("switch paths=%v", ag.switchedPaths)
	}
	ag.mu.Unlock()
	updated, _ := h.ensurePiSessions().bindingSnapshot(binding.BindingKey)
	if updated.State != piBindingBound || updated.SessionID != "switched" {
		t.Fatalf("binding=%+v", updated)
	}
}

func TestPiSwitchRejectsTraversalAndActiveTask(t *testing.T) {
	h, ag, reply, _, binding := newPiSessionCommandFixture(t)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(outside, "escape.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session","version":3,"id":"escape","cwd":"/tmp","timestamp":"2024-12-03T14:00:00.000Z"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", root)
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch "+path), "route-1")
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "路径不可用") {
		t.Fatalf("texts=%v", reply.TextsSnapshot())
	}
	reply.Texts = nil
	key := h.agentExecutionKeyForRoute("route-1", "route-1", "pi", ag)
	task, _, started := h.beginActiveTask(context.Background(), key, activeTaskMeta{owner: "route-1", agentName: "pi"})
	if !started {
		t.Fatal("prepare active task failed")
	}
	for _, command := range []string{"/pi new", "/pi switch 1", "/pi cd " + outside, "/pi rename busy", "/pi compact"} {
		reply.Texts = nil
		h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, command), "route-1")
		if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "正在运行") {
			t.Fatalf("%s texts=%v", command, reply.TextsSnapshot())
		}
	}
	h.finishActiveTask(key, task)
	if _, ok := h.ensurePiSessions().bindingSnapshot(binding.BindingKey); !ok {
		t.Fatal("failed command must preserve binding")
	}
}

func TestPiCdNewAndSinglePiBehavior(t *testing.T) {
	h, ag, reply, workspace, binding := newPiSessionCommandFixture(t)
	newWorkspace := t.TempDir()
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi cd "+newWorkspace), "route-1")
	updated, _ := h.ensurePiSessions().bindingSnapshot(binding.BindingKey)
	resolvedNew, err := resolveCwdPath(newWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != piBindingPendingNew || updated.WorkspaceRoot != normalizeCodexWorkspaceRoot(resolvedNew) {
		t.Fatalf("binding=%+v", updated)
	}
	reply.Texts = nil

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi new"), "route-1")
	t.Logf("new replies=%v", reply.TextsSnapshot())
	created, _ := h.ensurePiSessions().bindingSnapshot(binding.BindingKey)
	if created.State != piBindingBound || created.SessionID == "" {
		t.Fatalf("new binding=%+v", created)
	}
	reply.Texts = nil

	codex := &fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}}
	h.SetDefaultAgent("codex", codex)
	h.mu.Lock()
	h.agents["pi"] = ag
	h.mu.Unlock()
	runtime := platformMessageRuntime{
		ctx:   context.Background(),
		msg:   platform.IncomingMessage{Platform: platform.PlatformFeishu, AccountID: "acct", UserID: "ou_user", ChatID: "chat-1"},
		reply: reply, routeUserID: "route-1", text: "/pi",
	}
	h.dispatchParsedAgentMessage(runtime)
	if got := h.defaultAgentNameForRoute("route-1", platform.PlatformFeishu, "acct"); got != "pi" {
		t.Fatalf("default agent=%q, want pi", got)
	}
	_ = workspace
}

func TestPiACPCompatibilityAndNormalChat(t *testing.T) {
	ag := &fakeAgent{
		info:  agent.AgentInfo{Name: "pi", Type: "acp", Command: "pi-acp"},
		reply: "acp reply",
	}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi ls"), "route-1")
	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "ACP 兼容模式") || !strings.Contains(texts, "pi_rpc") {
		t.Fatalf("texts=%q", texts)
	}
	reply.Texts = nil
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "ou_user", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello",
	})
	waitUntil(t, func() bool { return len(reply.TextsSnapshot()) > 0 })
	if !strings.Contains(strings.Join(reply.TextsSnapshot(), "\n"), "acp reply") {
		t.Fatalf("normal chat texts=%v", reply.TextsSnapshot())
	}
}

func TestPiFeishuCardsPaginationAndExpiry(t *testing.T) {
	h, ag, _, workspace, binding := newPiSessionCommandFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	for index := 0; index < 10; index++ {
		ag.sessions = append(ag.sessions, agent.PiRPCSessionSummary{
			SessionID: "id-" + string(rune('a'+index)), SessionFile: filepath.Join(t.TempDir(), "s.jsonl"),
			Cwd: workspace, Name: "Session " + string(rune('A'+index)), UpdatedAt: time.Now().Add(-time.Duration(index) * time.Minute),
		})
	}
	req := piCommandRequest(h, reply, "/pi ls")
	req.Message.Platform = platform.PlatformFeishu
	req.Message.ChatID = "chat-1"
	h.handlePiSessionPlatformCommand(context.Background(), req, "route-1")
	choices := reply.ChoicesSnapshot()
	if len(choices) != 1 {
		t.Fatalf("choices=%d, want one card", len(choices))
	}
	var next platform.Choice
	for _, choice := range choices[0].Choices {
		if strings.Contains(choice.Label, "下一页") {
			next = choice
		}
	}
	if next.ID == "" {
		t.Fatalf("next page button missing: %+v", choices[0].Choices)
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	pageReq := piCommandRequest(h, reply2, next.ID)
	pageReq.Message.RawCommand = &platform.CardAction{Action: "choice", Value: next.Metadata}
	h.handlePiSessionPlatformCommand(context.Background(), pageReq, "route-1")
	if len(reply2.ChoicesSnapshot()) != 1 || !strings.Contains(reply2.ChoicesSnapshot()[0].Prompt, "第 2/") {
		t.Fatalf("page prompt=%+v", reply2.ChoicesSnapshot())
	}
	var prev platform.Choice
	for _, choice := range reply2.ChoicesSnapshot()[0].Choices {
		if strings.Contains(choice.Label, "上一页") {
			prev = choice
		}
	}
	if prev.ID == "" {
		t.Fatalf("prev button missing: %+v", reply2.ChoicesSnapshot()[0].Choices)
	}
	replyPrev := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	prevReq := piCommandRequest(h, replyPrev, prev.ID)
	prevReq.Message.RawCommand = &platform.CardAction{Action: "choice", Value: prev.Metadata}
	h.handlePiSessionPlatformCommand(context.Background(), prevReq, "route-1")
	if len(replyPrev.ChoicesSnapshot()) != 1 || !strings.Contains(replyPrev.ChoicesSnapshot()[0].Prompt, "第 1/") {
		t.Fatalf("prev prompt=%+v", replyPrev.ChoicesSnapshot())
	}

	reply3 := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	staleReq := piCommandRequest(h, reply3, "/pi page sessions 2")
	staleReq.Message.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		platform.ChoiceMetadataNavigationSnapshot: "@nav_missing",
		piBindingRevisionMetadataKey:              "999",
	}}
	h.handlePiSessionPlatformCommand(context.Background(), staleReq, "route-1")
	if !strings.Contains(strings.Join(reply3.TextsSnapshot(), "\n"), "过期") {
		t.Fatalf("stale texts=%v", reply3.TextsSnapshot())
	}
	_ = binding
}

func TestPiWorkspaceCardSwitchesWorkspace(t *testing.T) {
	h, _, _, workspace, binding := newPiSessionCommandFixture(t)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	second := t.TempDir()
	if _, err := h.ensureWorkspaceRegistry().Add("pi", second); err != nil {
		t.Fatal(err)
	}
	req := piCommandRequest(h, reply, "/pi cd ..")
	h.handlePiSessionPlatformCommand(context.Background(), req, "route-1")
	choices := reply.ChoicesSnapshot()
	if len(choices) != 1 || !strings.Contains(choices[0].Prompt, "Pi 工作空间") {
		t.Fatalf("workspace card=%+v", choices)
	}
	var target platform.Choice
	for _, choice := range choices[0].Choices {
		if strings.Contains(choice.ID, "/pi cd @ws_") && !strings.Contains(choice.Label, "（当前）") {
			target = choice
		}
	}
	if target.ID == "" {
		t.Fatalf("workspace token missing: %+v", choices[0].Choices)
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	cdReq := piCommandRequest(h, reply2, target.ID)
	cdReq.Message.RawCommand = &platform.CardAction{Action: "choice", Value: target.Metadata}
	h.handlePiSessionPlatformCommand(context.Background(), cdReq, "route-1")
	updated, _ := h.ensurePiSessions().bindingSnapshot(binding.BindingKey)
	if updated.WorkspaceRoot == normalizeCodexWorkspaceRoot(workspace) {
		t.Fatalf("workspace did not switch: %+v", updated)
	}
}

func TestPiWorkspaceCardPagination(t *testing.T) {
	h, _, _, _, _ := newPiSessionCommandFixture(t)
	for index := 0; index < 9; index++ {
		dir := t.TempDir()
		if _, err := h.ensureWorkspaceRegistry().Add("pi", dir); err != nil {
			t.Fatal(err)
		}
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi cd .."), "route-1")
	card := reply.ChoicesSnapshot()
	if len(card) != 1 || !strings.Contains(card[0].Prompt, "第 1/") {
		t.Fatalf("workspace card=%+v", card)
	}
	var next platform.Choice
	for _, choice := range card[0].Choices {
		if strings.Contains(choice.Label, "下一页") {
			next = choice
		}
	}
	if next.ID == "" {
		t.Fatalf("workspace next missing: %+v", card[0].Choices)
	}
	reply2 := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	req := piCommandRequest(h, reply2, next.ID)
	req.Message.RawCommand = &platform.CardAction{Action: "choice", Value: next.Metadata}
	h.handlePiSessionPlatformCommand(context.Background(), req, "route-1")
	if len(reply2.ChoicesSnapshot()) != 1 || !strings.Contains(reply2.ChoicesSnapshot()[0].Prompt, "第 2/") {
		t.Fatalf("workspace page2=%+v", reply2.ChoicesSnapshot())
	}
}

func TestPiSwitchPathErrorsAreSanitized(t *testing.T) {
	h, ag, reply, workspace, _ := newPiSessionCommandFixture(t)
	root := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", root)
	fixed := errPiSessionPathUnavailable.Error()

	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch /etc/passwd"), "route-1")
	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, fixed) {
		t.Fatalf("texts=%q, want fixed path error", text)
	}
	for _, leaked := range []string{"/etc/passwd", root, workspace, "sessions"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("texts=%q leaked path fragment %q", text, leaked)
		}
	}
	reply.Texts = nil

	encoded, err := agent.PiRPCSessionDirName(workspace)
	if err != nil {
		t.Fatal(err)
	}
	mismatch := filepath.Join(root, encoded, "mismatch.jsonl")
	if err := os.MkdirAll(filepath.Dir(mismatch), 0o755); err != nil {
		t.Fatal(err)
	}
	otherCwd := filepath.Join(t.TempDir(), "other")
	header := `{"type":"session","version":3,"id":"mismatch","cwd":"` + otherCwd + `","timestamp":"2024-12-03T14:00:00.000Z"}` + "\n"
	if err := os.WriteFile(mismatch, []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch "+mismatch), "route-1")
	text = strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, fixed) {
		t.Fatalf("texts=%q, want fixed cwd mismatch error", text)
	}
	for _, leaked := range []string{mismatch, root, otherCwd} {
		if strings.Contains(text, leaked) {
			t.Fatalf("texts=%q leaked path fragment %q", text, leaked)
		}
	}
	reply.Texts = nil

	ag.mu.Lock()
	ag.sessionErr = errors.New("open /secret/session/root: permission denied")
	ag.mu.Unlock()
	h.handlePiSessionPlatformCommand(context.Background(), piCommandRequest(h, reply, "/pi switch 1"), "route-1")
	text = strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, errPiSessionListUnavailable.Error()) {
		t.Fatalf("texts=%q, want sanitized list error", text)
	}
	if strings.Contains(text, "/secret/session/root") {
		t.Fatalf("texts=%q leaked list error path", text)
	}
}
