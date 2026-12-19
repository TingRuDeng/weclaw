package messaging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/google/uuid"
)

const (
	controlAgyRoutePrefix      = "mobile:agy:"
	controlAgyActivePoll       = 250 * time.Millisecond
	controlAgyIdlePoll         = 800 * time.Millisecond
	controlAgyListTimeout      = 5 * time.Second
	controlAgyOwnTranscriptTTL = 5 * time.Second
)

var agyNow = time.Now

// mobileAgyRouteID 为手机控制面每个 Agy 会话生成独立内存路由键，绝不与飞书持久绑定混用。
func mobileAgyRouteID(sessionID string) string {
	return controlAgyRoutePrefix + strings.TrimSpace(sessionID)
}

func (c *ControlFacade) agyControlAgent(ctx context.Context) (string, agent.Agent, error) {
	if c == nil || c.h == nil {
		return "", nil, ErrControlAgyUnavailable
	}
	name, _, ok := c.h.configuredAgyAgentMeta()
	if !ok {
		return "", nil, ErrControlAgyUnavailable
	}
	ag := c.h.AgentByName(name)
	if ag == nil {
		startCtx, cancel := context.WithTimeout(normalizeContext(ctx), controlCodexStateReadTimeout)
		defer cancel()
		started, err := c.h.EnsureAgentStarted(startCtx, name)
		if err != nil || started == nil {
			return name, nil, ErrControlAgyUnavailable
		}
		ag = started
	}
	if !isAgyACPAgent(name, ag) {
		return name, nil, ErrControlAgyUnavailable
	}
	return name, ag, nil
}

func (c *ControlFacade) agyInbox(ctx context.Context) ([]InboxItem, SourceHealth) {
	unavailable := SourceHealth{Status: ControlStateUnavailable, Available: false, ErrorCode: "agy_unavailable"}
	name, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return nil, unavailable
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return nil, unavailable
	}
	listCtx, cancel := context.WithTimeout(normalizeContext(ctx), controlAgyListTimeout)
	sessions, err := sessionAgent.ListAgySessions(listCtx)
	cancel()
	if err != nil {
		return nil, unavailable
	}
	registry := c.h.workspaceRegistrySnapshot(name)
	items := make([]InboxItem, 0, len(sessions))
	for _, entry := range sessions {
		id := strings.TrimSpace(entry.ID)
		if id == "" || registry.IsSessionHidden(id) {
			continue
		}
		workspace := strings.TrimSpace(entry.LocalCwd)
		if workspace == "" {
			continue
		}
		if workspacePathHidden(registry, workspace) || hasHiddenWorkspacePath(workspace) {
			continue
		}
		state := ControlStateIdle
		attention := ControlAttentionNone
		title := firstNonBlank(entry.Title, id)
		if existing := c.existingSession(controlSessionKey{Kind: ControlKindAgy, ID: id}); existing != nil {
			existing.mu.Lock()
			snapshot := existing.snapshot
			existing.mu.Unlock()
			if snapshot.State != "" {
				state = snapshot.State
			}
			if snapshot.Attention != "" {
				attention = snapshot.Attention
			}
			if strings.TrimSpace(entry.Title) == "" && strings.TrimSpace(snapshot.Title) != "" {
				title = snapshot.Title
			}
			if strings.TrimSpace(snapshot.Workspace) != "" {
				workspace = snapshot.Workspace
			}
		}
		items = append(items, InboxItem{
			Kind: ControlKindAgy, ID: id, Title: title, Workspace: workspace,
			State: state, Attention: attention, UpdatedAt: entry.UpdatedAt,
		})
	}
	return items, SourceHealth{Status: "ok", Available: true}
}

func (c *ControlFacade) workspaceRegistrySnapshotForAgy(ctx context.Context, name string, ag agent.Agent) ([]AgyWorkspaceCandidate, error) {
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return nil, ErrControlAgyUnavailable
	}
	listCtx, cancel := context.WithTimeout(normalizeContext(ctx), controlAgyListTimeout)
	sessions, err := sessionAgent.ListAgySessions(listCtx)
	cancel()
	if err != nil {
		return nil, ErrControlAgyUnavailable
	}
	registry := c.h.workspaceRegistrySnapshot(name)
	seen := make(map[string]bool)
	result := make([]AgyWorkspaceCandidate, 0)
	add := func(raw string, source string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		canonical, err := canonicalizePath(raw, false)
		if err != nil {
			return
		}
		info, err := os.Stat(canonical)
		if err != nil || !info.IsDir() {
			return
		}
		if workspacePathHidden(registry, canonical) || hasHiddenWorkspacePath(canonical) {
			return
		}
		if seen[canonical] {
			return
		}
		seen[canonical] = true
		result = append(result, AgyWorkspaceCandidate{
			Path: canonical, Name: filepath.Base(canonical), Source: source,
		})
	}
	for _, entry := range sessions {
		if registry.IsSessionHidden(entry.ID) {
			continue
		}
		if strings.TrimSpace(entry.LocalCwd) == "" ||
			workspacePathHidden(registry, entry.LocalCwd) ||
			hasHiddenWorkspacePath(entry.LocalCwd) {
			continue
		}
		add(entry.LocalCwd, "session")
	}
	for _, entry := range registry.Registered {
		if registry.IsHidden(entry.Root) || workspacePathHidden(registry, entry.Root) {
			continue
		}
		add(entry.Root, "workspace")
	}
	c.h.mu.RLock()
	defaultCwd := strings.TrimSpace(c.h.agentWorkDirs[name])
	c.h.mu.RUnlock()
	add(defaultCwd, "default")
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, nil
}

// ListAgyWorkspaces 汇总服务端已知非隐藏项目目录，供手机端选择新建会话工作空间。
func (c *ControlFacade) ListAgyWorkspaces(ctx context.Context) ([]AgyWorkspaceCandidate, error) {
	name, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return nil, err
	}
	return c.workspaceRegistrySnapshotForAgy(ctx, name, ag)
}

