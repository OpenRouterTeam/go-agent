package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// checkTestTool is a minimal Tool stub for task-tool registration checks.
type checkTestTool struct {
	Tool
	name      string
	toolType  ToolType
	lifecycle ToolLifecycle
}

func (c checkTestTool) ToolName() string             { return c.name }
func (c checkTestTool) ToolType() ToolType           { return c.toolType }
func (c checkTestTool) ToolLifecycle() ToolLifecycle { return c.lifecycle }

type checkTestPlainTool struct {
	Tool
	name string
}

func (c checkTestPlainTool) ToolName() string   { return c.name }
func (c checkTestPlainTool) ToolType() ToolType { return ToolTypeRegular }

// Exact output of zod 4 toJSONSchema(TaskToolInputSchema, {target: 'draft-7'}).
const checkTestUpstreamSchema = `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"taskId":{"description":"Task id from a pending tool output.","type":"string"},"action":{"description":"'check' (default): progress views. 'steer': send guidance to the running task. 'result': the final result if settled, else current status. 'cancel': stop the task.","type":"string","enum":["check","steer","result","cancel"]},"view":{"description":"For action=check: 'status' (default) is a one-line state; 'logs' returns recent progress entries; 'transcript' returns full detail.","type":"string","enum":["status","logs","transcript"]},"tail":{"description":"For view=logs: how many recent entries. Default 20.","type":"integer","exclusiveMinimum":0,"maximum":200},"message":{"description":"For action=steer: the guidance to send.","type":"string"},"reason":{"description":"For action=cancel: why.","type":"string"},"params":{"description":"Extra parameters for the tool's custom check handler, when it declares one.","type":"object","propertyNames":{"type":"string"},"additionalProperties":{}}},"required":["taskId"],"additionalProperties":false}`

