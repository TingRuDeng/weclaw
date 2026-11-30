package messaging

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

type fakeMultimodalAgent struct {
	fakeAgent
	captureMu sync.Mutex
	inputs    []agent.MessageInput
	entered   chan struct{}
	release   <-chan struct{}
	enterOnce sync.Once
}

func (a *fakeMultimodalAgent) ChatInput(_ context.Context, _ string, input agent.MessageInput) (string, error) {
	a.captureMu.Lock()
	a.inputs = append(a.inputs, input)
	entered := a.entered
	release := a.release
	a.captureMu.Unlock()
	if entered != nil {
		a.enterOnce.Do(func() { close(entered) })
	}
	if release != nil {
		<-release
	}
	return a.reply, nil
}

func (a *fakeMultimodalAgent) ChatInputWithProgressEvents(ctx context.Context, conversationID string, input agent.MessageInput, _ func(agent.ProgressEvent)) (string, error) {
	return a.ChatInput(ctx, conversationID, input)
}

func (a *fakeMultimodalAgent) capturedInputs() []agent.MessageInput {
	a.captureMu.Lock()
	defer a.captureMu.Unlock()
	return append([]agent.MessageInput(nil), a.inputs...)
}

func testPNG(size int) []byte {
	data := make([]byte, size)
	if size < 8 {
		data = make([]byte, 8)
	}
	copy(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	return data
}

func testJPEG(size int) []byte {
	data := make([]byte, size)
	if size < 3 {
		data = make([]byte, 3)
	}
	copy(data, []byte{0xff, 0xd8, 0xff})
	for index := 3; index < len(data); index++ {
		data[index] = 0x20
	}
	return data
}

func testGIF(size int) []byte {
	data := make([]byte, size)
	if size < 6 {
		data = make([]byte, 6)
	}
	copy(data, []byte("GIF89a"))
	return data
}

func testWebP(size int) []byte {
	data := make([]byte, size)
	if size < 16 {
		data = make([]byte, 16)
	}
	copy(data[:4], []byte("RIFF"))
	copy(data[8:12], []byte("WEBP"))
	copy(data[12:16], []byte("VP8 "))
	return data
}

func writeIncomingImageTestFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write image fixture: %v", err)
	}
	return path
}

func newImageTestHandler(t *testing.T, ag agent.Agent, saveDir string) *Handler {
	t.Helper()
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("mock", ag)
	if saveDir != "" {
		h.SetSaveDir(saveDir)
	}
	return h
}

func incomingImageAttachments(paths ...string) []platform.Attachment {
	attachments := make([]platform.Attachment, 0, len(paths))
	for index, path := range paths {
		attachments = append(attachments, platform.Attachment{
			Kind: platform.AttachmentImage, Path: path, FileName: filepath.Base(path),
			Metadata: map[string]string{"temporary": "true"},
		})
		_ = index
	}
	return attachments
}

func waitForImageTaskIdle(t *testing.T, h *Handler) {
	t.Helper()
	waitForHandlerTasksIdle(t, h)
}

func assertNoStagedImages(t *testing.T, baseDir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(baseDir, "incoming-images", "*"))
	if err != nil {
		t.Fatalf("glob staged images: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("staged image directories leaked: %#v", matches)
	}
}

func TestHandlePlatformMessageMultimodalReceivesAllImages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	first := writeIncomingImageTestFile(t, "first.png", testPNG(256))
	second := writeIncomingImageTestFile(t, "second.jpg", testJPEG(512))
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om_multi_image",
		Text: "看看这两张图", Attachments: incomingImageAttachments(first, second),
	}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)

	inputs := ag.capturedInputs()
	if len(inputs) != 1 {
		t.Fatalf("multimodal calls=%d, want 1", len(inputs))
	}
	input := inputs[0]
	if input.Text != "看看这两张图" || len(input.Images) != 2 {
		t.Fatalf("input=%#v, want text and two images", input)
	}
	if input.Images[0].MIMEType != "image/png" || input.Images[1].MIMEType != "image/jpeg" {
		t.Fatalf("mime types=%#v", input.Images)
	}
	for _, image := range input.Images {
		if image.SizeBytes <= 0 || !strings.HasPrefix(image.Digest, "sha256:") {
			t.Fatalf("image metadata=%#v", image)
		}
		if _, err := os.Stat(image.Path); !os.IsNotExist(err) {
			t.Fatalf("task image copy %q should be released after terminal: %v", image.Path, err)
		}
	}
	for _, source := range []string{first, second} {
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			t.Fatalf("temporary source %q should be removed after staging: %v", source, err)
		}
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}

