package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func (m *ModelResult) ensureRegistry() *AsyncToolRegistry {
	m.asyncMu.Lock()
	defer m.asyncMu.Unlock()
	if m.registry == nil {
		m.registry = NewAsyncToolRegistry()
	}
	return m.registry
}

func (m *ModelResult) registryIfAny() *AsyncToolRegistry {
	m.asyncMu.Lock()
	defer m.asyncMu.Unlock()
	return m.registry
}

// taskToolActive mirrors NeedsTaskTool: the universal task tool is
// intercepted only when check-ins are on, no user tool claims the name, and
// a long-running tool is present.
func (m *ModelResult) taskToolActive() bool {
	if !taskToolEnabled(m.input) {
		return false
	}
	if HasTaskToolNameCollision(m.tools) {
		return false
	}
	for _, t := range m.tools {
		if IsLongRunningTool(t) {
			return true
		}
	}
	return false
}

func (m *ModelResult) checkinsEnabled() bool { return taskToolEnabled(m.input) }

func toolFingerprint(t Tool) string {
	if rt := runtimeOf(t); rt != nil {
		return rt.fingerprint()
	}
	return ""
}

func (m *ModelResult) pushAsyncStarted(call ParsedToolCall, mode ToolTaskMode, taskID string, ack any) {
	m.pushToolEvent(ToolStreamEvent{Type: "tool.async_started", CallID: callKey(call), Name: call.Name, TaskID: taskID, Mode: string(mode), Ack: ack, Turn: len(m.stepsSnapshot()) + 1})
}

func (m *ModelResult) pushAsyncSettled(s SettledToolTask, delivery string) {
	m.pushToolEvent(ToolStreamEvent{Type: "tool.async_settled", CallID: s.CallID, Name: s.Name, TaskID: s.TaskID, Status: string(s.Status), Result: s.Result, Error: s.Error, Delivery: delivery, Turn: len(m.stepsSnapshot()) + 1})
}

// buildPendingPlaceholder pairs an async call's function_call immediately;
// the real result arrives later as a tool_task_result envelope.
func (m *ModelResult) buildPendingPlaceholder(call ParsedToolCall, taskID string, ack any, pollAfterMs *int64) components.InputsUnion1 {
	payload := map[string]any{"status": "pending", "taskId": taskID}
	if pollAfterMs != nil {
		payload["pollAfterMs"] = *pollAfterMs
	}
	checkins := m.checkinsEnabled()
	if checkins {
		payload["check"] = true
	}
	directive := "The result will be delivered to you automatically when ready — do not call this tool again to check on it."
	if checkins {
		directive = fmt.Sprintf(`The result will be delivered to you automatically when ready. To check progress, steer, or cancel, call the task tool with { "taskId": "%s" }. Keep working on other steps meanwhile.`, taskID)
	}
	if s, ok := ack.(string); ok {
		payload["note"] = s + " " + directive
	} else {
		if obj, ok := ack.(map[string]any); ok {
			for k, v := range obj {
				payload[k] = v
			}
		}
		payload["note"] = "Started. " + directive
	}
	b, _ := json.Marshal(payload)
	return functionCallOutput(callKey(call), string(b))
}

// rejectDuplicateTaskID refuses a defer taskId already used by another
// pending task (task ids are the resolution key).
func (m *ModelResult) rejectDuplicateTaskID(call ParsedToolCall, taskID string) (components.InputsUnion1, bool) {
	dupCallID := ""
	if reg := m.registryIfAny(); reg != nil {
		if t := reg.GetTask(taskID); t != nil {
			dupCallID = t.CallID()
		}
	}
	if dupCallID == "" {
		m.mu.RLock()
		for _, p := range m.state.PendingAsyncTools {
			if p.TaskID == taskID {
				dupCallID = p.CallID
				break
			}
		}
		m.mu.RUnlock()
	}
	if dupCallID == "" || dupCallID == callKey(call) {
		return components.InputsUnion1{}, false
	}
	msg := fmt.Sprintf(`Tool %q: ctx.defer() taskId %q is already in use by another pending task in this conversation (call %s). Task ids must be unique per conversation — include a per-call component (e.g. the ticket id plus your callId).`, call.Name, taskID, dupCallID)
	m.broadcastToolResult(callKey(call), call.Name, m.toolSource(call.Name), map[string]any{"error": msg}, msg)
	return errorOutput(callKey(call), msg), true
}

