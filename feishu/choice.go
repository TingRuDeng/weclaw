package feishu

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/google/uuid"
)

const (
	cardActionChoice             = "choice"
	cardActionStop               = "stop"
	cardKindApproval             = "approval"
	approvalOwnerValueKey        = "approval_owner"
	approvalStatusPending        = "pending"
	approvalStatusHandled        = "handled"
	approvalStatusExpired        = "expired"
	approvalStatusArchived       = "archived"
	approvalStatusAutoApproved   = "auto_approved_yolo"
	approvalStatusUnconfirmed    = "unconfirmed"
	approvalStatusResolvedInApp  = "resolved_in_app"
	approvalStatusTurnTerminal   = "turn_terminal"
	approvalStatusTimedOut       = "timed_out_denied"
	approvalStatusStateUnknown   = "state_unknown"
	approvalPromptHead           = "Codex 请求执行敏感操作，请确认："
	approvalPromptMarker         = "请求执行敏感操作，请确认："
	approvalSummaryMaxRune       = 160
	modelSettingAgentKey         = "model_setting_agent"
	modelSettingCodexThreadKey   = "model_setting_codex_thread"
	modelSettingClaudeSessionKey = "model_setting_claude_session"
	piBindingRevisionKey         = "pi_binding_revision"
	piSessionIDKey               = "pi_session_id"
	modelSettingPiRevisionKey    = "model_setting_pi_revision"
	modelSettingPiSessionKey     = "model_setting_pi_session"
	agyBindingRevisionKey        = "agy_binding_revision"
	agySessionIDKey              = "agy_session_id"
	modelSettingAgyRevisionKey   = "model_setting_agy_revision"
	modelSettingAgySessionKey    = "model_setting_agy_session"
	cardRevisionValueKey         = "card_revision"
)

type parsedCardAction struct {
	Action                  string
	Choice                  string
	Kind                    string
	Label                   string
	Summary                 string
	TaskCard                string
	Approval                string
	Owner                   string
	Panel                   bool
	Conv                    string
	SessionKey              string
	SessionGroup            bool
	AgentName               string
	CodexThreadID           string
	ClaudeSessionID         string
	PiBindingRevision       string
	PiSessionID             string
	ModelSettingPiRevision  string
	ModelSettingPiSession   string
	AgyBindingRevision      string
	AgySessionID            string
	ModelSettingAgyRevision string
	ModelSettingAgySession  string
	UserID                  string
	UserAliases             []string
	ChatID                  string
	MessageID               string
	EventID                 string
	CardRevision            string
	NavigationSnapshot      string
	TaskControlToken        string
	Status                  string
}

type choiceButtonOptions struct {
	ConversationKey string
	Kind            string
	AgentName       string
	Summary         string
	Revision        string
}

// buildChoiceCard 构建飞书按钮卡片，每个按钮携带可回放到业务层的动作值。
func buildChoiceCard(prompt string, choices []platform.Choice, conversationKey string) (string, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = "请选择："
	}
	options := choiceOptions(prompt, choices, conversationKey)
	buttons := buildChoiceButtons(choices, options)
	if len(buttons) == 0 {
		return "", fmt.Errorf("choice card requires at least one valid choice")
	}
	elements := []map[string]any{
		{
			"tag":       "markdown",
			"content":   prompt,
			"text_size": "normal",
		},
	}
	elements = append(elements, buttons...)
	headerTitle := "WeClaw"
	if options.AgentName != "" {
		switch options.Kind {
		case cardKindApproval:
			headerTitle = options.AgentName + " 授权"
		case platform.ChoiceInteractionUserInput:
			headerTitle = options.AgentName + " 提问"
		case platform.ChoiceInteractionTaskControl:
			headerTitle = options.AgentName + " · 暂存消息"
		}
	}
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi":     true,
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": headerTitle,
			},
			"template": "blue",
		},
		"body": map[string]any{
			"direction": "vertical",
			"elements":  elements,
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("marshal feishu choice card: %w", err)
	}
	return string(data), nil
}