// CreateAgySession 仅允许在服务端已知非隐藏目录或其规范化子目录中新建 Agy 会话。
func (c *ControlFacade) CreateAgySession(ctx context.Context, workspace string) (SessionSnapshot, error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return SessionSnapshot{}, ErrControlInvalidRequest
	}
	name, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return SessionSnapshot{}, err
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return SessionSnapshot{}, ErrControlAgyUnavailable
	}
	resolved, err := resolveCwdPath(workspace)
	if err != nil {
		return SessionSnapshot{}, ErrControlWorkspaceForbidden
	}
	registry := c.h.workspaceRegistrySnapshot(name)
	if workspacePathHidden(registry, resolved) || hasHiddenWorkspacePath(resolved) {
		return SessionSnapshot{}, ErrControlWorkspaceForbidden
	}
	allowed, err := c.workspaceRegistrySnapshotForAgy(ctx, name, ag)
	if err != nil {
		return SessionSnapshot{}, err
	}
	permitted := false
	for _, candidate := range allowed {
		if pathWithinWorkspaceRoot(resolved, candidate.Path) {
			permitted = true
			break
		}
	}
	if !permitted {
		return SessionSnapshot{}, ErrControlWorkspaceForbidden
	}

	pendingRoute := mobileAgyRouteID("new-" + uuid.NewString())
	sessionID, err := sessionAgent.NewAgySession(ctx, pendingRoute, resolved)
	if err != nil {
		return SessionSnapshot{}, mapAgyLoadError(err)
	}
	sessionAgent.ClearAgySession(pendingRoute)
	route := mobileAgyRouteID(sessionID)
	if err := sessionAgent.UseAgySession(ctx, route, sessionID); err != nil {
		restored := false
		if restore, ok := ag.(agent.AgyACPSessionRestoreAgent); ok {
			if restoreErr := restore.RestoreAgySessionBinding(route, sessionID, resolved); restoreErr == nil {
				restored = true
			}
		}
		if !restored {
			return SessionSnapshot{}, mapAgyLoadError(err)
		}
	}
	c.h.bindConversationCwd(ag, route, resolved)
	title := filepath.Base(resolved)
	listCtx, cancel := context.WithTimeout(normalizeContext(ctx), controlAgyListTimeout)
	if sessions, listErr := sessionAgent.ListAgySessions(listCtx); listErr == nil {
		for _, entry := range sessions {
			if entry.ID == sessionID && strings.TrimSpace(entry.Title) != "" {
				title = entry.Title
				break
			}
		}
	}
	cancel()

	session := c.session(controlSessionKey{Kind: ControlKindAgy, ID: sessionID})
	appDataDir := strings.TrimSpace(antigravity.DefaultCLIAppDataDir())
	if appDataDir == "" {
		return SessionSnapshot{}, ErrControlAgyUnavailable
	}
	path, err := antigravity.TranscriptPath(appDataDir, sessionID)
	if err != nil {
		return SessionSnapshot{}, ErrControlAgyUnavailable
	}
	observer := antigravity.NewTranscriptObserver(path)
	baseline, err := observer.Baseline()
	if err != nil {
		return SessionSnapshot{}, ErrControlAgyUnavailable
	}
	snapshot := agySnapshotFromBaseline(sessionID, title, resolved, baseline)
	externalActive := agyTranscriptTurnActive(baseline.TurnActive, baseline.ActiveTasks)
	session.mu.Lock()
	session.setSnapshotLocked(snapshot)
	session.agyVisible = true
	session.agyObserver = observer
	session.agyPath = path
	session.agyWorkspace = resolved
	session.agyAgentName = name
	session.agyBaselineReady = true
	session.agyCursorFileID = baseline.FileID
	session.agyCursorOffset = baseline.Offset
	session.agyACPFrontierFileID = baseline.FileID
	session.agyACPFrontierOffset = baseline.Offset
	session.agyACPBound = true
	session.agyExternalRunning = externalActive
	session.agyExternalProgress = append([]string(nil), snapshot.Progress...)
	current := cloneControlSessionSnapshot(session.snapshot)
	session.mu.Unlock()
	return current, nil
}

// ensureAgyVisible 只校验会话目录与隐藏过滤并初始化 transcript 读模型，绝不触发
// UseAgySession* 或 session/load。
func (c *ControlFacade) ensureAgyVisible(ctx context.Context, session *controlSession) error {
	if c == nil || c.h == nil || session == nil {
		return ErrControlSessionNotFound
	}
	session.mu.Lock()
	visible := session.agyVisible && session.agyObserver != nil
	session.mu.Unlock()
	if visible {
		return nil
	}
	session.agyInitMu.Lock()
	defer session.agyInitMu.Unlock()
	session.mu.Lock()
	visible = session.agyVisible && session.agyObserver != nil
	session.mu.Unlock()
	if visible {
		return nil
	}
	name, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return err
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return ErrControlAgyUnavailable
	}
	id := strings.TrimSpace(session.key.ID)
	listCtx, cancel := context.WithTimeout(normalizeContext(ctx), controlAgyListTimeout)
	sessions, err := sessionAgent.ListAgySessions(listCtx)
	cancel()
	if err != nil {
		return ErrControlAgyUnavailable
	}
	var selected agent.ACPSessionEntry
	found := false
	for _, entry := range sessions {
		if entry.ID == id {
			selected = entry
			found = true
			break
		}
	}
	if !found {
		return ErrControlSessionNotFound
	}
	registry := c.h.workspaceRegistrySnapshot(name)
	if registry.IsSessionHidden(id) || workspacePathHidden(registry, selected.LocalCwd) ||
		hasHiddenWorkspacePath(selected.LocalCwd) {
		return ErrControlSessionNotFound
	}
	appDataDir := strings.TrimSpace(antigravity.DefaultCLIAppDataDir())
	if appDataDir == "" {
		return ErrControlAgyUnavailable
	}
	path, err := antigravity.TranscriptPath(appDataDir, id)
	if err != nil {
		return ErrControlSessionNotFound
	}
	observer := antigravity.NewTranscriptObserver(path)
	session.mu.Lock()
	snapshot := session.snapshot
	snapshot.Kind = ControlKindAgy
	snapshot.ID = id
	snapshot.Title = firstNonBlank(selected.Title, snapshot.Title, id)
	snapshot.Workspace = selected.LocalCwd
	session.setSnapshotLocked(snapshot)
	session.agyObserver = observer
	session.agyPath = path
	session.agyWorkspace = selected.LocalCwd
	session.agyAgentName = name
	session.agyVisible = true
	session.mu.Unlock()
	return nil
}

func (c *ControlFacade) syncAgyTranscript(session *controlSession) error {
	if session == nil {
		return ErrControlSessionNotFound
	}
	session.agySyncMu.Lock()
	defer session.agySyncMu.Unlock()
	return c.syncAgyTranscriptLocked(session)
}

func (c *ControlFacade) syncAgyTranscriptLocked(session *controlSession) error {
	session.mu.Lock()
	observer := session.agyObserver
	baselineReady := session.agyBaselineReady
	fileID := session.agyCursorFileID
	offset := session.agyCursorOffset
	session.mu.Unlock()
	if observer == nil {
		return ErrControlAgyUnavailable
	}
	if !baselineReady {
		baseline, err := observer.Baseline()
		if err != nil {
			return err
		}
		c.applyAgyBaseline(session, baseline, false)
		return nil
	}
	result, err := observer.Observe(fileID, offset)
	if err != nil {
		return err
	}
	if result.Discontinuous {
		baseline, err := observer.Baseline()
		if err != nil {
			return err
		}
		c.applyAgyBaseline(session, baseline, true)
		return nil
	}
	c.applyAgyObserve(session, result)
	return nil
}

func (c *ControlFacade) applyAgyBaseline(
	session *controlSession,
	baseline antigravity.Baseline,
	broadcast bool,
) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.agyCursorFileID = baseline.FileID
	session.agyCursorOffset = baseline.Offset
	session.agyBaselineReady = true
	session.agyExternalRunning = agyTranscriptTurnActive(baseline.TurnActive, baseline.ActiveTasks)
	session.agyExternalProgress = nil
	session.agyExternalReply = ""
	session.agyExternalError = ""
	clearAgyOwnTranscriptPending(session)
	if session.agyActive {
		if broadcast {
			session.broadcastLocked("snapshot", cloneControlSessionSnapshot(session.snapshot))
			session.broadcastLocked("sync.degraded", map[string]any{"code": "transcript_reset"})
		}
		return
	}
	snapshot := agySnapshotFromBaseline(
		session.key.ID, session.snapshot.Title, session.snapshot.Workspace, baseline,
	)
	snapshot.Interactions = session.interactionSnapshotsLocked()
	if len(snapshot.Interactions) > 0 {
		snapshot.Respondable = snapshot.Capabilities.Respond
	}
	session.agyExternalProgress = append([]string(nil), snapshot.Progress...)
	session.setSnapshotLocked(snapshot)
	if broadcast {
		session.broadcastLocked("snapshot", cloneControlSessionSnapshot(session.snapshot))
		session.broadcastLocked("sync.degraded", map[string]any{"code": "transcript_reset"})
	}
}

