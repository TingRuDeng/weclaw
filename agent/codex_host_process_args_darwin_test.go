//go:build darwin

package agent

import (
	"encoding/binary"
	"errors"
	"reflect"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseDarwinCodexHostArgsPreservesArgumentBoundaries(t *testing.T) {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, 3)
	data = append(data,
		[]byte("/opt/codex\x00\x00/opt/codex\x00-C\x00/tmp/path with spaces\x00TOKEN=secret\x00")...,
	)

	executable, got, _, err := parseDarwinProcessDetails(data)
	if err != nil {
		t.Fatal(err)
	}
	if executable != "/opt/codex" {
		t.Fatalf("executable=%q, want kernel executable path", executable)
	}
	want := []string{"/opt/codex", "-C", "/tmp/path with spaces"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args=%#v, want %#v", got, want)
	}
}

func TestParseDarwinCodexHostArgsRejectsTruncatedArgv(t *testing.T) {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, 2)
	data = append(data, []byte("/opt/codex\x00\x00/opt/codex\x00")...)

	if _, err := parseDarwinCodexHostArgs(data); err == nil {
		t.Fatal("truncated argv must fail closed")
	}
}

func TestParseDarwinProcessEnvironmentValueReturnsOnlyRequestedVariable(t *testing.T) {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, 1)
	data = append(data, []byte(
		"/Applications/Codex.app/Contents/MacOS/ChatGPT\x00\x00"+
			"/Applications/Codex.app/Contents/MacOS/ChatGPT\x00"+
			"TOKEN=secret\x00CODEX_APP_SERVER_USE_LOCAL_DAEMON=1\x00\x00",
	)...)

	got, present, err := parseDarwinProcessEnvironmentValue(data, codexAppUseLocalDaemonEnv)
	if err != nil {
		t.Fatal(err)
	}
	if !present || got != "1" {
		t.Fatalf("value=%q present=%v, want 1", got, present)
	}
}

func darwinTestKinfoProc(stat int8, flag int32) *unix.KinfoProc {
	kinfo := &unix.KinfoProc{}
	kinfo.Proc.P_stat = stat
	kinfo.Proc.P_flag = flag
	return kinfo
}

func TestReadDarwinCodexHostProcessArgsTreatsZombieEINVALAsGone(t *testing.T) {
	_, _, err := readDarwinCodexHostProcessArgsWith(
		42829,
		func(int) ([]byte, error) { return nil, unix.EINVAL },
		func(int) (*unix.KinfoProc, error) {
			return darwinTestKinfoProc(darwinProcStatZombie, 0), nil
		},
		func(int) error {
			t.Fatal("zombie state must not require liveness probe")
			return nil
		},
	)
	if !errors.Is(err, syscall.ESRCH) || !codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want ESRCH classified as gone", err)
	}
}

func TestReadDarwinCodexHostProcessArgsTreatsExitingEINVALAsGone(t *testing.T) {
	_, _, err := readDarwinCodexHostProcessArgsWith(
		42829,
		func(int) ([]byte, error) { return nil, unix.EINVAL },
		func(int) (*unix.KinfoProc, error) {
			return darwinTestKinfoProc(2, darwinProcFlagExiting), nil
		},
		func(int) error {
			t.Fatal("exiting state must not require liveness probe")
			return nil
		},
	)
	if !errors.Is(err, syscall.ESRCH) || !codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want ESRCH classified as gone", err)
	}
}

func TestReadDarwinCodexHostProcessArgsTreatsMissingKinfoAsGone(t *testing.T) {
	tests := []struct {
		name       string
		kinfoErr   error
		probeErr   error
		probeCalls int
	}{
		{name: "ESRCH", kinfoErr: unix.ESRCH, probeCalls: 0},
		{name: "ENOENT", kinfoErr: unix.ENOENT, probeCalls: 0},
		{name: "probe ESRCH", kinfoErr: unix.EPERM, probeErr: syscall.ESRCH, probeCalls: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			probeCalls := 0
			_, _, err := readDarwinCodexHostProcessArgsWith(
				42829,
				func(int) ([]byte, error) { return nil, unix.EINVAL },
				func(int) (*unix.KinfoProc, error) { return nil, test.kinfoErr },
				func(int) error {
					probeCalls++
					return test.probeErr
				},
			)
			if !errors.Is(err, syscall.ESRCH) || !codexHostProcessArgsGone(err) {
				t.Fatalf("err=%v, want ESRCH classified as gone", err)
			}
			if probeCalls != test.probeCalls {
				t.Fatalf("probeCalls=%d, want %d", probeCalls, test.probeCalls)
			}
		})
	}
}

func TestReadDarwinCodexHostProcessArgsKeepsEINVALForRunningProcess(t *testing.T) {
	_, _, err := readDarwinCodexHostProcessArgsWith(
		42829,
		func(int) ([]byte, error) { return nil, unix.EINVAL },
		func(int) (*unix.KinfoProc, error) {
			return darwinTestKinfoProc(2, 0), nil
		},
		func(int) error { return nil },
	)
	if !errors.Is(err, unix.EINVAL) || codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want original EINVAL kept fail-closed", err)
	}
}

func TestReadDarwinCodexHostProcessArgsKeepsEINVALWhenKinfoAndProbeUnknown(t *testing.T) {
	_, _, err := readDarwinCodexHostProcessArgsWith(
		42829,
		func(int) ([]byte, error) { return nil, unix.EINVAL },
		func(int) (*unix.KinfoProc, error) { return nil, unix.EPERM },
		func(int) error { return syscall.EPERM },
	)
	if !errors.Is(err, unix.EINVAL) || codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want original EINVAL kept fail-closed", err)
	}
}

func TestReadDarwinCodexHostProcessArgsDoesNotDowngradeOtherErrors(t *testing.T) {
	extraCalls := 0
	_, _, err := readDarwinCodexHostProcessArgsWith(
		42829,
		func(int) ([]byte, error) { return nil, unix.EPERM },
		func(int) (*unix.KinfoProc, error) {
			extraCalls++
			return darwinTestKinfoProc(darwinProcStatZombie, 0), nil
		},
		func(int) error {
			extraCalls++
			return nil
		},
	)
	if !errors.Is(err, unix.EPERM) || codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want original EPERM kept fail-closed", err)
	}
	if extraCalls != 0 {
		t.Fatalf("extraCalls=%d, want no fallback verification for non-EINVAL", extraCalls)
	}
}

func TestReadDarwinCodexHostProcessArgsDoesNotTreatInvalidPIDAsGone(t *testing.T) {
	extraCalls := 0
	_, _, err := readDarwinCodexHostProcessArgsWith(
		0,
		func(int) ([]byte, error) { return nil, unix.EINVAL },
		func(int) (*unix.KinfoProc, error) {
			extraCalls++
			return darwinTestKinfoProc(darwinProcStatZombie, 0), nil
		},
		func(int) error {
			extraCalls++
			return syscall.ESRCH
		},
	)
	if !errors.Is(err, unix.EINVAL) || codexHostProcessArgsGone(err) {
		t.Fatalf("err=%v, want original EINVAL kept fail-closed for invalid PID", err)
	}
	if extraCalls != 0 {
		t.Fatalf("extraCalls=%d, want no verification for invalid PID", extraCalls)
	}
}
