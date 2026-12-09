package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodexRuntimeLeaseAcceptsExpectedDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}

	registry.observeDesktopSnapshot("thread-1", 2, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-1",
	})
	if err := lease.accept("turn-1"); err != nil {
		t.Fatalf("accept() error=%v", err)
	}
	binding, _ := registry.threadBinding("thread-1")
	if binding.Runtime != CodexRuntimeDesktop {
		t.Fatalf("runtime=%q，want desktop", binding.Runtime)
	}
	lease.finish()
}

func TestCodexRuntimeInspectReturnsSnapshotDuringWriterLease(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.finish()
	binding, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"})
	if err != nil || binding.Runtime != CodexRuntimeDesktop {
		t.Fatalf("binding=%#v err=%v", binding, err)
	}
}

func TestCodexRuntimeLeaseAllowsConcurrentDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.accept("turn-remote"); err != nil {
		t.Fatal(err)
	}

	registry.observeDesktopSnapshot("thread-1", 3, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-local",
	})

	binding, _ := registry.threadBinding("thread-1")
	if binding.Runtime != CodexRuntimeDesktop || binding.ConflictReason != "" ||
		!binding.State.Active || binding.State.ActiveTurnID != "turn-remote" {
		t.Fatalf("binding=%#v，Desktop 的另一 turn 不应覆盖远程 lease", binding)
	}
	if err := lease.check(); err != nil {
		t.Fatalf("lease error=%v，Desktop 与 WeClaw 并存不应取消远程 turn", err)
	}
	lease.finish()
}

func TestCodexRuntimeLeaseAllowsConcurrentCompletedDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-old"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, initial); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.accept("turn-remote"); err != nil {
		t.Fatal(err)
	}

	registry.observeDesktopSnapshot("thread-1", 4, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-local", LastTurnStatus: "completed",
	})

	binding, _ := registry.threadBinding("thread-1")
	if err := lease.check(); err != nil {
		t.Fatalf("lease error=%v，Desktop 完成另一 turn 不应取消远程 turn", err)
	}
	if !binding.State.Active || binding.State.ActiveTurnID != "turn-remote" || binding.State.LastTurnID != "turn-old" {
		t.Fatalf("binding=%#v，Desktop 终态不应覆盖远程 lease", binding)
	}
	lease.finish()
}

func TestCodexRuntimeLeaseAcceptsFastCompletedRemoteTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-old"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, initial); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	registry.observeDesktopSnapshot("thread-1", 5, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-remote", LastTurnStatus: "completed",
	})

	if err := lease.accept("turn-remote"); err != nil {
		t.Fatalf("accept fast completed turn: %v", err)
	}
	if err := lease.check(); err != nil {
		t.Fatalf("lease check: %v", err)
	}
	lease.finish()
}

func TestCodexRuntimeLeaseRejectsChangedGeneration(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	registry.mu.Lock()
	binding := registry.threads["thread-1"]
	binding.RuntimeGeneration++
	registry.threads["thread-1"] = binding
	registry.mu.Unlock()

	if err := lease.check(); !errors.Is(err, ErrCodexRuntimeUnavailable) {
		t.Fatalf("lease error=%v，want runtime unavailable", err)
	}
	lease.finish()
}

func TestCodexSharedHostSerializesDifferentFrontendRoutesPerThread(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	first := remoteCodexRuntimeRequest("thread-1", "feishu-window", 1)
	second := remoteCodexRuntimeRequest("thread-1", "wechat-window", 9)
	if _, err := registry.activateRuntime(first, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.activateRuntime(second, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatalf("second frontend binding should be observable during lease: %v", err)
	}
	if _, err := registry.beginTurn(second); !errors.Is(err, ErrCodexWriterBusy) {
		t.Fatalf("concurrent second writer error=%v, want writer busy", err)
	}
	lease.finish()

	if _, err := registry.activateRuntime(second, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	secondLease, err := registry.beginTurn(second)
	if err != nil {
		t.Fatalf("second frontend should write after lease release: %v", err)
	}
	secondLease.finish()
}

func TestCodexSharedHostLeaseRequiresAuthoritativeRuntime(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "feishu-window", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeUnknown, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.beginTurn(request); !errors.Is(err, ErrCodexRuntimeUnavailable) {
		t.Fatalf("beginTurn error=%v, want runtime unavailable", err)
	}
}

func TestCodexRuntimeRemoteIntentAcceptsUnleasedDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}

	binding := registry.observeDesktopSnapshot("thread-1", 4, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-local",
	})

	if binding.Runtime != CodexRuntimeDesktop || binding.ConflictReason != "" ||
		!binding.State.Active || binding.State.ActiveTurnID != "turn-local" {
		t.Fatalf("binding=%#v，空闲远程会话应接受 Desktop turn", binding)
	}
}

func TestCodexRuntimeRemoteIntentKeepsHandoffDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	state := CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-existing"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, state); err != nil {
		t.Fatal(err)
	}
	binding := registry.observeDesktopSnapshot("thread-1", 4, state)
	if binding.Runtime != CodexRuntimeDesktop || !binding.State.Active {
		t.Fatalf("binding=%#v，期望继续观察移交前任务", binding)
	}
}

func TestCodexRuntimeReconcilesObservedHandoffTurnBeforeTerminal(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	active := CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-existing",
	}
	if _, err := registry.reconcileObservedTurn(request, active); err != nil {
		t.Fatalf("reconcile active: %v", err)
	}

	binding := registry.observeDesktopSnapshot("thread-1", 5, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-existing", LastTurnStatus: "completed",
	})

	if binding.Runtime != CodexRuntimeDesktop || binding.State.Active || binding.State.LastTurnID != "turn-existing" {
		t.Fatalf("binding=%#v，已接管 turn 的终态不应触发冲突", binding)
	}
}

