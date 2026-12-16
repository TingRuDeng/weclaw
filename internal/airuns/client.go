package airuns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	metadataFileName    = "web-server.json"
	maxResponseBytes    = 16 << 20
	startReadyTimeout   = 10 * time.Second
	upstreamCallTimeout = 20 * time.Second
)

var (
	ErrUnavailable        = errors.New("ai runs unavailable")
	ErrRunNotFound        = errors.New("ai runs run not found")
	ErrWorkspaceForbidden = errors.New("ai runs workspace forbidden")
	ErrUnsafeMetadata     = errors.New("ai runs metadata unsafe")
	ErrUnsafeInstall      = errors.New("ai runs installation unsafe")
)

// Options 注入 AI Runs 状态目录、脚本路径、授权工作空间与测试时钟。
type Options struct {
	Enabled           bool
	AutoStart         bool
	StateDir          string
	HomeDir           string
	ScriptPath        string
	AllowedWorkspaces []string
}

// Client 只提供受控的 AI Runs poll 与 diff 投影，不暴露通用代理入口。
type Client struct {
	enabled    bool
	autoStart  bool
	stateDir   string
	scriptPath string
	allowed    []string
	httpClient *http.Client

	startMu     sync.Mutex
	startFlight *startFlight
}

type startFlight struct {
	done chan struct{}
	err  error
}

type metadata struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

