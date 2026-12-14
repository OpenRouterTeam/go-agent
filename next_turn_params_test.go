package agent

// Parity tests for NextTurnParams (upstream #114 / #153;
// tests/unit/next-turn-params.test.ts, tests/unit/next-turn-tool-choice-
// loop.test.ts, src/lib/next-turn-params.test.ts).

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

type ntpSearchInput struct {
	Pattern string `json:"pattern" jsonschema:"required"`
}

type ntpEmptyInput struct{}

func ntpSearchCallResponse(args string) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: "resp_tool", Model: "openai/test", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_1", Name: "tool_search", Arguments: args, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func ntpGetWeather() Tool {
	return MustNewTool(ToolConfig[ntpEmptyInput]{Name: "get_weather", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) {
		return map[string]any{"ok": true}, nil
	}})
}

func ntpToolNames(req components.ResponsesRequest) []string {
	var names []string
	for _, tl := range req.Tools {
		if tl.ResponsesRequestToolFunction != nil {
			names = append(names, tl.ResponsesRequestToolFunction.Name)
		}
	}
	return names
}

// ntpRun drives a two-turn loop: tool_search is called, then a text answer.
func ntpRun(t *testing.T, search Tool, args string, mutate func(*CallModelInput)) *fakeSender {
	t.Helper()
	sender := ncSender(ntpSearchCallResponse(args), completedResponse("done"))
	in := CallModelInput{
		Model: "openai/test", Input: "hi", Tools: []Tool{search, ntpGetWeather()},
		Request: components.ResponsesRequest{ToolChoice: tcrAllowed(false, "tool_search")},
	}
	if mutate != nil {
		mutate(&in)
	}
	result, err := CallModel(context.Background(), sender, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls < 2 {
		t.Fatalf("expected a follow-up request, got %d", sender.calls)
	}
	return sender
}

func ntpWideningSearch(execute func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error), calls *int32) Tool {
	if execute == nil {
		execute = func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
			return map[string]any{"found": []string{"tool_search", "get_weather"}}, nil
		}
	}
	return MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search", Execute: execute,
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"toolChoice": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				if calls != nil {
					atomic.AddInt32(calls, 1)
				}
				return tcrAllowed(false, "tool_search", "get_weather"), nil
			},
		},
	})
}

func TestNextTurnParamsToolChoiceReachesDispatchedFollowUp(t *testing.T) {
	sender := ntpRun(t, ntpWideningSearch(nil, nil), `{"pattern":"weather"}`, nil)
	tcrAssertChoice(t, sender, 0, tcrAllowed(false, "tool_search"))
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search", "get_weather"))
	first, second := ntpToolNames(sender.requests[0]), ntpToolNames(sender.requests[1])
	if len(first) != 2 || len(second) != len(first) {
		t.Fatalf("tools changed across turns: %v -> %v", first, second)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("tools changed across turns: %v -> %v", first, second)
		}
	}
}

func TestNextTurnParamsToolChoiceUndisturbedWithoutFunction(t *testing.T) {
	plain := MustNewTool(ToolConfig[ntpSearchInput]{Name: "tool_search", Execute: func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
		return map[string]any{"ok": true}, nil
	}})
	sender := ntpRun(t, plain, `{"pattern":"weather"}`, nil)
	for i := range sender.requests {
		tcrAssertChoice(t, sender, i, tcrAllowed(false, "tool_search"))
	}
}

