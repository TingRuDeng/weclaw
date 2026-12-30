package antigravity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// transcriptCacheSampleBytes is the head and tail prefix sample used to detect
// an in-place rewrite that keeps the same inode, size, and modtime.
const transcriptCacheSampleBytes = 64

// maxBaselinePendingEvents bounds replayed progress; the delivery layer already
// renders at most 12 lines, so a 24-event window covers it with margin.
const maxBaselinePendingEvents = 24

// 最近历史消息只保留尾部窗口，避免长篇历史撑大 baseline 快照。
const (
	maxBaselineRecentMessages = 20
	maxBaselineRecentBytes    = 256 << 10
)

// ReadTranscript reads complete JSON lines from offset and reports whether the
// cursor is still continuous with the current file identity.
func ReadTranscript(path, requestedFileID string, requestedOffset int64) (ObserveResult, error) {
	result, _, err := readTranscriptWithState(path, requestedFileID, requestedOffset, nil)
	return result, err
}

// TranscriptObserver keeps the incremental task state between reads so each
// Observe call only scans newly appended complete lines.
type TranscriptObserver struct {
	mu    sync.Mutex
	path  string
	state *transcriptTaskState
}

// NewTranscriptObserver creates a stateful observer for one transcript file.
func NewTranscriptObserver(path string) *TranscriptObserver {
	return &TranscriptObserver{path: path}
}

