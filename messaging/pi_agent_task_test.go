package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

// fakePiRPCAgent 是 messaging 回归使用的确定性 Pi Agent。
type fakePiRPCAgent struct {
	fakeAgent

	mu                 sync.Mutex
	bindings           map[string]boundPiTarget
	states             map[string]agent.PiRPCSessionState
	steers             []fakePiSteer
	stopped            []string
	cleared            []string
	started            chan struct{}
	startedOnce        sync.Once
	release            chan struct{}
	chatErr            error
	stateErr           error
	steerErr           error
	stopErr            error
	chatEntered        chan struct{}
	waitForRelease     bool
	chatConversationID string
	lastInput          agent.MessageInput
	imageExistedAtChat bool
	tempRoot           string
	sessions           []agent.PiRPCSessionSummary
	sessionErr         error
	switchedPaths      []string
	renamed            []string
	compacted          []string
	models             []agent.PiRPCModel
	thinkingLevels     []string
	setModels          []string
	setThinking        []string
	setModelErr        error
	setThinkingErr     error
}

type boundPiTarget struct {
	workspaceRoot string
	sessionPath   string
}

type fakePiSteer struct {
	conversationID string
	input          agent.MessageInput
}

func newFakePiRPCAgent() *fakePiRPCAgent {
	return &fakePiRPCAgent{
		fakeAgent:      fakeAgent{info: agent.AgentInfo{Name: "pi", Type: "pi_rpc", Command: "pi"}},
		bindings:       make(map[string]boundPiTarget),
		states:         make(map[string]agent.PiRPCSessionState),
		started:        make(chan struct{}),
		chatEntered:    make(chan struct{}, 8),
		release:        make(chan struct{}),
		waitForRelease: true,
		tempRoot:       os.TempDir(),
	}
}

func (f *fakePiRPCAgent) Info() agent.AgentInfo { return f.info }

func (f *fakePiRPCAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	return f.ChatInputWithProgressEvents(ctx, conversationID, agent.MessageInput{Text: message}, nil)
}

func (f *fakePiRPCAgent) ChatInputWithProgressEvents(ctx context.Context, conversationID string, input agent.MessageInput, onProgress func(agent.ProgressEvent)) (string, error) {
	f.mu.Lock()
	f.chatConversationID = conversationID
	f.chatCalls++
	f.lastInput = cloneAgentMessageInput(input)
	f.imageExistedAtChat = false
	if len(input.Images) > 0 {
		if _, err := os.Stat(input.Images[0].Path); err == nil {
			f.imageExistedAtChat = true
		}
	}
	state := f.states[conversationID]
	target := f.bindings[conversationID]
	err := f.chatErr
	wait := f.waitForRelease
	release := f.release
	f.mu.Unlock()
	f.startedOnce.Do(func() { close(f.started) })
	if onProgress != nil {
		onProgress(agent.ProgressEvent{Kind: agent.ProgressKindStatus, State: agent.ProgressStateRunning, Summary: "pi running"})
	}
	select {
	case f.chatEntered <- struct{}{}:
	default:
	}
	if wait {
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if err != nil {
		return "", err
	}
	_ = state
	_ = target
	return "pi reply", nil
}

func (f *fakePiRPCAgent) ResetSession(ctx context.Context, conversationID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetConversation = conversationID
	return "session-reset", nil
}

func (f *fakePiRPCAgent) SetCwd(cwd string) {}

func (f *fakePiRPCAgent) SetConversationCwd(conversationID string, cwd string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCwd = cwd
}

func (f *fakePiRPCAgent) BindPiSession(conversationID string, workspaceRoot string, sessionPath string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bindings[conversationID] = boundPiTarget{workspaceRoot: workspaceRoot, sessionPath: sessionPath}
}

func (f *fakePiRPCAgent) ClearPiSession(conversationID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, conversationID)
	delete(f.bindings, conversationID)
}