func (m *ModelResult) registerDeferredTask(call ParsedToolCall, t Tool, inv *asyncInvocation) (*ToolTask, PendingAsyncTool) {
	reg := m.ensureRegistry()
	fp := toolFingerprint(t)
	live := reg.TrackDeferred(DeferredTaskEntry{CallID: callKey(call), TaskID: inv.taskID, Name: call.Name, ToolFingerprint: fp, ExpiresAt: inv.expiresAt, PollAfterMs: inv.pollAfterMs})
	pending := PendingAsyncTool{CallID: callKey(call), TaskID: inv.taskID, Name: call.Name, Mode: ToolTaskModeDefer, Status: ToolTaskStatusWorking, StartedAt: live.StartedAt(), ToolFingerprint: fp, ExpiresAt: inv.expiresAt, PollAfterMs: inv.pollAfterMs}
	return live, pending
}

// runBackgroundWork runs a background body under its per-tool gate (first)
// and the background pool; an abort observed before the slots free up
// short-circuits without running the body.
func (m *ModelResult) runBackgroundWork(ctx context.Context, name string, run func(context.Context) (any, error)) (any, error) {
	release, err := AcquireAll(ctx, m.perToolGateFor(name), m.background)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, err
	}
	return run(ctx)
}

// handleAsyncInvocation turns one async invocation of a round into its
// output: a deferred placeholder (and pause entry), or a background task
// raced against its grace window — settling in time yields a plain output.
func (m *ModelResult) handleAsyncInvocation(o callOutcome) (components.InputsUnion1, *PendingAsyncTool, error) {
	call, t, inv := o.call, o.tool, o.inv
	source := m.toolSource(call.Name)
	if inv.mode == asyncModeDefer {
		if out, dup := m.rejectDuplicateTaskID(call, inv.taskID); dup {
			return out, nil, nil
		}
		live, pending := m.registerDeferredTask(call, t, inv)
		if o.binding != nil {
			o.binding.bind(live)
		}
		m.pushAsyncStarted(call, ToolTaskModeDefer, inv.taskID, inv.ack)
		return m.buildPendingPlaceholder(call, inv.taskID, inv.ack, inv.pollAfterMs), &pending, nil
	}

	reg := m.ensureRegistry()
	mode := ToolTaskModeBackground
	rt := runtimeOf(t)
	var limits *TaskLogLimits
	if rt != nil {
		if rt.isAgentTool() {
			mode = ToolTaskModeAgent
		}
		limits = rt.toolLogLimits()
	}
	task := NewToolTask(ToolTaskOptions{TaskID: reg.GenerateTaskID(), CallID: callKey(call), ToolName: call.Name, ToolFingerprint: toolFingerprint(t), Mode: mode, Parent: m.ctx, Limits: limits, Input: toolInputMap(call)})
	if o.binding != nil {
		o.binding.bind(task)
	}
	reg.Register(task)
	work := StartToolTaskWork(task.Context(), func(ctx context.Context) (any, error) {
		return m.runBackgroundWork(ctx, call.Name, inv.run)
	})

	if inv.grace > 0 {
		graceTimer := time.NewTimer(inv.grace)
		defer graceTimer.Stop()
		var timeoutC <-chan time.Time
		if o.timeout > 0 {
			timeoutTimer := time.NewTimer(o.timeout)
			defer timeoutTimer.Stop()
			timeoutC = timeoutTimer.C
		}
		select {
		case r := <-work:
			reg.Untrack(callKey(call))
			if r.Err != nil {
				msg := r.Err.Error()
				m.broadcastToolResult(callKey(call), call.Name, source, map[string]any{"error": msg}, msg)
				return errorOutput(callKey(call), msg), nil, nil
			}
			m.broadcastToolResult(callKey(call), call.Name, source, r.Result, "")
			item, err := m.computeToolOutputForModel(t, call, ToolExecutionResult{CallID: callKey(call), Name: call.Name, Output: r.Result})
			return item, nil, err
		case <-timeoutC:
			terr := &toolTimeoutError{toolName: call.Name, timeout: o.timeout}
			task.Abort(terr)
			reg.Untrack(callKey(call))
			m.broadcastToolResult(callKey(call), call.Name, source, map[string]any{"error": terr.Error()}, terr.Error())
			return errorOutput(callKey(call), terr.Error()), nil, nil
		case <-graceTimer.C:
		}
	}
	reg.TrackBackground(task, work, TrackBackgroundOptions{Timeout: o.timeout})
	m.pushAsyncStarted(call, mode, task.TaskID(), inv.ack)
	return m.buildPendingPlaceholder(call, task.TaskID(), inv.ack, nil), nil, nil
}

