package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadTranscriptIncrementalFiltersToolPayloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		"{\"type\":\"USER_INPUT\",\"content\":\"[WeClaw/飞书] 请总结\"}\n",
		"{\"type\":\"PLANNER_RESPONSE\",\"content\":\"正在处理\",\"tool_calls\":["+
			"{\"name\":\"update_focus\",\"args\":{\"focus\":\"梳理仓库结构\"}},"+
			"{\"name\":\"ask_question\",\"args\":{\"question\":\"继续吗\"}},"+
			"{\"name\":\"run_command\",\"args\":{\"command\":\"cat secret.txt\"}}]}\n",
		"{\"type\":\"PLANNER_RESPONSE\",\"content\":\"完成\"}\n",
		"{\"type\":\"PLANNER_RESPONSE\",\"content\":\"半行",
	)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.Discontinuous {
		t.Fatal("initial cursor must be continuous")
	}
	kinds := make([]string, 0, len(result.Events))
	for _, event := range result.Events {
		kinds = append(kinds, event.Kind)
	}
	want := []string{EventTurnInput, EventProgress, EventFocus, EventAwaitDesktop, EventTool, EventReply}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	if !result.Events[0].FromFeishu {
		t.Fatal("turn input must record the Feishu prefix")
	}
	if result.Events[4].Tool != "run_command" {
		t.Fatalf("tool event = %q", result.Events[4].Tool)
	}
	for _, event := range result.Events {
		text := event.Text + event.Focus + event.Tool
		if strings.Contains(text, "secret.txt") {
			t.Fatalf("tool payload leaked into event: %+v", event)
		}
	}
	if strings.Contains(result.Events[5].Text, "半行") {
		t.Fatal("half line must not be consumed")
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("续行\"}\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := ReadTranscript(path, result.NextFileID, result.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if next.Discontinuous {
		t.Fatal("appending complete lines must stay continuous")
	}
	if len(next.Events) != 1 || next.Events[0].Kind != EventReply || next.Events[0].Text != "半行续行" {
		t.Fatalf("next events = %+v", next.Events)
	}
}

func TestReadTranscriptMarksRotationAndTruncationDiscontinuous(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	writeTranscript(t, path, "{\"type\":\"PLANNER_RESPONSE\",\"content\":\"old\"}\n")
	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if !baseline.HasHistory || baseline.LatestReply != "old" {
		t.Fatalf("baseline = %+v", baseline)
	}

	replaced := filepath.Join(dir, "replacement.jsonl")
	writeTranscript(t, replaced, "{\"type\":\"PLANNER_RESPONSE\",\"content\":\"new\"}\n")
	if err := os.Rename(replaced, path); err != nil {
		t.Fatal(err)
	}
	rotated, err := ReadTranscript(path, baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.Discontinuous {
		t.Fatal("replaced inode must be discontinuous")
	}
	if rotated.NextOffset == 0 || len(rotated.Events) != 1 || rotated.Events[0].Text != "new" {
		t.Fatalf("rotated result = %+v", rotated)
	}

	if err := os.WriteFile(path, []byte("{\"type\":\"PLANNER_RESPONSE\",\"content\":\"new\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	truncated, err := ReadTranscript(path, rotated.NextFileID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated.Discontinuous || len(truncated.Events) != 1 || truncated.Events[0].Text != "new" {
		t.Fatalf("truncated result = %+v", truncated)
	}
}

func TestReadTranscriptFastFirstTurnAfterCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path, "{\"type\":\"USER_INPUT\",\"content\":\"[WeClaw/飞书] 第一句\"}\n")
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.Discontinuous {
		t.Fatal("an empty create baseline must accept the first file identity")
	}
	if len(result.Events) != 1 || result.Events[0].Kind != EventTurnInput {
		t.Fatalf("fast first turn events = %+v", result.Events)
	}
}

func TestReadTranscriptParsesAndSanitizesErrors(t *testing.T) {
	longLine, err := json.Marshal(map[string]string{
		"type": "ERROR_MESSAGE", "error": "token=abc\n" + strings.Repeat("x", 400),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name         string
		line         string
		want         string
		wantRunes    int
		wantContains []string
		wantMissing  []string
	}{
		{
			name: "real retry error",
			line: `{"type":"ERROR_MESSAGE","error":"API error (attempt 1): stream read failed: EOF"}`,
			want: "API error (attempt 1): stream read failed: EOF",
		},
		{
			name: "real non-retry error",
			line: `{"type":"ERROR_MESSAGE","error":"permission denied: project unavailable"}`,
			want: "permission denied: project unavailable",
		},
		{
			name: "legacy content",
			line: `{"type":"ERROR_MESSAGE","content":"legacy content error"}`,
			want: "legacy content error",
		},
		{
			name: "legacy text",
			line: `{"type":"ERROR_MESSAGE","text":"legacy text error"}`,
			want: "legacy text error",
		},
		{
			name: "legacy message",
			line: `{"type":"ERROR_MESSAGE","message":"legacy message error"}`,
			want: "legacy message error",
		},
		{
			name: "legacy response",
			line: `{"type":"ERROR_MESSAGE","response":"legacy response error"}`,
			want: "legacy response error",
		},
		{
			name: "legacy nested content",
			line: `{"type":"ERROR_MESSAGE","content":{"text":"nested content error"}}`,
			want: "nested content error",
		},
		{
			name: "error takes precedence over content",
			line: `{"type":"ERROR_MESSAGE","error":"real error","content":"old error"}`,
			want: "real error",
		},
		{
			name:         "redacts and truncates to 200 runes",
			line:         string(longLine),
			wantRunes:    201,
			wantContains: []string{"[redacted]"},
			wantMissing:  []string{"abc", "\n"},
		},
		{
			name: "falls back without error body",
			line: `{"type":"ERROR_MESSAGE","error":"   ","content":""}`,
			want: "Antigravity 报告了一个错误",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			writeTranscript(t, path, testCase.line+"\n")
			result, err := ReadTranscript(path, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Events) != 1 || result.Events[0].Kind != EventError {
				t.Fatalf("error events = %+v", result.Events)
			}
			got := result.Events[0].Text
			if testCase.want != "" && got != testCase.want {
				t.Fatalf("error text = %q, want %q", got, testCase.want)
			}
			if testCase.wantRunes > 0 && len([]rune(got)) != testCase.wantRunes {
				t.Fatalf("error text has %d runes, want %d: %q", len([]rune(got)), testCase.wantRunes, got)
			}
			for _, want := range testCase.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("error text %q missing %q", got, want)
				}
			}
			for _, unwanted := range testCase.wantMissing {
				if strings.Contains(got, unwanted) {
					t.Fatalf("error text %q contains %q", got, unwanted)
				}
			}
		})
	}
}

