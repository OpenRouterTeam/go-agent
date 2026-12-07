package agent

// Ports of tests/unit/next-turn-tool-choice-loop.test.ts (#114, #153),
// tests/unit/to-model-output-parity.test.ts (#155), and the #93
// fromChatMessages tool-call cases from src/lib/chat-compat.test.ts.

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type patternInput struct {
	Pattern string `json:"pattern"`
}

func allowedAuto(names ...string) components.OpenAIResponsesToolChoiceUnion {
	tools := make([]map[string]any, 0, len(names))
	for _, n := range names {
		tools = append(tools, map[string]any{"type": "function", "name": n})
	}
	return components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(components.ToolChoiceAllowed{Mode: components.CreateModeModeAuto(components.ModeAutoAuto), Tools: tools, Type: components.ToolChoiceAllowedTypeAllowedTools})
}

func allowedNames(c *components.OpenAIResponsesToolChoiceUnion) []string {
	if c == nil || c.ToolChoiceAllowed == nil {
		return nil
	}
	var out []string
	for _, t := range c.ToolChoiceAllowed.Tools {
		out = append(out, t["name"].(string))
	}
	return out
}

// toolSearch widens the allowed tools with whatever its pattern names.
func toolSearch(seen *counter, fail bool) *TypedTool[patternInput] {
	return MustNewTool(ToolConfig[patternInput]{
		Name: "tool_search",
		Execute: func(_ context.Context, in patternInput, _ ToolExecuteContext) (any, error) {
			if fail {
				return nil, errors.New("search backend down")
			}
			return []string{in.Pattern}, nil
		},
		NextTurnParams: map[string]func(context.Context, patternInput, NextTurnParamsContext) (any, error){
			NextTurnParamToolChoice: func(_ context.Context, in patternInput, nt NextTurnParamsContext) (any, error) {
				seen.hit(map[string]any{"pattern": in.Pattern})
				names := append(allowedNames(nt.Request.ToolChoice), in.Pattern)
				return allowedAuto(names...), nil
			},
		},
	})
}

func weatherTool() *TypedTool[sampleInput] {
	return MustNewTool(ToolConfig[sampleInput]{Name: "get_weather", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return "sunny", nil }})
}

