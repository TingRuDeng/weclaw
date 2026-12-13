package messaging

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// 1. 群聊任务控制命令不得拉起 Agy 子进程。
func TestAgyReworkTaskControlRejectsNonPrivateBeforeGetAgent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.mu.Lock()
	delete(fixture.h.agents, "agy")
	fixture.h.mu.Unlock()
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "bot",
		actorUserID: "user", routeUserID: "feishu:bot:tenant:group:group-chat",
		agyPrivate: false, targetAgentName: "agy", targetKey: "agy-session:x",
	}

	_, err := fixture.h.resolveTaskCommandTarget(req)

	if err == nil || err.Error() != agyPrivateOnlyText {
		t.Fatalf("error=%v, want private-only rejection", err)
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero", calls)
	}
}

func TestAgyReworkTaskControlRejectsNonPrivateDefaultAgent(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.SetDefaultAgentName("agy")
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "bot",
		actorUserID: "user", routeUserID: "feishu:bot:tenant:group:group-chat",
		agyPrivate: false,
	}

	_, err := fixture.h.resolveTaskCommandTarget(req)

	if err == nil || err.Error() != agyPrivateOnlyText {
		t.Fatalf("error=%v, want private-only rejection", err)
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero", calls)
	}
}

func TestAgyReworkGuideAndCancelRejectNonPrivateWithoutSideEffects(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.mu.Lock()
	delete(fixture.h.agents, "agy")
	fixture.h.mu.Unlock()
	fixture.h.SetDefaultAgentName("agy")
	reply := newAgyTestReply()
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "bot",
		actorUserID: "user", routeUserID: "feishu:bot:tenant:group:group-chat",
		agyPrivate: false, reply: reply,
	}

	if reply := fixture.h.handleCancelPendingGuide(req); reply != agyPrivateOnlyText {
		t.Fatalf("cancel reply=%q, want private-only rejection", reply)
	}
	fixture.h.handleGuideCommand(req)
	if !containsAgyText(reply, agyPrivateOnlyText) {
		t.Fatalf("guide reply=%#v, want private-only rejection", reply.TextsSnapshot())
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero", calls)
	}
}

func TestAgyReworkTaskControlRuntimeFallbackRejectsConfiguredGenericName(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.ag.info.Name = "AGT"
	fixture.h.mu.Lock()
	fixture.h.agents["custom"] = fixture.ag
	fixture.h.mu.Unlock()
	req := taskCommandRequest{
		ctx: context.Background(), platformName: platform.PlatformFeishu, accountID: "bot",
		actorUserID: "user", routeUserID: "feishu:bot:tenant:group:group-chat",
		agyPrivate: false, targetAgentName: "custom", targetKey: "agy-session:x",
	}

	_, err := fixture.h.resolveTaskCommandTarget(req)

	if err == nil || err.Error() != agyPrivateOnlyText {
		t.Fatalf("error=%v, want runtime identity rejection", err)
	}
}

func TestAgyReworkStopButtonCarriesPrivateFlag(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.mu.Lock()
	delete(fixture.h.agents, "agy")
	fixture.h.mu.Unlock()
	fixture.h.SetDefaultAgentName("agy")
	msg := agyFeishuGroupMessage("")
	msg.RawCommand = &platform.CardAction{Action: "stop"}
	reply := newAgyTestReply()
	runtime := platformMessageRuntime{
		ctx: context.Background(), msg: msg, reply: reply,
		routeUserID: "feishu:bot:tenant:group:group-chat",
	}
	if !fixture.h.handlePlatformRawCommand(runtime) {
		t.Fatal("stop action was not handled")
	}
	if !containsAgyText(reply, agyPrivateOnlyText) {
		t.Fatalf("reply=%#v, want private-only rejection for group stop", reply.TextsSnapshot())
	}
	if calls := fixture.factoryCalls.Load(); calls != 0 {
		t.Fatalf("Agy factory calls=%d, want zero for group stop", calls)
	}
}

