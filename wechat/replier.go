package wechat

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/google/uuid"
)

const defaultTextReplyChunkRunes = 1800
const weclawClientIDPrefix = "weclaw:"

const (
	typingTicketTTL             = 2 * time.Minute
	maxTypingTicketCacheEntries = 1024
)

// typingNow 返回当前时间；测试可替换它以验证缓存过期边界。
var typingNow = time.Now

type typingTicketCacheKey struct {
	botID  string
	userID string
}

type typingTicketCacheEntry struct {
	ticket    string
	expiresAt time.Time
}

// typingTicketStore 按 (botID, userID) 隔离多微信账号的 typing_ticket。
type typingTicketStore struct {
	mu      sync.Mutex
	entries map[typingTicketCacheKey]typingTicketCacheEntry
}

var typingTickets = &typingTicketStore{entries: make(map[typingTicketCacheKey]typingTicketCacheEntry)}

func (s *typingTicketStore) get(key typingTicketCacheKey, now time.Time) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return "", false
	}
	if !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		return "", false
	}
	return entry.ticket, true
}

func (s *typingTicketStore) store(key typingTicketCacheKey, ticket string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for cachedKey, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, cachedKey)
		}
	}
	if _, exists := s.entries[key]; !exists && len(s.entries) >= maxTypingTicketCacheEntries {
		return
	}
	s.entries[key] = typingTicketCacheEntry{ticket: ticket, expiresAt: now.Add(typingTicketTTL)}
}

func (s *typingTicketStore) invalidate(key typingTicketCacheKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
}

// Replier 封装一次微信会话的回复上下文。
type Replier struct {
	Client       *ilink.Client
	ToUserID     string
	ContextToken string
	ClientID     string
	ChunkRunes   int
	mu           sync.Mutex
	clientIDUsed bool
}

// NewReplier 创建微信回复器。
func NewReplier(client *ilink.Client, toUserID string, contextToken string, clientID string) *Replier {
	return &Replier{
		Client:       client,
		ToUserID:     toUserID,
		ContextToken: contextToken,
		ClientID:     clientID,
		ChunkRunes:   defaultTextReplyChunkRunes,
	}
}

func (r *Replier) Capabilities() platform.Capabilities {
	return platform.Capabilities{Text: true, Typing: true, Image: true, File: true, LongText: true}
}

// SetClientID 设置首条回复使用的幂等客户端 ID。
func (r *Replier) SetClientID(clientID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ClientID = strings.TrimSpace(clientID)
	r.clientIDUsed = false
}

// SetTextChunkLimit 调整后续文本回复的分片上限。
func (r *Replier) SetTextChunkLimit(maxRunes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ChunkRunes = maxRunes
}

func (r *Replier) SendText(ctx context.Context, text string) error {
	plainText := MarkdownToPlainText(text)
	displayText := FormatTextForWeChatDisplay(plainText)
	chunks := splitTextReplyChunks(displayText, r.textChunkLimit())
	clientIDs := r.clientIDsForTextChunks(len(chunks))
	for i, chunk := range chunks {
		if err := r.sendPlainText(ctx, chunk, clientIDs[i]); err != nil {
			return err
		}
	}
	return nil
}

// SendTextIdempotent 使用稳定 client_id 重试同一终态文本分片。
func (r *Replier) SendTextIdempotent(ctx context.Context, text string, deliveryKey string) error {
	plainText := MarkdownToPlainText(text)
	displayText := FormatTextForWeChatDisplay(plainText)
	chunks := splitTextReplyChunks(displayText, r.textChunkLimit())
	for index, chunk := range chunks {
		operationID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%s:%d", strings.TrimSpace(deliveryKey), index)))
		if err := r.sendPlainText(ctx, chunk, weclawClientIDPrefix+operationID.String()); err != nil {
			return err
		}
	}
	return nil
}

// DeliveryRoute 返回 outbox 可重建的微信会话路由；context_token 由 adapter 的受保护存储恢复。
func (r *Replier) DeliveryRoute() platform.DeliveryRoute {
	accountID := ""
	if r != nil && r.Client != nil {
		accountID = r.Client.BotID()
	}
	return platform.DeliveryRoute{
		Platform: platform.PlatformWeChat, AccountID: accountID, ChatID: r.ToUserID,
	}
}

func (r *Replier) clientIDsForTextChunks(count int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, count)
	for i := 0; i < count; i++ {
		if i == 0 && r.ClientID != "" && !r.clientIDUsed {
			ids[i] = r.ClientID
			r.clientIDUsed = true
			continue
		}
		ids[i] = NewClientID()
	}
	return ids
}

