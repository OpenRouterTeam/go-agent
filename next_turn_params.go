package agent

import (
	"context"
	"fmt"
	"log"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

// NextTurnParamsContext is the current value of every request parameter a
// tool's NextTurnParams functions may change. Later tools see the changes
// made by earlier ones (composition, in tools-list order).
type NextTurnParamsContext struct {
	// Input is the current accumulated input.
	Input []components.InputsUnion1
	// ToolChoice is the current tool choice. Returning a new value changes
	// which tools the model may call next turn without touching `tools` —
	// e.g. a tool-search tool widening an allowed_tools choice — so the
	// provider's prompt-cache prefix survives (upstream #114).
	ToolChoice      *components.OpenAIResponsesToolChoiceUnion
	Model           string
	Models          []string
	Temperature     *float64
	MaxOutputTokens *int64
	TopP            *float64
	TopK            *int64
	Instructions    *string
}

// NextTurnParamsFunctions maps a parameter key (upstream camelCase: "input",
// "toolChoice", "model", "models", "temperature", "maxOutputTokens", "topP",
// "topK", "instructions") to a function computing its next-turn value from
// the call's input and the current context. The returned value's Go type must
// match the NextTurnParamsContext field (pointer or value; nil clears).
type NextTurnParamsFunctions[In any] map[string]func(ctx context.Context, params In, current NextTurnParamsContext) (any, error)

var validNextTurnParamKeys = []string{"input", "toolChoice", "model", "models", "temperature", "maxOutputTokens", "topP", "topK", "instructions"}

func isValidNextTurnParamKey(key string) bool {
	for _, k := range validNextTurnParamKeys {
		if k == key {
			return true
		}
	}
	return false
}

// BuildNextTurnParamsContext extracts the parameters nextTurnParams
// functions may change from request.
func BuildNextTurnParamsContext(request components.ResponsesRequest) NextTurnParamsContext {
	ctx := NextTurnParamsContext{Input: requestInputItems(request.Input), ToolChoice: request.ToolChoice, Models: append([]string{}, request.Models...)}
	if request.Model != nil {
		ctx.Model = *request.Model
	}
	if v, ok := request.Temperature.GetOrZero(); ok {
		ctx.Temperature = &v
	}
	if v, ok := request.MaxOutputTokens.GetOrZero(); ok {
		ctx.MaxOutputTokens = &v
	}
	if v, ok := request.TopP.GetOrZero(); ok {
		ctx.TopP = &v
	}
	if request.TopK != nil {
		v := *request.TopK
		ctx.TopK = &v
	}
	if v, ok := request.Instructions.GetOrZero(); ok {
		ctx.Instructions = &v
	}
	return ctx
}

// ExecuteNextTurnParamsFunctions runs the NextTurnParams functions of every
// tool (in tools order) for each executed call to it, composing values so a
// later function sees earlier changes. Only pass calls whose tool body ran
// and returned without error, with the input the tool actually ran on
// (upstream #153). Returns the changed parameters keyed by upstream name.
func ExecuteNextTurnParamsFunctions(ctx context.Context, calls []ParsedToolCall, tools []Tool, request components.ResponsesRequest) (map[string]any, error) {
	result := map[string]any{}
	if len(calls) == 0 {
		return result, nil
	}
	working := BuildNextTurnParamsContext(request)
	for _, t := range tools {
		if t == nil || IsServerTool(t) {
			continue
		}
		rt := runtimeOf(t)
		if rt == nil || !rt.hasNextTurnParams() {
			continue
		}
		for _, call := range calls {
			if call.Name != t.ToolName() {
				continue
			}
			if isRawStringArgs(call) {
				return nil, fmt.Errorf("tool call arguments for %s must be an object, got string", t.ToolName())
			}
			if err := rt.runNextTurnParams(ctx, callArgsValue(call), &working, result); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func processNextTurnParamsForCall[In any](ctx context.Context, fns NextTurnParamsFunctions[In], params In, working *NextTurnParamsContext, result map[string]any, toolName string) error {
	for _, key := range validNextTurnParamKeysInMapOrder(fns) {
		fn := fns[key]
		if fn == nil {
			continue
		}
		if !isValidNextTurnParamKey(key) {
			log.Printf("Invalid nextTurnParams key %q in tool %q. Valid keys: input, toolChoice, model, models, temperature, maxOutputTokens, topP, topK, instructions", key, toolName)
			continue
		}
		value, err := fn(ctx, params, *working)
		if err != nil {
			return err
		}
		if err := setNextTurnParam(working, key, value); err != nil {
			return fmt.Errorf("nextTurnParams %q of tool %q: %w", key, toolName, err)
		}
		result[key] = value
	}
	return nil
}

// validNextTurnParamKeysInMapOrder iterates the canonical keys first (stable
// order) and then any unknown keys so they can be warned about.
func validNextTurnParamKeysInMapOrder[In any](fns NextTurnParamsFunctions[In]) []string {
	var keys []string
	for _, k := range validNextTurnParamKeys {
		if _, ok := fns[k]; ok {
			keys = append(keys, k)
		}
	}
	for k := range fns {
		if !isValidNextTurnParamKey(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func setNextTurnParam(c *NextTurnParamsContext, key string, value any) error {
	switch key {
	case "input":
		switch v := value.(type) {
		case nil:
			c.Input = nil
		case []components.InputsUnion1:
			c.Input = v
		case components.InputsUnion:
			c.Input = requestInputItems(&v)
		case *components.InputsUnion:
			c.Input = requestInputItems(v)
		case string:
			c.Input = requestInputItems(&components.InputsUnion{Str: &v, Type: components.InputsUnionTypeStr})
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
	case "toolChoice":
		switch v := value.(type) {
		case nil:
			c.ToolChoice = nil
		case components.OpenAIResponsesToolChoiceUnion:
			c.ToolChoice = &v
		case *components.OpenAIResponsesToolChoiceUnion:
			c.ToolChoice = v
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
	case "model":
		switch v := value.(type) {
		case string:
			c.Model = v
		case *string:
			if v == nil {
				c.Model = ""
			} else {
				c.Model = *v
			}
		case nil:
			c.Model = ""
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
	case "models":
		switch v := value.(type) {
		case []string:
			c.Models = v
		case nil:
			c.Models = nil
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
	case "temperature", "topP":
		var f *float64
		switch v := value.(type) {
		case float64:
			f = &v
		case *float64:
			f = v
		case nil:
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
		if key == "temperature" {
			c.Temperature = f
		} else {
			c.TopP = f
		}
	case "maxOutputTokens", "topK":
		var n *int64
		switch v := value.(type) {
		case int:
			x := int64(v)
			n = &x
		case int64:
			n = &v
		case *int64:
			n = v
		case nil:
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
		if key == "maxOutputTokens" {
			c.MaxOutputTokens = n
		} else {
			c.TopK = n
		}
	case "instructions":
		switch v := value.(type) {
		case string:
			c.Instructions = &v
		case *string:
			c.Instructions = v
		case nil:
			c.Instructions = nil
		default:
			return fmt.Errorf("unsupported value type %T", value)
		}
	}
	return nil
}

// ApplyNextTurnParamsToRequest returns request with the computed
// parameters applied. A nil value clears the field.
func ApplyNextTurnParamsToRequest(request components.ResponsesRequest, params map[string]any) components.ResponsesRequest {
	var c NextTurnParamsContext
	for _, key := range validNextTurnParamKeys {
		value, ok := params[key]
		if !ok {
			continue
		}
		if err := setNextTurnParam(&c, key, value); err != nil {
			continue
		}
		switch key {
		case "input":
			if c.Input == nil {
				request.Input = nil
			} else {
				items := append([]components.InputsUnion1{}, c.Input...)
				u := components.CreateInputsUnionArrayOfInputsUnion1(items)
				request.Input = &u
			}
		case "toolChoice":
			request.ToolChoice = c.ToolChoice
		case "model":
			if c.Model == "" {
				request.Model = nil
			} else {
				m := c.Model
				request.Model = &m
			}
		case "models":
			request.Models = c.Models
		case "temperature":
			if c.Temperature == nil {
				request.Temperature = optionalnullable.OptionalNullable[float64]{}
			} else {
				request.Temperature = optionalnullable.From(c.Temperature)
			}
		case "topP":
			if c.TopP == nil {
				request.TopP = optionalnullable.OptionalNullable[float64]{}
			} else {
				request.TopP = optionalnullable.From(c.TopP)
			}
		case "maxOutputTokens":
			if c.MaxOutputTokens == nil {
				request.MaxOutputTokens = optionalnullable.OptionalNullable[int64]{}
			} else {
				request.MaxOutputTokens = optionalnullable.From(c.MaxOutputTokens)
			}
		case "topK":
			request.TopK = c.TopK
		case "instructions":
			if c.Instructions == nil {
				request.Instructions = optionalnullable.OptionalNullable[string]{}
			} else {
				request.Instructions = optionalnullable.From(c.Instructions)
			}
		}
	}
	return request
}
