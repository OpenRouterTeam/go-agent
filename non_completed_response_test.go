package agent

// Ports of upstream's non-completed-response guards:
//   - tests/unit/max-output-tokens-truncation.test.ts (#125)
//   - tests/unit/non-completed-response-tool-calls.test.ts (#177)

import (
	"context"
	"strings"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

func shellTool(ran *counter) *TypedTool[sampleInput] {
	return MustNewTool(ToolConfig[sampleInput]{Name: "shell", Execute: func(_ context.Context, in sampleInput, _ ToolExecuteContext) (any, error) {
		ran.hit(map[string]any{"query": in.Query})
		return "ran", nil
	}})
}

func withStatus(resp components.OpenResponsesResult, status components.OpenAIResponsesResponseStatus, reason *components.Reason) components.OpenResponsesResult {
	resp.Status = status
	if reason != nil {
		resp.IncompleteDetails = &components.IncompleteDetails{Reason: reason}
	}
	return resp
}

func TestExtractorsReturnToolCallsOnlyForCompletedResponses(t *testing.T) {
	completed := toolCallResp("r1", fc("c1", "shell", `{"query":"echo hi"}`))
	if got := ExtractToolCallsFromResponse(completed); len(got) != 1 || !ResponseHasToolCalls(completed) {
		t.Fatalf("a completed response must yield its tool calls, got %#v", got)
	}
	maxTokens := components.ReasonMaxOutputTokens
	for _, status := range []components.OpenAIResponsesResponseStatus{
		components.OpenAIResponsesResponseStatusIncomplete,
		components.OpenAIResponsesResponseStatusFailed,
		components.OpenAIResponsesResponseStatusCancelled,
		components.OpenAIResponsesResponseStatusInProgress,
		components.OpenAIResponsesResponseStatusQueued,
		components.OpenAIResponsesResponseStatus("something_new"),
	} {
		resp := withStatus(completed, status, &maxTokens)
		if got := ExtractToolCallsFromResponse(resp); len(got) != 0 || ResponseHasToolCalls(resp) {
			t.Fatalf("status %q must yield no tool calls, got %#v", status, got)
		}
	}
}

func TestTruncatedResponseFinalizesWithoutExecutingOrRequestingAgain(t *testing.T) {
	maxTokens := components.ReasonMaxOutputTokens
	// Both a call that finished before the cut-off and the truncated one are
	// part of an unfinished batch: none of them runs.
	truncated := withStatus(toolCallResp("r1", fc("c1", "shell", `{"query":"a"}`), fc("c2", "shell", `{"query":"b`)), components.OpenAIResponsesResponseStatusIncomplete, &maxTokens)
	for _, tc := range []struct {
		name   string
		sender *fakeSender
	}{
		{"non-streaming", senderOf(truncated, textResp("r2", "must not be requested"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran counter
			result, err := CallModel(context.Background(), tc.sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}, StopWhen: []StopCondition{StepCountIs(3)}})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := result.Response(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ran.count() != 0 || tc.sender.calls != 1 {
				t.Fatalf("truncated calls must not run nor re-request: ran=%d requests=%d", ran.count(), tc.sender.calls)
			}
			if resp.Status != components.OpenAIResponsesResponseStatusIncomplete || resp.IncompleteDetails == nil || *resp.IncompleteDetails.Reason != components.ReasonMaxOutputTokens {
				t.Fatalf("the caller must see the incomplete response intact: %#v", resp)
			}
			calls, err := result.ToolCalls(context.Background())
			if err != nil || len(calls) != 0 {
				t.Fatalf("ToolCalls must be empty for a non-completed response: %#v %v", calls, err)
			}
			state, _ := result.State(context.Background())
			if state.Status != ConversationStatusComplete {
				t.Fatalf("run should finalize, got %s", state.Status)
			}
		})
	}
}

func TestNonCompletedStatusesNeverExecuteTools(t *testing.T) {
	for _, status := range []components.OpenAIResponsesResponseStatus{
		components.OpenAIResponsesResponseStatusFailed,
		components.OpenAIResponsesResponseStatusCancelled,
		components.OpenAIResponsesResponseStatusInProgress,
		components.OpenAIResponsesResponseStatusQueued,
	} {
		t.Run(string(status), func(t *testing.T) {
			var ran counter
			sender := senderOf(withStatus(toolCallResp("r1", fc("c1", "shell", `{"query":"a"}`)), status, nil), textResp("r2", "x"))
			result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := result.Response(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ran.count() != 0 || sender.calls != 1 || resp.Status != status {
				t.Fatalf("ran=%d requests=%d status=%s", ran.count(), sender.calls, resp.Status)
			}
		})
	}
}

// streamingToolCallResponse is a wire-round-trippable response carrying one
// function call with the given status.
func streamingToolCallResponse(status components.OpenAIResponsesResponseStatus, reason *components.Reason) components.OpenResponsesResult {
	resp := completedResponse("")
	resp.OutputText = nil
	resp.Status = status
	resp.Output = []components.OutputItems{components.CreateOutputItemsFunctionCall(fc("c1", "shell", `{"query":"echo hi"}`))}
	if reason != nil {
		resp.IncompleteDetails = &components.IncompleteDetails{Reason: reason}
	}
	return resp
}

func TestStreamingResponseIncompleteEventIsTerminalAndNotExecuted(t *testing.T) {
	filter := components.ReasonContentFilter
	incomplete := streamingToolCallResponse(components.OpenAIResponsesResponseStatusIncomplete, &filter)
	event := components.CreateStreamEventsResponseIncomplete(components.StreamEventsResponseIncomplete{Response: incomplete, SequenceNumber: 1, Type: components.StreamEventsResponseIncompleteTypeResponseIncomplete})
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{streamingResponse(t, []components.StreamEvents{event})}}
	var ran counter
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}, StopWhen: []StopCondition{StepCountIs(3)}})
	if err != nil {
		t.Fatal(err)
	}
	// The consumer view still reports what the model emitted.
	callsCh, callsWait := result.ToolCallsStream(context.Background())
	var emitted []ParsedToolCall
	for c := range callsCh {
		emitted = append(emitted, c)
	}
	if err := callsWait(); err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ran.count() != 0 || sender.calls != 1 {
		t.Fatalf("ran=%d requests=%d", ran.count(), sender.calls)
	}
	if resp.Status != components.OpenAIResponsesResponseStatusIncomplete || resp.IncompleteDetails == nil || *resp.IncompleteDetails.Reason != components.ReasonContentFilter {
		t.Fatalf("incomplete response must be surfaced intact: %#v", resp)
	}
	if len(emitted) != 1 || emitted[0].CallID != "c1" {
		t.Fatalf("ToolCallsStream should still report the emitted call, got %#v", emitted)
	}
}

