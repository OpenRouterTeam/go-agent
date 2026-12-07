package agent

// Ports of the lifecycle-hook input enforcement cases from
// tests/unit/model-result-hooks.test.ts (#179), the abort fail-closed cases
// from tests/unit/hooks-contract-fixes.test.ts (#160), and the executed-call
// threading from tests/unit/tool-executor-return.test.ts (#91).

import (
	"context"
	"reflect"
	"sync"
	"testing"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

type limitedQuery struct {
	Query string `json:"query" jsonschema:"required"`
	Limit int    `json:"limit"`
}

func TestLifecycleHooksSeeParsedToolInput(t *testing.T) {
	var ran counter
	tool := MustNewTool(ToolConfig[limitedQuery]{Name: "search", Execute: func(_ context.Context, in limitedQuery, _ ToolExecuteContext) (any, error) {
		ran.hit(map[string]any{"query": in.Query, "limit": in.Limit})
		return "ok", nil
	}})
	manager := NewHooksManager()
	var mu sync.Mutex
	var preInput, postInput map[string]any
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		mu.Lock()
		preInput = p.ToolInput
		mu.Unlock()
		return VoidResult[PreToolUseResult](), nil
	}})
	manager.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(p PostToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		mu.Lock()
		postInput = p.ToolInput
		mu.Unlock()
		return VoidResult[EmptyHookResult](), nil
	}})
	result, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("c1", "search", `{"query":"go"}`)), textResp("r2", "done")), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// The tool body receives the decoded struct (limit defaults to 0), so the
	// hooks must see that same value, not the raw wire object.
	want := map[string]any{"query": "go", "limit": float64(0)}
	if !reflect.DeepEqual(preInput, want) || !reflect.DeepEqual(postInput, want) {
		t.Fatalf("PreToolUse saw %#v, PostToolUse saw %#v; want %#v", preInput, postInput, want)
	}
}

func TestPermissionRequestSeesParsedToolInput(t *testing.T) {
	tool := MustNewTool(ToolConfig[limitedQuery]{Name: "search", RequireApproval: true, Execute: func(context.Context, limitedQuery, ToolExecuteContext) (any, error) {
		return "ok", nil
	}})
	manager := NewHooksManager()
	var mu sync.Mutex
	var seen map[string]any
	manager.OnPermissionRequest(HookEntry[PermissionRequestPayload, PermissionRequestResult]{Handler: func(p PermissionRequestPayload, _ LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
		mu.Lock()
		seen = p.ToolInput
		mu.Unlock()
		return SyncResult(PermissionRequestResult{Decision: PermissionDecisionAllow}), nil
	}})
	result, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("c1", "search", `{"query":"go"}`)), textResp("r2", "done")), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(seen, map[string]any{"query": "go", "limit": float64(0)}) {
		t.Fatalf("PermissionRequest saw %#v", seen)
	}
}

func TestPreToolUseCanRepairSchemaInvalidInput(t *testing.T) {
	var ran counter
	tool := MustNewTool(ToolConfig[limitedQuery]{Name: "search", Execute: func(_ context.Context, in limitedQuery, _ ToolExecuteContext) (any, error) {
		ran.hit(map[string]any{"query": in.Query})
		return "ok", nil
	}})
	manager := NewHooksManager()
	var mu sync.Mutex
	var seen map[string]any
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		mu.Lock()
		seen = p.ToolInput
		mu.Unlock()
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"query": "repaired"}}), nil
	}})
	result, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("c1", "search", `{"query":5}`)), textResp("r2", "done")), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(seen, map[string]any{"query": float64(5)}) {
		t.Fatalf("an unparseable input falls back to the raw arguments for the hook, saw %#v", seen)
	}
	if ran.count() != 1 || ran.last()["query"] != "repaired" {
		t.Fatalf("the repaired input should execute, ran=%d last=%#v", ran.count(), ran.last())
	}
}

