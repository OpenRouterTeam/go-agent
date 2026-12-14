package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// roundResult aggregates one executed tool round.
type roundResult struct {
	// outputs are the round's function_call_output items, in call order.
	outputs []components.InputsUnion1
	// pausedCalls are HITL calls whose OnToolCalled paused.
	pausedCalls []ParsedToolCall
	// deferred are deferred tasks started this round.
	deferred []PendingAsyncTool
	// executed are calls whose tool body ran and returned without error,
	// with the input it ran on — the only calls that drive NextTurnParams.
	executed []ParsedToolCall
	results  []ToolExecutionResult
}

type outcomeKind int

const (
	outcomeNone outcomeKind = iota
	outcomeParseError
	outcomeBlocked
	outcomePaused
	outcomeAsync
	outcomeExecution
)

// callOutcome is the tagged outcome of executing one call in a round.
type callOutcome struct {
	kind    outcomeKind
	call    ParsedToolCall
	tool    Tool
	output  components.InputsUnion1
	result  ToolExecutionResult
	inv     *asyncInvocation
	binding *runBinding
	timeout time.Duration
}

// preparedCall is the approval gate's per-call preparation (PreToolUse,
// doom-loop block) consumed by the execution path.
type preparedCall struct {
	blocked bool
	reason  string
	call    ParsedToolCall
	mutated bool
}

func (m *ModelResult) toolSource(name string) ToolSource {
	if t := FindToolByName(m.tools, name); t != nil && IsMcpTool(t) {
		return ToolSourceMCP
	}
	return ToolSourceClient
}

// pushToolEvent broadcasts a tool event on the tool stream and the full
// stream (upstream's turn broadcaster carries tool events too).
func (m *ModelResult) pushToolEvent(ev ToolStreamEvent) {
	m.toolStream.Push(ev)
	evCopy := ev
	m.fullStream.Push(ResponseStreamEvent{Type: ev.Type, Turn: ev.Turn, Tool: &evCopy})
}

func (m *ModelResult) broadcastToolResult(callID, name string, source ToolSource, result any, errMsg string) {
	m.pushToolEvent(ToolStreamEvent{Type: "tool.result", CallID: callID, Name: name, Source: source, Result: result, Error: errMsg, Turn: len(m.stepsSnapshot()) + 1})
}

func (m *ModelResult) broadcastPreliminary(callID, name string, source ToolSource, v any) {
	m.pushToolEvent(ToolStreamEvent{Type: "tool.preliminary", CallID: callID, Name: name, Source: source, Event: v, Turn: len(m.stepsSnapshot()) + 1})
}

func (m *ModelResult) broadcastCallOutput(item components.InputsUnion1, name string, source ToolSource, output any, errMsg string) {
	if item.FunctionCallOutputItem == nil {
		return
	}
	m.pushToolEvent(ToolStreamEvent{Type: "tool.call.output", CallID: item.FunctionCallOutputItem.CallID, Name: name, Source: source, Output: output, Error: errMsg, Turn: len(m.stepsSnapshot()) + 1})
}

func (m *ModelResult) stepsSnapshot() []StepResult {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.steps
}

// hasExecutableToolCalls reports whether at least one call can be resolved
// in this turn (an executable tool, a HITL tool, or the engine-intercepted
// task tool).
func (m *ModelResult) hasExecutableToolCalls(calls []ParsedToolCall) bool {
	for _, c := range calls {
		if c.Name == TaskToolName && m.taskToolActive() {
			return true
		}
		if t := FindToolByName(m.tools, c.Name); t != nil && IsAutoResolvableTool(t) {
			return true
		}
	}
	return false
}

// resolveHookToolInput decodes args through the tool's input type so
// lifecycle hooks inspect the same values Execute receives, falling back to
// the raw arguments (nil coerced to {}) when they do not decode (upstream
// #179).
func resolveHookToolInput(t Tool, call ParsedToolCall) map[string]any {
	if rt := runtimeOf(t); rt != nil && !isRawStringArgs(call) {
		if _, parsed, err := rt.parseToolArgs(callArgsValue(call)); err == nil && parsed != nil {
			return parsed
		}
	}
	return toolInputMap(call)
}

