package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// Parity tests for upstream tests/unit/task-tool-actions.test.ts and
// task-tool-integration.test.ts (engine-level parts).

type tttJob struct {
	Job string `json:"job"`
}

var tttOutputSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"output": map[string]any{"type": "string"}},
	"required":   []any{"output"},
}

// tttWorker is upstream makeControlledTool: a background worker (Grace 0)
// that logs once, records steering messages, then blocks until release (or
// its context is cancelled).
type tttWorker struct {
	tool     *TypedTool[tttJob]
	release  chan struct{}
	logged   chan struct{}
	aborted  chan struct{}
	mu       sync.Mutex
	steered  []any
	releaseO sync.Once
}

func (w *tttWorker) doRelease() { w.releaseO.Do(func() { close(w.release) }) }

func (w *tttWorker) steeredSnapshot() []any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]any{}, w.steered...)
}

func newTTTWorker(t *testing.T, check *ToolCheckConfig) *tttWorker {
	t.Helper()
	w := &tttWorker{release: make(chan struct{}), logged: make(chan struct{}), aborted: make(chan struct{})}
	tool, err := NewTool(ToolConfig[tttJob]{
		Name:         "worker",
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: tttOutputSchema,
		Grace:        atpDur(0),
		Check:        check,
		Run: func(ctx context.Context, in tttJob, rc ToolRunContext) (any, error) {
			rc.OnMessage(func(msg any) {
				w.mu.Lock()
				w.steered = append(w.steered, msg)
				w.mu.Unlock()
			})
			if err := rc.Log(map[string]any{"step": "working"}); err != nil {
				return nil, err
			}
			close(w.logged)
			select {
			case <-w.release:
				return map[string]any{"output": "finished"}, nil
			case <-ctx.Done():
				close(w.aborted)
				return nil, context.Cause(ctx)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.tool = tool
	return w
}

// tttDrive is upstream driveTaskCall: turn 1 starts the worker
// (placeholder), turn 2 the model issues ONE task-tool call built from the
// advertised taskId, turn 3 settles the worker and finishes. Returns the
// task call's parsed output, the sender, and the result.
func tttDrive(t *testing.T, w *tttWorker, buildArgs func(taskID string) map[string]any) (map[string]any, *atpSender, *ModelResult) {
	t.Helper()
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_start", "worker", `{"job":"j1"}`))
		case 2:
			out, _ := atpOutputFor(atpItems(req), "call_start")
			var ph struct {
				TaskID string `json:"taskId"`
			}
			_ = json.Unmarshal([]byte(out), &ph)
			// Make the check deterministic: the body has logged.
			select {
			case <-w.logged:
			case <-time.After(5 * time.Second):
				t.Errorf("worker never logged")
			}
			args, _ := json.Marshal(buildArgs(ph.TaskID))
			return atpCallResp("resp_2", atpCall("call_task", TaskToolName, string(args)))
		case 3:
			w.doRelease()
			return atpTextResp("resp_3", "done")
		default:
			return atpTextResp(fmt.Sprintf("resp_%d", n), "final")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{w.tool}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := sender.reqs()
	if len(reqs) < 3 {
		t.Fatalf("expected at least 3 requests, got %d", len(reqs))
	}
	out, ok := atpOutputFor(atpItems(reqs[2]), "call_task")
	if !ok {
		t.Fatalf("request 3 must carry the task tool's output")
	}
	return atpDecode(t, out), sender, result
}

func tttTaskIDFrom(t *testing.T, sender *atpSender) string {
	t.Helper()
	out, _ := atpOutputFor(atpItems(sender.reqs()[1]), "call_start")
	return fmt.Sprint(atpDecode(t, out)["taskId"])
}

func TestTaskToolCheckDefaultStatusView(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, sender, result := tttDrive(t, w, func(id string) map[string]any { return map[string]any{"taskId": id} })
	taskID := tttTaskIDFrom(t, sender)
	if res["taskId"] != taskID || res["toolName"] != "worker" || res["mode"] != "background" || res["status"] != "working" {
		t.Fatalf("status view mismatch: %v", res)
	}
	if res["logCount"] != float64(1) {
		t.Fatalf("logCount = %v", res["logCount"])
	}
	for _, k := range []string{"startedAt", "elapsedMs", "lastLog"} {
		if _, ok := res[k]; !ok {
			t.Fatalf("status view missing %q: %v", k, res)
		}
	}
	if _, ok := res["logs"]; ok {
		t.Fatalf("status view must not include logs: %v", res)
	}
	// Task-tool answers emit tool.result with source client.
	var found bool
	for _, ev := range atpEventsOfType(atpToolEvents(t, result), "tool.result") {
		if ev.CallID == "call_task" {
			found = true
			if ev.Source != ToolSourceClient || ev.Name != TaskToolName {
				t.Fatalf("task tool.result mismatch: %+v", ev)
			}
		}
	}
	if !found {
		t.Fatalf("task-tool answer must emit tool.result")
	}
	// The call/output pair persists into history.
	state, _ := result.State(context.Background())
	if atpOutputIndex(state.Messages, "call_task") < 0 {
		t.Fatalf("task-tool output must persist into state")
	}
}

func TestTaskToolCheckLogsView(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "action": "check", "view": "logs"}
	})
	logs, ok := res["logs"].([]any)
	if !ok || len(logs) != 1 {
		t.Fatalf("logs view must carry the rc.Log entries, got %v", res["logs"])
	}
	entry := logs[0].(map[string]any)
	if !jsonEqualAny(entry["data"], map[string]any{"step": "working"}) || entry["seq"] != float64(1) {
		t.Fatalf("log entry mismatch: %v", entry)
	}
	if res["status"] != "working" {
		t.Fatalf("logs view must include the status view: %v", res)
	}
}

func TestTaskToolCheckTranscriptView(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "view": "transcript"}
	})
	tr, _ := res["transcript"].(string)
	if !strings.Contains(tr, `"step":"working"`) || !strings.HasPrefix(tr, "[+") {
		t.Fatalf("transcript must render the log lines, got %q", tr)
	}
}

