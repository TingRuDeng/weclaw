package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// piRPCRun 表示一次 prompt 的事件消费窗口。
// 事件只经 events 串行交给唯一消费者；done 只用进程级失败收敛等待者。
type piRPCRun struct {
	ctx        context.Context
	uiCtx      context.Context
	cancelUI   context.CancelFunc
	events     chan json.RawMessage
	done       chan struct{}
	stop       chan struct{}
	stopOnce   sync.Once
	failOnce   sync.Once
	errMu      sync.Mutex
	err        error
	onProgress func(ProgressEvent)
	sequence   atomic.Uint64
	blocks     map[int]*piRPCContentBlock
	finalText  string
	uiMu       sync.Mutex
	uiSeen     map[string]struct{}
}

type piRPCContentBlock struct {
	kind string
	text string
}

func newPiRPCRun(ctx context.Context, onProgress func(ProgressEvent)) *piRPCRun {
	uiCtx, cancel := context.WithCancel(ctx)
	return &piRPCRun{
		ctx: ctx, uiCtx: uiCtx, cancelUI: cancel, events: make(chan json.RawMessage, 1024),
		done: make(chan struct{}), stop: make(chan struct{}),
		onProgress: onProgress, blocks: make(map[int]*piRPCContentBlock),
	}
}

func (r *piRPCRun) deliver(raw json.RawMessage) {
	select {
	case r.events <- raw:
	case <-r.stop:
	}
}

func (r *piRPCRun) fail(err error) {
	if err == nil {
		err = fmt.Errorf("Pi run 终止")
	}
	r.failOnce.Do(func() {
		r.errMu.Lock()
		r.err = err
		r.errMu.Unlock()
		close(r.done)
	})
}

func (r *piRPCRun) failure() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	if r.err == nil {
		return fmt.Errorf("Pi run 终止")
	}
	return r.err
}

func (r *piRPCRun) closeConsumer() {
	r.stopOnce.Do(func() { close(r.stop) })
	r.cancelUI()
}

func (r *piRPCRun) emit(event ProgressEvent) {
	if r.onProgress == nil {
		return
	}
	if event.Sequence == 0 {
		event.Sequence = r.sequence.Add(1)
	}
	r.onProgress(event)
}

// piRPCWorker 独占一个 conversation 的 Pi 子进程。
// 锁序：managerMu -> workerMu -> transportWriteMu；workerMu 内不等待响应、
// 子进程退出或 UI 回调。
type piRPCWorker struct {
	agent          *PiRPCAgent
	conversationID string
	workspaceRoot  string
	cfg            PiRPCConfig

	startOnce sync.Once
	startDone chan struct{}
	startErr  error

	mu          sync.Mutex
	transport   *piRPCTransport
	run         *piRPCRun
	settled     chan struct{}
	busy        bool
	controlling int
	uiPending   int
	closing     bool
	closed      bool
	idleTimer   *time.Timer
	idleGen     uint64
	sessionPath string
	pendingNew  bool

	active       atomic.Bool
	uiActive     atomic.Int32
	retired      atomic.Bool
	retireOnIdle atomic.Bool

	shutdownOnce sync.Once
	shutdownDone chan struct{}

	// sessionInitMu 串行化 new_session，避免状态查询与首条 prompt 并发建会话。
	sessionInitMu sync.Mutex
}

func newPiRPCWorker(agent *PiRPCAgent, conversationID, workspaceRoot, sessionPath string) *piRPCWorker {
	return &piRPCWorker{
		agent: agent, conversationID: conversationID, workspaceRoot: workspaceRoot,
		cfg: agent.cfg, startDone: make(chan struct{}),
		shutdownDone: make(chan struct{}), sessionPath: sessionPath,
	}
}

