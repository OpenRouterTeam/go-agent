package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
	"github.com/invopop/jsonschema"
)

var ErrReservedToolName = errors.New("tool name 'shared' is reserved")

// ErrReservedTaskToolName is returned by NewTool for a tool named "task":
// the name is reserved for the built-in task-interaction tool the engine
// registers alongside long-running tools (upstream #90).
var ErrReservedTaskToolName = errors.New(`tool name "task" is reserved for the built-in task-interaction tool`)

// ToModelOutputInput is what a ToolConfig.ToModelOutput mapper receives: the
// tool's execute output and the input the tool ran on (decoded through the
// tool's input type, the same value Execute received).
type ToModelOutputInput[In any] struct {
	Output any
	Input  In
}

// ToolConfig configures NewTool. Exactly one execution shape applies:
//
//   - Run: the unified tool kind (upstream `run` + `lifecycle`). Lifecycle
//     selects sync (default), background, or deferred.
//   - OnToolCalled: a HITL tool.
//   - Generate: a generator tool (yields become preliminary results).
//   - Execute: a regular tool.
//   - none / Manual: a manual (client-executed) tool.
type ToolConfig[In any] struct {
	Name         string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
	EventSchema  map[string]any
	// WireInputSchema, when set, is serialized as the tool's wire
	// `parameters` (sanitized of "~"-prefixed keys) instead of the schema
	// derived from In / InputSchema. InputSchema still validates the call
	// (upstream #118 / #146).
	WireInputSchema map[string]any
	// Strict is serialized as the function tool's `strict` flag; nil leaves
	// the provider default (`strict: null`) (upstream #99).
	Strict *bool
	// ContextSchema validates this tool's context store entry: SetContext /
	// MergeContext reject an update that does not validate (upstream #161).
	ContextSchema      map[string]any
	Execute            func(context.Context, In, ToolExecuteContext) (any, error)
	Generate           func(context.Context, In, ToolExecuteContext, func(any) error) (any, error)
	Manual             bool
	RequireApproval    bool
	Approval           ToolApprovalCheck
	OnToolCalled       func(context.Context, In, ToolExecuteContext) (any, bool, error)
	OnResponseReceived func(context.Context, any, ToolExecuteContext) (any, error)
	// ToModelOutput maps a successful output to model-facing content items.
	// It receives the parsed input (the same value Execute got) and runs on
	// every round-synchronous result path, including approval resumes
	// (upstream #155).
	ToModelOutput func(context.Context, ToModelOutputInput[In]) (ToModelOutputResult, error)
	// NextTurnParams adjusts the next request after a call to this tool
	// whose body ran and returned without error (upstream #114/#153).
	NextTurnParams NextTurnParamsFunctions[In]
	// LoopKey declares the call identity for doom-loop detection.
	LoopKey *ToolLoopKey
	// Timeout bounds one execution's wait; on expiry the model receives a
	// `{error, code: "tool_timeout"}` output and the call's context is
	// cancelled. Overrides CallModelInput.ToolTimeout (upstream #90/#178).
	Timeout time.Duration
	// MaxConcurrency caps simultaneous in-flight executions of this tool.
	MaxConcurrency int

	// Run is the unified tool body (upstream `run`). Return a value, or a
	// DeferredHandle from rc.Defer (deferred lifecycle only). rc.Log is the
	// generator-yield equivalent.
	Run func(ctx context.Context, in In, rc ToolRunContext) (any, error)
	// Lifecycle selects how a Run tool relates to the round.
	Lifecycle ToolLifecycle
	// Ack is the model-facing acknowledgement merged into a pending
	// placeholder: a string, a map[string]any, or func(In) any.
	Ack any
	// Grace (background only) holds the round this long before emitting a
	// placeholder. nil = 250ms; a zero duration always placeholders.
	Grace *time.Duration
	// PollAfterMs (deferred only) is the default poll-interval hint.
	PollAfterMs *int64
	// Check configures model-side check-ins via the universal task tool.
	Check *ToolCheckConfig
	// LogLimits overrides the per-task log ring buffer bounds.
	LogLimits *TaskLogLimits

	// agentKind marks tools built by NewAgentTool.
	agentKind bool
}

type TypedTool[In any] struct {
	config ToolConfig[In]
	schema map[string]any
}

