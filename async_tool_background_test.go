package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// Parity tests for upstream tests/unit/async-tool-background.test.ts
// (upstream #90/#178/#180). Shared atp* helpers below are used by the other
// async-tools parity files (deferred, task tool, steering, agent tool).

// atpSender is a goroutine-safe scripted sender: handler is called with the
// 1-based request number and the request, and returns the response. Needed
// (instead of fakeSender) where a response depends on request content or the
// sender is hit from background goroutines (agent-tool children).
type atpSender struct {
	mu       sync.Mutex
	requests []components.ResponsesRequest
	handler  func(n int, req components.ResponsesRequest) components.OpenResponsesResult
}

func (s *atpSender) SendResponse(ctx context.Context, req components.ResponsesRequest, metadata *components.MetadataLevel, opts ...operations.Option) (*operations.CreateResponsesResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	n := len(s.requests)
	s.mu.Unlock()
	resp := s.handler(n, req)
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(resp)
	return &created, nil
}

func (s *atpSender) reqs() []components.ResponsesRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]components.ResponsesRequest{}, s.requests...)
}

// atpFailSender fails the test if any request is sent.
type atpFailSender struct{ t *testing.T }

func (s atpFailSender) SendResponse(ctx context.Context, req components.ResponsesRequest, metadata *components.MetadataLevel, opts ...operations.Option) (*operations.CreateResponsesResponse, error) {
	s.t.Errorf("unexpected model request")
	return nil, errors.New("unexpected model request")
}

func atpCall(callID, name, args string) components.OutputFunctionCallItem {
	return components.OutputFunctionCallItem{ID: openrouter.String("fc_" + callID), CallID: callID, Name: name, Arguments: args}
}

func atpCallResp(id string, calls ...components.OutputFunctionCallItem) components.OpenResponsesResult {
	out := make([]components.OutputItems, 0, len(calls))
	for _, c := range calls {
		out = append(out, components.CreateOutputItemsFunctionCall(c))
	}
	return components.OpenResponsesResult{ID: id, Model: "openai/test", Status: components.OpenAIResponsesResponseStatusCompleted, Output: out}
}

func atpTextResp(id, text string) components.OpenResponsesResult {
	return components.OpenResponsesResult{ID: id, Model: "openai/test", Status: components.OpenAIResponsesResponseStatusCompleted, OutputText: openrouter.String(text)}
}

func atpFake(resps ...components.OpenResponsesResult) *fakeSender {
	s := &fakeSender{}
	for _, r := range resps {
		created := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
		s.responses = append(s.responses, &created)
	}
	return s
}

func atpItems(req components.ResponsesRequest) []components.InputsUnion1 {
	if req.Input == nil {
		return nil
	}
	return req.Input.ArrayOfInputsUnion1
}

// atpOutputsFor returns every function_call_output string for callID.
func atpOutputsFor(items []components.InputsUnion1, callID string) []string {
	var out []string
	for _, it := range items {
		if it.FunctionCallOutputItem == nil || it.FunctionCallOutputItem.CallID != callID {
			continue
		}
		if s := it.FunctionCallOutputItem.Output.Str; s != nil {
			out = append(out, *s)
		} else {
			b, _ := json.Marshal(it.FunctionCallOutputItem.Output)
			out = append(out, string(b))
		}
	}
	return out
}

func atpOutputFor(items []components.InputsUnion1, callID string) (string, bool) {
	outs := atpOutputsFor(items, callID)
	if len(outs) == 0 {
		return "", false
	}
	return outs[0], true
}

func atpOutputIndex(items []components.InputsUnion1, callID string) int {
	for i, it := range items {
		if it.FunctionCallOutputItem != nil && it.FunctionCallOutputItem.CallID == callID {
			return i
		}
	}
	return -1
}