// Baseline scans the transcript once and resets the incremental cursor state.
func (o *TranscriptObserver) Baseline() (Baseline, error) {
	if o == nil {
		return Baseline{}, fmt.Errorf("antigravity transcript observer is nil")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	baseline, state, err := readBaselineWithState(o.path)
	if err != nil {
		return Baseline{}, err
	}
	o.state = state
	return baseline, nil
}

// Observe reads new complete lines from the requested cursor while reusing the
// cached task state whenever the cursor and consumed prefix still match.
func (o *TranscriptObserver) Observe(requestedFileID string, requestedOffset int64) (ObserveResult, error) {
	if o == nil {
		return ObserveResult{}, fmt.Errorf("antigravity transcript observer is nil")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	result, state, err := readTranscriptWithState(o.path, requestedFileID, requestedOffset, o.state)
	if err != nil {
		return ObserveResult{}, err
	}
	o.state = state
	return result, nil
}

// readTranscriptWithState reads incrementally and returns the task state at the
// new cursor. cached is immutable: a hit is cloned before new lines advance it.
func readTranscriptWithState(path, requestedFileID string, requestedOffset int64, cached *transcriptTaskState) (ObserveResult, *transcriptTaskState, error) {
	if requestedOffset < 0 {
		return ObserveResult{}, nil, fmt.Errorf("transcript offset must be non-negative")
	}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ObserveResult{NextFileID: requestedFileID, NextOffset: requestedOffset}, nil, nil
		}
		return ObserveResult{}, nil, fmt.Errorf("open antigravity transcript: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return ObserveResult{}, nil, fmt.Errorf("stat antigravity transcript: %w", err)
	}
	fileID := transcriptFileID(info)
	size := info.Size()
	result := ObserveResult{NextFileID: fileID, NextOffset: requestedOffset}
	if requestedFileID != "" && requestedFileID != fileID {
		result.Discontinuous = true
	}
	if requestedOffset > size {
		result.Discontinuous = true
	}
	if result.Discontinuous {
		result.NextOffset = 0
	}
	if result.NextOffset > size {
		result.NextOffset = 0
	}
	startOffset := result.NextOffset

	if !result.Discontinuous && transcriptCacheValid(file, info, startOffset, cached) {
		state := cached.clone()
		if startOffset == size {
			if stampErr := stampTranscriptState(file, info, state); stampErr != nil {
				return ObserveResult{}, nil, stampErr
			}
			result.ActiveTasks = state.snapshot()
			result.TurnActive = state.turnActive()
			return result, state, nil
		}
		events, next, scanErr := scanTranscript(file, startOffset, size, state, true)
		if scanErr != nil {
			return ObserveResult{}, nil, scanErr
		}
		result.Events = events
		result.NextOffset = next
		state.offset = next
		if stampErr := stampTranscriptState(file, info, state); stampErr != nil {
			return ObserveResult{}, nil, stampErr
		}
		result.ActiveTasks = state.snapshot()
		result.TurnActive = state.turnActive()
		return result, state, nil
	}

	state := &transcriptTaskState{fileID: fileID}
	if startOffset > 0 {
		if _, _, scanErr := scanTranscript(file, 0, startOffset, state, false); scanErr != nil {
			return ObserveResult{}, nil, scanErr
		}
	}
	events, next, scanErr := scanTranscript(file, startOffset, size, state, true)
	if scanErr != nil {
		return ObserveResult{}, nil, scanErr
	}
	result.Events = events
	result.NextOffset = next
	state.offset = next
	if stampErr := stampTranscriptState(file, info, state); stampErr != nil {
		return ObserveResult{}, nil, stampErr
	}
	result.ActiveTasks = state.snapshot()
	result.TurnActive = state.turnActive()
	return result, state, nil
}

// readBaselineWithState scans the whole visible log once and returns the task
// state at the baseline cursor for the sidecar cache.
func readBaselineWithState(path string) (Baseline, *transcriptTaskState, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Baseline{}, nil, nil
		}
		return Baseline{}, nil, fmt.Errorf("open antigravity transcript: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return Baseline{}, nil, fmt.Errorf("stat antigravity transcript: %w", err)
	}
	state := &transcriptTaskState{fileID: transcriptFileID(info)}
	baseline := Baseline{FileID: state.fileID}
	if info.Size() <= 0 {
		if stampErr := stampTranscriptState(file, info, state); stampErr != nil {
			return Baseline{}, nil, stampErr
		}
		return baseline, state, nil
	}
	bufSize := info.Size()
	if bufSize > maxTranscriptChunk {
		bufSize = maxTranscriptChunk
	}
	chunk := make([]byte, bufSize)
	var offset int64
	var (
		pendingEvents       []Event
		recentMessages      []TranscriptMessage
		currentTurnStart    int64
		hasCurrentTurnStart bool
		currentTurnSettled  bool
	)
	for offset < info.Size() {
		readSize := info.Size() - offset
		if readSize > int64(len(chunk)) {
			readSize = int64(len(chunk))
		}
		n, readErr := file.ReadAt(chunk[:readSize], offset)
		if readErr != nil && readErr != io.EOF {
			return Baseline{}, nil, fmt.Errorf("read antigravity transcript: %w", readErr)
		}
		data := chunk[:n]
		complete := bytes.LastIndexByte(data, '\n')
		if complete < 0 {
			if int64(n) >= maxTranscriptChunk {
				nextOffset, found, skipErr := skipOversizedTranscriptLine(file, offset+int64(n), info.Size())
				if skipErr != nil {
					return Baseline{}, nil, skipErr
				}
				if found {
					offset = nextOffset
					continue
				}
			}
			break
		}
		data = data[:complete+1]
		for len(data) > 0 {
			lineEnd := bytes.IndexByte(data, '\n')
			if lineEnd < 0 {
				break
			}
			if events, ok := stepTranscriptLine(data[:lineEnd], offset, state); ok {
				baseline.HasHistory = true
				for _, event := range events {
					switch event.Kind {
					case EventTurnInput:
						currentTurnStart = event.Offset
						hasCurrentTurnStart = true
						pendingEvents = nil
						currentTurnSettled = false
						recentMessages = appendBaselineRecentMessage(recentMessages, TranscriptMessage{
							Role: "user", Text: event.Text, Offset: event.Offset,
						})
					case EventReply:
						// A reply always settles the current turn, so a
						// completed turn is never replayed as fresh progress.
						baseline.LatestReply = event.Text
						pendingEvents = nil
						currentTurnSettled = true
						recentMessages = appendBaselineRecentMessage(recentMessages, TranscriptMessage{
							Role: "assistant", Text: event.Text, Offset: event.Offset,
						})
					default:
						if currentTurnSettled || !hasCurrentTurnStart {
							currentTurnStart = event.Offset
							hasCurrentTurnStart = true
							currentTurnSettled = false
						}
						if event.Kind == EventTool {
							// Tool events render no text. Turn activity is
							// covered by RunState and ActiveTasks, so keeping a
							// tool marker would only crowd out visible progress.
							continue
						}
						pendingEvents = append(pendingEvents, event)
						if len(pendingEvents) > maxBaselinePendingEvents {
							pendingEvents = pendingEvents[len(pendingEvents)-maxBaselinePendingEvents:]
						}
					}
				}
			}
			offset += int64(lineEnd) + 1
			data = data[lineEnd+1:]
		}
		if n == 0 {
			break
		}
	}
	baseline.Offset = offset
	state.offset = offset
	baseline.RecentMessages = recentMessages
	if stampErr := stampTranscriptState(file, info, state); stampErr != nil {
		return Baseline{}, nil, stampErr
	}
	baseline.ActiveTasks = state.snapshot()
	baseline.TurnActive = state.turnActive()
	if !currentTurnSettled && len(pendingEvents) > 0 {
		baseline.CurrentTurnStart = currentTurnStart
		baseline.PendingEvents = pendingEvents
	}
	return baseline, state, nil
}

// appendBaselineRecentMessage 保留最近的对话消息，超出条数或字节预算时从最旧条目裁剪。
func appendBaselineRecentMessage(messages []TranscriptMessage, message TranscriptMessage) []TranscriptMessage {
	message.Text = strings.TrimSpace(message.Text)
	if strings.TrimSpace(message.Role) == "" || message.Text == "" {
		return messages
	}
	messages = append(messages, message)
	if len(messages) > maxBaselineRecentMessages {
		messages = messages[len(messages)-maxBaselineRecentMessages:]
	}
	totalBytes := 0
	for _, entry := range messages {
		totalBytes += len(entry.Text)
	}
	for len(messages) > 1 && totalBytes > maxBaselineRecentBytes {
		totalBytes -= len(messages[0].Text)
		messages = messages[1:]
	}
	return messages
}

// ReadBaseline returns the current complete-line frontier and latest candidate
// reply for a bound conversation.
func ReadBaseline(path string) (Baseline, error) {
	baseline, _, err := readBaselineWithState(path)
	return baseline, err
}

