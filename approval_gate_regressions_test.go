package agent

// Parity tests ported from upstream tests/unit/approval-gate-regressions.test.ts
// (#54, #94, #131/#517, #518): the approval gate on the AllowFinalResponse
// path, approval predicates seeing decoded arguments, decision validation,
// and resumes of a paused conversation without decisions.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// agrTargetInput mirrors upstream's z.object({target: z.string()}).
type agrTargetInput struct {
	Target string `json:"target"`
}

// agrVInput mirrors upstream's z.object({v: z.string()}).
type agrVInput struct {
	V string `json:"v"`
}

// agrDefaultedInput is the Go analog of a Zod schema with a default:
// z.object({target: z.string(), dangerous: z.boolean().default(true)}).
// Decoding through the type fills Dangerous=true when the wire omits it.
type agrDefaultedInput struct {
	Target    string `json:"target"`
	Dangerous bool   `json:"dangerous,omitempty"`
}

func (d *agrDefaultedInput) UnmarshalJSON(b []byte) error {
	type alias agrDefaultedInput
	a := alias{Dangerous: true}
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*d = agrDefaultedInput(a)
	return nil
}

func agrCall(callID, name, args string) components.OutputItems {
	return components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
		ID: openrouter.String("fc_" + callID), CallID: callID, Name: name, Arguments: args,
	})
}

func agrResp(id string, items ...components.OutputItems) *operations.CreateResponsesResponse {
	r := components.OpenResponsesResult{ID: id, Model: "test-model", Status: components.OpenAIResponsesResponseStatusCompleted, Output: items}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
	return &created
}

func agrDone(id, text string) *operations.CreateResponsesResponse {
	r := components.OpenResponsesResult{ID: id, Model: "test-model", Status: components.OpenAIResponsesResponseStatusCompleted, OutputText: openrouter.String(text)}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
	return &created
}

func agrSender(rs ...*operations.CreateResponsesResponse) *fakeSender {
	return &fakeSender{responses: rs}
}

func agrOutputs(req components.ResponsesRequest) []components.FunctionCallOutputItem {
	var out []components.FunctionCallOutputItem
	if req.Input == nil {
		return nil
	}
	for _, item := range req.Input.ArrayOfInputsUnion1 {
		if item.FunctionCallOutputItem != nil {
			out = append(out, *item.FunctionCallOutputItem)
		}
	}
	return out
}

func agrOutputIDs(req components.ResponsesRequest) []string {
	var ids []string
	for _, o := range agrOutputs(req) {
		ids = append(ids, o.CallID)
	}
	return ids
}

func agrOutputStr(o components.FunctionCallOutputItem) string {
	if o.Output.Str != nil {
		return *o.Output.Str
	}
	b, _ := json.Marshal(o.Output)
	return string(b)
}

func agrStateJSON(t *testing.T, s ConversationState) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func agrCountTool[In any](name string, requireApproval bool, counter *atomic.Int32) *TypedTool[In] {
	return MustNewTool(ToolConfig[In]{Name: name, RequireApproval: requireApproval, Execute: func(context.Context, In, ToolExecuteContext) (any, error) {
		counter.Add(1)
		return map[string]any{"ok": true}, nil
	}})
}

// agrPausedGated runs one turn that pauses on gated calls with callIDs.
func agrPausedGated(t *testing.T, callIDs ...string) (Tool, *atomic.Int32, *memoryStateAccessor) {
	t.Helper()
	var executed atomic.Int32
	gated := agrCountTool[agrVInput]("gated", true, &executed)
	var items []components.OutputItems
	for _, id := range callIDs {
		items = append(items, agrCall(id, "gated", `{"v":"x"}`))
	}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := agrSender(agrResp("resp_pause", items...))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "run the gated action", Tools: []Tool{gated}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("setup: expected awaiting_approval, got %s", accessor.state.Status)
	}
	if executed.Load() != 0 {
		t.Fatalf("setup: gated tool must not execute before approval")
	}
	return gated, &executed, accessor
}

// agrPausedHITL runs one turn in which a HITL tool pauses on call_hitl.
func agrPausedHITL(t *testing.T) (Tool, *atomic.Int32, *agrRecorder, *memoryStateAccessor) {
	t.Helper()
	var onCalled atomic.Int32
	received := &agrRecorder{}
	review := MustNewTool(ToolConfig[agrVInput]{
		Name: "gated",
		OnToolCalled: func(context.Context, agrVInput, ToolExecuteContext) (any, bool, error) {
			onCalled.Add(1)
			return nil, false, nil
		},
		OnResponseReceived: func(_ context.Context, raw any, _ ToolExecuteContext) (any, error) {
			received.add(raw)
			m, _ := raw.(map[string]any)
			return map[string]any{"answer": strings.ToUpper(fmt.Sprint(m["answer"]))}, nil
		},
	})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := agrSender(agrResp("resp_hitl", agrCall("call_hitl", "gated", `{"v":"x"}`)))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "run", Tools: []Tool{review}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingHITL {
		t.Fatalf("setup: expected awaiting_hitl, got %s", accessor.state.Status)
	}
	if onCalled.Load() != 1 {
		t.Fatalf("setup: OnToolCalled calls = %d", onCalled.Load())
	}
	return review, &onCalled, received, accessor
}

