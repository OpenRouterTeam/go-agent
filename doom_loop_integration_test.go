package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// Parity tests for the CallModel-level doom-loop integration (upstream
// #73/#89): tests/unit/doom-loop-integration.test.ts,
// doom-loop-escalation.test.ts (engine parts), doom-loop-remediation.test.ts
// and doom-loop-public-api.test.ts.

// ---------------------------------------------------------------------------
// helpers (dli-prefixed)
// ---------------------------------------------------------------------------

type dliInput struct {
	Query string `json:"query"`
	Nonce int    `json:"nonce,omitempty"`
}

type dliCall struct {
	name string
	args any
}

// dliScript builds scripted "simulated LLM" responses with unique response
// and call ids (the engine gates each response occurrence once, so a
// repeated identical response object would not be a new round).
type dliScript struct {
	n     int
	calls int
	msgs  int
}

func (s *dliScript) resp(output ...components.OutputItems) components.OpenResponsesResult {
	s.n++
	return components.OpenResponsesResult{
		ID:     fmt.Sprintf("resp_%d", s.n),
		Model:  "test-model",
		Object: components.OpenResponsesResultObjectResponse,
		Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: output,
		ToolChoice: components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(
			components.OpenAIResponsesToolChoiceAutoAuto,
		),
	}
}

func (s *dliScript) fc(name string, args any) components.OutputItems {
	s.calls++
	b, _ := json.Marshal(args)
	return components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
		ID:        openrouter.String(fmt.Sprintf("fc_%d", s.calls)),
		CallID:    fmt.Sprintf("call_%d", s.calls),
		Name:      name,
		Arguments: string(b),
	})
}

func (s *dliScript) msg(text string) components.OutputItems {
	s.msgs++
	status := components.CreateOutputMessageItemStatusUnionOutputMessageItemStatusCompleted(components.OutputMessageItemStatusCompletedCompleted)
	return components.CreateOutputItemsMessage(components.OutputMessageItem{
		ID:     fmt.Sprintf("msg_%d", s.msgs),
		Role:   components.OutputMessageItemRoleAssistant,
		Type:   components.OutputMessageItemTypeMessage,
		Status: &status,
		Content: []components.OutputMessageItemContent{components.CreateOutputMessageItemContentOutputText(
			components.ResponseOutputText{Text: text, Type: components.ResponseOutputTextTypeOutputText},
		)},
	})
}

func (s *dliScript) toolTurn(calls ...dliCall) components.OpenResponsesResult {
	items := make([]components.OutputItems, 0, len(calls))
	for _, c := range calls {
		items = append(items, s.fc(c.name, c.args))
	}
	return s.resp(items...)
}

func (s *dliScript) textTurn(text string) components.OpenResponsesResult {
	return s.resp(s.msg(text))
}

func (s *dliScript) repeat(n int, calls ...dliCall) []components.OpenResponsesResult {
	out := make([]components.OpenResponsesResult, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, s.toolTurn(calls...))
	}
	return out
}

func dliSender(resps ...components.OpenResponsesResult) *fakeSender {
	out := make([]*operations.CreateResponsesResponse, 0, len(resps))
	for _, r := range resps {
		c := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
		out = append(out, &c)
	}
	return &fakeSender{responses: out}
}

func dliCat(groups ...[]components.OpenResponsesResult) []components.OpenResponsesResult {
	var out []components.OpenResponsesResult
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func dliJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func dliStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return ""
}

func dliItems(t *testing.T, items []components.InputsUnion1) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, dliJSON(t, it))
	}
	return out
}

func dliRequestItems(t *testing.T, req components.ResponsesRequest) []map[string]any {
	t.Helper()
	if req.Input == nil {
		return nil
	}
	return dliItems(t, req.Input.ArrayOfInputsUnion1)
}

// dliUserTexts returns the string contents of user-role messages.
func dliUserTexts(items []map[string]any) []string {
	var out []string
	for _, it := range items {
		if it["role"] != "user" {
			continue
		}
		switch c := it["content"].(type) {
		case string:
			out = append(out, c)
		case []any:
			for _, part := range c {
				if p, ok := part.(map[string]any); ok {
					out = append(out, dliStr(p, "text"))
				}
			}
		}
	}
	return out
}

func dliCountContaining(list []string, sub string) int {
	n := 0
	for _, s := range list {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// dliOutputs maps call id → function_call_output payload.
func dliOutputs(items []map[string]any) map[string]string {
	out := map[string]string{}
	for _, it := range items {
		if it["type"] != "function_call_output" {
			continue
		}
		id := dliStr(it, "call_id", "callId", "CallID")
		switch o := it["output"].(type) {
		case string:
			out[id] = o
		default:
			b, _ := json.Marshal(o)
			out[id] = string(b)
		}
	}
	return out
}

func dliFunctionCallIDs(items []map[string]any) []string {
	var out []string
	for _, it := range items {
		if it["type"] == "function_call" {
			out = append(out, dliStr(it, "call_id", "callId", "CallID"))
		}
	}
	return out
}

func dliModel(req components.ResponsesRequest) string {
	if req.Model == nil {
		return ""
	}
	return *req.Model
}

type dliDetections struct {
	mu   sync.Mutex
	list []DoomLoopDetectedPayload
}

func (d *dliDetections) get() []DoomLoopDetectedPayload {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DoomLoopDetectedPayload{}, d.list...)
}

func (d *dliDetections) tool() []DoomLoopDetectedPayload {
	var out []DoomLoopDetectedPayload
	for _, p := range d.get() {
		if p.Detector == DoomLoopDetectorToolFingerprint {
			out = append(out, p)
		}
	}
	return out
}

func dliActions(ps []DoomLoopDetectedPayload) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, fmt.Sprintf("%s@%d", p.Action, p.Streak))
	}
	return out
}

