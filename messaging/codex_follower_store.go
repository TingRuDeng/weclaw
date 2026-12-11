package messaging

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
)

func codexFollowerFromAcquire(req codexSessionAcquireRequest) (*codexFrontendFollower, bool) {
	if (req.platform != platform.PlatformFeishu && req.platform != platform.PlatformWeChat) || req.reply == nil {
		return nil, false
	}
	authorizedIdentity := strings.TrimSpace(req.authorizedIdentity)
	if authorizedIdentity == "" {
		return nil, false
	}
	reporter, ok := optionalDeliveryRouteReporter(progressReplier(req.reply))
	if !ok {
		return nil, false
	}
	route := reporter.DeliveryRoute()
	if route.Platform == "" {
		route.Platform = req.platform
	}
	if strings.TrimSpace(route.AccountID) == "" {
		route.AccountID = strings.TrimSpace(req.accountID)
	}
	if route.Platform != req.platform || !route.Valid() {
		return nil, false
	}
	follower := normalizeCodexFrontendFollower(&codexFrontendFollower{
		WorkspaceRoot:      req.route.workspaceRoot,
		ThreadID:           req.route.threadID,
		ActorUserID:        firstNonBlank(req.actorUserID, req.routeUserID),
		AuthorizedIdentity: authorizedIdentity,
		DeliveryRoute:      route,
		RouteIsGroup:       req.routeIsGroup,
		UpdatedAt:          time.Now().UTC().Format(time.RFC3339),
	})
	return follower, follower != nil
}

func cloneCodexFrontendFollower(source *codexFrontendFollower) *codexFrontendFollower {
	if source == nil {
		return nil
	}
	cloned := *source
	if source.RuntimeRecoveryResult != nil {
		reference := *source.RuntimeRecoveryResult
		cloned.RuntimeRecoveryResult = &reference
	}
	return &cloned
}

func normalizeCodexFrontendFollower(source *codexFrontendFollower) *codexFrontendFollower {
	if source == nil {
		return nil
	}
	follower := *source
	follower.WorkspaceRoot = normalizeCodexWorkspaceRoot(follower.WorkspaceRoot)
	follower.ThreadID = strings.TrimSpace(follower.ThreadID)
	follower.ActorUserID = strings.TrimSpace(follower.ActorUserID)
	follower.AuthorizedIdentity = strings.TrimSpace(follower.AuthorizedIdentity)
	follower.DeliveryRoute.AccountID = strings.TrimSpace(follower.DeliveryRoute.AccountID)
	follower.DeliveryRoute.ChatID = strings.TrimSpace(follower.DeliveryRoute.ChatID)
	follower.DeliveryRoute.ReplyToID = strings.TrimSpace(follower.DeliveryRoute.ReplyToID)
	if follower.RuntimeRecoveryResult != nil {
		reference := *follower.RuntimeRecoveryResult
		reference.Kind = strings.TrimSpace(reference.Kind)
		reference.TargetID = strings.TrimSpace(reference.TargetID)
		reference.Title = strings.TrimSpace(reference.Title)
		reference.Command = strings.TrimSpace(reference.Command)
		reference.ReadyAfter = strings.TrimSpace(reference.ReadyAfter)
		if reference.Valid() {
			follower.RuntimeRecoveryResult = &reference
		} else {
			follower.RuntimeRecoveryResult = nil
		}
	}
	follower.UpdatedAt = strings.TrimSpace(follower.UpdatedAt)
	if follower.WorkspaceRoot == "" || follower.ThreadID == "" ||
		follower.ActorUserID == "" || follower.AuthorizedIdentity == "" || !follower.DeliveryRoute.Valid() {
		return nil
	}
	return &follower
}

func normalizeCodexFollowerAttachPhase(phase codexFollowerAttachPhase) codexFollowerAttachPhase {
	switch phase {
	case codexFollowerAttachPreparing, codexFollowerAttachReady:
		return phase
	default:
		return ""
	}
}