func TestNextTurnParamsModelInstructionsTemperatureApplied(t *testing.T) {
	search := MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search",
		Execute: func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
			return "ok", nil
		},
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"model": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				return "openai/next-model", nil
			},
			"instructions": func(_ context.Context, in ntpSearchInput, cur NextTurnParamsContext) (any, error) {
				base := ""
				if cur.Instructions != nil {
					base = *cur.Instructions
				}
				return base + " pattern=" + in.Pattern, nil
			},
			"temperature": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				return 0.1, nil
			},
		},
	})
	sender := ntpRun(t, search, `{"pattern":"weather"}`, func(in *CallModelInput) {
		in.AdditionalInstructions = "Base."
	})
	if m := sender.requests[0].Model; m == nil || *m != "openai/test" {
		t.Fatalf("first model = %v", m)
	}
	next := sender.requests[1]
	if next.Model == nil || *next.Model != "openai/next-model" {
		t.Fatalf("follow-up model = %v, want openai/next-model", next.Model)
	}
	if v, ok := next.Instructions.GetOrZero(); !ok || v != "Base. pattern=weather" {
		t.Fatalf("follow-up instructions = %q (set=%v)", v, ok)
	}
	if v, ok := next.Temperature.GetOrZero(); !ok || v != 0.1 {
		t.Fatalf("follow-up temperature = %v (set=%v)", v, ok)
	}
}

func TestNextTurnParamsNotAppliedWhenPreToolUseBlocks(t *testing.T) {
	var executed, ntp int32
	search := ntpWideningSearch(func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
		atomic.AddInt32(&executed, 1)
		return "ok", nil
	}, &ntp)
	sender := ntpRun(t, search, `{"pattern":"weather"}`, func(in *CallModelInput) {
		in.Hooks = InlineHookConfig{PreToolUse: []HookEntry[PreToolUsePayload, PreToolUseResult]{{
			Matcher: "tool_search",
			Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
				return SyncResult(PreToolUseResult{BlockReason: "blocked by policy"}), nil
			},
		}}}
	})
	if executed != 0 || ntp != 0 {
		t.Fatalf("executed=%d nextTurnParams=%d, want 0/0", executed, ntp)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

func TestNextTurnParamsNotAppliedWhenPermissionRequestDenies(t *testing.T) {
	var executed, ntp int32
	search := MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search", RequireApproval: true,
		Execute: func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
			atomic.AddInt32(&executed, 1)
			return "ok", nil
		},
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"toolChoice": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				atomic.AddInt32(&ntp, 1)
				return tcrAllowed(false, "tool_search", "get_weather"), nil
			},
		},
	})
	sender := ntpRun(t, search, `{"pattern":"weather"}`, func(in *CallModelInput) {
		in.Hooks = InlineHookConfig{PermissionRequest: []HookEntry[PermissionRequestPayload, PermissionRequestResult]{{
			Handler: func(PermissionRequestPayload, LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
				return SyncResult(PermissionRequestResult{Decision: PermissionDecisionDeny, Reason: "no"}), nil
			},
		}}}
	})
	if executed != 0 || ntp != 0 {
		t.Fatalf("executed=%d nextTurnParams=%d, want 0/0", executed, ntp)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

func TestNextTurnParamsNotAppliedWhenInputValidationFails(t *testing.T) {
	var executed, ntp int32
	search := MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"pattern": map[string]any{"type": "string", "enum": []any{"news"}}},
			"required":   []any{"pattern"},
		},
		Execute: func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
			atomic.AddInt32(&executed, 1)
			return "ok", nil
		},
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"toolChoice": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				atomic.AddInt32(&ntp, 1)
				return tcrAllowed(false, "tool_search", "get_weather"), nil
			},
		},
	})
	sender := ntpRun(t, search, `{"pattern":"weather"}`, nil)
	if executed != 0 || ntp != 0 {
		t.Fatalf("executed=%d nextTurnParams=%d, want 0/0", executed, ntp)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

// Same gate with a failure the Go validator detects without enum support:
// a wrong-typed argument.
func TestNextTurnParamsNotAppliedWhenArgumentTypeInvalid(t *testing.T) {
	var executed, ntp int32
	search := ntpWideningSearch(func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
		atomic.AddInt32(&executed, 1)
		return "ok", nil
	}, &ntp)
	sender := ntpRun(t, search, `{"pattern":123}`, nil)
	if executed != 0 || ntp != 0 {
		t.Fatalf("executed=%d nextTurnParams=%d, want 0/0", executed, ntp)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

func TestNextTurnParamsNotAppliedWhenExecuteErrors(t *testing.T) {
	var ntp int32
	search := ntpWideningSearch(func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) {
		return nil, errors.New("search backend unavailable")
	}, &ntp)
	sender := ntpRun(t, search, `{"pattern":"weather"}`, nil)
	if ntp != 0 {
		t.Fatalf("nextTurnParams ran %d times after an execute error", ntp)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

func TestNextTurnParamsNotAppliedWhenToolTimesOut(t *testing.T) {
	var ntp int32
	search := MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search", Timeout: 20 * time.Millisecond,
		Execute: func(ctx context.Context, _ ntpSearchInput, _ ToolExecuteContext) (any, error) {
			<-ctx.Done()
			return "late", nil
		},
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"toolChoice": func(context.Context, ntpSearchInput, NextTurnParamsContext) (any, error) {
				atomic.AddInt32(&ntp, 1)
				return tcrAllowed(false, "tool_search", "get_weather"), nil
			},
		},
	})
	sender := ntpRun(t, search, `{"pattern":"weather"}`, nil)
	if atomic.LoadInt32(&ntp) != 0 {
		t.Fatalf("nextTurnParams ran after a timeout")
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search"))
}

func TestNextTurnParamsReceivesPreToolUseMutatedInput(t *testing.T) {
	var got atomic.Value
	search := MustNewTool(ToolConfig[ntpSearchInput]{
		Name: "tool_search",
		Execute: func(_ context.Context, in ntpSearchInput, _ ToolExecuteContext) (any, error) {
			return map[string]any{"found": []string{in.Pattern}}, nil
		},
		NextTurnParams: NextTurnParamsFunctions[ntpSearchInput]{
			"toolChoice": func(_ context.Context, in ntpSearchInput, _ NextTurnParamsContext) (any, error) {
				got.Store(in.Pattern)
				return tcrAllowed(false, "tool_search", in.Pattern), nil
			},
		},
	})
	sender := ntpRun(t, search, `{"pattern":"weather"}`, func(in *CallModelInput) {
		in.Hooks = InlineHookConfig{PreToolUse: []HookEntry[PreToolUsePayload, PreToolUseResult]{{
			Matcher: "tool_search",
			Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
				return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"pattern": "get_weather"}}), nil
			},
		}}}
	})
	if p, _ := got.Load().(string); p != "get_weather" {
		t.Fatalf("nextTurnParams saw pattern %q, want the mutated get_weather", p)
	}
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "tool_search", "get_weather"))
}