func TestCodexRuntimeReconcileAllowsSameTurnFromAnotherFrontendWhenControlNotEnforced(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	routeA := remoteCodexRuntimeRequest("thread-1", "route-a", 1)
	routeB := remoteCodexRuntimeRequest("thread-1", "route-b", 1)
	active := CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-shared",
	}
	if _, err := registry.activateRuntime(routeA, CodexRuntimeDesktop, active); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.activateRuntime(routeB, CodexRuntimeDesktop, active); err != nil {
		t.Fatal(err)
	}

	if _, err := registry.reconcileObservedTurn(routeA, active); err != nil {
		t.Fatalf("reconcile active from route A: %v", err)
	}
	terminal := CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-shared", LastTurnStatus: "completed",
	}
	if _, err := registry.reconcileObservedTurn(routeA, terminal); err != nil {
		t.Fatalf("reconcile terminal from route A: %v", err)
	}
}

func TestCodexRuntimeReconcileDoesNotClearExplicitConflict(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	state := CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-existing"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, state); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.markRuntimeConflict(request, "显式移交结果未确认"); err != nil {
		t.Fatal(err)
	}

	_, err := registry.reconcileObservedTurn(request, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-existing", LastTurnStatus: "completed",
	})

	if !errors.Is(err, ErrCodexRuntimeConflict) {
		t.Fatalf("error=%v，冲突态不能由终态同步自动解除", err)
	}
	binding, _ := registry.threadBinding("thread-1")
	if binding.Runtime != CodexRuntimeConflict {
		t.Fatalf("binding=%#v，冲突态被错误清除", binding)
	}
}

func TestCodexRuntimeReconcileTerminalAfterDesktopDisconnect(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	state := CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-existing"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, state); err != nil {
		t.Fatal(err)
	}
	registry.markDesktopDisconnected()

	binding, err := registry.reconcileObservedTurn(request, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-existing", LastTurnStatus: "completed",
	})

	if err != nil || binding.Runtime != CodexRuntimeUnknown || binding.State.Active || binding.State.LastTurnID != "turn-existing" {
		t.Fatalf("binding=%#v error=%v，断线后的同 turn 终态应只收敛 state", binding, err)
	}
}

func TestCodexRuntimeRemoteIntentAcceptsCompletedDesktopTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-old"}
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, initial); err != nil {
		t.Fatal(err)
	}

	binding := registry.observeDesktopSnapshot("thread-1", 6, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-local", LastTurnStatus: "completed",
	})

	if binding.Runtime != CodexRuntimeDesktop || binding.ConflictReason != "" ||
		binding.State.LastTurnID != "turn-local" || binding.State.LastTurnStatus != "completed" {
		t.Fatalf("binding=%#v，空闲远程会话应接受 Desktop 终态", binding)
	}
}

func TestCodexRuntimeConflictRequiresExplicitHandoffToRecover(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{loadErr: ErrCodexDesktopNoClient}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-old"}
	if _, err := a.codexOwners.activateRuntime(request, CodexRuntimeDesktop, initial); err != nil {
		t.Fatal(err)
	}
	if _, err := a.codexOwners.markRuntimeConflict(request, "显式移交结果未确认"); err != nil {
		t.Fatal(err)
	}

	runtime, _, inspectErr := a.probeCodexRuntime(context.Background(), request, codexRuntimeProbeOptions{})
	if runtime != CodexRuntimeConflict || !errors.Is(inspectErr, ErrCodexRuntimeConflict) {
		t.Fatalf("inspect runtime=%q err=%v", runtime, inspectErr)
	}
	runtime, _, handoffErr := a.probeCodexRuntime(context.Background(), request, codexRuntimeProbeOptions{allowConflictRecovery: true})
	if runtime != CodexRuntimeUnknown || handoffErr != nil {
		t.Fatalf("handoff runtime=%q err=%v", runtime, handoffErr)
	}
}

func TestCodexRuntimeConflictClearsOnConfirmedDesktopSnapshot(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(request, CodexRuntimeDesktop, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-old",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.markRuntimeConflict(request, "显式移交结果未确认"); err != nil {
		t.Fatal(err)
	}
	observed := CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-local",
	}
	binding := registry.observeDesktopSnapshot("thread-1", 8, observed)

	if binding.Runtime != CodexRuntimeDesktop || binding.ConflictReason != "" || binding.State.ActiveTurnID != "turn-local" {
		t.Fatalf("binding=%#v，已确认的 Desktop 快照应恢复可用 runtime", binding)
	}
}

func TestCodexRuntimeRemoteRouteHandoffReusesIdleWeClawRuntime(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{loadErr: ErrCodexDesktopNoClient}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe})
	current := remoteCodexRuntimeRequest("thread-1", "route-old", 1)
	state := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-old"}
	if _, err := a.codexOwners.activateRuntime(current, CodexRuntimeWeClaw, state); err != nil {
		t.Fatal(err)
	}
	next := remoteCodexRuntimeRequest("thread-1", "route-new", 2)

	binding, err := a.HandoffCodexRuntime(context.Background(), next)

	if err != nil || binding.Runtime != CodexRuntimeWeClaw || binding.Control.RouteKey != "route-new" {
		t.Fatalf("binding=%#v err=%v", binding, err)
	}
}

