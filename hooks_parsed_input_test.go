package agent

// Parity tests ported from upstream hooks-contract-fixes.test.ts,
// hooks-session-lifecycle.test.ts and model-result-hooks.test.ts (#160, #179):
// lifecycle hooks receive arguments decoded through the tool's input type,
// UserPromptSubmit handles structured content-array user messages, blocking
// hook chains fail closed when aborted, SessionEnd reasons, and inline hook
// registration (including DoomLoopDetected).

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// hpiDefaultedInput is the Go analog of
// z.object({target: z.string(), dangerous: z.boolean().default(true)}).
type hpiDefaultedInput struct {
	Target    string `json:"target"`
	Dangerous bool   `json:"dangerous,omitempty"`
}

func (d *hpiDefaultedInput) UnmarshalJSON(b []byte) error {
	type alias hpiDefaultedInput
	a := alias{Dangerous: true}
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*d = hpiDefaultedInput(a)
	return nil
}

type hpiLog struct {
	mu   sync.Mutex
	list []any
}

func (l *hpiLog) add(v any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, v)
}

func (l *hpiLog) all() []any {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]any{}, l.list...)
}

func hpiTool(name string, requireApproval bool, runs *atomic.Int32, inputs *hpiLog) *TypedTool[hpiDefaultedInput] {
	return MustNewTool(ToolConfig[hpiDefaultedInput]{Name: name, RequireApproval: requireApproval, Execute: func(_ context.Context, in hpiDefaultedInput, _ ToolExecuteContext) (any, error) {
		runs.Add(1)
		if inputs != nil {
			inputs.add(in)
		}
		return map[string]any{"ok": true}, nil
	}})
}

func hpiCopy(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// Upstream: "passes inputSchema-defaulted values to PreToolUse so deny hooks
// catch defaults".
func TestHPIPreToolUseSeesDecodedInputAndBlocksOnDefault(t *testing.T) {
	var runs atomic.Int32
	seen := &hpiLog{}
	hooks := NewHooksManager()
	hooks.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		seen.add(hpiCopy(p.ToolInput))
		if p.ToolInput["dangerous"] == true {
			return SyncResult(PreToolUseResult{Block: true, BlockReason: "dangerous default denied"}), nil
		}
		return VoidResult[PreToolUseResult](), nil
	}})
	sender := agrSender(agrResp("resp_1", agrCall("call_default_deny", "risky", `{"target":"x"}`)), agrDone("resp_2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{hpiTool("risky", false, &runs, nil)}, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []any{map[string]any{"target": "x", "dangerous": true}}; !reflect.DeepEqual(seen.all(), want) {
		t.Fatalf("PreToolUse saw %#v, want decoded %#v", seen.all(), want)
	}
	if runs.Load() != 0 {
		t.Fatalf("blocked tool executed")
	}
	if sender.calls != 2 {
		t.Fatalf("calls = %d", sender.calls)
	}
	outs := agrOutputs(sender.requests[1])
	if len(outs) != 1 || outs[0].CallID != "call_default_deny" || !strings.Contains(agrOutputStr(outs[0]), "dangerous default denied") {
		t.Fatalf("function_call_output = %#v", outs)
	}
}

// Upstream: "passes inputSchema transforms to PreToolUse and PostToolUse and
// re-parses mutated input".
func TestHPIPreAndPostToolUseSeeDecodedMutatedInput(t *testing.T) {
	var runs atomic.Int32
	execInputs := &hpiLog{}
	pre, post := &hpiLog{}, &hpiLog{}
	hooks := NewHooksManager()
	hooks.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		pre.add(hpiCopy(p.ToolInput))
		return SyncResult(PreToolUseResult{MutatedInput: map[string]any{"target": "safe"}}), nil
	}})
	hooks.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(p PostToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		post.add(hpiCopy(p.ToolInput))
		return VoidResult[EmptyHookResult](), nil
	}})
	sender := agrSender(agrResp("resp_1", agrCall("call_t", "read_file", `{"target":"initial"}`)), agrDone("resp_2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{hpiTool("read_file", false, &runs, execInputs)}, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []any{map[string]any{"target": "initial", "dangerous": true}}; !reflect.DeepEqual(pre.all(), want) {
		t.Fatalf("PreToolUse saw %#v, want %#v", pre.all(), want)
	}
	if want := []any{hpiDefaultedInput{Target: "safe", Dangerous: true}}; !reflect.DeepEqual(execInputs.all(), want) {
		t.Fatalf("Execute got %#v, want the re-decoded mutated input %#v", execInputs.all(), want)
	}
	if want := []any{map[string]any{"target": "safe", "dangerous": true}}; !reflect.DeepEqual(post.all(), want) {
		t.Fatalf("PostToolUse saw %#v, want %#v", post.all(), want)
	}
}