// toolInputMap best-effort converts a ParsedToolCall's arguments to
// map[string]any, coercing null/missing arguments to an empty map.
func toolInputMap(call ParsedToolCall) map[string]any {
	if m, ok := call.Arguments.(map[string]any); ok {
		return m
	}
	if call.RawArgs != "" {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(call.RawArgs), &decoded); err == nil {
			return decoded
		}
	}
	return map[string]any{}
}

func parseErrorMessage(call ParsedToolCall) string {
	raw, _ := call.Arguments.(string)
	return fmt.Sprintf("Failed to parse tool call arguments for %q: The model provided invalid JSON. Raw arguments received: %q. Please provide valid JSON arguments for this tool call.", call.Name, raw)
}

func (m *ModelResult) takePrepared(callID string) (preparedCall, bool) {
	m.asyncMu.Lock()
	defer m.asyncMu.Unlock()
	p, ok := m.prepared[callID]
	delete(m.prepared, callID)
	return p, ok
}

func (m *ModelResult) consumeHookDenial(callID string) (string, bool) {
	m.asyncMu.Lock()
	defer m.asyncMu.Unlock()
	reason, ok := m.hookDenied[callID]
	delete(m.hookDenied, callID)
	return reason, ok
}

// runToolWithHooks executes one call through the full PreToolUse /
// PostToolUse / PostToolUseFailure lifecycle so every execution path fires
// them consistently. Raw-string (invalid JSON) arguments fail closed with a
// parse-error output before any hook fires. A call already prepared by the
// approval gate uses its prepared (possibly mutated) input, or its prepared
// block. PreToolUse sees the arguments decoded through the tool's input type.
func (m *ModelResult) runToolWithHooks(ctx context.Context, t Tool, call ParsedToolCall, turn TurnContext, onPreliminary func(any), rx *toolRunExtras, runPreToolUse bool) (callOutcome, error) {
	if isRawStringArgs(call) {
		msg := parseErrorMessage(call)
		return callOutcome{kind: outcomeParseError, call: call, tool: t, output: errorOutput(callKey(call), msg), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: errors.New(msg)}}, nil
	}
	prepared, hasPrepared := m.takePrepared(callKey(call))
	if hasPrepared && prepared.blocked {
		return callOutcome{kind: outcomeBlocked, call: call, tool: t, output: errorOutput(callKey(call), prepared.reason), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: errors.New(prepared.reason)}}, nil
	}
	effective := call
	if hasPrepared {
		effective = prepared.call
	}
	if m.hooksManager != nil && !hasPrepared && runPreToolUse {
		pre, err := m.hooksManager.EmitPreToolUse(PreToolUsePayload{ToolName: call.Name, ToolInput: resolveHookToolInput(t, call)}, m.hookEmitOptions(call.Name))
		if err != nil {
			return callOutcome{}, fmt.Errorf("PreToolUse hook: %w", err)
		}
		if pre.Blocked {
			reason := pre.BlockReason
			if reason == "" {
				reason = "Blocked by PreToolUse hook"
			}
			return callOutcome{kind: outcomeBlocked, call: call, tool: t, output: errorOutput(callKey(call), reason), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: errors.New(reason)}}, nil
		}
		if pre.Mutated {
			effective.Arguments = pre.FinalPayload.ToolInput
			effective.RawArgs = ""
		}
	}

	execCtx := BuildToolExecuteContext(effective, turn, m.store, onPreliminary)
	execCtx.ConversationID = m.sessionID
	execCtx.sharedSchema = m.input.SharedContextSchema
	startedAt := time.Now()
	var res ToolExecutionResult
	var inv *asyncInvocation
	if rt := runtimeOf(t); rt != nil {
		raw, err := callRawArgs(effective)
		if err != nil {
			return callOutcome{}, err
		}
		execCtx.ToolCall = effective
		res, inv, err = rt.invoke(ctx, raw, execCtx, rx)
		if err != nil {
			return callOutcome{}, err
		}
		res.Source = m.toolSource(call.Name)
	} else {
		var err error
		res, err = ExecuteTool(ctx, t, effective, execCtx)
		if err != nil {
			return callOutcome{}, err
		}
	}
	if inv != nil {
		return callOutcome{kind: outcomeAsync, call: effective, tool: t, inv: inv}, nil
	}
	if errors.Is(res.Error, ErrHITLPause) {
		// No output yet: neither PostToolUse nor PostToolUseFailure fires.
		return callOutcome{kind: outcomePaused, call: effective, tool: t}, nil
	}
	if m.hooksManager != nil {
		postInput := resolveHookToolInput(t, effective)
		if res.Error != nil {
			if _, err := m.hooksManager.EmitPostToolUseFailure(PostToolUseFailurePayload{ToolName: effective.Name, ToolInput: postInput, Error: res.Error}, m.hookEmitOptions(effective.Name)); err != nil {
				log.Printf("[PostToolUseFailure] hook error: %v", err)
			}
		} else {
			if _, err := m.hooksManager.EmitPostToolUse(PostToolUsePayload{ToolName: effective.Name, ToolInput: postInput, ToolOutput: res.Output, DurationMs: float64(time.Since(startedAt).Milliseconds())}, m.hookEmitOptions(effective.Name)); err != nil {
				log.Printf("[PostToolUse] hook error: %v", err)
			}
		}
	}
	return callOutcome{kind: outcomeExecution, call: effective, tool: t, result: res}, nil
}

