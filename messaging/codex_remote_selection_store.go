package messaging

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	errCodexRemoteSelectionChanged = errors.New("Codex 会话绑定状态已变化")
	errCodexRemoteThreadArchived   = errors.New("Codex 会话已归档")
)

// codexRemoteSelectionSnapshot is the compare-and-swap image for one
// frontend. Other frontends are deliberately absent: they may bind the same
// app-server thread concurrently.
type codexRemoteSelectionSnapshot struct {
	TargetThreadID string
	Binding        codexSessionBinding
}

type codexRemoteSelectionState struct {
	bindings map[string]codexSessionBinding
}

type codexRemoteSelectionUpdate struct {
	BindingKey              string
	WorkspaceRoot           string
	TargetThreadID          string
	ConversationID          string
	PendingFirstTurn        bool
	SetFollower             bool
	Follower                *codexFrontendFollower
	FollowerTurnID          string
	FollowerTurnInitialized bool
	FollowerTurnPending     bool
	Expected                codexRemoteSelectionSnapshot
}

type codexRemoteSelectionResult struct {
	before codexRemoteSelectionState
	after  codexRemoteSelectionState
}

// remoteSelectionSnapshot returns only the caller frontend's binding.
func (s *codexSessionStore) remoteSelectionSnapshot(bindingKey string, targetThreadID string) codexRemoteSelectionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return remoteSelectionSnapshotLocked(s.bindings, bindingKey, targetThreadID)
}

// codexRemoteSelectionThreadIDs locks both the target and the previously
// selected thread. This keeps the active-frontend check stable while an idle
// old thread is handed back to Codex App.
func codexRemoteSelectionThreadIDs(snapshot codexRemoteSelectionSnapshot) []string {
	return sortedUniqueCodexThreadIDs([]string{
		snapshot.TargetThreadID,
		codexRemoteSelectionActiveThreadID(snapshot),
	})
}

func codexRemoteSelectionActiveThreadID(snapshot codexRemoteSelectionSnapshot) string {
	workspaceRoot := normalizeCodexWorkspaceRoot(snapshot.Binding.ActiveWorkspace)
	if workspaceRoot == "" {
		return ""
	}
	session := snapshot.Binding.Workspaces[workspaceRoot]
	if session.PendingNewThread {
		return ""
	}
	return strings.TrimSpace(session.ThreadID)
}

// activeFrontendUsesThread considers only each frontend's current workspace;
// historical durable bindings do not keep runtime ownership alive.
func (s *codexSessionStore) activeFrontendUsesThread(threadID string) bool {
	return s.activeFrontendUsesThreadExcept(threadID, "")
}

// activeFrontendUsesThreadExcept ignores one binding that is itself being
// released or reconciled. Every other frontend that still selects the thread
// blocks the observer unsubscribe.
func (s *codexSessionStore) activeFrontendUsesThreadExcept(threadID string, excludeBindingKey string) bool {
	threadID = strings.TrimSpace(threadID)
	excludeBindingKey = strings.TrimSpace(excludeBindingKey)
	if threadID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, archived := s.archived[threadID]; archived {
		return false
	}
	for bindingKey, binding := range s.bindings {
		if excludeBindingKey != "" && bindingKey == excludeBindingKey {
			continue
		}
		workspaceRoot := normalizeCodexWorkspaceRoot(binding.ActiveWorkspace)
		if workspaceRoot == "" {
			continue
		}
		session := binding.Workspaces[workspaceRoot]
		if !session.PendingNewThread && strings.TrimSpace(session.ThreadID) == threadID {
			return true
		}
	}
	return false
}