func TestExplicitDaemonTurnUsesValidatedWeClawRuntimeWithoutDesktopProbe(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{loadErr: ErrCodexDesktopNoClient}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, CodexHostMode: codexHostModeDaemon,
		CodexDesktopBridge: true, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe})
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	req := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := a.codexOwners.activateRuntime(req, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	a.threads[req.Ref.ConversationID] = req.Ref.ThreadID
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			turn := params.(codexTurnStartParams)
			a.notifyMu.Lock()
			ch := a.turnCh[turn.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "受控执行成功"}
			ch <- &codexTurnEvent{Kind: "completed", TurnID: "turn-1"}
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: req, Message: "继续任务",
	})

	if err != nil || reply != "受控执行成功" {
		t.Fatalf("reply=%q error=%v", reply, err)
	}
	if a.codexOwners.hasWriterLease("thread-1") {
		t.Fatal("turn 结束后 writer lease 未释放")
	}
	if probe.discoverCalls != 0 || probe.loadCalls != 0 {
		t.Fatalf("普通 turn 不应重新探测 Desktop: discover=%d load=%d", probe.discoverCalls, probe.loadCalls)
	}
}

func TestRunCodexTurnDoesNotCreateWriterLeaseWhileAccountGateIsExclusive(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{loadErr: ErrCodexDesktopNoClient}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe})
	req := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := a.codexOwners.activateRuntime(req, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	a.threads[req.Ref.ConversationID] = req.Ref.ThreadID
	turnStarted := make(chan struct{}, 1)
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			turn := params.(codexTurnStartParams)
			turnStarted <- struct{}{}
			a.notifyMu.Lock()
			ch := a.turnCh[turn.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "切号后执行"}
			ch <- &codexTurnEvent{Kind: "completed", TurnID: "turn-1"}
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	gate := a.ensureCodexAppServerGate()
	if err := gate.beginExclusive(); err != nil {
		t.Fatal(err)
	}

	runDone := make(chan error, 1)
	go func() {
		_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{Runtime: req, Message: "等待切号完成"})
		runDone <- err
	}()
	waitForCodexGateState(t, gate, codexAppServerDraining)
	time.Sleep(20 * time.Millisecond)
	if count, uncertain := a.codexOwners.anyWriterLeaseStatus(); count != 0 || uncertain {
		t.Fatalf("draining gate admitted writer lease: count=%d uncertain=%t", count, uncertain)
	}
	select {
	case <-turnStarted:
		t.Fatal("turn/start ran while account gate was exclusive")
	default:
	}

	gate.finishExclusive(false, true)
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("RunCodexTurn did not continue after account gate reopened")
	}
}

func TestRunCodexTurnPreflightSerializesAccountMaintenance(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	preflightStarted := make(chan struct{})
	releasePreflight := make(chan struct{})
	turnStartCalled := make(chan struct{})
	releaseTurn := make(chan struct{})
	var preflightOnce sync.Once
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			preflightOnce.Do(func() { close(preflightStarted) })
			<-releasePreflight
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			close(turnStartCalled)
			<-releaseTurn
			turn := params.(codexTurnStartParams)
			a.notifyMu.Lock()
			ch := a.turnCh[turn.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "完成"}
			ch <- &codexTurnEvent{Kind: "completed", TurnID: "turn-1"}
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	runDone := make(chan error, 1)
	go func() {
		_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
			Runtime: request, Message: "执行任务",
		})
		runDone <- err
	}()
	<-preflightStarted

	maintenanceResult := make(chan error, 1)
	go func() {
		a.codexAdmissionMu.Lock()
		defer a.codexAdmissionMu.Unlock()
		maintenanceResult <- a.ensureCodexAppServerGate().beginExclusive()
	}()
	select {
	case err := <-maintenanceResult:
		t.Fatalf("account maintenance entered during turn preflight: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(releasePreflight)
	<-turnStartCalled
	if err := <-maintenanceResult; !errors.Is(err, ErrCodexWriterBusy) {
		t.Fatalf("account maintenance error=%v, want ErrCodexWriterBusy after turn admission", err)
	}
	close(releaseTurn)
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("RunCodexTurn did not finish")
	}
}

func TestRunCodexTurnSteersActiveSharedHostWithoutLocalLease(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	turnStartCalls := 0
	turnSteerCalls := 0
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-existing","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			turnSteerCalls++
			steer := params.(map[string]interface{})
			if steer["expectedTurnId"] != "turn-existing" {
				return nil, fmt.Errorf("expectedTurnId=%v", steer["expectedTurnId"])
			}
			return json.RawMessage(`{"turnId":"turn-existing"}`), nil
		case "turn/start":
			turnStartCalls++
			return nil, fmt.Errorf("turn/start must not be called while host thread is active")
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-existing", "已合并补充输入")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充输入",
	})

	if err != nil || reply != "已合并补充输入" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	if turnStartCalls != 0 || turnSteerCalls != 1 {
		t.Fatalf("turn/start calls=%d turn/steer calls=%d, want 0/1", turnStartCalls, turnSteerCalls)
	}
	binding, ok := a.codexOwners.threadBinding(request.Ref.ThreadID)
	if !ok || !binding.State.Active || binding.State.ActiveTurnID != "turn-existing" {
		t.Fatalf("binding=%#v ok=%v, want authoritative active host state", binding, ok)
	}
}

