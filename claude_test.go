package agent

import (
	"encoding/json"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func TestIsClaudeStyleMessages(t *testing.T) {
	type rec = map[string]any
	msg := func(role string, blocks ...any) any { return rec{"role": role, "content": blocks} }
	toolResult := rec{"type": ClaudeContentBlockTypeToolResult, "tool_use_id": "x", "content": "ok"}
	toolUse := rec{"type": ClaudeContentBlockTypeToolUse, "id": "toolu_1", "name": "x", "input": rec{}}
	image := func(source any) any { return rec{"type": ClaudeContentBlockTypeImage, "source": source} }

	for _, tc := range []struct {
		name  string
		input any
		want  bool
	}{
		{"string", "hello", false},
		{"nil", nil, false},
		{"number", 42, false},
		{"single message", rec{"role": "user"}, false},
		{"empty list", []any{}, false},
		{"tool_result", []any{msg("user", toolResult)}, true},
		{"image with source", []any{msg("user", image(rec{"type": "base64", "media_type": "image/png", "data": "abc"}))}, true},
		{"image without source", []any{msg("user", rec{"type": ClaudeContentBlockTypeImage})}, false},
		{"image with string source", []any{msg("user", image("base64"))}, false},
		{"image with null source", []any{msg("user", image(nil))}, false},
		{"tool_use with string id", []any{msg("assistant", toolUse)}, true},
		{"tool_use with numeric id", []any{msg("assistant", rec{"type": ClaudeContentBlockTypeToolUse, "id": 123})}, false},
		{"plain string content", []any{rec{"role": "user", "content": "hello"}, rec{"role": "assistant", "content": "hi"}}, false},
		{"system role", []any{msg(NonClaudeMessageRoleSystem, toolResult)}, false},
		{"developer role", []any{msg(NonClaudeMessageRoleDeveloper, toolResult)}, false},
		{"tool role", []any{msg(NonClaudeMessageRoleTool, image(rec{}))}, false},
		{"system role before Claude blocks", []any{rec{"role": "system", "content": "x"}, msg("user", toolResult)}, false},
		{"skips non-records and missing roles", []any{"not-a-message", rec{"content": []any{toolResult}}, msg("user", toolResult)}, true},
		{"message without a role alone", []any{rec{"content": []any{toolResult}}}, false},
		{"top-level type", []any{rec{"role": "user", "type": "message", "content": []any{toolResult}}}, false},
		{"text blocks only", []any{msg("user", rec{"type": "text", "text": "hello"})}, false},
		{"non-record blocks", []any{msg("user", "just-a-string", nil, 42)}, false},
		{"later message", []any{rec{"role": "user", "content": "hello"}, msg("assistant", toolUse)}, true},

		// Go-specific shapes.
		{"typed messages", []ClaudeMessage{{Role: "user"}}, true},
		{"no typed messages", []ClaudeMessage{}, false},
		{"Go map literals", []rec{{"role": "user", "content": []rec{{"type": "image", "source": map[string]string{"type": "url"}}}}}, true},
		{"chat messages", []ChatMessage{{Role: "user", Content: "hi"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsClaudeStyleMessages(tc.input); got != tc.want {
				t.Fatalf("IsClaudeStyleMessages(%#v) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestIsClaudeStyleMessagesDecodedJSON(t *testing.T) {
	var input any
	if err := json.Unmarshal([]byte(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ok"}]}]`), &input); err != nil {
		t.Fatal(err)
	}
	if !IsClaudeStyleMessages(input) {
		t.Fatal("decoded Claude JSON not detected")
	}
}

func TestFromClaudeMessagesToolUseIsCompleted(t *testing.T) {
	items, err := FromClaudeMessages([]ClaudeMessage{{Role: "assistant", Content: []ClaudeContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "search", Input: map[string]any{"q": "go"}}}}})
	if err != nil {
		t.Fatalf("FromClaudeMessages: %v", err)
	}
	if len(items) != 1 || items[0].FunctionCallItem == nil {
		t.Fatalf("items = %#v, want one function call", items)
	}
	if s := items[0].FunctionCallItem.Status; s == nil || *s != components.ToolCallStatusCompleted {
		t.Fatalf("status = %v, want completed", s)
	}
}
