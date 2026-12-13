package messaging

import (
	"context"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/internal/antigravity"
	"github.com/fastclaw-ai/weclaw/platform"
)

// AntigravityClient is the private sidecar surface consumed by messaging.
type AntigravityClient interface {
	Health(ctx context.Context) (antigravity.Health, error)
	ListConversations(ctx context.Context) ([]antigravity.Conversation, error)
	GetConversation(ctx context.Context, conversationID string) (antigravity.Conversation, antigravity.Baseline, error)
	CreateConversation(ctx context.Context, req antigravity.CreateConversationRequest) (antigravity.Conversation, antigravity.Baseline, error)
	SendMessage(ctx context.Context, conversationID string, content string) error
	Observe(ctx context.Context, conversationID, fileID string, offset int64) (antigravity.ObserveResult, error)
}

const (
	antigravityAgentKind         = "antigravity"
	antigravityPendingNewTTL     = 5 * time.Minute
	antigravityObserveRunning    = time.Second
	antigravityObserveIdle       = 3 * time.Second
	antigravityDetachTimeout     = 2 * time.Second
	antigravityStopTimeout       = 3 * time.Second
	antigravityProgressTitleText = "Antigravity"
	antigravityFeishuPrefix      = "[WeClaw/飞书] "
)

type antigravityBinding struct {
	conversationID     string
	projectID          string
	projectName        string
	title              string
	generation         uint64
	authorizedIdentity string
	deliveryRoute      platform.DeliveryRoute
	fallbackReply      platform.Replier
	observer           *antigravityObserver
}

type antigravityPendingNew struct {
	token              string
	accountID          string
	authorizedIdentity string
	actorUserID        string
	routeUserID        string
	body               string
	expiresAt          time.Time
}

// SetAntigravityClient injects the sidecar client; a nil client leaves /ag
// unavailable without affecting other agents.
func (h *Handler) SetAntigravityClient(client AntigravityClient) {
	h.antigravityMu.Lock()
	h.antigravityClient = client
	h.antigravityMu.Unlock()
}

func (h *Handler) antigravityClientSnapshot() (AntigravityClient, bool) {
	h.antigravityMu.Lock()
	defer h.antigravityMu.Unlock()
	if h.antigravityClient == nil {
		return nil, false
	}
	return h.antigravityClient, true
}

func antigravityBindingKey(accountID, routeUserID string) string {
	return strings.TrimSpace(accountID) + "\x00" + strings.TrimSpace(routeUserID)
}

// isFeishuPrivateMessage is the single gate for Antigravity commands and
// plain-text forwarding.
func isFeishuPrivateMessage(msg platform.IncomingMessage, routeUserID string) bool {
	return msg.Platform == platform.PlatformFeishu && isPrivatePlatformMessage(msg, routeUserID)
}

func (h *Handler) hasAntigravityBinding(accountID, routeUserID string) bool {
	h.antigravityMu.Lock()
	defer h.antigravityMu.Unlock()
	return h.antigravityBindings[antigravityBindingKey(accountID, routeUserID)] != nil
}

func (h *Handler) antigravityBindingSnapshot(accountID, routeUserID string) (antigravityBinding, bool) {
	h.antigravityMu.Lock()
	defer h.antigravityMu.Unlock()
	binding := h.antigravityBindings[antigravityBindingKey(accountID, routeUserID)]
	if binding == nil {
		return antigravityBinding{}, false
	}
	return *binding, true
}

func (h *Handler) nextAntigravityGenerationLocked() uint64 {
	h.antigravityNextGen++
	return h.antigravityNextGen
}

func stopAndDetachAntigravityObserver(observer *antigravityObserver) {
	if observer == nil {
		return
	}
	observer.cancel()
	// 屏障等待仍在途的旧投递退出，并在返回前收敛旧流式卡（只阻塞当前窗口观察器）。
	observer.deliveryMu.Lock()
	observer.detachStream()
	observer.deliveryMu.Unlock()
}

// clearAntigravityBinding mutes the window immediately. The old observer is
// invalidated by generation and detaches its progress card on exit.
func (h *Handler) clearAntigravityBinding(accountID, routeUserID string) {
	key := antigravityBindingKey(accountID, routeUserID)
	h.antigravityMu.Lock()
	binding := h.antigravityBindings[key]
	if binding == nil {
		h.antigravityMu.Unlock()
		return
	}
	delete(h.antigravityBindings, key)
	h.nextAntigravityGenerationLocked()
	h.antigravityMu.Unlock()
	stopAndDetachAntigravityObserver(binding.observer)
}