func TestRunCodexTurnReadsAuthoritativeTurnBeforeSteeringPastLocalLease(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	local := remoteCodexRuntimeRequest("thread-1", "route-local", 1)
	local.Ref.ConversationID = "conversation-local"
	local.Intent.ConversationID = local.Ref.ConversationID
	if _, err := a.codexOwners.activateRuntime(local, CodexRuntimeWeClaw, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-local",
	}); err != nil {
		t.Fatal(err)
	}
	lease, err := a.codexOwners.beginTurn(local)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.finish)
	if err := lease.accept("turn-local"); err != nil {
		t.Fatal(err)
	}

	remote := remoteCodexRuntimeRequest("thread-1", "route-remote", 1)
	remote.Ref.ConversationID = "conversation-remote"
	remote.Intent.ConversationID = remote.Ref.ConversationID
	var methods []string
	var steered []string
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-authoritative","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			expected := params.(map[string]interface{})["expectedTurnId"].(string)
			steered = append(steered, expected)
			if expected != "turn-authoritative" {
				return nil, fmt.Errorf("expected turn id no longer matches active turn")
			}
			return json.RawMessage(`{"turnId":"turn-authoritative"}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-authoritative", "权威 turn 已接收")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: remote, Message: "补充到 Host 当前任务",
	})

	if err != nil || reply != "权威 turn 已接收" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	if len(methods) == 0 || methods[0] != "thread/read" {
		t.Fatalf("methods=%v, every input must read the authoritative Host before writing", methods)
	}
	if !reflect.DeepEqual(steered, []string{"turn-authoritative"}) {
		t.Fatalf("steered=%v, stale local lease must not receive the first write", steered)
	}
	if !a.codexOwners.hasWriterLease("thread-1") {
		t.Fatal("steering another frontend must not release the local turn lease")
	}
	lease.finish()
	binding, ok := a.codexOwners.threadBinding("thread-1")
	if !ok || !binding.State.Active || binding.State.ActiveTurnID != "turn-authoritative" {
		t.Fatalf("binding=%#v ok=%v, finishing an older lease must preserve the newer authoritative turn", binding, ok)
	}
}

func TestHandoffCodexRuntimeReadsNotLoadedWithoutResuming(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	var methods []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"notLoaded"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		default:
			return nil, fmt.Errorf("binding must use only thread/read and thread/turns/list, got %s", method)
		}
	}
	binding, err := a.HandoffCodexRuntime(context.Background(), request)

	if err != nil || binding.Runtime != CodexRuntimeWeClaw || binding.State.ThreadID != "thread-1" {
		t.Fatalf("binding=%#v error=%v", binding, err)
	}
	if !reflect.DeepEqual(methods, []string{"thread/read", "thread/turns/list"}) {
		t.Fatalf("methods=%v, want metadata and bounded turn page", methods)
	}
	if threadID, ok := a.CurrentCodexThread(request.Ref.ConversationID); !ok || threadID != request.Ref.ThreadID {
		t.Fatalf("CurrentCodexThread()=(%q,%v), want (%q,true)", threadID, ok, request.Ref.ThreadID)
	}
}

func TestRunCodexTurnResumesNotLoadedAfterAuthorityRead(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	loaded := false
	var methods []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			status := "notLoaded"
			if loaded {
				status = "idle"
			}
			return json.RawMessage(fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":%q}}}`, status)), nil
		case "thread/resume":
			if len(methods) < 2 || methods[len(methods)-2] != "thread/turns/list" {
				return nil, fmt.Errorf("thread/resume ran before authoritative thread/read: %v", methods)
			}
			loaded = true
			return json.RawMessage(`{"thread":{"id":"thread-1"}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			go func() {
				a.dispatchToTurnCh("thread-1", &codexTurnEvent{Kind: "started", TurnID: "turn-1"})
				a.dispatchToTurnCh("thread-1", &codexTurnEvent{TurnID: "turn-1", ItemID: "answer", Delta: "完成"})
				a.dispatchToTurnCh("thread-1", &codexTurnEvent{Kind: "completed", TurnID: "turn-1"})
			}()
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "执行任务",
	})

	if err != nil || reply != "完成" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	wantPrefix := []string{"thread/read", "thread/turns/list", "thread/resume", "thread/read", "thread/turns/list", "turn/start"}
	if !reflect.DeepEqual(methods, wantPrefix) {
		t.Fatalf("methods=%v, want %v", methods, wantPrefix)
	}
}

func TestRunCodexTurnSteersNotLoadedThreadWithActiveTurn(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var methods []string
	var steerExpected []string
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"notLoaded","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-active","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			requestParams := params.(map[string]interface{})
			steerExpected = append(steerExpected, requestParams["expectedTurnId"].(string))
			return json.RawMessage(`{"turnId":"turn-active"}`), nil
		case "thread/resume":
			return nil, fmt.Errorf("thread thread-1 already has an active writer")
		case "turn/start":
			return nil, fmt.Errorf("turn/start must not be used for an active turn")
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-active", "补充输入已处理")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充当前任务",
	})

	if err != nil || reply != "补充输入已处理" {
		t.Fatalf("RunCodexTurn reply=%q error=%v methods=%v", reply, err, methods)
	}
	if !reflect.DeepEqual(steerExpected, []string{"turn-active"}) {
		t.Fatalf("steer expectedTurnId=%v, want one authoritative active turn", steerExpected)
	}
	steered, subscriptions := false, 0
	for _, method := range methods {
		switch method {
		case "turn/steer":
			steered = true
		case "thread/resume":
			subscriptions++
			if !steered {
				t.Fatalf("methods=%v, observer subscription must not gate active input", methods)
			}
		case "turn/start":
			t.Fatalf("methods=%v, active input must not start another turn", methods)
		}
	}
	if subscriptions != 1 {
		t.Fatalf("methods=%v, want one observer subscription attempt after steer", methods)
	}
}

func TestRunCodexTurnUsesDesktopFollowerWhenCodeModeHostOwnsWriter(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe, desktopBridge: true})
	a.codexDesktopCoordination = true
	a.codexDesktopHostSelection = false
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)

	caller := &codexDesktopActionCaller{result: json.RawMessage(`{}`)}
	actions := newCodexDesktopActions(caller, func() string { return "sender-1" })
	state := newCodexDesktopStateStore(codexDesktopStateOptions{now: time.Now, actions: actions})
	raw := desktopStateFixture("thread-1", "active")
	raw["turns"] = []any{desktopTurnFixture("turn-desktop", "inProgress", nil)}
	if _, err := state.applySnapshot(codexDesktopSnapshotSpec{
		threadID: "thread-1", epoch: 1, revision: 1, raw: raw,
	}); err != nil {
		t.Fatal(err)
	}
	a.desktopRuntime = &codexDesktopRuntime{state: state, actions: actions}

	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var methods []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"notLoaded"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "thread/resume":
			return nil, fmt.Errorf("agent error: thread thread-1 already has an active writer")
		default:
			return nil, fmt.Errorf("daemon must not receive %s after the Desktop writer is identified", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-desktop", "补充输入已处理")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充当前 App 任务",
	})

	if err != nil || reply != "补充输入已处理" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	if !reflect.DeepEqual(methods, []string{"thread/read", "thread/turns/list", "thread/resume"}) {
		t.Fatalf("daemon methods=%v, want read, turn page, then one resume attempt", methods)
	}
	if probe.loadCalls != 1 {
		t.Fatalf("Desktop history loads=%d, want 1", probe.loadCalls)
	}
	if len(caller.calls) != 1 || caller.calls[0].method != "thread-follower-steer-turn" {
		t.Fatalf("Desktop calls=%#v, want one steer", caller.calls)
	}
	payload := caller.calls[0].params.(codexDesktopSteerTurnPayload)
	if payload.ExpectedTurnID != "turn-desktop" || len(payload.Input) != 1 || payload.Input[0].Text != "补充当前 App 任务" {
		t.Fatalf("Desktop steer payload=%#v", payload)
	}
	binding, ok := a.codexOwners.threadBinding("thread-1")
	if !ok || binding.Runtime != CodexRuntimeDesktop || binding.State.ActiveTurnID != "turn-desktop" {
		t.Fatalf("binding=%#v found=%v, want thread-scoped Desktop runtime", binding, ok)
	}
}

func TestRunCodexTurnDoesNotUseDesktopFollowerWithoutActiveTurnProof(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe, desktopBridge: true})
	a.codexDesktopCoordination = true
	a.codexDesktopHostSelection = false
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)

	caller := &codexDesktopActionCaller{result: json.RawMessage(`{}`)}
	a.desktopRuntime = &codexDesktopRuntime{
		state:   newCodexDesktopStateStore(codexDesktopStateOptions{now: time.Now}),
		actions: newCodexDesktopActions(caller, func() string { return "sender-1" }),
	}
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var methods []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"notLoaded"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "thread/resume":
			return nil, fmt.Errorf("agent error: thread thread-1 already has an active writer")
		default:
			return nil, fmt.Errorf("unexpected daemon method %s", method)
		}
	}

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "不得发送",
	})

	if err == nil || !strings.Contains(err.Error(), "already has an active writer") {
		t.Fatalf("RunCodexTurn error=%v, want original active-writer failure", err)
	}
	if !reflect.DeepEqual(methods, []string{"thread/read", "thread/turns/list", "thread/resume"}) {
		t.Fatalf("daemon methods=%v, want read, turn page, then one resume attempt", methods)
	}
	if probe.loadCalls != 1 || len(caller.calls) != 0 {
		t.Fatalf("Desktop history loads=%d calls=%#v, input must not be sent without active-turn proof", probe.loadCalls, caller.calls)
	}
	if binding, ok := a.codexOwners.threadBinding("thread-1"); ok && binding.Runtime == CodexRuntimeDesktop {
		t.Fatalf("binding=%#v, unproven Desktop runtime must not be committed", binding)
	}
}

func TestRunCodexTurnRejectsSystemErrorWithoutWriting(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var methods []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		methods = append(methods, method)
		if method != "thread/read" {
			return nil, fmt.Errorf("systemError thread must not be written, got %s", method)
		}
		return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"systemError"}}}`), nil
	}

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "不得排队或晚到执行",
	})

	var threadErr *CodexThreadNotWritableError
	if !errors.As(err, &threadErr) {
		t.Fatalf("RunCodexTurn error=%v, want *CodexThreadNotWritableError", err)
	}
	if threadErr.ThreadStatus != "systemError" || threadErr.Phase != CodexThreadRejectPhasePreflightRead {
		t.Fatalf("thread error=%#v, want systemError preflight_read", threadErr)
	}
	if errors.Is(err, ErrCodexRuntimeUnavailable) {
		t.Fatalf("thread write rejection must not be reported as runtime unavailable: %v", err)
	}
	if !reflect.DeepEqual(methods, []string{"thread/read"}) {
		t.Fatalf("methods=%v, want read-only failure", methods)
	}
}

