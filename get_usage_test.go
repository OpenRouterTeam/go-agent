package agent

// Parity tests for upstream #97 (tests/unit/get-usage.test.ts): Usage sums
// every model call of the run, works without hooks, omits Cost when never
// reported, and reports the totals accrued so far on failure / pause.

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

type guEmpty struct{}

func guUsage(in, out, total, cached, reasoning int64, cost *float64) optionalnullable.OptionalNullable[components.Usage] {
	u := components.Usage{
		InputTokens: in, OutputTokens: out, TotalTokens: total,
		InputTokensDetails:  components.InputTokensDetails{CachedTokens: cached},
		OutputTokensDetails: components.OutputTokensDetails{ReasoningTokens: reasoning},
	}
	if cost != nil {
		c := *cost
		u.Cost = optionalnullable.From(&c)
	}
	return optionalnullable.From(&u)
}

func guF(f float64) *float64 { return &f }

func guDefaultUsage() optionalnullable.OptionalNullable[components.Usage] {
	return guUsage(100, 50, 150, 25, 10, guF(0.002))
}

func guToolCall(id, name string, usage optionalnullable.OptionalNullable[components.Usage]) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: id, Status: components.OpenAIResponsesResponseStatusCompleted, Usage: usage,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_" + id, Name: name, Arguments: `{}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func guText(id string, usage optionalnullable.OptionalNullable[components.Usage]) components.OpenResponsesResult {
	r := completedResponse("hello back")
	r.ID = id
	r.Usage = usage
	return r
}

func guEcho() Tool {
	return MustNewTool(ToolConfig[guEmpty]{Name: "echo", Execute: func(context.Context, guEmpty, ToolExecuteContext) (any, error) {
		return map[string]any{"ok": true}, nil
	}})
}

func guAssert(t *testing.T, got SessionUsageTotals, calls int, in, out, total, cached, reasoning int64, cost *float64) {
	t.Helper()
	if got.ModelCalls != calls || got.InputTokens != in || got.OutputTokens != out || got.TotalTokens != total ||
		got.CachedTokens != cached || got.ReasoningTokens != reasoning {
		t.Fatalf("usage = %+v (calls %d), want calls=%d in=%d out=%d total=%d cached=%d reasoning=%d",
			got.ModelCallUsage, got.ModelCalls, calls, in, out, total, cached, reasoning)
	}
	switch {
	case cost == nil && got.Cost != nil:
		t.Fatalf("cost = %v, want nil", *got.Cost)
	case cost != nil && got.Cost == nil:
		t.Fatalf("cost = nil, want %v", *cost)
	case cost != nil && math.Abs(*got.Cost-*cost) > 1e-12:
		t.Fatalf("cost = %v, want %v", *got.Cost, *cost)
	}
}

func TestUsageSumsAcrossToolLoop(t *testing.T) {
	ctx := context.Background()
	sender := ncSender(guToolCall("r1", "echo", guDefaultUsage()), guText("r2", guUsage(200, 100, 300, 25, 10, guF(0.003))))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(ctx)
	if err != nil {
		t.Fatal(err)
	}
	guAssert(t, result.Usage(ctx), 2, 300, 150, 450, 50, 20, guF(0.005))
	if u, ok := resp.Usage.GetOrZero(); !ok || u.TotalTokens != 300 {
		t.Fatalf("final response alone should report only round 2: %+v", u)
	}
}

func TestUsageWaitsForRunWithoutPriorAwait(t *testing.T) {
	ctx := context.Background()
	sender := ncSender(guToolCall("r1", "echo", guDefaultUsage()), guText("r2", guDefaultUsage()))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}})
	if err != nil {
		t.Fatal(err)
	}
	u := result.Usage(ctx)
	if u.ModelCalls != 2 || u.TotalTokens != 300 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestUsageCountsInitialToolRoundAndForcedFinal(t *testing.T) {
	ctx := context.Background()
	sender := ncSender(
		guToolCall("r1", "echo", guUsage(10, 1, 11, 0, 0, nil)),
		guToolCall("r2", "echo", guUsage(20, 2, 22, 0, 0, nil)),
		guText("r3", guUsage(40, 4, 44, 0, 0, guF(0.5))),
	)
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()},
		StopWhen: []StopCondition{StepCountIs(1)}, AllowFinalResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 3 {
		t.Fatalf("requests = %d, want initial + tool round + final", sender.calls)
	}
	guAssert(t, result.Usage(ctx), 3, 70, 7, 77, 0, 0, guF(0.5))
}

func TestUsageWithoutHooks(t *testing.T) {
	ctx := context.Background()
	result, err := CallModel(ctx, ncSender(guText("r1", guDefaultUsage())), CallModelInput{Model: "openai/test", Input: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	guAssert(t, result.Usage(ctx), 1, 100, 50, 150, 25, 10, guF(0.002))
}

func TestUsageAfterDrainingItemsStream(t *testing.T) {
	ctx := context.Background()
	sender := ncSender(guToolCall("r1", "echo", guDefaultUsage()), guText("r2", guUsage(200, 100, 300, 25, 10, guF(0.003))))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}})
	if err != nil {
		t.Fatal(err)
	}
	ch, wait := result.ItemsStream(ctx)
	for range ch {
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	guAssert(t, result.Usage(ctx), 2, 300, 150, 450, 50, 20, guF(0.005))
}