func (f *fakePiRPCAgent) PiSessionState(ctx context.Context, conversationID string) (agent.PiRPCSessionState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stateErr != nil {
		return agent.PiRPCSessionState{}, f.stateErr
	}
	state, ok := f.states[conversationID]
	if !ok {
		target := f.bindings[conversationID]
		sessionFile := target.sessionPath
		if strings.TrimSpace(sessionFile) == "" {
			sessionFile = filepath.Join(f.tempRoot, "first-session.jsonl")
		}
		state = agent.PiRPCSessionState{
			SessionID: "session-id", SessionFile: sessionFile, Cwd: target.workspaceRoot,
		}
		f.states[conversationID] = state
	}
	return state, nil
}

func (f *fakePiRPCAgent) ListPiSessions(workspaceRoot string) ([]agent.PiRPCSessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionErr != nil {
		return nil, f.sessionErr
	}
	return append([]agent.PiRPCSessionSummary(nil), f.sessions...), nil
}

func (f *fakePiRPCAgent) SwitchPiSession(ctx context.Context, conversationID string, sessionPath string) (agent.PiRPCSessionState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchedPaths = append(f.switchedPaths, sessionPath)
	state := agent.PiRPCSessionState{SessionID: "switched", SessionFile: sessionPath, Cwd: ""}
	f.states[conversationID] = state
	return state, nil
}

func (f *fakePiRPCAgent) RenamePiSession(ctx context.Context, conversationID string, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renamed = append(f.renamed, name)
	return nil
}

func (f *fakePiRPCAgent) CompactPiSession(ctx context.Context, conversationID string, customInstructions string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compacted = append(f.compacted, customInstructions)
	if customInstructions == "" {
		return "summary", nil
	}
	return "summary-" + customInstructions, nil
}

func (f *fakePiRPCAgent) NewPiSession(ctx context.Context, conversationID string) (agent.PiRPCSessionState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := agent.PiRPCSessionState{
		SessionID: "session-new", SessionFile: filepath.Join(f.tempRoot, "session.jsonl"),
		Cwd: f.lastCwd,
	}
	f.states[conversationID] = state
	return state, nil
}

func (f *fakePiRPCAgent) ListPiModels(ctx context.Context, conversationID string) ([]agent.PiRPCModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agent.PiRPCModel(nil), f.models...), nil
}

func (f *fakePiRPCAgent) SetPiModel(ctx context.Context, conversationID string, provider string, modelID string) (agent.PiRPCModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setModelErr != nil {
		return agent.PiRPCModel{}, f.setModelErr
	}
	f.setModels = append(f.setModels, provider+"/"+modelID)
	return agent.PiRPCModel{Provider: provider, ID: modelID, Name: modelID}, nil
}

func (f *fakePiRPCAgent) ListPiThinkingLevels(ctx context.Context, conversationID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.thinkingLevels...), nil
}

func (f *fakePiRPCAgent) SetPiThinkingLevel(ctx context.Context, conversationID string, level string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setThinkingErr != nil {
		return f.setThinkingErr
	}
	f.setThinking = append(f.setThinking, level)
	return nil
}

func (f *fakePiRPCAgent) PiModelDefaults() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info.Model, ""
}

func (f *fakePiRPCAgent) SteerPi(ctx context.Context, conversationID string, input agent.MessageInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.steerErr != nil {
		return f.steerErr
	}
	f.steers = append(f.steers, fakePiSteer{conversationID: conversationID, input: input})
	return nil
}

func (f *fakePiRPCAgent) StopPi(ctx context.Context, conversationID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, conversationID)
	return f.stopErr
}

func (f *fakePiRPCAgent) releaseChat() {
	f.mu.Lock()
	f.waitForRelease = false
	release := f.release
	f.mu.Unlock()
	select {
	case <-release:
	default:
		close(release)
	}
}

func (f *fakePiRPCAgent) snapshotLocked() ([]fakePiSteer, []string, []string, map[string]boundPiTarget) {
	return nil, nil, nil, nil
}

func (f *fakePiRPCAgent) snapshot() (steers []fakePiSteer, stopped []string, cleared []string, bindings map[string]boundPiTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bindings = make(map[string]boundPiTarget, len(f.bindings))
	for key, value := range f.bindings {
		bindings[key] = value
	}
	return append([]fakePiSteer(nil), f.steers...), append([]string(nil), f.stopped...), append([]string(nil), f.cleared...), bindings
}

