package agent

import (
	"encoding/json"
	"fmt"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// ChatMessageInputItem is an input item emitted by FromChatMessages (upstream
// ChatMessageInputItem): a user/system/assistant/developer message, a
// function_call, or a function_call_output. Go expresses the upstream union as
// the SDK input-item union, so it is directly usable as CallModelInput input.
type ChatMessageInputItem = components.InputsUnion1

type ChatMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []ParsedToolCall `json:"tool_calls,omitempty"`
	Metadata   map[string]any   `json:"metadata,omitempty"`
}

// ToChatMessage converts an OpenRouter Responses result into an OpenAI
// Chat-style assistant message, carrying id/model/status metadata and any
// unsupported content so a round trip through FromChatMessages is lossless.
// Tool calls are carried whatever the response status: this is a format
// conversion, not an execution decision (see ExtractToolCallsFromResponse).
func ToChatMessage(resp components.OpenResponsesResult) ChatMessage {
	return ChatMessage{Role: "assistant", Content: ExtractTextFromResponse(resp), ToolCalls: extractFunctionCalls(resp), Metadata: map[string]any{"id": resp.ID, "model": resp.Model, "status": string(resp.Status), "unsupported_content": ScanUnsupportedContent(resp)}}
}

// FromChatMessages converts OpenAI Chat-style messages into OpenRouter input
// items. It returns an error rather than degrading an encoding failure into a
// fallback value, matching the contract's errors-are-values rule.
func FromChatMessages(messages []ChatMessage) ([]components.InputsUnion1, error) {
	out := []components.InputsUnion1{}
	for _, m := range messages {
		if m.Role == "tool" {
			result, err := contentToStringWithError(m.Content)
			if err != nil {
				return nil, fmt.Errorf("encode chat tool content for %q: %w", m.ToolCallID, err)
			}
			out = append(out, components.CreateInputsUnion1FunctionCallOutputItem(components.FunctionCallOutputItem{CallID: m.ToolCallID, Output: components.CreateFunctionCallOutputItemOutputUnion2Str(result), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}))
			continue
		}
		// An assistant message with no content is omitted only when tool calls
		// are emitted in its place; a content-less message without tool calls
		// still round-trips as an empty message (upstream #11).
		if m.Role != "assistant" || !chatContentEmpty(m.Content) || len(m.ToolCalls) == 0 {
			if text, ok := m.Content.(string); ok {
				out = append(out, easyMessage(m.Role, components.CreateEasyInputMessageContentUnion2Str(text)))
			} else if m.Content == nil {
				out = append(out, easyMessage(m.Role, components.CreateEasyInputMessageContentUnion2Str("")))
			} else {
				out = append(out, easyMessage(m.Role, components.CreateEasyInputMessageContentUnion2Any(m.Content)))
			}
		}
		// One function_call item per tool call, after the message. Already
		// serialized arguments (RawArgs) are forwarded as-is, never
		// re-stringified; only structured Arguments are marshaled.
		for _, call := range m.ToolCalls {
			args := call.RawArgs
			if args == "" && call.Arguments != nil {
				b, err := json.Marshal(call.Arguments)
				if err != nil {
					return nil, fmt.Errorf("marshal chat tool arguments for %q: %w", call.Name, err)
				}
				args = string(b)
			}
			// A chat tool call carries a single id that serves as both the
			// item id and the call_id (upstream sets id = callId = tc.id).
			callID, itemID := call.CallID, call.ID
			if callID == "" {
				callID = itemID
			}
			if itemID == "" {
				itemID = callID
			}
			out = append(out, components.CreateInputsUnion1FunctionCallItem(components.FunctionCallItem{ID: itemID, CallID: callID, Name: call.Name, Arguments: args, Status: components.ToolCallStatusCompleted.ToPointer(), Type: components.FunctionCallItemTypeFunctionCall}))
		}
	}
	return out, nil
}

// contentToStringWithError encodes a tool/message content value to the string
// form the Responses API expects, returning an error on encode failure.
func contentToStringWithError(content any) (string, error) {
	if content == nil {
		return "", nil
	}
	if s, ok := content.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(content)
	if err != nil {
		return "", fmt.Errorf("marshal content: %w", err)
	}
	return string(b), nil
}

// chatContentEmpty mirrors upstream's `contentToString(content).length === 0`
// check for assistant messages: nil and "" are empty.
func chatContentEmpty(content any) bool {
	if content == nil {
		return true
	}
	s, ok := content.(string)
	return ok && s == ""
}
