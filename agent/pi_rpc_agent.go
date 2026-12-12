package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PiRPCAgent 把每个 conversation 懒启动为一个独立的 `pi --mode rpc` 子进程。
type PiRPCAgent struct {
	cfg PiRPCConfig

	managerMu sync.Mutex
	workers   map[string]*piRPCWorker
	bindings  map[string]piRPCBinding
	closed    bool

	nextRequestID atomic.Uint64
}

type piRPCBinding struct {
	workspaceRoot string
	sessionPath   string
	pendingNew    bool
}

// NewPiRPCAgent 创建懒启动的原生 Pi 后端；构造时不拉子进程。
func NewPiRPCAgent(cfg PiRPCConfig) *PiRPCAgent {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		cfg.Name = "pi"
	}
	cfg.Command = strings.TrimSpace(cfg.Command)
	cfg.Cwd = strings.TrimSpace(cfg.Cwd)
	if cfg.Cwd == "" {
		cfg.Cwd = defaultWorkspace()
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultPiRPCIdleTimeout
	}
	return &PiRPCAgent{
		cfg:      cfg,
		workers:  make(map[string]*piRPCWorker),
		bindings: make(map[string]piRPCBinding),
	}
}

// PiSessionRoot 返回本 Agent 使用的会话根目录，供消息层离线路径校验。
func (a *PiRPCAgent) PiSessionRoot() (string, error) {
	return ResolvePiSessionRoot(a.cfg.SessionDir)
}

// Info 返回用于日志的稳定元数据。
func (a *PiRPCAgent) Info() AgentInfo {
	a.managerMu.Lock()
	defer a.managerMu.Unlock()
	return AgentInfo{
		Name: a.cfg.Name, Type: "pi_rpc", Model: a.cfg.Model,
		Effort: a.cfg.ThinkingLevel, Command: a.cfg.Command,
	}
}

// SetCwd 修改后续新 conversation 的默认工作区；已绑定 conversation 保持原工作区。
func (a *PiRPCAgent) SetCwd(cwd string) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return
	}
	a.managerMu.Lock()
	a.cfg.Cwd = cwd
	a.managerMu.Unlock()
}

// SetConversationCwd 固定单个 conversation 的工作区，并丢弃旧工作区的懒恢复目标。
func (a *PiRPCAgent) SetConversationCwd(conversationID string, cwd string) {
	a.managerMu.Lock()
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		cwd = a.cfg.Cwd
	}
	binding := a.bindingLocked(conversationID)
	if binding.workspaceRoot != cwd {
		binding.workspaceRoot = cwd
		binding.sessionPath = ""
		binding.pendingNew = true
		a.bindings[conversationID] = binding
	}
	worker := a.workers[conversationID]
	if worker != nil && worker.isActive() {
		worker.requestRetire()
		worker = nil
	} else if worker != nil {
		delete(a.workers, conversationID)
	}
	a.managerMu.Unlock()
	if worker != nil {
		go worker.shutdown(true)
	}
}

func (a *PiRPCAgent) bindingLocked(conversationID string) piRPCBinding {
	if binding, ok := a.bindings[conversationID]; ok {
		if strings.TrimSpace(binding.workspaceRoot) == "" {
			binding.workspaceRoot = a.cfg.Cwd
			a.bindings[conversationID] = binding
		}
		return binding
	}
	binding := piRPCBinding{workspaceRoot: a.cfg.Cwd, pendingNew: true}
	a.bindings[conversationID] = binding
	return binding
}

func (a *PiRPCAgent) updateBindingSession(conversationID, sessionPath string, pendingNew bool) {
	a.managerMu.Lock()
	binding := a.bindingLocked(conversationID)
	binding.sessionPath = strings.TrimSpace(sessionPath)
	binding.pendingNew = pendingNew
	a.bindings[conversationID] = binding
	a.managerMu.Unlock()
}

func (a *PiRPCAgent) bindingSnapshot(conversationID string) piRPCBinding {
	a.managerMu.Lock()
	defer a.managerMu.Unlock()
	return a.bindingLocked(conversationID)
}

func (a *PiRPCAgent) forgetWorker(worker *piRPCWorker) {
	if worker == nil {
		return
	}
	a.managerMu.Lock()
	if a.workers[worker.conversationID] == worker {
		delete(a.workers, worker.conversationID)
	}
	a.managerMu.Unlock()
}