// PollRequest 是允许转发到 /api/poll 的完整字段白名单。
type PollRequest struct {
	Scope          string `json:"scope,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	Task           string `json:"task,omitempty"`
	SelectedRunKey string `json:"selectedRunKey,omitempty"`
}

// NewClient 解析固定路径与授权工作空间，不主动读取元数据或启动进程。
func NewClient(options Options) (*Client, error) {
	home := strings.TrimSpace(options.HomeDir)
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory: %w", err)
		}
		home = resolved
	}
	stateDir := strings.TrimSpace(options.StateDir)
	if env := strings.TrimSpace(os.Getenv("AI_RUNS_WEB_STATE_DIR")); env != "" {
		stateDir = env
	}
	if stateDir == "" {
		stateDir = filepath.Join(home, ".gemini", "antigravity", "plugin_data", "multi-model-hub")
	}
	stateDir, err := filepath.Abs(filepath.Clean(stateDir))
	if err != nil {
		return nil, fmt.Errorf("resolve ai runs state directory: %w", err)
	}
	scriptPath := strings.TrimSpace(options.ScriptPath)
	if scriptPath == "" {
		scriptPath = filepath.Join(home, ".gemini", "config", "plugins", "multi-model-hub", "bin", "ai-runs-server.sh")
	}
	scriptPath, err = filepath.Abs(filepath.Clean(scriptPath))
	if err != nil {
		return nil, fmt.Errorf("resolve ai runs script path: %w", err)
	}
	allowed := make([]string, 0, len(options.AllowedWorkspaces))
	for _, root := range options.AllowedWorkspaces {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		allowed = append(allowed, canonicalPathAllowMissing(root))
	}
	return &Client{
		enabled: options.Enabled, autoStart: options.AutoStart,
		stateDir: stateDir, scriptPath: scriptPath, allowed: allowed,
		httpClient: newLoopbackHTTPClient(),
	}, nil
}

// Poll 转发白名单字段并在 selectedRunKey 漂移时 fail-closed。
func (c *Client) Poll(ctx context.Context, request PollRequest) (json.RawMessage, error) {
	if c == nil || !c.enabled {
		return nil, ErrUnavailable
	}
	meta, err := c.ensureInstance(ctx)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value := strings.TrimSpace(request.Scope); value != "" {
		payload["scope"] = value
	}
	if value := strings.TrimSpace(request.Workspace); value != "" {
		payload["workspace"] = value
	}
	if value := strings.TrimSpace(request.ConversationID); value != "" {
		payload["conversationId"] = value
	}
	if value := strings.TrimSpace(request.Task); value != "" {
		payload["task"] = value
	}
	if value := strings.TrimSpace(request.SelectedRunKey); value != "" {
		payload["selectedRunKey"] = value
	}
	return c.upstreamJSON(ctx, meta, http.MethodPost, "/api/poll", payload, true)
}

// Diff 通过 poll 精确匹配 runId 取得授权仓库元数据，拒绝前端指定路径与引用。
func (c *Client) Diff(ctx context.Context, runID string) (json.RawMessage, error) {
	if c == nil || !c.enabled {
		return nil, ErrUnavailable
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, ErrRunNotFound
	}
	meta, err := c.ensureInstance(ctx)
	if err != nil {
		return nil, err
	}
	pollRaw, err := c.upstreamJSON(ctx, meta, http.MethodPost, "/api/poll", map[string]any{"selectedRunKey": runID}, true)
	if err != nil {
		return nil, err
	}
	target, ok := findRunDiffTarget(pollRaw, runID)
	if !ok {
		return nil, ErrRunNotFound
	}
	if err := c.validateRepoAccess(target); err != nil {
		return nil, err
	}
	payload := map[string]any{
		"repo": target.Repo, "repoRoot": target.RepoRoot,
		"gitBaseCommit": target.BaseCommit, "gitHeadCommit": target.HeadCommit,
		"baseRef": target.BaseCommit, "headRef": target.HeadCommit,
	}
	diffRaw, err := c.upstreamJSON(ctx, meta, http.MethodPost, "/api/diff", payload, false)
	if err != nil {
		return nil, err
	}
	return projectUntrackedDiff(diffRaw)
}

type diffTarget struct {
	Repo       string
	RepoRoot   string
	BaseCommit string
	HeadCommit string
}

func findRunDiffTarget(raw json.RawMessage, runID string) (diffTarget, bool) {
	var root any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return diffTarget{}, false
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return diffTarget{}, false
	}
	selected, ok := rootMap["selected"].(map[string]any)
	if !ok || firstMapString(selected, "key") != runID {
		return diffTarget{}, false
	}
	candidates := []map[string]any{selected}
	if runs, ok := rootMap["runs"].([]any); ok {
		for _, item := range runs {
			if object, ok := item.(map[string]any); ok && objectHasRunID(object, runID) {
				candidates = append(candidates, object)
			}
		}
	}
	if runs, ok := rootMap["runs"].(map[string]any); ok {
		if object, ok := runs[runID].(map[string]any); ok {
			candidates = append(candidates, object)
		}
	}
	for _, candidate := range candidates {
		target := diffTarget{
			Repo:       findNestedString(candidate, "repo", "repository", "repoName"),
			RepoRoot:   findNestedString(candidate, "repoRoot", "repo_root", "worktree", "root"),
			BaseCommit: findNestedString(candidate, "gitBaseCommit", "git_base_commit", "baseCommit", "base_commit"),
			HeadCommit: findNestedString(candidate, "gitHeadCommit", "git_head_commit", "headCommit", "head_commit"),
		}
		if target.Repo == "" {
			target.Repo = findNestedString(candidate, "repoPath", "repo_path")
		}
		if target.BaseCommit == "" {
			target.BaseCommit = findNestedString(candidate, "baseRef", "base_ref")
		}
		if target.HeadCommit == "" {
			target.HeadCommit = findNestedString(candidate, "headRef", "head_ref")
		}
		if target.Repo != "" && target.RepoRoot != "" {
			return target, true
		}
	}
	return diffTarget{}, false
}

func objectHasRunID(object map[string]any, runID string) bool {
	for _, key := range []string{"runId", "run_id", "id", "key", "runKey", "run_key"} {
		if value, ok := object[key].(string); ok && strings.TrimSpace(value) == runID {
			return true
		}
	}
	return false
}

func firstMapString(object map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := object[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func findNestedString(object map[string]any, keys ...string) string {
	if value := firstMapString(object, keys...); value != "" {
		return value
	}
	for _, key := range []string{"git", "diff", "meta", "metadata", "run", "task"} {
		if nested, ok := object[key].(map[string]any); ok {
			if value := findNestedString(nested, keys...); value != "" {
				return value
			}
		}
	}
	return ""
}

func (c *Client) validateRepoAccess(target diffTarget) error {
	repoRoot := strings.TrimSpace(target.RepoRoot)
	repo := strings.TrimSpace(target.Repo)
	if repoRoot == "" || repo == "" || !filepath.IsAbs(repoRoot) {
		return ErrWorkspaceForbidden
	}
	canonicalRoot := canonicalPathAllowMissing(repoRoot)
	if !pathWithinAny(c.allowed, canonicalRoot) && !c.isGitWorktreeFamily(canonicalRoot) {
		return ErrWorkspaceForbidden
	}
	if filepath.IsAbs(repo) {
		canonicalRepo := canonicalPathAllowMissing(repo)
		if !pathWithinAny(c.allowed, canonicalRepo) &&
			!pathWithin(canonicalRoot, canonicalRepo) &&
			!c.isAuthorizedMainRepo(canonicalRoot, canonicalRepo) {
			return ErrWorkspaceForbidden
		}
		return nil
	}
	if strings.Contains(repo, "..") || filepath.IsAbs(repo) {
		return ErrWorkspaceForbidden
	}
	return nil
}

func (c *Client) isGitWorktreeFamily(canonicalRoot string) bool {
	mainRoot, ok := gitWorktreeMainRoot(canonicalRoot)
	if !ok {
		return false
	}
	return pathWithinAny(c.allowed, canonicalPathAllowMissing(mainRoot))
}

func (c *Client) isAuthorizedMainRepo(canonicalRoot string, canonicalRepo string) bool {
	if c.isGitWorktreeFamily(canonicalRoot) {
		if mainRoot, ok := gitWorktreeMainRoot(canonicalRoot); ok {
			mainCanonical := canonicalPathAllowMissing(mainRoot)
			if pathWithin(mainCanonical, canonicalRepo) || pathWithinAny(c.allowed, canonicalRepo) {
				return true
			}
		}
	}
	return false
}

func gitWorktreeMainRoot(repoRoot string) (string, bool) {
	gitPath := filepath.Join(repoRoot, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return repoRoot, true
	}
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	gitDir = canonicalPathAllowMissing(gitDir)
	commonDir := gitDir
	if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		common := strings.TrimSpace(string(data))
		if common != "" {
			if !filepath.IsAbs(common) {
				common = filepath.Join(gitDir, common)
			}
			commonDir = canonicalPathAllowMissing(common)
		}
	} else if marker := string(filepath.Separator) + ".git" + string(filepath.Separator) + "worktrees" + string(filepath.Separator); strings.Contains(gitDir, marker) {
		index := strings.Index(gitDir, marker)
		commonDir = filepath.Join(gitDir[:index], ".git")
	}
	if filepath.Base(commonDir) == ".git" {
		return filepath.Dir(commonDir), true
	}
	return "", false
}

func canonicalPathAllowMissing(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	// 不存在的路径（如已删除 worktree）逐级解析仍存在的父目录，避免软链逃逸。
	existing := abs
	var tail []string
	for {
		parent := filepath.Dir(existing)
		if parent == existing {
			return abs
		}
		tail = append([]string{filepath.Base(existing)}, tail...)
		existing = parent
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func pathWithinAny(roots []string, candidate string) bool {
	for _, root := range roots {
		if pathWithin(root, candidate) {
			return true
		}
	}
	return false
}

func pathWithin(root string, candidate string) bool {
	if root == "" || candidate == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (c *Client) ensureInstance(ctx context.Context) (metadata, error) {
	meta, missing, exited, err := c.inspectInstance(ctx)
	if err == nil {
		return meta, nil
	}
	if errors.Is(err, ErrUnsafeMetadata) {
		return metadata{}, err
	}
	if !missing && !exited {
		return metadata{}, err
	}
	if !c.autoStart {
		return metadata{}, ErrUnavailable
	}
	if startErr := c.startShared(ctx); startErr != nil {
		return metadata{}, startErr
	}
	meta, _, _, err = c.inspectInstance(ctx)
	if err == nil {
		return meta, nil
	}
	if errors.Is(err, ErrUnsafeMetadata) {
		return metadata{}, err
	}
	return metadata{}, ErrUnavailable
}

func (c *Client) inspectInstance(ctx context.Context) (metadata, bool, bool, error) {
	meta, missing, err := c.readMetadata()
	if err != nil {
		return metadata{}, false, false, err
	}
	if missing {
		return metadata{}, true, false, ErrUnavailable
	}
	if err := validateMeta(meta); err != nil {
		return metadata{}, false, false, ErrUnsafeMetadata
	}
	if !processAlive(meta.PID) {
		return metadata{}, false, true, ErrUnavailable
	}
	if err := c.verifyHealth(ctx, meta); err != nil {
		if errors.Is(err, errHealthMismatch) {
			return metadata{}, false, false, ErrUnsafeMetadata
		}
		return metadata{}, false, false, ErrUnavailable
	}
	return meta, false, false, nil
}

func (c *Client) readMetadata() (metadata, bool, error) {
	dirInfo, err := os.Lstat(c.stateDir)
	if err != nil {
		if os.IsNotExist(err) {
			return metadata{}, true, nil
		}
		return metadata{}, false, ErrUnsafeMetadata
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return metadata{}, false, ErrUnsafeMetadata
	}
	if err := validateCurrentOwner(dirInfo); err != nil {
		return metadata{}, false, ErrUnsafeMetadata
	}
	path := filepath.Join(c.stateDir, metadataFileName)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return metadata{}, true, nil
		}
		return metadata{}, false, ErrUnsafeMetadata
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return metadata{}, false, ErrUnsafeMetadata
	}
	if err := validateCurrentOwner(info); err != nil {
		return metadata{}, false, ErrUnsafeMetadata
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return metadata{}, false, ErrUnsafeMetadata
	}
	var meta metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return metadata{}, false, ErrUnsafeMetadata
	}
	meta.Host = strings.TrimSpace(meta.Host)
	meta.Token = strings.TrimSpace(meta.Token)
	meta.Version = strings.TrimSpace(meta.Version)
	if err := validateMeta(meta); err != nil {
		return metadata{}, false, ErrUnsafeMetadata
	}
	return meta, false, nil
}

func validateMeta(meta metadata) error {
	if meta.Host != "127.0.0.1" || meta.Port <= 0 || meta.Port > 65535 ||
		meta.Token == "" || meta.PID <= 0 {
		return ErrUnsafeMetadata
	}
	return nil
}

var errHealthMismatch = errors.New("ai runs health mismatch")

func (c *Client) verifyHealth(ctx context.Context, meta metadata) error {
	callCtx, cancel := context.WithTimeout(ctx, upstreamCallTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/api/health", meta.Port), nil)
	if err != nil {
		return ErrUnavailable
	}
	request.Host = fmt.Sprintf("127.0.0.1:%d", meta.Port)
	request.Header.Set("X-Ai-Runs-Token", meta.Token)
	request.Header.Set("X-Ai-Runs-Web", "1")
	response, err := c.httpClient.Do(request)
	if err != nil {
		return ErrUnavailable
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		return errHealthMismatch
	}
	var health struct {
		OK      bool   `json:"ok"`
		PID     int    `json:"pid"`
		Port    int    `json:"port"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(payload, &health); err != nil {
		return errHealthMismatch
	}
	if !health.OK || health.PID != meta.PID || health.Port != meta.Port ||
		strings.TrimSpace(health.Version) != meta.Version {
		return errHealthMismatch
	}
	return nil
}

