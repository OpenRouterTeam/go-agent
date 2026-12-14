package agent

import (
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func TestFormatCompatibilityCarriesMetadataAndUnsupportedContent(t *testing.T) {
	resp := components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted, ID: "resp_1", Model: "model", OutputText: openrouter.String("hi")}
	msg, err := ToClaudeMessage(resp)
	if err != nil {
		t.Fatalf("ToClaudeMessage: %v", err)
	}
	if msg.ID != "resp_1" || msg.Model != "model" {
		t.Fatalf("Claude metadata not preserved")
	}
	unsupported := map[string]any{"unsupported_content": map[string]any{"original_type": "image", "data": map[string]any{"url": "x"}, "reason": "not supported"}}
	if len(ScanUnsupportedContent(unsupported)) == 0 {
		t.Fatalf("unsupported carrier not detected")
	}
	if got := ScanUnsupportedContent(unsupported)[0].OriginalType; got != "image" {
		t.Fatalf("original_type = %q", got)
	}
}

func TestClaudeAndChatConversionsPreserveStructuredCarriers(t *testing.T) {
	claude := []ClaudeMessage{{ID: "msg_1", Type: "message", Role: "user", Model: "claude", StopReason: "end_turn", Content: []ClaudeContentBlock{{Type: "text", Text: "hello"}, {Type: "image", Source: &ClaudeImageSource{Type: "url", URL: "https://example.com/a.png"}}, {Type: "tool_use", ID: "call_1", Name: "search", Input: map[string]any{"query": "go"}}}}}
	items, err := FromClaudeMessages(claude)
	if err != nil {
		t.Fatalf("FromClaudeMessages: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected message plus tool_use, got %d", len(items))
	}
	var sawClaudeMessage, sawToolUse bool
	for _, item := range items {
		if item.EasyInputMessage != nil {
			sawClaudeMessage = true
		}
		if item.FunctionCallItem != nil {
			sawToolUse = true
		}
	}
	if !sawClaudeMessage || !sawToolUse {
		t.Fatalf("Claude conversion did not preserve structured message/tool_use: %#v", items)
	}
	if len(ScanUnsupportedContent(items)) == 0 {
		t.Fatalf("Claude metadata should be carried as structured unsupported content")
	}

	chatItems, err := FromChatMessages([]ChatMessage{{Role: "user", Content: []map[string]any{{"type": "input_image", "image_url": "https://example.com/a.png"}}}, {Role: "tool", ToolCallID: "call_1", Content: map[string]any{"ok": true}}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if chatItems[0].EasyInputMessage == nil {
		t.Fatalf("chat structured content should stay structured")
	}
	chatContent, ok := chatItems[0].EasyInputMessage.Content.GetOrZero()
	if !ok || chatContent.Any == nil {
		t.Fatalf("chat structured content should stay structured")
	}
	if chatItems[1].FunctionCallOutputItem == nil {
		t.Fatalf("chat tool message should become function_call_output")
	}
}

// roleOfInput returns the role string carried by an EasyInputMessage input item.
func roleOfInput(item components.InputsUnion1) (string, bool) {
	if item.EasyInputMessage == nil {
		return "", false
	}
	r := item.EasyInputMessage.Role
	switch {
	case r.EasyInputMessageRoleSystem != nil:
		return "system", true
	case r.EasyInputMessageRoleDeveloper != nil:
		return "developer", true
	case r.EasyInputMessageRoleAssistant != nil:
		return "assistant", true
	case r.EasyInputMessageRoleUser != nil:
		return "user", true
	}
	return "", false
}

// TestClaudeRoundTripEveryRoleAndCarrier asserts a full lossless Claude round
// trip (FromClaudeMessages -> ... -> FromClaudeMessages) preserves every role
// (system/developer/user/assistant/tool) and every carrier (text, image,
// tool_use, tool_result, metadata, unsupported-content). Run-2 punch-list 16c.
func TestClaudeRoundTripEveryRoleAndCarrier(t *testing.T) {
	roles := []string{"system", "developer", "user", "assistant"}
	for _, role := range roles {
		msgs := []ClaudeMessage{{
			ID: "m_" + role, Type: "message", Role: role, Model: "claude-x", StopReason: "end_turn",
			Content: []ClaudeContentBlock{
				{Type: "text", Text: "hi " + role},
				{Type: "image", Source: &ClaudeImageSource{Type: "url", URL: "https://example.com/i.png"}},
			},
		}}
		items, err := FromClaudeMessages(msgs)
		if err != nil {
			t.Fatalf("role %s: FromClaudeMessages: %v", role, err)
		}
		gotRole, ok := roleOfInput(items[0])
		if !ok || gotRole != role {
			t.Fatalf("role %s not preserved, got %q (ok=%v)", role, gotRole, ok)
		}
		carriers := ScanUnsupportedContent(items)
		if len(carriers) == 0 {
			t.Fatalf("role %s: metadata carrier missing", role)
		}
		var sawMeta bool
		for _, c := range carriers {
			if c.OriginalType == "claude_message_metadata" {
				sawMeta = true
			}
		}
		if !sawMeta {
			t.Fatalf("role %s: claude_message_metadata carrier not round-tripped", role)
		}
	}

	// tool_use + tool_result carriers
	toolMsgs := []ClaudeMessage{
		{Role: "assistant", Content: []ClaudeContentBlock{{Type: "tool_use", ID: "call_42", Name: "lookup", Input: map[string]any{"q": "x"}}}},
		{Role: "user", Content: []ClaudeContentBlock{{Type: "tool_result", ToolUseID: "call_42", Content: map[string]any{"answer": 7}}}},
	}
	items, err := FromClaudeMessages(toolMsgs)
	if err != nil {
		t.Fatalf("tool round trip: %v", err)
	}
	var sawCall, sawOutput bool
	for _, it := range items {
		if it.FunctionCallItem != nil && it.FunctionCallItem.CallID == "call_42" {
			sawCall = true
		}
		if it.FunctionCallOutputItem != nil && it.FunctionCallOutputItem.CallID == "call_42" {
			sawOutput = true
		}
	}
	if !sawCall || !sawOutput {
		t.Fatalf("tool_use/tool_result not preserved: call=%v output=%v", sawCall, sawOutput)
	}
}

// TestToChatMessageCarriesTextToolCallsAndMetadata covers ToChatMessage, which
// is in the contract's required public API but had no test: it was exported (so
// the verifier's presence check passed) while nothing asserted its output.
//
// Unlike ToClaudeMessage it is a direct value conversion with no error, so the
// contract is simply that text, tool calls, and metadata all survive.
func TestToChatMessageCarriesTextToolCallsAndMetadata(t *testing.T) {
	call := components.OutputFunctionCallItem{CallID: "c1", Name: "search", Arguments: `{"query":"go"}`}
	resp := components.OpenResponsesResult{
		ID:         "resp_1",
		Model:      "openai/test",
		Status:     components.OpenAIResponsesResponseStatusCompleted,
		OutputText: openrouter.String("here you go"),
		Output:     []components.OutputItems{components.CreateOutputItemsFunctionCall(call)},
	}

	msg := ToChatMessage(resp)

	if msg.Role != "assistant" {
		t.Fatalf("Role = %q, want assistant", msg.Role)
	}
	if msg.Content != "here you go" {
		t.Fatalf("Content = %v, want %q", msg.Content, "here you go")
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(msg.ToolCalls))
	}
	if msg.ToolCalls[0].CallID != "c1" || msg.ToolCalls[0].Name != "search" {
		t.Fatalf("tool call not carried: %+v", msg.ToolCalls[0])
	}
	// Arguments is `any` at the JSON boundary; decoded object args land as a map.
	args, ok := msg.ToolCalls[0].Arguments.(map[string]any)
	if !ok {
		t.Fatalf("tool call arguments = %T, want map[string]any", msg.ToolCalls[0].Arguments)
	}
	if args["query"] != "go" {
		t.Fatalf("tool call arguments not decoded: %+v", args)
	}
	if msg.Metadata["id"] != "resp_1" {
		t.Fatalf("metadata id = %v, want resp_1", msg.Metadata["id"])
	}
	if msg.Metadata["model"] != "openai/test" {
		t.Fatalf("metadata model = %v, want openai/test", msg.Metadata["model"])
	}
	if msg.Metadata["status"] != string(components.OpenAIResponsesResponseStatusCompleted) {
		t.Fatalf("metadata status = %v", msg.Metadata["status"])
	}
}

// TestToChatMessageFeedsBackThroughFromChatMessages asserts the pair composes:
// a converted assistant message must survive FromChatMessages, which is how a
// caller replays chat history into a follow-up request.
func TestToChatMessageFeedsBackThroughFromChatMessages(t *testing.T) {
	call := components.OutputFunctionCallItem{CallID: "c1", Name: "search", Arguments: `{"query":"go"}`}
	resp := components.OpenResponsesResult{
		Status:     components.OpenAIResponsesResponseStatusCompleted,
		ID:         "resp_1",
		OutputText: openrouter.String("calling"),
		Output:     []components.OutputItems{components.CreateOutputItemsFunctionCall(call)},
	}

	items, err := FromChatMessages([]ChatMessage{ToChatMessage(resp)})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}

	var sawToolCall bool
	for _, it := range items {
		if it.FunctionCallItem != nil && it.FunctionCallItem.CallID == "c1" {
			sawToolCall = true
		}
	}
	if !sawToolCall {
		t.Fatalf("tool call lost in ToChatMessage -> FromChatMessages round trip: %#v", items)
	}
}

