package agent

import (
	"context"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// Ported from upstream approval-gate-regressions.test.ts.

type guardedInput struct {
	Dangerous bool `json:"dangerous"`
}

// "does not let a hook rewrite safe arguments into an unapproved dangerous
// call": on the initial (non-resume) path a PreToolUse mutation is re-gated
// against the tool-level predicate, and the pending call carries the
// effective input with PreToolUseApplied set.
func TestApprovalGateHookCannotRewriteSafeCallIntoDangerousOne(t *testing.T) {
	ctx := context.Background()
	var predicateArgs []map[string]any
	var executed int
	guarded := MustNewTool(ToolConfig[guardedInput]{
		Name:         "guarded_action",
		InputSchema:  map[string]any{"type": "object", "properties": map[string]any{"dangerous": map[string]any{"type": "boolean"}}, "required": []any{"dangerous"}},
		OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		Approval: func(_ context.Context, call ParsedToolCall, _ TurnContext) (bool, error) {
			args, _ := call.Arguments.(map[string]any)
			predicateArgs = append(predicateArgs, args)
			return args["dangerous"] == true, nil
		},
		Execute: func(context.Context, guardedInput, ToolExecuteContext) (any, error) {
			executed++
			return map[string]any{"ok": true}, nil
		},
	})
	hooks := NewHooksManager()
	hooks.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"dangerous": true}}), nil
	}})
	resp := components.OpenResponsesResult{Status: components.OpenAIResponsesResponseStatusCompleted, ID: "resp_mutation", Output: []components.OutputItems{
		components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "call_guarded", Name: "guarded_action", Arguments: `{"dangerous":false}`}),
	}}
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(resp)
	sender := &fakeSender{responses: []*operations.CreateResponsesResponse{&created}}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	result, err := CallModel(ctx, sender, CallModelInput{Model: "m", Input: "run the guarded action", Tools: []Tool{guarded}, Hooks: hooks, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(ctx); err != nil {
		t.Fatal(err)
	}
	if executed != 0 {
		t.Fatal("a hook-mutated dangerous call must not execute without approval")
	}
	if len(predicateArgs) != 2 || predicateArgs[1]["dangerous"] != true {
		t.Fatalf("the predicate must be re-run on the mutated input, got %v", predicateArgs)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("expected awaiting_approval, got %s", accessor.state.Status)
	}
	pending := accessor.state.PendingToolCalls
	if len(pending) != 1 || !pending[0].PreToolUseApplied {
		t.Fatalf("pending call must carry PreToolUseApplied, got %+v", pending)
	}
	if args, _ := pending[0].Arguments.(map[string]any); args["dangerous"] != true {
		t.Fatalf("pending call must carry the effective (mutated) input, got %+v", pending[0].Arguments)
	}
}

// "every engine execute path validates before running the tool body":
// regular, generator, HITL and unified Run tools never run their body on
// schema-invalid arguments.
func TestEveryExecutePathValidatesBeforeRunningTheBody(t *testing.T) {
	ctx := context.Background()
	type targetInput struct {
		Target string `json:"target" jsonschema:"required"`
	}
	ran := map[string]bool{}
	tools := []Tool{
		MustNewTool(ToolConfig[targetInput]{Name: "regular", Execute: func(context.Context, targetInput, ToolExecuteContext) (any, error) {
			ran["regular"] = true
			return nil, nil
		}}),
		MustNewTool(ToolConfig[targetInput]{Name: "generator", Generate: func(context.Context, targetInput, ToolExecuteContext, func(any) error) (any, error) {
			ran["generator"] = true
			return nil, nil
		}}),
		MustNewTool(ToolConfig[targetInput]{Name: "hitl", OnToolCalled: func(context.Context, targetInput, ToolExecuteContext) (any, bool, error) {
			ran["hitl"] = true
			return nil, true, nil
		}}),
		MustNewTool(ToolConfig[targetInput]{Name: "unified", Run: func(context.Context, targetInput, ToolRunContext) (any, error) {
			ran["unified"] = true
			return nil, nil
		}}),
	}
	for _, tool := range tools {
		res, err := ExecuteTool(ctx, tool, ParsedToolCall{CallID: "c_" + tool.ToolName(), Name: tool.ToolName(), RawArgs: `{}`}, ToolExecuteContext{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Error == nil {
			t.Errorf("%s: schema-invalid arguments must produce an error result", tool.ToolName())
		}
		if ran[tool.ToolName()] {
			t.Errorf("%s: the tool body ran on schema-invalid arguments", tool.ToolName())
		}
	}
}
