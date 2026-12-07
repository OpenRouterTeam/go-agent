package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

var ErrManualTool = errors.New("manual tool is not executable")
var ErrHITLPause = errors.New("hitl tool paused awaiting human response")

type ToolExecuteContext struct {
	ToolCall ParsedToolCall
	Turn     TurnContext
	Context  map[string]any
	Shared   map[string]any
	Store    *ToolContextStore
	Emit     func(any)
}

func ConvertToolToAPI(t Tool) components.ResponsesRequestToolUnion { return t.ToAPITool() }

// ErrDuplicateToolName is wrapped by the error CallModel returns when two
// client tools in CallModelInput.Tools share a name.
var ErrDuplicateToolName = errors.New("duplicate tool name")

// FindDuplicateClientToolName returns the first client tool name that appears
// more than once in tools, or "" when every name is unique. Server tools have
// no client name and are skipped (upstream findDuplicateClientToolName).
func FindDuplicateClientToolName(tools []Tool) string {
	seen := map[string]bool{}
	for _, t := range tools {
		if t == nil || IsServerTool(t) {
			continue
		}
		name := t.ToolName()
		if seen[name] {
			return name
		}
		seen[name] = true
	}
	return ""
}

// AssertUniqueClientToolNames returns an error when two client tools share a
// name. Calls are dispatched by name, so a duplicate would let whichever tool
// is listed first receive arguments the model (or an approver) meant for the
// other (upstream assertUniqueClientToolNames, #162).
func AssertUniqueClientToolNames(tools []Tool) error {
	if name := FindDuplicateClientToolName(tools); name != "" {
		return fmt.Errorf("%w %q: every tool passed to CallModel must have a unique name; rename one, or use a name prefix when combining MCP tools with local tools", ErrDuplicateToolName, name)
	}
	return nil
}

func ParseToolArguments(raw string) (json.RawMessage, any, error) {
	if strings.TrimSpace(raw) == "" {
		raw = "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return json.RawMessage(raw), raw, err
	}
	return json.RawMessage(raw), v, nil
}

// toolInputParser is implemented by tools that can decode call arguments the
// same way their Execute does (TypedTool, and MarkMcp's wrapper around one).
type toolInputParser interface {
	parseToolInput(json.RawMessage) (map[string]any, bool)
}

// modelOutputMapper is implemented by tools that declare ToModelOutput.
type modelOutputMapper interface {
	mapModelOutput(ctx context.Context, call ParsedToolCall, output any) ([]ToolOutputContentItem, bool, error)
}

// toolOutputContent reports whether v is a non-empty list of tool-output
// content blocks (input_text / input_image / input_file), which is sent to
// the model as a content array rather than JSON-encoded (upstream
// isContentArray). Typed content items and their decoded-JSON form (e.g.
// after a state round trip) are both recognized.
func toolOutputContent(v any) ([]ToolOutputContentItem, bool) {
	switch x := v.(type) {
	case []ToolOutputContentItem:
		return x, len(x) > 0
	case []any:
		if len(x) == 0 {
			return nil, false
		}
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			switch m["type"] {
			case "input_text", "input_image", "input_file":
			default:
				return nil, false
			}
		}
		b, err := json.Marshal(x)
		if err != nil {
			return nil, false
		}
		var items []ToolOutputContentItem
		if err := json.Unmarshal(b, &items); err != nil {
			return nil, false
		}
		return items, true
	}
	return nil, false
}

// approvalPredicateTool is implemented by tools whose approval decision is a
// function of the call's input rather than a static flag.
type approvalPredicateTool interface {
	hasApprovalPredicate() bool
}

// callRawArgs returns the wire JSON for a call's arguments: RawArgs when the
// call still carries the model's original payload, otherwise the marshaled
// Arguments (e.g. after a PreToolUse mutation), defaulting to `{}`.
func callRawArgs(call ParsedToolCall) (json.RawMessage, error) {
	if call.RawArgs != "" {
		return json.RawMessage(call.RawArgs), nil
	}
	if call.Arguments != nil {
		b, err := json.Marshal(call.Arguments)
		if err != nil {
			return nil, fmt.Errorf("marshal tool arguments for %s: %w", call.Name, err)
		}
		return b, nil
	}
	return json.RawMessage("{}"), nil
}

