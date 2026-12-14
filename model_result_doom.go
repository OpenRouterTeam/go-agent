package agent

import (
	"encoding/json"
	"log"
	"strings"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// doomLoopRuntime is the engine-side doom-loop state of one run.
type doomLoopRuntime struct {
	monitor           *DoomLoopMonitor
	escalation        *ResolvedEscalationConfig
	round             int
	decisions         map[string]doomDecision
	keyMaterial       map[string]*LoopKeyResolution // nil value = duplicate call id
	stop              *DoomLoopVerdict
	pendingEscalation *DoomLoopVerdict
}

type doomDecision struct {
	action  DoomLoopAction // "" = proceed
	message string
}

func (d *doomLoopRuntime) init(option any) {
	cfg, enabled, warnings := ResolveDoomLoopOption(option)
	for _, w := range warnings {
		log.Printf("[DoomLoop] %s", w)
	}
	if !enabled {
		return
	}
	d.monitor = NewDoomLoopMonitor(cfg)
	d.escalation = cfg.Escalation
	d.decisions = map[string]doomDecision{}
	d.keyMaterial = map[string]*LoopKeyResolution{}
}

// restore rehydrates detector state from a loaded conversation: streaks
// always; queued steer guidance; and the stop verdict only on decision-only
// resumes (a fresh conversational turn clears the condemnation).
func (d *doomLoopRuntime) restore(m *ModelResult, state ConversationState, decisionResume bool) {
	if d.monitor == nil || state.DoomLoop == nil {
		return
	}
	d.monitor.Restore(*state.DoomLoop)
	for _, msg := range state.DoomLoop.PendingSteer {
		m.queueSteer(msg)
	}
	if state.DoomLoop.StopVerdict != nil && decisionResume {
		v := *state.DoomLoop.StopVerdict
		d.stop = &v
	}
}

// persist writes the detector snapshot (plus engine-owned stop verdict and
// queued steer) into the state.
func (d *doomLoopRuntime) persist(m *ModelResult) {
	if d.monitor == nil {
		return
	}
	snap := d.monitor.GetState()
	if d.stop != nil {
		v := *d.stop
		snap.StopVerdict = &v
	}
	m.steerMu.Lock()
	if len(m.steer) > 0 {
		snap.PendingSteer = append([]string{}, m.steer...)
	}
	m.steerMu.Unlock()
	m.state.DoomLoop = &snap
}

// beginDoomLoopRound advances the round counter and declares the batch's
// calls (only calls that will actually be checked) before any is scored.
func (m *ModelResult) beginDoomLoopRound(batch []ParsedToolCall) {
	d := &m.doom
	if d.monitor == nil {
		return
	}
	d.round++
	d.decisions = map[string]doomDecision{}
	d.keyMaterial = map[string]*LoopKeyResolution{}
	var declared []DoomLoopRoundCall
	for _, c := range batch {
		t := FindToolByName(m.tools, c.Name)
		if t == nil || !IsAutoResolvableTool(t) {
			continue
		}
		m.asyncMu.Lock()
		_, denied := m.hookDenied[callKey(c)]
		m.asyncMu.Unlock()
		if denied {
			continue
		}
		if isRawStringArgs(c) {
			declared = append(declared, DoomLoopRoundCall{ToolName: c.Name, KeyMaterial: c.Arguments})
			continue
		}
		res := ResolveLoopKeyMaterial(loopKeyOf(t), toolInputMap(c))
		if _, dup := d.keyMaterial[callKey(c)]; dup {
			d.keyMaterial[callKey(c)] = nil
		} else {
			r := res
			d.keyMaterial[callKey(c)] = &r
		}
		if res.Kind == LoopKeyResolutionExempt {
			continue
		}
		declared = append(declared, DoomLoopRoundCall{ToolName: c.Name, KeyMaterial: res.KeyMaterial})
	}
	d.monitor.DeclareRound(d.round, declared)
}

func loopKeyOf(t Tool) *ToolLoopKey {
	if lk, ok := t.(ToolWithLoopKey); ok {
		return lk.LoopKey()
	}
	if lk, ok := unwrapTool(t).(ToolWithLoopKey); ok {
		return lk.LoopKey()
	}
	return nil
}

// enqueueDoomLoopEvaluation records one call against the monitor (with the
// fallback identity when key material is unhashable) and resolves the
// action. Detection never fails a call: an unhashable identity proceeds.
func (m *ModelResult) enqueueDoomLoopEvaluation(toolName string, keyMaterial any, fallback any, hasFallback bool, allowBlock bool, detector DoomLoopDetectorKind, call *ParsedToolCall) doomDecision {
	d := &m.doom
	if d.monitor == nil {
		return doomDecision{}
	}
	opts := DoomLoopRecordOptions{DisallowBlock: !allowBlock, Detector: detector}
	record, err := d.monitor.RecordToolCallWithOptions(toolName, keyMaterial, d.round, opts)
	if err != nil {
		if !hasFallback {
			log.Printf("[DoomLoop] could not fingerprint call to %q; skipping detection for this call: %v", toolName, err)
			return doomDecision{}
		}
		log.Printf("[DoomLoop] could not fingerprint call to %q; falling back to full arguments: %v", toolName, err)
		record, err = d.monitor.RecordToolCallWithOptions(toolName, fallback, d.round, opts)
		if err != nil {
			log.Printf("[DoomLoop] fallback identity for %q also unhashable; skipping detection for this call: %v", toolName, err)
			return doomDecision{}
		}
	}
	key := toolName + "\n" + record.Fingerprint
	if record.DuplicateInRound {
		return d.decisions[key]
	}
	if record.Verdict == nil {
		d.decisions[key] = doomDecision{}
		return doomDecision{}
	}
	action := m.applyDoomLoopVerdict(*record.Verdict, call)
	dec := doomDecision{action: action, message: record.Verdict.Message}
	d.decisions[key] = dec
	m.applyDoomLoopSideEffects(action, *record.Verdict)
	return dec
}

// checkDoomLoopBeforeExecution is the per-call checkpoint run before
// PreToolUse/execution. block and stop refuse the call.
func (m *ModelResult) checkDoomLoopBeforeExecution(t Tool, call ParsedToolCall) (bool, string) {
	d := &m.doom
	if d.monitor == nil {
		return false, ""
	}
	var decision doomDecision
	if isRawStringArgs(call) {
		decision = m.enqueueDoomLoopEvaluation(call.Name, call.Arguments, nil, false, true, DoomLoopDetectorToolFingerprint, &call)
	} else {
		args := toolInputMap(call)
		var res LoopKeyResolution
		if cached, ok := d.keyMaterial[callKey(call)]; ok && cached != nil {
			res = *cached
		} else {
			res = ResolveLoopKeyMaterial(loopKeyOf(t), args)
		}
		if res.Kind == LoopKeyResolutionExempt {
			return false, ""
		}
		if res.Kind == LoopKeyResolutionFallback && res.Warning != "" {
			log.Printf("[DoomLoop] tool %q: %s", call.Name, res.Warning)
		}
		sameAsArgs := false
		if a, err := CanonicalizeKeyMaterial(res.KeyMaterial); err == nil {
			if b, err := CanonicalizeKeyMaterial(args); err == nil && a == b {
				sameAsArgs = true
			}
		}
		decision = m.enqueueDoomLoopEvaluation(call.Name, res.KeyMaterial, args, !sameAsArgs, true, DoomLoopDetectorToolFingerprint, &call)
	}
	if decision.action == DoomLoopActionBlock || decision.action == DoomLoopActionStop {
		msg := decision.message
		if msg == "" {
			msg = "Doom loop suspected: tool \"" + call.Name + "\" is repeating identical calls. Repeating the call will not change the result. Take a different approach."
		}
		return true, msg
	}
	return false, ""
}

// applyDoomLoopVerdict emits DoomLoopDetected and resolves the final action
// (last override wins; non-blockable verdicts downgrade block to observe;
// escalate without budget downgrades to observe).
func (m *ModelResult) applyDoomLoopVerdict(v DoomLoopVerdict, call *ParsedToolCall) DoomLoopAction {
	action := v.Action
	if m.hooksManager != nil {
		payload := DoomLoopDetectedPayload{Detector: v.Detector, Action: v.Action, Streak: v.Streak, Fingerprint: v.Fingerprint, ToolName: v.ToolName, Message: v.Message}
		if call != nil {
			if args, ok := call.Arguments.(map[string]any); ok {
				payload.ToolInput = args
			}
		}
		emit, err := m.hooksManager.EmitDoomLoopDetected(payload, m.hookEmitOptions(v.ToolName))
		if err != nil {
			log.Printf("[DoomLoopDetected] hook error: %v", err)
		}
		for _, r := range emit.Results {
			if r.OverrideAction != "" {
				action = r.OverrideAction
			}
		}
	}
	if v.Detector != DoomLoopDetectorToolFingerprint && action == DoomLoopActionBlock {
		action = DoomLoopActionObserve
	}
	if action == DoomLoopActionEscalate && !m.doom.monitor.CanEscalate() {
		action = DoomLoopActionObserve
	}
	return action
}

func (m *ModelResult) applyDoomLoopSideEffects(action DoomLoopAction, v DoomLoopVerdict) {
	switch action {
	case DoomLoopActionSteer:
		m.queueSteer(v.Message)
	case DoomLoopActionEscalate:
		if m.doom.pendingEscalation == nil {
			verdict := v
			m.doom.pendingEscalation = &verdict
			m.queueSteer(v.Message + " An escalated turn follows: use the additional guidance to change course.")
		}
	case DoomLoopActionStop:
		verdict := v
		m.doom.stop = &verdict
	}
}

// applyDoomLoopEscalation consumes a pending escalation into one-turn
// request overrides (model swap and/or a forced advisor consult) applied to
// this dispatch only.
func (m *ModelResult) applyDoomLoopEscalation(req components.ResponsesRequest) components.ResponsesRequest {
	d := &m.doom
	verdict := d.pendingEscalation
	d.pendingEscalation = nil
	if verdict == nil || d.escalation == nil || d.monitor == nil || !d.monitor.CanEscalate() {
		return req
	}
	d.monitor.ConsumeEscalation()
	out := req
	if d.escalation.Model != "" {
		model := d.escalation.Model
		out.Model = &model
		out.Models = nil
	}
	if doomLoopAdvisorEnabled(d.escalation.Advisor) {
		// Wire keys are snake_case in the Go SDK's AdvisorServerToolConfig;
		// caller keys given in upstream camelCase are normalized.
		params := map[string]any{
			"forward_transcript": true,
			"instructions":       "You are an escalation advisor. The executing model appears stuck in a loop: " + verdict.Message + " Diagnose why its approach is failing and give concrete, specific instructions for a DIFFERENT approach. Do not restate the problem.",
		}
		if extra, ok := d.escalation.Advisor.(map[string]any); ok {
			for k, v := range extra {
				params[camelToSnake(k)] = v
			}
		}
		var advisor components.ResponsesRequestToolUnion
		if b, err := json.Marshal(map[string]any{"type": "openrouter:advisor", "parameters": params}); err == nil {
			if json.Unmarshal(b, &advisor) == nil {
				out.Tools = append(append([]components.ResponsesRequestToolUnion{}, req.Tools...), advisor)
			}
		}
		choice := components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(components.ToolChoiceAllowed{
			Mode:  components.CreateModeModeRequired(components.ModeRequiredRequired),
			Tools: []map[string]any{{"type": "openrouter:advisor"}},
			Type:  components.ToolChoiceAllowedTypeAllowedTools,
		})
		out.ToolChoice = &choice
	}
	return out
}

// checkDoomLoopForResponse is the step-level checkpoint on each fresh
// response: text detectors, then server-tool fingerprints (post-execution,
// so block is not available).
func (m *ModelResult) checkDoomLoopForResponse(resp components.OpenResponsesResult) {
	d := &m.doom
	if d.monitor == nil {
		return
	}
	if v := d.monitor.RecordAssistantText(ExtractTextFromResponse(resp)); v != nil {
		action := m.applyDoomLoopVerdict(*v, nil)
		m.applyDoomLoopSideEffects(action, *v)
	}
	for _, item := range resp.Output {
		if item.OutputMessageItem != nil || item.OutputReasoningItem != nil || item.OutputFunctionCallItem != nil {
			continue
		}
		identity, typ := serverToolIdentity(item)
		if identity == nil || typ == "" {
			continue
		}
		m.enqueueDoomLoopEvaluation("server:"+typ, identity, nil, false, false, DoomLoopDetectorServerToolFingerprint, nil)
	}
}

// serverToolIdentity extracts the call identity echoed on a server-tool
// output item: every field except volatile per-invocation ones (ids,
// status, timing) and the result payload.
func serverToolIdentity(item components.OutputItems) (map[string]any, string) {
	b, err := json.Marshal(item)
	if err != nil {
		return nil, ""
	}
	var raw map[string]any
	if json.Unmarshal(b, &raw) != nil {
		return nil, ""
	}
	typ, _ := raw["type"].(string)
	volatile := map[string]bool{"id": true, "type": true, "status": true, "output": true, "result": true, "results": true, "error": true}
	identity := map[string]any{}
	for k, v := range raw {
		if volatile[k] {
			continue
		}
		identity[k] = v
	}
	if len(identity) == 0 {
		return nil, typ
	}
	return identity, typ
}

func (m *ModelResult) queueSteer(message string) {
	m.steerMu.Lock()
	defer m.steerMu.Unlock()
	for _, existing := range m.steer {
		if existing == message {
			return
		}
	}
	m.steer = append(m.steer, message)
}

// QueueUserMessage queues a user-role message for injection at the next
// safe turn boundary (never between a dangling function_call and its
// output). Delivery requires a further dispatch.
func (m *ModelResult) QueueUserMessage(text string) { m.queueSteer(text) }

// flushSteer injects queued steer guidance as one user message.
func (m *ModelResult) flushSteer() error {
	m.steerMu.Lock()
	if len(m.steer) == 0 {
		m.steerMu.Unlock()
		return nil
	}
	prompt := strings.Join(m.steer, "\n")
	m.steer = nil
	m.steerMu.Unlock()
	return m.injectAppendPromptMessage(prompt)
}

// sealDoomLoopStop synthesizes halt-error outputs for every unresolved
// function_call of resp, so persisted history stays well-formed.
func (m *ModelResult) sealDoomLoopStop(resp components.OpenResponsesResult, resolved map[string]bool) error {
	msg := "Run halted by doom-loop detection."
	if m.doom.stop != nil {
		msg = "Run halted by doom-loop detection: " + m.doom.stop.Message
	}
	var outputs []components.InputsUnion1
	for _, c := range ExtractToolCallsFromResponse(resp) {
		if resolved[callKey(c)] {
			continue
		}
		outputs = append(outputs, errorOutput(callKey(c), msg))
	}
	return m.saveToolResultsToState(outputs)
}

// camelToSnake converts an upstream camelCase parameter key to the Go SDK's
// snake_case wire key (already-snake keys pass through).
func camelToSnake(key string) string {
	var b strings.Builder
	for i, r := range key {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
