package cmd

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const maxUpdateDownloadBytes = 128 * 1024 * 1024
const maxSymlinkDepth = 40

var updateHTTPClient = &http.Client{Timeout: updateAssetHTTPTimeout}

func downloadFile(url string) (string, error) {
	return downloadFileWithAccept(url, "")
}

func downloadFileWithAccept(url string, accept string) (string, error) {
	req, err := newGitHubRequest(http.MethodGet, url)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(accept) != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", releaseUnavailable(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("HTTP %d", resp.StatusCode)
		if resp.StatusCode >= http.StatusInternalServerError {
			return "", releaseUnavailable(err)
		}
		return "", err
	}
	if resp.ContentLength > maxUpdateDownloadBytes {
		return "", fmt.Errorf("download is too large: %d > %d", resp.ContentLength, maxUpdateDownloadBytes)
	}

	tmp, err := os.CreateTemp("", "weclaw-update-*")
	if err != nil {
		return "", err
	}

	written, err := io.Copy(tmp, io.LimitReader(resp.Body, maxUpdateDownloadBytes+1))
	if err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if written > maxUpdateDownloadBytes {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("download exceeds %d bytes", maxUpdateDownloadBytes)
	}
	tmp.Close()

	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}

	return tmp.Name(), nil
}

func decompressGiteeReleaseAsset(archivePath string) (string, error) {
	archive, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	reader, err := gzip.NewReader(archive)
	if err != nil {
		return "", fmt.Errorf("打开 Gitee gzip 资产失败: %w", err)
	}
	defer reader.Close()

	tmp, err := os.CreateTemp("", "weclaw-update-unpacked-*")
	if err != nil {
		return "", err
	}
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmp.Name())
		}
	}()
	written, err := io.Copy(tmp, io.LimitReader(reader, maxUpdateDownloadBytes+1))
	if err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("解压 Gitee 资产失败: %w", err)
	}
	if written > maxUpdateDownloadBytes {
		_ = tmp.Close()
		return "", fmt.Errorf("解压后的 Gitee 资产超过 %d 字节", maxUpdateDownloadBytes)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return "", err
	}
	remove = false
	return tmp.Name(), nil
}

// validateUpdateTargetMatchesRuntime 避免更新路径和正在运行的服务路径错位。
func validateUpdateTargetMatchesRuntime(exePath string) error {
	state, err := readRuntimeState()
	if err != nil || !processExists(state.PID) || strings.TrimSpace(state.Exe) == "" {
		return nil
	}
	runningPath := state.Exe
	if resolved, err := resolveSymlink(runningPath); err == nil {
		runningPath = resolved
	}
	if runningPath == exePath {
		return nil
	}
	return fmt.Errorf("running weclaw uses %s, but update target is %s; please run update from the same installation path", runningPath, exePath)
}

// replaceBinary 先尝试同目录原子替换；只有权限不足才回退 sudo，
// 源文件缺失、磁盘错误等失败直接返回，避免不必要地提权。
func replaceBinary(src, dst string) error {
	err := replaceBinaryStage(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrPermission) {
		return err
	}

	fmt.Printf("Installing to %s (requires sudo)...\n", dst)
	return sudoStageAndReplaceBinary(src, dst)
}

// replaceBinaryStage 是测试可注入的同目录原子替换入口。
var replaceBinaryStage = stageAndReplaceBinary

func installBinaryWithRollback(src string, dst string) (updateTransaction, error) {
	backupPath, err := backupUpdateBinary(dst)
	if err != nil {
		return updateTransaction{}, fmt.Errorf("backup current binary: %w", err)
	}
	cleanupBackup := func() {
		if backupPath == "" {
			return
		}
		path := backupPath
		backupPath = ""
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("[update] failed to remove binary backup %s: %v", path, err)
		}
	}
	if err := replaceBinary(src, dst); err != nil {
		cleanupBackup()
		return updateTransaction{}, err
	}
	clearUpdateExtendedAttributes(dst)
	return updateTransaction{
		commit: cleanupBackup,
		rollback: func() error {
			if backupPath == "" {
				return nil
			}
			if err := replaceBinary(backupPath, dst); err != nil {
				return fmt.Errorf("restore previous binary from %q: %w", backupPath, err)
			}
			clearUpdateExtendedAttributes(dst)
			cleanupBackup()
			return nil
		},
	}, nil
}

func backupUpdateBinary(path string) (string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer source.Close()
	backup, err := os.CreateTemp("", "weclaw-update-backup-*")
	if err != nil {
		return "", err
	}
	backupPath := backup.Name()
	removeBackup := true
	defer func() {
		if removeBackup {
			_ = os.Remove(backupPath)
		}
	}()
	if _, err := io.Copy(backup, source); err != nil {
		_ = backup.Close()
		return "", err
	}
	if err := backup.Sync(); err != nil {
		_ = backup.Close()
		return "", err
	}
	if err := backup.Close(); err != nil {
		return "", err
	}
	removeBackup = false
	return backupPath, nil
}

