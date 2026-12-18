package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	agyModelConfigID  = "model"
	agyEffortConfigID = "thought_level"
	agyModeConfigID   = "mode"
)

var (
	_ AgyACPSessionAgent              = (*ACPAgent)(nil)
	_ AgyACPSessionHistoryAgent       = (*ACPAgent)(nil)
	_ AgyACPSessionRecentHistoryAgent = (*ACPAgent)(nil)
	_ AgyACPSessionRestoreAgent       = (*ACPAgent)(nil)
	_ AgyACPModelAgent                = (*ACPAgent)(nil)
)

// AgyModelStatus 返回后续新建 Agy session 使用的显式默认配置。
func (a *ACPAgent) AgyModelStatus() AgyModelStatus {
	config := a.modelConfigSnapshot()
	return AgyModelStatus{Model: config.model, Effort: config.effort}
}

// SetAgyModel 更新后续新建 Agy session 使用的默认模型与思考强度。
func (a *ACPAgent) SetAgyModel(model string, effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if value := strings.TrimSpace(model); value != "" {
		a.model = value
	}
	if value := strings.TrimSpace(effort); value != "" {
		a.effort = value
	}
}

// ResetAgyModel 清除后续新建 Agy session 的显式默认配置。
func (a *ACPAgent) ResetAgyModel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = ""
	a.effort = ""
}