// scanTranscript consumes complete lines in [startOffset, size). It only emits
// events when collect is set; prefix rebuilds still advance the task state.
func scanTranscript(file *os.File, startOffset, size int64, state *transcriptTaskState, collect bool) ([]Event, int64, error) {
	var events []Event
	cursor := startOffset
	accumulatedBytes := 0
	for cursor < size {
		readSize := size - cursor
		if readSize > maxTranscriptChunk {
			readSize = maxTranscriptChunk
		}
		chunk := make([]byte, readSize)
		n, readErr := file.ReadAt(chunk, cursor)
		if readErr != nil && readErr != io.EOF {
			return nil, 0, fmt.Errorf("read antigravity transcript: %w", readErr)
		}
		data := chunk[:n]
		complete := bytes.LastIndexByte(data, '\n')
		if complete < 0 {
			if int64(n) >= maxTranscriptChunk {
				nextOffset, found, skipErr := skipOversizedTranscriptLine(file, cursor+int64(n), size)
				if skipErr != nil {
					return nil, 0, skipErr
				}
				if found {
					cursor = nextOffset
					if collect {
						// Match the incremental contract: stop after skipping
						// the oversized line so the next call reads its tail.
						return events, cursor, nil
					}
					continue
				}
			}
			break
		}
		data = data[:complete+1]
		for len(data) > 0 {
			lineEnd := bytes.IndexByte(data, '\n')
			if lineEnd < 0 {
				break
			}
			lineEvents, ok := stepTranscriptLine(data[:lineEnd], cursor, state)
			cursor += int64(lineEnd) + 1
			data = data[lineEnd+1:]
			if !ok || !collect {
				continue
			}
			events = append(events, lineEvents...)
			for _, event := range lineEvents {
				accumulatedBytes += len(event.Text) + len(event.Focus) + len(event.Tool)
			}
			if len(events) > 0 && accumulatedBytes >= maxObserveEventTextBytes {
				return events, cursor, nil
			}
		}
		if n == 0 {
			break
		}
	}
	return events, cursor, nil
}

func skipOversizedTranscriptLine(file *os.File, start int64, size int64) (int64, bool, error) {
	const scanStep = 64 << 10
	buf := make([]byte, scanStep)
	pos := start
	for pos < size {
		toRead := size - pos
		if toRead > int64(len(buf)) {
			toRead = int64(len(buf))
		}
		n, err := file.ReadAt(buf[:toRead], pos)
		if n > 0 {
			if nl := bytes.IndexByte(buf[:n], '\n'); nl >= 0 {
				return pos + int64(nl) + 1, true, nil
			}
			pos += int64(n)
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return 0, false, fmt.Errorf("skip oversized antigravity transcript line: %w", err)
		}
		if n == 0 {
			break
		}
	}
	return pos, false, nil
}

// transcriptTaskState tracks tasks started by one transcript cursor. A state is
// only mutated while owned by one read; cached states are cloned first.
type transcriptTaskState struct {
	fileID           string
	offset           int64
	size             int64
	modTime          time.Time
	headBytes        []byte
	tailBytes        []byte
	tasks            map[string]BackgroundTask
	plannerStep      int64
	hasPlannerStep   bool
	lastPlannerCalls []transcriptCall
	turnOpen         bool
}

const maxTranscriptSummaryTailBytes = 256 << 10

// transcriptSummary 仅读取 transcript 尾部窗口并缓存结果，避免列表请求全量重扫历史会话。
type transcriptSummary struct {
	size         int64
	modTime      time.Time
	updatedAt    string
	awaitDesktop bool
}

// readTranscriptSummary 从 transcript 文件修改时间与尾部未解决 ask_question 证据计算轻量摘要。
func readTranscriptSummary(path string, cached *transcriptSummary) (transcriptSummary, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return transcriptSummary{}, nil
		}
		return transcriptSummary{}, fmt.Errorf("open antigravity transcript: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return transcriptSummary{}, fmt.Errorf("stat antigravity transcript: %w", err)
	}
	if cached != nil && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return *cached, nil
	}
	summary := transcriptSummary{
		size: info.Size(), modTime: info.ModTime(),
		updatedAt: info.ModTime().UTC().Format(time.RFC3339),
	}
	if info.Size() <= 0 {
		return summary, nil
	}
	start := info.Size() - maxTranscriptSummaryTailBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, info.Size()-start)
	n, readErr := file.ReadAt(buf, start)
	if readErr != nil && readErr != io.EOF {
		return transcriptSummary{}, fmt.Errorf("read antigravity transcript: %w", readErr)
	}
	data := buf[:n]
	if start > 0 {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			return summary, nil
		}
		start += int64(newline) + 1
		data = data[newline+1:]
	}
	var state transcriptTaskState
	offset := start
	for len(data) > 0 {
		lineEnd := bytes.IndexByte(data, '\n')
		if lineEnd < 0 {
			break
		}
		events, ok := stepTranscriptLine(data[:lineEnd], offset, &state)
		offset += int64(lineEnd) + 1
		data = data[lineEnd+1:]
		if !ok {
			continue
		}
		for _, event := range events {
			switch event.Kind {
			case EventTurnInput, EventReply:
				summary.awaitDesktop = false
			case EventAwaitDesktop:
				summary.awaitDesktop = true
			}
		}
	}
	return summary, nil
}