func TestHandlePlatformMessageAcceptsWebPImage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "photo.webp", testWebP(256))
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformWeChat, UserID: "user-1", MessageID: "msg-webp-image",
		Attachments: incomingImageAttachments(path),
	}, "user-1"), reply)
	waitForImageTaskIdle(t, h)

	inputs := ag.capturedInputs()
	if len(inputs) != 1 || len(inputs[0].Images) != 1 || inputs[0].Images[0].MIMEType != "image/webp" {
		t.Fatalf("inputs=%#v, want webp image", inputs)
	}
}

func TestHandlePlatformMessageImageOnlyGoesToDefaultAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "screenshot.png", testPNG(128))
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformWeChat, UserID: "user-1", MessageID: "msg-image-only",
		Attachments: incomingImageAttachments(path),
	}, "user-1"), reply)
	waitForImageTaskIdle(t, h)

	inputs := ag.capturedInputs()
	if len(inputs) != 1 || inputs[0].Text != "" || len(inputs[0].Images) != 1 {
		t.Fatalf("inputs=%#v, want image-only multimodal call", inputs)
	}
}

func TestHandlePlatformMessageArchivesImagesAndStillSendsToAgent(t *testing.T) {
	saveDir := t.TempDir()
	first := writeIncomingImageTestFile(t, "archive-a.png", testPNG(64))
	second := writeIncomingImageTestFile(t, "archive-b.gif", testGIF(64))
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, saveDir)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformWeChat, UserID: "user-1", MessageID: "msg-archive-images",
		Text: "归档并看图", Attachments: incomingImageAttachments(first, second),
	}, "user-1"), reply)
	waitForImageTaskIdle(t, h)

	inputs := ag.capturedInputs()
	if len(inputs) != 1 || len(inputs[0].Images) != 2 {
		t.Fatalf("inputs=%#v, want archived images also delivered to agent", inputs)
	}
	archives, err := filepath.Glob(filepath.Join(saveDir, "*.png"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("png archives=%#v err=%v", archives, err)
	}
	gifs, err := filepath.Glob(filepath.Join(saveDir, "*.gif"))
	if err != nil || len(gifs) != 1 {
		t.Fatalf("gif archives=%#v err=%v", gifs, err)
	}
	sidecars, err := filepath.Glob(filepath.Join(saveDir, artifactSidecarSuffixGlob()))
	if err != nil || len(sidecars) != 2 {
		t.Fatalf("sidecars=%#v err=%v", sidecars, err)
	}
	assertNoStagedImages(t, saveDir)
}

func TestHandlePlatformMessageImageOnlyWithSaveDirStillReachesAgent(t *testing.T) {
	saveDir := t.TempDir()
	path := writeIncomingImageTestFile(t, "silent.png", testPNG(64))
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, saveDir)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "msg-silent-archive",
		Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)

	inputs := ag.capturedInputs()
	if len(inputs) != 1 || inputs[0].Text != "" || len(inputs[0].Images) != 1 {
		t.Fatalf("inputs=%#v, want silent image still analyzed by agent", inputs)
	}
	archives, err := filepath.Glob(filepath.Join(saveDir, "*.png"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives=%#v err=%v", archives, err)
	}
}

func artifactSidecarSuffixGlob() string {
	return "*" + artifactSidecarSuffix
}

