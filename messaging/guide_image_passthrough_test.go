package messaging

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

type sequencingMultimodalAgent struct {
	fakeAgent
	mu       sync.Mutex
	inputs   []agent.MessageInput
	call     int
	entered  chan int
	releases []chan struct{}
}

func newSequencingMultimodalAgent() *sequencingMultimodalAgent {
	return &sequencingMultimodalAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		entered:   make(chan int, 4),
		releases:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
}

func (a *sequencingMultimodalAgent) ChatInput(_ context.Context, _ string, input agent.MessageInput) (string, error) {
	a.mu.Lock()
	index := a.call
	a.call++
	release := a.releases[index]
	a.inputs = append(a.inputs, cloneAgentMessageInput(input))
	a.mu.Unlock()
	a.entered <- index
	<-release
	return fmt.Sprintf("第%d条结果", index+1), nil
}

func (a *sequencingMultimodalAgent) ChatInputWithProgressEvents(ctx context.Context, conversationID string, input agent.MessageInput, _ func(agent.ProgressEvent)) (string, error) {
	return a.ChatInput(ctx, conversationID, input)
}

func (a *sequencingMultimodalAgent) capturedInputs() []agent.MessageInput {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([]agent.MessageInput, 0, len(a.inputs))
	for _, input := range a.inputs {
		result = append(result, cloneAgentMessageInput(input))
	}
	return result
}

func waitForAgentCall(t *testing.T, entered <-chan int, want int) {
	t.Helper()
	select {
	case got := <-entered:
		if got != want {
			t.Fatalf("agent call index=%d, want %d", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("未等到第 %d 次 Agent 调用", want+1)
	}
}

// TestLocalGuideCarriesImagesAndPreservesPureImageText 验证本地任务替换时
// 冻结的 MessageInput 与图片租约完整移交，纯图片不会把展示文案写入模型输入。
func TestLocalGuideCarriesImagesAndPreservesPureImageText(t *testing.T) {
	for _, test := range []struct {
		name     string
		text     string
		wantText string
	}{
		{name: "pure image", text: "", wantText: ""},
		{name: "image with text", text: "请看这张图", wantText: "请看这张图"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := NewHandler(nil, nil)
			ag := newSequencingMultimodalAgent()
			h.SetDefaultAgent("codex", ag)
			h.SetProgressConfig(progressOffConfig())
			reply := platformtest.NewReplier(platform.Capabilities{Text: true})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			request := func(message string, input agent.MessageInput, lease *stagedImageLease, clientID string) agentMessageRequest {
				return agentMessageRequest{
					ctx: ctx, platformName: platform.PlatformWeChat, userID: "user-1", routeUserID: "user-1",
					reply: reply, name: "codex", message: message, input: input,
					imageLease: lease, clientID: clientID,
				}
			}
			firstLease, firstPath := newQueuedImageLeaseFixture(t)
			h.sendToNamedAgent(request(agentTaskDisplayMessage("", testImageInput(firstPath)), testImageInput(firstPath), firstLease, "client-1"))
			firstLease.release()
			waitForAgentCall(t, ag.entered, 0)

			lease, path := newQueuedImageLeaseFixture(t)
			input := testImageInput(path)
			input.Text = test.text
			h.sendToNamedAgent(request(agentTaskDisplayMessage(test.text, input), input, lease, "client-2"))
			lease.release()

			guideDone := make(chan struct{})
			go func() {
				h.handleGuideCommand(taskCommandRequest{
					ctx: ctx, platformName: platform.PlatformWeChat,
					actorUserID: "user-1", routeUserID: "user-1", reply: reply,
				})
				close(guideDone)
			}()
			key := h.agentExecutionKeyForRoute("user-1", "user-1", "codex", ag)
			waitUntil(t, func() bool {
				task, ok := h.activeTask(key)
				if !ok {
					return false
				}
				task.mu.Lock()
				defer task.mu.Unlock()
				return task.detached
			})
			close(ag.releases[0])
			waitForAgentCall(t, ag.entered, 1)

			inputs := ag.capturedInputs()
			if len(inputs) != 2 {
				t.Fatalf("captured inputs=%d, want 2", len(inputs))
			}
			if got := inputs[1].Text; got != test.wantText {
				t.Fatalf("guide input text=%q, want %q", got, test.wantText)
			}
			if len(inputs[1].Images) != 1 || inputs[1].Images[0].Path != path {
				t.Fatalf("guide images=%#v, want staged path %q", inputs[1].Images, path)
			}
			if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
				t.Fatalf("guide 移交后图片不可读: %v", err)
			}

			close(ag.releases[1])
			select {
			case <-guideDone:
			case <-ctx.Done():
				t.Fatal("guide 命令未返回")
			}
			waitUntil(t, func() bool {
				return h.ActiveTaskCount() == 0
			})
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("任务结束后图片未删除: %v", err)
			}
		})
	}
}

type imageReadingGuideAgent struct {
	*fakeCodexLiveAgent
	mu      sync.Mutex
	message string
	images  []agent.ImageInput
	readErr error
}

func (a *imageReadingGuideAgent) SteerCodexInput(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
	a.mu.Lock()
	a.message = req.Message
	a.images = append([]agent.ImageInput(nil), req.Images...)
	for _, image := range req.Images {
		if _, err := os.ReadFile(image.Path); err != nil {
			a.readErr = err
		}
	}
	a.mu.Unlock()
	return a.fakeCodexLiveAgent.SteerCodexInput(ctx, req)
}

func (a *imageReadingGuideAgent) snapshot() (string, []agent.ImageInput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.message, append([]agent.ImageInput(nil), a.images...), a.readErr
}

// TestExternalGuideCarriesImageInputWithEmptyText 验证外部 Codex turn 的
// /guide 透传图片与空文本，并在提交结束后释放租约。
func TestExternalGuideCarriesImageInputWithEmptyText(t *testing.T) {
	h, base, _, route := liveMessageFixture(t, true)
	ag := &imageReadingGuideAgent{fakeCodexLiveAgent: base}
	h.agents["codex"] = ag
	h.defaultName = "codex"
	if _, _, started := h.beginActiveTask(context.Background(), route.conversationID, activeTaskMeta{
		owner: "user-1", runtimeOwner: agent.CodexRuntimeWeClaw,
		codexThreadID: "thread-1", codexTurnID: "turn-old",
	}); !started {
		t.Fatal("external task was not started")
	}

	lease, path := newQueuedImageLeaseFixture(t)
	if !h.storePendingGuide(route.conversationID, pendingAgentTask{
		message: "用户发送了 1 张图片", input: testImageInput(path),
		imageLease: lease, release: lease.release,
	}) {
		t.Fatal("store pending guide failed")
	}

	text, handled := h.steerPendingGuideToExternalCodex(externalCodexTaskCommand{
		ctx: context.Background(), key: route.conversationID, agentName: "codex", actor: "user-1",
	})
	if !handled {
		t.Fatalf("guide not handled: %q", text)
	}
	message, images, readErr := ag.snapshot()
	if readErr != nil {
		t.Fatalf("steer 时图片不可读: %v", readErr)
	}
	if message != "" {
		t.Fatalf("纯图片 guide message=%q, want empty", message)
	}
	if len(images) != 1 || images[0].Path != path {
		t.Fatalf("guide images=%#v, want %q", images, path)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("guide 提交后图片未删除: %v", err)
	}
}