// dliHooks returns a manager collecting DoomLoopDetected payloads (and
// SessionEnd reasons), optionally overriding the action.
func dliHooks(override func(DoomLoopDetectedPayload) DoomLoopAction) (*HooksManager, *dliDetections, *[]SessionEndReason, *sync.Mutex) {
	manager := NewHooksManager()
	det := &dliDetections{}
	var ends []SessionEndReason
	var endsMu sync.Mutex
	manager.OnDoomLoopDetected(HookEntry[DoomLoopDetectedPayload, DoomLoopDetectedResult]{
		Handler: func(p DoomLoopDetectedPayload, _ LifecycleHookContext) (HookHandlerResult[DoomLoopDetectedResult], error) {
			det.mu.Lock()
			det.list = append(det.list, p)
			det.mu.Unlock()
			if override != nil {
				if a := override(p); a != "" {
					return SyncResult(DoomLoopDetectedResult{OverrideAction: a}), nil
				}
			}
			return VoidResult[DoomLoopDetectedResult](), nil
		},
	})
	manager.OnSessionEnd(HookEntry[SessionEndPayload, EmptyHookResult]{
		Handler: func(p SessionEndPayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
			endsMu.Lock()
			ends = append(ends, p.Reason)
			endsMu.Unlock()
			return VoidResult[EmptyHookResult](), nil
		},
	})
	return manager, det, &ends, &endsMu
}

type dliCounter struct {
	mu    sync.Mutex
	calls []string
}

func (c *dliCounter) add(s string) {
	c.mu.Lock()
	c.calls = append(c.calls, s)
	c.mu.Unlock()
}

func (c *dliCounter) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.calls...)
}

func dliSearchTool(counter *dliCounter, loopKey *ToolLoopKey) Tool {
	return MustNewTool(ToolConfig[dliInput]{
		Name:    "web_search",
		LoopKey: loopKey,
		Execute: func(_ context.Context, in dliInput, _ ToolExecuteContext) (any, error) {
			counter.add(in.Query)
			return map[string]any{"results": []string{"result for " + in.Query}}, nil
		},
	})
}

func dliRun(t *testing.T, sender *fakeSender, input CallModelInput) *ModelResult {
	t.Helper()
	if input.Model == "" {
		input.Model = "test-model"
	}
	if input.MaxTurns == 0 {
		input.MaxTurns = 20
	}
	result, err := CallModel(context.Background(), sender, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(context.Background()); err != nil {
		t.Fatalf("Response: %v", err)
	}
	return result
}

func dliSearch(q string) dliCall { return dliCall{"web_search", map[string]any{"query": q}} }

// ---------------------------------------------------------------------------
// default ladder: observe 2, block 3, stop 6
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationDefaultLadderObserveBlockStop(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.repeat(10, dliSearch("same query"))...)
	counter := &dliCounter{}
	hooks, det, ends, endsMu := dliHooks(nil)
	accessor := &memoryStateAccessor{state: CreateInitialState()}

	result := dliRun(t, sender, CallModelInput{
		Input: "Find it.", Tools: []Tool{dliSearchTool(counter, nil)},
		DoomLoop: true, Hooks: hooks, StateAccessor: accessor,
	})

	// Rounds 1-2 execute; rounds 3-5 are blocked; round 6 stops before a 7th request.
	if sender.calls != 6 {
		t.Fatalf("expected exactly 6 model requests before the stop, got %d", sender.calls)
	}
	if got := counter.get(); len(got) != 2 {
		t.Fatalf("only rounds 1-2 should execute, executed %v", got)
	}
	got := dliActions(det.tool())
	want := []string{"observe@2", "block@3", "block@4", "block@5", "stop@6"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("detections = %v, want %v", got, want)
	}
	first := det.tool()[0]
	if first.ToolName != "web_search" || first.ToolInput["query"] != "same query" {
		t.Fatalf("observe payload must carry tool name/input, got %+v", first)
	}

	// Round 3's call (call_3) was answered with {"error": <verdict message>}
	// in the 4th request.
	outs := dliOutputs(dliRequestItems(t, sender.requests[3]))
	blocked, ok := outs["call_3"]
	if !ok {
		t.Fatalf("request 4 must carry call_3's output, got %v", outs)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(blocked), &payload); err != nil {
		t.Fatalf("blocked output must be JSON: %q", blocked)
	}
	msg, _ := payload["error"].(string)
	if msg != det.tool()[1].Message || !strings.Contains(msg, "Doom loop suspected") || !strings.Contains(msg, "web_search") || !strings.Contains(msg, "3 consecutive rounds") {
		t.Fatalf("blocked output error = %q, want verdict message %q", msg, det.tool()[1].Message)
	}

	verdict, err := result.DoomLoopVerdict(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if verdict == nil || verdict.Action != DoomLoopActionStop || verdict.Streak != 6 || verdict.ToolName != "web_search" || verdict.Detector != DoomLoopDetectorToolFingerprint {
		t.Fatalf("verdict = %+v", verdict)
	}
	resp, _ := result.Response(context.Background())
	if resp.ID != "resp_6" {
		t.Fatalf("run must surface the last response, got %q", resp.ID)
	}

	endsMu.Lock()
	if len(*ends) != 1 || (*ends)[0] != SessionEndReasonDoomLoop {
		t.Fatalf("SessionEnd reasons = %v, want [doom_loop]", *ends)
	}
	endsMu.Unlock()

	// Persisted history is sealed: every function_call has an output.
	state := accessor.state
	items := dliItems(t, state.Messages)
	outputs := dliOutputs(items)
	calls := dliFunctionCallIDs(items)
	if len(calls) != 6 {
		t.Fatalf("expected 6 persisted function_calls, got %v", calls)
	}
	for _, id := range calls {
		if _, ok := outputs[id]; !ok {
			t.Fatalf("persisted function_call %s has no output (dangling): outputs=%v", id, outputs)
		}
	}
	if state.DoomLoop == nil || state.DoomLoop.StopVerdict == nil || state.DoomLoop.StopVerdict.Action != DoomLoopActionStop {
		t.Fatalf("state.DoomLoop must persist the stop verdict, got %+v", state.DoomLoop)
	}
	if st, ok := state.DoomLoop.Tools["web_search"]; !ok || st.Streak < 6 {
		t.Fatalf("state.DoomLoop must persist the web_search streak, got %+v", state.DoomLoop.Tools)
	}
}

func TestDoomLoopIntegrationLoopKeyNormalizationAndRecovery(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(
		s.toolTurn(dliSearch("openrouter sdk")),
		s.toolTurn(dliSearch("OpenRouter SDK")),
		s.toolTurn(dliSearch("  openrouter sdk  ")),
		s.textTurn("Giving up on repeating; here is my answer."),
	)
	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	lk := &ToolLoopKey{Func: func(args any) (any, bool) {
		m, _ := args.(map[string]any)
		q, _ := m["query"].(string)
		return strings.ToLower(strings.TrimSpace(q)), false
	}}
	result := dliRun(t, sender, CallModelInput{
		Input: "Find the SDK.", Tools: []Tool{dliSearchTool(counter, lk)}, DoomLoop: true, Hooks: hooks,
	})
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "Giving up on repeating; here is my answer." {
		t.Fatalf("text = %q", text)
	}
	if n := len(counter.get()); n != 2 {
		t.Fatalf("execute should run twice (3rd blocked), ran %d", n)
	}
	if got := dliActions(det.tool()); strings.Join(got, ",") != "observe@2,block@3" {
		t.Fatalf("detections = %v", got)
	}
	if v, _ := result.DoomLoopVerdict(context.Background()); v != nil {
		t.Fatalf("a recovered run must not report a stop verdict, got %+v", v)
	}
}

func TestDoomLoopIntegrationCustomStopThreshold(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.repeat(10, dliSearch("same query"))...)
	result := dliRun(t, sender, CallModelInput{
		Input: "Find it.", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)},
		DoomLoop: DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(2), Block: DoomLoopThreshold(3), Stop: DoomLoopThreshold(4)}},
	})
	if sender.calls != 4 {
		t.Fatalf("expected 4 requests, got %d", sender.calls)
	}
	v, _ := result.DoomLoopVerdict(context.Background())
	if v == nil || v.Action != DoomLoopActionStop || v.Streak != 4 {
		t.Fatalf("verdict = %+v", v)
	}
}