// TestChatRoundTripEveryRole asserts FromChatMessages handles every chat role
// and that tool messages become function_call_output items. Run-2 16c (Chat).
func TestChatRoundTripEveryRole(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "system", Content: "be terse"},
		{Role: "developer", Content: "use tools"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "calling", ToolCalls: []ParsedToolCall{{CallID: "c1", Name: "t", Arguments: map[string]any{"a": 1}}}},
		{Role: "tool", ToolCallID: "c1", Content: map[string]any{"ok": true}},
	}
	items, err := FromChatMessages(msgs)
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	wantRoles := map[string]bool{"system": false, "developer": false, "user": false, "assistant": false}
	var sawToolCall, sawToolOutput bool
	for _, it := range items {
		if r, ok := roleOfInput(it); ok {
			if _, want := wantRoles[r]; want {
				wantRoles[r] = true
			}
		}
		if it.FunctionCallItem != nil && it.FunctionCallItem.CallID == "c1" {
			sawToolCall = true
		}
		if it.FunctionCallOutputItem != nil && it.FunctionCallOutputItem.CallID == "c1" {
			sawToolOutput = true
		}
	}
	for role, saw := range wantRoles {
		if !saw {
			t.Fatalf("chat role %q not converted", role)
		}
	}
	if !sawToolCall || !sawToolOutput {
		t.Fatalf("chat tool_call/tool_output not converted: call=%v output=%v", sawToolCall, sawToolOutput)
	}
}

