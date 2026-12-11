package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

func newQueuedImageLeaseFixture(t *testing.T) (*stagedImageLease, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "image-1.png")
	if err := os.WriteFile(path, testPNG(32), 0o600); err != nil {
		t.Fatalf("write staged image: %v", err)
	}
	return newStagedImageLease(dir, []string{path}), path
}

func testImageInput(path string) agent.MessageInput {
	return agent.MessageInput{Images: []agent.ImageInput{{
		Path: path, Name: filepath.Base(path), MIMEType: "image/png", SizeBytes: 32,
	}}}
}

func progressOffConfig() config.ProgressConfig {
	cfg := config.DefaultProgressConfig()
	cfg.Mode = progressModeOff
	return cfg
}

// TestCodexQueuedContinuationReleasesImageLeaseOnHiddenWorkspace 验证排队续跑
// 在隐藏工作空间早退时释放本次持有的图片租约并删除临时副本。
func TestCodexQueuedContinuationReleasesImageLeaseOnHiddenWorkspace(t *testing.T) {
	h := NewHandler(nil, nil)
	workspace := t.TempDir()
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatalf("set workspace registry: %v", err)
	}
	release := make(chan struct{})
	ag := &fakeMultimodalAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		entered:   make(chan struct{}),
		release:   release,
	}
	h.SetProgressConfig(progressOffConfig())
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	route := codexConversationRoute{
		bindingKey: codexBindingKey("user-1", "codex"), workspaceRoot: workspace, conversationID: "queued-image",
	}
	firstLease, firstPath := newQueuedImageLeaseFixture(t)
	h.startCodexAgentTaskAttempt(codexAgentTaskOptions{
		ctx: context.Background(), platform: platform.PlatformFeishu, userID: "user-1", routeUserID: "user-1",
		reply: reply, agentName: "codex", message: "用户发送了 1 张图片", input: testImageInput(firstPath),
		imageLease: firstLease, agent: ag, progressCfg: progressOffConfig(), route: route,
	}, false)
	firstLease.release()
	select {
	case <-ag.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("首条任务未进入 Agent")
	}

	lease, path := newQueuedImageLeaseFixture(t)
	h.startCodexAgentTaskAttempt(codexAgentTaskOptions{
		ctx: context.Background(), platform: platform.PlatformFeishu, userID: "user-1", routeUserID: "user-1",
		reply: reply, agentName: "codex", message: "用户发送了 1 张图片", input: testImageInput(path),
		imageLease: lease, agent: ag, progressCfg: progressOffConfig(), route: route,
	}, false)
	// 调用方默认引用在排队移交后释放；pending 仍持有图片租约。
	lease.release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("排队期间图片被提前删除: %v", err)
	}

	if _, err := h.ensureWorkspaceRegistry().Remove("codex", workspace); err != nil {
		t.Fatalf("hide workspace: %v", err)
	}
	close(release)
	waitUntil(t, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
	if h.ActiveTaskCount() != 0 {
		t.Fatalf("隐藏工作空间早退后仍有活动任务: %d", h.ActiveTaskCount())
	}
}

// TestCodexImageLeaseReleasedWhenBindingValidationFails 验证继承自排队消息的
// 租约在 binding 校验早退路径上被释放。
func TestCodexImageLeaseReleasedWhenBindingValidationFails(t *testing.T) {
	h := NewHandler(nil, nil)
	workspace := t.TempDir()
	lease, path := newQueuedImageLeaseFixture(t)
	ag := &fakeCodexThreadAgent{fakeAgent: fakeAgent{
		info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"},
	}}
	h.startCodexAgentTaskAttempt(codexAgentTaskOptions{
		ctx: context.Background(), platform: platform.PlatformFeishu, userID: "user-1", routeUserID: "user-1",
		reply:     platformtest.NewReplier(platform.Capabilities{Text: true}),
		agentName: "codex", message: "用户发送了 1 张图片", input: testImageInput(path),
		imageLease: lease, imageLeaseRetained: true, agent: ag, progressCfg: progressOffConfig(),
		route: codexConversationRoute{
			bindingKey: codexBindingKey("user-1", "codex"), workspaceRoot: workspace, conversationID: "binding-fail",
		},
	}, false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("binding 校验失败后图片仍存在: %v", err)
	}
	if h.ActiveTaskCount() != 0 {
		t.Fatalf("binding 校验失败后登记了任务: %d", h.ActiveTaskCount())
	}
}