// ---------------------------------------------------------------------------
// DoomLoop off
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationDisabledIsInert(t *testing.T) {
	for name, opt := range map[string]any{"nil": nil, "false": false} {
		t.Run(name, func(t *testing.T) {
			s := &dliScript{}
			sender := dliSender(dliCat(s.repeat(7, dliSearch("x")), []components.OpenResponsesResult{s.textTurn("done")})...)
			counter := &dliCounter{}
			hooks, det, _, _ := dliHooks(nil)
			accessor := &memoryStateAccessor{state: CreateInitialState()}
			result := dliRun(t, sender, CallModelInput{
				Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: opt, Hooks: hooks, StateAccessor: accessor,
			})
			if n := len(counter.get()); n != 7 {
				t.Fatalf("all 7 calls should execute without detection, ran %d", n)
			}
			if sender.calls != 8 {
				t.Fatalf("expected 8 requests, got %d", sender.calls)
			}
			if d := det.get(); len(d) != 0 {
				t.Fatalf("no DoomLoopDetected expected, got %v", dliActions(d))
			}
			if v, _ := result.DoomLoopVerdict(context.Background()); v != nil {
				t.Fatalf("verdict = %+v", v)
			}
			if accessor.state.DoomLoop != nil {
				t.Fatalf("state.DoomLoop must stay unset when disabled, got %+v", accessor.state.DoomLoop)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// DoomLoopDetected overrideAction
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationOverrideObserveDeescalatesBlock(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(dliCat(s.repeat(3, dliSearch("x")), []components.OpenResponsesResult{s.textTurn("done")})...)
	counter := &dliCounter{}
	hooks, _, _, _ := dliHooks(func(DoomLoopDetectedPayload) DoomLoopAction { return DoomLoopActionObserve })
	result := dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, Hooks: hooks,
	})
	if text, _ := result.Text(context.Background()); text != "done" {
		t.Fatalf("text = %q", text)
	}
	if n := len(counter.get()); n != 3 {
		t.Fatalf("de-escalated block must let all 3 calls execute, ran %d", n)
	}
	outs := dliOutputs(dliRequestItems(t, sender.requests[3]))
	if strings.Contains(outs["call_3"], "Doom loop suspected") {
		t.Fatalf("call_3 must carry the real tool output, got %q", outs["call_3"])
	}
}

func TestDoomLoopIntegrationOverrideStopHaltsImmediately(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.repeat(5, dliSearch("x"))...)
	counter := &dliCounter{}
	hooks, _, ends, endsMu := dliHooks(func(DoomLoopDetectedPayload) DoomLoopAction { return DoomLoopActionStop })
	result := dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, Hooks: hooks,
	})
	if sender.calls != 2 {
		t.Fatalf("observe→stop override at streak 2 must halt after the 2nd request, got %d", sender.calls)
	}
	if n := len(counter.get()); n != 1 {
		t.Fatalf("the condemned call must not execute, ran %d", n)
	}
	v, _ := result.DoomLoopVerdict(context.Background())
	if v == nil || v.Streak != 2 {
		t.Fatalf("verdict = %+v", v)
	}
	endsMu.Lock()
	defer endsMu.Unlock()
	if len(*ends) != 1 || (*ends)[0] != SessionEndReasonDoomLoop {
		t.Fatalf("SessionEnd = %v", *ends)
	}
}

