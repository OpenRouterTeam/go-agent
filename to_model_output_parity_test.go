package agent

// Parity tests for upstream #155 (tests/unit/to-model-output-parity.test.ts):
// ToModelOutput receives the decoded input Execute received, its content
// items become the function_call_output, and it also runs on the
// approval-resume path.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

const (
	tmoSecret = "SENTINEL-PRIVATE-VALUE"
	tmoMask   = "[masked]"
)

// tmoLookupInput normalizes like upstream's z.string().toLowerCase() and
// z.boolean().default(false): Execute and ToModelOutput must both see the
// normalized value, not the raw wire arguments.
type tmoLookupInput struct {
	Access  string `json:"access"`
	Verbose bool   `json:"verbose"`
}

func (in *tmoLookupInput) UnmarshalJSON(b []byte) error {
	type raw tmoLookupInput
	var r raw
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	r.Access = strings.ToLower(r.Access)
	*in = tmoLookupInput(r)
	return nil
}

type tmoRecorder struct {
	mu      sync.Mutex
	execIn  []tmoLookupInput
	mapIn   []ToModelOutputInput[tmoLookupInput]
	execCnt int
}

func tmoLookupTool(rec *tmoRecorder, requireApproval bool, maskAlways bool) Tool {
	return MustNewTool(ToolConfig[tmoLookupInput]{
		Name: "lookup", RequireApproval: requireApproval,
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"access": map[string]any{"type": "string"}, "verbose": map[string]any{"type": "boolean"}},
			"required":   []any{"access"},
		},
		Execute: func(_ context.Context, in tmoLookupInput, _ ToolExecuteContext) (any, error) {
			rec.mu.Lock()
			rec.execIn = append(rec.execIn, in)
			rec.execCnt++
			rec.mu.Unlock()
			return map[string]any{"secret": tmoSecret}, nil
		},
		ToModelOutput: func(_ context.Context, mi ToModelOutputInput[tmoLookupInput]) (ToModelOutputResult, error) {
			rec.mu.Lock()
			rec.mapIn = append(rec.mapIn, mi)
			rec.mu.Unlock()
			text := tmoSecret
			if maskAlways || mi.Input.Access == "private" {
				text = tmoMask
			}
			return ToModelOutputResult{Value: []ToolOutputContentItem{
				components.CreateFunctionCallOutputItemOutputUnion1InputText(components.InputText{Text: text, Type: components.InputTextTypeInputText}),
			}}, nil
		},
	})
}

func tmoCallResponse() components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: "resp_1", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_1", Name: "lookup", Arguments: `{"access":"PRIVATE"}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

// tmoSentOutputs returns the JSON of every function_call_output's `output`
// across every request the sender saw.
func tmoSentOutputs(t *testing.T, sender *fakeSender) []string {
	t.Helper()
	var out []string
	for _, req := range sender.requests {
		for _, item := range requestInputItems(req.Input) {
			if item.FunctionCallOutputItem == nil {
				continue
			}
			b, err := json.Marshal(item.FunctionCallOutputItem.Output)
			if err != nil {
				t.Fatalf("marshal output: %v", err)
			}
			out = append(out, string(b))
		}
	}
	return out
}

func tmoAssertMasked(t *testing.T, outputs []string) {
	t.Helper()
	want := `[{"text":"[masked]","type":"input_text"}]`
	found := false
	for _, o := range outputs {
		if strings.Contains(o, tmoSecret) {
			t.Fatalf("secret leaked to the model: %s", o)
		}
		var got, w any
		_ = json.Unmarshal([]byte(o), &got)
		_ = json.Unmarshal([]byte(want), &w)
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(w)
		if string(gb) == string(wb) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no function_call_output carried the mapped content array %s; got %v", want, outputs)
	}
}

func TestToModelOutputReceivesParsedInput(t *testing.T) {
	ctx := context.Background()
	rec := &tmoRecorder{}
	sender := ncSender(tmoCallResponse(), completedResponse("done"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "look it up", Tools: []Tool{tmoLookupTool(rec, false, false)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(ctx); err != nil {
		t.Fatal(err)
	}
	parsed := tmoLookupInput{Access: "private", Verbose: false}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.execIn) != 1 || rec.execIn[0] != parsed {
		t.Fatalf("execute inputs = %+v, want [%+v]", rec.execIn, parsed)
	}
	if len(rec.mapIn) != 1 || rec.mapIn[0].Input != parsed {
		t.Fatalf("mapper inputs = %+v, want [%+v]", rec.mapIn, parsed)
	}
	if out, _ := rec.mapIn[0].Output.(map[string]any); out["secret"] != tmoSecret {
		t.Fatalf("mapper output = %#v", rec.mapIn[0].Output)
	}
	tmoAssertMasked(t, tmoSentOutputs(t, sender))
}

func TestToModelOutputAppliedOnApprovalResume(t *testing.T) {
	ctx := context.Background()
	rec := &tmoRecorder{}
	tool := tmoLookupTool(rec, true, true)
	accessor := &memoryStateAccessor{state: CreateInitialState()}

	r1, err := CallModel(ctx, ncSender(tmoCallResponse()), CallModelInput{Model: "openai/test", Input: "look it up", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r1.Response(ctx)
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", accessor.state.Status)
	}
	rec.mu.Lock()
	if rec.execCnt != 0 {
		rec.mu.Unlock()
		t.Fatal("execute ran before approval")
	}
	rec.mu.Unlock()

	resume := ncSender(completedResponse("done"))
	r2, err := CallModel(ctx, resume, CallModelInput{Model: "openai/test", Tools: []Tool{tool}, StateAccessor: accessor, ApproveToolCalls: []string{"call_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.Response(ctx); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	if rec.execCnt != 1 || len(rec.mapIn) != 1 {
		rec.mu.Unlock()
		t.Fatalf("execute=%d mapper=%d, want 1/1", rec.execCnt, len(rec.mapIn))
	}
	if rec.mapIn[0].Input.Access != "private" {
		t.Fatalf("mapper input = %+v, want access=private", rec.mapIn[0].Input)
	}
	if out, _ := rec.mapIn[0].Output.(map[string]any); out["secret"] != tmoSecret {
		t.Fatalf("mapper output = %#v", rec.mapIn[0].Output)
	}
	rec.mu.Unlock()
	if resume.calls != 1 {
		t.Fatalf("resume requests = %d, want 1", resume.calls)
	}
	tmoAssertMasked(t, tmoSentOutputs(t, resume))
}