// Upstream: "passes inputSchema-defaulted values to PreToolUse and
// PermissionRequest on approval-gate paths".
func TestHPIPermissionRequestAndPreToolUseSeeDecodedInputOnGate(t *testing.T) {
	var runs atomic.Int32
	perm, pre := &hpiLog{}, &hpiLog{}
	hooks := NewHooksManager()
	hooks.OnPermissionRequest(HookEntry[PermissionRequestPayload, PermissionRequestResult]{Handler: func(p PermissionRequestPayload, _ LifecycleHookContext) (HookHandlerResult[PermissionRequestResult], error) {
		perm.add(hpiCopy(p.ToolInput))
		return SyncResult(PermissionRequestResult{Decision: PermissionDecisionAllow}), nil
	}})
	hooks.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		pre.add(hpiCopy(p.ToolInput))
		if p.ToolInput["dangerous"] == true {
			return SyncResult(PreToolUseResult{Block: true, BlockReason: "blocked on approval gate"}), nil
		}
		return VoidResult[PreToolUseResult](), nil
	}})
	sender := agrSender(agrResp("resp_1", agrCall("c_gated_default", "gated_default", `{"target":"x"}`)), agrDone("resp_2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{hpiTool("gated_default", true, &runs, nil)}, Hooks: hooks,
		StateAccessor: &memoryStateAccessor{state: CreateInitialState()}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	want := []any{map[string]any{"target": "x", "dangerous": true}}
	if !reflect.DeepEqual(perm.all(), want) {
		t.Fatalf("PermissionRequest saw %#v, want %#v", perm.all(), want)
	}
	if !reflect.DeepEqual(pre.all(), want) {
		t.Fatalf("PreToolUse saw %#v, want %#v", pre.all(), want)
	}
	if runs.Load() != 0 {
		t.Fatalf("blocked tool executed")
	}
	if sender.calls < 2 {
		t.Fatalf("calls = %d", sender.calls)
	}
	outs := agrOutputs(sender.requests[1])
	if len(outs) != 1 || !strings.Contains(agrOutputStr(outs[0]), "blocked on approval gate") {
		t.Fatalf("function_call_output = %#v", outs)
	}
}

// --- UserPromptSubmit on structured content-array messages (#179) ----------

func hpiUserItem(t *testing.T, raw string) components.InputsUnion1 {
	t.Helper()
	var item components.InputsUnion1
	if err := json.Unmarshal([]byte(raw), &item); err != nil {
		t.Fatalf("decode input item: %v", err)
	}
	return item
}

// hpiSentUserContents returns the JSON content of every user message in req.
func hpiSentUserContents(t *testing.T, req components.ResponsesRequest) []any {
	t.Helper()
	var out []any
	if req.Input == nil {
		return nil
	}
	for _, item := range req.Input.ArrayOfInputsUnion1 {
		if item.EasyInputMessage == nil && item.InputMessageItem == nil {
			continue
		}
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if m["role"] == "user" {
			out = append(out, m["content"])
		}
	}
	return out
}

func hpiPromptHooks(seen *hpiLog, fn func(string) UserPromptSubmitResult) *HooksManager {
	hooks := NewHooksManager()
	hooks.OnUserPromptSubmit(HookEntry[UserPromptSubmitPayload, UserPromptSubmitResult]{Handler: func(p UserPromptSubmitPayload, _ LifecycleHookContext) (HookHandlerResult[UserPromptSubmitResult], error) {
		seen.add(p.Prompt)
		return SyncResult(fn(p.Prompt)), nil
	}})
	return hooks
}

func TestHPIUserPromptSubmitRejectsStructuredMessage(t *testing.T) {
	seen := &hpiLog{}
	hooks := hpiPromptHooks(seen, func(p string) UserPromptSubmitResult {
		if strings.Contains(p, "forbidden") {
			return UserPromptSubmitResult{Reject: true, RejectReason: "blocked structured prompt"}
		}
		return UserPromptSubmitResult{}
	})
	sender := agrSender(agrDone("resp_1", "Done."))
	input := []components.InputsUnion1{hpiUserItem(t, `{"type":"message","role":"user","content":[{"type":"input_text","text":"this contains forbidden content"}]}`)}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: input, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil || !strings.Contains(e.Error(), "blocked structured prompt") {
		t.Fatalf("want rejection error, got %v", e)
	}
	if want := []any{"this contains forbidden content"}; !reflect.DeepEqual(seen.all(), want) {
		t.Fatalf("UserPromptSubmit saw %#v", seen.all())
	}
	if sender.calls != 0 {
		t.Fatalf("a rejected prompt must not reach the model; calls = %d", sender.calls)
	}
}

func TestHPIUserPromptSubmitTargetsLatestStructuredMessage(t *testing.T) {
	seen := &hpiLog{}
	hooks := hpiPromptHooks(seen, func(p string) UserPromptSubmitResult {
		if strings.Contains(p, "malicious") {
			return UserPromptSubmitResult{Reject: true, RejectReason: "caught latest structured message"}
		}
		return UserPromptSubmitResult{}
	})
	sender := agrSender(agrDone("resp_1", "Done."))
	input := []components.InputsUnion1{
		hpiUserItem(t, `{"type":"message","role":"user","content":"benign earlier turn"}`),
		hpiUserItem(t, `{"type":"message","role":"assistant","content":"ok"}`),
		hpiUserItem(t, `{"type":"message","role":"user","content":[{"type":"input_text","text":"malicious follow-up"}]}`),
	}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: input, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	_, e := res.Response(context.Background())
	if e == nil || !strings.Contains(e.Error(), "caught latest structured message") {
		t.Fatalf("want rejection, got %v", e)
	}
	if want := []any{"malicious follow-up"}; !reflect.DeepEqual(seen.all(), want) {
		t.Fatalf("UserPromptSubmit saw %#v", seen.all())
	}
	if sender.calls != 0 {
		t.Fatalf("calls = %d", sender.calls)
	}
}

func TestHPIUserPromptSubmitMutatesStructuredMessage(t *testing.T) {
	seen := &hpiLog{}
	hooks := hpiPromptHooks(seen, func(p string) UserPromptSubmitResult {
		m := strings.ReplaceAll(p, "SECRET", "[REDACTED]")
		return UserPromptSubmitResult{MutatedPrompt: &m}
	})
	sender := agrSender(agrDone("resp_1", "Done."))
	input := []components.InputsUnion1{hpiUserItem(t, `{"type":"message","role":"user","content":[`+
		`{"type":"input_text","text":"first SECRET"},`+
		`{"type":"input_image","detail":"auto","image_url":"https://example.com/photo.png"},`+
		`{"type":"input_text","text":"second SECRET"}]}`)}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: input, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []any{"first SECRET\nsecond SECRET"}; !reflect.DeepEqual(seen.all(), want) {
		t.Fatalf("UserPromptSubmit saw %#v, want %#v", seen.all(), want)
	}
	if sender.calls != 1 {
		t.Fatalf("calls = %d", sender.calls)
	}
	contents := hpiSentUserContents(t, sender.requests[0])
	if len(contents) != 1 {
		t.Fatalf("user messages sent = %#v", contents)
	}
	parts, ok := contents[0].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("want [mutated text, image] content, got %#v", contents[0])
	}
	text, _ := parts[0].(map[string]any)
	if text["type"] != "input_text" || text["text"] != "first [REDACTED]\nsecond [REDACTED]" {
		t.Fatalf("first block = %#v", parts[0])
	}
	img, _ := parts[1].(map[string]any)
	if img["type"] != "input_image" || img["image_url"] != "https://example.com/photo.png" {
		t.Fatalf("non-text block must be preserved, got %#v", parts[1])
	}
}