// ---------------------------------------------------------------------------
// steer rung
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationSteerInjectsUserMessage(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.toolTurn(dliSearch("same")), s.toolTurn(dliSearch("same")), s.textTurn("adjusted course"))
	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	result := dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, Hooks: hooks,
		DoomLoop: DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(2), Steer: DoomLoopThreshold(2), Block: DoomLoopRungDisabled(), Stop: DoomLoopThreshold(6)}},
	})
	if text, _ := result.Text(context.Background()); text != "adjusted course" {
		t.Fatalf("text = %q", text)
	}
	if n := len(counter.get()); n != 2 {
		t.Fatalf("steer must not block: both calls execute, ran %d", n)
	}
	d := det.tool()
	if len(d) != 1 || d[0].Action != DoomLoopActionSteer {
		t.Fatalf("detections = %v", dliActions(d))
	}
	if len(sender.requests) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(sender.requests))
	}
	if n := dliCountContaining(dliUserTexts(dliRequestItems(t, sender.requests[1])), "Doom loop suspected"); n != 0 {
		t.Fatalf("request 2 must not carry steer guidance yet")
	}
	users := dliUserTexts(dliRequestItems(t, sender.requests[2]))
	if n := dliCountContaining(users, d[0].Message); n != 1 {
		t.Fatalf("request 3 must carry exactly one steer user message %q; user messages=%v", d[0].Message, users)
	}
}

// ---------------------------------------------------------------------------
// escalate rung
// ---------------------------------------------------------------------------

func dliEscalateAt2() *DoomLoopLadder {
	return &DoomLoopLadder{
		Observe: DoomLoopThreshold(1), Steer: DoomLoopRungDisabled(), Escalate: DoomLoopThreshold(2),
		Block: DoomLoopThreshold(5), Stop: DoomLoopThreshold(8),
	}
}

func TestDoomLoopIntegrationEscalateModelSwapsOneTurn(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.toolTurn(dliSearch("same")), s.toolTurn(dliSearch("same")), s.toolTurn(dliSearch("different now")), s.textTurn("recovered"))
	result := dliRun(t, sender, CallModelInput{
		Model: "cheap-model", Input: "go", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)},
		DoomLoop: DoomLoopConfig{Ladder: dliEscalateAt2(), Escalation: &DoomLoopEscalationConfig{Model: "strong/model"}},
	})
	if text, _ := result.Text(context.Background()); text != "recovered" {
		t.Fatalf("text = %q", text)
	}
	if len(sender.requests) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(sender.requests))
	}
	want := []string{"cheap-model", "cheap-model", "strong/model", "cheap-model"}
	for i, w := range want {
		if got := dliModel(sender.requests[i]); got != w {
			t.Fatalf("request %d model = %q, want %q", i, got, w)
		}
	}
	// A steer notice accompanies the escalated turn.
	users := dliUserTexts(dliRequestItems(t, sender.requests[2]))
	if n := dliCountContaining(users, "escalated turn follows"); n != 1 {
		t.Fatalf("escalated request must carry one escalation notice, users=%v", users)
	}
}

func dliToolsJSON(t *testing.T, req components.ResponsesRequest) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(req.Tools))
	for _, tl := range req.Tools {
		out = append(out, dliJSON(t, tl))
	}
	return out
}

func dliHasAdvisor(tools []map[string]any) map[string]any {
	for _, tl := range tools {
		if tl["type"] == "openrouter:advisor" {
			return tl
		}
	}
	return nil
}

func TestDoomLoopIntegrationEscalateAdvisorPinsToolChoice(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.toolTurn(dliSearch("same")), s.toolTurn(dliSearch("same")), s.toolTurn(dliSearch("unblocked")), s.textTurn("done"))
	dliRun(t, sender, CallModelInput{
		Model: "cheap-model", Input: "go", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)},
		DoomLoop: DoomLoopConfig{Ladder: dliEscalateAt2(), Escalation: &DoomLoopEscalationConfig{Advisor: true}},
	})
	if len(sender.requests) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(sender.requests))
	}
	escalated := sender.requests[2]
	advisor := dliHasAdvisor(dliToolsJSON(t, escalated))
	if advisor == nil {
		t.Fatalf("escalated request must append an openrouter:advisor tool, tools=%v", dliToolsJSON(t, escalated))
	}
	params, _ := advisor["parameters"].(map[string]any)
	// On the wire the SDK's AdvisorServerToolConfig serializes
	// forwardTranscript as "forward_transcript" (upstream sends
	// forwardTranscript: true by default).
	if params["forward_transcript"] != true || !strings.Contains(fmt.Sprint(params["instructions"]), "escalation advisor") {
		t.Fatalf("advisor parameters = %v", params)
	}
	if escalated.ToolChoice == nil {
		t.Fatalf("escalated request must pin tool_choice")
	}
	tc := dliJSON(t, escalated.ToolChoice)
	if tc["type"] != "allowed_tools" || tc["mode"] != "required" {
		t.Fatalf("escalated tool_choice = %v, want allowed_tools/required", tc)
	}
	if got := dliModel(escalated); got != "cheap-model" {
		t.Fatalf("advisor-only escalation must not swap the model, got %q", got)
	}
	reverted := sender.requests[3]
	if dliHasAdvisor(dliToolsJSON(t, reverted)) != nil {
		t.Fatalf("the following request must drop the advisor tool")
	}
	if reverted.ToolChoice != nil {
		if tc := dliJSON(t, reverted.ToolChoice); tc["type"] == "allowed_tools" {
			t.Fatalf("the following request must revert tool_choice, got %v", tc)
		}
	}
	// Earlier requests never carried the advisor.
	for i := 0; i < 2; i++ {
		if dliHasAdvisor(dliToolsJSON(t, sender.requests[i])) != nil {
			t.Fatalf("request %d must not carry the advisor", i)
		}
	}
}

