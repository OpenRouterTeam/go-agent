package agent

// Parity tests for upstream #100 (tests/unit/tool-choice-relaxation.test.ts):
// a forced tool_choice that produced a tool call is relaxed on follow-up
// turns of the same logical run, including across pauses.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type tcrWeatherInput struct {
	Location string `json:"location" jsonschema:"required"`
}

func tcrWeatherTool(requireApproval, manual bool) Tool {
	cfg := ToolConfig[tcrWeatherInput]{
		Name: "get_weather", Description: "Get the weather for a location.",
		RequireApproval: requireApproval, Manual: manual,
	}
	if !manual {
		cfg.Execute = func(context.Context, tcrWeatherInput, ToolExecuteContext) (any, error) {
			return map[string]any{"temperature": 22}, nil
		}
	}
	return MustNewTool(cfg)
}

func tcrCallResponse(id, callID string) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: id, Model: "openai/test", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: callID, Name: "get_weather", Arguments: `{"location":"Tokyo"}`,
			Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func tcrRequired() *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceRequired(components.OpenAIResponsesToolChoiceRequiredRequired)
	return &c
}

func tcrAuto() *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(components.OpenAIResponsesToolChoiceAutoAuto)
	return &c
}

func tcrFunction(name string) *components.OpenAIResponsesToolChoiceUnion {
	c := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceFunction(components.OpenAIResponsesToolChoiceFunction{
		Name: name, Type: components.OpenAIResponsesToolChoiceTypeFunctionFunction,
	})
	return &c
}

func tcrAllowed(required bool, names ...string) *components.OpenAIResponsesToolChoiceUnion {
	mode := components.CreateModeModeAuto(components.ModeAutoAuto)
	if required {
		mode = components.CreateModeModeRequired(components.ModeRequiredRequired)
	}
	var tools []map[string]any
	for _, n := range names {
		tools = append(tools, map[string]any{"type": "function", "name": n})
	}
	c := components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(components.ToolChoiceAllowed{
		Mode: mode, Tools: tools, Type: components.ToolChoiceAllowedTypeAllowedTools,
	})
	return &c
}

// tcrJSON is the wire form of a tool choice ("null" for nil), so assertions
// compare what the API would receive.
func tcrJSON(t *testing.T, c *components.OpenAIResponsesToolChoiceUnion) string {
	t.Helper()
	if c == nil {
		return "null"
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal tool choice: %v", err)
	}
	return string(b)
}

func tcrAssertChoice(t *testing.T, sender *fakeSender, i int, want *components.OpenAIResponsesToolChoiceUnion) {
	t.Helper()
	if i >= len(sender.requests) {
		t.Fatalf("request %d not sent (only %d)", i, len(sender.requests))
	}
	if got, w := tcrJSON(t, sender.requests[i].ToolChoice), tcrJSON(t, want); got != w {
		t.Fatalf("request %d tool_choice = %s, want %s", i, got, w)
	}
}

func tcrRun(t *testing.T, choice *components.OpenAIResponsesToolChoiceUnion, stop []StopCondition, allowFinal any, resps ...components.OpenResponsesResult) (*fakeSender, string) {
	t.Helper()
	sender := ncSender(resps...)
	result, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "What is the weather in Tokyo?", Tools: []Tool{tcrWeatherTool(false, false)},
		Request: components.ResponsesRequest{ToolChoice: choice}, StopWhen: stop, AllowFinalResponse: allowFinal,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sender, text
}

func TestToolChoiceRelaxationRequiredBecomesAuto(t *testing.T) {
	sender, text := tcrRun(t, tcrRequired(), []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), completedResponse("It is 22 degrees."))
	if text != "It is 22 degrees." || sender.calls != 2 {
		t.Fatalf("text=%q calls=%d", text, sender.calls)
	}
	tcrAssertChoice(t, sender, 0, tcrRequired())
	tcrAssertChoice(t, sender, 1, tcrAuto())
	if len(sender.requests[1].Tools) == 0 {
		t.Fatal("relaxed follow-up must keep tools available")
	}
}

func TestToolChoiceRelaxationSpecificFunctionBecomesAuto(t *testing.T) {
	sender, _ := tcrRun(t, tcrFunction("get_weather"), []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), completedResponse("Done."))
	tcrAssertChoice(t, sender, 0, tcrFunction("get_weather"))
	tcrAssertChoice(t, sender, 1, tcrAuto())
}

func TestToolChoiceRelaxationAllowedToolsRequiredBecomesAutoSameTools(t *testing.T) {
	sender, _ := tcrRun(t, tcrAllowed(true, "get_weather"), []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), completedResponse("Done."))
	tcrAssertChoice(t, sender, 0, tcrAllowed(true, "get_weather"))
	tcrAssertChoice(t, sender, 1, tcrAllowed(false, "get_weather"))
}

func TestToolChoiceRelaxationAutoAndNoneUnchanged(t *testing.T) {
	sender, _ := tcrRun(t, tcrAuto(), []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), completedResponse("Done."))
	tcrAssertChoice(t, sender, 0, tcrAuto())
	tcrAssertChoice(t, sender, 1, tcrAuto())

	none := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceNone(components.OpenAIResponsesToolChoiceNoneNone)
	sender2, _ := tcrRun(t, &none, []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), completedResponse("Done."))
	for i := range sender2.requests {
		tcrAssertChoice(t, sender2, i, &none)
	}
}

