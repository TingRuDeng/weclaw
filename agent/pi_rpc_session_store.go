package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// ResolvePiSessionRoot 按配置、环境变量和 Pi 默认目录解析会话根目录。
func ResolvePiSessionRoot(configured string) (string, error) {
	if dir := strings.TrimSpace(configured); dir != "" {
		return filepath.Abs(dir)
	}
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); dir != "" {
		return filepath.Abs(dir)
	}
	if dir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); dir != "" {
		return filepath.Abs(filepath.Join(dir, "sessions"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("解析 Pi 会话根目录: %w", err)
	}
	return filepath.Join(home, ".pi", "agent", "sessions"), nil
}

// PiRPCSessionDirName 返回 Pi 为某个工作区创建的会话子目录名。
// Pi 去掉开头分隔符，并把 /、\、: 都替换为 -。
func PiRPCSessionDirName(workspaceRoot string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(workspaceRoot))
	if err != nil {
		return "", fmt.Errorf("解析 Pi 工作区: %w", err)
	}
	encoded := strings.TrimLeftFunc(filepath.Clean(abs), func(r rune) bool {
		return r == '/' || r == '\\'
	})
	encoded = strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(encoded)
	return "--" + encoded + "--", nil
}

// normalizePiRPCPath 统一绝对路径；路径存在时解析符号链接，供工作区比较使用。
func normalizePiRPCPath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("路径为空")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return abs, nil
}

// canonicalPiSessionPath 返回用于单写者登记的规范 sessionPath。
// 根目录和 sessionPath 都先按绝对路径归一；会话部分始终拼接在解析符号链接后的
// 根目录下，从而让后续逐级 Lstat 能识别链接逃逸。
func canonicalPiSessionPath(rootDir, sessionPath string) (string, error) {
	rootInput, err := filepath.Abs(strings.TrimSpace(rootDir))
	if err != nil {
		return "", err
	}
	rootInput = filepath.Clean(rootInput)
	root := rootInput
	if resolvedInput, resolveErr := filepath.EvalSymlinks(rootInput); resolveErr == nil {
		root = filepath.Clean(resolvedInput)
	}
	rawPath, err := filepath.Abs(strings.TrimSpace(sessionPath))
	if err != nil {
		return "", err
	}
	rawPath = filepath.Clean(rawPath)
	roots := []string{rootInput}
	if rootInput != root {
		roots = append(roots, root)
	}
	var rel string
	for _, candidateRoot := range roots {
		candidateRel, relErr := filepath.Rel(candidateRoot, rawPath)
		if relErr != nil || candidateRel == ".." ||
			strings.HasPrefix(candidateRel, ".."+string(filepath.Separator)) ||
			filepath.IsAbs(candidateRel) {
			continue
		}
		rel = candidateRel
		break
	}
	if rel == "" {
		// 已解析的 sessionPath 仍可能落在根目录内（例如调用方传入 TMPDIR 实路径）。
		if resolvedPath, resolveErr := filepath.EvalSymlinks(rawPath); resolveErr == nil {
			if candidateRel, relErr := filepath.Rel(root, resolvedPath); relErr == nil &&
				candidateRel != ".." &&
				!strings.HasPrefix(candidateRel, ".."+string(filepath.Separator)) &&
				!filepath.IsAbs(candidateRel) {
				rel = candidateRel
			}
		}
	}
	if rel == "" {
		return "", fmt.Errorf("Pi 会话路径 %q 不在允许根目录 %q 内", sessionPath, root)
	}
	return filepath.Join(root, rel), nil
}

// ValidatePiSessionPath 校验会话文件位于根目录内、无符号链接逃逸、后缀正确，
// 且首行 header 的类型与规范化 cwd 均匹配目标工作区。
func ValidatePiSessionPath(rootDir, workspaceRoot, sessionPath string) error {
	_, err := validatePiSessionPath(rootDir, workspaceRoot, sessionPath)
	return err
}