func clearUpdateExtendedAttributes(path string) {
	if runtime.GOOS != "darwin" {
		return
	}
	_ = exec.Command("xattr", "-d", "com.apple.quarantine", path).Run()
	_ = exec.Command("xattr", "-d", "com.apple.provenance", path).Run()
}

func stageAndReplaceBinary(src string, dst string) error {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	stage, err := os.CreateTemp(filepath.Dir(dst), ".weclaw-update-*")
	if err != nil {
		return err
	}
	stagePath := stage.Name()
	defer os.Remove(stagePath)
	if err := copyUpdateBinary(stage, source); err != nil {
		return err
	}
	return os.Rename(stagePath, dst)
}

func copyUpdateBinary(stage *os.File, source io.Reader) error {
	if err := stage.Chmod(0o755); err != nil {
		stage.Close()
		return err
	}
	if _, err := io.Copy(stage, source); err != nil {
		stage.Close()
		return err
	}
	if err := stage.Sync(); err != nil {
		stage.Close()
		return err
	}
	return stage.Close()
}

// sudoMktemp 与 sudoRun 是测试可注入的 sudo 执行入口。
var (
	sudoMktemp = func(template string) (string, error) {
		cmd := exec.Command("sudo", "mktemp", "--", template)
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
		output, err := cmd.Output()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(output)), nil
	}
	sudoRun = func(args ...string) error {
		cmd := exec.Command("sudo", args...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
)

// validSudoStagePath 校验 sudo mktemp 结果位于目标目录、basename 匹配本次模板
// 且不等于目标文件，防止越界写入。
func validSudoStagePath(stage string, targetDir string, dst string) bool {
	if stage == "" || !filepath.IsAbs(stage) {
		return false
	}
	if filepath.Clean(stage) != stage || filepath.Clean(filepath.Dir(stage)) != filepath.Clean(targetDir) {
		return false
	}
	if filepath.Clean(stage) == filepath.Clean(dst) {
		return false
	}
	base := filepath.Base(stage)
	const prefix = ".weclaw-update-"
	return strings.HasPrefix(base, prefix) && len(base) > len(prefix) &&
		!strings.ContainsAny(base, `/\`) && !strings.Contains(base, "..")
}

// sudoStageAndReplaceBinary 在目标目录用 sudo mktemp 生成不可预测的临时文件，
// 所有文件参数都用 -- 分隔；只有创建成功且尚未 mv 时才清理一次临时文件。
func sudoStageAndReplaceBinary(src string, dst string) error {
	targetDir := filepath.Dir(dst)
	template := filepath.Join(targetDir, ".weclaw-update-XXXXXXXX")
	stage, err := sudoMktemp(template)
	if err != nil {
		return fmt.Errorf("创建 sudo 临时文件失败: %w", err)
	}
	if !validSudoStagePath(stage, targetDir, dst) {
		return fmt.Errorf("sudo mktemp 返回无效临时路径 %q", stage)
	}
	// stageCreated 只在 mktemp 成功并校验目标目录后置位；moved 成功后不再清理。
	stageCreated := true
	moved := false
	defer func() {
		if stageCreated && !moved {
			_ = sudoRun("rm", "-f", "--", stage)
		}
	}()
	for _, args := range [][]string{
		{"cp", "--", src, stage},
		{"chmod", "--", "755", stage},
		{"mv", "--", stage, dst},
	} {
		if err := sudoRun(args...); err != nil {
			return err
		}
		if args[0] == "mv" {
			moved = true
		}
	}
	return nil
}

func resolveSymlink(path string) (string, error) {
	seen := make(map[string]struct{}, maxSymlinkDepth)
	for depth := 0; depth < maxSymlinkDepth; depth++ {
		if _, ok := seen[path]; ok {
			return "", fmt.Errorf("resolve symlink %s: cycle detected", path)
		}
		seen[path] = struct{}{}
		target, err := os.Readlink(path)
		if err != nil {
			if isReadlinkNonSymlink(err) {
				return path, nil
			}
			return "", err
		}
		if !strings.HasPrefix(target, "/") {
			target = filepath.Join(filepath.Dir(path), target)
		}
		target = filepath.Clean(target)
		path = target
	}
	return "", fmt.Errorf("resolve symlink %s: exceeded max depth %d", path, maxSymlinkDepth)
}

func isReadlinkNonSymlink(err error) bool {
	pathErr, ok := err.(*os.PathError)
	if !ok || pathErr.Err == nil {
		return false
	}
	detail := strings.ToLower(pathErr.Err.Error())
	return strings.Contains(detail, "invalid argument") || strings.Contains(detail, "not a symbolic link")
}