func TestPreToolUseInvalidMutationIsBlocked(t *testing.T) {
	var ran counter
	tool := MustNewTool(ToolConfig[limitedQuery]{Name: "search", Execute: func(context.Context, limitedQuery, ToolExecuteContext) (any, error) {
		ran.hit(nil)
		return "ok", nil
	}})
	manager := NewHooksManager()
	var failures counter
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"query": 42}}), nil
	}})
	manager.OnPostToolUseFailure(HookEntry[PostToolUseFailurePayload, EmptyHookResult]{Handler: func(PostToolUseFailurePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		failures.hit(nil)
		return VoidResult[EmptyHookResult](), nil
	}})
	sender := senderOf(toolCallResp("r1", fc("c1", "search", `{"query":"go"}`)), textResp("r2", "done"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ran.count() != 0 || failures.count() != 1 {
		t.Fatalf("an invalid mutation must not execute and must report a failure: ran=%d failures=%d", ran.count(), failures.count())
	}
	found := false
	for _, item := range sender.requests[1].Input.ArrayOfInputsUnion1 {
		if item.FunctionCallOutputItem != nil && item.FunctionCallOutputItem.CallID == "c1" {
			found = *item.FunctionCallOutputItem.Output.Str == `{"error":"PreToolUse produced invalid input for \"search\""}`
		}
	}
	if !found {
		t.Fatal("the model should receive the invalid-input error as the call's output")
	}
}

func TestUserPromptSubmitSeesStructuredUserMessage(t *testing.T) {
	image := components.CreateEasyInputMessageContentUnion1InputImage(components.EasyInputMessageContentInputImage{Detail: components.EasyInputMessageDetailAuto, ImageURL: optionalnullable.From(openrouter.String("https://example.com/cat.png")), Type: components.EasyInputMessageTypeInputImageInputImage})
	parts := []components.EasyInputMessageContentUnion1{
		components.CreateEasyInputMessageContentUnion1InputText(components.InputText{Text: "first", Type: components.InputTextTypeInputText}),
		image,
		components.CreateEasyInputMessageContentUnion1InputText(components.InputText{Text: "second", Type: components.InputTextTypeInputText}),
	}
	msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2ArrayOfEasyInputMessageContentUnion1(parts)))}
	for _, tc := range []struct {
		name   string
		mutate bool
		reject bool
	}{{"inspect", false, false}, {"mutate", true, false}, {"reject", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewHooksManager()
			var mu sync.Mutex
			var prompt string
			manager.OnUserPromptSubmit(HookEntry[UserPromptSubmitPayload, UserPromptSubmitResult]{Handler: func(p UserPromptSubmitPayload, _ LifecycleHookContext) (HookHandlerResult[UserPromptSubmitResult], error) {
				mu.Lock()
				prompt = p.Prompt
				mu.Unlock()
				switch {
				case tc.mutate:
					return SyncResult(UserPromptSubmitResult{MutatedPrompt: openrouter.String("rewritten")}), nil
				case tc.reject:
					return SyncResult(UserPromptSubmitResult{RejectReason: "no images"}), nil
				}
				return VoidResult[UserPromptSubmitResult](), nil
			}})
			sender := senderOf(textResp("r1", "ok"))
			result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}, Hooks: manager})
			if err != nil {
				t.Fatal(err)
			}
			_, textErr := result.Text(context.Background())
			mu.Lock()
			got := prompt
			mu.Unlock()
			if got != "first\nsecond" {
				t.Fatalf("hook should see every text block joined, got %q", got)
			}
			if tc.reject {
				if textErr == nil || textErr.Error() != "no images" || sender.calls != 0 {
					t.Fatalf("a structured prompt can be rejected: err=%v requests=%d", textErr, sender.calls)
				}
				return
			}
			if textErr != nil {
				t.Fatal(textErr)
			}
			sent := sender.requests[0].Input.ArrayOfInputsUnion1[0].EasyInputMessage
			content, _ := sent.Content.GetOrZero()
			blocks := content.ArrayOfEasyInputMessageContentUnion1
			if !tc.mutate {
				if len(blocks) != 3 {
					t.Fatalf("unmutated content must be untouched: %#v", blocks)
				}
				return
			}
			if len(blocks) != 2 || blocks[0].InputText == nil || blocks[0].InputText.Text != "rewritten" || blocks[1].EasyInputMessageContentInputImage == nil {
				t.Fatalf("mutation replaces the first text block, drops the rest, keeps the image: %#v", blocks)
			}
		})
	}
}