func sameCodexFrontendFollower(left *codexFrontendFollower, right *codexFrontendFollower) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.WorkspaceRoot == right.WorkspaceRoot && left.ThreadID == right.ThreadID &&
		left.ActorUserID == right.ActorUserID && left.AuthorizedIdentity == right.AuthorizedIdentity &&
		left.DeliveryRoute == right.DeliveryRoute && left.UpdatedAt == right.UpdatedAt &&
		sameDurableCommandResultReference(left.RuntimeRecoveryResult, right.RuntimeRecoveryResult)
}

func sameDurableCommandResultReference(left *platform.DurableCommandResultReference, right *platform.DurableCommandResultReference) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func sameCodexFrontendFollowerIdentity(left *codexFrontendFollower, right *codexFrontendFollower) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.WorkspaceRoot == right.WorkspaceRoot && left.ThreadID == right.ThreadID &&
		left.ActorUserID == right.ActorUserID && left.AuthorizedIdentity == right.AuthorizedIdentity &&
		sameDeliveryEndpoint(left.DeliveryRoute, right.DeliveryRoute)
}

func routeUserIDFromCodexBindingKey(bindingKey string) string {
	parts := strings.SplitN(strings.TrimSpace(bindingKey), "\x00", 2)
	if len(parts) == 0 {
		return ""
	}
	return strings.TrimSpace(parts[0])
}

func (s *codexSessionStore) followerSnapshots() []codexFollowerSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.followerSnapshotsLocked()
}

func (s *codexSessionStore) followerSnapshot(bindingKey string) (codexFollowerSnapshot, bool) {
	bindingKey = strings.TrimSpace(bindingKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, snapshot := range s.followerSnapshotsLocked() {
		if snapshot.BindingKey == bindingKey {
			return snapshot, true
		}
	}
	return codexFollowerSnapshot{}, false
}

type codexFollowerTurnDeliveryClaim struct {
	snapshot    codexFollowerSnapshot
	deliveryKey string
}

func (h *Handler) codexFollowerTurnClaim(
	bindingKey string,
	conversationID string,
	threadID string,
	turnID string,
) (codexFollowerTurnDeliveryClaim, bool) {
	snapshot, ok := h.ensureCodexSessions().followerSnapshot(bindingKey)
	if !ok || snapshot.ConversationID != strings.TrimSpace(conversationID) ||
		strings.TrimSpace(snapshot.Target.ThreadID) != strings.TrimSpace(threadID) ||
		strings.TrimSpace(turnID) == "" {
		return codexFollowerTurnDeliveryClaim{}, false
	}
	return codexFollowerTurnDeliveryClaim{
		snapshot: snapshot, deliveryKey: codexFollowerTerminalOutboxID(snapshot, turnID),
	}, true
}

func (h *Handler) claimCodexFollowerTurnForTask(
	bindingKey string,
	conversationID string,
	threadID string,
	turnID string,
	task *activeAgentTask,
) error {
	claim, ok := h.codexFollowerTurnClaim(bindingKey, conversationID, threadID, turnID)
	if !ok {
		return nil
	}
	if task != nil {
		task.setTerminalDeliveryKey(claim.deliveryKey)
		task.setTerminalDeliveryGuard(terminalDeliveryGuardFromFollower(claim.snapshot))
	}
	if err := h.ensureCodexSessions().commitFollowerTurnPending(claim.snapshot, turnID); err != nil {
		if errors.Is(err, errCodexRemoteSelectionChanged) {
			return nil
		}
		return err
	}
	return nil
}

func terminalDeliveryGuardFromFollower(snapshot codexFollowerSnapshot) terminalDeliveryGuard {
	return terminalDeliveryGuard{
		AuthorizedIdentity: snapshot.Target.AuthorizedIdentity,
		FollowerBindingKey: snapshot.BindingKey,
		FollowerRevision:   snapshot.Revision,
		FollowerThreadID:   snapshot.Target.ThreadID,
	}
}

func (h *Handler) codexFollowerDeliveryGuardForTask(task *activeAgentTask) terminalDeliveryGuard {
	if h == nil || task == nil {
		return terminalDeliveryGuard{}
	}
	task.mu.Lock()
	bindingKey := codexBindingKey(task.routeUserID, task.agentName)
	threadID := strings.TrimSpace(task.codexThreadID)
	codexTask := threadID != "" || task.inProcessCodexLifecycle || task.runtimeOwner != ""
	identity := strings.TrimSpace(task.terminalDeliveryGuard.AuthorizedIdentity)
	task.mu.Unlock()
	if !codexTask {
		// 普通终态只需要已验证身份守卫；旧版无身份记录由空守卫继续兼容恢复。
		return terminalDeliveryGuard{AuthorizedIdentity: identity}
	}
	snapshot, ok := h.ensureCodexSessions().followerSnapshot(bindingKey)
	if !ok || strings.TrimSpace(snapshot.Target.ThreadID) != threadID {
		return terminalDeliveryGuard{}
	}
	return terminalDeliveryGuardFromFollower(snapshot)
}

func (s *codexSessionStore) followerSnapshotsLocked() []codexFollowerSnapshot {
	snapshots := make([]codexFollowerSnapshot, 0)
	for bindingKey, binding := range s.bindings {
		follower := normalizeCodexFrontendFollower(binding.Follower)
		if follower == nil {
			continue
		}
		session := binding.Workspaces[follower.WorkspaceRoot]
		if codexWorkspaceReleaseIntent(session) || strings.TrimSpace(session.ThreadID) != follower.ThreadID {
			continue
		}
		if _, archived := s.archived[follower.ThreadID]; archived {
			continue
		}
		routeUserID := routeUserIDFromCodexBindingKey(bindingKey)
		agentName := agentNameFromBindingKey(bindingKey)
		attachPhase := normalizeCodexFollowerAttachPhase(binding.FollowerAttachPhase)
		if attachPhase == "" {
			// In-memory fixtures and pre-v14 callers may still construct a follower
			// directly. Persisted pre-v14 state is normalized during load.
			attachPhase = codexFollowerAttachReady
		}
		snapshots = append(snapshots, codexFollowerSnapshot{
			BindingKey: bindingKey, RouteUserID: routeUserID, AgentName: agentName,
			ConversationID:        buildCodexConversationID(routeUserID, agentName, follower.WorkspaceRoot),
			Revision:              binding.FollowRevision,
			AttachRevision:        binding.FollowerAttachRevision,
			AttachPhase:           attachPhase,
			AttachTurnID:          strings.TrimSpace(binding.FollowerAttachTurnID),
			RuntimeGeneration:     binding.FollowerRuntimeGeneration,
			FollowTurnID:          strings.TrimSpace(binding.FollowTurnID),
			FollowTurnInitialized: binding.FollowTurnInitialized,
			FollowTurnPending:     binding.FollowTurnPending,
			RecoveryThreadID:      strings.TrimSpace(session.FirstTurnRecoveryThreadID),
			RecoveryReservationID: strings.TrimSpace(session.FirstTurnRecoveryReservationID),
			Target:                *follower,
		})
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].BindingKey < snapshots[j].BindingKey })
	return snapshots
}