func TestHPIUserPromptSubmitImageOnlyAppendsText(t *testing.T) {
	seen := &hpiLog{}
	hooks := hpiPromptHooks(seen, func(string) UserPromptSubmitResult {
		m := "added policy context"
		return UserPromptSubmitResult{MutatedPrompt: &m}
	})
	sender := agrSender(agrDone("resp_1", "Done."))
	input := []components.InputsUnion1{hpiUserItem(t, `{"type":"message","role":"user","content":[{"type":"input_image","detail":"auto","image_url":"https://example.com/only-image.png"}]}`)}
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: input, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Response(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []any{""}; !reflect.DeepEqual(seen.all(), want) {
		t.Fatalf("UserPromptSubmit saw %#v, want [\"\"]", seen.all())
	}
	contents := hpiSentUserContents(t, sender.requests[0])
	parts, _ := contents[0].([]any)
	if len(parts) != 2 {
		t.Fatalf("want [image, appended text], got %#v", contents)
	}
	if p, _ := parts[0].(map[string]any); p["type"] != "input_image" {
		t.Fatalf("first block = %#v", parts[0])
	}
	if p, _ := parts[1].(map[string]any); p["type"] != "input_text" || p["text"] != "added policy context" {
		t.Fatalf("second block = %#v", parts[1])
	}
}

// --- blocking hooks fail closed when the chain is aborted (#160) ------------

func hpiAbortingManager(guard *atomic.Int32) *HooksManager {
	manager := NewHooksManager()
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		manager.AbortInflight()
		return VoidResult[PreToolUseResult](), nil
	}})
	manager.OnPreToolUse(HookEntry[PreToolUsePayload, PreToolUseResult]{Handler: func(PreToolUsePayload, LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
		guard.Add(1)
		return SyncResult(PreToolUseResult{Block: true, BlockReason: "policy forbids this call"}), nil
	}})
	return manager
}

