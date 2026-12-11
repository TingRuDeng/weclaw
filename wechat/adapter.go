package wechat

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	wechatWatchdogInterval = 60 * time.Second
	wechatWatchdogMaxIdle  = 5 * time.Minute
)

type monitorRunner interface {
	Run(ctx context.Context) error
	LastActivity() time.Time
	SetAggregationWindow(window time.Duration)
	SetMessageFilter(filter func(ilink.WeixinMessage) bool)
}

// Adapter 将现有 iLink 微信传输封装为统一平台接口。
type Adapter struct {
	creds             *ilink.Credentials
	client            *ilink.Client
	newMonitor        func(*ilink.Client, ilink.MessageHandler) (monitorRunner, error)
	downloadCDN       func(ctx context.Context, encryptQueryParam string, aesKey string) ([]byte, error)
	watchdogInterval  time.Duration
	watchdogMaxIdle   time.Duration
	aggregationWindow time.Duration
	tokenStore        *contextTokenStore
	accessMu          sync.RWMutex
	access            platform.AccessControl
	accessSet         bool
}

// NewAdapter 使用微信凭证创建 adapter。
func NewAdapter(creds *ilink.Credentials) *Adapter {
	return &Adapter{
		creds:             creds,
		client:            ilink.NewClient(creds),
		newMonitor:        newIlinkMonitor,
		downloadCDN:       DownloadFileFromCDN,
		watchdogInterval:  wechatWatchdogInterval,
		watchdogMaxIdle:   wechatWatchdogMaxIdle,
		aggregationWindow: 800 * time.Millisecond,
		tokenStore:        newContextTokenStore(creds.ILinkBotID),
	}
}

func (a *Adapter) Name() platform.PlatformName {
	return platform.PlatformWeChat
}

func (a *Adapter) AccountID() string {
	if a == nil || a.creds == nil {
		return ""
	}
	return a.creds.ILinkBotID
}

func (a *Adapter) Capabilities() platform.Capabilities {
	return platform.Capabilities{
		Text:     true,
		Typing:   true,
		Image:    true,
		File:     true,
		LongText: true,
	}
}

// SetAccessControl 接收 Registry 的权威白名单。adapter 只用它约束
// context_token 持久化；消息是否分发仍由 Registry 统一判定。
func (a *Adapter) SetAccessControl(access platform.AccessControl) {
	a.accessMu.Lock()
	a.access = access
	a.accessSet = true
	a.accessMu.Unlock()
}

// NewReplier 为主动发送 API 创建微信回复器。
func (a *Adapter) NewReplier(chatID string) platform.Replier {
	contextToken := ""
	if a != nil && a.tokenStore != nil {
		contextToken = a.tokenStore.Get(chatID)
	}
	return NewReplier(a.client, chatID, contextToken, "")
}

// NewReplierForRoute 复用持久化 context_token 恢复终态投递。
func (a *Adapter) NewReplierForRoute(route platform.DeliveryRoute) platform.Replier {
	return a.NewReplier(route.ChatID)
}

// Run 启动微信长轮询；入站消息转换将在后续任务接入。
func (a *Adapter) Run(ctx context.Context, dispatch platform.DispatchFunc) error {
	if a != nil && a.tokenStore != nil {
		if err := a.tokenStore.loadError(); err != nil {
			return fmt.Errorf("load context token store: %w", err)
		}
	}
	monitor, err := a.newMonitor(a.client, a.handleWeixinMessage(dispatch))
	if err != nil {
		return err
	}
	monitor.SetAggregationWindow(a.aggregationWindow)
	monitor.SetMessageFilter(func(msg ilink.WeixinMessage) bool {
		return ShouldDispatchWeixinMessage(a.client.BotID(), msg)
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go a.runWatchdog(runCtx, monitor, cancel)
	err = monitor.Run(runCtx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// SetAggregationWindow 设置微信同一用户连续消息聚合窗口；0 表示关闭聚合。
func (a *Adapter) SetAggregationWindow(window time.Duration) {
	a.aggregationWindow = window
}

func (a *Adapter) handleWeixinMessage(dispatch platform.DispatchFunc) ilink.MessageHandler {
	return func(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, acceptDone func()) {
		if acceptDone == nil {
			acceptDone = func() {}
		}
		var accepted sync.Once
		// 取消后的消息不得伪造接管回执；过滤、授权拒绝或进入 Registry 分发都只通知一次。
		accept := func() {
			if ctx.Err() != nil {
				return
			}
			accepted.Do(acceptDone)
		}
		if !ShouldDispatchWeixinMessage(client.BotID(), msg) {
			accept()
			return
		}
		if a.tokenStore != nil && a.contextTokenPersistenceAllowed(msg.FromUserID) {
			if err := a.tokenStore.SetContext(ctx, msg.FromUserID, msg.ContextToken); err != nil {
				log.Printf("[wechat] failed to persist context_token for %s: %v", msg.FromUserID, err)
			}
		}
		incoming := IncomingFromWeixin(msg)
		if incoming.AccountID == "" {
			if accountID := strings.TrimSpace(client.BotID()); accountID != "" {
				incoming.AccountID = accountID
				incoming.Route = platform.SessionRoute{Key: BuildWeixinSessionKey(accountID, incoming.UserID)}
			}
		}
		if a.attachmentDownloadAllowed(incoming.UserID) {
			a.attachIncomingMedia(ctx, &incoming)
		}
		defer cleanupTemporaryAttachments(incoming.Attachments)
		reply := NewReplier(client, msg.FromUserID, msg.ContextToken, "")
		if ctx.Err() != nil {
			return
		}
		dispatchContext := platform.WithAcceptanceNotifier(ctx, accept)
		dispatch(dispatchContext, incoming, reply)
		// Registry 在准入边界通知 accept；直接调用 dispatch 的受控入口在返回后补发。
		accept()
	}
}

func (a *Adapter) attachmentDownloadAllowed(userID string) bool {
	if a == nil {
		return false
	}
	a.accessMu.RLock()
	access := a.access
	accessSet := a.accessSet
	a.accessMu.RUnlock()
	return !accessSet || access.Allowed(userID)
}

func (a *Adapter) contextTokenPersistenceAllowed(userID string) bool {
	if a == nil {
		return false
	}
	a.accessMu.RLock()
	access := a.access
	accessSet := a.accessSet
	a.accessMu.RUnlock()
	return accessSet && access.Allowed(userID)
}

func newIlinkMonitor(client *ilink.Client, handler ilink.MessageHandler) (monitorRunner, error) {
	return ilink.NewMonitor(client, handler)
}

func (a *Adapter) runWatchdog(ctx context.Context, monitor monitorRunner, cancel context.CancelFunc) {
	interval := a.watchdogInterval
	if interval <= 0 {
		interval = wechatWatchdogInterval
	}
	maxIdle := a.watchdogMaxIdle
	if maxIdle <= 0 {
		maxIdle = wechatWatchdogMaxIdle
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			idle := time.Since(monitor.LastActivity())
			if idle <= maxIdle {
				continue
			}
			log.Printf("[wechat] watchdog restarting stalled monitor: idle=%s max_idle=%s", idle.Round(time.Second), maxIdle)
			cancel()
			return
		}
	}
}
