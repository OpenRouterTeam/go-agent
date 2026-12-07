package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
	"github.com/invopop/jsonschema"
)

var ErrReservedToolName = errors.New("tool name 'shared' is reserved")

type ToolConfig[In any] struct {
	Name               string
	Description        string
	InputSchema        map[string]any
	OutputSchema       map[string]any
	EventSchema        map[string]any
	Execute            func(context.Context, In, ToolExecuteContext) (any, error)
	Generate           func(context.Context, In, ToolExecuteContext, func(any) error) (any, error)
	Manual             bool
	RequireApproval    bool
	Approval           ToolApprovalCheck
	OnToolCalled       func(context.Context, In, ToolExecuteContext) (any, bool, error)
	OnResponseReceived func(context.Context, any, ToolExecuteContext) (any, error)
	// Strict is passed through to the wire function-tool definition's
	// `strict` field so providers can enforce structured-outputs-style
	// schema adherence on tool-call arguments. nil leaves `strict` unset
	// (upstream sends `strict: null`), matching upstream's default (#99).
	// OpenAI-style strict schemas require every object property to be listed
	// in `required`.
	Strict *bool
	// WireInputSchema, when set, is sent to the model verbatim (with
	// `~`-prefixed keys stripped) as the tool's `parameters`, instead of the
	// schema derived from In / InputSchema. Validation of call arguments
	// still uses the derived schema. The caller's map is never mutated
	// (upstream `wireInputSchema`, #118/#146).
	WireInputSchema map[string]any
	// NextTurnParams computes request parameters for the next turn from the
	// input this call ran on (including a PreToolUse mutation). Keys are the
	// NextTurnParam* constants (input, toolChoice, model, models,
	// temperature, maxOutputTokens, topP, topK, instructions); see
	// ApplyNextTurnParamsToRequest for the accepted value types. Functions
	// run only for calls whose tool body ran and returned without error —
	// never for a call blocked by PreToolUse, denied, rejected, failing input
	// validation, or erroring (upstream #114, #153). Keys run in sorted
	// order; each sees the working request including earlier results. A
	// returned toolChoice changes which tools the model may call next
	// without touching the tools array (so the prompt-cache prefix survives).
	NextTurnParams map[string]func(context.Context, In, NextTurnParamsContext) (any, error)
	// ToModelOutput maps a successful result to the content sent to the
	// model as the call's function_call_output, instead of the JSON-encoded
	// result. It receives the decoded input the tool body received and runs
	// on every result path, including approval resumes (upstream #155).
	// Returning nil sends the result unchanged. ToolStream events still
	// carry the raw result.
	ToModelOutput func(context.Context, In, any) ([]ToolOutputContentItem, error)
}

type TypedTool[In any] struct {
	config ToolConfig[In]
	schema map[string]any
}

func NewTool[In any](config ToolConfig[In]) (*TypedTool[In], error) {
	if config.Name == "shared" {
		return nil, ErrReservedToolName
	}
	if config.Name == "" {
		return nil, errors.New("tool name is required")
	}
	t := &TypedTool[In]{config: config}
	if config.WireInputSchema != nil {
		t.config.WireInputSchema = SanitizeSchema(config.WireInputSchema)
	}
	if config.InputSchema != nil {
		t.schema = copyMap(config.InputSchema)
	} else {
		schema, err := schemaFor[In]()
		if err != nil {
			return nil, err
		}
		t.schema = schema
	}
	t.schema = SanitizeSchema(t.schema)
	return t, nil
}

func MustNewTool[In any](config ToolConfig[In]) *TypedTool[In] {
	t, err := NewTool(config)
	if err != nil {
		panic(err)
	}
	return t
}