// ensureWorker 返回可用 worker；createSession 只在尚无会话绑定时决定首次启动是否新建。
// 启动失败或正在关闭的旧 worker 会被替换。
func (a *PiRPCAgent) ensureWorker(ctx context.Context, conversationID string, createSession bool) (*piRPCWorker, error) {
	a.managerMu.Lock()
	if a.closed {
		a.managerMu.Unlock()
		return nil, fmt.Errorf("Pi RPC Agent 已停止")
	}
	binding := a.bindingLocked(conversationID)
	worker := a.workers[conversationID]
	if worker != nil && !workerIsUsable(worker) {
		delete(a.workers, conversationID)
		go worker.shutdown(true)
		worker = nil
	}
	if worker == nil {
		worker = newPiRPCWorker(a, conversationID, binding.workspaceRoot, binding.sessionPath)
		a.workers[conversationID] = worker
	}
	a.managerMu.Unlock()
	if err := worker.ensureStarted(ctx, createSession); err != nil {
		a.forgetWorker(worker)
		if errors.Is(err, ErrPiRPCSessionBusy) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrPiRPCWorkerUnusable, err)
	}
	if createSession {
		if err := worker.ensurePendingNew(ctx); err != nil {
			a.forgetWorker(worker)
			return nil, fmt.Errorf("%w: %w", ErrPiRPCWorkerUnusable, err)
		}
	}
	return worker, nil
}

func workerIsUsable(worker *piRPCWorker) bool {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return !worker.closing && !worker.closed
}

// ResetSession 丢弃当前绑定并创建新的 Pi 会话。
func (a *PiRPCAgent) ResetSession(ctx context.Context, conversationID string) (string, error) {
	state, err := a.NewPiSession(ctx, conversationID)
	if err != nil {
		return "", err
	}
	return state.SessionID, nil
}

// PiSessionState 返回当前会话状态；尚未启动时懒启动并创建新会话。
func (a *PiRPCAgent) PiSessionState(ctx context.Context, conversationID string) (PiRPCSessionState, error) {
	worker, err := a.ensureWorker(ctx, conversationID, bindingNeedsNewSession(a, conversationID))
	if err != nil {
		return PiRPCSessionState{}, err
	}
	defer worker.armIdle()
	state, err := worker.getState(ctx)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	if err := worker.adoptStateSession(ctx, state); err != nil {
		return PiRPCSessionState{}, err
	}
	return state, nil
}

// NewPiSession 显式新建会话并套用配置默认模型/思考深度。
func (a *PiRPCAgent) NewPiSession(ctx context.Context, conversationID string) (PiRPCSessionState, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return PiRPCSessionState{}, fmt.Errorf("Pi 正在执行当前会话任务")
	}
	if err := worker.newSession(ctx, true, true); err != nil {
		return PiRPCSessionState{}, err
	}
	state, err := worker.getState(ctx)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	if err := worker.adoptStateSession(ctx, state); err != nil {
		return PiRPCSessionState{}, err
	}
	return state, nil
}

// SwitchPiSession 校验并切换到已有历史会话；历史设置不被配置覆盖。
func (a *PiRPCAgent) SwitchPiSession(ctx context.Context, conversationID string, sessionPath string) (PiRPCSessionState, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return PiRPCSessionState{}, fmt.Errorf("Pi 正在执行当前会话任务")
	}
	root, err := ResolvePiSessionRoot(a.cfg.SessionDir)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	binding := a.bindingSnapshot(conversationID)
	path, err := validatePiSessionPath(root, binding.workspaceRoot, sessionPath)
	if err != nil {
		return PiRPCSessionState{}, err
	}
	previous := worker.currentSessionPath()
	if err := claimPiSessionWriter(path, worker); err != nil {
		return PiRPCSessionState{}, err
	}
	response, err := worker.call(ctx, map[string]any{"type": "switch_session", "sessionPath": path})
	if err != nil {
		releasePiSessionWriter(path, worker)
		return PiRPCSessionState{}, err
	}
	var data struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := decodePiRPCData(response, &data); err == nil && data.Cancelled {
		releasePiSessionWriter(path, worker)
		return PiRPCSessionState{}, fmt.Errorf("Pi 历史会话切换被取消")
	}
	state, err := worker.getState(ctx)
	if err != nil {
		releasePiSessionWriter(path, worker)
		return PiRPCSessionState{}, err
	}
	statePath, err := canonicalPiSessionPath(root, state.SessionFile)
	if err != nil || statePath != path {
		releasePiSessionWriter(path, worker)
		return PiRPCSessionState{}, fmt.Errorf("Pi 历史会话切换后不匹配: 期望 %s，实际 %s", path, state.SessionFile)
	}
	worker.setSessionPath(path)
	a.updateBindingSession(conversationID, path, false)
	if previous != "" && previous != path {
		releasePiSessionWriter(previous, worker)
	}
	return state, nil
}

