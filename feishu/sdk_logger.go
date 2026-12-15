package feishu

import (
	"context"
	"strings"
)

// silentFeishuSDKLogger prevents SDK-controlled URLs and payloads from entering
// the daemon log. Adapter lifecycle errors still propagate through Run.
type silentFeishuSDKLogger struct{}

func (silentFeishuSDKLogger) Debug(context.Context, ...interface{}) {}
func (silentFeishuSDKLogger) Info(context.Context, ...interface{})  {}
func (silentFeishuSDKLogger) Warn(context.Context, ...interface{})  {}
func (silentFeishuSDKLogger) Error(context.Context, ...interface{}) {}

// feishuWSSDKLogger 只把受控的心跳日志形态映射成看门狗信号，不保存或输出 SDK 原始内容。
type feishuWSSDKLogger struct {
	silentFeishuSDKLogger
	watchdog *feishuWSWatchdog
}

func (l feishuWSSDKLogger) Debug(_ context.Context, args ...interface{}) {
	if l.watchdog == nil || len(args) == 0 {
		return
	}
	switch first := args[0].(type) {
	case string:
		switch first {
		case "ping success":
			l.watchdog.onPing()
		case "receive pong":
			l.watchdog.onInbound()
		}
	case []interface{}:
		if len(first) == 0 {
			return
		}
		if msg, ok := first[0].(string); ok && strings.HasPrefix(msg, "receive message, message_type: ") {
			l.watchdog.onInbound()
		}
	}
}

func (l feishuWSSDKLogger) Warn(_ context.Context, args ...interface{}) {
	if l.watchdog == nil || len(args) == 0 {
		return
	}
	if msg, ok := args[0].(string); ok && strings.HasPrefix(msg, "ping failed, err: ") {
		l.watchdog.onPingFailed()
	}
}