func TestDoomLoopIntegrationEscalationBudgetRespected(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(dliCat(s.repeat(6, dliSearch("same")), []components.OpenResponsesResult{s.textTurn("gave up")})...)
	hooks, det, _, _ := dliHooks(nil)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	dliRun(t, sender, CallModelInput{
		Model: "cheap-model", Input: "go", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)}, Hooks: hooks, StateAccessor: accessor,
		DoomLoop: DoomLoopConfig{Ladder: dliEscalateAt2(), Escalation: &DoomLoopEscalationConfig{Model: "strong/model", MaxEscalations: 1}},
	})
	got := dliActions(det.tool())
	want := []string{"observe@1", "escalate@2", "observe@3", "observe@4", "block@5", "block@6"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tool detections = %v, want %v", got, want)
	}
	strong := 0
	for _, r := range sender.requests {
		if dliModel(r) == "strong/model" {
			strong++
		}
	}
	if strong != 1 {
		t.Fatalf("exactly one request should use the escalation model, got %d", strong)
	}
	if accessor.state.DoomLoop == nil || accessor.state.DoomLoop.EscalationsUsed != 1 {
		t.Fatalf("escalationsUsed must persist as 1, got %+v", accessor.state.DoomLoop)
	}
}

// ---------------------------------------------------------------------------
// loopKey
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationLoopKeyExemptNeverBlocked(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(dliCat(s.repeat(7, dliSearch("poll")), []components.OpenResponsesResult{s.textTurn("done")})...)
	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	result := dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(counter, &ToolLoopKey{Exempt: true})}, DoomLoop: true, Hooks: hooks,
	})
	if n := len(counter.get()); n != 7 {
		t.Fatalf("exempt tool must always execute, ran %d", n)
	}
	if d := det.tool(); len(d) != 0 {
		t.Fatalf("exempt tool must never be detected, got %v", dliActions(d))
	}
	if v, _ := result.DoomLoopVerdict(context.Background()); v != nil {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestDoomLoopIntegrationLoopKeyFieldsSubset(t *testing.T) {
	s := &dliScript{}
	var turns []components.OpenResponsesResult
	for i := 1; i <= 3; i++ {
		turns = append(turns, s.toolTurn(dliCall{"web_search", map[string]any{"query": "same", "nonce": i}}))
	}
	turns = append(turns, s.textTurn("done"))

	t.Run("fields", func(t *testing.T) {
		sender := dliSender(turns...)
		counter := &dliCounter{}
		hooks, det, _, _ := dliHooks(nil)
		dliRun(t, sender, CallModelInput{
			Input: "go", Tools: []Tool{dliSearchTool(counter, &ToolLoopKey{Fields: []string{"query"}})}, DoomLoop: true, Hooks: hooks,
		})
		if got := dliActions(det.tool()); strings.Join(got, ",") != "observe@2,block@3" {
			t.Fatalf("detections = %v", got)
		}
		if n := len(counter.get()); n != 2 {
			t.Fatalf("3rd call (same query, new nonce) must be blocked, ran %d", n)
		}
	})
	t.Run("no loopKey", func(t *testing.T) {
		sender := dliSender(turns...)
		counter := &dliCounter{}
		hooks, det, _, _ := dliHooks(nil)
		dliRun(t, sender, CallModelInput{
			Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, Hooks: hooks,
		})
		if d := det.tool(); len(d) != 0 {
			t.Fatalf("varying nonce without loopKey is not a loop, got %v", dliActions(d))
		}
		if n := len(counter.get()); n != 3 {
			t.Fatalf("all calls execute, ran %d", n)
		}
	})
}

// ---------------------------------------------------------------------------
// fan-out
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationFanOutBlocksWholeSet(t *testing.T) {
	s := &dliScript{}
	set := []dliCall{dliSearch("a"), dliSearch("b"), dliSearch("c")}
	sender := dliSender(dliCat(s.repeat(4, set...), []components.OpenResponsesResult{s.textTurn("recovered")})...)
	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	result := dliRun(t, sender, CallModelInput{
		Input: "Summarize these files.", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, Hooks: hooks,
	})
	if text, _ := result.Text(context.Background()); text != "recovered" {
		t.Fatalf("text = %q", text)
	}
	got := dliActions(det.tool())
	want := []string{"observe@2", "observe@2", "observe@2", "block@3", "block@3", "block@3", "block@4", "block@4", "block@4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("detections = %v, want %v", got, want)
	}
	executed := counter.get()
	sort.Strings(executed)
	if got := strings.Join(executed, ""); got != "aabbcc" {
		t.Fatalf("only rounds 1-2 execute, got %q", got)
	}
	for _, d := range det.tool() {
		if !strings.Contains(d.Message, "same set of 3 parallel calls") {
			t.Fatalf("verdicts must come from the round detector, message=%q", d.Message)
		}
	}
	// Round 3 (calls 7-9) all got blocked outputs in request 4.
	outs := dliOutputs(dliRequestItems(t, sender.requests[3]))
	for _, id := range []string{"call_7", "call_8", "call_9"} {
		if !strings.Contains(outs[id], "Doom loop suspected") {
			t.Fatalf("%s must be blocked, got %q", id, outs[id])
		}
	}
}

// ---------------------------------------------------------------------------
// text repetition
// ---------------------------------------------------------------------------

func TestDoomLoopIntegrationTextStreakStopsWithoutBlocking(t *testing.T) {
	s := &dliScript{}
	filler := "Hmm, let me look somewhere else."
	var turns []components.OpenResponsesResult
	for i := 1; i <= 5; i++ {
		turns = append(turns, s.resp(s.msg(filler), s.fc("web_search", map[string]any{"query": fmt.Sprintf("q%d", i)})))
	}
	sender := dliSender(turns...)
	counter := &dliCounter{}
	hooks, det, ends, endsMu := dliHooks(nil)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	result := dliRun(t, sender, CallModelInput{
		Input: "Find it.", Tools: []Tool{dliSearchTool(counter, nil)}, Hooks: hooks, StateAccessor: accessor,
		DoomLoop: DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(2), Block: DoomLoopThreshold(3), Stop: DoomLoopThreshold(3)}},
	})
	if sender.calls != 3 {
		t.Fatalf("text stop at turn 3 must halt before a 4th request, got %d", sender.calls)
	}
	v, _ := result.DoomLoopVerdict(context.Background())
	if v == nil || v.Detector != DoomLoopDetectorTextStreak || v.Action != DoomLoopActionStop || v.Streak != 3 {
		t.Fatalf("verdict = %+v", v)
	}
	var textActs []string
	for _, d := range det.get() {
		if d.Detector == DoomLoopDetectorTextStreak {
			textActs = append(textActs, fmt.Sprintf("%s@%d", d.Action, d.Streak))
		}
	}
	if strings.Join(textActs, ",") != "observe@2,stop@3" {
		t.Fatalf("text-streak detections = %v", textActs)
	}
	// The observe verdict did not block: round 2's distinct call executed.
	if got := counter.get(); strings.Join(got, ",") != "q1,q2" {
		t.Fatalf("executed = %v", got)
	}
	endsMu.Lock()
	if len(*ends) != 1 || (*ends)[0] != SessionEndReasonDoomLoop {
		t.Fatalf("SessionEnd = %v", *ends)
	}
	endsMu.Unlock()
	items := dliItems(t, accessor.state.Messages)
	outs := dliOutputs(items)
	for _, id := range dliFunctionCallIDs(items) {
		if _, ok := outs[id]; !ok {
			t.Fatalf("text stop must seal dangling function_call %s", id)
		}
	}
}

