package codexauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	keyring "github.com/zalando/go-keyring"
)

type macOSLimitFakeKeyring struct {
	*fakeKeyring
	failOnChunk int
	setCalls    int
}

func newMacOSLimitFakeKeyring() *macOSLimitFakeKeyring {
	return &macOSLimitFakeKeyring{
		fakeKeyring: newFakeKeyring(),
		failOnChunk: -1,
	}
}

func (m *macOSLimitFakeKeyring) Set(service, user, password string) error {
	// 与 go-keyring darwin 实现一致：base64 编码后拼成 security -i 命令，超过 4096 字节返回 ErrSetDataTooBig。
	encoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(password))
	command := fmt.Sprintf("add-generic-password -U -s %q -a %q -w %q\n", service, user, encoded)
	if len(command) > 4096 {
		return keyring.ErrSetDataTooBig
	}
	m.setCalls++
	if m.failOnChunk >= 0 && strings.HasSuffix(user, fmt.Sprintf("#chunk:%d", m.failOnChunk)) {
		return errors.New("injected chunk write failure")
	}
	return m.fakeKeyring.Set(service, user, password)
}

func writeOversizedTestAuthJSON(t *testing.T, path string, targetMinBytes int) {
	t.Helper()
	base := testAuthJSON(t, "alice@example.com", "acct-large")
	// 插入超长 refresh_token（模拟真实多 claim / 企业 OAuth 凭据超过 4 KB）
	padding := strings.Repeat("r", targetMinBytes)
	payload := strings.Replace(string(base), `"refresh-secret"`, `"`+padding+`"`, 1)
	if len(payload) < targetMinBytes {
		t.Fatalf("payload len=%d, want >= %d", len(payload), targetMinBytes)
	}
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStoreSavesAndRemovesLargeAuthSnapshotUnderMacOSKeychainLimit(t *testing.T) {
	kr := newMacOSLimitFakeKeyring()
	store := newTestStore(t, kr)
	writeOversizedTestAuthJSON(t, store.AuthPath(), 4600)

	profile, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "large"})
	if err != nil {
		t.Fatalf("SaveAuthFile() error = %v, want success via chunked keyring", err)
	}
	if profile.SecretBackend != SecretBackendKeyring {
		t.Fatalf("SecretBackend = %q, want %q", profile.SecretBackend, SecretBackendKeyring)
	}

	_, snapshot, err := store.ReadProfileSecret(context.Background(), "large")
	if err != nil {
		t.Fatalf("ReadProfileSecret() error = %v", err)
	}
	if len(snapshot.Bytes()) < 4600 || !snapshot.MatchesEmail("alice@example.com") {
		t.Fatalf("restored snapshot corrupted: len=%d", len(snapshot.Bytes()))
	}

	// 保存第二个小型活跃账号后再删除 "large"，验证全部 chunk 与清单都被清理干净。
	if err := os.WriteFile(store.AuthPath(), testAuthJSON(t, "bob@example.com", "acct-small"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "small-active"}); err != nil {
		t.Fatalf("SaveAuthFile(small-active) error = %v", err)
	}
	if err := store.Remove(context.Background(), "large"); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	kr.mu.Lock()
	defer kr.mu.Unlock()
	if len(kr.values) != 1 {
		t.Fatalf("chunked keyring remaining entries=%d, want only the 1 small active secret: %v", len(kr.values), kr.values)
	}
	for k := range kr.values {
		if strings.Contains(k, profile.SecretRef) {
			t.Fatalf("removed large secret key still present: %s", k)
		}
	}
}