// BindPiSession 预置重启后的懒恢复目标；不立即启动子进程。
func (a *PiRPCAgent) BindPiSession(conversationID string, workspaceRoot string, sessionPath string) {
	workspaceRoot = strings.TrimSpace(workspaceRoot)
	sessionPath = strings.TrimSpace(sessionPath)
	a.managerMu.Lock()
	if workspaceRoot == "" {
		workspaceRoot = a.bindingLocked(conversationID).workspaceRoot
	}
	if workspaceRoot == "" {
		workspaceRoot = a.cfg.Cwd
	}
	a.bindings[conversationID] = piRPCBinding{
		workspaceRoot: workspaceRoot, sessionPath: sessionPath, pendingNew: sessionPath == "",
	}
	worker := a.workers[conversationID]
	if worker != nil && worker.isActive() {
		worker.requestRetire()
		worker = nil
	} else if worker != nil {
		delete(a.workers, conversationID)
	}
	a.managerMu.Unlock()
	if worker != nil {
		go worker.shutdown(true)
	}
}

// ClearPiSession 清除 conversation 绑定并优雅关闭当前 worker；会话文件保留。
func (a *PiRPCAgent) ClearPiSession(conversationID string) {
	a.managerMu.Lock()
	delete(a.bindings, conversationID)
	worker := a.workers[conversationID]
	delete(a.workers, conversationID)
	a.managerMu.Unlock()
	if worker != nil {
		worker.shutdown(true)
	}
}

// RenamePiSession 修改当前会话的权威显示名称。
func (a *PiRPCAgent) RenamePiSession(ctx context.Context, conversationID string, name string) error {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return fmt.Errorf("Pi 正在执行当前会话任务")
	}
	_, err = worker.call(ctx, map[string]any{"type": "set_session_name", "name": strings.TrimSpace(name)})
	return err
}

// CompactPiSession 触发一次手动压缩并返回摘要文本。
func (a *PiRPCAgent) CompactPiSession(ctx context.Context, conversationID string, customInstructions string) (string, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return "", err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return "", fmt.Errorf("Pi 正在执行当前会话任务")
	}
	payload := map[string]any{"type": "compact"}
	if strings.TrimSpace(customInstructions) != "" {
		payload["customInstructions"] = customInstructions
	}
	response, err := worker.call(ctx, payload)
	if err != nil {
		return "", err
	}
	var data struct {
		Summary string `json:"summary"`
	}
	if err := decodePiRPCData(response, &data); err != nil {
		return "", err
	}
	return data.Summary, nil
}

// ListPiModels 返回 Pi 当前配置的可用模型。
func (a *PiRPCAgent) ListPiModels(ctx context.Context, conversationID string) ([]PiRPCModel, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return nil, err
	}
	defer worker.armIdle()
	return worker.listModels(ctx)
}

// SetPiModel 切换当前会话模型。
func (a *PiRPCAgent) SetPiModel(ctx context.Context, conversationID string, provider string, modelID string) (PiRPCModel, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return PiRPCModel{}, err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return PiRPCModel{}, fmt.Errorf("Pi 正在执行当前会话任务")
	}
	return worker.setModel(ctx, strings.TrimSpace(provider), strings.TrimSpace(modelID))
}

// ListPiThinkingLevels 返回当前模型支持的思考深度。
func (a *PiRPCAgent) ListPiThinkingLevels(ctx context.Context, conversationID string) ([]string, error) {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return nil, err
	}
	defer worker.armIdle()
	return worker.listThinkingLevels(ctx)
}