func (c *ControlFacade) applyAgyObserve(session *controlSession, result antigravity.ObserveResult) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if result.NextFileID != "" {
		session.agyCursorFileID = result.NextFileID
	}
	session.agyCursorOffset = result.NextOffset

	if session.agyActive {
		for _, event := range result.Events {
			switch event.Kind {
			case antigravity.EventTurnInput:
				session.agyActiveUserTranscript = agyTranscriptMessageID(event.Offset)
				session.agyActiveUserOffset = event.Offset
			case antigravity.EventReply:
				session.agyActiveReplyTranscript = agyTranscriptMessageID(event.Offset)
				session.agyActiveReplyText = strings.TrimSpace(event.Text)
			}
		}
		session.agyActiveTranscriptOpen = agyTranscriptTurnActive(result.TurnActive, result.ActiveTasks)
		return
	}

	runningNow := session.agyExternalRunning
	progress := append([]string(nil), session.agyExternalProgress...)
	snapshot := session.snapshot
	processedExternal := false
	suppressedOwn := false
	if session.agyOwnTranscriptPending && !agyNow().Before(session.agyOwnTranscriptDeadline) {
		clearAgyOwnTranscriptPending(session)
	}
	for _, event := range result.Events {
		if session.agyOwnTranscriptPending {
			if event.Kind == antigravity.EventTurnInput {
				if session.agyOwnTranscriptOffset < 0 &&
					strings.TrimSpace(event.Text) == strings.TrimSpace(session.agyOwnTranscriptText) {
					session.agyOwnTranscriptOffset = event.Offset
					reconcileSuppressedAgyTranscriptMessage(
						session, "user", strings.TrimSpace(session.agyOwnTranscriptText), event.Offset,
					)
					suppressedOwn = true
					continue
				}
				if session.agyOwnTranscriptOffset >= 0 && event.Offset == session.agyOwnTranscriptOffset {
					suppressedOwn = true
					continue
				}
				clearAgyOwnTranscriptPending(session)
			} else {
				if event.Kind == antigravity.EventReply {
					if strings.TrimSpace(event.Text) != strings.TrimSpace(session.agyOwnTranscriptReply) {
						clearAgyOwnTranscriptPending(session)
					} else {
						reconcileSuppressedAgyTranscriptMessage(
							session, "assistant", strings.TrimSpace(event.Text), event.Offset,
						)
						clearAgyOwnTranscriptPending(session)
						suppressedOwn = true
						continue
					}
				} else if event.Kind == antigravity.EventError {
					clearAgyOwnTranscriptPending(session)
				} else {
					suppressedOwn = true
					continue
				}
			}
		}
		processedExternal = true
		switch event.Kind {
		case antigravity.EventTurnInput:
			runningNow = true
			progress = nil
			session.agyExternalProgress = nil
			session.agyExternalReply = ""
			session.agyExternalError = ""
			snapshot.Messages = appendSessionMessage(snapshot.Messages, SessionMessage{
				ID: agyTranscriptMessageID(event.Offset), Role: "user", Text: event.Text,
			})
			applyAgyExternalRunning(&snapshot)
			snapshot.AwaitDesktop = false
			snapshot.Attention = ControlAttentionNone
			snapshot.Progress = nil
			session.setSnapshotLocked(snapshot)
			session.broadcastLocked("turn.started", map[string]any{
				"offset": event.Offset, "fromFeishu": event.FromFeishu, "text": event.Text,
			})
		case antigravity.EventProgress:
			runningNow = true
			session.agyExternalError = ""
			if text := strings.TrimSpace(event.Text); text != "" {
				progress = appendAntigravityProgress(progress, text)
				session.agyExternalProgress = append([]string(nil), progress...)
				snapshot.Progress = append([]string(nil), progress...)
				applyAgyExternalRunning(&snapshot)
				session.setSnapshotLocked(snapshot)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), progress...),
				})
			}
		case antigravity.EventFocus:
			runningNow = true
			if focus := strings.TrimSpace(event.Focus); focus != "" {
				text := "聚焦：" + focus
				progress = appendAntigravityProgress(progress, text)
				session.agyExternalProgress = append([]string(nil), progress...)
				snapshot.Progress = append([]string(nil), progress...)
				applyAgyExternalRunning(&snapshot)
				session.setSnapshotLocked(snapshot)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), progress...),
				})
			}
		case antigravity.EventAwaitDesktop:
			runningNow = true
			text := "等待桌面端回答"
			progress = appendAntigravityProgress(progress, text)
			session.agyExternalProgress = append([]string(nil), progress...)
			snapshot.Progress = append([]string(nil), progress...)
			applyAgyExternalRunning(&snapshot)
			snapshot.AwaitDesktop = true
			snapshot.Attention = ControlAttentionDesktop
			session.setSnapshotLocked(snapshot)
			session.broadcastLocked("turn.progress", map[string]any{
				"text": text, "progress": append([]string(nil), progress...), "awaitDesktop": true,
			})
		case antigravity.EventTool:
			runningNow = true
			text := antigravityToolProgressText(event.Tool)
			if text != "" && (len(progress) == 0 || progress[len(progress)-1] != text) {
				progress = appendAntigravityProgress(progress, text)
				session.agyExternalProgress = append([]string(nil), progress...)
				snapshot.Progress = append([]string(nil), progress...)
				applyAgyExternalRunning(&snapshot)
				session.setSnapshotLocked(snapshot)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), progress...),
				})
			}
		case antigravity.EventError:
			runningNow = true
			session.agyExternalError = strings.TrimSpace(event.Text)
			if text := humanizeAntigravityMobileError(event.Text, false); text != "" {
				progress = appendAntigravityErrorProgress(progress, text)
				session.agyExternalProgress = append([]string(nil), progress...)
				snapshot.Progress = append([]string(nil), progress...)
				applyAgyExternalRunning(&snapshot)
				session.setSnapshotLocked(snapshot)
				session.broadcastLocked("turn.progress", map[string]any{
					"text": text, "progress": append([]string(nil), progress...), "error": true,
				})
			}
		case antigravity.EventReply:
			runningNow = false
			reply := strings.TrimSpace(event.Text)
			if reply != "" {
				session.agyExternalReply = reply
				snapshot.LatestReply = reply
				snapshot.Messages = appendSessionMessage(snapshot.Messages, SessionMessage{
					ID: agyTranscriptMessageID(event.Offset), Role: "assistant", Text: reply,
				})
			}
			applyAgyExternalIdle(&snapshot)
			progress = nil
			session.agyExternalProgress = nil
			session.agyExternalReply = ""
			session.agyExternalError = ""
			session.setSnapshotLocked(snapshot)
			if reply != "" {
				session.broadcastLocked("turn.reply", map[string]any{
					"text": reply, "offset": event.Offset,
				})
			}
			session.broadcastLocked("turn.terminal", map[string]any{
				"state": ControlStateIdle, "reply": reply, "cancelled": false,
			})
		}
	}
	active := agyTranscriptTurnActive(result.TurnActive, result.ActiveTasks)
	if session.agyOwnTranscriptPending && suppressedOwn && !active {
		clearAgyOwnTranscriptPending(session)
	}
	if session.agyOwnTranscriptPending {
		if suppressedOwn && !processedExternal {
			session.agyACPFrontierFileID = session.agyCursorFileID
			session.agyACPFrontierOffset = session.agyCursorOffset
		}
		session.agyExternalRunning = false
		return
	}
	if suppressedOwn && !processedExternal {
		session.agyACPFrontierFileID = session.agyCursorFileID
		session.agyACPFrontierOffset = session.agyCursorOffset
	}
	if active {
		runningNow = true
		applyAgyExternalRunning(&snapshot)
		if len(progress) > 0 {
			snapshot.Progress = append([]string(nil), progress...)
		}
		session.agyExternalProgress = append([]string(nil), progress...)
		session.setSnapshotLocked(snapshot)
	} else if runningNow {
		runningNow = false
		reply := session.agyExternalReply
		errorText := session.agyExternalError
		session.agyExternalReply = ""
		session.agyExternalError = ""
		session.agyExternalProgress = nil
		applyAgyExternalIdle(&snapshot)
		if errorText != "" {
			snapshot.State = ControlStateFailed
		}
		session.setSnapshotLocked(snapshot)
		data := map[string]any{
			"state": ControlStateIdle, "reply": reply, "cancelled": false,
		}
		if errorText != "" {
			data["state"] = ControlStateFailed
			data["error"] = errorText
		}
		session.broadcastLocked("turn.terminal", data)
	}
	session.agyExternalRunning = runningNow
}