// toolTimeoutFor resolves a call's deadline: the tool's own Timeout, else
// the run-level ToolTimeout.
func (m *ModelResult) toolTimeoutFor(t Tool) time.Duration {
	if rt := runtimeOf(t); rt != nil && rt.toolTimeout() > 0 {
		return rt.toolTimeout()
	}
	return m.input.ToolTimeout
}

func (m *ModelResult) perToolGateFor(name string) *Semaphore {
	t := FindToolByName(m.tools, name)
	rt := runtimeOf(t)
	if rt == nil || rt.toolMaxConcurrency() <= 0 {
		return nil
	}
	m.perToolMu.Lock()
	defer m.perToolMu.Unlock()
	g := m.perToolGate[name]
	if g == nil {
		g = NewSemaphore(rt.toolMaxConcurrency())
		m.perToolGate[name] = g
	}
	return g
}

func (m *ModelResult) trackInflight(callID string, cancel context.CancelCauseFunc) func() {
	m.inflightMu.Lock()
	if m.inflightCancels == nil {
		m.inflightCancels = map[string]context.CancelCauseFunc{}
	}
	m.inflightCancels[callID] = cancel
	m.inflightMu.Unlock()
	return func() {
		m.inflightMu.Lock()
		delete(m.inflightCancels, callID)
		m.inflightMu.Unlock()
	}
}

// abortAllToolWork cancels every in-flight tool execution and background task.
func (m *ModelResult) abortAllToolWork(reason string) {
	m.inflightMu.Lock()
	cancels := m.inflightCancels
	m.inflightCancels = nil
	m.inflightMu.Unlock()
	cause := errors.New(reason)
	for _, cancel := range cancels {
		cancel(cause)
	}
	if reg := m.registryIfAny(); reg != nil {
		reg.AbortAll(reason)
	}
}

// raceDeadline runs fn and waits for it, or for timeout (cancelling the
// call's context with a tool_timeout error). The abandoned body keeps
// running detached; its result is discarded.
func raceDeadline[T any](timeout time.Duration, cancel context.CancelCauseFunc, toolName string, fn func() T) (T, bool) {
	if timeout <= 0 {
		return fn(), false
	}
	done := make(chan T, 1)
	go func() { done <- fn() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-done:
		return v, false
	case <-timer.C:
		cancel(&toolTimeoutError{toolName: toolName, timeout: timeout})
		var zero T
		return zero, true
	}
}

type outcomeOrErr struct {
	o   callOutcome
	err error
}