func TestChunkedKeyringRollsBackPartialWriteAndCleansOrphans(t *testing.T) {
	base := newMacOSLimitFakeKeyring()
	base.failOnChunk = 1
	chunked := newChunkedSecretStore(base)
	largeSecret := strings.Repeat("x", keyringChunkMaxBytes*2+128)

	if err := chunked.Set(keyringService, "host:ref-fail", largeSecret); err == nil {
		t.Fatal("Set() error = nil, want injected chunk write failure")
	}
	base.mu.Lock()
	leakedAfterFail := len(base.values)
	base.mu.Unlock()
	if leakedAfterFail != 0 {
		t.Fatalf("partial write leaked %d entries: %v", leakedAfterFail, base.values)
	}

	// 验证清单缺失时 Delete 仍能清扫孤儿分片。
	if err := base.fakeKeyring.Set(keyringService, keyringChunkKey("host:orphan", 0), "part0"); err != nil {
		t.Fatal(err)
	}
	if err := base.fakeKeyring.Set(keyringService, keyringChunkKey("host:orphan", 1), "part1"); err != nil {
		t.Fatal(err)
	}
	if err := chunked.Delete(keyringService, "host:orphan"); err != nil {
		t.Fatalf("Delete(orphan) error = %v", err)
	}
	base.mu.Lock()
	leakedOrphans := len(base.values)
	base.mu.Unlock()
	if leakedOrphans != 0 {
		t.Fatalf("Delete(orphan) leaked %d orphan chunks", leakedOrphans)
	}

	// 验证分片删除失败时保留清单，重试删除可全部清理。
	base.failOnChunk = -1
	if err := chunked.Set(keyringService, "host:retry", largeSecret); err != nil {
		t.Fatalf("Set(retry) error = %v", err)
	}
	base.deleteErr = errors.New("keyring temporarily locked")
	if err := chunked.Delete(keyringService, "host:retry"); err == nil {
		t.Fatal("Delete with locked keyring error = nil")
	}
	if _, err := base.Get(keyringService, "host:retry"); err != nil {
		t.Fatalf("manifest must remain until chunks are deleted: %v", err)
	}
	base.deleteErr = nil
	if err := chunked.Delete(keyringService, "host:retry"); err != nil {
		t.Fatalf("retry Delete() error = %v", err)
	}
	base.mu.Lock()
	remaining := len(base.values)
	base.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("retry Delete() leaked %d entries", remaining)
	}
}

