package agent

import (
	"context"
	"log"
	"sort"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

// NextTurnParamsContext is passed to a tool's NextTurnParams functions.
// Request is the working request for the next turn — its input, tool choice,
// model(s), temperature, max output tokens, top-p/top-k, and instructions —
// already including any value computed by an earlier NextTurnParams
// function this round, so several tools compose (upstream
// buildNextTurnParamsContext). ToolCall is the call as executed (including a
// PreToolUse mutation) and Result its successful result.
type NextTurnParamsContext struct {
	ToolCall ParsedToolCall
	Result   ToolExecutionResult
	Request  components.ResponsesRequest
}
type NextTurnParamsFunctions map[string]func(context.Context, NextTurnParamsContext) (any, error)

// Valid NextTurnParams keys (upstream isValidNextTurnParamKey).
const (
	NextTurnParamInput           = "input"
	NextTurnParamToolChoice      = "toolChoice"
	NextTurnParamModel           = "model"
	NextTurnParamModels          = "models"
	NextTurnParamTemperature     = "temperature"
	NextTurnParamMaxOutputTokens = "maxOutputTokens"
	NextTurnParamTopP            = "topP"
	NextTurnParamTopK            = "topK"
	NextTurnParamInstructions    = "instructions"
)

func isValidNextTurnParamKey(key string) bool {
	switch key {
	case NextTurnParamInput, NextTurnParamToolChoice, NextTurnParamModel, NextTurnParamModels, NextTurnParamTemperature,
		NextTurnParamMaxOutputTokens, NextTurnParamTopP, NextTurnParamTopK, NextTurnParamInstructions:
		return true
	}
	return false
}

func BuildNextTurnParamsContext(call ParsedToolCall, result ToolExecutionResult, request components.ResponsesRequest) NextTurnParamsContext {
	return NextTurnParamsContext{ToolCall: call, Result: result, Request: request}
}

// ExecuteNextTurnParamsFunctions runs funcs in key order, applying each
// computed value to the working request before the next function runs.
func ExecuteNextTurnParamsFunctions(ctx context.Context, funcs NextTurnParamsFunctions, ntctx NextTurnParamsContext) (map[string]any, error) {
	out := map[string]any{}
	keys := make([]string, 0, len(funcs))
	for k := range funcs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !isValidNextTurnParamKey(k) {
			log.Printf("Invalid nextTurnParams key %q; valid keys: input, toolChoice, model, models, temperature, maxOutputTokens, topP, topK, instructions", k)
			continue
		}
		v, err := funcs[k](ctx, ntctx)
		if err != nil {
			return nil, err
		}
		out[k] = v
		ntctx.Request = ApplyNextTurnParamsToRequest(ntctx.Request, map[string]any{k: v})
	}
	return out, nil
}

