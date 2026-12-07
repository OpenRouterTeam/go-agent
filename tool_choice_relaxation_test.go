package agent

// Ports of tests/unit/tool-choice-relaxation.test.ts (#100) and
// tests/unit/get-usage.test.ts (#97).

import (
	"context"
	"errors"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

func requiredChoice() *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceRequired(components.OpenAIResponsesToolChoiceRequiredRequired)
	return &c
}

func autoChoice() *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(components.OpenAIResponsesToolChoiceAutoAuto)
	return &c
}

func functionChoice(name string) *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceFunction(components.OpenAIResponsesToolChoiceFunction{Name: name, Type: components.OpenAIResponsesToolChoiceTypeFunctionFunction})
	return &c
}

func allowedRequiredChoice(names ...string) *components.OpenAIResponsesToolChoiceUnion {
	tools := make([]map[string]any, 0, len(names))
	for _, n := range names {
		tools = append(tools, map[string]any{"type": "function", "name": n})
	}
	c := components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(components.ToolChoiceAllowed{Mode: components.CreateModeModeRequired(components.ModeRequiredRequired), Tools: tools, Type: components.ToolChoiceAllowedTypeAllowedTools})
	return &c
}

func isAuto(c *components.OpenAIResponsesToolChoiceUnion) bool {
	return c != nil && c.OpenAIResponsesToolChoiceAuto != nil
}

func TestForcedToolChoiceRelaxesAfterToolRound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		choice *components.OpenAIResponsesToolChoiceUnion
		check  func(*testing.T, *components.OpenAIResponsesToolChoiceUnion)
	}{
		{"required", requiredChoice(), func(t *testing.T, c *components.OpenAIResponsesToolChoiceUnion) {
			if !isAuto(c) {
				t.Fatalf("required should relax to auto, got %#v", c)
			}
		}},
		{"specific tool", functionChoice("search"), func(t *testing.T, c *components.OpenAIResponsesToolChoiceUnion) {
			if !isAuto(c) {
				t.Fatalf("a forced specific tool should relax to auto, got %#v", c)
			}
		}},
		{"allowed_tools required", allowedRequiredChoice("search"), func(t *testing.T, c *components.OpenAIResponsesToolChoiceUnion) {
			if c == nil || c.ToolChoiceAllowed == nil || c.ToolChoiceAllowed.Mode.ModeAuto == nil || len(c.ToolChoiceAllowed.Tools) != 1 || c.ToolChoiceAllowed.Tools[0]["name"] != "search" {
				t.Fatalf("allowed_tools mode:required should keep its tool set with mode auto, got %#v", c)
			}
		}},
		{"auto stays auto", autoChoice(), func(t *testing.T, c *components.OpenAIResponsesToolChoiceUnion) {
			if !isAuto(c) {
				t.Fatalf("auto must be unchanged, got %#v", c)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := senderOf(
				toolCallResp("r1", fc("c1", "search", `{"query":"a"}`)),
				toolCallResp("r2", fc("c2", "search", `{"query":"b"}`)),
				textResp("r3", "done"),
			)
			req := components.ResponsesRequest{ToolChoice: tc.choice}
			result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{searchTool(t)}, Request: req, MaxTurns: 5})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := result.Text(context.Background()); err != nil {
				t.Fatal(err)
			}
			if sender.calls != 3 {
				t.Fatalf("expected 3 requests, got %d", sender.calls)
			}
			first := sender.requests[0].ToolChoice
			if first == nil || (tc.name != "auto stays auto" && isAuto(first)) {
				t.Fatalf("the first request must carry the caller's choice, got %#v", first)
			}
			// Stays relaxed across every later follow-up turn.
			tc.check(t, sender.requests[1].ToolChoice)
			tc.check(t, sender.requests[2].ToolChoice)
			state, _ := result.State(context.Background())
			if state.ConsumedForcedToolChoiceKey != "" {
				t.Fatalf("a completed run must clear the consumed choice, got %q", state.ConsumedForcedToolChoiceKey)
			}
		})
	}
}