func TestDoomLoopIntegrationTextStreakObserveOnly(t *testing.T) {
	s := &dliScript{}
	filler := "Still thinking about it."
	var turns []components.OpenResponsesResult
	for i := 1; i <= 3; i++ {
		turns = append(turns, s.resp(s.msg(filler), s.fc("web_search", map[string]any{"query": fmt.Sprintf("q%d", i)})))
	}
	turns = append(turns, s.textTurn("final answer"))
	sender := dliSender(turns...)
	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	result := dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(counter, nil)}, Hooks: hooks, DoomLoop: true,
	})
	if text, _ := result.Text(context.Background()); text != "final answer" {
		t.Fatalf("text = %q", text)
	}
	if n := len(counter.get()); n != 3 {
		t.Fatalf("text verdicts must never block tool calls, ran %d", n)
	}
	var textActs []string
	for _, d := range det.get() {
		if d.Detector == DoomLoopDetectorTextStreak {
			textActs = append(textActs, fmt.Sprintf("%s@%d", d.Action, d.Streak))
		}
	}
	// Default ladder: observe@2; block@3 is not available to text → observe.
	if len(textActs) < 1 || textActs[0] != "observe@2" {
		t.Fatalf("text-streak detections = %v", textActs)
	}
	for _, a := range textActs {
		if strings.HasPrefix(a, "block") || strings.HasPrefix(a, "stop") {
			t.Fatalf("text verdict must not block/stop below the stop rung: %v", textActs)
		}
	}
	if v, _ := result.DoomLoopVerdict(context.Background()); v != nil {
		t.Fatalf("verdict = %+v", v)
	}
}

// ---------------------------------------------------------------------------
// persistence & resume
// ---------------------------------------------------------------------------

func dliRiskyTool(counter *dliCounter) Tool {
	return MustNewTool(ToolConfig[dliInput]{
		Name: "risky", RequireApproval: true,
		Execute: func(_ context.Context, in dliInput, _ ToolExecuteContext) (any, error) {
			counter.add(in.Query)
			return map[string]any{"done": true}, nil
		},
	})
}