func TestReadTranscriptEmitsEveryErrorBeforeReplyAndAdvancesCursor(t *testing.T) {
	lines := []string{
		"{\"type\":\"ERROR_MESSAGE\",\"error\":\"API error (attempt 1): EOF\"}\n",
		"{\"type\":\"ERROR_MESSAGE\",\"error\":\"API error (attempt 2): timeout\"}\n",
		"{\"type\":\"PLANNER_RESPONSE\",\"content\":\"recovered\"}\n",
	}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path, lines...)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(result.Events))
	for _, event := range result.Events {
		kinds = append(kinds, event.Kind)
	}
	wantKinds := []string{EventError, EventError, EventReply}
	if strings.Join(kinds, ",") != strings.Join(wantKinds, ",") {
		t.Fatalf("event kinds = %v, want %v", kinds, wantKinds)
	}
	wantOffsets := []int64{0, int64(len(lines[0])), int64(len(lines[0]) + len(lines[1]))}
	for index, want := range wantOffsets {
		if result.Events[index].Offset != want {
			t.Fatalf("event %d offset = %d, want %d", index, result.Events[index].Offset, want)
		}
	}
	if result.Events[0].Text != "API error (attempt 1): EOF" ||
		result.Events[1].Text != "API error (attempt 2): timeout" ||
		result.Events[2].Text != "recovered" {
		t.Fatalf("events = %+v", result.Events)
	}
	wantNextOffset := int64(len(strings.Join(lines, "")))
	if result.NextOffset != wantNextOffset {
		t.Fatalf("next offset = %d, want %d", result.NextOffset, wantNextOffset)
	}
	unchanged, err := ReadTranscript(path, result.NextFileID, result.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged.Events) != 0 {
		t.Fatalf("cursor reread events = %+v, want none", unchanged.Events)
	}

	nextLine := "{\"type\":\"PLANNER_RESPONSE\",\"content\":\"next\"}\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(nextLine); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := ReadTranscript(path, result.NextFileID, result.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Events) != 1 || next.Events[0].Kind != EventReply || next.Events[0].Text != "next" {
		t.Fatalf("next events = %+v", next.Events)
	}
	if next.Events[0].Offset != wantNextOffset {
		t.Fatalf("next event offset = %d, want %d", next.Events[0].Offset, wantNextOffset)
	}
}

func TestTranscriptPathRejectsTraversal(t *testing.T) {
	for _, id := range []string{"", "../escape", "a/b", ".", "..", "a b", "a\\b", "-flag", "--help"} {
		if _, err := TranscriptPath(t.TempDir(), id); err == nil {
			t.Fatalf("conversation id %q must be rejected", id)
		}
	}
	if _, err := TranscriptPath(t.TempDir(), "0f5b4a8e-1c2d_3e4f"); err != nil {
		t.Fatalf("safe id rejected: %v", err)
	}
}

func TestDefaultCLIAppDataDirUsesOverrideAndCLIDefault(t *testing.T) {
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	t.Setenv("ANTIGRAVITY_CLI_APP_DATA_DIR", "/tmp/custom-agy-cli")
	if got := DefaultCLIAppDataDir(); got != "/tmp/custom-agy-cli" {
		t.Fatalf("DefaultCLIAppDataDir override = %q", got)
	}

	t.Setenv("ANTIGRAVITY_CLI_APP_DATA_DIR", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".gemini", "antigravity-cli")
	if got := DefaultCLIAppDataDir(); got != want {
		t.Fatalf("DefaultCLIAppDataDir = %q, want %q", got, want)
	}
	if got := DefaultAppDataDir(); got != filepath.Join(home, ".gemini", "antigravity") {
		t.Fatalf("DefaultAppDataDir changed = %q", got)
	}
}

func TestTranscriptObserverIncrementalReadsAndDiscontinuity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "第一问"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "第一答"}),
	)
	observer := NewTranscriptObserver(path)
	baseline, err := observer.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	if baseline.TurnActive || baseline.LatestReply != "第一答" || len(baseline.RecentMessages) != 2 {
		t.Fatalf("baseline = %+v", baseline)
	}

	appendTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "第二问"}),
	)
	observed, err := observer.Observe(baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if observed.Discontinuous || !observed.TurnActive || len(observed.Events) != 1 ||
		observed.Events[0].Kind != EventTurnInput || observed.Events[0].Text != "第二问" {
		t.Fatalf("first observe = %+v", observed)
	}

	appendTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "第二答"}),
	)
	finished, err := observer.Observe(observed.NextFileID, observed.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Discontinuous || finished.TurnActive || len(finished.Events) != 1 ||
		finished.Events[0].Kind != EventReply || finished.Events[0].Text != "第二答" {
		t.Fatalf("finished observe = %+v", finished)
	}

	replacement := filepath.Join(dir, "replacement.jsonl")
	writeTranscript(t, replacement,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "轮换后"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "轮换答复"}),
	)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	rotated, err := observer.Observe(finished.NextFileID, finished.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.Discontinuous || rotated.TurnActive || len(rotated.Events) != 2 {
		t.Fatalf("rotated observe = %+v", rotated)
	}
	rebuilt, err := observer.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.LatestReply != "轮换答复" || len(rebuilt.RecentMessages) != 2 {
		t.Fatalf("rebuilt baseline = %+v", rebuilt)
	}

	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "截断"}),
	)
	truncated, err := observer.Observe(rebuilt.FileID, rebuilt.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated.Discontinuous || len(truncated.Events) != 1 || truncated.Events[0].Text != "截断" {
		t.Fatalf("truncated observe = %+v", truncated)
	}
}