func TestNextTurnParamsComposeAcrossToolsInToolsOrder(t *testing.T) {
	first := MustNewTool(ToolConfig[ntpEmptyInput]{
		Name: "first", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "ok", nil },
		NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
			"temperature": func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) { return 0.5, nil },
		},
	})
	second := MustNewTool(ToolConfig[ntpEmptyInput]{
		Name: "second", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "ok", nil },
		NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
			"temperature": func(_ context.Context, _ ntpEmptyInput, cur NextTurnParamsContext) (any, error) {
				base := 0.0
				if cur.Temperature != nil {
					base = *cur.Temperature
				}
				return base + 0.3, nil
			},
		},
	})
	// The model calls `second` before `first`; composition still follows
	// the tools-list order.
	resp := components.OpenResponsesResult{
		ID: "resp_1", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{
			components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "c2", Name: "second", Arguments: `{}`, Type: components.OutputFunctionCallItemTypeFunctionCall}),
			components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{CallID: "c1", Name: "first", Arguments: `{}`, Type: components.OutputFunctionCallItemTypeFunctionCall}),
		},
	}
	sender := ncSender(resp, completedResponse("done"))
	temp := 0.7
	result, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "hi", Tools: []Tool{first, second},
		Request: components.ResponsesRequest{Temperature: optionalnullable.From(&temp)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, ok := sender.requests[1].Temperature.GetOrZero()
	if !ok || math.Abs(v-0.8) > 1e-9 {
		t.Fatalf("follow-up temperature = %v (set=%v), want 0.8", v, ok)
	}
}