func TestDoomLoopIntegrationDecisionResumeStaysStopped(t *testing.T) {
	s := &dliScript{}
	risky := &dliCounter{}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	pauseSender := dliSender(s.toolTurn(dliCall{"risky", map[string]any{"query": "same"}}))
	dliRun(t, pauseSender, CallModelInput{
		Input: "do the risky thing", Tools: []Tool{dliRiskyTool(risky)}, DoomLoop: true, StateAccessor: accessor,
	})
	if accessor.state.Status != ConversationStatusAwaitingApproval || len(accessor.state.PendingToolCalls) != 1 {
		t.Fatalf("expected an approval pause, got %s", accessor.state.Status)
	}
	if accessor.state.DoomLoop == nil {
		t.Fatalf("doomLoop state must be persisted at the pause")
	}
	pendingID := callKey(accessor.state.PendingToolCalls[0])
	condemned := DoomLoopVerdict{Detector: DoomLoopDetectorToolFingerprint, Action: DoomLoopActionStop, Streak: 6, Fingerprint: strings.Repeat("f", 64), ToolName: "risky", Message: "condemned"}
	accessor.state.DoomLoop.StopVerdict = &condemned

	resumeSender := dliSender(s.textTurn("should not be requested"))
	hooks, _, _, _ := dliHooks(nil)
	result, err := CallModel(context.Background(), resumeSender, CallModelInput{
		Model: "test-model", Tools: []Tool{dliRiskyTool(risky)}, DoomLoop: true, StateAccessor: accessor,
		ApproveToolCalls: []string{pendingID}, Hooks: hooks, MaxTurns: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = result.Response(context.Background())
	if resumeSender.calls != 0 {
		t.Fatalf("a decision-only resume of a doom-stopped run must make no model request, got %d", resumeSender.calls)
	}
	v, err := result.DoomLoopVerdict(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v == nil || v.Message != "condemned" {
		t.Fatalf("verdict must stay armed across a decision-only resume, got %+v", v)
	}
	if accessor.state.DoomLoop == nil || accessor.state.DoomLoop.StopVerdict == nil {
		t.Fatalf("stop verdict must remain persisted")
	}
}

func TestDoomLoopIntegrationFreshTurnClearsStopVerdict(t *testing.T) {
	s := &dliScript{}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := dliSender(s.toolTurn(dliSearch("x")), s.textTurn("paused here"))
	dliRun(t, sender, CallModelInput{
		Input: "go", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)}, DoomLoop: true, StateAccessor: accessor,
	})
	if accessor.state.DoomLoop == nil {
		t.Fatalf("state.DoomLoop must be persisted")
	}
	condemned := DoomLoopVerdict{Detector: DoomLoopDetectorToolFingerprint, Action: DoomLoopActionStop, Streak: 6, Fingerprint: strings.Repeat("f", 64), ToolName: "web_search", Message: "condemned"}
	accessor.state.DoomLoop.StopVerdict = &condemned

	fresh := dliSender(s.textTurn("recovered"))
	result := dliRun(t, fresh, CallModelInput{
		Input: "try something new", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)}, DoomLoop: true, StateAccessor: accessor,
	})
	if text, _ := result.Text(context.Background()); text != "recovered" {
		t.Fatalf("text = %q", text)
	}
	if fresh.calls != 1 {
		t.Fatalf("fresh turn must make a request, got %d", fresh.calls)
	}
	if v, _ := result.DoomLoopVerdict(context.Background()); v != nil {
		t.Fatalf("fresh turn must clear the verdict, got %+v", v)
	}
	if accessor.state.DoomLoop == nil || accessor.state.DoomLoop.StopVerdict != nil {
		t.Fatalf("stop verdict must be cleared from persistence, got %+v", accessor.state.DoomLoop)
	}
	if st := accessor.state.DoomLoop.Tools["web_search"]; st.Streak != 1 {
		t.Fatalf("streaks must survive the clear, got %+v", accessor.state.DoomLoop.Tools)
	}
}

func TestDoomLoopIntegrationPendingSteerDeliveredOnResume(t *testing.T) {
	s := &dliScript{}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	cfg := DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(2), Steer: DoomLoopThreshold(2), Block: DoomLoopRungDisabled(), Stop: DoomLoopThreshold(6)}}
	lookups := &dliCounter{}
	risky := &dliCounter{}
	tools := []Tool{dliSearchTool(lookups, nil), dliRiskyTool(risky)}

	pauseSender := dliSender(
		s.toolTurn(dliSearch("same")),
		s.toolTurn(dliSearch("same"), dliCall{"risky", map[string]any{"query": "help?"}}),
	)
	dliRun(t, pauseSender, CallModelInput{Input: "go", Tools: tools, DoomLoop: cfg, StateAccessor: accessor})
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("expected an approval pause, got %s", accessor.state.Status)
	}
	if accessor.state.DoomLoop == nil || len(accessor.state.DoomLoop.PendingSteer) != 1 || !strings.Contains(accessor.state.DoomLoop.PendingSteer[0], "Doom loop suspected") {
		t.Fatalf("steer queued at the pause must persist in doomLoop.pendingSteer, got %+v", accessor.state.DoomLoop)
	}
	steer := accessor.state.DoomLoop.PendingSteer[0]
	// The guidance must not be injected mid-pause (dangling function_calls).
	if n := dliCountContaining(dliUserTexts(dliItems(t, accessor.state.Messages)), steer); n != 0 {
		t.Fatalf("steer must not be injected into history while paused")
	}
	pendingID := callKey(accessor.state.PendingToolCalls[0])

	resumeSender := dliSender(s.toolTurn(dliSearch("something else")), s.textTurn("done"))
	result := dliRun(t, resumeSender, CallModelInput{
		Tools: tools, DoomLoop: cfg, StateAccessor: accessor, ApproveToolCalls: []string{pendingID},
	})
	if text, _ := result.Text(context.Background()); text != "done" {
		t.Fatalf("text = %q", text)
	}
	delivered := 0
	for _, req := range resumeSender.requests {
		delivered += dliCountContaining(dliUserTexts(dliRequestItems(t, req)), steer)
	}
	if delivered == 0 {
		t.Fatalf("persisted steer must be delivered in a resumed request")
	}
	if accessor.state.DoomLoop != nil && len(accessor.state.DoomLoop.PendingSteer) != 0 {
		t.Fatalf("delivered steer must be drained from persistence, got %v", accessor.state.DoomLoop.PendingSteer)
	}
}