func (t *TypedTool[In]) ToolName() string             { return t.config.Name }
func (t *TypedTool[In]) ToolDescription() string      { return t.config.Description }
func (t *TypedTool[In]) InputSchema() map[string]any  { return copyMap(t.schema) }
func (t *TypedTool[In]) OutputSchema() map[string]any { return copyMap(t.config.OutputSchema) }
func (t *TypedTool[In]) EventSchema() map[string]any  { return copyMap(t.config.EventSchema) }

func (t *TypedTool[In]) ToolType() ToolType {
	switch {
	case t.config.OnToolCalled != nil:
		return ToolTypeHITL
	case t.config.Manual || (t.config.Execute == nil && t.config.Generate == nil):
		return ToolTypeManual
	case t.config.Generate != nil:
		return ToolTypeGenerator
	default:
		return ToolTypeRegular
	}
}

func (t *TypedTool[In]) RequiresApproval(ctx context.Context, call ParsedToolCall, turn TurnContext) (bool, error) {
	if t.config.Approval != nil {
		return t.config.Approval(ctx, call, turn)
	}
	return t.config.RequireApproval, nil
}

func (t *TypedTool[In]) HandleResponseReceived(ctx context.Context, output any, execCtx ToolExecuteContext) (any, error) {
	if t.config.OnResponseReceived == nil {
		return output, nil
	}
	return t.config.OnResponseReceived(ctx, output, execCtx)
}

func (t *TypedTool[In]) ToAPITool() components.ResponsesRequestToolUnion {
	parameters := t.InputSchema()
	if t.config.WireInputSchema != nil {
		parameters = copyMap(t.config.WireInputSchema)
	}
	fn := components.ResponsesRequestToolFunction{
		Name:       t.config.Name,
		Parameters: parameters,
		Type:       components.ResponsesRequestTypeFunction,
	}
	if t.config.Description != "" {
		fn.Description = optionalnullable.From(openrouter.String(t.config.Description))
	}
	if t.config.Strict != nil {
		strict := *t.config.Strict
		fn.Strict = optionalnullable.From(&strict)
	} else {
		// Upstream sends `strict: null` when unset.
		fn.Strict = optionalnullable.From[bool](nil)
	}
	return components.CreateResponsesRequestToolUnionFunction(fn)
}

func (t *TypedTool[In]) Execute(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	var input In
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: err}, nil
	}
	if err := ValidateAgainstSchema(raw, t.schema); err != nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: err}, nil
	}
	if t.config.OnToolCalled != nil {
		out, proceed, err := t.config.OnToolCalled(ctx, input, execCtx)
		if err != nil || !proceed {
			if err == nil && !proceed {
				err = ErrHITLPause
			}
			return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out, Error: err}, nil
		}
		if err := t.validateOutput(out); err != nil {
			return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out, Error: err}, nil
		}
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out}, nil
	}
	if t.config.Generate != nil {
		// Yields are broadcast live and never accumulated: a long-running
		// generator must not retain its whole yield history (upstream #110).
		out, err := t.config.Generate(ctx, input, execCtx, func(v any) error {
			if err := validateAny(v, t.config.EventSchema); err != nil {
				return err
			}
			if execCtx.Emit != nil {
				execCtx.Emit(v)
			}
			return nil
		})
		if err != nil {
			return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: err}, nil
		}
		if err := t.validateOutput(out); err != nil {
			return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out, Error: err}, nil
		}
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out}, nil
	}
	if t.config.Execute == nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: ErrManualTool}, nil
	}
	out, err := t.config.Execute(ctx, input, execCtx)
	if err != nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: err}, nil
	}
	if err := t.validateOutput(out); err != nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out, Error: err}, nil
	}
	return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out}, nil
}

func (t *TypedTool[In]) validateOutput(out any) error { return validateAny(out, t.config.OutputSchema) }

