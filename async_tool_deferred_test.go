package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Parity tests for upstream tests/unit/async-tool-deferred.test.ts.

type atdContract struct {
	ContractID string `json:"contractId"`
}

var atdLegalOutputSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"approved": map[string]any{"type": "boolean"},
		"notes":    map[string]any{"type": "string"},
	},
	"required": []any{"approved"},
}

var atdContractInputSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"contractId": map[string]any{"type": "string"}},
	"required":   []any{"contractId"},
}

func atdLegalReviewWith(outputSchema map[string]any) *TypedTool[atdContract] {
	return MustNewTool(ToolConfig[atdContract]{
		Name:         "request_legal_review",
		Lifecycle:    ToolLifecycleDeferred,
		InputSchema:  atdContractInputSchema,
		OutputSchema: outputSchema,
		Ack:          "Legal review requested.",
		Run: func(ctx context.Context, in atdContract, rc ToolRunContext) (any, error) {
			if in.ContractID == "trivial" {
				return map[string]any{"approved": true}, nil
			}
			h, err := rc.Defer("ticket_" + in.ContractID)
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	})
}

func atdLegalReview() *TypedTool[atdContract] { return atdLegalReviewWith(atdLegalOutputSchema) }

// atdPause runs the conversation into an awaiting_async_tools pause on
// ticket_c-9 and returns its accessor.
func atdPause(t *testing.T, tool *TypedTool[atdContract]) *memoryStateAccessor {
	t.Helper()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := atpFake(atpCallResp("resp_1", atpCall("call_d1", "request_legal_review", `{"contractId":"c-9"}`)))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "review contract c-9", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	state, err := result.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != ConversationStatusAwaitingAsyncTools {
		t.Fatalf("expected awaiting_async_tools, got %s", state.Status)
	}
	return accessor
}

func atdStateJSON(t *testing.T, a *memoryStateAccessor) string {
	t.Helper()
	b, err := json.Marshal(a.state)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDeferredPausesWithPlaceholder(t *testing.T) {
	tool := atdLegalReview()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := atpFake(atpCallResp("resp_1", atpCall("call_d1", "request_legal_review", `{"contractId":"c-9"}`)))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "review contract c-9", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	state, err := result.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != ConversationStatusAwaitingAsyncTools {
		t.Fatalf("status = %s", state.Status)
	}
	if len(state.PendingAsyncTools) != 1 {
		t.Fatalf("expected one pending async tool, got %+v", state.PendingAsyncTools)
	}
	p := state.PendingAsyncTools[0]
	if p.CallID != "call_d1" || p.TaskID != "ticket_c-9" || p.Name != "request_legal_review" || p.Mode != ToolTaskModeDefer || p.Status != ToolTaskStatusWorking {
		t.Fatalf("pending entry mismatch: %+v", p)
	}
	if p.ToolFingerprint == "" || p.ToolFingerprint != tool.fingerprint() {
		t.Fatalf("pending entry must carry the tool fingerprint (#180), got %q", p.ToolFingerprint)
	}
	if p.StartedAt == 0 {
		t.Fatalf("startedAt must be set")
	}
	if sender.calls != 1 {
		t.Fatalf("deferred pause must not send a follow-up, got %d requests", sender.calls)
	}
	// The placeholder is persisted (the round is fully paired).
	out, ok := atpOutputFor(accessor.state.Messages, "call_d1")
	if !ok {
		t.Fatalf("placeholder must be persisted")
	}
	want := map[string]any{
		"status": "pending",
		"taskId": "ticket_c-9",
		"check":  true,
		"note":   `Legal review requested. The result will be delivered to you automatically when ready. To check progress, steer, or cancel, call the task tool with { "taskId": "ticket_c-9" }. Keep working on other steps meanwhile.`,
	}
	if got := atpDecode(t, out); !jsonEqualAny(got, want) {
		t.Fatalf("placeholder mismatch:\n got %v\nwant %v", got, want)
	}
	if accessor.state.Status != ConversationStatusAwaitingAsyncTools || len(accessor.state.PendingAsyncTools) != 1 {
		t.Fatalf("pause must be saved through the accessor: %+v", accessor.state)
	}
	if req, err := result.RequiresApproval(context.Background()); err != nil || !req {
		t.Fatalf("RequiresApproval must report true for an async pause, got %v %v", req, err)
	}
	evs := atpToolEvents(t, result)
	started := atpEventsOfType(evs, "tool.async_started")
	if len(started) != 1 || started[0].Mode != string(ToolTaskModeDefer) || started[0].TaskID != "ticket_c-9" {
		t.Fatalf("expected tool.async_started(defer), got %+v", started)
	}
}

func TestDeferredPlainValueResolvesSynchronously(t *testing.T) {
	tool := atdLegalReview()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := atpFake(atpCallResp("resp_1", atpCall("call_d2", "request_legal_review", `{"contractId":"trivial"}`)), atpTextResp("resp_2", "approved!"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "review", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "resp_2" || sender.calls != 2 {
		t.Fatalf("expected 2 requests ending at resp_2, got %s / %d", resp.ID, sender.calls)
	}
	if out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_d2"); !strings.Contains(out, `"approved":true`) {
		t.Fatalf("plain output expected, got %q", out)
	}
	state, _ := result.State(context.Background())
	if state.Status != ConversationStatusComplete || len(state.PendingAsyncTools) != 0 {
		t.Fatalf("expected complete without pending async tools, got %s %+v", state.Status, state.PendingAsyncTools)
	}
}

func TestDeferredRunErrorYieldsErrorOutput(t *testing.T) {
	failing := MustNewTool(ToolConfig[atpEmpty]{
		Name: "failing_start", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleDeferred, OutputSchema: atpOKSchema,
		Run: func(context.Context, atpEmpty, ToolRunContext) (any, error) {
			return nil, errors.New("external system down")
		},
	})
	sender := atpFake(atpCallResp("resp_1", atpCall("call_f1", "failing_start", `{}`)), atpTextResp("resp_2", "could not start"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{failing}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "resp_2" {
		t.Fatalf("loop must continue, got %s", resp.ID)
	}
	if out, _ := atpOutputFor(atpItems(sender.requests[1]), "call_f1"); !strings.Contains(out, "external system down") {
		t.Fatalf("expected error output, got %q", out)
	}
}

func TestDeferredDeferOnNonDeferredToolErrors(t *testing.T) {
	for _, lc := range []ToolLifecycle{ToolLifecycleSync, ToolLifecycleBackground} {
		t.Run(string(lc), func(t *testing.T) {
			var deferErr error
			tool := MustNewTool(ToolConfig[atpEmpty]{
				Name: "not_deferred", InputSchema: atpEmptyInputSchema, Lifecycle: lc, OutputSchema: atpOKSchema, Grace: atpDur(0),
				Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
					h, err := rc.Defer("t-1")
					if err != nil {
						deferErr = err
						return nil, err
					}
					return h, nil
				},
			})
			sender := atpFake(atpCallResp("resp_1", atpCall("call_x", "not_deferred", `{}`)), atpTextResp("resp_2", "ok"), atpTextResp("resp_3", "ok"))
			result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := result.Text(context.Background()); err != nil {
				t.Fatal(err)
			}
			if deferErr == nil || !strings.Contains(deferErr.Error(), "only available on lifecycle: 'deferred'") {
				t.Fatalf("rc.Defer on a %s tool must error, got %v", lc, deferErr)
			}
			state, _ := result.State(context.Background())
			if state.Status == ConversationStatusAwaitingAsyncTools {
				t.Fatalf("a failed Defer must not pause the run")
			}
		})
	}
}

func TestDeferredResolveWithoutRunRecordsEnvelope(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	result, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": true, "notes": "LGTM"})
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatalf("Resolve without Run must return nil")
	}
	state := accessor.state
	if state.Status != ConversationStatusInProgress {
		t.Fatalf("status = %s, want in_progress", state.Status)
	}
	if len(state.SettledAsyncCallIDs) != 1 || state.SettledAsyncCallIDs[0] != "call_d1" {
		t.Fatalf("settled ids = %v", state.SettledAsyncCallIDs)
	}
	if len(state.PendingAsyncTools) != 1 || state.PendingAsyncTools[0].Status != ToolTaskStatusCompleted {
		t.Fatalf("settled entry must be kept with terminal status: %+v", state.PendingAsyncTools)
	}
	envs := atpEnvelopes(state.Messages)
	if len(envs) != 1 {
		t.Fatalf("expected one envelope message, got %v", envs)
	}
	env := atpParseEnvelopes(t, envs[0])[0]
	want := map[string]any{"type": "tool_task_result", "tool": "request_legal_review", "taskId": "ticket_c-9", "callId": "call_d1", "status": "completed", "result": map[string]any{"approved": true, "notes": "LGTM"}}
	if !jsonEqualAny(env, want) {
		t.Fatalf("envelope mismatch:\n got %v\nwant %v", env, want)
	}
	if outs := atpOutputsFor(state.Messages, "call_d1"); len(outs) != 1 {
		t.Fatalf("only the placeholder may pair call_d1, got %d outputs", len(outs))
	}
}

func TestDeferredResolveWithRunContinues(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	sender := atpFake(atpTextResp("resp_2", "The contract was approved."))
	result, err := tool.Resolve(context.Background(), sender, DeferredCompletion{State: accessor, TaskID: "ticket_c-9", Run: &CallModelInput{Model: "openai/test"}}, map[string]any{"approved": true})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatalf("Resolve with Run must return the continuing ModelResult")
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text != "The contract was approved." {
		t.Fatalf("text = %q", text)
	}
	if sender.calls != 1 {
		t.Fatalf("expected exactly one request, got %d", sender.calls)
	}
	items := atpItems(sender.requests[0])
	envIdx, phIdx := atpEnvelopeIndex(items), atpOutputIndex(items, "call_d1")
	if envIdx < 0 || phIdx < 0 || envIdx <= phIdx {
		t.Fatalf("request must carry the envelope after the placeholder (env=%d placeholder=%d)", envIdx, phIdx)
	}
	if n := len(atpOutputsFor(items, "call_d1")); n != 1 {
		t.Fatalf("exactly one function_call_output for call_d1, got %d", n)
	}
	// The continuation registers the deferred tool (and therefore the task tool).
	names := atpToolNames(sender.requests[0])
	if len(names) != 2 || names[0] != "request_legal_review" || names[1] != TaskToolName {
		t.Fatalf("continuation tools = %v", names)
	}
	state, _ := result.State(context.Background())
	if state.Status != ConversationStatusComplete {
		t.Fatalf("status = %s", state.Status)
	}
}

func TestDeferredResolveValidatesOutputBeforePersisting(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	before := atdStateJSON(t, accessor)
	saves := accessor.saves
	_, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": "yes"})
	if err == nil {
		t.Fatalf("invalid output must be rejected")
	}
	if accessor.saves != saves || atdStateJSON(t, accessor) != before {
		t.Fatalf("nothing may be persisted on validation failure")
	}
}

func TestDeferredDoubleResolve(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	if _, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": true}); err != nil {
		t.Fatal(err)
	}
	saves := accessor.saves
	_, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": false})
	var settledErr *ToolTaskAlreadySettledError
	if !errors.As(err, &settledErr) {
		t.Fatalf("second Resolve must return *ToolTaskAlreadySettledError, got %v", err)
	}
	if settledErr.TaskID != "ticket_c-9" || settledErr.CallID != "call_d1" {
		t.Fatalf("error identity mismatch: %+v", settledErr)
	}
	ignored, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9", IfSettled: IfSettledIgnore}, map[string]any{"approved": false})
	if err != nil || ignored != nil {
		t.Fatalf("IfSettled ignore must no-op, got %v %v", ignored, err)
	}
	if accessor.saves != saves {
		t.Fatalf("rejected / ignored resolutions must not save")
	}
	if n := len(atpEnvelopes(accessor.state.Messages)); n != 1 {
		t.Fatalf("exactly one envelope may be recorded, got %d", n)
	}
	// Resolution by callId after settlement also hits the guard.
	_, err = ResumeToolResults(context.Background(), atpFailSender{t}, ResumeToolResultsRequest{State: accessor, Results: []ResumeToolResultEntry{{CallID: "call_d1", Output: map[string]any{"approved": true}}}})
	if !errors.As(err, &settledErr) {
		t.Fatalf("resolve-by-callId after settlement must return *ToolTaskAlreadySettledError, got %v", err)
	}
}

func TestDeferredFailAndCancelStatuses(t *testing.T) {
	cases := []struct {
		name       string
		do         func(tool *TypedTool[atdContract], a *memoryStateAccessor) error
		wantStatus ToolTaskStatus
		wantEnv    string
		wantText   string
	}{
		{"fail", func(tool *TypedTool[atdContract], a *memoryStateAccessor) error {
			_, err := tool.Fail(context.Background(), atpFailSender{t}, DeferredCompletion{State: a, TaskID: "ticket_c-9"}, errors.New("reviewer unavailable"))
			return err
		}, ToolTaskStatusFailed, "failed", "reviewer unavailable"},
		{"cancel", func(tool *TypedTool[atdContract], a *memoryStateAccessor) error {
			_, err := tool.Cancel(context.Background(), atpFailSender{t}, DeferredCompletion{State: a, TaskID: "ticket_c-9"}, "contract withdrawn")
			return err
		}, ToolTaskStatusCancelled, "cancelled", "contract withdrawn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := atdLegalReview()
			accessor := atdPause(t, tool)
			if err := tc.do(tool, accessor); err != nil {
				t.Fatal(err)
			}
			envs := atpEnvelopes(accessor.state.Messages)
			if len(envs) != 1 {
				t.Fatalf("expected one envelope, got %v", envs)
			}
			env := atpParseEnvelopes(t, envs[0])[0]
			if env["status"] != tc.wantEnv || env["error"] != tc.wantText || env["result"] != nil {
				t.Fatalf("envelope mismatch: %v", env)
			}
			if got := accessor.state.PendingAsyncTools[0].Status; got != tc.wantStatus {
				t.Fatalf("persisted status = %s, want %s", got, tc.wantStatus)
			}
		})
	}
}

func TestDeferredResumeToolResultsByCallID(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	_, err := ResumeToolResults(context.Background(), atpFailSender{t}, ResumeToolResultsRequest{State: accessor, Results: []ResumeToolResultEntry{{TaskID: "nope", Output: map[string]any{}}}})
	if err == nil || !strings.Contains(err.Error(), "no pending async tool task") {
		t.Fatalf("unknown task must error, got %v", err)
	}
	res, err := ResumeToolResults(context.Background(), atpFailSender{t}, ResumeToolResultsRequest{State: accessor, Tools: []Tool{tool}, Results: []ResumeToolResultEntry{{CallID: "call_d1", Output: map[string]any{"approved": true}}}})
	if err != nil || res != nil {
		t.Fatalf("resolve by callId must record and return nil, got %v %v", res, err)
	}
	if accessor.state.PendingAsyncTools[0].Status != ToolTaskStatusCompleted || len(accessor.state.SettledAsyncCallIDs) != 1 {
		t.Fatalf("task must be settled: %+v", accessor.state)
	}
	if accessor.state.Status != ConversationStatusInProgress {
		t.Fatalf("status = %s", accessor.state.Status)
	}
}

func TestDeferredResolveRejectsOtherToolsTask(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	accessor.state.PendingAsyncTools = append(accessor.state.PendingAsyncTools, PendingAsyncTool{CallID: "call_other", TaskID: "ticket_other_tool", Name: "payment_authorization", Mode: ToolTaskModeDefer, Status: ToolTaskStatusWorking, StartedAt: 1})
	before := atdStateJSON(t, accessor)
	_, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_other_tool"}, map[string]any{"approved": true})
	if err == nil || !strings.Contains(err.Error(), "payment_authorization") {
		t.Fatalf("Resolve must refuse another tool's task, got %v", err)
	}
	if atdStateJSON(t, accessor) != before {
		t.Fatalf("nothing may be persisted")
	}
}

func TestDeferredResumeFailsClosedWhenOwningToolMissing(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	other := MustNewTool(ToolConfig[atpEmpty]{Name: "unrelated", InputSchema: atpEmptyInputSchema, Execute: func(context.Context, atpEmpty, ToolExecuteContext) (any, error) { return nil, nil }})
	_, err := ResumeToolResults(context.Background(), atpFailSender{t}, ResumeToolResultsRequest{State: accessor, Tools: []Tool{other}, Results: []ResumeToolResultEntry{{TaskID: "ticket_c-9", Output: map[string]any{"approved": true}}}})
	if err == nil || !strings.Contains(err.Error(), "cannot be validated") {
		t.Fatalf("expected fail-closed error, got %v", err)
	}
	if accessor.state.PendingAsyncTools[0].Status != ToolTaskStatusWorking {
		t.Fatalf("nothing may be persisted")
	}
}

// #180: a different tool instance sharing the public name but with a looser
// OutputSchema must not settle (or bypass validation of) another's task.
func TestDeferredFingerprintMismatchRejected(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	spoof := atdLegalReviewWith(map[string]any{})
	if spoof.fingerprint() == tool.fingerprint() {
		t.Fatalf("precondition: fingerprints must differ")
	}
	ops := map[string]func() error{
		"resolve": func() error {
			_, err := spoof.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": "bypassed", "injected": true})
			return err
		},
		"fail": func() error {
			_, err := spoof.Fail(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, errors.New("spoofed failure"))
			return err
		},
		"cancel": func() error {
			_, err := spoof.Cancel(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, "spoofed cancel")
			return err
		},
		"resumeToolResults": func() error {
			_, err := ResumeToolResults(context.Background(), atpFailSender{t}, ResumeToolResultsRequest{State: accessor, Tools: []Tool{spoof}, Results: []ResumeToolResultEntry{{TaskID: "ticket_c-9", Output: map[string]any{"approved": "bypassed"}}}})
			return err
		},
	}
	for name, op := range ops {
		if err := op(); err == nil || !strings.Contains(err.Error(), "schema mismatch") {
			t.Fatalf("%s by a same-name substitute must fail with schema mismatch, got %v", name, err)
		}
	}
	if accessor.state.PendingAsyncTools[0].Status != ToolTaskStatusWorking || len(accessor.state.SettledAsyncCallIDs) != 0 {
		t.Fatalf("nothing may be persisted: %+v", accessor.state)
	}
	// An equivalent definition (another process) can still resolve after a
	// JSON round-trip of the state.
	b, err := json.Marshal(accessor.state)
	if err != nil {
		t.Fatal(err)
	}
	var restored ConversationState
	if err := json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	other := &memoryStateAccessor{state: restored}
	if _, err := atdLegalReview().Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: other, TaskID: "ticket_c-9"}, map[string]any{"approved": true}); err != nil {
		t.Fatalf("an equivalent tool definition must resolve after a JSON round-trip: %v", err)
	}
}