func TestRunCodexTurnRejectsThreadStillNotWritableAfterResume(t *testing.T) {
	tests := []struct {
		name        string
		reReadState string
		wantMethods []string
	}{
		{
			name:        "still notLoaded",
			reReadState: "notLoaded",
			wantMethods: []string{"thread/read", "thread/turns/list", "thread/resume", "thread/read", "thread/turns/list"},
		},
		{
			name:        "becomes systemError",
			reReadState: "systemError",
			wantMethods: []string{"thread/read", "thread/turns/list", "thread/resume", "thread/read"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := NewACPAgent(ACPAgentConfig{
				Command: "codex", Args: []string{"app-server"},
				StateFile: filepath.Join(t.TempDir(), "state.json"),
			})
			request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
			a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
			resumeCalls := 0
			var methods []string
			a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
				methods = append(methods, method)
				switch method {
				case "thread/read":
					status := "notLoaded"
					if resumeCalls > 0 {
						status = test.reReadState
					}
					return json.RawMessage(fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":%q}}}`, status)), nil
				case "thread/turns/list":
					return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
				case "thread/resume":
					resumeCalls++
					return json.RawMessage(`{"thread":{"id":"thread-1"}}`), nil
				default:
					return nil, fmt.Errorf("unwritable thread must not be written, got %s", method)
				}
			}

			_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
				Runtime: request, Message: "不得写入",
			})

			var threadErr *CodexThreadNotWritableError
			if !errors.As(err, &threadErr) {
				t.Fatalf("RunCodexTurn error=%v, want *CodexThreadNotWritableError", err)
			}
			if threadErr.Phase != CodexThreadRejectPhasePostResumeRead || threadErr.ThreadStatus != test.reReadState {
				t.Fatalf("thread error=%#v, want post_resume_read status %q", threadErr, test.reReadState)
			}
			if errors.Is(err, ErrCodexRuntimeUnavailable) {
				t.Fatalf("thread write rejection must not be reported as runtime unavailable: %v", err)
			}
			if resumeCalls != 1 {
				t.Fatalf("resume calls=%d, want exactly one resume attempt", resumeCalls)
			}
			if !reflect.DeepEqual(methods, test.wantMethods) {
				t.Fatalf("methods=%v, want %v", methods, test.wantMethods)
			}
		})
	}
}

