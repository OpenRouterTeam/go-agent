package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// Parity tests for upstream tests/unit/agent-tool.test.ts.

type agtTopic struct {
	Topic string `json:"topic"`
}

var agtTextSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"text": map[string]any{"type": "string"}},
	"required":   []any{"text"},
}

type agtQuery struct {
	Q string `json:"q"`
}

// agtRouter is upstream routeByModel: ONE shared sender across parent and
// child runs, discriminated by request model.
type agtRouter struct {
	*atpSender
	mu       sync.Mutex
	parentN  int
	childN   int
	parentRq []components.ResponsesRequest
	childRq  []components.ResponsesRequest
}

func newAgtRouter(parent func(n int, req components.ResponsesRequest) components.OpenResponsesResult, child func(n int, req components.ResponsesRequest) components.OpenResponsesResult) *agtRouter {
	r := &agtRouter{}
	r.atpSender = &atpSender{handler: func(_ int, req components.ResponsesRequest) components.OpenResponsesResult {
		r.mu.Lock()
		if req.Model != nil && *req.Model == "child-model" {
			r.childN++
			n := r.childN
			r.childRq = append(r.childRq, req)
			r.mu.Unlock()
			return child(n, req)
		}
		r.parentN++
		n := r.parentN
		r.parentRq = append(r.parentRq, req)
		r.mu.Unlock()
		return parent(n, req)
	}}
	return r
}

func (r *agtRouter) parentRequests() []components.ResponsesRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]components.ResponsesRequest{}, r.parentRq...)
}

func (r *agtRouter) childRequests() []components.ResponsesRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]components.ResponsesRequest{}, r.childRq...)
}

func agtChildSearch() *TypedTool[agtQuery] {
	return MustNewTool(ToolConfig[agtQuery]{
		Name: "child_search",
		Execute: func(ctx context.Context, in agtQuery, _ ToolExecuteContext) (any, error) {
			return map[string]any{"found": "results for " + in.Q}, nil
		},
	})
}

func agtResearcher(t *testing.T, result func(context.Context, *ModelResult) (any, error)) *TypedTool[agtTopic] {
	t.Helper()
	tool, err := NewAgentTool(AgentToolConfig[agtTopic]{
		Name:         "research_topic",
		Description:  "Research a topic in the background.",
		OutputSchema: agtTextSchema,
		Grace:        atpDur(0),
		Agent: func(ctx context.Context, p agtTopic, _ ToolExecuteContext) (CallModelInput, error) {
			return CallModelInput{Model: "child-model", Input: "Research: " + p.Topic, Tools: []Tool{agtChildSearch()}}, nil
		},
		Result: result,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tool
}

func agtLastParentEnvelope(t *testing.T, r *agtRouter) map[string]any {
	t.Helper()
	reqs := r.parentRequests()
	envs := atpEnvelopes(atpItems(reqs[len(reqs)-1]))
	if len(envs) != 1 {
		t.Fatalf("last parent request must carry one envelope, got %v", envs)
	}
	return atpParseEnvelopes(t, envs[0])[0]
}

func TestAgentToolRunsChildAndDeliversDefaultText(t *testing.T) {
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			if n == 1 {
				return atpCallResp("p1", atpCall("call_r", "research_topic", `{"topic":"rust"}`))
			}
			return atpTextResp(fmt.Sprintf("p%d", n), "working on it")
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			if n == 1 {
				return atpCallResp("c1", atpCall("cc1", "child_search", `{"q":"rust"}`))
			}
			return atpTextResp("c2", "Rust is a systems language.")
		},
	)
	result, err := CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "research rust", Tools: []Tool{agtResearcher(t, nil)}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := atpToolEvents(t, result)
	child := router.childRequests()
	if len(child) != 2 {
		t.Fatalf("the child must run its own loop (2 child requests), got %d", len(child))
	}
	if texts := atpUserTexts(atpItems(child[0])); len(texts) != 1 || texts[0] != "Research: rust" {
		t.Fatalf("child prompt = %v", texts)
	}
	if out, ok := atpOutputFor(atpItems(child[1]), "cc1"); !ok || !strings.Contains(out, "results for rust") {
		t.Fatalf("child tool must execute in the child loop, got %q", out)
	}
	// The parent never sees child tools.
	for _, req := range router.parentRequests() {
		for _, n := range atpToolNames(req) {
			if n == "child_search" {
				t.Fatalf("child tools must not leak into parent requests")
			}
		}
	}
	env := agtLastParentEnvelope(t, router)
	if env["status"] != "completed" || env["tool"] != "research_topic" || !jsonEqualAny(env["result"], map[string]any{"text": "Rust is a systems language."}) {
		t.Fatalf("envelope mismatch: %v", env)
	}
	started := atpEventsOfType(evs, "tool.async_started")
	if len(started) != 1 || started[0].Mode != string(ToolTaskModeAgent) {
		t.Fatalf("agent tasks start in mode agent, got %+v", started)
	}
	// Each child turn is a task log entry, surfaced as tool.preliminary.
	var turnLogs []any
	for _, ev := range atpEventsOfType(evs, "tool.preliminary") {
		if ev.CallID == "call_r" {
			turnLogs = append(turnLogs, ev.Event)
		}
	}
	if len(turnLogs) != 1 || !jsonEqualAny(turnLogs[0], map[string]any{"turn": 1, "textPreview": "Rust is a systems language."}) {
		t.Fatalf("expected one child turn log {turn:1,textPreview:...}, got %v", turnLogs)
	}
	tasks := result.AsyncTasks()
	if len(tasks) != 1 || tasks[0].Mode != ToolTaskModeAgent || tasks[0].Status != ToolTaskStatusCompleted {
		t.Fatalf("agent task snapshot mismatch: %+v", tasks)
	}
}

