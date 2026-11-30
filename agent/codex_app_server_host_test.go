package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testCodexUnixHostSocketEnv = "WECLAW_TEST_CODEX_UNIX_HOST_SOCKET"
	testCodexUnixHostCountEnv  = "WECLAW_TEST_CODEX_UNIX_HOST_COUNT"
)

func TestCodexSharedHostArgsReplacesConfiguredTransport(t *testing.T) {
	got := codexSharedHostArgs(
		[]string{"--config", "profile=test", "app-server", "--listen", "stdio://", "--analytics-default-enabled=false"},
		"/tmp/weclaw.sock",
	)
	want := []string{"--config", "profile=test", "app-server", "--analytics-default-enabled=false", "--listen", "unix:///tmp/weclaw.sock"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("codexSharedHostArgs()=%q, want %q", got, want)
	}
}

func TestResolveCodexHostSocketFallsBackForLongDefaultPath(t *testing.T) {
	t.Setenv("WECLAW_HOME", filepath.Join(t.TempDir(), strings.Repeat("long-home-", 16)))
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})

	got, err := a.resolveCodexHostSocket()
	if err != nil {
		t.Fatalf("resolveCodexHostSocket() error=%v", err)
	}
	tempRoot := filepath.Join(string(filepath.Separator), "tmp")
	if resolved, resolveErr := filepath.EvalSymlinks(tempRoot); resolveErr == nil {
		tempRoot = resolved
	}
	wantParent := filepath.Join(tempRoot, "weclaw-"+strconv.Itoa(os.Geteuid()))
	if filepath.Dir(got) != wantParent || len([]byte(got)) > codexHostSocketMaxBytes {
		t.Fatalf("socket=%q parent=%q, want short path under %q", got, filepath.Dir(got), wantParent)
	}
	if info, statErr := os.Lstat(tempRoot); statErr != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("fallback temp root=%q must be a real directory: info=%v err=%v", tempRoot, info, statErr)
	}
	if again, err := a.resolveCodexHostSocket(); err != nil || again != got {
		t.Fatalf("second resolve=(%q,%v), want deterministic %q", again, err, got)
	}
}

func TestCodexWebSocketTransportBuffersFragmentedJSONLWrite(t *testing.T) {
	client, server := newCodexWebSocketPair(t)
	transport := newCodexWebSocketTransport(client)
	t.Cleanup(func() { _ = transport.Close() })

	received := make(chan []byte, 1)
	readErr := make(chan error, 1)
	go func() {
		_, payload, err := server.ReadMessage()
		if err != nil {
			readErr <- err
			return
		}
		received <- payload
	}()

	first := []byte(`{"jsonrpc":"2.0","id":`)
	if written, err := transport.Write(first); err != nil || written != len(first) {
		t.Fatalf("first Write()=(%d,%v), want (%d,nil)", written, err, len(first))
	}
	select {
	case payload := <-received:
		t.Fatalf("received frame before newline: %q", payload)
	case err := <-readErr:
		t.Fatalf("ReadMessage() failed before newline: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	second := []byte("1}\n")
	if written, err := transport.Write(second); err != nil || written != len(second) {
		t.Fatalf("second Write()=(%d,%v), want (%d,nil)", written, err, len(second))
	}
	select {
	case payload := <-received:
		want := append(append([]byte(nil), first...), second[:len(second)-1]...)
		if string(payload) != string(want) {
			t.Fatalf("frame=%q, want %q", payload, want)
		}
	case err := <-readErr:
		t.Fatalf("ReadMessage() error=%v", err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for buffered WebSocket frame")
	}
}

func TestCodexWebSocketTransportFramesReadsAndUnblocksOnClose(t *testing.T) {
	client, server := newCodexWebSocketPair(t)
	transport := newCodexWebSocketTransport(client)
	t.Cleanup(func() { _ = transport.Close() })

	want := `{"jsonrpc":"2.0","id":1}`
	if err := server.WriteMessage(websocket.TextMessage, []byte(want)); err != nil {
		t.Fatalf("WriteMessage() error=%v", err)
	}
	line, err := bufio.NewReader(transport).ReadString('\n')
	if err != nil || line != want+"\n" {
		t.Fatalf("ReadString()=(%q,%v), want (%q,nil)", line, err, want+"\n")
	}

	readDone := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := transport.Read(buffer)
		readDone <- err
	}()
	if err := server.Close(); err != nil {
		t.Fatalf("server Close() error=%v", err)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("transport Read() error=nil after WebSocket close")
		}
	case <-time.After(time.Second):
		t.Fatal("transport Read() remained blocked after WebSocket close")
	}
}

func newCodexWebSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "weclaw-codex-ws-pair-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "app-server.sock"))
	if err != nil {
		t.Fatal(err)
	}
	serverConn := make(chan *websocket.Conn, 1)
	httpServer := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/rpc" {
			http.NotFound(writer, request)
			return
		}
		conn, upgradeErr := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if upgradeErr == nil {
			serverConn <- conn
		}
	})}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() {
		_ = httpServer.Close()
		_ = listener.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client, err := dialCodexHost(ctx, listener.Addr().String())
	if err != nil {
		t.Fatalf("dialCodexHost() error=%v", err)
	}
	select {
	case server := <-serverConn:
		t.Cleanup(func() { _ = server.Close() })
		return client, server
	case <-ctx.Done():
		_ = client.Close()
		t.Fatal("timed out waiting for WebSocket Upgrade")
		return nil, nil
	}
}

func TestResolveCodexHostSocketRejectsLongExplicitPath(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		AppServerSocket: filepath.Join(t.TempDir(), strings.Repeat("x", codexHostSocketMaxBytes)),
	})
	if _, err := a.resolveCodexHostSocket(); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("resolveCodexHostSocket() error=%v, want explicit path length rejection", err)
	}
}

func TestACPAgentMultipleClientsShareExistingCodexHost(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "weclaw-codex-host-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "app-server.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	server := newFakeCodexHost(listener)
	server.start(t)

	newClient := func(stateName string) *ACPAgent {
		a := NewACPAgent(ACPAgentConfig{
			Command:         "codex",
			Args:            []string{"app-server", "--listen", "stdio://"},
			AppServerSocket: socketPath,
			StateFile:       filepath.Join(dir, stateName+".json"),
		})
		a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
		return a
	}
	first := newClient("first")
	second := newClient("second")
	t.Cleanup(first.Stop)
	t.Cleanup(second.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := first.Start(ctx); err != nil {
		t.Fatalf("first Start() error=%v", err)
	}
	if err := second.Start(ctx); err != nil {
		t.Fatalf("second Start() error=%v", err)
	}

	startResult, err := first.rpc(ctx, "thread/start", map[string]interface{}{"cwd": "/workspace"})
	if err != nil {
		t.Fatalf("thread/start error=%v", err)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(startResult, &started); err != nil {
		t.Fatal(err)
	}
	readResult, err := second.rpc(ctx, "thread/read", map[string]string{"threadId": started.Thread.ID})
	if err != nil {
		t.Fatalf("thread/read error=%v", err)
	}
	var read struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(readResult, &read); err != nil {
		t.Fatal(err)
	}
	if read.Thread.ID != "thread-shared" {
		t.Fatalf("shared thread id=%q, want thread-shared", read.Thread.ID)
	}
	if got := server.connectionCount(); got != 2 {
		t.Fatalf("host connection count=%d, want 2", got)
	}
	if first.runtimePID() != 0 || second.runtimePID() != 0 {
		t.Fatal("clients attached to an existing host must not claim process ownership")
	}
}

func TestACPAgentConcurrentClientsStartOneCodexHost(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "weclaw-codex-race-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "app-server.sock")
	countPath := filepath.Join(dir, "starts.log")
	commandPath := filepath.Join(dir, "codex")
	script := `#!/bin/sh
socket=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--listen" ]; then
    shift
    socket="${1#unix://}"
  fi
  shift
done
WECLAW_TEST_CODEX_UNIX_HOST_SOCKET="$socket" exec "$WECLAW_TEST_CODEX_BINARY" -test.run='^TestHelperCodexUnixHost$'
`
	if err := os.WriteFile(commandPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	newClient := func(stateName string) *ACPAgent {
		a := NewACPAgent(ACPAgentConfig{
			Command:         commandPath,
			Args:            []string{"app-server"},
			AppServerSocket: socketPath,
			StateFile:       filepath.Join(dir, stateName+".json"),
			Env: map[string]string{
				"WECLAW_TEST_CODEX_BINARY": os.Args[0],
				testCodexUnixHostCountEnv:  countPath,
			},
		})
		a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
		return a
	}
	first := newClient("first")
	second := newClient("second")
	t.Cleanup(first.Stop)
	t.Cleanup(second.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errs := make(chan error, 2)
	go func() { errs <- first.Start(ctx) }()
	go func() { errs <- second.Start(ctx) }()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Start() error=%v", err)
		}
	}

	data, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if starts := len(strings.Fields(string(data))); starts != 1 {
		t.Fatalf("host starts=%d, want 1; log=%q", starts, data)
	}
	owned := 0
	if first.runtimePID() != 0 {
		owned++
	}
	if second.runtimePID() != 0 {
		owned++
	}
	if owned != 1 {
		t.Fatalf("clients owning host=%d, want exactly 1", owned)
	}
	if status := first.InspectCodexHost(context.Background()); !status.Managed || !status.Running || status.PID == 0 {
		t.Fatalf("first host status=%#v", status)
	}
	if status := second.InspectCodexHost(context.Background()); !status.Managed || !status.Running || status.PID == 0 {
		t.Fatalf("second host status=%#v", status)
	}
}

func TestACPAgentRejectsNonSocketCodexHostPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(path, []byte("do not replace"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command:         "codex",
		Args:            []string{"app-server"},
		AppServerSocket: path,
		StateFile:       filepath.Join(dir, "state.json"),
	})

	err := a.Start(context.Background())
	if err == nil {
		t.Fatal("Start() error=nil, want non-socket rejection")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil || string(data) != "do not replace" {
		t.Fatalf("non-socket path was modified: data=%q err=%v", data, readErr)
	}
}

func TestACPAgentAcceptsCodexManagedSocketSymlink(t *testing.T) {
	tempRoot, err := os.MkdirTemp("/tmp", "cw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	if err := os.Chmod(tempRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(tempRoot, "codex-daemon-"+strconv.Itoa(os.Geteuid()))
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDir, "weclaw-test-"+strconv.Itoa(os.Getpid()))
	listener, err := net.Listen("unix", target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}

	endpoint := filepath.Join(t.TempDir(), "app-server.sock")
	if err := os.Chmod(filepath.Dir(endpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, endpoint); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	allowedUIDs := map[uint32]struct{}{uint32(os.Geteuid()): {}}
	if err := validateExistingCodexHostSocketWithTempRoot(endpoint, allowedUIDs, resolvedRoot); err != nil {
		t.Fatalf("validateExistingCodexHostSocket() error=%v, want protected Codex socket symlink accepted", err)
	}
}

func TestACPAgentAcceptsStaleCodexManagedSocketSymlinkForStartup(t *testing.T) {
	tempRoot, err := os.MkdirTemp("/tmp", "cw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	if err := os.Chmod(tempRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(tempRoot, "codex-daemon-"+strconv.Itoa(os.Geteuid()))
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDir, "stale-"+strconv.Itoa(os.Getpid()))
	endpoint := filepath.Join(t.TempDir(), "app-server.sock")
	if err := os.Chmod(filepath.Dir(endpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, endpoint); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	allowedUIDs := map[uint32]struct{}{uint32(os.Geteuid()): {}}
	if err := validateExistingCodexHostSocketForStartupWithTempRoot(endpoint, allowedUIDs, resolvedRoot); err != nil {
		t.Fatalf("startup validation error=%v, want safe stale symlink accepted for cleanup", err)
	}
}

func TestACPAgentRejectsStaleCodexManagedSocketSymlinkForForeignUID(t *testing.T) {
	tempRoot, err := os.MkdirTemp("/tmp", "cw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	if err := os.Chmod(tempRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	foreignUID := uint32(0)
	if currentUID := uint32(os.Geteuid()); currentUID == 0 {
		foreignUID = 1
	}
	target := filepath.Join(tempRoot, "codex-daemon-"+strconv.FormatUint(uint64(foreignUID), 10), "stale")
	endpoint := filepath.Join(t.TempDir(), "app-server.sock")
	if err := os.Chmod(filepath.Dir(endpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, endpoint); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	allowedUIDs := map[uint32]struct{}{uint32(os.Geteuid()): {}}
	if err := validateExistingCodexHostSocketForStartupWithTempRoot(endpoint, allowedUIDs, resolvedRoot); err == nil {
		t.Fatal("startup validation error=nil, want foreign UID stale symlink rejection")
	}
}

func TestACPAgentRejectsSymlinkCodexHostParent(t *testing.T) {
	realParent := t.TempDir()
	linkRoot := t.TempDir()
	linkedParent := filepath.Join(linkRoot, "runtime")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	err := a.prepareCodexHostSocket(filepath.Join(linkedParent, "codex.sock"))
	if err == nil || !strings.Contains(err.Error(), "real directory") {
		t.Fatalf("prepareCodexHostSocket() error=%v, want symlink parent rejection", err)
	}
}

func TestACPAgentRejectsInsecureCodexHostDirectory(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	err := a.prepareCodexHostSocket(filepath.Join(parent, "codex.sock"))
	if err == nil || !strings.Contains(err.Error(), "group or others") {
		t.Fatalf("prepareCodexHostSocket() error=%v, want directory permission rejection", err)
	}
}

func TestCodexHostStartupLockSerializesClients(t *testing.T) {
	parent := t.TempDir()
	socketPath := filepath.Join(parent, "codex.sock")
	firstAgent := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	secondAgent := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})

	first, err := firstAgent.acquireCodexHostStartupLock(context.Background(), socketPath)
	if err != nil {
		t.Fatalf("first startup lock error=%v", err)
	}
	defer releaseCodexHostStartupLock(first)

	secondAcquired := make(chan *os.File, 1)
	secondErr := make(chan error, 1)
	secondContended := make(chan struct{}, 1)
	secondAgent.codexHostLockContendedCall = func() {
		select {
		case secondContended <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		lockFile, err := secondAgent.acquireCodexHostStartupLock(ctx, socketPath)
		if err != nil {
			secondErr <- err
			return
		}
		secondAcquired <- lockFile
	}()

	select {
	case <-secondContended:
	case err := <-secondErr:
		t.Fatalf("second startup lock failed before contention: %v", err)
	case <-ctx.Done():
		t.Fatal("second client did not contend on the held startup lock")
	}
	select {
	case lockFile := <-secondAcquired:
		releaseCodexHostStartupLock(lockFile)
		t.Fatal("second client acquired startup lock before first released it")
	case err := <-secondErr:
		t.Fatalf("second startup lock failed early: %v", err)
	default:
	}

	releaseCodexHostStartupLock(first)
	first = nil
	select {
	case lockFile := <-secondAcquired:
		releaseCodexHostStartupLock(lockFile)
	case err := <-secondErr:
		t.Fatalf("second startup lock error=%v", err)
	case <-ctx.Done():
		t.Fatal("second client did not acquire startup lock after release")
	}
}

func TestCodexHostStartupLockRejectsSymlink(t *testing.T) {
	parent := t.TempDir()
	socketPath := filepath.Join(parent, "codex.sock")
	target := filepath.Join(parent, "target")
	if err := os.WriteFile(target, []byte("do not lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, socketPath+".lock"); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})

	lockFile, err := a.acquireCodexHostStartupLock(context.Background(), socketPath)
	releaseCodexHostStartupLock(lockFile)
	if err == nil {
		t.Fatal("startup lock error=nil, want symlink rejection")
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "do not lock" {
		t.Fatalf("symlink target changed: data=%q err=%v", data, readErr)
	}
}

func TestHelperCodexUnixHost(t *testing.T) {
	socketPath := os.Getenv(testCodexUnixHostSocketEnv)
	if socketPath == "" {
		return
	}
	countPath := os.Getenv(testCodexUnixHostCountEnv)
	countFile, err := os.OpenFile(countPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := countFile.WriteString("start\n"); err != nil {
		_ = countFile.Close()
		t.Fatal(err)
	}
	if err := countFile.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := newFakeCodexHost(listener)
	server.start(t)
	select {}
}

type fakeCodexHost struct {
	listener net.Listener
	mu       sync.Mutex
	accepted int
	threads  map[string]bool
}

func newFakeCodexHost(listener net.Listener) *fakeCodexHost {
	return &fakeCodexHost{listener: listener, threads: make(map[string]bool)}
}

func (s *fakeCodexHost) start(t *testing.T) {
	t.Helper()
	server := &http.Server{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.accepted++
			s.mu.Unlock()
			s.serve(conn)
		}),
	}
	go func() {
		_ = server.Serve(s.listener)
	}()
}

func (s *fakeCodexHost) connectionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

func (s *fakeCodexHost) serve(conn *websocket.Conn) {
	defer conn.Close()
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var req struct {
			ID     *int64          `json:"id,omitempty"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		if json.Unmarshal(payload, &req) != nil || req.ID == nil {
			continue
		}
		result := map[string]interface{}{}
		switch req.Method {
		case "initialize":
			result = map[string]interface{}{"serverInfo": map[string]string{"name": "fake-codex-host"}}
		case "thread/start":
			s.mu.Lock()
			s.threads["thread-shared"] = true
			s.mu.Unlock()
			result = map[string]interface{}{"thread": map[string]string{"id": "thread-shared"}}
		case "thread/loaded/list":
			s.mu.Lock()
			ids := make([]string, 0, len(s.threads))
			for id := range s.threads {
				ids = append(ids, id)
			}
			s.mu.Unlock()
			result = map[string]interface{}{"data": ids, "nextCursor": nil}
		case "thread/read":
			var params struct {
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(req.Params, &params)
			s.mu.Lock()
			exists := s.threads[params.ThreadID]
			s.mu.Unlock()
			if exists {
				result = map[string]interface{}{"thread": map[string]string{"id": params.ThreadID}}
			}
		}
		_ = conn.WriteJSON(map[string]interface{}{"id": *req.ID, "result": result})
	}
}

func TestFinishReadLoopClosesWebSocketTransportOnOversizedFrame(t *testing.T) {
	serverConnReady := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConnReady <- conn
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	clientConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	serverConn := <-serverConnReady
	defer serverConn.Close()

	transport := newCodexWebSocketTransport(clientConn)
	// 发送超过 acpScannerMaxTokenSize 的超长单行，触发 ErrACPFrameTooLarge 并验证 transport 被关闭。
	if err := serverConn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 1024))); err != nil {
		t.Fatal(err)
	}

	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}, StateFile: filepath.Join(t.TempDir(), "s.json")})
	scanner := bufio.NewScanner(transport)
	scanner.Buffer(make([]byte, 0, 64), 128)
	waiter := a.pending.register(1)
	a.mu.Lock()
	a.stdin = transport
	a.scanner = scanner
	a.wireEpoch = 1
	a.started = true
	a.mu.Unlock()

	for scanner.Scan() {
	}
	a.finishReadLoop(scanner, 1, nil)

	if !transport.closed.Load() {
		t.Fatal("finishReadLoop did not close oversized WebSocket transport")
	}
	if resp := <-waiter; resp == nil || !errors.Is(resp.Cause, ErrACPFrameTooLarge) {
		t.Fatalf("waiter resp=%#v, want Cause ErrACPFrameTooLarge", resp)
	}
}

func TestStopCancelsAndDrainsInFlightStart(t *testing.T) {
	home := newShortCodexHome(t)
	managedCodex := codexDaemonManagedBinaryPath(home)
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, CodexHostMode: codexHostModeDaemon,
		Env: map[string]string{"CODEX_HOME": home}, StateFile: filepath.Join(t.TempDir(), "s.json"),
	})
	startEntered := make(chan struct{})
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
	a.codexDaemonLifecycleCall = func(ctx context.Context, _ string) (codexDaemonLifecycleOutput, error) {
		close(startEntered)
		<-ctx.Done()
		return codexDaemonLifecycleOutput{}, ctx.Err()
	}

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- a.Start(context.Background())
	}()
	select {
	case <-startEntered:
	case <-time.After(time.Second):
		t.Fatal("Start did not enter lifecycle")
	}

	stopDone := make(chan struct{})
	go func() {
		a.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not cancel and drain in-flight Start")
	}
	select {
	case err := <-startErrCh:
		if err == nil {
			t.Fatal("Start succeeded despite concurrent Stop")
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not return after Stop")
	}
	a.mu.Lock()
	started := a.started
	a.mu.Unlock()
	if started {
		t.Fatal("ACPAgent remained started after Stop during Start")
	}
}