func applyAgyExternalRunning(snapshot *SessionSnapshot) {
	snapshot.State = ControlStateRunning
	snapshot.ActiveTurnID = ""
	snapshot.Capabilities = Capabilities{}
	snapshot.Respondable = false
}

func applyAgyExternalIdle(snapshot *SessionSnapshot) {
	snapshot.State = ControlStateIdle
	snapshot.ActiveTurnID = ""
	snapshot.Capabilities = FullMobileCapabilities()
	snapshot.Respondable = true
	snapshot.Attention = ControlAttentionNone
	snapshot.Progress = nil
}

func (c *ControlFacade) refreshAgySnapshot(ctx context.Context, session *controlSession) (SessionSnapshot, error) {
	if err := c.ensureAgyVisible(ctx, session); err != nil {
		return SessionSnapshot{}, err
	}
	if err := c.syncAgyTranscript(session); err != nil {
		return SessionSnapshot{}, ErrControlAgyUnavailable
	}
	session.mu.Lock()
	snapshot := cloneControlSessionSnapshot(session.snapshot)
	snapshot.Interactions = session.interactionSnapshotsLocked()
	if snapshot.Attention == "" {
		snapshot.Attention = ControlAttentionNone
	}
	if snapshot.State == "" {
		snapshot.State = ControlStateIdle
	}
	session.mu.Unlock()
	return snapshot, nil
}

// ensureAgyControlReady 是写模型懒接管屏障：先同步 transcript 判活，再按需首次
// UseAgySession 或刷新已加载过的 runtime，并在刷新后复核外部是否再次推进。
func (c *ControlFacade) ensureAgyControlReady(ctx context.Context, session *controlSession) error {
	if c == nil || c.h == nil || session == nil {
		return ErrControlSessionNotFound
	}
	if err := c.ensureAgyVisible(ctx, session); err != nil {
		return err
	}
	if !session.agyLoadMu.TryLock() {
		return ErrConversationBusy
	}
	defer session.agyLoadMu.Unlock()
	_, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return err
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return ErrControlAgyUnavailable
	}
	id := strings.TrimSpace(session.key.ID)
	route := mobileAgyRouteID(id)
	if err := c.syncAgyTranscript(session); err != nil {
		return ErrControlAgyUnavailable
	}
	session.mu.Lock()
	active := session.agyActive
	external := session.agyExternalRunning
	workspace := strings.TrimSpace(session.agyWorkspace)
	preFileID := session.agyCursorFileID
	preOffset := session.agyCursorOffset
	frontierFileID := session.agyACPFrontierFileID
	frontierOffset := session.agyACPFrontierOffset
	bound := session.agyACPBound
	session.mu.Unlock()
	if active || external {
		return ErrConversationBusy
	}
	if workspace == "" {
		return ErrControlAgyUnavailable
	}
	refreshAgent, hasRefresh := ag.(agent.AgyACPSessionRefreshAgent)
	loaded := bound
	if hasRefresh {
		loaded = refreshAgent.IsAgySessionLoadedInRuntime(id)
	}
	advanced := preFileID != frontierFileID || preOffset > frontierOffset

	switch {
	case !loaded:
		if err := sessionAgent.UseAgySession(ctx, route, id); err != nil {
			return mapAgyLoadError(err)
		}
		c.h.bindConversationCwd(ag, route, workspace)
		if err := c.syncAgyTranscript(session); err != nil {
			return ErrControlAgyUnavailable
		}
		session.mu.Lock()
		busy := session.agyActive || session.agyExternalRunning
		postFileID := session.agyCursorFileID
		postOffset := session.agyCursorOffset
		advancedDuring := postFileID != preFileID || postOffset > preOffset
		if !busy && !advancedDuring {
			session.agyACPFrontierFileID = postFileID
			session.agyACPFrontierOffset = postOffset
			session.agyACPBound = true
		}
		session.mu.Unlock()
		if busy || advancedDuring {
			return ErrConversationBusy
		}
		return nil
	case advanced:
		if !hasRefresh {
			return ErrConversationBusy
		}
		if err := refreshAgent.RefreshAgySession(ctx, route, id); err != nil {
			session.mu.Lock()
			session.agyACPBound = false
			session.mu.Unlock()
			return mapAgyLoadError(err)
		}
		c.h.bindConversationCwd(ag, route, workspace)
		if err := c.syncAgyTranscript(session); err != nil {
			return ErrControlAgyUnavailable
		}
		session.mu.Lock()
		busy := session.agyActive || session.agyExternalRunning
		postFileID := session.agyCursorFileID
		postOffset := session.agyCursorOffset
		advancedDuring := postFileID != preFileID || postOffset > preOffset
		if !busy && !advancedDuring {
			session.agyACPFrontierFileID = postFileID
			session.agyACPFrontierOffset = postOffset
			session.agyACPBound = true
		}
		session.mu.Unlock()
		if busy || advancedDuring {
			return ErrConversationBusy
		}
		return nil
	default:
		boundID, routeBound := sessionAgent.CurrentAgySession(route)
		if !routeBound || boundID != id {
			if err := sessionAgent.UseAgySession(ctx, route, id); err != nil {
				return mapAgyLoadError(err)
			}
			c.h.bindConversationCwd(ag, route, workspace)
		}
		session.mu.Lock()
		session.agyACPFrontierFileID = preFileID
		session.agyACPFrontierOffset = preOffset
		session.agyACPBound = true
		session.mu.Unlock()
		return nil
	}
}

func (c *ControlFacade) runAgyObserver(session *controlSession) {
	for {
		if c.ctx.Err() != nil {
			return
		}
		session.mu.Lock()
		observe := session.shouldObserveLocked()
		hasObserver := session.agyObserver != nil
		session.mu.Unlock()
		if !observe {
			return
		}
		if !hasObserver {
			initCtx, cancel := context.WithTimeout(c.ctx, controlAgyListTimeout)
			err := c.ensureAgyVisible(initCtx, session)
			cancel()
			if err != nil {
				session.publish("sync.degraded", map[string]any{"code": "agy_unavailable"})
				if !waitControlObserver(c, session, controlAgyIdlePoll) {
					return
				}
				continue
			}
		}
		if err := c.syncAgyTranscript(session); err != nil {
			if c.ctx.Err() != nil {
				return
			}
			session.publish("sync.degraded", map[string]any{"code": "agy_unavailable"})
			if !waitControlObserver(c, session, controlAgyIdlePoll) {
				return
			}
			continue
		}
		session.mu.Lock()
		active := session.agyActive || session.agyExternalRunning
		session.mu.Unlock()
		poll := controlAgyIdlePoll
		if active {
			poll = controlAgyActivePoll
		}
		if !waitControlObserver(c, session, poll) {
			return
		}
	}
}

