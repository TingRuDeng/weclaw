package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/codexauth"
)

type accountTestKeyring struct {
	mu     sync.Mutex
	values map[string]string
}

func TestCodexAccountMutationsRejectWhileTurnAdmissionIsInProgress(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	a.codexAdmissionMu.Lock()
	defer a.codexAdmissionMu.Unlock()

	_, saveErr := a.SaveCodexAccount(context.Background(), CodexAccountSaveOptions{Label: "profile"})
	_, useErr := a.UseCodexAccount(context.Background(), "profile", 0)
	removeErr := a.RemoveCodexAccount(context.Background(), "profile")
	for operation, err := range map[string]error{
		"save":   saveErr,
		"use":    useErr,
		"remove": removeErr,
	} {
		if codexauth.ErrorCode(err) != codexauth.CodeBusy {
			t.Fatalf("%s error=%v code=%q, want busy", operation, err, codexauth.ErrorCode(err))
		}
	}
}

func TestCodexAccountSwitchContextSurvivesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	switchCtx, release := codexAccountSwitchContext(ctx)
	defer release()
	cancel()
	select {
	case <-switchCtx.Done():
		t.Fatalf("durable switch context canceled with caller: %v", switchCtx.Err())
	default:
	}
}

func (f *accountTestKeyring) Get(service, user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.values[service+"\x00"+user]
	if !ok {
		return "", errors.New("not found")
	}
	return value, nil
}

func (f *accountTestKeyring) Set(service, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[service+"\x00"+user] = password
	return nil
}

func (f *accountTestKeyring) Delete(service, user string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, service+"\x00"+user)
	return nil
}

func accountTestAuth(t *testing.T, email, accountID string) *codexauth.Snapshot {
	t.Helper()
	claims, err := json.Marshal(map[string]string{"email": email})
	if err != nil {
		t.Fatal(err)
	}
	idToken := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
	data, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]string{
			"access_token": "access-" + accountID, "refresh_token": "refresh-" + accountID,
			"id_token": idToken, "account_id": accountID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := codexauth.ParseSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type accountSwitchFixture struct {
	agent           *ACPAgent
	store           *codexauth.Store
	oldProfile      codexauth.Profile
	target          codexauth.Profile
	oldSnapshot     *codexauth.Snapshot
	newSnapshot     *codexauth.Snapshot
	runtimeMail     string
	accountReadHook func() (json.RawMessage, error)
	threadState     string
	threadListCalls int
	threadListHook  func(int, interface{}) (json.RawMessage, error)
	stopCalls       int
	startCalls      int
	startHook       func(*accountSwitchFixture) error
}

func newAccountSwitchFixture(t *testing.T) *accountSwitchFixture {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "weclaw")
	codexHome := filepath.Join(t.TempDir(), "codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("", "weclaw-account-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "codex.sock")
	keyring := &accountTestKeyring{values: make(map[string]string)}
	store, err := codexauth.NewStore(codexauth.StoreOptions{
		DataDir: dataDir, CodexHome: codexHome, SocketPath: socketPath, Keyring: keyring,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldSnapshot := accountTestAuth(t, "old@example.com", "old-account")
	newSnapshot := accountTestAuth(t, "new@example.com", "new-account")
	if err := codexauth.WriteAuthFile(store.AuthPath(), oldSnapshot); err != nil {
		t.Fatal(err)
	}
	oldProfile, err := store.Save(context.Background(), oldSnapshot, codexauth.SaveOptions{Label: "旧账号"})
	if err != nil {
		t.Fatal(err)
	}
	var target codexauth.Profile
	if err := store.WithTransaction(context.Background(), func(tx *codexauth.Transaction) error {
		var putErr error
		target, putErr = tx.PutSnapshot(newSnapshot, codexauth.SaveOptions{Label: "新账号"})
		return putErr
	}); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "codex", Command: "codex", Args: []string{"app-server"},
		AppServerSocket: socketPath, StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	fixture := &accountSwitchFixture{
		agent: a, store: store, oldProfile: oldProfile, target: target,
		oldSnapshot: oldSnapshot, newSnapshot: newSnapshot, runtimeMail: "old@example.com", threadState: "idle",
	}
	a.codexAccountStoreCall = func() (*codexauth.Store, error) { return store, nil }
	a.updateHostIdentityCall = func(string, codexauth.Profile) error { return nil }
	a.stopManagedHostCall = func(_ context.Context, socketPath string) error {
		fixture.stopCalls++
		a.mu.Lock()
		a.started = false
		a.mu.Unlock()
		metadata, err := a.readCodexHostMetadata(socketPath)
		if errors.Is(err, os.ErrNotExist) {
			// 未写入 metadata 的测试仍按无受管 Host 处理。
			return nil
		}
		if err != nil {
			return err
		}
		metadata.State = "stopped"
		metadata.StoppedAt = time.Now().UTC()
		return a.writeCodexHostMetadata(socketPath, metadata)
	}
	a.startManagedHostCall = func(_ context.Context, socketPath string) error {
		fixture.startCalls++
		if fixture.startHook != nil {
			if err := fixture.startHook(fixture); err != nil {
				// 启动失败时保持停服 metadata，供下一轮 turn 判断 Host 仍未恢复。
				return err
			}
		}
		snapshot, err := codexauth.ReadAuthFile(store.AuthPath())
		if err != nil {
			return err
		}
		switch {
		case snapshot.MatchesEmail("new@example.com"):
			fixture.runtimeMail = "new@example.com"
		case snapshot.MatchesEmail("old@example.com"):
			fixture.runtimeMail = "old@example.com"
		default:
			fixture.runtimeMail = "unknown@example.com"
		}
		metadata, err := a.readCodexHostMetadata(socketPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			metadata.State = "running"
			metadata.StoppedAt = time.Time{}
			if err := a.writeCodexHostMetadata(socketPath, metadata); err != nil {
				return err
			}
		}
		a.mu.Lock()
		a.started = true
		a.mu.Unlock()
		return nil
	}
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "account/read":
			if fixture.accountReadHook != nil {
				return fixture.accountReadHook()
			}
			return json.RawMessage(`{"account":{"type":"chatgpt","email":"` + fixture.runtimeMail + `","planType":"plus"},"requiresOpenaiAuth":false}`), nil
		case "account/rateLimits/read":
			return json.RawMessage(`{"rateLimitsByLimitId":{}}`), nil
		case "thread/list":
			fixture.threadListCalls++
			if fixture.threadListHook != nil {
				return fixture.threadListHook(fixture.threadListCalls, params)
			}
			return json.RawMessage(`{"data":[{"id":"thread-1","status":{"type":"` + fixture.threadState + `"}}],"nextCursor":null}`), nil
		default:
			return nil, errors.New("unexpected rpc: " + method)
		}
	}
	a.mu.Lock()
	a.started = true
	a.threads["conversation-1"] = "thread-1"
	a.mu.Unlock()
	return fixture
}