func (s *transcriptTaskState) clone() *transcriptTaskState {
	if s == nil {
		return nil
	}
	cloned := &transcriptTaskState{
		fileID: s.fileID, offset: s.offset, size: s.size, modTime: s.modTime,
		plannerStep: s.plannerStep, hasPlannerStep: s.hasPlannerStep, turnOpen: s.turnOpen,
	}
	if len(s.headBytes) > 0 {
		cloned.headBytes = append([]byte(nil), s.headBytes...)
	}
	if len(s.tailBytes) > 0 {
		cloned.tailBytes = append([]byte(nil), s.tailBytes...)
	}
	if len(s.tasks) > 0 {
		cloned.tasks = make(map[string]BackgroundTask, len(s.tasks))
		for id, task := range s.tasks {
			cloned.tasks[id] = task
		}
	}
	if len(s.lastPlannerCalls) > 0 {
		cloned.lastPlannerCalls = append([]transcriptCall(nil), s.lastPlannerCalls...)
	}
	return cloned
}

// stampTranscriptState records the file identity metadata used to reject a
// cached state after an in-place rewrite of the consumed prefix.
func stampTranscriptState(file *os.File, info os.FileInfo, state *transcriptTaskState) error {
	if state == nil {
		return nil
	}
	state.size = info.Size()
	state.modTime = info.ModTime()
	state.headBytes = nil
	state.tailBytes = nil
	if state.offset <= 0 {
		return nil
	}
	head, tail, err := transcriptPrefixSample(file, state.offset)
	if err != nil {
		return err
	}
	state.headBytes = head
	state.tailBytes = tail
	return nil
}

// transcriptCacheValid accepts a cached state only when the cursor is unchanged
// and the already-consumed prefix still matches the current file.
func transcriptCacheValid(file *os.File, info os.FileInfo, startOffset int64, cached *transcriptTaskState) bool {
	if cached == nil || cached.fileID != transcriptFileID(info) || cached.offset != startOffset {
		return false
	}
	size := info.Size()
	if startOffset < 0 || startOffset > size {
		return false
	}
	if startOffset == size {
		if cached.size != size || !cached.modTime.Equal(info.ModTime()) {
			return false
		}
	}
	if startOffset == 0 {
		return true
	}
	head, tail, err := transcriptPrefixSample(file, startOffset)
	if err != nil {
		return false
	}
	return bytes.Equal(head, cached.headBytes) && bytes.Equal(tail, cached.tailBytes)
}

func transcriptPrefixSample(file *os.File, offset int64) ([]byte, []byte, error) {
	if offset <= 0 {
		return nil, nil, nil
	}
	headSize := offset
	if headSize > transcriptCacheSampleBytes {
		headSize = transcriptCacheSampleBytes
	}
	head := make([]byte, headSize)
	headRead, readErr := file.ReadAt(head, 0)
	if readErr != nil && readErr != io.EOF {
		return nil, nil, fmt.Errorf("read antigravity transcript prefix: %w", readErr)
	}
	head = head[:headRead]
	tailStart := offset - transcriptCacheSampleBytes
	if tailStart < 0 {
		tailStart = 0
	}
	tail := make([]byte, offset-tailStart)
	tailRead, readErr := file.ReadAt(tail, tailStart)
	if readErr != nil && readErr != io.EOF {
		return nil, nil, fmt.Errorf("read antigravity transcript tail: %w", readErr)
	}
	tail = tail[:tailRead]
	return head, tail, nil
}

func (s *transcriptTaskState) ensureTasks() {
	if s.tasks == nil {
		s.tasks = make(map[string]BackgroundTask)
	}
}

func (s *transcriptTaskState) hasBlockingTasks() bool {
	if s == nil {
		return false
	}
	for _, task := range s.tasks {
		if !task.Daemon {
			return true
		}
	}
	return false
}

func (s *transcriptTaskState) turnActive() bool {
	if s == nil {
		return false
	}
	return s.turnOpen || s.hasBlockingTasks()
}

func (s *transcriptTaskState) snapshot() []BackgroundTask {
	if s == nil || len(s.tasks) == 0 {
		return nil
	}
	tasks := make([]BackgroundTask, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks
}

func stepTranscriptLine(line []byte, offset int64, state *transcriptTaskState) ([]Event, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, false
	}
	kind := strings.ToUpper(firstJSONString(raw, "type", "kind", "event", "event_type"))
	content := transcriptContent(raw)
	var events []Event
	switch kind {
	case "USER_INPUT":
		text := cleanAntigravityUserInput(content)
		if text == "" {
			return nil, true
		}
		events = []Event{{
			Kind:       EventTurnInput,
			Text:       text,
			FromFeishu: strings.Contains(text, "[WeClaw/飞书]"),
			Offset:     offset,
		}}
	case "ERROR_MESSAGE":
		text := firstJSONString(raw, "error")
		if strings.TrimSpace(text) == "" {
			text = content
		}
		text = sanitizeTranscriptText(text, 200)
		if text == "" {
			text = "Antigravity 报告了一个错误"
		}
		events = []Event{{Kind: EventError, Text: text, Offset: offset}}
	case "PLANNER_RESPONSE":
		events = stepPlannerResponse(raw, content, offset, state)
	case "GENERIC":
		stepGenericLine(raw, content, state)
		return nil, true
	case "SYSTEM_MESSAGE":
		stepSystemMessageLine(content, state)
		return nil, true
	default:
		return nil, true
	}
	if state != nil {
		for _, event := range events {
			switch event.Kind {
			case EventTurnInput, EventProgress, EventTool, EventFocus, EventAwaitDesktop:
				state.turnOpen = true
			case EventReply:
				state.turnOpen = false
			case EventError:
				state.turnOpen = false
			}
		}
	}
	return events, true
}

