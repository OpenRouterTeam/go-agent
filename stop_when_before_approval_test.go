package agent

// Parity tests ported from upstream tests/unit/stop-when-before-approval.test.ts
// (#143): stopWhen is evaluated before the approval check on the first
// response, so an auto-executable sibling of a gated call does not run when
// the stop condition is already met and AllowFinalResponse is false.

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
)

type swbaInput struct {
	V string `json:"v"`
}

func swbaTools(autoRuns, gatedRuns *atomic.Int32) []Tool {
	outSchema := map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}
	auto := MustNewTool(ToolConfig[swbaInput]{Name: "auto", OutputSchema: outSchema, Execute: func(context.Context, swbaInput, ToolExecuteContext) (any, error) {
		autoRuns.Add(1)
		return map[string]any{"ok": true}, nil
	}})
	gated := MustNewTool(ToolConfig[swbaInput]{Name: "gated", OutputSchema: outSchema, RequireApproval: true, Execute: func(context.Context, swbaInput, ToolExecuteContext) (any, error) {
		gatedRuns.Add(1)
		return map[string]any{"ok": true}, nil
	}})
	return []Tool{auto, gated}
}

func swbaSender() *fakeSender {
	return agrSender(agrResp("resp_1",
		agrCall("call_auto", "auto", `{"v":"x"}`),
		agrCall("call_gated", "gated", `{"v":"x"}`),
	))
}

func swbaPendingIDs(s ConversationState) []string {
	var ids []string
	for _, c := range s.PendingToolCalls {
		ids = append(ids, callKey(c))
	}
	return ids
}

func TestStopWhenMetBeforeApprovalSkipsAutoSibling(t *testing.T) {
	var autoRuns, gatedRuns atomic.Int32
	sender := swbaSender()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "go", Tools: swbaTools(&autoRuns, &gatedRuns), StateAccessor: accessor,
		StopWhen:           []StopCondition{func(context.Context, []StepResult) (bool, error) { return true, nil }},
		AllowFinalResponse: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())

	if autoRuns.Load() != 0 || gatedRuns.Load() != 0 {
		t.Fatalf("auto runs=%d gated runs=%d; want 0, 0", autoRuns.Load(), gatedRuns.Load())
	}
	if sender.calls != 1 {
		t.Fatalf("requests = %d, want 1", sender.calls)
	}
	saved := accessor.state
	if saved.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", saved.Status)
	}
	if ids := swbaPendingIDs(saved); !reflect.DeepEqual(ids, []string{"call_gated"}) {
		t.Fatalf("pending = %v, want [call_gated]", ids)
	}
	want := []UnsentToolResult{{CallID: "call_auto", Name: "auto", Output: nil, Error: "Tool execution skipped: stop condition met"}}
	if !reflect.DeepEqual(saved.UnsentToolResults, want) {
		t.Fatalf("unsent = %#v, want %#v", saved.UnsentToolResults, want)
	}
	if ok, _ := res.RequiresApproval(context.Background()); !ok {
		t.Fatalf("RequiresApproval must be true")
	}

	// The skipped sibling's output is sent with the approval resume.
	resumeSender := agrSender(agrDone("resp_2", "Done."))
	resumed, err := CallModel(context.Background(), resumeSender, CallModelInput{
		Model: "test-model", Tools: swbaTools(&autoRuns, &gatedRuns), StateAccessor: accessor, ApproveToolCalls: []string{"call_gated"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if autoRuns.Load() != 0 || gatedRuns.Load() != 1 {
		t.Fatalf("after resume: auto runs=%d gated runs=%d; want 0, 1", autoRuns.Load(), gatedRuns.Load())
	}
	ids := map[string]bool{}
	for _, o := range agrOutputs(resumeSender.requests[0]) {
		ids[o.CallID] = true
	}
	if !ids["call_auto"] || !ids["call_gated"] {
		t.Fatalf("resume request must carry outputs for both calls, got %v", ids)
	}
}

func TestStopWhenNotMetStillRunsAutoSibling(t *testing.T) {
	var autoRuns, gatedRuns atomic.Int32
	sender := swbaSender()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	res, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "test-model", Input: "go", Tools: swbaTools(&autoRuns, &gatedRuns), StateAccessor: accessor,
		StopWhen:           []StopCondition{func(context.Context, []StepResult) (bool, error) { return false, nil }},
		AllowFinalResponse: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if autoRuns.Load() != 1 || gatedRuns.Load() != 0 {
		t.Fatalf("auto runs=%d gated runs=%d; want 1, 0", autoRuns.Load(), gatedRuns.Load())
	}
	saved := accessor.state
	if saved.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s", saved.Status)
	}
	if ids := swbaPendingIDs(saved); !reflect.DeepEqual(ids, []string{"call_gated"}) {
		t.Fatalf("pending = %v", ids)
	}
	if len(saved.UnsentToolResults) != 1 || saved.UnsentToolResults[0].CallID != "call_auto" || saved.UnsentToolResults[0].Error != "" {
		t.Fatalf("unsent = %#v, want the executed call_auto result", saved.UnsentToolResults)
	}
}
