package agent

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const (
	maxInlineImageBytes      int64 = 8 * 1024 * 1024
	maxInlineImageTotalBytes int64 = 24 * 1024 * 1024
)

var errInlineImageTooLarge = errors.New("inline image exceeds size limit")

var allowedInlineImageMIME = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
}

// readInlineImageFile 在编码前核验普通文件、非符号链接、限额与实际 MIME。
func readInlineImageFile(path string, maxBytes int64) ([]byte, string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, "", fmt.Errorf("image path is empty")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "", fmt.Errorf("inspect image: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("image is not a regular file")
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, "", fmt.Errorf("%w: %d > %d bytes", errInlineImageTooLarge, info.Size(), maxBytes)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("open image: %w", err)
	}
	defer file.Close()
	limit := maxBytes
	if limit <= 0 {
		limit = maxInlineImageBytes
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, "", fmt.Errorf("read image: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("%w: %d > %d bytes", errInlineImageTooLarge, len(data), limit)
	}
	mimeType := inlineImageMIMEType(data)
	if !allowedInlineImageMIME[mimeType] {
		return nil, "", fmt.Errorf("unsupported image MIME type %q", mimeType)
	}
	return data, mimeType, nil
}

func inlineImageMIMEType(data []byte) string {
	detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(data)))
	if index := strings.IndexByte(detected, ';'); index >= 0 {
		detected = strings.TrimSpace(detected[:index])
	}
	return detected
}