func TestChunkedKeyringRejectsTamperedOrMissingChunk(t *testing.T) {
	base := newFakeKeyring()
	chunked := newChunkedSecretStore(base)
	largeSecret := strings.Repeat("y", keyringChunkMaxBytes+256)
	if err := chunked.Set(keyringService, "host:check", largeSecret); err != nil {
		t.Fatal(err)
	}

	if err := base.Set(keyringService, keyringChunkKey("host:check", 0), strings.Repeat("z", keyringChunkMaxBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := chunked.Get(keyringService, "host:check"); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("Get with tampered chunk error = %v, want digest mismatch", err)
	}

	if err := base.Delete(keyringService, keyringChunkKey("host:check", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := chunked.Get(keyringService, "host:check"); err == nil {
		t.Fatal("Get with missing chunk error = nil")
	}
}

func TestStoreReportsCapacityErrorSeparatelyFromUnavailableKeyring(t *testing.T) {
	kr := newFakeKeyring()
	kr.setErr = keyring.ErrSetDataTooBig
	store := newTestStore(t, kr)
	writeOversizedTestAuthJSON(t, filepath.Join(store.CodexHome(), "auth.json"), 2500)

	_, err := store.SaveAuthFile(context.Background(), SaveOptions{Label: "too-big"})
	if ErrorCode(err) != CodeFileStoreConsentRequired {
		t.Fatalf("ErrorCode(err) = %q (%v), want %q", ErrorCode(err), err, CodeFileStoreConsentRequired)
	}
	if !strings.Contains(err.Error(), "单条容量超限") {
		t.Fatalf("err.Error() = %q, want capacity diagnostic instead of generic unavailable message", err.Error())
	}
}

type selectiveRollbackDeleteKeyring struct {
	*macOSLimitFakeKeyring
	failDeleteChunk int
}

func (k *selectiveRollbackDeleteKeyring) Delete(service, user string) error {
	if strings.HasSuffix(user, fmt.Sprintf("#chunk:%d", k.failDeleteChunk)) {
		return errors.New("injected rollback delete failure")
	}
	return k.macOSLimitFakeKeyring.Delete(service, user)
}

func TestChunkedKeyringCapacityRejectionWritesNothing(t *testing.T) {
	base := newMacOSLimitFakeKeyring()
	chunked := newChunkedSecretStore(base)
	oversized := strings.Repeat("x", maxKeyringChunks*keyringChunkMaxBytes+1)

	err := chunked.Set(keyringService, "host:capacity", oversized)

	if !errors.Is(err, keyring.ErrSetDataTooBig) {
		t.Fatalf("Set(capacity) error = %v, want ErrSetDataTooBig", err)
	}
	base.mu.Lock()
	setCalls := base.setCalls
	values := len(base.values)
	base.mu.Unlock()
	if setCalls != 0 || values != 0 {
		t.Fatalf("capacity rejection performed %d writes and left %d entries", setCalls, values)
	}
}

func TestChunkedKeyringChunkFailureRollbackSuccessReportsCleanRollback(t *testing.T) {
	base := newMacOSLimitFakeKeyring()
	base.failOnChunk = 1
	chunked := newChunkedSecretStore(base)
	largeSecret := strings.Repeat("r", keyringChunkMaxBytes*2+64)

	err := chunked.Set(keyringService, "host:rollback-ok", largeSecret)

	var rollbackErr *keyringRollbackError
	if !errors.As(err, &rollbackErr) {
		t.Fatalf("Set() error = %v, want keyringRollbackError", err)
	}
	if !rollbackErr.rollbackComplete() || keyringSecretRollbackIncomplete(err) {
		t.Fatalf("rollback state incomplete: %v", err)
	}
	if !strings.Contains(err.Error(), "rollback removed partial chunks") ||
		strings.Contains(err.Error(), "rollback is incomplete") {
		t.Fatalf("error=%q, want clean rollback diagnostic", err)
	}
	base.mu.Lock()
	remaining := len(base.values)
	base.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("clean rollback left %d entries: %v", remaining, base.values)
	}
}

func TestChunkedKeyringChunkFailureRollbackDeleteFailureKeepsReason(t *testing.T) {
	base := &selectiveRollbackDeleteKeyring{
		macOSLimitFakeKeyring: newMacOSLimitFakeKeyring(),
		failDeleteChunk:       0,
	}
	base.failOnChunk = 1
	chunked := newChunkedSecretStore(base)
	largeSecret := strings.Repeat("s", keyringChunkMaxBytes*2+64)

	err := chunked.Set(keyringService, "host:rollback-fail", largeSecret)

	if !keyringSecretRollbackIncomplete(err) {
		t.Fatalf("Set() error = %v, want incomplete rollback detection", err)
	}
	for _, want := range []string{"rollback is incomplete", "partial chunks may remain", "injected rollback delete failure"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error=%q, want %q", err, want)
		}
	}
	base.mu.Lock()
	_, leaked := base.values[keyringService+"\x00"+keyringChunkKey("host:rollback-fail", 0)]
	base.mu.Unlock()
	if !leaked {
		t.Fatal("rollback delete failure must leave the failed chunk discoverable for retry")
	}
}

func TestChunkedKeyringOrphanSweepContinuesAfterMissingMiddleChunk(t *testing.T) {
	base := newFakeKeyring()
	chunked := newChunkedSecretStore(base)
	for _, index := range []int{0, 2} {
		if err := base.Set(keyringService, keyringChunkKey("host:orphan-gap", index), "part"); err != nil {
			t.Fatal(err)
		}
	}

	if err := chunked.Delete(keyringService, "host:orphan-gap"); err != nil {
		t.Fatalf("Delete(orphan gap) error = %v", err)
	}

	base.mu.Lock()
	remaining := len(base.values)
	values := fmt.Sprint(base.values)
	base.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("orphan sweep stopped at missing chunk and leaked %d entries: %s", remaining, values)
	}
}
