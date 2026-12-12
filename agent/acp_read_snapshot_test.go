package agent

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestACPReadLoopSnapshotSurvivesFastRestart(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "fake-agent"})
	reader, writer := io.Pipe()
	oldScanner := newACPScanner(reader)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldDone := make(chan error, 1)
	a.mu.Lock()
	a.scanner = oldScanner
	a.cmd = cmd
	a.acpProcessDone = oldDone
	a.wireEpoch = 1
	a.started = true
	a.mu.Unlock()

	loopDone := make(chan struct{})
	go func() {
		a.readLoop(oldScanner, cmd, oldDone, 1)
		close(loopDone)
	}()

	// 模拟 Stop 后立即重启：新连接已安装并被递增 epoch 接管。
	newScanner := bufio.NewScanner(strings.NewReader(""))
	a.mu.Lock()
	a.scanner = newScanner
	a.wireEpoch = 2
	a.started = true
	a.mu.Unlock()
	_ = writer.Close()

	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("旧 read loop 未退出")
	}
	a.mu.Lock()
	gotScanner, gotEpoch, gotStarted := a.scanner, a.wireEpoch, a.started
	a.mu.Unlock()
	if gotScanner != newScanner || gotEpoch != 2 || !gotStarted {
		t.Fatalf("旧 loop 清空了新 runtime: scanner=%p epoch=%d started=%t", gotScanner, gotEpoch, gotStarted)
	}
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("旧进程未被回收")
	}
	select {
	case <-oldDone:
	default:
		t.Fatal("旧 processDone 未关闭")
	}
	// -race 下子进程启动可能超过 reapACPProcess 的收敛窗口而被信号终止，
	// 这里只要求 Wait 已完成回收，不限定退出方式。
	if cmd.ProcessState == nil {
		t.Fatal("process state=nil, want reaped process")
	}
}

type trackingReadWriteCloser struct {
	closed bool
}

func (c *trackingReadWriteCloser) Read([]byte) (int, error)    { return 0, io.EOF }
func (c *trackingReadWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (c *trackingReadWriteCloser) Close() error                { c.closed = true; return nil }

func TestStaleACPWebSocketReadLoopDoesNotClearNewConnection(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "fake-agent"})
	oldScanner := bufio.NewScanner(strings.NewReader(""))
	newScanner := bufio.NewScanner(strings.NewReader(""))
	transport := &trackingReadWriteCloser{}
	a.mu.Lock()
	a.scanner = newScanner
	a.stdin = transport
	a.wireEpoch = 2
	a.started = true
	a.mu.Unlock()

	a.readLoop(oldScanner, nil, nil, 1)

	a.mu.Lock()
	gotScanner, gotStdin, gotEpoch, gotStarted := a.scanner, a.stdin, a.wireEpoch, a.started
	a.mu.Unlock()
	if gotScanner != newScanner || gotStdin != transport || gotEpoch != 2 || !gotStarted {
		t.Fatalf("旧 WebSocket loop 破坏了新连接: scanner=%p stdin=%v epoch=%d started=%t",
			gotScanner, gotStdin, gotEpoch, gotStarted)
	}
	if transport.closed {
		t.Fatal("旧 loop 关闭了新连接的 transport")
	}
}

func TestACPFailStartupRemovesResourcesBeforeStaleReadLoopEnds(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "fake-agent"})
	reader, writer := io.Pipe()
	oldScanner := newACPScanner(reader)
	oldDone := make(chan error, 1)
	a.mu.Lock()
	a.scanner = oldScanner
	a.wireEpoch = 1
	a.started = true
	a.acpProcessDone = oldDone
	a.mu.Unlock()
	pendingCh := a.pending.register(11)

	loopDone := make(chan struct{})
	go func() {
		a.readLoop(oldScanner, nil, oldDone, 1)
		close(loopDone)
	}()

	if err := a.failACPStartup(123, errors.New("startup failed")); err == nil {
		t.Fatal("failACPStartup returned nil")
	}
	a.mu.Lock()
	removed := a.scanner == nil && !a.started
	epoch := a.wireEpoch
	a.mu.Unlock()
	if !removed || epoch != 2 {
		t.Fatalf("startup failure did not detach resources first: removed=%t epoch=%d", removed, epoch)
	}
	select {
	case response := <-pendingCh:
		if response == nil || response.Error == nil {
			t.Fatalf("pending response=%#v, want startup failure", response)
		}
	default:
		t.Fatal("pending RPC was not woken after startup failure")
	}
	if a.pending.contains(11) {
		t.Fatal("pending RPC still registered after startup failure")
	}

	_ = writer.Close()
	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("旧 read loop 未退出")
	}
	select {
	case response := <-pendingCh:
		t.Fatalf("旧 loop 重复唤醒了 pending RPC: %#v", response)
	default:
	}
}