func TestUserPromptSubmitMutationAppendsTextWhenNoneExisted(t *testing.T) {
	image := components.CreateEasyInputMessageContentUnion1InputImage(components.EasyInputMessageContentInputImage{Detail: components.EasyInputMessageDetailAuto, ImageURL: optionalnullable.From(openrouter.String("https://example.com/cat.png")), Type: components.EasyInputMessageTypeInputImageInputImage})
	msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2ArrayOfEasyInputMessageContentUnion1([]components.EasyInputMessageContentUnion1{image})))}
	manager := NewHooksManager()
	manager.OnUserPromptSubmit(HookEntry[UserPromptSubmitPayload, UserPromptSubmitResult]{Handler: func(p UserPromptSubmitPayload, _ LifecycleHookContext) (HookHandlerResult[UserPromptSubmitResult], error) {
		return SyncResult(UserPromptSubmitResult{MutatedPrompt: openrouter.String("describe it")}), nil
	}})
	sender := senderOf(textResp("r1", "ok"))
	result, err := CallModel(context.Background(), sender, CallModelInput{Model: "openai/test", Input: []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	content, _ := sender.requests[0].Input.ArrayOfInputsUnion1[0].EasyInputMessage.Content.GetOrZero()
	blocks := content.ArrayOfEasyInputMessageContentUnion1
	if len(blocks) != 2 || blocks[0].EasyInputMessageContentInputImage == nil || blocks[1].InputText == nil || blocks[1].InputText.Text != "describe it" {
		t.Fatalf("an input_text block carrying the mutation must be appended: %#v", blocks)
	}
}

func TestAbortedBlockingHookChainFailsClosed(t *testing.T) {
	manager := NewHooksManager()
	var guardRan counter
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		manager.AbortInflight()
		return VoidResult[PreToolUseResult](), nil
	}})
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		guardRan.hit(nil)
		return SyncResult(PreToolUseResult{BlockReason: "guard"}), nil
	}})
	res, err := manager.EmitPreToolUse(PreToolUsePayload{ToolName: "x", ToolInput: map[string]any{}}, EmitOptions{ToolName: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Blocked || guardRan.count() != 0 {
		t.Fatalf("an aborted PreToolUse chain must report blocked without running the remaining guard: blocked=%v guardRan=%d", res.Blocked, guardRan.count())
	}

	manager.OnUserPromptSubmit(HookEntry[UserPromptSubmitPayload, UserPromptSubmitResult]{Handler: func(UserPromptSubmitPayload, LifecycleHookContext) (HookHandlerResult[UserPromptSubmitResult], error) {
		manager.AbortInflight()
		return VoidResult[UserPromptSubmitResult](), nil
	}})
	manager.OnUserPromptSubmit(HookEntry[UserPromptSubmitPayload, UserPromptSubmitResult]{Handler: func(UserPromptSubmitPayload, LifecycleHookContext) (HookHandlerResult[UserPromptSubmitResult], error) {
		return VoidResult[UserPromptSubmitResult](), nil
	}})
	prompt, err := manager.EmitUserPromptSubmit(UserPromptSubmitPayload{Prompt: "hi"}, EmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !prompt.Blocked {
		t.Fatal("an aborted UserPromptSubmit chain must fail closed")
	}

	// Observation-only hooks have no block field, so aborting one never
	// reports a block.
	manager.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(PostToolUsePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		manager.AbortInflight()
		return VoidResult[EmptyHookResult](), nil
	}})
	manager.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(PostToolUsePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		return VoidResult[EmptyHookResult](), nil
	}})
	post, err := manager.EmitPostToolUse(PostToolUsePayload{ToolName: "x"}, EmitOptions{ToolName: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if post.Blocked {
		t.Fatal("an aborted observation-only chain must not report blocked")
	}
}

func TestExecutedCallIsThreadedIntoTurnContext(t *testing.T) {
	var mu sync.Mutex
	var seen *components.OutputFunctionCallItem
	tool := MustNewTool(ToolConfig[sampleInput]{Name: "search", Execute: func(_ context.Context, _ sampleInput, tc ToolExecuteContext) (any, error) {
		mu.Lock()
		seen = tc.Turn.ToolCall
		mu.Unlock()
		return "ok", nil
	}})
	result, err := CallModel(context.Background(), senderOf(toolCallResp("r1", fc("c1", "search", `{"query":"go"}`)), textResp("r2", "done")), CallModelInput{Model: "openai/test", Input: "go", Tools: []Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := result.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen == nil || seen.CallID != "c1" || seen.Name != "search" || seen.Arguments != `{"query":"go"}` || seen.Type != components.OutputFunctionCallItemTypeFunctionCall {
		t.Fatalf("Execute should see the wire-shaped executed call on TurnContext.ToolCall, got %#v", seen)
	}
}