// SendAgyMessage 受理手机端 Agy 消息并立即拉起独立后台 turn，HTTP 断开不会取消执行。
func (c *ControlFacade) SendAgyMessage(ctx context.Context, id string, text string, clientMessageID string) (SendResult, error) {
	return c.sendAgyMessage(ctx, id, text, clientMessageID)
}

func (c *ControlFacade) sendAgyMessage(ctx context.Context, id string, text string, clientMessageID string) (SendResult, error) {
	if c == nil || c.h == nil {
		return SendResult{}, ErrControlSessionNotFound
	}
	id = strings.TrimSpace(id)
	text = strings.TrimSpace(text)
	if id == "" || text == "" {
		return SendResult{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindAgy, ID: id})
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}
	if c.h.tasksDraining() {
		return SendResult{}, ErrControlRuntimeDraining
	}
	if err := c.ensureAgyControlReady(ctx, session); err != nil {
		return SendResult{}, err
	}
	session.mu.Lock()
	active := session.agyActive || session.agyExternalRunning
	workspace := strings.TrimSpace(session.agyWorkspace)
	agentName := strings.TrimSpace(session.agyAgentName)
	session.mu.Unlock()
	if active {
		return SendResult{}, ErrConversationBusy
	}
	unlockExecution, ok := c.h.tryLockAgentExecution(agySessionExecutionKey(id))
	if !ok {
		return SendResult{}, ErrConversationBusy
	}
	releaseExecution := true
	defer func() {
		if releaseExecution {
			unlockExecution()
		}
	}()
	if result, err, ok := session.lookupDedupe(clientMessageID); ok {
		return result, err
	}
	session.mu.Lock()
	if session.agyActive || session.agyExternalRunning {
		session.mu.Unlock()
		return SendResult{}, ErrConversationBusy
	}
	workspace = firstNonBlank(strings.TrimSpace(session.agyWorkspace), workspace)
	agentName = firstNonBlank(strings.TrimSpace(session.agyAgentName), agentName)
	session.mu.Unlock()
	if workspace == "" || agentName == "" {
		return SendResult{}, ErrControlAgyUnavailable
	}
	meta := activeTaskMeta{
		owner: "mobile", routeUserID: "mobile", agentName: agentName,
		message: text, sessionID: id, workspaceRoot: workspace,
	}
	mobileTask, taskCtx, err := c.beginMobileTask(ctx, "mobile:agy:"+id+"\x00"+uuid.NewString(), meta)
	if err != nil {
		return SendResult{}, err
	}
	taskHandedOff := false
	defer func() {
		if !taskHandedOff {
			mobileTask.finish()
		}
	}()

	turnID := "agy-turn-" + uuid.NewString()
	result := SendResult{
		Accepted: true, Action: "send", TurnID: turnID,
		ClientMessageID: strings.TrimSpace(clientMessageID),
	}
	turnCtx, cancelTurn := context.WithCancel(taskCtx)
	userMessageID := "agy-user:" + uuid.NewString()
	session.mu.Lock()
	if session.agyActive || session.agyExternalRunning {
		session.mu.Unlock()
		cancelTurn()
		mobileTask.finish()
		return SendResult{}, ErrConversationBusy
	}
	if key := strings.TrimSpace(clientMessageID); key != "" {
		if record, exists := session.dedupe[key]; exists {
			duplicate := record.Result
			if record.Err == nil {
				duplicate.Duplicate = true
			}
			err := record.Err
			session.mu.Unlock()
			cancelTurn()
			mobileTask.finish()
			return duplicate, err
		}
	}
	session.agyActive = true
	session.agyCancelling = false
	session.agyTurnCancel = cancelTurn
	session.agyTurnID = turnID
	session.agyTurnText = text
	session.agyActiveUserTranscript = ""
	session.agyActiveUserOffset = 0
	session.agyActiveReplyTranscript = ""
	session.agyActiveReplyText = ""
	session.agyActiveTranscriptOpen = false
	clearAgyOwnTranscriptPending(session)
	snapshot := session.snapshot
	snapshot.State = ControlStateRunning
	snapshot.Attention = ControlAttentionNone
	snapshot.AwaitDesktop = false
	snapshot.Capabilities = FullMobileCapabilities()
	snapshot.Respondable = true
	snapshot.ActiveTurnID = turnID
	snapshot.Messages = appendSessionMessage(snapshot.Messages, SessionMessage{
		ID: userMessageID, Role: "user", Text: text, TurnID: turnID,
	})
	snapshot.Progress = nil
	session.setSnapshotLocked(snapshot)
	session.recordDedupeLocked(clientMessageID, result)
	session.broadcastLocked("turn.started", map[string]any{
		"turnId": turnID, "sessionId": id, "text": text,
	})
	startObserver := !session.observerRunning
	if startObserver {
		session.observerRunning = true
		session.observerDone = make(chan struct{})
	}
	session.mu.Unlock()
	if startObserver {
		go session.runObserver()
	}
	taskHandedOff = true
	releaseExecution = false
	go c.runAgyTurn(turnCtx, cancelTurn, session, mobileTask, unlockExecution, id, turnID, text)
	return result, nil
}

func (c *ControlFacade) runAgyTurn(
	turnCtx context.Context,
	cancelTurn context.CancelFunc,
	session *controlSession,
	mobileTask *controlMobileTask,
	unlockExecution func(),
	id string,
	turnID string,
	text string,
) {
	defer func() {
		cancelTurn()
		mobileTask.finish()
		unlockExecution()
	}()
	_, ag, agentErr := c.agyControlAgent(c.ctx)
	var reply string
	var runErr error
	if agentErr != nil {
		runErr = agentErr
	} else {
		handlerCtx := agent.ContextWithApprovalHandler(turnCtx, c.agyApprovalHandler(session, turnCtx))
		route := mobileAgyRouteID(id)
		if structured, ok := ag.(agent.StructuredProgressAgent); ok {
			reply, runErr = structured.ChatWithProgressEvents(handlerCtx, route, text, func(event agent.ProgressEvent) {
				c.recordAgyProgress(session, event)
			})
		} else if progressive, ok := ag.(interface {
			ChatWithProgress(context.Context, string, string, func(string)) (string, error)
		}); ok {
			reply, runErr = progressive.ChatWithProgress(handlerCtx, route, text, func(delta string) {
				c.recordAgyProgressText(session, delta)
			})
		} else {
			reply, runErr = ag.Chat(handlerCtx, route, text)
		}
	}
	c.finishAgyTurn(session, turnID, strings.TrimSpace(reply), runErr, turnCtx)
}

func (c *ControlFacade) recordAgyProgress(session *controlSession, event agent.ProgressEvent) {
	c.recordAgyProgressText(session, event.DisplayText())
}

func (c *ControlFacade) recordAgyProgressText(session *controlSession, text string) {
	text = strings.TrimSpace(text)
	if text == "" || session == nil {
		return
	}
	session.mu.Lock()
	if !session.agyActive {
		session.mu.Unlock()
		return
	}
	snapshot := session.snapshot
	snapshot.Progress = appendControlProgress(snapshot.Progress, text)
	session.setSnapshotLocked(snapshot)
	session.broadcastLocked("turn.progress", map[string]any{
		"text": text, "progress": append([]string(nil), snapshot.Progress...),
	})
	session.mu.Unlock()
}