func TestValidateCodexThreadRejectsSystemErrorAsNotWritable(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method != "thread/read" {
			return nil, fmt.Errorf("validation must not call %s", method)
		}
		return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"systemError"}}}`), nil
	}

	_, err := a.ValidateCodexThread(context.Background(), "conversation-1", "thread-1")

	var threadErr *CodexThreadNotWritableError
	if !errors.As(err, &threadErr) {
		t.Fatalf("ValidateCodexThread error=%v, want *CodexThreadNotWritableError", err)
	}
	if threadErr.ThreadID != "thread-1" || threadErr.ThreadStatus != "systemError" ||
		threadErr.Phase != CodexThreadRejectPhaseSelectionValidate {
		t.Fatalf("thread error=%#v, want selection_validate systemError for thread-1", threadErr)
	}
	if errors.Is(err, ErrCodexRuntimeUnavailable) {
		t.Fatalf("selection rejection must not be reported as runtime unavailable: %v", err)
	}
}

func TestSubmitCodexSteerRejectsActiveThreadWithoutTurnID(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)

	_, err := a.submitCodexSteer(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "不得写入",
	}, CodexThreadState{
		ThreadID: "thread-1", ThreadStatus: "active", Active: true,
	}, 0)

	var threadErr *CodexThreadNotWritableError
	if !errors.As(err, &threadErr) {
		t.Fatalf("submitCodexSteer error=%v, want *CodexThreadNotWritableError", err)
	}
	if threadErr.ThreadID != "thread-1" || threadErr.ThreadStatus != "active" ||
		threadErr.Phase != CodexThreadRejectPhaseSteerMissingTurnID {
		t.Fatalf("thread error=%#v, want steer_missing_turn_id for active thread-1", threadErr)
	}
	if errors.Is(err, ErrCodexRuntimeUnavailable) {
		t.Fatalf("missing turn ID must not be reported as runtime unavailable: %v", err)
	}
}

func TestRunCodexTurnConvertsStartRaceToSteerExactlyOnce(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	active := false
	startCalls := 0
	steerCalls := 0
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			status := "idle"
			if active {
				status = "active"
			}
			return json.RawMessage(fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":%q,"activeFlags":[]}}}`, status)), nil
		case "thread/turns/list":
			if active {
				return json.RawMessage(`{"data":[{"id":"turn-other","status":"inProgress","items":[]}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			startCalls++
			active = true
			return nil, fmt.Errorf("thread already has an active turn")
		case "turn/steer":
			steerCalls++
			if params.(map[string]interface{})["expectedTurnId"] != "turn-other" {
				return nil, fmt.Errorf("wrong expected turn")
			}
			return json.RawMessage(`{"turnId":"turn-other"}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-other", "竞态输入已加入")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "同一条输入",
	})

	if err != nil || reply != "竞态输入已加入" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	if startCalls != 1 || steerCalls != 1 {
		t.Fatalf("start=%d steer=%d, want exactly 1/1", startCalls, steerCalls)
	}
}