func stepPlannerResponse(raw map[string]json.RawMessage, content string, offset int64, state *transcriptTaskState) []Event {
	toolCalls := transcriptToolCalls(raw)
	if state != nil && len(toolCalls) > 0 {
		state.lastPlannerCalls = toolCalls
		if step, ok := transcriptStepIndex(raw); ok {
			state.plannerStep = step
			state.hasPlannerStep = true
		} else {
			state.hasPlannerStep = false
		}
		applyManageSubagents(state, toolCalls)
	}
	events := make([]Event, 0, 1+len(toolCalls))
	if text := sanitizeMultilineText(content, 0); text != "" {
		eventKind := EventProgress
		if len(toolCalls) == 0 && (state == nil || !state.hasBlockingTasks()) {
			eventKind = EventReply
		}
		events = append(events, Event{Kind: eventKind, Text: text, Offset: offset})
	}
	for _, call := range toolCalls {
		name := strings.TrimSpace(call.name)
		switch name {
		case "update_focus":
			focus := sanitizeTranscriptText(call.focus, 160)
			if focus != "" {
				events = append(events, Event{Kind: EventFocus, Focus: focus, Text: focus, Offset: offset})
			}
		case "ask_question":
			events = append(events, Event{Kind: EventAwaitDesktop, Text: "等待桌面端回答", Offset: offset})
		default:
			if name != "" {
				events = append(events, Event{Kind: EventTool, Tool: name, Offset: offset})
			}
		}
	}
	return events
}

func stepGenericLine(raw map[string]json.RawMessage, content string, state *transcriptTaskState) {
	if state == nil {
		return
	}
	status := strings.ToUpper(strings.TrimSpace(firstJSONString(raw, "status", "Status")))
	genericStep, hasGenericStep := transcriptStepIndex(raw)
	if status == "RUNNING" {
		for _, match := range transcriptBackgroundTaskPattern.FindAllStringSubmatch(content, -1) {
			id := strings.TrimSpace(match[1])
			if id == "" {
				continue
			}
			state.ensureTasks()
			state.tasks[id] = BackgroundTask{
				ID: id, Kind: BackgroundTaskKindTask,
				Daemon: state.backgroundTaskDaemon(genericStep, hasGenericStep, content),
			}
		}
	}
	if status == "DONE" {
		for _, match := range transcriptTaskCancelledPattern.FindAllStringSubmatch(content, -1) {
			delete(state.tasks, strings.TrimSpace(match[1]))
		}
	}
	if status == "RUNNING" && strings.Contains(content, transcriptSubagentCreationMarker) &&
		state.matchesSubagentCreationStep(genericStep, hasGenericStep) {
		for _, match := range transcriptSubagentPattern.FindAllStringSubmatch(content, -1) {
			id := unquoteTranscriptValue(match[1])
			if id == "" {
				continue
			}
			state.ensureTasks()
			state.tasks[id] = BackgroundTask{ID: id, Kind: BackgroundTaskKindSubagent}
		}
	}
}

// matchesSubagentCreationStep keeps ordinary tool output that merely contains a
// conversation ID from being registered as a subagent. With a planner step
// available the corresponding tool call must be the subagent creator; older
// transcripts without step indexes fall back to the creation marker alone.
func (s *transcriptTaskState) matchesSubagentCreationStep(genericStep int64, hasGenericStep bool) bool {
	if s == nil {
		return false
	}
	if !hasGenericStep || !s.hasPlannerStep {
		return true
	}
	index := genericStep - s.plannerStep - 1
	if index < 0 || index >= int64(len(s.lastPlannerCalls)) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(s.lastPlannerCalls[index].name), transcriptSubagentCreatorTool)
}

func stepSystemMessageLine(content string, state *transcriptTaskState) {
	if state == nil {
		return
	}
	if strings.Contains(content, transcriptServerRestartNotice) {
		state.tasks = nil
	}
	for _, pattern := range []*regexp.Regexp{transcriptTaskFinishedPattern, transcriptTaskWasCancelledPattern} {
		for _, match := range pattern.FindAllStringSubmatch(content, -1) {
			delete(state.tasks, strings.TrimSpace(match[1]))
		}
	}
	match := transcriptSystemSenderPattern.FindStringSubmatch(content)
	if len(match) < 2 {
		return
	}
	senderID := strings.TrimSpace(match[1])
	if senderID == "" {
		return
	}
	// Subagents report completion only as a sender-scoped system message.
	if task, ok := state.tasks[senderID]; ok && task.Kind == BackgroundTaskKindSubagent {
		delete(state.tasks, senderID)
	}
}