func TestForcedFinalTurnStillUsesToolChoiceNone(t *testing.T) {
	sender := senderOf(toolCallResp("r1", fc("c1", "search", `{"query":"a"}`)), textResp("r2", "final"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{searchTool(t)}, Request: components.ResponsesRequest{ToolChoice: requiredChoice()}, StopWhen: []StopCondition{StepCountIs(1)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := sender.requests[1].ToolChoice; c == nil || c.OpenAIResponsesToolChoiceNone == nil {
		t.Fatalf("the budget-exhausted final turn must still force none, got %#v", c)
	}
}

func TestForcedToolChoiceSatisfactionPersistsAcrossApprovalResume(t *testing.T) {
	var ran counter
	danger := dangerTool(&ran)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	req := components.ResponsesRequest{ToolChoice: requiredChoice()}
	paused, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("call_1", "danger", `{"query":"a"}`))), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{danger}, Request: req, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := paused.State(context.Background()); err != nil {
		t.Fatal(err)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval || accessor.state.ConsumedForcedToolChoiceKey == "" {
		t.Fatalf("the consumed forced choice must persist with the pause: status=%s key=%q", accessor.state.Status, accessor.state.ConsumedForcedToolChoiceKey)
	}
	resumeSender := senderOf(textResp("r2", "done"))
	resumed, err := CallModel(context.Background(), resumeSender, CallModelInput{Model: "openai/test", Tools: []Tool{danger}, Request: req, StateAccessor: accessor, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !isAuto(resumeSender.requests[0].ToolChoice) {
		t.Fatalf("the first request after the resume must be relaxed, got %#v", resumeSender.requests[0].ToolChoice)
	}
	if accessor.state.Status != ConversationStatusComplete || accessor.state.ConsumedForcedToolChoiceKey != "" {
		t.Fatalf("completion resets the consumed choice: status=%s key=%q", accessor.state.Status, accessor.state.ConsumedForcedToolChoiceKey)
	}
}

func TestForcedToolChoiceIsNotConsumedWithoutAToolCall(t *testing.T) {
	sender := senderOf(textResp("r1", "no tools today"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{searchTool(t)}, Request: components.ResponsesRequest{ToolChoice: requiredChoice()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := sender.requests[0].ToolChoice; c == nil || c.OpenAIResponsesToolChoiceRequired == nil {
		t.Fatalf("the initial request keeps the forced choice, got %#v", c)
	}
}

// --- #97: ModelResult.Usage ----------------------------------------------

type errSender struct{ err error }

func (e errSender) SendResponse(context.Context, components.ResponsesRequest, *components.MetadataLevel, ...operations.Option) (*operations.CreateResponsesResponse, error) {
	return nil, e.err
}

func withUsage(resp components.OpenResponsesResult, input, output int64, cost *float64) components.OpenResponsesResult {
	usage := components.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}
	if cost != nil {
		usage.Cost = optionalnullable.From(cost)
	}
	resp.Usage = optionalnullable.From(&usage)
	return resp
}

func TestUsageSumsEveryRoundWithoutHooks(t *testing.T) {
	c1, c2 := 0.25, 0.5
	sender := senderOf(
		withUsage(toolCallResp("r1", fc("c1", "search", `{"query":"a"}`)), 10, 5, &c1),
		withUsage(textResp("r2", "done"), 3, 2, &c2),
	)
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{searchTool(t)}})
	if err != nil {
		t.Fatal(err)
	}
	// Called without awaiting Text first: Usage waits for the run.
	usage := result.Usage(context.Background())
	if usage.ModelCalls != 2 || usage.InputTokens != 13 || usage.OutputTokens != 7 || usage.TotalTokens != 20 {
		t.Fatalf("usage = %#v", usage)
	}
	if usage.Cost == nil || *usage.Cost != 0.75 {
		t.Fatalf("cost = %v", usage.Cost)
	}
	resp, _ := result.Response(context.Background())
	if u := usagePtr(resp); u == nil || u.TotalTokens != 5 {
		t.Fatalf("Response still reports only the final round's usage, got %#v", u)
	}
}

func TestUsageCountsUsagelessResponsesAndOmitsCost(t *testing.T) {
	result, err := CallModel(context.Background(), senderOf(textResp("r1", "hi")), CallModelInput{Model: "openai/test", Input: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	usage := result.Usage(context.Background())
	if usage.ModelCalls != 1 || usage.TotalTokens != 0 || usage.Cost != nil {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestUsageReturnsZeroedTotalsWhenTheRunFails(t *testing.T) {
	result, err := CallModel(context.Background(), errSender{err: errors.New("api down")}, CallModelInput{Model: "openai/test", Input: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err == nil {
		t.Fatal("expected the run to fail")
	}
	usage := result.Usage(context.Background())
	if usage.ModelCalls != 0 || usage.TotalTokens != 0 || usage.Cost != nil {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestUsageAgreesWithSessionEndTotals(t *testing.T) {
	sender := senderOf(
		withUsage(toolCallResp("r1", fc("c1", "search", `{"query":"a"}`)), 10, 5, nil),
		withUsage(textResp("r2", "done"), 3, 2, nil),
	)
	manager := NewHooksManager()
	var fromHook *SessionUsageTotals
	var mu counter
	manager.OnSessionEnd(HookEntry[SessionEndPayload, EmptyHookResult]{Handler: func(p SessionEndPayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		mu.mu.Lock()
		fromHook = p.TotalUsage
		mu.mu.Unlock()
		return VoidResult[EmptyHookResult](), nil
	}})
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{searchTool(t)}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	usage := result.Usage(context.Background())
	mu.mu.Lock()
	defer mu.mu.Unlock()
	if fromHook == nil || *fromHook != usage {
		t.Fatalf("SessionEnd totals %#v disagree with Usage %#v", fromHook, usage)
	}
}

func TestUsageReportsOnlyCallsBeforeAnApprovalPause(t *testing.T) {
	var ran counter
	result, err := CallModel(context.Background(), senderOf(withUsage(toolCallResp("r1", fc("call_1", "danger", `{"query":"a"}`)), 4, 1, nil)), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{dangerTool(&ran)}})
	if err != nil {
		t.Fatal(err)
	}
	first := result.Usage(context.Background())
	second := result.Usage(context.Background())
	if first.ModelCalls != 1 || first.TotalTokens != 5 || first != second {
		t.Fatalf("paused usage = %#v then %#v", first, second)
	}
}

func TestForcedToolChoiceRelaxesFirstRequestAfterClientToolResume(t *testing.T) {
	manual := MustNewTool(ToolConfig[sampleInput]{Name: "client_side", Manual: true})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	req := components.ResponsesRequest{ToolChoice: requiredChoice()}
	paused, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("call_m", "client_side", `{"query":"a"}`))), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{manual}, Request: req, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := paused.State(context.Background()); err != nil {
		t.Fatal(err)
	}
	if accessor.state.Status != ConversationStatusAwaitingClientTools || accessor.state.ConsumedForcedToolChoiceKey == "" {
		t.Fatalf("status=%s key=%q", accessor.state.Status, accessor.state.ConsumedForcedToolChoiceKey)
	}
	output := components.CreateInputsUnion1FunctionCallOutputItem(components.FunctionCallOutputItem{CallID: "call_m", Output: components.CreateFunctionCallOutputItemOutputUnion2Str(`"done"`), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput})
	resumeSender := senderOf(textResp("r2", "thanks"))
	resumed, err := CallModel(context.Background(), resumeSender, CallModelInput{Model: "openai/test", Input: []components.InputsUnion1{output}, Tools: []Tool{manual}, Request: req, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !isAuto(resumeSender.requests[0].ToolChoice) {
		t.Fatalf("the first request after a client-tool resume must be relaxed, got %#v", resumeSender.requests[0].ToolChoice)
	}
}

func TestClientToolsResumeClearsStalePendingCalls(t *testing.T) {
	manual := MustNewTool(ToolConfig[sampleInput]{Name: "client_side", Manual: true})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	paused, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("call_m", "client_side", `{"query":"a"}`))), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{manual}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if pending, _ := paused.PendingToolCalls(context.Background()); len(pending) != 1 {
		t.Fatalf("expected one pending client call, got %#v", pending)
	}
	output := components.CreateInputsUnion1FunctionCallOutputItem(components.FunctionCallOutputItem{CallID: "call_m", Output: components.CreateFunctionCallOutputItemOutputUnion2Str(`"done"`), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput})
	resumed, err := CallModel(context.Background(), senderOf(textResp("r2", "thanks")), CallModelInput{Model: "openai/test", Input: []components.InputsUnion1{output}, Tools: []Tool{manual}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := resumed.PendingToolCalls(context.Background())
	if err != nil || len(pending) != 0 || accessor.state.Status != ConversationStatusComplete || len(accessor.state.PendingToolCalls) != 0 {
		t.Fatalf("a completed client-tools resume must clear the stale pending calls: %#v status=%s", pending, accessor.state.Status)
	}
}