func runToolSearch(t *testing.T, search *TypedTool[patternInput], args string, hooks any) *fakeSender {
	t.Helper()
	initial := allowedAuto("tool_search")
	sender := senderOf(toolCallResp("r1", fc("c1", "tool_search", args)), textResp("r2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "weather in Tokyo?", Tools: []Tool{search, weatherTool()},
		Request: components.ResponsesRequest{ToolChoice: &initial}, Hooks: hooks,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 2 {
		t.Fatalf("expected a follow-up request, got %d requests", sender.calls)
	}
	return sender
}

func TestNextTurnParamsToolChoiceReachesTheFollowUpRequest(t *testing.T) {
	var seen counter
	sender := runToolSearch(t, toolSearch(&seen, false), `{"pattern":"get_weather"}`, nil)
	if got := allowedNames(sender.requests[1].ToolChoice); !reflect.DeepEqual(got, []string{"tool_search", "get_weather"}) {
		t.Fatalf("the widened choice must reach the follow-up request, got %v", got)
	}
	// The tools array is byte-identical across turns so the prompt-cache
	// prefix survives.
	if !reflect.DeepEqual(sender.requests[0].Tools, sender.requests[1].Tools) {
		t.Fatal("nextTurnParams.toolChoice must leave the tools array untouched")
	}
}

func TestNextTurnParamsAbsentLeavesToolChoiceAlone(t *testing.T) {
	plain := MustNewTool(ToolConfig[patternInput]{Name: "tool_search", Execute: func(context.Context, patternInput, ToolExecuteContext) (any, error) { return "x", nil }})
	sender := runToolSearch(t, plain, `{"pattern":"get_weather"}`, nil)
	if got := allowedNames(sender.requests[1].ToolChoice); !reflect.DeepEqual(got, []string{"tool_search"}) {
		t.Fatalf("toolChoice must be undisturbed when no tool computes one, got %v", got)
	}
}

func TestNextTurnParamsOnlyRunForSuccessfulCalls(t *testing.T) {
	t.Run("PreToolUse blocks the call", func(t *testing.T) {
		var seen counter
		manager := NewHooksManager()
		manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
			return SyncResult(PreToolUseResult{BlockReason: "no"}), nil
		}})
		sender := runToolSearch(t, toolSearch(&seen, false), `{"pattern":"get_weather"}`, manager)
		if seen.count() != 0 || !reflect.DeepEqual(allowedNames(sender.requests[1].ToolChoice), []string{"tool_search"}) {
			t.Fatalf("a blocked call must not widen toolChoice: ran=%d got=%v", seen.count(), allowedNames(sender.requests[1].ToolChoice))
		}
	})
	t.Run("arguments fail input validation", func(t *testing.T) {
		var seen counter
		sender := runToolSearch(t, toolSearch(&seen, false), `{"pattern":42}`, nil)
		if seen.count() != 0 || !reflect.DeepEqual(allowedNames(sender.requests[1].ToolChoice), []string{"tool_search"}) {
			t.Fatalf("an invalid call must not widen toolChoice: ran=%d", seen.count())
		}
	})
	t.Run("execute fails", func(t *testing.T) {
		var seen counter
		sender := runToolSearch(t, toolSearch(&seen, true), `{"pattern":"get_weather"}`, nil)
		if seen.count() != 0 || !reflect.DeepEqual(allowedNames(sender.requests[1].ToolChoice), []string{"tool_search"}) {
			t.Fatalf("a failed call must not widen toolChoice: ran=%d", seen.count())
		}
	})
}

func TestNextTurnParamsReceiveThePreToolUseMutatedInput(t *testing.T) {
	var seen counter
	manager := NewHooksManager()
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"pattern": "send_email"}}), nil
	}})
	sender := runToolSearch(t, toolSearch(&seen, false), `{"pattern":"get_weather"}`, manager)
	if got := seen.last(); got["pattern"] != "send_email" {
		t.Fatalf("nextTurnParams must see the input the tool ran on, got %#v", got)
	}
	if got := allowedNames(sender.requests[1].ToolChoice); !reflect.DeepEqual(got, []string{"tool_search", "send_email"}) {
		t.Fatalf("got %v", got)
	}
}