// SetPiThinkingLevel 拒绝当前模型不支持的思考深度。
func (a *PiRPCAgent) SetPiThinkingLevel(ctx context.Context, conversationID string, level string) error {
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return err
	}
	defer worker.armIdle()
	if worker.isActive() {
		return fmt.Errorf("Pi 正在执行当前会话任务")
	}
	return worker.setThinkingLevel(ctx, level)
}

// PiModelDefaults 返回新建会话时套用的配置默认值。
func (a *PiRPCAgent) PiModelDefaults() (model string, thinkingLevel string) {
	return a.cfg.Model, a.cfg.ThinkingLevel
}

// SteerPi 向正在运行的 worker 排队一条 steering 输入。
func (a *PiRPCAgent) SteerPi(ctx context.Context, conversationID string, input MessageInput) error {
	if input.IsEmpty() {
		return fmt.Errorf("Pi steering 输入为空")
	}
	images, err := buildPiRPCImages(input.Images)
	if err != nil {
		return err
	}
	worker, err := a.ensureWorker(ctx, conversationID, false)
	if err != nil {
		return err
	}
	defer worker.armIdle()
	payload := map[string]any{"type": "steer", "message": input.Text}
	if len(images) > 0 {
		payload["images"] = images
	}
	_, err = worker.call(ctx, payload)
	return err
}

// StopPi 按 clear_queue → abort → agent_settled 的顺序停止当前任务。
func (a *PiRPCAgent) StopPi(ctx context.Context, conversationID string) error {
	a.managerMu.Lock()
	worker := a.workers[conversationID]
	a.managerMu.Unlock()
	if worker == nil {
		return nil
	}
	return worker.stopTask(ctx)
}

// Stop 优雅关闭全部 worker，并保留 session 绑定供下次启动恢复。
func (a *PiRPCAgent) Stop() error {
	a.managerMu.Lock()
	a.closed = true
	workers := make([]*piRPCWorker, 0, len(a.workers))
	for _, worker := range a.workers {
		workers = append(workers, worker)
	}
	a.workers = make(map[string]*piRPCWorker)
	a.managerMu.Unlock()
	for _, worker := range workers {
		worker.shutdown(true)
	}
	return nil
}

func (w *piRPCWorker) stopTask(ctx context.Context) error {
	clearCtx, cancel := context.WithTimeout(ctx, piRPCControlTimeout)
	_, clearErr := w.call(clearCtx, map[string]any{"type": "clear_queue"})
	cancel()
	w.cancelPendingUI()
	_, abortErr := w.call(ctx, map[string]any{"type": "abort"})
	var settleErr error
	settled := w.settledChannel()
	if settled == nil {
		w.armIdle()
	} else {
		// abort 在 prompt 尚未被 Pi 接收时可以没有 agent_settled；用关闭宽限期
		// 收敛等待，超时由消息层取消 taskCtx 兜底。
		timer := time.NewTimer(piRPCShutdownGrace)
		select {
		case <-settled:
		case <-ctx.Done():
			settleErr = ctx.Err()
		case <-timer.C:
			settleErr = fmt.Errorf("等待 Pi 空闲超时")
		}
		timer.Stop()
	}
	// abort 已执行；即使 clear_queue 失败也优先返回中止错误，其次返回清队错误，
	// 让上层 /stop 触发取消兜底而不是误报队列已清空。
	if abortErr != nil {
		return errors.Join(abortErr, clearErr, settleErr)
	}
	if clearErr != nil {
		return errors.Join(clearErr, settleErr)
	}
	return settleErr
}

// ensureCurrentSession 在首条 prompt 被接受后落定真实 sessionFile。
func (w *piRPCWorker) ensureCurrentSession(ctx context.Context) error {
	w.mu.Lock()
	w.controlling++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.controlling--
		w.mu.Unlock()
	}()
	if w.currentSessionPath() != "" {
		return nil
	}
	state, err := w.getState(ctx)
	if err != nil {
		return err
	}
	return w.adoptStateSession(ctx, state)
}

