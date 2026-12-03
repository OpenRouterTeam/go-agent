package agent

import (
	"context"
	"encoding/json"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// Ports tests/unit/turn-context.test.ts.

func TestBuildTurnContextCarriesFields(t *testing.T) {
	minimal := BuildTurnContext(nil, 0, nil)
	if minimal.NumberOfTurns != 0 || minimal.ToolCall != nil || minimal.TurnRequest != nil {
		t.Fatalf("minimal context = %+v", minimal)
	}
	call := &components.OutputFunctionCallItem{CallID: "call_2", Name: "browse", Arguments: "{}"}
	req := &components.ResponsesRequest{Model: openrouter.String("openai/gpt-4")}
	both := BuildTurnContext(call, 3, req)
	if both.NumberOfTurns != 3 || both.ToolCall != call || both.TurnRequest != req {
		t.Fatalf("context = %+v", both)
	}
}

func TestNormalizeInputToArrayStringBecomesUserMessage(t *testing.T) {
	assertWireJSON(t, NormalizeInputToArray(components.CreateInputsUnionStr("Hello!")), `[{"role":"user","content":"Hello!"}]`)
	// The empty string is still a message, not "no input".
	assertWireJSON(t, NormalizeInputToArray(components.CreateInputsUnionStr("")), `[{"role":"user","content":""}]`)
}

func TestNormalizeInputToArrayPassesArrayThrough(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	got := NormalizeInputToArray(components.CreateInputsUnionArrayOfInputsUnion1(items))
	assertWireJSON(t, got, `[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]`)
}

func TestIsInputItem(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  bool
	}{
		{"nil", nil, false},
		{"string", "hi", false},
		{"number", 1, false},
		{"array", []any{map[string]any{"type": "message"}}, false},
		{"empty object", map[string]any{}, false},
		{"typed item", map[string]any{"type": "function_call"}, true},
		{"role message", map[string]any{"role": "user", "content": "hi"}, true},
		{"non-string type and role", map[string]any{"type": 1, "role": false}, false},
		{"SDK output item", components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "c", Name: "n", Arguments: "{}"}), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsInputItem(tc.value); got != tc.want {
				t.Fatalf("IsInputItem = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOutputToInputItemsFeedsOutputBackAsInput(t *testing.T) {
	msg := components.OutputMessageItem{ID: "msg_1", Role: components.OutputMessageItemRoleAssistant, Content: []components.OutputMessageItemContent{components.CreateOutputMessageItemContentOutputText(components.ResponseOutputText{Text: "hello"})}}
	fc := components.OutputFunctionCallItem{ID: openrouter.String("fc_1"), CallID: "call_1", Name: "search", Arguments: `{"q":"go"}`}
	items, err := OutputToInputItems(components.CreateOutputItemsMessage(msg), components.CreateOutputItemsFunctionCall(fc))
	if err != nil {
		t.Fatalf("OutputToInputItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 input items, got %d", len(items))
	}
	wire := func(v any) map[string]any {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := wire(items[0]); m["role"] != "assistant" || m["content"] != "hello" {
		t.Fatalf("message not converted to input: %v", m)
	}
	if m := wire(items[1]); m["type"] != "function_call" || m["call_id"] != "call_1" || m["name"] != "search" || m["arguments"] != `{"q":"go"}` {
		t.Fatalf("function call not converted to input: %v", m)
	}
	for _, it := range items {
		if !IsInputItem(it) {
			t.Fatalf("converted item is not an input item: %#v", it)
		}
	}
	empty, err := OutputToInputItems()
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty output = %v, %v", empty, err)
	}
}

// Ports the extractor cases of tests/unit/non-completed-response-tool-calls.test.ts.
func TestToolCallExtractorsGateOnCompletedStatus(t *testing.T) {
	call := components.OutputFunctionCallItem{CallID: "call_1", Name: "run_shell", Arguments: `{"command":"echo hi"}`}
	withStatus := func(s components.OpenAIResponsesResponseStatus) components.OpenResponsesResult {
		return components.OpenResponsesResult{ID: "r", Status: s, Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(call)}}
	}
	nonCompleted := []components.OpenAIResponsesResponseStatus{
		components.OpenAIResponsesResponseStatusIncomplete,
		components.OpenAIResponsesResponseStatusFailed,
		components.OpenAIResponsesResponseStatusCancelled,
		components.OpenAIResponsesResponseStatusInProgress,
		components.OpenAIResponsesResponseStatusQueued,
		components.OpenAIResponsesResponseStatus("some_future_status"),
	}
	for _, s := range nonCompleted {
		resp := withStatus(s)
		if ResponseHasToolCalls(resp) {
			t.Fatalf("ResponseHasToolCalls(%q) = true, want false", s)
		}
		if got := ExtractToolCallsFromResponse(resp); len(got) != 0 {
			t.Fatalf("ExtractToolCallsFromResponse(%q) = %+v, want none", s, got)
		}
	}
	completed := withStatus(components.OpenAIResponsesResponseStatusCompleted)
	if !ResponseHasToolCalls(completed) {
		t.Fatalf("ResponseHasToolCalls(completed) = false")
	}
	got := ExtractToolCallsFromResponse(completed)
	if len(got) != 1 || got[0].CallID != "call_1" || got[0].Name != "run_shell" {
		t.Fatalf("ExtractToolCallsFromResponse(completed) = %+v", got)
	}
	if args, ok := got[0].Arguments.(map[string]any); !ok || args["command"] != "echo hi" {
		t.Fatalf("arguments = %#v", got[0].Arguments)
	}
	if ResponseHasToolCalls(components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted}) {
		t.Fatalf("ResponseHasToolCalls without function calls = true")
	}
}

// callModel refuses to execute tools on an initial non-completed response: the
// caller still receives the response, and ToolCalls is empty.
func TestCallModelDoesNotExecuteToolsFromIncompleteResponse(t *testing.T) {
	executed := 0
	tool := MustNewTool(ToolConfig[sampleInput]{
		Name: "search",
		Execute: func(ctx context.Context, in sampleInput, tc ToolExecuteContext) (any, error) {
			executed++
			return "ok", nil
		},
	})
	call := components.OutputFunctionCallItem{CallID: "call_1", Name: "search", Arguments: `{"query":"go"}`}
	resp := components.OpenResponsesResult{ID: "resp_inc", Model: "openai/test", Status: components.OpenAIResponsesResponseStatusIncomplete, Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(call)}}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(resp)
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{&created}}
	result, err := CallModel(t.Context(), sender, CallModelInput{Model: "openai/test", Input: "Run it.", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Response(t.Context())
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if got.Status != components.OpenAIResponsesResponseStatusIncomplete {
		t.Fatalf("status = %q", got.Status)
	}
	calls, _ := result.ToolCalls(t.Context())
	if executed != 0 || sender.calls != 1 || len(calls) != 0 {
		t.Fatalf("executed=%d requests=%d toolCalls=%d; want 0/1/0", executed, sender.calls, len(calls))
	}
}