func TestHandlePlatformMessageReadsTaskCopyAfterDispatchSourceRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	source := writeIncomingImageTestFile(t, "async.png", testPNG(1024))
	release := make(chan struct{})
	ag := &fakeMultimodalAgent{
		fakeAgent: fakeAgent{reply: "ok"},
		entered:   make(chan struct{}),
		release:   release,
	}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om_async_image",
		Attachments: []platform.Attachment{{
			Kind: platform.AttachmentImage, Path: source, FileName: "async.png",
		}},
	}, "ou_user"), reply)

	select {
	case <-ag.entered:
	case <-context.Background().Done():
	}
	if err := os.Remove(source); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove platform source: %v", err)
	}
	inputs := ag.capturedInputs()
	if len(inputs) != 1 || len(inputs[0].Images) != 1 {
		t.Fatalf("inputs=%#v, want async task copy", inputs)
	}
	path := inputs[0].Images[0].Path
	if data, err := os.ReadFile(path); err != nil || len(data) != 1024 {
		t.Fatalf("async task copy read err=%v len=%d", err, len(data))
	}
	close(release)
	waitForImageTaskIdle(t, h)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("task copy %q should be removed after terminal: %v", path, err)
	}
}

func TestPreparePlatformAttachmentsRejectsInvalidImages(t *testing.T) {
	valid := func(size int) []byte { return testPNG(size) }
	cases := []struct {
		name        string
		attachments func(t *testing.T) []platform.Attachment
		want        string
	}{
		{
			name: "too many images",
			attachments: func(t *testing.T) []platform.Attachment {
				paths := make([]string, 0, 5)
				for index := 0; index < 5; index++ {
					paths = append(paths, writeIncomingImageTestFile(t, fmt.Sprintf("%d.png", index), valid(64)))
				}
				return incomingImageAttachments(paths...)
			},
			want: "最多支持 4 张图片",
		},
		{
			name: "single image too large",
			attachments: func(t *testing.T) []platform.Attachment {
				return incomingImageAttachments(writeIncomingImageTestFile(t, "large.png", valid(9*1024*1024)))
			},
			want: "单张图片不能超过 8 MiB",
		},
		{
			name: "total images too large",
			attachments: func(t *testing.T) []platform.Attachment {
				paths := make([]string, 0, 4)
				for index := 0; index < 4; index++ {
					paths = append(paths, writeIncomingImageTestFile(t, fmt.Sprintf("%d.png", index), valid(7*1024*1024)))
				}
				return incomingImageAttachments(paths...)
			},
			want: "图片总量不能超过 24 MiB",
		},
		{
			name: "svg rejected",
			attachments: func(t *testing.T) []platform.Attachment {
				return incomingImageAttachments(writeIncomingImageTestFile(t, "vector.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)))
			},
			want: "不支持的文件格式",
		},
		{
			name: "later invalid image rejects whole message",
			attachments: func(t *testing.T) []platform.Attachment {
				first := writeIncomingImageTestFile(t, "valid.png", valid(64))
				second := writeIncomingImageTestFile(t, "invalid.png", []byte("not an image"))
				return incomingImageAttachments(first, second)
			},
			want: "不支持的文件格式",
		},
		{
			name: "symlink rejected",
			attachments: func(t *testing.T) []platform.Attachment {
				target := writeIncomingImageTestFile(t, "target.png", valid(64))
				link := filepath.Join(t.TempDir(), "link.png")
				if err := os.Symlink(target, link); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				return incomingImageAttachments(link)
			},
			want: "符号链接",
		},
		{
			name: "non image rejected",
			attachments: func(t *testing.T) []platform.Attachment {
				return incomingImageAttachments(writeIncomingImageTestFile(t, "text.png", []byte("not an image")))
			},
			want: "不支持的文件格式",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			saveDir := t.TempDir()
			ag := &fakeAgent{reply: "ok"}
			h := newImageTestHandler(t, ag, saveDir)
			reply := platformtest.NewReplier(platform.Capabilities{Text: true})
			h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
				Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-invalid-image",
				Attachments: testCase.attachments(t),
			}, "ou_user"), reply)
			waitForImageTaskIdle(t, h)
			if ag.wasChatCalled() {
				t.Fatal("invalid image message must not reach the agent")
			}
			if !containsText(reply.Texts, testCase.want) {
				t.Fatalf("replies=%#v, want %q", reply.Texts, testCase.want)
			}
			assertNoStagedImages(t, saveDir)
		})
	}
}