// commitFollowerAttachRuntime records the exact Host generation and turn that a
// watcher must observe before this frontend can become ready.
func (s *codexSessionStore) commitFollowerAttachRuntime(
	expected codexFollowerSnapshot,
	turnID string,
	runtimeGeneration uint64,
) (codexFollowerSnapshot, error) {
	turnID = strings.TrimSpace(turnID)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.followerAttachMatchesLocked(expected) {
		return codexFollowerSnapshot{}, errCodexRemoteSelectionChanged
	}
	binding := s.bindings[expected.BindingKey]
	binding.FollowerAttachRevision++
	binding.FollowerAttachPhase = codexFollowerAttachPreparing
	binding.FollowerAttachTurnID = turnID
	binding.FollowerRuntimeGeneration = runtimeGeneration
	nextBindings := cloneCodexSessionBindings(s.bindings)
	nextBindings[expected.BindingKey] = binding
	state := codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.persistCandidate(s.filePath, state); err != nil {
		return codexFollowerSnapshot{}, fmt.Errorf("保存 Codex 接管准备状态: %w", err)
	}
	s.bindings = nextBindings
	return s.followerSnapshotLocked(expected.BindingKey)
}

// commitFollowerAttachReady is the LP2 CAS. It succeeds only for the exact
// selection, attach revision, turn and Host generation prepared by LP1.
func (s *codexSessionStore) commitFollowerAttachReady(
	expected codexFollowerSnapshot,
	turnID string,
	runtimeGeneration uint64,
) error {
	turnID = strings.TrimSpace(turnID)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.followerAttachMatchesLocked(expected) {
		return errCodexRemoteSelectionChanged
	}
	binding := s.bindings[expected.BindingKey]
	if binding.FollowerAttachPhase != codexFollowerAttachPreparing ||
		strings.TrimSpace(binding.FollowerAttachTurnID) != turnID ||
		binding.FollowerRuntimeGeneration != runtimeGeneration {
		return errCodexRemoteSelectionChanged
	}
	binding.FollowerAttachPhase = codexFollowerAttachReady
	nextBindings := cloneCodexSessionBindings(s.bindings)
	nextBindings[expected.BindingKey] = binding
	state := codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.persistCandidate(s.filePath, state); err != nil {
		return fmt.Errorf("保存 Codex 接管就绪状态: %w", err)
	}
	s.bindings = nextBindings
	return nil
}

