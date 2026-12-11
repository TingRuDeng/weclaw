package codexauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeKeyring struct {
	mu        sync.Mutex
	values    map[string]string
	setErr    error
	deleteErr error
	beforeSet func(service, user string)
}

func newFakeKeyring() *fakeKeyring {
	return &fakeKeyring{values: make(map[string]string)}
}

func (f *fakeKeyring) Get(service, user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.values[service+"\x00"+user]
	if !ok {
		return "", errSecretNotFound
	}
	return value, nil
}

func (f *fakeKeyring) Set(service, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beforeSet != nil {
		f.beforeSet(service, user)
	}
	if f.setErr != nil {
		return f.setErr
	}
	f.values[service+"\x00"+user] = password
	return nil
}

func (f *fakeKeyring) Delete(service, user string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.values, service+"\x00"+user)
	return nil
}

func newTestStore(t *testing.T, keyring KeyringClient) *Store {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "weclaw")
	codexHome := filepath.Join(t.TempDir(), "codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), testAuthJSON(t, "alice@example.com", "acct-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(StoreOptions{
		DataDir:    dataDir,
		CodexHome:  codexHome,
		SocketPath: filepath.Join(t.TempDir(), "app.sock"),
		Keyring:    keyring,
		Now: func() time.Time {
			return time.Date(2026, 7, 19, 1, 2, 3, 0, time.UTC)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestStoreSaveListReplaceAndRemove(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	ctx := context.Background()

	profile, err := store.SaveAuthFile(ctx, SaveOptions{Label: "工作账号"})
	if err != nil {
		t.Fatal(err)
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.Current == nil || status.Current.ID != profile.ID || len(status.Profiles) != 1 || status.Revision != 1 {
		t.Fatalf("unexpected status: %#v", status)
	}
	indexInfo, err := os.Stat(filepath.Join(store.Root(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if indexInfo.Mode().Perm() != 0o600 {
		t.Fatalf("index permissions=%o", indexInfo.Mode().Perm())
	}
	rootInfo, err := os.Stat(store.Root())
	if err != nil {
		t.Fatal(err)
	}
	if rootInfo.Mode().Perm() != 0o700 {
		t.Fatalf("root permissions=%o", rootInfo.Mode().Perm())
	}

	if _, err := store.SaveAuthFile(ctx, SaveOptions{Label: "工作账号"}); ErrorCode(err) != CodeConflict {
		t.Fatalf("duplicate save error=%v", err)
	}
	replaced, err := store.SaveAuthFile(ctx, SaveOptions{Label: "工作账号", Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if replaced.ID != profile.ID {
		t.Fatalf("replace changed profile id: %q -> %q", profile.ID, replaced.ID)
	}
	if err := store.Remove(ctx, string(profile.ID)); ErrorCode(err) != CodeConflict {
		t.Fatalf("remove active error=%v", err)
	}
}

func TestStorePersistsAndRetriesFailedSecretDeletion(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	ctx := context.Background()
	oldProfile, err := store.SaveAuthFile(ctx, SaveOptions{Label: "旧账号"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveAuthFile(ctx, SaveOptions{Label: "当前账号"}); err != nil {
		t.Fatal(err)
	}
	keyring.deleteErr = errors.New("keyring locked")
	if err := store.Remove(ctx, oldProfile.Label); err != nil {
		t.Fatalf("Remove() error=%v", err)
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretDeletes != 1 || len(status.Profiles) != 1 {
		t.Fatalf("status after cleanup failure=%#v", status)
	}

	keyring.deleteErr = nil
	if err := store.WithTransaction(ctx, func(*Transaction) error { return nil }); err != nil {
		t.Fatal(err)
	}
	status, err = store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretDeletes != 0 {
		t.Fatalf("pending secret deletes=%d", status.PendingSecretDeletes)
	}
	keyring.mu.Lock()
	_, leaked := keyring.values[keyringService+"\x00"+store.HostID()+":"+oldProfile.SecretRef]
	keyring.mu.Unlock()
	if leaked {
		t.Fatal("old OAuth secret was not deleted after retry")
	}
}

func TestStorePersistsFailedCleanupForAbortedNewSecret(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	snapshot, err := ReadAuthFile(store.AuthPath())
	if err != nil {
		t.Fatal(err)
	}
	keyring.deleteErr = errors.New("keyring locked")
	err = store.WithTransaction(context.Background(), func(tx *Transaction) error {
		if _, err := tx.PutSnapshot(snapshot, SaveOptions{Label: "不会提交"}); err != nil {
			return err
		}
		return errors.New("abort transaction")
	})
	if ErrorCode(err) != CodeCleanupPending {
		t.Fatalf("WithTransaction() error=%v code=%q", err, ErrorCode(err))
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Profiles) != 0 || status.PendingSecretCreates != 1 || status.PendingSecretDeletes != 0 {
		t.Fatalf("aborted transaction status=%#v", status)
	}

	keyring.deleteErr = nil
	if err := store.WithTransaction(context.Background(), func(*Transaction) error { return nil }); err != nil {
		t.Fatal(err)
	}
	status, err = store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretCreates != 0 || status.PendingSecretDeletes != 0 {
		t.Fatalf("pending secret cleanup creates=%d deletes=%d", status.PendingSecretCreates, status.PendingSecretDeletes)
	}
	keyring.mu.Lock()
	remaining := len(keyring.values)
	keyring.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("aborted transaction leaked %d OAuth secrets", remaining)
	}
}

func TestStorePersistsCreateIntentBeforeKeyringMaterialization(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	keyring.beforeSet = func(_ string, user string) {
		intents, err := store.readSecretCreateIntents()
		if err != nil {
			t.Fatalf("readSecretCreateIntents during Set: %v", err)
		}
		if len(intents) != 1 || !strings.HasSuffix(user, ":"+intents[0].ref) ||
			intents[0].backend != SecretBackendKeyring {
			t.Fatalf("write-ahead intents=%#v user=%q", intents, user)
		}
	}

	if _, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "write-ahead"}); err != nil {
		t.Fatalf("SaveAuthFile: %v", err)
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretCreates != 0 {
		t.Fatalf("committed create intents=%d", status.PendingSecretCreates)
	}
}

func TestStoreRecoversUncommittedCreateIntentAfterRestart(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	if err := store.ensureStoreRoot(); err != nil {
		t.Fatal(err)
	}
	ref := uuid.NewString()
	intent := pendingSecret{backend: SecretBackendKeyring, ref: ref}
	if err := store.writeSecretCreateIntents([]pendingSecret{intent}); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Set(keyringService, store.HostID()+":"+ref, "orphan-secret"); err != nil {
		t.Fatal(err)
	}

	if err := store.WithTransaction(context.Background(), func(*Transaction) error { return nil }); err != nil {
		t.Fatalf("recover transaction: %v", err)
	}
	if _, err := keyring.Get(keyringService, store.HostID()+":"+ref); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("uncommitted keyring secret still exists: %v", err)
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretCreates != 0 {
		t.Fatalf("pending create intents=%d", status.PendingSecretCreates)
	}
}

func TestStoreRecoveryKeepsSecretReferencedByCommittedIndex(t *testing.T) {
	keyring := newFakeKeyring()
	store := newTestStore(t, keyring)
	profile, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	intent := pendingSecret{backend: profile.SecretBackend, ref: profile.SecretRef}
	if err := store.writeSecretCreateIntents([]pendingSecret{intent}); err != nil {
		t.Fatal(err)
	}

	if err := store.WithTransaction(context.Background(), func(*Transaction) error { return nil }); err != nil {
		t.Fatalf("recover committed intent: %v", err)
	}
	if _, err := keyring.Get(keyringService, store.HostID()+":"+profile.SecretRef); err != nil {
		t.Fatalf("committed keyring secret was deleted: %v", err)
	}
	status, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingSecretCreates != 0 {
		t.Fatalf("pending create intents=%d", status.PendingSecretCreates)
	}
}

func TestStoreRemovesUnreferencedFileSecretDuringTransaction(t *testing.T) {
	store := newTestStore(t, newFakeKeyring())
	if err := store.ensureStoreRoot(); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(store.Root(), "secrets")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(secretDir, uuid.NewString()+".json")
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.WithTransaction(context.Background(), func(*Transaction) error { return nil }); err != nil {
		t.Fatalf("cleanup transaction: %v", err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan file still exists: %v", err)
	}
}

func TestStoreDoctorReportsUnsafeSwitchJournal(t *testing.T) {
	store := newTestStore(t, newFakeKeyring())
	profile, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "当前账号"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithTransaction(context.Background(), func(tx *Transaction) error {
		tx.SetLastSwitch(SwitchRecord{ProfileID: profile.ID, Status: "rollback_failed", Message: "rollback failed", At: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result := store.Doctor()
	if result.OK || !strings.Contains(result.Message, "禁止写入") {
		t.Fatalf("Doctor()=%#v", result)
	}
}

func TestExternalAccountSyncJournalIsUnsafeAcrossRestart(t *testing.T) {
	for _, status := range []string{"external_syncing", "rollback_failed"} {
		t.Run(status, func(t *testing.T) {
			if !IsUnsafeSwitchRecord(&SwitchRecord{Status: status}) {
				t.Fatalf("status %q should fail closed", status)
			}
		})
	}
}

func TestExternalAccountDeferredSyncIsRetryableAcrossRestart(t *testing.T) {
	record := &SwitchRecord{Status: "external_sync_deferred"}
	if IsUnsafeSwitchRecord(record) {
		t.Fatalf("status %q must allow a later controlled retry", record.Status)
	}
}

func TestStoreFileFallbackRequiresExplicitConsent(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.setErr = errors.New("keyring unavailable")
	store := newTestStore(t, keyring)

	if _, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "fallback"}); ErrorCode(err) != CodeFileStoreConsentRequired {
		t.Fatalf("SaveAuthFile() error=%v", err)
	}
	profile, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "fallback", AllowFileStore: true})
	if err != nil {
		t.Fatal(err)
	}
	if profile.SecretBackend != SecretBackendFile {
		t.Fatalf("secret backend=%q", profile.SecretBackend)
	}
	secretPath := filepath.Join(store.Root(), "secrets", profile.SecretRef+".json")
	info, err := os.Stat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret permissions=%o", info.Mode().Perm())
	}
	_, snapshot, err := store.ReadProfileSecret(context.Background(), profile.Label)
	if err != nil || !snapshot.MatchesEmail("alice@example.com") {
		t.Fatalf("ReadProfileSecret() snapshot=%v error=%v", snapshot != nil, err)
	}
}

func TestStoreRejectsCorruptAndSymlinkedIndex(t *testing.T) {
	store := newTestStore(t, newFakeKeyring())
	if err := os.MkdirAll(store.Root(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Root(), "index.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); ErrorCode(err) != CodeInvalid {
		t.Fatalf("corrupt index error=%v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Remove(filepath.Join(store.Root(), "index.json")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(store.Root(), "index.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); err == nil || !strings.Contains(err.Error(), "账号读取索引失败") {
		t.Fatalf("symlink index error=%v", err)
	}
}

func TestStoreRejectsIndexWithAbnormalPermissions(t *testing.T) {
	store := newTestStore(t, newFakeKeyring())
	if err := os.MkdirAll(store.Root(), 0o700); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(store.Root(), "index.json")
	if err := os.WriteFile(indexPath, []byte(`{"version":1,"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(indexPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); ErrorCode(err) != CodeInvalid {
		t.Fatalf("abnormal index permissions error=%v", err)
	}
}

func TestAccountStoreLockHonorsContext(t *testing.T) {
	store := newTestStore(t, newFakeKeyring())
	if err := ensureSecureDir(store.Root()); err != nil {
		t.Fatal(err)
	}
	first, err := acquireFileLock(context.Background(), filepath.Join(store.Root(), "switch.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	_, err = acquireFileLock(ctx, filepath.Join(store.Root(), "switch.lock"))
	if ErrorCode(err) != CodeBusy {
		t.Fatalf("second lock error=%v", err)
	}
}

func TestAccountStoreLockSerializesAcrossProcesses(t *testing.T) {
	if os.Getenv("WECLAW_CODEXAUTH_LOCK_HELPER") == "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := acquireFileLock(ctx, os.Getenv("WECLAW_CODEXAUTH_LOCK_PATH")); ErrorCode(err) != CodeBusy {
			t.Fatalf("helper lock error=%v", err)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("official account-switch assets are Unix-only")
	}
	store := newTestStore(t, newFakeKeyring())
	if err := store.ensureStoreRoot(); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(store.Root(), "switch.lock")
	first, err := acquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	command := exec.Command(os.Args[0], "-test.run=^TestAccountStoreLockSerializesAcrossProcesses$")
	command.Env = append(os.Environ(),
		"WECLAW_CODEXAUTH_LOCK_HELPER=1",
		"WECLAW_CODEXAUTH_LOCK_PATH="+lockPath,
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("cross-process lock helper error=%v output=%s", err, output)
	}
}

func TestStoreRejectsSymlinkedAccountRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic-link ownership semantics differ on Windows")
	}
	store := newTestStore(t, newFakeKeyring())
	accountRoot := filepath.Dir(store.Root())
	if err := os.MkdirAll(accountRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, store.Root()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); ErrorCode(err) != CodeInvalid {
		t.Fatalf("symlinked account root error=%v", err)
	}
}

func TestAccountStoreLockRejectsSymlinkAndLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix lock hardening")
	}
	store := newTestStore(t, newFakeKeyring())
	if err := store.ensureStoreRoot(); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(store.Root(), "switch.lock")
	target := filepath.Join(t.TempDir(), "target.lock")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireFileLock(context.Background(), lockPath); err == nil {
		t.Fatal("符号链接 lock 必须被拒绝")
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireFileLock(context.Background(), lockPath); err == nil {
		t.Fatal("权限过宽的 lock 必须被拒绝")
	}
}

func TestStoreKeepsCreateIntentWhenKeyringRollbackLeavesChunks(t *testing.T) {
	base := &selectiveRollbackDeleteKeyring{
		macOSLimitFakeKeyring: newMacOSLimitFakeKeyring(),
		failDeleteChunk:       0,
	}
	base.failOnChunk = 1
	store := newTestStore(t, base)
	writeOversizedTestAuthJSON(t, store.AuthPath(), 4600)

	_, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "rollback-failed"})
	if !keyringSecretRollbackIncomplete(errors.Unwrap(err)) && !keyringSecretRollbackIncomplete(err) {
		t.Fatalf("SaveAuthFile() error = %v, want incomplete keyring rollback", err)
	}
	intents, intentErr := store.readSecretCreateIntents()
	if intentErr != nil {
		t.Fatal(intentErr)
	}
	if len(intents) != 1 {
		t.Fatalf("create intents=%#v, want retained intent for retry", intents)
	}

	// 恢复凭据库后，下一次事务必须先清理未提交分片并移除 intent。
	base.failDeleteChunk = -1
	base.failOnChunk = -1
	if err := store.WithTransaction(context.Background(), func(*Transaction) error { return nil }); err != nil {
		t.Fatalf("retry cleanup transaction error = %v", err)
	}
	intents, intentErr = store.readSecretCreateIntents()
	if intentErr != nil {
		t.Fatal(intentErr)
	}
	if len(intents) != 0 {
		t.Fatalf("create intents=%#v, want cleared after successful retry", intents)
	}
	base.mu.Lock()
	remaining := len(base.values)
	values := fmt.Sprint(base.values)
	base.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("retry cleanup leaked %d keyring entries: %s", remaining, values)
	}
}
