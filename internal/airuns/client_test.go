package airuns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeUpstream struct {
	server    *httptest.Server
	stateDir  string
	meta      metadata
	poll      func(body map[string]any, r *http.Request) (int, string)
	diff      func(body map[string]any, r *http.Request) (int, string)
	healthPID int

	pollBodies []map[string]any
	diffBodies []map[string]any
	pollHits   atomic.Int64
	diffHits   atomic.Int64
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{stateDir: t.TempDir()}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Ai-Runs-Token") != f.meta.Token || r.Header.Get("X-Ai-Runs-Web") != "1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil || host != "127.0.0.1" || port != fmt.Sprintf("%d", f.meta.Port) {
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/api/health":
			pid := f.meta.PID
			if f.healthPID != 0 {
				pid = f.healthPID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "pid": pid, "port": f.meta.Port, "version": f.meta.Version,
			})
		case "/api/poll":
			f.pollHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.pollBodies = append(f.pollBodies, body)
			status, payload := 200, `{"selected":{"key":"run-a"},"runs":[]}`
			if f.poll != nil {
				status, payload = f.poll(body, r)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(payload))
		case "/api/diff":
			f.diffHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.diffBodies = append(f.diffBodies, body)
			status, payload := 200, `{"diffMode":"working-tree","truncated":false,"files":[]}`
			if f.diff != nil {
				status, payload = f.diff(body, r)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	parsed, err := url.Parse(f.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, portString, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	var port int
	if _, err := fmt.Sscanf(portString, "%d", &port); err != nil {
		t.Fatal(err)
	}
	f.meta = metadata{Host: "127.0.0.1", Port: port, Token: "secret-token", PID: os.Getpid(), Version: "v-test"}
	f.writeMetadata(t)
	return f
}

func (f *fakeUpstream) writeMetadata(t *testing.T) {
	t.Helper()
	payload, err := json.Marshal(f.meta)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.stateDir, metadataFileName)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeUpstream) client(t *testing.T, allowed ...string) *Client {
	t.Helper()
	client, err := NewClient(Options{Enabled: true, StateDir: f.stateDir, AllowedWorkspaces: allowed})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestMetadataRejectsSymlinkPermissionAndHealthMismatch(t *testing.T) {
	t.Run("symlink metadata file", func(t *testing.T) {
		f := newFakeUpstream(t)
		path := filepath.Join(f.stateDir, metadataFileName)
		target := filepath.Join(f.stateDir, "real.json")
		data, _ := os.ReadFile(path)
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := f.client(t).Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnsafeMetadata) {
			t.Fatalf("Poll err = %v, want ErrUnsafeMetadata", err)
		}
	})
	t.Run("world readable metadata", func(t *testing.T) {
		f := newFakeUpstream(t)
		path := filepath.Join(f.stateDir, metadataFileName)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := f.client(t).Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnsafeMetadata) {
			t.Fatalf("Poll err = %v, want ErrUnsafeMetadata", err)
		}
	})
	t.Run("symlink state directory", func(t *testing.T) {
		f := newFakeUpstream(t)
		linkDir := filepath.Join(t.TempDir(), "state-link")
		if err := os.Symlink(f.stateDir, linkDir); err != nil {
			t.Fatal(err)
		}
		client, err := NewClient(Options{Enabled: true, StateDir: linkDir})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnsafeMetadata) {
			t.Fatalf("Poll err = %v, want ErrUnsafeMetadata", err)
		}
	})
	t.Run("health identity mismatch", func(t *testing.T) {
		f := newFakeUpstream(t)
		f.healthPID = f.meta.PID + 1
		if _, err := f.client(t).Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnsafeMetadata) {
			t.Fatalf("Poll err = %v, want ErrUnsafeMetadata", err)
		}
	})
}

func TestPollWhitelistAndSelectedRunKeyDrift(t *testing.T) {
	f := newFakeUpstream(t)
	f.poll = func(body map[string]any, _ *http.Request) (int, string) {
		return 200, `{"selected":{"key":"run-a"},"runs":[]}`
	}
	client := f.client(t)
	raw, err := client.Poll(context.Background(), PollRequest{
		Scope: "all", Workspace: "/work", ConversationID: "conv-1", Task: "fix",
		SelectedRunKey: "run-a",
	})
	if err != nil {
		t.Fatalf("Poll error = %v", err)
	}
	if !strings.Contains(string(raw), `"selected"`) {
		t.Fatalf("raw = %s", raw)
	}
	if len(f.pollBodies) != 1 {
		t.Fatalf("poll bodies = %d", len(f.pollBodies))
	}
	body := f.pollBodies[0]
	wantKeys := map[string]bool{
		"scope": true, "workspace": true, "conversationId": true, "task": true, "selectedRunKey": true,
	}
	if len(body) != len(wantKeys) {
		t.Fatalf("upstream body = %#v, want only whitelist keys", body)
	}
	for key := range body {
		if !wantKeys[key] {
			t.Fatalf("upstream received forbidden key %q: %#v", key, body)
		}
	}

	f.poll = func(body map[string]any, _ *http.Request) (int, string) {
		return 200, `{"selected":{"key":"other-run"},"runs":[]}`
	}
	if _, err := client.Poll(context.Background(), PollRequest{SelectedRunKey: "run-a"}); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("Poll drift err = %v, want ErrRunNotFound", err)
	}
}