func (s *codexSessionStore) followerAttachMatchesLocked(expected codexFollowerSnapshot) bool {
	binding, ok := s.bindings[expected.BindingKey]
	return ok && binding.FollowRevision == expected.Revision &&
		binding.FollowerAttachRevision == expected.AttachRevision &&
		sameCodexFrontendFollower(binding.Follower, &expected.Target)
}

func (s *codexSessionStore) followerSnapshotLocked(bindingKey string) (codexFollowerSnapshot, error) {
	for _, snapshot := range s.followerSnapshotsLocked() {
		if snapshot.BindingKey == bindingKey {
			return snapshot, nil
		}
	}
	return codexFollowerSnapshot{}, errCodexRemoteSelectionChanged
}

func (s *codexSessionStore) followerMatches(snapshot codexFollowerSnapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.followerMatchesLocked(snapshot)
}

func (h *Handler) terminalOutboxDeliveryAllowed(registry *platform.Registry, entry *terminalOutboxEntry) bool {
	allowed, _ := h.terminalOutboxDeliveryDecision(registry, entry)
	return allowed
}

func (h *Handler) terminalOutboxDeliveryDecision(registry *platform.Registry, entry *terminalOutboxEntry) (bool, string) {
	if entry == nil {
		return false, "entry_missing"
	}
	guard := terminalDeliveryGuardFromEntry(entry)
	if guard.empty() {
		return true, ""
	}
	if guard.identityOnly() {
		if registry == nil {
			return false, "registry_unavailable"
		}
		if !registry.AllowsStoredIdentity(entry.Route.Platform, entry.Route.AccountID, []string{guard.AuthorizedIdentity}) {
			return false, "identity_not_allowed"
		}
		return true, ""
	}
	if !guard.complete() {
		return false, "guard_incomplete"
	}
	if registry == nil {
		return false, "registry_unavailable"
	}
	if !registry.AllowsStoredIdentity(entry.Route.Platform, entry.Route.AccountID, []string{guard.AuthorizedIdentity}) {
		return false, "identity_not_allowed"
	}
	if entry.ReplaySelectionID != "" {
		binding := h.ensureCodexSessions().remoteSelectionSnapshot(guard.FollowerBindingKey, guard.FollowerThreadID).Binding
		if binding.ResultReplay.ID != entry.ReplaySelectionID || binding.ActiveWorkspace != binding.ResultReplay.WorkspaceRoot || binding.Workspaces[binding.ActiveWorkspace].ThreadID != guard.FollowerThreadID {
			return false, "replay_selection_changed"
		}
	}
	snapshot, ok := h.ensureCodexSessions().followerSnapshot(guard.FollowerBindingKey)
	if !ok {
		return false, "follower_missing"
	}
	if snapshot.Revision != guard.FollowerRevision {
		return false, "revision_changed"
	}
	if strings.TrimSpace(snapshot.Target.ThreadID) != guard.FollowerThreadID {
		return false, "thread_changed"
	}
	if strings.TrimSpace(snapshot.Target.AuthorizedIdentity) != guard.AuthorizedIdentity {
		return false, "identity_changed"
	}
	if !sameDeliveryEndpoint(snapshot.Target.DeliveryRoute, entry.Route) {
		return false, "route_changed"
	}
	if snapshot.AttachPhase != codexFollowerAttachReady {
		return false, "attach_not_ready"
	}
	return true, ""
}