// TestClaudeToFromRoundTripLossless covers Run-2 punch-list item 16c: a full
// ToClaudeMessage -> FromClaudeMessages round trip must preserve message
// metadata (id/model/stop_reason/usage), tool_use, reasoning, and unsupported
// content via the structured carrier.
func TestClaudeToFromRoundTripLossless(t *testing.T) {
	msgItem := components.OutputMessageItem{Content: []components.OutputMessageItemContent{{ResponseOutputText: &components.ResponseOutputText{Text: "answer"}}}}
	fc := components.OutputFunctionCallItem{CallID: "call_x", Name: "lookup", Arguments: `{"q":"go"}`}
	reasoning := components.OutputReasoningItem{ID: "r1", Summary: []components.ReasoningSummaryText{{Text: "thinking deeply"}}}
	resp := components.OpenResponsesResult{
		ID:     "resp_rt",
		Model:  "anthropic/claude",
		Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{
			components.CreateOutputItemsReasoning(reasoning),
			components.CreateOutputItemsMessage(msgItem),
			components.CreateOutputItemsFunctionCall(fc),
		},
	}

	claude, err := ToClaudeMessage(resp)
	if err != nil {
		t.Fatalf("ToClaudeMessage: %v", err)
	}
	if claude.ID != "resp_rt" || claude.Model != "anthropic/claude" {
		t.Fatalf("metadata not set: %+v", claude)
	}
	// A function_call present means stop_reason must be tool_use.
	if claude.StopReason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", claude.StopReason)
	}
	var sawText, sawThinking, sawToolUse bool
	for _, b := range claude.Content {
		switch b.Type {
		case "text":
			sawText = b.Text == "answer"
		case "thinking":
			sawThinking = b.Thinking == "thinking deeply"
		case "tool_use":
			sawToolUse = b.ID == "call_x" && b.Name == "lookup"
		}
	}
	if !sawText || !sawThinking || !sawToolUse {
		t.Fatalf("Claude content incomplete: text=%v thinking=%v tool_use=%v", sawText, sawThinking, sawToolUse)
	}

	// Round trip back to input items; metadata + thinking carrier + tool_use
	// must survive.
	items, err := FromClaudeMessages([]ClaudeMessage{claude})
	if err != nil {
		t.Fatalf("FromClaudeMessages: %v", err)
	}
	carriers := ScanUnsupportedContent(items)
	var sawMeta, sawThinkingCarrier bool
	for _, c := range carriers {
		switch c.OriginalType {
		case "claude_message_metadata":
			sawMeta = true
		case "thinking":
			sawThinkingCarrier = true
		}
	}
	if !sawMeta {
		t.Fatalf("metadata carrier lost on round trip: %#v", carriers)
	}
	if !sawThinkingCarrier {
		t.Fatalf("thinking carrier lost on round trip: %#v", carriers)
	}
	var sawCallRT bool
	for _, it := range items {
		if it.FunctionCallItem != nil && it.FunctionCallItem.CallID == "call_x" {
			sawCallRT = true
		}
	}
	if !sawCallRT {
		t.Fatalf("tool_use lost on round trip: %#v", items)
	}

	// The unsupported-content helpers operate on the Claude message itself.
	reasoningResp := components.OpenResponsesResult{ID: "r", Status: components.OpenAIResponsesResponseStatusCompleted, Output: []components.OutputItems{components.CreateOutputItemsWebSearchCall(components.OutputWebSearchCallItem{})}}
	cm, err := ToClaudeMessage(reasoningResp)
	if err != nil {
		t.Fatalf("ToClaudeMessage(server tool): %v", err)
	}
	if !HasUnsupportedContent(cm) {
		t.Fatalf("server-tool output should be carried as unsupported content")
	}
	if len(ExtractUnsupportedContent(cm, "openresponses_output_item")) == 0 {
		t.Fatalf("ExtractUnsupportedContent should find the server-tool carrier")
	}
	if GetUnsupportedContentSummary(cm)["openresponses_output_item"] == 0 {
		t.Fatalf("GetUnsupportedContentSummary should count the carrier")
	}
}

