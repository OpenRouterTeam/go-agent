package agent

// Ports of tests/unit/manual-tool-wire-schema.test.ts (#118/#146),
// tests/unit/call-model-active-tools.test.ts (#31, activeTools), and the
// strict pass-through from #99.

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func wireFunction(t *testing.T, tool Tool) map[string]any {
	t.Helper()
	b, err := json.Marshal(tool.ToAPITool())
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWireInputSchemaIsSentVerbatimAndSanitized(t *testing.T) {
	wire := map[string]any{
		"type":       "object",
		"properties": map[string]any{"action": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}, "~standard": map[string]any{"vendor": "zod"}}},
		"required":   []any{"action"},
		"~meta":      true,
	}
	original, _ := json.Marshal(wire)
	tool := MustNewTool(ToolConfig[map[string]any]{Name: "confirm_action", Manual: true, WireInputSchema: wire})
	fn := wireFunction(t, tool)
	params, _ := fn["parameters"].(map[string]any)
	want := map[string]any{
		"type":       "object",
		"properties": map[string]any{"action": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}}},
		"required":   []any{"action"},
	}
	if !reflect.DeepEqual(params, want) {
		t.Fatalf("parameters = %#v, want %#v", params, want)
	}
	after, _ := json.Marshal(wire)
	if string(after) != string(original) {
		t.Fatal("the caller-owned schema must not be mutated")
	}
	// The emitted schema is a copy: mutating it does not leak back.
	params["type"] = "mutated"
	if p := wireFunction(t, tool)["parameters"].(map[string]any); p["type"] != "object" {
		t.Fatal("each serialization must emit a fresh copy")
	}
}

func TestWireInputSchemaDoesNotReplaceValidation(t *testing.T) {
	tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", WireInputSchema: map[string]any{"type": "object"}, Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		return "ok", nil
	}})
	res, err := ExecuteTool(context.Background(), tool, ParsedToolCall{CallID: "c1", Name: "search", RawArgs: `{"query":5}`}, ToolExecuteContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error == nil {
		t.Fatal("arguments are still validated against the derived schema")
	}
}

func TestDerivedSchemaUsedWithoutWireInputSchema(t *testing.T) {
	tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return "ok", nil }})
	params := wireFunction(t, tool)["parameters"].(map[string]any)
	if !reflect.DeepEqual(params, tool.InputSchema()) {
		t.Fatalf("without WireInputSchema the derived schema is sent: %#v", params)
	}
}

func TestStrictIsPassedThroughToTheWireDefinition(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		strict *bool
		want   any
		absent bool
	}{
		{"unset", nil, nil, true},
		{"true", &yes, true, false},
		{"false", &no, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Strict: tc.strict, Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) { return "ok", nil }})
			fn := wireFunction(t, tool)
			got, present := fn["strict"]
			if tc.absent {
				if present && got != nil {
					t.Fatalf("an unset Strict must not force strict mode, got %#v", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("strict = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestActiveToolsFiltersSentAndExecutableTools(t *testing.T) {
	var searchRan, otherRan counter
	search := MustNewTool(ToolConfig[sampleInput]{Name: "search", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		searchRan.hit(nil)
		return "ok", nil
	}})
	other := MustNewTool(ToolConfig[sampleInput]{Name: "other", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		otherRan.hit(nil)
		return "ok", nil
	}})
	server := NewServerTool(ServerToolConfig{Name: "web", Config: webSearchServerTool()})
	names := func(input CallModelInput) []string {
		t.Helper()
		sender := senderOf(textResp("r1", "ok"))
		result, err := CallModel(context.Background(), sender, input)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := result.Text(context.Background()); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tool := range sender.requests[0].Tools {
			if tool.ResponsesRequestToolFunction != nil {
				out = append(out, tool.ResponsesRequestToolFunction.Name)
			} else {
				out = append(out, "server")
			}
		}
		return out
	}
	base := CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{search, other, server}}
	if got := names(base); !reflect.DeepEqual(got, []string{"search", "other", "server"}) {
		t.Fatalf("nil ActiveTools sends every tool, got %v", got)
	}
	filtered := base
	filtered.ActiveTools = []string{"search", "does_not_exist"}
	if got := names(filtered); !reflect.DeepEqual(got, []string{"search", "server"}) {
		t.Fatalf("ActiveTools keeps the named client tools and every server tool, ignoring unknown names; got %v", got)
	}
	none := base
	none.ActiveTools = []string{}
	if got := names(none); !reflect.DeepEqual(got, []string{"server"}) {
		t.Fatalf("an empty ActiveTools keeps only server tools, got %v", got)
	}

	// A call to a filtered-out tool is never dispatched to it.
	sender := senderOf(toolCallResp("r1", fc("c1", "other", `{"query":"x"}`)))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "hi", Tools: []Tool{search, other}, ActiveTools: []string{"search"}})
	if err != nil {
		t.Fatal(err)
	}
	state, err := result.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if otherRan.count() != 0 || state.Status != ConversationStatusAwaitingClientTools {
		t.Fatalf("a filtered tool must not execute: ran=%d status=%s", otherRan.count(), state.Status)
	}
}