// atpItemMap is the wire JSON of one input item.
func atpItemMap(item components.InputsUnion1) map[string]any {
	b, err := json.Marshal(item)
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// atpUserTexts returns the string content of every user-role message.
func atpUserTexts(items []components.InputsUnion1) []string {
	var out []string
	for _, it := range items {
		m := atpItemMap(it)
		if m == nil || m["role"] != "user" {
			continue
		}
		if s, ok := m["content"].(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// atpEnvelopeIndex is the index of the first user message carrying a
// tool_task_result envelope (-1 when absent).
func atpEnvelopeIndex(items []components.InputsUnion1) int {
	for i, it := range items {
		m := atpItemMap(it)
		if m == nil || m["role"] != "user" {
			continue
		}
		if s, ok := m["content"].(string); ok && strings.Contains(s, ToolTaskResultEnvelopeType) {
			return i
		}
	}
	return -1
}

// atpEnvelopes returns the content of every tool_task_result user message.
func atpEnvelopes(items []components.InputsUnion1) []string {
	var out []string
	for _, s := range atpUserTexts(items) {
		if strings.Contains(s, ToolTaskResultEnvelopeType) {
			out = append(out, s)
		}
	}
	return out
}

// atpParseEnvelopes decodes the JSON lines following the boundary.
func atpParseEnvelopes(t *testing.T, content string) []map[string]any {
	t.Helper()
	if !strings.HasPrefix(content, TaskResultBoundary+"\n") {
		t.Fatalf("envelope message must start with TaskResultBoundary, got %q", content)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimPrefix(content, TaskResultBoundary+"\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("envelope line is not JSON: %q (%v)", line, err)
		}
		out = append(out, m)
	}
	return out
}

func atpDecode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("not a JSON object: %q (%v)", s, err)
	}
	return m
}

func atpToolNames(req components.ResponsesRequest) []string {
	var names []string
	for _, tl := range req.Tools {
		if tl.ResponsesRequestToolFunction != nil {
			names = append(names, tl.ResponsesRequestToolFunction.Name)
		}
	}
	return names
}

func atpToolChoiceNone(req components.ResponsesRequest) bool {
	return req.ToolChoice != nil && req.ToolChoice.OpenAIResponsesToolChoiceNone != nil
}

func atpWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// atpWaitTask polls result.AsyncTasks() (failsafe 5s) until pred holds.
func atpWaitTask(r *ModelResult, pred func(PendingAsyncTool) bool) (PendingAsyncTool, bool) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, task := range r.AsyncTasks() {
			if pred(task) {
				return task, true
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	return PendingAsyncTool{}, false
}

func atpToolEvents(t *testing.T, r *ModelResult) []ToolStreamEvent {
	t.Helper()
	ch, done := r.ToolStream(context.Background())
	var evs []ToolStreamEvent
	for ev := range ch {
		evs = append(evs, ev)
	}
	if err := done(); err != nil {
		t.Fatalf("tool stream: %v", err)
	}
	return evs
}

func atpEventsOfType(evs []ToolStreamEvent, typ string) []ToolStreamEvent {
	var out []ToolStreamEvent
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func atpDur(d time.Duration) *time.Duration { return &d }

type atpScript struct {
	Script string `json:"script"`
}

type atpEmpty struct{}

var atpURLSchema = map[string]any{
	"type":                 "object",
	"properties":           map[string]any{"url": map[string]any{"type": "string"}},
	"required":             []any{"url"},
	"additionalProperties": false,
}

var atpOKSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
	"required":   []any{"ok"},
}

var atpEmptyInputSchema = map[string]any{"type": "object", "properties": map[string]any{}}

// atpControlledBackground is upstream makeControlledBackgroundTool: a
// background tool (Grace 0) whose work resolves when release is closed.
func atpControlledBackground(t *testing.T, name string) (*TypedTool[atpScript], chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	tool, err := NewTool(ToolConfig[atpScript]{
		Name:         name,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpURLSchema,
		Ack:          "Rendering started.",
		Grace:        atpDur(0),
		Run: func(ctx context.Context, in atpScript, rc ToolRunContext) (any, error) {
			select {
			case <-release:
				return map[string]any{"url": "https://cdn/final.mp4"}, nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tool, release
}

func TestAsyncBackgroundSettlingInsideGraceIsPlainOutput(t *testing.T) {
	fast := MustNewTool(ToolConfig[atpScript]{
		Name:         "fast_render",
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpURLSchema,
		Grace:        atpDur(time.Second),
		Run: func(ctx context.Context, in atpScript, rc ToolRunContext) (any, error) {
			return map[string]any{"url": "https://cdn/video.mp4"}, nil
		},
	})
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_b1", "fast_render", `{"script":"hi"}`)),
		atpTextResp("resp_2", "done"),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{fast}})
	if err != nil {
		t.Fatal(err)
	}
	evs := atpToolEvents(t, result)
	if n := len(atpEventsOfType(evs, "tool.async_started")); n != 0 {
		t.Fatalf("in-grace settlement must not emit tool.async_started, got %d", n)
	}
	if n := len(atpEventsOfType(evs, "tool.async_settled")); n != 0 {
		t.Fatalf("in-grace settlement must not emit tool.async_settled, got %d", n)
	}
	if sender.calls != 2 {
		t.Fatalf("expected 2 requests, got %d", sender.calls)
	}
	out, ok := atpOutputFor(atpItems(sender.requests[1]), "call_b1")
	if !ok {
		t.Fatalf("follow-up must carry the function_call_output")
	}
	if !strings.Contains(out, "https://cdn/video.mp4") || strings.Contains(out, "pending") {
		t.Fatalf("in-grace output must be the plain result, got %q", out)
	}
	if env := atpEnvelopes(atpItems(sender.requests[1])); len(env) != 0 {
		t.Fatalf("in-grace settlement must not inject an envelope: %v", env)
	}
	if tasks := result.AsyncTasks(); len(tasks) != 0 {
		t.Fatalf("in-grace settlement must not leave a tracked task: %+v", tasks)
	}
}

func TestAsyncBackgroundPlaceholderAndDrainDelivery(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`))
		case 2:
			// Settle the background work while the model "thinks".
			close(release)
			return atpTextResp("resp_2", "Still rendering, will report back.")
		default:
			return atpTextResp("resp_3", "Here is your video: https://cdn/final.mp4")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{tool}, AsyncTools: &AsyncToolsConfig{OnRunEnd: AsyncRunEndDrain, DrainTimeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "https://cdn/final.mp4") {
		t.Fatalf("text = %q", text)
	}
	reqs := sender.reqs()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests (initial, follow-up, drain), got %d", len(reqs))
	}

	// Request 2 carries the pending placeholder — exactly upstream's
	// buildPendingPlaceholder payload.
	placeholder, ok := atpOutputFor(atpItems(reqs[1]), "call_bg")
	if !ok {
		t.Fatalf("request 2 must carry the placeholder")
	}
	payload := atpDecode(t, placeholder)
	taskID, _ := payload["taskId"].(string)
	if !strings.HasPrefix(taskID, "task_") {
		t.Fatalf("background taskId must be generated (task_...), got %v", payload["taskId"])
	}
	want := map[string]any{
		"status": "pending",
		"taskId": taskID,
		"check":  true,
		"note":   fmt.Sprintf(`Rendering started. The result will be delivered to you automatically when ready. To check progress, steer, or cancel, call the task tool with { "taskId": "%s" }. Keep working on other steps meanwhile.`, taskID),
	}
	if !jsonEqualAny(payload, want) {
		t.Fatalf("placeholder payload mismatch:\n got %v\nwant %v", payload, want)
	}
	if !strings.Contains(placeholder, `"status":"pending"`) {
		t.Fatalf("placeholder must serialize status pending: %q", placeholder)
	}

	// Request 3 (drain turn) carries the envelope as a user message — never
	// a second function_call_output — and forbids tool calls.
	third := atpItems(reqs[2])
	envs := atpEnvelopes(third)
	if len(envs) != 1 {
		t.Fatalf("drain request must carry exactly one envelope message, got %v", envs)
	}
	parsed := atpParseEnvelopes(t, envs[0])
	if len(parsed) != 1 {
		t.Fatalf("expected one envelope line, got %v", parsed)
	}
	wantEnv := map[string]any{"type": "tool_task_result", "tool": "render_video", "taskId": taskID, "callId": "call_bg", "status": "completed", "result": map[string]any{"url": "https://cdn/final.mp4"}}
	if !jsonEqualAny(parsed[0], wantEnv) {
		t.Fatalf("envelope mismatch:\n got %v\nwant %v", parsed[0], wantEnv)
	}
	if outs := atpOutputsFor(third, "call_bg"); len(outs) != 1 {
		t.Fatalf("exactly one function_call_output for call_bg, got %d", len(outs))
	}
	if !atpToolChoiceNone(reqs[2]) {
		t.Fatalf("drain turn must use tool_choice none, got %#v", reqs[2].ToolChoice)
	}
	if atpToolChoiceNone(reqs[1]) {
		t.Fatalf("the regular follow-up must not force tool_choice none")
	}
}

func jsonEqualAny(a, b any) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var av, bv any
	_ = json.Unmarshal(ab, &av)
	_ = json.Unmarshal(bb, &bv)
	return fmt.Sprint(av) == fmt.Sprint(bv)
}

func TestAsyncBackgroundEmitsStartedSettledAndSingleToolResult(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`))
		case 2:
			close(release)
			return atpTextResp("resp_2", "working on it")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	evs := atpToolEvents(t, result)
	started := atpEventsOfType(evs, "tool.async_started")
	if len(started) != 1 || started[0].CallID != "call_bg" || started[0].Name != "render_video" || started[0].Mode != "background" || !strings.HasPrefix(started[0].TaskID, "task_") {
		t.Fatalf("tool.async_started mismatch: %+v", started)
	}
	if started[0].Ack != "Rendering started." {
		t.Fatalf("tool.async_started must carry the ack, got %#v", started[0].Ack)
	}
	settled := atpEventsOfType(evs, "tool.async_settled")
	if len(settled) != 1 || settled[0].CallID != "call_bg" || settled[0].Status != "completed" || settled[0].Delivery != "injected" || settled[0].TaskID != started[0].TaskID {
		t.Fatalf("tool.async_settled mismatch: %+v", settled)
	}
	results := atpEventsOfType(evs, "tool.result")
	if len(results) != 1 {
		t.Fatalf("tool.result must fire exactly once (with the final value), got %d: %+v", len(results), results)
	}
	if results[0].CallID != "call_bg" || !jsonEqualAny(results[0].Result, map[string]any{"url": "https://cdn/final.mp4"}) {
		t.Fatalf("tool.result must carry the final value, got %+v", results[0])
	}
}

// The mid-run delivery point: a result that settles while the loop is still
// executing tool rounds is injected before the next follow-up request
// (not only at run end), as a TaskResultBoundary user message.
func TestAsyncBackgroundResultInjectedOnNextRequest(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	var result *ModelResult
	probe := MustNewTool(ToolConfig[atpEmpty]{
		Name:        "probe",
		InputSchema: atpEmptyInputSchema,
		Execute: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (any, error) {
			// Hold the round until the background task has settled so the
			// flush after this round deterministically harvests it.
			if _, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusCompleted }); !ok {
				return nil, errors.New("background task never settled")
			}
			return "probed", nil
		},
	})
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`))
		case 2:
			close(release)
			return atpCallResp("resp_2", atpCall("call_probe", "probe", `{}`))
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	var err error
	result, err = CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{tool, probe}})
	if err != nil {
		t.Fatal(err)
	}
	evs := atpToolEvents(t, result)
	reqs := sender.reqs()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests (no drain turn needed), got %d", len(reqs))
	}
	if env := atpEnvelopes(atpItems(reqs[1])); len(env) != 0 {
		t.Fatalf("request 2 must not yet carry an envelope: %v", env)
	}
	third := atpItems(reqs[2])
	envs := atpEnvelopes(third)
	if len(envs) != 1 {
		t.Fatalf("request 3 must carry the delivered envelope, got %v", envs)
	}
	parsed := atpParseEnvelopes(t, envs[0])
	if parsed[0]["callId"] != "call_bg" || parsed[0]["status"] != "completed" {
		t.Fatalf("envelope mismatch: %v", parsed[0])
	}
	if out, ok := atpOutputFor(third, "call_probe"); !ok || !strings.Contains(out, "probed") {
		t.Fatalf("probe output missing: %q", out)
	}
	if atpToolChoiceNone(reqs[2]) {
		t.Fatalf("a mid-run delivery rides the regular follow-up, not a tool_choice none turn")
	}
	settled := atpEventsOfType(evs, "tool.async_settled")
	if len(settled) != 1 || settled[0].Delivery != "injected" {
		t.Fatalf("expected one injected tool.async_settled, got %+v", settled)
	}
	// The injected message is persisted into conversation history.
	state, err := result.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if atpEnvelopeIndex(state.Messages) < 0 {
		t.Fatalf("the envelope must be persisted into state messages")
	}
	if len(state.SettledAsyncCallIDs) != 1 || state.SettledAsyncCallIDs[0] != "call_bg" {
		t.Fatalf("settled call ids = %v", state.SettledAsyncCallIDs)
	}
}

func TestAsyncBackgroundFailureDeliversErrorEnvelope(t *testing.T) {
	failing := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "flaky_render",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpURLSchema,
		Grace:        atpDur(0),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			time.Sleep(10 * time.Millisecond)
			return nil, errors.New("render farm exploded")
		},
	})
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_f", "flaky_render", `{}`)),
		atpTextResp("resp_2", "started"),
		atpTextResp("resp_3", "the render failed"),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{failing}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "the render failed" {
		t.Fatalf("text = %q", text)
	}
	if sender.calls != 3 {
		t.Fatalf("expected 3 requests, got %d", sender.calls)
	}
	envs := atpEnvelopes(atpItems(sender.requests[2]))
	if len(envs) != 1 || !strings.Contains(envs[0], `"status":"failed"`) || !strings.Contains(envs[0], "render farm exploded") {
		t.Fatalf("expected failed envelope, got %v", envs)
	}
}

func TestAsyncBackgroundOnRunEndDetachOrphansTask(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	defer close(release)
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`)),
		atpTextResp("resp_2", "kicked off"),
	)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	start := time.Now()
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{tool}, StateAccessor: accessor, AsyncTools: &AsyncToolsConfig{OnRunEnd: AsyncRunEndDetach}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "kicked off" {
		t.Fatalf("text = %q", text)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("detach must not wait for the task")
	}
	if sender.calls != 2 {
		t.Fatalf("detach must not make a drain turn, got %d requests", sender.calls)
	}
	tasks := result.AsyncTasks()
	if len(tasks) != 1 || tasks[0].Status != ToolTaskStatusWorking {
		t.Fatalf("expected one working task, got %+v", tasks)
	}
	state, err := result.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.PendingAsyncTools) != 1 {
		t.Fatalf("detach must persist the orphaned entry, got %+v", state.PendingAsyncTools)
	}
	p := state.PendingAsyncTools[0]
	if p.CallID != "call_bg" || !p.Orphaned || p.Status != ToolTaskStatusWorking || p.Mode != ToolTaskModeBackground || p.Name != "render_video" {
		t.Fatalf("orphaned entry mismatch: %+v", p)
	}
	if len(accessor.state.PendingAsyncTools) != 1 || !accessor.state.PendingAsyncTools[0].Orphaned {
		t.Fatalf("the orphaned entry must be saved through the accessor: %+v", accessor.state.PendingAsyncTools)
	}
}