func checkTestNormalize(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTaskToolSchemaMatchesUpstream(t *testing.T) {
	var want any
	if err := json.Unmarshal([]byte(checkTestUpstreamSchema), &want); err != nil {
		t.Fatal(err)
	}
	if got := checkTestNormalize(t, TaskToolInputJSONSchema()); !reflect.DeepEqual(got, want) {
		t.Fatalf("schema mismatch:\n got %v\nwant %v", got, want)
	}
	// Fresh copy each call.
	a := TaskToolInputJSONSchema()
	a["type"] = "mutated"
	if TaskToolInputJSONSchema()["type"] != "object" {
		t.Fatal("schema must not be shared")
	}
}

func TestTaskToolAPIDefinition(t *testing.T) {
	def := BuildTaskToolAPIDefinition()
	if def.Type != components.ResponsesRequestToolUnionTypeFunction || def.ResponsesRequestToolFunction == nil {
		t.Fatalf("not a function tool: %+v", def)
	}
	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "function" || m["name"] != TaskToolName || m["description"] != TaskToolDescription {
		t.Fatalf("definition = %s", raw)
	}
	if v, ok := m["strict"]; !ok || v != nil {
		t.Fatalf("strict must be explicit null: %s", raw)
	}
	if TaskToolName != "task" {
		t.Fatal("reserved name drifted")
	}
}

func TestTaskToolInputParsing(t *testing.T) {
	in, err := ParseTaskToolInput(json.RawMessage(`{"taskId":"t-1","extra":"stripped"}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.TaskID != "t-1" || in.ActionOrDefault() != TaskToolActionCheck || in.ViewOrDefault() != TaskToolViewStatus || in.TailOrDefault() != 20 {
		t.Fatalf("defaults = %+v", in)
	}
	in, err = ParseTaskToolInput(json.RawMessage(`{"taskId":"t","action":"steer","view":"logs","tail":200,"message":"m","reason":"r","params":{"focus":"x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Action != TaskToolActionSteer || in.View != TaskToolViewLogs || *in.Tail != 200 || *in.Message != "m" || in.ReasonOrEmpty() != "r" || in.Params["focus"] != "x" {
		t.Fatalf("parsed = %+v", in)
	}
	for _, bad := range []string{
		`{}`,
		`{"taskId":1}`,
		`{"taskId":"t","action":"bogus"}`,
		`{"taskId":"t","view":"full"}`,
		`{"taskId":"t","tail":0}`,
		`{"taskId":"t","tail":201}`,
		`{"taskId":"t","tail":1.5}`,
		`{"taskId":"t","tail":"5"}`,
		`{"taskId":"t","message":5}`,
		`{"taskId":"t","params":[1]}`,
		`[]`,
		`null`,
		`not json`,
	} {
		if _, err := ParseTaskToolInput(json.RawMessage(bad)); !errors.Is(err, ErrInvalidTaskToolInput) {
			t.Errorf("%s: err = %v, want ErrInvalidTaskToolInput", bad, err)
		}
	}
}

func TestTaskToolNeedsTaskTool(t *testing.T) {
	var warnings []string
	prev := taskToolWarn
	taskToolWarn = func(msg string) { warnings = append(warnings, msg) }
	defer func() { taskToolWarn = prev }()

	longRunning := checkTestTool{name: "lr", toolType: ToolTypeRegular, lifecycle: ToolLifecycleBackground}
	deferred := checkTestTool{name: "d", toolType: ToolTypeRegular, lifecycle: ToolLifecycleDeferred}
	syncTool := checkTestTool{name: "sync", toolType: ToolTypeRegular, lifecycle: ToolLifecycleSync}
	plain := checkTestPlainTool{name: "plain"}
	collider := checkTestPlainTool{name: "task"}

	if !IsLongRunningTool(longRunning) || !IsLongRunningTool(deferred) || IsLongRunningTool(syncTool) || IsLongRunningTool(plain) {
		t.Fatal("IsLongRunningTool classification")
	}
	if !NeedsTaskTool([]Tool{longRunning, syncTool}) {
		t.Fatal("long-running tool present: task tool needed")
	}
	if NeedsTaskTool([]Tool{syncTool, plain}) {
		t.Fatal("no long-running tool: task tool not needed")
	}
	if NeedsTaskTool([]Tool{collider, syncTool}) || len(warnings) != 0 {
		t.Fatal("collision without long-running tools must not warn")
	}
	if NeedsTaskTool([]Tool{longRunning, collider}) {
		t.Fatal("collision must disable the built-in")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"task"`) {
		t.Fatalf("warnings = %v", warnings)
	}
	if !HasTaskToolNameCollision([]Tool{collider}) || HasTaskToolNameCollision([]Tool{longRunning}) {
		t.Fatal("HasTaskToolNameCollision")
	}
	server := checkTestTool{name: "task", toolType: ToolTypeServer}
	if HasTaskToolNameCollision([]Tool{server}) {
		t.Fatal("server tools have no function name; not a collision")
	}
}

func TestTaskToolResolveCheckConfig(t *testing.T) {
	if s, e := ResolveCheckConfig(nil); s != nil || e != nil {
		t.Fatal("nil config")
	}
	if s, e := ResolveCheckConfig(DefaultToolCheck()); s != nil || e != nil {
		t.Fatal("true form resolves to defaults")
	}
	schema := map[string]any{"type": "object"}
	s, e := ResolveCheckConfig(&ToolCheckConfig{Schema: schema, Execute: func(_ context.Context, p map[string]any, _ TurnContext) (any, error) { return p, nil }})
	if s["type"] != "object" || e == nil {
		t.Fatal("custom config not resolved")
	}
}

func checkTestTaskWithLogs(t *testing.T) *ToolTask {
	t.Helper()
	task := taskTestNew("call_start")
	task.AppendLog(map[string]any{"step": "downloading assets"}, "")
	task.AppendLog(map[string]any{"step": "rendering frames"}, "")
	return task
}

func TestTaskToolDefaultCheckStatusView(t *testing.T) {
	task := checkTestTaskWithLogs(t)
	res := DefaultCheckResult(TaskToolInput{TaskID: task.TaskID()}, task, DefaultCheckOptions{})
	if res["status"] != ToolTaskStatusWorking || res["toolName"] != "render_video" || res["mode"] != ToolTaskModeBackground || res["logCount"] != 2 {
		t.Fatalf("status view = %#v", res)
	}
	if last, _ := res["lastLog"].(map[string]any); last["step"] != "rendering frames" {
		t.Fatalf("lastLog = %#v", res["lastLog"])
	}
	if _, ok := res["elapsedMs"].(int64); !ok {
		t.Fatal("elapsedMs must be a number")
	}
	unknown := DefaultCheckResult(TaskToolInput{}, nil, DefaultCheckOptions{})
	if unknown["error"] != "unknown_task" {
		t.Fatalf("nil task = %#v", unknown)
	}
}

func TestTaskToolDefaultCheckLogsView(t *testing.T) {
	task := checkTestTaskWithLogs(t)
	tail := 1
	res := DefaultCheckResult(TaskToolInput{View: TaskToolViewLogs, Tail: &tail}, task, DefaultCheckOptions{})
	logs := res["logs"].([]TaskLogEntry)
	if len(logs) != 1 || logs[0].Data.(map[string]any)["step"] != "rendering frames" {
		t.Fatalf("logs = %#v", logs)
	}
	if _, ok := res["note"]; ok {
		t.Fatal("no note expected within budget")
	}

	// Budget drops from the OLDEST end, with a note.
	budgetTask := taskTestNew("c")
	budgetTask.AppendLog("aaaaaaaaaa", TaskLogKindText)
	budgetTask.AppendLog("bbbbbbbbbb", TaskLogKindText)
	budgetTask.AppendLog("cccccccccc", TaskLogKindText)
	res = DefaultCheckResult(TaskToolInput{View: TaskToolViewLogs}, budgetTask, DefaultCheckOptions{MaxTranscriptChars: 25})
	logs = res["logs"].([]TaskLogEntry)
	if len(logs) != 2 || logs[0].Data != "bbbbbbbbbb" {
		t.Fatalf("budgeted logs = %#v", logs)
	}
	if note, _ := res["note"].(string); !strings.Contains(note, "Truncated to the 2 most recent entries") {
		t.Fatalf("note = %q", res["note"])
	}

	// Newest alone over budget: returned truncated, never empty.
	big := taskTestNew("c")
	big.AppendLog(strings.Repeat("z", 100), TaskLogKindText)
	res = DefaultCheckResult(TaskToolInput{View: TaskToolViewLogs}, big, DefaultCheckOptions{MaxTranscriptChars: 20})
	logs = res["logs"].([]TaskLogEntry)
	if len(logs) != 1 || logs[0].Data != strings.Repeat("z", 8)+"…[truncated]" || logs[0].Seq != 1 {
		t.Fatalf("oversized newest = %#v", logs)
	}
	if _, ok := res["note"]; ok {
		t.Fatal("kept count equals entries count: no note")
	}
}

func TestTaskToolDefaultCheckTranscriptView(t *testing.T) {
	task := checkTestTaskWithLogs(t)
	res := DefaultCheckResult(TaskToolInput{View: TaskToolViewTranscript}, task, DefaultCheckOptions{})
	tr := res["transcript"].(string)
	if !strings.Contains(tr, "downloading assets") || !strings.Contains(tr, "rendering frames") {
		t.Fatalf("transcript = %q", tr)
	}
	res = DefaultCheckResult(TaskToolInput{View: TaskToolViewTranscript}, task, DefaultCheckOptions{MaxTranscriptChars: 30})
	if n := len([]rune(res["transcript"].(string))); n > 30 {
		t.Fatalf("transcript over budget: %d", n)
	}
}

func TestTaskToolPersistedCheckResult(t *testing.T) {
	poll := int64(60_000)
	pending := PendingAsyncTool{
		CallID: "call_d", TaskID: "ticket_c1", Name: "legal_review",
		Mode: ToolTaskModeDefer, Status: ToolTaskStatusWorking, StartedAt: 1_000,
		PollAfterMs: &poll,
	}
	res := persistedTaskCheckResultAt(TaskToolInput{}, pending, 4_000)
	if res["status"] != ToolTaskStatusWorking || res["mode"] != ToolTaskModeDefer || res["pollAfterMs"] != int64(60_000) || res["elapsedMs"] != int64(3_000) {
		t.Fatalf("status = %#v", res)
	}
	if _, ok := res["note"]; ok {
		t.Fatal("status view has no note")
	}
	res = PersistedTaskCheckResult(TaskToolInput{View: TaskToolViewTranscript}, pending)
	if res["transcript"] != "" || !strings.Contains(res["note"].(string), "external system") {
		t.Fatalf("transcript = %#v", res)
	}
	background := pending
	background.Mode = ToolTaskModeBackground
	res = PersistedTaskCheckResult(TaskToolInput{View: TaskToolViewTranscript}, background)
	if !strings.Contains(res["note"].(string), "previous process") {
		t.Fatalf("background transcript note = %q", res["note"])
	}

	res = PersistedTaskCheckResult(TaskToolInput{View: TaskToolViewLogs}, pending)
	if logs := res["logs"].([]map[string]any); len(logs) != 0 || res["note"] != "Full logs are not retained across processes." {
		t.Fatalf("logs = %#v", res)
	}
	withLog := pending
	withLog.LastLog = &PendingAsyncToolLastLog{At: 2_000, Text: "halfway"}
	withLog.Orphaned = true
	res = PersistedTaskCheckResult(TaskToolInput{View: TaskToolViewLogs}, withLog)
	logs := res["logs"].([]map[string]any)
	if len(logs) != 1 || logs[0]["data"] != "halfway" || logs[0]["at"] != int64(2_000) || res["lastLog"] != "halfway" || res["orphaned"] != true {
		t.Fatalf("logs with lastLog = %#v", res)
	}
	if res["note"] != "This task was detached; its result will not be delivered. Full logs are not retained across processes." {
		t.Fatalf("orphan note displaced: %q", res["note"])
	}
	res = PersistedTaskCheckResult(TaskToolInput{}, withLog)
	if res["note"] != "This task was detached; its result will not be delivered." {
		t.Fatalf("orphan status note = %q", res["note"])
	}
}

func TestTaskToolResultIfSettled(t *testing.T) {
	if TaskToolResultIfSettled(TaskToolInput{TaskID: "x"}, nil) != nil {
		t.Fatal("unknown task")
	}
	task := taskTestNew("c")
	if TaskToolResultIfSettled(TaskToolInput{TaskID: task.TaskID()}, task) != nil {
		t.Fatal("working task falls back to status view")
	}
	task.Complete(map[string]any{"url": "u"})
	res := TaskToolResultIfSettled(TaskToolInput{TaskID: task.TaskID()}, task)
	if res["status"] != "completed" || res["result"].(map[string]any)["url"] != "u" {
		t.Fatalf("completed = %#v", res)
	}
	failed := taskTestNew("f")
	failed.Fail("boom")
	res = TaskToolResultIfSettled(TaskToolInput{TaskID: failed.TaskID()}, failed)
	if res["status"] != "failed" || res["error"] != "boom" {
		t.Fatalf("failed = %#v", res)
	}
}

func TestTaskResultMessage(t *testing.T) {
	env := ToolTaskResultEnvelope{
		Tool: "render_video", TaskID: "task_1", CallID: "call_1",
		Status: ToolTaskOutcomeCompleted, Result: map[string]any{"url": "https://cdn/a&b.mp4"},
	}
	msg := BuildTaskResultMessage(env)
	if msg.EasyInputMessage == nil {
		t.Fatalf("not an easy input message: %+v", msg)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := TaskResultBoundary + "\n" + `{"type":"tool_task_result","tool":"render_video","taskId":"task_1","callId":"call_1","status":"completed","result":{"url":"https://cdn/a&b.mp4"}}`
	if m["role"] != "user" || m["content"] != want {
		t.Fatalf("message = %s", raw)
	}

	failed := EnvelopeFromSettled(SettledToolTask{CallID: "c", TaskID: "t", Name: "n", Status: ToolTaskOutcomeTimedOut, Error: "late"})
	content, err := TaskResultMessageContent(env, failed)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(content, "\n")
	if len(lines) != 3 || lines[0] != TaskResultBoundary || lines[2] != `{"type":"tool_task_result","tool":"n","taskId":"t","callId":"c","status":"timed_out","error":"late"}` {
		t.Fatalf("content = %q", content)
	}
}

func TestToolTaskAlreadySettledError(t *testing.T) {
	var err error = NewToolTaskAlreadySettledError("task_1", "call_1")
	if err.Error() != `Tool task "task_1" (call call_1) has already been settled` {
		t.Fatalf("message = %q", err.Error())
	}
	var target *ToolTaskAlreadySettledError
	if !errors.As(err, &target) || target.TaskID != "task_1" || target.CallID != "call_1" {
		t.Fatal("errors.As")
	}
}
