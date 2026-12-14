package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// ToolTaskAlreadySettledError is returned by ResumeToolResults (and the
// deferred tool Resolve / Fail / Cancel methods) when the target task was
// already settled — the at-most-once guard against double resolution and
// replayed webhooks. Opt out per call with IfSettled "ignore".
type ToolTaskAlreadySettledError struct {
	TaskID string
	CallID string
}

func (e *ToolTaskAlreadySettledError) Error() string {
	return fmt.Sprintf("Tool task %q (call %s) has already been settled", e.TaskID, e.CallID)
}

// NewToolTaskAlreadySettledError constructs the error.
func NewToolTaskAlreadySettledError(taskID, callID string) *ToolTaskAlreadySettledError {
	return &ToolTaskAlreadySettledError{TaskID: taskID, CallID: callID}
}

// ToolTaskResultEnvelopeType is the envelope's `type` discriminator.
const ToolTaskResultEnvelopeType = "tool_task_result"

// ToolTaskResultEnvelope is the tool_task_result envelope injected as a
// user-role message when an async tool's result arrives. Never a second
// function_call_output — the pending placeholder already paired the original
// function_call in history, and providers reject duplicate outputs for one
// callId.
type ToolTaskResultEnvelope struct {
	// Type is always "tool_task_result" (filled in when empty).
	Type   string                `json:"type"`
	Tool   string                `json:"tool"`
	TaskID string                `json:"taskId"`
	CallID string                `json:"callId"`
	Status ToolTaskOutcomeStatus `json:"status"`
	// Result is present for completed envelopes (omitted when nil).
	Result any `json:"result,omitempty"`
	// Error is present otherwise (omitted when empty).
	Error string `json:"error,omitempty"`
}

// EnvelopeFromSettled builds the envelope for an in-process settlement.
func EnvelopeFromSettled(s SettledToolTask) ToolTaskResultEnvelope {
	return ToolTaskResultEnvelope{
		Type:   ToolTaskResultEnvelopeType,
		Tool:   s.Name,
		TaskID: s.TaskID,
		CallID: s.CallID,
		Status: s.Status,
		Result: s.Result,
		Error:  s.Error,
	}
}

// MarshalTaskResultEnvelope is JSON.stringify(envelope): compact, no HTML
// escaping, keys in upstream order.
func MarshalTaskResultEnvelope(envelope ToolTaskResultEnvelope) (string, error) {
	if envelope.Type == "" {
		envelope.Type = ToolTaskResultEnvelopeType
	}
	s, ok := toolTaskJSON(envelope)
	if !ok {
		return "", fmt.Errorf("marshal tool_task_result envelope for task %q: unserializable result", envelope.TaskID)
	}
	return s, nil
}

// TaskResultMessageContent renders `<boundary>\n<json>\n<json>...` — the
// content of one injected user message carrying one or more envelopes (the
// in-process delivery path batches every settlement of a flush into one
// message).
func TaskResultMessageContent(envelopes ...ToolTaskResultEnvelope) (string, error) {
	content := TaskResultBoundary
	for _, env := range envelopes {
		s, err := MarshalTaskResultEnvelope(env)
		if err != nil {
			return "", err
		}
		content += "\n" + s
	}
	return content, nil
}

// BuildTaskResultMessage builds the user-role message carrying a
// task-result envelope: `${TaskResultBoundary}\n${JSON.stringify(envelope)}`.
// An unserializable result is replaced by its fmt rendering so a delivery is
// never dropped.
func BuildTaskResultMessage(envelope ToolTaskResultEnvelope) components.InputsUnion1 {
	content, err := TaskResultMessageContent(envelope)
	if err != nil {
		envelope.Result = fmt.Sprint(envelope.Result)
		content, _ = TaskResultMessageContent(envelope)
	}
	return easyMessage("user", components.CreateEasyInputMessageContentUnion2Str(content))
}