func (s *transcriptTaskState) backgroundTaskDaemon(genericStep int64, hasGenericStep bool, content string) bool {
	if s == nil {
		return false
	}
	if hasGenericStep && s.hasPlannerStep {
		index := genericStep - s.plannerStep - 1
		if index >= 0 && index < int64(len(s.lastPlannerCalls)) {
			return s.lastPlannerCalls[index].isDaemon
		}
	}
	description := transcriptTaskDescription(content)
	if description != "" {
		for _, call := range s.lastPlannerCalls {
			if !isBackgroundTaskTool(call.name) || call.command == "" {
				continue
			}
			if strings.HasPrefix(description, call.command) || strings.HasPrefix(call.command, description) {
				return call.isDaemon
			}
		}
	}
	count := 0
	var only transcriptCall
	for _, call := range s.lastPlannerCalls {
		if isBackgroundTaskTool(call.name) {
			count++
			only = call
		}
	}
	if count == 1 {
		return only.isDaemon
	}
	return false
}

func transcriptTaskDescription(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Task Description:") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "Task Description:"))
		}
	}
	return ""
}

func applyManageSubagents(state *transcriptTaskState, calls []transcriptCall) {
	if state == nil {
		return
	}
	for _, call := range calls {
		if call.name != "manage_subagents" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(call.action)) {
		case "kill_all":
			for id, task := range state.tasks {
				if task.Kind == BackgroundTaskKindSubagent {
					delete(state.tasks, id)
				}
			}
		case "kill":
			for _, id := range call.conversationIDs {
				id = strings.TrimSpace(id)
				task, ok := state.tasks[id]
				if ok && task.Kind == BackgroundTaskKindSubagent {
					delete(state.tasks, id)
				}
			}
		}
	}
}

func isBackgroundTaskTool(name string) bool {
	switch name {
	case "run_command", "schedule", "run_workflow":
		return true
	default:
		return false
	}
}

type transcriptCall struct {
	name            string
	focus           string
	isDaemon        bool
	command         string
	action          string
	conversationIDs []string
}

func transcriptToolCalls(raw map[string]json.RawMessage) []transcriptCall {
	value := firstJSONRaw(raw, "tool_calls", "toolCalls", "toolCallsList")
	if len(value) == 0 {
		return nil
	}
	var calls []map[string]json.RawMessage
	if err := json.Unmarshal(value, &calls); err != nil {
		return nil
	}
	result := make([]transcriptCall, 0, len(calls))
	for _, call := range calls {
		name := firstJSONString(call, "name", "tool", "tool_name", "toolName")
		if name == "" {
			if function := firstJSONRaw(call, "function"); len(function) > 0 {
				var nested map[string]json.RawMessage
				if json.Unmarshal(function, &nested) == nil {
					name = firstJSONString(nested, "name")
				}
			}
		}
		parsed := transcriptCall{name: strings.ToLower(name)}
		argsValue := firstJSONRaw(call, "args", "arguments", "input")
		if len(argsValue) > 0 {
			var args map[string]json.RawMessage
			if json.Unmarshal(argsValue, &args) == nil {
				parsed.focus = firstJSONString(args, "focus", "summary", "text", "title")
				parsed.isDaemon = transcriptBool(args, "IsDaemon", "is_daemon")
				parsed.command = unquoteTranscriptValue(firstJSONString(args, "CommandLine", "command", "Prompt", "Description"))
				parsed.action = firstJSONString(args, "Action", "action")
				parsed.conversationIDs = transcriptStringList(args, "ConversationIds", "conversationIds", "conversation_ids")
			}
		}
		result = append(result, parsed)
	}
	return result
}

func transcriptStepIndex(raw map[string]json.RawMessage) (int64, bool) {
	value := firstJSONRaw(raw, "step_index", "stepIndex")
	if len(value) == 0 {
		return 0, false
	}
	var number int64
	if json.Unmarshal(value, &number) == nil {
		return number, true
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		if number, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
			return number, true
		}
	}
	return 0, false
}

func transcriptBool(raw map[string]json.RawMessage, keys ...string) bool {
	value := firstJSONRaw(raw, keys...)
	if len(value) == 0 {
		return false
	}
	var flag bool
	if json.Unmarshal(value, &flag) == nil {
		return flag
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		return strings.EqualFold(strings.TrimSpace(text), "true")
	}
	return false
}

func transcriptStringList(raw map[string]json.RawMessage, keys ...string) []string {
	value := firstJSONRaw(raw, keys...)
	if len(value) == 0 {
		return nil
	}
	var items []string
	if json.Unmarshal(value, &items) == nil {
		return items
	}
	var encoded string
	if json.Unmarshal(value, &encoded) == nil {
		if json.Unmarshal([]byte(encoded), &items) == nil {
			return items
		}
	}
	return nil
}

func unquoteTranscriptValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		var unquoted string
		if json.Unmarshal([]byte(value), &unquoted) == nil {
			return unquoted
		}
	}
	return value
}