func TestTranscriptTurnActiveTracksExternalTurnLifecycle(t *testing.T) {
	t.Run("user input and tool progress settle on final reply", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		writeTranscript(t, path,
			transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "执行任务"}),
			transcriptJSONLine(t, map[string]any{
				"type": "PLANNER_RESPONSE", "content": "处理中",
				"tool_calls": []any{map[string]any{"name": "update_focus", "args": map[string]any{"focus": "检查仓库"}}},
			}),
		)
		observer := NewTranscriptObserver(path)
		baseline, err := observer.Baseline()
		if err != nil {
			t.Fatal(err)
		}
		if !baseline.TurnActive {
			t.Fatalf("baseline = %+v, want active unfinished turn", baseline)
		}
		appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "最终答复",
		}))
		observed, err := observer.Observe(baseline.FileID, baseline.Offset)
		if err != nil {
			t.Fatal(err)
		}
		if observed.TurnActive {
			t.Fatalf("observed = %+v, want settled turn", observed)
		}
		if len(observed.Events) != 1 || observed.Events[0].Kind != EventReply {
			t.Fatalf("events = %+v, want final reply", observed.Events)
		}
	})

	t.Run("generic running task blocks until done", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		writeTranscript(t, path, transcriptJSONLine(t, map[string]any{
			"type": "USER_INPUT", "content": "运行后台任务",
		}), transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}))
		observer := NewTranscriptObserver(path)
		baseline, err := observer.Baseline()
		if err != nil {
			t.Fatal(err)
		}
		if !baseline.TurnActive || len(baseline.ActiveTasks) != 1 {
			t.Fatalf("baseline = %+v, want active task", baseline)
		}
		appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "DONE", "content": "Task \"task-a\" cancelled.",
		}), transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "已停止任务",
		}))
		observed, err := observer.Observe(baseline.FileID, baseline.Offset)
		if err != nil {
			t.Fatal(err)
		}
		if observed.TurnActive || len(observed.ActiveTasks) != 0 {
			t.Fatalf("observed = %+v, want task cleared and turn settled", observed)
		}
	})

	t.Run("standalone generic task settles on done", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		writeTranscript(t, path, transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-b",
		}))
		observer := NewTranscriptObserver(path)
		baseline, err := observer.Baseline()
		if err != nil {
			t.Fatal(err)
		}
		if !baseline.TurnActive {
			t.Fatalf("baseline = %+v, want blocking task active", baseline)
		}
		appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "DONE", "content": "Task \"task-b\" cancelled.",
		}))
		observed, err := observer.Observe(baseline.FileID, baseline.Offset)
		if err != nil {
			t.Fatal(err)
		}
		if observed.TurnActive {
			t.Fatalf("observed = %+v, want settled task-only turn", observed)
		}
	})
}

func TestTranscriptErrorSettlesUnfinishedTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "USER_INPUT", "content": "会失败的任务",
	}))
	observer := NewTranscriptObserver(path)
	baseline, err := observer.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	if !baseline.TurnActive {
		t.Fatalf("baseline = %+v, want unfinished turn active", baseline)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "ERROR_MESSAGE", "error": "provider failed",
	}))
	failed, err := observer.Observe(baseline.FileID, baseline.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if failed.TurnActive {
		t.Fatalf("observed = %+v, error must close unfinished turn", failed)
	}
	if len(failed.Events) != 1 || failed.Events[0].Kind != EventError ||
		failed.Events[0].Text != "provider failed" {
		t.Fatalf("events = %+v, want error event with text", failed.Events)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "content": "重试中",
		"tool_calls": []any{
			map[string]any{"name": "update_focus", "args": map[string]any{"focus": "重试"}},
		},
	}))
	retried, err := observer.Observe(failed.NextFileID, failed.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if !retried.TurnActive {
		t.Fatalf("observed = %+v, retry progress must reopen turn", retried)
	}
}

func TestReadTranscriptPreservesMultilineMarkdownAndIgnoresSystemMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	replyBody := "## Summary\n\n- item 1\n- item 2\n\n```go\nfunc main() {\n\tprintln(\"ok\")\n}\n```\n\ntoken=secret123"
	replyJSON, err := json.Marshal(map[string]any{"type": "PLANNER_RESPONSE", "content": replyBody})
	if err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, path,
		"{\"type\":\"USER_INPUT\",\"content\":\"question\"}\n",
		"{\"type\":\"SYSTEM_MESSAGE\",\"content\":\"mid-turn system note\"}\n",
		string(replyJSON)+"\n",
	)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 || result.Events[0].Kind != EventTurnInput || result.Events[1].Kind != EventReply {
		t.Fatalf("events = %+v, want only USER_INPUT and PLANNER_RESPONSE", result.Events)
	}
	got := result.Events[1].Text
	if !strings.Contains(got, "\n\n```go\nfunc main() {\n\tprintln(\"ok\")\n}\n```") {
		t.Fatalf("multiline markdown formatting collapsed: %q", got)
	}
	if strings.Contains(got, "secret123") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("secret in multiline reply not redacted: %q", got)
	}
}

func TestCleanAntigravityUserInput(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "plain input stays unchanged",
			raw:  "[WeClaw/飞书] 请总结",
			want: "[WeClaw/飞书] 请总结",
		},
		{
			name: "extracts user request and strips host wrappers",
			raw: "<SYSTEM_MESSAGE>internal note</SYSTEM_MESSAGE>\n" +
				"<USER_REQUEST>\n[WeClaw/飞书] 对比表格\n第二行\n</USER_REQUEST>\n" +
				"<ADDITIONAL_METADATA>workspace=/tmp/demo</ADDITIONAL_METADATA>\n" +
				"<USER_SETTINGS_CHANGE>model=x</USER_SETTINGS_CHANGE>\n" +
				"<CONTEXT_SUMMARY>hidden summary</CONTEXT_SUMMARY>",
			want: "[WeClaw/飞书] 对比表格\n第二行",
		},
		{
			name: "request tag is case insensitive and multiline",
			raw:  "<user_request>\n第一行\n\n第二行\n</user_request>",
			want: "第一行\n\n第二行",
		},
		{
			name: "pure image upload becomes placeholder",
			raw: "<USER_REQUEST>\n   \n</USER_REQUEST>\n" +
				"<ADDITIONAL_METADATA>The user has uploaded 2 image(s).</ADDITIONAL_METADATA>",
			want: "[已发送 2 张图片]",
		},
		{
			name: "text with images appends image suffix",
			raw: "<USER_REQUEST>看看这张图</USER_REQUEST>\n" +
				"<ADDITIONAL_METADATA>The user has uploaded 1 images.</ADDITIONAL_METADATA>",
			want: "看看这张图\n\n[附 1 张图片]",
		},
		{
			name: "pure host system payload is skipped",
			raw: "<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>\n" +
				"<USER_SETTINGS_CHANGE>settings</USER_SETTINGS_CHANGE>\n" +
				"<CONTEXT_SUMMARY>summary</CONTEXT_SUMMARY>\n" +
				"<SYSTEM_MESSAGE>system</SYSTEM_MESSAGE>",
			want: "",
		},
		{
			name: "strips wrappers but keeps real text",
			raw: "真实问题\n<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>\n" +
				"<SYSTEM_MESSAGE>system</SYSTEM_MESSAGE>",
			want: "真实问题",
		},
		{
			name: "preserves feishu marker outside request",
			raw:  "[WeClaw/飞书]\n<USER_REQUEST>问题</USER_REQUEST>",
			want: "[WeClaw/飞书] 问题",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := cleanAntigravityUserInput(testCase.raw); got != testCase.want {
				t.Fatalf("cleanAntigravityUserInput() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestReadTranscriptCleansWrappedUserInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "USER_INPUT",
			"content": "<USER_REQUEST>\n[WeClaw/飞书] 真实问题\n</USER_REQUEST>\n" +
				"<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>",
		}),
		transcriptJSONLine(t, map[string]any{
			"type":    "USER_INPUT",
			"content": "<ADDITIONAL_METADATA>only metadata</ADDITIONAL_METADATA>",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "ok"}),
	)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 2 ||
		result.Events[0].Kind != EventTurnInput ||
		result.Events[0].Text != "[WeClaw/飞书] 真实问题" ||
		!result.Events[0].FromFeishu ||
		result.Events[1].Kind != EventReply ||
		result.Events[1].Text != "ok" {
		t.Fatalf("events = %+v", result.Events)
	}
}

