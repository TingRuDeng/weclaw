package messaging

import (
	"errors"
	"regexp"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/observability"
)

const maxUserVisibleAgentErrorRunes = 800

var internalPathPattern = regexp.MustCompile(`(?:/Users|/home|/private/tmp|/var/folders|/tmp)/[^\s,;)}\]]+`)

// friendlyAgentError 将常见 Agent 底层错误转换成微信侧可操作提示。
func friendlyAgentError(err error) string {
	if errors.Is(err, errPiRuntimeUnavailable) || isPiStateError(err) {
		return renderPiBindingError(errPiRuntimeUnavailable)
	}
	if errors.Is(err, agent.ErrPiRPCSessionBusy) {
		return renderPiBindingError(agent.ErrPiRPCSessionBusy)
	}
	if errors.Is(err, agent.ErrAgentSessionNotBound) {
		return "当前窗口尚未绑定会话。Codex 请发送 /cx ls 选择已有会话，或 /cx new 新建；Claude 请发送 /cc ls 或 /cc new。"
	}
	if errors.Is(err, agent.ErrCodexInputDeliveryUnconfirmed) ||
		errors.Is(err, agent.ErrCodexInputDeliveryUnknown) {
		return "Codex 是否已接收这条输入暂时无法确认。为避免重复执行，我没有自动重发；请先在 Codex App 核对该会话，若确实没有这条输入再手工重发。"
	}
	if errors.Is(err, agent.ErrCodexDesktopDeliveryUnknown) {
		return "共享 Codex 通道在请求发送后中断，任务是否已开始暂时无法确认。当前窗口绑定保持不变；请先发送 /cx status 确认状态，避免重复提交。"
	}
	var threadErr *agent.CodexThreadNotWritableError
	if errors.As(err, &threadErr) {
		status := strings.TrimSpace(threadErr.ThreadStatus)
		if status == "" {
			status = "unknown"
		}
		if strings.EqualFold(status, "systemError") {
			return "当前 Codex 会话处于异常状态（systemError），这条消息未发送。当前窗口仍绑定此会话；请发送 /cx ls 切换其他会话，或发送 /cx new 开启新会话。"
		}
		switch threadErr.Phase {
		case agent.CodexThreadRejectPhasePostResumeRead:
			return "当前 Codex 会话在写入前恢复后仍未就绪（" + status + "），这条消息未发送。当前窗口仍绑定此会话；请稍后重试，或发送 /cx ls 切换、/cx new 开启新会话。"
		case agent.CodexThreadRejectPhaseSteerMissingTurnID:
			return "当前 Codex 会话显示运行中，但未暴露活动 turn ID，这条消息未发送。当前窗口仍绑定此会话；请稍后重试，或发送 /cx status 查看状态。"
		default:
			return "当前 Codex 会话暂不可写（" + status + "），这条消息未发送。当前窗口仍绑定此会话；请发送 /cx status 查看状态，或用 /cx new 开启新会话。"
		}
	}
	if errors.Is(err, agent.ErrCodexRuntimeUnavailable) ||
		errors.Is(err, agent.ErrCodexDesktopOwnershipUnknown) ||
		errors.Is(err, agent.ErrCodexDesktopDisconnected) {
		return "共享 Codex 运行通道暂不可用；当前窗口绑定保持不变。请稍后重试，或发送 /cx status 查看状态。"
	}
	raw := sanitizeAgentError(err.Error())
	lower := strings.ToLower(raw)
	switch {
	case isTurnTimeoutError(lower):
		return "本轮执行超时已被中止（可能卡在长命令或测试上）。我已强制回收子进程，你可以直接继续对话续接上一会话，或发送 /new 开启新会话。"
	case isCodexUpstreamError(lower):
		return "Codex 上游服务暂时不可用，当前请求没有完成。这通常不是微信或 WeClaw 配置错误，可以稍后重试；如果同一个旧会话反复触发 compact 失败，请发送 /new 创建新会话。"
	case isCodexWebSocketForbidden(lower):
		return "Codex 实时通道连接被服务端拒绝（403 Forbidden）。这是 Codex 网关的 WebSocket 权限或代理配置问题；Codex 通常会尝试 HTTPS 通道重试，如果仍失败，请检查当前 Codex 网关的 responses WebSocket 访问权限。"
	case isAgentSessionNotFound(lower):
		return "原会话无法恢复，请切换其他会话或发送 /new。"
	default:
		return raw
	}
}