// commitRemoteSelection persists a candidate before replacing the live map.
// It never reads or mutates a global owner record.
func (s *codexSessionStore) commitRemoteSelection(update codexRemoteSelectionUpdate) (codexRemoteSelectionResult, error) {
	update = normalizeCodexRemoteSelectionUpdate(update)
	if err := validateCodexRemoteSelectionUpdate(update); err != nil {
		return codexRemoteSelectionResult{}, err
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, archived := s.archived[update.TargetThreadID]; archived {
		return codexRemoteSelectionResult{}, errCodexRemoteThreadArchived
	}
	if err := validateCodexRemoteSelectionSnapshotLocked(s.bindings, update); err != nil {
		return codexRemoteSelectionResult{}, err
	}
	before := codexRemoteSelectionState{bindings: cloneCodexSessionBindings(s.bindings)}
	nextBindings := cloneCodexSessionBindings(s.bindings)
	now := time.Now().UTC()
	changed := selectCodexRemoteWorkspace(nextBindings, update, now)
	result := codexRemoteSelectionResult{
		before: before,
		after:  codexRemoteSelectionState{bindings: cloneCodexSessionBindings(nextBindings)},
	}
	if !changed {
		return result, nil
	}
	state := codexSessionState{
		Version: codexSessionStateVersion, Bindings: nextBindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived), Updated: now.Format(time.RFC3339),
	}
	if err := s.persistCandidate(s.filePath, state); err != nil {
		return codexRemoteSelectionResult{}, fmt.Errorf("保存 Codex 会话绑定: %w", err)
	}
	s.bindings = nextBindings
	return result, nil
}

// rollbackRemoteSelection restores the prior frontend binding only when no
// newer operation has replaced the just-committed state.
func (s *codexSessionStore) rollbackRemoteSelection(result codexRemoteSelectionResult) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sameCodexSessionBindings(s.bindings, result.after.bindings) {
		return errCodexRemoteSelectionChanged
	}
	bindings := cloneCodexSessionBindings(result.before.bindings)
	state := codexSessionState{
		Version: codexSessionStateVersion, Bindings: bindings,
		Archived: sortedCodexArchivedThreadIDs(s.archived),
		Updated:  time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.persistCandidate(s.filePath, state); err != nil {
		return fmt.Errorf("回滚 Codex 会话绑定: %w", err)
	}
	s.bindings = bindings
	return nil
}

func normalizeCodexRemoteSelectionUpdate(update codexRemoteSelectionUpdate) codexRemoteSelectionUpdate {
	update.BindingKey = strings.TrimSpace(update.BindingKey)
	update.WorkspaceRoot = normalizeCodexWorkspaceRoot(update.WorkspaceRoot)
	update.TargetThreadID = strings.TrimSpace(update.TargetThreadID)
	update.ConversationID = strings.TrimSpace(update.ConversationID)
	update.FollowerTurnID = strings.TrimSpace(update.FollowerTurnID)
	if update.SetFollower {
		update.Follower = normalizeCodexFrontendFollower(update.Follower)
	}
	return update
}

func validateCodexRemoteSelectionUpdate(update codexRemoteSelectionUpdate) error {
	if update.BindingKey == "" || update.WorkspaceRoot == "" ||
		update.TargetThreadID == "" || update.ConversationID == "" {
		return fmt.Errorf("Codex 会话绑定缺少必要路由字段")
	}
	if update.Expected.TargetThreadID != update.TargetThreadID {
		return errCodexRemoteSelectionChanged
	}
	return nil
}

func validateCodexRemoteSelectionSnapshotLocked(bindings map[string]codexSessionBinding, update codexRemoteSelectionUpdate) error {
	current := remoteSelectionSnapshotLocked(bindings, update.BindingKey, update.TargetThreadID)
	if !sameCodexRemoteSelectionSnapshot(current, update.Expected) {
		return errCodexRemoteSelectionChanged
	}
	return nil
}

func sameCodexRemoteSelectionSnapshot(left codexRemoteSelectionSnapshot, right codexRemoteSelectionSnapshot) bool {
	return left.TargetThreadID == right.TargetThreadID && sameCodexSessionBinding(left.Binding, right.Binding)
}