// 2. 配置名大小写不敏感 + 运行态兜底。
func TestAgyReworkUppercaseConfiguredNameIsBlockedInGroup(t *testing.T) {
	for _, testCase := range []struct {
		name string
		text string
	}{
		{"群聊 /new", "/new"},
		{"群聊 @AGY hello", "@AGY hello"},
		{"群聊 @AGY @cx hello", "@AGY @cx hello"},
		{"群聊默认 AGY", "hello"},
		{"群聊 /model", "/model"},
		{"群聊 /reasoning high", "/reasoning high"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newAgyTestFixture(t)
			fixture.h.SetAgentMetas([]AgentMeta{{Name: "AGY", Type: "acp", Command: "agy"}})
			fixture.h.SetAgentWorkDirs(map[string]string{"AGY": fixture.workspace})
			fixture.h.SetDefaultAgentName("AGY")
			fixture.h.mu.Lock()
			delete(fixture.h.agents, "agy")
			fixture.h.agents["codex"] = &fakeAgent{reply: "cx reply"}
			fixture.h.mu.Unlock()
			reply := newAgyTestReply()

			runAgyTestMessage(t, fixture, agyFeishuGroupMessage(testCase.text), reply)

			if !containsAgyText(reply, agyPrivateOnlyText) {
				t.Fatalf("reply=%#v, want private-only rejection", reply.TextsSnapshot())
			}
			if calls := fixture.factoryCalls.Load(); calls != 0 {
				t.Fatalf("Agy factory calls=%d, want zero", calls)
			}
		})
	}
}

func TestAgyReworkUppercasePrivateSwitchUsesRealKey(t *testing.T) {
	fixture := newAgyTestFixture(t)
	fixture.h.SetAgentMetas([]AgentMeta{{Name: "AGY", Type: "acp", Command: "agy"}})
	fixture.h.SetAgentWorkDirs(map[string]string{"AGY": fixture.workspace})
	fixture.h.SetDefaultAgentName("codex")
	reply := newAgyTestReply()

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/agy new"), reply)

	texts := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(texts, "已新建 Agy 会话") {
		t.Fatalf("reply=%q, want new session through real config key", texts)
	}
	if _, ok := fixture.h.ensureAgySessions().bindingSnapshot(agyBindingKey(platformMessageRouteUserID(agyFeishuPrivateMessage("")), "AGY")); !ok {
		t.Fatal("binding was not stored under the real configured key")
	}
}

// 3. 同一 Agy session 的不同窗口不得串用暂存队列。
func TestAgyReworkForeignWindowCannotQueueIntoSharedSession(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	workspace := fixture.workspace
	msgA := agyFeishuPrivateMessageForUser("user", "chat-a", "first")
	routeA := platformMessageRouteUserID(msgA)
	routeB := "feishu:bot:tenant:dm:chat-b:user-b"
	for _, route := range []string{routeA, routeB} {
		if _, err := fixture.h.ensureAgySessions().ensureUnbound(agyRouteMeta{
			RouteUserID: route, AgentName: "agy", Platform: "feishu", AccountID: "bot",
			AuthorizedIdentity: "user",
		}, workspace); err != nil {
			t.Fatalf("prepare binding %s: %v", route, err)
		}
		binding, _ := fixture.h.ensureAgySessions().bindingSnapshot(agyBindingKey(route, "agy"))
		if _, err := fixture.h.ensureAgySessions().commitBound(
			binding.BindingKey, binding.Revision, workspace, workspace, "session-shared",
		); err != nil {
			t.Fatalf("commit binding %s: %v", route, err)
		}
	}
	entered := make(chan struct{})
	block := make(chan struct{})
	fixture.ag.mu.Lock()
	fixture.ag.chatEntered = entered
	fixture.ag.chatBlock = block
	fixture.ag.mu.Unlock()
	replyA := newAgyTestReply()
	runAgyTestMessage(t, fixture, msgA, replyA)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("window A task did not start")
	}

	replyB := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessageForUser("user-b", "chat-b", "second"), replyB)

	if !containsAgyText(replyB, "另一个窗口") {
		t.Fatalf("window B reply=%#v, want foreign writer notice", replyB.TextsSnapshot())
	}
	close(block)
	waitForAgyTaskIdle(t, fixture.h)
	for _, call := range fixture.ag.chatCallsSnapshot() {
		if call.text == "second" {
			t.Fatal("window B input was queued into window A task")
		}
	}
}

