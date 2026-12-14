package agent

// Parity tests for upstream #177 / #125 (tests/unit/non-completed-response-
// tool-calls.test.ts, max-output-tokens-truncation.test.ts): function_call
// items on a response whose status is not "completed" must never execute.

import (
	"context"
	"strings"
	"sync"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

type ncShellInput struct {
	Command string `json:"command" jsonschema:"required"`
}

type ncRecorder struct {
	mu       sync.Mutex
	commands []string
}

func (r *ncRecorder) record(c string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, c)
}

func (r *ncRecorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.commands...)
}

func ncShellTool(rec *ncRecorder) Tool {
	return MustNewTool(ToolConfig[ncShellInput]{
		Name: "run_shell",
		Execute: func(_ context.Context, in ncShellInput, _ ToolExecuteContext) (any, error) {
			rec.record(in.Command)
			return map[string]any{"ok": true}, nil
		},
	})
}

func ncToolCallResponse(id string, status components.OpenAIResponsesResponseStatus, callID, args string) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID:     id,
		Model:  "openai/test",
		Object: components.OpenResponsesResultObjectResponse,
		Status: status,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			ID: openrouter.String("fc_" + callID), CallID: callID, Name: "run_shell", Arguments: args,
			Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
		ToolChoice: components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(
			components.OpenAIResponsesToolChoiceAutoAuto,
		),
	}
}

func ncSender(resps ...components.OpenResponsesResult) *fakeSender {
	s := &fakeSender{}
	for _, r := range resps {
		created := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
		s.responses = append(s.responses, &created)
	}
	return s
}

var ncNonCompletedStatuses = []components.OpenAIResponsesResponseStatus{
	components.OpenAIResponsesResponseStatusFailed,
	components.OpenAIResponsesResponseStatusCancelled,
	components.OpenAIResponsesResponseStatusIncomplete,
	components.OpenAIResponsesResponseStatusInProgress,
	components.OpenAIResponsesResponseStatusQueued,
}

func TestNonCompletedExtractorsReturnNoToolCalls(t *testing.T) {
	for _, status := range ncNonCompletedStatuses {
		t.Run(string(status), func(t *testing.T) {
			resp := ncToolCallResponse("resp_x", status, "call_1", `{"command":"echo hi"}`)
			if ResponseHasToolCalls(resp) {
				t.Fatalf("ResponseHasToolCalls(%s) = true, want false", status)
			}
			if calls := ExtractToolCallsFromResponse(resp); len(calls) != 0 {
				t.Fatalf("ExtractToolCallsFromResponse(%s) = %v, want none", status, calls)
			}
		})
	}
	completed := ncToolCallResponse("resp_ok", components.OpenAIResponsesResponseStatusCompleted, "call_1", `{"command":"echo hi"}`)
	if !ResponseHasToolCalls(completed) {
		t.Fatal("completed response must report tool calls")
	}
	calls := ExtractToolCallsFromResponse(completed)
	if len(calls) != 1 || calls[0].CallID != "call_1" || calls[0].Name != "run_shell" {
		t.Fatalf("completed calls = %+v", calls)
	}
	if args, _ := calls[0].Arguments.(map[string]any); args["command"] != "echo hi" {
		t.Fatalf("completed call args = %#v", calls[0].Arguments)
	}
}

