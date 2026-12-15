package feishu

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/TingRuDeng/weclaw/observability"
	"github.com/TingRuDeng/weclaw/platform"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

type wsRunner interface {
	Start(ctx context.Context) error
	Close()
}

// feishuWSRawConnection 是长连接 SDK 在本包内使用的启动与关闭接口。
type feishuWSRawConnection interface {
	Start(ctx context.Context) error
	Close()
}

var errFeishuWSDisconnected = errors.New("feishu websocket disconnected")

type feishuWSClient struct {
	raw              feishuWSRawConnection
	watchdog         *feishuWSWatchdog
	watchdogInterval time.Duration
	fatalCh          chan error
	disconnected     chan struct{}
	stopOnce         sync.Once
	stopped          chan struct{}
	// autoReconnect 记录传给 SDK 的自动重连选项值。
	autoReconnect bool
}

func (c *feishuWSClient) Start(ctx context.Context) error {
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- c.raw.Start(ctx)
	}()
	err, shouldClose := c.waitForTermination(ctx, startErrCh)
	if shouldClose {
		c.Close()
	}
	return err
}

func (c *feishuWSClient) waitForTermination(ctx context.Context, startErrCh <-chan error) (err error, shouldClose bool) {
	interval := c.watchdogInterval
	if interval <= 0 {
		interval = feishuWSWatchdogInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var wakeCh <-chan struct{}
	if c.watchdog != nil {
		wakeCh = c.watchdog.wake
	}
	for {
		select {
		case err := <-startErrCh:
			return err, true
		case err := <-c.fatalCh:
			return err, true
		case <-c.disconnected:
			return errFeishuWSDisconnected, true
		case <-c.stopped:
			return nil, false
		case <-ctx.Done():
			return ctx.Err(), true
		case <-ticker.C:
		case <-wakeCh:
		}
		if done, closeIt, err := c.pendingExit(ctx, startErrCh); done {
			return err, closeIt
		}
		if c.watchdog != nil {
			reason, unhealthy := c.watchdog.check()
			if done, closeIt, exitErr := c.pendingExit(ctx, startErrCh); done {
				return exitErr, closeIt
			}
			if unhealthy {
				return fmt.Errorf("%w: %s", errFeishuWSUnhealthy, reason), true
			}
		}
	}
}

func (c *feishuWSClient) pendingExit(ctx context.Context, startErrCh <-chan error) (done bool, shouldClose bool, err error) {
	select {
	case <-ctx.Done():
		return true, true, ctx.Err()
	default:
	}
	select {
	case <-c.stopped:
		return true, false, nil
	default:
	}
	select {
	case <-c.disconnected:
		return true, true, errFeishuWSDisconnected
	default:
	}
	select {
	case err := <-c.fatalCh:
		return true, true, err
	default:
	}
	select {
	case err := <-startErrCh:
		return true, true, err
	default:
	}
	return false, false, nil
}

// notifyFatal 只投递一次致命错误信号，不因重复回调阻塞 SDK。
func (c *feishuWSClient) notifyFatal(err error) {
	select {
	case c.fatalCh <- err:
	default:
	}
}

// notifyDisconnected 只在 SDK 回调内做非阻塞通知；Close 必须由 Start 在回调外执行。
func (c *feishuWSClient) notifyDisconnected() {
	if c.watchdog != nil {
		c.watchdog.stop()
	}
	select {
	case c.disconnected <- struct{}{}:
	default:
	}
}

func (c *feishuWSClient) Close() {
	c.stopOnce.Do(func() {
		if c.watchdog != nil {
			c.watchdog.stop()
		}
		close(c.stopped)
		c.raw.Close()
	})
}

const feishuIdentityCacheTTL = 24 * time.Hour

const (
	feishuReconnectInitialDelay = time.Second
	feishuReconnectMaxDelay     = 30 * time.Second
	feishuReconnectStableWindow = time.Minute
)

type cachedFeishuIdentity struct {
	keys   []string
	seenAt time.Time
}

// Adapter 将飞书长连接事件适配为平台无关消息。
type Adapter struct {
	creds               Credentials
	downloader          resourceDownloader
	sender              messageSender
	cardKit             cardKitClient
	validate            func(context.Context, Credentials) error
	fetchBotOpenID      func(context.Context, Credentials) (string, error)
	wsFactory           func(*dispatcher.EventDispatcher) wsRunner
	session             FeishuSessionOptions
	deduper             *feishuEventDeduper
	dispatches          *feishuDispatchSequencer
	accessMu            sync.RWMutex
	access              platform.AccessControl
	accessSet           bool
	botIdentityMu       sync.RWMutex
	botOpenID           string
	identityMu          sync.RWMutex
	identities          map[string]cachedFeishuIdentity
	identityCleanupAt   time.Time
	cardActionMu        sync.Mutex
	cardActionEvents    map[string]time.Time
	approvalMu          sync.Mutex
	approvals           map[string]approvalRecord
	taskCards           *taskCardRegistry
	now                 func() time.Time
	cardActionTimeout   time.Duration
	cardInlineTimeout   time.Duration
	dispatchWait        time.Duration
	dispatchNoticeDelay time.Duration
	messageAgeMu        sync.RWMutex
	maxMessageAge       time.Duration
	messageAcceptAfter  time.Time
	reconnectWait       func(context.Context, time.Duration) error
}

// NewAdapter 创建飞书平台 adapter。
func NewAdapter(creds Credentials) *Adapter {
	restClient := lark.NewClient(
		creds.AppID,
		creds.AppSecret,
		lark.WithLogger(silentFeishuSDKLogger{}),
		lark.WithReqTimeout(feishuSDKRequestTimeout),
		lark.WithHttpClient(newBoundedFeishuHTTPClient(feishuSDKRequestTimeout)),
	)
	adapter := &Adapter{
		creds:               creds,
		downloader:          newSDKResourceDownloader(restClient, creds.AppID),
		sender:              newSDKMessageSender(restClient, creds.AppID),
		cardKit:             newSDKCardKitClient(restClient, creds.AppID),
		session:             DefaultFeishuSessionOptions(),
		deduper:             newFeishuEventDeduper(feishuEventDedupTTL),
		dispatches:          newFeishuDispatchSequencer(),
		identities:          make(map[string]cachedFeishuIdentity),
		cardActionEvents:    make(map[string]time.Time),
		approvals:           make(map[string]approvalRecord),
		taskCards:           newTaskCardRegistry(),
		now:                 time.Now,
		cardActionTimeout:   feishuCardActionTimeout,
		cardInlineTimeout:   feishuInlineCardActionTimeout,
		dispatchWait:        feishuMessageDispatchWaitTimeout,
		dispatchNoticeDelay: feishuMessageDispatchNoticeDelay,
		maxMessageAge:       DefaultMessageMaxAge,
		reconnectWait:       waitForFeishuReconnect,
	}
	adapter.wsFactory = func(eventDispatcher *dispatcher.EventDispatcher) wsRunner {
		return newFeishuWSClient(creds, eventDispatcher)
	}
	return adapter
}

func newFeishuWSClient(creds Credentials, eventDispatcher *dispatcher.EventDispatcher, extraOpts ...larkws.ClientOption) *feishuWSClient {
	client := &feishuWSClient{
		fatalCh:       make(chan error, 1),
		disconnected:  make(chan struct{}, 1),
		stopped:       make(chan struct{}),
		autoReconnect: false,
		watchdog:      newFeishuWSWatchdog(nil),
	}
	opts := []larkws.ClientOption{
		larkws.WithEventHandler(eventDispatcher),
		larkws.WithLogger(feishuWSSDKLogger{watchdog: client.watchdog}),
		// 单代生命周期由本文件的 Start 管理，SDK 不得在底层自行重连。
		larkws.WithAutoReconnect(false),
		larkws.WithOnReady(func() {
			client.watchdog.onReady()
			log.Printf("[feishu] websocket connected account=%s", creds.AppID)
		}),
		larkws.WithOnReconnecting(func() {
			log.Printf("[feishu] websocket reconnecting account=%s", creds.AppID)
		}),
		larkws.WithOnReconnected(func() {
			log.Printf("[feishu] websocket reconnected account=%s", creds.AppID)
		}),
		larkws.WithOnDisconnected(func() {
			// SDK 在持锁路径内调用该回调；这里只发信号，避免同步 Close 造成自锁。
			log.Printf("[feishu] websocket disconnected account=%s", creds.AppID)
			client.notifyDisconnected()
		}),
		larkws.WithOnError(func(err error) {
			if err == nil {
				return
			}
			log.Printf("[feishu] websocket error account=%s: %s", creds.AppID, observability.SanitizeText(err.Error()))
			var clientErr *larkws.ClientError
			if errors.As(err, &clientErr) {
				client.notifyFatal(err)
			}
		}),
	}
	opts = append(opts, extraOpts...)
	client.raw = larkws.NewClient(creds.AppID, creds.AppSecret, opts...)
	return client
}

func (a *Adapter) SetBotOpenID(openID string) {
	a.botIdentityMu.Lock()
	a.botOpenID = strings.TrimSpace(openID)
	a.botIdentityMu.Unlock()
}

func (a *Adapter) currentBotOpenID() string {
	a.botIdentityMu.RLock()
	defer a.botIdentityMu.RUnlock()
	return a.botOpenID
}

func (a *Adapter) validateAndIdentify(ctx context.Context) error {
	if a.validate != nil {
		if err := a.validate(ctx, a.creds); err != nil {
			return err
		}
		if a.fetchBotOpenID != nil && a.currentBotOpenID() == "" {
			if openID, err := a.fetchBotOpenID(ctx, a.creds); err != nil {
				log.Printf("[feishu] failed to resolve bot open_id: %s", observability.SanitizeText(err.Error()))
			} else if strings.TrimSpace(openID) != "" {
				a.SetBotOpenID(openID)
			}
		}
		return nil
	}
	token, err := fetchTenantAccessToken(ctx, a.creds)
	if err != nil {
		return err
	}
	if a.currentBotOpenID() == "" {
		if openID, infoErr := fetchBotOpenIDWithToken(ctx, token); infoErr != nil {
			log.Printf("[feishu] failed to resolve bot open_id: %s", observability.SanitizeText(infoErr.Error()))
		} else if strings.TrimSpace(openID) != "" {
			a.SetBotOpenID(openID)
		}
	}
	return nil
}

// SetSessionOptions 设置飞书群聊触发策略。
func (a *Adapter) SetSessionOptions(options FeishuSessionOptions) {
	a.session = options
}

// SetDedupStateFile 设置飞书消息事件短期去重状态文件。
func (a *Adapter) SetDedupStateFile(path string) {
	if a.deduper == nil {
		return
	}
	a.deduper.setStateFile(path)
}

// Name 返回平台名称。
func (a *Adapter) Name() platform.PlatformName {
	return platform.PlatformFeishu
}

// AccountID 返回飞书应用 ID，用于区分多平台实例。
func (a *Adapter) AccountID() string {
	return a.creds.AppID
}

// Capabilities 声明飞书原生支持的回复能力。
func (a *Adapter) Capabilities() platform.Capabilities {
	return platform.Capabilities{
		Text:      true,
		Typing:    true,
		Image:     true,
		File:      true,
		Card:      true,
		Streaming: true,
		Buttons:   true,
		LongText:  false,
	}
}

// SetAccessControl 接收 Registry 管理的访问控制器，供飞书卡片回调同步校验。
func (a *Adapter) SetAccessControl(access platform.AccessControl) {
	a.accessMu.Lock()
	a.access = access
	a.accessSet = true
	a.accessMu.Unlock()
}

// NewReplier 为主动发送 API 创建飞书回复器。
func (a *Adapter) NewReplier(chatID string) platform.Replier {
	return newReplierWithTaskCards(a.sender, chatID, a.cardKit, a.taskCards).withDeliveryAccount(a.creds.AppID)
}

// NewReplierForRoute 为恢复投递创建飞书会话回复器。
func (a *Adapter) NewReplierForRoute(route platform.DeliveryRoute) platform.Replier {
	return a.NewReplier(route.ChatID)
}

// Run 校验凭证并启动飞书长连接，收到事件后交给 dispatcher 处理。
func (a *Adapter) Run(ctx context.Context, dispatch platform.DispatchFunc) error {
	a.beginMessageAcceptance()
	if err := a.validateAndIdentify(ctx); err != nil {
		return err
	}
	logPermissionGuide(a.creds.AppID)

	delay := feishuReconnectInitialDelay
	reconnecting := false
	for {
		if ctx.Err() != nil {
			return nil
		}
		if reconnecting {
			if err := a.reconnectWait(ctx, delay); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if err := a.validateAndIdentify(ctx); err != nil {
				log.Printf("[feishu] reconnect credential validation failed; retrying")
				delay = nextFeishuReconnectDelay(delay)
				continue
			}
		}
		eventDispatcher := a.newEventDispatcher(dispatch)
		wsClient := a.wsFactory(eventDispatcher)
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		startedAt := a.now()
		errCh := make(chan error, 1)
		go func() {
			errCh <- wsClient.Start(attemptCtx)
		}()
		select {
		case <-ctx.Done():
			cancelAttempt()
			wsClient.Close()
			return nil
		case runErr := <-errCh:
			cancelAttempt()
			wsClient.Close()
			if ctx.Err() != nil {
				return nil
			}
			if runErr != nil {
				log.Printf("[feishu] websocket connection stopped (%s); retrying", observability.SanitizeText(runErr.Error()))
			} else {
				log.Printf("[feishu] websocket connection stopped; retrying")
			}
			reconnecting = true
			if a.now().Sub(startedAt) >= feishuReconnectStableWindow {
				delay = feishuReconnectInitialDelay
			} else {
				delay = nextFeishuReconnectDelay(delay)
			}
		}
	}
}

func waitForFeishuReconnect(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func nextFeishuReconnectDelay(delay time.Duration) time.Duration {
	if delay >= feishuReconnectMaxDelay/2 {
		return feishuReconnectMaxDelay
	}
	return delay * 2
}

func (a *Adapter) allowCardActionUser(userID string, aliases []string) bool {
	a.accessMu.RLock()
	access := a.access
	accessSet := a.accessSet
	a.accessMu.RUnlock()
	if !accessSet {
		return true
	}
	identities := mergeUserAliases(userID, aliases, a.identityKeysForUser(userID))
	for _, identity := range identities {
		if access.Allowed(identity) {
			return true
		}
	}
	return false
}

// rememberUserIdentities 缓存飞书用户身份，供后续卡片回调复用 union_id。
func (a *Adapter) rememberUserIdentities(msg platform.IncomingMessage) {
	keys := msg.UserIdentityKeys()
	if len(keys) == 0 {
		return
	}
	a.identityMu.Lock()
	defer a.identityMu.Unlock()
	now := a.now()
	a.cleanupIdentitiesLocked(now)
	for _, key := range keys {
		a.identities[key] = cachedFeishuIdentity{keys: append([]string(nil), keys...), seenAt: now}
	}
}

// identityKeysForUser 返回某个飞书回调用户可用于授权的所有已知身份。
func (a *Adapter) identityKeysForUser(userID string) []string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	a.identityMu.Lock()
	cached, ok := a.identities[userID]
	if ok && a.now().Sub(cached.seenAt) >= feishuIdentityCacheTTL {
		delete(a.identities, userID)
		ok = false
	}
	a.identityMu.Unlock()
	if ok {
		return append([]string(nil), cached.keys...)
	}
	return []string{userID}
}

func (a *Adapter) cleanupIdentitiesLocked(now time.Time) {
	if !a.identityCleanupAt.IsZero() && now.Sub(a.identityCleanupAt) < feishuIdentityCacheTTL {
		return
	}
	for key, cached := range a.identities {
		if now.Sub(cached.seenAt) >= feishuIdentityCacheTTL {
			delete(a.identities, key)
		}
	}
	a.identityCleanupAt = now
}

// mergeUserAliases 合并多来源身份，保留主 ID 以便后续统一去重。
func mergeUserAliases(userID string, groups ...[]string) []string {
	msg := platform.IncomingMessage{UserID: userID}
	for _, group := range groups {
		msg.UserAliases = append(msg.UserAliases, group...)
	}
	return msg.UserIdentityKeys()
}