func TestUsageAgreesWithSessionEndPayload(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var ends []SessionEndPayload
	hooks := InlineHookConfig{SessionEnd: []HookEntry[SessionEndPayload, EmptyHookResult]{{
		Handler: func(p SessionEndPayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
			mu.Lock()
			ends = append(ends, p)
			mu.Unlock()
			return VoidResult[EmptyHookResult](), nil
		},
	}}}
	sender := ncSender(guToolCall("r1", "echo", guDefaultUsage()), guText("r2", guDefaultUsage()))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	usage := result.Usage(ctx)
	mu.Lock()
	defer mu.Unlock()
	if len(ends) != 1 || ends[0].TotalUsage == nil {
		t.Fatalf("SessionEnd payloads = %+v", ends)
	}
	end := *ends[0].TotalUsage
	if end.ModelCalls != usage.ModelCalls || end.TotalTokens != usage.TotalTokens || end.InputTokens != usage.InputTokens ||
		end.OutputTokens != usage.OutputTokens || (end.Cost == nil) != (usage.Cost == nil) || (end.Cost != nil && *end.Cost != *usage.Cost) {
		t.Fatalf("SessionEnd totals %+v != Usage %+v", end, usage)
	}
}

func TestUsageCountsUsagelessResponsesAndOmitsCost(t *testing.T) {
	ctx := context.Background()
	result, err := CallModel(ctx, ncSender(guText("r1", optionalnullable.OptionalNullable[components.Usage]{})), CallModelInput{Model: "openai/test", Input: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	guAssert(t, result.Usage(ctx), 1, 0, 0, 0, 0, 0, nil)
}

func TestUsageCostNilWhenNeverReported(t *testing.T) {
	ctx := context.Background()
	sender := ncSender(guToolCall("r1", "echo", guUsage(1, 1, 2, 0, 0, nil)), guText("r2", guUsage(1, 1, 2, 0, 0, nil)))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	guAssert(t, result.Usage(ctx), 2, 2, 2, 4, 0, 0, nil)
}

func TestUsageFailedRunReportsTotalsSoFar(t *testing.T) {
	ctx := context.Background()
	t.Run("no call completed", func(t *testing.T) {
		sender := &rcSender{fn: func(context.Context, int) (*operations.CreateResponsesResponse, error) {
			return nil, errors.New("api down")
		}}
		result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := result.Text(ctx); err == nil || err.Error() != "api down" {
			t.Fatalf("err = %v, want api down", err)
		}
		guAssert(t, result.Usage(ctx), 0, 0, 0, 0, 0, 0, nil)
	})
	t.Run("failure after a tool round", func(t *testing.T) {
		sender := &rcSender{fn: func(_ context.Context, n int) (*operations.CreateResponsesResponse, error) {
			if n == 1 {
				return rcResult(guToolCall("r1", "echo", guDefaultUsage())), nil
			}
			return nil, errors.New("api down")
		}}
		result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{guEcho()}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := result.Text(ctx); err == nil {
			t.Fatal("expected the run to fail")
		}
		guAssert(t, result.Usage(ctx), 1, 100, 50, 150, 25, 10, guF(0.002))
	})
}

func TestUsageScopedPerResultAcrossApprovalPause(t *testing.T) {
	ctx := context.Background()
	risky := MustNewTool(ToolConfig[guEmpty]{Name: "risky", RequireApproval: true, Execute: func(context.Context, guEmpty, ToolExecuteContext) (any, error) {
		return "done", nil
	}})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	firstSender := ncSender(guToolCall("r1", "risky", guDefaultUsage()), guText("should-not-be-consumed", guDefaultUsage()))
	first, err := CallModel(ctx, firstSender, CallModelInput{Model: "openai/test", Input: "do the risky thing", Tools: []Tool{risky}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PendingToolCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval || firstSender.calls != 1 {
		t.Fatalf("status=%s calls=%d", accessor.state.Status, firstSender.calls)
	}
	u1 := first.Usage(ctx)
	guAssert(t, u1, 1, 100, 50, 150, 25, 10, guF(0.002))
	guAssert(t, first.Usage(ctx), 1, 100, 50, 150, 25, 10, guF(0.002))
	if firstSender.calls != 1 {
		t.Fatalf("reading usage drove %d requests", firstSender.calls)
	}

	resumed, err := CallModel(ctx, ncSender(guText("r2", guUsage(200, 100, 300, 25, 10, guF(0.003)))), CallModelInput{
		Model: "openai/test", Tools: []Tool{risky}, StateAccessor: accessor, ApproveToolCalls: []string{"call_r1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Text(ctx); err != nil {
		t.Fatal(err)
	}
	guAssert(t, resumed.Usage(ctx), 1, 200, 100, 300, 25, 10, guF(0.003))
	guAssert(t, first.Usage(ctx), 1, 100, 50, 150, 25, 10, guF(0.002))
}