func markAccountFixtureHostManaged(t *testing.T, fixture *accountSwitchFixture) codexHostMetadata {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sleep", "30")
	configureACPProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	identity, err := inspectCodexHostProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	metadata := codexHostMetadata{
		Version: codexHostMetadataVersion, State: "running", PID: cmd.Process.Pid,
		ProcessGroupID: identity.pgid, UID: identity.uid, ProcessStart: identity.start,
		ObservedCommandHash: identity.commandHash,
		CommandFingerprint:  fixture.agent.configuredCodexHostCommandFingerprint(fixture.store.SocketPath()),
		SocketPath:          fixture.store.SocketPath(), Generation: 3, StartedAt: time.Now().UTC(),
		ActiveProfileID: string(fixture.oldProfile.ID), AccountFingerprint: fixture.oldProfile.AccountFingerprint,
	}
	if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), metadata); err != nil {
		t.Fatal(err)
	}
	return metadata
}

func TestReadCodexAccountAcceptsLoggedInChatGPTAccountWhenProviderRequiresAuth(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "codex", Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "account/read" {
			t.Fatalf("method=%q, want account/read", method)
		}
		refresh, ok := params.(map[string]bool)
		if !ok || !refresh["refreshToken"] {
			t.Fatalf("params=%#v, want refreshToken=true", params)
		}
		return json.RawMessage(`{"account":{"type":"chatgpt","email":"user@example.com","planType":"pro"},"requiresOpenaiAuth":true}`), nil
	}

	account, err := a.readCodexAccount(context.Background(), true)
	if err != nil {
		t.Fatalf("readCodexAccount() error=%v", err)
	}
	if account.Email != "user@example.com" || account.PlanType != "pro" {
		t.Fatalf("readCodexAccount()=%+v", account)
	}
}

func TestReadCodexAccountRejectsMissingAccount(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "codex", Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	a.rpcCall = func(context.Context, string, interface{}) (json.RawMessage, error) {
		return json.RawMessage(`{"account":null,"requiresOpenaiAuth":true}`), nil
	}

	_, err := a.readCodexAccount(context.Background(), false)
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("readCodexAccount() error=%v, code=%q", err, codexauth.ErrorCode(err))
	}
}

func TestUseCodexAccountRestartsHostAndPreservesThreadBindings(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	var phases []CodexAccountSwitchPhase
	ctx := WithCodexAccountSwitchProgress(context.Background(), func(phase CodexAccountSwitchPhase) {
		phases = append(phases, phase)
	})
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}
	result, err := fixture.agent.UseCodexAccount(ctx, fixture.target.Label, before.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Current.ID != fixture.target.ID || fixture.stopCalls != 1 || fixture.startCalls != 1 {
		t.Fatalf("result=%#v stop=%d start=%d", result, fixture.stopCalls, fixture.startCalls)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, err)
	}
	auth, err := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if err != nil || !auth.MatchesEmail("new@example.com") {
		t.Fatalf("target auth not projected: error=%v", err)
	}
	fixture.agent.mu.Lock()
	thread := fixture.agent.threads["conversation-1"]
	resume := fixture.agent.resumeOnFirstUse["conversation-1"]
	fixture.agent.mu.Unlock()
	if thread != "thread-1" || !resume {
		t.Fatalf("thread binding changed: thread=%q resume=%v", thread, resume)
	}
	if fixture.agent.ensureCodexAppServerGate().generation() != 2 {
		t.Fatalf("gate generation=%d", fixture.agent.ensureCodexAppServerGate().generation())
	}
	wantPhases := []CodexAccountSwitchPhase{CodexAccountSwitchChecking, CodexAccountSwitchSwitching, CodexAccountSwitchVerifying}
	if !reflect.DeepEqual(phases, wantPhases) {
		t.Fatalf("phases=%v want=%v", phases, wantPhases)
	}
}

func TestExternalCodexAccountProjectionCommitsAlreadyLiveAccountWithoutRestart(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	fixture.runtimeMail = "new@example.com"

	before, err := fixture.agent.CurrentCodexAccount(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if before.Sync.State != CodexAccountSyncPending ||
		before.Sync.AuthProfile == nil || before.Sync.AuthProfile.ID != fixture.target.ID ||
		before.Sync.LiveProfile == nil || before.Sync.LiveProfile.ID != fixture.target.ID {
		t.Fatalf("before sync=%#v", before.Sync)
	}

	result, err := fixture.agent.reconcileExternallyProjectedCodexAccount(context.Background(), before.Store.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Current.ID != fixture.target.ID || fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("result=%#v stop=%d start=%d", result, fixture.stopCalls, fixture.startCalls)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, err)
	}
	metadata, err := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if metadata.ActiveProfileID != string(fixture.target.ID) ||
		metadata.AccountFingerprint != fixture.target.AccountFingerprint {
		t.Fatalf("metadata=%#v", metadata)
	}
	after, err := fixture.agent.CurrentCodexAccount(context.Background(), false)
	if err != nil || after.Sync.State != CodexAccountSyncSynced {
		t.Fatalf("after store=%#v host=%#v sync=%#v error=%v", after.Store, after.Host, after.Sync, err)
	}
}

func TestUseCodexAccountReconcilesCodexAppSelectedAccount(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	fixture.runtimeMail = "new@example.com"
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}

	result, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Current.ID != fixture.target.ID ||
		fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("result=%#v stop=%d start=%d", result, fixture.stopCalls, fixture.startCalls)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, err)
	}
}

func TestExternalCodexAccountProjectionRestartsStaleHostBeforeTurn(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}

	if err := fixture.agent.ensureCodexAccountForTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.stopCalls != 1 || fixture.startCalls != 1 || fixture.runtimeMail != "new@example.com" {
		t.Fatalf("stop=%d start=%d runtime=%q", fixture.stopCalls, fixture.startCalls, fixture.runtimeMail)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, err)
	}
	fixture.agent.mu.Lock()
	resume := fixture.agent.resumeOnFirstUse["conversation-1"]
	fixture.agent.mu.Unlock()
	if !resume {
		t.Fatal("restarted threads were not marked for resume")
	}
}

