package agent

import (
	"encoding/json"
	"reflect"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// assertWireJSON compares the wire (JSON) form of got against the JSON literal
// want, independent of key order. Upstream's chat-compat tests assert on the
// emitted object shape, which in Go is the marshaled SDK union.
func assertWireJSON(t *testing.T, got any, want string) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var g, w any
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatalf("unmarshal got: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("wire mismatch\n got: %s\nwant: %s", b, want)
	}
}

// Regression tests for upstream issue #11 (assistant tool call conversion).

func TestFromChatMessagesNullContentToolCallEmitsFunctionCall(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "user", Content: "What is the weather in Paris?"},
		{Role: "assistant", Content: nil, ToolCalls: []ParsedToolCall{{CallID: "call_123", Name: "get_weather", RawArgs: `{"location":"Paris"}`}}},
		{Role: "tool", Content: "Sunny, 22C", ToolCallID: "call_123"},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	assertWireJSON(t, items, `[
		{"role":"user","content":"What is the weather in Paris?"},
		{"type":"function_call","call_id":"call_123","id":"call_123","name":"get_weather","arguments":"{\"location\":\"Paris\"}","status":"completed"},
		{"type":"function_call_output","call_id":"call_123","output":"Sunny, 22C"}
	]`)
}

func TestFromChatMessagesTextAndToolCallsEmitsBothInOrder(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "assistant", Content: "Let me check the weather for you.", ToolCalls: []ParsedToolCall{{CallID: "call_456", Name: "get_weather", RawArgs: `{"location":"London"}`}}},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	assertWireJSON(t, items, `[
		{"role":"assistant","content":"Let me check the weather for you."},
		{"type":"function_call","call_id":"call_456","id":"call_456","name":"get_weather","arguments":"{\"location\":\"London\"}","status":"completed"}
	]`)
}

func TestFromChatMessagesParallelToolCallsEmitOneItemEach(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "assistant", ToolCalls: []ParsedToolCall{
			{CallID: "call_a", Name: "get_weather", RawArgs: `{"location":"Paris"}`},
			{CallID: "call_b", Name: "get_time", RawArgs: `{"tz":"UTC"}`},
		}},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	assertWireJSON(t, items, `[
		{"type":"function_call","call_id":"call_a","id":"call_a","name":"get_weather","arguments":"{\"location\":\"Paris\"}","status":"completed"},
		{"type":"function_call","call_id":"call_b","id":"call_b","name":"get_time","arguments":"{\"tz\":\"UTC\"}","status":"completed"}
	]`)
}

func TestFromChatMessagesDoesNotReStringifyArguments(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "assistant", ToolCalls: []ParsedToolCall{{CallID: "call_raw", Name: "noop", RawArgs: `{"a":1}`, Arguments: map[string]any{"a": 1}}}},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 1 || items[0].FunctionCallItem == nil {
		t.Fatalf("expected a single function_call item, got %#v", items)
	}
	// Would be "\"{\\\"a\\\":1}\"" if the serialized arguments were encoded again.
	if got := items[0].FunctionCallItem.Arguments; got != `{"a":1}` {
		t.Fatalf("arguments = %q, want %q", got, `{"a":1}`)
	}
}

func TestFromChatMessagesEmptyToolCallsEmitsOnlyMessage(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "assistant", Content: "No tools needed.", ToolCalls: []ParsedToolCall{}},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	assertWireJSON(t, items, `[{"role":"assistant","content":"No tools needed."}]`)
}

// A content-less assistant message without tool calls still round-trips as an
// empty message (upstream keeps it; only tool calls may replace it).
func TestFromChatMessagesEmptyAssistantWithoutToolCallsIsKept(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", Content: nil}, {Role: "assistant", Content: ""}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	assertWireJSON(t, items, `[{"role":"assistant","content":""},{"role":"assistant","content":""}]`)
}

// Regression test for upstream issue #41: the result is directly usable as
// CallModel input (Go: []InputsUnion1 feeds CallModelInput.Input).
func TestFromChatMessagesResultIsCallModelInput(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "system", Content: "You are helpful."},
		{Role: "user", Content: "Hi"},
		{Role: "assistant", ToolCalls: []ParsedToolCall{{CallID: "call_typed", Name: "get_weather", RawArgs: `{}`}}},
		{Role: "tool", Content: "ok", ToolCallID: "call_typed"},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	var typed []ChatMessageInputItem = items
	resp := components.OpenResponsesResult{ID: "resp_1", Model: "openai/test", Status: components.OpenAIResponsesResponseStatusCompleted, OutputText: openrouter.String("done")}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(resp)
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{&created}}
	result, err := CallModel(t.Context(), sender, CallModelInput{Model: "openai/test", Input: typed})
	if err != nil {
		t.Fatalf("CallModel: %v", err)
	}
	if _, err := result.Text(t.Context()); err != nil {
		t.Fatalf("Text: %v", err)
	}
	if len(sender.requests) != 1 || sender.requests[0].Input == nil {
		t.Fatalf("expected one request carrying input, got %d", len(sender.requests))
	}
	assertWireJSON(t, sender.requests[0].Input.ArrayOfInputsUnion1, `[
		{"role":"system","content":"You are helpful."},
		{"role":"user","content":"Hi"},
		{"type":"function_call","call_id":"call_typed","id":"call_typed","name":"get_weather","arguments":"{}","status":"completed"},
		{"type":"function_call_output","call_id":"call_typed","output":"ok"}
	]`)
}

// ToChatMessage is a format conversion: it keeps the emitted tool calls even
// for a non-completed response, unlike ExtractToolCallsFromResponse, which
// gates execution on the completed status.
func TestToChatMessageKeepsToolCallsOfIncompleteResponse(t *testing.T) {
	call := components.OutputFunctionCallItem{CallID: "c1", Name: "search", Arguments: `{"q":"go"}`}
	resp := components.OpenResponsesResult{ID: "r", Status: components.OpenAIResponsesResponseStatusIncomplete, Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(call)}}
	if got := ToChatMessage(resp).ToolCalls; len(got) != 1 || got[0].CallID != "c1" {
		t.Fatalf("ToChatMessage dropped tool calls: %+v", got)
	}
}