// ensureStarted 懒启动子进程；并发调用共享同一次启动结果。
func (w *piRPCWorker) ensureStarted(ctx context.Context, createSession bool) error {
	w.startOnce.Do(func() {
		w.startErr = w.start(ctx, createSession)
		close(w.startDone)
	})
	select {
	case <-w.startDone:
		return w.startErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *piRPCWorker) start(ctx context.Context, createSession bool) error {
	transport, err := startPiRPCTransport(w.cfg, w.workspaceRoot, w.handleRecord, w.handleExit)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.transport = transport
	path := w.sessionPath
	w.mu.Unlock()
	if path != "" {
		if err := w.resumeSession(ctx, path); err != nil {
			w.markStartFailure(err)
			return err
		}
		return nil
	}
	if !createSession {
		return nil
	}
	if err := w.newSession(ctx, true, true); err != nil {
		w.markStartFailure(err)
		return err
	}
	return nil
}

func (w *piRPCWorker) markStartFailure(err error) {
	w.mu.Lock()
	w.closing = true
	transport := w.transport
	w.mu.Unlock()
	if transport != nil {
		transport.closeStdin()
		transport.terminate(time.Second, time.Second)
	}
	log.Printf("[pi_rpc] worker 启动失败 conversation=%q: %v", w.conversationID, err)
}

// resumeSession 恢复历史会话：先校验路径与工作区，再切换并核对 get_state。
func (w *piRPCWorker) resumeSession(ctx context.Context, sessionPath string) error {
	w.mu.Lock()
	w.controlling++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.controlling--
		w.mu.Unlock()
	}()
	root, err := ResolvePiSessionRoot(w.cfg.SessionDir)
	if err != nil {
		return err
	}
	path, err := validatePiSessionPath(root, w.workspaceRoot, sessionPath)
	if err != nil {
		return fmt.Errorf("恢复 Pi 历史会话: %w: %w", ErrPiRPCInvalidSession, err)
	}
	if err := claimPiSessionWriter(path, w); err != nil {
		return err
	}
	response, err := w.call(ctx, map[string]any{"type": "switch_session", "sessionPath": path})
	if err != nil {
		releasePiSessionWriter(path, w)
		return fmt.Errorf("切换 Pi 历史会话: %w", err)
	}
	var data struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := decodePiRPCData(response, &data); err == nil && data.Cancelled {
		releasePiSessionWriter(path, w)
		return fmt.Errorf("%w: Pi 历史会话切换被取消", ErrPiRPCInvalidSession)
	}
	state, err := w.getState(ctx)
	if err != nil {
		releasePiSessionWriter(path, w)
		return fmt.Errorf("%w: %w", ErrPiRPCInvalidSession, err)
	}
	statePath, err := canonicalPiSessionPath(root, state.SessionFile)
	if err != nil || statePath != path {
		releasePiSessionWriter(path, w)
		return fmt.Errorf("%w: Pi 历史会话切换后不匹配: 期望 %s，实际 %s", ErrPiRPCInvalidSession, path, state.SessionFile)
	}
	w.mu.Lock()
	w.sessionPath = path
	w.pendingNew = false
	w.mu.Unlock()
	w.agent.updateBindingSession(w.conversationID, path, false)
	return nil
}

// newSession 新建 Pi 会话；applyDefaults 只在新建后套用配置模型与思考深度。
// force=false 时若已有 sessionPath 或已进入 pending_new，则视为幂等成功。
func (w *piRPCWorker) newSession(ctx context.Context, applyDefaults bool, force bool) error {
	w.sessionInitMu.Lock()
	defer w.sessionInitMu.Unlock()
	if !force {
		w.mu.Lock()
		skip := w.sessionPath != "" || w.pendingNew
		w.mu.Unlock()
		if skip {
			return nil
		}
	}
	response, err := w.call(ctx, map[string]any{"type": "new_session"})
	if err != nil {
		return fmt.Errorf("新建 Pi 会话: %w", err)
	}
	var data struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := decodePiRPCData(response, &data); err == nil && data.Cancelled {
		return fmt.Errorf("Pi 新建会话被取消")
	}
	w.mu.Lock()
	previous := w.sessionPath
	w.pendingNew = true
	w.sessionPath = ""
	w.mu.Unlock()
	if previous != "" {
		releasePiSessionWriter(previous, w)
	}
	w.agent.updateBindingSession(w.conversationID, "", true)
	if applyDefaults {
		if err := w.applyConfiguredDefaults(ctx); err != nil {
			return err
		}
	}
	return nil
}