func newPiTaskHandler(t *testing.T, ag *fakePiRPCAgent, workspace string) *Handler {
	t.Helper()
	ag.tempRoot = t.TempDir()
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", ag)
	h.SetAgentWorkDirs(map[string]string{"pi": workspace})
	if err := h.SetPiSessionFile(filepath.Join(t.TempDir(), "pi-session-bindings.json")); err != nil {
		t.Fatal(err)
	}
	return h
}

func waitPiChatEntered(t *testing.T, ag *fakePiRPCAgent) {
	t.Helper()
	select {
	case <-ag.chatEntered:
	case <-time.After(taskWaitTimeout):
		t.Fatal("Pi task did not enter Chat")
	}
}

func TestPiTaskFirstMessageCommitsBoundSession(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello",
	})
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
	binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey("route-1", "pi"))
	if !ok || binding.State != piBindingBound {
		t.Fatalf("binding=%+v ok=%v", binding, ok)
	}
	if binding.WorkspaceRoot != normalizeCodexWorkspaceRoot(workspace) {
		t.Fatalf("workspace=%q", binding.WorkspaceRoot)
	}
	if binding.SessionID != "session-id" || binding.SessionPath == "" {
		t.Fatalf("binding session=%+v", binding)
	}
	expectedConversation := buildPiConversationID("route-1", "pi", binding.WorkspaceRoot)
	if ag.chatConversationID != expectedConversation {
		t.Fatalf("conversation=%q, want %q", ag.chatConversationID, expectedConversation)
	}
}

func TestPiTaskHiddenWorkspaceReleasesImageLease(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	h := newPiTaskHandler(t, ag, workspace)
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ensureWorkspaceRegistry().Remove("pi", workspace); err != nil {
		t.Fatal(err)
	}
	lease := newStagedImageLease(t.TempDir(), []string{filepath.Join(t.TempDir(), "image.png")})
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello", imageLease: lease,
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, "已从 WeClaw 导航中移除") {
				return true
			}
		}
		return false
	})
	lease.mu.Lock()
	refs := lease.refs
	lease.mu.Unlock()
	if refs != 1 {
		t.Fatalf("hidden workspace early exit must release the image lease: refs=%d texts=%v", refs, reply.TextsSnapshot())
	}
	if h.ActiveTaskCount() != 0 {
		t.Fatalf("hidden workspace must not create a task")
	}
}

func TestPiTaskUnavailableBindingBlocksWithoutStateGuess(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	h := newPiTaskHandler(t, ag, workspace)
	meta := piRouteMeta{RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_user"}
	binding, err := h.ensurePiSessions().ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ensurePiSessions().markUnavailable(binding.BindingKey, binding.BindingRevision); err != nil {
		t.Fatal(err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello",
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, "/pi ls") && strings.Contains(text, "/pi new") {
				return true
			}
		}
		return false
	})
	select {
	case <-ag.started:
		t.Fatal("unavailable binding must not start a Pi prompt")
	default:
	}
}

func TestPiTaskRestartLazyResumeSuccessAndInvalidBecomesUnavailable(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(t.TempDir(), "pi-session-bindings.json")
	ag := newFakePiRPCAgent()
	ag.waitForRelease = false
	h := newPiTaskHandler(t, ag, workspace)
	if err := h.SetPiSessionFile(path); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_user"}
	binding, err := h.ensurePiSessions().ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(t.TempDir(), "session.jsonl")
	if err := h.ensurePiSessions().commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, sessionPath, "session-resume"); err != nil {
		t.Fatal(err)
	}
	h2 := newPiTaskHandler(t, ag, workspace)
	if err := h2.SetPiSessionFile(path); err != nil {
		t.Fatal(err)
	}
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h2.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "resume",
	})
	waitUntil(t, func() bool { return h2.ActiveTaskCount() == 0 })
	_, _, _, bindings := ag.snapshot()
	if got := bindings[buildPiConversationID("route-1", "pi", workspace)].sessionPath; got != sessionPath {
		t.Fatalf("resume target=%q, want %q", got, sessionPath)
	}

	ag.mu.Lock()
	ag.stateErr = agent.ErrPiRPCWorkerUnusable
	ag.mu.Unlock()
	h3 := newPiTaskHandler(t, ag, workspace)
	if err := h3.SetPiSessionFile(path); err != nil {
		t.Fatal(err)
	}
	reply3 := platformtest.NewReplier(platform.Capabilities{Text: true})
	h3.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply3, name: "pi", message: "broken",
	})
	waitUntil(t, func() bool { return h3.ActiveTaskCount() == 0 })
	broken, _ := h3.ensurePiSessions().bindingSnapshot(piBindingKey("route-1", "pi"))
	if broken.State != piBindingUnavailable {
		t.Fatalf("broken state=%q, want unavailable", broken.State)
	}
}