func isCodexBindingPreservingTransportFailure(err error) bool {
	return errors.Is(err, agent.ErrCodexInputDeliveryUnconfirmed) ||
		errors.Is(err, agent.ErrCodexInputDeliveryUnknown) ||
		errors.Is(err, agent.ErrCodexRuntimeUnavailable) ||
		errors.Is(err, agent.ErrCodexDesktopOwnershipUnknown) ||
		errors.Is(err, agent.ErrCodexDesktopDeliveryUnknown) ||
		errors.Is(err, agent.ErrCodexDesktopDisconnected)
}

// sanitizeAgentError 清理终端控制字符，避免 ANSI 颜色码透出到微信消息。
func sanitizeAgentError(text string) string {
	text = ansiEscapePattern.ReplaceAllString(text, "")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, text)
	text = internalPathPattern.ReplaceAllString(text, "[REDACTED_PATH]")
	text = observability.SanitizeText(text)
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > maxUserVisibleAgentErrorRunes {
		return string(runes[:maxUserVisibleAgentErrorRunes]) + "…"
	}
	return string(runes)
}

func isCodexUpstreamError(lower string) bool {
	hasCodexSignal := strings.Contains(lower, "turn error") ||
		strings.Contains(lower, "remote compact") ||
		strings.Contains(lower, "/responses/compact")
	hasUpstreamSignal := strings.Contains(lower, "upstream") ||
		strings.Contains(lower, "bad gateway") ||
		strings.Contains(lower, "502")
	return hasCodexSignal && hasUpstreamSignal
}

func isCodexWebSocketForbidden(lower string) bool {
	hasCodexSignal := strings.Contains(lower, "responses_websocket") ||
		strings.Contains(lower, "/v1/responses") ||
		strings.Contains(lower, "ws://")
	hasForbiddenSignal := strings.Contains(lower, "websocket") &&
		strings.Contains(lower, "403 forbidden")
	return hasCodexSignal && hasForbiddenSignal
}

func isAgentSessionNotFound(lower string) bool {
	hasEntity := strings.Contains(lower, "thread") || strings.Contains(lower, "session")
	hasMissing := strings.Contains(lower, "not found") ||
		strings.Contains(lower, "unknown thread") ||
		strings.Contains(lower, "unknown session")
	return hasEntity && hasMissing
}

// isTurnTimeoutError 识别单轮超时被取消/强杀的错误，给出可续接的友好提示。
func isTurnTimeoutError(lower string) bool {
	return strings.Contains(lower, "context deadline exceeded") ||
		strings.Contains(lower, "signal: killed") ||
		strings.Contains(lower, "signal: interrupt") ||
		strings.Contains(lower, "context canceled")
}

// errPiRuntimeUnavailable 表示 Pi 会话文件失效或无法懒恢复。
var errPiRuntimeUnavailable = errors.New("Pi 会话运行态不可用")

// renderPiBindingError 为 Pi 绑定状态生成可操作提示，不泄露本机路径。
func renderPiBindingError(err error) string {
	switch {
	case errors.Is(err, errPiRuntimeUnavailable):
		return "当前 Pi 会话文件已失效或无法恢复；这条消息未发送。请发送 /pi ls 切换其他会话，或发送 /pi new 新建会话。"
	case errors.Is(err, agent.ErrPiRPCSessionBusy):
		return "当前 Pi 会话正由另一个窗口执行任务，请等待该任务结束后重试。"
	default:
		return sanitizeAgentError(err.Error())
	}
}

// isPiStateError 判断错误是否来自 Pi 绑定或会话恢复失败。
func isPiStateError(err error) bool {
	message := strings.ToLower(err.Error())
	return errors.Is(err, errPiRuntimeUnavailable) ||
		strings.Contains(message, "恢复 pi 历史会话") ||
		strings.Contains(message, "pi 会话工作区") ||
		strings.Contains(message, "pi 会话文件") ||
		strings.Contains(message, "pi 会话路径")
}
