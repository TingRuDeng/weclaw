package mobile

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/internal/securefile"
	"github.com/google/uuid"
)

const (
	pairTTL           = 5 * time.Minute
	maxPairAttempts   = 5
	webHTTPSDeviceTTL = 30 * 24 * time.Hour
	webHTTPDeviceTTL  = 7 * 24 * time.Hour
	nativeDeviceTTL   = 30 * 24 * time.Hour
)

var (
	ErrPairInvalid       = errors.New("pairing credential is invalid")
	ErrPairExpired       = errors.New("pairing credential is expired")
	ErrPairConsumed      = errors.New("pairing credential is already consumed")
	ErrDeviceUnknown     = errors.New("device token is not recognized")
	ErrDeviceExpired     = errors.New("device session is expired")
	ErrDeviceRevoked     = errors.New("device session is revoked")
	ErrDeviceNotFound    = errors.New("device not found")
	ErrInvalidClientType = errors.New("invalid mobile client type")
)

// Device 是不含任何 Token 摘要的设备公开元数据。
type Device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ClientType string `json:"client_type"`
	Platform   string `json:"platform"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
	LastUsedAt string `json:"last_used_at"`
	RevokedAt  string `json:"revoked_at"`
}

// PairOffer 是一次性配对记录中可由本机 CLI 和安全渠道交付的凭据。
type PairOffer struct {
	PairID    string `json:"pair_id"`
	Code      string `json:"code"`
	Secret    string `json:"secret"`
	QRURL     string `json:"qr_url"`
	ExpiresAt string `json:"expires_at"`
}

// PairCredentials 对应手机端兑换配对时提交的短码或二维码密钥。
type PairCredentials struct {
	PairID string
	Secret string
	Code   string
}

// PairedSession 是成功兑换后的设备会话；DeviceToken 仅原生端一次性返回。
type PairedSession struct {
	Device      Device
	DeviceToken string
	CSRFToken   string
	ExpiresAt   time.Time
}

type deviceRecord struct {
	Device
	TokenHash string `json:"token_hash"`
}

type devicesFile struct {
	Version int            `json:"version"`
	Devices []deviceRecord `json:"devices"`
}

type pairRecord struct {
	ID        string
	Secret    string
	Code      string
	CreatedAt time.Time
	ExpiresAt time.Time
	Attempts  int
}

// DeviceManager 持有配对、设备摘要与本机吊销通知，所有状态都在内存中串行协调。
type DeviceManager struct {
	mu             sync.Mutex
	storePath      string
	publicOrigin   string
	extraOrigins   []string
	dynamicOrigins []string
	now            func() time.Time
	devices        map[string]*deviceRecord
	pairs          map[string]*pairRecord
	connections    map[string]map[uint64]*sseConnection
	listeners      map[uint64]func(string)
	nextListener   uint64
}

// DeviceManagerOption 调整管理器时钟或存储位置，供测试注入。
type DeviceManagerOption func(*DeviceManager)

func WithDeviceStorePath(path string) DeviceManagerOption {
	return func(m *DeviceManager) { m.storePath = path }
}

func WithDeviceClock(now func() time.Time) DeviceManagerOption {
	return func(m *DeviceManager) {
		if now != nil {
			m.now = now
		}
	}
}

// NewDeviceManager 校验并加载设备存储，异常权限或符号链接直接失败。
func NewDeviceManager(cfg config.MobileConfig, options ...DeviceManagerOption) (*DeviceManager, error) {
	normalized, _, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	m := &DeviceManager{
		publicOrigin: normalized.PublicOrigin,
		extraOrigins: append([]string(nil), normalized.ExtraOrigins...),
		now:          time.Now,
		devices:      make(map[string]*deviceRecord),
		pairs:        make(map[string]*pairRecord),
		connections:  make(map[string]map[uint64]*sseConnection),
		listeners:    make(map[uint64]func(string)),
	}
	for _, option := range options {
		option(m)
	}
	if strings.TrimSpace(m.storePath) == "" {
		dir, err := config.DataDir()
		if err != nil {
			return nil, fmt.Errorf("resolve mobile store directory: %w", err)
		}
		m.storePath = filepath.Join(dir, "mobile", "devices.json")
	}
	if err := securefile.EnsureDir(filepath.Dir(m.storePath)); err != nil {
		return nil, fmt.Errorf("prepare mobile store directory: %w", err)
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

// PublicOrigin 返回规范化后的手机公网 Origin。
func (m *DeviceManager) PublicOrigin() string {
	if m == nil {
		return ""
	}
	return m.publicOrigin
}

// SecureOrigin 报告公网入口是否使用 HTTPS，决定 Cookie 名称和有效期。
func (m *DeviceManager) SecureOrigin() bool {
	return m != nil && strings.HasPrefix(m.publicOrigin, "https://")
}

// SetDynamicOrigins 仅更新内存中的动态 Origin 候选，规范化、去重并稳定排序，不写回设备存储。
func (m *DeviceManager) SetDynamicOrigins(origins []string) {
	if m == nil {
		return
	}
	normalized := make([]string, 0, len(origins))
	seen := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		origin, ok := normalizeDynamicOrigin(raw)
		if !ok {
			continue
		}
		key := strings.ToLower(origin)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, origin)
	}
	sort.Strings(normalized)
	if len(normalized) == 0 {
		normalized = nil
	}
	m.mu.Lock()
	m.dynamicOrigins = normalized
	m.mu.Unlock()
}

func normalizeDynamicOrigin(raw string) (string, bool) {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if value == "" {
		return "", false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false
	}
	parsed.Host = strings.ToLower(stripDefaultPort(parsed.Host, parsed.Scheme))
	return parsed.Scheme + "://" + parsed.Host, true
}

func (m *DeviceManager) load() error {
	data, err := securefile.Read(m.storePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read mobile devices: %w", err)
	}
	var file devicesFile
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("parse mobile devices: %w", err)
	}
	if file.Version != 1 {
		return fmt.Errorf("unsupported mobile devices file version %d", file.Version)
	}
	for index := range file.Devices {
		record := file.Devices[index]
		record.ID = strings.TrimSpace(record.ID)
		record.TokenHash = strings.TrimSpace(record.TokenHash)
		if record.ID == "" || record.TokenHash == "" {
			return fmt.Errorf("mobile devices file contains incomplete record")
		}
		copy := record
		m.devices[copy.ID] = &copy
	}
	return nil
}

func (m *DeviceManager) saveLocked() error {
	records := make([]deviceRecord, 0, len(m.devices))
	for _, record := range m.devices {
		records = append(records, *record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].CreatedAt == records[j].CreatedAt {
			return records[i].ID < records[j].ID
		}
		return records[i].CreatedAt < records[j].CreatedAt
	})
	payload, err := json.MarshalIndent(devicesFile{Version: 1, Devices: records}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode mobile devices: %w", err)
	}
	if err := securefile.Write(m.storePath, append(payload, '\n')); err != nil {
		return fmt.Errorf("write mobile devices: %w", err)
	}
	return nil
}

// CreatePair 生成一个 5 分钟有效的一次性配对记录；二维码与 8 位短码共享同一记录。
func (m *DeviceManager) CreatePair() (PairOffer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.cleanupPairsLocked(now)
	// 同一时刻只保留一条有效待配对记录，未匹配失败次数天然归属当前记录。
	m.pairs = make(map[string]*pairRecord)
	secret, err := randomToken(32)
	if err != nil {
		return PairOffer{}, fmt.Errorf("generate pair secret: %w", err)
	}
	code, err := randomPairCode()
	if err != nil {
		return PairOffer{}, fmt.Errorf("generate pair code: %w", err)
	}
	for m.pairCodeInUseLocked(code) {
		if code, err = randomPairCode(); err != nil {
			return PairOffer{}, fmt.Errorf("generate pair code: %w", err)
		}
	}
	id := uuid.NewString()
	record := &pairRecord{
		ID: id, Secret: secret, Code: code, CreatedAt: now,
		ExpiresAt: now.Add(pairTTL),
	}
	m.pairs[id] = record
	qrURL := m.publicOrigin + "/#pair=" + secret
	origins := make([]string, 0, len(m.extraOrigins)+len(m.dynamicOrigins))
	seenOrigins := map[string]struct{}{strings.ToLower(m.publicOrigin): {}}
	for _, candidateOrigins := range [][]string{m.extraOrigins, m.dynamicOrigins} {
		for _, origin := range candidateOrigins {
			key := strings.ToLower(origin)
			if _, duplicate := seenOrigins[key]; duplicate {
				continue
			}
			seenOrigins[key] = struct{}{}
			origins = append(origins, origin)
		}
	}
	if len(origins) > 0 {
		qrURL += "&origins=" + url.QueryEscape(strings.Join(origins, ","))
	}
	return PairOffer{
		PairID: id, Code: code, Secret: secret,
		QRURL:     qrURL,
		ExpiresAt: record.ExpiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// CleanupExpiredPairs 清除已过期配对记录，避免内存长期保留失效凭据。
func (m *DeviceManager) CleanupExpiredPairs() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cleanupPairsLocked(m.now())
	m.mu.Unlock()
}

func (m *DeviceManager) cleanupPairsLocked(now time.Time) {
	for id, record := range m.pairs {
		if !record.ExpiresAt.After(now) {
			delete(m.pairs, id)
		}
	}
}

func (m *DeviceManager) pairCodeInUseLocked(code string) bool {
	for _, record := range m.pairs {
		if record.Code == code {
			return true
		}
	}
	return false
}

// ConsumePair 原子校验并消费一条配对记录；短码和二维码任一成功后另一凭据立即失效。
func (m *DeviceManager) ConsumePair(credentials PairCredentials, clientType, platform, deviceName string) (PairedSession, error) {
	clientType = strings.ToLower(strings.TrimSpace(clientType))
	if clientType == "" {
		clientType = "web"
	}
	if clientType != "web" && clientType != "native" {
		return PairedSession{}, ErrInvalidClientType
	}
	platform = normalizePlatform(platform, clientType)
	deviceName = sanitizeDeviceName(deviceName, clientType, platform)

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	record, matched := m.findPairLocked(credentials)
	if record == nil {
		m.recordUnmatchedPairFailureLocked(credentials)
		return PairedSession{}, ErrPairInvalid
	}
	if !record.ExpiresAt.After(now) {
		delete(m.pairs, record.ID)
		return PairedSession{}, ErrPairExpired
	}
	if record.Attempts >= maxPairAttempts {
		delete(m.pairs, record.ID)
		return PairedSession{}, ErrPairConsumed
	}
	if !credentialsMatch(record, credentials) || !matched {
		record.Attempts++
		if record.Attempts >= maxPairAttempts {
			delete(m.pairs, record.ID)
		}
		return PairedSession{}, ErrPairInvalid
	}
	delete(m.pairs, record.ID)

	rawToken, err := randomToken(32)
	if err != nil {
		return PairedSession{}, fmt.Errorf("generate device token: %w", err)
	}
	ttl := nativeDeviceTTL
	if clientType == "web" {
		if m.SecureOrigin() {
			ttl = webHTTPSDeviceTTL
		} else {
			ttl = webHTTPDeviceTTL
		}
	}
	createdAt := now.UTC().Format(time.RFC3339)
	expiresAt := now.Add(ttl)
	device := Device{
		ID: uuid.NewString(), Name: deviceName, ClientType: clientType, Platform: platform,
		CreatedAt: createdAt, ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	}
	recordDevice := &deviceRecord{Device: device, TokenHash: hashDeviceToken(rawToken)}
	m.devices[device.ID] = recordDevice
	if err := m.saveLocked(); err != nil {
		delete(m.devices, device.ID)
		return PairedSession{}, err
	}
	return PairedSession{
		Device: device, DeviceToken: rawToken,
		CSRFToken: csrfTokenFor(rawToken), ExpiresAt: expiresAt,
	}, nil
}

func (m *DeviceManager) findPairLocked(credentials PairCredentials) (*pairRecord, bool) {
	if pairID := strings.TrimSpace(credentials.PairID); pairID != "" {
		return m.pairs[pairID], true
	}
	if secret := strings.TrimSpace(credentials.Secret); secret != "" {
		for _, record := range m.pairs {
			if constantTimeStringEqual(record.Secret, secret) {
				return record, true
			}
		}
	}
	if code := strings.TrimSpace(credentials.Code); code != "" {
		for _, record := range m.pairs {
			if constantTimeStringEqual(record.Code, code) {
				return record, true
			}
		}
	}
	return nil, false
}

func credentialsMatch(record *pairRecord, credentials PairCredentials) bool {
	if record == nil {
		return false
	}
	id := strings.TrimSpace(credentials.PairID)
	secret := strings.TrimSpace(credentials.Secret)
	code := strings.TrimSpace(credentials.Code)
	if secret == "" && code == "" {
		return false
	}
	if id != "" && !constantTimeStringEqual(record.ID, id) {
		return false
	}
	if secret != "" && !constantTimeStringEqual(record.Secret, secret) {
		return false
	}
	if code != "" && !constantTimeStringEqual(record.Code, code) {
		return false
	}
	return true
}

func (m *DeviceManager) recordUnmatchedPairFailureLocked(credentials PairCredentials) {
	if strings.TrimSpace(credentials.Secret) == "" && strings.TrimSpace(credentials.Code) == "" {
		return
	}
	var current *pairRecord
	for _, record := range m.pairs {
		if !record.ExpiresAt.After(m.now()) {
			continue
		}
		current = record
		break
	}
	if current == nil {
		return
	}
	current.Attempts++
	if current.Attempts >= maxPairAttempts {
		delete(m.pairs, current.ID)
	}
}

// Authenticate 只按明文 Token 的 SHA-256 摘要校验设备状态并刷新最近使用时间。
func (m *DeviceManager) Authenticate(rawToken string) (Device, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return Device{}, ErrDeviceUnknown
	}
	targetHash := hashDeviceToken(rawToken)
	m.mu.Lock()
	defer m.mu.Unlock()
	var found *deviceRecord
	for _, record := range m.devices {
		if subtle.ConstantTimeCompare([]byte(record.TokenHash), []byte(targetHash)) == 1 {
			found = record
			break
		}
	}
	if found == nil {
		return Device{}, ErrDeviceUnknown
	}
	now := m.now()
	if found.RevokedAt != "" {
		return found.Device, ErrDeviceRevoked
	}
	if expiresAt, err := time.Parse(time.RFC3339, found.ExpiresAt); err != nil || !expiresAt.After(now) {
		return found.Device, ErrDeviceExpired
	}
	updated := found.Device
	updated.LastUsedAt = now.UTC().Format(time.RFC3339)
	found.Device = updated
	if err := m.saveLocked(); err != nil {
		return updated, err
	}
	return updated, nil
}

// ListDevices 返回按创建时间排序的设备元数据，不暴露 Token 或摘要。
func (m *DeviceManager) ListDevices() []Device {
	m.mu.Lock()
	defer m.mu.Unlock()
	devices := make([]Device, 0, len(m.devices))
	for _, record := range m.devices {
		devices = append(devices, record.Device)
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].CreatedAt == devices[j].CreatedAt {
			return devices[i].ID < devices[j].ID
		}
		return devices[i].CreatedAt < devices[j].CreatedAt
	})
	return devices
}

// DeviceByID 返回单个设备元数据，供会话端点回显。
func (m *DeviceManager) DeviceByID(id string) (Device, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.devices[strings.TrimSpace(id)]
	if !ok {
		return Device{}, false
	}
	return record.Device, true
}

// Revoke 立即落盘吊销标记并通知所有观察者关闭该设备的活跃 SSE 连接。
func (m *DeviceManager) Revoke(id string) (Device, error) {
	id = strings.TrimSpace(id)
	m.mu.Lock()
	record, ok := m.devices[id]
	if !ok {
		m.mu.Unlock()
		return Device{}, ErrDeviceNotFound
	}
	if record.RevokedAt == "" {
		record.RevokedAt = m.now().UTC().Format(time.RFC3339)
		if err := m.saveLocked(); err != nil {
			record.RevokedAt = ""
			m.mu.Unlock()
			return Device{}, err
		}
	}
	device := record.Device
	connections := make([]*sseConnection, 0, len(m.connections[id]))
	for _, connection := range m.connections[id] {
		connections = append(connections, connection)
	}
	delete(m.connections, id)
	listeners := make([]func(string), 0, len(m.listeners))
	for _, listener := range m.listeners {
		listeners = append(listeners, listener)
	}
	m.mu.Unlock()
	for _, connection := range connections {
		connection.closeWithReason("revoked")
	}
	for _, listener := range listeners {
		listener(id)
	}
	return device, nil
}

// RegisterConnection 在设备锁内复核未吊销、未过期后登记活跃 SSE 连接句柄。
func (m *DeviceManager) RegisterConnection(deviceID string, connection *sseConnection) (Device, error) {
	if m == nil || connection == nil {
		return Device{}, ErrDeviceUnknown
	}
	deviceID = strings.TrimSpace(deviceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.devices[deviceID]
	if !ok {
		return Device{}, ErrDeviceUnknown
	}
	if record.RevokedAt != "" {
		return record.Device, ErrDeviceRevoked
	}
	now := m.now()
	if expiresAt, err := time.Parse(time.RFC3339, record.ExpiresAt); err != nil || !expiresAt.After(now) {
		return record.Device, ErrDeviceExpired
	}
	if m.connections == nil {
		m.connections = make(map[string]map[uint64]*sseConnection)
	}
	if m.connections[deviceID] == nil {
		m.connections[deviceID] = make(map[uint64]*sseConnection)
	}
	m.connections[deviceID][connection.id] = connection
	return record.Device, nil
}

// UnregisterConnection 移除已结束的 SSE 连接句柄。
func (m *DeviceManager) UnregisterConnection(deviceID string, connection *sseConnection) {
	if m == nil || connection == nil {
		return
	}
	deviceID = strings.TrimSpace(deviceID)
	m.mu.Lock()
	delete(m.connections[deviceID], connection.id)
	if len(m.connections[deviceID]) == 0 {
		delete(m.connections, deviceID)
	}
	m.mu.Unlock()
}

// OnRevoke 注册吊销回调，返回取消注册函数。
func (m *DeviceManager) OnRevoke(listener func(string)) func() {
	if m == nil || listener == nil {
		return func() {}
	}
	m.mu.Lock()
	m.nextListener++
	id := m.nextListener
	m.listeners[id] = listener
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.listeners, id)
		m.mu.Unlock()
	}
}

// CSRFToken 从当前 Cookie 明文派生 CSRF Token，服务端无需保存额外秘密。
func CSRFToken(rawToken string) string {
	return csrfTokenFor(strings.TrimSpace(rawToken))
}

func csrfTokenFor(rawToken string) string {
	sum := sha256.Sum256([]byte("weclaw-mobile-csrf\x00" + rawToken))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func hashDeviceToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func randomPairCode() (string, error) {
	limit := big.NewInt(100000000)
	value, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%08d", value.Int64()), nil
}

func constantTimeStringEqual(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func normalizePlatform(platform, clientType string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	switch platform {
	case "web", "harmony", "ios", "android":
		return platform
	}
	if clientType == "native" {
		return "harmony"
	}
	return "web"
}

func sanitizeDeviceName(name, clientType, platform string) string {
	name = strings.Join(strings.Fields(strings.TrimSpace(name)), " ")
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80])
	}
	if name != "" {
		return name
	}
	if clientType == "native" {
		return "Mobile " + platform
	}
	return "Mobile Web"
}
