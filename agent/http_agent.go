package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/observability"
)

const (
	DefaultHTTPTimeout               = 180 * time.Second
	maxHTTPAgentResponseBytes        = 8 * 1024 * 1024
	maxHTTPAgentRequestBytes         = 36 * 1024 * 1024
	defaultHTTPAgentMaxConversations = 256
	defaultHTTPAgentHistoryTTL       = 24 * time.Hour
)

// ChatMessage represents a single message in a conversation.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type httpConversationHistory struct {
	messages []ChatMessage
	lastUsed time.Time
}

type httpRequestMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

// HTTPAgent is an OpenAI-compatible chat completions API client.
type HTTPAgent struct {
	endpoint         string
	apiKey           string
	headers          map[string]string
	model            string
	systemPrompt     string
	httpClient       *http.Client
	mu               sync.Mutex
	history          map[string]httpConversationHistory
	maxHistory       int
	maxConversations int
	historyTTL       time.Duration
	now              func() time.Time
}

// HTTPAgentConfig holds configuration for the HTTP agent.
type HTTPAgentConfig struct {
	Endpoint     string
	APIKey       string
	Headers      map[string]string
	Model        string
	SystemPrompt string
	MaxHistory   int
	Timeout      time.Duration
}

// NewHTTPAgent creates a new OpenAI-compatible HTTP agent.
func NewHTTPAgent(cfg HTTPAgentConfig) (*HTTPAgent, error) {
	if cfg.MaxHistory < 0 {
		return nil, fmt.Errorf("max_history must be >= 0")
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("timeout must be >= 0")
	}
	if cfg.MaxHistory == 0 {
		cfg.MaxHistory = 20
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultHTTPTimeout
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-4o-mini"
	}
	return &HTTPAgent{
		endpoint:         cfg.Endpoint,
		apiKey:           cfg.APIKey,
		headers:          cfg.Headers,
		model:            cfg.Model,
		systemPrompt:     cfg.SystemPrompt,
		httpClient:       &http.Client{Timeout: cfg.Timeout},
		history:          make(map[string]httpConversationHistory),
		maxHistory:       cfg.MaxHistory,
		maxConversations: defaultHTTPAgentMaxConversations,
		historyTTL:       defaultHTTPAgentHistoryTTL,
		now:              time.Now,
	}, nil
}

// Info returns metadata about this agent.
func (a *HTTPAgent) Info() AgentInfo {
	return AgentInfo{
		Name:    "http",
		Type:    "http",
		Model:   a.model,
		Command: a.endpoint,
	}
}

// SetCwd is a no-op for HTTP agents (they have no working directory).
func (a *HTTPAgent) SetCwd(_ string) {}

// ResetSession clears the conversation history for the given conversationID.
// HTTP agents have no server-side session ID, so an empty string is returned.
func (a *HTTPAgent) ResetSession(_ context.Context, conversationID string) (string, error) {
	a.mu.Lock()
	delete(a.history, conversationID)
	a.mu.Unlock()
	return "", nil
}

var _ MultimodalAgent = (*HTTPAgent)(nil)

// Chat sends a message to the OpenAI-compatible API and returns the response.
func (a *HTTPAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	return a.chatInput(ctx, conversationID, MessageInput{Text: message})
}

// ChatInput sends one turn with optional local images as OpenAI image_url parts.
func (a *HTTPAgent) ChatInput(ctx context.Context, conversationID string, input MessageInput) (string, error) {
	return a.chatInput(ctx, conversationID, input)
}

