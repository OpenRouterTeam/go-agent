package agent

import (
	"encoding/json"
	"fmt"
	"log"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func (m *ModelResult) setPrepared(callID string, p preparedCall) {
	m.asyncMu.Lock()
	m.prepared[callID] = p
	m.asyncMu.Unlock()
}

func (m *ModelResult) getPrepared(callID string) (preparedCall, bool) {
	m.asyncMu.Lock()
	defer m.asyncMu.Unlock()
	p, ok := m.prepared[callID]
	return p, ok
}

func (m *ModelResult) clearPrepared() {
	m.asyncMu.Lock()
	m.prepared = map[string]preparedCall{}
	m.hookDenied = map[string]string{}
	m.asyncMu.Unlock()
}

func gateKey(phase, responseKey string, occurrence int) string {
	b, _ := json.Marshal([]any{phase, responseKey, occurrence})
	return string(b)
}

// currentResponseKey identifies the latest dispatched response; every gate
// call site passes the latest response.
func (m *ModelResult) currentResponseKey(resp components.OpenResponsesResult) string {
	return fmt.Sprintf("%s:%d", resp.ID, m.turnIndex)
}

// emitPermissionRequest emits the PermissionRequest hook before pausing for
// approval. Returns allow / deny / ask_user (the default, and the decision
// with no HooksManager). Last-wins across handlers.
func (m *ModelResult) emitPermissionRequest(call ParsedToolCall) (PermissionDecision, string, error) {
	if m.hooksManager == nil || isRawStringArgs(call) {
		return PermissionDecisionAskUser, "", nil
	}
	t := FindToolByName(m.tools, call.Name)
	riskLevel := RiskLevelLow
	rt := runtimeOf(t)
	switch {
	case m.input.Approval != nil || (rt != nil && rt.approvalIsFunc()):
		riskLevel = RiskLevelHigh
	case rt != nil && rt.requireApprovalFlag():
		riskLevel = RiskLevelMedium
	}
	emit, err := m.hooksManager.EmitPermissionRequest(PermissionRequestPayload{ToolName: call.Name, ToolInput: resolveHookToolInput(t, call), RiskLevel: riskLevel}, m.hookEmitOptions(call.Name))
	if err != nil {
		return PermissionDecisionAskUser, "", fmt.Errorf("PermissionRequest hook: %w", err)
	}
	if len(emit.Results) == 0 {
		return PermissionDecisionAskUser, "", nil
	}
	last := emit.Results[len(emit.Results)-1]
	return last.Decision, last.Reason, nil
}

// prepareToolCallForApproval runs PreToolUse for a call before it executes,
// recording a block or the effective (possibly mutated) input.
func (m *ModelResult) prepareToolCallForApproval(call ParsedToolCall) (ParsedToolCall, error) {
	if m.hooksManager == nil || isRawStringArgs(call) {
		return call, nil
	}
	t := FindToolByName(m.tools, call.Name)
	pre, err := m.hooksManager.EmitPreToolUse(PreToolUsePayload{ToolName: call.Name, ToolInput: resolveHookToolInput(t, call)}, m.hookEmitOptions(call.Name))
	if err != nil {
		return call, fmt.Errorf("PreToolUse hook: %w", err)
	}
	if pre.Blocked {
		reason := pre.BlockReason
		if reason == "" {
			reason = "Blocked by PreToolUse hook"
		}
		m.setPrepared(callKey(call), preparedCall{blocked: true, reason: reason, call: call})
		return call, nil
	}
	effective := call
	if pre.Mutated {
		effective.Arguments = pre.FinalPayload.ToolInput
		effective.RawArgs = ""
	}
	m.setPrepared(callKey(call), preparedCall{call: effective, mutated: pre.Mutated})
	return effective, nil
}

func (m *ModelResult) emitPreparedFailure(call ParsedToolCall, reason string) {
	if m.hooksManager == nil {
		return
	}
	t := FindToolByName(m.tools, call.Name)
	if _, err := m.hooksManager.EmitPostToolUseFailure(PostToolUseFailurePayload{ToolName: call.Name, ToolInput: resolveHookToolInput(t, call), Error: fmt.Errorf("%s", reason)}, m.hookEmitOptions(call.Name)); err != nil {
		log.Printf("[PostToolUseFailure] hook error: %v", err)
	}
}

func (m *ModelResult) blockPreparedToolCall(call ParsedToolCall, reason string) {
	m.setPrepared(callKey(call), preparedCall{blocked: true, reason: reason, call: call})
	m.emitPreparedFailure(call, reason)
}

// mutatedInputRequiresApproval re-checks only approval sources whose answer
// can depend on the input.
func (m *ModelResult) mutatedInputRequiresApproval(call ParsedToolCall, turn TurnContext) (bool, error) {
	t := FindToolByName(m.tools, call.Name)
	if m.input.Approval != nil {
		return ToolRequiresApproval(m.ctx, t, call, turn, m.input.Approval)
	}
	rt := runtimeOf(t)
	if rt == nil || !rt.approvalIsFunc() {
		return false, nil
	}
	return ToolRequiresApproval(m.ctx, t, call, turn, nil)
}

// prepareAfterInitialApproval runs PreToolUse for a call that passed the
// initial gate; a mutated input is validated and, when the approval source
// depends on input, re-gated (once per occurrence).
func (m *ModelResult) prepareAfterInitialApproval(call ParsedToolCall, turn TurnContext, responseKey string, occurrence int) (string, error) {
	effective, err := m.prepareToolCallForApproval(call)
	if err != nil {
		return "", err
	}
	p, ok := m.getPrepared(callKey(call))
	if !ok || p.blocked || !p.mutated {
		if ok && p.blocked {
			return "blocked", nil
		}
		return "ready", nil
	}
	t := FindToolByName(m.tools, effective.Name)
	if rt := runtimeOf(t); rt != nil {
		if _, parsed, err := rt.parseToolArgs(callArgsValue(effective)); err != nil || parsed == nil {
			m.blockPreparedToolCall(effective, fmt.Sprintf("PreToolUse produced invalid input for %q", effective.Name))
			return "blocked", nil
		}
	}
	key := gateKey("mutated", responseKey, occurrence)
	if m.gates[key] {
		return "ready", nil
	}
	m.gates[key] = true
	needs, err := m.mutatedInputRequiresApproval(effective, turn)
	if err != nil {
		return "", err
	}
	if !needs {
		return "ready", nil
	}
	decision, reason, err := m.emitPermissionRequest(effective)
	if err != nil {
		return "", err
	}
	switch decision {
	case PermissionDecisionAllow:
		return "ready", nil
	case PermissionDecisionDeny:
		if reason == "" {
			reason = "Denied by PermissionRequest hook"
		}
		m.blockPreparedToolCall(effective, reason)
		return "blocked", nil
	}
	return "pending", nil
}

type deniedCall struct {
	call   ParsedToolCall
	reason string
}

// handleApprovalCheck gates a response's tool calls: doom-loop checks,
// approval partitioning, PermissionRequest decisions and PreToolUse
// preparation. Each call occurrence of a response is gated at most once per
// run (upstream #94). When any call still needs a human decision the turn
// pauses: the auto-approved calls execute first (unless skipAuto — a met
// stop condition with AllowFinalResponse false — saves them as skipped,
// upstream #143) and their results are persisted as unsent with the
// pending calls. Returns true when paused.
func (m *ModelResult) handleApprovalCheck(supplied []ParsedToolCall, round int, resp components.OpenResponsesResult, skipAuto bool) (bool, error) {
	if len(m.tools) == 0 {
		return false, nil
	}
	turn := BuildTurnContext(nil, round, &m.req)
	responseKey := m.currentResponseKey(resp)
	calls := ExtractToolCallsFromResponse(resp)
	if len(calls) == 0 {
		calls = supplied
	}
	occurrences := map[string]int{}
	for i, c := range calls {
		if _, seen := occurrences[callKey(c)]; !seen {
			occurrences[callKey(c)] = i
		}
	}

	var unseenKeys []ParsedToolCall
	for i, c := range calls {
		if !m.gates[gateKey("initial", responseKey, i)] {
			unseenKeys = append(unseenKeys, c)
		}
	}
	m.beginDoomLoopRound(unseenKeys)
	var unseen, blocked []ParsedToolCall
	for i, c := range calls {
		key := gateKey("initial", responseKey, i)
		if m.gates[key] {
			continue
		}
		m.gates[key] = true
		if t := FindToolByName(m.tools, c.Name); t != nil && IsAutoResolvableTool(t) {
			isBlocked, reason := m.checkDoomLoopBeforeExecution(t, c)
			if isBlocked {
				m.setPrepared(callKey(c), preparedCall{blocked: true, reason: reason, call: c})
				blocked = append(blocked, c)
				continue
			}
		}
		unseen = append(unseen, c)
	}
	if len(unseen) == 0 && len(blocked) == 0 {
		return false, nil
	}

	needsApproval, autoExecute, err := m.partitionForApproval(unseen, turn)
	if err != nil {
		return false, err
	}

	var denied []deniedCall
	var stillPending []ParsedToolCall
	var allowed []ParsedToolCall
	if m.hooksManager != nil {
		for _, c := range needsApproval {
			decision, reason, err := m.emitPermissionRequest(c)
			if err != nil {
				return false, err
			}
			switch decision {
			case PermissionDecisionDeny:
				if reason == "" {
					reason = "Denied by PermissionRequest hook"
				}
				denied = append(denied, deniedCall{c, reason})
			case PermissionDecisionAllow:
				allowed = append(allowed, c)
			default:
				stillPending = append(stillPending, c)
			}
		}
	} else {
		stillPending = append(stillPending, needsApproval...)
	}
	survivors := append(append([]ParsedToolCall{}, autoExecute...), allowed...)
	for _, c := range survivors {
		t := FindToolByName(m.tools, c.Name)
		if t == nil || !IsAutoResolvableTool(t) {
			continue
		}
		result, err := m.prepareAfterInitialApproval(c, turn, responseKey, occurrences[callKey(c)])
		if err != nil {
			return false, err
		}
		if result == "pending" {
			if p, ok := m.getPrepared(callKey(c)); ok && !p.blocked {
				stillPending = append(stillPending, p.call)
			}
		}
	}

	if len(stillPending) == 0 {
		m.asyncMu.Lock()
		for _, d := range denied {
			m.hookDenied[callKey(d.call)] = d.reason
		}
		m.asyncMu.Unlock()
		return false, nil
	}

	pendingIDs := map[string]bool{}
	for _, c := range stillPending {
		pendingIDs[callKey(c)] = true
	}
	var executableNow []ParsedToolCall
	for _, c := range survivors {
		if !pendingIDs[callKey(c)] {
			executableNow = append(executableNow, c)
		}
	}
	executableNow = append(executableNow, blocked...)
	var unsent []UnsentToolResult
	if skipAuto {
		for _, c := range executableNow {
			unsent = append(unsent, CreateRejectedResult(c, "Tool execution skipped: stop condition met"))
		}
	} else {
		unsent, err = m.executeAutoApproveTools(executableNow, turn)
		if err != nil {
			return false, err
		}
	}
	for _, d := range denied {
		unsent = append(unsent, CreateRejectedResult(d.call, d.reason))
	}
	var pendingCalls []ParsedToolCall
	for _, c := range stillPending {
		if _, ok := m.getPrepared(callKey(c)); ok {
			c.PreToolUseApplied = true
		}
		pendingCalls = append(pendingCalls, c)
	}
	m.state.PendingToolCalls = pendingCalls
	m.state.Status = ConversationStatusAwaitingApproval
	if len(unsent) > 0 {
		m.state.UnsentToolResults = unsent
	}
	if err := m.saveState(); err != nil {
		return false, err
	}
	m.clearPrepared()
	m.setFinal(resp)
	return true, nil
}

func (m *ModelResult) partitionForApproval(calls []ParsedToolCall, turn TurnContext) (needs, auto []ParsedToolCall, err error) {
	for _, c := range calls {
		t := FindToolByName(m.tools, c.Name)
		if t == nil && m.input.Approval == nil {
			auto = append(auto, c)
			continue
		}
		req, err := ToolRequiresApproval(m.ctx, t, c, turn, m.input.Approval)
		if err != nil {
			return nil, nil, err
		}
		if req {
			needs = append(needs, c)
		} else {
			auto = append(auto, c)
		}
	}
	return needs, auto, nil
}

func findPending(pending []ParsedToolCall, id string) (int, bool) {
	for i, c := range pending {
		if c.CallID == id || c.ID == id {
			return i, true
		}
	}
	return -1, false
}

// processApprovalDecisions applies approve/reject decisions to a paused
// conversation. Returns the continuation response when unsent results were
// sent to the model (sent true).
func (m *ModelResult) processApprovalDecisions() (components.OpenResponsesResult, bool, error) {
	pending := append([]ParsedToolCall{}, m.state.PendingToolCalls...)
	unsent := append([]UnsentToolResult{}, m.state.UnsentToolResults...)
	turn := BuildTurnContext(nil, len(m.steps)+1, &m.req)
	prevID := "unknown"
	if m.state.PreviousResponseID != nil {
		prevID = *m.state.PreviousResponseID
	}
	secondGatePaused := map[string]bool{}
	hitlPaused := map[string]bool{}
	for _, id := range m.approved {
		idx, ok := findPending(pending, id)
		if !ok {
			continue
		}
		call := pending[idx]
		t := FindToolByName(m.tools, call.Name)
		if t == nil || !IsAutoResolvableTool(t) {
			unsent = append(unsent, CreateRejectedResult(call, "Tool not found or not executable"))
			continue
		}
		if !call.PreToolUseApplied {
			result, err := m.prepareAfterInitialApproval(call, turn, "persisted:"+prevID, idx)
			if err != nil {
				return components.OpenResponsesResult{}, false, err
			}
			if result == "pending" {
				if p, ok := m.getPrepared(callKey(call)); ok && !p.blocked {
					updated := p.call
					updated.PreToolUseApplied = true
					pending[idx] = updated
				}
				secondGatePaused[id] = true
				continue
			}
		}
		r, err := m.executeToolForUnsentResult(t, call, turn, false)
		if err != nil {
			return components.OpenResponsesResult{}, false, err
		}
		if r == nil {
			hitlPaused[id] = true
			continue
		}
		unsent = append(unsent, *r)
	}
	for _, id := range m.rejected {
		idx, ok := findPending(pending, id)
		if !ok {
			continue
		}
		call := pending[idx]
		const reason = "Rejected by user"
		if call.PreToolUseApplied {
			m.emitPreparedFailure(call, reason)
		}
		m.asyncMu.Lock()
		delete(m.prepared, callKey(call))
		delete(m.hookDenied, callKey(call))
		m.asyncMu.Unlock()
		unsent = append(unsent, CreateRejectedResult(call, reason))
	}
	processed := map[string]bool{}
	for _, id := range append(append([]string{}, m.approved...), m.rejected...) {
		if !hitlPaused[id] && !secondGatePaused[id] {
			processed[id] = true
		}
	}
	var remaining []ParsedToolCall
	unresolvedApprovals := 0
	for _, c := range pending {
		if processed[c.CallID] || processed[c.ID] {
			continue
		}
		remaining = append(remaining, c)
		if !hitlPaused[c.CallID] && !hitlPaused[c.ID] {
			unresolvedApprovals++
		}
	}
	switch {
	case unresolvedApprovals > 0:
		m.state.Status = ConversationStatusAwaitingApproval
	case len(hitlPaused) > 0:
		m.state.Status = ConversationStatusAwaitingHITL
	default:
		m.state.Status = ConversationStatusInProgress
	}
	m.state.PendingToolCalls = remaining
	m.state.UnsentToolResults = unsent
	if m.state.Status == ConversationStatusInProgress && m.doom.stop != nil {
		m.toolChoice.reset()
	}
	if err := m.saveState(); err != nil {
		return components.OpenResponsesResult{}, false, err
	}
	if m.state.Status != ConversationStatusInProgress {
		m.clearPrepared()
		return components.OpenResponsesResult{}, false, nil
	}
	if m.doom.stop != nil {
		return components.OpenResponsesResult{}, false, nil
	}
	return m.continueWithUnsentResults(turn)
}

// continueWithUnsentResults appends the recorded tool outputs after their
// function_call items in history and sends the continuation request.
func (m *ModelResult) continueWithUnsentResults(turn TurnContext) (components.OpenResponsesResult, bool, error) {
	if len(m.state.UnsentToolResults) == 0 {
		m.state.Status = ConversationStatusComplete
		return components.OpenResponsesResult{}, false, m.saveState()
	}
	outputs, err := UnsentResultsToAPIFormatWithError(m.state.UnsentToolResults)
	if err != nil {
		return components.OpenResponsesResult{}, false, err
	}
	for i := range outputs {
		if outputs[i].FunctionCallOutputItem != nil {
			o := *outputs[i].FunctionCallOutputItem
			o.ID = functionCallOutput(o.CallID, "").FunctionCallOutputItem.ID
			outputs[i] = components.CreateInputsUnion1FunctionCallOutputItem(o)
		}
	}
	m.state = AppendToMessages(m.state, outputs...)
	m.state.UnsentToolResults = nil
	if err := m.saveState(); err != nil {
		return components.OpenResponsesResult{}, false, err
	}
	if err := m.resolveAsyncFunctionsForTurn(turn); err != nil {
		return components.OpenResponsesResult{}, false, err
	}
	m.req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(append([]components.InputsUnion1{}, m.state.Messages...)))
	m.req = m.toolChoice.applyResolved(m.req)
	resp, err := m.sendTurn(m.req, ModelCallTurnTypeResume, turn.NumberOfTurns)
	if err != nil {
		return components.OpenResponsesResult{}, false, err
	}
	return resp, true, nil
}