func TestAgentToolCustomResultMapper(t *testing.T) {
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			if n == 1 {
				return atpCallResp("p1", atpCall("call_r", "research_topic", `{"topic":"go"}`))
			}
			return atpTextResp(fmt.Sprintf("p%d", n), "ok")
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			return atpTextResp("c1", "Go is simple.")
		},
	)
	tool := agtResearcher(t, func(ctx context.Context, child *ModelResult) (any, error) {
		text, err := child.Text(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"text": "SUMMARY: " + text}, nil
	})
	result, err := CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "research go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	env := agtLastParentEnvelope(t, router)
	if !jsonEqualAny(env["result"], map[string]any{"text": "SUMMARY: Go is simple."}) {
		t.Fatalf("custom mapper result mismatch: %v", env)
	}
}

// A child that pauses (here: an approval-gated tool) fails the task loudly
// — never a partial answer.
func TestAgentToolPausingChildFailsTask(t *testing.T) {
	approvalChild := MustNewTool(ToolConfig[atpEmpty]{
		Name: "child_danger", InputSchema: atpEmptyInputSchema, RequireApproval: true,
		Execute: func(context.Context, atpEmpty, ToolExecuteContext) (any, error) { return "ran", nil },
	})
	manualChild := MustNewTool(ToolConfig[atpEmpty]{Name: "child_manual", InputSchema: atpEmptyInputSchema})
	for _, tc := range []struct {
		name  string
		child Tool
	}{{"approval", approvalChild}, {"manual", manualChild}} {
		t.Run(tc.name, func(t *testing.T) {
			pausing, err := NewAgentTool(AgentToolConfig[atpEmpty]{
				Name: "pausing_agent", InputSchema: atpEmptyInputSchema, OutputSchema: agtTextSchema, Grace: atpDur(0),
				Agent: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (CallModelInput, error) {
					return CallModelInput{Model: "child-model", Input: "do the thing", Tools: []Tool{tc.child}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			router := newAgtRouter(
				func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
					if n == 1 {
						return atpCallResp("p1", atpCall("call_p", "pausing_agent", `{}`))
					}
					return atpTextResp(fmt.Sprintf("p%d", n), "done")
				},
				func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
					return atpCallResp("c1", atpCall("cc1", tc.child.ToolName(), `{}`))
				},
			)
			result, err := CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "go", Tools: []Tool{pausing}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 10 * time.Second}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := result.Text(context.Background()); err != nil {
				t.Fatal(err)
			}
			env := agtLastParentEnvelope(t, router)
			if env["status"] != "failed" || !strings.Contains(fmt.Sprint(env["error"]), "paused") {
				t.Fatalf("a pausing child must fail the task naming the pause, got %v", env)
			}
			if _, ok := env["result"]; ok {
				t.Fatalf("no partial answer may be delivered: %v", env)
			}
		})
	}
}

func TestAgentToolDefinitionValidation(t *testing.T) {
	agent := func(context.Context, atpEmpty, ToolExecuteContext) (CallModelInput, error) {
		return CallModelInput{Model: "child-model", Input: "x"}, nil
	}
	if _, err := NewAgentTool(AgentToolConfig[atpEmpty]{Name: "no_schema", InputSchema: atpEmptyInputSchema, Agent: agent}); err == nil || !strings.Contains(err.Error(), "outputSchema") {
		t.Fatalf("missing OutputSchema must be rejected, got %v", err)
	}
	if _, err := NewAgentTool(AgentToolConfig[atpEmpty]{Name: "shared", InputSchema: atpEmptyInputSchema, OutputSchema: agtTextSchema, Agent: agent}); !errors.Is(err, ErrReservedToolName) {
		t.Fatalf("name shared must be rejected, got %v", err)
	}
	if _, err := NewAgentTool(AgentToolConfig[atpEmpty]{Name: TaskToolName, InputSchema: atpEmptyInputSchema, OutputSchema: agtTextSchema, Agent: agent}); !errors.Is(err, ErrReservedTaskToolName) || !strings.Contains(err.Error(), "reserved for the built-in task-interaction tool") {
		t.Fatalf("name task must be rejected, got %v", err)
	}
	tool, err := NewAgentTool(AgentToolConfig[atpEmpty]{Name: "ok_agent", InputSchema: atpEmptyInputSchema, OutputSchema: agtTextSchema, Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	if tool.ToolLifecycle() != ToolLifecycleBackground || !IsLongRunningTool(tool) {
		t.Fatalf("agent tools are long-running background tools")
	}
}

// SendToTask steers the child: the message lands as a user message in its
// next request.
func TestAgentToolSendToTaskSteersChild(t *testing.T) {
	childTurn1 := make(chan struct{})
	steered := make(chan struct{})
	var result *ModelResult
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			switch n {
			case 1:
				return atpCallResp("p1", atpCall("call_r", "research_topic", `{"topic":"zig"}`))
			case 2:
				task, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusWorking })
				if !ok {
					t.Errorf("agent task never started")
				} else {
					atpWaitNoFatal(t, childTurn1, "child turn 1")
					if sent, err := result.SendToTask(task.TaskID, "focus on comptime"); !sent || err != nil {
						t.Errorf("SendToTask = %v, %v", sent, err)
					}
				}
				close(steered)
				return atpTextResp("p2", "waiting")
			default:
				return atpTextResp(fmt.Sprintf("p%d", n), "done")
			}
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			switch n {
			case 1:
				return atpCallResp("c1", atpCall("cc1", "child_search", `{"q":"zig"}`))
			case 2:
				// Child request 2 was built before the steer; hold the
				// child's second turn until the parent has steered.
				close(childTurn1)
				atpWaitNoFatal(t, steered, "the steer")
				return atpCallResp("c2", atpCall("cc2", "child_search", `{"q":"zig comptime"}`))
			default:
				return atpTextResp("c3", "Zig has comptime.")
			}
		},
	)
	var err error
	result, err = CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "research zig", Tools: []Tool{agtResearcher(t, nil)}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	child := router.childRequests()
	if len(child) != 3 {
		t.Fatalf("expected 3 child requests, got %d", len(child))
	}
	found := false
	for _, s := range atpUserTexts(atpItems(child[2])) {
		if s == "focus on comptime" {
			found = true
		}
	}
	if !found {
		t.Fatalf("steering must land as a user message in the child's next request, got %v", atpUserTexts(atpItems(child[2])))
	}
}