// detachUnauthorizedAntigravityBindings revokes active Antigravity observers
// whose stored identity is no longer allowed on the given platform account.
func (h *Handler) detachUnauthorizedAntigravityBindings(registry *platform.Registry, platformName platform.PlatformName, accountID string) {
	if registry == nil || platformName != platform.PlatformFeishu {
		return
	}
	accountID = strings.TrimSpace(accountID)
	h.antigravityMu.Lock()
	var revoked []*antigravityBinding
	revokedRoutes := make(map[string]struct{})
	for key, binding := range h.antigravityBindings {
		if binding == nil || binding.observer == nil {
			continue
		}
		if strings.TrimSpace(binding.observer.accountID) != accountID {
			continue
		}
		if registry.AllowsStoredIdentity(platform.PlatformFeishu, accountID, []string{binding.authorizedIdentity}) {
			continue
		}
		delete(h.antigravityBindings, key)
		h.nextAntigravityGenerationLocked()
		revoked = append(revoked, binding)
		if _, route, ok := strings.Cut(key, "\x00"); ok {
			revokedRoutes[strings.TrimSpace(route)] = struct{}{}
		}
	}
	// 同一临界区内清理导航缓存与待选记录，避免撤权后旧卡片继续提交操作。
	for key := range h.antigravityNav {
		keyAccountID, route, ok := strings.Cut(key, "\x00")
		if !ok || strings.TrimSpace(keyAccountID) != accountID {
			continue
		}
		if _, revoked := revokedRoutes[strings.TrimSpace(route)]; revoked {
			delete(h.antigravityNav, key)
			continue
		}
		if identity := antigravityRouteIdentity(route); identity != "" &&
			!registry.AllowsStoredIdentity(platform.PlatformFeishu, accountID, []string{identity}) {
			delete(h.antigravityNav, key)
		}
	}
	for token, pending := range h.antigravityPending {
		if strings.TrimSpace(pending.accountID) != accountID {
			continue
		}
		identity := strings.TrimSpace(pending.authorizedIdentity)
		if identity == "" {
			identity = strings.TrimSpace(pending.actorUserID)
		}
		if identity == "" || !registry.AllowsStoredIdentity(platform.PlatformFeishu, accountID, []string{identity}) {
			delete(h.antigravityPending, token)
		}
	}
	h.antigravityMu.Unlock()
	for _, binding := range revoked {
		stopAndDetachAntigravityObserver(binding.observer)
	}
}

// antigravityRouteIdentity 从可解析的 DM route 找回授权身份；群聊 route 不携带单一身份。
func antigravityRouteIdentity(routeUserID string) string {
	_, openID, ok := parseFeishuDMRouteKey(routeUserID)
	if !ok {
		return ""
	}
	return openID
}

// StopAntigravityObservers cancels every observer and waits a bounded time so
// service shutdown never blocks on sidecar delivery.
func (h *Handler) StopAntigravityObservers() {
	h.antigravityMu.Lock()
	observers := make([]*antigravityObserver, 0, len(h.antigravityBindings))
	for _, binding := range h.antigravityBindings {
		if binding.observer != nil {
			observers = append(observers, binding.observer)
		}
	}
	h.antigravityMu.Unlock()
	for _, observer := range observers {
		observer.cancel()
	}
	deadline := time.After(antigravityStopTimeout)
	for _, observer := range observers {
		select {
		case <-observer.done:
		case <-deadline:
			return
		}
	}
}

func antigravityDeliveryRoute(msg platform.IncomingMessage, reply platform.Replier) platform.DeliveryRoute {
	baseReply := progressReplier(reply)
	if reporter, ok := optionalDeliveryRouteReporter(baseReply); ok {
		if route := reporter.DeliveryRoute(); route.Valid() {
			return route
		}
	}
	return platform.DeliveryRoute{
		Platform: msg.Platform, AccountID: msg.AccountID, ChatID: firstNonBlank(msg.ChatID, msg.UserID), ReplyToID: msg.ReplyToID,
	}
}

