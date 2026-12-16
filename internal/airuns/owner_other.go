//go:build !unix

package airuns

import (
	"errors"
	"os"
)

func validateCurrentOwner(info os.FileInfo) error {
	if info == nil {
		return errors.New("owner metadata unavailable")
	}
	return nil
}

func processAlive(pid int) bool {
	return pid > 0
}