func NewTool[In any](config ToolConfig[In]) (*TypedTool[In], error) {
	if config.Name == "shared" {
		return nil, ErrReservedToolName
	}
	if config.Name == TaskToolName {
		return nil, ErrReservedTaskToolName
	}
	if config.Name == "" {
		return nil, errors.New("tool name is required")
	}
	if config.Run == nil && config.Lifecycle != "" && config.Lifecycle != ToolLifecycleSync {
		return nil, fmt.Errorf("tool %q: lifecycle %q requires a Run function", config.Name, config.Lifecycle)
	}
	if config.Run != nil {
		switch config.Lifecycle {
		case "", ToolLifecycleSync, ToolLifecycleBackground, ToolLifecycleDeferred:
		default:
			return nil, fmt.Errorf("tool %q: unknown lifecycle %q", config.Name, config.Lifecycle)
		}
		if config.Lifecycle != "" && config.Lifecycle != ToolLifecycleSync && config.OutputSchema == nil {
			return nil, fmt.Errorf("tool %q (lifecycle: '%s') must declare an outputSchema. Long-running results are validated when they settle — possibly long after the round that started them", config.Name, config.Lifecycle)
		}
	}
	t := &TypedTool[In]{config: config}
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

// WireInputSchema returns the caller-owned wire schema, or nil.
func (t *TypedTool[In]) WireInputSchema() map[string]any { return copyMap(t.config.WireInputSchema) }

func (t *TypedTool[In]) ToolType() ToolType {
	switch {
	case t.config.Run != nil:
		return ToolTypeUnified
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

// ToolLifecycle reports the unified lifecycle ("" for non-Run tools).
func (t *TypedTool[In]) ToolLifecycle() ToolLifecycle {
	if t.config.Run == nil {
		return ""
	}
	if t.config.Lifecycle == "" {
		return ToolLifecycleSync
	}
	return t.config.Lifecycle
}

// LoopKey implements ToolWithLoopKey.
func (t *TypedTool[In]) LoopKey() *ToolLoopKey { return t.config.LoopKey }

// RequiresApproval reports whether call needs approval. A tool-level
// Approval predicate receives the call with Arguments decoded through the
// tool's input type (the value Execute would receive); when the arguments
// do not decode, the predicate cannot judge them and approval is required
// (fail closed — a PreToolUse hook may later repair the input; upstream #94).
func (t *TypedTool[In]) RequiresApproval(ctx context.Context, call ParsedToolCall, turn TurnContext) (bool, error) {
	if t.config.Approval != nil {
		if call.Arguments == nil && call.RawArgs == "" {
			// Called with an empty probe (e.g. ToolHasApprovalConfigured).
			return t.config.Approval(ctx, call, turn)
		}
		_, parsed, err := t.parseToolArgs(callArgsValue(call))
		if err != nil || parsed == nil {
			return true, nil
		}
		normalized := call
		normalized.Arguments = parsed
		normalized.RawArgs = ""
		return t.config.Approval(ctx, normalized, turn)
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
	params := t.InputSchema()
	if t.config.WireInputSchema != nil {
		params = SanitizeSchema(t.config.WireInputSchema)
	}
	return buildFunctionAPITool(t.config.Name, t.config.Description, params, t.config.Strict)
}

func buildFunctionAPITool(name, description string, params map[string]any, strict *bool) components.ResponsesRequestToolUnion {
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

// callArgsValue returns the JSON value of a call's arguments for decoding.
func callArgsValue(call ParsedToolCall) any {
	if call.Arguments != nil {
		return call.Arguments
	}
	if call.RawArgs != "" {
		var v any
		if err := json.Unmarshal([]byte(call.RawArgs), &v); err == nil {
			return v
		}
		return call.RawArgs
	}
	return nil
}

// parseToolArgs decodes args through the tool's input type and validates
// them against the input schema — the Go analog of upstream's
// `inputSchema.safeParse`. parsed is the decoded value re-encoded as a JSON
// object (nil when it is not an object), i.e. what lifecycle hooks and
// approval predicates inspect.
func (t *TypedTool[In]) parseToolArgs(args any) (typed any, parsed map[string]any, err error) {
	var raw []byte
	switch v := args.(type) {
	case nil:
		raw = []byte("{}")
	case json.RawMessage:
		raw = v
	default:
		raw, err = json.Marshal(v)
		if err != nil {
			return nil, nil, err
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	var input In
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, nil, err
	}
	if err := ValidateAgainstSchema(raw, t.schema); err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(input)
	if err != nil {
		return nil, nil, err
	}
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		parsed = m
	}
	return input, parsed, nil
}

func (t *TypedTool[In]) hasToolModelOutput() bool { return t.config.ToModelOutput != nil }

func (t *TypedTool[In]) toolModelOutput(ctx context.Context, input any, output any) ([]ToolOutputContentItem, bool, error) {
	if t.config.ToModelOutput == nil {
		return nil, false, nil
	}
	in, ok := input.(In)
	if !ok {
		typed, _, err := t.parseToolArgs(input)
		if err != nil {
			return nil, false, fmt.Errorf("toolCall.arguments for %q must decode to the tool input before toModelOutput: %w", t.config.Name, err)
		}
		in = typed.(In)
	}
	res, err := t.config.ToModelOutput(ctx, ToModelOutputInput[In]{Output: output, Input: in})
	if err != nil {
		return nil, false, err
	}
	if res.Value == nil {
		return nil, false, nil
	}
	return res.Value, true, nil
}

func (t *TypedTool[In]) hasNextTurnParams() bool { return len(t.config.NextTurnParams) > 0 }

func (t *TypedTool[In]) runNextTurnParams(ctx context.Context, args any, working *NextTurnParamsContext, result map[string]any) error {
	if len(t.config.NextTurnParams) == 0 {
		return nil
	}
	typed, _, err := t.parseToolArgs(args)
	if err != nil {
		return fmt.Errorf("tool call arguments for %s must decode to the tool input: %w", t.config.Name, err)
	}
	return processNextTurnParamsForCall(ctx, t.config.NextTurnParams, typed.(In), working, result, t.config.Name)
}

func (t *TypedTool[In]) toolTimeout() time.Duration        { return t.config.Timeout }
func (t *TypedTool[In]) toolMaxConcurrency() int           { return t.config.MaxConcurrency }
func (t *TypedTool[In]) toolContextSchema() map[string]any { return t.config.ContextSchema }
func (t *TypedTool[In]) approvalIsFunc() bool              { return t.config.Approval != nil }
func (t *TypedTool[In]) requireApprovalFlag() bool         { return t.config.RequireApproval }
func (t *TypedTool[In]) isAgentTool() bool                 { return t.config.agentKind }
func (t *TypedTool[In]) toolCheck() *ToolCheckConfig       { return t.config.Check }
func (t *TypedTool[In]) toolLogLimits() *TaskLogLimits     { return t.config.LogLimits }

// Execute runs the tool directly (outside the CallModel loop). A background
// Run tool degrades to synchronous execution; a deferred tool that defers
// returns its DeferredHandle as Output.
func (t *TypedTool[In]) Execute(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	res, inv, err := t.invoke(ctx, raw, execCtx, nil)
	if err != nil || inv == nil {
		return res, err
	}
	if inv.mode == asyncModeBackground {
		out, runErr := inv.run(ctx)
		if runErr != nil {
			return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Error: runErr}, nil
		}
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: out}, nil
	}
	return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: t.config.Name, Output: DeferredHandle{TaskID: inv.taskID, PollAfterMs: inv.pollAfterMs, ExpiresAt: inv.expiresAt, Ack: inv.ack, deferred: true}}, nil
}

// invoke is the engine-facing execution entry point. It returns either a
// ToolExecutionResult or (for background / deferred Run tools) an async
// invocation the engine turns into a placeholder.
func (t *TypedTool[In]) invoke(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext, rx *toolRunExtras) (ToolExecutionResult, *asyncInvocation, error) {
	callID := execCtx.ToolCall.CallID
	fail := func(err error, out any) (ToolExecutionResult, *asyncInvocation, error) {
		return ToolExecutionResult{CallID: callID, Name: t.config.Name, Output: out, Error: err}, nil, nil
	}
	var input In
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return fail(err, nil)
	}
	if err := ValidateAgainstSchema(raw, t.schema); err != nil {
		return fail(err, nil)
	}
	execCtx.contextSchema = t.config.ContextSchema
	if t.config.Run != nil {
		return t.invokeRun(ctx, input, execCtx, rx)
	}
	if t.config.OnToolCalled != nil {
		out, proceed, err := t.config.OnToolCalled(ctx, input, execCtx)
		if err != nil || !proceed {
			if err == nil && !proceed {
				err = ErrHITLPause
			}
			return fail(err, out)
		}
		validated, err := parseAgainstOutputSchema(out, t.config.OutputSchema)
		if err != nil {
			return fail(err, out)
		}
		return ToolExecutionResult{CallID: callID, Name: t.config.Name, Output: validated}, nil, nil
	}
	if t.config.Generate != nil {
		// Yields are broadcast live; they are no longer accumulated on the
		// result (upstream #110).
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
			return fail(err, nil)
		}
		validated, err := parseAgainstOutputSchema(out, t.config.OutputSchema)
		if err != nil {
			return fail(err, out)
		}
		return ToolExecutionResult{CallID: callID, Name: t.config.Name, Output: validated}, nil, nil
	}
	if t.config.Execute == nil {
		return fail(ErrManualTool, nil)
	}
	out, err := t.config.Execute(ctx, input, execCtx)
	if err != nil {
		return fail(err, nil)
	}
	validated, err := parseAgainstOutputSchema(out, t.config.OutputSchema)
	if err != nil {
		return fail(err, out)
	}
	return ToolExecutionResult{CallID: callID, Name: t.config.Name, Output: validated}, nil, nil
}