func TestNextTurnParamsComposeAndSetRequestParameters(t *testing.T) {
	model := MustNewTool(ToolConfig[sampleInput]{
		Name:    "escalate",
		Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return "ok", nil },
		NextTurnParams: map[string]func(context.Context, sampleInput, NextTurnParamsContext) (any, error){
			NextTurnParamModel:       func(context.Context, sampleInput, NextTurnParamsContext) (any, error) { return "openai/bigger", nil },
			NextTurnParamTemperature: func(context.Context, sampleInput, NextTurnParamsContext) (any, error) { return 0.2, nil },
			NextTurnParamInstructions: func(_ context.Context, in sampleInput, _ NextTurnParamsContext) (any, error) {
				return "focus on " + in.Query, nil
			},
		},
	})
	sender := senderOf(toolCallResp("r1", fc("c1", "escalate", `{"query":"tokyo"}`)), textResp("r2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{model}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	next := sender.requests[1]
	temp, _ := next.Temperature.GetOrZero()
	instr, _ := next.Instructions.GetOrZero()
	if next.Model == nil || *next.Model != "openai/bigger" || temp != 0.2 || instr != "focus on tokyo" {
		t.Fatalf("next request params = model %v temp %v instructions %q", next.Model, temp, instr)
	}
}

// --- #155: toModelOutput -------------------------------------------------

func imageMapper(seen *counter) func(context.Context, limitedQuery, any) ([]ToolOutputContentItem, error) {
	return func(_ context.Context, in limitedQuery, output any) ([]ToolOutputContentItem, error) {
		seen.hit(map[string]any{"query": in.Query, "limit": in.Limit, "output": output})
		return []ToolOutputContentItem{components.CreateFunctionCallOutputItemOutputUnion1InputText(components.InputText{Text: "mapped:" + in.Query, Type: components.InputTextTypeInputText})}, nil
	}
}

func mappedOutputFor(t *testing.T, items []components.InputsUnion1, callID string) []ToolOutputContentItem {
	t.Helper()
	for _, item := range items {
		if item.FunctionCallOutputItem != nil && item.FunctionCallOutputItem.CallID == callID {
			return item.FunctionCallOutputItem.Output.ArrayOfFunctionCallOutputItemOutputUnion1
		}
	}
	t.Fatalf("no function_call_output for %s", callID)
	return nil
}

func TestToModelOutputReceivesParsedInputAndShapesTheModelOutput(t *testing.T) {
	var seen counter
	var streamed []any
	var mu sync.Mutex
	tool := MustNewTool(ToolConfig[limitedQuery]{
		Name: "render",
		Execute: func(context.Context, limitedQuery, ToolExecuteContext) (any, error) {
			return map[string]any{"url": "x.png"}, nil
		},
		ToModelOutput: imageMapper(&seen),
	})
	sender := senderOf(toolCallResp("r1", fc("c1", "render", `{"query":"cat"}`)), textResp("r2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	ch, wait := result.ToolStream(context.Background())
	for ev := range ch {
		if ev.Type == "tool.result" {
			mu.Lock()
			streamed = append(streamed, ev.Result)
			mu.Unlock()
		}
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	got := seen.last()
	if got["query"] != "cat" || got["limit"] != 0 || !reflect.DeepEqual(got["output"], map[string]any{"url": "x.png"}) {
		t.Fatalf("toModelOutput must receive the decoded input and the raw result, got %#v", got)
	}
	content := mappedOutputFor(t, sender.requests[1].Input.ArrayOfInputsUnion1, "c1")
	if len(content) != 1 || content[0].InputText == nil || content[0].InputText.Text != "mapped:cat" {
		t.Fatalf("the model must receive the mapped content array, got %#v", content)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(streamed) != 1 || !reflect.DeepEqual(streamed[0], map[string]any{"url": "x.png"}) {
		t.Fatalf("ToolStream keeps the raw result, got %#v", streamed)
	}
}

func TestToModelOutputRunsOnTheApprovalResumePath(t *testing.T) {
	var seen counter
	tool := MustNewTool(ToolConfig[limitedQuery]{
		Name:            "render",
		RequireApproval: true,
		Execute: func(context.Context, limitedQuery, ToolExecuteContext) (any, error) {
			return map[string]any{"url": "x.png"}, nil
		},
		ToModelOutput: imageMapper(&seen),
	})
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	paused, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("c1", "render", `{"query":"dog"}`))), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := paused.State(context.Background()); err != nil {
		t.Fatal(err)
	}
	resumeSender := senderOf(textResp("r2", "done"))
	resumed, err := CallModel(context.Background(), resumeSender, CallModelInput{Model: "openai/test", Tools: []Tool{tool}, StateAccessor: accessor, ApproveToolCalls: []string{"c1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	content := mappedOutputFor(t, resumeSender.requests[0].Input.ArrayOfInputsUnion1, "c1")
	if len(content) != 1 || content[0].InputText == nil || content[0].InputText.Text != "mapped:dog" {
		t.Fatalf("an approved call must send the mapped output, got %#v", content)
	}
}

func TestUnsentContentArraysSurviveAStateRoundTrip(t *testing.T) {
	content := []ToolOutputContentItem{components.CreateFunctionCallOutputItemOutputUnion1InputText(components.InputText{Text: "hi", Type: components.InputTextTypeInputText})}
	state := CreateInitialState()
	state.UnsentToolResults = []UnsentToolResult{{CallID: "c1", Name: "render", Output: content}, {CallID: "c2", Name: "plain", Output: []any{"a", "b"}}}
	blob, err := SerializeConversationState(state)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DeserializeConversationState(blob)
	if err != nil {
		t.Fatal(err)
	}
	items, err := UnsentResultsToAPIFormatWithError(restored.UnsentToolResults)
	if err != nil {
		t.Fatal(err)
	}
	if arr := items[0].FunctionCallOutputItem.Output.ArrayOfFunctionCallOutputItemOutputUnion1; len(arr) != 1 || arr[0].InputText == nil || arr[0].InputText.Text != "hi" {
		t.Fatalf("a content array must still pass through after a round trip, got %#v", items[0].FunctionCallOutputItem.Output)
	}
	if s := items[1].FunctionCallOutputItem.Output.Str; s == nil || *s != `["a","b"]` {
		t.Fatalf("a plain array is JSON-encoded, got %#v", items[1].FunctionCallOutputItem.Output)
	}
}

// --- #93: FromChatMessages emits function_call items ---------------------

func TestFromChatMessagesEmitsFunctionCallItems(t *testing.T) {
	call := func(id, name, args string) ParsedToolCall {
		return ParsedToolCall{ID: id, CallID: id, Name: name, RawArgs: args}
	}
	for _, tc := range []struct {
		name      string
		msg       ChatMessage
		wantMsg   bool
		wantCalls []string
	}{
		{"null content with one tool call", ChatMessage{Role: "assistant", Content: nil, ToolCalls: []ParsedToolCall{call("call_1", "get_weather", `{"city":"Austin"}`)}}, false, []string{"call_1"}},
		{"text and tool calls", ChatMessage{Role: "assistant", Content: "Checking.", ToolCalls: []ParsedToolCall{call("call_1", "get_weather", `{"city":"Austin"}`)}}, true, []string{"call_1"}},
		{"parallel tool calls", ChatMessage{Role: "assistant", Content: "", ToolCalls: []ParsedToolCall{call("call_1", "a", `{}`), call("call_2", "b", `{}`)}}, false, []string{"call_1", "call_2"}},
		{"empty tool calls keep the message", ChatMessage{Role: "assistant", Content: nil, ToolCalls: []ParsedToolCall{}}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := FromChatMessages([]ChatMessage{tc.msg})
			if err != nil {
				t.Fatal(err)
			}
			var gotMsg bool
			var gotCalls []string
			for _, item := range items {
				if item.EasyInputMessage != nil {
					gotMsg = true
				}
				if fci := item.FunctionCallItem; fci != nil {
					gotCalls = append(gotCalls, fci.CallID)
					if fci.Status == nil || *fci.Status != components.ToolCallStatusCompleted || fci.ID != fci.CallID {
						t.Fatalf("function_call item must be a completed call keyed by its id: %#v", fci)
					}
					for _, c := range tc.msg.ToolCalls {
						if c.CallID == fci.CallID && fci.Arguments != c.RawArgs {
							t.Fatalf("already-serialized arguments must be forwarded as-is: %q vs %q", fci.Arguments, c.RawArgs)
						}
					}
				}
			}
			if gotMsg != tc.wantMsg || !reflect.DeepEqual(gotCalls, tc.wantCalls) {
				t.Fatalf("message=%v calls=%v, want message=%v calls=%v", gotMsg, gotCalls, tc.wantMsg, tc.wantCalls)
			}
		})
	}
}

func TestApplyNextTurnParamsToRequestTypesAndClearing(t *testing.T) {
	model := "openai/x"
	instr := "be brief"
	temp, topP := 0.7, 0.9
	maxTokens, topK := int64(256), int64(40)
	choice := allowedAuto("a")
	input := components.CreateInputsUnionStr("hello")
	req := ApplyNextTurnParamsToRequest(components.ResponsesRequest{}, map[string]any{
		NextTurnParamModel: &model, NextTurnParamModels: []string{"m1", "m2"}, NextTurnParamInstructions: &instr,
		NextTurnParamTemperature: &temp, NextTurnParamTopP: topP, NextTurnParamMaxOutputTokens: &maxTokens,
		NextTurnParamTopK: int(topK), NextTurnParamToolChoice: choice, NextTurnParamInput: &input,
	})
	gotTemp, _ := req.Temperature.GetOrZero()
	gotTopP, _ := req.TopP.GetOrZero()
	gotMax, _ := req.MaxOutputTokens.GetOrZero()
	gotInstr, _ := req.Instructions.GetOrZero()
	if *req.Model != model || !reflect.DeepEqual(req.Models, []string{"m1", "m2"}) || gotInstr != instr || gotTemp != temp || gotTopP != topP || gotMax != maxTokens || *req.TopK != topK || req.ToolChoice.ToolChoiceAllowed == nil || *req.Input.Str != "hello" {
		t.Fatalf("typed values not applied: %#v", req)
	}
	req = ApplyNextTurnParamsToRequest(req, map[string]any{
		NextTurnParamInput: []components.InputsUnion1{}, NextTurnParamModel: "plain", NextTurnParamInstructions: "s",
		NextTurnParamTemperature: 0.1, NextTurnParamMaxOutputTokens: int64(1), NextTurnParamTopK: &topK,
		NextTurnParamToolChoice: &choice,
	})
	if *req.Model != "plain" || req.Input.ArrayOfInputsUnion1 == nil {
		t.Fatalf("plain values not applied: %#v", req)
	}
	req = ApplyNextTurnParamsToRequest(req, map[string]any{
		NextTurnParamModel: nil, NextTurnParamModels: nil, NextTurnParamInstructions: nil, NextTurnParamTemperature: nil,
		NextTurnParamTopP: nil, NextTurnParamMaxOutputTokens: nil, NextTurnParamTopK: nil, NextTurnParamToolChoice: nil, NextTurnParamInput: nil,
	})
	if req.Model != nil || req.Models != nil || req.Instructions != nil || req.Temperature != nil || req.TopP != nil || req.MaxOutputTokens != nil || req.TopK != nil || req.ToolChoice != nil || req.Input != nil {
		t.Fatalf("nil must clear every parameter: %#v", req)
	}
	var nilStr *string
	var nilF *float64
	var nilI *int64
	req = ApplyNextTurnParamsToRequest(components.ResponsesRequest{Model: &model}, map[string]any{NextTurnParamInstructions: nilStr, NextTurnParamTemperature: nilF, NextTurnParamTopK: nilI, "bogus": 1, NextTurnParamModel: 42})
	if req.Instructions != nil || req.Temperature != nil || req.TopK != nil || *req.Model != model {
		t.Fatalf("typed nil pointers clear, unknown keys and wrong types are ignored: %#v", req)
	}
	out, err := ExecuteNextTurnParamsFunctions(context.Background(), NextTurnParamsFunctions{
		"bogus":                 func(context.Context, NextTurnParamsContext) (any, error) { return 1, nil },
		NextTurnParamModel:      func(context.Context, NextTurnParamsContext) (any, error) { return "m", nil },
		NextTurnParamToolChoice: func(_ context.Context, nt NextTurnParamsContext) (any, error) { return *nt.Request.Model, nil },
	}, BuildNextTurnParamsContext(ParsedToolCall{}, ToolExecutionResult{}, components.ResponsesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["bogus"]; ok || out[NextTurnParamToolChoice] != "m" {
		t.Fatalf("invalid keys are skipped and later keys see earlier results: %#v", out)
	}
	if _, err := ExecuteNextTurnParamsFunctions(context.Background(), NextTurnParamsFunctions{
		NextTurnParamModel: func(context.Context, NextTurnParamsContext) (any, error) { return nil, errors.New("boom") },
	}, NextTurnParamsContext{}); err == nil {
		t.Fatal("a failing function must surface its error")
	}
}