// TestDoomLoopIntegrationStateRoundTripsJSON mirrors the public-api
// "round-trips state across a process boundary via plain JSON" case at the
// CallModel level: a JSON-serialized state keeps counting on resume.
func TestDoomLoopIntegrationStateRoundTripsJSON(t *testing.T) {
	s := &dliScript{}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := dliSender(s.toolTurn(dliSearch("x")), s.toolTurn(dliSearch("x")), s.textTurn("pause"))
	dliRun(t, sender, CallModelInput{Input: "go", Tools: []Tool{dliSearchTool(&dliCounter{}, nil)}, DoomLoop: true, StateAccessor: accessor})
	b, err := json.Marshal(accessor.state)
	if err != nil {
		t.Fatal(err)
	}
	var restored ConversationState
	if err := json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.DoomLoop == nil || restored.DoomLoop.Tools["web_search"].Streak != 2 {
		t.Fatalf("restored doomLoop = %+v", restored.DoomLoop)
	}
	accessor.state = restored

	counter := &dliCounter{}
	hooks, det, _, _ := dliHooks(nil)
	next := dliSender(s.toolTurn(dliSearch("x")), s.textTurn("ok"))
	dliRun(t, next, CallModelInput{Input: "again", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, StateAccessor: accessor, Hooks: hooks})
	if got := dliActions(det.tool()); len(got) != 1 || got[0] != "block@3" {
		t.Fatalf("streak must continue across the resume (block@3), got %v", got)
	}
	if n := len(counter.get()); n != 0 {
		t.Fatalf("the 3rd identical call must be blocked, ran %d", n)
	}
}

// Upstream executeToolsIfNeeded's stopWhen-final path: when a doom-loop stop
// arms while executing the halted turn's pending calls, the final
// text-coercion request is skipped and the run ends with reason doom_loop.
func TestDoomLoopIntegrationStopOnFinalPathSkipsFinalRequest(t *testing.T) {
	s := &dliScript{}
	sender := dliSender(s.repeat(4, dliSearch("same"))...)
	counter := &dliCounter{}
	manager, _, ends, endsMu := dliHooks(nil)
	result := dliRun(t, sender, CallModelInput{
		Input:    "loop",
		Tools:    []Tool{dliSearchTool(counter, nil)},
		StopWhen: []StopCondition{StepCountIs(1)},
		DoomLoop: DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopRungDisabled(), Block: DoomLoopRungDisabled(), Stop: DoomLoopThreshold(2)}},
		Hooks:    manager,
	})
	if sender.calls != 2 {
		t.Fatalf("stop armed on the final path must skip the final request: got %d requests", sender.calls)
	}
	if got := counter.get(); len(got) != 1 {
		t.Fatalf("the condemned call must not execute; executions=%v", got)
	}
	verdict, err := result.DoomLoopVerdict(context.Background())
	if err != nil || verdict == nil || verdict.Action != DoomLoopActionStop {
		t.Fatalf("expected a stop verdict, got %+v (%v)", verdict, err)
	}
	endsMu.Lock()
	defer endsMu.Unlock()
	if len(*ends) != 1 || (*ends)[0] != SessionEndReasonDoomLoop {
		t.Fatalf("expected SessionEnd(doom_loop), got %v", *ends)
	}
	state, _ := result.State(context.Background())
	calls := map[string]bool{}
	outputs := map[string]bool{}
	for _, item := range state.Messages {
		if item.FunctionCallItem != nil {
			calls[item.FunctionCallItem.CallID] = true
		}
		if item.OutputFunctionCallItem != nil {
			calls[item.OutputFunctionCallItem.CallID] = true
		}
		if item.FunctionCallOutputItem != nil {
			outputs[item.FunctionCallOutputItem.CallID] = true
		}
	}
	for id := range calls {
		if !outputs[id] {
			t.Fatalf("persisted function_call %s has no output (history must stay well-formed)", id)
		}
	}
}

// Server-tool repetition driven end-to-end through CallModel: identical
// server-tool items (detected post-execution, never blocked) build a streak
// on the server-tool-fingerprint detector.
func TestDoomLoopIntegrationServerToolStreak(t *testing.T) {
	var resps []components.OpenResponsesResult
	for i := 1; i <= 3; i++ {
		var item components.OutputItems
		raw := fmt.Sprintf(`{"type":"web_search_call","id":"ws_%d","status":"completed","action":{"type":"search","query":"same query"}}`, i)
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			t.Fatal(err)
		}
		call := components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: fmt.Sprintf("c%d", i), Name: "web_search", Arguments: fmt.Sprintf(`{"query":"q%d"}`, i)})
		resps = append(resps, components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted, ID: fmt.Sprintf("resp_%d", i), Output: []components.OutputItems{item, call}})
	}
	resps = append(resps, completedResponse("done"))
	sender := dliSender(resps...)
	counter := &dliCounter{}
	manager, det, _, _ := dliHooks(nil)
	dliRun(t, sender, CallModelInput{Input: "search", Tools: []Tool{dliSearchTool(counter, nil)}, DoomLoop: true, Hooks: manager})
	var server []DoomLoopDetectedPayload
	for _, p := range det.get() {
		if p.Detector == DoomLoopDetectorServerToolFingerprint {
			server = append(server, p)
		}
	}
	if len(server) == 0 || server[0].ToolName != "server:web_search_call" || server[0].Streak != 2 {
		t.Fatalf("expected a server-tool verdict at streak 2, got %+v", server)
	}
	for _, p := range server {
		if p.Action == DoomLoopActionBlock {
			t.Fatal("server-tool verdicts are post-execution and must never block")
		}
	}
	if got := counter.get(); len(got) != 3 {
		t.Fatalf("client calls with distinct args must all execute, got %v", got)
	}
}