func validatePiSessionPath(rootDir, workspaceRoot, sessionPath string) (string, error) {
	rootPath, err := normalizePiRPCPath(rootDir)
	if err != nil {
		return "", fmt.Errorf("解析 Pi 会话根目录: %w", err)
	}
	workspace, err := normalizePiRPCPath(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("解析 Pi 工作区: %w", err)
	}
	path, err := canonicalPiSessionPath(rootDir, sessionPath)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(filepath.Ext(path), ".jsonl") {
		return "", fmt.Errorf("Pi 会话文件必须以 .jsonl 结尾: %s", path)
	}
	relative, err := filepath.Rel(rootPath, path)
	if err != nil {
		return "", err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("Pi 会话路径 %q 不在允许根目录 %q 内", sessionPath, rootPath)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", fmt.Errorf("打开 Pi 会话根目录: %w", err)
	}
	defer root.Close()
	file, err := openPiSessionFile(root, relative, path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	header, err := readPiSessionHeader(file)
	if err != nil {
		return "", err
	}
	if header.Type != "session" {
		return "", fmt.Errorf("Pi 会话首行 type=%q，要求 session", header.Type)
	}
	headerCwd, err := normalizePiRPCPath(header.Cwd)
	if err != nil {
		return "", fmt.Errorf("Pi 会话 header cwd 无效: %w", err)
	}
	if headerCwd != workspace {
		return "", fmt.Errorf("Pi 会话工作区 %q 与目标 %q 不匹配", headerCwd, workspace)
	}
	return path, nil
}

// piRPCSessionOpenHook 只供测试统计实际打开次数，生产为空。
var piRPCSessionOpenHook func(displayPath string)

// openPiSessionFile 通过根目录句柄逐级 Lstat 并打开同一相对路径，随后用
// os.SameFile 确认打开的文件与 Lstat 结果是同一 inode，避免 Lstat→Open TOCTOU。
func openPiSessionFile(root *os.Root, relative, displayPath string) (*os.File, error) {
	current := ""
	parts := strings.Split(relative, string(filepath.Separator))
	for index, part := range parts {
		if part == "" || index == len(parts)-1 {
			continue
		}
		if current == "" {
			current = part
		} else {
			current = filepath.Join(current, part)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("检查 Pi 会话路径 %q: %w", displayPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("Pi 会话路径包含符号链接: %s", displayPath)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("Pi 会话路径不是目录: %s", displayPath)
		}
	}
	lstatInfo, err := root.Lstat(relative)
	if err != nil {
		return nil, fmt.Errorf("读取 Pi 会话文件: %w", err)
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("Pi 会话路径包含符号链接: %s", displayPath)
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("Pi 会话不是普通文件: %s", displayPath)
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, fmt.Errorf("打开 Pi 会话: %w", err)
	}
	openedInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("检查 Pi 会话文件: %w", err)
	}
	if !openedInfo.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("Pi 会话不是普通文件: %s", displayPath)
	}
	if !os.SameFile(lstatInfo, openedInfo) {
		_ = file.Close()
		return nil, fmt.Errorf("Pi 会话文件在打开前发生变化: %s", displayPath)
	}
	if piRPCSessionOpenHook != nil {
		piRPCSessionOpenHook(displayPath)
	}
	return file, nil
}

type piRPCWireHeader struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Cwd  string `json:"cwd"`
}

// readPiSessionHeader 从已打开的文件读取首行；不按路径重新打开。
func readPiSessionHeader(file *os.File) (piRPCWireHeader, error) {
	var header piRPCWireHeader
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return header, fmt.Errorf("定位 Pi 会话首行: %w", err)
	}
	line, err := readPiRPCJSONLine(bufio.NewReaderSize(file, 64*1024))
	if err != nil {
		return header, fmt.Errorf("读取 Pi 会话首行: %w", err)
	}
	if err := json.Unmarshal(line, &header); err != nil {
		return header, fmt.Errorf("解析 Pi 会话首行: %w", err)
	}
	return header, nil
}

// readPiRPCJSONLine 严格按 LF 读取一条 JSONL 记录，并在累计超过单帧上限时
// 立即失败，避免 ReadBytes 无界增长。
func readPiRPCJSONLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > maxPiRPCFrameBytes {
			return nil, fmt.Errorf("JSONL 单帧超过 %d 字节", maxPiRPCFrameBytes)
		}
		line = append(line, fragment...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if len(line) == 0 {
				return nil, err
			}
			break
		}
		break
	}
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line, nil
}