func TestRunCodexTurnRereadsStaleSteerTurnID(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	activeTurnID := "turn-old"
	var steered []string
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(fmt.Sprintf(`{"data":[{"id":%q,"status":"inProgress","items":[]}],"nextCursor":null}`, activeTurnID)), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			expected := params.(map[string]interface{})["expectedTurnId"].(string)
			steered = append(steered, expected)
			if len(steered) == 1 {
				activeTurnID = "turn-new"
				return nil, fmt.Errorf("expected turn id no longer matches active turn")
			}
			return json.RawMessage(`{"turnId":"turn-new"}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-new", "新 turn 已接收")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充到最新任务",
	})

	if err != nil || reply != "新 turn 已接收" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	if !reflect.DeepEqual(steered, []string{"turn-old", "turn-new"}) {
		t.Fatalf("steered=%v, want stale then current turn", steered)
	}
}

func dispatchCodexRuntimeTestCompletion(a *ACPAgent, threadID string, turnID string, reply string) {
	go func() {
		for {
			a.notifyMu.Lock()
			registered := len(a.turnObservers[threadID]) > 0
			a.notifyMu.Unlock()
			if registered {
				a.dispatchToTurnCh(threadID, &codexTurnEvent{TurnID: turnID, ItemID: "answer", Delta: reply})
				a.dispatchToTurnCh(threadID, &codexTurnEvent{Kind: "completed", TurnID: turnID})
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
}

func TestDesktopBridgeSteersActiveSharedHostWithoutLocalLease(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe, desktopBridge: true})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	if _, err := a.codexOwners.activateRuntime(request, CodexRuntimeWeClaw, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-existing",
	}); err != nil {
		t.Fatal(err)
	}
	var calls []string
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		calls = append(calls, method)
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-existing","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			return json.RawMessage(`{"turnId":"turn-existing"}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-existing", "补充输入已处理")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充现有任务",
	})

	if err != nil || reply != "补充输入已处理" {
		t.Fatalf("RunCodexTurn reply=%q error=%v", reply, err)
	}
	steered := false
	for _, method := range calls {
		if method == "turn/start" {
			t.Fatalf("calls=%v, active shared Host must steer instead of starting a second turn", calls)
		}
		steered = steered || method == "turn/steer"
	}
	if !steered {
		t.Fatalf("calls=%v, want turn/steer", calls)
	}
}

func TestRunCodexTurnRetainsWriterLeaseAfterObservationDisconnect(t *testing.T) {
	a, request, _ := sharedHostObservationLossFixture(t)

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "执行任务",
		OnTurnStarted: func(_ CodexThreadRef, _ string) error {
			a.failRuntimeWaitersUncertain("shared app-server connection lost")
			return nil
		},
	})
	var interrupted *CodexTurnInterruptedError
	if !errors.As(err, &interrupted) || interrupted.TurnID != "turn-1" {
		t.Fatalf("RunCodexTurn error=%v interrupted=%#v", err, interrupted)
	}
	if !a.codexOwners.hasWriterLease("thread-1") {
		t.Fatal("observation disconnect released writer lease before terminal confirmation")
	}
	if _, err := a.codexOwners.beginTurn(request); !errors.Is(err, ErrCodexWriterBusy) {
		t.Fatalf("second writer error=%v, want ErrCodexWriterBusy", err)
	}

	interrupted.ConfirmTerminal()
	if a.codexOwners.hasWriterLease("thread-1") {
		t.Fatal("confirmed terminal did not release retained writer lease")
	}
	binding, _ := a.codexOwners.threadBinding("thread-1")
	if binding.State.Active || binding.State.ActiveTurnID != "" {
		t.Fatalf("binding=%#v, want confirmed inactive state", binding)
	}
}

func TestInspectCodexRuntimeReconcilesUncertainWriterLease(t *testing.T) {
	a, request, markTerminal := sharedHostObservationLossFixture(t)

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "执行任务",
		OnTurnStarted: func(_ CodexThreadRef, _ string) error {
			a.failRuntimeWaitersUncertain("shared app-server connection lost")
			return nil
		},
	})
	var interrupted *CodexTurnInterruptedError
	if !errors.As(err, &interrupted) {
		t.Fatalf("RunCodexTurn error=%v, want interrupted observation", err)
	}
	markTerminal()

	binding, err := a.InspectCodexRuntime(context.Background(), request)
	if err != nil {
		t.Fatalf("InspectCodexRuntime error=%v", err)
	}
	if a.codexOwners.hasWriterLease("thread-1") {
		t.Fatal("authoritative terminal snapshot did not release uncertain writer lease")
	}
	if binding.State.Active || binding.State.LastTurnID != "turn-1" || binding.State.LastTurnStatus != "completed" {
		t.Fatalf("binding=%#v, want reconciled terminal turn", binding)
	}
}

func TestUncertainLeaseReleasesWhenAuthoritativeIdleAdvancedPastAcceptedTurn(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-before", LastTurnStatus: "completed"}
	if _, err := registry.activateRuntime(request, CodexRuntimeWeClaw, initial); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.accept("turn-weclaw"); err != nil {
		t.Fatal(err)
	}
	lease.markUncertain()

	binding, retained, err := registry.reconcileUncertainSharedHostLease(request, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-app", LastTurnStatus: "completed",
	})

	if err != nil {
		t.Fatalf("reconcile error=%v", err)
	}
	if retained || registry.hasWriterLease(request.Ref.ThreadID) {
		t.Fatalf("retained=%v lease=%v, authoritative idle state must release the accepted old turn", retained, registry.hasWriterLease(request.Ref.ThreadID))
	}
	if binding.State.Active || binding.State.LastTurnID != "turn-app" {
		t.Fatalf("binding=%#v, want latest authoritative idle state", binding)
	}
}

