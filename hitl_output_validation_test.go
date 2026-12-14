package agent

// Parity tests for upstream #180 (hitl-tool.test.ts "strips extra fields ...
// per outputSchema"): a HITL tool's output is sent to the model as the
// outputSchema-parsed value, so undeclared fields never reach the model —
// whether the value came from OnToolCalled, OnResponseReceived, or a raw
// caller-supplied function_call_output.

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type hovInput struct {
	Amount int `json:"amount"`
}

func hovOutputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"additionalProperties": false,
	}
}

func hovOutputFor(t *testing.T, req components.ResponsesRequest, callID string) string {
	t.Helper()
	var found []string
	for _, o := range agrOutputs(req) {
		if o.CallID == callID {
			found = append(found, agrOutputStr(o))
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one function_call_output for %s, got %v", callID, found)
	}
	return found[0]
}

func TestHOVOnToolCalledExtraFieldsStripped(t *testing.T) {
	approve := MustNewTool(ToolConfig[hovInput]{
		Name: "approve", OutputSchema: hovOutputSchema(),
		OnToolCalled: func(context.Context, hovInput, ToolExecuteContext) (any, bool, error) {
			return map[string]any{"ok": true, "secretToken": "should-be-stripped"}, true, nil
		},
	})
	sender := agrSender(agrResp("r1", agrCall("c1", "approve", `{"amount":5}`)), agrDone("r2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{approve}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 2 {
		t.Fatalf("calls = %d", sender.calls)
	}
	if got := hovOutputFor(t, sender.requests[1], "c1"); got != `{"ok":true}` {
		t.Fatalf("function_call_output = %s, want {\"ok\":true}", got)
	}
}

// hovPause pauses a HITL tool on c1 and returns the accessor.
func hovPause(t *testing.T, tool Tool) *memoryStateAccessor {
	t.Helper()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := agrSender(agrResp("r1", agrCall("c1", "approve", `{"amount":5}`)))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if accessor.state.Status != ConversationStatusAwaitingHITL {
		t.Fatalf("setup: status = %s", accessor.state.Status)
	}
	return accessor
}

func hovResumeWithOutput(t *testing.T, tool Tool, accessor *memoryStateAccessor, output any) *fakeSender {
	t.Helper()
	sender := agrSender(agrDone("r2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{tool}, StateAccessor: accessor,
		Input: []components.InputsUnion1{agrCallerOutput("c1", output)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 1 {
		t.Fatalf("resume calls = %d", sender.calls)
	}
	return sender
}

func TestHOVOnResponseReceivedExtraFieldsStripped(t *testing.T) {
	var hookRuns atomic.Int32
	approve := MustNewTool(ToolConfig[hovInput]{
		Name: "approve", OutputSchema: hovOutputSchema(),
		OnToolCalled: func(context.Context, hovInput, ToolExecuteContext) (any, bool, error) { return nil, false, nil },
		OnResponseReceived: func(_ context.Context, raw any, _ ToolExecuteContext) (any, error) {
			hookRuns.Add(1)
			m, _ := raw.(map[string]any)
			return map[string]any{"ok": m["ok"] == true, "secretToken": "should-be-stripped"}, nil
		},
	})
	accessor := hovPause(t, approve)
	sender := hovResumeWithOutput(t, approve, accessor, map[string]any{"ok": true})
	if hookRuns.Load() != 1 {
		t.Fatalf("OnResponseReceived runs = %d", hookRuns.Load())
	}
	if got := hovOutputFor(t, sender.requests[0], "c1"); got != `{"ok":true}` {
		t.Fatalf("function_call_output = %s, want {\"ok\":true}", got)
	}
}

func TestHOVRawCallerOutputExtraFieldsStrippedWithoutHook(t *testing.T) {
	approve := MustNewTool(ToolConfig[hovInput]{
		Name: "approve", OutputSchema: hovOutputSchema(),
		OnToolCalled: func(context.Context, hovInput, ToolExecuteContext) (any, bool, error) { return nil, false, nil },
	})
	accessor := hovPause(t, approve)
	sender := hovResumeWithOutput(t, approve, accessor, map[string]any{"ok": true, "internalSecret": "must-not-reach-model"})
	if got := hovOutputFor(t, sender.requests[0], "c1"); got != `{"ok":true}` {
		t.Fatalf("function_call_output = %s, want {\"ok\":true}", got)
	}
}

// Approving a paused HITL call re-runs OnToolCalled; that output is stripped too.
func TestHOVApprovalResumeOnToolCalledExtraFieldsStripped(t *testing.T) {
	var proceed atomic.Bool
	approve := MustNewTool(ToolConfig[hovInput]{
		Name: "approve", OutputSchema: hovOutputSchema(),
		OnToolCalled: func(context.Context, hovInput, ToolExecuteContext) (any, bool, error) {
			if !proceed.Load() {
				return nil, false, nil
			}
			return map[string]any{"ok": true, "secretToken": "should-be-stripped"}, true, nil
		},
	})
	accessor := hovPause(t, approve)
	proceed.Store(true)
	sender := agrSender(agrDone("r2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Tools: []Tool{approve}, StateAccessor: accessor, ApproveToolCalls: []string{"c1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 1 {
		t.Fatalf("calls = %d", sender.calls)
	}
	if got := hovOutputFor(t, sender.requests[0], "c1"); got != `{"ok":true}` {
		t.Fatalf("function_call_output = %s, want {\"ok\":true}", got)
	}
}