func cloneCodexSessionBindings(source map[string]codexSessionBinding) map[string]codexSessionBinding {
	cloned := make(map[string]codexSessionBinding, len(source))
	for key, binding := range source {
		workspaces := make(map[string]codexWorkspaceSession, len(binding.Workspaces))
		for workspaceRoot, session := range binding.Workspaces {
			workspaces[workspaceRoot] = session
		}
		cloned[key] = codexSessionBinding{
			ActiveWorkspace: binding.ActiveWorkspace, Workspaces: workspaces,
			PresentedResultTurns: cloneCodexPresentedResultTurns(binding.PresentedResultTurns),
			ResultReplay:         binding.ResultReplay,
			FollowRevision:       binding.FollowRevision, Follower: cloneCodexFrontendFollower(binding.Follower),
			FollowerAttachRevision:    binding.FollowerAttachRevision,
			FollowerAttachPhase:       binding.FollowerAttachPhase,
			FollowerAttachTurnID:      strings.TrimSpace(binding.FollowerAttachTurnID),
			FollowerRuntimeGeneration: binding.FollowerRuntimeGeneration,
			FollowTurnID:              strings.TrimSpace(binding.FollowTurnID), FollowTurnInitialized: binding.FollowTurnInitialized,
			FollowTurnPending: binding.FollowTurnPending,
		}
	}
	return cloned
}

func sameCodexSessionBindings(left map[string]codexSessionBinding, right map[string]codexSessionBinding) bool {
	if len(left) != len(right) {
		return false
	}
	for key, binding := range left {
		rightBinding, ok := right[key]
		if !ok || !sameCodexSessionBinding(binding, rightBinding) {
			return false
		}
	}
	return true
}

func sameCodexSessionBinding(left codexSessionBinding, right codexSessionBinding) bool {
	if left.ResultReplay != right.ResultReplay || left.ActiveWorkspace != right.ActiveWorkspace || left.FollowRevision != right.FollowRevision ||
		left.FollowerAttachRevision != right.FollowerAttachRevision ||
		left.FollowerAttachPhase != right.FollowerAttachPhase ||
		left.FollowerAttachTurnID != right.FollowerAttachTurnID ||
		left.FollowerRuntimeGeneration != right.FollowerRuntimeGeneration ||
		left.FollowTurnID != right.FollowTurnID || left.FollowTurnInitialized != right.FollowTurnInitialized ||
		left.FollowTurnPending != right.FollowTurnPending ||
		!sameCodexFrontendFollower(left.Follower, right.Follower) ||
		!sameCodexPresentedResultTurns(left.PresentedResultTurns, right.PresentedResultTurns) ||
		len(left.Workspaces) != len(right.Workspaces) {
		return false
	}
	for workspaceRoot, session := range left.Workspaces {
		if right.Workspaces[workspaceRoot] != session {
			return false
		}
	}
	return true
}

func cloneCodexPresentedResultTurns(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for threadID, turnID := range source {
		cloned[threadID] = turnID
	}
	return cloned
}

func sameCodexPresentedResultTurns(left map[string]string, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for threadID, turnID := range left {
		if right[threadID] != turnID {
			return false
		}
	}
	return true
}

func remoteSelectionSnapshotLocked(bindings map[string]codexSessionBinding, bindingKey string, targetThreadID string) codexRemoteSelectionSnapshot {
	bindingKey = strings.TrimSpace(bindingKey)
	targetThreadID = strings.TrimSpace(targetThreadID)
	binding := cloneCodexSessionBindings(map[string]codexSessionBinding{
		bindingKey: bindings[bindingKey],
	})[bindingKey]
	return codexRemoteSelectionSnapshot{TargetThreadID: targetThreadID, Binding: binding}
}