func TestAsyncBackgroundOnRunEndCancelAbortsWork(t *testing.T) {
	sawAbort := make(chan struct{})
	cancellable := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "cancellable",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpOKSchema,
		Grace:        atpDur(0),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			<-ctx.Done()
			close(sawAbort)
			return nil, errors.New("cancelled")
		},
	})
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_c", "cancellable", `{}`)),
		atpTextResp("resp_2", "started"),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{cancellable}, AsyncTools: &AsyncToolsConfig{OnRunEnd: AsyncRunEndCancel}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	atpWait(t, sawAbort, "the background body to observe cancellation")
	if sender.calls != 2 {
		t.Fatalf("cancel must not make a drain turn, got %d requests", sender.calls)
	}
	tasks := result.AsyncTasks()
	if len(tasks) != 1 || tasks[0].Status != ToolTaskStatusCancelled {
		t.Fatalf("expected the task cancelled, got %+v", tasks)
	}
}

func TestAsyncBackgroundCancelTaskDeliversCancellation(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	defer close(release)
	var result *ModelResult
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`))
		case 2:
			task, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusWorking })
			if !ok {
				t.Errorf("task never started")
			} else if !result.CancelTask(task.TaskID, "user changed their mind") {
				t.Errorf("CancelTask must report true for a working task")
			}
			return atpTextResp("resp_2", "working")
		default:
			return atpTextResp("resp_3", "acknowledged the cancellation")
		}
	}}
	var err error
	result, err = CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "render", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "acknowledged the cancellation" {
		t.Fatalf("text = %q", text)
	}
	reqs := sender.reqs()
	envs := atpEnvelopes(atpItems(reqs[len(reqs)-1]))
	if len(envs) != 1 || !strings.Contains(envs[0], `"status":"cancelled"`) || !strings.Contains(envs[0], "user changed their mind") {
		t.Fatalf("expected cancelled envelope, got %v", envs)
	}
}

func TestAsyncBackgroundLogsSurfaceAsPreliminaryEvents(t *testing.T) {
	progressing := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "progressing",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpOKSchema,
		EventSchema:  map[string]any{"type": "object", "properties": map[string]any{"pct": map[string]any{"type": "number"}}, "required": []any{"pct"}},
		Grace:        atpDur(time.Second),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			if err := rc.Log(map[string]any{"pct": 50}); err != nil {
				return nil, err
			}
			if err := rc.Log(map[string]any{"pct": 100}); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		},
	})
	sender := atpFake(atpCallResp("resp_1", atpCall("call_p", "progressing", `{}`)), atpTextResp("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{progressing}})
	if err != nil {
		t.Fatal(err)
	}
	prelim := atpEventsOfType(atpToolEvents(t, result), "tool.preliminary")
	if len(prelim) != 2 || !jsonEqualAny(prelim[0].Event, map[string]any{"pct": 50}) || !jsonEqualAny(prelim[1].Event, map[string]any{"pct": 100}) {
		t.Fatalf("expected two preliminary events {pct:50},{pct:100}, got %+v", prelim)
	}
}

func TestAsyncBackgroundTimeoutShorterThanGrace(t *testing.T) {
	observedAbort := make(chan struct{})
	shortTimeout := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "short_timeout_bg",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpOKSchema,
		Timeout:      30 * time.Millisecond,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			select {
			case <-ctx.Done():
				close(observedAbort)
				return nil, context.Cause(ctx)
			case <-time.After(2 * time.Second):
				return map[string]any{"ok": true}, nil
			}
		},
	})
	sender := atpFake(atpCallResp("resp_1", atpCall("call_t1", "short_timeout_bg", `{}`)), atpTextResp("resp_2", "handled timeout"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{shortTimeout}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "handled timeout" {
		t.Fatalf("text = %q", text)
	}
	atpWait(t, observedAbort, "the timed-out body to observe abort")
	out, ok := atpOutputFor(atpItems(sender.requests[1]), "call_t1")
	if !ok || !strings.Contains(out, "timed out after 30ms") {
		t.Fatalf("expected an in-round timeout output, got %q", out)
	}
	if strings.Contains(out, "pending") {
		t.Fatalf("a timeout inside the grace window must not placeholder: %q", out)
	}
}

func TestAsyncBackgroundTaskTimeoutSettlesTimedOut(t *testing.T) {
	observedAbort := make(chan struct{})
	slow := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "slow_bg",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpOKSchema,
		Grace:        atpDur(0),
		Timeout:      50 * time.Millisecond,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			<-ctx.Done()
			close(observedAbort)
			return nil, context.Cause(ctx)
		},
	})
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_t", "slow_bg", `{}`)),
		atpTextResp("resp_2", "waiting"),
		atpTextResp("resp_3", "it timed out"),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{slow}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	evs := atpToolEvents(t, result)
	atpWait(t, observedAbort, "the timed-out body to observe abort")
	if sender.calls != 3 {
		t.Fatalf("expected placeholder round + drain turn (3 requests), got %d", sender.calls)
	}
	if out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_t"); !strings.Contains(out, `"status":"pending"`) {
		t.Fatalf("Grace 0 must placeholder, got %q", out)
	}
	envs := atpEnvelopes(atpItems(sender.requests[2]))
	if len(envs) != 1 {
		t.Fatalf("drain must deliver the timeout envelope, got %v", envs)
	}
	env := atpParseEnvelopes(t, envs[0])[0]
	if env["status"] != string(ToolTaskOutcomeTimedOut) || !strings.Contains(fmt.Sprint(env["error"]), "timed out after 50ms") {
		t.Fatalf("expected timed_out envelope, got %v", env)
	}
	settled := atpEventsOfType(evs, "tool.async_settled")
	if len(settled) != 1 || settled[0].Status != string(ToolTaskOutcomeTimedOut) {
		t.Fatalf("expected timed_out tool.async_settled, got %+v", settled)
	}
}

func TestAsyncBackgroundTimeoutLongerThanGracePlaceholdersAndCompletes(t *testing.T) {
	slow := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "slow_within_timeout",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpOKSchema,
		Grace:        atpDur(15 * time.Millisecond),
		Timeout:      2 * time.Second,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			time.Sleep(60 * time.Millisecond)
			return map[string]any{"ok": true}, nil
		},
	})
	sender := atpFake(
		atpCallResp("resp_1", atpCall("call_t3", "slow_within_timeout", `{}`)),
		atpTextResp("resp_2", "waiting"),
		atpTextResp("resp_3", "finished"),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{slow}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "finished" {
		t.Fatalf("text = %q", text)
	}
	if out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_t3"); !strings.Contains(out, `"status":"pending"`) {
		t.Fatalf("expected placeholder, got %q", out)
	}
	if envs := atpEnvelopes(atpItems(sender.requests[2])); len(envs) != 1 || !strings.Contains(envs[0], `"status":"completed"`) {
		t.Fatalf("expected completed envelope, got %v", envs)
	}
}

// atpConcurrencyTool is a background tool whose body records the maximum
// number of simultaneously running bodies and blocks until release closes.
func atpConcurrencyTool(name string, maxConc int, active, peak *int32, started chan<- struct{}, release <-chan struct{}) *TypedTool[atpEmpty] {
	return MustNewTool(ToolConfig[atpEmpty]{
		Name:           name,
		InputSchema:    atpEmptyInputSchema,
		Lifecycle:      ToolLifecycleBackground,
		OutputSchema:   atpOKSchema,
		Grace:          atpDur(0),
		MaxConcurrency: maxConc,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			cur := atomic.AddInt32(active, 1)
			for {
				p := atomic.LoadInt32(peak)
				if cur <= p || atomic.CompareAndSwapInt32(peak, p, cur) {
					break
				}
			}
			started <- struct{}{}
			<-release
			atomic.AddInt32(active, -1)
			return map[string]any{"ok": true}, nil
		},
	})
}

func atpRunConcurrency(t *testing.T, maxConc int, conc *ToolConcurrency) (peak int32, startedBeforeRelease int) {
	t.Helper()
	var active int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	tool := atpConcurrencyTool("bounded", maxConc, &active, &peak, started, release)
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("c1", "bounded", `{}`), atpCall("c2", "bounded", `{}`), atpCall("c3", "bounded", `{}`))
		case 2:
			// The first body must start; give the others a chance to
			// (wrongly) start in parallel before releasing everything.
			select {
			case <-started:
				startedBeforeRelease = 1
			case <-time.After(5 * time.Second):
				t.Errorf("no background body started")
			}
			deadline := time.After(100 * time.Millisecond)
		loop:
			for {
				select {
				case <-started:
					startedBeforeRelease++
				case <-deadline:
					break loop
				}
			}
			close(release)
			return atpTextResp("resp_2", "waiting")
		default:
			return atpTextResp(fmt.Sprintf("resp_%d", n), "done")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, ToolConcurrency: conc, AsyncTools: &AsyncToolsConfig{DrainTimeout: 5 * time.Second, MaxDrainTurns: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, task := range result.AsyncTasks() {
		if task.Status != ToolTaskStatusCompleted {
			t.Fatalf("every bounded task must eventually complete, got %+v", result.AsyncTasks())
		}
	}
	return atomic.LoadInt32(&peak), startedBeforeRelease
}

func TestAsyncBackgroundPoolBoundsConcurrency(t *testing.T) {
	peak, early := atpRunConcurrency(t, 0, &ToolConcurrency{Background: 1})
	if peak != 1 || early != 1 {
		t.Fatalf("ToolConcurrency.Background=1 must serialize bodies: peak=%d startedBeforeRelease=%d", peak, early)
	}
}

func TestAsyncBackgroundMaxConcurrencyBoundsTool(t *testing.T) {
	peak, early := atpRunConcurrency(t, 2, nil)
	if peak != 2 || early != 2 {
		t.Fatalf("MaxConcurrency=2 must cap simultaneous bodies at 2: peak=%d startedBeforeRelease=%d", peak, early)
	}
}

func TestAsyncBackgroundUnboundedRunsInParallel(t *testing.T) {
	// Control for the two bounding tests: without caps all three start.
	peak, early := atpRunConcurrency(t, 0, nil)
	if peak != 3 || early != 3 {
		t.Fatalf("unbounded background bodies must all start: peak=%d startedBeforeRelease=%d", peak, early)
	}
}

func TestAsyncRoundConcurrencyBoundsSyncTools(t *testing.T) {
	var active, peak int32
	syncTool := MustNewTool(ToolConfig[atpEmpty]{
		Name:        "sync_work",
		InputSchema: atpEmptyInputSchema,
		Execute: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (any, error) {
			cur := atomic.AddInt32(&active, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if cur <= p || atomic.CompareAndSwapInt32(&peak, p, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			return "ok", nil
		},
	})
	sender := atpFake(atpCallResp("resp_1", atpCall("s1", "sync_work", `{}`), atpCall("s2", "sync_work", `{}`), atpCall("s3", "sync_work", `{}`)), atpTextResp("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{syncTool}, ToolConcurrency: &ToolConcurrency{Round: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if peak != 1 {
		t.Fatalf("ToolConcurrency.Round=1 must serialize the round, peak=%d", peak)
	}
	for _, id := range []string{"s1", "s2", "s3"} {
		if _, ok := atpOutputFor(atpItems(sender.requests[1]), id); !ok {
			t.Fatalf("missing output for %s", id)
		}
	}
}

func TestAsyncTaskToolDefinitionRegistration(t *testing.T) {
	bg, release := atpControlledBackground(t, "render_video")
	close(release)
	syncTool := MustNewTool(ToolConfig[atpEmpty]{Name: "plain", InputSchema: atpEmptyInputSchema, Execute: func(context.Context, atpEmpty, ToolExecuteContext) (any, error) { return "x", nil }})
	cases := []struct {
		name  string
		tools []Tool
		async *AsyncToolsConfig
		want  bool
	}{
		{"long-running tool registers task", []Tool{syncTool, bg}, nil, true},
		{"checkins true registers task", []Tool{bg}, &AsyncToolsConfig{Checkins: openrouter.Bool(true)}, true},
		{"checkins false opts out", []Tool{bg}, &AsyncToolsConfig{Checkins: openrouter.Bool(false)}, false},
		{"sync tools only", []Tool{syncTool}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := atpFake(atpTextResp("resp_1", "hi"))
			result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: tc.tools, AsyncTools: tc.async})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := result.Text(context.Background()); err != nil {
				t.Fatal(err)
			}
			names := atpToolNames(sender.requests[0])
			count := 0
			for _, n := range names {
				if n == TaskToolName {
					count++
				}
			}
			if tc.want && (count != 1 || names[len(names)-1] != TaskToolName) {
				t.Fatalf("expected the task tool appended once at the end, got %v", names)
			}
			if !tc.want && count != 0 {
				t.Fatalf("task tool must not be registered, got %v", names)
			}
			if tc.want {
				fn := sender.requests[0].Tools[len(names)-1].ResponsesRequestToolFunction
				props, _ := fn.Parameters["properties"].(map[string]any)
				if _, ok := props["taskId"]; !ok {
					t.Fatalf("task tool parameters must declare taskId: %v", fn.Parameters)
				}
			}
		})
	}
}

func TestAsyncPlaceholderWithoutCheckins(t *testing.T) {
	tool, release := atpControlledBackground(t, "render_video")
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bg", "render_video", `{"script":"hi"}`))
		case 2:
			close(release)
			return atpTextResp("resp_2", "ok")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, AsyncTools: &AsyncToolsConfig{Checkins: openrouter.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, _ := atpOutputFor(atpItems(sender.reqs()[1]), "call_bg")
	payload := atpDecode(t, out)
	want := map[string]any{"status": "pending", "taskId": payload["taskId"], "note": "Rendering started. The result will be delivered to you automatically when ready — do not call this tool again to check on it."}
	if !jsonEqualAny(payload, want) {
		t.Fatalf("checkins:false placeholder mismatch:\n got %v\nwant %v", payload, want)
	}
}

func TestAsyncPlaceholderObjectAckMerged(t *testing.T) {
	release := make(chan struct{})
	tool := MustNewTool(ToolConfig[atpScript]{
		Name:         "render_obj",
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpURLSchema,
		Grace:        atpDur(0),
		Ack:          func(in atpScript) any { return map[string]any{"eta": "5m", "script": in.Script} },
		Run: func(ctx context.Context, in atpScript, rc ToolRunContext) (any, error) {
			<-release
			return map[string]any{"url": "u"}, nil
		},
	})
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_o", "render_obj", `{"script":"s1"}`))
		case 2:
			close(release)
			return atpTextResp("resp_2", "ok")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, _ := atpOutputFor(atpItems(sender.reqs()[1]), "call_o")
	payload := atpDecode(t, out)
	if payload["eta"] != "5m" || payload["script"] != "s1" || payload["check"] != true || !strings.HasPrefix(fmt.Sprint(payload["note"]), "Started. The result will be delivered") {
		t.Fatalf("object ack must merge into the placeholder with a 'Started.' note, got %v", payload)
	}
}

func TestAsyncReservedTaskNameRejected(t *testing.T) {
	_, err := NewTool(ToolConfig[atpEmpty]{Name: TaskToolName, InputSchema: atpEmptyInputSchema, Execute: func(context.Context, atpEmpty, ToolExecuteContext) (any, error) { return nil, nil }})
	if !errors.Is(err, ErrReservedTaskToolName) {
		t.Fatalf("NewTool(name=task) must fail with ErrReservedTaskToolName, got %v", err)
	}
	if !strings.Contains(err.Error(), "reserved for the built-in task-interaction tool") {
		t.Fatalf("error text must match upstream: %v", err)
	}
}

func TestAsyncLongRunningRequiresOutputSchema(t *testing.T) {
	for _, lc := range []ToolLifecycle{ToolLifecycleBackground, ToolLifecycleDeferred} {
		_, err := NewTool(ToolConfig[atpEmpty]{Name: "x", InputSchema: atpEmptyInputSchema, Lifecycle: lc, Run: func(context.Context, atpEmpty, ToolRunContext) (any, error) { return nil, nil }})
		if err == nil || !strings.Contains(err.Error(), "must declare an outputSchema") {
			t.Fatalf("lifecycle %s without OutputSchema must be rejected, got %v", lc, err)
		}
	}
}

func TestAsyncBackgroundOutputValidatedAtSettlement(t *testing.T) {
	release := make(chan struct{})
	tool := MustNewTool(ToolConfig[atpEmpty]{
		Name:         "bad_output",
		InputSchema:  atpEmptyInputSchema,
		Lifecycle:    ToolLifecycleBackground,
		OutputSchema: atpURLSchema,
		Grace:        atpDur(0),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			<-release
			return map[string]any{"url": 42}, nil
		},
	})
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_bad", "bad_output", `{}`))
		case 2:
			close(release)
			return atpTextResp("resp_2", "ok")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := sender.reqs()
	envs := atpEnvelopes(atpItems(reqs[len(reqs)-1]))
	if len(envs) != 1 || !strings.Contains(envs[0], `"status":"failed"`) {
		t.Fatalf("an output failing OutputSchema at settlement must deliver a failed envelope, got %v", envs)
	}
}