func TestPiTaskQueuedCancelAndGuideSteer(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "second",
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, queuedAgentMessage) {
				return true
			}
		}
		return false
	})
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-1", routeUserID: "route-1", reply: reply,
	}
	if result := h.handleCancelPendingGuide(req); result != "已撤回该消息。" {
		t.Fatalf("cancel result=%q", result)
	}
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "third",
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, queuedAgentMessage) {
				return true
			}
		}
		return false
	})
	imagePath := filepath.Join(t.TempDir(), "tiny.png")
	if err := os.WriteFile(imagePath, tinyPiPNG(), 0o644); err != nil {
		t.Fatal(err)
	}
	lease := newStagedImageLease(t.TempDir(), []string{imagePath})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "queued image", imageLease: lease,
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, "已有一条暂存消息") {
				return true
			}
		}
		return false
	})
	ag.releaseChat()
	waitUntil(t, func() bool {
		ag.mu.Lock()
		calls := ag.chatCalls
		ag.mu.Unlock()
		return calls >= 2 && h.ActiveTaskCount() == 0
	})
}

func TestPiTaskPureImagePendingPromotedAfterTaskCompletes(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true, Buttons: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	imagePath := filepath.Join(t.TempDir(), "pending.png")
	if err := os.WriteFile(imagePath, tinyPiPNG(), 0o644); err != nil {
		t.Fatal(err)
	}
	lease := newStagedImageLease(t.TempDir(), []string{imagePath})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "",
		input:      agent.MessageInput{Images: []agent.ImageInput{{Path: imagePath, MIMEType: "image/png"}}},
		imageLease: lease,
	})
	key := h.agentExecutionKeyForRoute("user-1", "route-1", "pi", ag)
	task, _ := h.activeTask(key)
	if task == nil {
		t.Fatal("active task missing")
	}
	task.mu.Lock()
	revision := task.pending.controlRevision
	task.mu.Unlock()
	if strings.TrimSpace(revision) == "" {
		t.Fatal("pure image pending must have a stable control revision")
	}
	waitUntil(t, func() bool {
		for _, choice := range reply.ChoicesSnapshot() {
			if strings.Contains(choice.Prompt, "（图片消息）") {
				return true
			}
		}
		return false
	})
	ag.releaseChat()
	waitUntil(t, func() bool {
		ag.mu.Lock()
		calls := ag.chatCalls
		existed := ag.imageExistedAtChat
		ag.mu.Unlock()
		return calls >= 2 && existed && h.ActiveTaskCount() == 0
	})
	ag.mu.Lock()
	input := cloneAgentMessageInput(ag.lastInput)
	ag.mu.Unlock()
	if len(input.Images) != 1 || input.Images[0].Path != imagePath {
		t.Fatalf("promoted image input=%+v, want pending image", input)
	}
}