func agyFeishuPrivateMessageForUser(userID string, chatID string, text string) platform.IncomingMessage {
	return platform.IncomingMessage{
		Platform: platform.PlatformFeishu, AccountID: "bot",
		UserID: userID, ChatID: chatID, MessageID: nextAgyTestMessageID(), Text: text,
		Route: platform.SessionRoute{Key: "feishu:bot:tenant:dm:" + chatID + ":" + userID},
	}
}

// 4. 新建/切换失败清理运行态映射，并严格核对 session ID。
func TestAgyReworkCommitFailureClearsRuntimeMapping(t *testing.T) {
	fixture := newAgyTestFixture(t)
	req := agySessionCommandRequest{
		ctx: context.Background(), routeUserID: platformMessageRouteUserID(agyFeishuPrivateMessage("")),
		agentName: "agy", agent: fixture.ag, bindingKey: agyBindingKey(platformMessageRouteUserID(agyFeishuPrivateMessage("")), "agy"),
		platformName: platform.PlatformFeishu, accountID: "bot",
	}
	if err := fixture.h.ensureAgySessions().updateBindings(func(bindings map[string]agySessionBinding) error {
		binding := newAgySessionBinding(req.agyRouteMeta(), fixture.workspace, agyBindingUnbound)
		binding.Revision = 5
		bindings[binding.BindingKey] = binding
		return nil
	}); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	fixture.ag.mu.Lock()
	fixture.ag.current = map[string]string{buildAgyConversationID(req.routeUserID, "agy"): "session-stale"}
	fixture.ag.mu.Unlock()

	// ensureUnbound 返回 revision 6，但并发写入把 revision 推到 7，commitBound 失败。
	fixture.ag.mu.Lock()
	fixture.ag.newSessionHook = func() {
		_ = fixture.h.ensureAgySessions().updateBindings(func(bindings map[string]agySessionBinding) error {
			binding := bindings[agyBindingKey(req.routeUserID, "agy")]
			binding.Revision = 7
			bindings[binding.BindingKey] = binding
			return nil
		})
	}
	fixture.ag.mu.Unlock()

	reply := fixture.h.handleAgyNew(req)

	if !strings.Contains(reply, "保存 Agy 会话绑定失败") || !strings.Contains(reply, "/agy status") {
		t.Fatalf("reply=%q, want commit failure with rollback guidance", reply)
	}
	if id, ok := fixture.ag.CurrentAgySession(buildAgyConversationID(req.routeUserID, "agy")); ok && id == "session-new" {
		t.Fatal("failed commit left the new runtime session mapping")
	}
}

func TestAgyReworkRuntimeSessionMismatchRestoresBinding(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	conversationID := buildAgyConversationID(route, "agy")
	fixture.ag.mu.Lock()
	fixture.ag.current[conversationID] = "session-stale"
	fixture.ag.mu.Unlock()

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("hello"), reply)
	waitForAgyTaskIdle(t, fixture.h)

	fixture.ag.mu.Lock()
	restores := append([]agyRestoreCall(nil), fixture.ag.restoreCall...)
	fixture.ag.mu.Unlock()
	if len(restores) != 1 || restores[0].sessionID != "session-new" || restores[0].protocolCwd != fixture.workspace {
		t.Fatalf("restore calls=%#v, want restore of bound session", restores)
	}
	if !containsAgyText(reply, "agy reply") {
		t.Fatalf("reply=%#v, want prompt on restored session", reply.TextsSnapshot())
	}
}

