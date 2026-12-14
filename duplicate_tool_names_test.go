package agent

// Parity tests for upstream #162 (tests/unit/duplicate-tool-names.test.ts):
// CallModel rejects two client tools sharing a name; server tools are not
// part of the check.

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type dupSlotInput struct {
	Slot string `json:"slot" jsonschema:"required"`
}

func dupTool(name string, counter *int32) Tool {
	return MustNewTool(ToolConfig[dupSlotInput]{
		Name: name, RequireApproval: true,
		Execute: func(context.Context, dupSlotInput, ToolExecuteContext) (any, error) {
			atomic.AddInt32(counter, 1)
			return map[string]any{"ok": true}, nil
		},
	})
}

func dupContainsName(err error, name string) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), `duplicate tool name "`+name+`"`)
}

func TestDuplicateToolNamesRejectedByCallModel(t *testing.T) {
	var n int32
	sender := ncSender(completedResponse("ok"))
	_, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "read the value",
		Tools: []Tool{dupTool("read_value", &n), dupTool("read_value", &n)},
	})
	if !dupContainsName(err, "read_value") {
		t.Fatalf("CallModel error = %v, want duplicate tool name \"read_value\"", err)
	}
	if sender.calls != 0 {
		t.Fatalf("no request may be sent with duplicate tools, got %d", sender.calls)
	}
	if err := AssertUniqueClientToolNames([]Tool{dupTool("a", &n), dupTool("b", &n)}); err != nil {
		t.Fatalf("unique names must pass: %v", err)
	}
	if got := FindDuplicateClientToolName([]Tool{dupTool("a", &n), dupTool("b", &n), dupTool("a", &n)}); got != "a" {
		t.Fatalf("FindDuplicateClientToolName = %q, want a", got)
	}
}

func TestDuplicateToolNamesIgnoresServerTools(t *testing.T) {
	var n int32
	s1 := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	s2 := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	if err := AssertUniqueClientToolNames([]Tool{s1, s2, dupTool("web_search", &n)}); err != nil {
		t.Fatalf("server tools sharing a name must be ignored: %v", err)
	}
	sender := ncSender(completedResponse("ok"))
	result, err := CallModel(context.Background(), sender, CallModelInput{
		Model: "openai/test", Input: "hi", Tools: []Tool{s1, s2},
	})
	if err != nil {
		t.Fatalf("CallModel with same-named server tools: %v", err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A resume that introduces a second same-named tool must fail before the
// approved call runs on either tool, leaving the persisted state paused.
func TestDuplicateToolNamesRejectedOnResume(t *testing.T) {
	ctx := context.Background()
	var approvedRuns, otherRuns int32
	approved := dupTool("read_value", &approvedRuns)
	other := dupTool("read_value", &otherRuns)

	call := components.OutputFunctionCallItem{CallID: "call_1", Name: "read_value", Arguments: `{"slot":"synthetic-marker"}`, Type: components.OutputFunctionCallItemTypeFunctionCall}
	pause := components.OpenResponsesResult{ID: "resp_pause", Status: components.OpenAIResponsesResponseStatusCompleted, Output: []components.OutputItems{components.CreateOutputItemsFunctionCall(call)}}
	accessor := &memoryStateAccessor{state: CreateInitialState()}
	first, err := CallModel(ctx, ncSender(pause), CallModelInput{Model: "openai/test", Input: "read the value", Tools: []Tool{approved}, StateAccessor: accessor})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = first.Response(ctx)
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status = %s, want awaiting_approval", accessor.state.Status)
	}

	resumeSender := ncSender(completedResponse("Done."))
	_, err = CallModel(ctx, resumeSender, CallModelInput{
		Model: "openai/test", Tools: []Tool{other, approved}, StateAccessor: accessor,
		ApproveToolCalls: []string{"call_1"},
	})
	if !dupContainsName(err, "read_value") {
		t.Fatalf("resume error = %v, want duplicate tool name", err)
	}
	if atomic.LoadInt32(&otherRuns) != 0 || atomic.LoadInt32(&approvedRuns) != 0 {
		t.Fatalf("no tool may run: other=%d approved=%d", otherRuns, approvedRuns)
	}
	if accessor.state.Status != ConversationStatusAwaitingApproval {
		t.Fatalf("status after rejected resume = %s, want awaiting_approval", accessor.state.Status)
	}
	if resumeSender.calls != 0 {
		t.Fatalf("resume sent %d requests, want 0", resumeSender.calls)
	}
}
