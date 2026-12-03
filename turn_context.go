package agent

import (
	"encoding/json"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

func BuildTurnContext(call *components.OutputFunctionCallItem, turns int, req *components.ResponsesRequest) TurnContext {
	return TurnContext{ToolCall: call, NumberOfTurns: turns, TurnRequest: req}
}

// NormalizeInputToArray converts a Responses input into an input-item slice
// (mirrors upstream normalizeInputToArray): a string input — including the
// empty string — becomes a single user message; an array input is returned as
// a copy of its items.
func NormalizeInputToArray(input components.InputsUnion) []components.InputsUnion1 {
	if input.Str != nil {
		msg := components.EasyInputMessage{
			Role:    components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser),
			Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(*input.Str))),
		}
		return []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}
	}
	return append([]components.InputsUnion1{}, input.ArrayOfInputsUnion1...)
}

// IsInputItem reports whether value is shaped like a single item of a
// Responses input array: a JSON object carrying a string item `type` or a
// string message `role` (mirrors upstream isInputItem). Typed SDK values are
// inspected through their JSON encoding; values that do not encode to an
// object are not input items.
func IsInputItem(value any) bool {
	var obj map[string]any
	switch v := value.(type) {
	case nil:
		return false
	case map[string]any:
		obj = v
	default:
		b, err := json.Marshal(value)
		if err != nil || json.Unmarshal(b, &obj) != nil {
			return false
		}
	}
	if obj == nil {
		return false
	}
	if _, ok := obj["type"].(string); ok {
		return true
	}
	_, ok := obj["role"].(string)
	return ok
}

// OutputToInputItems converts response output items into input items for the
// next request (mirrors upstream outputToInputItems). Output items are fed back
// as input on the next turn; the SDK types the two directions separately, so
// each item is re-decoded through its wire form. It returns an error rather
// than dropping an item that cannot be converted.
func OutputToInputItems(output ...components.OutputItems) ([]components.InputsUnion1, error) {
	return responseInputItemsWithError(components.OpenResponsesResult{Output: output})
}