// registerAntigravityBinding publishes the new binding and invalidates the old
// observer before returning, but does not start the new observer. Callers that
// send a synchronous confirmation first use this split so the old observer can
// never emit progress while the confirmation is in flight.
func (h *Handler) registerAntigravityBinding(
	msg platform.IncomingMessage,
	routeUserID string,
	reply platform.Replier,
	conversation antigravity.Conversation,
) *antigravityObserver {
	baseReply := progressReplier(reply)
	key := antigravityBindingKey(msg.AccountID, routeUserID)
	identity, _ := msg.AuthorizedIdentity()
	h.antigravityMu.Lock()
	old := h.antigravityBindings[key]
	generation := h.nextAntigravityGenerationLocked()
	if h.antigravityBindings == nil {
		h.antigravityBindings = make(map[string]*antigravityBinding)
	}
	observer := newAntigravityObserver(h, key, generation, msg.AccountID, routeUserID, identity,
		antigravityDeliveryRoute(msg, baseReply), baseReply, conversation.ID, conversation.ProjectName, conversation.Title)
	binding := &antigravityBinding{
		conversationID: conversation.ID, projectID: conversation.ProjectID, projectName: conversation.ProjectName,
		title: conversation.Title, generation: generation, authorizedIdentity: identity,
		deliveryRoute: observer.deliveryRoute, fallbackReply: baseReply, observer: observer,
	}
	h.antigravityBindings[key] = binding
	h.antigravityMu.Unlock()
	// Stopping the old observer may wait on in-flight delivery, so it must run
	// outside antigravityMu.
	if old != nil {
		stopAndDetachAntigravityObserver(old.observer)
	}
	return observer
}

func (h *Handler) installAntigravityBinding(
	msg platform.IncomingMessage,
	routeUserID string,
	reply platform.Replier,
	conversation antigravity.Conversation,
	baseline antigravity.Baseline,
) *antigravityObserver {
	observer := h.registerAntigravityBinding(msg, routeUserID, reply, conversation)
	go observer.run(baseline, conversation.RunState)
	return observer
}

// hasBlockingAntigravityTasks reports whether any observed task still requires
// a passive wakeup before the turn can settle.
func hasBlockingAntigravityTasks(tasks []antigravity.BackgroundTask) bool {
	return antigravity.HasBlockingTasks(tasks)
}

// antigravityDelivery revalidates generation and, when a registry is present,
// the stored identity allowlist before every progress or terminal write.
func (h *Handler) antigravityDelivery(observer *antigravityObserver) (platform.Replier, bool) {
	h.antigravityMu.Lock()
	binding := h.antigravityBindings[observer.key]
	valid := binding != nil && binding.generation == observer.generation && binding.observer == observer
	h.antigravityMu.Unlock()
	if !valid {
		return nil, false
	}
	h.mu.RLock()
	registry := h.platformRegistry
	h.mu.RUnlock()
	if registry == nil {
		return observer.fallbackReply, observer.fallbackReply != nil
	}
	if !registry.AllowsStoredIdentity(platform.PlatformFeishu, observer.accountID, []string{observer.authorizedIdentity}) {
		return nil, false
	}
	reply, ok := registry.ReplierForRoute(observer.deliveryRoute)
	if !ok || reply == nil {
		return nil, false
	}
	return reply, true
}

func (h *Handler) storeAntigravityPending(record antigravityPendingNew) {
	now := time.Now()
	h.antigravityMu.Lock()
	if h.antigravityPending == nil {
		h.antigravityPending = make(map[string]antigravityPendingNew)
	}
	for token, pending := range h.antigravityPending {
		if !pending.expiresAt.After(now) {
			delete(h.antigravityPending, token)
		}
	}
	h.antigravityPending[record.token] = record
	h.antigravityMu.Unlock()
}

func (h *Handler) consumeAntigravityPending(token, accountID, actorUserID, routeUserID string) (antigravityPendingNew, bool) {
	h.antigravityMu.Lock()
	defer h.antigravityMu.Unlock()
	record, ok := h.antigravityPending[token]
	if !ok {
		return antigravityPendingNew{}, false
	}
	if record.accountID != accountID || record.actorUserID != actorUserID || record.routeUserID != routeUserID {
		return antigravityPendingNew{}, false
	}
	delete(h.antigravityPending, token)
	if !record.expiresAt.After(time.Now()) {
		return antigravityPendingNew{}, false
	}
	return record, true
}

func antigravityProjectToken(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "outside-of-project"
	}
	return projectID
}

func antigravityProjectIDFromToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "outside-of-project" {
		return ""
	}
	return token
}

func antigravityProjectLabel(project antigravity.Project) string {
	if strings.TrimSpace(project.Name) != "" {
		return project.Name
	}
	return antigravity.ProjectName(nil, project.ID)
}

func antigravityDisplayTitle(conversation antigravity.Conversation) string {
	if title := strings.TrimSpace(conversation.Title); title != "" {
		return title
	}
	return conversation.ID
}

func antigravityProgressTitle(projectName, title string) string {
	parts := []string{antigravityProgressTitleText}
	if strings.TrimSpace(projectName) != "" {
		parts = append(parts, projectName)
	}
	if strings.TrimSpace(title) != "" {
		parts = append(parts, title)
	}
	return strings.Join(parts, " · ")
}
