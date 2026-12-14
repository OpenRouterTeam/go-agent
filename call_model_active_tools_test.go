package agent

// Parity tests for upstream #31 (tests/unit/call-model-active-tools.test.ts):
// ActiveTools narrows the client tools sent and executable; server tools are
// always kept; nil means no filter; an all-filtering list omits `tools`.

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type catEmpty struct{}

func catTool(name string, runs *int32) Tool {
	return MustNewTool(ToolConfig[catEmpty]{Name: name, Execute: func(context.Context, catEmpty, ToolExecuteContext) (any, error) {
		if runs != nil {
			atomic.AddInt32(runs, 1)
		}
		return map[string]any{"ok": true}, nil
	}})
}

// catWireToolNames returns the `name` of every tool in the serialized request
// (server tools have none and are reported by their `type`).
func catWireToolNames(t *testing.T, req components.ResponsesRequest) []string {
	t.Helper()
	var names []string
	for _, tl := range req.Tools {
		b, err := json.Marshal(tl)
		if err != nil {
			t.Fatalf("marshal tool: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if n, ok := m["name"].(string); ok {
			names = append(names, n)
		} else {
			names = append(names, "type:"+m["type"].(string))
		}
	}
	return names
}

func catRun(t *testing.T, tools []Tool, active []string) *fakeSender {
	t.Helper()
	sender := ncSender(completedResponse("ok"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: tools, ActiveTools: active})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	return sender
}

func TestActiveToolsSendsOnlyActiveTools(t *testing.T) {
	sender := catRun(t, []Tool{catTool("a", nil), catTool("b", nil)}, []string{"a"})
	if got := catWireToolNames(t, sender.requests[0]); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("tools = %v, want [a]", got)
	}
}

func TestActiveToolsIgnoresUnknownNames(t *testing.T) {
	sender := catRun(t, []Tool{catTool("a", nil), catTool("b", nil)}, []string{"a", "missing"})
	if got := catWireToolNames(t, sender.requests[0]); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("tools = %v, want [a]", got)
	}
}

func TestActiveToolsNilMeansNoFilter(t *testing.T) {
	sender := catRun(t, []Tool{catTool("a", nil), catTool("b", nil)}, nil)
	if got := catWireToolNames(t, sender.requests[0]); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("tools = %v, want [a b]", got)
	}
}

func TestActiveToolsKeepsServerTools(t *testing.T) {
	srv := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	sender := catRun(t, []Tool{catTool("a", nil), srv, catTool("b", nil)}, []string{"b"})
	got := catWireToolNames(t, sender.requests[0])
	if len(got) != 2 || got[1] != "b" || got[0] == "a" {
		t.Fatalf("tools = %v, want [<server tool> b]", got)
	}
}

func TestActiveToolsFilteredBackgroundToolHidesTaskHelper(t *testing.T) {
	bg := MustNewTool(ToolConfig[catEmpty]{
		Name: "background", Lifecycle: ToolLifecycleBackground,
		OutputSchema: map[string]any{"type": "object"},
		Run: func(context.Context, catEmpty, ToolRunContext) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})
	sender := catRun(t, []Tool{bg, catTool("a", nil)}, []string{"a"})
	if got := catWireToolNames(t, sender.requests[0]); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("tools = %v, want [a] (no task helper)", got)
	}
}

func catAssertNoToolsKey(t *testing.T, req components.ResponsesRequest) {
	t.Helper()
	if len(req.Tools) != 0 {
		t.Fatalf("request carries %d tools, want none", len(req.Tools))
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["tools"]; ok {
		t.Fatalf("request must omit the tools key, got %s", b)
	}
}

func TestActiveToolsEmptyOmitsToolsKey(t *testing.T) {
	sender := catRun(t, []Tool{catTool("a", nil), catTool("b", nil)}, []string{})
	catAssertNoToolsKey(t, sender.requests[0])
	sender2 := catRun(t, []Tool{catTool("a", nil), catTool("b", nil)}, []string{"missing"})
	catAssertNoToolsKey(t, sender2.requests[0])
	sender3 := catRun(t, []Tool{}, nil)
	catAssertNoToolsKey(t, sender3.requests[0])
}

func TestActiveToolsFilteredToolIsNotExecuted(t *testing.T) {
	ctx := context.Background()
	var aRuns, bRuns int32
	call := components.OpenResponsesResult{
		ID: "resp_1", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_b", Name: "b", Arguments: `{}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	sender := ncSender(call, completedResponse("should not be requested"))
	result, err := CallModel(ctx, sender, CallModelInput{
		Model: "openai/test", Input: "hi", Tools: []Tool{catTool("a", &aRuns), catTool("b", &bRuns)},
		ActiveTools: []string{"a"}, StateAccessor: accessor,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = result.Response(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
	if atomic.LoadInt32(&bRuns) != 0 || atomic.LoadInt32(&aRuns) != 0 {
		t.Fatalf("a filtered-out tool must not execute: a=%d b=%d", aRuns, bRuns)
	}
	if sender.calls != 1 {
		t.Fatalf("requests = %d, want 1", sender.calls)
	}
	if accessor.state.Status != ConversationStatusAwaitingClientTools {
		t.Fatalf("status = %s, want awaiting_client_tools", accessor.state.Status)
	}
}
