package codexauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	keyring "github.com/zalando/go-keyring"
)

const (
	keyringService             = "weclaw.codex.oauth"
	keyringChunkMaxBytes       = 2048
	maxKeyringChunks           = 64
	keyringChunkManifestPrefix = "weclaw-keyring-chunks-v1:"
)

var errSecretNotFound = errors.New("secret not found")

type keyringChunkManifest struct {
	Count  int    `json:"count"`
	SHA256 string `json:"sha256"`
}

// SecretStore 是 OAuth 快照后端的最小能力；实现不得把 secret 写入日志或索引。
type SecretStore interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

// KeyringClient 保留对系统凭据库测试桩的直观命名。
type KeyringClient = SecretStore

type systemKeyringClient struct{}

func (systemKeyringClient) Get(service, user string) (string, error) {
	value, err := keyring.Get(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", errSecretNotFound
	}
	return value, err
}

func (systemKeyringClient) Set(service, user, password string) error {
	return keyring.Set(service, user, password)
}

func (systemKeyringClient) Delete(service, user string) error {
	err := keyring.Delete(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

func isSecretTooLargeError(err error) bool {
	return errors.Is(err, keyring.ErrSetDataTooBig)
}

func isKeyringNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errSecretNotFound) || errors.Is(err, keyring.ErrNotFound) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(err.Error()), "not found")
}

func keyringChunkKey(user string, index int) string {
	return fmt.Sprintf("%s#chunk:%d", user, index)
}

func parseKeyringChunkManifest(raw string) (keyringChunkManifest, bool, error) {
	if !strings.HasPrefix(raw, keyringChunkManifestPrefix) {
		return keyringChunkManifest{}, false, nil
	}
	payload := strings.TrimPrefix(raw, keyringChunkManifestPrefix)
	var manifest keyringChunkManifest
	if err := json.Unmarshal([]byte(payload), &manifest); err != nil {
		return keyringChunkManifest{}, true, fmt.Errorf("decode keyring chunk manifest: %w", err)
	}
	if manifest.Count < 1 || manifest.Count > maxKeyringChunks {
		return keyringChunkManifest{}, true, fmt.Errorf("invalid keyring chunk count %d", manifest.Count)
	}
	if len(manifest.SHA256) != 64 {
		return keyringChunkManifest{}, true, fmt.Errorf("invalid keyring chunk digest length")
	}
	if _, err := hex.DecodeString(manifest.SHA256); err != nil {
		return keyringChunkManifest{}, true, fmt.Errorf("invalid keyring chunk digest: %w", err)
	}
	manifest.SHA256 = strings.ToLower(manifest.SHA256)
	return manifest, true, nil
}

type chunkedSecretStore struct {
	base      SecretStore
	chunkSize int
}

// keyringRollbackError 保留原始写入失败与回滚删除失败，供上层判断 intent 是否必须保留。
type keyringRollbackError struct {
	WriteErr     error
	RollbackErrs []error
}

func (e *keyringRollbackError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.RollbackErrs) == 0 {
		return fmt.Sprintf("keyring chunk write failed; rollback removed partial chunks: %v", e.WriteErr)
	}
	return fmt.Sprintf("keyring chunk write failed and rollback is incomplete (partial chunks may remain): %v; rollback errors: %v",
		e.WriteErr, errors.Join(e.RollbackErrs...))
}

func (e *keyringRollbackError) Unwrap() error { return e.WriteErr }

func (e *keyringRollbackError) rollbackComplete() bool {
	return e != nil && len(e.RollbackErrs) == 0
}

// keyringSecretRollbackIncomplete 判断凭据库写入失败后是否仍有未删净分片。
func keyringSecretRollbackIncomplete(err error) bool {
	var rollbackErr *keyringRollbackError
	return errors.As(err, &rollbackErr) && !rollbackErr.rollbackComplete()
}

// rollbackKeyringChunks 删除 count 个候选分片；缺失分片视为已清理，其余删除错误全部保留。
func (c *chunkedSecretStore) rollbackKeyringChunks(service, user string, count int) []error {
	var rollbackErrs []error
	for index := 0; index < count; index++ {
		if err := c.base.Delete(service, keyringChunkKey(user, index)); err != nil && !isKeyringNotFound(err) {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("delete keyring chunk %d: %w", index, err))
		}
	}
	return rollbackErrs
}

