package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// Ported from upstream hooks-session-lifecycle.test.ts ("emits
// SessionEnd(user) when the run is interrupted via state") and
// tool-choice-relaxation.test.ts ("clears consumed choice state when an
// interrupted run becomes a fresh request"): the loop polls the
// StateAccessor at the top of each iteration and stops on InterruptedBy.

// interruptingAccessor reports InterruptedBy on every load from the
// N-th onward (the first load happens in CallModel).
type interruptingAccessor struct {
	mu        sync.Mutex
	state     *ConversationState
	loads     int
	interrupt int
}

func (a *interruptingAccessor) Load(context.Context) (*ConversationState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loads++
	if a.state == nil {
		return nil, nil
	}
	s := *a.state
	if a.interrupt > 0 && a.loads >= a.interrupt {
		by := "user"
		s.InterruptedBy = &by
	}
	return &s, nil
}

func (a *interruptingAccessor) Save(_ context.Context, s ConversationState) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state = &s
	return nil
}

func interruptCallResponse(id, callID string) components.OpenResponsesResult {
	call := components.OutputFunctionCallItem{CallID: callID, Name: "search", Arguments: `{"query":"go"}`}
	return components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted, ID: id, Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(call)}}
}

func TestInterruptionViaStateEndsSessionWithUser(t *testing.T) {
	ctx := context.Background()
	initial := CreateInitialState()
	accessor := &interruptingAccessor{state: &initial, interrupt: 2}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(interruptCallResponse("resp_1", "call_1"))
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{&created}}

	var executed int
	tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		executed++
		return "ok", nil
	}})
	manager := NewHooksManager()
	var ends []SessionEndReason
	manager.OnSessionEnd(HookEntry[SessionEndPayload, EmptyHookResult]{Handler: func(p SessionEndPayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		ends = append(ends, p.Reason)
		return VoidResult[EmptyHookResult](), nil
	}})

	result, err := CallModel(ctx, sender, CallModelInput{Model: "m", Input: "hi", Tools: []Tool{tool}, StateAccessor: accessor, Hooks: manager, MaxTurns: 10})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "resp_1" {
		t.Fatalf("interrupted run should surface the current response, got %q", resp.ID)
	}
	if sender.calls != 1 || executed != 0 {
		t.Fatalf("interruption must stop before further work: calls=%d executed=%d", sender.calls, executed)
	}
	if len(ends) != 1 || ends[0] != SessionEndReasonUser {
		t.Fatalf("expected exactly one SessionEnd(user), got %v", ends)
	}
	stored := accessor.state
	if stored.Status != ConversationStatusInterrupted {
		t.Fatalf("expected status interrupted, got %s", stored.Status)
	}
	if stored.PartialResponse == nil || len(stored.PartialResponse.ToolCalls) != 1 || stored.PartialResponse.ToolCalls[0].CallID != "call_1" {
		t.Fatalf("expected the partial response with its tool call, got %+v", stored.PartialResponse)
	}
}

func TestInterruptionClearsConsumedToolChoiceAndFreshRunRearms(t *testing.T) {
	ctx := context.Background()
	accessor := &interruptingAccessor{interrupt: 2}
	initial := CreateInitialState()
	accessor.state = &initial
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(interruptCallResponse("resp_1", "call_1"))
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{&created}}
	required := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceRequired(components.OpenAIResponsesToolChoiceRequiredRequired)

	result, err := CallModel(ctx, sender, CallModelInput{Model: "m", Input: "weather?", Tools: []Tool{searchTool(t)}, StateAccessor: accessor, Request: components.ResponsesRequest{ToolChoice: &required}, MaxTurns: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(ctx); err != nil {
		t.Fatal(err)
	}
	if accessor.state.Status != ConversationStatusInterrupted {
		t.Fatalf("expected interrupted, got %s", accessor.state.Status)
	}
	if accessor.state.ConsumedForcedToolChoiceKey != "" {
		t.Fatalf("interruption must clear the consumed forced tool choice, got %q", accessor.state.ConsumedForcedToolChoiceKey)
	}

	// A fresh request on the interrupted conversation re-arms the forced choice.
	accessor.interrupt = 0
	approvalTool := MustNewTool(ToolConfig[sampleInput]{Name: "search", RequireApproval: true, Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return "ok", nil }})
	created2 := operations.CreateCreateResponsesResponseOpenResponsesResult(interruptCallResponse("resp_2", "call_2"))
	sender2 := &fakeSender{responses: []*operations.CreateResponsesResponse{&created2}}
	result2, err := CallModel(ctx, sender2, CallModelInput{Model: "m", Input: "fresh request", Tools: []Tool{approvalTool}, StateAccessor: accessor, Request: components.ResponsesRequest{ToolChoice: &required}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result2.Response(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sender2.requests[0].ToolChoice; got == nil || got.OpenAIResponsesToolChoiceRequired == nil {
		t.Fatalf("fresh run must send the forced choice again, got %+v", got)
	}
}

// fatalTool is a custom Tool whose Execute returns a fatal (non-tool) error.
type fatalTool struct{ Tool }

func (fatalTool) Execute(context.Context, json.RawMessage, ToolExecuteContext) (ToolExecutionResult, error) {
	return ToolExecutionResult{}, errors.New("executor exploded")
}

// Ported from upstream executeToolRound's Promise.allSettled semantics: a
// call whose execution rejects outright becomes that call's error output;
// its siblings still run and the loop continues.
func TestRoundContinuesWhenOneCallFailsOutright(t *testing.T) {
	ctx := context.Background()
	var okRuns int
	okTool := MustNewTool(ToolConfig[sampleInput]{Name: "ok", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		okRuns++
		return "fine", nil
	}})
	bad := fatalTool{Tool: MustNewTool(ToolConfig[sampleInput]{Name: "bad", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return nil, nil }})}
	first := components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted, ID: "resp_1", Output: []components.OutputItems{
		components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "c_ok", Name: "ok", Arguments: `{"query":"a"}`}),
		components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "c_bad", Name: "bad", Arguments: `{"query":"b"}`}),
	}}
	second := completedResponse("done")
	sender := twoTurnSender(first, second)
	result, err := CallModel(ctx, sender, CallModelInput{Model: "m", Input: "hi", Tools: []Tool{okTool, bad}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(ctx)
	if err != nil {
		t.Fatalf("one failing call must not fail the run: %v", err)
	}
	if text != "done" || okRuns != 1 || sender.calls != 2 {
		t.Fatalf("expected the loop to continue: text=%q okRuns=%d calls=%d", text, okRuns, sender.calls)
	}
	var badOutput string
	for _, item := range requestInputItems(sender.requests[1].Input) {
		if o := item.FunctionCallOutputItem; o != nil && o.CallID == "c_bad" && o.Output.Str != nil {
			badOutput = *o.Output.Str
		}
	}
	if !strings.Contains(badOutput, "executor exploded") {
		t.Fatalf("failing call should get an error output, got %q", badOutput)
	}
}

// Blocking getters honor their context (idiomatic divergence #1): a caller
// can stop waiting without cancelling the run.
func TestGettersHonorContextCancellation(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Execute: func(ctx context.Context, _ sampleInput, _ ToolExecuteContext) (any, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "late", nil
	}})
	sender := twoTurnSender(interruptCallResponse("resp_1", "call_1"), completedResponse("done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "m", Input: "hi", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := result.Text(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Text must return the context error while the run is still going, got %v", err)
	}
	if _, err := result.State(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("State must return the context error, got %v", err)
	}
}