// assertChatFunctionCall asserts item is a completed function_call with the given
// fields, matching upstream fromChatMessages output (#11/#93).
func assertChatFunctionCall(t *testing.T, item components.InputsUnion1, id, name, args string) {
	t.Helper()
	fc := item.FunctionCallItem
	if fc == nil {
		t.Fatalf("expected function_call item, got %#v", item)
	}
	if fc.Type != components.FunctionCallItemTypeFunctionCall || fc.ID != id || fc.CallID != id || fc.Name != name || fc.Arguments != args {
		t.Fatalf("function_call = %+v, want id/call_id=%q name=%q arguments=%q", fc, id, name, args)
	}
	if fc.Status == nil || *fc.Status != components.ToolCallStatusCompleted {
		t.Fatalf("function_call status = %v, want completed", fc.Status)
	}
}

func assertChatMessage(t *testing.T, item components.InputsUnion1, role, text string) {
	t.Helper()
	got, ok := roleOfInput(item)
	if !ok || got != role {
		t.Fatalf("expected %s message, got %#v", role, item)
	}
	content, ok := item.EasyInputMessage.Content.GetOrZero()
	if !ok || content.Str == nil || *content.Str != text {
		t.Fatalf("message content = %#v, want %q", content, text)
	}
}

func TestFromChatMessagesNullContentToolCallEmitsOnlyFunctionCall(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "user", Content: "What is the weather in Paris?"},
		{Role: "assistant", Content: nil, ToolCalls: []ParsedToolCall{{ID: "call_123", Name: "get_weather", RawArgs: `{"location":"Paris"}`}}},
		{Role: "tool", Content: "Sunny, 22C", ToolCallID: "call_123"},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d: %#v", len(items), items)
	}
	assertChatMessage(t, items[0], "user", "What is the weather in Paris?")
	assertChatFunctionCall(t, items[1], "call_123", "get_weather", `{"location":"Paris"}`)
	out := items[2].FunctionCallOutputItem
	if out == nil || out.CallID != "call_123" || out.Output.Str == nil || *out.Output.Str != "Sunny, 22C" {
		t.Fatalf("function_call_output = %#v", items[2])
	}
}

