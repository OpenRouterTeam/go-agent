package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Ported from upstream tests/unit/tool-orchestrator.test.ts for the parts the
// Go single-round helper shares: unknown tools error, manual tools are
// filtered, a pausing HITL call is filtered, execute failures are captured,
// MCP failures carry source mcp, async lifecycles are refused BEFORE their
// body runs, and the summary helpers.

func TestExecuteToolLoopRoundSemantics(t *testing.T) {
	ctx := context.Background()
	var ran []string
	regular := MustNewTool(ToolConfig[sampleInput]{Name: "regular", Execute: func(_ context.Context, in sampleInput, _ ToolExecuteContext) (any, error) {
		ran = append(ran, "regular")
		return map[string]any{"q": in.Query}, nil
	}})
	failing := MarkMcp(MustNewTool(ToolConfig[sampleInput]{Name: "failing", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		ran = append(ran, "failing")
		return nil, errors.New("boom")
	}}))
	manual := MustNewTool(ToolConfig[sampleInput]{Name: "manual", Manual: true})
	hitl := MustNewTool(ToolConfig[sampleInput]{Name: "hitl", OnToolCalled: func(context.Context, sampleInput, ToolExecuteContext) (any, bool, error) {
		ran = append(ran, "hitl")
		return nil, false, nil
	}})
	deferred := MustNewTool(ToolConfig[sampleInput]{Name: "deferred", Lifecycle: ToolLifecycleDeferred, OutputSchema: map[string]any{"type": "object"}, Run: func(context.Context, sampleInput, ToolRunContext) (any, error) {
		ran = append(ran, "deferred")
		return nil, nil
	}})
	calls := []ParsedToolCall{
		{CallID: "c1", Name: "regular", RawArgs: `{"query":"go"}`},
		{CallID: "c2", Name: "missing", RawArgs: `{}`},
		{CallID: "c3", Name: "manual", RawArgs: `{"query":"x"}`},
		{CallID: "c4", Name: "hitl", RawArgs: `{"query":"x"}`},
		{CallID: "c5", Name: "failing", RawArgs: `{"query":"x"}`},
		{CallID: "c6", Name: "deferred", RawArgs: `{"query":"x"}`},
	}
	results, err := ExecuteToolLoop(ctx, []Tool{regular, failing, manual, hitl, deferred}, calls, NewToolContextStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	byID := ToolResultsToMap(results)
	if len(results) != 4 {
		t.Fatalf("expected regular, missing, failing, deferred results (manual and paused HITL filtered), got %d: %+v", len(results), results)
	}
	if _, ok := byID["c3"]; ok {
		t.Fatal("manual tool calls must be filtered out")
	}
	if _, ok := byID["c4"]; ok {
		t.Fatal("a pausing HITL call must be filtered out")
	}
	if r := byID["c2"]; r.Error == nil || !strings.Contains(r.Error.Error(), "not found") {
		t.Fatalf("unknown tool should error, got %+v", r)
	}
	if r := byID["c5"]; r.Error == nil || r.Source != ToolSourceMCP {
		t.Fatalf("MCP failure should be captured with source mcp, got %+v", r)
	}
	if r := byID["c6"]; r.Error == nil || !strings.Contains(r.Error.Error(), "async lifecycle") {
		t.Fatalf("deferred tool must be refused, got %+v", r)
	}
	for _, name := range ran {
		if name == "deferred" {
			t.Fatal("an async-lifecycle body must not run in ExecuteToolLoop")
		}
	}
	if !HasToolExecutionErrors(results) || len(GetToolExecutionErrors(results)) != 3 {
		t.Fatalf("expected 3 errors, got %v", GetToolExecutionErrors(results))
	}
	summary := SummarizeToolExecutions(results)
	if len(summary) != 4 || summary[0] != "regular" {
		t.Fatalf("unexpected summary %v", summary)
	}
	if HasToolExecutionErrors(nil) || len(GetToolExecutionErrors(nil)) != 0 || len(ToolResultsToMap(nil)) != 0 {
		t.Fatal("empty inputs must report no errors")
	}
}