func (t *TypedTool[In]) invokeRun(ctx context.Context, input In, execCtx ToolExecuteContext, rx *toolRunExtras) (ToolExecutionResult, *asyncInvocation, error) {
	callID := execCtx.ToolCall.CallID
	lifecycle := t.ToolLifecycle()
	var binding *runBinding
	var client ResponseSender
	if rx != nil {
		binding = rx.binding
		client = rx.client
	}
	rc := ToolRunContext{ToolExecuteContext: execCtx, lifecycle: lifecycle, toolName: t.config.Name, binding: binding, client: client}
	rc.log = func(entry any) error {
		if _, isText := entry.(string); !isText && len(t.config.EventSchema) > 0 {
			if err := validateAny(entry, t.config.EventSchema); err != nil {
				return err
			}
		}
		if binding != nil {
			binding.log(entry)
		}
		if execCtx.Emit != nil {
			execCtx.Emit(entry)
		}
		return nil
	}
	runOnce := func(runCtx context.Context) (any, error) {
		rcCopy := rc
		out, err := t.config.Run(runCtx, input, rcCopy)
		if err != nil {
			return nil, err
		}
		if h, ok := asDeferredHandle(out); ok {
			if lifecycle != ToolLifecycleDeferred {
				return nil, fmt.Errorf("tool %q: run() returned a DeferredHandle but lifecycle is '%s'. Only lifecycle: 'deferred' tools may defer", t.config.Name, lifecycle)
			}
			return h, nil
		}
		return parseAgainstOutputSchema(out, t.config.OutputSchema)
	}
	ack := t.resolveAck(input)
	if lifecycle == ToolLifecycleBackground {
		grace := 250 * time.Millisecond
		if t.config.Grace != nil {
			grace = *t.config.Grace
		}
		return ToolExecutionResult{}, &asyncInvocation{mode: asyncModeBackground, run: runOnce, ack: ack, grace: grace}, nil
	}
	out, err := runOnce(ctx)
	if err != nil {
		return ToolExecutionResult{CallID: callID, Name: t.config.Name, Error: err}, nil, nil
	}
	if h, ok := out.(DeferredHandle); ok {
		if len(h.TaskID) == 0 || len(h.TaskID) > 256 {
			return ToolExecutionResult{CallID: callID, Name: t.config.Name, Error: fmt.Errorf("tool %q: ctx.defer() taskId must be 1-256 characters", t.config.Name)}, nil, nil
		}
		inv := &asyncInvocation{mode: asyncModeDefer, taskID: h.TaskID, expiresAt: h.ExpiresAt, pollAfterMs: h.PollAfterMs}
		if h.Ack != nil {
			inv.ack = h.Ack
		} else {
			inv.ack = ack
		}
		if inv.pollAfterMs == nil {
			inv.pollAfterMs = t.config.PollAfterMs
		}
		return ToolExecutionResult{}, inv, nil
	}
	return ToolExecutionResult{CallID: callID, Name: t.config.Name, Output: out}, nil, nil
}