// adoptStateSession 校验并登记 get_state 返回的会话文件。
func (w *piRPCWorker) adoptStateSession(ctx context.Context, state PiRPCSessionState) error {
	if strings.TrimSpace(state.SessionFile) == "" {
		return fmt.Errorf("Pi get_state 未返回 sessionFile")
	}
	root, err := ResolvePiSessionRoot(w.cfg.SessionDir)
	if err != nil {
		return err
	}
	path, err := validatePiSessionPath(root, w.workspaceRoot, state.SessionFile)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPiRPCInvalidSession, err)
	}
	if existing := w.currentSessionPath(); existing != "" {
		if normalized, err := normalizePiRPCPath(existing); err == nil && normalized == path {
			return nil
		}
	}
	if err := claimPiSessionWriter(path, w); err != nil {
		return err
	}
	previous := w.currentSessionPath()
	w.setSessionPath(path)
	w.agent.updateBindingSession(w.conversationID, path, false)
	if previous != "" && previous != path {
		releasePiSessionWriter(previous, w)
	}
	return nil
}

// bindingNeedsNewSession 判断首次启动是否需要显式新建会话。
func bindingNeedsNewSession(a *PiRPCAgent, conversationID string) bool {
	binding := a.bindingSnapshot(conversationID)
	return strings.TrimSpace(binding.sessionPath) == ""
}

// chatInputWithProgress 执行一次 prompt 并消费到 agent_settled。
func (a *PiRPCAgent) chatInputWithProgress(ctx context.Context, conversationID string, input MessageInput, onProgress func(ProgressEvent)) (string, error) {
	if input.IsEmpty() {
		return "", fmt.Errorf("Pi 输入为空")
	}
	images, err := buildPiRPCImages(input.Images)
	if err != nil {
		return "", err
	}
	worker, err := a.ensureWorker(ctx, conversationID, bindingNeedsNewSession(a, conversationID))
	if err != nil {
		return "", err
	}
	run, err := worker.beginRun(ctx, onProgress)
	if err != nil {
		worker.armIdle()
		return "", err
	}
	defer run.closeConsumer()
	defer worker.armIdle()
	payload := map[string]any{"type": "prompt", "message": input.Text}
	if len(images) > 0 {
		payload["images"] = images
	}
	response, err := worker.call(ctx, payload)
	if err != nil {
		worker.completeRun(err)
		return "", err
	}
	var result struct {
		Disposition string `json:"disposition"`
	}
	_ = decodePiRPCData(response, &result)
	if result.Disposition == "handled" {
		worker.completeRun(nil)
		return "", nil
	}
	if err := worker.ensureCurrentSession(ctx); err != nil {
		worker.abortDetached()
		worker.completeRun(err)
		return "", err
	}
	return worker.consumeRun(ctx, run)
}

// consumeRun 持续消费事件直到 agent_settled；中间 agent_end 不提前结束。
func (w *piRPCWorker) consumeRun(ctx context.Context, run *piRPCRun) (string, error) {
	for {
		select {
		case raw := <-run.events:
			projectPiRPCEvent(run, raw)
			var head struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &head) == nil && head.Type == "agent_settled" {
				return run.finalText, nil
			}
		case <-run.done:
			return "", run.failure()
		case <-ctx.Done():
			w.abortDetached()
			w.completeRun(ctx.Err())
			return "", ctx.Err()
		}
	}
}

// abortDetached 在调用方 ctx 结束后用独立短超时尽力中止 Pi 任务。
func (w *piRPCWorker) abortDetached() {
	w.cancelPendingUI()
	abortCtx, cancel := context.WithTimeout(context.Background(), piRPCControlTimeout)
	defer cancel()
	if _, err := w.call(abortCtx, map[string]any{"type": "abort"}); err != nil {
		go w.shutdown(true)
	}
}

func (a *PiRPCAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	return a.chatInputWithProgress(ctx, conversationID, MessageInput{Text: message}, nil)
}

func (a *PiRPCAgent) ChatInput(ctx context.Context, conversationID string, input MessageInput) (string, error) {
	return a.chatInputWithProgress(ctx, conversationID, input, nil)
}

func (a *PiRPCAgent) ChatWithProgressEvents(ctx context.Context, conversationID string, message string, onProgress func(ProgressEvent)) (string, error) {
	return a.chatInputWithProgress(ctx, conversationID, MessageInput{Text: message}, onProgress)
}

func (a *PiRPCAgent) ChatInputWithProgressEvents(ctx context.Context, conversationID string, input MessageInput, onProgress func(ProgressEvent)) (string, error) {
	return a.chatInputWithProgress(ctx, conversationID, input, onProgress)
}