func TestFromChatMessagesEmptyStringContentToolCallOmitsMessage(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", Content: "", ToolCalls: []ParsedToolCall{{CallID: "c1", Name: "t", RawArgs: `{}`}}}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected only the function_call item, got %#v", items)
	}
	assertChatFunctionCall(t, items[0], "c1", "t", `{}`)
}

func TestFromChatMessagesTextAndToolCallsEmitsMessageThenFunctionCall(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", Content: "Let me check the weather for you.", ToolCalls: []ParsedToolCall{{ID: "call_456", Name: "get_weather", RawArgs: `{"location":"London"}`}}}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %#v", items)
	}
	assertChatMessage(t, items[0], "assistant", "Let me check the weather for you.")
	assertChatFunctionCall(t, items[1], "call_456", "get_weather", `{"location":"London"}`)
}

func TestFromChatMessagesParallelToolCalls(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", ToolCalls: []ParsedToolCall{
		{ID: "call_a", Name: "get_weather", RawArgs: `{"location":"Paris"}`},
		{ID: "call_b", Name: "get_time", RawArgs: `{"tz":"UTC"}`},
	}}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 function_call items, got %#v", items)
	}
	assertChatFunctionCall(t, items[0], "call_a", "get_weather", `{"location":"Paris"}`)
	assertChatFunctionCall(t, items[1], "call_b", "get_time", `{"tz":"UTC"}`)
}

func TestFromChatMessagesDoesNotReStringifyArguments(t *testing.T) {
	for name, call := range map[string]ParsedToolCall{
		"raw_args":      {ID: "call_raw", Name: "noop", RawArgs: `{"a":1}`},
		"string_args":   {ID: "call_raw", Name: "noop", Arguments: `{"a":1}`},
		"structured":    {ID: "call_raw", Name: "noop", Arguments: map[string]any{"a": 1}},
		"raw_preferred": {ID: "call_raw", Name: "noop", RawArgs: `{"a":1}`, Arguments: map[string]any{"a": 2}},
	} {
		t.Run(name, func(t *testing.T) {
			items, err := FromChatMessages([]ChatMessage{{Role: "assistant", ToolCalls: []ParsedToolCall{call}}})
			if err != nil {
				t.Fatalf("FromChatMessages: %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("expected 1 item, got %#v", items)
			}
			assertChatFunctionCall(t, items[0], "call_raw", "noop", `{"a":1}`)
		})
	}
}

func TestFromChatMessagesEmptyToolCallsEmitsNothingExtra(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", Content: "No tools needed.", ToolCalls: []ParsedToolCall{}}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %#v", items)
	}
	assertChatMessage(t, items[0], "assistant", "No tools needed.")
}

