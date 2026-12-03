package agent

import "testing"

// Ports tests/unit/claude-type-guards.test.ts. Inputs are the JSON-shaped
// values upstream feeds isClaudeStyleMessages.
func TestIsClaudeStyleMessages(t *testing.T) {
	type obj = map[string]any
	type arr = []any
	cases := []struct {
		name  string
		input any
		want  bool
	}{
		{"string", "hello", false},
		{"nil", nil, false},
		{"number", 42, false},
		{"single object", obj{"role": "user"}, false},
		{"empty array", arr{}, false},
		{"tool_result block", arr{obj{"role": "user", "content": arr{obj{"type": ClaudeContentBlockTypeToolResult, "tool_use_id": "x", "content": "ok"}}}}, true},
		{"image with source", arr{obj{"role": "user", "content": arr{obj{"type": ClaudeContentBlockTypeImage, "source": obj{"type": "base64", "media_type": "image/png", "data": "abc"}}}}}, true},
		{"image without source", arr{obj{"role": "user", "content": arr{obj{"type": ClaudeContentBlockTypeImage}}}}, false},
		{"image with non-object source", arr{obj{"role": "user", "content": arr{obj{"type": ClaudeContentBlockTypeImage, "source": "base64"}}}}, false},
		{"tool_use with string id", arr{obj{"role": "assistant", "content": arr{obj{"type": ClaudeContentBlockTypeToolUse, "id": "toolu_1", "name": "x", "input": obj{}}}}}, true},
		{"tool_use with non-string id", arr{obj{"role": "assistant", "content": arr{obj{"type": ClaudeContentBlockTypeToolUse, "id": 123}}}}, false},
		{"plain string content", arr{obj{"role": "user", "content": "hello"}, obj{"role": "assistant", "content": "hi there"}}, false},
		{"system role", arr{obj{"role": "system", "content": arr{obj{"type": ClaudeContentBlockTypeToolResult}}}}, false},
		{"developer role", arr{obj{"role": "developer", "content": arr{obj{"type": ClaudeContentBlockTypeToolResult}}}}, false},
		{"tool role", arr{obj{"role": "tool", "content": arr{obj{"type": ClaudeContentBlockTypeImage, "source": obj{}}}}}, false},
		{"skips non-record and role-less entries", arr{"not-a-message", obj{"content": arr{obj{"type": ClaudeContentBlockTypeToolResult}}}, obj{"role": "user", "content": arr{obj{"type": ClaudeContentBlockTypeToolResult}}}}, true},
		{"skips top-level type", arr{obj{"role": "user", "type": "message", "content": arr{obj{"type": ClaudeContentBlockTypeToolResult}}}}, false},
		{"plain text blocks", arr{obj{"role": "user", "content": arr{obj{"type": "text", "text": "hello"}}}}, false},
		{"non-record blocks", arr{obj{"role": "user", "content": arr{"just-a-string", nil, 42}}}, false},
		{"later message detected", arr{obj{"role": "user", "content": "hello"}, obj{"role": "assistant", "content": arr{obj{"type": ClaudeContentBlockTypeToolUse, "id": "toolu_9", "name": "x", "input": obj{}}}}}, true},
		// Go literals with nested typed slices are normalized like JSON.
		{"[]map[string]any literal", []map[string]any{{"role": "user", "content": []map[string]any{{"type": "tool_result"}}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsClaudeStyleMessages(tc.input); got != tc.want {
				t.Fatalf("IsClaudeStyleMessages = %v, want %v", got, tc.want)
			}
		})
	}
}

// Typed ClaudeMessage slices get the same structural detection.
func TestIsClaudeStyleMessagesTyped(t *testing.T) {
	cases := []struct {
		name string
		msgs []ClaudeMessage
		want bool
	}{
		{"empty", []ClaudeMessage{}, false},
		{"plain text", []ClaudeMessage{{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: "hi"}}}}, false},
		{"tool_use", []ClaudeMessage{{Role: "assistant", Content: []ClaudeContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "x"}}}}, true},
		{"tool_result", []ClaudeMessage{{Role: "user", Content: []ClaudeContentBlock{{Type: "tool_result", ToolUseID: "toolu_1"}}}}, true},
		{"image without source", []ClaudeMessage{{Role: "user", Content: []ClaudeContentBlock{{Type: "image"}}}}, false},
		{"image with source", []ClaudeMessage{{Role: "user", Content: []ClaudeContentBlock{{Type: "image", Source: &ClaudeImageSource{Type: "url", URL: "u"}}}}}, true},
		{"system role", []ClaudeMessage{{Role: "system", Content: []ClaudeContentBlock{{Type: "tool_result"}}}}, false},
		{"top-level type skipped", []ClaudeMessage{{Type: "message", Role: "assistant", Content: []ClaudeContentBlock{{Type: "tool_use", ID: "t"}}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsClaudeStyleMessages(tc.msgs); got != tc.want {
				t.Fatalf("IsClaudeStyleMessages = %v, want %v", got, tc.want)
			}
		})
	}
}
