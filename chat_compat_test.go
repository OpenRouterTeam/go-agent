package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// chatWire converts messages and returns the items as they appear on the wire.
func chatWire(t *testing.T, messages ...ChatMessage) []any {
	t.Helper()
	items, err := FromChatMessages(messages)
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	return wireItems(t, items)
}

func wireItems(t *testing.T, items []components.InputsUnion1) []any {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal items: %v", err)
	}
	var out []any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal items: %v", err)
	}
	return out
}

func wireMessage(role, content string) any {
	return map[string]any{"role": role, "content": content}
}

func wireCall(id, name, args string) any {
	return map[string]any{"type": "function_call", "call_id": id, "id": id, "name": name, "arguments": args, "status": "completed"}
}

func wantWire(t *testing.T, got []any, want ...any) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("items = %#v\nwant    %#v", got, want)
	}
}

func TestFromChatMessagesAssistantToolCalls(t *testing.T) {
	paris := ParsedToolCall{CallID: "call_a", Name: "get_weather", RawArgs: `{"location":"Paris"}`}
	clock := ParsedToolCall{CallID: "call_b", Name: "get_time", RawArgs: `{"tz":"UTC"}`}

	t.Run("nil content is replaced by the call", func(t *testing.T) {
		got := chatWire(t,
			ChatMessage{Role: "user", Content: "What is the weather in Paris?"},
			ChatMessage{Role: "assistant", ToolCalls: []ParsedToolCall{paris}},
			ChatMessage{Role: "tool", ToolCallID: "call_a", Content: "Sunny, 22C"},
		)
		wantWire(t, got,
			wireMessage("user", "What is the weather in Paris?"),
			wireCall("call_a", "get_weather", `{"location":"Paris"}`),
			map[string]any{"type": "function_call_output", "call_id": "call_a", "output": "Sunny, 22C"},
		)
	})
	t.Run("empty string content is replaced by the call", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "assistant", Content: "", ToolCalls: []ParsedToolCall{paris}})
		wantWire(t, got, wireCall("call_a", "get_weather", `{"location":"Paris"}`))
	})
	t.Run("text and call emit both in order", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "assistant", Content: "Let me check.", ToolCalls: []ParsedToolCall{paris}})
		wantWire(t, got, wireMessage("assistant", "Let me check."), wireCall("call_a", "get_weather", `{"location":"Paris"}`))
	})
	t.Run("parallel calls emit one item each", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "assistant", ToolCalls: []ParsedToolCall{paris, clock}})
		wantWire(t, got, wireCall("call_a", "get_weather", `{"location":"Paris"}`), wireCall("call_b", "get_time", `{"tz":"UTC"}`))
	})
	t.Run("empty tool call list adds nothing", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "assistant", Content: "No tools needed.", ToolCalls: []ParsedToolCall{}})
		wantWire(t, got, wireMessage("assistant", "No tools needed."))
	})
	t.Run("only assistant messages carry calls", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "user", ToolCalls: []ParsedToolCall{paris}})
		wantWire(t, got, wireMessage("user", ""))
	})
	t.Run("id alone identifies the call", func(t *testing.T) {
		got := chatWire(t, ChatMessage{Role: "assistant", ToolCalls: []ParsedToolCall{{ID: "call_a", Name: "noop", RawArgs: "{}"}}})
		wantWire(t, got, wireCall("call_a", "noop", "{}"))
	})
}

func TestFromChatMessagesToolCallArguments(t *testing.T) {
	for name, call := range map[string]ParsedToolCall{
		"raw":                {RawArgs: `{"a":1}`},
		"raw wins":           {RawArgs: `{"a":1}`, Arguments: map[string]any{"a": 2}},
		"serialized string":  {Arguments: `{"a":1}`},
		"structured":         {Arguments: map[string]any{"a": 1}},
		"raw JSON arguments": {Arguments: json.RawMessage(`{"a":1}`)},
	} {
		t.Run(name, func(t *testing.T) {
			call.CallID, call.Name = "call_raw", "noop"
			wantWire(t, chatWire(t, ChatMessage{Role: "assistant", ToolCalls: []ParsedToolCall{call}}), wireCall("call_raw", "noop", `{"a":1}`))
		})
	}

	_, err := FromChatMessages([]ChatMessage{{Role: "assistant", ToolCalls: []ParsedToolCall{{Name: "bad", Arguments: make(chan int)}}}})
	if err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("unencodable arguments err = %v, want one naming the tool", err)
	}
}

func TestFromChatMessagesEmptyContentWithoutToolCalls(t *testing.T) {
	wantWire(t, chatWire(t,
		ChatMessage{Role: "assistant"},
		ChatMessage{Role: "user", Content: ""},
	), wireMessage("assistant", ""), wireMessage("user", ""))
	wantWire(t, chatWire(t))
}
