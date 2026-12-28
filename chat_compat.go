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
// items. An assistant message's tool calls become function_call items after its
// text; the message item itself is omitted when it has tool calls but no
// content. It returns an error rather than degrading an encoding failure into a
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
		var toolCalls []ParsedToolCall
		if m.Role == "assistant" {
			toolCalls = m.ToolCalls
		}
		// Nil content is an empty message, not a null one. An empty message is
		// dropped only when tool calls take its place.
		content := m.Content
		if content == nil {
			content = ""
		}
		if text, ok := content.(string); !ok {
			out = append(out, easyMessage(m.Role, components.CreateEasyInputMessageContentUnion2Any(content)))
		} else if text != "" || len(toolCalls) == 0 {
			out = append(out, easyMessage(m.Role, components.CreateEasyInputMessageContentUnion2Str(text)))
		}
		for _, call := range toolCalls {
			args, err := chatToolArguments(call)
			if err != nil {
				return nil, err
			}
			callID := call.CallID
			if callID == "" {
				callID = call.ID
			}
			out = append(out, components.CreateInputsUnion1FunctionCallItem(components.FunctionCallItem{ID: callKey(call), CallID: callID, Name: call.Name, Arguments: args, Status: components.ToolCallStatusCompleted.ToPointer(), Type: components.FunctionCallItemTypeFunctionCall}))
		}
	}
	return out, nil
}

// chatToolArguments returns a call's arguments as a JSON string. Arguments that
// are already serialized are forwarded unchanged.
func chatToolArguments(call ParsedToolCall) (string, error) {
	if call.RawArgs != "" || call.Arguments == nil {
		return call.RawArgs, nil
	}
	if s, ok := call.Arguments.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(call.Arguments)
	if err != nil {
		return "", fmt.Errorf("marshal chat tool arguments for %q: %w", call.Name, err)
	}
	return string(b), nil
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