func newChunkedSecretStore(base SecretStore) SecretStore {
	if existing, ok := base.(*chunkedSecretStore); ok {
		return existing
	}
	return &chunkedSecretStore{
		base:      base,
		chunkSize: keyringChunkMaxBytes,
	}
}

func (c *chunkedSecretStore) Get(service, user string) (string, error) {
	raw, err := c.base.Get(service, user)
	if err != nil {
		return "", err
	}
	manifest, chunked, err := parseKeyringChunkManifest(raw)
	if err != nil {
		return "", err
	}
	if !chunked {
		return raw, nil
	}
	var assembled strings.Builder
	for i := 0; i < manifest.Count; i++ {
		part, err := c.base.Get(service, keyringChunkKey(user, i))
		if err != nil {
			return "", fmt.Errorf("read keyring chunk %d/%d: %w", i+1, manifest.Count, err)
		}
		assembled.WriteString(part)
	}
	value := assembled.String()
	sum := sha256.Sum256([]byte(value))
	if hex.EncodeToString(sum[:]) != manifest.SHA256 {
		return "", errors.New("keyring chunked secret digest mismatch")
	}
	return value, nil
}

func (c *chunkedSecretStore) Set(service, user, password string) error {
	chunkSize := c.chunkSize
	if chunkSize <= 0 {
		chunkSize = keyringChunkMaxBytes
	}
	if len(password) <= chunkSize && !strings.HasPrefix(password, keyringChunkManifestPrefix) {
		return c.base.Set(service, user, password)
	}
	count := (len(password) + chunkSize - 1) / chunkSize
	if count == 0 {
		count = 1
	}
	if count > maxKeyringChunks {
		return fmt.Errorf("%w: secret exceeds %d bytes", keyring.ErrSetDataTooBig, maxKeyringChunks*chunkSize)
	}
	for i := 0; i < count; i++ {
		start := i * chunkSize
		end := start + chunkSize
		if end > len(password) {
			end = len(password)
		}
		if err := c.base.Set(service, keyringChunkKey(user, i), password[start:end]); err != nil {
			// 失败的 Set 也可能已落盘，回滚 0..i，避免留下未删净分片。
			return &keyringRollbackError{
				WriteErr:     err,
				RollbackErrs: c.rollbackKeyringChunks(service, user, i+1),
			}
		}
	}
	sum := sha256.Sum256([]byte(password))
	manifestBytes, err := json.Marshal(keyringChunkManifest{
		Count:  count,
		SHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return &keyringRollbackError{
			WriteErr:     err,
			RollbackErrs: c.rollbackKeyringChunks(service, user, count),
		}
	}
	if err := c.base.Set(service, user, keyringChunkManifestPrefix+string(manifestBytes)); err != nil {
		return &keyringRollbackError{
			WriteErr:     err,
			RollbackErrs: c.rollbackKeyringChunks(service, user, count),
		}
	}
	return nil
}

func (c *chunkedSecretStore) Delete(service, user string) error {
	raw, err := c.base.Get(service, user)
	if err == nil {
		manifest, chunked, parseErr := parseKeyringChunkManifest(raw)
		if parseErr != nil {
			return parseErr
		}
		if !chunked {
			return c.base.Delete(service, user)
		}
		// 先删分片、最后删清单：任一分片删除失败时保留清单，确保后续重试仍知晓完整分片数量。
		for i := 0; i < manifest.Count; i++ {
			if err := c.base.Delete(service, keyringChunkKey(user, i)); err != nil {
				return err
			}
		}
		return c.base.Delete(service, user)
	}
	if !isKeyringNotFound(err) {
		return err
	}
	// 清单缺失（如写入中断）时仍遍历完整上限，跳过中间缺口，避免后续孤儿分片残留。
	for i := 0; i < maxKeyringChunks; i++ {
		chunkKey := keyringChunkKey(user, i)
		if _, chunkErr := c.base.Get(service, chunkKey); chunkErr != nil {
			if isKeyringNotFound(chunkErr) {
				continue
			}
			return chunkErr
		}
		if delErr := c.base.Delete(service, chunkKey); delErr != nil {
			return delErr
		}
	}
	if err := c.base.Delete(service, user); err != nil && !isKeyringNotFound(err) {
		return err
	}
	return nil
}
