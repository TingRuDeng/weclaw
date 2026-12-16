//go:build unix

package airuns

import (
	"errors"
	"os"
	"syscall"
)

func validateCurrentOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("owner metadata unavailable")
	}
	if int(stat.Uid) != os.Geteuid() {
		return errors.New("owner mismatch")
	}
	return nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}