// ResumeToolResultEntry is one task resolution, identified by TaskID
// (typical — it is what the external system knows) or CallID. An entry with
// a non-empty Error reports a failure (Status refines it: failed (default),
// cancelled, or expired); otherwise Output is the successful result.
type ResumeToolResultEntry struct {
	TaskID string
	CallID string
	Output any
	Error  string
	Status ToolTaskOutcomeStatus
}

// IfSettledPolicy selects ResumeToolResults' behavior for an already
// settled task.
type IfSettledPolicy string

const (
	// IfSettledThrow (default) returns *ToolTaskAlreadySettledError.
	IfSettledThrow IfSettledPolicy = "throw"
	// IfSettledIgnore skips the entry.
	IfSettledIgnore IfSettledPolicy = "ignore"
)

// ResumeToolResultsRequest configures ResumeToolResults.
type ResumeToolResultsRequest struct {
	// State loads and saves the conversation. Required.
	State StateAccessor
	// Tools validates each Output against the owning tool's output schema
	// (and its schema fingerprint). When nil, outputs are appended
	// unvalidated — prefer the typed deferred-tool methods.
	Tools   []Tool
	Results []ResumeToolResultEntry
	// IfSettled defaults to IfSettledThrow.
	IfSettled IfSettledPolicy
	// Run, when set, continues the conversation immediately (State and Input
	// are supplied by the SDK) and the ModelResult is returned.
	Run *CallModelInput
	// ExpectToolName / ExpectTool are ownership guards: every resolved task
	// must belong to this tool (by name, and by schema fingerprint when
	// ExpectTool is set) or nothing is persisted.
	ExpectToolName string
	ExpectTool     Tool
}

// ResumeToolResults delivers results for pending async tool tasks (started
// by deferred tools, or background tasks orphaned across a run boundary)
// into a persisted conversation — typically from another process (a webhook
// handler, a queue worker). It enforces at-most-once settlement, validates
// outputs when Tools is supplied, appends one tool_task_result envelope per
// entry, marks the tasks settled and persists the state. With Run it
// continues the conversation and returns the ModelResult; otherwise it
// returns nil and the results ride along on the next CallModel. When every
// entry was skipped under IfSettledIgnore nothing is recorded or run.
//
// SECURITY: this injects values the model treats as tool results —
// authenticate the caller first. CONCURRENCY: a read-modify-write over the
// StateAccessor; serialize calls per conversation. HOOKS: PostToolUse does
// not fire here (hooks are run-scoped).
func ResumeToolResults(ctx context.Context, client ResponseSender, req ResumeToolResultsRequest) (*ModelResult, error) {
	if req.State == nil {
		return nil, errors.New("resumeToolResults: a StateAccessor is required")
	}
	loaded, err := req.State.Load(ctx)
	if err != nil {
		return nil, err
	}
	if loaded == nil {
		return nil, errors.New("resumeToolResults: no conversation state found for the given StateAccessor")
	}
	state := *loaded
	pending := state.PendingAsyncTools
	settledIDs := map[string]bool{}
	for _, id := range state.SettledAsyncCallIDs {
		settledIDs[id] = true
	}
	var envelopes []components.InputsUnion1
	settledNow := map[string]ToolTaskStatus{}
	var settledOrder []string
	for _, entry := range req.Results {
		task, err := resolvePendingTask(entry, pending, settledIDs, req.IfSettled)
		if err != nil {
			return nil, err
		}
		if task == nil {
			continue
		}
		if err := assertTaskOwnership(*task, req); err != nil {
			return nil, err
		}
		env, err := buildResumeEnvelope(entry, *task, req.Tools)
		if err != nil {
			return nil, err
		}
		envelopes = append(envelopes, BuildTaskResultMessage(env))
		settledNow[task.CallID] = env.Status.TerminalStatus()
		settledOrder = append(settledOrder, task.CallID)
		settledIDs[task.CallID] = true
	}
	if len(envelopes) == 0 {
		return nil, nil
	}
	nextPending := make([]PendingAsyncTool, len(pending))
	stillWorking := false
	for i, p := range pending {
		if st, ok := settledNow[p.CallID]; ok {
			p.Status = st
		}
		nextPending[i] = p
		if p.Status == ToolTaskStatusWorking && !p.Orphaned {
			stillWorking = true
		}
	}
	owned := state.Status == ConversationStatusAwaitingAsyncTools || state.Status == ConversationStatusInProgress || state.Status == "" || (state.Status == ConversationStatusComplete && req.Run != nil)
	state = UpdateState(state, func(s *ConversationState) {
		s.Messages = append(s.Messages, envelopes...)
		s.SettledAsyncCallIDs = append(s.SettledAsyncCallIDs, settledOrder...)
		s.PendingAsyncTools = nextPending
		if owned {
			if stillWorking {
				s.Status = ConversationStatusAwaitingAsyncTools
			} else {
				s.Status = ConversationStatusInProgress
			}
		}
	})
	if err := req.State.Save(ctx, state); err != nil {
		return nil, err
	}
	if req.Run == nil {
		return nil, nil
	}
	run := *req.Run
	run.Input = []components.InputsUnion1{}
	if run.Tools == nil {
		run.Tools = req.Tools
	}
	run.State = nil
	run.StateAccessor = req.State
	run.ApproveToolCalls = nil
	run.RejectToolCalls = nil
	return CallModel(ctx, client, run)
}