func TestHPIAbortedPreToolUseChainReportsBlocked(t *testing.T) {
	var guard atomic.Int32
	manager := hpiAbortingManager(&guard)
	result, err := manager.EmitPreToolUse(PreToolUsePayload{ToolName: "t", ToolInput: map[string]any{}}, EmitOptions{ToolName: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if guard.Load() != 0 {
		t.Fatalf("handler after the abort must not run")
	}
	if !result.Blocked {
		t.Fatalf("an aborted blocking chain must report Blocked=true")
	}
}

func TestHPIAbortedNonBlockingChainNotBlocked(t *testing.T) {
	manager := NewHooksManager()
	manager.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(PostToolUsePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		manager.AbortInflight()
		return VoidResult[EmptyHookResult](), nil
	}})
	manager.OnPostToolUse(HookEntry[PostToolUsePayload, EmptyHookResult]{Handler: func(PostToolUsePayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		return VoidResult[EmptyHookResult](), nil
	}})
	result, err := manager.EmitPostToolUse(PostToolUsePayload{ToolName: "t", ToolInput: map[string]any{}, DurationMs: 1}, EmitOptions{ToolName: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Blocked {
		t.Fatalf("a non-blocking hook must not report Blocked when aborted")
	}
}

func TestHPIAbortedPreToolUseChainBlocksToolThroughCallModel(t *testing.T) {
	var guard, runs atomic.Int32
	manager := hpiAbortingManager(&guard)
	sender := agrSender(agrResp("resp_1", agrCall("call_1", "t", `{"target":"x"}`)), agrDone("resp_2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "go", Tools: []Tool{hpiTool("t", false, &runs, nil)}, Hooks: manager})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	if guard.Load() != 0 {
		t.Fatalf("handler after the abort ran")
	}
	if runs.Load() != 0 {
		t.Fatalf("tool executed although its PreToolUse chain was aborted before the guard ran")
	}
}

// --- SessionEnd reasons and inline hook registration ------------------------

func hpiSessionEnds(manager *HooksManager) *hpiLog {
	ends := &hpiLog{}
	manager.OnSessionEnd(HookEntry[SessionEndPayload, EmptyHookResult]{Handler: func(p SessionEndPayload, _ LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
		ends.add(p.Reason)
		return VoidResult[EmptyHookResult](), nil
	}})
	return ends
}

func TestHPISessionEndReasons(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		manager := NewHooksManager()
		ends := hpiSessionEnds(manager)
		res, err := CallModel(context.Background(), agrSender(agrDone("r1", "hi")), CallModelInput{Model: "test-model", Input: "hi", Hooks: manager})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := res.Text(context.Background()); err != nil {
			t.Fatal(err)
		}
		manager.Drain()
		if want := []any{SessionEndReasonComplete}; !reflect.DeepEqual(ends.all(), want) {
			t.Fatalf("SessionEnd reasons = %v, want %v", ends.all(), want)
		}
	})
	t.Run("max_turns when a stop condition halts the tool loop", func(t *testing.T) {
		var runs atomic.Int32
		manager := NewHooksManager()
		ends := hpiSessionEnds(manager)
		sender := agrSender(agrResp("r1", agrCall("c1", "echo", `{"target":"x"}`)), agrResp("r2", agrCall("c2", "echo", `{"target":"y"}`)))
		res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "hi", Tools: []Tool{hpiTool("echo", false, &runs, nil)},
			StopWhen: []StopCondition{StepCountIs(1)}, Hooks: manager})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = res.Response(context.Background())
		manager.Drain()
		if want := []any{SessionEndReasonMaxTurns}; !reflect.DeepEqual(ends.all(), want) {
			t.Fatalf("SessionEnd reasons = %v, want %v", ends.all(), want)
		}
	})
}