func TestToolChoiceRelaxationStaysRelaxedAcrossFollowUps(t *testing.T) {
	sender, text := tcrRun(t, tcrRequired(), []StopCondition{StepCountIs(5)}, nil,
		tcrCallResponse("resp_1", "call_1"), tcrCallResponse("resp_2", "call_2"), completedResponse("Final summary."))
	if text != "Final summary." {
		t.Fatalf("text = %q", text)
	}
	tcrAssertChoice(t, sender, 0, tcrRequired())
	tcrAssertChoice(t, sender, 1, tcrAuto())
	tcrAssertChoice(t, sender, 2, tcrAuto())
}

func TestToolChoiceRelaxationForcedFinalTurnUsesNone(t *testing.T) {
	sender, text := tcrRun(t, tcrRequired(), []StopCondition{StepCountIs(1)}, true,
		tcrCallResponse("resp_1", "call_1"), tcrCallResponse("resp_2", "call_2"), completedResponse("Final summary."))
	if text != "Final summary." || sender.calls != 3 {
		t.Fatalf("text=%q calls=%d, want Final summary./3", text, sender.calls)
	}
	none := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceNone(components.OpenAIResponsesToolChoiceNoneNone)
	tcrAssertChoice(t, sender, 1, tcrAuto())
	tcrAssertChoice(t, sender, 2, &none)
}

func TestToolChoiceRelaxationSurvivesApprovalResume(t *testing.T) {
	ctx := context.Background()
	tool := tcrWeatherTool(true, false)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	s1 := ncSender(tcrCallResponse("resp_1", "call_1"))
	r1, err := CallModel(ctx, s1, CallModelInput{
		Model: "openai/test", Input: "What is the weather in Tokyo?", Tools: []Tool{tool},
		Request: components.ResponsesRequest{ToolChoice: tcrRequired()}, StateAccessor: accessor,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r1.Response(ctx)
	tcrAssertChoice(t, s1, 0, tcrRequired())
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", accessor.state.Status)
	}
	if accessor.state.ConsumedForcedToolChoiceKey == "" {
		t.Fatal("paused state must record the consumed forced tool choice")
	}
	if want, _ := CanonicalizeKeyMaterial("required"); accessor.state.ConsumedForcedToolChoiceKey != want {
		t.Fatalf("consumed key = %q, want upstream canonicalizeKeyMaterial('required') = %q", accessor.state.ConsumedForcedToolChoiceKey, want)
	}

	s2 := ncSender(completedResponse("It is 22 degrees."))
	r2, err := CallModel(ctx, s2, CallModelInput{
		Model: "openai/test", Tools: []Tool{tool},
		Request: components.ResponsesRequest{ToolChoice: tcrRequired()}, StateAccessor: accessor,
		ApproveToolCalls: []string{"call_1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := r2.Text(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if text != "It is 22 degrees." {
		t.Fatalf("text = %q", text)
	}
	tcrAssertChoice(t, s2, 0, tcrAuto())
	if accessor.state.Status != ConversationStatusComplete {
		t.Fatalf("status = %s, want complete", accessor.state.Status)
	}
	if accessor.state.ConsumedForcedToolChoiceKey != "" {
		t.Fatalf("completed run must reset the consumed key, got %q", accessor.state.ConsumedForcedToolChoiceKey)
	}

	// A fresh request on the completed conversation re-arms the forced choice.
	s3 := ncSender(tcrCallResponse("resp_2", "call_2"))
	r3, err := CallModel(ctx, s3, CallModelInput{
		Model: "openai/test", Input: "Start a new weather request.", Tools: []Tool{tool},
		Request: components.ResponsesRequest{ToolChoice: tcrRequired()}, StateAccessor: accessor,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r3.Response(ctx)
	tcrAssertChoice(t, s3, 0, tcrRequired())
}

func TestToolChoiceRelaxationAfterManualClientToolResume(t *testing.T) {
	ctx := context.Background()
	tool := tcrWeatherTool(false, true)
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	s1 := ncSender(tcrCallResponse("resp_1", "call_1"))
	r1, err := CallModel(ctx, s1, CallModelInput{
		Model: "openai/test", Input: "What is the weather in Tokyo?", Tools: []Tool{tool},
		Request: components.ResponsesRequest{ToolChoice: tcrRequired()}, StateAccessor: accessor,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r1.Response(ctx)
	if accessor.state.Status != ConversationStatusAwaitingClientTools {
		t.Fatalf("status = %s, want awaiting_client_tools", accessor.state.Status)
	}
	if accessor.state.ConsumedForcedToolChoiceKey == "" {
		t.Fatal("client-tool pause must record the consumed forced tool choice")
	}

	s2 := ncSender(completedResponse("It is 22 degrees."))
	r2, err := CallModel(ctx, s2, CallModelInput{
		Model: "openai/test", Tools: []Tool{tool},
		Input:         []components.InputsUnion1{functionCallOutput("call_1", `{"temperature":22}`)},
		Request:       components.ResponsesRequest{ToolChoice: tcrRequired()},
		StateAccessor: accessor,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := r2.Text(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if text != "It is 22 degrees." {
		t.Fatalf("text = %q", text)
	}
	tcrAssertChoice(t, s2, 0, tcrAuto())
}