func TestReadTranscriptAndBaselineSkipOversizedLineWithoutLivelock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	oversized := "{\"type\":\"TOOL_RESULT\",\"content\":\"" + strings.Repeat("x", maxTranscriptChunk+1024) + "\"}\n"
	tail := "{\"type\":\"PLANNER_RESPONSE\",\"content\":\"after-oversized\"}\n"
	writeTranscript(t, path, oversized, tail)

	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if !baseline.HasHistory || baseline.LatestReply != "after-oversized" || baseline.Offset != int64(len(oversized)+len(tail)) {
		t.Fatalf("baseline = %+v, want oversized line skipped to tail", baseline)
	}

	first, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if first.NextOffset != int64(len(oversized)) {
		t.Fatalf("first.NextOffset = %d, want %d", first.NextOffset, len(oversized))
	}
	second, err := ReadTranscript(path, first.NextFileID, first.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Events) != 1 || second.Events[0].Text != "after-oversized" {
		t.Fatalf("second.Events = %+v, want after-oversized", second.Events)
	}
}

func transcriptJSONLine(t *testing.T, value any) string {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(payload) + "\n"
}

func appendTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Join(lines, "")); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadTranscriptTracksBackgroundTaskAndDowngradesIntermediateReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "运行开发服务器"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": 1, "content": "启动后台任务",
			"tool_calls": []any{
				map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "npm run dev", "IsDaemon": false}},
			},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "step_index": 2, "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "> ⏳ 正在执行..."}),
	)
	result, state, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ActiveTasks) != 1 || result.ActiveTasks[0].ID != "task-a" ||
		result.ActiveTasks[0].Kind != BackgroundTaskKindTask || result.ActiveTasks[0].Daemon {
		t.Fatalf("active tasks = %+v", result.ActiveTasks)
	}
	for _, event := range result.Events {
		if event.Kind == EventReply {
			t.Fatalf("intermediate announcement became a reply: %+v", event)
		}
	}
	if len(result.Events) != 4 || result.Events[3].Kind != EventProgress {
		t.Fatalf("events = %+v", result.Events)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Background command is still running after 30s.\n[Message] sender=task-a",
	}))
	waiting, waitingState, err := readTranscriptWithState(path, result.NextFileID, result.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiting.ActiveTasks) != 1 || waiting.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("running timeout must not delete the task: %+v", waiting.ActiveTasks)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Task id \"task-a\" finished with result: ok\n[Message] sender=task-a",
	}))
	finished, finishedState, err := readTranscriptWithState(path, waiting.NextFileID, waiting.NextOffset, waitingState)
	if err != nil {
		t.Fatal(err)
	}
	if len(finished.ActiveTasks) != 0 {
		t.Fatalf("finished task still active: %+v", finished.ActiveTasks)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "最终结果"}))
	final, _, err := readTranscriptWithState(path, finished.NextFileID, finished.NextOffset, finishedState)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Events) != 1 || final.Events[0].Kind != EventReply || final.Events[0].Text != "最终结果" {
		t.Fatalf("final events = %+v", final.Events)
	}
}

func TestReadTranscriptMatchesDaemonFlagByStepIndexAndValueForms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": 10, "content": "启动守护任务",
			"tool_calls": []any{
				map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "npm run dev", "IsDaemon": true}},
				map[string]any{"name": "schedule", "args": map[string]any{"Prompt": "1h", "is_daemon": "true"}},
			},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "step_index": 12, "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-b\nTask Description: 1h",
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "step_index": 11, "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "两个守护任务已启动"}),
	)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ActiveTasks) != 2 || result.ActiveTasks[0].ID != "task-a" || result.ActiveTasks[1].ID != "task-b" {
		t.Fatalf("active tasks = %+v", result.ActiveTasks)
	}
	for _, task := range result.ActiveTasks {
		if !task.Daemon {
			t.Fatalf("daemon task flagged as blocking: %+v", task)
		}
	}
	if len(result.Events) == 0 || result.Events[len(result.Events)-1].Kind != EventReply {
		t.Fatalf("daemon tasks must not block replies: %+v", result.Events)
	}
}

func TestReadTranscriptDaemonFallbackWithoutStepIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "启动任务",
			"tool_calls": []any{
				map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "npm run dev", "IsDaemon": false}},
				map[string]any{"name": "schedule", "args": map[string]any{"Prompt": "in 1h", "is_daemon": true}},
			},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-b\nTask Description: in 1h",
		}),
	)
	result, err := ReadTranscript(path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ActiveTasks) != 2 {
		t.Fatalf("active tasks = %+v", result.ActiveTasks)
	}
	if result.ActiveTasks[0].ID != "task-a" || result.ActiveTasks[0].Daemon {
		t.Fatalf("run_command daemon mismatch: %+v", result.ActiveTasks)
	}
	if result.ActiveTasks[1].ID != "task-b" || !result.ActiveTasks[1].Daemon {
		t.Fatalf("schedule daemon mismatch: %+v", result.ActiveTasks)
	}
}

