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

// ErrWireInputSchemaNotManual is returned by NewTool when WireInputSchema is
// set on a tool that executes locally. Upstream only accepts
// `wireInputSchema` on manual (`execute: false`) tools (it is a type error
// elsewhere); MCP-wrapped tools supply it through MarkMcpWithOptions instead.
var ErrWireInputSchemaNotManual = errors.New("wireInputSchema is only supported on manual tools (no Execute/Generate/OnToolCalled)")

type ToolConfig[In any] struct {
	Name         string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
	EventSchema  map[string]any
	// WireInputSchema is a caller-owned JSON Schema serialized to the model
	// verbatim (sanitized of `~`-prefixed keys, never mutated) instead of the
	// schema derived from In / InputSchema, which still validates the call.
	// Manual tools only (upstream #118).
	WireInputSchema map[string]any
	// Strict is forwarded as the function tool's `strict` flag. nil sends
	// `strict: null` (provider default), matching upstream #99.
	Strict             *bool
	Execute            func(context.Context, In, ToolExecuteContext) (any, error)
	Generate           func(context.Context, In, ToolExecuteContext, func(any) error) (any, error)
	Manual             bool
	RequireApproval    bool
	Approval           ToolApprovalCheck
	OnToolCalled       func(context.Context, In, ToolExecuteContext) (any, bool, error)
	OnResponseReceived func(context.Context, any, ToolExecuteContext) (any, error)
	// ToModelOutput maps a successful execution's output to model-facing
	// content. It receives the decoded input (the same value Execute got)
	// and runs on every result path, including the approval-resume path
	// (upstream #155). A nil result (or one whose Type is not "content")
	// sends the JSON-encoded output unchanged.
	ToModelOutput func(context.Context, ToModelOutputParams[In]) (*ToModelOutputResult, error)
	// NextTurnParams lets a successful call change request parameters for
	// the next turn (upstream nextTurnParams, incl. ToolChoice from #114).
	// Only calls whose tool body ran and returned without error contribute,
	// and they receive the input the tool actually ran on (upstream #153).
	NextTurnParams *NextTurnParamsFunctions[In]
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
	if config.WireInputSchema != nil && t.ToolType() != ToolTypeManual {
		return nil, ErrWireInputSchemaNotManual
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
	return functionAPITool(t.config.Name, t.config.Description, t.config.Strict, t.WireInputSchema(), t.InputSchema())
}

// WireInputSchema returns the caller-owned schema serialized to the model in
// place of InputSchema, sanitized and copied, or nil when none was supplied.
func (t *TypedTool[In]) WireInputSchema() map[string]any {
	if t.config.WireInputSchema == nil {
		return nil
	}
	return SanitizeSchema(t.config.WireInputSchema)
}

// Strict reports the tool's configured `strict` flag (nil = unset).
func (t *TypedTool[In]) Strict() *bool { return t.config.Strict }

// functionAPITool builds the wire function-tool definition shared by
// TypedTool and MCP-branded tools: `strict` passes through (nil -> null,
// upstream #99) and a wire schema, when present, replaces the derived one.
func functionAPITool(name, description string, strict *bool, wire, derived map[string]any) components.ResponsesRequestToolUnion {
	params := derived
	if wire != nil {
		params = wire
	}
	fn := components.ResponsesRequestToolFunction{
		Name:       name,
		Parameters: params,
		Type:       components.ResponsesRequestTypeFunction,
	}
	if description != "" {
		fn.Description = optionalnullable.From(openrouter.String(description))
	}
	if strict != nil {
		v := *strict
		fn.Strict = optionalnullable.From(&v)
	} else {
		fn.Strict = optionalnullable.From[bool](nil)
	}
	return components.CreateResponsesRequestToolUnionFunction(fn)
}

// decodeInput decodes raw arguments into In and validates them against the
// tool schema — the same parse Execute performs before running the body.
func (t *TypedTool[In]) decodeInput(raw json.RawMessage) (In, error) {
	var input In
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return input, err
	}
	if err := ValidateAgainstSchema(raw, t.schema); err != nil {
		return input, err
	}
	return input, nil
}

// ParseToolInput decodes raw call arguments the way Execute will and returns
// them re-encoded as a JSON object, so lifecycle hooks and approval checks
// inspect the same normalized value the tool body receives (upstream #179 /
// #94). ok is false when the arguments do not decode or validate, or do not
// form an object; callers then fall back to the raw arguments.
func (t *TypedTool[In]) ParseToolInput(raw json.RawMessage) (map[string]any, bool) {
	input, err := t.decodeInput(raw)
	if err != nil {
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

// MapModelOutput applies the configured ToModelOutput mapper to a successful
// execution's output. ok is false when the tool has no mapper or the mapper
// did not return content; the caller then sends the output unchanged.
func (t *TypedTool[In]) MapModelOutput(ctx context.Context, raw json.RawMessage, output any) ([]ToolOutputContentItem, bool, error) {
	if t.config.ToModelOutput == nil {
		return nil, false, nil
	}
	input, err := t.decodeInput(raw)
	if err != nil {
		return nil, false, fmt.Errorf("toModelOutput input for %q: %w", t.config.Name, err)
	}
	res, err := t.config.ToModelOutput(ctx, ToModelOutputParams[In]{Output: output, Input: input})
	if err != nil {
		return nil, false, err
	}
	if res == nil || (res.Type != "" && res.Type != ToModelOutputTypeContent) {
		return nil, false, nil
	}
	return res.Value, true, nil
}

// ApplyNextTurnParams runs this tool's NextTurnParams functions for one
// successful call, composing into working (later tools see earlier
// changes) and recording each produced key in update.
func (t *TypedTool[In]) ApplyNextTurnParams(ctx context.Context, raw json.RawMessage, working *NextTurnParamsContext, update *NextTurnParamsUpdate) error {
	if t.config.NextTurnParams == nil {
		return nil
	}
	input, err := t.decodeInput(raw)
	if err != nil {
		return fmt.Errorf("nextTurnParams input for %q: %w", t.config.Name, err)
	}
	return t.config.NextTurnParams.apply(ctx, input, working, update)
}

// HasNextTurnParams reports whether the tool declares NextTurnParams.
func (t *TypedTool[In]) HasNextTurnParams() bool { return t.config.NextTurnParams != nil }

func (t *TypedTool[In]) Execute(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	input, err := t.decodeInput(raw)
	if err != nil {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: err, InputInvalid: true}, nil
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
		// Yields are broadcast live through execCtx.Emit and never
		// accumulated on the result (upstream 1.0.0 / #110): a long-running
		// generator no longer grows an unbounded preliminary-results slice.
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