func atpWaitNoFatal(t *testing.T, ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Errorf("timed out waiting for %s", what)
	}
}

func TestAgentToolCancelTaskCancelsChild(t *testing.T) {
	childBlocked := make(chan struct{})
	childCtxDone := make(chan struct{})
	var result *ModelResult
	slowTool := MustNewTool(ToolConfig[atpEmpty]{
		Name: "child_slow", InputSchema: atpEmptyInputSchema,
		Execute: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (any, error) {
			close(childBlocked)
			<-ctx.Done()
			close(childCtxDone)
			return nil, ctx.Err()
		},
	})
	agent, err := NewAgentTool(AgentToolConfig[atpEmpty]{
		Name: "slow_agent", InputSchema: atpEmptyInputSchema, OutputSchema: agtTextSchema, Grace: atpDur(0),
		Agent: func(ctx context.Context, _ atpEmpty, _ ToolExecuteContext) (CallModelInput, error) {
			return CallModelInput{Model: "child-model", Input: "slow", Tools: []Tool{slowTool}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			switch n {
			case 1:
				return atpCallResp("p1", atpCall("call_a", "slow_agent", `{}`))
			case 2:
				atpWaitNoFatal(t, childBlocked, "the child tool to start")
				task, ok := atpWaitTask(result, func(p PendingAsyncTool) bool { return p.Status == ToolTaskStatusWorking })
				if !ok || !result.CancelTask(task.TaskID, "stop researching") {
					t.Errorf("CancelTask must cancel the working agent task")
				}
				return atpTextResp("p2", "ok")
			default:
				return atpTextResp(fmt.Sprintf("p%d", n), "acknowledged")
			}
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			if n == 1 {
				return atpCallResp("c1", atpCall("cc1", "child_slow", `{}`))
			}
			return atpTextResp("c2", "unreachable")
		},
	)
	result, err = CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "go", Tools: []Tool{agent}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	atpWait(t, childCtxDone, "the child's tool context to be cancelled")
	reqs := router.parentRequests()
	var env map[string]any
	for _, req := range reqs {
		if envs := atpEnvelopes(atpItems(req)); len(envs) == 1 {
			env = atpParseEnvelopes(t, envs[0])[0]
		}
	}
	if env == nil || env["status"] != "cancelled" || !strings.Contains(fmt.Sprint(env["error"]), "stop researching") {
		t.Fatalf("expected a cancelled envelope, got %v", env)
	}
}

func TestAgentToolTwoCallsInOneRoundBothDeliver(t *testing.T) {
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			if n == 1 {
				return atpCallResp("p1", atpCall("call_a", "research_topic", `{"topic":"a"}`), atpCall("call_b", "research_topic", `{"topic":"b"}`))
			}
			return atpTextResp(fmt.Sprintf("p%d", n), "done")
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			texts := atpUserTexts(atpItems(req))
			return atpTextResp(fmt.Sprintf("c%d", n), "answer for "+strings.TrimPrefix(texts[0], "Research: "))
		},
	)
	result, err := CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "go", Tools: []Tool{agtResearcher(t, nil)}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 10 * time.Second, MaxDrainTurns: 4}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, req := range router.parentRequests() {
		for _, e := range atpEnvelopes(atpItems(req)) {
			for _, env := range atpParseEnvelopes(t, e) {
				got[fmt.Sprint(env["callId"])] = env["result"]
			}
		}
	}
	if !jsonEqualAny(got["call_a"], map[string]any{"text": "answer for a"}) || !jsonEqualAny(got["call_b"], map[string]any{"text": "answer for b"}) {
		t.Fatalf("both agent calls must deliver, got %v", got)
	}
}