// settleAsyncInvocationAsUnsent settles an async invocation on the approval
// / resume path: background degrades to synchronous execution (bounded by
// the deadline); deferred records the placeholder as the unsent result and
// tracks the task on PendingAsyncTools.
func (m *ModelResult) settleAsyncInvocationAsUnsent(o callOutcome, callCtx context.Context, cancel context.CancelCauseFunc) (*UnsentToolResult, error) {
	call, t, inv := o.call, o.tool, o.inv
	if inv.mode == asyncModeBackground {
		type res struct {
			v   any
			err error
		}
		out, timedOut := raceDeadline(o.timeout, cancel, call.Name, func() res {
			v, err := m.runBackgroundWork(callCtx, call.Name, inv.run)
			return res{v, err}
		})
		cancel(context.Canceled)
		if timedOut {
			terr := &toolTimeoutError{toolName: call.Name, timeout: o.timeout}
			m.broadcastToolResult(callKey(call), call.Name, m.toolSource(call.Name), map[string]any{"error": terr.Error()}, terr.Error())
			r := CreateRejectedResult(call, terr.Error())
			return &r, nil
		}
		if out.err != nil {
			r := CreateRejectedResult(call, out.err.Error())
			return &r, nil
		}
		mapped, err := m.unsentModelOutput(t, call, out.v)
		if err != nil {
			return nil, err
		}
		r := CreateUnsentResult(call, mapped)
		return &r, nil
	}
	live, pending := m.registerDeferredTask(call, t, inv)
	if o.binding != nil {
		o.binding.bind(live)
	}
	// May run concurrently with sibling auto-approved calls.
	m.mu.Lock()
	var kept []PendingAsyncTool
	for _, p := range m.state.PendingAsyncTools {
		if p.CallID != callKey(call) {
			kept = append(kept, p)
		}
	}
	m.state.PendingAsyncTools = append(kept, pending)
	m.mu.Unlock()
	placeholder := m.buildPendingPlaceholder(call, inv.taskID, inv.ack, inv.pollAfterMs)
	var decoded any
	if s := placeholder.FunctionCallOutputItem.Output.Str; s != nil {
		_ = json.Unmarshal([]byte(*s), &decoded)
	}
	r := CreateUnsentResult(call, decoded)
	return &r, nil
}

// persistAsyncToolPause pauses the run for deferred tasks started this
// round (the round is fully paired by placeholders).
func (m *ModelResult) persistAsyncToolPause(resp components.OpenResponsesResult, deferred []PendingAsyncTool) error {
	m.setFinal(resp)
	var kept []PendingAsyncTool
	for _, p := range m.state.PendingAsyncTools {
		dup := false
		for _, d := range deferred {
			if d.CallID == p.CallID {
				dup = true
			}
		}
		if !dup {
			kept = append(kept, p)
		}
	}
	m.state.PendingAsyncTools = append(kept, deferred...)
	m.state.Status = ConversationStatusAwaitingAsyncTools
	return m.saveState()
}