// TestClaudeImageLeaseReleasedOnHiddenWorkspace 验证 Claude 入口在隐藏工作空间
// 早退时释放本次持有的图片租约。
func TestClaudeImageLeaseReleasedOnHiddenWorkspace(t *testing.T) {
	h := NewHandler(nil, nil)
	workspace := t.TempDir()
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatalf("set workspace registry: %v", err)
	}
	if _, err := h.ensureWorkspaceRegistry().Remove("claude", workspace); err != nil {
		t.Fatalf("hide workspace: %v", err)
	}
	lease, path := newQueuedImageLeaseFixture(t)
	h.SetProgressConfig(progressOffConfig())
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	h.startAgentTask(agentTaskOptions{
		ctx: context.Background(), platformName: platform.PlatformFeishu, userID: "user-1", routeUserID: "user-1",
		reply: reply, agentName: "claude", workspaceRoot: workspace,
		message: "用户发送了 1 张图片", input: testImageInput(path),
		imageLease: lease, imageLeaseRetained: true,
		agent:       &fakeAgent{info: agent.AgentInfo{Name: "claude", Type: "acp", Command: "claude-agent-acp"}},
		progressCfg: progressOffConfig(),
	})
	rejected := false
	for _, text := range reply.TextsSnapshot() {
		rejected = rejected || strings.Contains(text, "已从 WeClaw 导航中移除")
	}
	if !rejected {
		t.Fatal("隐藏工作空间未返回拒绝提示")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("隐藏工作空间早退后图片仍存在: %v", err)
	}
}

// TestCodexImageLeaseSurvivesSuccessfulHandoff 验证成功移交给运行中任务后
// 下游仍能读取图片，且终态释放时才清理临时文件。
func TestCodexImageLeaseSurvivesSuccessfulHandoff(t *testing.T) {
	h := NewHandler(nil, nil)
	workspace := t.TempDir()
	release := make(chan struct{})
	ag := &fakeMultimodalAgent{
		fakeAgent: fakeAgent{info: agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}},
		entered:   make(chan struct{}),
		release:   release,
	}
	h.SetProgressConfig(progressOffConfig())
	lease, path := newQueuedImageLeaseFixture(t)
	h.startCodexAgentTaskAttempt(codexAgentTaskOptions{
		ctx: context.Background(), platform: platform.PlatformFeishu, userID: "user-1", routeUserID: "user-1",
		reply:     platformtest.NewReplier(platform.Capabilities{Text: true}),
		agentName: "codex", message: "用户发送了 1 张图片", input: testImageInput(path),
		imageLease: lease, imageLeaseRetained: true, agent: ag, progressCfg: progressOffConfig(),
		route: codexConversationRoute{
			bindingKey: codexBindingKey("user-1", "codex"), workspaceRoot: workspace, conversationID: "handoff-ok",
		},
	}, false)
	select {
	case <-ag.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("图片任务未进入 Agent")
	}
	inputs := ag.capturedInputs()
	if len(inputs) != 1 || len(inputs[0].Images) != 1 {
		t.Fatalf("下游输入=%#v, want one image", inputs)
	}
	if data, err := os.ReadFile(inputs[0].Images[0].Path); err != nil || len(data) == 0 {
		t.Fatalf("移交后下游读取图片失败: %v", err)
	}
	close(release)
	waitUntil(t, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
}