func (s *codexSessionStore) followerMatchesLocked(snapshot codexFollowerSnapshot) bool {
	binding := s.bindings[snapshot.BindingKey]
	session := binding.Workspaces[snapshot.Target.WorkspaceRoot]
	return binding.FollowRevision == snapshot.Revision &&
		sameCodexFrontendFollower(binding.Follower, &snapshot.Target) &&
		strings.TrimSpace(binding.FollowTurnID) == strings.TrimSpace(snapshot.FollowTurnID) &&
		binding.FollowTurnInitialized == snapshot.FollowTurnInitialized &&
		binding.FollowTurnPending == snapshot.FollowTurnPending &&
		strings.TrimSpace(session.FirstTurnRecoveryThreadID) == strings.TrimSpace(snapshot.RecoveryThreadID) &&
		strings.TrimSpace(session.FirstTurnRecoveryReservationID) == strings.TrimSpace(snapshot.RecoveryReservationID)
}

// clearFollowerIfMatches 按 revision 和投递身份 CAS 清除一个已撤权的主动观察端点。
// workspace/thread 选择仍保留；重新授权后必须由用户再次选择才会重新建立同步。
func (s *codexSessionStore) clearFollowerIfMatches(snapshot codexFollowerSnapshot) (bool, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	binding, ok := s.bindings[snapshot.BindingKey]
	if !ok || binding.FollowRevision != snapshot.Revision ||
		!sameCodexFrontendFollower(binding.Follower, &snapshot.Target) {
		return false, nil
	}
	nextBindings := cloneCodexSessionBindings(s.bindings)
	binding = nextBindings[snapshot.BindingKey]
	binding.Follower = nil
	binding.FollowRevision++
	clearCodexFollowerTurnState(&binding)
	nextBindings[snapshot.BindingKey] = binding
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.persistCandidate(s.filePath, codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: now,
	}); err != nil {
		return false, fmt.Errorf("保存 Codex follower 撤权: %w", err)
	}
	s.bindings = nextBindings
	return true, nil
}

// commitFollowerTurnClaim 在 outbox 或观察任务取得可靠投递责任后，原子推进 durable follower 游标。
func (s *codexSessionStore) commitFollowerTurnClaim(snapshot codexFollowerSnapshot, turnID string) error {
	return s.commitFollowerTurnState(snapshot, turnID, true, false)
}

// commitFollowerTurnPending 记录该 route 已发现 active turn，但尚未取得持久终态投递责任。
func (s *codexSessionStore) commitFollowerTurnPending(snapshot codexFollowerSnapshot, turnID string) error {
	return s.commitFollowerTurnState(snapshot, turnID, true, true)
}