// executeSingleToolCall executes one call of a round: the task-tool
// interception, hook denials, concurrency gates, and the deadline race.
func (m *ModelResult) executeSingleToolCall(call ParsedToolCall, turn TurnContext) (callOutcome, error) {
	if call.Name == TaskToolName && m.taskToolActive() {
		if reason, denied := m.consumeHookDenial(callKey(call)); denied {
			return callOutcome{kind: outcomeBlocked, call: call, output: errorOutput(callKey(call), reason), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: errors.New(reason)}}, nil
		}
		return m.answerTaskToolCall(call), nil
	}
	t := FindToolByName(m.tools, call.Name)
	if t == nil || !IsAutoResolvableTool(t) {
		return callOutcome{kind: outcomeNone}, nil
	}
	if reason, denied := m.consumeHookDenial(callKey(call)); denied {
		return callOutcome{kind: outcomeBlocked, call: call, tool: t, output: errorOutput(callKey(call), reason), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: errors.New(reason)}}, nil
	}
	source := m.toolSource(call.Name)
	timeout := m.toolTimeoutFor(t)
	isBackground := false
	if lt, ok := t.(asyncLifecycleTool); ok && lt.ToolLifecycle() == ToolLifecycleBackground {
		isBackground = true
	}
	gates := []*Semaphore{m.roundGate}
	if !isBackground {
		gates = append(gates, m.perToolGateFor(call.Name))
	}
	release, err := AcquireAll(m.ctx, gates...)
	if err != nil {
		return callOutcome{}, err
	}
	defer release()

	callCtx, cancel := context.WithCancelCause(m.ctx)
	untrack := m.trackInflight(callKey(call), cancel)
	defer untrack()
	binding := newRunBinding()
	rx := &toolRunExtras{binding: binding, client: m.client}
	onPreliminary := func(v any) { m.broadcastPreliminary(callKey(call), call.Name, source, v) }

	res, timedOut := raceDeadline(timeout, cancel, call.Name, func() outcomeOrErr {
		o, err := m.runToolWithHooks(callCtx, t, call, turn, onPreliminary, rx, true)
		return outcomeOrErr{o, err}
	})
	if timedOut {
		cancel(&toolTimeoutError{toolName: call.Name, timeout: timeout})
		return m.toolTimeoutOutcome(call, t, timeout), nil
	}
	if res.err != nil {
		cancel(res.err)
		return callOutcome{}, res.err
	}
	o := res.o
	switch o.kind {
	case outcomeParseError:
		m.broadcastToolResult(callKey(call), call.Name, source, map[string]any{"error": o.result.Error.Error()}, o.result.Error.Error())
	case outcomeAsync:
		o.binding = binding
		o.timeout = timeout
		return o, nil
	}
	cancel(context.Canceled)
	return o, nil
}

func (m *ModelResult) toolTimeoutOutcome(call ParsedToolCall, t Tool, timeout time.Duration) callOutcome {
	terr := &toolTimeoutError{toolName: call.Name, timeout: timeout}
	m.broadcastToolResult(callKey(call), call.Name, m.toolSource(call.Name), map[string]any{"error": terr.Error()}, terr.Error())
	return callOutcome{kind: outcomeExecution, call: call, tool: t, result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: terr}}
}