// ApplyNextTurnParamsToRequest returns request with the computed parameters
// applied. A nil value clears the parameter (upstream maps null to unset).
// Accepted value types per key: input — string, []InputsUnion1, InputsUnion
// or *InputsUnion; toolChoice — OpenAIResponsesToolChoiceUnion or a pointer
// to one; model/instructions — string or *string; models — []string;
// temperature/topP — float64 or *float64; maxOutputTokens/topK — int, int64
// or *int64. Values of any other type are ignored.
func ApplyNextTurnParamsToRequest(request components.ResponsesRequest, params map[string]any) components.ResponsesRequest {
	for key, value := range params {
		switch key {
		case NextTurnParamModel:
			switch v := value.(type) {
			case nil:
				request.Model = nil
			case string:
				request.Model = &v
			case *string:
				request.Model = v
			}
		case NextTurnParamModels:
			switch v := value.(type) {
			case nil:
				request.Models = nil
			case []string:
				request.Models = append([]string{}, v...)
			}
		case NextTurnParamInstructions:
			switch v := value.(type) {
			case nil:
				request.Instructions = nil
			case string:
				request.Instructions = optionalnullable.From(&v)
			case *string:
				if v == nil {
					request.Instructions = nil
				} else {
					s := *v
					request.Instructions = optionalnullable.From(&s)
				}
			}
		case NextTurnParamTemperature:
			if f, ok, clear := floatParam(value); clear {
				request.Temperature = nil
			} else if ok {
				request.Temperature = optionalnullable.From(&f)
			}
		case NextTurnParamTopP:
			if f, ok, clear := floatParam(value); clear {
				request.TopP = nil
			} else if ok {
				request.TopP = optionalnullable.From(&f)
			}
		case NextTurnParamMaxOutputTokens:
			if n, ok, clear := intParam(value); clear {
				request.MaxOutputTokens = nil
			} else if ok {
				request.MaxOutputTokens = optionalnullable.From(&n)
			}
		case NextTurnParamTopK:
			if n, ok, clear := intParam(value); clear {
				request.TopK = nil
			} else if ok {
				request.TopK = &n
			}
		case NextTurnParamToolChoice:
			switch v := value.(type) {
			case nil:
				request.ToolChoice = nil
			case components.OpenAIResponsesToolChoiceUnion:
				request.ToolChoice = &v
			case *components.OpenAIResponsesToolChoiceUnion:
				request.ToolChoice = v
			}
		case NextTurnParamInput:
			switch v := value.(type) {
			case nil:
				request.Input = nil
			case string:
				in := components.CreateInputsUnionStr(v)
				request.Input = &in
			case []components.InputsUnion1:
				in := components.CreateInputsUnionArrayOfInputsUnion1(append([]components.InputsUnion1{}, v...))
				request.Input = &in
			case components.InputsUnion:
				request.Input = &v
			case *components.InputsUnion:
				request.Input = v
			}
		}
	}
	return request
}

func floatParam(value any) (f float64, ok bool, clear bool) {
	switch v := value.(type) {
	case nil:
		return 0, false, true
	case float64:
		return v, true, false
	case *float64:
		if v == nil {
			return 0, false, true
		}
		return *v, true, false
	}
	return 0, false, false
}

func intParam(value any) (n int64, ok bool, clear bool) {
	switch v := value.(type) {
	case nil:
		return 0, false, true
	case int:
		return int64(v), true, false
	case int64:
		return v, true, false
	case *int64:
		if v == nil {
			return 0, false, true
		}
		return *v, true, false
	}
	return 0, false, false
}

// nextTurnParamsTool is implemented by tools that declare NextTurnParams.
type nextTurnParamsTool interface {
	hasNextTurnParams() bool
	computeNextTurnParams(ctx context.Context, call ParsedToolCall, result ToolExecutionResult, working components.ResponsesRequest) (components.ResponsesRequest, map[string]any, error)
}

// executedToolCall is a call whose tool body ran and returned without error
// this round — the only calls whose NextTurnParams may change the next
// request (upstream #153).
type executedToolCall struct {
	call   ParsedToolCall
	result ToolExecutionResult
}

// applyNextTurnParams runs the NextTurnParams functions of every executed
// call (tools in Tools order, calls in execution order) and applies the
// composed result to req. A computed toolChoice becomes the new
// caller-configured choice for later turns rather than a one-turn override,
// so forced-choice relaxation stays consistent (upstream applyNextTurnParams).
func (m *ModelResult) applyNextTurnParams(executed []executedToolCall, req *components.ResponsesRequest) error {
	if len(executed) == 0 || len(m.input.Tools) == 0 {
		return nil
	}
	working := *req
	working.ToolChoice = m.configuredToolChoice
	changedToolChoice := false
	for _, t := range m.input.Tools {
		nt, ok := t.(nextTurnParamsTool)
		if !ok || !nt.hasNextTurnParams() {
			continue
		}
		for _, ex := range executed {
			if ex.call.Name != t.ToolName() {
				continue
			}
			next, computed, err := nt.computeNextTurnParams(m.ctx, ex.call, ex.result, working)
			if err != nil {
				return err
			}
			working = next
			if _, ok := computed[NextTurnParamToolChoice]; ok {
				changedToolChoice = true
			}
		}
	}
	if changedToolChoice {
		m.configuredToolChoice = working.ToolChoice
	} else {
		working.ToolChoice = req.ToolChoice
	}
	*req = working
	return nil
}