func (s *codexSessionStore) commitFollowerRuntimeRecovery(
	snapshot codexFollowerSnapshot,
	reference platform.DurableCommandResultReference,
) error {
	if !reference.Valid() {
		return platform.ErrUnsupported
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.followerMatchesLocked(snapshot) {
		return errCodexRemoteSelectionChanged
	}
	nextBindings := cloneCodexSessionBindings(s.bindings)
	binding := nextBindings[snapshot.BindingKey]
	follower := cloneCodexFrontendFollower(binding.Follower)
	if follower == nil {
		return errCodexRemoteSelectionChanged
	}
	reference.Kind = strings.TrimSpace(reference.Kind)
	reference.TargetID = strings.TrimSpace(reference.TargetID)
	reference.Title = strings.TrimSpace(reference.Title)
	reference.Command = strings.TrimSpace(reference.Command)
	reference.ReadyAfter = strings.TrimSpace(reference.ReadyAfter)
	if reference.ReadyAfter != "" {
		if _, err := time.Parse(time.RFC3339Nano, reference.ReadyAfter); err != nil {
			return fmt.Errorf("Codex 运行通道恢复卡引用时间无效: %w", err)
		}
	}
	follower.RuntimeRecoveryResult = &reference
	binding.Follower = follower
	nextBindings[snapshot.BindingKey] = binding
	if err := s.persistCandidate(s.filePath, codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	s.bindings = nextBindings
	return nil
}

func (s *codexSessionStore) clearFollowerRuntimeRecovery(snapshot codexFollowerSnapshot) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.followerMatchesLocked(snapshot) {
		return errCodexRemoteSelectionChanged
	}
	nextBindings := cloneCodexSessionBindings(s.bindings)
	binding := nextBindings[snapshot.BindingKey]
	follower := cloneCodexFrontendFollower(binding.Follower)
	if follower == nil {
		return errCodexRemoteSelectionChanged
	}
	follower.RuntimeRecoveryResult = nil
	binding.Follower = follower
	nextBindings[snapshot.BindingKey] = binding
	if err := s.persistCandidate(s.filePath, codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	s.bindings = nextBindings
	return nil
}

func (s *codexSessionStore) commitFollowerTurnState(
	snapshot codexFollowerSnapshot,
	turnID string,
	initialized bool,
	pending bool,
) error {
	turnID = strings.TrimSpace(turnID)
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.followerMatchesLocked(snapshot) {
		return errCodexRemoteSelectionChanged
	}
	nextBindings := cloneCodexSessionBindings(s.bindings)
	binding := nextBindings[snapshot.BindingKey]
	binding.FollowTurnID = turnID
	binding.FollowTurnInitialized = initialized
	binding.FollowTurnPending = pending
	if initialized && turnID != "" {
		binding.ResultReplay.ObservedTurnID = turnID
	}
	nextBindings[snapshot.BindingKey] = binding
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.persistCandidate(s.filePath, codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: now,
	}); err != nil {
		return err
	}
	s.bindings = nextBindings
	return nil
}

type codexReleasedFollowerSnapshot struct {
	AgentName             string
	ConversationID        string
	ThreadID              string
	RecoveryThreadID      string
	RecoveryReservationID string
	Committed             bool
}

// releasedFollowerSnapshots 为崩溃恢复提供解绑墓碑；不包含平台凭据或消息正文。
func (s *codexSessionStore) releasedFollowerSnapshots() []codexReleasedFollowerSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releasedFollowerSnapshotsLocked(false)
}

// followerRecoverySnapshots 在同一锁快照中返回活动 follower 与所有解绑意图，
// 避免 reconciler 在两次读取之间把正在提交的解绑 recovery 错误放行。
func (s *codexSessionStore) followerRecoverySnapshots() ([]codexFollowerSnapshot, []codexReleasedFollowerSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.followerSnapshotsLocked(), s.releasedFollowerSnapshotsLocked(true)
}

func (s *codexSessionStore) releasedFollowerSnapshotsLocked(includePending bool) []codexReleasedFollowerSnapshot {
	var snapshots []codexReleasedFollowerSnapshot
	for bindingKey, binding := range s.bindings {
		routeUserID := routeUserIDFromCodexBindingKey(bindingKey)
		agentName := agentNameFromBindingKey(bindingKey)
		if routeUserID == "" || agentName == "" {
			continue
		}
		for workspaceRoot, session := range binding.Workspaces {
			threadID := strings.TrimSpace(session.ReleasedThreadID)
			if (!session.Released && !(includePending && session.ReleasePending)) || threadID == "" {
				continue
			}
			snapshots = append(snapshots, codexReleasedFollowerSnapshot{
				AgentName:             agentName,
				ConversationID:        buildCodexConversationID(routeUserID, agentName, workspaceRoot),
				ThreadID:              threadID,
				RecoveryThreadID:      strings.TrimSpace(session.ReleasedRecoveryThreadID),
				RecoveryReservationID: strings.TrimSpace(session.ReleasedRecoveryReservationID),
				Committed:             session.Released,
			})
		}
	}
	sort.Slice(snapshots, func(i, j int) bool {
		if snapshots[i].ConversationID != snapshots[j].ConversationID {
			return snapshots[i].ConversationID < snapshots[j].ConversationID
		}
		return snapshots[i].ThreadID < snapshots[j].ThreadID
	})
	return snapshots
}