// executeToolRound executes a round's calls in parallel (bounded by the
// concurrency gates) and aggregates their outcomes in call order.
func (m *ModelResult) executeToolRound(calls []ParsedToolCall, turn TurnContext) (roundResult, error) {
	outcomes := make([]outcomeOrErr, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(i int, call ParsedToolCall) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					outcomes[i] = outcomeOrErr{o: callOutcome{kind: outcomeExecution, call: call, result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: fmt.Errorf("tool panicked: %v", r)}}}
				}
			}()
			o, err := m.executeSingleToolCall(call, turn)
			outcomes[i] = outcomeOrErr{o, err}
		}(i, call)
	}
	wg.Wait()
	// A call whose execution failed outright (e.g. a hook error under
	// ThrowOnHandlerError, or gate acquisition interrupted) becomes that
	// call's error output; the round continues (upstream Promise.allSettled).
	for i, oe := range outcomes {
		if oe.err != nil {
			call := calls[i]
			msg := oe.err.Error()
			m.broadcastToolResult(callKey(call), call.Name, m.toolSource(call.Name), map[string]any{"error": msg}, msg)
			outcomes[i] = outcomeOrErr{o: callOutcome{kind: outcomeBlocked, call: call, output: errorOutput(callKey(call), msg), result: ToolExecutionResult{CallID: callKey(call), Name: call.Name, Error: oe.err}}}
		}
	}

	// Start every async invocation before consuming any outcome so N
	// background calls race their grace windows in parallel; outputs stay in
	// call order.
	type asyncDone struct {
		output   components.InputsUnion1
		deferred *PendingAsyncTool
		err      error
	}
	asyncResults := make([]chan asyncDone, len(outcomes))
	for i, oe := range outcomes {
		if oe.o.kind == outcomeAsync {
			ch := make(chan asyncDone, 1)
			asyncResults[i] = ch
			go func(o callOutcome) {
				out, d, err := m.handleAsyncInvocation(o)
				ch <- asyncDone{out, d, err}
			}(oe.o)
		}
	}

	var res roundResult
	for i, oe := range outcomes {
		o := oe.o
		switch o.kind {
		case outcomeNone:
			continue
		case outcomeParseError, outcomeBlocked:
			res.outputs = append(res.outputs, o.output)
			res.results = append(res.results, o.result)
			m.broadcastCallOutput(o.output, o.call.Name, m.toolSource(o.call.Name), nil, errString(o.result.Error))
		case outcomePaused:
			res.pausedCalls = append(res.pausedCalls, o.call)
		case outcomeAsync:
			ad := <-asyncResults[i]
			if ad.err != nil {
				return roundResult{}, ad.err
			}
			res.executed = append(res.executed, o.call)
			res.outputs = append(res.outputs, ad.output)
			m.broadcastCallOutput(ad.output, o.call.Name, m.toolSource(o.call.Name), nil, "")
			if ad.deferred != nil {
				res.deferred = append(res.deferred, *ad.deferred)
			}
		case outcomeExecution:
			if o.result.Error == nil {
				res.executed = append(res.executed, o.call)
			}
			res.results = append(res.results, o.result)
			source := m.toolSource(o.call.Name)
			if o.call.Name == TaskToolName && m.taskToolActive() {
				source = ToolSourceClient
			}
			if !IsToolTimeout(o.result.Error) {
				if o.result.Error != nil {
					m.broadcastToolResult(callKey(o.call), o.call.Name, source, map[string]any{"error": o.result.Error.Error()}, o.result.Error.Error())
				} else if !(o.call.Name == TaskToolName && m.taskToolActive()) {
					m.broadcastToolResult(callKey(o.call), o.call.Name, source, o.result.Output, "")
				}
			}
			item, err := m.computeToolOutputForModel(o.tool, o.call, o.result)
			if err != nil {
				return roundResult{}, err
			}
			res.outputs = append(res.outputs, item)
			m.broadcastCallOutput(item, o.call.Name, source, o.result.Output, errString(o.result.Error))
		}
	}
	return res, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// computeToolOutputForModel builds the function_call_output for a settled
// execution: an error envelope, the ToModelOutput content items (receiving
// the parsed input), or the JSON-encoded output.
func (m *ModelResult) computeToolOutputForModel(t Tool, call ParsedToolCall, res ToolExecutionResult) (components.InputsUnion1, error) {
	id := callKey(call)
	if res.Error != nil {
		return errorOutput(id, res.Error.Error()), nil
	}
	if rt := runtimeOf(t); rt != nil && rt.hasToolModelOutput() {
		items, ok, err := rt.toolModelOutput(m.ctx, callArgsValue(call), res.Output)
		if err != nil {
			return components.InputsUnion1{}, err
		}
		if ok {
			item := components.FunctionCallOutputItem{CallID: id, Output: components.CreateFunctionCallOutputItemOutputUnion2ArrayOfFunctionCallOutputItemOutputUnion1(items), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}
			return components.CreateInputsUnion1FunctionCallOutputItem(item), nil
		}
	}
	out, err := FormatToolOutputWithError(ToolExecutionResult{CallID: id, Output: res.Output})
	if err != nil {
		return components.InputsUnion1{}, err
	}
	return components.CreateInputsUnion1FunctionCallOutputItem(out), nil
}