func envelopeJSON(s SettledToolTask) string {
	env := EnvelopeFromSettled(s)
	text, err := MarshalTaskResultEnvelope(env)
	if err != nil {
		b, _ := json.Marshal(map[string]any{"type": ToolTaskResultEnvelopeType, "tool": s.Name, "taskId": s.TaskID, "callId": s.CallID, "status": s.Status, "error": err.Error()})
		return string(b)
	}
	return text
}

func terminalOf(s ToolTaskOutcomeStatus) ToolTaskStatus { return s.TerminalStatus() }

// emitAsyncSettledHooks fires PostToolUse / PostToolUseFailure at
// settlement for async tools.
func (m *ModelResult) emitAsyncSettledHooks(s SettledToolTask) {
	if m.hooksManager == nil {
		return
	}
	input := s.Input
	if input == nil {
		input = map[string]any{}
	}
	if s.Status == ToolTaskOutcomeCompleted {
		if _, err := m.hooksManager.EmitPostToolUse(PostToolUsePayload{ToolName: s.Name, ToolInput: input, ToolOutput: s.Result, DurationMs: float64(s.DurationMs)}, m.hookEmitOptions(s.Name)); err != nil {
			log.Printf("[PostToolUse] hook error: %v", err)
		}
		return
	}
	msg := s.Error
	if msg == "" {
		msg = string(s.Status)
	}
	if _, err := m.hooksManager.EmitPostToolUseFailure(PostToolUseFailurePayload{ToolName: s.Name, ToolInput: input, Error: errors.New(msg)}, m.hookEmitOptions(s.Name)); err != nil {
		log.Printf("[PostToolUseFailure] hook error: %v", err)
	}
}

// flushAsyncToolDeliveries injects background results that settled since
// the last flush as one tool_task_result user message. A delivery is
// forward progress: the doom-loop text streak resets.
func (m *ModelResult) flushAsyncToolDeliveries() (bool, error) {
	reg := m.registryIfAny()
	if reg == nil {
		return false, nil
	}
	settled := reg.TakeSettled()
	if len(settled) == 0 {
		return false, nil
	}
	var envelopes []string
	for _, s := range settled {
		m.pushAsyncSettled(s, "injected")
		if s.Status == ToolTaskOutcomeCompleted {
			m.broadcastToolResult(s.CallID, s.Name, m.toolSource(s.Name), s.Result, "")
		}
		m.emitAsyncSettledHooks(s)
		envelopes = append(envelopes, envelopeJSON(s))
		m.state.SettledAsyncCallIDs = append(m.state.SettledAsyncCallIDs, s.CallID)
		for i := range m.state.PendingAsyncTools {
			if m.state.PendingAsyncTools[i].CallID == s.CallID {
				m.state.PendingAsyncTools[i].Status = terminalOf(s.Status)
			}
		}
	}
	if err := m.injectAppendPromptMessage(TaskResultBoundary + "\n" + strings.Join(envelopes, "\n")); err != nil {
		return false, err
	}
	if m.doom.monitor != nil {
		m.doom.monitor.ResetTextStreak()
	}
	return true, nil
}

// dropSettledTasks broadcasts unharvested settlements as dropped, mirrors
// their terminal status onto persisted entries, and appends their envelopes
// to persisted history (they ride along on the next resume).
func (m *ModelResult) dropSettledTasks() error {
	reg := m.registryIfAny()
	if reg == nil {
		return nil
	}
	settled := reg.TakeSettled()
	for _, s := range settled {
		m.pushAsyncSettled(s, "dropped")
	}
	if len(settled) == 0 || m.input.StateAccessor == nil {
		return nil
	}
	var envelopes []string
	terminal := map[string]ToolTaskStatus{}
	for _, s := range settled {
		envelopes = append(envelopes, envelopeJSON(s))
		terminal[s.CallID] = terminalOf(s.Status)
	}
	m.state = AppendToMessages(m.state, userMessage(TaskResultBoundary+"\n"+strings.Join(envelopes, "\n")))
	for i := range m.state.PendingAsyncTools {
		if st, ok := terminal[m.state.PendingAsyncTools[i].CallID]; ok {
			m.state.PendingAsyncTools[i].Status = st
		}
	}
	return m.saveState()
}