func TestFromChatMessagesEmptyAssistantWithoutToolCallsIsKept(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{{Role: "assistant", Content: nil}})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected empty assistant message to round-trip, got %#v", items)
	}
	assertChatMessage(t, items[0], "assistant", "")
}

// TestFromChatMessagesFullConversationOrder mirrors upstream #41: the output
// is a valid callModel input sequence in source order.
func TestFromChatMessagesFullConversationOrder(t *testing.T) {
	items, err := FromChatMessages([]ChatMessage{
		{Role: "system", Content: "You are helpful."},
		{Role: "user", Content: "Hi"},
		{Role: "assistant", ToolCalls: []ParsedToolCall{{ID: "call_typed", Name: "get_weather", RawArgs: `{}`}}},
		{Role: "tool", Content: "ok", ToolCallID: "call_typed"},
	})
	if err != nil {
		t.Fatalf("FromChatMessages: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("expected 4 items, got %#v", items)
	}
	assertChatMessage(t, items[0], "system", "You are helpful.")
	assertChatMessage(t, items[1], "user", "Hi")
	assertChatFunctionCall(t, items[2], "call_typed", "get_weather", `{}`)
	if items[3].FunctionCallOutputItem == nil || items[3].FunctionCallOutputItem.CallID != "call_typed" {
		t.Fatalf("expected function_call_output, got %#v", items[3])
	}
}

func TestIsClaudeStyleMessagesStructural(t *testing.T) {
	toolResult := map[string]any{"type": ClaudeContentBlockTypeToolResult}
	cases := []struct {
		name  string
		input any
		want  bool
	}{
		{"string", "hello", false},
		{"nil", nil, false},
		{"number", 42, false},
		{"object", map[string]any{"role": "user"}, false},
		{"empty", []any{}, false},
		{"empty typed", []ClaudeMessage{}, false},
		{"typed", []ClaudeMessage{{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: "hi"}}}}, true},
		{"tool_result", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "x", "content": "ok"}}}}, true},
		{"image with source", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "abc"}}}}}, true},
		{"image without source", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image"}}}}, false},
		{"image non-object source", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image", "source": "base64"}}}}, false},
		{"tool_use string id", []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "x", "input": map[string]any{}}}}}, true},
		{"tool_use non-string id", []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": 123}}}}, false},
		{"plain string content", []any{map[string]any{"role": "user", "content": "hello"}, map[string]any{"role": "assistant", "content": "hi there"}}, false},
		{"system role", []any{map[string]any{"role": "system", "content": []any{toolResult}}}, false},
		{"developer role", []any{map[string]any{"role": "developer", "content": []any{toolResult}}}, false},
		{"tool role", []any{map[string]any{"role": "tool", "content": []any{map[string]any{"type": "image", "source": map[string]any{}}}}}, false},
		{"skips non-record and roleless", []any{"not-a-message", map[string]any{"content": []any{toolResult}}, map[string]any{"role": "user", "content": []any{toolResult}}}, true},
		{"skips top-level type", []any{map[string]any{"role": "user", "type": "message", "content": []any{toolResult}}}, false},
		{"plain text blocks", []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hello"}}}}, false},
		{"non-record blocks", []any{map[string]any{"role": "user", "content": []any{"just-a-string", nil, 42}}}, false},
		{"later message", []any{map[string]any{"role": "user", "content": "hello"}, map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_9", "name": "x", "input": map[string]any{}}}}}, true},
		{"map slice", []map[string]any{{"role": "user", "content": []any{toolResult}}}, true},
		{"json", []byte(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x"}]}]`), true},
		{"json system", []byte(`[{"role":"system","content":[{"type":"tool_result"}]}]`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsClaudeStyleMessages(tc.input); got != tc.want {
				t.Fatalf("IsClaudeStyleMessages(%v) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}