// unsentModelOutput applies ToModelOutput to an approval/resume-path result
// so approved calls send the model the same output as the main loop
// (upstream #155).
func (m *ModelResult) unsentModelOutput(t Tool, call ParsedToolCall, output any) (any, error) {
	rt := runtimeOf(t)
	if rt == nil || !rt.hasToolModelOutput() {
		return output, nil
	}
	items, ok, err := rt.toolModelOutput(m.ctx, callArgsValue(call), output)
	if err != nil {
		return nil, err
	}
	if ok {
		return items, nil
	}
	return output, nil
}

// executeToolForUnsentResult executes one call on the approval / resume
// path, returning an UnsentToolResult (nil when a HITL tool pauses).
func (m *ModelResult) executeToolForUnsentResult(t Tool, call ParsedToolCall, turn TurnContext, runPreToolUse bool) (*UnsentToolResult, error) {
	id := callKey(call)
	timeout := m.toolTimeoutFor(t)
	source := m.toolSource(call.Name)
	callCtx, cancel := context.WithCancelCause(m.ctx)
	untrack := m.trackInflight(id, cancel)
	defer untrack()
	binding := newRunBinding()
	rx := &toolRunExtras{binding: binding, client: m.client}
	onPreliminary := func(v any) { m.broadcastPreliminary(id, call.Name, source, v) }
	res, timedOut := raceDeadline(timeout, cancel, call.Name, func() outcomeOrErr {
		o, err := m.runToolWithHooks(callCtx, t, call, turn, onPreliminary, rx, runPreToolUse)
		return outcomeOrErr{o, err}
	})
	if timedOut {
		terr := &toolTimeoutError{toolName: call.Name, timeout: timeout}
		m.broadcastToolResult(id, call.Name, source, map[string]any{"error": terr.Error()}, terr.Error())
		r := CreateRejectedResult(call, terr.Error())
		return &r, nil
	}
	if res.err != nil {
		cancel(res.err)
		return nil, res.err
	}
	o := res.o
	switch o.kind {
	case outcomeParseError:
		m.broadcastToolResult(id, call.Name, source, map[string]any{"error": o.result.Error.Error()}, o.result.Error.Error())
		r := CreateRejectedResult(call, o.result.Error.Error())
		return &r, nil
	case outcomeBlocked:
		r := CreateRejectedResult(call, o.result.Error.Error())
		return &r, nil
	case outcomePaused:
		cancel(context.Canceled)
		return nil, nil
	case outcomeAsync:
		o.binding = binding
		o.timeout = timeout
		r, err := m.settleAsyncInvocationAsUnsent(o, callCtx, cancel)
		return r, err
	}
	cancel(context.Canceled)
	if o.result.Error != nil {
		m.broadcastToolResult(id, call.Name, source, map[string]any{"error": o.result.Error.Error()}, o.result.Error.Error())
		r := CreateRejectedResult(o.call, o.result.Error.Error())
		return &r, nil
	}
	m.broadcastToolResult(id, call.Name, source, o.result.Output, "")
	out, err := m.unsentModelOutput(t, o.call, o.result.Output)
	if err != nil {
		return nil, err
	}
	r := CreateUnsentResult(o.call, out)
	return &r, nil
}

// executeAutoApproveTools executes the auto-approved calls of a turn that
// is pausing for approval (in parallel), returning their unsent results.
func (m *ModelResult) executeAutoApproveTools(calls []ParsedToolCall, turn TurnContext) ([]UnsentToolResult, error) {
	type res struct {
		r   *UnsentToolResult
		err error
	}
	results := make([]res, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		t := FindToolByName(m.tools, call.Name)
		if t == nil || !IsAutoResolvableTool(t) {
			continue
		}
		wg.Add(1)
		go func(i int, t Tool, call ParsedToolCall) {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					r := CreateRejectedResult(call, fmt.Sprintf("tool panicked: %v", p))
					results[i] = res{r: &r}
				}
			}()
			r, err := m.executeToolForUnsentResult(t, call, turn, true)
			results[i] = res{r, err}
		}(i, t, call)
	}
	wg.Wait()
	var out []UnsentToolResult
	for i, r := range results {
		if r.err != nil {
			out = append(out, CreateRejectedResult(calls[i], r.err.Error()))
			continue
		}
		if r.r != nil {
			out = append(out, *r.r)
		}
	}
	return out, nil
}
