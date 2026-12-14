package agent

import (
	"context"
	"errors"
	"fmt"
)

// ExecuteToolLoop executes one round of tool calls outside the CallModel
// loop (it does not call the model). Unlike upstream's executeToolLoop it is
// a single-round helper; use CallModel for the full loop with hooks,
// approval, and async tools.
//
// Unknown tools yield an error result; manual tools (no execute) are
// filtered out; a HITL call that pauses is filtered out; and tools with an
// async lifecycle (background / deferred) are refused with an error before
// their body runs — a deferred body would open an external task this helper
// could never resolve (upstream tool-orchestrator).
func ExecuteToolLoop(ctx context.Context, tools []Tool, calls []ParsedToolCall, store *ToolContextStore) ([]ToolExecutionResult, error) {
	results := make([]ToolExecutionResult, 0, len(calls))
	for _, call := range calls {
		t := FindToolByName(tools, call.Name)
		if t == nil {
			results = append(results, ToolExecutionResult{
				CallID: call.CallID,
				Name:   call.Name,
				Source: ToolSourceClient,
				Error:  fmt.Errorf("tool %q not found in tool definitions", call.Name),
			})
			continue
		}
		if !IsAutoResolvableTool(t) {
			continue
		}
		source := ToolSourceClient
		if IsMcpTool(t) {
			source = ToolSourceMCP
		}
		if IsLongRunningTool(t) {
			lifecycle := ""
			if lt, ok := t.(asyncLifecycleTool); ok {
				lifecycle = string(lt.ToolLifecycle())
			}
			results = append(results, ToolExecutionResult{
				CallID: call.CallID,
				Name:   call.Name,
				Source: source,
				Error:  fmt.Errorf("tool %q uses an async lifecycle ('%s'), which ExecuteToolLoop does not support — run it through CallModel instead", call.Name, lifecycle),
			})
			continue
		}
		res, err := ExecuteTool(ctx, t, call, BuildToolExecuteContext(call, TurnContext{}, store, nil))
		if err != nil {
			return nil, err
		}
		if errors.Is(res.Error, ErrHITLPause) {
			continue
		}
		results = append(results, res)
	}
	return results, nil
}

func ToolResultsToMap(results []ToolExecutionResult) map[string]ToolExecutionResult {
	out := map[string]ToolExecutionResult{}
	for _, r := range results {
		out[r.CallID] = r
	}
	return out
}
func SummarizeToolExecutions(results []ToolExecutionResult) []string {
	out := []string{}
	for _, r := range results {
		if r.Error != nil {
			out = append(out, r.Name+": "+r.Error.Error())
		} else {
			out = append(out, r.Name)
		}
	}
	return out
}
func HasToolExecutionErrors(results []ToolExecutionResult) bool {
	for _, r := range results {
		if r.Error != nil {
			return true
		}
	}
	return false
}
func GetToolExecutionErrors(results []ToolExecutionResult) []error {
	var out []error
	for _, r := range results {
		if r.Error != nil {
			out = append(out, r.Error)
		}
	}
	return out
}