func TestTextDedupIncludesImageDigestsWithoutMessageID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	ag := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "ok"}}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	for index, data := range [][]byte{testPNG(128), testJPEG(128)} {
		path := writeIncomingImageTestFile(t, fmt.Sprintf("shot-%d.bin", index), data)
		h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
			Platform: platform.PlatformFeishu, UserID: "ou_user",
			Attachments: incomingImageAttachments(path),
		}, "ou_user"), reply)
		waitForImageTaskIdle(t, h)
	}
	if inputs := ag.capturedInputs(); len(inputs) != 2 {
		t.Fatalf("multimodal calls=%d, want two distinct screenshots", len(inputs))
	}
}

func TestAgentPrefixOnlyImageMessageTargetsNamedAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "prefix.png", testPNG(128))
	defaultAgent := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "default"}}
	namedAgent := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "named", info: agent.AgentInfo{Name: "claude", Type: "test"}}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("mock", defaultAgent)
	h.SetAgentMetas([]AgentMeta{{Name: "claude", Type: "test"}})
	h.mu.Lock()
	h.agents["claude"] = namedAgent
	h.mu.Unlock()
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-prefix-image",
		Text: "/cc", Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)

	if defaultAgent.capturedInputs() != nil {
		t.Fatal("/cc + image must not switch default or reach default agent")
	}
	inputs := namedAgent.capturedInputs()
	if len(inputs) != 1 || len(inputs[0].Images) != 1 {
		t.Fatalf("named inputs=%#v, want image delivered to /cc agent", inputs)
	}
	if got := h.defaultAgentNameForRoute("ou_user", platform.PlatformFeishu, "test-account"); got != "mock" {
		t.Fatalf("default agent=%q, want mock unchanged", got)
	}
}

func TestCodexPrefixOnlyImageRoutesToCodexWithoutSwitchingDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "codex.png", testPNG(128))
	workspace := t.TempDir()
	codex := newFakeCodexLiveAgent(agent.CodexRuntimeWeClaw, agent.CodexThreadState{ThreadID: "thread-1", Model: "gpt-test"})
	defaultAgent := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "default"}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("mock", defaultAgent)
	h.RegisterInitialDefaultAgent("codex", codex)
	h.SetAgentWorkDirs(map[string]string{"codex": workspace})
	h.ensureCodexSessions().setThread(codexBindingKey("ou_user", "codex"), workspace, "thread-1")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-cx-image",
		Text: "/cx", Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)

	if defaultAgent.capturedInputs() != nil {
		t.Fatal("/cx + image must not fall back to default agent")
	}
	codex.mu.Lock()
	turnReq := codex.lastTurnReq
	codex.mu.Unlock()
	if len(turnReq.Images) != 1 || turnReq.Message != "" {
		t.Fatalf("codex turn=%#v, want image-only localImage input", turnReq)
	}
	if got := h.defaultAgentNameForRoute("ou_user", platform.PlatformFeishu, "test-account"); got != "mock" {
		t.Fatalf("default agent=%q, want mock unchanged", got)
	}
}

func TestCodexPreflightSteerCarriesLocalImage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	h, ag, opts, route := liveMessageFixture(t, true)
	task, _, _ := h.beginActiveTask(context.Background(), route.conversationID, activeTaskMeta{
		owner: "user-1", routeUserID: "user-1", agentName: "codex", codexThreadID: "thread-1",
	})
	defer task.cancel()
	opts.message = "用户发送了 1 张图片"
	opts.input = agent.MessageInput{Images: []agent.ImageInput{{
		Path: "/tmp/codex-steer-image.png", Name: "codex-steer-image.png",
		MIMEType: "image/png", SizeBytes: 64, Digest: "sha256:steer",
	}}}

	h.startCodexAgentTask(opts)
	waitUntil(t, func() bool {
		ag.mu.Lock()
		defer ag.mu.Unlock()
		return ag.steerInputCalls > 0
	})
	ag.mu.Lock()
	request := ag.lastTurnReq
	ag.mu.Unlock()
	if len(request.Images) != 1 || request.Message != "" {
		t.Fatalf("steer request=%#v, want image-only localImage input", request)
	}
}