func TestNextTurnParamsInvalidKeyIgnored(t *testing.T) {
	odd := MustNewTool(ToolConfig[ntpEmptyInput]{
		Name: "odd", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "done", nil },
		NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
			"bogusKey":    func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) { return 42, nil },
			"temperature": func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) { return 0.3, nil },
		},
	})
	got, err := ExecuteNextTurnParamsFunctions(context.Background(),
		[]ParsedToolCall{{ID: "call_odd", CallID: "call_odd", Name: "odd", Arguments: map[string]any{}}},
		[]Tool{odd}, ntpBaseRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["temperature"] != 0.3 {
		t.Fatalf("result = %#v, want only temperature 0.3", got)
	}
}

func ntpBaseRequest() components.ResponsesRequest {
	input := components.CreateInputsUnionArrayOfInputsUnion1([]components.InputsUnion1{userMessage("hello")})
	return components.ResponsesRequest{Model: openrouter.String("openai/gpt-4"), Input: &input}
}

func TestBuildNextTurnParamsContextExtractsFields(t *testing.T) {
	req := ntpBaseRequest()
	req.Models = []string{"openai/gpt-4", "anthropic/claude"}
	temp, topP := 0.7, 0.9
	var maxOut, topK int64 = 500, 40
	req.Temperature = optionalnullable.From(&temp)
	req.TopP = optionalnullable.From(&topP)
	req.MaxOutputTokens = optionalnullable.From(&maxOut)
	req.TopK = &topK
	req.Instructions = optionalnullable.From(openrouter.String("Be terse"))
	req.ToolChoice = tcrRequired()

	c := BuildNextTurnParamsContext(req)
	if len(c.Input) != 1 || c.Input[0].EasyInputMessage == nil {
		t.Fatalf("input = %#v", c.Input)
	}
	if c.Model != "openai/gpt-4" || len(c.Models) != 2 || c.Models[1] != "anthropic/claude" {
		t.Fatalf("model/models = %q %v", c.Model, c.Models)
	}
	if c.Temperature == nil || *c.Temperature != 0.7 || c.TopP == nil || *c.TopP != 0.9 {
		t.Fatalf("temperature/topP = %v %v", c.Temperature, c.TopP)
	}
	if c.MaxOutputTokens == nil || *c.MaxOutputTokens != 500 || c.TopK == nil || *c.TopK != 40 {
		t.Fatalf("maxOutputTokens/topK = %v %v", c.MaxOutputTokens, c.TopK)
	}
	if c.Instructions == nil || *c.Instructions != "Be terse" {
		t.Fatalf("instructions = %v", c.Instructions)
	}
	if tcrJSON(t, c.ToolChoice) != tcrJSON(t, tcrRequired()) {
		t.Fatalf("toolChoice = %s", tcrJSON(t, c.ToolChoice))
	}

	empty := BuildNextTurnParamsContext(components.ResponsesRequest{})
	if len(empty.Input) != 0 || empty.Model != "" || len(empty.Models) != 0 || empty.Temperature != nil ||
		empty.MaxOutputTokens != nil || empty.TopP != nil || empty.TopK != nil || empty.Instructions != nil || empty.ToolChoice != nil {
		t.Fatalf("empty request context = %+v", empty)
	}
}