// ListAgyModels 返回最近一次 Agy configOptions 上报的模型列表副本。
// 尚未上报时返回空切片，绝不回落到 Claude 默认模型。
func (a *ACPAgent) ListAgyModels(_ context.Context) ([]AgyModel, error) {
	if !a.IsAgyACP() {
		return nil, fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	a.mu.Lock()
	models := cloneAgyModels(a.agyModels)
	a.mu.Unlock()
	return models, nil
}

// AgySessionConfig 返回当前绑定 session 的只读 configOptions 快照。
func (a *ACPAgent) AgySessionConfig(conversationID string) (AgySessionConfig, bool) {
	if !a.IsAgyACP() {
		return AgySessionConfig{}, false
	}
	a.mu.Lock()
	sessionID := a.sessions[conversationID]
	options := cloneACPConfigOptions(a.agySessionConfigs[sessionID])
	a.mu.Unlock()
	return agyConfigFromOptions(options)
}

// SetAgySessionConfig 仅在值严格属于 configOptions 公布选项时实时修改当前 session。
func (a *ACPAgent) SetAgySessionConfig(ctx context.Context, update AgySessionConfigUpdate) error {
	a.agyConfigMu.Lock()
	defer a.agyConfigMu.Unlock()
	if !a.IsAgyACP() {
		return fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	sessionID, revision, err := a.currentAgyConfigTarget(update.ConversationID)
	if err != nil {
		return err
	}
	model := strings.TrimSpace(update.Model)
	effort := strings.TrimSpace(update.Effort)
	mode := strings.TrimSpace(update.Mode)
	if model == "" && effort == "" && mode == "" {
		return fmt.Errorf("模型、思考强度和模式不能同时为空")
	}
	options := a.agySessionConfigSnapshot(sessionID)
	modelOption, effortOption, modeOption := findAgyConfigOptions(options)
	if model != "" && (modelOption == nil || !configOptionHasValue(modelOption, model)) {
		return newAgySessionConfigUnsupportedError(agyModelConfigID, model, modelOption)
	}
	if effort != "" && (effortOption == nil || !configOptionHasValue(effortOption, effort)) {
		return newAgySessionConfigUnsupportedError(agyEffortConfigID, effort, effortOption)
	}
	if mode != "" && (modeOption == nil || !configOptionHasValue(modeOption, mode)) {
		return newAgySessionConfigUnsupportedError(agyModeConfigID, mode, modeOption)
	}
	updated := make([]string, 0, 3)
	if model != "" {
		if err := a.setAgyConfigValue(ctx, sessionID, modelOption.ID, model); err != nil {
			return partialAgyConfigError(updated, agyModelConfigID, err)
		}
		if err := a.ensureAgyConfigTarget(update.ConversationID, sessionID, revision); err != nil {
			return partialAgyConfigError(updated, agyModelConfigID, err)
		}
		updated = append(updated, agyModelConfigID)
	}
	if effort != "" {
		_, currentEffort, _ := findAgyConfigOptions(a.agySessionConfigSnapshot(sessionID))
		if currentEffort == nil || !configOptionHasValue(currentEffort, effort) {
			return partialAgyConfigError(updated, agyEffortConfigID, newAgySessionConfigUnsupportedError(agyEffortConfigID, effort, currentEffort))
		}
		if err := a.setAgyConfigValue(ctx, sessionID, currentEffort.ID, effort); err != nil {
			return partialAgyConfigError(updated, agyEffortConfigID, err)
		}
		if err := a.ensureAgyConfigTarget(update.ConversationID, sessionID, revision); err != nil {
			return partialAgyConfigError(updated, agyEffortConfigID, err)
		}
		updated = append(updated, agyEffortConfigID)
	}
	if mode != "" {
		_, _, currentMode := findAgyConfigOptions(a.agySessionConfigSnapshot(sessionID))
		if currentMode == nil || !configOptionHasValue(currentMode, mode) {
			return partialAgyConfigError(updated, agyModeConfigID, newAgySessionConfigUnsupportedError(agyModeConfigID, mode, currentMode))
		}
		if err := a.setAgyConfigValue(ctx, sessionID, currentMode.ID, mode); err != nil {
			return partialAgyConfigError(updated, agyModeConfigID, err)
		}
		if err := a.ensureAgyConfigTarget(update.ConversationID, sessionID, revision); err != nil {
			return partialAgyConfigError(updated, agyModeConfigID, err)
		}
		updated = append(updated, agyModeConfigID)
	}
	if err := a.ensureAgyConfigTarget(update.ConversationID, sessionID, revision); err != nil {
		return fmt.Errorf("Agy session 绑定校验失败: %w", err)
	}
	return nil
}

type agySessionBootstrap struct {
	sessionID string
	options   []acpSessionConfigOption
	sequence  uint64
}

// configureAgySession 只在新建 session 时应用显式配置的默认值。
func (a *ACPAgent) configureAgySession(ctx context.Context, bootstrap agySessionBootstrap) error {
	a.agyConfigMu.Lock()
	defer a.agyConfigMu.Unlock()
	status := a.AgyModelStatus()
	if len(bootstrap.options) > 0 {
		if err := a.cacheAgySessionConfigAt(bootstrap.sessionID, bootstrap.options, bootstrap.sequence); err != nil {
			return err
		}
	}
	if status.Model == "" && status.Effort == "" {
		return nil
	}
	if len(bootstrap.options) == 0 {
		return fmt.Errorf("Agy ACP session/new 未返回 configOptions")
	}
	if status.Model != "" {
		if err := a.setAgyConfigValue(ctx, bootstrap.sessionID, agyModelConfigID, status.Model); err != nil {
			return fmt.Errorf("设置 agy model 失败: %w", err)
		}
	}
	if status.Effort == "" {
		return nil
	}
	if err := a.setAgyConfigValue(ctx, bootstrap.sessionID, agyEffortConfigID, status.Effort); err != nil {
		return fmt.Errorf("设置 agy effort 失败: %w", err)
	}
	return nil
}

// AgySessionConfigUnsupportedError 表示显式配置不在 Agy 公布的选项内。
type AgySessionConfigUnsupportedError struct {
	ConfigID  string
	Value     string
	Available []string
}

func (e *AgySessionConfigUnsupportedError) Error() string {
	return fmt.Sprintf("配置 %s 不支持值 %s", e.ConfigID, e.Value)
}

func newAgySessionConfigUnsupportedError(configID string, value string, option *acpSessionConfigOption) error {
	var available []string
	if option != nil {
		available = configChoiceValues(option)
	}
	return &AgySessionConfigUnsupportedError{
		ConfigID: strings.TrimSpace(configID), Value: strings.TrimSpace(value), Available: available,
	}
}

func agyConfigFieldLabel(field string) string {
	switch field {
	case agyModelConfigID:
		return "模型"
	case agyEffortConfigID:
		return "思考强度"
	case agyModeConfigID:
		return "执行模式"
	default:
		return field
	}
}

func partialAgyConfigError(updated []string, field string, cause error) error {
	if len(updated) == 0 {
		return fmt.Errorf("设置 agy %s 失败: %w", field, cause)
	}
	labels := make([]string, 0, len(updated))
	for _, item := range updated {
		labels = append(labels, agyConfigFieldLabel(item))
	}
	return fmt.Errorf(
		"Agy session 配置部分完成：%s已更新，但%s更新失败: %w",
		strings.Join(labels, "、"), agyConfigFieldLabel(field), cause,
	)
}

func (a *ACPAgent) currentAgyConfigTarget(conversationID string) (string, uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessionID := strings.TrimSpace(a.sessions[conversationID])
	if sessionID == "" {
		return "", 0, fmt.Errorf("session error: %w", ErrAgentSessionNotBound)
	}
	return sessionID, a.bindingRevisions[conversationID], nil
}

func (a *ACPAgent) ensureAgyConfigTarget(conversationID string, sessionID string, revision uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessions[conversationID] != sessionID || a.bindingRevisions[conversationID] != revision {
		return fmt.Errorf("Agy 会话绑定已变化，配置结果仅保留在原 session: %w", ErrAgentSessionNotBound)
	}
	return nil
}

func (a *ACPAgent) setAgyConfigValue(ctx context.Context, sessionID string, configID string, value string) error {
	options := a.agySessionConfigSnapshot(sessionID)
	option := findAgyConfigOption(options, configID)
	if option == nil || !configOptionHasValue(option, value) {
		return newAgySessionConfigUnsupportedError(configID, value, option)
	}
	result, sequence, err := a.rpcWithSequence(ctx, "session/set_config_option", sessionConfigOptionParams{
		SessionID: sessionID, ConfigID: option.ID, Value: value,
	})
	if err != nil {
		return err
	}
	options, err = requireClaudeConfigOptions(result, "session/set_config_option")
	if err != nil {
		return err
	}
	return a.cacheAgySessionConfigAt(sessionID, options, sequence)
}

func (a *ACPAgent) agySessionConfigSnapshot(sessionID string) []acpSessionConfigOption {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneACPConfigOptions(a.agySessionConfigs[sessionID])
}

// cacheAgySessionConfigAt 复用单调序列屏障缓存 Agy configOptions。
func (a *ACPAgent) cacheAgySessionConfigAt(sessionID string, options []acpSessionConfigOption, sequence uint64) error {
	if strings.TrimSpace(sessionID) == "" || options == nil {
		return fmt.Errorf("Agy session 配置快照无效")
	}
	if err := validateAgyConfigOptions(options); err != nil {
		return err
	}
	if _, ok := agyConfigFromOptions(options); !ok {
		return fmt.Errorf("Agy session 配置缺少模型选项")
	}
	if !a.storeACPSessionConfigAt(a.agySessionConfigs, a.agyConfigRevisions, sessionID, options, sequence) {
		return nil
	}
	a.cacheAgyConfigOptions(options)
	return nil
}

func (a *ACPAgent) cacheAgyResumeConfig(sessionID string, result json.RawMessage, sequence uint64) error {
	return a.cacheAgySessionConfigResult(sessionID, "session/resume", result, sequence)
}

// cacheAgySessionConfigResult 缓存 session/resume 或 session/load 返回的完整配置。
func (a *ACPAgent) cacheAgySessionConfigResult(sessionID string, method string, result json.RawMessage, sequence uint64) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(result, &envelope); err != nil || envelope == nil {
		return fmt.Errorf("%s result 必须是非 null JSON object", method)
	}
	if _, exists := envelope["configOptions"]; !exists {
		return fmt.Errorf("%s 响应缺少完整 configOptions", method)
	}
	options, err := requireClaudeConfigOptions(result, method)
	if err != nil {
		return err
	}
	return a.cacheAgySessionConfigAt(sessionID, options, sequence)
}

// cacheAgyConfigOptions 用最近一次 session configOptions 刷新模型目录。
func (a *ACPAgent) cacheAgyConfigOptions(options []acpSessionConfigOption) {
	modelOption, effortOption, _ := findAgyConfigOptions(options)
	if modelOption == nil || len(modelOption.Options) == 0 {
		return
	}
	efforts := configChoiceValues(effortOption)
	models := make([]AgyModel, 0, len(modelOption.Options))
	for _, option := range modelOption.Options {
		if strings.TrimSpace(option.Value) == "" {
			continue
		}
		models = append(models, AgyModel{
			ID: option.Value, Name: option.Name, Description: option.Description,
			EffortOptions: append([]string(nil), efforts...),
		})
	}
	if len(models) == 0 {
		return
	}
	a.mu.Lock()
	a.agyModels = models
	a.mu.Unlock()
}

func findAgyConfigOptions(options []acpSessionConfigOption) (*acpSessionConfigOption, *acpSessionConfigOption, *acpSessionConfigOption) {
	var modelOption, effortOption, modeOption *acpSessionConfigOption
	for index := range options {
		switch options[index].Category {
		case "model":
			if modelOption == nil {
				modelOption = &options[index]
			}
		case "thought_level":
			if effortOption == nil {
				effortOption = &options[index]
			}
		case "mode":
			if modeOption == nil {
				modeOption = &options[index]
			}
		}
	}
	for index := range options {
		if modelOption == nil && options[index].ID == agyModelConfigID {
			modelOption = &options[index]
		}
		if effortOption == nil && options[index].ID == agyEffortConfigID {
			effortOption = &options[index]
		}
		if modeOption == nil && options[index].ID == agyModeConfigID {
			modeOption = &options[index]
		}
	}
	return modelOption, effortOption, modeOption
}

func findAgyConfigOption(options []acpSessionConfigOption, configID string) *acpSessionConfigOption {
	modelOption, effortOption, modeOption := findAgyConfigOptions(options)
	switch configID {
	case agyModelConfigID:
		return modelOption
	case agyEffortConfigID:
		return effortOption
	case agyModeConfigID:
		return modeOption
	default:
		for index := range options {
			if options[index].ID == configID {
				return &options[index]
			}
		}
		return nil
	}
}

func validateAgyConfigOptions(options []acpSessionConfigOption) error {
	seen := make(map[string]struct{}, len(options))
	for index := range options {
		optionID := strings.TrimSpace(options[index].ID)
		if optionID == "" {
			return fmt.Errorf("Agy session configOptions[%d].id 不能为空", index)
		}
		if _, exists := seen[optionID]; exists {
			return fmt.Errorf("Agy session configOptions 包含重复 id %q", optionID)
		}
		seen[optionID] = struct{}{}
	}
	modelOption, _, _ := findAgyConfigOptions(options)
	if modelOption != nil && configStringValue(modelOption.CurrentValue) == "" {
		return fmt.Errorf("Agy session 模型当前值不能为空")
	}
	return nil
}

func agyConfigFromOptions(options []acpSessionConfigOption) (AgySessionConfig, bool) {
	modelOption, effortOption, modeOption := findAgyConfigOptions(options)
	if modelOption == nil {
		return AgySessionConfig{}, false
	}
	config := AgySessionConfig{
		Model:         configStringValue(modelOption.CurrentValue),
		ModelOptions:  configChoiceValues(modelOption),
		EffortOptions: configChoiceValues(effortOption),
		ModeOptions:   configChoiceValues(modeOption),
		ModelChoices:  agyConfigChoices(modelOption),
		EffortChoices: agyConfigChoices(effortOption),
		ModeChoices:   agyConfigChoices(modeOption),
	}
	if effortOption != nil {
		config.Effort = configStringValue(effortOption.CurrentValue)
	}
	if modeOption != nil {
		config.Mode = configStringValue(modeOption.CurrentValue)
	}
	return config, config.Model != ""
}

func agyConfigChoices(option *acpSessionConfigOption) []AgyConfigChoice {
	if option == nil || len(option.Options) == 0 {
		return nil
	}
	choices := make([]AgyConfigChoice, 0, len(option.Options))
	for _, choice := range option.Options {
		choices = append(choices, AgyConfigChoice{
			Value: choice.Value, Name: choice.Name, Description: choice.Description,
		})
	}
	return choices
}

func cloneAgyModels(source []AgyModel) []AgyModel {
	models := make([]AgyModel, len(source))
	for index, model := range source {
		models[index] = model
		models[index].EffortOptions = append([]string(nil), model.EffortOptions...)
	}
	return models
}