// decodeObjectArgs decodes raw as a JSON object (null/empty means `{}`).
func decodeObjectArgs(raw json.RawMessage) (map[string]any, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, true
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

// parseCallInput runs a call's arguments through the tool's input decoding
// and schema validation, returning the parsed JSON object the tool body would
// receive. ok is false when the arguments do not parse or validate. Tools
// without their own decoder fall back to a plain JSON-object decode.
func parseCallInput(t Tool, call ParsedToolCall) (map[string]any, bool) {
	raw, err := callRawArgs(call)
	if err != nil {
		return nil, false
	}
	if p, ok := t.(toolInputParser); ok {
		return p.parseToolInput(raw)
	}
	return decodeObjectArgs(raw)
}

func ExecuteTool(ctx context.Context, t Tool, call ParsedToolCall, execCtx ToolExecuteContext) (ToolExecutionResult, error) {
	source := ToolSourceClient
	if IsMcpTool(t) {
		source = ToolSourceMCP
	}
	exec, ok := t.(ToolWithExecute)
	if !ok {
		return ToolExecutionResult{CallID: call.CallID, Name: call.Name, Source: source, Error: ErrManualTool}, nil
	}
	raw, err := callRawArgs(call)
	if err != nil {
		return ToolExecutionResult{}, err
	}
	execCtx.ToolCall = call
	result, err := exec.Execute(ctx, raw, execCtx)
	if err != nil {
		return result, err
	}
	result.Source = source
	return result, nil
}

func SanitizeSchema(schema map[string]any) map[string]any {
	out := copyMap(schema)
	stripTildeKeys(out)
	return out
}

func stripTildeKeys(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if strings.HasPrefix(k, "~") {
				delete(x, k)
				continue
			}
			stripTildeKeys(child)
		}
	case []any:
		for _, child := range x {
			stripTildeKeys(child)
		}
	}
}

func ValidateAgainstSchema(raw json.RawMessage, schema map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	return validateValue(value, schema, "$", true)
}

func validateValue(value any, schema map[string]any, path string, requireRequired bool) error {
	if schema == nil {
		return nil
	}
	if typ, _ := schema["type"].(string); typ != "" {
		switch typ {
		case "object":
			m, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: expected object", path)
			}
			if requireRequired {
				if req, ok := schema["required"].([]any); ok {
					for _, r := range req {
						key, _ := r.(string)
						if _, exists := m[key]; key != "" && !exists {
							return fmt.Errorf("%s.%s: required", path, key)
						}
					}
				}
			}
			props, _ := schema["properties"].(map[string]any)
			for k, prop := range props {
				if child, exists := m[k]; exists {
					if propMap, ok := prop.(map[string]any); ok {
						if err := validateValue(child, propMap, path+"."+k, true); err != nil {
							return err
						}
					}
				}
			}
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s: expected string", path)
			}
		case "number":
			if _, ok := value.(float64); !ok {
				return fmt.Errorf("%s: expected number", path)
			}
		case "integer":
			f, ok := value.(float64)
			if !ok || f != float64(int64(f)) {
				return fmt.Errorf("%s: expected integer", path)
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s: expected boolean", path)
			}
		case "array":
			arr, ok := value.([]any)
			if !ok {
				return fmt.Errorf("%s: expected array", path)
			}
			if itemSchema, ok := schema["items"].(map[string]any); ok {
				for i, child := range arr {
					if err := validateValue(child, itemSchema, fmt.Sprintf("%s[%d]", path, i), true); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func FormatToolOutput(result ToolExecutionResult) components.FunctionCallOutputItem {
	out, err := FormatToolOutputWithError(result)
	if err != nil {
		return components.FunctionCallOutputItem{CallID: result.CallID, Output: components.CreateFunctionCallOutputItemOutputUnion2Str(fmt.Sprintf(`{"error":%q}`, err.Error())), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}
	}
	return out
}

func FormatToolOutputWithError(result ToolExecutionResult) (components.FunctionCallOutputItem, error) {
	output := result.Output
	if result.Error != nil {
		output = map[string]any{"error": result.Error.Error()}
	} else if content, ok := toolOutputContent(output); ok {
		return components.FunctionCallOutputItem{CallID: result.CallID, Output: components.CreateFunctionCallOutputItemOutputUnion2ArrayOfFunctionCallOutputItemOutputUnion1(content), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}, nil
	}
	var s string
	if str, ok := output.(string); ok {
		s = str
	} else {
		b, err := json.Marshal(output)
		if err != nil {
			return components.FunctionCallOutputItem{}, fmt.Errorf("marshal tool output for %s: %w", result.CallID, err)
		}
		s = string(b)
	}
	return components.FunctionCallOutputItem{CallID: result.CallID, Output: components.CreateFunctionCallOutputItemOutputUnion2Str(s), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}, nil
}