func TestAgyReworkModelControlRealignsMismatchedRuntimeSession(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	conversationID := buildAgyConversationID(route, "agy")
	fixture.ag.mu.Lock()
	fixture.ag.current[conversationID] = "session-stale"
	fixture.ag.mu.Unlock()

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-pro"), reply)

	if !containsAgyText(reply, "已将当前 Agy 会话模型切换为: gemini-4-pro") {
		t.Fatalf("reply=%#v", reply.TextsSnapshot())
	}
	calls := fixture.ag.useCallsSnapshot()
	if len(calls) == 0 || calls[len(calls)-1].sessionID != "session-new" {
		t.Fatalf("UseAgySession calls=%#v, want realignment to bound session", calls)
	}
}

// 5. 绑定回滚使用 CAS，不复活已撤权绑定、不残留首绑。
func TestAgyReworkRollbackDoesNotResurrectRevokedBinding(t *testing.T) {
	store := newAgySessionStore()
	meta := agyRouteMeta{RouteUserID: "route-1", AgentName: "agy", Platform: "feishu", AccountID: "bot"}
	old, err := store.ensureUnbound(meta, "/tmp/work")
	if err != nil {
		t.Fatalf("ensureUnbound: %v", err)
	}
	if err := store.removeBinding(old.BindingKey); err != nil {
		t.Fatalf("removeBinding: %v", err)
	}

	applied, err := store.restoreBindingIfMatches(old.BindingKey, old.Revision, old, true)

	if err != nil {
		t.Fatalf("restoreBindingIfMatches error: %v", err)
	}
	if applied {
		t.Fatal("rollback revived a revoked binding")
	}
	if _, ok := store.bindingSnapshot(old.BindingKey); ok {
		t.Fatal("revoked binding was written back")
	}
}

func TestAgyReworkRollbackRemovesFirstBinding(t *testing.T) {
	store := newAgySessionStore()
	meta := agyRouteMeta{RouteUserID: "route-1", AgentName: "agy", Platform: "feishu", AccountID: "bot"}
	created, err := store.ensureUnbound(meta, "/tmp/work")
	if err != nil {
		t.Fatalf("ensureUnbound: %v", err)
	}

	applied, err := store.restoreBindingIfMatches(created.BindingKey, created.Revision, agySessionBinding{}, false)

	if err != nil || !applied {
		t.Fatalf("rollback applied=%v err=%v, want removal", applied, err)
	}
	if _, ok := store.bindingSnapshot(created.BindingKey); ok {
		t.Fatal("first binding was not removed on rollback")
	}
}

func TestAgyReworkRollbackBumpsRevisionOnRestore(t *testing.T) {
	store := newAgySessionStore()
	meta := agyRouteMeta{RouteUserID: "route-1", AgentName: "agy", Platform: "feishu", AccountID: "bot"}
	old, err := store.ensureUnbound(meta, "/tmp/work")
	if err != nil {
		t.Fatalf("ensureUnbound: %v", err)
	}
	changed, err := store.ensureUnbound(meta, "/tmp/work-2")
	if err != nil {
		t.Fatalf("ensureUnbound 2: %v", err)
	}

	applied, err := store.restoreBindingIfMatches(changed.BindingKey, changed.Revision, old, true)

	if err != nil || !applied {
		t.Fatalf("rollback applied=%v err=%v", applied, err)
	}
	restored, _ := store.bindingSnapshot(changed.BindingKey)
	if restored.WorkspaceRoot != old.WorkspaceRoot {
		t.Fatalf("restored workspace=%q, want %q", restored.WorkspaceRoot, old.WorkspaceRoot)
	}
	if restored.Revision <= changed.Revision {
		t.Fatalf("restored revision=%d, want monotonic growth over %d", restored.Revision, changed.Revision)
	}
}