func TestDiffValidatesWorkspaceAndFiltersUntrackedPatch(t *testing.T) {
	workspace := t.TempDir()
	repoRoot := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(repoRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	f := newFakeUpstream(t)
	f.poll = func(_ map[string]any, _ *http.Request) (int, string) {
		return 200, fmt.Sprintf(`{"selected":{"key":"run-a","repo":"repo","repoRoot":%q,"gitBaseCommit":"base1","gitHeadCommit":"head1"}}`, repoRoot)
	}
	f.diff = func(_ map[string]any, _ *http.Request) (int, string) {
		return 200, `{
			"diffMode":"working-tree","truncated":true,
			"files":[
				{"path":"tracked.go","status":"modified","patch":"@@ tracked patch"},
				{"path":"leak-link","status":"??","untracked":true,"patch":"root:x:0:0","content":"secret","diff":"evil"},
				{"path":"other.txt","status":"untracked","hunks":[{"text":"secret"}],"oldPath":"other.txt"}
			]
		}`
	}
	raw, err := f.client(t, workspace).Diff(context.Background(), "run-a")
	if err != nil {
		t.Fatalf("Diff error = %v", err)
	}
	var parsed struct {
		DiffMode  string           `json:"diffMode"`
		Truncated bool             `json:"truncated"`
		Files     []map[string]any `json:"files"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.DiffMode != "working-tree" || !parsed.Truncated {
		t.Fatalf("diffMode/truncated = %#v", parsed)
	}
	if len(parsed.Files) != 3 {
		t.Fatalf("files = %#v", parsed.Files)
	}
	if parsed.Files[0]["patch"] == nil {
		t.Fatalf("tracked patch must be preserved: %#v", parsed.Files[0])
	}
	for _, index := range []int{1, 2} {
		entry := parsed.Files[index]
		for _, forbidden := range []string{"patch", "content", "diff", "hunks"} {
			if _, exists := entry[forbidden]; exists {
				t.Fatalf("untracked entry leaked %q: %#v", forbidden, entry)
			}
		}
		if entry["path"] == nil || entry["status"] == nil {
			t.Fatalf("untracked filename/status missing: %#v", entry)
		}
	}
	if len(f.diffBodies) != 1 {
		t.Fatalf("diff calls = %d", len(f.diffBodies))
	}
	diffBody := f.diffBodies[0]
	if diffBody["repo"] != "repo" || diffBody["repoRoot"] != repoRoot ||
		diffBody["gitBaseCommit"] != "base1" || diffBody["gitHeadCommit"] != "head1" {
		t.Fatalf("diff body not derived from poll: %#v", diffBody)
	}
}

func TestDiffInternalPollRejectsSelectedRunKeyDriftEvenWithOldRunEntry(t *testing.T) {
	workspace := t.TempDir()
	repoRoot := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(repoRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	f := newFakeUpstream(t)
	f.poll = func(_ map[string]any, _ *http.Request) (int, string) {
		return 200, fmt.Sprintf(`{
			"selected":{"key":"run-other","repo":"repo","repoRoot":%q,"gitBaseCommit":"a","gitHeadCommit":"b"},
			"runs":[{"runId":"run-a","repo":"repo","repoRoot":%q,"gitBaseCommit":"a","gitHeadCommit":"b"}]
		}`, repoRoot, repoRoot)
	}
	if _, err := f.client(t, workspace).Diff(context.Background(), "run-a"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("Diff drift err = %v, want ErrRunNotFound", err)
	}
	if f.diffHits.Load() != 0 {
		t.Fatal("upstream /api/diff must not be called after selectedRunKey drift")
	}
}

func TestDiffRejectsUnauthorizedWorkspaceAndAllowsWorktree(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	f := newFakeUpstream(t)
	f.poll = func(_ map[string]any, _ *http.Request) (int, string) {
		return 200, fmt.Sprintf(`{"selected":{"key":"run-a","repo":%q,"repoRoot":%q,"gitBaseCommit":"a","gitHeadCommit":"b"}}`, outside, outside)
	}
	if _, err := f.client(t, workspace).Diff(context.Background(), "run-a"); !errors.Is(err, ErrWorkspaceForbidden) {
		t.Fatalf("Diff err = %v, want ErrWorkspaceForbidden", err)
	}
	if f.diffHits.Load() != 0 {
		t.Fatal("upstream /api/diff must not be called for unauthorized workspace")
	}

	mainRepo := filepath.Join(workspace, "main")
	gitWorktreeMeta := filepath.Join(mainRepo, ".git", "worktrees", "wt")
	if err := os.MkdirAll(gitWorktreeMeta, 0o700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(outside, "wt")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitWorktreeMeta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.poll = func(_ map[string]any, _ *http.Request) (int, string) {
		return 200, fmt.Sprintf(`{"selected":{"key":"run-wt","repo":%q,"repoRoot":%q,"gitBaseCommit":"a","gitHeadCommit":"b"}}`, mainRepo, worktree)
	}
	if _, err := f.client(t, workspace).Diff(context.Background(), "run-wt"); err != nil {
		t.Fatalf("worktree Diff error = %v", err)
	}
}

func TestAutoStartDisabledOrUnsafeInstallFailsClosed(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "missing-state")
	client, err := NewClient(Options{Enabled: true, StateDir: stateDir, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Poll err = %v, want ErrUnavailable", err)
	}

	home := t.TempDir()
	scriptDir := filepath.Join(home, ".gemini", "config", "plugins", "multi-model-hub", "bin")
	if err := os.MkdirAll(scriptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realScript := filepath.Join(scriptDir, "real.sh")
	if err := os.WriteFile(realScript, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkScript := filepath.Join(scriptDir, "link.sh")
	if err := os.Symlink(realScript, linkScript); err != nil {
		t.Fatal(err)
	}
	unsafeClient, err := NewClient(Options{
		Enabled: true, AutoStart: true, HomeDir: home, StateDir: stateDir, ScriptPath: linkScript,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unsafeClient.Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnsafeInstall) {
		t.Fatalf("Poll err = %v, want ErrUnsafeInstall", err)
	}
}
