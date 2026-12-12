package platformtest

import (
	"context"
	"sync"

	"github.com/fastclaw-ai/weclaw/platform"
)

// Replier 是测试用回复器，记录业务层发出的所有回复意图。
type Replier struct {
	textsMu         sync.RWMutex
	typingMu        sync.RWMutex
	Caps            platform.Capabilities
	Texts           []string
	Images          []string
	Files           []string
	TypingStates    []bool
	Choices         []ChoiceRequest
	Stream          *Stream
	StreamOpened    chan struct{}
	OpenStreamErr   error
	OpenStreamCalls int
	streamOnce      sync.Once
	choiceSignal    chan struct{}
}

// ChoiceRequest 记录一次 AskChoices 调用。
type ChoiceRequest struct {
	Prompt  string
	Choices []platform.Choice
}

// NewReplier 创建测试回复器。
func NewReplier(caps platform.Capabilities) *Replier {
	return &Replier{Caps: caps, Stream: &Stream{}, StreamOpened: make(chan struct{}), choiceSignal: make(chan struct{}, 1)}
}

func (r *Replier) Capabilities() platform.Capabilities {
	return r.Caps
}

func (r *Replier) SendText(ctx context.Context, text string) error {
	r.textsMu.Lock()
	defer r.textsMu.Unlock()
	r.Texts = append(r.Texts, text)
	return nil
}

// TextsSnapshot 返回并发安全的文本回复副本，供异步回复测试轮询。
func (r *Replier) TextsSnapshot() []string {
	r.textsMu.RLock()
	defer r.textsMu.RUnlock()
	return append([]string(nil), r.Texts...)
}

func (r *Replier) SendImage(ctx context.Context, localPath string) error {
	r.Images = append(r.Images, localPath)
	return nil
}

func (r *Replier) SendFile(ctx context.Context, localPath string) error {
	r.Files = append(r.Files, localPath)
	return nil
}

func (r *Replier) Typing(ctx context.Context, on bool) error {
	r.typingMu.Lock()
	defer r.typingMu.Unlock()
	r.TypingStates = append(r.TypingStates, on)
	return nil
}

// TypingStatesSnapshot 返回并发安全的输入状态副本，供异步进度测试读取。
func (r *Replier) TypingStatesSnapshot() []bool {
	r.typingMu.RLock()
	defer r.typingMu.RUnlock()
	return append([]bool(nil), r.TypingStates...)
}

func (r *Replier) OpenStream(ctx context.Context, opts platform.StreamOptions) (platform.Stream, error) {
	r.OpenStreamCalls++
	if r.OpenStreamErr != nil {
		return nil, r.OpenStreamErr
	}
	r.Stream.Options = opts
	r.streamOnce.Do(func() { close(r.StreamOpened) })
	return r.Stream, nil
}

// ChoicesSignal 在每次 AskChoices 后发出信号，供异步测试等待而不轮询。
func (r *Replier) ChoicesSignal() <-chan struct{} {
	return r.choiceSignal
}

// ChoicesSnapshot 返回并发安全的交互卡请求副本，供异步审批/问答测试轮询。
func (r *Replier) ChoicesSnapshot() []ChoiceRequest {
	r.textsMu.RLock()
	defer r.textsMu.RUnlock()
	return append([]ChoiceRequest(nil), r.Choices...)
}

func (r *Replier) AskChoices(ctx context.Context, prompt string, choices []platform.Choice) error {
	r.textsMu.Lock()
	r.Choices = append(r.Choices, ChoiceRequest{Prompt: prompt, Choices: append([]platform.Choice(nil), choices...)})
	r.textsMu.Unlock()
	select {
	case r.choiceSignal <- struct{}{}:
	default:
	}
	return nil
}

// Stream 是测试用流式回复器。
type Stream struct {
	mu          sync.Mutex
	Options     platform.StreamOptions
	Updates     []string
	Completed   string
	Failed      string
	UpdateErr   error
	CompleteErr error
	FailErr     error
}

func (s *Stream) Update(ctx context.Context, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.UpdateErr != nil {
		return s.UpdateErr
	}
	s.Updates = append(s.Updates, content)
	return nil
}

// UpdatesSnapshot 返回并发安全的流更新副本，供异步进度测试轮询。
func (s *Stream) UpdatesSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.Updates...)
}

func (s *Stream) Complete(ctx context.Context, finalContent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.CompleteErr != nil {
		return s.CompleteErr
	}
	s.Completed = finalContent
	return nil
}

func (s *Stream) Fail(ctx context.Context, errText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailErr != nil {
		return s.FailErr
	}
	s.Failed = errText
	return nil
}

// Platform 是测试用平台，会按给定顺序同步分发消息。
type Platform struct {
	Account  string
	Caps     platform.Capabilities
	Messages []platform.IncomingMessage
	Reply    platform.Replier
}

// NewPlatform 创建默认微信测试平台。
func NewPlatform(accountID string, messages []platform.IncomingMessage, reply platform.Replier) *Platform {
	return &Platform{
		Account:  accountID,
		Caps:     platform.Capabilities{Text: true},
		Messages: append([]platform.IncomingMessage(nil), messages...),
		Reply:    reply,
	}
}

func (p *Platform) Name() platform.PlatformName {
	return platform.PlatformWeChat
}

func (p *Platform) AccountID() string {
	return p.Account
}

func (p *Platform) Capabilities() platform.Capabilities {
	return p.Caps
}

func (p *Platform) Run(ctx context.Context, dispatch platform.DispatchFunc) error {
	for _, msg := range p.Messages {
		dispatch(ctx, msg, p.Reply)
	}
	return nil
}
