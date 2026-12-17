package messaging

import (
	"strings"
	"testing"

	"github.com/TingRuDeng/weclaw/internal/antigravity"
)

func TestHumanizeAntigravityMobileError(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		raw      string
		terminal bool
		want     string
	}{
		{
			name:     "intermediate retry includes attempt",
			raw:      "API error (attempt 2): EOF",
			terminal: false,
			want:     "桌面端连接波动，正在自动重试（第 2 次）…",
		},
		{
			name:     "intermediate retry without attempt",
			raw:      "connection reset by peer",
			terminal: false,
			want:     "桌面端连接波动，正在自动重试…",
		},
		{
			name:     "terminal network error",
			raw:      "API error (attempt 3): 503 Service Unavailable",
			terminal: true,
			want:     "桌面端连接中断或超时，请稍后重试或到桌面端查看",
		},
		{
			name:     "terminal rate limit",
			raw:      "HTTP 429 rate limit exceeded",
			terminal: true,
			want:     "桌面端模型请求限流或配额不足，请稍后再试",
		},
		{
			name:     "terminal quota",
			raw:      "quota exhausted for model",
			terminal: true,
			want:     "桌面端模型请求限流或配额不足，请稍后再试",
		},
		{
			name:     "terminal auth error",
			raw:      "permission denied: project unavailable",
			terminal: true,
			want:     "桌面端登录状态或权限异常，请到桌面端确认",
		},
		{
			name:     "terminal unauthorized",
			raw:      "401 Unauthorized",
			terminal: true,
			want:     "桌面端登录状态或权限异常，请到桌面端确认",
		},
		{
			name:     "terminal json stack becomes generic",
			raw:      `{"error":{"message":"boom","stack":"Error: boom\n    at run (x.js:1:1)"}}`,
			terminal: true,
			want:     "桌面端执行遇到异常，请稍后重试或到桌面端查看",
		},
		{
			name:     "terminal chinese stays readable",
			raw:      "Antigravity 报告了一个错误",
			terminal: true,
			want:     "Antigravity 报告了一个错误",
		},
		{
			name:     "empty returns empty",
			raw:      "   ",
			terminal: true,
			want:     "",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := humanizeAntigravityMobileError(testCase.raw, testCase.terminal); got != testCase.want {
				t.Fatalf("humanizeAntigravityMobileError(%q, %v) = %q, want %q", testCase.raw, testCase.terminal, got, testCase.want)
			}
		})
	}
}

func TestProgressFromAntigravityEventsMergesRetryErrors(t *testing.T) {
	progress := progressFromAntigravityEvents([]antigravity.Event{
		{Kind: antigravity.EventProgress, Text: "已收到请求", Offset: 1},
		{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 2},
		{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 3},
		{Kind: antigravity.EventError, Text: "API error (attempt 3): 503 unavailable", Offset: 4},
	})
	want := []string{
		"已收到请求",
		"桌面端连接波动，正在自动重试（第 3 次）…",
	}
	if strings.Join(progress, "|") != strings.Join(want, "|") {
		t.Fatalf("progress = %#v, want %#v", progress, want)
	}
	for _, entry := range progress {
		if strings.Contains(entry, "API error") {
			t.Fatalf("raw api error leaked into progress: %#v", progress)
		}
	}

	snapshot := antigravitySnapshotFromConversation(
		antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_RUNNING"},
		antigravity.Baseline{
			FileID: "f1", Offset: 10,
			PendingEvents: []antigravity.Event{
				{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
				{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 2},
			},
		},
	)
	if len(snapshot.Progress) != 1 ||
		snapshot.Progress[0] != "桌面端连接波动，正在自动重试（第 2 次）…" {
		t.Fatalf("snapshot progress = %#v", snapshot.Progress)
	}
}

func TestApplyAntigravityObserveFriendlyErrorProgressAndTerminal(t *testing.T) {
	h := NewHandler(nil, nil)
	facade := h.ControlFacade()
	defer facade.Close()
	session := facade.session(controlSessionKey{Kind: ControlKindAntigravity, ID: "conv-a"})
	subscriber := &sessionSubscriber{events: make(chan SessionEvent, 64)}
	session.mu.Lock()
	session.nextSubscriber = 1
	session.subscribers[1] = subscriber
	session.mu.Unlock()

	state := facade.applyAntigravityObserve(session, antigravity.ObserveResult{
		Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_RUNNING"},
		NextFileID:   "f1", NextOffset: 10,
		Events: []antigravity.Event{
			{Kind: antigravity.EventTurnInput, Text: "问题", Offset: 1},
			{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 2},
			{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 3},
		},
	})
	if state.terminal {
		t.Fatal("running turn must not be terminal")
	}
	var progressEvents []map[string]any
	for {
		select {
		case event := <-subscriber.events:
			if event.Type == "turn.progress" {
				data, _ := event.Data.(map[string]any)
				progressEvents = append(progressEvents, data)
			}
			continue
		default:
		}
		break
	}
	if len(progressEvents) != 2 {
		t.Fatalf("progress events = %#v, want 2", progressEvents)
	}
	for _, data := range progressEvents {
		text, _ := data["text"].(string)
		if strings.Contains(text, "API error") {
			t.Fatalf("raw error broadcast to mobile: %#v", data)
		}
		list, _ := data["progress"].([]string)
		if len(list) != 1 || list[0] != text {
			t.Fatalf("progress array = %#v, text = %q", list, text)
		}
	}
	last := progressEvents[len(progressEvents)-1]
	if last["text"] != "桌面端连接波动，正在自动重试（第 2 次）…" || last["error"] != true {
		t.Fatalf("last progress = %#v", last)
	}
	session.mu.Lock()
	sessionProgress := append([]string(nil), session.agProgress...)
	session.mu.Unlock()
	if len(sessionProgress) != 1 || sessionProgress[0] != last["text"] {
		t.Fatalf("session agProgress = %#v", sessionProgress)
	}

	terminalState := facade.applyAntigravityObserve(session, antigravity.ObserveResult{
		Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		NextFileID:   "f1", NextOffset: 10,
	})
	if !terminalState.terminal {
		t.Fatal("idle turn must be terminal")
	}
	var terminal map[string]any
	for {
		select {
		case event := <-subscriber.events:
			if event.Type == "turn.terminal" {
				terminal, _ = event.Data.(map[string]any)
			}
			continue
		default:
		}
		break
	}
	if terminal == nil {
		t.Fatal("missing turn.terminal")
	}
	if terminal["error"] != "桌面端连接中断或超时，请稍后重试或到桌面端查看" {
		t.Fatalf("terminal error = %#v", terminal)
	}
}