func TestExecuteNextTurnParamsFunctionsUnit(t *testing.T) {
	ctx := context.Background()
	type depthInput struct {
		Depth int `json:"depth"`
	}
	t.Run("no nextTurnParams", func(t *testing.T) {
		plain := MustNewTool(ToolConfig[ntpSearchInput]{Name: "plain", Execute: func(context.Context, ntpSearchInput, ToolExecuteContext) (any, error) { return "done", nil }})
		got, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{{CallID: "c", Name: "plain", Arguments: map[string]any{"pattern": "x"}}}, []Tool{plain}, ntpBaseRequest())
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v err %v, want empty", got, err)
		}
	})
	t.Run("computes from args and context", func(t *testing.T) {
		search := MustNewTool(ToolConfig[depthInput]{
			Name: "search", Execute: func(context.Context, depthInput, ToolExecuteContext) (any, error) { return "done", nil },
			NextTurnParams: NextTurnParamsFunctions[depthInput]{
				"temperature": func(_ context.Context, in depthInput, _ NextTurnParamsContext) (any, error) {
					if in.Depth > 3 {
						return 0.1, nil
					}
					return 0.9, nil
				},
				"instructions": func(_ context.Context, in depthInput, cur NextTurnParamsContext) (any, error) {
					base := ""
					if cur.Instructions != nil {
						base = *cur.Instructions
					}
					return base + " depth=" + string(rune('0'+in.Depth)), nil
				},
			},
		})
		req := ntpBaseRequest()
		req.Instructions = optionalnullable.From(openrouter.String("Base."))
		got, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{{CallID: "c", Name: "search", Arguments: map[string]any{"depth": 5}}}, []Tool{search}, req)
		if err != nil {
			t.Fatal(err)
		}
		if got["temperature"] != 0.1 || got["instructions"] != "Base. depth=5" {
			t.Fatalf("got %#v", got)
		}
	})
	t.Run("once per call and uncalled ignored", func(t *testing.T) {
		var n int64
		counter := MustNewTool(ToolConfig[ntpEmptyInput]{
			Name: "counter", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "done", nil },
			NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
				"maxOutputTokens": func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) {
					n++
					return n, nil
				},
			},
		})
		uncalled := MustNewTool(ToolConfig[ntpEmptyInput]{
			Name: "uncalled", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "done", nil },
			NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
				"temperature": func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) { return 0.9, nil },
			},
		})
		got, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{
			{CallID: "c1", Name: "counter", Arguments: map[string]any{}},
			{CallID: "c2", Name: "counter", Arguments: map[string]any{}},
		}, []Tool{counter, uncalled}, ntpBaseRequest())
		if err != nil {
			t.Fatal(err)
		}
		if n != 2 || got["maxOutputTokens"] != int64(2) {
			t.Fatalf("invocations=%d result=%#v", n, got)
		}
		if _, ok := got["temperature"]; ok {
			t.Fatalf("uncalled tool contributed: %#v", got)
		}
	})
	t.Run("server tools skipped", func(t *testing.T) {
		srv := NewServerTool(ServerToolConfig{Name: "server_search", Config: webSearchServerTool()})
		got, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{{CallID: "c", Name: "server_search", Arguments: map[string]any{}}}, []Tool{srv}, ntpBaseRequest())
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v err %v", got, err)
		}
	})
	t.Run("non-object arguments error", func(t *testing.T) {
		strict := MustNewTool(ToolConfig[ntpEmptyInput]{
			Name: "strict", Execute: func(context.Context, ntpEmptyInput, ToolExecuteContext) (any, error) { return "done", nil },
			NextTurnParams: NextTurnParamsFunctions[ntpEmptyInput]{
				"temperature": func(context.Context, ntpEmptyInput, NextTurnParamsContext) (any, error) { return 0.5, nil },
			},
		})
		if _, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{{CallID: "c", Name: "strict", Arguments: "a-string"}}, []Tool{strict}, ntpBaseRequest()); err == nil {
			t.Fatal("string arguments must error")
		}
		if _, err := ExecuteNextTurnParamsFunctions(ctx, []ParsedToolCall{{CallID: "c", Name: "strict", Arguments: []any{"not", "an", "object"}}}, []Tool{strict}, ntpBaseRequest()); err == nil {
			t.Fatal("array arguments must error")
		}
	})
	t.Run("no calls", func(t *testing.T) {
		got, err := ExecuteNextTurnParamsFunctions(ctx, nil, nil, ntpBaseRequest())
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("got %v err %v", got, err)
		}
	})
}