func (c *Client) startShared(ctx context.Context) error {
	c.startMu.Lock()
	if c.startFlight != nil {
		flight := c.startFlight
		c.startMu.Unlock()
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ErrUnavailable
		}
	}
	flight := &startFlight{done: make(chan struct{})}
	c.startFlight = flight
	c.startMu.Unlock()

	err := c.runStart(ctx)
	c.startMu.Lock()
	flight.err = err
	if c.startFlight == flight {
		c.startFlight = nil
	}
	close(flight.done)
	c.startMu.Unlock()
	return err
}

func (c *Client) validateScript() error {
	info, err := os.Lstat(c.scriptPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrUnavailable
		}
		return ErrUnsafeInstall
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Mode().Perm()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 {
		return ErrUnsafeInstall
	}
	if err := validateCurrentOwner(info); err != nil {
		return ErrUnsafeInstall
	}
	return nil
}

func (c *Client) runStart(ctx context.Context) error {
	if err := c.validateScript(); err != nil {
		return err
	}
	cmd := exec.Command(c.scriptPath, "--http")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return ErrUnavailable
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	deadline := time.NewTimer(startReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ErrUnavailable
		case <-deadline.C:
			return ErrUnavailable
		case err := <-waitCh:
			if err != nil {
				return ErrUnavailable
			}
			// 守护化脚本可能退出 0 并继续写元数据，转为短轮询确认健康。
			waitCh = nil
		case <-ticker.C:
			meta, missing, err := c.readMetadata()
			if err != nil {
				if errors.Is(err, ErrUnsafeMetadata) {
					return ErrUnsafeMetadata
				}
				continue
			}
			if missing || validateMeta(meta) != nil || !processAlive(meta.PID) {
				continue
			}
			if healthErr := c.verifyHealth(ctx, meta); healthErr == nil {
				return nil
			}
		}
	}
}

func newLoopbackHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || host != "127.0.0.1" {
				return nil, fmt.Errorf("ai runs upstream must be loopback")
			}
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
		},
		DisableKeepAlives: true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   upstreamCallTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) upstreamJSON(ctx context.Context, meta metadata, method string, path string, payload any, enforceSelected bool) (json.RawMessage, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, ErrUnavailable
		}
		body = bytes.NewReader(encoded)
	}
	callCtx, cancel := context.WithTimeout(ctx, upstreamCallTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, method,
		fmt.Sprintf("http://127.0.0.1:%d%s", meta.Port, path), body)
	if err != nil {
		return nil, ErrUnavailable
	}
	request.Host = fmt.Sprintf("127.0.0.1:%d", meta.Port)
	request.Header.Set("X-Ai-Runs-Token", meta.Token)
	request.Header.Set("X-Ai-Runs-Web", "1")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, ErrUnavailable
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, ErrRunNotFound
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, ErrUnavailable
	}
	if enforceSelected && strings.TrimSpace(payloadKey(payload, "selectedRunKey")) != "" {
		selectedRunKey := strings.TrimSpace(payloadKey(payload, "selectedRunKey"))
		var parsed struct {
			Selected *struct {
				Key string `json:"key"`
			} `json:"selected"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Selected == nil ||
			strings.TrimSpace(parsed.Selected.Key) != selectedRunKey {
			return nil, ErrRunNotFound
		}
	}
	return json.RawMessage(raw), nil
}

func payloadKey(payload any, key string) string {
	values, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	value, _ := values[key].(string)
	return value
}

func projectUntrackedDiff(raw json.RawMessage) (json.RawMessage, error) {
	var root any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, ErrUnavailable
	}
	sanitized := sanitizeDiffValue(root, false)
	encoded, err := json.Marshal(sanitized)
	if err != nil {
		return nil, ErrUnavailable
	}
	return json.RawMessage(encoded), nil
}

func sanitizeDiffValue(value any, forceUntracked bool) any {
	switch typed := value.(type) {
	case map[string]any:
		if isUntrackedDiffEntry(typed) || (forceUntracked && looksLikeFileDiffEntry(typed)) {
			result := make(map[string]any)
			for _, key := range []string{
				"path", "file", "filename", "name", "oldPath", "newPath",
				"old_path", "new_path", "status", "state", "untracked", "tracked",
				"isUntracked", "is_untracked", "type", "changeType",
			} {
				if v, ok := typed[key]; ok {
					result[key] = sanitizeDiffValue(v, false)
				}
			}
			return result
		}
		result := make(map[string]any, len(typed))
		for key, child := range typed {
			result[key] = sanitizeDiffValue(child, forceUntracked || isUntrackedContainerKey(key))
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for index, child := range typed {
			result[index] = sanitizeDiffValue(child, forceUntracked)
		}
		return result
	default:
		return value
	}
}

func isUntrackedContainerKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "untracked", "untrackedfiles", "untracked_files":
		return true
	default:
		return false
	}
}

func looksLikeFileDiffEntry(entry map[string]any) bool {
	hasName := false
	for _, key := range []string{"path", "file", "filename", "name", "oldPath", "newPath"} {
		if _, ok := entry[key]; ok {
			hasName = true
			break
		}
	}
	if !hasName {
		return false
	}
	for _, key := range []string{"patch", "diff", "content", "hunks", "status", "untracked", "body"} {
		if _, ok := entry[key]; ok {
			return true
		}
	}
	return false
}

func isUntrackedDiffEntry(entry map[string]any) bool {
	for key, value := range entry {
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		if untracked, ok := value.(bool); ok {
			if strings.Contains(lowerKey, "untracked") {
				if untracked {
					return true
				}
			} else if strings.Contains(lowerKey, "tracked") && !untracked {
				return true
			}
		}
	}
	for key, value := range entry {
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		if !strings.Contains(lowerKey, "status") && !strings.Contains(lowerKey, "change") && lowerKey != "type" && lowerKey != "state" {
			continue
		}
		if status, ok := value.(string); ok {
			switch strings.ToLower(strings.TrimSpace(status)) {
			case "untracked", "??", "?", "untracked_file", "untracked file":
				return true
			}
		}
	}
	return false
}