func (r *Replier) textChunkLimit() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ChunkRunes
}

func (r *Replier) SendImage(ctx context.Context, localPath string) error {
	return r.sendMediaFromPath(ctx, localPath)
}

func (r *Replier) SendFile(ctx context.Context, localPath string) error {
	// sendMediaFromPath 已按内容类型分类为 image/video/file，文件类直接走 file 消息。
	return r.sendMediaFromPath(ctx, localPath)
}

func (r *Replier) Typing(ctx context.Context, on bool) error {
	status := ilink.TypingStatusCancel
	if on {
		status = ilink.TypingStatusTyping
	}
	key := typingTicketCacheKey{botID: r.Client.BotID(), userID: r.ToUserID}
	if ticket, ok := typingTickets.get(key, typingNow()); ok {
		if err := r.Client.SendTyping(ctx, r.ToUserID, ticket, status); err == nil {
			return nil
		}
		typingTickets.invalidate(key)
	}
	configResp, err := r.Client.GetConfig(ctx, r.ToUserID, r.ContextToken)
	if err != nil {
		return fmt.Errorf("get config for typing: %w", err)
	}
	if configResp.TypingTicket == "" {
		return fmt.Errorf("no typing_ticket returned from getconfig")
	}
	if err := r.Client.SendTyping(ctx, r.ToUserID, configResp.TypingTicket, status); err != nil {
		return fmt.Errorf("send typing: %w", err)
	}
	typingTickets.store(key, configResp.TypingTicket, typingNow())
	return nil
}

func (r *Replier) OpenStream(ctx context.Context, opts platform.StreamOptions) (platform.Stream, error) {
	return nil, platform.ErrUnsupported
}

func (r *Replier) AskChoices(ctx context.Context, prompt string, choices []platform.Choice) error {
	lines := []string{prompt}
	for _, choice := range choices {
		lines = append(lines, strings.TrimSpace(choice.ID)+". "+strings.TrimSpace(choice.Label))
	}
	return r.SendText(ctx, strings.Join(lines, "\n"))
}

func (r *Replier) sendPlainText(ctx context.Context, plainText string, clientID string) error {
	req := &ilink.SendMessageRequest{
		Msg: ilink.SendMsg{
			FromUserID:   r.Client.BotID(),
			ToUserID:     r.ToUserID,
			ClientID:     clientID,
			MessageType:  ilink.MessageTypeBot,
			MessageState: ilink.MessageStateFinish,
			ItemList: []ilink.MessageItem{{
				Type:     ilink.ItemTypeText,
				TextItem: &ilink.TextItem{Text: plainText},
			}},
			ContextToken: r.ContextToken,
		},
		BaseInfo: ilink.BuildBaseInfo(),
	}
	resp, err := r.Client.SendMessage(ctx, req)
	if err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	if resp.Ret != 0 {
		return fmt.Errorf("send message failed: ret=%d errmsg=%s", resp.Ret, resp.ErrMsg)
	}
	log.Printf("[wechat] sent reply to %s (runes=%d)", r.ToUserID, utf8.RuneCountInString(plainText))
	return nil
}

// NewClientID 生成微信出站消息 client_id。
func NewClientID() string {
	return weclawClientIDPrefix + uuid.New().String()
}

func splitTextReplyChunks(text string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = defaultTextReplyChunkRunes
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return []string{""}
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return []string{text}
	}
	var chunks []string
	for _, block := range strings.Split(text, "\n") {
		chunks = appendTextBlock(chunks, block, maxRunes)
	}
	return chunks
}

func appendTextBlock(chunks []string, block string, maxRunes int) []string {
	if block == "" {
		return appendChunkWithSeparator(chunks, "", maxRunes)
	}
	for utf8.RuneCountInString(block) > maxRunes {
		part, rest := splitRunesAt(block, maxRunes)
		chunks = appendChunkWithSeparator(chunks, part, maxRunes)
		block = rest
	}
	return appendChunkWithSeparator(chunks, block, maxRunes)
}

func appendChunkWithSeparator(chunks []string, part string, maxRunes int) []string {
	if len(chunks) == 0 {
		return []string{part}
	}
	last := chunks[len(chunks)-1]
	candidate := last + "\n" + part
	if utf8.RuneCountInString(candidate) <= maxRunes {
		chunks[len(chunks)-1] = candidate
		return chunks
	}
	return append(chunks, part)
}

func splitRunesAt(text string, limit int) (string, string) {
	runes := []rune(text)
	return string(runes[:limit]), string(runes[limit:])
}