func TestApplyNextTurnParamsToRequestUnit(t *testing.T) {
	t.Run("non-nil values pass through", func(t *testing.T) {
		got := ApplyNextTurnParamsToRequest(ntpBaseRequest(), map[string]any{"temperature": 0.5, "maxOutputTokens": int64(1000), "instructions": "Be helpful"})
		if v, _ := got.Temperature.GetOrZero(); v != 0.5 {
			t.Fatalf("temperature = %v", v)
		}
		if v, _ := got.MaxOutputTokens.GetOrZero(); v != 1000 {
			t.Fatalf("maxOutputTokens = %v", v)
		}
		if v, _ := got.Instructions.GetOrZero(); v != "Be helpful" {
			t.Fatalf("instructions = %v", v)
		}
	})
	t.Run("nil values clear", func(t *testing.T) {
		req := ntpBaseRequest()
		temp := 0.7
		req.Temperature = optionalnullable.From(&temp)
		req.Instructions = optionalnullable.From(openrouter.String("x"))
		got := ApplyNextTurnParamsToRequest(req, map[string]any{"temperature": nil, "maxOutputTokens": nil, "instructions": nil})
		if _, ok := got.Temperature.GetOrZero(); ok {
			t.Fatal("temperature not cleared")
		}
		if _, ok := got.MaxOutputTokens.GetOrZero(); ok {
			t.Fatal("maxOutputTokens not cleared")
		}
		if _, ok := got.Instructions.GetOrZero(); ok {
			t.Fatal("instructions not cleared")
		}
	})
	t.Run("preserves other fields and empty params", func(t *testing.T) {
		req := ntpBaseRequest()
		req.Model = openrouter.String("anthropic/claude-3")
		temp := 0.9
		req.Temperature = optionalnullable.From(&temp)
		got := ApplyNextTurnParamsToRequest(req, map[string]any{"maxOutputTokens": int64(500)})
		if *got.Model != "anthropic/claude-3" {
			t.Fatalf("model = %q", *got.Model)
		}
		if v, _ := got.Temperature.GetOrZero(); v != 0.9 {
			t.Fatalf("temperature = %v", v)
		}
		same := ApplyNextTurnParamsToRequest(req, map[string]any{})
		if *same.Model != "anthropic/claude-3" || len(requestInputItems(same.Input)) != 1 {
			t.Fatal("empty params changed the request")
		}
	})
	t.Run("zero and empty string preserved", func(t *testing.T) {
		got := ApplyNextTurnParamsToRequest(ntpBaseRequest(), map[string]any{"temperature": 0.0, "instructions": ""})
		if v, ok := got.Temperature.GetOrZero(); !ok || v != 0 {
			t.Fatalf("temperature = %v set=%v, want 0 set", v, ok)
		}
		if v, ok := got.Instructions.GetOrZero(); !ok || v != "" {
			t.Fatalf("instructions = %q set=%v, want empty set", v, ok)
		}
	})
	t.Run("toolChoice widened, tools untouched", func(t *testing.T) {
		req := ntpBaseRequest()
		req.ToolChoice = tcrAllowed(false, "tool_search")
		req.Tools = []components.ResponsesRequestToolUnion{ntpGetWeather().ToAPITool()}
		got := ApplyNextTurnParamsToRequest(req, map[string]any{"toolChoice": tcrAllowed(false, "tool_search", "get_weather")})
		if tcrJSON(t, got.ToolChoice) != tcrJSON(t, tcrAllowed(false, "tool_search", "get_weather")) {
			t.Fatalf("toolChoice = %s", tcrJSON(t, got.ToolChoice))
		}
		if len(got.Tools) != 1 || got.Tools[0].ResponsesRequestToolFunction.Name != "get_weather" {
			t.Fatalf("tools changed: %v", ntpToolNames(got))
		}
		kept := ApplyNextTurnParamsToRequest(req, map[string]any{"temperature": 0.2})
		if tcrJSON(t, kept.ToolChoice) != tcrJSON(t, tcrAllowed(false, "tool_search")) {
			t.Fatalf("toolChoice disturbed: %s", tcrJSON(t, kept.ToolChoice))
		}
	})
}