func TestPiTaskGuideSteersPendingWithImages(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	imagePath := filepath.Join(t.TempDir(), "tiny.png")
	if err := os.WriteFile(imagePath, tinyPiPNG(), 0o644); err != nil {
		t.Fatal(err)
	}
	lease := newStagedImageLease(t.TempDir(), []string{imagePath})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "",
		input:      agent.MessageInput{Images: []agent.ImageInput{{Path: imagePath, MIMEType: "image/png"}}},
		imageLease: lease,
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, queuedAgentMessage) {
				return true
			}
		}
		return false
	})
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-1", routeUserID: "route-1", reply: reply,
	}
	h.handleGuideCommand(req)
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, "已将引导消息发送给当前 Pi 任务。") {
				return true
			}
		}
		return false
	})
	steers, _, _, _ := ag.snapshot()
	if len(steers) != 1 || len(steers[0].input.Images) != 1 || strings.TrimSpace(steers[0].input.Text) != "" {
		t.Fatalf("steers=%+v, want one image-only steer", steers)
	}
	lease.mu.Lock()
	refs := lease.refs
	lease.mu.Unlock()
	if refs != 1 {
		t.Fatalf("lease refs=%d, pending reference must be released", refs)
	}
	ag.releaseChat()
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
}

func TestPiTaskGuideRejectsForeignActorAndStaleRevision(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "second",
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, queuedAgentMessage) {
				return true
			}
		}
		return false
	})
	foreign := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-2", routeUserID: "route-1", reply: reply,
	}
	h.handleGuideCommand(foreign)
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, "只有任务发起人可以发送引导消息。") {
				return true
			}
		}
		return false
	})
	key := h.agentExecutionKeyForRoute("user-1", "route-1", "pi", ag)
	task, _ := h.activeTask(key)
	if task == nil {
		t.Fatal("active task missing")
	}
	task.mu.Lock()
	revision := task.pending.controlRevision
	fingerprint := normalizedTextFingerprint(task.pending.message)
	task.mu.Unlock()
	stale := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-1", routeUserID: "route-1", reply: reply,
		expectation: pendingTaskControlExpectation{taskID: task.taskID, pendingRevision: revision + "-stale", pendingFingerprint: fingerprint},
	}
	h.handleGuideCommand(stale)
	ag.releaseChat()
	waitUntil(t, func() bool {
		ag.mu.Lock()
		calls := ag.chatCalls
		ag.mu.Unlock()
		return calls >= 2 && h.ActiveTaskCount() == 0
	})
}

func TestPiStopUsesNativeStopAndClearsPending(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "second",
	})
	waitUntil(t, func() bool {
		for _, text := range reply.TextsSnapshot() {
			if strings.Contains(text, queuedAgentMessage) {
				return true
			}
		}
		return false
	})
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu,
		actorUserID: "user-1", routeUserID: "route-1", reply: reply,
	}
	result := h.handleStopActiveTask(req)
	if result != "已停止当前任务。" {
		t.Fatalf("stop result=%q", result)
	}
	_, stopped, _, _ := ag.snapshot()
	if len(stopped) != 1 {
		t.Fatalf("stopped=%v, want one native StopPi", stopped)
	}
	ag.releaseChat()
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
	key := h.agentExecutionKeyForRoute("user-1", "route-1", "pi", ag)
	task, ok := h.activeTask(key)
	if ok && task.pending.message != "" {
		t.Fatalf("pending message must be discarded after stop")
	}
}