func (c *ControlFacade) finishAgyTurn(
	session *controlSession,
	turnID string,
	reply string,
	runErr error,
	turnCtx context.Context,
) {
	session.agySyncMu.Lock()
	defer session.agySyncMu.Unlock()
	syncErr := c.syncAgyTranscriptLocked(session)
	session.mu.Lock()
	cancelled := session.agyCancelling || errors.Is(runErr, context.Canceled)
	if !cancelled && turnCtx != nil && turnCtx.Err() != nil && runErr != nil {
		cancelled = errors.Is(turnCtx.Err(), context.Canceled)
	}
	if session.agyCancelling {
		cancelled = true
	}
	reply = strings.TrimSpace(reply)
	if runErr == nil && reply == "" {
		reply = session.agyActiveReplyText
	}
	transcriptUserID := strings.TrimSpace(session.agyActiveUserTranscript)
	transcriptReplyID := strings.TrimSpace(session.agyActiveReplyTranscript)
	ownText := strings.TrimSpace(session.agyTurnText)
	if transcriptUserID != "" {
		snapshot := session.snapshot
		snapshot.Messages = reconcileAgyUserMessage(
			snapshot.Messages, turnID, session.agyTurnText, transcriptUserID,
		)
		session.setSnapshotLocked(snapshot)
	}
	snapshot := session.snapshot
	if runErr == nil && reply != "" {
		snapshot.LatestReply = reply
		if transcriptReplyID != "" {
			snapshot.Messages = reconcileAgyAssistantMessage(
				snapshot.Messages, turnID, reply, transcriptReplyID,
			)
		} else {
			snapshot.Messages = upsertAssistantSessionMessage(snapshot.Messages, turnID, reply)
		}
		session.setSnapshotLocked(snapshot)
	}
	session.resolveAllInteractionsLocked("turn_terminal")
	snapshot = session.snapshot
	snapshot.State = ControlStateFailed
	if runErr == nil || cancelled {
		snapshot.State = ControlStateIdle
	}
	snapshot.Attention = ControlAttentionNone
	snapshot.AwaitDesktop = false
	snapshot.ActiveTurnID = ""
	snapshot.Progress = nil
	snapshot.Capabilities = FullMobileCapabilities()
	snapshot.Respondable = true
	session.setSnapshotLocked(snapshot)
	if syncErr == nil {
		session.agyACPFrontierFileID = session.agyCursorFileID
		session.agyACPFrontierOffset = session.agyCursorOffset
		session.agyACPBound = true
	}
	session.agyExternalRunning = false
	session.agyExternalProgress = nil
	session.agyExternalReply = ""
	session.agyExternalError = ""
	if syncErr == nil && runErr == nil && !cancelled &&
		(transcriptUserID == "" || transcriptReplyID == "") {
		session.agyOwnTranscriptPending = true
		if transcriptUserID != "" {
			session.agyOwnTranscriptOffset = session.agyActiveUserOffset
		} else {
			session.agyOwnTranscriptOffset = -1
		}
		session.agyOwnTranscriptText = ownText
		session.agyOwnTranscriptReply = reply
		session.agyOwnTranscriptDeadline = agyNow().Add(controlAgyOwnTranscriptTTL)
	} else {
		clearAgyOwnTranscriptPending(session)
	}
	session.agyActiveUserTranscript = ""
	session.agyActiveUserOffset = 0
	session.agyActiveReplyTranscript = ""
	session.agyActiveReplyText = ""
	session.agyActiveTranscriptOpen = false
	session.agyTurnText = ""
	if syncErr != nil {
		session.broadcastLocked("sync.degraded", map[string]any{"code": "agy_unavailable"})
	}
	if runErr == nil && reply != "" {
		session.broadcastLocked("turn.reply", map[string]any{
			"turnId": turnID, "text": reply,
		})
	}
	data := map[string]any{
		"turnId": turnID, "state": snapshot.State, "cancelled": cancelled,
	}
	if runErr == nil && reply != "" {
		data["reply"] = reply
	}
	if runErr != nil && !cancelled {
		data["code"] = "agy_unavailable"
		data["error"] = runErr.Error()
	}
	session.broadcastLocked("turn.terminal", data)
	session.agyActive = false
	session.agyCancelling = false
	session.agyTurnCancel = nil
	session.agyTurnID = ""
	session.mu.Unlock()
}

func (c *ControlFacade) agyApprovalHandler(session *controlSession, turnCtx context.Context) agent.ApprovalHandler {
	return func(ctx context.Context, req agent.ApprovalRequest) (string, error) {
		id := uuid.NewString()
		options := make([]InteractionOption, 0, len(req.Options))
		allowed := make(map[string]bool, len(req.Options))
		for _, option := range req.Options {
			optionID := strings.TrimSpace(option.ID)
			if optionID == "" {
				continue
			}
			label := strings.TrimSpace(approvalChoiceLabel(option))
			if label == "" {
				label = firstNonBlank(option.Name, optionID)
			}
			kind := strings.TrimSpace(option.Kind)
			if kind == "" {
				kind = approvalOptionKind(option)
			}
			options = append(options, InteractionOption{ID: optionID, Label: label, Kind: kind})
			allowed[optionID] = true
		}
		prompt := strings.TrimSpace(approvalPrompt(req, "agy"))
		if prompt == "" {
			prompt = "Agy 请求审批"
		}
		session.mu.Lock()
		activeTurnID := session.snapshot.ActiveTurnID
		session.mu.Unlock()
		pending := &controlPendingInteraction{
			Interaction: Interaction{
				ID: id, Kind: "approval", Prompt: prompt, Options: options, TurnID: activeTurnID,
			},
			RequestID: strings.TrimSpace(req.RequestID),
			Options:   allowed,
			Response:  make(chan *controlInteractionAttempt, 1),
		}
		if err := session.registerInteraction(pending); err != nil {
			return "", err
		}
		var resolutionDone <-chan struct{}
		var resolutionErr func() error
		if req.Resolution != nil {
			resolutionDone = req.Resolution.Done()
			resolutionErr = req.Resolution.Err
		}
		for {
			select {
			case attempt := <-pending.Response:
				optionID := strings.TrimSpace(attempt.response.OptionID)
				if req.Submit != nil {
					submitErr := req.Submit(ctx, optionID)
					if submitErr != nil {
						if errors.Is(submitErr, agent.ErrCodexInteractionResolvedExternally) ||
							errors.Is(submitErr, agent.ErrCodexTurnTerminal) ||
							errors.Is(submitErr, agent.ErrApprovalResolvedExternally) ||
							errors.Is(submitErr, agent.ErrApprovalTurnTerminal) {
							session.resolveInteraction(id, "resolved_externally")
							return "", submitErr
						}
						session.failInteractionAttempt(id, attempt, ErrInteractionSubmitFailed)
						continue
					}
				}
				session.completeInteractionAttempt(id, attempt, pending.Interaction)
				return optionID, nil
			case <-resolutionDone:
				session.resolveInteraction(id, "resolved_externally")
				if resolutionErr != nil {
					if err := resolutionErr(); err != nil {
						return "", err
					}
				}
				return "", agent.ErrCodexInteractionResolvedExternally
			case <-turnCtx.Done():
				session.resolveInteraction(id, "cancelled")
				return "", turnCtx.Err()
			case <-ctx.Done():
				session.resolveInteraction(id, "cancelled")
				return "", ctx.Err()
			case <-c.ctx.Done():
				session.resolveInteraction(id, "cancelled")
				return "", c.ctx.Err()
			}
		}
	}
}