func (m *ModelResult) detachWorkingTasks() error {
	reg := m.registryIfAny()
	if reg == nil {
		return nil
	}
	orphaned := reg.MarkWorkingAsOrphaned()
	if err := m.dropSettledTasks(); err != nil {
		return err
	}
	if len(orphaned) == 0 || m.input.StateAccessor == nil {
		return nil
	}
	var kept []PendingAsyncTool
	for _, p := range m.state.PendingAsyncTools {
		isOrphan := false
		for _, o := range orphaned {
			if o.CallID == p.CallID {
				isOrphan = true
			}
		}
		if !isOrphan {
			kept = append(kept, p)
		}
	}
	m.state.PendingAsyncTools = append(kept, orphaned...)
	return m.saveState()
}

// handleRunEndAsyncTasks handles background tasks still in flight (or
// settled but undelivered) when the loop finalizes: drain (default),
// detach, or cancel.
func (m *ModelResult) handleRunEndAsyncTasks(resp components.OpenResponsesResult) (components.OpenResponsesResult, error) {
	reg := m.registryIfAny()
	if reg == nil || (!reg.HasInFlight() && !reg.HasUnharvestedSettled()) {
		return resp, nil
	}
	cfg := m.input.AsyncTools
	mode := AsyncRunEndDrain
	if cfg != nil && cfg.OnRunEnd != "" {
		mode = cfg.OnRunEnd
	}
	switch mode {
	case AsyncRunEndCancel:
		reg.AbortAll("Run ended (onRunEnd: cancel)")
		return resp, m.dropSettledTasks()
	case AsyncRunEndDetach:
		return resp, m.detachWorkingTasks()
	}
	drainTimeout := 30 * time.Second
	maxDrainTurns := 2
	if cfg != nil {
		if cfg.DrainTimeout > 0 {
			drainTimeout = cfg.DrainTimeout
		}
		if cfg.MaxDrainTurns > 0 {
			maxDrainTurns = cfg.MaxDrainTurns
		}
	}
	deadline := time.Now().Add(drainTimeout)
	response := resp
	for drainTurn := 0; drainTurn < maxDrainTurns; drainTurn++ {
		if !reg.HasUnharvestedSettled() && reg.HasInFlight() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			reg.Drain(m.ctx, remaining)
		}
		if err := m.accumulateResponseIntoInput(response); err != nil {
			return response, err
		}
		if err := m.flushSteer(); err != nil {
			return response, err
		}
		delivered, err := m.flushAsyncToolDeliveries()
		if err != nil {
			return response, err
		}
		if !delivered {
			break
		}
		next, err := m.retryCurrentRequest(len(m.steps) + 1 + drainTurn)
		if err != nil {
			return response, err
		}
		response = next
		if err := m.saveResponseToState(response); err != nil {
			return response, err
		}
		if !reg.HasInFlight() && !reg.HasUnharvestedSettled() {
			break
		}
	}
	if reg.HasInFlight() {
		reg.AbortAll("Async tool drain budget exhausted at run end")
		if err := m.dropSettledTasks(); err != nil {
			return response, err
		}
	}
	return response, nil
}