// selectCodexRemoteWorkspace updates one frontend and removes duplicate thread
// references inside that same frontend only.
func selectCodexRemoteWorkspace(bindings map[string]codexSessionBinding, update codexRemoteSelectionUpdate, now time.Time) bool {
	binding := bindings[update.BindingKey]
	if binding.Workspaces == nil {
		binding.Workspaces = make(map[string]codexWorkspaceSession)
	}
	changed := binding.ActiveWorkspace != update.WorkspaceRoot
	if binding.ResultReplay.ID == "" || binding.ResultReplay.WorkspaceRoot != update.WorkspaceRoot || binding.ResultReplay.ThreadID != update.TargetThreadID || binding.Workspaces[binding.ActiveWorkspace].ThreadID != update.TargetThreadID || changed {
		binding.ResultReplay = codexResultReplaySelection{ID: uuid.NewString(), WorkspaceRoot: update.WorkspaceRoot, ThreadID: update.TargetThreadID}
		changed = true
	}
	if update.FollowerTurnPending {
		binding.ResultReplay.ObservedTurnID = update.FollowerTurnID
	}
	binding.ActiveWorkspace = update.WorkspaceRoot
	for root, session := range binding.Workspaces {
		if root == update.WorkspaceRoot || strings.TrimSpace(session.ThreadID) != update.TargetThreadID {
			continue
		}
		session.ThreadID, session.PendingNewThread, session.PendingFirstTurn = "", false, false
		session.FirstTurnRecoveryThreadID = ""
		session.FirstTurnRecoveryReservationID = ""
		session.UpdatedAt = now.Format(time.RFC3339)
		binding.Workspaces[root], changed = session, true
	}
	target := binding.Workspaces[update.WorkspaceRoot]
	if strings.TrimSpace(target.ThreadID) != update.TargetThreadID || target.PendingNewThread || codexWorkspaceReleaseIntent(target) {
		target.ThreadID, target.PendingNewThread = update.TargetThreadID, false
		target.PendingFirstTurn = update.PendingFirstTurn
		target.FirstTurnRecoveryThreadID = ""
		target.FirstTurnRecoveryReservationID = ""
		clearCodexWorkspaceReleaseState(&target)
		target.UpdatedAt, changed = now.Format(time.RFC3339), true
		binding.Workspaces[update.WorkspaceRoot] = target
	} else if update.PendingFirstTurn && !target.PendingFirstTurn {
		target.PendingFirstTurn = true
		target.FirstTurnRecoveryThreadID = ""
		target.FirstTurnRecoveryReservationID = ""
		target.UpdatedAt, changed = now.Format(time.RFC3339), true
		binding.Workspaces[update.WorkspaceRoot] = target
	}
	if update.SetFollower {
		previousFollower := cloneCodexFrontendFollower(binding.Follower)
		preserveTurn := sameCodexFrontendFollowerIdentity(previousFollower, update.Follower)
		if !preserveTurn {
			binding.FollowRevision++
			binding.FollowTurnID = update.FollowerTurnID
			binding.FollowTurnInitialized = update.FollowerTurnInitialized
			binding.FollowTurnPending = update.FollowerTurnPending
		}
		binding.Follower = cloneCodexFrontendFollower(update.Follower)
		binding.FollowerAttachRevision++
		binding.FollowerAttachPhase = codexFollowerAttachPreparing
		binding.FollowerAttachTurnID = update.FollowerTurnID
		binding.FollowerRuntimeGeneration = 0
		if binding.Follower != nil {
			binding.Follower.WorkspaceRoot = update.WorkspaceRoot
			binding.Follower.ThreadID = update.TargetThreadID
			if preserveTurn && previousFollower != nil && previousFollower.DeliveryRoute == binding.Follower.DeliveryRoute {
				binding.Follower.UpdatedAt = previousFollower.UpdatedAt
			} else {
				binding.Follower.UpdatedAt = now.Format(time.RFC3339)
			}
		} else {
			binding.FollowerAttachPhase = ""
			binding.FollowerAttachTurnID = ""
		}
		changed = true
	}
	bindings[update.BindingKey] = binding
	return changed
}

func sortedUniqueCodexThreadIDs(threadIDs []string) []string {
	unique := make(map[string]struct{}, len(threadIDs))
	for _, threadID := range threadIDs {
		if threadID = strings.TrimSpace(threadID); threadID != "" {
			unique[threadID] = struct{}{}
		}
	}
	result := make([]string, 0, len(unique))
	for threadID := range unique {
		result = append(result, threadID)
	}
	sort.Strings(result)
	return result
}