// 6. 撤权与任务登记之间无 TOCTOU 缺口。
func TestAgyReworkRevocationAfterScanIsRecheckedUnderBindingLock(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, _ := fixture.binding(t, route)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})
	// 模拟撤权扫描已拿到候选后、真正删除前的并发写入：任务登记先占住绑定锁。
	unlock := fixture.h.lockAgentExecution(agyBindingExecutionKey(binding.BindingKey))
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.h.detachUnauthorizedAgyBinding(registry, platform.PlatformFeishu, "bot", binding)
	}()
	time.Sleep(20 * time.Millisecond)
	unlock()
	<-done

	if _, ok := fixture.binding(t, route); ok {
		t.Fatal("unauthorized binding was not removed")
	}
	// 撤权删除后，同窗口的新消息不得再登记 Agy 任务。
	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("late"), reply)
	waitForAgyTaskIdle(t, fixture.h)
	if calls := fixture.ag.chatCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("chat calls=%#v, want revocation to win", calls)
	}
}

func TestAgyReworkTaskRegistrationRechecksAuthorization(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &accessCapabilityTestPlatform{name: platform.PlatformFeishu, account: "bot"},
		Access:   platform.NewAccessControl(nil),
	}})
	fixture.h.SetPlatformRegistry(registry)

	reply := newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("hello"), reply)
	waitForAgyTaskIdle(t, fixture.h)

	if fixture.h.ActiveTaskCount() != 0 {
		t.Fatalf("task count=%d, want no task for revoked identity", fixture.h.ActiveTaskCount())
	}
	if calls := fixture.ag.chatCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("chat calls=%#v, want none", calls)
	}
}

func TestAgyReworkRevocationCancelsAllMatchingTasks(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	binding, _ := fixture.binding(t, route)
	first, _, _ := fixture.h.beginActiveTask(context.Background(), "key-a", activeTaskMeta{
		owner: "user", routeUserID: route, agentName: "agy",
	})
	second, _, _ := fixture.h.beginActiveTask(context.Background(), "key-b", activeTaskMeta{
		owner: "user", routeUserID: route, agentName: "agy",
	})

	fixture.h.detachAgyBindingForRevocation(binding)

	for _, task := range []*activeAgentTask{first, second} {
		if task.shouldSendFinal() {
			t.Fatal("matching task was not detached")
		}
	}
}

// 7. 微信标准私聊路由可注册 Agy 审批。
func TestAgyReworkWeChatPrivateRouteAllowedForInteractions(t *testing.T) {
	reply := newAgyTestReply()
	for _, route := range []string{"wechat:user-1", "wechat:bot-1:user-1"} {
		if err := validateAgentInteractionRoute(agentInteractionContextOptions{
			actorUserID: "user-1", routeUserID: route, reply: reply,
		}); err != nil {
			t.Fatalf("route %q rejected: %v", route, err)
		}
	}
	for _, route := range []string{"wechat:group:user-1", "wechat:bot-1:other", "wechat:bot-1:user-2"} {
		if err := validateAgentInteractionRoute(agentInteractionContextOptions{
			actorUserID: "user-1", routeUserID: route, reply: reply,
		}); err == nil {
			t.Fatalf("route %q must be rejected", route)
		}
	}
}

// 8. 未绑定默认值写入 fail-closed。
func TestAgyReworkDefaultModelRequiresReportedOptions(t *testing.T) {
	fixture := newAgyTestFixture(t)
	reply := newAgyTestReply()

	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/model gemini-4-pro"), reply)
	if !containsAgyText(reply, "尚未获取到 Agy 可用模型列表") {
		t.Fatalf("reply=%#v, want fail-closed model list", reply.TextsSnapshot())
	}
	if defaults := fixture.ag.AgyModelStatus(); defaults.Model != "" {
		t.Fatalf("defaults=%+v, want no unverified model write", defaults)
	}

	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/reasoning high"), reply)
	if !containsAgyText(reply, "尚未获取到 Agy 可用思考强度选项") {
		t.Fatalf("reply=%#v, want fail-closed effort options", reply.TextsSnapshot())
	}
	if defaults := fixture.ag.AgyModelStatus(); defaults.Effort != "" {
		t.Fatalf("defaults=%+v, want no unverified effort write", defaults)
	}

	fixture.ag.mu.Lock()
	fixture.ag.models = []agent.AgyModel{{ID: "gemini-4-pro", Name: "Pro"}}
	fixture.ag.mu.Unlock()
	reply = newAgyTestReply()
	runAgyTestMessage(t, fixture, agyFeishuPrivateMessage("/reasoning high"), reply)
	if !containsAgyText(reply, "尚未获取到 Agy 可用思考强度选项") {
		t.Fatalf("reply=%#v, want empty effort options rejected", reply.TextsSnapshot())
	}
}