// syncAsyncLastLogs mirrors each live task's last log onto its persisted
// PendingAsyncTools entry (the progress that survives a restart).
func (m *ModelResult) syncAsyncLastLogs() {
	reg := m.registryIfAny()
	if reg == nil || len(m.state.PendingAsyncTools) == 0 {
		return
	}
	for i := range m.state.PendingAsyncTools {
		live := reg.FindByCallID(m.state.PendingAsyncTools[i].CallID)
		if live == nil {
			continue
		}
		if last, ok := live.LastLog(); ok {
			m.state.PendingAsyncTools[i].LastLog = &PendingAsyncToolLastLog{At: last.At, Text: RenderPendingLastLog(last.Data)}
		}
	}
}

func (m *ModelResult) maxTranscriptChars() int {
	if m.input.AsyncTools != nil && m.input.AsyncTools.MaxTranscriptChars > 0 {
		return m.input.AsyncTools.MaxTranscriptChars
	}
	return DefaultMaxTranscriptChars
}

// answerTaskToolCall answers a call to the universal task tool: resolve the
// taskId to its live task (or persisted entry post-restart) and owning
// tool, then dispatch by action. Engine-intercepted: no gates, deadlines,
// Pre/PostToolUse hooks, or doom-loop checkpoint.
func (m *ModelResult) answerTaskToolCall(call ParsedToolCall) callOutcome {
	answer := func(result any, err error) callOutcome {
		res := ToolExecutionResult{CallID: callKey(call), Name: call.Name, Source: ToolSourceClient, Output: result, Error: err}
		if err == nil {
			m.broadcastToolResult(callKey(call), call.Name, ToolSourceClient, result, "")
		}
		return callOutcome{kind: outcomeExecution, call: call, result: res}
	}
	args, ok := call.Arguments.(map[string]any)
	if !ok {
		args = toolInputMap(call)
	}
	input, err := ValidateTaskToolInput(args)
	if err != nil {
		return answer(nil, err)
	}
	var live *ToolTask
	if reg := m.registryIfAny(); reg != nil {
		live = reg.GetTask(input.TaskID)
	}
	var persisted *PendingAsyncTool
	for i := range m.state.PendingAsyncTools {
		if m.state.PendingAsyncTools[i].TaskID == input.TaskID {
			p := m.state.PendingAsyncTools[i]
			persisted = &p
			break
		}
	}
	if live == nil && persisted == nil {
		return answer(map[string]any{"error": "unknown_task", "taskId": input.TaskID, "hint": "No task with this id exists in this conversation. It may belong to another conversation, or its record was dropped."}, nil)
	}
	switch input.ActionOrDefault() {
	case TaskToolActionCancel:
		cancelled := false
		if live != nil {
			cancelled = m.ensureRegistry().CancelTask(input.TaskID, input.ReasonOrEmpty())
		}
		if cancelled {
			return answer(map[string]any{"taskId": input.TaskID, "status": "cancelled"}, nil)
		}
		hint := "This task is owned by an external system — cancel it there (or via the tool’s .cancel() method)."
		if live != nil {
			hint = "The task has already settled."
		}
		return answer(map[string]any{"taskId": input.TaskID, "error": "not_cancellable", "hint": hint}, nil)
	case TaskToolActionSteer:
		if input.Message == nil || *input.Message == "" {
			return answer(nil, errors.New("action 'steer' requires a non-empty `message`"))
		}
		if live == nil || live.Mode() == ToolTaskModeDefer {
			return answer(map[string]any{"taskId": input.TaskID, "error": "not_steerable", "hint": "This task runs in an external system — steer it there."}, nil)
		}
		live.Send(*input.Message)
		return answer(map[string]any{"taskId": input.TaskID, "steered": true}, nil)
	case TaskToolActionResult:
		if settled := TaskToolResultIfSettled(input, live); settled != nil {
			return answer(settled, nil)
		}
	}
	result, err := m.taskToolCheck(input, live, persisted)
	return answer(result, err)
}