func (t *TypedTool[In]) resolveAck(input In) any {
	switch a := t.config.Ack.(type) {
	case nil:
		return nil
	case func(In) any:
		return a(input)
	default:
		return a
	}
}

// fingerprint is the deterministic identity of the tool's contract (name +
// input/output schema), persisted on PendingAsyncTool so a different tool
// definition sharing the public name cannot settle another tool's task
// (upstream #180).
func (t *TypedTool[In]) fingerprint() string {
	var output any
	if t.config.Run != nil && t.config.OutputSchema != nil {
		output = map[string]any{"jsonSchema": SanitizeSchema(t.config.OutputSchema)}
	}
	fp, err := FingerprintKeyMaterial(map[string]any{
		"name":   t.config.Name,
		"input":  map[string]any{"jsonSchema": t.schema},
		"output": output,
	})
	if err != nil {
		return ""
	}
	return fp
}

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

// parseAgainstOutputSchema validates v against schema and returns the
// validated value with object properties the schema closes off
// (`additionalProperties: false`) stripped — the Go analog of upstream
// sending Zod's parsed `validation.data` rather than the raw value, so
// undeclared fields are never forwarded to the model (upstream #180).
func parseAgainstOutputSchema(v any, schema map[string]any) (any, error) {
	if len(schema) == 0 {
		return v, nil
	}
	if err := validateAny(v, schema); err != nil {
		return nil, err
	}
	if !schemaStripsUnknown(schema) {
		return v, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	return stripUndeclaredProperties(generic, schema), nil
}

func schemaStripsUnknown(schema map[string]any) bool {
	if ap, ok := schema["additionalProperties"].(bool); ok && !ap {
		return true
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for _, p := range props {
			if pm, ok := p.(map[string]any); ok && schemaStripsUnknown(pm) {
				return true
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		return schemaStripsUnknown(items)
	}
	return false
}

func stripUndeclaredProperties(v any, schema map[string]any) any {
	switch x := v.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		closed := false
		if ap, ok := schema["additionalProperties"].(bool); ok && !ap {
			closed = true
		}
		out := make(map[string]any, len(x))
		for k, child := range x {
			prop, declared := props[k].(map[string]any)
			if !declared && closed {
				continue
			}
			if declared {
				out[k] = stripUndeclaredProperties(child, prop)
			} else {
				out[k] = child
			}
		}
		return out
	case []any:
		items, _ := schema["items"].(map[string]any)
		out := make([]any, len(x))
		for i, child := range x {
			if items != nil {
				out[i] = stripUndeclaredProperties(child, items)
			} else {
				out[i] = child
			}
		}
		return out
	default:
		return v
	}
}

type ServerToolConfig struct {
	Name   string
	Config components.ResponsesRequestToolUnion
	// ID is the stable tool-set identity for this server tool (see
	// CreateToolSet). Defaults to "server:<type>" where <type> is the wire
	// `type` of Config, mirroring upstream serverTool()'s default id.
	ID string
}

type serverToolImpl struct{ config ServerToolConfig }

func NewServerTool(config ServerToolConfig) Tool {
	if config.ID == "" {
		config.ID = "server:" + serverToolWireType(config.Config)
	}
	return serverToolImpl{config: config}
}

// serverToolWireType reads the wire `type` discriminator of a server-tool
// union by marshaling it. Returns "" when it cannot be determined.
func serverToolWireType(cfg components.ResponsesRequestToolUnion) string {
	b, err := json.Marshal(cfg)
	if err != nil {
		return ""
	}
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &probe) != nil {
		return ""
	}
	return probe.Type
}

// ServerToolID returns the stable tool-set identity of a server tool.
func (s serverToolImpl) ServerToolID() string { return s.config.ID }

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
	// Inline the root struct and nested types so the wire `parameters` is a
	// flat object schema (as upstream's Zod-derived schema is) and the
	// validator sees the real field rules instead of a root `$ref`.
	reflector := jsonschema.Reflector{DoNotReference: true}
	s := reflector.Reflect(zero)
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out["type"] == nil && reflect.TypeOf(zero) != nil && reflect.TypeOf(zero).Kind() == reflect.Struct {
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

// McpToolAnnotations are the behaviour hints an MCP server may attach to a
// tool in tools/list (upstream #148). They are hints, not guarantees; an
// absent hint has the MCP default (true for DestructiveHint/OpenWorldHint),
// so compare against the default rather than `== true`.
type McpToolAnnotations struct {
	Title           *string `json:"title,omitempty"`
	ReadOnlyHint    *bool   `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool   `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool   `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool   `json:"openWorldHint,omitempty"`
}

// MarkMcpOptions are the optional overrides MarkMcp applies to the marked
// tool: a doom-loop identity, the server's annotations, and the server's own
// JSON Schema to send on the wire (upstream #74, #146, #148).
type MarkMcpOptions struct {
	LoopKey         *ToolLoopKey
	Annotations     *McpToolAnnotations
	WireInputSchema map[string]any
}

// mcpBrand wraps a Tool with the additive MCP marker (see MarkMcp/IsMcpTool).
// It forwards every Tool method to the wrapped tool unchanged except where a
// MarkMcpOptions override applies. Execute is forwarded explicitly (rather
// than inherited via embedding, which only promotes the narrow Tool
// interface) so a marked executable tool keeps executing normally.
type mcpBrand struct {
	Tool
	opts MarkMcpOptions
}

func (b mcpBrand) isMcpTool() {}

func (b mcpBrand) Execute(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	exec, ok := b.Tool.(ToolWithExecute)
	if !ok {
		return ToolExecutionResult{CallID: execCtx.ToolCall.CallID, Name: b.Tool.ToolName(), Error: ErrManualTool}, nil
	}
	return exec.Execute(ctx, raw, execCtx)
}

// LoopKey implements ToolWithLoopKey, preferring the MarkMcp override.
func (b mcpBrand) LoopKey() *ToolLoopKey {
	if b.opts.LoopKey != nil {
		return b.opts.LoopKey
	}
	if lk, ok := b.Tool.(ToolWithLoopKey); ok {
		return lk.LoopKey()
	}
	return nil
}

// Annotations returns the MCP server's tool annotations, or nil.
func (b mcpBrand) Annotations() *McpToolAnnotations { return b.opts.Annotations }

// ToolLifecycle forwards the wrapped tool's lifecycle.
func (b mcpBrand) ToolLifecycle() ToolLifecycle {
	if lt, ok := b.Tool.(asyncLifecycleTool); ok {
		return lt.ToolLifecycle()
	}
	return ""
}

func (b mcpBrand) ToAPITool() components.ResponsesRequestToolUnion {
	api := b.Tool.ToAPITool()
	if b.opts.WireInputSchema == nil || api.ResponsesRequestToolFunction == nil {
		return api
	}
	if typ, _ := b.opts.WireInputSchema["type"].(string); typ != "object" {
		// A server schema whose root is not an object keeps the derived
		// object schema (upstream #146).
		return api
	}
	fn := *api.ResponsesRequestToolFunction
	fn.Parameters = SanitizeSchema(b.opts.WireInputSchema)
	return components.CreateResponsesRequestToolUnionFunction(fn)
}

// mcpMarked is implemented only by mcpBrand; IsMcpTool structurally checks
// for it rather than requiring a cast to a concrete type.
type mcpMarked interface{ isMcpTool() }

// MarkMcp adds the additive MCP brand to an already-built client tool. The
// tool's runtime behavior is unchanged; only IsMcpTool's classification (and
// downstream Source discrimination on ToolExecutionResult/ToolStreamEvent)
// now identifies it as MCP-originated. Optional MarkMcpOptions attach a
// doom-loop identity, the server's annotations, and a verbatim wire schema.
func MarkMcp(t Tool, opts ...MarkMcpOptions) Tool {
	b := mcpBrand{Tool: t}
	if len(opts) > 0 {
		b.opts = opts[0]
	}
	return b
}

// IsMcpTool reports whether tool carries the additive MCP brand (see MarkMcp).
func IsMcpTool(t Tool) bool {
	if t == nil {
		return false
	}
	_, ok := t.(mcpMarked)
	return ok
}

// McpAnnotationsOf returns the annotations attached by MarkMcp, or nil.
func McpAnnotationsOf(t Tool) *McpToolAnnotations {
	if b, ok := t.(mcpBrand); ok {
		return b.opts.Annotations
	}
	return nil
}

// unwrapTool strips the MCP brand so optional engine interfaces implemented
// by the concrete tool can be discovered.
func unwrapTool(t Tool) Tool {
	if b, ok := t.(mcpBrand); ok {
		return unwrapTool(b.Tool)
	}
	return t
}