// ListPiSessions 只读扫描目标工作区的 Pi 会话目录，按更新时间倒序返回合法文件。
// 每个文件只通过根目录句柄打开一次，header 与摘要均从同一 *os.File 读取。
func (a *PiRPCAgent) ListPiSessions(workspaceRoot string) ([]PiRPCSessionSummary, error) {
	rootPath, err := ResolvePiSessionRoot(a.cfg.SessionDir)
	if err != nil {
		return nil, err
	}
	dirName, err := PiRPCSessionDirName(workspaceRoot)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(rootPath, dirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 Pi 会话目录: %w", err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("打开 Pi 会话根目录: %w", err)
	}
	defer root.Close()
	summaries := make([]PiRPCSessionSummary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		summary, ok := readPiRPCListedSession(root, rootPath, workspaceRoot, path)
		if !ok {
			continue
		}
		summaries = append(summaries, summary)
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		if summaries[i].UpdatedAt.Equal(summaries[j].UpdatedAt) {
			return summaries[i].SessionFile < summaries[j].SessionFile
		}
		return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt)
	})
	return summaries, nil
}

func readPiRPCListedSession(root *os.Root, rootPath, workspaceRoot, path string) (PiRPCSessionSummary, bool) {
	relative, err := filepath.Rel(rootPath, path)
	if err != nil {
		return PiRPCSessionSummary{}, false
	}
	file, err := openPiSessionFile(root, relative, path)
	if err != nil {
		return PiRPCSessionSummary{}, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return PiRPCSessionSummary{}, false
	}
	header, err := readPiSessionHeader(file)
	if err != nil || header.Type != "session" {
		return PiRPCSessionSummary{}, false
	}
	workspace, err := normalizePiRPCPath(workspaceRoot)
	if err != nil {
		return PiRPCSessionSummary{}, false
	}
	headerCwd, err := normalizePiRPCPath(header.Cwd)
	if err != nil || headerCwd != workspace {
		return PiRPCSessionSummary{}, false
	}
	name, preview, err := scanPiSessionMetadata(file)
	if err != nil {
		return PiRPCSessionSummary{}, false
	}
	return PiRPCSessionSummary{
		SessionID:   header.ID,
		SessionFile: path,
		Cwd:         header.Cwd,
		Name:        name,
		Preview:     preview,
		UpdatedAt:   info.ModTime(),
		Readable:    true,
	}, true
}

// scanPiSessionMetadata 从已打开的文件读取最后一条 session_info 名称和首条
// user 文本预览，不修改文件，也不按路径重新打开。
func scanPiSessionMetadata(file *os.File) (string, string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}
	reader := bufio.NewReaderSize(file, 64*1024)
	var name, preview string
	for {
		line, err := readPiRPCJSONLine(reader)
		if len(line) > 0 {
			var record struct {
				Type    string          `json:"type"`
				Name    string          `json:"name"`
				Message json.RawMessage `json:"message"`
			}
			if json.Unmarshal(line, &record) == nil {
				switch record.Type {
				case "session_info":
					name = strings.TrimSpace(record.Name)
				case "message":
					if preview == "" && piRPCMessageRole(record.Message) == "user" {
						preview = piRPCPreviewText(piRPCMessageText(record.Message))
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return name, preview, nil
			}
			return "", "", err
		}
	}
}

func piRPCPreviewText(text string) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if text == "" {
		return ""
	}
	const limit = 120
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + "…"
}

// piRPCMessageText 提取 user/assistant 消息的文本内容；兼容字符串和内容块数组。
func piRPCMessageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return ""
	}
	return piRPCTextFromContent(message.Content)
}

func piRPCTextFromContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var builder strings.Builder
	for _, block := range blocks {
		if block.Type != "text" || block.Text == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteString("\n")
		}
		builder.WriteString(block.Text)
	}
	return builder.String()
}

// piRPCMessageRole 读取会话消息角色。
func piRPCMessageRole(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var message struct {
		Role string `json:"role"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return ""
	}
	return message.Role
}
