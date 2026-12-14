package agent

// Parity tests for upstream #118 / #146 / #99 (manual-tool-wire-schema.test.ts):
// WireInputSchema is the verbatim (sanitized) wire `parameters` while
// InputSchema still validates; Strict is passed through (nil → null);
// MarkMcp's WireInputSchema overrides only object-rooted schemas.

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type swsChoiceInput struct {
	Choice string `json:"choice" jsonschema:"required"`
}

func swsWireSchema() map[string]any {
	return map[string]any{
		"type":          "object",
		"~rootMetadata": "remove me",
		"properties": map[string]any{
			"choice": map[string]any{
				"~propertyMetadata": "remove me",
				"anyOf":             []any{map[string]any{"type": "string"}, map[string]any{"type": "number"}},
				"oneOf":             []any{map[string]any{"const": "first"}, map[string]any{"const": "second"}},
			},
		},
		"required": []any{"choice"},
	}
}

func swsSanitizedWire() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"choice": map[string]any{
				"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "number"}},
				"oneOf": []any{map[string]any{"const": "first"}, map[string]any{"const": "second"}},
			},
		},
		"required": []any{"choice"},
	}
}

// swsWireJSON marshals the API tool and decodes it to a generic map, i.e.
// exactly what goes on the wire.
func swsWireJSON(t *testing.T, tool Tool) map[string]any {
	t.Helper()
	b, err := json.Marshal(tool.ToAPITool())
	if err != nil {
		t.Fatalf("marshal api tool: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode api tool %s: %v", b, err)
	}
	return m
}

func swsBool(b bool) *bool { return &b }

func TestWireInputSchemaSerializedVerbatimAndSanitized(t *testing.T) {
	tool := MustNewTool(ToolConfig[swsChoiceInput]{
		Name: "choose_value", Description: "Choose a value", Manual: true,
		WireInputSchema: swsWireSchema(), Strict: swsBool(true),
	})
	wire := swsWireJSON(t, tool)
	if wire["type"] != "function" || wire["name"] != "choose_value" || wire["description"] != "Choose a value" || wire["strict"] != true {
		t.Fatalf("wire tool = %#v", wire)
	}
	if !reflect.DeepEqual(wire["parameters"], swsSanitizedWire()) {
		t.Fatalf("parameters = %#v\nwant %#v", wire["parameters"], swsSanitizedWire())
	}
}

func TestWireInputSchemaDoesNotMutateCallerSchema(t *testing.T) {
	caller := map[string]any{
		"type":          "object",
		"~rootMetadata": true,
		"properties":    map[string]any{"value": map[string]any{"type": "string", "~nestedMetadata": true}},
	}
	original := deepCopyJSONValue(caller)
	tool := MustNewTool(ToolConfig[swsChoiceInput]{Name: "copy_schema", Manual: true, WireInputSchema: caller})
	api := tool.ToAPITool()
	if !reflect.DeepEqual(caller, original) {
		t.Fatalf("caller schema mutated: %#v", caller)
	}
	params := api.ResponsesRequestToolFunction.Parameters
	params["injected"] = true
	if _, ok := caller["injected"]; ok {
		t.Fatal("emitted parameters alias the caller-owned schema")
	}
	if _, ok := params["~rootMetadata"]; ok {
		t.Fatal("tilde key not sanitized")
	}
}

func TestWireInputSchemaFallsBackToDerivedSchema(t *testing.T) {
	type valueInput struct {
		Value string `json:"value"`
	}
	tool := MustNewTool(ToolConfig[valueInput]{Name: "fallback_schema", Manual: true})
	params, _ := swsWireJSON(t, tool)["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	value, _ := props["value"].(map[string]any)
	if params["type"] != "object" || value["type"] != "string" {
		t.Fatalf("derived parameters = %#v", params)
	}
}

func TestWireInputSchemaInputSchemaStillValidates(t *testing.T) {
	ctx := context.Background()
	var ran int32
	tool := MustNewTool(ToolConfig[swsChoiceInput]{
		Name: "choose_value", WireInputSchema: swsWireSchema(),
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"choice": map[string]any{"type": "string"}},
			"required":   []any{"choice"},
		},
		Execute: func(context.Context, swsChoiceInput, ToolExecuteContext) (any, error) {
			atomic.AddInt32(&ran, 1)
			return "ok", nil
		},
	})
	// The wire schema allows a number; InputSchema does not.
	call := components.OpenResponsesResult{
		ID: "resp_1", Status: components.OpenAIResponsesResponseStatusCompleted,
		Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(components.OutputFunctionCallItem{
			CallID: "call_1", Name: "choose_value", Arguments: `{"choice":5}`, Type: components.OutputFunctionCallItemTypeFunctionCall,
		})},
	}
	sender := ncSender(call, completedResponse("done"))
	result, err := CallModel(ctx, sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(ctx); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&ran) != 0 {
		t.Fatal("arguments invalid under InputSchema must not execute")
	}
	var reqTool map[string]any
	b, _ := json.Marshal(sender.requests[0].Tools[0])
	_ = json.Unmarshal(b, &reqTool)
	if !reflect.DeepEqual(reqTool["parameters"], swsSanitizedWire()) {
		t.Fatalf("request parameters = %#v, want the wire schema", reqTool["parameters"])
	}
	out := tcOutputFor(t, sender.requests[1], "call_1")
	var decoded map[string]any
	if json.Unmarshal([]byte(out), &decoded) != nil || decoded["error"] == nil {
		t.Fatalf("validation failure output = %s, want an error envelope", out)
	}
}

func TestStrictFlagOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		strict *bool
		want   any
	}{
		{"nil is null", nil, nil},
		{"true", swsBool(true), true},
		{"false", swsBool(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Manual: true, Strict: tc.strict})
			wire := swsWireJSON(t, tool)
			v, present := wire["strict"]
			if !present {
				t.Fatalf("strict key absent; wire = %#v", wire)
			}
			if v != tc.want {
				t.Fatalf("strict = %#v, want %#v", v, tc.want)
			}
		})
	}
	// Raw bytes check for the nil case: `"strict":null` must be emitted.
	b, _ := json.Marshal(MustNewTool(ToolConfig[sampleInput]{Name: "search", Manual: true}).ToAPITool())
	if !json.Valid(b) || !strings.Contains(string(b), `"strict":null`) {
		t.Fatalf("wire = %s, want \"strict\":null", b)
	}
}

func TestMarkMcpWireInputSchemaOverride(t *testing.T) {
	base := MustNewTool(ToolConfig[sampleInput]{Name: "mcp_search", Execute: func(context.Context, sampleInput, ToolExecuteContext) (any, error) {
		return "ok", nil
	}})
	derived := swsWireJSON(t, base)["parameters"]

	marked := MarkMcp(base, MarkMcpOptions{WireInputSchema: swsWireSchema()})
	if !IsMcpTool(marked) {
		t.Fatal("MarkMcp must brand the tool")
	}
	if got := swsWireJSON(t, marked)["parameters"]; !reflect.DeepEqual(got, swsSanitizedWire()) {
		t.Fatalf("object-rooted server schema must override parameters; got %#v", got)
	}
	if swsWireJSON(t, marked)["name"] != "mcp_search" {
		t.Fatal("MarkMcp must keep the tool's name")
	}

	nonObject := MarkMcp(base, MarkMcpOptions{WireInputSchema: map[string]any{"type": "string"}})
	if got := swsWireJSON(t, nonObject)["parameters"]; !reflect.DeepEqual(got, derived) {
		t.Fatalf("non-object root must keep the derived schema; got %#v", got)
	}
	untyped := MarkMcp(base, MarkMcpOptions{WireInputSchema: map[string]any{"anyOf": []any{map[string]any{"type": "object"}}}})
	if got := swsWireJSON(t, untyped)["parameters"]; !reflect.DeepEqual(got, derived) {
		t.Fatalf("root without type object must keep the derived schema; got %#v", got)
	}
	plain := MarkMcp(base)
	if got := swsWireJSON(t, plain)["parameters"]; !reflect.DeepEqual(got, derived) {
		t.Fatalf("no override must keep the derived schema; got %#v", got)
	}
}

func TestMcpAnnotationsOf(t *testing.T) {
	base := MustNewTool(ToolConfig[sampleInput]{Name: "mcp_read", Manual: true})
	if McpAnnotationsOf(base) != nil {
		t.Fatal("unmarked tool must have no annotations")
	}
	if McpAnnotationsOf(MarkMcp(base)) != nil {
		t.Fatal("marked tool without annotations must report nil")
	}
	title := "Read"
	ann := &McpToolAnnotations{Title: &title, ReadOnlyHint: swsBool(true), DestructiveHint: swsBool(false)}
	marked := MarkMcp(base, MarkMcpOptions{Annotations: ann})
	got := McpAnnotationsOf(marked)
	if got == nil || got.Title == nil || *got.Title != "Read" || got.ReadOnlyHint == nil || !*got.ReadOnlyHint || got.DestructiveHint == nil || *got.DestructiveHint {
		t.Fatalf("annotations = %+v", got)
	}
	if got.IdempotentHint != nil || got.OpenWorldHint != nil {
		t.Fatalf("absent hints must stay nil: %+v", got)
	}
}