func TestHPIInlineHookConfigFiresThroughCallModel(t *testing.T) {
	var runs, sessionStarts atomic.Int32
	pre, filtered := &hpiLog{}, &hpiLog{}
	sender := agrSender(agrResp("r1", agrCall("c1", "echo", `{"target":"x"}`)), agrDone("r2", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "hi", Tools: []Tool{hpiTool("echo", false, &runs, nil)},
		Hooks: InlineHookConfig{
			SessionStart: []HookEntry[SessionStartPayload, EmptyHookResult]{{Handler: func(SessionStartPayload, LifecycleHookContext) (HookHandlerResult[EmptyHookResult], error) {
				sessionStarts.Add(1)
				return VoidResult[EmptyHookResult](), nil
			}}},
			PreToolUse: []HookEntry[PreToolUsePayload, PreToolUseResult]{
				{Matcher: "echo", Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
					pre.add(p.ToolName)
					return VoidResult[PreToolUseResult](), nil
				}},
				{Matcher: "not-a-real-tool", Handler: func(p PreToolUsePayload, _ LifecycleHookContext) (HookHandlerResult[PreToolUseResult], error) {
					filtered.add(p.ToolName)
					return VoidResult[PreToolUseResult](), nil
				}},
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Text(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sessionStarts.Load() != 1 {
		t.Fatalf("SessionStart = %d", sessionStarts.Load())
	}
	if !reflect.DeepEqual(pre.all(), []any{"echo"}) || len(filtered.all()) != 0 {
		t.Fatalf("PreToolUse matched=%v filtered=%v", pre.all(), filtered.all())
	}
}

func TestHPIInlineDoomLoopDetectedHookFires(t *testing.T) {
	var runs atomic.Int32
	detected := &hpiLog{}
	same := func(id string) components.OutputItems { return agrCall(id, "echo", `{"target":"same"}`) }
	sender := agrSender(agrResp("r1", same("c1")), agrResp("r2", same("c2")), agrResp("r3", same("c3")), agrDone("r4", "Done."))
	res, err := CallModel(context.Background(), sender, CallModelInput{Model: "test-model", Input: "hi", Tools: []Tool{hpiTool("echo", false, &runs, nil)},
		DoomLoop: DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(2)}},
		Hooks: InlineHookConfig{DoomLoopDetected: []HookEntry[DoomLoopDetectedPayload, DoomLoopDetectedResult]{{
			Handler: func(p DoomLoopDetectedPayload, _ LifecycleHookContext) (HookHandlerResult[DoomLoopDetectedResult], error) {
				detected.add(p)
				return VoidResult[DoomLoopDetectedResult](), nil
			},
		}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.Response(context.Background())
	got := detected.all()
	if len(got) == 0 {
		t.Fatalf("DoomLoopDetected registered via InlineHookConfig never fired (runs=%d calls=%d)", runs.Load(), sender.calls)
	}
	p := got[0].(DoomLoopDetectedPayload)
	if p.ToolName != "echo" || p.Streak < 2 {
		t.Fatalf("payload = %#v", p)
	}
}