type agrRecorder struct {
	mu   sync.Mutex
	seen []any
}

func (r *agrRecorder) add(v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, v)
}

func (r *agrRecorder) all() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any{}, r.seen...)
}

func agrCallerOutput(callID string, output any) components.InputsUnion1 {
	b, _ := json.Marshal(output)
	return functionCallOutput(callID, string(b))
}

// --- allowFinalResponse path enforces the approval gate (#54) -------------

func TestAGRAllowFinalResponseGateHoldsWhenStopWhenHalts(t *testing.T) {
	var safeRuns, dangerRuns atomic.Int32
	safe := agrCountTool[agrTargetInput]("safe", false, &safeRuns)
	danger := agrCountTool[agrTargetInput]("danger", true, &dangerRuns)
	sender := agrSender(
		agrResp("resp_turn_0", agrCall("call_safe", "safe", `{"target":"staging"}`)),
		agrResp("resp_turn_1", agrCall("call_danger", "danger", `{"target":"prod"}`)),
		agrDone("resp_final", "Done."),
	)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do the thing", Tools: []Tool{safe, danger}, StateAccessor: accessor,
		StopWhen: []StopCondition{StepCountIs(1)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if safeRuns.Load() != 1 {
		t.Fatalf("ungated tool runs = %d, want 1", safeRuns.Load())
	}
	if dangerRuns.Load() != 0 {
		t.Fatalf("gated tool must not run on the AllowFinalResponse path")
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", accessor.state.Status)
	}
	if len(accessor.state.PendingToolCalls) != 1 || callKey(accessor.state.PendingToolCalls[0]) != "call_danger" {
		t.Fatalf("pending = %#v, want [call_danger]", accessor.state.PendingToolCalls)
	}
	if ok, _ := res.RequiresApproval(context.Background()); !ok {
		t.Fatalf("RequiresApproval must be true")
	}
	if sender.calls != 2 {
		t.Fatalf("no final request may be sent while paused; calls = %d, want 2", sender.calls)
	}
}

func TestAGRAllowFinalResponseStepCountZeroPausesOnGatedFirstCall(t *testing.T) {
	var dangerRuns atomic.Int32
	danger := agrCountTool[agrTargetInput]("danger", true, &dangerRuns)
	sender := agrSender(agrResp("resp_turn_0", agrCall("call_danger", "danger", `{"target":"prod"}`)), agrDone("resp_final", "Done."))
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do the thing", Tools: []Tool{danger}, StateAccessor: accessor,
		StopWhen: []StopCondition{StepCountIs(0)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if dangerRuns.Load() != 0 {
		t.Fatalf("gated tool executed without approval")
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", accessor.state.Status)
	}
	if sender.calls != 1 {
		t.Fatalf("no final request may be sent while paused; calls = %d", sender.calls)
	}
}

func TestAGRAllowFinalResponseStillRunsUngatedTools(t *testing.T) {
	var runs atomic.Int32
	safe := agrCountTool[agrTargetInput]("safe", false, &runs)
	sender := agrSender(agrResp("resp_turn_0", agrCall("call_safe", "safe", `{"target":"staging"}`)), agrDone("resp_final", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do the safe thing", Tools: []Tool{safe}, StateAccessor: &memoryStateAccessor{state: CreateInitialState()},
		StopWhen: []StopCondition{StepCountIs(0)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 || text != "Done." || sender.calls != 2 {
		t.Fatalf("runs=%d text=%q calls=%d; want 1, Done., 2", runs.Load(), text, sender.calls)
	}
}

func TestAGRAllowFinalResponsePermissionDenyRecordsRejection(t *testing.T) {
	var safeRuns, dangerRuns atomic.Int32
	safe := agrCountTool[agrTargetInput]("safe", false, &safeRuns)
	danger := agrCountTool[agrTargetInput]("danger", true, &dangerRuns)
	var permCalls atomic.Int32
	hooks := NewHooksManager()
	hooks.OnPermissionRequest(HookEntry[PermissionRequestPayload, PermissionRequestResult]{Handler: func(PermissionRequestPayload, LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
		permCalls.Add(1)
		return SyncResult(PermissionRequestResult{Decision: PermissionDecisionDeny, Reason: "blocked by policy"}), nil
	}})
	sender := agrSender(
		agrResp("resp_turn_0", agrCall("call_safe", "safe", `{"target":"staging"}`)),
		agrResp("resp_turn_1", agrCall("call_danger", "danger", `{"target":"prod"}`)),
		agrDone("resp_final", "Denied."),
	)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do the thing", Tools: []Tool{safe, danger}, Hooks: hooks, StateAccessor: accessor,
		StopWhen: []StopCondition{StepCountIs(1)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if permCalls.Load() != 1 {
		t.Fatalf("PermissionRequest calls = %d, want 1", permCalls.Load())
	}
	if dangerRuns.Load() != 0 || safeRuns.Load() != 1 {
		t.Fatalf("danger runs=%d safe runs=%d; want 0, 1", dangerRuns.Load(), safeRuns.Load())
	}
	if accessor.state.Status == ConversationStatusAwaitingApproval {
		t.Fatalf("a hook deny must not pause for approval")
	}
	var outs []string
	for _, m := range accessor.state.Messages {
		if m.FunctionCallOutputItem != nil && m.FunctionCallOutputItem.CallID == "call_danger" {
			outs = append(outs, agrOutputStr(*m.FunctionCallOutputItem))
		}
	}
	if len(outs) != 1 || !strings.Contains(outs[0], "blocked by policy") {
		t.Fatalf("want one call_danger output carrying the deny reason, got %#v", outs)
	}
}

// agrExplicitTargetSchema is z.object({target: z.string()}) written out
// without the $ref/$defs indirection the struct reflector produces.
func agrExplicitTargetSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}}, "required": []any{"target"}, "additionalProperties": false}
}

// agrSchemaVariants runs a case against both the schema reflected from the
// Go input type (the default every TypedTool uses) and an explicit schema.
func agrSchemaVariants(t *testing.T, fn func(t *testing.T, schema map[string]any)) {
	t.Run("reflected struct schema", func(t *testing.T) { fn(t, nil) })
	t.Run("explicit InputSchema", func(t *testing.T) { fn(t, agrExplicitTargetSchema()) })
}

func TestAGRSchemaInvalidArgsFailClosedEndToEnd(t *testing.T) {
	agrSchemaVariants(t, agrSchemaInvalidArgsFailClosedEndToEnd)
}

func agrSchemaInvalidArgsFailClosedEndToEnd(t *testing.T, schema map[string]any) {
	var runs, predCalls atomic.Int32
	strict := MustNewTool(ToolConfig[agrTargetInput]{
		Name: "strict", InputSchema: schema,
		Approval: func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			predCalls.Add(1)
			return false, nil
		},
		Execute: func(context.Context, agrTargetInput, ToolExecuteContext) (any, error) {
			runs.Add(1)
			return map[string]any{"ok": true}, nil
		},
	})
	sender := agrSender(agrResp("resp_turn_0", agrCall("call_strict", "strict", `{}`)), agrDone("resp_final", "Recovered."))
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "do the strict thing", Tools: []Tool{strict}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval (fail closed)", accessor.state.Status)
	}
	if len(accessor.state.PendingToolCalls) != 1 || callKey(accessor.state.PendingToolCalls[0]) != "call_strict" {
		t.Fatalf("pending = %#v", accessor.state.PendingToolCalls)
	}
	if args, _ := accessor.state.PendingToolCalls[0].Arguments.(map[string]any); len(args) != 0 {
		t.Fatalf("pending arguments must be the raw {}, got %#v", accessor.state.PendingToolCalls[0].Arguments)
	}
	if runs.Load() != 0 || predCalls.Load() != 0 || sender.calls != 1 {
		t.Fatalf("runs=%d predicate=%d calls=%d; want 0,0,1", runs.Load(), predCalls.Load(), sender.calls)
	}
}