func TestTaskToolSteerDeliversToOnMessage(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "action": "steer", "message": "prioritize speed"}
	})
	if len(res) != 2 || res["steered"] != true || !strings.HasPrefix(fmt.Sprint(res["taskId"]), "task_") {
		t.Fatalf("steer answer mismatch: %v", res)
	}
	if got := w.steeredSnapshot(); len(got) != 1 || got[0] != "prioritize speed" {
		t.Fatalf("steered = %v", got)
	}
}

func TestTaskToolSteerWithoutMessageErrors(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any { return map[string]any{"taskId": id, "action": "steer"} })
	if !strings.Contains(fmt.Sprint(res["error"]), "message") {
		t.Fatalf("expected an error output naming message, got %v", res)
	}
	if got := w.steeredSnapshot(); len(got) != 0 {
		t.Fatalf("nothing may be steered: %v", got)
	}
}

func TestTaskToolResultWhileWorkingFallsBackToStatus(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any { return map[string]any{"taskId": id, "action": "result"} })
	if res["status"] != "working" || res["toolName"] != "worker" {
		t.Fatalf("expected status view, got %v", res)
	}
	if _, ok := res["result"]; ok {
		t.Fatalf("an unsettled task has no result: %v", res)
	}
}

func TestTaskToolCancelCancelsTask(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, sender, result := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "action": "cancel", "reason": "no longer needed"}
	})
	taskID := tttTaskIDFrom(t, sender)
	if !jsonEqualAny(res, map[string]any{"taskId": taskID, "status": "cancelled"}) {
		t.Fatalf("cancel answer mismatch: %v", res)
	}
	atpWait(t, w.aborted, "the run body to observe cancellation")
	// The cancellation envelope reaches the model on the very next request.
	envs := atpEnvelopes(atpItems(sender.reqs()[2]))
	if len(envs) != 1 {
		t.Fatalf("expected the cancellation envelope on request 3, got %v", envs)
	}
	env := atpParseEnvelopes(t, envs[0])[0]
	if env["status"] != "cancelled" || env["taskId"] != taskID || !strings.Contains(fmt.Sprint(env["error"]), "no longer needed") {
		t.Fatalf("cancellation envelope mismatch: %v", env)
	}
	tasks := result.AsyncTasks()
	if len(tasks) != 1 || tasks[0].Status != ToolTaskStatusCancelled {
		t.Fatalf("task must be cancelled: %+v", tasks)
	}
}

func TestTaskToolUnknownTask(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(string) map[string]any { return map[string]any{"taskId": "task_nope"} })
	if res["error"] != "unknown_task" || res["taskId"] != "task_nope" {
		t.Fatalf("expected unknown_task, got %v", res)
	}
	if _, ok := res["hint"].(string); !ok {
		t.Fatalf("unknown_task must carry a hint: %v", res)
	}
}