func TestStreamingCompletedEventWithNonCompletedStatusIsNotExecuted(t *testing.T) {
	cancelled := streamingToolCallResponse(components.OpenAIResponsesResponseStatusCancelled, nil)
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{streamingResponse(t, []components.StreamEvents{completedEvent(cancelled, 1)})}}
	var ran counter
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ran.count() != 0 || sender.calls != 1 || resp.Status != components.OpenAIResponsesResponseStatusCancelled {
		t.Fatalf("ran=%d requests=%d status=%s", ran.count(), sender.calls, resp.Status)
	}
}

func TestStreamingResponseFailedEventSurfacesError(t *testing.T) {
	failedResp := streamingToolCallResponse(components.OpenAIResponsesResponseStatusFailed, nil)
	event := components.CreateStreamEventsResponseFailed(components.StreamEventsResponseFailed{Response: failedResp, SequenceNumber: 1, Type: components.StreamEventsResponseFailedTypeResponseFailed})
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{streamingResponse(t, []components.StreamEvents{event})}}
	var ran counter
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err == nil || !strings.Contains(err.Error(), "response failed") {
		t.Fatalf("a response.failed event must surface as an error, got %v", err)
	}
	if ran.count() != 0 {
		t.Fatal("tools must not run on a failed response")
	}
}

func TestFollowUpTurnWithNonCompletedStatusStopsEvenWhenStopWhenFires(t *testing.T) {
	maxTokens := components.ReasonMaxOutputTokens
	sender := senderOf(
		toolCallResp("r1", fc("c1", "shell", `{"query":"first"}`)),
		withStatus(toolCallResp("r2", fc("c2", "shell", `{"query":"second"}`)), components.OpenAIResponsesResponseStatusIncomplete, &maxTokens),
		textResp("r3", "must not be requested"),
	)
	var ran counter
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{shellTool(&ran)}, StopWhen: []StopCondition{StepCountIs(2)}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ran.count() != 1 || ran.last()["query"] != "first" {
		t.Fatalf("only the completed turn's call may run: ran=%d last=%#v", ran.count(), ran.last())
	}
	if sender.calls != 2 || resp.ID != "r2" {
		t.Fatalf("no final text-coercion request after a non-completed turn: requests=%d final=%s", sender.calls, resp.ID)
	}
}