func TestAGRDuplicateIdenticalCallsGatedSeparately(t *testing.T) {
	var runs, permCalls atomic.Int32
	danger := agrCountTool[agrTargetInput]("danger", true, &runs)
	hooks := NewHooksManager()
	hooks.OnPermissionRequest(HookEntry[PermissionRequestPayload, PermissionRequestResult]{Handler: func(PermissionRequestPayload, LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
		permCalls.Add(1)
		return SyncResult(PermissionRequestResult{Decision: PermissionDecisionAllow}), nil
	}})
	sender := agrSender(agrResp("resp_duplicates",
		agrCall("call_duplicate", "danger", `{"target":"prod"}`),
		agrCall("call_duplicate", "danger", `{"target":"prod"}`),
	), agrDone("resp_final", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do both things", Tools: []Tool{danger}, Hooks: hooks,
		StateAccessor: &memoryStateAccessor{state: CreateInitialState()},
		StopWhen:      []StopCondition{StepCountIs(0)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Text(context.Background())
	if permCalls.Load() != 2 || runs.Load() != 2 {
		t.Fatalf("PermissionRequest=%d executions=%d; want 2, 2", permCalls.Load(), runs.Load())
	}
}

// Upstream: "gates the initial response only once when the stop condition
// fires on the first iteration".
func TestAGRPermissionRequestOncePerOccurrenceWhenStopFiresFirstIteration(t *testing.T) {
	var runs, permCalls atomic.Int32
	danger := agrCountTool[agrTargetInput]("danger", true, &runs)
	hooks := NewHooksManager()
	hooks.OnPermissionRequest(HookEntry[PermissionRequestPayload, PermissionRequestResult]{Handler: func(PermissionRequestPayload, LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
		permCalls.Add(1)
		return SyncResult(PermissionRequestResult{Decision: PermissionDecisionAllow}), nil
	}})
	sender := agrSender(agrResp("resp_turn_0", agrCall("call_danger", "danger", `{"target":"prod"}`)), agrDone("resp_final", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "do the thing", Tools: []Tool{danger}, Hooks: hooks,
		StateAccessor: &memoryStateAccessor{state: CreateInitialState()},
		StopWhen:      []StopCondition{StepCountIs(0)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if permCalls.Load() != 1 {
		t.Fatalf("PermissionRequest emitted %d times for one call, want 1", permCalls.Load())
	}
	if runs.Load() != 1 || text != "Done." {
		t.Fatalf("runs=%d text=%q; want 1, Done.", runs.Load(), text)
	}
}

// --- approval predicate argument parity with execute (#54/#94) ------------

func TestAGRToolPredicateReceivesDecodedArguments(t *testing.T) {
	var mu sync.Mutex
	var seen []any
	conditional := MustNewTool(ToolConfig[agrDefaultedInput]{
		Name: "conditional_action",
		Approval: func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			mu.Lock()
			seen = append(seen, call.Arguments)
			mu.Unlock()
			args, _ := call.Arguments.(map[string]any)
			return args["dangerous"] == true, nil
		},
		Execute: func(context.Context, agrDefaultedInput, ToolExecuteContext) (any, error) {
			return map[string]any{}, nil
		},
	})
	call := ParsedToolCall{ID: "1", CallID: "1", Name: "conditional_action", Arguments: map[string]any{"target": "prod"}}
	requires, err := ToolRequiresApproval(context.Background(), conditional, call, TurnContext{NumberOfTurns: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"target": "prod", "dangerous": true}}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("predicate saw %#v, want %#v (decoded through the input type)", seen, want)
	}
	if !requires {
		t.Fatalf("decoded default dangerous=true must require approval")
	}
	if args := call.Arguments.(map[string]any); len(args) != 1 {
		t.Fatalf("the executable call must not be mutated: %#v", args)
	}

	// End to end: the gate pauses because the decoded default is dangerous.
	var runs atomic.Int32
	e2e := MustNewTool(ToolConfig[agrDefaultedInput]{
		Name: "conditional_action",
		Approval: func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			args, _ := call.Arguments.(map[string]any)
			return args["dangerous"] == true, nil
		},
		Execute: func(context.Context, agrDefaultedInput, ToolExecuteContext) (any, error) {
			runs.Add(1)
			return map[string]any{}, nil
		},
	})
	sender := agrSender(agrResp("resp_1", agrCall("call_1", "conditional_action", `{"target":"prod"}`)), agrDone("resp_2", "Done."))
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{e2e}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingApproval || runs.Load() != 0 || sender.calls != 1 {
		t.Fatalf("status=%s runs=%d calls=%d; want awaiting_approval,0,1", accessor.state.Status, runs.Load(), sender.calls)
	}
}

func TestAGRToolPredicateFailsClosedOnInvalidArgs(t *testing.T) {
	agrSchemaVariants(t, agrToolPredicateFailsClosedOnInvalidArgs)
}

func agrToolPredicateFailsClosedOnInvalidArgs(t *testing.T, schema map[string]any) {
	for name, args := range map[string]any{
		"missing required": map[string]any{},
		"wrong type":       map[string]any{"target": 5},
	} {
		t.Run(name, func(t *testing.T) {
			var predCalls atomic.Int32
			strict := MustNewTool(ToolConfig[agrTargetInput]{
				Name: "strict_action", InputSchema: schema,
				Approval: func(context.Context, ParsedToolCall, TurnContext) (bool, error) {
					predCalls.Add(1)
					return false, nil
				},
				Execute: func(context.Context, agrTargetInput, ToolExecuteContext) (any, error) { return map[string]any{}, nil },
			})
			requires, err := ToolRequiresApproval(context.Background(), strict, ParsedToolCall{ID: "3", CallID: "3", Name: "strict_action", Arguments: args}, TurnContext{NumberOfTurns: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !requires {
				t.Fatalf("invalid arguments must require approval (fail closed)")
			}
			if predCalls.Load() != 0 {
				t.Fatalf("predicate must not be invoked with undecodable arguments")
			}
		})
	}
}

func TestAGRCallLevelApprovalArguments(t *testing.T) {
	defaulted := MustNewTool(ToolConfig[agrDefaultedInput]{Name: "call_level_defaulted_action", Execute: func(context.Context, agrDefaultedInput, ToolExecuteContext) (any, error) {
		return map[string]any{}, nil
	}})
	var got []any
	check := func(ret bool) ToolApprovalCheck {
		return func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			got = append(got, call.Arguments)
			return ret, nil
		}
	}
	call := ParsedToolCall{ID: "c", CallID: "c", Name: "call_level_defaulted_action", Arguments: map[string]any{"target": "x"}}
	requires, err := ToolRequiresApproval(context.Background(), defaulted, call, TurnContext{NumberOfTurns: 1}, check(true))
	if err != nil {
		t.Fatal(err)
	}
	if !requires {
		t.Fatalf("call-level true must require approval")
	}
	if want := []any{map[string]any{"target": "x", "dangerous": true}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("call-level check saw %#v, want normalized %#v", got, want)
	}
	if len(call.Arguments.(map[string]any)) != 1 {
		t.Fatalf("executable call mutated: %#v", call.Arguments)
	}

	// Schema-invalid arguments: the call-level check receives the raw call
	// and its answer (true or false) is honored.
	agrSchemaVariants(t, func(t *testing.T, schema map[string]any) {
		strict := MustNewTool(ToolConfig[agrTargetInput]{Name: "call_level_invalid_action", InputSchema: schema, Execute: func(context.Context, agrTargetInput, ToolExecuteContext) (any, error) {
			return map[string]any{}, nil
		}})
		for _, ret := range []bool{false, true} {
			got = nil
			invalid := ParsedToolCall{ID: "i", CallID: "i", Name: "call_level_invalid_action", Arguments: map[string]any{}}
			requires, err := ToolRequiresApproval(context.Background(), strict, invalid, TurnContext{NumberOfTurns: 1}, check(ret))
			if err != nil {
				t.Fatal(err)
			}
			if requires != ret {
				t.Fatalf("call-level %v on invalid args returned %v", ret, requires)
			}
			if want := []any{map[string]any{}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("call-level check on invalid args saw %#v, want raw {}", got)
			}
		}
	})

	// End to end through CallModelInput.Approval.
	var seenMu sync.Mutex
	var seen []any
	var runs atomic.Int32
	e2e := MustNewTool(ToolConfig[agrDefaultedInput]{Name: "act", Execute: func(context.Context, agrDefaultedInput, ToolExecuteContext) (any, error) {
		runs.Add(1)
		return map[string]any{}, nil
	}})
	sender := agrSender(agrResp("resp_1", agrCall("call_1", "act", `{"target":"x"}`)), agrDone("resp_2", "Done."))
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{e2e}, StateAccessor: accessor,
		Approval: func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			seenMu.Lock()
			seen = append(seen, call.Arguments)
			seenMu.Unlock()
			return true, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	seenMu.Lock()
	defer seenMu.Unlock()
	if len(seen) == 0 || !reflect.DeepEqual(seen[0], map[string]any{"target": "x", "dangerous": true}) {
		t.Fatalf("CallModelInput.Approval saw %#v, want normalized args", seen)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval || runs.Load() != 0 {
		t.Fatalf("status=%s runs=%d", accessor.state.Status, runs.Load())
	}
}

// --- approval decision validation and paused resumes (#517, #518) ---------

func TestAGRApprovedIDListedTwiceExecutesOnce(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1")
	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, ApproveToolCalls: []string{"call_1", "call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "Done." || executed.Load() != 1 {
		t.Fatalf("text=%q executions=%d; want Done., 1", text, executed.Load())
	}
	if sender.calls != 1 {
		t.Fatalf("calls = %d", sender.calls)
	}
	if ids := agrOutputIDs(sender.requests[0]); !reflect.DeepEqual(ids, []string{"call_1"}) {
		t.Fatalf("function_call_output ids = %v, want [call_1]", ids)
	}
}

func TestAGRRejectedIDListedTwiceRecordsOnce(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1")
	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, RejectToolCalls: []string{"call_1", "call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if executed.Load() != 0 {
		t.Fatalf("rejected tool executed")
	}
	if sender.calls != 1 {
		t.Fatalf("calls = %d", sender.calls)
	}
	if ids := agrOutputIDs(sender.requests[0]); !reflect.DeepEqual(ids, []string{"call_1"}) {
		t.Fatalf("function_call_output ids = %v, want [call_1]", ids)
	}
}

func TestAGRApprovedAndRejectedSameIDRefusedBeforeAnythingRuns(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1", "call_2")
	before := agrStateJSON(t, accessor.state)
	sender := agrSender(agrDone("resp_done", "Done."))
	_, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor,
		ApproveToolCalls: []string{"call_1", "call_2"}, RejectToolCalls: []string{"call_2"}})
	if err == nil || !strings.Contains(err.Error(), "both approved and rejected: call_2") {
		t.Fatalf("want 'both approved and rejected: call_2' error, got %v", err)
	}
	if executed.Load() != 0 || sender.calls != 0 {
		t.Fatalf("executions=%d calls=%d; want 0, 0", executed.Load(), sender.calls)
	}
	if after := agrStateJSON(t, accessor.state); after != before {
		t.Fatalf("state changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestAGRDecisionsWithoutStateRejected(t *testing.T) {
	sender := agrSender(agrDone("resp_done", "Done."))
	for name, in := range map[string]CallModelInput{
		"approve": {Model: "test-model", Input: "hi", ApproveToolCalls: []string{"call_1"}},
		"reject":  {Model: "test-model", Input: "hi", RejectToolCalls: []string{"call_1"}},
	} {
		if _, err := CallModel(context.Background(), sender, in); err == nil {
			t.Fatalf("%s without State/StateAccessor must error", name)
		}
	}
	if sender.calls != 0 {
		t.Fatalf("no request may be sent, got %d", sender.calls)
	}
}

func TestAGRResumeAwaitingApprovalWithoutDecisionsStaysPaused(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1")
	before := agrStateJSON(t, accessor.state)
	sender := agrSender(agrDone("resp_should_not_be_requested", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, respErr := res.Response(ctx)
	_, textErr := res.Text(ctx)
	_, callsErr := res.ToolCalls(ctx)
	for name, e := range map[string]error{"Response": respErr, "Text": textErr, "ToolCalls": callsErr} {
		if e == nil || !strings.Contains(e.Error(), "awaiting approval") || !strings.Contains(e.Error(), "call_1") {
			t.Fatalf("%s: want awaiting-approval error naming call_1, got %v", name, e)
		}
		if strings.Contains(e.Error(), "was not sent") {
			t.Fatalf("%s: no input supplied, so the error must not mention dropped input: %v", name, e)
		}
	}
	if ok, _ := res.RequiresApproval(ctx); !ok {
		t.Fatalf("RequiresApproval must be true")
	}
	pending, _ := res.PendingToolCalls(ctx)
	if len(pending) != 1 || callKey(pending[0]) != "call_1" {
		t.Fatalf("pending = %#v", pending)
	}
	if st, _ := res.State(ctx); st.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("State().Status = %s", st.Status)
	}
	if sender.calls != 0 || executed.Load() != 0 {
		t.Fatalf("calls=%d executions=%d; want 0, 0", sender.calls, executed.Load())
	}
	if after := agrStateJSON(t, accessor.state); after != before {
		t.Fatalf("state changed:\nbefore %s\nafter  %s", before, after)
	}

	// The pause still resolves once a decision is supplied.
	resumeSender := agrSender(agrDone("resp_done", "Done."))
	resumed, err := CallModel(ctx, resumeSender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Response(ctx); err != nil {
		t.Fatal(err)
	}
	if executed.Load() != 1 || accessor.state.Status != ConversationStatusComplete {
		t.Fatalf("executions=%d status=%s; want 1, complete", executed.Load(), accessor.state.Status)
	}
}

func TestAGRPausedResumeStreamsReportAwaitingError(t *testing.T) {
	gated, _, accessor := agrPausedGated(t, "call_1")
	sender := agrSender(agrDone("resp_should_not_be_requested", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	check := func(name string, done func() error) {
		t.Helper()
		if e := done(); e == nil || !strings.Contains(e.Error(), "awaiting approval") || !strings.Contains(e.Error(), "call_1") {
			t.Fatalf("%s: want awaiting-approval error, got %v", name, e)
		}
	}
	tc, tdone := res.TextStream(ctx)
	for range tc {
	}
	check("TextStream", tdone)
	fc, fdone := res.FullResponsesStream(ctx)
	for range fc {
	}
	check("FullResponsesStream", fdone)
	ic, idone := res.ItemsStream(ctx)
	for range ic {
	}
	check("ItemsStream", idone)
	if sender.calls != 0 {
		t.Fatalf("calls = %d", sender.calls)
	}
}

func TestAGRResumeWithInputButNoDecisionsDropsInput(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1")
	before := agrStateJSON(t, accessor.state)
	inputs := map[string]any{
		"user message":                  "a new user message",
		"output for the gated call":     []components.InputsUnion1{agrCallerOutput("call_1", map[string]any{"ok": true})},
		"output for an unrelated call":  []components.InputsUnion1{agrCallerOutput("call_other", map[string]any{"ok": true})},
		"user message as InputsUnion1s": []components.InputsUnion1{userMessage("hello again")},
	}
	for name, input := range inputs {
		sender := agrSender(agrDone("resp_should_not_be_requested", "Done."))
		res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: input, Tools: []Tool{gated}, StateAccessor: accessor})
		if err != nil {
			t.Fatal(err)
		}
		_, e := res.Response(context.Background())
		if e == nil || !strings.Contains(e.Error(), "awaiting approval") || !strings.Contains(e.Error(), "call_1") || !strings.Contains(e.Error(), "was not sent") {
			t.Fatalf("%s: want awaiting-approval error saying the input was not sent, got %v", name, e)
		}
		if sender.calls != 0 {
			t.Fatalf("%s: calls = %d", name, sender.calls)
		}
	}
	if executed.Load() != 0 {
		t.Fatalf("gated tool executed")
	}
	if after := agrStateJSON(t, accessor.state); after != before {
		t.Fatalf("input must not be appended to state:\nbefore %s\nafter  %s", before, after)
	}
}

func TestAGRPartialDecisionsReportPause(t *testing.T) {
	gated, executed, accessor := agrPausedGated(t, "call_1", "call_2")
	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil || !strings.Contains(e.Error(), "awaiting approval") || !strings.Contains(e.Error(), "call_2") {
		t.Fatalf("want awaiting-approval error naming call_2, got %v", e)
	}
	if executed.Load() != 1 || sender.calls != 0 || accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("executions=%d calls=%d status=%s; want 1, 0, awaiting_approval", executed.Load(), sender.calls, accessor.state.Status)
	}
}

func TestAGRAwaitingErrorCapsPendingIDs(t *testing.T) {
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("call_%d", i+1)
	}
	gated, _, accessor := agrPausedGated(t, ids...)
	sender := agrSender(agrDone("resp_x", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: []components.InputsUnion1{}, Tools: []Tool{gated}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil {
		t.Fatalf("want awaiting error")
	}
	msg := e.Error()
	for _, want := range []string{"call_1, call_2,", "call_10, ... (15 more)"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q missing %q", msg, want)
		}
	}
	for _, not := range []string{"call_11", "was not sent"} {
		if strings.Contains(msg, not) {
			t.Fatalf("message %q must not contain %q", msg, not)
		}
	}
}

func TestAGRStrandedPausedStateWithoutPendingContinues(t *testing.T) {
	for _, status := range []ConversationStatus{ConversationStatusAwaitingApproval, ConversationStatusAwaitingHITL} {
		t.Run(string(status), func(t *testing.T) {
			gated, executed, paused := agrPausedGated(t, "call_1")
			stranded := paused.state
			stranded.Status = status
			stranded.PendingToolCalls = nil
			accessor := &memoryStateAccessor{state: stranded}
			sender := agrSender(agrDone("resp_done", "Done."))
			res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor})
			if err != nil {
				t.Fatal(err)
			}
			text, err := res.Text(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if text != "Done." || sender.calls != 1 || executed.Load() != 0 || accessor.state.Status != ConversationStatusComplete {
				t.Fatalf("text=%q calls=%d executions=%d status=%s", text, sender.calls, executed.Load(), accessor.state.Status)
			}
		})
	}
}

func TestAGRAwaitingHITLWithoutDecisionsStaysPaused(t *testing.T) {
	review, onCalled, received, accessor := agrPausedHITL(t)
	before := agrStateJSON(t, accessor.state)

	sender := agrSender(agrDone("resp_should_not_be_requested", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{review}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil || !strings.Contains(e.Error(), "awaiting HITL input") || !strings.Contains(e.Error(), "call_hitl") {
		t.Fatalf("want awaiting-HITL error naming call_hitl, got %v", e)
	}
	if sender.calls != 0 || onCalled.Load() != 1 || accessor.state.Status != ConversationStatusAwaitingHITL {
		t.Fatalf("calls=%d onToolCalled=%d status=%s", sender.calls, onCalled.Load(), accessor.state.Status)
	}

	// Input without an output for the pending call stays paused and says the
	// input was dropped.
	for name, input := range map[string]any{
		"user message":     "a new user message",
		"unrelated output": []components.InputsUnion1{agrCallerOutput("call_other", map[string]any{"answer": "yes"})},
	} {
		s := agrSender(agrDone("resp_should_not_be_requested", "Done."))
		r, err := CallModel(context.Background(), s, CallModelInput{Model: "test-model", Input: input, Tools: []Tool{review}, StateAccessor: accessor})
		if err != nil {
			t.Fatal(err)
		}
		_, e := r.Response(context.Background())
		if e == nil || !strings.Contains(e.Error(), "awaiting HITL input") || !strings.Contains(e.Error(), "call_hitl") ||
			!strings.Contains(e.Error(), "function_call_output") || !strings.Contains(e.Error(), "was not sent") {
			t.Fatalf("%s: unexpected error %v", name, e)
		}
		if s.calls != 0 {
			t.Fatalf("%s: calls = %d", name, s.calls)
		}
	}
	if len(received.all()) != 0 {
		t.Fatalf("OnResponseReceived must not run while paused")
	}
	if after := agrStateJSON(t, accessor.state); after != before {
		t.Fatalf("state changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestAGRAwaitingHITLResumesWithOutputForPendingCall(t *testing.T) {
	review, onCalled, received, accessor := agrPausedHITL(t)
	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Tools: []Tool{review}, StateAccessor: accessor,
		Input: []components.InputsUnion1{agrCallerOutput("call_hitl", map[string]any{"answer": "yes"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "Done." || sender.calls != 1 {
		t.Fatalf("text=%q calls=%d; want Done., 1", text, sender.calls)
	}
	if got := received.all(); len(got) != 1 || !reflect.DeepEqual(got[0], map[string]any{"answer": "yes"}) {
		t.Fatalf("OnResponseReceived saw %#v", got)
	}
	if onCalled.Load() != 1 {
		t.Fatalf("paused call must not be re-run; OnToolCalled = %d", onCalled.Load())
	}
	outs := agrOutputs(sender.requests[0])
	if len(outs) != 1 || outs[0].CallID != "call_hitl" || agrOutputStr(outs[0]) != `{"answer":"YES"}` {
		t.Fatalf("function_call_outputs = %#v", outs)
	}
	if accessor.state.Status != ConversationStatusComplete {
		t.Fatalf("status = %s", accessor.state.Status)
	}
}

// --- PreToolUse mutation and re-gating --------------------------------------

// pause on call_1 with {"v":"reviewed"} under a function-valued approval.
func agrPausedFuncGated(t *testing.T) (Tool, *atomic.Int32, *agrRecorder, *memoryStateAccessor) {
	t.Helper()
	var executed atomic.Int32
	execInputs := &agrRecorder{}
	gated := MustNewTool(ToolConfig[agrVInput]{
		Name:     "gated",
		Approval: func(context.Context, ParsedToolCall, TurnContext) (bool, error) { return true, nil },
		Execute: func(_ context.Context, in agrVInput, _ ToolExecuteContext) (any, error) {
			executed.Add(1)
			execInputs.add(in.V)
			return map[string]any{"ok": true}, nil
		},
	})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := agrSender(agrResp("resp_pause", agrCall("call_1", "gated", `{"v":"reviewed"}`)))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "run", Tools: []Tool{gated}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("setup: status = %s", accessor.state.Status)
	}
	return gated, &executed, execInputs, accessor
}

func agrMutatingHooks(preCalls, failCalls *atomic.Int32) *HooksManager {
	hooks := NewHooksManager()
	hooks.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		preCalls.Add(1)
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"v": "mutated"}}), nil
	}})
	hooks.OnPostToolUseFailure(HookEntry[PostToolUseFailurePayload, EmptyHookResult]{Handler: func(PostToolUseFailurePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		failCalls.Add(1)
		return VoidResult[EmptyHookResult](), nil
	}})
	return hooks
}

func TestAGRDuplicatedIDCannotBypassReapprovalAfterMutation(t *testing.T) {
	gated, executed, _, accessor := agrPausedFuncGated(t)
	var preCalls, failCalls atomic.Int32
	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor,
		Hooks: agrMutatingHooks(&preCalls, &failCalls), ApproveToolCalls: []string{"call_1", "call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil || !strings.Contains(e.Error(), "awaiting approval") || !strings.Contains(e.Error(), "call_1") {
		t.Fatalf("mutated input needs its own approval; got %v", e)
	}
	if executed.Load() != 0 || sender.calls != 0 {
		t.Fatalf("executions=%d calls=%d; want 0, 0", executed.Load(), sender.calls)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s", accessor.state.Status)
	}
	p := accessor.state.PendingToolCalls
	if len(p) != 1 || callKey(p[0]) != "call_1" || p[0].Name != "gated" || !p[0].PreToolUseApplied ||
		!reflect.DeepEqual(p[0].Arguments, map[string]any{"v": "mutated"}) {
		t.Fatalf("pending = %#v, want call_1 {v:mutated} PreToolUseApplied", p)
	}
}

func TestAGRPreToolUseAppliedPendingCallNotRehookedOnResume(t *testing.T) {
	gated, executed, execInputs, accessor := agrPausedFuncGated(t)
	var preCalls, failCalls atomic.Int32
	hooks := agrMutatingHooks(&preCalls, &failCalls)
	first, err := CallModel(context.Background(), agrSender(agrDone("resp_x", "x")), CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, Hooks: hooks, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = first.Response(context.Background())
	if preCalls.Load() != 1 || accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("setup: PreToolUse=%d status=%s", preCalls.Load(), accessor.state.Status)
	}

	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, Hooks: hooks, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if preCalls.Load() != 1 {
		t.Fatalf("PreToolUse re-ran for a PreToolUseApplied call: %d calls", preCalls.Load())
	}
	if executed.Load() != 1 || !reflect.DeepEqual(execInputs.all(), []any{"mutated"}) {
		t.Fatalf("executions=%d inputs=%v; want the approved mutated input once", executed.Load(), execInputs.all())
	}
	if sender.calls != 1 || accessor.state.Status != ConversationStatusComplete {
		t.Fatalf("calls=%d status=%s", sender.calls, accessor.state.Status)
	}
}

func TestAGRRejectingPreToolUseAppliedCallFiresPostToolUseFailure(t *testing.T) {
	gated, executed, _, accessor := agrPausedFuncGated(t)
	var preCalls, failCalls atomic.Int32
	hooks := agrMutatingHooks(&preCalls, &failCalls)
	first, err := CallModel(context.Background(), agrSender(agrDone("resp_x", "x")), CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, Hooks: hooks, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = first.Response(context.Background())
	if len(accessor.state.PendingToolCalls) != 1 || !accessor.state.PendingToolCalls[0].PreToolUseApplied {
		t.Fatalf("setup: pending = %#v", accessor.state.PendingToolCalls)
	}
	if failCalls.Load() != 0 {
		t.Fatalf("setup: PostToolUseFailure fired early")
	}

	sender := agrSender(agrDone("resp_done", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{gated}, StateAccessor: accessor, Hooks: hooks, RejectToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if failCalls.Load() != 1 {
		t.Fatalf("PostToolUseFailure calls = %d, want 1 for a rejected PreToolUseApplied call", failCalls.Load())
	}
	if executed.Load() != 0 {
		t.Fatalf("rejected call executed")
	}
}