func TestBroadcastImageLeaseReleasesAfterAllAgents(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "broadcast.png", testPNG(128))
	first := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "first", info: agent.AgentInfo{Name: "first", Type: "test"}}}
	second := &fakeMultimodalAgent{fakeAgent: fakeAgent{reply: "second", info: agent.AgentInfo{Name: "second", Type: "test"}}}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("first", first)
	h.RegisterInitialDefaultAgent("second", second)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-broadcast-image",
		Text: "@first @second", Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)

	for name, ag := range map[string]*fakeMultimodalAgent{"first": first, "second": second} {
		inputs := ag.capturedInputs()
		if len(inputs) != 1 || len(inputs[0].Images) != 1 {
			t.Fatalf("%s inputs=%#v, want broadcast image", name, inputs)
		}
		if _, err := os.Stat(inputs[0].Images[0].Path); !os.IsNotExist(err) {
			t.Fatalf("%s image copy should be released after all broadcast tasks: %v", name, err)
		}
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}

func TestImageRateLimitExitReleasesStagedCopies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "limited.png", testPNG(128))
	ag := &fakeAgent{reply: "ok"}
	h := newImageTestHandler(t, ag, "")
	h.SetRateLimitPerMinute(1)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-rate-first",
		Text: "第一条"}, "ou_user"), reply)
	waitForImageTaskIdle(t, h)
	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-rate-image",
		Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)

	if ag.chatCallCount() != 1 {
		t.Fatalf("chat calls=%d, want rate-limited image not dispatched", ag.chatCallCount())
	}
	if !containsText(reply.Texts, "请求过于频繁") {
		t.Fatalf("replies=%#v, want rate limit feedback", reply.Texts)
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}

func TestImageUnavailableAgentExitReleasesStagedCopies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "missing-agent.png", testPNG(128))
	h := NewHandler(nil, nil)
	h.SetDefaultAgentName("missing")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-missing-agent-image",
		Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)

	if len(reply.Texts) == 0 || !(strings.Contains(reply.Texts[0], "Agent 启动失败") || strings.Contains(reply.Texts[0], "未配置默认 Agent")) {
		t.Fatalf("replies=%#v, want explicit unavailable feedback", reply.Texts)
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}

func TestQueuedImageTaskKeepsCopiesUntilItsTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	first := writeIncomingImageTestFile(t, "queued-first.png", testPNG(128))
	second := writeIncomingImageTestFile(t, "queued-second.jpg", testJPEG(128))
	release := make(chan struct{})
	ag := &fakeMultimodalAgent{
		fakeAgent: fakeAgent{reply: "ok"},
		entered:   make(chan struct{}),
		release:   release,
	}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-queued-first",
		Attachments: incomingImageAttachments(first),
	}, "ou_user"), reply)
	select {
	case <-ag.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first image task did not start")
	}

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-queued-second",
		Attachments: incomingImageAttachments(second),
	}, "ou_user"), reply)
	waitUntil(t, func() bool { return containsText(reply.Texts, queuedAgentMessage) })
	staged, err := filepath.Glob(filepath.Join(home, "workspace", "incoming-images", "*"))
	if err != nil || len(staged) != 2 {
		t.Fatalf("staged dirs=%#v err=%v, want first and queued second copies", staged, err)
	}

	close(release)
	waitForImageTaskIdle(t, h)
	if inputs := ag.capturedInputs(); len(inputs) != 2 {
		t.Fatalf("multimodal calls=%d, want queued task to run", len(inputs))
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}

func TestImageEarlyExitsReleaseStagedCopies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	path := writeIncomingImageTestFile(t, "early.png", testPNG(128))
	ag := &fakeAgent{reply: "ok"}
	h := newImageTestHandler(t, ag, "")
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})

	h.HandlePlatformMessage(context.Background(), authorizeIncomingMessageForTest(t, platform.IncomingMessage{
		Platform: platform.PlatformFeishu, UserID: "ou_user", MessageID: "om-unknown-image",
		Text: "/not-a-command", Attachments: incomingImageAttachments(path),
	}, "ou_user"), reply)

	if ag.wasChatCalled() {
		t.Fatal("unknown command must not reach the agent")
	}
	if !containsText(reply.Texts, "命令不存在") {
		t.Fatalf("replies=%#v, want unknown command feedback", reply.Texts)
	}
	assertNoStagedImages(t, filepath.Join(home, "workspace"))
}
