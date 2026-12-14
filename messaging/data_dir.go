package messaging

import (
	"os"
	"path/filepath"

	"github.com/TingRuDeng/weclaw/config"
)

func defaultDataDir() string {
	dir, err := config.DataDir()
	if err != nil || dir == "" {
		return filepath.Join(os.TempDir(), "weclaw")
	}
	return dir
}