func TestTaskToolInvalidActionErrors(t *testing.T) {
	w := newTTTWorker(t, nil)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any { return map[string]any{"taskId": id, "action": "explode"} })
	if _, ok := res["error"]; !ok {
		t.Fatalf("invalid action must yield an error output, got %v", res)
	}
}

func TestTaskToolCustomCheckExecute(t *testing.T) {
	var mu sync.Mutex
	var seenTaskID string
	var seenStatus ToolTaskStatus
	var seenParams map[string]any
	var seenEvents int
	check := &ToolCheckConfig{
		Schema: map[string]any{"type": "object", "properties": map[string]any{"detail": map[string]any{"type": "string"}}},
		Execute: func(ctx context.Context, params map[string]any, turn TurnContext) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			if turn.Task == nil {
				return nil, errors.New("TurnContext.Task must be set for a live task")
			}
			seenTaskID = turn.Task.TaskID()
			seenStatus = turn.ToolCallStatus
			seenParams = params
			seenEvents = len(turn.AccumulatedYieldedEvents)
			return map[string]any{"custom": true, "logs": len(turn.Task.TailLogs(10))}, nil
		},
	}
	w := newTTTWorker(t, check)
	res, sender, _ := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "params": map[string]any{"detail": "full"}}
	})
	if !jsonEqualAny(res, map[string]any{"custom": true, "logs": 1}) {
		t.Fatalf("custom check output mismatch: %v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenTaskID != tttTaskIDFrom(t, sender) || seenStatus != ToolTaskStatusWorking || seenParams["detail"] != "full" {
		t.Fatalf("check.Execute context mismatch: task=%q status=%q params=%v", seenTaskID, seenStatus, seenParams)
	}
	if seenEvents != 1 {
		t.Fatalf("AccumulatedYieldedEvents must carry the task's logs, got %d", seenEvents)
	}
}

func TestTaskToolCustomCheckSchemaRejectsParams(t *testing.T) {
	called := false
	var mu sync.Mutex
	check := &ToolCheckConfig{
		Schema: map[string]any{"type": "object", "properties": map[string]any{"detail": map[string]any{"type": "string"}}, "required": []any{"detail"}},
		Execute: func(ctx context.Context, params map[string]any, turn TurnContext) (any, error) {
			mu.Lock()
			called = true
			mu.Unlock()
			return "x", nil
		},
	}
	w := newTTTWorker(t, check)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any {
		return map[string]any{"taskId": id, "params": map[string]any{"detail": 5}}
	})
	if _, ok := res["error"]; !ok {
		t.Fatalf("params failing check.Schema must yield an error output, got %v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if called {
		t.Fatalf("check.Execute must not run on invalid params")
	}
}

func TestTaskToolCustomCheckErrorIsErrorOutput(t *testing.T) {
	check := &ToolCheckConfig{Execute: func(ctx context.Context, params map[string]any, turn TurnContext) (any, error) {
		return nil, errors.New("check handler exploded")
	}}
	w := newTTTWorker(t, check)
	res, _, _ := tttDrive(t, w, func(id string) map[string]any { return map[string]any{"taskId": id} })
	if !strings.Contains(fmt.Sprint(res["error"]), "check handler exploded") {
		t.Fatalf("expected error output, got %v", res)
	}
}

// tttDeferredPipeline is upstream's external_pipeline deferred tool.
func tttDeferredPipeline() *TypedTool[atpEmpty] {
	return MustNewTool(ToolConfig[atpEmpty]{
		Name: "external_pipeline", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleDeferred, OutputSchema: atpOKSchema,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			_ = rc.Log("validated inputs")
			_ = rc.Log("submitted to external queue")
			h, err := rc.Defer("pipe_1")
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	})
}

func tttPauseDeferred(t *testing.T, tool Tool) *memoryStateAccessor {
	t.Helper()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := atpFake(atpCallResp("resp_1", atpCall("call_d", "external_pipeline", `{}`)))
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "start pipeline", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.State(context.Background()); st.Status != ConversationStatusAwaitingAsyncTools {
		t.Fatalf("expected a deferred pause, got %s", st.Status)
	}
	return accessor
}

