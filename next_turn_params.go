package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

// NextTurnParamsContext is the set of request parameters a tool's
// NextTurnParams functions may read and replace for the following turn.
// Mirrors upstream buildNextTurnParamsContext, including ToolChoice (#114):
// a tool can widen `allowed_tools` without touching `tools`, which keeps the
// provider prompt-cache prefix intact.
type NextTurnParamsContext struct {
	Input           []components.InputsUnion1
	ToolChoice      *components.OpenAIResponsesToolChoiceUnion
	Model           string
	Models          []string
	Temperature     *float64
	MaxOutputTokens *int64
	TopP            *float64
	TopK            *int64
	Instructions    *string
}

// NextTurnParamsFunctions declares per-parameter functions a tool runs after
// one of its calls succeeds. Each receives the decoded input the tool ran on
// and the working context (already reflecting earlier tools' changes), and
// returns the parameter's new value. Unset fields leave the parameter alone.
type NextTurnParamsFunctions[In any] struct {
	Input           func(context.Context, In, NextTurnParamsContext) ([]components.InputsUnion1, error)
	ToolChoice      func(context.Context, In, NextTurnParamsContext) (*components.OpenAIResponsesToolChoiceUnion, error)
	Model           func(context.Context, In, NextTurnParamsContext) (string, error)
	Models          func(context.Context, In, NextTurnParamsContext) ([]string, error)
	Temperature     func(context.Context, In, NextTurnParamsContext) (*float64, error)
	MaxOutputTokens func(context.Context, In, NextTurnParamsContext) (*int64, error)
	TopP            func(context.Context, In, NextTurnParamsContext) (*float64, error)
	TopK            func(context.Context, In, NextTurnParamsContext) (*int64, error)
	Instructions    func(context.Context, In, NextTurnParamsContext) (*string, error)
}

// NextTurnParamsUpdate is the composed result of every NextTurnParams
// function that ran this round. Set reports which keys were produced (in
// upstream terms, the keys present on the returned partial context).
type NextTurnParamsUpdate struct {
	Values NextTurnParamsContext
	Set    map[string]bool
}

func (u *NextTurnParamsUpdate) mark(key string) {
	if u.Set == nil {
		u.Set = map[string]bool{}
	}
	u.Set[key] = true
}

// Empty reports whether no parameter was produced.
func (u NextTurnParamsUpdate) Empty() bool { return len(u.Set) == 0 }

func (f *NextTurnParamsFunctions[In]) apply(ctx context.Context, input In, working *NextTurnParamsContext, update *NextTurnParamsUpdate) error {
	// Fixed key order mirrors upstream's documented key list; composition
	// means each function sees the values produced before it.
	if f.Input != nil {
		v, err := f.Input(ctx, input, *working)
		if err != nil {
			return err
		}
		working.Input, update.Values.Input = v, v
		update.mark("input")
	}
	if f.ToolChoice != nil {
		v, err := f.ToolChoice(ctx, input, *working)
		if err != nil {
			return err
		}
		working.ToolChoice, update.Values.ToolChoice = v, v
		update.mark("toolChoice")
	}
	if f.Model != nil {
		v, err := f.Model(ctx, input, *working)
		if err != nil {
			return err
		}
		working.Model, update.Values.Model = v, v
		update.mark("model")
	}
	if f.Models != nil {
		v, err := f.Models(ctx, input, *working)
		if err != nil {
			return err
		}
		working.Models, update.Values.Models = v, v
		update.mark("models")
	}
	if f.Temperature != nil {
		v, err := f.Temperature(ctx, input, *working)
		if err != nil {
			return err
		}
		working.Temperature, update.Values.Temperature = v, v
		update.mark("temperature")
	}
	if f.MaxOutputTokens != nil {
		v, err := f.MaxOutputTokens(ctx, input, *working)
		if err != nil {
			return err
		}
		working.MaxOutputTokens, update.Values.MaxOutputTokens = v, v
		update.mark("maxOutputTokens")
	}
	if f.TopP != nil {
		v, err := f.TopP(ctx, input, *working)
		if err != nil {
			return err
		}
		working.TopP, update.Values.TopP = v, v
		update.mark("topP")
	}
	if f.TopK != nil {
		v, err := f.TopK(ctx, input, *working)
		if err != nil {
			return err
		}
		working.TopK, update.Values.TopK = v, v
		update.mark("topK")
	}
	if f.Instructions != nil {
		v, err := f.Instructions(ctx, input, *working)
		if err != nil {
			return err
		}
		working.Instructions, update.Values.Instructions = v, v
		update.mark("instructions")
	}
	return nil
}