func TestReadTranscriptTracksSubagentCompletionAndManageSubagents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": 1, "content": "委派子代理",
			"tool_calls": []any{map[string]any{"name": "invoke_subagent", "args": map[string]any{}}},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Created the following subagent:\n{\"conversationId\":\"sub-1\",\"title\":\"Researcher\"}",
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Created the following subagent:\n{\"conversationId\":\"sub-2\",\"title\":\"Writer\"}",
		}),
	)
	first, state, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ActiveTasks) != 2 || first.ActiveTasks[0].Kind != BackgroundTaskKindSubagent {
		t.Fatalf("subagent tasks = %+v", first.ActiveTasks)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "step_index": 2, "content": "停止一个子代理",
		"tool_calls": []any{
			map[string]any{"name": "manage_subagents", "args": map[string]any{
				"Action": "kill", "ConversationIds": "[\"sub-1\"]",
			}},
		},
	}))
	killed, killedState, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(killed.ActiveTasks) != 1 || killed.ActiveTasks[0].ID != "sub-2" {
		t.Fatalf("kill result = %+v", killed.ActiveTasks)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "PLANNER_RESPONSE", "step_index": 3, "content": "全部停止",
		"tool_calls": []any{
			map[string]any{"name": "manage_subagents", "args": map[string]any{"Action": "KILL_ALL"}},
		},
	}))
	allKilled, allKilledState, err := readTranscriptWithState(path, killed.NextFileID, killed.NextOffset, killedState)
	if err != nil {
		t.Fatal(err)
	}
	if len(allKilled.ActiveTasks) != 0 {
		t.Fatalf("kill_all result = %+v", allKilled.ActiveTasks)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "子代理已收敛"}))
	final, _, err := readTranscriptWithState(path, allKilled.NextFileID, allKilled.NextOffset, allKilledState)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Events) != 1 || final.Events[0].Kind != EventReply {
		t.Fatalf("final events = %+v", final.Events)
	}
}

func TestReadTranscriptSubagentCompletionArrivesAsSystemMessageSender(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Created the following subagent:\n{\"conversationId\":\"sub-1\"}",
		}),
	)
	first, state, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ActiveTasks) != 1 {
		t.Fatalf("active tasks = %+v", first.ActiveTasks)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "<SYSTEM_MESSAGE>\n[Message] sender=sub-1\n## 调查结果\n- 已完成",
	}))
	done, doneState, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(done.ActiveTasks) != 0 || len(done.Events) != 0 {
		t.Fatalf("subagent completion = tasks %+v events %+v", done.ActiveTasks, done.Events)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "汇总完成"}))
	final, _, err := readTranscriptWithState(path, done.NextFileID, done.NextOffset, doneState)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Events) != 1 || final.Events[0].Kind != EventReply {
		t.Fatalf("final events = %+v", final.Events)
	}
}

func TestReadTranscriptIgnoresOrdinaryConversationIDs(t *testing.T) {
	plannerLine := func(step int, tool string, args map[string]any) string {
		return transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": step, "content": "执行工具",
			"tool_calls": []any{map[string]any{"name": tool, "args": args}},
		})
	}
	genericLine := func(step int, status, content string) string {
		return transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "step_index": step, "status": status, "content": content,
		})
	}
	cases := []struct {
		name  string
		lines []string
	}{
		{
			name: "running read_file output",
			lines: []string{
				genericLine(2, "RUNNING", "read_file output: {\"conversationId\":\"ordinary-id\"}"),
			},
		},
		{
			name: "running grep output",
			lines: []string{
				genericLine(2, "RUNNING", "grep output: {\"conversationId\":\"ordinary-id\"}"),
			},
		},
		{
			name: "running run_command output",
			lines: []string{
				genericLine(2, "RUNNING", "run_command output: {\"conversationId\":\"ordinary-id\"}"),
			},
		},
		{
			name: "done output",
			lines: []string{
				genericLine(2, "DONE", "finished: {\"conversationId\":\"ordinary-id\"}"),
			},
		},
		{
			name: "step indexed creator marker with run_command planner call",
			lines: []string{
				plannerLine(1, "run_command", map[string]any{"CommandLine": "echo hi"}),
				genericLine(2, "RUNNING", "Created the following subagent:\n{\"conversationId\":\"ordinary-id\"}"),
			},
		},
		{
			name: "step indexed invoke_subagent without creator marker",
			lines: []string{
				plannerLine(1, "invoke_subagent", map[string]any{}),
				genericLine(2, "RUNNING", "tool output: {\"conversationId\":\"ordinary-id\"}"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			lines := append([]string{}, tc.lines...)
			lines = append(lines, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "最终结果"}))
			writeTranscript(t, path, lines...)
			result, err := ReadTranscript(path, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range result.ActiveTasks {
				if task.Kind == BackgroundTaskKindSubagent {
					t.Fatalf("ordinary output registered as subagent: %+v", result.ActiveTasks)
				}
			}
			if len(result.ActiveTasks) != 0 {
				t.Fatalf("active tasks = %+v", result.ActiveTasks)
			}
			last := result.Events[len(result.Events)-1]
			if last.Kind != EventReply || last.Text != "最终结果" {
				t.Fatalf("final reply was blocked: %+v", result.Events)
			}
		})
	}
}

func TestReadTranscriptTaskCancellationPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}),
	)
	first, state, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ActiveTasks) != 1 {
		t.Fatalf("active tasks = %+v", first.ActiveTasks)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "GENERIC", "status": "DONE", "content": "Task \"task-a\" cancelled.",
	}))
	cancelled, _, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(cancelled.ActiveTasks) != 0 {
		t.Fatalf("generated cancellation kept task: %+v", cancelled.ActiveTasks)
	}

	path = filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-b",
		}),
	)
	first, state, err = readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Task id \"task-b\" was cancelled with result: stopped\n[Message] sender=task-b",
	}))
	cancelled, _, err = readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(cancelled.ActiveTasks) != 0 {
		t.Fatalf("system cancellation kept task: %+v", cancelled.ActiveTasks)
	}
}