func (c *ControlFacade) respondAgyInteraction(
	ctx context.Context,
	id string,
	interactionID string,
	response InteractionResponse,
) error {
	return c.RespondSessionInteraction(ctx, ControlKindAgy, id, interactionID, response)
}

func (c *ControlFacade) interruptAgy(ctx context.Context, id string, expectedSessionID string) error {
	id = strings.TrimSpace(id)
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if id == "" {
		return ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindAgy, ID: id})
	session.mu.Lock()
	if !session.agyActive || session.agyTurnCancel == nil {
		external := session.agyExternalRunning
		session.mu.Unlock()
		if external {
			return ErrConversationBusy
		}
		return ErrTurnChanged
	}
	if expectedSessionID != "" && expectedSessionID != id && expectedSessionID != session.agyTurnID {
		session.mu.Unlock()
		return ErrTurnChanged
	}
	cancel := session.agyTurnCancel
	session.agyCancelling = true
	snapshot := session.snapshot
	snapshot.State = ControlStateCancelling
	session.setSnapshotLocked(snapshot)
	session.mu.Unlock()
	cancel()
	return nil
}

// InterruptAgy 保留 Agy 专用调用名，内部只取消当前 turn context，绝不停止 ACP 进程。
func (c *ControlFacade) InterruptAgy(ctx context.Context, id string, expectedSessionID string) error {
	return c.interruptAgy(ctx, id, expectedSessionID)
}

func (c *ControlFacade) GetAgySessionConfig(ctx context.Context, id string) (AgySessionConfigView, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return AgySessionConfigView{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindAgy, ID: id})
	if err := c.ensureAgyControlReady(ctx, session); err != nil {
		return AgySessionConfigView{}, err
	}
	return c.buildAgyConfigView(ctx, id)
}

func (c *ControlFacade) buildAgyConfigView(ctx context.Context, id string) (AgySessionConfigView, error) {
	_, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return AgySessionConfigView{}, err
	}
	control, ok := ag.(agent.AgyACPModelAgent)
	if !ok {
		return AgySessionConfigView{}, ErrControlAgyUnavailable
	}
	config, ok := control.AgySessionConfig(mobileAgyRouteID(id))
	if !ok {
		return AgySessionConfigView{}, ErrControlAgyUnavailable
	}
	models, _ := control.ListAgyModels(ctx)
	modelNames := make(map[string]agent.AgyModel, len(models))
	for _, model := range models {
		modelNames[model.ID] = model
	}
	modelOptions := agyConfigOptionViews(config.ModelOptions, config.ModelChoices, modelNames)
	effortOptions := agyConfigOptionViews(config.EffortOptions, config.EffortChoices, nil)
	modeOptions := agyConfigOptionViews(config.ModeOptions, config.ModeChoices, nil)
	if modeOptions == nil {
		modeOptions = make([]AgyConfigOptionView, 0)
	}
	return AgySessionConfigView{
		SessionID: id, Model: config.Model, ThoughtLevel: config.Effort, Mode: config.Mode,
		ModelOptions: modelOptions, ThoughtLevelOptions: effortOptions,
		EffortOptions: append([]AgyConfigOptionView(nil), effortOptions...),
		ModeOptions:   modeOptions,
	}, nil
}

func agyConfigOptionViews(
	values []string,
	choices []agent.AgyConfigChoice,
	models map[string]agent.AgyModel,
) []AgyConfigOptionView {
	choiceMap := make(map[string]agent.AgyConfigChoice, len(choices))
	for _, choice := range choices {
		if value := strings.TrimSpace(choice.Value); value != "" {
			choiceMap[value] = choice
		}
	}
	if len(values) == 0 {
		for _, choice := range choices {
			if value := strings.TrimSpace(choice.Value); value != "" {
				values = append(values, value)
			}
		}
	}
	result := make([]AgyConfigOptionView, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		label := value
		description := ""
		if choice, ok := choiceMap[value]; ok {
			if name := strings.TrimSpace(choice.Name); name != "" {
				label = name
			}
			description = strings.TrimSpace(choice.Description)
		}
		if model, ok := models[value]; ok {
			if name := strings.TrimSpace(model.Name); name != "" {
				label = name
			}
			if description == "" {
				description = strings.TrimSpace(model.Description)
			}
		}
		result = append(result, AgyConfigOptionView{
			ID: value, Value: value, Label: label, Name: label, Description: description,
		})
	}
	return result
}

func (c *ControlFacade) UpdateAgySessionConfig(ctx context.Context, id string, patch AgySessionConfigPatch) (AgySessionConfigView, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return AgySessionConfigView{}, ErrControlInvalidRequest
	}
	model := strings.TrimSpace(patch.Model)
	effort := strings.TrimSpace(firstNonBlank(patch.ThoughtLevel, patch.Effort))
	mode := strings.TrimSpace(patch.Mode)
	if model == "" && effort == "" && mode == "" {
		return AgySessionConfigView{}, ErrControlInvalidRequest
	}
	session := c.session(controlSessionKey{Kind: ControlKindAgy, ID: id})
	if err := c.ensureAgyControlReady(ctx, session); err != nil {
		return AgySessionConfigView{}, err
	}
	session.mu.Lock()
	active := session.agyActive || session.agyExternalRunning
	session.mu.Unlock()
	if active {
		return AgySessionConfigView{}, ErrConversationBusy
	}
	unlockExecution, ok := c.h.tryLockAgentExecution(agySessionExecutionKey(id))
	if !ok {
		return AgySessionConfigView{}, ErrConversationBusy
	}
	defer unlockExecution()
	session.mu.Lock()
	active = session.agyActive || session.agyExternalRunning
	session.mu.Unlock()
	if active {
		return AgySessionConfigView{}, ErrConversationBusy
	}
	_, ag, err := c.agyControlAgent(ctx)
	if err != nil {
		return AgySessionConfigView{}, err
	}
	control, ok := ag.(agent.AgyACPModelAgent)
	if !ok {
		return AgySessionConfigView{}, ErrControlAgyUnavailable
	}
	err = control.SetAgySessionConfig(ctx, agent.AgySessionConfigUpdate{
		ConversationID: mobileAgyRouteID(id), Model: model, Effort: effort, Mode: mode,
	})
	if err != nil {
		var unsupported *agent.AgySessionConfigUnsupportedError
		if errors.As(err, &unsupported) ||
			strings.Contains(err.Error(), "不能同时为空") {
			return AgySessionConfigView{}, ErrControlInvalidRequest
		}
		lower := strings.ToLower(err.Error())
		if errors.Is(err, agent.ErrAgentSessionNotBound) ||
			strings.Contains(err.Error(), "绑定已变化") ||
			strings.Contains(err.Error(), "绑定校验失败") ||
			strings.Contains(lower, "binding changed") {
			return AgySessionConfigView{}, ErrTurnChanged
		}
		return AgySessionConfigView{}, mapAgyLoadError(err)
	}
	return c.buildAgyConfigView(ctx, id)
}

func mapAgyLoadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrControlSessionNotFound) || errors.Is(err, ErrConversationBusy) ||
		errors.Is(err, ErrControlAgyUnavailable) || errors.Is(err, ErrControlInvalidRequest) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ErrConversationBusy
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case strings.Contains(lower, "active prompt"), strings.Contains(lower, "already has"),
		strings.Contains(lower, "already in use"), strings.Contains(lower, "busy"),
		strings.Contains(lower, "冲突"), strings.Contains(lower, "正在执行"):
		return ErrConversationBusy
	case strings.Contains(lower, "不存在"), strings.Contains(lower, "not found"):
		return ErrControlSessionNotFound
	default:
		return ErrControlAgyUnavailable
	}
}