func TestUncertainLeaseWithoutTurnIDDoesNotReleaseForUnmatchedTerminal(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	initial := CodexThreadState{ThreadID: "thread-1", LastTurnID: "turn-before", LastTurnStatus: "completed"}
	if _, err := registry.activateRuntime(request, CodexRuntimeWeClaw, initial); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	lease.markUncertain()

	binding, retained, err := registry.reconcileUncertainSharedHostLease(request, CodexThreadState{
		ThreadID: "thread-1", LastTurnID: "turn-unmatched", LastTurnStatus: "completed",
	})

	if err != nil {
		t.Fatalf("reconcile error=%v", err)
	}
	if !retained || !registry.hasWriterLease(request.Ref.ThreadID) {
		t.Fatalf("retained=%v lease=%v, empty turn ID must remain fail-closed", retained, registry.hasWriterLease(request.Ref.ThreadID))
	}
	if !binding.State.Active {
		t.Fatalf("binding=%#v, ambiguous terminal must remain active until explicit confirmation", binding)
	}
}

func sharedHostObservationLossFixture(t *testing.T) (*ACPAgent, CodexRuntimeRequest, func()) {
	t.Helper()
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	terminal := false
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			if terminal {
				return json.RawMessage(`{"data":[{"id":"turn-1","status":"completed","items":[]}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	return a, request, func() { terminal = true }
}

func TestCodexRuntimeRequestValidationRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		req  CodexRuntimeRequest
		want error
	}{
		{name: "缺少 thread", req: CodexRuntimeRequest{}},
		{
			name: "远程路由缺失",
			req: CodexRuntimeRequest{
				Ref:    CodexThreadRef{ConversationID: "conversation-1", ThreadID: "thread-1"},
				Intent: CodexControlIntent{Owner: CodexControlRemote},
			},
			want: ErrCodexControlRequired,
		},
		{
			name: "控制方无效",
			req: CodexRuntimeRequest{
				Ref:    CodexThreadRef{ConversationID: "conversation-1", ThreadID: "thread-1"},
				Intent: CodexControlIntent{Owner: CodexControlOwner("invalid")},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateCodexRuntimeRequest(test.req)
			if err == nil || test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error=%v，want=%v", err, test.want)
			}
		})
	}
	if err := validateCodexRuntimeRequest(CodexRuntimeRequest{
		Ref: CodexThreadRef{ConversationID: "conversation-1", ThreadID: "thread-1"},
	}); err != nil {
		t.Fatalf("shared frontend request without fabricated intent should be valid: %v", err)
	}
}

func TestHandoffCodexRuntimeUnclaimsWithoutDesktopProbe(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe})
	req := CodexRuntimeRequest{
		Ref:    CodexThreadRef{ConversationID: "conversation-1", ThreadID: "thread-1"},
		Intent: CodexControlIntent{Owner: CodexControlUnclaimed, Revision: 2},
	}

	binding, err := a.HandoffCodexRuntime(context.Background(), req)

	if err != nil || binding.Runtime != CodexRuntimeUnknown || binding.Control.Owner != CodexControlUnclaimed {
		t.Fatalf("binding=%#v error=%v", binding, err)
	}
	if probe.discoverCalls != 0 || probe.loadCalls != 0 {
		t.Fatalf("未认领不应探测 Desktop: discover=%d load=%d", probe.discoverCalls, probe.loadCalls)
	}
}

func TestHandoffCodexRuntimeDesktopClearsExplicitConflict(t *testing.T) {
	probe := &codexDesktopOwnerProbeFake{socketExists: true, processExists: true}
	a := newACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	}, acpAgentOptions{desktopProbe: probe, desktopBridge: true})
	remote := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := a.codexOwners.activateRuntime(remote, CodexRuntimeDesktop, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	a.codexOwners.observeDesktopSnapshot("thread-1", 2, CodexThreadState{
		ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-local",
	})
	desktop := CodexRuntimeRequest{
		Ref: remote.Ref, Intent: CodexControlIntent{Owner: CodexControlDesktop, Revision: 2},
	}

	binding, err := a.HandoffCodexRuntime(context.Background(), desktop)

	if err != nil || binding.Runtime != CodexRuntimeDesktop || binding.ConflictReason != "" {
		t.Fatalf("binding=%#v error=%v", binding, err)
	}
}

func remoteCodexRuntimeRequest(threadID string, routeKey string, revision uint64) CodexRuntimeRequest {
	conversationID := "conversation-" + routeKey
	return CodexRuntimeRequest{
		Ref: CodexThreadRef{ConversationID: conversationID, ThreadID: threadID},
		Intent: CodexControlIntent{
			Owner: CodexControlRemote, RouteKey: routeKey,
			ConversationID: conversationID, Revision: revision,
		},
	}
}

func TestReconcileUncertainSharedHostLeaseClosesResolvedChannel(t *testing.T) {
	registry := newCodexRuntimeOwnerRegistry()
	req := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	if _, err := registry.activateRuntime(req, CodexRuntimeWeClaw, CodexThreadState{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	lease, err := registry.beginTurn(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.accept("turn-1"); err != nil {
		t.Fatal(err)
	}
	lease.markUncertain()

	resolved, exists := registry.writerLeaseResolution("thread-1")
	if !exists || resolved == nil {
		t.Fatal("missing uncertain lease resolution channel")
	}

	_, retained, err := registry.reconcileUncertainSharedHostLease(req, CodexThreadState{
		ThreadID: "thread-1", Active: false, LastTurnID: "turn-1", LastTurnStatus: "completed",
	})
	if err != nil || retained {
		t.Fatalf("retained=%v err=%v", retained, err)
	}
	select {
	case <-resolved:
	case <-time.After(time.Second):
		t.Fatal("reconcileUncertainSharedHostLease did not close lease.resolvedCh")
	}
}