// 9. 暂存任务控制卡片补传 authorizedIdentity。
func TestAgyReworkPendingTaskControlCarriesAuthorizedIdentity(t *testing.T) {
	fixture := newAgyTestFixture(t)
	msg := agyFeishuPrivateMessage("")
	msg.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		platform.ChoiceMetadataInteractionKind:  platform.ChoiceInteractionTaskControl,
		platform.ChoiceMetadataTaskControlToken: "token-a",
		"choice":                                "/cancel",
	}}
	authorized := authorizeIncomingMessageForTest(t, msg, "user")
	identity, ok := authorized.AuthorizedIdentity()
	if !ok || identity == "" {
		t.Fatal("test message missing authorized identity")
	}
	runtime := platformMessageRuntime{
		ctx: context.Background(), msg: authorized, reply: newAgyTestReply(),
		routeUserID: platformMessageRouteUserID(authorized),
	}
	token := fixture.h.pendingTaskControls.issue(pendingTaskControlRecord{
		scope: pendingTaskControlScope{
			AccountID: "bot", ActorUserID: "user", RouteUserID: runtime.routeUserID,
		},
		executionKey: "agy-session:x", agentName: "agy",
	})
	msg.RawCommand.Value[platform.ChoiceMetadataTaskControlToken] = token
	authorized.RawCommand.Value[platform.ChoiceMetadataTaskControlToken] = token

	record, ok := fixture.h.pendingTaskControls.load(token, pendingTaskControlScope{
		AccountID: "bot", ActorUserID: "user", RouteUserID: runtime.routeUserID,
	})
	if !ok {
		t.Fatal("pending task control record not found")
	}
	req := newPendingTaskControlRequest(runtime, record)
	if req.authorizedIdentity != identity {
		t.Fatalf("authorizedIdentity=%q, want %q", req.authorizedIdentity, identity)
	}
}

func TestAgyReworkPendingTaskControlRequestBuilderUsesIdentity(t *testing.T) {
	msg := authorizeIncomingMessageForTest(t, agyFeishuPrivateMessage(""), "user")
	identity, _ := msg.AuthorizedIdentity()
	runtime := platformMessageRuntime{
		ctx: context.Background(), msg: msg, routeUserID: platformMessageRouteUserID(msg),
	}
	req := newPendingTaskControlRequest(runtime, pendingTaskControlRecord{
		executionKey: "agy-session:x", agentName: "agy",
	})
	if req.authorizedIdentity != identity {
		t.Fatalf("authorizedIdentity=%q, want %q", req.authorizedIdentity, identity)
	}
	if req.targetAgentName != "agy" || req.targetKey != "agy-session:x" {
		t.Fatalf("request=%+v, want target preserved", req)
	}
}

