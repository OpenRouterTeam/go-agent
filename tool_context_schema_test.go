package agent

// Parity tests for upstream #161 (tool-context.test.ts / shared-context.test.ts
// deltas): ContextSchema / SharedContextSchema validate context writes, and
// #91: ToolExecuteContext.Turn.ToolCall carries the executed call.

import (
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type tcsEmpty struct{}

func tcsCallResponse(name, args string) components.OpenResponsesResult {
	return components.OpenResponsesResult{
		ID: "resp_1", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			ID: tcsPtr("fc_1"), CallID: "call_1", Name: name, Arguments: args, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
}

func tcsPtr(s string) *string { return &s }

// tcsRun executes one call to tool and returns the final context snapshot.
func tcsRun(t *testing.T, tool Tool, in CallModelInput) map[string]map[string]any {
	t.Helper()
	ctx := context.Background()
	sender := ncSender(tcsCallResponse(tool.ToolName(), `{}`), completedResponse("done"))
	in.Model = "openai/test"
	in.Input = "go"
	in.Tools = []Tool{tool}
	result, err := CallModel(ctx, sender, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	ch, wait := result.ContextUpdates(ctx)
	var last map[string]map[string]any
	for snap := range ch {
		last = snap
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	return last
}

type tcsObs struct {
	mu   sync.Mutex
	errs map[string]error
	seen map[string]map[string]any
}

func newTcsObs() *tcsObs {
	return &tcsObs{errs: map[string]error{}, seen: map[string]map[string]any{}}
}

func (o *tcsObs) put(step string, err error, view map[string]any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.errs[step] = err
	o.seen[step] = view
}

func (o *tcsObs) get(step string) (map[string]any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seen[step], o.errs[step]
}

var tcsCountSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"count": map[string]any{"type": "number"}, "apiKey": map[string]any{"type": "string"}},
}

func TestToolContextSchemaRejectsInvalidSetContext(t *testing.T) {
	obs := newTcsObs()
	tool := MustNewTool(ToolConfig[tcsEmpty]{
		Name: "my_tool", ContextSchema: tcsCountSchema,
		Execute: func(_ context.Context, _ tcsEmpty, ec ToolExecuteContext) (any, error) {
			err := ec.SetContext(map[string]any{"count": "not a number"})
			obs.put("set-invalid", err, ec.LocalContext())
			err = ec.MergeContext(map[string]any{"count": "still not"})
			obs.put("merge-invalid", err, ec.LocalContext())
			err = ec.MergeContext(map[string]any{"count": 5})
			obs.put("merge-valid", err, ec.LocalContext())
			return "ok", nil
		},
	})
	snap := tcsRun(t, tool, CallModelInput{Context: ContextInput{"my_tool": {"count": 0}}})

	for _, step := range []string{"set-invalid", "merge-invalid"} {
		view, err := obs.get(step)
		if err == nil {
			t.Fatalf("%s: invalid update must return an error", step)
		}
		if !reflect.DeepEqual(view, map[string]any{"count": 0}) {
			t.Fatalf("%s: stored context changed to %#v", step, view)
		}
	}
	if view, err := obs.get("merge-valid"); err != nil || !reflect.DeepEqual(view, map[string]any{"count": 5}) {
		t.Fatalf("merge-valid: err=%v view=%#v", err, view)
	}
	if !reflect.DeepEqual(snap["my_tool"], map[string]any{"count": 5}) {
		t.Fatalf("final store = %#v", snap["my_tool"])
	}
}

func TestToolContextSchemaFiltersUnknownKeys(t *testing.T) {
	obs := newTcsObs()
	tool := MustNewTool(ToolConfig[tcsEmpty]{
		Name: "my_tool", ContextSchema: tcsCountSchema,
		Execute: func(_ context.Context, _ tcsEmpty, ec ToolExecuteContext) (any, error) {
			err := ec.MergeContext(map[string]any{"apiKey": "new", "notInSchema": "ignored"})
			obs.put("merge", err, ec.LocalContext())
			return "ok", nil
		},
	})
	snap := tcsRun(t, tool, CallModelInput{Context: ContextInput{"my_tool": {"apiKey": "old", "extra": "extra"}}})
	view, err := obs.get("merge")
	if err != nil {
		t.Fatal(err)
	}
	if view["apiKey"] != "new" || view["extra"] != "extra" {
		t.Fatalf("view = %#v, want apiKey=new and extra kept", view)
	}
	if _, ok := view["notInSchema"]; ok {
		t.Fatalf("undeclared key stored: %#v", view)
	}
	if _, ok := snap["my_tool"]["notInSchema"]; ok {
		t.Fatalf("undeclared key in final store: %#v", snap["my_tool"])
	}
}

func TestToolContextWithoutSchemaStoresUpdates(t *testing.T) {
	obs := newTcsObs()
	tool := MustNewTool(ToolConfig[tcsEmpty]{
		Name: "my_tool",
		Execute: func(_ context.Context, _ tcsEmpty, ec ToolExecuteContext) (any, error) {
			err := ec.MergeContext(map[string]any{"anything": 1})
			obs.put("merge", err, ec.LocalContext())
			return "ok", nil
		},
	})
	snap := tcsRun(t, tool, CallModelInput{})
	if view, err := obs.get("merge"); err != nil || view["anything"] != 1 {
		t.Fatalf("err=%v view=%#v", err, view)
	}
	if snap["my_tool"]["anything"] != 1 {
		t.Fatalf("final store = %#v", snap)
	}
}

func TestSharedContextSchemaEnforcesMergedObjectConstraint(t *testing.T) {
	obs := newTcsObs()
	shared := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"role":   map[string]any{"type": "string"},
			"access": map[string]any{"type": "string"},
		},
		"required": []any{"role", "access"},
	}
	initial := map[string]any{"role": "guest", "access": "read"}
	tool := MustNewTool(ToolConfig[tcsEmpty]{
		Name: "my_tool",
		Execute: func(_ context.Context, _ tcsEmpty, ec ToolExecuteContext) (any, error) {
			// Replacing with an object missing a required key is rejected.
			err := ec.SetSharedContext(map[string]any{"role": "staff"})
			obs.put("set-missing-required", err, ec.SharedContext())
			// Wrong type rejected.
			err = ec.MergeSharedContext(map[string]any{"access": 7})
			obs.put("merge-wrong-type", err, ec.SharedContext())
			// A partial merge validates against existing + update: ok.
			err = ec.MergeSharedContext(map[string]any{"role": "staff"})
			obs.put("merge-partial", err, ec.SharedContext())
			// A complete replacement is accepted.
			err = ec.SetSharedContext(map[string]any{"role": "admin", "access": "write", "junk": true})
			obs.put("set-complete", err, ec.SharedContext())
			return "ok", nil
		},
	})
	snap := tcsRun(t, tool, CallModelInput{Context: ContextInput{SharedContextKey: initial}, SharedContextSchema: shared})

	for _, step := range []string{"set-missing-required", "merge-wrong-type"} {
		view, err := obs.get(step)
		if err == nil {
			t.Fatalf("%s: invalid shared update must error", step)
		}
		if !reflect.DeepEqual(view, initial) {
			t.Fatalf("%s: shared context changed to %#v", step, view)
		}
	}
	if view, err := obs.get("merge-partial"); err != nil || !reflect.DeepEqual(view, map[string]any{"role": "staff", "access": "read"}) {
		t.Fatalf("merge-partial: err=%v view=%#v", err, view)
	}
	want := map[string]any{"role": "admin", "access": "write"}
	if view, err := obs.get("set-complete"); err != nil || !reflect.DeepEqual(view, want) {
		t.Fatalf("set-complete: err=%v view=%#v (unknown keys must be filtered)", err, view)
	}
	if !reflect.DeepEqual(snap[SharedContextKey], want) {
		t.Fatalf("final shared = %#v", snap[SharedContextKey])
	}
}