// applyConfiguredDefaults 套用配置默认值；历史会话恢复不会调用本方法。
func (w *piRPCWorker) applyConfiguredDefaults(ctx context.Context) error {
	if model := strings.TrimSpace(w.cfg.Model); model != "" {
		provider, modelID := splitPiRPCModel(model)
		if provider == "" {
			models, err := w.listModels(ctx)
			if err != nil {
				return err
			}
			for _, candidate := range models {
				if candidate.ID == model || candidate.Name == model {
					provider, modelID = candidate.Provider, candidate.ID
					break
				}
			}
			if provider == "" {
				return fmt.Errorf("Pi 默认模型 %q 无法解析 provider", model)
			}
		}
		if _, err := w.setModel(ctx, provider, modelID); err != nil {
			return err
		}
	}
	if level := strings.ToLower(strings.TrimSpace(w.cfg.ThinkingLevel)); level != "" {
		if err := w.setThinkingLevel(ctx, level); err != nil {
			return err
		}
	}
	return nil
}

func splitPiRPCModel(model string) (string, string) {
	provider, modelID, found := strings.Cut(strings.TrimSpace(model), "/")
	if !found {
		return "", strings.TrimSpace(model)
	}
	return strings.TrimSpace(provider), strings.TrimSpace(modelID)
}

// call 发送命令并按 id 等待响应；等待期间不持有 workerMu。
// 正常调用拒绝进入 closing 状态，避免与空闲回收的 stdin 关闭竞争。
func (w *piRPCWorker) call(ctx context.Context, payload map[string]any) (piRPCResponseRecord, error) {
	return w.callWithPolicy(ctx, payload, false)
}

// callWithPolicy 允许关闭流程在 closing 置位后继续发送 clear_queue/abort。
func (w *piRPCWorker) callWithPolicy(ctx context.Context, payload map[string]any, allowClosing bool) (piRPCResponseRecord, error) {
	if payload == nil {
		payload = make(map[string]any)
	}
	id := fmt.Sprintf("weclaw-%d", w.agent.nextRequestID.Add(1))
	payload["id"] = id
	w.mu.Lock()
	transport := w.transport
	if transport == nil || w.closed || (w.closing && !allowClosing) {
		w.mu.Unlock()
		return piRPCResponseRecord{}, fmt.Errorf("%w: 子进程未启动或正在关闭", ErrPiRPCWorkerUnusable)
	}
	w.stopIdleLocked()
	w.mu.Unlock()
	waiter, err := transport.broker.register(id)
	if err != nil {
		return piRPCResponseRecord{}, err
	}
	if err := transport.writeJSON(payload); err != nil {
		transport.broker.cancel(id)
		return piRPCResponseRecord{}, err
	}
	select {
	case result := <-waiter:
		if result.Err != nil {
			return piRPCResponseRecord{}, result.Err
		}
		if !result.Response.Success {
			message := strings.TrimSpace(result.Response.Error)
			if message == "" {
				message = "未知错误"
			}
			return result.Response, fmt.Errorf("Pi 命令 %s 失败: %s", result.Response.Command, message)
		}
		return result.Response, nil
	case <-ctx.Done():
		transport.broker.cancel(id)
		return piRPCResponseRecord{}, ctx.Err()
	}
}

func decodePiRPCData(response piRPCResponseRecord, target any) error {
	if len(response.Data) == 0 || string(response.Data) == "null" {
		return fmt.Errorf("Pi 命令 %s 缺少 data", response.Command)
	}
	return json.Unmarshal(response.Data, target)
}

