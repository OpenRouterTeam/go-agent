package agent

import (
	"encoding/json"
	"fmt"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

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
func ToChatMessage(resp components.OpenResponsesResult) ChatMessage {
	return ChatMessage{Role: "assistant", Content: ExtractTextFromResponse(resp), ToolCalls: ExtractToolCallsFromResponse(resp), Metadata: map[string]any{"id": resp.ID, "model": resp.Model, "status": string(resp.Status), "unsupported_content": ScanUnsupportedContent(resp)}}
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
		if m.Role == "assistant" {
			// Upstream (#11/#93): skip the message item only when there is no
			// content AND tool calls replace it. A content-less assistant
			// message with no tool calls still round-trips as an empty message.
			if !isEmptyChatContent(m.Content) || len(m.ToolCalls) == 0 {
				out = append(out, chatContentMessage(m.Role, m.Content))
			}
			// One function_call item per tool call, after the message item.
			for _, call := range m.ToolCalls {
				item, err := chatToolCallItem(call)
				if err != nil {
					return nil, err
				}
				out = append(out, item)
			}
			continue
		}
		// System, user, developer messages.
		out = append(out, chatContentMessage(m.Role, m.Content))
	}
	return out, nil
}

// chatContentMessage builds an EasyInputMessage, keeping string content as a
// string and structured content structured.
func chatContentMessage(role string, content any) components.InputsUnion1 {
	if text, ok := content.(string); ok {
		return easyMessage(role, components.CreateEasyInputMessageContentUnion2Str(text))
	}
	if content == nil {
		return easyMessage(role, components.CreateEasyInputMessageContentUnion2Str(""))
	}
	return easyMessage(role, components.CreateEasyInputMessageContentUnion2Any(content))
}

// isEmptyChatContent reports whether content stringifies to "" upstream
// (null/undefined or the empty string).
func isEmptyChatContent(content any) bool {
	if content == nil {
		return true
	}
	s, ok := content.(string)
	return ok && s == ""
}

// chatToolCallItem converts a chat assistant tool call into a completed
// function_call item. Already-serialized arguments (RawArgs, or a string
// Arguments value) are forwarded as-is rather than re-stringified.
func chatToolCallItem(call ParsedToolCall) (components.InputsUnion1, error) {
	args := call.RawArgs
	if args == "" {
		switch a := call.Arguments.(type) {
		case nil:
		case string:
			args = a
		case json.RawMessage:
			args = string(a)
		default:
			b, err := json.Marshal(a)
			if err != nil {
				return components.InputsUnion1{}, fmt.Errorf("marshal chat tool arguments for %q: %w", call.Name, err)
			}
			args = string(b)
		}
	}
	id := callKey(call)
	callID := call.CallID
	if callID == "" {
		callID = id
	}
	return components.CreateInputsUnion1FunctionCallItem(components.FunctionCallItem{
		ID:        id,
		CallID:    callID,
		Name:      call.Name,
		Arguments: args,
		Status:    components.ToolCallStatusCompleted.ToPointer(),
		Type:      components.FunctionCallItemTypeFunctionCall,
	}), nil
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