func transcriptContent(raw map[string]json.RawMessage) string {
	for _, key := range []string{"content", "text", "message", "response"} {
		value := firstJSONRaw(raw, key)
		if len(value) == 0 {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) == nil {
			return text
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(value, &nested) == nil {
			return firstJSONString(nested, "text", "content")
		}
	}
	return ""
}

func firstJSONRaw(raw map[string]json.RawMessage, keys ...string) json.RawMessage {
	for _, key := range keys {
		if value, ok := raw[key]; ok && len(value) > 0 {
			return value
		}
	}
	return nil
}

func firstJSONString(raw map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		value := firstJSONRaw(raw, key)
		if len(value) == 0 {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) == nil {
			return text
		}
	}
	return ""
}

var (
	transcriptBackgroundTaskPattern   = regexp.MustCompile(`Tool is running as a background task with task id:\s*(\S+)`)
	transcriptSubagentPattern         = regexp.MustCompile(`"conversationId"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	transcriptTaskCancelledPattern    = regexp.MustCompile(`Task "([^"]+)" cancell?ed\.`)
	transcriptSystemSenderPattern     = regexp.MustCompile(`sender\s*=\s*([^\s\]]+)`)
	transcriptTaskFinishedPattern     = regexp.MustCompile(`Task id "([^"]+)" finished with result:`)
	transcriptTaskWasCancelledPattern = regexp.MustCompile(`Task id "([^"]+)" was cancell?ed with result:`)
	antigravityUserRequestPattern     = regexp.MustCompile(`(?is)<USER_REQUEST(?:\s[^>]*)?>(.*?)</USER_REQUEST\s*>`)
	antigravityUploadedImagePattern   = regexp.MustCompile(`(?i)The user has uploaded\s+(\d+)\s+image(?:\(s\)|s)?`)
	antigravityHostWrapperPatterns    = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA(?:\s[^>]*)?>.*?</ADDITIONAL_METADATA\s*>`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE(?:\s[^>]*)?>.*?</USER_SETTINGS_CHANGE\s*>`),
		regexp.MustCompile(`(?is)<CONTEXT_SUMMARY(?:\s[^>]*)?>.*?</CONTEXT_SUMMARY\s*>`),
		regexp.MustCompile(`(?is)<SYSTEM_MESSAGE(?:\s[^>]*)?>.*?</SYSTEM_MESSAGE\s*>`),
	}
)

const transcriptServerRestartNotice = "All your subagents and background tasks have been stopped due to server restart."

const (
	transcriptSubagentCreationMarker = "Created the following subagent"
	transcriptSubagentCreatorTool    = "invoke_subagent"
)

func sanitizeTranscriptText(text string, limit int) string {
	return sanitizeSingleLineText(text, limit)
}

func sanitizeSingleLineText(text string, limit int) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.Join(strings.Fields(text), " ")
	return redactAndTruncateTranscriptText(text, limit)
}

func sanitizeMultilineText(text string, limit int) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	return redactAndTruncateTranscriptText(text, limit)
}

// cleanAntigravityUserInput extracts visible user text from host-wrapped
// USER_INPUT records. System-only payloads intentionally yield an empty string
// so no fake user bubble or Feishu notification is produced.
func cleanAntigravityUserInput(raw string) string {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if matches := antigravityUserRequestPattern.FindAllStringSubmatch(text, -1); len(matches) > 0 {
		bodies := make([]string, 0, len(matches))
		for _, match := range matches {
			if body := trimAntigravityUserBlankLines(match[1]); body != "" {
				bodies = append(bodies, body)
			}
		}
		body := strings.Join(bodies, "\n\n")
		images := antigravityUploadedImageCount(text)
		if body == "" {
			if images > 0 {
				return fmt.Sprintf("[已发送 %d 张图片]", images)
			}
			return ""
		}
		if strings.Contains(text, "[WeClaw/飞书]") && !strings.Contains(body, "[WeClaw/飞书]") {
			body = "[WeClaw/飞书] " + body
		}
		if images > 0 {
			body = strings.TrimRight(body, "\n") + fmt.Sprintf("\n\n[附 %d 张图片]", images)
		}
		return sanitizeMultilineText(body, 0)
	}
	for _, pattern := range antigravityHostWrapperPatterns {
		text = pattern.ReplaceAllString(text, "\n")
	}
	text = trimAntigravityUserBlankLines(text)
	if text == "" {
		return ""
	}
	return sanitizeMultilineText(text, 0)
}

func trimAntigravityUserBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.TrimSpace(strings.Join(lines[start:end], "\n"))
}

func antigravityUploadedImageCount(text string) int {
	match := antigravityUploadedImagePattern.FindStringSubmatch(text)
	if len(match) < 2 {
		return 0
	}
	count, err := strconv.Atoi(match[1])
	if err != nil || count <= 0 {
		return 0
	}
	return count
}

func redactAndTruncateTranscriptText(text string, limit int) string {
	text = redactTranscriptSecrets(text)
	if limit > 0 && utf8.RuneCountInString(text) > limit {
		runes := []rune(text)
		text = string(runes[:limit]) + "…"
	}
	return text
}

