package messaging

import (
	"errors"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/platform"
)

func renderAcceptance(taskTitle string) string {
	return "收到，开始处理....."
}

func renderInitialProgress() string {
	return "进展：任务仍在执行中，连接正常。\n\n我会继续等待 Agent 完成，并发送最终完整结果。"
}

func renderInitialCardProgress() string {
	return platform.TaskStreamThinkingIndicator
}

func appendActiveThinkingIndicator(content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return platform.TaskStreamThinkingIndicator
	}
	if strings.HasSuffix(content, platform.TaskStreamThinkingIndicator) {
		return content
	}
	return content + "\n\n" + platform.TaskStreamThinkingIndicator
}

func trimActiveThinkingIndicator(content string) string {
	content = strings.TrimSpace(content)
	content = strings.TrimSpace(strings.TrimSuffix(content, platform.TaskStreamThinkingIndicator))
	return content
}

func renderCardCreationFallback() string {
	return "任务已开始，卡片创建失败，将以普通消息返回结果。"
}

func renderStreamTerminalNotification(parentCanceled bool, failed bool, stopped bool, finalText string) string {
	if strings.TrimSpace(finalText) == "" || finalText == progressStatusOnlyComplete {
		return ""
	}
	if parentCanceled || stopped {
		return "任务已停止，请查看上方卡片。"
	}
	if failed {
		return "任务执行失败，请查看上方卡片。"
	}
	return ""
}

func renderDeltaProgress(delta string, cfg config.ProgressConfig) string {
	status := lastNonEmptyProgressLine(delta)
	if strings.HasPrefix(status, "进展：") {
		return status
	}
	if cfg.Mode == progressModeStream {
		status = truncateTailRunes(status, cfg.PreviewRunes)
		if status == "" {
			return ""
		}
		return status
	}
	return "处理中，请耐心等待....."
}

// lastNonEmptyProgressLine 从累计输出中提取最后一条可读状态，避免把正文碎片刷进卡片。
func lastNonEmptyProgressLine(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	if status := lastStructuredProgressLine(lines); status != "" {
		return status
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}

// lastStructuredProgressLine 优先选择显式进度，避免最终回复正文覆盖任务卡片状态。
func lastStructuredProgressLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if status := latestStructuredProgressInLine(line); status != "" {
			return status
		}
	}
	return ""
}

func latestStructuredProgressInLine(line string) string {
	const marker = "进展："
	index := strings.LastIndex(line, marker)
	if index < 0 {
		return ""
	}
	return strings.TrimSpace(line[index:])
}

func renderFinalSuccess(prefix string, reply string) string {
	reply = strings.TrimSpace(reply)
	return prefix + reply
}

func renderFinalStopped(prefix string) string {
	return prefix + "任务已按请求停止。"
}

func renderFinalFailure(prefix string, err error) string {
	reason := "未知错误"
	if err != nil {
		reason = friendlyAgentError(err)
	}
	message := prefix + "本次未完成。\n\n原因：" + reason
	var threadErr *agent.CodexThreadNotWritableError
	if errors.As(err, &threadErr) || isCodexBindingPreservingTransportFailure(err) ||
		errors.Is(err, agent.ErrAgentSessionNotBound) {
		return message
	}
	return message + "\n\n你可以调整需求后重试，或发送 /new 开启新会话。"
}
