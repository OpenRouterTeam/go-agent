package agent

// Parity tests for upstream #178 run cancellation
// (tests/unit/run-cancellation.test.ts): the caller's context bounds the
// run, and RequestTimeout bounds each request with a fresh budget.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
)

// rcSender delegates each SendResponse to fn with the dispatch ctx, so a
// test can block on the ctx the engine handed to the transport.
type rcSender struct {
	mu        sync.Mutex
	calls     int
	deadlines []bool
	fn        func(ctx context.Context, n int) (*operations.CreateResponsesResponse, error)
}

func (s *rcSender) SendResponse(ctx context.Context, _ components.ResponsesRequest, _ *components.MetadataLevel, _ ...operations.Option) (*operations.CreateResponsesResponse, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	_, has := ctx.Deadline()
	s.deadlines = append(s.deadlines, has)
	s.mu.Unlock()
	return s.fn(ctx, n)
}

func (s *rcSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func rcResult(r components.OpenResponsesResult) *operations.CreateResponsesResponse {
	created := operations.CreateCreateResponsesResponseOpenResponsesResult(r)
	return &created
}

type rcEchoInput struct {
	Value string `json:"value"`
}

func rcEchoCall() components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: "resp_tool", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_echo", Name: "echo", Arguments: `{"value":"x"}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func rcEchoTool(onExec func()) Tool {
	return MustNewTool(ToolConfig[rcEchoInput]{Name: "echo", Execute: func(_ context.Context, in rcEchoInput, _ ToolExecuteContext) (any, error) {
		if onExec != nil {
			onExec()
		}
		return map[string]any{"echoed": in.Value}, nil
	}})
}

func TestRunCancellationPreCancelledContextSendsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sender := ncSender(completedResponse("never"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go"})
	if err == nil {
		_, err = result.Text(context.Background())
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if sender.calls != 0 {
		t.Fatalf("a pre-cancelled run dispatched %d requests", sender.calls)
	}
}

// Upstream rejects with the abort *reason*; Go's analog is context.Cause.
func TestRunCancellationPreservesCancelCause(t *testing.T) {
	reason := errors.New("cancelled before start")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(reason)
	sender := ncSender(completedResponse("never"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go"})
	if err == nil {
		_, err = result.Text(context.Background())
	}
	if !errors.Is(err, reason) {
		t.Fatalf("err = %v, want the cancel cause %q", err, reason)
	}
	if sender.calls != 0 {
		t.Fatalf("dispatched %d requests", sender.calls)
	}
}

func TestRunCancellationBetweenRequestsStopsLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &rcSender{fn: func(ctx context.Context, n int) (*operations.CreateResponsesResponse, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return rcResult(rcEchoCall()), nil
	}}
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{rcEchoTool(cancel)}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = result.Text(context.Background())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if sender.count() != 1 {
		t.Fatalf("requests = %d, want only the initial request", sender.count())
	}
}

func TestRunCancellationMidRequestCancelsDispatchContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inflight := make(chan struct{})
	sender := &rcSender{fn: func(dctx context.Context, n int) (*operations.CreateResponsesResponse, error) {
		close(inflight)
		<-dctx.Done()
		return nil, dctx.Err()
	}}
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go"})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := result.Text(context.Background())
		errc <- err
	}()
	tcAwait(t, inflight, "request dispatch")
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(tcWait):
		t.Fatal("run did not stop after mid-request cancel")
	}
}

func TestRunCancellationModelResultCancelStopsInflightRequest(t *testing.T) {
	inflight := make(chan struct{})
	sender := &rcSender{fn: func(dctx context.Context, n int) (*operations.CreateResponsesResponse, error) {
		close(inflight)
		<-dctx.Done()
		return nil, dctx.Err()
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go"})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := result.Text(context.Background())
		errc <- err
	}()
	tcAwait(t, inflight, "request dispatch")
	result.Cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("a cancelled run must surface an error")
		}
	case <-time.After(tcWait):
		t.Fatal("Cancel did not stop the in-flight request")
	}
}

func TestRunCancellationRequestTimeoutBoundsEachRequest(t *testing.T) {
	sender := &rcSender{fn: func(dctx context.Context, n int) (*operations.CreateResponsesResponse, error) {
		<-dctx.Done() // hung provider: only the request timeout can end this
		return nil, dctx.Err()
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", RequestTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = result.Text(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestRunCancellationRequestTimeoutIsPerDispatch(t *testing.T) {
	// Each request takes ~60% of the budget: a shared per-run timer would
	// fire during request 2; per-dispatch timers never do.
	const budget = 150 * time.Millisecond
	const work = 90 * time.Millisecond
	sender := &rcSender{fn: func(dctx context.Context, n int) (*operations.CreateResponsesResponse, error) {
		select {
		case <-time.After(work):
		case <-dctx.Done():
			return nil, dctx.Err()
		}
		if n == 1 {
			return rcResult(rcEchoCall()), nil
		}
		return rcResult(completedResponse("done")), nil
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "go", Tools: []Tool{rcEchoTool(nil)}, RequestTimeout: budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := result.Text(context.Background())
	if err != nil {
		t.Fatalf("per-dispatch timeout fired across turns: %v", err)
	}
	if text != "done" || sender.count() != 2 {
		t.Fatalf("text=%q requests=%d", text, sender.count())
	}
	sender.mu.Lock()
	defer sender.mu.Unlock()
	for i, has := range sender.deadlines {
		if !has {
			t.Fatalf("request %d dispatch ctx carries no deadline", i)
		}
	}
}

func TestRunCancellationNoRequestTimeoutMeansNoDeadline(t *testing.T) {
	sender := &rcSender{fn: func(context.Context, int) (*operations.CreateResponsesResponse, error) {
		return rcResult(completedResponse("ok")), nil
	}}
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.deadlines) != 1 || sender.deadlines[0] {
		t.Fatalf("deadlines = %v, want one request without a deadline", sender.deadlines)
	}
}