func resolvePendingTask(entry ResumeToolResultEntry, pending []PendingAsyncTool, settled map[string]bool, policy IfSettledPolicy) (*PendingAsyncTool, error) {
	var task *PendingAsyncTool
	for i := range pending {
		if entry.TaskID != "" && pending[i].TaskID == entry.TaskID || entry.TaskID == "" && pending[i].CallID == entry.CallID {
			p := pending[i]
			task = &p
			break
		}
	}
	if task == nil {
		if entry.CallID != "" && settled[entry.CallID] {
			if policy == IfSettledIgnore {
				return nil, nil
			}
			id := entry.TaskID
			if id == "" {
				id = entry.CallID
			}
			return nil, NewToolTaskAlreadySettledError(id, entry.CallID)
		}
		id := entry.TaskID
		if id == "" {
			id = entry.CallID
		}
		return nil, fmt.Errorf("resumeToolResults: no pending async tool task found for %q", id)
	}
	if settled[task.CallID] || task.Status != ToolTaskStatusWorking {
		if policy == IfSettledIgnore {
			return nil, nil
		}
		return nil, NewToolTaskAlreadySettledError(task.TaskID, task.CallID)
	}
	return task, nil
}

func assertToolFingerprintMatch(task PendingAsyncTool, t Tool, reason string) error {
	if task.ToolFingerprint == "" {
		return nil
	}
	if toolFingerprint(t) != task.ToolFingerprint {
		return fmt.Errorf("resumeToolResults: task %q belongs to a different %q tool definition (schema mismatch) — %s", task.TaskID, task.Name, reason)
	}
	return nil
}

func assertTaskOwnership(task PendingAsyncTool, req ResumeToolResultsRequest) error {
	expected := req.ExpectToolName
	if req.ExpectTool != nil && !IsServerTool(req.ExpectTool) {
		expected = req.ExpectTool.ToolName()
	}
	if expected != "" && task.Name != expected {
		return fmt.Errorf("resumeToolResults: task %q belongs to tool %q, not %q — use the owning tool's completion methods (or the untyped ResumeToolResults entry point)", task.TaskID, task.Name, expected)
	}
	bound := req.ExpectTool
	if bound == nil && expected != "" {
		bound = FindToolByName(req.Tools, expected)
	}
	if bound != nil {
		return assertToolFingerprintMatch(task, bound, "use the owning tool's completion methods")
	}
	return nil
}

func validateResumedOutput(output any, task PendingAsyncTool, tools []Tool) (any, error) {
	if tools == nil {
		return output, nil
	}
	t := FindToolByName(tools, task.Name)
	if t == nil {
		return nil, fmt.Errorf("resumeToolResults: task %q belongs to tool %q, which is not in the supplied tools list — its output cannot be validated. Include the tool, or omit Tools to skip validation explicitly", task.TaskID, task.Name)
	}
	if err := assertToolFingerprintMatch(task, t, "its output cannot be validated against a substitute tool"); err != nil {
		return nil, err
	}
	if IsLongRunningTool(t) || t.ToolType() == ToolTypeUnified {
		return parseAgainstOutputSchema(output, t.OutputSchema())
	}
	return output, nil
}