// buildPiRPCImages 把本地图片编码为 Pi ImageContent；失败时不发送路径降级文本。
func buildPiRPCImages(images []ImageInput) ([]map[string]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	result := make([]map[string]string, 0, len(images))
	var total int64
	for _, image := range images {
		data, mimeType, err := readInlineImageFile(image.Path, maxInlineImageBytes)
		if err != nil {
			return nil, fmt.Errorf("读取 Pi 图片: %w", err)
		}
		total += int64(len(data))
		if total > maxInlineImageTotalBytes {
			return nil, fmt.Errorf("Pi 图片总大小超过 %d 字节", maxInlineImageTotalBytes)
		}
		result = append(result, map[string]string{
			"type": "image", "data": base64.StdEncoding.EncodeToString(data), "mimeType": mimeType,
		})
	}
	return result, nil
}

// piSessionWriterRegistry 保证同一规范化 sessionPath 在进程内只有一个写入 worker。
type piSessionWriterRegistry struct {
	mu        sync.Mutex
	cond      *sync.Cond
	owners    map[string]*piRPCWorker
	takeovers map[string]bool
}

var piSessionWriters = &piSessionWriterRegistry{
	owners:    make(map[string]*piRPCWorker),
	takeovers: make(map[string]bool),
}

func init() {
	piSessionWriters.cond = sync.NewCond(&piSessionWriters.mu)
}

// claimPiSessionWriter 确保同一 sessionPath 只有一个 writer。
// 活跃 run 或等待 UI 时返回 ErrPiRPCSessionBusy；空闲 owner 先退场再接管。
// 等待旧 worker 退出期间不持有任何锁。
func claimPiSessionWriter(path string, worker *piRPCWorker) error {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return fmt.Errorf("Pi 会话路径为空")
	}
	registry := piSessionWriters
	for {
		registry.mu.Lock()
		for registry.takeovers[path] {
			registry.cond.Wait()
		}
		owner := registry.owners[path]
		if owner == nil || owner == worker {
			registry.owners[path] = worker
			registry.mu.Unlock()
			return nil
		}
		// 退役判定在持登记表锁时完成，避免新 run 在判定后插入。
		retired, busy := owner.retireForTakeover()
		if busy {
			registry.mu.Unlock()
			return ErrPiRPCSessionBusy
		}
		if !retired && owner.isTerminal() {
			delete(registry.owners, path)
			registry.mu.Unlock()
			continue
		}
		registry.takeovers[path] = true
		registry.mu.Unlock()
		log.Printf("[pi_rpc] 接管空闲会话 path=%q 旧 worker=%q", path, owner.conversationID)
		owner.shutdown(true)
		registry.mu.Lock()
		if registry.owners[path] == owner {
			delete(registry.owners, path)
		}
		delete(registry.takeovers, path)
		registry.cond.Broadcast()
		registry.mu.Unlock()
	}
}

func releasePiSessionWriter(path string, worker *piRPCWorker) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return
	}
	piSessionWriters.mu.Lock()
	if piSessionWriters.owners[path] == worker {
		delete(piSessionWriters.owners, path)
	}
	piSessionWriters.mu.Unlock()
}

// retireForTakeover 在同一把 workerMu 内检查活跃状态并设置 retired，避免新 run 插入。
func (w *piRPCWorker) retireForTakeover() (retired bool, busy bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy || w.controlling > 0 || w.uiPending > 0 || w.active.Load() {
		return false, true
	}
	if w.closing || w.closed {
		return false, false
	}
	w.retired.Store(true)
	w.closing = true
	return true, false
}

var (
	_ Agent                      = (*PiRPCAgent)(nil)
	_ MultimodalAgent            = (*PiRPCAgent)(nil)
	_ MultimodalProgressAgent    = (*PiRPCAgent)(nil)
	_ StructuredProgressAgent    = (*PiRPCAgent)(nil)
	_ ConversationWorkspaceAgent = (*PiRPCAgent)(nil)
	_ PiRPCSessionAgent          = (*PiRPCAgent)(nil)
	_ PiRPCModelControlAgent     = (*PiRPCAgent)(nil)
	_ PiRPCTaskControlAgent      = (*PiRPCAgent)(nil)
)