func TestExternalCodexAccountProjectionRestartsWhenOldTokenCannotBeRead(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	fixture.accountReadHook = func() (json.RawMessage, error) {
		if fixture.startCalls == 0 {
			return nil, errors.New("old access token expired")
		}
		return json.RawMessage(`{"account":{"type":"chatgpt","email":"new@example.com","planType":"plus"},"requiresOpenaiAuth":false}`), nil
	}

	status, err := fixture.agent.CurrentCodexAccount(context.Background(), false)
	if err != nil || status.Sync.State != CodexAccountSyncPending {
		t.Fatalf("status=%#v error=%v", status.Sync, err)
	}
	if err := fixture.agent.ensureCodexAccountForTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.stopCalls != 1 || fixture.startCalls != 1 {
		t.Fatalf("stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, err)
	}
}

func TestExternalCodexAccountProjectionDefersWhileTurnIsActive(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	permit, err := fixture.agent.ensureCodexAppServerGate().acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.release()

	err = fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeBusy {
		t.Fatalf("error=%v", err)
	}
	if fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("busy sync touched host: stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
	current, _, currentErr := fixture.store.Current()
	if currentErr != nil || current == nil || current.ID != fixture.oldProfile.ID {
		t.Fatalf("busy sync changed current=%#v error=%v", current, currentErr)
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("new@example.com") {
		t.Fatalf("busy sync changed external auth: %v", authErr)
	}
}

func TestExternalCodexAccountProjectionRejectsUnsavedAccount(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	unknown := accountTestAuth(t, "unknown@example.com", "unknown-account")
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), unknown); err != nil {
		t.Fatal(err)
	}

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeTargetMismatch {
		t.Fatalf("error=%v", err)
	}
	if fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("unsaved sync touched host: stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
}

func TestCodexAccountTurnGateRejectsUnmanagedHostWhenProfilesExist(t *testing.T) {
	fixture := newAccountSwitchFixture(t)

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeUnmanagedHost {
		t.Fatalf("error=%v", err)
	}
	if fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("unmanaged gate touched host: stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
}

func TestExternalCodexAccountProjectionRollsBackFailedTargetStart(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	fixture.startHook = func(f *accountSwitchFixture) error {
		if f.startCalls == 1 {
			return errors.New("target start failed")
		}
		return nil
	}

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("error=%v", err)
	}
	if fixture.stopCalls != 1 || fixture.startCalls != 2 || fixture.runtimeMail != "old@example.com" {
		t.Fatalf("stop=%d start=%d runtime=%q", fixture.stopCalls, fixture.startCalls, fixture.runtimeMail)
	}
	current, _, currentErr := fixture.store.Current()
	if currentErr != nil || current == nil || current.ID != fixture.oldProfile.ID {
		t.Fatalf("current=%#v error=%v", current, currentErr)
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("old@example.com") {
		t.Fatalf("rollback auth error=%v", authErr)
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerRunning {
		t.Fatalf("gate=%s", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}
}

func TestExternalCodexAccountProjectionWithoutRollbackPointStaysRetryable(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	metadata := markAccountFixtureHostManaged(t, fixture)
	metadata.ActiveProfileID = ""
	metadata.AccountFingerprint = ""
	if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), metadata); err != nil {
		t.Fatal(err)
	}
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	fixture.startHook = func(f *accountSwitchFixture) error {
		if f.startCalls == 1 {
			return errors.New("target state runtime is temporarily unavailable")
		}
		return nil
	}

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("first sync error=%v, want retryable runtime unavailable", err)
	}
	status, statusErr := fixture.store.Status()
	if statusErr != nil {
		t.Fatal(statusErr)
	}
	if status.LastSwitch == nil || status.LastSwitch.Status != "external_sync_deferred" {
		t.Fatalf("last switch=%#v, want external_sync_deferred", status.LastSwitch)
	}
	if codexauth.IsUnsafeSwitchRecord(status.LastSwitch) {
		t.Fatalf("external_sync_deferred must remain retryable: %#v", status.LastSwitch)
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerRunning {
		t.Fatalf("gate=%s, want running retry gate", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("new@example.com") {
		t.Fatalf("external target auth was not preserved: %v", authErr)
	}

	// 生产路径在下一轮 turn 会先 ensureStarted 恢复已停服的 Host；fixture 因
	// rpcCall 非空短路 ensureStarted，这里显式模拟恢复启动。
	if err := fixture.agent.startManagedHost(context.Background(), fixture.store.SocketPath()); err != nil {
		t.Fatalf("recover host start error=%v", err)
	}
	if err := fixture.agent.ensureCodexAccountForTurn(context.Background()); err != nil {
		t.Fatalf("retry sync error=%v", err)
	}
	current, _, currentErr := fixture.store.Current()
	if currentErr != nil || current == nil || current.ID != fixture.target.ID {
		t.Fatalf("current=%#v error=%v", current, currentErr)
	}
	if fixture.stopCalls != 1 || fixture.startCalls != 2 {
		t.Fatalf("stop=%d start=%d, want one stop before failed start and one recovery start", fixture.stopCalls, fixture.startCalls)
	}
}

func TestExternalCodexAccountRollbackRestoresProfileFromManagedHost(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.WithTransaction(context.Background(), func(tx *codexauth.Transaction) error {
		return tx.SetActive(fixture.target.ID)
	}); err != nil {
		t.Fatal(err)
	}
	fixture.startHook = func(f *accountSwitchFixture) error {
		if f.startCalls == 1 {
			return errors.New("target start failed")
		}
		return nil
	}

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("error=%v", err)
	}
	current, _, currentErr := fixture.store.Current()
	if currentErr != nil || current == nil || current.ID != fixture.oldProfile.ID {
		t.Fatalf("current=%#v error=%v", current, currentErr)
	}
}

func TestDoctorCodexAccountsReportsExternalAccountDrift(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}

	status, err := fixture.agent.CurrentCodexAccount(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if status.Sync.State != CodexAccountSyncPending ||
		status.Sync.AuthProfile == nil || status.Sync.AuthProfile.ID != fixture.target.ID ||
		status.Sync.LiveProfile == nil || status.Sync.LiveProfile.ID != fixture.oldProfile.ID {
		t.Fatalf("sync=%#v", status.Sync)
	}

	result := fixture.agent.DoctorCodexAccounts(context.Background())
	if result.OK || !strings.Contains(result.Message, "自动收敛") {
		t.Fatalf("DoctorCodexAccounts()=%#v", result)
	}
	if fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("doctor mutated host: stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
	current, _, err := fixture.store.Current()
	if err != nil || current == nil || current.ID != fixture.oldProfile.ID {
		t.Fatalf("doctor mutated current=%#v error=%v", current, err)
	}
}

func TestSaveCodexAccountRejectsUnmanagedHostWithoutStoreMutation(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}

	_, err = fixture.agent.SaveCodexAccount(context.Background(), CodexAccountSaveOptions{Label: "不应保存"})
	if codexauth.ErrorCode(err) != codexauth.CodeUnmanagedHost {
		t.Fatalf("SaveCodexAccount() error=%v", err)
	}

	after, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("unmanaged host changed account store:\nbefore=%#v\nafter=%#v", before, after)
	}
}

func TestRemoveCodexAccountUsesRuntimeGate(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	permit, err := fixture.agent.ensureCodexAppServerGate().acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.release()
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.agent.RemoveCodexAccount(context.Background(), fixture.target.Label); codexauth.ErrorCode(err) != codexauth.CodeBusy {
		t.Fatalf("RemoveCodexAccount() error=%v", err)
	}
	after, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("busy remove changed store:\nbefore=%#v\nafter=%#v", before, after)
	}
}

func TestDoctorCodexAccountsPreservesUnsafeStoreResult(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	if err := fixture.store.WithTransaction(context.Background(), func(tx *codexauth.Transaction) error {
		tx.SetLastSwitch(codexauth.SwitchRecord{
			ProfileID: fixture.oldProfile.ID, Status: "rollback_failed", Message: "rollback failed", At: time.Now(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result := fixture.agent.DoctorCodexAccounts(context.Background())
	if result.OK || !strings.Contains(result.Message, "禁止写入") {
		t.Fatalf("DoctorCodexAccounts()=%#v", result)
	}
}

func TestSaveCodexAccountRollsBackStoreAndHostMetadataTogether(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	beforeMetadata := markAccountFixtureHostManaged(t, fixture)
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}
	fixture.agent.updateHostIdentityCall = func(socketPath string, profile codexauth.Profile) error {
		partial := beforeMetadata
		partial.ActiveProfileID = string(profile.ID)
		partial.AccountFingerprint = profile.AccountFingerprint
		if err := fixture.agent.writeCodexHostMetadata(socketPath, partial); err != nil {
			return err
		}
		return errors.New("metadata fsync outcome unknown")
	}

	_, err = fixture.agent.SaveCodexAccount(context.Background(), CodexAccountSaveOptions{Label: "待补偿账号"})
	if err == nil {
		t.Fatal("SaveCodexAccount() unexpectedly succeeded")
	}
	after, statusErr := fixture.store.Status()
	if statusErr != nil {
		t.Fatal(statusErr)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("failed save changed account store:\nbefore=%#v\nafter=%#v", before, after)
	}
	afterMetadata, metadataErr := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
	if metadataErr != nil {
		t.Fatal(metadataErr)
	}
	if !reflect.DeepEqual(afterMetadata, beforeMetadata) {
		t.Fatalf("failed save changed host metadata:\nbefore=%#v\nafter=%#v", beforeMetadata, afterMetadata)
	}
}

func TestCodexAccountIdentityUpdateRejectsStaleHostGeneration(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	expected := markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil

	replacement := expected
	replacement.Generation++
	replacement.StartedAt = replacement.StartedAt.Add(time.Second)
	if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), replacement); err != nil {
		t.Fatal(err)
	}

	err := fixture.agent.setManagedCodexHostAccountIdentity(
		context.Background(),
		fixture.store.SocketPath(),
		&expected,
		fixture.target,
	)
	if codexauth.ErrorCode(err) != codexauth.CodeConflict {
		t.Fatalf("setManagedCodexHostAccountIdentity() error=%v, want conflict", err)
	}
	got, err := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != replacement.Generation ||
		got.ActiveProfileID != replacement.ActiveProfileID ||
		got.AccountFingerprint != replacement.AccountFingerprint {
		t.Fatalf("stale account transaction overwrote replacement Host: got=%#v replacement=%#v", got, replacement)
	}
}

func TestSaveCodexAccountGenerationConflictDoesNotFailClosed(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = func(string, codexauth.Profile) error {
		return codexauth.NewError(codexauth.CodeConflict, "Host generation changed", nil)
	}
	before, err := fixture.store.Status()
	if err != nil {
		t.Fatal(err)
	}

	_, err = fixture.agent.SaveCodexAccount(
		context.Background(),
		CodexAccountSaveOptions{Label: "并发冲突账号"},
	)
	if codexauth.ErrorCode(err) != codexauth.CodeConflict {
		t.Fatalf("SaveCodexAccount() error=%v, want conflict", err)
	}
	after, statusErr := fixture.store.Status()
	if statusErr != nil {
		t.Fatal(statusErr)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("generation conflict changed account store:\nbefore=%#v\nafter=%#v", before, after)
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerRunning {
		t.Fatalf("gate=%s, write-before conflict must remain available", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}
}

func TestCodexAccountIdentityUpdateWaitsForHostLifecycleLock(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	expected := markAccountFixtureHostManaged(t, fixture)
	fixture.agent.updateHostIdentityCall = nil

	blocker := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "codex", Command: "codex", Args: []string{"app-server"},
		AppServerSocket: fixture.store.SocketPath(),
	})
	lockFile, err := blocker.acquireCodexHostStartupLock(context.Background(), fixture.store.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if lockFile != nil {
			releaseCodexHostStartupLock(lockFile)
		}
	}()

	updateDone := make(chan error, 1)
	lockContended := make(chan struct{}, 1)
	fixture.agent.codexHostLockContendedCall = func() {
		select {
		case lockContended <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		updateDone <- fixture.agent.setManagedCodexHostAccountIdentity(
			ctx,
			fixture.store.SocketPath(),
			&expected,
			fixture.target,
		)
	}()

	select {
	case <-lockContended:
	case <-ctx.Done():
		t.Fatal("identity update did not contend on the held lifecycle lock")
	}
	select {
	case err := <-updateDone:
		t.Fatalf("identity update completed while lifecycle lock remained held: %v", err)
	default:
	}

	releaseCodexHostStartupLock(lockFile)
	lockFile = nil
	select {
	case err := <-updateDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("identity update did not complete after lifecycle lock release")
	}

	got, err := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveProfileID != string(fixture.target.ID) ||
		got.AccountFingerprint != fixture.target.AccountFingerprint {
		t.Fatalf("metadata=%#v, want target account identity", got)
	}
}

func TestUseCodexAccountRollsBackTargetMismatch(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.startHook = func(f *accountSwitchFixture) error {
		if f.startCalls == 1 {
			f.runtimeMail = "wrong@example.com"
			f.agent.mu.Lock()
			f.agent.started = true
			f.agent.mu.Unlock()
			return errors.New("keep mismatched runtime identity")
		}
		return nil
	}
	// 第一次目标启动需要成功但返回错误账号，因此单独覆盖启动逻辑。
	fixture.agent.startManagedHostCall = func(context.Context, string) error {
		fixture.startCalls++
		if fixture.startCalls == 1 {
			fixture.runtimeMail = "wrong@example.com"
		} else {
			fixture.runtimeMail = "old@example.com"
		}
		fixture.agent.mu.Lock()
		fixture.agent.started = true
		fixture.agent.mu.Unlock()
		return nil
	}
	before, _ := fixture.store.Status()
	_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if codexauth.ErrorCode(err) != codexauth.CodeTargetMismatch {
		t.Fatalf("UseCodexAccount() error=%v", err)
	}
	if fixture.stopCalls != 2 || fixture.startCalls != 2 {
		t.Fatalf("rollback stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
	current, _, currentErr := fixture.store.Current()
	if currentErr != nil || current == nil || current.ID != fixture.oldProfile.ID {
		t.Fatalf("current=%#v error=%v", current, currentErr)
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("old@example.com") {
		t.Fatalf("old auth not restored: %v", authErr)
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerRunning {
		t.Fatalf("gate state=%s", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}
}

func TestUseCodexAccountRollbackFailureFailsClosed(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.agent.startManagedHostCall = func(context.Context, string) error {
		fixture.startCalls++
		fixture.agent.mu.Lock()
		fixture.agent.started = false
		fixture.agent.mu.Unlock()
		return errors.New("host start failed")
	}
	before, _ := fixture.store.Status()
	_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if codexauth.ErrorCode(err) != codexauth.CodeRollbackFailed {
		t.Fatalf("UseCodexAccount() error=%v", err)
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerFailed {
		t.Fatalf("gate state=%s", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}
	if _, acquireErr := fixture.agent.ensureCodexAppServerGate().acquire(context.Background()); !errors.Is(acquireErr, ErrCodexRuntimeUnavailable) {
		t.Fatalf("failed gate acquire error=%v", acquireErr)
	}

	// fail-closed 不能只存在于当前进程内存；服务重启后仍必须从账户索引恢复。
	restarted := NewACPAgent(ACPAgentConfig{
		ConfiguredName:  "codex",
		Command:         "codex",
		Args:            []string{"app-server"},
		AppServerSocket: fixture.store.SocketPath(),
	})
	restarted.codexAccountStoreCall = func() (*codexauth.Store, error) { return fixture.store, nil }
	if restarted.ensureCodexAppServerGate().stateSnapshot() != codexAppServerFailed {
		t.Fatalf("restarted gate state=%s", restarted.ensureCodexAppServerGate().stateSnapshot())
	}
	if _, acquireErr := restarted.ensureCodexAppServerGate().acquire(context.Background()); !errors.Is(acquireErr, ErrCodexRuntimeUnavailable) {
		t.Fatalf("restarted failed gate acquire error=%v", acquireErr)
	}
}

func TestUseCodexAccountPersistsSwitchJournalBeforeStoppingHost(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.agent.stopManagedHostCall = func(context.Context, string) error {
		status, err := fixture.store.Status()
		if err != nil {
			t.Fatal(err)
		}
		if status.LastSwitch == nil || status.LastSwitch.Status != "switching" || status.LastSwitch.ProfileID != fixture.target.ID {
			t.Fatalf("switch journal=%#v", status.LastSwitch)
		}
		return errors.New("host stop outcome unknown")
	}
	before, _ := fixture.store.Status()
	_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if err == nil {
		t.Fatal("UseCodexAccount() unexpectedly succeeded")
	}
	if fixture.agent.ensureCodexAppServerGate().stateSnapshot() != codexAppServerFailed {
		t.Fatalf("gate state=%s", fixture.agent.ensureCodexAppServerGate().stateSnapshot())
	}

	restarted := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "codex", Command: "codex", Args: []string{"app-server"},
		AppServerSocket: fixture.store.SocketPath(), StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	restarted.codexAccountStoreCall = func() (*codexauth.Store, error) { return fixture.store, nil }
	if restarted.ensureCodexAppServerGate().stateSnapshot() != codexAppServerFailed {
		t.Fatalf("restarted gate state=%s", restarted.ensureCodexAppServerGate().stateSnapshot())
	}
}

func TestUseCodexAccountRejectsActiveOrUncertainWorkWithoutMutation(t *testing.T) {
	t.Run("active app-server thread", func(t *testing.T) {
		fixture := newAccountSwitchFixture(t)
		fixture.threadState = "active"
		before, _ := fixture.store.Status()
		_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
		if codexauth.ErrorCode(err) != codexauth.CodeBusy || fixture.stopCalls != 0 || fixture.startCalls != 0 {
			t.Fatalf("error=%v stop=%d start=%d", err, fixture.stopCalls, fixture.startCalls)
		}
		auth, _ := codexauth.ReadAuthFile(fixture.store.AuthPath())
		if !auth.MatchesEmail("old@example.com") {
			t.Fatal("active-thread rejection changed auth")
		}
	})

	t.Run("uncertain writer lease", func(t *testing.T) {
		fixture := newAccountSwitchFixture(t)
		fixture.agent.codexOwners.mu.Lock()
		fixture.agent.codexOwners.leases["thread-1"] = &codexWriterLeaseState{uncertain: true}
		fixture.agent.codexOwners.mu.Unlock()
		before, _ := fixture.store.Status()
		_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
		if codexauth.ErrorCode(err) != codexauth.CodeBusy || fixture.stopCalls != 0 {
			t.Fatalf("error=%v stop=%d", err, fixture.stopCalls)
		}
	})

	t.Run("unknown app-server thread", func(t *testing.T) {
		fixture := newAccountSwitchFixture(t)
		fixture.threadState = "mystery"
		before, _ := fixture.store.Status()
		_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
		if codexauth.ErrorCode(err) != codexauth.CodeBusy || fixture.stopCalls != 0 {
			t.Fatalf("error=%v stop=%d", err, fixture.stopCalls)
		}
	})
}

func TestUseCodexAccountRechecksAllThreadsImmediatelyBeforeStoppingHost(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.threadListHook = func(call int, _ interface{}) (json.RawMessage, error) {
		state := "idle"
		// 第一次 ensureAllCodexThreadsIdle 会查询未归档和已归档两页；
		// lifecycle lock 内的第二次检查从第 3 次调用开始。
		if call == 3 {
			state = "active"
		}
		return json.RawMessage(`{"data":[{"id":"thread-1","status":{"type":"` + state + `"}}],"nextCursor":null}`), nil
	}
	before, _ := fixture.store.Status()
	_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if codexauth.ErrorCode(err) != codexauth.CodeBusy || fixture.stopCalls != 0 || fixture.startCalls != 0 {
		t.Fatalf("error=%v calls=%d stop=%d start=%d", err, fixture.threadListCalls, fixture.stopCalls, fixture.startCalls)
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("old@example.com") {
		t.Fatalf("late active thread changed auth: %v", authErr)
	}
}

func TestEnsureAllCodexThreadsIdleTraversesPagination(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.threadListHook = func(call int, params interface{}) (json.RawMessage, error) {
		request, _ := params.(map[string]interface{})
		if call == 1 {
			if _, hasCursor := request["cursor"]; hasCursor {
				t.Fatalf("first page unexpectedly had cursor: %#v", request)
			}
			return json.RawMessage(`{"data":[{"id":"thread-1","status":{"type":"idle"}}],"nextCursor":"page-2"}`), nil
		}
		if call == 2 {
			if request["cursor"] != "page-2" {
				t.Fatalf("second page cursor=%#v", request["cursor"])
			}
			return json.RawMessage(`{"data":[{"id":"thread-2","status":{"type":"active"}}],"nextCursor":null}`), nil
		}
		return nil, errors.New("unexpected page")
	}
	if err := fixture.agent.ensureAllCodexThreadsIdle(context.Background()); codexauth.ErrorCode(err) != codexauth.CodeBusy || !errors.Is(err, ErrCodexWriterBusy) {
		t.Fatalf("error=%v, want active writer busy", err)
	}
	if fixture.threadListCalls != 2 {
		t.Fatalf("thread/list calls=%d", fixture.threadListCalls)
	}
}

func TestEnsureAllCodexThreadsIdleKeepsUnknownStateDistinctFromWriterBusy(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	fixture.threadListHook = func(int, interface{}) (json.RawMessage, error) {
		return json.RawMessage(`{"data":[{"id":"thread-1","status":{"type":"mystery"}}],"nextCursor":null}`), nil
	}

	err := fixture.agent.ensureAllCodexThreadsIdle(context.Background())

	if codexauth.ErrorCode(err) != codexauth.CodeBusy || errors.Is(err, ErrCodexWriterBusy) {
		t.Fatalf("error=%v, unknown state must stay fail-closed without writer-busy classification", err)
	}
}

func TestConcurrentCodexAccountSwitchCommitsOnlyOnce(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.threadListHook = func(call int, _ interface{}) (json.RawMessage, error) {
		if call == 1 {
			close(entered)
			<-release
		}
		return json.RawMessage(`{"data":[{"id":"thread-1","status":{"type":"idle"}}],"nextCursor":null}`), nil
	}
	before, _ := fixture.store.Status()
	firstDone := make(chan error, 1)
	go func() {
		_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
		firstDone <- err
	}()
	<-entered
	if _, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision); codexauth.ErrorCode(err) != codexauth.CodeBusy {
		t.Fatalf("second switch error=%v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first switch error=%v", err)
	}
	if fixture.stopCalls != 1 || fixture.startCalls != 1 {
		t.Fatalf("stop=%d start=%d", fixture.stopCalls, fixture.startCalls)
	}
}

func TestReconcileExternallyProjectedCodexAccountSurvivesCallerCancellation(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	markAccountFixtureHostManaged(t, fixture)
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	baseStop := fixture.agent.stopManagedHostCall
	fixture.agent.stopManagedHostCall = func(opCtx context.Context, sock string) error {
		cancel()
		if opCtx.Err() != nil {
			return opCtx.Err()
		}
		return baseStop(opCtx, sock)
	}

	result, err := fixture.agent.reconcileExternallyProjectedCodexAccount(ctx, 0)
	if err != nil {
		t.Fatalf("reconcileExternallyProjectedCodexAccount err=%v, want survival across caller cancellation", err)
	}
	if result.Current.ID != fixture.target.ID || fixture.startCalls != 1 {
		t.Fatalf("result=%#v startCalls=%d", result, fixture.startCalls)
	}
}

func TestRollbackCodexAccountSwitchStopsExternallyLiveTargetHost(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	accountReadCalls := 0
	fixture.accountReadHook = func() (json.RawMessage, error) {
		accountReadCalls++
		if accountReadCalls == 2 {
			return nil, errors.New("handshake account/read failed")
		}
		return json.RawMessage(`{"account":{"type":"chatgpt","email":"` + fixture.runtimeMail + `","planType":"plus"},"requiresOpenaiAuth":false}`), nil
	}
	socketPath := fixture.store.SocketPath()
	writeRunningMetadata := func(active bool) error {
		metadata := codexHostMetadata{
			Version: codexHostMetadataVersion, Manager: codexHostManagerWeClaw, State: "running",
			PID: os.Getpid(), ProcessGroupID: os.Getpid(), UID: uint32(os.Geteuid()),
			ProcessStart: "fixture-start", ObservedCommandHash: "fixture-command",
			CommandFingerprint: fixture.agent.configuredCodexHostCommandFingerprint(socketPath),
			SocketPath:         socketPath, Generation: 3, StartedAt: time.Now().UTC(),
		}
		if active {
			metadata.ActiveProfileID = string(fixture.target.ID)
			metadata.AccountFingerprint = fixture.target.AccountFingerprint
		}
		return fixture.agent.writeCodexHostMetadata(socketPath, metadata)
	}
	fixture.agent.stopManagedHostCall = func(context.Context, string) error {
		fixture.stopCalls++
		fixture.agent.mu.Lock()
		fixture.agent.started = false
		fixture.agent.mu.Unlock()
		metadata, err := fixture.agent.readCodexHostMetadata(socketPath)
		if err == nil {
			metadata.State = "stopped"
			if err := fixture.agent.writeCodexHostMetadata(socketPath, metadata); err != nil {
				return err
			}
		}
		return nil
	}
	fixture.agent.startManagedHostCall = func(context.Context, string) error {
		fixture.startCalls++
		if fixture.startCalls == 1 {
			// The target Host is alive outside this client: started stays false,
			// while lifecycle metadata and the socket still prove the process.
			fixture.agent.mu.Lock()
			fixture.agent.started = false
			fixture.agent.mu.Unlock()
			return writeRunningMetadata(true)
		}
		fixture.agent.mu.Lock()
		fixture.agent.started = true
		fixture.agent.mu.Unlock()
		fixture.runtimeMail = "old@example.com"
		return nil
	}

	before, _ := fixture.store.Status()
	_, err := fixture.agent.UseCodexAccount(context.Background(), fixture.target.Label, before.Revision)
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("UseCodexAccount error=%v, want retryable runtime-unavailable rollback", err)
	}
	if fixture.stopCalls != 2 || fixture.startCalls != 2 {
		t.Fatalf("stop=%d start=%d, want target rollback stop after external Host liveness", fixture.stopCalls, fixture.startCalls)
	}
	auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
	if authErr != nil || !auth.MatchesEmail("old@example.com") {
		t.Fatalf("rollback auth error=%v, want old credentials restored", authErr)
	}
}

func TestRollbackCodexAccountFirstSwitchClearsAccountBindingMetadata(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	metadata := codexHostMetadata{
		Version: codexHostMetadataVersion, Manager: codexHostManagerWeClaw, State: "running",
		PID: os.Getpid(), ProcessGroupID: os.Getpid(), UID: uint32(os.Geteuid()),
		ProcessStart: "fixture-start", ObservedCommandHash: "fixture-command",
		CommandFingerprint: fixture.agent.configuredCodexHostCommandFingerprint(fixture.store.SocketPath()),
		SocketPath:         fixture.store.SocketPath(), Generation: 3, StartedAt: time.Now().UTC(),
		ActiveProfileID:    string(fixture.oldProfile.ID),
		AccountFingerprint: fixture.oldProfile.AccountFingerprint,
	}
	if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), metadata); err != nil {
		t.Fatal(err)
	}
	fixture.agent.codexHostProcessIdentityCall = func(int) (codexProcessIdentity, error) {
		return codexProcessIdentity{
			uid: metadata.UID, pgid: metadata.ProcessGroupID,
			start: metadata.ProcessStart, commandHash: metadata.ObservedCommandHash,
		}, nil
	}
	fixture.agent.mu.Lock()
	fixture.agent.started = true
	fixture.agent.mu.Unlock()

	if err := fixture.agent.rollbackCodexAccountSwitch(
		context.Background(), fixture.store, fixture.oldSnapshot, nil,
	); err != nil {
		t.Fatalf("rollbackCodexAccountSwitch: %v", err)
	}
	updated, err := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if updated.ActiveProfileID != "" || updated.AccountFingerprint != "" {
		t.Fatalf("metadata=%#v, want account binding cleared for first switch", updated)
	}
	if updated.PID != metadata.PID || updated.ProcessGroupID != metadata.ProcessGroupID ||
		updated.Generation != metadata.Generation || updated.ProcessStart != metadata.ProcessStart ||
		updated.ObservedCommandHash != metadata.ObservedCommandHash {
		t.Fatalf("metadata=%#v, want process identity and generation preserved", updated)
	}
}

func TestExternalCodexAccountProjectionWithoutRollbackPointStopsDetachedLiveHost(t *testing.T) {
	fixture := newAccountSwitchFixture(t)
	metadata := codexHostMetadata{
		Version: codexHostMetadataVersion, Manager: codexHostManagerWeClaw, State: "running",
		PID: os.Getpid(), ProcessGroupID: os.Getpid(), UID: uint32(os.Geteuid()),
		ProcessStart: "fixture-start", ObservedCommandHash: "fixture-command",
		CommandFingerprint: fixture.agent.configuredCodexHostCommandFingerprint(fixture.store.SocketPath()),
		SocketPath:         fixture.store.SocketPath(), Generation: 3, StartedAt: time.Now().UTC(),
	}
	if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), metadata); err != nil {
		t.Fatal(err)
	}
	fixture.agent.codexHostProcessIdentityCall = func(int) (codexProcessIdentity, error) {
		return codexProcessIdentity{
			uid: metadata.UID, pgid: metadata.ProcessGroupID,
			start: metadata.ProcessStart, commandHash: metadata.ObservedCommandHash,
		}, nil
	}
	fixture.agent.updateHostIdentityCall = nil
	if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
		t.Fatal(err)
	}
	socketPath := fixture.store.SocketPath()
	fixture.agent.stopManagedHostCall = func(context.Context, string) error {
		fixture.stopCalls++
		fixture.agent.mu.Lock()
		fixture.agent.started = false
		fixture.agent.mu.Unlock()
		current, err := fixture.agent.readCodexHostMetadata(socketPath)
		if err == nil {
			current.State = "stopped"
			return fixture.agent.writeCodexHostMetadata(socketPath, current)
		}
		return nil
	}
	fixture.agent.startManagedHostCall = func(context.Context, string) error {
		fixture.startCalls++
		// The target Host is alive outside this client even though the local
		// client never reached a started state.
		metadata.State = "running"
		if err := fixture.agent.writeCodexHostMetadata(socketPath, metadata); err != nil {
			return err
		}
		fixture.agent.mu.Lock()
		fixture.agent.started = false
		fixture.agent.mu.Unlock()
		return nil
	}

	err := fixture.agent.ensureCodexAccountForTurn(context.Background())
	if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
		t.Fatalf("first sync error=%v, want retryable runtime unavailable", err)
	}
	if fixture.stopCalls != 2 {
		t.Fatalf("stopCalls=%d, want initial stop plus external live Host stop", fixture.stopCalls)
	}
	status, statusErr := fixture.store.Status()
	if statusErr != nil {
		t.Fatal(statusErr)
	}
	if status.LastSwitch == nil || status.LastSwitch.Status != "external_sync_deferred" {
		t.Fatalf("last switch=%#v, want external_sync_deferred", status.LastSwitch)
	}
	updated, readErr := fixture.agent.readCodexHostMetadata(socketPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if updated.ActiveProfileID != "" || updated.AccountFingerprint != "" {
		t.Fatalf("metadata=%#v, want stale account binding cleared", updated)
	}
}

// markAccountFixtureHostManagedSynthetic 写入受管 Host metadata 并 stub 进程身份读取，
// 让账号切换测试在没有 /bin/ps 的沙箱里也能验证真实 stop/start mock 的对称性。
func markAccountFixtureHostManagedSynthetic(t *testing.T, fixture *accountSwitchFixture) codexHostMetadata {
	t.Helper()
	socketPath := fixture.store.SocketPath()
	pid := os.Getpid()
	metadata := codexHostMetadata{
		Version: codexHostMetadataVersion, Manager: codexHostManagerWeClaw, State: "running",
		PID: pid, ProcessGroupID: pid, UID: uint32(os.Geteuid()),
		ProcessStart: "synthetic-start", ObservedCommandHash: "synthetic-command",
		CommandFingerprint: fixture.agent.configuredCodexHostCommandFingerprint(socketPath),
		SocketPath:         socketPath, Generation: 3, StartedAt: time.Now().UTC(),
		ActiveProfileID:    string(fixture.oldProfile.ID),
		AccountFingerprint: fixture.oldProfile.AccountFingerprint,
	}
	if err := fixture.agent.writeCodexHostMetadata(socketPath, metadata); err != nil {
		t.Fatal(err)
	}
	fixture.agent.codexHostProcessIdentityCall = func(int) (codexProcessIdentity, error) {
		return codexProcessIdentity{
			uid: metadata.UID, pgid: metadata.ProcessGroupID,
			start: metadata.ProcessStart, commandHash: metadata.ObservedCommandHash,
		}, nil
	}
	return metadata
}

func TestExternalCodexAccountProjectionRecoveryWithSyntheticManagedHost(t *testing.T) {
	t.Run("rollback_failed_target_start", func(t *testing.T) {
		fixture := newAccountSwitchFixture(t)
		markAccountFixtureHostManagedSynthetic(t, fixture)
		fixture.agent.updateHostIdentityCall = nil
		if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
			t.Fatal(err)
		}
		fixture.startHook = func(f *accountSwitchFixture) error {
			if f.startCalls == 1 {
				return errors.New("target start failed")
			}
			return nil
		}

		err := fixture.agent.ensureCodexAccountForTurn(context.Background())
		if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
			t.Fatalf("error=%v, want runtime unavailable", err)
		}
		if fixture.stopCalls != 1 || fixture.startCalls != 2 {
			t.Fatalf("stop=%d start=%d, want one stop before failed start and one rollback start", fixture.stopCalls, fixture.startCalls)
		}
		if fixture.runtimeMail != "old@example.com" {
			t.Fatalf("runtime=%q, want old account after rollback", fixture.runtimeMail)
		}
		current, _, currentErr := fixture.store.Current()
		if currentErr != nil || current == nil || current.ID != fixture.oldProfile.ID {
			t.Fatalf("current=%#v error=%v, want old profile", current, currentErr)
		}
		auth, authErr := codexauth.ReadAuthFile(fixture.store.AuthPath())
		if authErr != nil || !auth.MatchesEmail("old@example.com") {
			t.Fatalf("rollback auth error=%v, want old credentials", authErr)
		}
		metadata, metadataErr := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
		if metadataErr != nil {
			t.Fatal(metadataErr)
		}
		if metadata.State != "running" {
			t.Fatalf("metadata=%#v, want running Host after rollback restart", metadata)
		}
		if metadata.ActiveProfileID != string(fixture.oldProfile.ID) ||
			metadata.AccountFingerprint != fixture.oldProfile.AccountFingerprint {
			t.Fatalf("metadata=%#v, want old account identity after rollback", metadata)
		}
	})

	t.Run("deferred_without_rollback_point_retry", func(t *testing.T) {
		fixture := newAccountSwitchFixture(t)
		metadata := markAccountFixtureHostManagedSynthetic(t, fixture)
		metadata.ActiveProfileID = ""
		metadata.AccountFingerprint = ""
		if err := fixture.agent.writeCodexHostMetadata(fixture.store.SocketPath(), metadata); err != nil {
			t.Fatal(err)
		}
		fixture.agent.updateHostIdentityCall = nil
		if err := codexauth.WriteAuthFile(fixture.store.AuthPath(), fixture.newSnapshot); err != nil {
			t.Fatal(err)
		}
		fixture.startHook = func(f *accountSwitchFixture) error {
			if f.startCalls == 1 {
				return errors.New("target state runtime is temporarily unavailable")
			}
			return nil
		}

		err := fixture.agent.ensureCodexAccountForTurn(context.Background())
		if codexauth.ErrorCode(err) != codexauth.CodeRuntimeUnavailable {
			t.Fatalf("first sync error=%v, want retryable runtime unavailable", err)
		}
		status, statusErr := fixture.store.Status()
		if statusErr != nil {
			t.Fatal(statusErr)
		}
		if status.LastSwitch == nil || status.LastSwitch.Status != "external_sync_deferred" {
			t.Fatalf("last switch=%#v, want external_sync_deferred", status.LastSwitch)
		}
		if codexauth.IsUnsafeSwitchRecord(status.LastSwitch) {
			t.Fatalf("external_sync_deferred must remain retryable: %#v", status.LastSwitch)
		}
		stopped, stoppedErr := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
		if stoppedErr != nil {
			t.Fatal(stoppedErr)
		}
		if stopped.State != "stopped" {
			t.Fatalf("metadata=%#v, want stopped Host after deferred sync", stopped)
		}
		if fixture.stopCalls != 1 {
			t.Fatalf("stopCalls=%d, want exactly one stop before the failed start", fixture.stopCalls)
		}

		// 生产路径在下一轮 turn 会先 ensureStarted 恢复已停服的 Host；fixture 因
		// rpcCall 非空短路 ensureStarted，这里显式模拟恢复启动。
		if err := fixture.agent.startManagedHost(context.Background(), fixture.store.SocketPath()); err != nil {
			t.Fatalf("recover host start error=%v", err)
		}
		if err := fixture.agent.ensureCodexAccountForTurn(context.Background()); err != nil {
			t.Fatalf("retry sync error=%v", err)
		}
		current, _, currentErr := fixture.store.Current()
		if currentErr != nil || current == nil || current.ID != fixture.target.ID {
			t.Fatalf("current=%#v error=%v, want target profile", current, currentErr)
		}
		running, runningErr := fixture.agent.readCodexHostMetadata(fixture.store.SocketPath())
		if runningErr != nil {
			t.Fatal(runningErr)
		}
		if running.State != "running" {
			t.Fatalf("metadata=%#v, want running Host after retry", running)
		}
		if fixture.stopCalls != 1 || fixture.startCalls != 2 {
			t.Fatalf("stop=%d start=%d, want one stop before failed start and one recovery start", fixture.stopCalls, fixture.startCalls)
		}
	})
}
