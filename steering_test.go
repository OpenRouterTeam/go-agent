package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// Parity tests for upstream tests/unit/steering.test.ts (engine-level
// parts) plus ModelResult.QueueUserMessage.

func TestSteeringSendToTaskDeliversToRunBody(t *testing.T) {
	var mu sync.Mutex
	var received []any
	gotMessage := make(chan struct{})
	release := make(chan struct{})
	steerable := MustNewTool(ToolConfig[atpEmpty]{
		Name: "steerable", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleBackground, OutputSchema: atpOKSchema, Grace: atpDur(0),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			rc.OnMessage(func(msg any) {
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()
				close(gotMessage)
			})
			<-release
			return map[string]any{"ok": true}, nil
		},
	})
	var result *ModelResult
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_s", "steerable", `{}`))
		case 2:
			task, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusWorking })
			if !ok {
				t.Errorf("task never started")
			} else {
				sent, err := result.SendToTask(task.TaskID, "prioritize accuracy")
				if err != nil || !sent {
					t.Errorf("SendToTask = %v, %v; want true, nil", sent, err)
				}
			}
			// Only settle the work AFTER the steering message landed.
			select {
			case <-gotMessage:
			case <-time.After(5 * time.Second):
				t.Errorf("steering message never delivered")
			}
			close(release)
			return atpTextResp("resp_2", "done")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	var err error
	result, err = CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{steerable}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 || received[0] != "prioritize accuracy" {
		t.Fatalf("received = %v", received)
	}
}

// Messages sent before the run body registers OnMessage are queued and
// flushed, in order, on registration.
func TestSteeringSendToTaskQueuedUntilRegistered(t *testing.T) {
	var mu sync.Mutex
	var received []any
	register := make(chan struct{})
	registered := make(chan struct{})
	release := make(chan struct{})
	steerable := MustNewTool(ToolConfig[atpEmpty]{
		Name: "late_listener", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleBackground, OutputSchema: atpOKSchema, Grace: atpDur(0),
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			<-register
			rc.OnMessage(func(msg any) {
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()
			})
			close(registered)
			<-release
			return map[string]any{"ok": true}, nil
		},
	})
	var result *ModelResult
	sender := &atpSender{handler: func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
		switch n {
		case 1:
			return atpCallResp("resp_1", atpCall("call_s", "late_listener", `{}`))
		case 2:
			task, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusWorking })
			if !ok {
				t.Errorf("task never started")
			} else {
				for _, m := range []string{"first", "second"} {
					if sent, err := result.SendToTask(task.TaskID, m); err != nil || !sent {
						t.Errorf("SendToTask(%q) = %v, %v", m, sent, err)
					}
				}
			}
			close(register)
			select {
			case <-registered:
			case <-time.After(5 * time.Second):
				t.Errorf("handler never registered")
			}
			close(release)
			return atpTextResp("resp_2", "done")
		default:
			return atpTextResp("resp_3", "done")
		}
	}}
	var err error
	result, err = CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{steerable}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != "first" || received[1] != "second" {
		t.Fatalf("queued messages must flush in order on registration, got %v", received)
	}
}

func TestSteeringSendToTaskUnknownTask(t *testing.T) {
	noop := MustNewTool(ToolConfig[atpEmpty]{
		Name: "noop", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleBackground, OutputSchema: atpOKSchema,
		Run: func(context.Context, atpEmpty, ToolRunContext) (any, error) { return map[string]any{"ok": true}, nil },
	})
	result, err := CallModel(context.Background(), atpFake(atpTextResp("resp_1", "no tools")), CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{noop}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent, err := result.SendToTask("task_nope", "hello"); sent || err != nil {
		t.Fatalf("unknown task must return false, nil; got %v, %v", sent, err)
	}
	if result.CancelTask("task_nope", "") {
		t.Fatalf("CancelTask on an unknown task must return false")
	}
}

func TestSteeringSendToDeferredTaskNotSteerable(t *testing.T) {
	deferred := MustNewTool(ToolConfig[atpEmpty]{
		Name: "external_job", InputSchema: atpEmptyInputSchema, Lifecycle: ToolLifecycleDeferred, OutputSchema: atpOKSchema,
		Run: func(ctx context.Context, _ atpEmpty, rc ToolRunContext) (any, error) {
			h, err := rc.Defer("ext_1")
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	})
	result, err := CallModel(context.Background(), atpFake(atpCallResp("resp_1", atpCall("call_d", "external_job", `{}`))), CallModelInput{Model: "openai/test", Input: "start", Tools: []Tool{deferred}})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := result.State(context.Background()); st.Status != ConversationStatusAwaitingAsyncTools {
		t.Fatalf("expected async pause, got %s", st.Status)
	}
	sent, err := result.SendToTask("ext_1", "hurry")
	if sent || !errors.Is(err, ErrDeferredTaskNotSteerable) {
		t.Fatalf("SendToTask on a deferred task must return false + ErrDeferredTaskNotSteerable, got %v, %v", sent, err)
	}
	if !strings.Contains(err.Error(), "ext_1") {
		t.Fatalf("error must name the task: %v", err)
	}
	tasks := result.AsyncTasks()
	if len(tasks) != 1 || tasks[0].Mode != ToolTaskModeDefer || tasks[0].TaskID != "ext_1" {
		t.Fatalf("AsyncTasks must list the deferred task, got %+v", tasks)
	}
}

// QueueUserMessage text is injected as a user message on the next request
// (at the next safe turn boundary — after the round is fully paired).
func TestSteeringQueueUserMessageInjectedOnNextRequest(t *testing.T) {
	var result *ModelResult
	lookup := MustNewTool(ToolConfig[atpEmpty]{
		Name: "lookup", InputSchema: atpEmptyInputSchema,
		Execute: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (any, error) {
			result.QueueUserMessage("please also check the weather")
			return "looked up", nil
		},
	})
	sender := atpFake(atpCallResp("resp_1", atpCall("call_l", "lookup", `{}`)), atpTextResp("resp_2", "done"))
	var err error
	result, err = CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{lookup}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 2 {
		t.Fatalf("expected 2 requests, got %d", sender.calls)
	}
	if texts := atpUserTexts(atpItems(sender.requests[0])); len(texts) != 1 || texts[0] != "hi" {
		t.Fatalf("first request must only carry the prompt, got %v", texts)
	}
	items := atpItems(sender.requests[1])
	texts := atpUserTexts(items)
	found := false
	for _, s := range texts {
		if s == "please also check the weather" {
			found = true
		}
	}
	if !found {
		t.Fatalf("queued user message must ride the next request, got %v", texts)
	}
	if _, ok := atpOutputFor(items, "call_l"); !ok {
		t.Fatalf("the round's output must still be present")
	}
	state, _ := result.State(context.Background())
	if got := atpUserTexts(state.Messages); len(got) < 2 || got[1] != "please also check the weather" {
		t.Fatalf("queued message must persist into history, got %v", got)
	}
}
