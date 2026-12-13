package messaging

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// errAgyTestPersist 模拟 Agy 绑定落盘失败。
var errAgyTestPersist = errors.New("injected agy persist failure")

func (f *agyTestFixture) injectFailingPersist(persist *fakeAgySessionPersist) {
	f.h.ensureAgySessions().mu.Lock()
	f.h.ensureAgySessions().persist = persist.persist
	f.h.ensureAgySessions().mu.Unlock()
}

type fakeAgySessionPersist struct {
	mu      sync.Mutex
	err     error
	blocked chan struct{}
	enter   chan struct{}
}

func (p *fakeAgySessionPersist) persist(state agySessionState) error {
	p.mu.Lock()
	err := p.err
	blocked, enter := p.blocked, p.enter
	p.mu.Unlock()
	if enter != nil {
		select {
		case enter <- struct{}{}:
		default:
		}
	}
	if blocked != nil {
		<-blocked
	}
	return err
}

// 1. 撤权删绑定写盘失败仍清理运行态。
func TestAgyR3RevocationPersistFailureStillClearsRuntime(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok {
		t.Fatal("missing binding")
	}
	navToken := fixture.h.feishuNavSnapshots.issueWithPrompt(feishuNavigationSnapshotScope{
		AccountID: "bot", ActorUserID: "user", BindingKey: binding.BindingKey,
		AgentKind: feishuWorkspaceChoiceAgy, Section: feishuNavigationSectionSessions,
		WorkspaceRoot: binding.WorkspaceRoot,
	}, nil, "Agy sessions")
	choiceToken := fixture.h.feishuWorkspaceChoices.issue(
		feishuWorkspaceChoiceAgy, "user", binding.BindingKey, binding.WorkspaceRoot,
	)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})
	clearBefore := fixture.ag.clearCallCount()
	persist := &fakeAgySessionPersist{err: errAgyTestPersist}
	fixture.injectFailingPersist(persist)

	fixture.h.detachUnauthorizedAgyBindings(registry, platform.PlatformFeishu, "bot")

	if calls := fixture.ag.clearCallCount(); calls == clearBefore {
		t.Fatal("persist failure skipped ClearAgySession")
	}
	if _, ok := fixture.binding(t, route); !ok {
		t.Fatal("persist failure should keep binding for retry")
	}
	if _, ok := fixture.h.feishuNavSnapshots.load(navToken, feishuNavigationSnapshotScope{
		AccountID: "bot", ActorUserID: "user", BindingKey: binding.BindingKey,
		AgentKind: feishuWorkspaceChoiceAgy, Section: feishuNavigationSectionSessions,
		WorkspaceRoot: binding.WorkspaceRoot,
	}); ok {
		t.Fatal("persist failure skipped navigation cleanup")
	}
	if _, ok := fixture.h.feishuWorkspaceChoices.consume(
		choiceToken, feishuWorkspaceChoiceAgy, "user", binding.BindingKey,
	); ok {
		t.Fatal("persist failure skipped workspace choice cleanup")
	}
}

// 2. 首次绑定命令在 RPC 期间撤权必须放弃提交。
func TestAgyR3FirstSwitchRevokedDuringListDoesNotCommit(t *testing.T) {
	fixture := newAgyTestFixture(t)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})
	fixture.h.SetPlatformRegistry(registry)
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.ag.mu.Lock()
	fixture.ag.listHook = func() {
		close(entered)
		<-release
	}
	fixture.ag.sessions = []agent.ACPSessionEntry{{
		ID: "session-1", ProtocolCwd: fixture.workspace, LocalCwd: fixture.workspace, Title: "首个",
	}}
	fixture.ag.mu.Unlock()
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	reply := newAgyTestReply()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy switch 1"), reply)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ListAgySessions did not block")
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, "bot", nil)
	close(release)
	<-done

	if _, ok := fixture.binding(t, route); ok {
		t.Fatal("revoked first switch still committed a binding")
	}
	if selected, ok := fixture.h.ensureAgentSessions().Get(route); ok && selected != "" {
		t.Fatalf("revoked first switch changed default agent to %q", selected)
	}
	if !containsAgyText(reply, agyAuthorizationRevokedText) {
		t.Fatalf("reply=%#v, want authorization revoked", reply.TextsSnapshot())
	}
}