// The child conversation is the agent task's check-in transcript.
func TestAgentToolTranscriptCheck(t *testing.T) {
	childTurnEnded := make(chan struct{})
	releaseChild := make(chan struct{})
	router := newAgtRouter(
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			switch n {
			case 1:
				return atpCallResp("p1", atpCall("call_r", "research_topic", `{"topic":"zig"}`))
			case 2:
				atpWaitNoFatal(t, childTurnEnded, "the child's first turn")
				out, _ := atpOutputFor(atpItems(req), "call_r")
				taskID := ""
				if m := atpDecode(t, out); m != nil {
					taskID = fmt.Sprint(m["taskId"])
				}
				return atpCallResp("p2", atpCall("call_check", TaskToolName, fmt.Sprintf(`{"taskId":%q,"view":"transcript"}`, taskID)))
			default:
				select {
				case <-releaseChild:
				default:
					close(releaseChild)
				}
				return atpTextResp(fmt.Sprintf("p%d", n), "done")
			}
		},
		func(n int, req components.ResponsesRequest) components.OpenResponsesResult {
			switch n {
			case 1:
				return atpCallResp("c1", atpCall("cc1", "child_search", `{"q":"zig"}`))
			case 2:
				// The first child turn (search round) has completed.
				close(childTurnEnded)
				atpWaitNoFatal(t, releaseChild, "release")
				return atpTextResp("c2", "Zig is a language.")
			default:
				return atpTextResp("c3", "x")
			}
		},
	)
	result, err := CallModel(context.Background(), router, CallModelInput{Model: "parent-model", Input: "research zig", Tools: []Tool{agtResearcher(t, nil)}, AsyncTools: &AsyncToolsConfig{DrainTimeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := router.parentRequests()
	if len(reqs) < 3 {
		t.Fatalf("expected at least 3 parent requests, got %d", len(reqs))
	}
	out, ok := atpOutputFor(atpItems(reqs[2]), "call_check")
	if !ok {
		t.Fatalf("check output missing")
	}
	res := atpDecode(t, out)
	tr := fmt.Sprint(res["transcript"])
	if !strings.Contains(tr, "user: Research: zig") || !strings.Contains(tr, "child_search") {
		t.Fatalf("transcript must render the child conversation, got %q", tr)
	}
	if res["mode"] != "agent" || res["status"] != "working" {
		t.Fatalf("status view mismatch: %v", res)
	}
	if _, ok := res["turnsStarted"]; !ok {
		t.Fatalf("agent status view must carry turn extras: %v", res)
	}
}