// parseToolInput decodes raw call arguments exactly the way Execute does —
// into In, validated against the tool's input schema — and returns that
// value in its JSON object form. This is the Go analogue of upstream running
// arguments through the Zod inputSchema: lifecycle hooks and approval
// predicates inspect the same value the tool body receives (upstream #94,
// #179). ok is false when the arguments do not parse/validate, or when the
// parsed value is not a JSON object.
func (t *TypedTool[In]) parseToolInput(raw json.RawMessage) (map[string]any, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	var input In
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, false
	}
	if err := ValidateAgainstSchema(raw, t.schema); err != nil {
		return nil, false
	}
	b, err := json.Marshal(input)
	if err != nil {
		return nil, false
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

// decodeInput decodes a call's arguments into In exactly as Execute does.
func (t *TypedTool[In]) decodeInput(call ParsedToolCall) (In, error) {
	var input In
	raw, err := callRawArgs(call)
	if err != nil {
		return input, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	err = json.Unmarshal(raw, &input)
	return input, err
}

func (t *TypedTool[In]) hasNextTurnParams() bool { return len(t.config.NextTurnParams) > 0 }

func (t *TypedTool[In]) computeNextTurnParams(ctx context.Context, call ParsedToolCall, result ToolExecutionResult, working components.ResponsesRequest) (components.ResponsesRequest, map[string]any, error) {
	if len(t.config.NextTurnParams) == 0 {
		return working, nil, nil
	}
	input, err := t.decodeInput(call)
	if err != nil {
		return working, nil, fmt.Errorf("nextTurnParams for %s: %w", t.config.Name, err)
	}
	funcs := NextTurnParamsFunctions{}
	for key, fn := range t.config.NextTurnParams {
		fn := fn
		funcs[key] = func(ctx context.Context, nt NextTurnParamsContext) (any, error) { return fn(ctx, input, nt) }
	}
	computed, err := ExecuteNextTurnParamsFunctions(ctx, funcs, NextTurnParamsContext{ToolCall: call, Result: result, Request: working})
	if err != nil {
		return working, nil, fmt.Errorf("nextTurnParams for %s: %w", t.config.Name, err)
	}
	return ApplyNextTurnParamsToRequest(working, computed), computed, nil
}

// mapModelOutput applies ToModelOutput to a successful result. ok is false
// when the tool has no mapper or the mapper returned nil content.
func (t *TypedTool[In]) mapModelOutput(ctx context.Context, call ParsedToolCall, output any) ([]ToolOutputContentItem, bool, error) {
	if t.config.ToModelOutput == nil {
		return nil, false, nil
	}
	input, err := t.decodeInput(call)
	if err != nil {
		return nil, false, fmt.Errorf("toModelOutput for %s: %w", t.config.Name, err)
	}
	content, err := t.config.ToModelOutput(ctx, input, output)
	if err != nil {
		return nil, false, fmt.Errorf("toModelOutput for %s: %w", t.config.Name, err)
	}
	if content == nil {
		return nil, false, nil
	}
	return content, true, nil
}

// hasApprovalPredicate reports whether the tool's approval decision depends
// on its input (a function-valued requireApproval upstream), as opposed to
// the static RequireApproval flag.
func (t *TypedTool[In]) hasApprovalPredicate() bool { return t.config.Approval != nil }

func validateAny(v any, schema map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return ValidateAgainstSchema(b, schema)
}

type ServerToolConfig struct {
	Name   string
	Config components.ResponsesRequestToolUnion
}

type serverToolImpl struct{ config ServerToolConfig }

func NewServerTool(config ServerToolConfig) Tool {
	return serverToolImpl{config: config}
}

func (s serverToolImpl) ToolName() string             { return s.config.Name }
func (s serverToolImpl) ToolDescription() string      { return "" }
func (s serverToolImpl) ToolType() ToolType           { return ToolTypeServer }
func (s serverToolImpl) InputSchema() map[string]any  { return nil }
func (s serverToolImpl) OutputSchema() map[string]any { return nil }
func (s serverToolImpl) EventSchema() map[string]any  { return nil }
func (s serverToolImpl) RequiresApproval(context.Context, ParsedToolCall, TurnContext) (bool, error) {
	return false, nil
}
func (s serverToolImpl) HandleResponseReceived(_ context.Context, output any, _ ToolExecuteContext) (any, error) {
	return output, nil
}
func (s serverToolImpl) ToAPITool() components.ResponsesRequestToolUnion { return s.config.Config }

func schemaFor[T any]() (map[string]any, error) {
	var zero T
	s := jsonschema.Reflect(zero)
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out["type"] == nil && reflect.TypeOf(zero).Kind() == reflect.Struct {
		out["type"] = "object"
	}
	return out, nil
}

func copyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyJSONValue(v)
	}
	return out
}

func deepCopyJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return copyMap(x)
	case []any:
		out := make([]any, len(x))
		for i, child := range x {
			out[i] = deepCopyJSONValue(child)
		}
		return out
	default:
		return x
	}
}

// mcpBrand wraps a Tool with the additive MCP marker (see MarkMcp/IsMcpTool).
// Non-mutating: it forwards every Tool method to the wrapped tool unchanged,
// so runtime behavior and wire shape (ToAPITool) are identical to the
// unmarked tool. Execute is forwarded explicitly (rather than inherited via
// embedding, which only promotes the narrow Tool interface) so a marked
// executable tool keeps executing normally.
type mcpBrand struct{ Tool }

func (b mcpBrand) isMcpTool() {}

func (b mcpBrand) Execute(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	exec, ok := b.Tool.(ToolWithExecute)
	if !ok {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: b.Tool.ToolName(), Error: ErrManualTool}, nil
	}
	return exec.Execute(ctx, raw, execCtx)
}

func (b mcpBrand) parseToolInput(raw json.RawMessage) (map[string]any, bool) {
	if p, ok := b.Tool.(toolInputParser); ok {
		return p.parseToolInput(raw)
	}
	return decodeObjectArgs(raw)
}

func (b mcpBrand) hasApprovalPredicate() bool {
	if p, ok := b.Tool.(approvalPredicateTool); ok {
		return p.hasApprovalPredicate()
	}
	return false
}

func (b mcpBrand) hasNextTurnParams() bool {
	if nt, ok := b.Tool.(nextTurnParamsTool); ok {
		return nt.hasNextTurnParams()
	}
	return false
}

func (b mcpBrand) computeNextTurnParams(ctx context.Context, call ParsedToolCall, result ToolExecutionResult, working components.ResponsesRequest) (components.ResponsesRequest, map[string]any, error) {
	if nt, ok := b.Tool.(nextTurnParamsTool); ok {
		return nt.computeNextTurnParams(ctx, call, result, working)
	}
	return working, nil, nil
}

func (b mcpBrand) mapModelOutput(ctx context.Context, call ParsedToolCall, output any) ([]ToolOutputContentItem, bool, error) {
	if mo, ok := b.Tool.(modelOutputMapper); ok {
		return mo.mapModelOutput(ctx, call, output)
	}
	return nil, false, nil
}

// mcpMarked is implemented only by mcpBrand; IsMcpTool structurally checks
// for it rather than requiring a cast to a concrete type.
type mcpMarked interface{ isMcpTool() }

// MarkMcp adds the additive MCP brand to an already-built client tool. The
// tool's runtime behavior and wire shape are unchanged; only IsMcpTool's
// classification (and downstream Source discrimination on
// ToolExecutionResult/ToolStreamEvent) now identifies it as MCP-originated.
// Intended for use by an MCP integration package that wraps remote tools.
func MarkMcp(t Tool) Tool {
	return mcpBrand{Tool: t}
}

// IsMcpTool reports whether tool carries the additive MCP brand (see MarkMcp).
func IsMcpTool(t Tool) bool {
	if t == nil {
		return false
	}
	_, ok := t.(mcpMarked)
	return ok
}