func TestTranscriptServerRestartNoticeOnlyClearsFromSystemMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}),
	)
	first, state, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	appendTranscript(t, path,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "DONE",
			"content": "read_file output: All your subagents and background tasks have been stopped due to server restart.",
		}),
	)
	fromGeneric, genericState, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromGeneric.ActiveTasks) != 1 {
		t.Fatalf("generic log text must not clear tasks: %+v", fromGeneric.ActiveTasks)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type":    "SYSTEM_MESSAGE",
		"content": "All your subagents and background tasks have been stopped due to server restart.\n[Message] sender=server",
	}))
	restarted, restartedState, err := readTranscriptWithState(path, fromGeneric.NextFileID, fromGeneric.NextOffset, genericState)
	if err != nil {
		t.Fatal(err)
	}
	if len(restarted.ActiveTasks) != 0 {
		t.Fatalf("server restart must clear tasks: %+v", restarted.ActiveTasks)
	}
	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "重启后恢复"}))
	final, _, err := readTranscriptWithState(path, restarted.NextFileID, restarted.NextOffset, restartedState)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Events) != 1 || final.Events[0].Kind != EventReply {
		t.Fatalf("final events = %+v", final.Events)
	}
}

func TestReadBaselineReportsActiveTasksWithoutOverwritingLatestReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "问题"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "旧回答"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": 1, "content": "启动后台任务",
			"tool_calls": []any{
				map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "npm run dev", "IsDaemon": false}},
			},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "step_index": 2, "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "> ⏳ 等待后台任务"}),
	)
	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.LatestReply != "旧回答" {
		t.Fatalf("latest reply = %q, want the pre-background reply", baseline.LatestReply)
	}
	if len(baseline.ActiveTasks) != 1 || baseline.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("baseline active tasks = %+v", baseline.ActiveTasks)
	}
	if !baseline.HasHistory || baseline.Offset == 0 || baseline.FileID == "" {
		t.Fatalf("baseline = %+v", baseline)
	}
}

func TestReadBaselineCapturesUnfinishedTurnEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	lines := []string{
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "上一轮"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "上一轮答复"}),
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "当前轮"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "处理中",
			"tool_calls": []any{map[string]any{"name": "update_focus", "args": map[string]any{"focus": "梳理结构"}}},
		}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "> ⏳ 等待后台任务"}),
	}
	writeTranscript(t, path, lines...)
	wantTurnStart := int64(len(lines[0]) + len(lines[1]))

	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.LatestReply != "上一轮答复" {
		t.Fatalf("latest reply = %q, want previous completed turn", baseline.LatestReply)
	}
	if len(baseline.ActiveTasks) != 1 || baseline.ActiveTasks[0].ID != "task-a" || baseline.ActiveTasks[0].Daemon {
		t.Fatalf("active tasks = %+v", baseline.ActiveTasks)
	}
	if baseline.CurrentTurnStart != wantTurnStart {
		t.Fatalf("current turn start = %d, want %d", baseline.CurrentTurnStart, wantTurnStart)
	}
	if len(baseline.PendingEvents) != 3 {
		t.Fatalf("pending events = %+v", baseline.PendingEvents)
	}
	wantPending := []struct{ kind, text string }{
		{EventProgress, "处理中"},
		{EventFocus, "梳理结构"},
		{EventProgress, "> ⏳ 等待后台任务"},
	}
	for index, want := range wantPending {
		event := baseline.PendingEvents[index]
		if event.Kind != want.kind || strings.TrimSpace(event.Text) != want.text {
			t.Fatalf("pending event %d = %+v, want kind=%q text=%q", index, event, want.kind, want.text)
		}
	}
}

func TestReadBaselineOmitsPendingEventsAfterCompletedTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "问题"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "处理中",
			"tool_calls": []any{map[string]any{"name": "update_focus", "args": map[string]any{"focus": "梳理结构"}}},
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "完成答复"}),
	)
	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.LatestReply != "完成答复" {
		t.Fatalf("latest reply = %q", baseline.LatestReply)
	}
	if len(baseline.PendingEvents) != 0 || baseline.CurrentTurnStart != 0 {
		t.Fatalf("completed turn must not expose pending events: baseline = %+v", baseline)
	}
	if len(baseline.ActiveTasks) != 0 {
		t.Fatalf("active tasks = %+v", baseline.ActiveTasks)
	}
}

func TestReadBaselineCapsPendingEventsKeepingLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	lines := []string{
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "长轮次"}),
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
		}),
	}
	for index := 1; index <= 30; index++ {
		lines = append(lines, transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "progress-" + strconv.Itoa(index),
		}))
	}
	writeTranscript(t, path, lines...)

	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.CurrentTurnStart != 0 {
		t.Fatalf("current turn start = %d, want 0", baseline.CurrentTurnStart)
	}
	if len(baseline.PendingEvents) != maxBaselinePendingEvents {
		t.Fatalf("pending events = %d, want %d", len(baseline.PendingEvents), maxBaselinePendingEvents)
	}
	first := baseline.PendingEvents[0]
	last := baseline.PendingEvents[len(baseline.PendingEvents)-1]
	if first.Text != "progress-7" || last.Text != "progress-30" {
		t.Fatalf("pending window = %q .. %q, want progress-7 .. progress-30", first.Text, last.Text)
	}
}

func TestReadBaselineKeepsToolEventsOutOfPendingEvents(t *testing.T) {
	t.Run("mixed tool marker and 24 visible progress events", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		lines := []string{
			transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "工具轮次"}),
			transcriptJSONLine(t, map[string]any{
				"type": "GENERIC", "status": "RUNNING",
				"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
			}),
			transcriptJSONLine(t, map[string]any{
				"type": "PLANNER_RESPONSE", "content": "",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}}},
			}),
		}
		for index := 1; index <= 24; index++ {
			lines = append(lines, transcriptJSONLine(t, map[string]any{
				"type": "PLANNER_RESPONSE", "content": "visible-" + strconv.Itoa(index),
			}))
		}
		writeTranscript(t, path, lines...)

		baseline, err := ReadBaseline(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline.PendingEvents) != 24 {
			t.Fatalf("pending events = %+v, want 24 visible progress events", baseline.PendingEvents)
		}
		for index, event := range baseline.PendingEvents {
			if event.Kind == EventTool {
				t.Fatalf("tool event leaked into pending events: %+v", baseline.PendingEvents)
			}
			want := "visible-" + strconv.Itoa(index+1)
			if event.Kind != EventProgress || event.Text != want {
				t.Fatalf("pending event %d = %+v, want progress %q", index, event, want)
			}
		}
	})

	t.Run("tool-only active turn has no pending events", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		writeTranscript(t, path,
			transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "只调用工具"}),
			transcriptJSONLine(t, map[string]any{
				"type": "GENERIC", "status": "RUNNING",
				"content": "Tool is running as a background task with task id: task-a\nTask Description: npm run dev",
			}),
			transcriptJSONLine(t, map[string]any{
				"type": "PLANNER_RESPONSE", "content": "",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}}},
			}),
		)
		baseline, err := ReadBaseline(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline.PendingEvents) != 0 || baseline.CurrentTurnStart != 0 {
			t.Fatalf("tool-only turn must not expose pending events: %+v", baseline)
		}
		if len(baseline.ActiveTasks) != 1 || baseline.ActiveTasks[0].Daemon {
			t.Fatalf("tool-only active turn must keep its blocking task: %+v", baseline.ActiveTasks)
		}
	})
}