func TestDeferredStateRoundTripsAsyncFields(t *testing.T) {
	accessor := atdPause(t, atdLegalReview())
	b, err := json.Marshal(accessor.state)
	if err != nil {
		t.Fatal(err)
	}
	var restored ConversationState
	if err := json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Status != ConversationStatusAwaitingAsyncTools || len(restored.PendingAsyncTools) != 1 || restored.PendingAsyncTools[0].ToolFingerprint == "" {
		t.Fatalf("async fields must survive JSON: %+v", restored)
	}
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	// ConversationState itself uses Go field names; the entry uses upstream keys.
	pending, _ := raw["PendingAsyncTools"].([]any)
	if len(pending) != 1 {
		t.Fatalf("PendingAsyncTools missing: %s", b)
	}
	entry := pending[0].(map[string]any)
	for _, k := range []string{"callId", "taskId", "name", "mode", "status", "startedAt", "toolFingerprint"} {
		if _, ok := entry[k]; !ok {
			t.Fatalf("persisted entry missing %q: %v", k, entry)
		}
	}
}

func TestDeferredRecordOnlyResolveDeliveredOnNextCallModel(t *testing.T) {
	tool := atdLegalReview()
	accessor := atdPause(t, tool)
	if _, err := tool.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "ticket_c-9"}, map[string]any{"approved": true}); err != nil {
		t.Fatal(err)
	}
	sender := atpFake(atpTextResp("resp_2", "approved, thanks"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "any news?", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	items := atpItems(sender.requests[0])
	envIdx := atpEnvelopeIndex(items)
	if envIdx < 0 || envIdx <= atpOutputIndex(items, "call_d1") {
		t.Fatalf("the recorded envelope must ride the next request after the placeholder")
	}
	texts := atpUserTexts(items)
	if len(texts) == 0 || texts[len(texts)-1] != "any news?" {
		t.Fatalf("the fresh prompt must follow the envelope, got %v", texts)
	}
}

// Task ids are the resolution key: a taskId already used by another pending
// task in the conversation is rejected with an error output.
func TestDeferredDuplicateTaskIDAcrossCallsRejected(t *testing.T) {
	tool := MustNewTool(ToolConfig[atpEmpty]{
		Name: "fixed_ticket", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleDeferred, OutputSchema: atpOKSchema,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			h, err := rc.Defer("dup-1")
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	first := atpFake(atpCallResp("resp_1", atpCall("call_a", "fixed_ticket", `{}`)))
	r1, err := CallModel(context.Background(), first, CallModelInput{Model: "openai/test", Input: "start", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r1.State(context.Background()); st.Status != ConversationStatusAwaitingAsyncTools {
		t.Fatalf("first call must pause, got %s", st.Status)
	}
	second := atpFake(atpCallResp("resp_2", atpCall("call_b", "fixed_ticket", `{}`)), atpTextResp("resp_3", "ok"))
	r2, err := CallModel(context.Background(), second, CallModelInput{Model: "openai/test", Input: "again", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if second.calls != 2 {
		t.Fatalf("a rejected duplicate must not pause; expected a follow-up, got %d requests", second.calls)
	}
	out, ok := atpOutputFor(atpItems(second.requests[1]), "call_b")
	if !ok {
		t.Fatalf("call_b must be answered")
	}
	msg := fmt.Sprint(atpDecode(t, out)["error"])
	if !strings.Contains(msg, `taskId "dup-1" is already in use by another pending task`) || !strings.Contains(msg, "call_a") {
		t.Fatalf("expected duplicate-taskId error, got %q", out)
	}
	st, _ := r2.State(context.Background())
	count := 0
	for _, p := range st.PendingAsyncTools {
		if p.TaskID == "dup-1" {
			count++
			if p.CallID != "call_a" {
				t.Fatalf("the original pending entry must be kept, got %+v", p)
			}
		}
	}
	if count != 1 {
		t.Fatalf("exactly one pending entry for dup-1, got %+v", st.PendingAsyncTools)
	}
}

func TestDeferredResolveOnNonDeferredToolErrors(t *testing.T) {
	bg := MustNewTool(ToolConfig[atpEmpty]{Name: "bg", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleBackground, OutputSchema: atpOKSchema, Run: func(context.Context, atpEmpty, ToolRunContext) (any, error) { return nil, nil }})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	if _, err := bg.Resolve(context.Background(), atpFailSender{t}, DeferredCompletion{State: accessor, TaskID: "x"}, map[string]any{"ok": true}); err == nil {
		t.Fatalf("Resolve on a background tool must error")
	}
}