var transcriptSecretKeywords = [...]string{
	"authorization",
	"password",
	"api_key",
	"api-key",
	"apikey",
	"secret",
	"token",
}

// redactTranscriptSecrets 用三遍线性字节扫描替代正则，顺序与旧正则一致。
// 大正文在 -race 下跑 NFA 会明显超时，这里保持最左替换和消费边界语义。
func redactTranscriptSecrets(text string) string {
	text = redactTranscriptKeyValues(text)
	text = redactTranscriptBearerTokens(text)
	return redactTranscriptSkKeys(text)
}

func isTranscriptASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	default:
		return false
	}
}

func isTranscriptASCIIWordByte(b byte) bool {
	return b >= '0' && b <= '9' ||
		b >= 'A' && b <= 'Z' ||
		b >= 'a' && b <= 'z' ||
		b == '_'
}

func transcriptASCIIEqualFold(text, lower string) bool {
	if len(text) != len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		b := text[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != lower[i] {
			return false
		}
	}
	return true
}

func matchTranscriptSecretKeyword(text string, end, minStart int) int {
	for _, keyword := range transcriptSecretKeywords {
		start := end - len(keyword)
		if start < minStart {
			continue
		}
		if transcriptASCIIEqualFold(text[start:end], keyword) {
			return start
		}
	}
	return -1
}

func redactTranscriptKeyValues(text string) string {
	var out strings.Builder
	copied := 0
	pos := 0
	for pos < len(text) {
		offset := strings.IndexAny(text[pos:], ":=")
		if offset < 0 {
			break
		}
		sep := pos + offset
		keywordEnd := sep
		for keywordEnd > copied && isTranscriptASCIIWhitespace(text[keywordEnd-1]) {
			keywordEnd--
		}
		matchStart := matchTranscriptSecretKeyword(text, keywordEnd, copied)
		if matchStart >= 0 {
			valueStart := sep + 1
			for valueStart < len(text) && isTranscriptASCIIWhitespace(text[valueStart]) {
				valueStart++
			}
			if valueStart < len(text) {
				matchEnd := valueStart + 1
				for matchEnd < len(text) && !isTranscriptASCIIWhitespace(text[matchEnd]) {
					matchEnd++
				}
				if copied == 0 {
					out.Grow(len(text))
				}
				out.WriteString(text[copied:matchStart])
				out.WriteString("[redacted]")
				copied = matchEnd
				pos = matchEnd
				continue
			}
		}
		pos = sep + 1
	}
	if copied == 0 {
		return text
	}
	out.WriteString(text[copied:])
	return out.String()
}

func isTranscriptBearerValueByte(b byte) bool {
	return b >= '0' && b <= '9' ||
		b >= 'A' && b <= 'Z' ||
		b >= 'a' && b <= 'z' ||
		b == '.' || b == '_' || b == '-'
}

func redactTranscriptBearerTokens(text string) string {
	const keyword = "bearer"
	var out strings.Builder
	copied := 0
	pos := 0
	for pos < len(text) {
		offset := strings.IndexAny(text[pos:], "bB")
		if offset < 0 {
			break
		}
		idx := pos + offset
		if idx+len(keyword) <= len(text) && transcriptASCIIEqualFold(text[idx:idx+len(keyword)], keyword) {
			valueStart := idx + len(keyword)
			for valueStart < len(text) && isTranscriptASCIIWhitespace(text[valueStart]) {
				valueStart++
			}
			if valueStart > idx+len(keyword) && valueStart < len(text) && isTranscriptBearerValueByte(text[valueStart]) {
				matchEnd := valueStart + 1
				for matchEnd < len(text) && isTranscriptBearerValueByte(text[matchEnd]) {
					matchEnd++
				}
				if copied == 0 {
					out.Grow(len(text))
				}
				out.WriteString(text[copied:idx])
				out.WriteString("[redacted]")
				copied = matchEnd
				pos = matchEnd
				continue
			}
		}
		pos = idx + 1
	}
	if copied == 0 {
		return text
	}
	out.WriteString(text[copied:])
	return out.String()
}

func isTranscriptSkValueByte(b byte) bool {
	return b >= '0' && b <= '9' ||
		b >= 'A' && b <= 'Z' ||
		b >= 'a' && b <= 'z' ||
		b == '_' || b == '-'
}

func redactTranscriptSkKeys(text string) string {
	const prefix = "sk-"
	var out strings.Builder
	copied := 0
	pos := 0
	for pos < len(text) {
		offset := strings.Index(text[pos:], prefix)
		if offset < 0 {
			break
		}
		idx := pos + offset
		if idx == 0 || !isTranscriptASCIIWordByte(text[idx-1]) {
			valueStart := idx + len(prefix)
			matchEnd := valueStart
			for matchEnd < len(text) && isTranscriptSkValueByte(text[matchEnd]) {
				matchEnd++
			}
			if matchEnd-valueStart >= 8 {
				if copied == 0 {
					out.Grow(len(text))
				}
				out.WriteString(text[copied:idx])
				out.WriteString("[redacted]")
				copied = matchEnd
				pos = matchEnd
				continue
			}
		}
		pos = idx + 1
	}
	if copied == 0 {
		return text
	}
	out.WriteString(text[copied:])
	return out.String()
}