func workspacePathHidden(snapshot workspaceRegistrySnapshot, path string) bool {
	canonical, err := canonicalizePath(path, false)
	if err != nil {
		canonical = filepath.Clean(strings.TrimSpace(path))
	}
	if canonical == "" {
		return false
	}
	for hidden := range snapshot.Hidden {
		resolved, err := canonicalWorkspaceRegistryPath(hidden, false)
		if err != nil {
			resolved = strings.TrimSpace(hidden)
		}
		resolved = filepath.Clean(resolved)
		if canonical == resolved || strings.HasPrefix(canonical, resolved+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func hasHiddenWorkspacePath(path string) bool {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" {
		return false
	}
	volume := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, volume)
	for _, part := range strings.Split(rest, string(os.PathSeparator)) {
		if part == "" || part == "." || part == ".." {
			continue
		}
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

func pathWithinWorkspaceRoot(path string, root string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	root = filepath.Clean(strings.TrimSpace(root))
	if path == "" || root == "" {
		return false
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if relative == "." {
		return true
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) &&
		!filepath.IsAbs(relative)
}

func agyTranscriptMessageID(offset int64) string {
	if offset < 0 {
		return ""
	}
	return "agy-transcript:" + strconv.FormatInt(offset, 10)
}

func agyTranscriptTurnActive(turnActive bool, tasks []antigravity.BackgroundTask) bool {
	return turnActive || antigravity.HasBlockingTasks(tasks)
}

func agySessionMessagesFromTranscript(messages []antigravity.TranscriptMessage) []SessionMessage {
	if len(messages) == 0 {
		return nil
	}
	result := make([]SessionMessage, 0, len(messages))
	for _, message := range messages {
		role := strings.TrimSpace(message.Role)
		text := strings.TrimSpace(message.Text)
		if role == "" || text == "" {
			continue
		}
		result = appendSessionMessage(result, SessionMessage{
			ID: agyTranscriptMessageID(message.Offset), Role: role, Text: text,
		})
	}
	return result
}

func agySnapshotFromBaseline(id string, title string, workspace string, baseline antigravity.Baseline) SessionSnapshot {
	snapshot := SessionSnapshot{
		Kind: ControlKindAgy, ID: id, Title: title, Workspace: workspace,
		State: ControlStateIdle, Attention: ControlAttentionNone,
		LatestReply:  baseline.LatestReply,
		Messages:     agySessionMessagesFromTranscript(baseline.RecentMessages),
		Capabilities: FullMobileCapabilities(), Respondable: true,
	}
	if agyTranscriptTurnActive(baseline.TurnActive, baseline.ActiveTasks) {
		applyAgyExternalRunning(&snapshot)
		snapshot.Progress = progressFromAntigravityEvents(baseline.PendingEvents)
	}
	return snapshot
}

func reconcileSuppressedAgyTranscriptMessage(
	session *controlSession,
	role string,
	text string,
	offset int64,
) {
	transcriptID := agyTranscriptMessageID(offset)
	if transcriptID == "" || text == "" {
		return
	}
	snapshot := session.snapshot
	for index := len(snapshot.Messages) - 1; index >= 0; index-- {
		message := snapshot.Messages[index]
		if message.Role != role || strings.TrimSpace(message.Text) != text {
			continue
		}
		snapshot.Messages[index].ID = transcriptID
		session.setSnapshotLocked(snapshot)
		return
	}
}

func clearAgyOwnTranscriptPending(session *controlSession) {
	if session == nil {
		return
	}
	session.agyOwnTranscriptPending = false
	session.agyOwnTranscriptOffset = 0
	session.agyOwnTranscriptText = ""
	session.agyOwnTranscriptReply = ""
	session.agyOwnTranscriptDeadline = time.Time{}
}

func reconcileAgyUserMessage(messages []SessionMessage, turnID string, text string, transcriptID string) []SessionMessage {
	if transcriptID == "" {
		return messages
	}
	result := copySessionMessages(messages)
	target := -1
	if turnID != "" {
		for index := range result {
			if result[index].Role == "user" && strings.TrimSpace(result[index].TurnID) == turnID {
				target = index
				break
			}
		}
	}
	if target < 0 {
		for index := range result {
			if result[index].Role == "user" && result[index].ID == transcriptID {
				target = index
				break
			}
		}
	}
	if target < 0 {
		trimmed := strings.TrimSpace(text)
		for index := len(result) - 1; index >= 0; index-- {
			if result[index].Role == "user" && strings.TrimSpace(result[index].Text) == trimmed {
				target = index
				break
			}
		}
	}
	if target < 0 {
		return appendSessionMessage(result, SessionMessage{
			ID: transcriptID, Role: "user", Text: strings.TrimSpace(text), TurnID: turnID,
		})
	}
	for index := len(result) - 1; index >= 0; index-- {
		if index == target || result[index].ID != transcriptID {
			continue
		}
		result = append(result[:index], result[index+1:]...)
		if index < target {
			target--
		}
	}
	result[target].ID = transcriptID
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		result[target].Text = trimmed
	}
	return result
}

func reconcileAgyAssistantMessage(messages []SessionMessage, turnID string, reply string, transcriptID string) []SessionMessage {
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return messages
	}
	result := copySessionMessages(messages)
	target := -1
	if transcriptID != "" {
		for index := range result {
			if result[index].Role == "assistant" && result[index].ID == transcriptID {
				target = index
				break
			}
		}
	}
	if target < 0 && turnID != "" {
		for index := range result {
			if result[index].Role == "assistant" && strings.TrimSpace(result[index].TurnID) == turnID {
				target = index
				break
			}
		}
	}
	if target < 0 && len(result) > 0 {
		last := result[len(result)-1]
		if last.Role == "assistant" && strings.TrimSpace(last.Text) == reply {
			target = len(result) - 1
		}
	}
	if target < 0 {
		if transcriptID == "" {
			return upsertAssistantSessionMessage(result, turnID, reply)
		}
		return appendSessionMessage(result, SessionMessage{
			ID: transcriptID, Role: "assistant", Text: reply, TurnID: turnID,
		})
	}
	if transcriptID != "" {
		for index := len(result) - 1; index >= 0; index-- {
			if index == target || result[index].ID != transcriptID {
				continue
			}
			result = append(result[:index], result[index+1:]...)
			if index < target {
				target--
			}
		}
		result[target].ID = transcriptID
	}
	result[target].Text = reply
	if result[target].TurnID == "" && turnID != "" {
		result[target].TurnID = turnID
	}
	return result
}

func cloneControlSessionSnapshot(snapshot SessionSnapshot) SessionSnapshot {
	snapshot.Messages = copySessionMessages(snapshot.Messages)
	snapshot.Progress = append([]string(nil), snapshot.Progress...)
	if len(snapshot.Interactions) > 0 {
		interactions := make([]Interaction, len(snapshot.Interactions))
		for index, interaction := range snapshot.Interactions {
			interactions[index] = interaction
			interactions[index].Options = append([]InteractionOption(nil), interaction.Options...)
			interactions[index].Questions = append([]InteractionQuestion(nil), interaction.Questions...)
		}
		snapshot.Interactions = interactions
	}
	return snapshot
}