func buildResumeEnvelope(entry ResumeToolResultEntry, task PendingAsyncTool, tools []Tool) (ToolTaskResultEnvelope, error) {
	if entry.Error == "" {
		result, err := validateResumedOutput(entry.Output, task, tools)
		if err != nil {
			return ToolTaskResultEnvelope{}, err
		}
		return ToolTaskResultEnvelope{Type: ToolTaskResultEnvelopeType, Tool: task.Name, TaskID: task.TaskID, CallID: task.CallID, Status: ToolTaskOutcomeCompleted, Result: result}, nil
	}
	status := entry.Status
	if status == "" {
		status = ToolTaskOutcomeFailed
	}
	return ToolTaskResultEnvelope{Type: ToolTaskResultEnvelopeType, Tool: task.Name, TaskID: task.TaskID, CallID: task.CallID, Status: status, Error: entry.Error}, nil
}

// DeferredCompletion configures a deferred tool's Resolve / Fail / Cancel.
type DeferredCompletion struct {
	// State loads and saves the paused conversation. Required.
	State StateAccessor
	// TaskID is the id the tool passed to ToolRunContext.Defer.
	TaskID string
	// IfSettled defaults to IfSettledThrow.
	IfSettled IfSettledPolicy
	// Run, when set, continues the conversation immediately.
	Run *CallModelInput
}

func (t *TypedTool[In]) complete(ctx context.Context, client ResponseSender, req DeferredCompletion, entry ResumeToolResultEntry) (*ModelResult, error) {
	entry.TaskID = req.TaskID
	r := ResumeToolResultsRequest{State: req.State, Tools: []Tool{t}, Results: []ResumeToolResultEntry{entry}, IfSettled: req.IfSettled, ExpectTool: t, ExpectToolName: t.config.Name}
	if req.Run != nil {
		run := *req.Run
		tools := []Tool{t}
		for _, other := range run.Tools {
			if other != Tool(t) {
				tools = append(tools, other)
			}
		}
		run.Tools = tools
		r.Run = &run
	}
	return ResumeToolResults(ctx, client, r)
}

// Resolve supplies a deferred task's successful result (validated against
// the tool's output schema and bound to this tool's identity). With
// req.Run the conversation continues and the ModelResult is returned;
// otherwise the result is recorded and nil is returned.
func (t *TypedTool[In]) Resolve(ctx context.Context, client ResponseSender, req DeferredCompletion, output any) (*ModelResult, error) {
	if t.ToolLifecycle() != ToolLifecycleDeferred {
		return nil, fmt.Errorf("tool %q is not a deferred tool", t.config.Name)
	}
	return t.complete(ctx, client, req, ResumeToolResultEntry{Output: output})
}

// Fail reports a deferred task as failed.
func (t *TypedTool[In]) Fail(ctx context.Context, client ResponseSender, req DeferredCompletion, taskErr error) (*ModelResult, error) {
	if t.ToolLifecycle() != ToolLifecycleDeferred {
		return nil, fmt.Errorf("tool %q is not a deferred tool", t.config.Name)
	}
	msg := "Task failed"
	if taskErr != nil {
		msg = taskErr.Error()
	}
	return t.complete(ctx, client, req, ResumeToolResultEntry{Error: msg})
}

// Cancel reports a deferred task as cancelled.
func (t *TypedTool[In]) Cancel(ctx context.Context, client ResponseSender, req DeferredCompletion, reason string) (*ModelResult, error) {
	if t.ToolLifecycle() != ToolLifecycleDeferred {
		return nil, fmt.Errorf("tool %q is not a deferred tool", t.config.Name)
	}
	if reason == "" {
		reason = "Task cancelled"
	}
	return t.complete(ctx, client, req, ResumeToolResultEntry{Error: reason, Status: ToolTaskOutcomeCancelled})
}