func choiceOptions(prompt string, choices []platform.Choice, conversationKey string) choiceButtonOptions {
	options := choiceButtonOptions{ConversationKey: conversationKey, Revision: uuid.NewString()}
	for _, choice := range choices {
		if options.Kind == "" {
			options.Kind = strings.TrimSpace(choice.Metadata[platform.ChoiceMetadataInteractionKind])
		}
		if options.AgentName == "" {
			options.AgentName = strings.TrimSpace(choice.Metadata[platform.ChoiceMetadataAgentName])
		}
	}
	if options.Kind == "" {
		options.Kind = choiceCardKind(prompt)
	}
	if options.Kind == cardKindApproval {
		options.Summary = approvalSummaryFromPrompt(prompt)
	}
	return options
}

// buildChoiceButtons 过滤无效选项，并生成 CardKit 2.0 可点击按钮元素。
func buildChoiceButtons(choices []platform.Choice, options choiceButtonOptions) []map[string]any {
	buttons := make([]map[string]any, 0, len(choices)+1)
	navigationStarted := false
	for _, choice := range choices {
		id := strings.TrimSpace(choice.ID)
		label := strings.TrimSpace(choice.Label)
		if id == "" || label == "" {
			continue
		}
		if choice.Metadata[platform.ChoiceMetadataSection] == platform.ChoiceSectionNavigation && !navigationStarted {
			buttons = append(buttons, map[string]any{"tag": "hr"})
			navigationStarted = true
		}
		value := map[string]string{
			"action":             cardActionChoice,
			"choice":             id,
			"conv":               options.ConversationKey,
			"label":              label,
			cardRevisionValueKey: options.Revision,
		}
		if options.Kind != "" {
			value["kind"] = options.Kind
		}
		if options.AgentName != "" {
			value[platform.ChoiceMetadataAgentName] = options.AgentName
		}
		if options.Summary != "" {
			value["summary"] = options.Summary
		}
		if approvalKey := firstNonEmpty(strings.TrimSpace(choice.Metadata["approval_key"]), approvalPayloadKey(options)); approvalKey != "" {
			value["approval_key"] = approvalKey
		}
		if taskCardID := strings.TrimSpace(choice.Metadata["task_card_id"]); taskCardID != "" {
			value["task_card_id"] = taskCardID
		}
		if owner := strings.TrimSpace(choice.Metadata[approvalOwnerValueKey]); owner != "" {
			value[approvalOwnerValueKey] = owner
		}
		if route := choiceSessionRoute(choice); route.Key != "" {
			value[feishuSessionMetadataKey] = route.Key
			if route.IsGroup {
				value[feishuSessionGroupValueKey] = "1"
			}
		}
		if agentName := strings.TrimSpace(choice.Metadata[modelSettingAgentKey]); agentName != "" {
			value[modelSettingAgentKey] = agentName
		}
		if threadID := strings.TrimSpace(choice.Metadata[modelSettingCodexThreadKey]); threadID != "" {
			value[modelSettingCodexThreadKey] = threadID
		}
		if sessionID := strings.TrimSpace(choice.Metadata[modelSettingClaudeSessionKey]); sessionID != "" {
			value[modelSettingClaudeSessionKey] = sessionID
		}
		for _, key := range []string{
			piBindingRevisionKey, piSessionIDKey, modelSettingPiRevisionKey, modelSettingPiSessionKey,
			agyBindingRevisionKey, agySessionIDKey, modelSettingAgyRevisionKey, modelSettingAgySessionKey,
		} {
			if raw := strings.TrimSpace(choice.Metadata[key]); raw != "" {
				value[key] = raw
			}
		}
		if snapshot := strings.TrimSpace(choice.Metadata[platform.ChoiceMetadataNavigationSnapshot]); snapshot != "" {
			value[platform.ChoiceMetadataNavigationSnapshot] = snapshot
		}
		if token := strings.TrimSpace(choice.Metadata[platform.ChoiceMetadataTaskControlToken]); token != "" {
			value[platform.ChoiceMetadataTaskControlToken] = token
		}
		buttonType := "primary"
		if choice.Metadata[platform.ChoiceMetadataButtonType] == platform.ChoiceButtonTypeDefault {
			buttonType = platform.ChoiceButtonTypeDefault
		}
		buttons = append(buttons, map[string]any{
			"tag": "button",
			"text": map[string]any{
				"tag":     "plain_text",
				"content": label,
			},
			"type":  buttonType,
			"value": value,
		})
	}
	return buttons
}