func TestAgyR3FirstNewRevokedDuringNewSessionDoesNotCommit(t *testing.T) {
	fixture := newAgyTestFixture(t)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})
	fixture.h.SetPlatformRegistry(registry)
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.ag.mu.Lock()
	fixture.ag.newSessionHook = func() {
		close(entered)
		<-release
	}
	fixture.ag.mu.Unlock()
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	reply := newAgyTestReply()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), reply)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("NewAgySession did not block")
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, "bot", nil)
	close(release)
	<-done

	if _, ok := fixture.binding(t, route); ok {
		t.Fatal("revoked first new still committed a binding")
	}
	if selected, ok := fixture.h.ensureAgentSessions().Get(route); ok && selected != "" {
		t.Fatalf("revoked first new changed default agent to %q", selected)
	}
	if id, ok := fixture.ag.CurrentAgySession(buildAgyConversationID(route, "agy")); ok && id != "" {
		t.Fatalf("revoked first new left runtime mapping %q", id)
	}
	if !containsAgyText(reply, agyAuthorizationRevokedText) {
		t.Fatalf("reply=%#v, want authorization revoked", reply.TextsSnapshot())
	}
}

// 3. 模型解析单次读取默认 Agent。
func TestAgyR3ModelResolverReadsDefaultAgentOnce(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.mu.Lock()
	delete(fixture.h.agents, "agy")
	fixture.h.mu.Unlock()
	fixture.h.SetDefaultAgentName("agy")
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})
	fixture.h.SetPlatformRegistry(registry)
	route := modelAgentRoute{
		routeUserID:  "feishu:bot:tenant:group:group-chat",
		platform:     platform.PlatformFeishu,
		accountID:    "bot",
		routeIsGroup: true,
		agyPrivate:   false,
	}

	name, ag, blocked, ok := fixture.h.resolveModelAgentForRoute(context.Background(), route)

	if !blocked || ok || ag != nil || name == "" {
		t.Fatalf("resolve=(%q,%v,%v,%v), want blocked by configured agy", name, ag, blocked, ok)
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero before getAgent", calls)
	}
}

func TestAgyR3ModelResolverRuntimeFallbackAfterSingleRead(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.mu.Lock()
	fixture.h.agents["custom"] = fixture.ag
	fixture.h.mu.Unlock()
	fixture.h.SetDefaultAgentName("custom")
	route := modelAgentRoute{
		routeUserID: "feishu:bot:tenant:group:group-chat",
		platform:    platform.PlatformFeishu,
		accountID:   "bot", routeIsGroup: true,
	}

	name, ag, blocked, ok := fixture.h.resolveModelAgentForRoute(context.Background(), route)

	if !blocked || ok || name != "custom" {
		t.Fatalf("resolve=(%q,%v,%v,%v), want runtime Agy rejection", name, ag, blocked, ok)
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero for running Agy identity", calls)
	}
}