func (w *piRPCWorker) getState(ctx context.Context) (PiRPCSessionState, error) {
	response, err := w.call(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return PiRPCSessionState{}, err
	}
	var data piRPCStateData
	if err := decodePiRPCData(response, &data); err != nil {
		return PiRPCSessionState{}, err
	}
	state := PiRPCSessionState{
		SessionID: data.SessionID, SessionFile: data.SessionFile, SessionName: data.SessionName,
		Cwd: w.workspaceRoot, ThinkingLevel: data.ThinkingLevel,
		IsStreaming: data.IsStreaming, IsCompacting: data.IsCompacting,
		MessageCount: data.MessageCount, PendingMessageCount: data.PendingMessageCount,
	}
	if data.Model != nil {
		state.ModelProvider = data.Model.Provider
		state.ModelID = data.Model.ID
		state.ModelName = data.Model.Name
	}
	return state, nil
}

type piRPCStateData struct {
	Model *struct {
		Provider  string `json:"provider"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Reasoning bool   `json:"reasoning"`
	} `json:"model"`
	ThinkingLevel       string `json:"thinkingLevel"`
	IsStreaming         bool   `json:"isStreaming"`
	IsCompacting        bool   `json:"isCompacting"`
	SessionFile         string `json:"sessionFile"`
	SessionID           string `json:"sessionId"`
	SessionName         string `json:"sessionName"`
	MessageCount        int    `json:"messageCount"`
	PendingMessageCount int    `json:"pendingMessageCount"`
}

func (w *piRPCWorker) listModels(ctx context.Context) ([]PiRPCModel, error) {
	response, err := w.call(ctx, map[string]any{"type": "get_available_models"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Models []struct {
			Provider  string `json:"provider"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			Reasoning bool   `json:"reasoning"`
		} `json:"models"`
	}
	if err := decodePiRPCData(response, &data); err != nil {
		return nil, err
	}
	models := make([]PiRPCModel, 0, len(data.Models))
	for _, model := range data.Models {
		models = append(models, PiRPCModel{
			Provider: model.Provider, ID: model.ID, Name: model.Name, Reasoning: model.Reasoning,
		})
	}
	return models, nil
}