// ToolWithNextTurnParams is implemented by tools that declare NextTurnParams.
type ToolWithNextTurnParams interface {
	Tool
	HasNextTurnParams() bool
	ApplyNextTurnParams(ctx context.Context, raw json.RawMessage, working *NextTurnParamsContext, update *NextTurnParamsUpdate) error
}

// BuildNextTurnParamsContext extracts the parameters NextTurnParams functions
// may read from the current request (upstream buildNextTurnParamsContext).
func BuildNextTurnParamsContext(request components.ResponsesRequest) NextTurnParamsContext {
	ctx := NextTurnParamsContext{
		Input:      requestInputItems(request.Input),
		ToolChoice: request.ToolChoice,
		Models:     append([]string{}, request.Models...),
		TopK:       request.TopK,
	}
	if ctx.Input == nil {
		ctx.Input = []components.InputsUnion1{}
	}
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
	if v, ok := request.Instructions.GetOrZero(); ok {
		ctx.Instructions = &v
	}
	return ctx
}

// ExecuteNextTurnParamsFunctions runs NextTurnParams for the given calls,
// walking tools in tools order and, per tool, its calls in call order —
// later tools see modifications made by earlier ones (upstream
// executeNextTurnParamsFunctions). Server tools and tools without
// NextTurnParams are skipped. A call whose arguments are not a JSON object
// returns an error, as upstream throws.
func ExecuteNextTurnParamsFunctions(ctx context.Context, calls []ParsedToolCall, tools []Tool, request components.ResponsesRequest) (NextTurnParamsUpdate, error) {
	working := BuildNextTurnParamsContext(request)
	var update NextTurnParamsUpdate
	for _, t := range tools {
		nt, ok := t.(ToolWithNextTurnParams)
		if !ok || IsServerTool(t) || !nt.HasNextTurnParams() {
			continue
		}
		for _, call := range calls {
			if call.Name != t.ToolName() {
				continue
			}
			raw, err := nextTurnParamsArgs(call)
			if err != nil {
				return NextTurnParamsUpdate{}, err
			}
			if err := nt.ApplyNextTurnParams(ctx, raw, &working, &update); err != nil {
				return NextTurnParamsUpdate{}, err
			}
		}
	}
	return update, nil
}

func nextTurnParamsArgs(call ParsedToolCall) (json.RawMessage, error) {
	var value any = call.Arguments
	if call.Arguments == nil && call.RawArgs != "" {
		if err := json.Unmarshal([]byte(call.RawArgs), &value); err != nil {
			value = call.RawArgs
		}
	}
	if value == nil {
		value = map[string]any{}
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("tool call arguments for %s must be an object, got %s", call.Name, describeJSONType(value))
	}
	return json.Marshal(value)
}

// ApplyNextTurnParamsToRequest returns request with every produced parameter
// replaced. A nil pointer value clears the parameter (upstream strips null
// to undefined).
func ApplyNextTurnParamsToRequest(request components.ResponsesRequest, update NextTurnParamsUpdate) components.ResponsesRequest {
	v := update.Values
	if update.Set["input"] {
		items := append([]components.InputsUnion1{}, v.Input...)
		request.Input = &components.InputsUnion{ArrayOfInputsUnion1: items, Type: components.InputsUnionTypeArrayOfInputsUnion1}
	}
	if update.Set["toolChoice"] {
		request.ToolChoice = v.ToolChoice
	}
	if update.Set["model"] {
		if v.Model == "" {
			request.Model = nil
		} else {
			model := v.Model
			request.Model = &model
		}
	}
	if update.Set["models"] {
		request.Models = append([]string(nil), v.Models...)
	}
	if update.Set["temperature"] {
		request.Temperature = optionalFromPtr(v.Temperature)
	}
	if update.Set["maxOutputTokens"] {
		request.MaxOutputTokens = optionalFromPtr(v.MaxOutputTokens)
	}
	if update.Set["topP"] {
		request.TopP = optionalFromPtr(v.TopP)
	}
	if update.Set["topK"] {
		request.TopK = v.TopK
	}
	if update.Set["instructions"] {
		request.Instructions = optionalFromPtr(v.Instructions)
	}
	return request
}

func optionalFromPtr[T any](v *T) optionalnullable.OptionalNullable[T] {
	if v == nil {
		return nil
	}
	copied := *v
	return optionalnullable.From(&copied)
}