func (a *HTTPAgent) chatInput(ctx context.Context, conversationID string, input MessageInput) (string, error) {
	a.mu.Lock()
	now := a.now()
	a.expireIdleHistoryLocked(now)
	historyMessages := append([]ChatMessage(nil), a.history[conversationID].messages...)
	if history, ok := a.history[conversationID]; ok {
		history.lastUsed = now
		a.history[conversationID] = history
	}
	a.mu.Unlock()

	userContent, err := a.buildUserContent(input)
	if err != nil {
		return "", err
	}
	messages := make([]httpRequestMessage, 0, len(historyMessages)+2)
	if a.systemPrompt != "" {
		messages = append(messages, httpRequestMessage{Role: "system", Content: a.systemPrompt})
	}
	for _, message := range historyMessages {
		messages = append(messages, httpRequestMessage{Role: message.Role, Content: message.Content})
	}
	messages = append(messages, httpRequestMessage{Role: "user", Content: userContent})

	reqBody := map[string]interface{}{
		"model":    a.model,
		"messages": messages,
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}
	if len(data) > maxHTTPAgentRequestBytes {
		return "", fmt.Errorf("HTTP agent request body is too large: %d > %d bytes", len(data), maxHTTPAgentRequestBytes)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if a.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.apiKey)
	}
	for k, v := range a.headers {
		req.Header.Set(k, v)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP request: %w", err)
	}
	defer resp.Body.Close()

	body, err := readHTTPAgentBody(resp, maxHTTPAgentResponseBytes)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("API error HTTP %d: %s", resp.StatusCode, observability.SanitizeText(string(body)))
	}

	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}

	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices in response")
	}

	reply := result.Choices[0].Message.Content

	// 只保存轻量文本历史，绝不把 base64 或图片原文写入内存历史。
	a.mu.Lock()
	now = a.now()
	a.expireIdleHistoryLocked(now)
	history := a.history[conversationID]
	history.messages = append(history.messages,
		ChatMessage{Role: "user", Content: httpHistoryUserContent(input)},
		ChatMessage{Role: "assistant", Content: reply},
	)
	// Trim history
	if len(history.messages) > a.maxHistory*2 {
		history.messages = history.messages[len(history.messages)-a.maxHistory*2:]
	}
	history.lastUsed = now
	a.history[conversationID] = history
	a.evictOverflowHistoryLocked(conversationID)
	a.mu.Unlock()

	return reply, nil
}

// buildUserContent 保持纯文本为字符串；图片轮次使用 OpenAI 兼容内容数组。
func (a *HTTPAgent) buildUserContent(input MessageInput) (interface{}, error) {
	if !input.HasImages() {
		return input.Text, nil
	}
	parts := make([]map[string]interface{}, 0, len(input.Images)+1)
	if strings.TrimSpace(input.Text) != "" {
		parts = append(parts, map[string]interface{}{"type": "text", "text": input.Text})
	}
	for _, image := range input.Images {
		data, mimeType, err := readInlineImageFile(image.Path, maxHTTPAgentRequestBytes)
		if err != nil {
			if errors.Is(err, errInlineImageTooLarge) {
				return nil, fmt.Errorf("HTTP agent request body is too large: %w", err)
			}
			return nil, fmt.Errorf("read image %q: %w", inlineImageDisplayName(image), err)
		}
		parts = append(parts, map[string]interface{}{
			"type": "image_url",
			"image_url": map[string]string{
				"url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
			},
		})
	}
	return parts, nil
}

// httpHistoryUserContent 只把原文本和图片文件名摘要写入历史。
func httpHistoryUserContent(input MessageInput) string {
	if !input.HasImages() {
		return input.Text
	}
	names := make([]string, 0, len(input.Images))
	for _, image := range input.Images {
		names = append(names, inlineImageDisplayName(image))
	}
	placeholder := fmt.Sprintf("[附带 %d 张图片: %s]", len(input.Images), strings.Join(names, ", "))
	if text := strings.TrimSpace(input.Text); text != "" {
		return text + "\n" + placeholder
	}
	return placeholder
}

// readHTTPAgentBody 限制 HTTP Agent 响应体大小，避免异常服务端拖垮内存。
func readHTTPAgentBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("HTTP agent response is too large: %d > %d", resp.ContentLength, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("HTTP agent response exceeds %d bytes", maxBytes)
	}
	return data, nil
}

func (a *HTTPAgent) expireIdleHistoryLocked(now time.Time) {
	for conversationID, history := range a.history {
		if !now.Before(history.lastUsed.Add(a.historyTTL)) {
			delete(a.history, conversationID)
		}
	}
}

func (a *HTTPAgent) evictOverflowHistoryLocked(preserveConversationID string) {
	for len(a.history) > a.maxConversations {
		oldestID := ""
		var oldestTime time.Time
		for conversationID, history := range a.history {
			if conversationID == preserveConversationID && len(a.history) > 1 {
				continue
			}
			if oldestID == "" || history.lastUsed.Before(oldestTime) ||
				history.lastUsed.Equal(oldestTime) && conversationID < oldestID {
				oldestID = conversationID
				oldestTime = history.lastUsed
			}
		}
		if oldestID == "" {
			return
		}
		delete(a.history, oldestID)
	}
}