// approvalPayloadKey 给同一张审批卡片上的所有按钮生成同一个稳定 key，避免不同 decision 互相覆盖。
func approvalPayloadKey(options choiceButtonOptions) string {
	if options.Kind != cardKindApproval {
		return ""
	}
	base := strings.TrimSpace(options.ConversationKey) + "\x00" + strings.TrimSpace(options.Summary)
	if strings.TrimSpace(base) == "" {
		return ""
	}
	sum := sha1.Sum([]byte(base))
	return fmt.Sprintf("%x", sum)
}

// approvalSummaryFromPrompt 从审批 prompt 中提取 command/cwd 摘要，避免点击后卡片继续占用大段空间。
func approvalSummaryFromPrompt(prompt string) string {
	if choiceCardKind(prompt) != cardKindApproval {
		return ""
	}
	raw := strings.TrimSpace(prompt)
	if marker := strings.Index(raw, approvalPromptMarker); marker >= 0 {
		raw = raw[marker+len(approvalPromptMarker):]
	} else {
		raw = strings.TrimPrefix(raw, approvalPromptHead)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "申请目的：") || strings.Contains(raw, "操作类型：") {
		return approvalStructuredSummary(raw)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return "命令：" + compactOneLine(raw, approvalSummaryMaxRune)
	}
	command := compactOneLine(firstStringValue(payload, "cmd", "command"), approvalSummaryMaxRune/2)
	cwd := compactOneLine(firstStringValue(payload, "cwd", "path"), approvalSummaryMaxRune/2)
	lines := make([]string, 0, 2)
	if command != "" {
		lines = append(lines, "命令："+command)
	}
	if cwd != "" {
		lines = append(lines, "工作目录："+cwd)
	}
	return compactOneLine(strings.Join(lines, "\n"), approvalSummaryMaxRune)
}

func approvalStructuredSummary(raw string) string {
	values := make(map[string]string, 4)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		for _, field := range []string{"申请目的", "操作类型", "命令", "工作目录"} {
			prefix := field + "："
			if strings.HasPrefix(line, prefix) {
				values[field] = compactOneLine(strings.TrimSpace(strings.TrimPrefix(line, prefix)), approvalSummaryMaxRune/2)
			}
		}
	}
	lines := make([]string, 0, 4)
	if values["命令"] != "" {
		lines = append(lines, "命令："+values["命令"])
	}
	if values["工作目录"] != "" {
		lines = append(lines, "工作目录："+values["工作目录"])
	}
	if values["申请目的"] != "" {
		lines = append(lines, "申请目的："+values["申请目的"])
	}
	if values["操作类型"] != "" {
		lines = append(lines, "操作类型："+values["操作类型"])
	}
	return compactOneLine(strings.Join(lines, "\n"), approvalSummaryMaxRune)
}

func compactOneLine(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if maxRunes <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// choiceSessionRoute 优先读取一等结构化 Route，仅在旧调用只填 metadata 时降级读取。
func choiceSessionRoute(choice platform.Choice) platform.SessionRoute {
	if key := strings.TrimSpace(choice.Route.Key); key != "" {
		return platform.SessionRoute{Key: key, IsGroup: choice.Route.IsGroup}
	}
	if key := strings.TrimSpace(choice.Metadata[feishuSessionMetadataKey]); key != "" {
		return platform.SessionRoute{Key: key, IsGroup: choice.Route.IsGroup}
	}
	return platform.SessionRoute{IsGroup: choice.Route.IsGroup}
}

// choiceCardKind 只标记 Agent 授权卡片，避免普通导航/选择卡片点击后被改成授权状态。
func choiceCardKind(prompt string) string {
	if strings.Contains(strings.TrimSpace(prompt), approvalPromptMarker) {
		return cardKindApproval
	}
	return ""
}