// 10. 卡片元数据失效路径与未绑定模型卡。
func TestAgyReworkStaleCardRejectedBeforeSideEffects(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	route := platformMessageRouteUserID(agyFeishuPrivateMessage(""))
	fixture.h.antigravityMu.Lock()
	fixture.h.antigravityBindings = map[string]*antigravityBinding{
		antigravityBindingKey("bot", route): {},
	}
	fixture.h.antigravityMu.Unlock()
	msg := agyFeishuPrivateMessage("/agy switch 1")
	msg.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy switch 1",
		agyBindingRevisionMetadataKey: "1",
		agySessionIDMetadataKey:       "session-old",
	}}
	reply := newAgyTestReply()

	fixture.h.handleMessageForTest(context.Background(), msg, reply)

	if !containsAgyText(reply, "已过期") {
		t.Fatalf("reply=%#v, want expired card", reply.TextsSnapshot())
	}
	fixture.h.antigravityMu.Lock()
	_, kept := fixture.h.antigravityBindings[antigravityBindingKey("bot", route)]
	fixture.h.antigravityMu.Unlock()
	if !kept {
		t.Fatal("stale card cleared desktop /ag binding before validation")
	}
	if calls := fixture.ag.useCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("UseAgySession calls=%#v, want none for stale card", calls)
	}
}

func TestAgyReworkUnboundCardWithZeroRevisionIsRejected(t *testing.T) {
	fixture := newAgyTestFixture(t)
	bindAgyTestSession(t, fixture)
	newCallsBefore := len(fixture.ag.newCallsSnapshot())
	msg := agyFeishuPrivateMessage("/agy new")
	msg.RawCommand = &platform.CardAction{Action: "choice", Value: map[string]string{
		"choice":                      "/agy new",
		agyBindingRevisionMetadataKey: "0",
	}}
	reply := newAgyTestReply()

	fixture.h.handleMessageForTest(context.Background(), msg, reply)

	if !containsAgyText(reply, "已过期") {
		t.Fatalf("reply=%#v, want zero-revision card rejected when binding exists", reply.TextsSnapshot())
	}
	if calls := fixture.ag.newCallsSnapshot(); len(calls) != newCallsBefore {
		t.Fatalf("NewAgySession calls=%#v, want none for stale card", calls)
	}
}

func TestAgyReworkUnboundModelCardFallsBackToText(t *testing.T) {
	fixture := newAgyTestFixture(t)
	setAgyTestModels(fixture)
	msg := agyFeishuPrivateMessage("/model")
	runtime := platformMessageRuntime{
		ctx: context.Background(), msg: msg, reply: newAgyTestReply(),
		routeUserID: platformMessageRouteUserID(msg),
	}
	route := modelAgentRoute{
		routeUserID: runtime.routeUserID, platform: platform.PlatformFeishu, accountID: "bot", agyPrivate: true,
	}

	if fixture.h.sendFeishuModelSettingCard(context.Background(), modelSettingCardRequest{
		message: msg, reply: runtime.reply, setting: modelSettingModel, route: route,
	}) {
		t.Fatal("unbound Agy must not send a model setting card")
	}
	// 未绑定时应回落为文本列表，而不是下发必失效的卡片。
	reply := newAgyTestReply()
	runtime.reply = reply
	runAgyTestMessage(t, fixture, msg, reply)
	if !containsAgyText(reply, "Agy") || !containsAgyText(reply, "gemini-4-pro") {
		t.Fatalf("reply=%#v, want text model overview", reply.TextsSnapshot())
	}
	if len(reply.ChoicesSnapshot()) != 0 {
		t.Fatalf("choices=%#v, want no model card for unbound Agy", reply.ChoicesSnapshot())
	}
}

func TestAgyReworkModelCardMatchesRequiresBoundBinding(t *testing.T) {
	store := newAgySessionStore()
	binding := newAgySessionBinding(agyRouteMeta{RouteUserID: "route-1", AgentName: "agy"}, "/tmp/work", agyBindingUnbound)
	if err := store.updateBindings(func(bindings map[string]agySessionBinding) error {
		bindings[binding.BindingKey] = binding
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if agyCardMatchesSettingRoute(modelAgentRoute{
		modelSettingAgyRevision: "1", modelSettingAgySessionID: "",
	}, binding) {
		t.Fatal("unbound binding must not match model card metadata")
	}
}

var _ = errors.Is
