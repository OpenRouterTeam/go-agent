package agent

// Parity tests for upstream #178 tool cancellation
// (tests/unit/tool-cancellation.test.ts): per-tool / run-level timeouts
// produce a `Tool "x" timed out after Nms` output and cancel the tool's
// context; run cancellation and ModelResult.Cancel reach in-flight tools.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

const tcWait = 5 * time.Second

type tcEmpty struct{}

func tcCallResponse(id, callID, name string) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: id, Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: callID, Name: name, Arguments: `{}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func tcTextResponse(id, text string) components.OpenResponsesResult {
	r := completedResponse(text)
	r.ID = id
	return r
}

// tcOutputFor returns the raw output string sent for callID in req.
func tcOutputFor(t *testing.T, req components.ResponsesRequest, callID string) string {
	t.Helper()
	for _, item := range requestInputItems(req.Input) {
		if item.FunctionCallOutputItem != nil && item.FunctionCallOutputItem.CallID == callID {
			if s := item.FunctionCallOutputItem.Output.Str; s != nil {
				return *s
			}
			b, _ := json.Marshal(item.FunctionCallOutputItem.Output)
			return string(b)
		}
	}
	t.Fatalf("no function_call_output for %s in request", callID)
	return ""
}

func tcAssertTimeoutOutput(t *testing.T, out, tool string, ms int) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("timeout output is not a JSON object: %q", out)
	}
	want := `Tool "` + tool + `" timed out after ` + tcItoa(ms) + `ms`
	if decoded["error"] != want {
		t.Fatalf("timeout output error = %v, want %q (output %s)", decoded["error"], want, out)
	}
}

func tcItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func tcAwait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(tcWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestToolCancellationDefaultContextLiveAndCallID(t *testing.T) {
	type seen struct {
		err    error
		callID string
	}
	got := make(chan seen, 1)
	probe := MustNewTool(ToolConfig[tcEmpty]{Name: "probe", Execute: func(ctx context.Context, _ tcEmpty, ec ToolExecuteContext) (any, error) {
		got <- seen{ctx.Err(), ec.CallID}
		return map[string]any{"ok": true}, nil
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_1", "probe"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{probe}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := <-got
	if s.err != nil || s.callID != "call_1" {
		t.Fatalf("tool ctx err=%v callID=%q, want nil/call_1", s.err, s.callID)
	}
}

func TestToolCancellationPerToolTimeout(t *testing.T) {
	aborted := make(chan error, 1)
	slow := MustNewTool(ToolConfig[tcEmpty]{Name: "slow", Timeout: 20 * time.Millisecond, Execute: func(ctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
		<-ctx.Done()
		aborted <- context.Cause(ctx)
		return map[string]any{"ok": true}, nil
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_slow", "slow"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{slow}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := result.Response(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "resp_2" {
		t.Fatalf("loop must continue after a timeout; final = %s", resp.ID)
	}
	select {
	case cause := <-aborted:
		if !IsToolTimeout(cause) {
			t.Fatalf("tool ctx cause = %v, want a tool timeout", cause)
		}
	case <-time.After(tcWait):
		t.Fatal("tool ctx was never cancelled")
	}
	tcAssertTimeoutOutput(t, tcOutputFor(t, sender.requests[1], "call_slow"), "slow", 20)
}

func TestToolCancellationRunLevelTimeoutDefault(t *testing.T) {
	aborted := make(chan struct{})
	slow := MustNewTool(ToolConfig[tcEmpty]{Name: "slow", Execute: func(ctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
		<-ctx.Done()
		close(aborted)
		return "late", nil
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_slow", "slow"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{slow}, ToolTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	tcAwait(t, aborted, "tool ctx cancellation")
	tcAssertTimeoutOutput(t, tcOutputFor(t, sender.requests[1], "call_slow"), "slow", 20)
}

func TestToolCancellationToolTimeoutOverridesRunDefault(t *testing.T) {
	fast := MustNewTool(ToolConfig[tcEmpty]{Name: "fast", Timeout: 10 * time.Second, Execute: func(ctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]any{"ok": true}, nil
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_fast", "fast"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{fast}, ToolTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out := tcOutputFor(t, sender.requests[1], "call_fast"); !strings.Contains(out, `"ok":true`) {
		t.Fatalf("tool-level timeout should win; output = %s", out)
	}
}

func TestToolCancellationParentContextCancelAbortsTool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	sawAbort := make(chan struct{})
	waiting := MustNewTool(ToolConfig[tcEmpty]{Name: "waiting", Execute: func(tctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
		close(started)
		<-tctx.Done()
		close(sawAbort)
		return nil, errors.New("aborted")
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_w", "waiting"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{waiting}})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := result.Response(context.Background())
		errc <- err
	}()
	tcAwait(t, started, "tool start")
	cancel()
	tcAwait(t, sawAbort, "tool ctx abort")
	if err := <-errc; err == nil {
		t.Fatal("a cancelled run must surface an error")
	}
	if sender.calls != 1 {
		t.Fatalf("no follow-up may be sent after cancellation, got %d requests", sender.calls)
	}
}

func TestToolCancellationModelResultCancelAbortsTool(t *testing.T) {
	started := make(chan struct{})
	sawAbort := make(chan struct{})
	hanging := MustNewTool(ToolConfig[tcEmpty]{Name: "hanging", Execute: func(tctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
		close(started)
		<-tctx.Done()
		close(sawAbort)
		return nil, errors.New("cancelled")
	}})
	sender := ncSender(tcCallResponse("resp_1", "call_h", "hanging"), tcTextResponse("resp_2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{hanging}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = result.Response(context.Background())
		close(done)
	}()
	tcAwait(t, started, "tool start")
	result.Cancel()
	tcAwait(t, sawAbort, "tool ctx abort after Cancel")
	tcAwait(t, done, "run to finish after Cancel")
}

func TestToolCancellationTimeoutOnApprovalResume(t *testing.T) {
	for _, tc := range []struct {
		name        string
		toolTimeout time.Duration
		runTimeout  time.Duration
	}{
		{"per-tool", 20 * time.Millisecond, 0},
		{"run-level", 0, 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			aborted := make(chan struct{})
			slow := MustNewTool(ToolConfig[tcEmpty]{Name: "slow_approved", RequireApproval: true, Timeout: tc.toolTimeout, Execute: func(tctx context.Context, _ tcEmpty, _ ToolExecuteContext) (any, error) {
				<-tctx.Done()
				close(aborted)
				return nil, context.Cause(tctx)
			}})
			accessor := &memoryStateAccessor{state: CreateInitialState()}
			first, err := CallModel(ctx, ncSender(tcCallResponse("resp_1", "call_appr_1", "slow_approved")), CallModelInput{
				Model: "openai/test", Input: "go", Tools: []Tool{slow}, StateAccessor: accessor, ToolTimeout: tc.runTimeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			pending, _ := first.PendingToolCalls(ctx)
			if len(pending) != 1 || pending[0].CallID != "call_appr_1" {
				t.Fatalf("pending = %+v", pending)
			}
			resumeSender := ncSender(tcTextResponse("resp_2", "timed out on resume"))
			resumed, err := CallModel(ctx, resumeSender, CallModelInput{
				Model: "openai/test", Tools: []Tool{slow}, StateAccessor: accessor, ToolTimeout: tc.runTimeout,
				ApproveToolCalls: []string{"call_appr_1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			text, err := resumed.Text(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if text != "timed out on resume" {
				t.Fatalf("text = %q", text)
			}
			tcAwait(t, aborted, "tool ctx abort on resume")
			out := tcOutputFor(t, resumeSender.requests[0], "call_appr_1")
			if !strings.Contains(out, `timed out after 20ms`) {
				t.Fatalf("resume output = %s, want timed out after 20ms", out)
			}
		})
	}
}