// 4. runAgyAgentTask 撤权后不回写旧映射。
func TestAgyR3RunTaskRevokedAfterBindingCheckDoesNotRestore(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, ok := fixture.binding(t, route)
	if !ok {
		t.Fatal("missing binding")
	}
	// 运行态映射缺失，任务将调用 RestoreAgySessionBinding。
	fixture.ag.mu.Lock()
	fixture.ag.current = make(map[string]string)
	fixture.ag.mu.Unlock()
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl([]string{"user"}),
	}})
	fixture.h.SetPlatformRegistry(registry)
	runtime := agyAgentTaskRuntime{
		opts: agyAgentTaskOptions{
			ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "bot",
			userID: "user", routeUserID: route, agyPrivate: true, authorizedIdentity: "user",
			reply: newAgyTestReply(), agentName: "agy", message: "hello",
			agent: fixture.ag, binding: binding, workspaceRoot: binding.WorkspaceRoot,
		},
	}
	lifecycle := fixture.h.startAgentTaskLifecycle(agentTaskLifecycleOptions{
		taskCtx: context.Background(), replyCtx: context.Background(), reply: runtime.opts.reply,
		cancel: func() {}, executionKey: agySessionExecutionKey(binding.SessionID),
		userID: "user", agentName: "agy", workspaceRoot: binding.WorkspaceRoot, message: "hello",
	})
	runtime.lifecycle = lifecycle
	// 在任务开始前撤权并删除绑定。
	registry.UpdateAccessForAccount(platform.PlatformFeishu, "bot", nil)
	if err := fixture.h.ensureAgySessions().removeBinding(binding.BindingKey); err != nil {
		t.Fatalf("remove binding: %v", err)
	}

	fixture.h.runAgyAgentTask(runtime)

	fixture.ag.mu.Lock()
	restores := append([]agyRestoreCall(nil), fixture.ag.restoreCall...)
	fixture.ag.mu.Unlock()
	if len(restores) != 0 {
		t.Fatalf("restore calls=%#v, want none after revocation", restores)
	}
	if id, ok := fixture.ag.CurrentAgySession(buildAgyConversationID(route, "agy")); ok && id != "" {
		t.Fatalf("runtime mapping %q was written back after revocation", id)
	}
}

// 5. 模型卡片初检后解绑不跌落修改默认值。
func TestAgyR3ModelCardAfterUnbindDoesNotChangeDefaults(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, _ := fixture.binding(t, route)
	before := fixture.ag.AgyModelStatus()

	if err := fixture.h.ensureAgySessions().removeBinding(binding.BindingKey); err != nil {
		t.Fatalf("remove binding: %v", err)
	}
	reply, handled := fixture.h.setCurrentAgySessionSetting(agyModelSettingRequest{
		ctx: context.Background(),
		route: modelAgentRoute{
			routeUserID: route, platform: platform.PlatformFeishu, accountID: "bot",
			agyPrivate: true, modelSettingCard: true,
			modelSettingAgyRevision: "1", modelSettingAgySessionID: binding.SessionID,
		},
		name: "agy", agent: fixture.ag, model: "gemini-4-pro",
	})

	if !handled {
		t.Fatal("unbound model card fell through to default-value path")
	}
	if reply != expiredModelSettingCardText() {
		t.Fatalf("reply=%q, want expired card text", reply)
	}
	if after := fixture.ag.AgyModelStatus(); after != before {
		t.Fatalf("defaults changed from %+v to %+v", before, after)
	}
	if calls := fixture.ag.setConfigSnapshot(); len(calls) != 0 {
		t.Fatalf("SetAgySessionConfig calls=%#v, want none", calls)
	}
}

func TestAgyR3ModelCardAfterRevocationIsRejected(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, _ := fixture.binding(t, route)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})
	fixture.h.SetPlatformRegistry(registry)
	before := fixture.ag.AgyModelStatus()

	reply, handled := fixture.h.setCurrentAgySessionSetting(agyModelSettingRequest{
		ctx: context.Background(),
		route: modelAgentRoute{
			routeUserID: route, platform: platform.PlatformFeishu, accountID: "bot",
			agyPrivate: true, modelSettingCard: true,
			modelSettingAgyRevision:  strconv.FormatUint(binding.Revision, 10),
			modelSettingAgySessionID: binding.SessionID,
		},
		name: "agy", agent: fixture.ag, model: "gemini-4-pro",
	})

	if !handled || reply != agyAuthorizationRevokedText {
		t.Fatalf("reply=%q handled=%v, want authorization revoked", reply, handled)
	}
	if after := fixture.ag.AgyModelStatus(); after != before {
		t.Fatalf("defaults changed from %+v to %+v", before, after)
	}
}