func TestTaskToolPostRestartCheckOnDeferredTask(t *testing.T) {
	tool := tttDeferredPipeline()
	accessor := tttPauseDeferred(t, tool)
	// Fresh process: model checks the task.
	sender := atpFake(atpCallResp("resp_2", atpCall("call_check", TaskToolName, `{"taskId":"pipe_1"}`)), atpTextResp("resp_3", "still going"))
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "status?", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 2 {
		t.Fatalf("expected 2 requests, got %d", sender.calls)
	}
	out, ok := atpOutputFor(atpItems(sender.requests[1]), "call_check")
	if !ok {
		t.Fatalf("check output missing")
	}
	res := atpDecode(t, out)
	if res["status"] != "working" || res["taskId"] != "pipe_1" || res["mode"] != "defer" || res["toolName"] != "external_pipeline" {
		t.Fatalf("persisted check mismatch: %v", res)
	}
	if res["lastLog"] != "submitted to external queue" {
		t.Fatalf("lastLog must survive a restart, got %v", res["lastLog"])
	}
}

func TestTaskToolPostRestartCustomCheckReceivesPersistedStatus(t *testing.T) {
	var mu sync.Mutex
	var sawTaskNil bool
	var sawStatus ToolTaskStatus
	var sawEvents []any
	tool := MustNewTool(ToolConfig[atpEmpty]{
		Name: "external_pipeline", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleDeferred, OutputSchema: atpOKSchema,
		Check: &ToolCheckConfig{Execute: func(ctx context.Context, params map[string]any, turn TurnContext) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			sawTaskNil = turn.Task == nil
			sawStatus = turn.ToolCallStatus
			sawEvents = turn.AccumulatedYieldedEvents
			return map[string]any{"external": "queued"}, nil
		}},
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			_ = rc.Log("submitted")
			h, err := rc.Defer("pipe_1")
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	})
	accessor := tttPauseDeferred(t, tool)
	sender := atpFake(atpCallResp("resp_2", atpCall("call_check", TaskToolName, `{"taskId":"pipe_1"}`)), atpTextResp("resp_3", "ok"))
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "status?", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_check")
	if !jsonEqualAny(atpDecode(t, out), map[string]any{"external": "queued"}) {
		t.Fatalf("custom check output mismatch: %q", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawTaskNil || sawStatus != ToolTaskStatusWorking || len(sawEvents) != 1 || sawEvents[0] != "submitted" {
		t.Fatalf("post-restart check context mismatch: taskNil=%v status=%q events=%v", sawTaskNil, sawStatus, sawEvents)
	}
}

func TestTaskToolNotSteerableForDeferredTask(t *testing.T) {
	tool := tttDeferredPipeline()
	accessor := tttPauseDeferred(t, tool)
	sender := atpFake(atpCallResp("resp_2", atpCall("call_task", TaskToolName, `{"taskId":"pipe_1","action":"steer","message":"hurry"}`)), atpTextResp("resp_3", "ok"))
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "steer it", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_task")
	res := atpDecode(t, out)
	if res["error"] != "not_steerable" || !strings.Contains(fmt.Sprint(res["hint"]), "external system") {
		t.Fatalf("expected not_steerable, got %v", res)
	}
}

func TestTaskToolCancelPersistedDeferredNotCancellable(t *testing.T) {
	tool := tttDeferredPipeline()
	accessor := tttPauseDeferred(t, tool)
	sender := atpFake(atpCallResp("resp_2", atpCall("call_task", TaskToolName, `{"taskId":"pipe_1","action":"cancel"}`)), atpTextResp("resp_3", "ok"))
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "cancel it", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_task")
	res := atpDecode(t, out)
	if res["error"] != "not_cancellable" || res["taskId"] != "pipe_1" {
		t.Fatalf("expected not_cancellable for a post-restart deferred task, got %v", res)
	}
}

func TestTaskToolNotInterceptedWhenCheckinsDisabled(t *testing.T) {
	w := newTTTWorker(t, nil)
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_start", "worker", `{"job":"j1"}`))
		case 2:
			w.doRelease()
			return atpCallResp("resp_2", atpCall("call_task", TaskToolName, `{"taskId":"x"}`))
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	r, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{w.tool}, AsyncTools: &AsyncToolsConfig{Checkins: boolPtrTTT(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	// With check-ins off the task call is an unknown client tool: the run
	// pauses for client tools instead of answering it.
	st, _ := r.State(context.Background())
	if st.Status != ConversationStatusAwaitingClientTools {
		t.Fatalf("checkins:false must not intercept task calls; status=%s", st.Status)
	}
}

func boolPtrTTT(b bool) *bool { return &b }