func TestReadTranscriptWithStateRebuildsPrefixSkipsOversizedAndResetsOnRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	oversized := transcriptJSONLine(t, map[string]any{
		"type": "TOOL_RESULT", "content": strings.Repeat("x", maxTranscriptChunk+1024),
	})
	writeTranscript(t, path,
		oversized,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "等待中"}),
	)
	skipped, _, err := readTranscriptWithState(path, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if skipped.NextOffset != int64(len(oversized)) {
		t.Fatalf("oversized line cursor = %d, want %d", skipped.NextOffset, len(oversized))
	}
	first, state, err := readTranscriptWithState(path, skipped.NextFileID, skipped.NextOffset, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ActiveTasks) != 1 || first.ActiveTasks[0].ID != "task-a" {
		t.Fatalf("active tasks = %+v", first.ActiveTasks)
	}
	if len(first.Events) != 1 || first.Events[0].Kind != EventProgress {
		t.Fatalf("events = %+v", first.Events)
	}

	rebuilt, rebuiltState, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Discontinuous || len(rebuilt.Events) != 0 || len(rebuilt.ActiveTasks) != 1 || rebuiltState == nil {
		t.Fatalf("rebuilt = %+v", rebuilt)
	}

	cached, cachedState, err := readTranscriptWithState(path, first.NextFileID, first.NextOffset, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached.Events) != 0 || len(cached.ActiveTasks) != 1 {
		t.Fatalf("cached = %+v", cached)
	}

	appendTranscript(t, path, transcriptJSONLine(t, map[string]any{
		"type": "SYSTEM_MESSAGE", "content": "Task id \"task-a\" finished with result: ok",
	}))
	finished, finishedState, err := readTranscriptWithState(path, cached.NextFileID, cached.NextOffset, cachedState)
	if err != nil {
		t.Fatal(err)
	}
	if len(finished.ActiveTasks) != 0 {
		t.Fatalf("finished tasks = %+v", finished.ActiveTasks)
	}

	replacement := filepath.Join(dir, "replacement.jsonl")
	writeTranscript(t, replacement,
		transcriptJSONLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-b",
		}),
	)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	rotated, rotatedState, err := readTranscriptWithState(path, finished.NextFileID, finished.NextOffset, finishedState)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.Discontinuous || len(rotated.ActiveTasks) != 1 || rotated.ActiveTasks[0].ID != "task-b" {
		t.Fatalf("rotated = %+v", rotated)
	}

	writeTranscript(t, path, transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "短文件"}))
	truncated, _, err := readTranscriptWithState(path, rotated.NextFileID, rotated.NextOffset, rotatedState)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated.Discontinuous || len(truncated.Events) != 1 || truncated.Events[0].Text != "短文件" {
		t.Fatalf("truncated = %+v", truncated)
	}
	if len(truncated.ActiveTasks) != 0 {
		t.Fatalf("truncated tasks = %+v", truncated.ActiveTasks)
	}
}

func TestReadBaselineExtractsRecentMessagesInOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTranscript(t, path,
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "第一问"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "第一答"}),
		transcriptJSONLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "",
			"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "echo secret-output"}}},
		}),
		transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "第二问"}),
		transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "第二答"}),
	)
	baseline, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.RecentMessages) != 4 {
		t.Fatalf("recent messages = %+v, want 4", baseline.RecentMessages)
	}
	want := []struct {
		role string
		text string
	}{
		{"user", "第一问"},
		{"assistant", "第一答"},
		{"user", "第二问"},
		{"assistant", "第二答"},
	}
	for index, entry := range want {
		message := baseline.RecentMessages[index]
		if message.Role != entry.role || message.Text != entry.text {
			t.Fatalf("recent message %d = %+v, want %+v", index, message, entry)
		}
	}
	for _, message := range baseline.RecentMessages {
		if strings.Contains(message.Text, "secret-output") {
			t.Fatalf("tool payload leaked into recent messages: %+v", baseline.RecentMessages)
		}
	}
	if len(baseline.PendingEvents) != 0 {
		t.Fatalf("completed turn must not expose pending events: %+v", baseline.PendingEvents)
	}
}

func TestReadBaselineCapsRecentMessagesAndBytes(t *testing.T) {
	t.Run("20 message cap keeps latest", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		var lines []string
		for index := 1; index <= 15; index++ {
			lines = append(lines,
				transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "问-" + strconv.Itoa(index)}),
				transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "答-" + strconv.Itoa(index)}),
			)
		}
		writeTranscript(t, path, lines...)
		baseline, err := ReadBaseline(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline.RecentMessages) != maxBaselineRecentMessages {
			t.Fatalf("recent messages = %d, want %d", len(baseline.RecentMessages), maxBaselineRecentMessages)
		}
		first := baseline.RecentMessages[0]
		last := baseline.RecentMessages[len(baseline.RecentMessages)-1]
		if first.Role != "user" || first.Text != "问-6" || last.Role != "assistant" || last.Text != "答-15" {
			t.Fatalf("recent window = %+v .. %+v, want 问-6 .. 答-15", first, last)
		}
	})

	t.Run("256 KiB byte budget trims oldest", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		chunk := strings.Repeat("a", 100<<10)
		var lines []string
		for index := 1; index <= 4; index++ {
			lines = append(lines,
				transcriptJSONLine(t, map[string]any{"type": "USER_INPUT", "content": "问-" + strconv.Itoa(index) + chunk}),
				transcriptJSONLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "答-" + strconv.Itoa(index) + chunk}),
			)
		}
		writeTranscript(t, path, lines...)
		baseline, err := ReadBaseline(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline.RecentMessages) == 0 {
			t.Fatal("byte budget must keep at least the latest message")
		}
		total := 0
		for _, message := range baseline.RecentMessages {
			total += len(message.Text)
		}
		if total > maxBaselineRecentBytes {
			t.Fatalf("recent bytes = %d, want <= %d", total, maxBaselineRecentBytes)
		}
		last := baseline.RecentMessages[len(baseline.RecentMessages)-1]
		if last.Role != "assistant" || !strings.HasPrefix(last.Text, "答-4") {
			t.Fatalf("latest message was not kept: %+v", last)
		}
	})
}