// taskToolCheck answers action=check (and the status fallback for result):
// the owning tool's Check.Execute when declared, else the SDK default views.
func (m *ModelResult) taskToolCheck(input TaskToolInput, live *ToolTask, persisted *PendingAsyncTool) (any, error) {
	owner := ""
	if live != nil {
		owner = live.ToolName()
	} else if persisted != nil {
		owner = persisted.Name
	}
	var check *ToolCheckConfig
	if rt := runtimeOf(FindToolByName(m.tools, owner)); rt != nil {
		check = rt.toolCheck()
	}
	schema, execute := ResolveCheckConfig(check)
	params := input.Params
	if params == nil {
		params = map[string]any{}
	}
	if schema != nil && input.Params != nil {
		if err := validateAny(input.Params, schema); err != nil {
			return nil, err
		}
	}
	maxChars := m.maxTranscriptChars()
	if live != nil {
		turn := TurnContext{NumberOfTurns: len(m.stepsSnapshot()) + 1, ToolCallStatus: live.Status(), AccumulatedYieldedEvents: live.AccumulatedYieldedEvents(), Task: &boundTaskHandle{task: live, m: m, maxChars: maxChars}}
		if execute != nil {
			return execute(m.ctx, params, turn)
		}
		return DefaultCheckResult(input, turn.Task, DefaultCheckOptions{MaxTranscriptChars: maxChars}), nil
	}
	turn := TurnContext{NumberOfTurns: len(m.stepsSnapshot()) + 1, ToolCallStatus: persisted.Status}
	if persisted.LastLog != nil {
		turn.AccumulatedYieldedEvents = []any{persisted.LastLog.Text}
	} else {
		turn.AccumulatedYieldedEvents = []any{}
	}
	if execute != nil {
		out, err := execute(m.ctx, params, turn)
		if err != nil {
			return nil, err
		}
		if out != nil {
			return out, nil
		}
	}
	return PersistedTaskCheckResult(input, *persisted), nil
}

// boundTaskHandle routes a check handler's Cancel through the registry.
type boundTaskHandle struct {
	task     *ToolTask
	m        *ModelResult
	maxChars int
}

func (h *boundTaskHandle) TaskID() string                { return h.task.TaskID() }
func (h *boundTaskHandle) ToolName() string              { return h.task.ToolName() }
func (h *boundTaskHandle) Mode() ToolTaskMode            { return h.task.Mode() }
func (h *boundTaskHandle) Status() ToolTaskStatus        { return h.task.Status() }
func (h *boundTaskHandle) StatusView() map[string]any    { return h.task.StatusView() }
func (h *boundTaskHandle) TailLogs(n int) []TaskLogEntry { return h.task.TailLogs(n) }
func (h *boundTaskHandle) Transcript(maxChars int) string {
	if maxChars <= 0 {
		maxChars = h.maxChars
	}
	return h.task.RenderTranscript(maxChars)
}
func (h *boundTaskHandle) Send(message any) { h.task.Send(message) }
func (h *boundTaskHandle) Cancel(reason string) bool {
	return h.m.ensureRegistry().CancelTask(h.task.TaskID(), reason)
}

// AsyncTasks snapshots every async task this run tracks (background and
// deferred), including settled ones.
func (m *ModelResult) AsyncTasks() []PendingAsyncTool {
	if reg := m.registryIfAny(); reg != nil {
		return reg.Snapshot()
	}
	return []PendingAsyncTool{}
}

// CancelTask cancels one in-process async task by task id; the model
// receives a cancelled envelope at the next delivery point. Returns true
// when a working task was cancelled.
func (m *ModelResult) CancelTask(taskID string, reason string) bool {
	if reg := m.registryIfAny(); reg != nil {
		return reg.CancelTask(taskID, reason)
	}
	return false
}

// SendToTask sends a steering message to a running in-process task
// (delivered to its OnMessage handler). Deferred tasks return an error
// wrapping ErrDeferredTaskNotSteerable.
func (m *ModelResult) SendToTask(taskID string, message any) (bool, error) {
	if reg := m.registryIfAny(); reg != nil {
		return reg.SendToTask(taskID, message)
	}
	return false, nil
}