func TestPiRevocationCancelsTaskInteractionAndClearsBinding(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &codexFollowerTestPlatform{name: platform.PlatformFeishu, account: "acct", reply: reply},
		Access:   platform.NewAccessControl([]string{"ou_user"}),
	}})
	h.SetPlatformRegistry(registry)
	meta := piRouteMeta{RouteUserID: "route-1", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_user"}
	if err := h.ensurePiSessions().ensureWorkspaceBinding(meta, workspace); err != nil {
		t.Fatal(err)
	}
	navScope := feishuNavigationSnapshotScope{
		AccountID: "acct", ActorUserID: "route-1", BindingKey: piBindingKey("route-1", "pi"),
		AgentKind: "pi", Section: feishuNavigationSectionSessions,
	}
	navToken := h.feishuNavSnapshots.issue(navScope, nil)
	workspaceToken := h.feishuWorkspaceChoices.issue(feishuWorkspaceChoicePi, "route-1", piBindingKey("route-1", "pi"), workspace)
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	key := h.agentExecutionKeyForRoute("user-1", "route-1", "pi", ag)
	task, _ := h.activeTask(key)
	if task == nil || task.interactionLease == nil {
		t.Fatal("Pi task must carry an interaction lease")
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, "acct", nil)
	h.detachUnauthorizedPiBindings(registry, platform.PlatformFeishu, "acct")
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
	_, stopped, cleared, _ := ag.snapshot()
	if len(stopped) == 0 || len(cleared) == 0 {
		t.Fatalf("stopped=%v cleared=%v, want native stop and clear", stopped, cleared)
	}
	task.interactionLease.mu.Lock()
	detached := task.interactionLease.detached
	task.interactionLease.mu.Unlock()
	if !detached {
		t.Fatal("revocation must detach pending Pi interactions")
	}
	if _, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey("route-1", "pi")); ok {
		t.Fatal("revoked binding must be removed")
	}
	if _, ok := h.feishuNavSnapshots.load(navToken, navScope); ok {
		t.Fatal("revoked navigation snapshot must be cleared")
	}
	if _, ok := h.feishuWorkspaceChoices.consume(workspaceToken, feishuWorkspaceChoicePi, "route-1", piBindingKey("route-1", "pi")); ok {
		t.Fatal("revoked workspace token must be cleared")
	}
}

func TestPiDrainForceStopsRunningTask(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := h.Drain(ctx, true)
	if err != nil {
		t.Fatalf("Drain error: %v", err)
	}
	if result.RemainingTasks != 0 {
		t.Fatalf("remaining=%d, want drained", result.RemainingTasks)
	}
	_, stopped, _, _ := ag.snapshot()
	if len(stopped) == 0 {
		t.Fatal("force drain must request native StopPi")
	}
}

func TestPiACPTypeRemainsOnACP(t *testing.T) {
	ag := &fakeAgent{info: agent.AgentInfo{Name: "pi", Type: "acp", Command: "pi-acp"}}
	if isPiRPCAgent("pi", ag) {
		t.Fatal("pi-acp must not be recognized as pi_rpc")
	}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("pi", ag)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "hello",
	})
	waitUntil(t, func() bool {
		ag.mu.Lock()
		defer ag.mu.Unlock()
		return ag.chatCalls == 1
	})
	if h.ActiveTaskCount() != 0 {
		t.Fatal("pi-acp must keep synchronous ACP execution")
	}
}

func TestPiNewResetsBindingAndRejectsActiveTask(t *testing.T) {
	workspace := t.TempDir()
	ag := newFakePiRPCAgent()
	h := newPiTaskHandler(t, ag, workspace)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.sendToNamedAgent(agentMessageRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "acct",
		userID: "user-1", routeUserID: "route-1", authorizedIdentity: "ou_user",
		reply: reply, name: "pi", message: "first",
	})
	waitPiChatEntered(t, ag)
	result := h.resetDefaultPiSession(context.Background(), "route-1", "pi", ag)
	if !strings.Contains(result, "正在运行") {
		t.Fatalf("new during active result=%q, want rejection", result)
	}
	ag.releaseChat()
	waitUntil(t, func() bool { return h.ActiveTaskCount() == 0 })
	result = h.resetDefaultPiSession(context.Background(), "route-1", "pi", ag)
	if !strings.Contains(result, "已创建新的 Pi 会话") {
		t.Fatalf("new result=%q", result)
	}
	binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey("route-1", "pi"))
	if !ok || binding.SessionID != "session-new" || binding.State != piBindingBound {
		t.Fatalf("binding=%+v ok=%v, want new bound session", binding, ok)
	}
}

func tinyPiPNG() []byte {
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	}
}

func waitPiChoice(t *testing.T, ctx context.Context, reply *platformtest.Replier, kind string) platformtest.ChoiceRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		choices := reply.ChoicesSnapshot()
		for _, choice := range choices {
			if len(choice.Choices) == 0 {
				continue
			}
			if choice.Choices[0].Metadata[platform.ChoiceMetadataInteractionKind] == kind {
				return choice
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s card", kind)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context done waiting for %s card", kind)
		case <-reply.ChoicesSignal():
		}
	}
}