func (w *piRPCWorker) setModel(ctx context.Context, provider, modelID string) (PiRPCModel, error) {
	response, err := w.call(ctx, map[string]any{
		"type": "set_model", "provider": provider, "modelId": modelID,
	})
	if err != nil {
		return PiRPCModel{}, err
	}
	var data struct {
		Provider  string `json:"provider"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Reasoning bool   `json:"reasoning"`
	}
	if err := decodePiRPCData(response, &data); err != nil {
		return PiRPCModel{}, err
	}
	return PiRPCModel{Provider: data.Provider, ID: data.ID, Name: data.Name, Reasoning: data.Reasoning}, nil
}

func (w *piRPCWorker) listThinkingLevels(ctx context.Context) ([]string, error) {
	response, err := w.call(ctx, map[string]any{"type": "get_available_thinking_levels"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Levels []string `json:"levels"`
	}
	if err := decodePiRPCData(response, &data); err != nil {
		return nil, err
	}
	return data.Levels, nil
}

func (w *piRPCWorker) setThinkingLevel(ctx context.Context, level string) error {
	level = strings.ToLower(strings.TrimSpace(level))
	levels, err := w.listThinkingLevels(ctx)
	if err != nil {
		return err
	}
	supported := false
	for _, candidate := range levels {
		if strings.EqualFold(strings.TrimSpace(candidate), level) {
			supported = true
			break
		}
	}
	if !supported {
		return fmt.Errorf("Pi 当前模型不支持思考深度 %q（可选：%s）", level, strings.Join(levels, ", "))
	}
	_, err = w.call(ctx, map[string]any{"type": "set_thinking_level", "level": level})
	return err
}

func (w *piRPCWorker) handleRecord(raw json.RawMessage) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return
	}
	if head.Type == "extension_ui_request" {
		w.handleExtensionUI(raw)
		return
	}
	w.mu.Lock()
	run := w.run
	w.mu.Unlock()
	if run == nil {
		return
	}
	if head.Type == "extension_error" {
		var diagnostic struct {
			ExtensionPath string `json:"extensionPath"`
			Event         string `json:"event"`
			Error         string `json:"error"`
		}
		if json.Unmarshal(raw, &diagnostic) == nil {
			log.Printf("[pi_rpc] 扩展错误 extension=%q event=%q error=%q", diagnostic.ExtensionPath, diagnostic.Event, diagnostic.Error)
		}
		return
	}
	run.deliver(raw)
	if head.Type == "agent_settled" {
		w.completeRun(nil)
	}
}

func (w *piRPCWorker) beginRun(ctx context.Context, onProgress func(ProgressEvent)) (*piRPCRun, error) {
	w.mu.Lock()
	if w.startErr != nil {
		err := w.startErr
		w.mu.Unlock()
		return nil, err
	}
	if w.closing || w.closed {
		w.mu.Unlock()
		return nil, ErrPiRPCWorkerUnusable
	}
	if w.retired.Load() {
		w.mu.Unlock()
		return nil, ErrPiRPCWorkerUnusable
	}
	if w.busy {
		w.mu.Unlock()
		return nil, fmt.Errorf("Pi 正在执行当前会话任务")
	}
	w.busy = true
	w.active.Store(true)
	w.stopIdleLocked()
	run := newPiRPCRun(ctx, onProgress)
	settled := make(chan struct{})
	w.run = run
	w.settled = settled
	w.mu.Unlock()
	return run, nil
}

// completeRun 清理当前 run；正常完成只关闭 settled，事件消费者仍按 agent_settled 返回。
func (w *piRPCWorker) completeRun(err error) {
	w.mu.Lock()
	run := w.run
	settled := w.settled
	w.run = nil
	w.settled = nil
	w.busy = false
	w.active.Store(false)
	w.idleGen++
	w.mu.Unlock()
	if settled != nil {
		close(settled)
	}
	if run != nil {
		run.cancelUI()
		if err != nil {
			run.fail(err)
		}
	}
	w.armIdle()
	if w.retireOnIdle.Load() {
		go w.shutdown(false)
	}
}

func (w *piRPCWorker) settledChannel() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.settled
}

func (w *piRPCWorker) stopIdleLocked() {
	w.idleGen++
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
}

func (w *piRPCWorker) armIdle() {
	w.mu.Lock()
	timeout := w.cfg.IdleTimeout
	if timeout <= 0 {
		timeout = defaultPiRPCIdleTimeout
	}
	if w.closing || w.closed || w.busy || w.uiPending > 0 || w.run != nil {
		w.mu.Unlock()
		return
	}
	transport := w.transport
	if transport == nil || transport.broker.pendingCount() > 0 {
		w.mu.Unlock()
		return
	}
	w.idleGen++
	generation := w.idleGen
	if w.idleTimer != nil {
		w.idleTimer.Stop()
	}
	w.idleTimer = time.AfterFunc(timeout, func() {
		w.reclaimIdle(generation)
	})
	w.mu.Unlock()
}

func (w *piRPCWorker) reclaimIdle(generation uint64) {
	w.mu.Lock()
	if generation != w.idleGen || w.closing || w.closed || w.busy || w.uiPending > 0 || w.run != nil {
		w.mu.Unlock()
		return
	}
	w.closing = true
	w.mu.Unlock()
	w.shutdown(true)
}

func (w *piRPCWorker) handleExit(reason error) {
	w.mu.Lock()
	w.closed = true
	w.closing = true
	run := w.run
	sessionPath := w.sessionPath
	w.mu.Unlock()
	if sessionPath != "" {
		releasePiSessionWriter(sessionPath, w)
	}
	if run != nil {
		run.fail(reason)
		w.completeRun(reason)
	}
	w.agent.forgetWorker(w)
}

// shutdown 幂等执行优雅关闭：clear_queue → abort → 等 agent_settled → EOF → 信号升级。
func (w *piRPCWorker) shutdown(graceful bool) {
	w.shutdownOnce.Do(func() {
		defer close(w.shutdownDone)
		w.mu.Lock()
		if w.closed {
			transport := w.transport
			sessionPath := w.sessionPath
			w.mu.Unlock()
			if transport != nil {
				releasePiSessionWriter(sessionPath, w)
			}
			return
		}
		w.closing = true
		w.stopIdleLocked()
		transport := w.transport
		run := w.run
		settled := w.settled
		w.mu.Unlock()
		if transport == nil {
			w.mu.Lock()
			sessionPath := w.sessionPath
			w.mu.Unlock()
			releasePiSessionWriter(sessionPath, w)
			return
		}
		if run != nil {
			run.cancelUI()
		}
		if graceful && run != nil {
			clearCtx, cancel := context.WithTimeout(context.Background(), piRPCControlTimeout)
			_, _ = w.callWithPolicy(clearCtx, map[string]any{"type": "clear_queue"}, true)
			cancel()
			run.cancelUI()
			abortCtx, cancel := context.WithTimeout(context.Background(), piRPCWaitSettled)
			_, _ = w.callWithPolicy(abortCtx, map[string]any{"type": "abort"}, true)
			cancel()
			if settled != nil {
				timer := time.NewTimer(piRPCShutdownGrace)
				select {
				case <-settled:
				case <-timer.C:
				}
				timer.Stop()
			}
		}
		transport.closeStdin()
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		if err := transport.waitExit(piRPCShutdownGrace); err != nil {
			transport.terminate(2*time.Second, 2*time.Second)
		}
		w.mu.Lock()
		sessionPath := w.sessionPath
		w.mu.Unlock()
		releasePiSessionWriter(sessionPath, w)
		w.agent.forgetWorker(w)
		log.Printf("[pi_rpc] worker 已关闭 conversation=%q", w.conversationID)
	})
	<-w.shutdownDone
}

func (w *piRPCWorker) isActive() bool {
	return w.active.Load() || w.uiActive.Load() > 0
}

// isTerminal 判断 worker 是否已关闭，可直接从登记表移除。
func (w *piRPCWorker) isTerminal() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// requestRetire 在当前 run 结束后关闭 worker；不打断进行中的任务。
func (w *piRPCWorker) requestRetire() {
	w.retireOnIdle.Store(true)
}

func (w *piRPCWorker) cancelPendingUI() {
	w.mu.Lock()
	run := w.run
	w.mu.Unlock()
	if run != nil {
		run.cancelUI()
	}
}

func (w *piRPCWorker) currentTransport() *piRPCTransport {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.transport
}

func (w *piRPCWorker) transportDone() <-chan struct{} {
	w.mu.Lock()
	transport := w.transport
	w.mu.Unlock()
	if transport == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return transport.processDone
}

func (w *piRPCWorker) currentRun() *piRPCRun {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.run
}

func (w *piRPCWorker) setSessionPath(path string) {
	w.mu.Lock()
	w.sessionPath = path
	w.pendingNew = false
	w.mu.Unlock()
}

func (w *piRPCWorker) currentSessionPath() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessionPath
}

// ensurePendingNew 在尚未绑定会话且未发送 new_session 时补建一次。
func (w *piRPCWorker) ensurePendingNew(ctx context.Context) error {
	w.mu.Lock()
	need := w.sessionPath == "" && !w.pendingNew && !w.busy && !w.closing && !w.closed
	w.mu.Unlock()
	if !need {
		return nil
	}
	return w.newSession(ctx, true, false)
}