func TestNonCompletedInitialResponseDoesNotExecuteTools(t *testing.T) {
	for _, status := range ncNonCompletedStatuses {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			rec := &ncRecorder{}
			resp := ncToolCallResponse("resp_"+string(status), status, "call_1", `{"command":"echo hi"}`)
			if status == components.OpenAIResponsesResponseStatusIncomplete {
				reason := components.ReasonMaxOutputTokens
				resp.IncompleteDetails = &components.IncompleteDetails{Reason: &reason}
			}
			sender := ncSender(resp)
			result, err := CallModel(ctx, sender, CallModelInput{
				Model: "openai/test", Input: "Run echo hi.", Tools: []Tool{ncShellTool(rec)},
				StopWhen: []StopCondition{StepCountIs(3)},
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := result.Response(ctx)
			if err != nil {
				t.Fatalf("Response: %v", err)
			}
			if len(rec.get()) != 0 {
				t.Fatalf("tool executed on %s response: %v", status, rec.get())
			}
			if sender.calls != 1 {
				t.Fatalf("requests = %d, want 1", sender.calls)
			}
			if got.Status != status || got.ID != resp.ID {
				t.Fatalf("Response() = %s/%s, want %s/%s", got.ID, got.Status, resp.ID, status)
			}
			calls, err := result.ToolCalls(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 0 {
				t.Fatalf("ToolCalls() = %v, want none", calls)
			}
			state, err := result.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != ConversationStatusComplete {
				t.Fatalf("state status = %s, want complete", state.Status)
			}
		})
	}
}

func TestNonCompletedStreamingIncompleteEventDoesNotExecuteTools(t *testing.T) {
	ctx := context.Background()
	rec := &ncRecorder{}
	resp := ncToolCallResponse("resp_incomplete", components.OpenAIResponsesResponseStatusIncomplete, "call_1", `{"command":"echo hi"}`)
	reason := components.ReasonContentFilter
	resp.IncompleteDetails = &components.IncompleteDetails{Reason: &reason}
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{
		streamingResponse(t, []components.StreamEvents{
			components.CreateStreamEventsResponseIncomplete(components.StreamEventsResponseIncomplete{Response: resp, SequenceNumber: 1}),
		}),
	}}
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "Run echo hi.", Tools: []Tool{ncShellTool(rec)},
		StopWhen: []StopCondition{StepCountIs(3)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(ctx)
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if len(rec.get()) != 0 {
		t.Fatalf("tool executed: %v", rec.get())
	}
	if sender.calls != 1 {
		t.Fatalf("requests = %d, want 1", sender.calls)
	}
	if got.Status != components.OpenAIResponsesResponseStatusIncomplete {
		t.Fatalf("status = %s, want incomplete", got.Status)
	}
	if got.IncompleteDetails == nil || got.IncompleteDetails.Reason == nil || *got.IncompleteDetails.Reason != components.ReasonContentFilter {
		t.Fatalf("incomplete details = %+v, want content_filter", got.IncompleteDetails)
	}
	state, err := result.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != ConversationStatusComplete {
		t.Fatalf("state status = %s, want complete", state.Status)
	}
}

func TestNonCompletedStreamingCompletedEventWithCancelledStatus(t *testing.T) {
	ctx := context.Background()
	rec := &ncRecorder{}
	resp := ncToolCallResponse("resp_cancelled", components.OpenAIResponsesResponseStatusCancelled, "call_1", `{"command":"echo hi"}`)
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{
		streamingResponse(t, []components.StreamEvents{completedEvent(resp, 1)}),
	}}
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "Run echo hi.", Tools: []Tool{ncShellTool(rec)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.get()) != 0 || sender.calls != 1 {
		t.Fatalf("executed=%v calls=%d, want none/1", rec.get(), sender.calls)
	}
	if got.Status != components.OpenAIResponsesResponseStatusCancelled {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestNonCompletedStreamingFailedEventSurfacesError(t *testing.T) {
	ctx := context.Background()
	rec := &ncRecorder{}
	resp := ncToolCallResponse("resp_failed", components.OpenAIResponsesResponseStatusFailed, "call_1", `{"command":"echo hi"}`)
	resp.Error = &components.ResponsesErrorField{Code: components.Code("server_error"), Message: "upstream failed"}
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{
		streamingResponse(t, []components.StreamEvents{
			components.CreateStreamEventsResponseFailed(components.StreamEventsResponseFailed{Response: resp, SequenceNumber: 1}),
		}),
	}}
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "Run echo hi.", Tools: []Tool{ncShellTool(rec)},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = result.Response(ctx)
	if err == nil {
		t.Fatal("a streamed response.failed must surface an error")
	}
	if !strings.Contains(err.Error(), "upstream failed") {
		t.Fatalf("error %q should carry the failure message", err)
	}
	if len(rec.get()) != 0 || sender.calls != 1 {
		t.Fatalf("executed=%v calls=%d", rec.get(), sender.calls)
	}
}

func TestNonCompletedFollowUpTurnDoesNotExecuteTools(t *testing.T) {
	ctx := context.Background()
	rec := &ncRecorder{}
	first := ncToolCallResponse("resp_turn_0", components.OpenAIResponsesResponseStatusCompleted, "call_turn_0", `{"command":"first"}`)
	second := ncToolCallResponse("resp_turn_1", components.OpenAIResponsesResponseStatusIncomplete, "call_turn_1", `{"command":"second"}`)
	reason := components.ReasonContentFilter
	second.IncompleteDetails = &components.IncompleteDetails{Reason: &reason}
	sender := ncSender(first, second)
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "Run two commands.", Tools: []Tool{ncShellTool(rec)},
		StopWhen: []StopCondition{StepCountIs(1)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cmds := rec.get(); len(cmds) != 1 || cmds[0] != "first" {
		t.Fatalf("executed = %v, want [first]", cmds)
	}
	if sender.calls != 2 {
		t.Fatalf("requests = %d, want 2", sender.calls)
	}
	if got.ID != "resp_turn_1" || got.Status != components.OpenAIResponsesResponseStatusIncomplete {
		t.Fatalf("Response() = %s/%s", got.ID, got.Status)
	}
}

func TestNonCompletedTruncatedTurnSkipsCompletedCallsBeforeCutoff(t *testing.T) {
	// max-output-tokens-truncation: even the calls whose items are complete
	// before the cut-off must not run.
	ctx := context.Background()
	rec := &ncRecorder{}
	resp := ncToolCallResponse("resp_truncated", components.OpenAIResponsesResponseStatusIncomplete, "call_a", `{"command":"a"}`)
	resp.Output = append(resp.Output, components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
		ID: openrouter.String("fc_call_b"), CallID: "call_b", Name: "run_shell", Arguments: `{"comm`,
		Type: components.OutputFunctionCallItemTypeFunctionCall,
	}))
	reason := components.ReasonMaxOutputTokens
	resp.IncompleteDetails = &components.IncompleteDetails{Reason: &reason}
	sender := ncSender(resp)
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{ncShellTool(rec)}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.get()) != 0 || sender.calls != 1 {
		t.Fatalf("executed=%v calls=%d", rec.get(), sender.calls)
	}
	if got.ID != "resp_truncated" || len(got.Output) != 2 {
		t.Fatalf("Response() = %s with %d items, want resp_truncated with 2", got.ID, len(got.Output))
	}
}

func TestNonCompletedCompletedResponseStillExecutes(t *testing.T) {
	ctx := context.Background()
	rec := &ncRecorder{}
	first := ncToolCallResponse("resp_1", components.OpenAIResponsesResponseStatusCompleted, "call_1", `{"command":"echo hi"}`)
	final := completedResponse("done")
	sender := ncSender(first, final)
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "Run echo hi.", Tools: []Tool{ncShellTool(rec)},
		StopWhen: []StopCondition{StepCountIs(3)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cmds := rec.get(); len(cmds) != 1 || cmds[0] != "echo hi" {
		t.Fatalf("executed = %v", cmds)
	}
	if sender.calls != 2 || got.Status != components.OpenAIResponsesResponseStatusCompleted {
		t.Fatalf("calls=%d status=%s", sender.calls, got.Status)
	}
}