func TestToolContextSchemaIsPerTool(t *testing.T) {
	// A tool's ContextSchema must not constrain the shared entry, and the
	// shared schema must not constrain the tool's own entry.
	obs := newTcsObs()
	tool := MustNewTool(ToolConfig[tcsEmpty]{
		Name: "my_tool", ContextSchema: tcsCountSchema,
		Execute: func(_ context.Context, _ tcsEmpty, ec ToolExecuteContext) (any, error) {
			err := ec.MergeSharedContext(map[string]any{"count": "text is fine here"})
			obs.put("shared", err, ec.SharedContext())
			return "ok", nil
		},
	})
	tcsRun(t, tool, CallModelInput{})
	if view, err := obs.get("shared"); err != nil || view["count"] != "text is fine here" {
		t.Fatalf("shared write without SharedContextSchema: err=%v view=%#v", err, view)
	}
}

func TestToolExecuteContextCarriesExecutedCall(t *testing.T) {
	var mu sync.Mutex
	var got ToolExecuteContext
	tool := MustNewTool(ToolConfig[sampleInput]{
		Name: "search",
		Execute: func(_ context.Context, _ sampleInput, ec ToolExecuteContext) (any, error) {
			mu.Lock()
			got = ec
			mu.Unlock()
			return "ok", nil
		},
	})
	ctx := context.Background()
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	convID := accessor.state.ID
	sender := ncSender(tcsCallResponse("search", `{"query":"go"}`), completedResponse("done"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{tool}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got.CallID != "call_1" {
		t.Fatalf("CallID = %q, want call_1", got.CallID)
	}
	if got.ConversationID == "" || got.ConversationID != convID {
		t.Fatalf("ConversationID = %q, want %q", got.ConversationID, convID)
	}
	tc := got.Turn.ToolCall
	if tc == nil {
		t.Fatal("Turn.ToolCall must carry the executed call")
	}
	if tc.CallID != "call_1" || tc.Name != "search" {
		t.Fatalf("Turn.ToolCall = %+v", tc)
	}
	_, args, err := ParseToolArguments(tc.Arguments)
	if err != nil || !reflect.DeepEqual(args, map[string]any{"query": "go"}) {
		t.Fatalf("Turn.ToolCall.Arguments = %q (%v)", tc.Arguments, err)
	}
	if got.Turn.NumberOfTurns != 1 {
		t.Fatalf("Turn.NumberOfTurns = %d, want 1", got.Turn.NumberOfTurns)
	}
}