func TestRedactTranscriptSecretsMatchesLegacyPatterns(t *testing.T) {
	legacyPatterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)(token|secret|password|api[_-]?key|authorization)\s*[:=]\s*\S+`),
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._-]+`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`),
	}
	legacyRedact := func(text string) string {
		for _, pattern := range legacyPatterns {
			text = pattern.ReplaceAllString(text, "[redacted]")
		}
		return text
	}

	for _, testCase := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "mixed case key-value keywords",
			input: "TOKEN=abc Secret:def PassWord = ghi ApiKey=xyz",
			want:  "[redacted] [redacted] [redacted] [redacted]",
		},
		{
			name:  "api and authorization variants",
			input: "api_key: one api-key=two Authorization: three",
			want:  "[redacted] [redacted] [redacted]",
		},
		{
			name:  "whitespace and newline separators",
			input: "token\n:\nvalue secret\t=\tother",
			want:  "[redacted] [redacted]",
		},
		{
			name:  "value contains colons and equals",
			input: "token: abc:def=ghi next",
			want:  "[redacted] next",
		},
		{
			name:  "embedded keyword-like value is consumed once",
			input: "token:secret:inner",
			want:  "[redacted]",
		},
		{
			name:  "consecutive sensitive values",
			input: "token:one token:two secret:three",
			want:  "[redacted] [redacted] [redacted]",
		},
		{
			name:  "suffix keyword without word boundary",
			input: "myToken=abc",
			want:  "my[redacted]",
		},
		{
			name:  "trailing bare token colon",
			input: "keep token:",
			want:  "keep token:",
		},
		{
			name:  "trailing bare secret equals with spaces",
			input: "keep secret=   ",
			want:  "keep secret=   ",
		},
		{
			name:  "non-ASCII whitespace does not separate keyword",
			input: "token\u00a0: value",
			want:  "token\u00a0: value",
		},
		{
			name:  "non-ASCII whitespace is consumed as value",
			input: "token: \u00a0value",
			want:  "[redacted]",
		},
		{
			name:  "bearer mixed case and multiple whitespace",
			input: "bEaReR \t\n abc_DEF-1.2 end",
			want:  "[redacted] end",
		},
		{
			name:  "bearer without value stays unchanged",
			input: "bearer   ",
			want:  "bearer   ",
		},
		{
			name:  "bearer requires token value byte",
			input: "Bearer : x",
			want:  "Bearer : x",
		},
		{
			name:  "bearer consumes allowed value bytes only",
			input: "bearer a.b_c-D9!",
			want:  "[redacted]!",
		},
		{
			name:  "sk length seven stays unchanged",
			input: "sk-1234567",
			want:  "sk-1234567",
		},
		{
			name:  "sk length eight is redacted",
			input: "sk-12345678",
			want:  "[redacted]",
		},
		{
			name:  "sk with alphanumeric prefix stays unchanged",
			input: "ask-12345678",
			want:  "ask-12345678",
		},
		{
			name:  "sk with underscore prefix stays unchanged",
			input: "_sk-12345678",
			want:  "_sk-12345678",
		},
		{
			name:  "sk after hyphen has word boundary",
			input: "x-sk-12345678",
			want:  "x-[redacted]",
		},
		{
			name:  "sk allows hyphen and underscore in value",
			input: "sk-ab_cd-ef12!",
			want:  "[redacted]!",
		},
		{
			name:  "sk boundary applies per occurrence",
			input: "ask-12345678 sk-12345678",
			want:  "ask-12345678 [redacted]",
		},
		{
			name:  "all passes run in legacy order",
			input: "sk-12345678 token=abc bearer xyz",
			want:  "[redacted] [redacted] [redacted]",
		},
		{
			name:  "bearer consumes embedded sk token",
			input: "bearer sk-12345678",
			want:  "[redacted]",
		},
		{
			name:  "key-value consumes embedded sk token",
			input: "token=sk-12345678",
			want:  "[redacted]",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := redactTranscriptSecrets(testCase.input)
			if got != testCase.want {
				t.Fatalf("redactTranscriptSecrets(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
			if legacy := legacyRedact(testCase.input); got != legacy {
				t.Fatalf("redactTranscriptSecrets(%q) = %q, legacy = %q", testCase.input, got, legacy)
			}
		})
	}
}

func TestRedactTranscriptSecretsLargePayloads(t *testing.T) {
	const (
		payloadSize = 1<<20 + 256*1024
		maxDuration = 5 * time.Second
	)

	plain := strings.Repeat("a", payloadSize)
	start := time.Now()
	if got := redactTranscriptSecrets(plain); got != plain {
		t.Fatalf("plain payload changed: len = %d, want %d", len(got), len(plain))
	}
	if elapsed := time.Since(start); elapsed > maxDuration {
		t.Fatalf("plain payload redaction took %s, want <= %s", elapsed, maxDuration)
	}

	unit := "token=secret a:b=c b sk-short Bearer abc "
	wantUnit := "[redacted] a:b=c b sk-short [redacted] "
	repeats := payloadSize/len(unit) + 1
	mixed := strings.Repeat(unit, repeats)
	want := strings.Repeat(wantUnit, repeats)
	if len(mixed) <= payloadSize {
		t.Fatalf("mixed payload len = %d, want > %d", len(mixed), payloadSize)
	}
	start = time.Now()
	if got := redactTranscriptSecrets(mixed); got != want {
		t.Fatalf("mixed payload redaction mismatch: got len %d, want len %d", len(got), len(want))
	}
	if elapsed := time.Since(start); elapsed > maxDuration {
		t.Fatalf("mixed payload redaction took %s, want <= %s", elapsed, maxDuration)
	}
}
