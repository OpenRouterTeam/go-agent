package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/models/operations"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

type GetResponseOptions struct{ Refresh bool }

// DefaultFinalResponseDirective is appended as a final user message on the
// forced final turn (AllowFinalResponse defaulting to on, or explicitly
// true). Forbidding tools via ToolChoice=none alone is not enough: models
// that emit tool-call syntax as text (e.g. GLM) will attempt another call
// and leak it into content as unparsed text unless they are told this is the
// final turn. Pass a non-empty string to AllowFinalResponse to override the
// wording, or "" to append no message at all (legacy behavior).
const DefaultFinalResponseDirective = "You have reached the tool-use limit, and tools are no longer available. Do not attempt to call any more tools. Using the information you already have, write your final answer now."

// sessionUsageAggregate accumulates ModelCallUsage across every model call in a run.
type sessionUsageAggregate struct {
	modelCalls      int
	inputTokens     int64
	outputTokens    int64
	totalTokens     int64
	cachedTokens    int64
	reasoningTokens int64
	cost            float64
	hasCost         bool
}

type ModelResult struct {
	ctx                 context.Context
	client              ResponseSender
	input               CallModelInput
	req                 components.ResponsesRequest
	store               *ToolContextStore
	once                sync.Once
	done                chan struct{}
	mu                  sync.RWMutex
	resp                components.OpenResponsesResult
	state               ConversationState
	steps               []StepResult
	toolCalls           []ParsedToolCall
	err                 error
	textStream          *ReusableStream[string]
	reasoningStream     *ReusableStream[string]
	toolStream          *ToolEventBroadcaster
	toolCallStream      *ReusableStream[ParsedToolCall]
	fullStream          *ReusableStream[ResponseStreamEvent]
	newMessages         *ReusableStream[components.InputsUnion1]
	cancel              context.CancelFunc
	hooksManager        *HooksManager
	sessionStartEmitted bool
	sessionEndEmitted   bool
	sessionUsage        sessionUsageAggregate
	toolRoundsExecuted  int
	// staysPaused: an awaiting_approval/awaiting_hitl state was resumed
	// without any decision (and, for HITL, without an output for a pending
	// call), so the run sends nothing.
	staysPaused bool
	// pausedErr is the explicit pause error returned by response/stream
	// getters when a resume left the conversation paused.
	pausedErr error
	// configuredToolChoice / consumedToolChoiceKey implement forced
	// toolChoice relaxation across follow-up turns.
	configuredToolChoice  *components.OpenAIResponsesToolChoiceUnion
	consumedToolChoiceKey string
}

func newModelResult(ctx context.Context, client ResponseSender, input CallModelInput, req components.ResponsesRequest, state ConversationState) *ModelResult {
	ctx2, cancel := context.WithCancel(ctx)
	return &ModelResult{ctx: ctx2, cancel: cancel, client: client, input: input, req: req, state: state, store: NewToolContextStore(input.Context), done: make(chan struct{}), textStream: NewReusableStream[string](), reasoningStream: NewReusableStream[string](), toolStream: NewToolEventBroadcaster(), toolCallStream: NewReusableStream[ParsedToolCall](), fullStream: NewReusableStream[ResponseStreamEvent](), newMessages: NewReusableStream[components.InputsUnion1](), hooksManager: ResolveHooks(input.Hooks)}
}

func NewModelResultFromResponse(resp components.OpenResponsesResult) *ModelResult {
	mr := newModelResult(context.Background(), nil, CallModelInput{}, components.ResponsesRequest{}, CreateInitialState())
	mr.resp = resp
	mr.toolCalls = ExtractToolCallsFromResponse(resp)
	close(mr.done)
	text := ExtractTextFromResponse(resp)
	if text != "" {
		mr.textStream.Push(text)
	}
	mr.textStream.Complete(nil)
	mr.reasoningStream.Complete(nil)
	mr.toolStream.Complete()
	mr.toolCallStream.Complete(nil)
	mr.fullStream.Push(ResponseStreamEvent{Type: "turn.start", Turn: 0})
	mr.fullStream.Push(ResponseStreamEvent{Type: "response.completed", Response: &resp})
	mr.fullStream.Push(ResponseStreamEvent{Type: "turn.end", Turn: 0})
	mr.fullStream.Complete(nil)
	mr.newMessages.Complete(nil)
	return mr
}

func CallModel(ctx context.Context, client ResponseSender, input CallModelInput) (*ModelResult, error) {
	if client == nil {
		return nil, errors.New("client is required")
	}
	resolved, err := ResolveAsyncFunctions(ctx, input, TurnContext{})
	if err != nil {
		return nil, err
	}
	input = resolved
	if input.ActiveTools != nil {
		// Narrow tools to the active subset before they are sent or
		// registered for execution, so the model cannot call filtered tools.
		// Server tools always stay; unknown names are ignored (upstream #31).
		active := map[string]bool{}
		for _, name := range input.ActiveTools {
			active[name] = true
		}
		filtered := make([]Tool, 0, len(input.Tools))
		for _, t := range input.Tools {
			if IsServerTool(t) || active[t.ToolName()] {
				filtered = append(filtered, t)
			}
		}
		input.Tools = filtered
	}
	if err := AssertUniqueClientToolNames(input.Tools); err != nil {
		return nil, err
	}
	approve, reject, err := normalizeApprovalDecisions(input.ApproveToolCalls, input.RejectToolCalls)
	if err != nil {
		return nil, err
	}
	input.ApproveToolCalls, input.RejectToolCalls = approve, reject
	state := CreateInitialState()
	if input.State != nil {
		state = *input.State
	} else if input.StateAccessor != nil {
		loaded, err := input.StateAccessor.Load(ctx)
		if err != nil {
			return nil, err
		}
		if loaded != nil {
			state = *loaded
		}
	}
	req := input.Request
	if input.Model != "" {
		req.Model = openrouter.Pointer(input.Model)
	}
	staysPaused := false
	if isAwaitingResume(state) && len(approve) == 0 && len(reject) == 0 {
		var fresh []components.InputsUnion1
		if input.Input != nil {
			if fresh, err = inputItemsOnly(input.Input); err != nil {
				return nil, err
			}
		}
		staysPaused = staysPausedWithoutDecisions(state, fresh)
	}
	if staysPaused {
		// The caller-supplied input is neither sent nor hooked nor saved:
		// only a decision (or, for HITL, an output for a pending call)
		// releases the pause.
	} else if input.Input != nil {
		fresh, err := inputItemsOnly(input.Input)
		if err != nil {
			return nil, err
		}
		fresh, err = applyOnResponseReceivedHooks(ctx, input.Tools, state.Messages, fresh, NewToolContextStore(input.Context))
		if err != nil {
			return nil, err
		}
		items := append([]components.InputsUnion1{}, state.Messages...)
		items = append(items, fresh...)
		req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(items))
	} else if len(state.Messages) > 0 {
		req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(state.Messages))
	}
	// PreviousResponseID is tracked in state for observability but never sent
	// on the wire: this port always sends full message history (mirroring
	// upstream, which stores previousResponseId in state only), and the live
	// Responses API rejects previous_response_id on stateless requests
	// ("expected null, received string").
	if input.AdditionalInstructions != "" {
		req.Instructions = optionalnullable.From(openrouter.String(input.AdditionalInstructions))
	}
	req.Stream = openrouter.Bool(true)
	// Explicitly pin service_tier. The generated SDK (v0.5.x) applies the
	// `default:"auto"` struct tag by emitting the raw token `auto` (unquoted)
	// for the OptionalNullable-wrapped field, producing invalid JSON during
	// request serialization when the field is left zero. Setting it here works
	// around that SDK marshalling bug so real Responses requests serialize.
	if _, ok := req.ServiceTier.GetOrZero(); !ok {
		tier := components.ResponsesRequestServiceTierAuto
		req.ServiceTier = optionalnullable.From(&tier)
	}
	for _, t := range input.Tools {
		req.Tools = append(req.Tools, t.ToAPITool())
	}
	mr := newModelResult(ctx, client, input, req, state)
	mr.staysPaused = staysPaused
	return mr, nil
}

func inputItemsOnly(input any) ([]components.InputsUnion1, error) {
	switch v := input.(type) {
	case string:
		msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(v)))}
		return []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}, nil
	case components.InputsUnion:
		if v.Str != nil {
			msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(*v.Str)))}
			return []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}, nil
		}
		return append([]components.InputsUnion1{}, v.ArrayOfInputsUnion1...), nil
	case []components.InputsUnion1:
		return append([]components.InputsUnion1{}, v...), nil
	}
	return nil, fmt.Errorf("unsupported input type %T", input)
}

func (m *ModelResult) ensure() {
	m.start()
	<-m.done
}

func (m *ModelResult) start() { m.once.Do(func() { go m.run() }) }

func (m *ModelResult) run() {
	defer close(m.done)
	// Complete every stream with the *final* error (read at defer-execution
	// time via a closure, not captured at registration). This is what lets an
	// SDK stream/transport error propagate to every ModelResult consumer
	// (text/tool/full) instead of completing them with a stale nil error. A
	// resume that leaves the conversation paused has no stream to replay, so
	// stream consumers see the explicit pause error instead (upstream #131).
	defer func() {
		streamErr := m.err
		if streamErr == nil {
			streamErr = m.pausedErr
		}
		m.textStream.Complete(streamErr)
		m.reasoningStream.Complete(streamErr)
		// Error(nil) is the broadcaster's no-error completion, so this is
		// equivalent to the sibling Complete(m.err) calls for both outcomes.
		m.toolStream.Error(streamErr)
		m.toolCallStream.Complete(streamErr)
		m.fullStream.Complete(streamErr)
		m.newMessages.Complete(streamErr)
	}()
	// Session teardown must run on every exit path — success, early return,
	// or error — so fire-and-forget hook work from a run that fails before
	// any tool ever executes (a "no-tools" path) is still drained. Never
	// masks m.err: finishHooksSession only logs its own failures.
	defer func() {
		reason := SessionEndReasonComplete
		if m.err != nil {
			reason = SessionEndReasonError
		}
		m.finishHooksSession(reason)
	}()
	if m.client == nil {
		return
	}
	// Paused for a human decision but none was supplied: stay paused. Sending
	// a request would advance the conversation past calls that still owe a
	// decision. Nothing is sent, nothing is saved, and the response/stream
	// getters report the pause explicitly (upstream #131).
	if m.staysPaused {
		m.pausedErr = m.pausedError()
		return
	}
	req := m.req
	m.configuredToolChoice = req.ToolChoice
	m.consumedToolChoiceKey = m.state.ConsumedForcedToolChoiceKey
	maxTurns := m.input.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 5
	}
	steps := []StepResult{}
	isResume := false
	forceResumeCount := 0
	// A client-tools pause stays durable until the resumed request produces
	// a response; the stale pending calls are then cleared together with it
	// (upstream saveResponseToState, resumingFromClientTools).
	resumingFromClientTools := m.state.Status == ConversationStatusAwaitingClientTools
	// An approval/HITL resume-with-decisions bypasses SessionStart/
	// UserPromptSubmit entirely (upstream model-result.ts initStream: "This
	// path bypasses the SessionStart block below but still fires tool hooks
	// [PreToolUse/PostToolUse] during the resume"). It is a continuation of
	// the same logical session, not a fresh one — SessionEnd's own
	// !sessionStartEmitted guard then makes it correctly a no-op too, while
	// PostModelCall/PreToolUse/PostToolUse still fire during the resume via
	// their own call sites below, and finishHooksSession's unconditional
	// defer still drains any pending async hook work.
	if isAwaitingResume(m.state) && (len(m.input.ApproveToolCalls) > 0 || len(m.input.RejectToolCalls) > 0) {
		if m.hooksManager != nil {
			m.hooksManager.SetSessionID(m.state.ID)
		}
		paused, err := m.prepareResumeRequest(&req)
		if err != nil {
			m.err = err
			return
		}
		if paused {
			// The resume itself left calls pending (not every approved/
			// rejected decision resolved the round) — persist the updated
			// state before returning, mirroring upstream's
			// processApprovalDecisions, which calls saveStateSafely
			// unconditionally regardless of whether the result still has
			// calls pending. Without this, a StateAccessor-backed caller
			// that reloads on the next CallModel call would see the stale
			// pre-resume state and could re-execute an already-decided call.
			m.syncToolChoiceState()
			m.pausedErr = m.pausedError()
			if m.input.StateAccessor != nil {
				if err := m.input.StateAccessor.Save(m.ctx, m.state); err != nil {
					m.err = err
				}
			}
			return
		}
		isResume = true
	} else {
		m.emitSessionStartOnce()
		if err := m.maybeRunUserPromptSubmit(&req); err != nil {
			m.err = err
			return
		}
	}
	for turn := 0; turn < maxTurns; turn++ {
		if m.input.BeforeTurn != nil {
			if err := m.input.BeforeTurn(m.ctx, BuildTurnContext(nil, turn, &req)); err != nil {
				m.err = err
				return
			}
		}
		m.fullStream.Push(ResponseStreamEvent{Type: "turn.start", Turn: turn})
		turnStartedAt := time.Now()
		forcedKey := m.applyToolChoicePolicy(&req)
		res, err := m.client.SendResponse(m.ctx, req, m.input.MetadataLevel, operations.WithSetHeaders(map[string]string{"x-openrouter-callmodel": "true"}))
		if err != nil {
			m.err = err
			return
		}
		resp, events, err := consumeCreateResponse(res, func(ev components.StreamEvents) {
			if delta, ok := textDeltaText(ev); ok {
				m.textStream.Push(delta)
			}
			if delta, ok := reasoningDeltaText(ev); ok {
				m.reasoningStream.Push(delta)
			}
			m.fullStream.Push(ResponseStreamEvent{Type: "response.event", Turn: turn, Event: &ev})
		})
		if err != nil {
			m.err = err
			return
		}
		// A forced toolChoice is satisfied as soon as a turn emits a tool
		// call; record it before any pause can persist the run (upstream
		// commitToolChoiceDispatch, #100).
		m.commitToolChoice(forcedKey, ResponseHasToolCalls(resp))
		turnType := ModelCallTurnTypeToolRound
		if turn == 0 {
			if isResume {
				turnType = ModelCallTurnTypeResume
			} else {
				turnType = ModelCallTurnTypeInitial
			}
		}
		m.emitPostModelCall(resp, turnStartedAt, turnType, turn+1)
		text := ExtractTextFromResponse(resp)
		if len(events) == 0 && text != "" {
			m.textStream.Push(text)
		}
		m.fullStream.Push(ResponseStreamEvent{Type: "response.completed", Turn: turn, Response: &resp})
		m.fullStream.Push(ResponseStreamEvent{Type: "turn.end", Turn: turn})
		// ToolCallsStream is a consumer view of what the model emitted; the
		// execution decision below only considers completed responses.
		for _, call := range extractEmittedToolCalls(resp) {
			m.toolCallStream.Push(call)
		}
		calls := ExtractToolCallsFromResponse(resp)
		usage := usagePtr(resp)
		step := StepResult{Text: text, ToolCalls: calls, Response: resp, Usage: usage, FinishReason: string(resp.Status)}
		if m.input.AfterTurn != nil {
			if err := m.input.AfterTurn(m.ctx, BuildTurnContext(nil, turn, &req), step); err != nil {
				m.err = err
				return
			}
		}
		m.mu.Lock()
		m.resp = resp
		m.toolCalls = append(m.toolCalls, calls...)
		m.steps = append(m.steps, step)
		m.mu.Unlock()
		steps = append(steps, step)
		responseItems, err := responseInputItemsWithError(resp)
		if err != nil {
			m.err = err
			return
		}
		m.state = appendResponseItemsToState(m.state, resp, responseItems)
		if resumingFromClientTools {
			m.state.PendingToolCalls = nil
			m.state.Status = ConversationStatusInProgress
			resumingFromClientTools = false
		}
		for _, item := range responseItems {
			m.newMessages.Push(item)
		}
		if len(calls) == 0 {
			// Includes a non-completed response (e.g. truncated at
			// max_output_tokens): its function_call items are never
			// executed and no further request is made on the same budget.
			m.state.Status = ConversationStatusComplete
			break
		}
		var gate *toolGate
		if turn == 0 {
			// The first response of a run is gated before the stop check,
			// mirroring upstream's pre-loop handleApprovalCheck. With
			// AllowFinalResponse false, a stop condition that is already met
			// means no tool from this response runs, so pausing for an
			// approval-gated call must not execute its auto-approved
			// siblings: they are saved as skipped results instead (#143).
			skipAutoExecution := false
			if !allowFinalResponseEnabled(m.input.AllowFinalResponse) {
				stop, err := IsStopConditionMet(m.ctx, m.input.StopWhen, steps)
				if err != nil {
					m.err = err
					return
				}
				skipAutoExecution = stop
			}
			gate, err = m.gateToolCalls(calls, turn, &req)
			if err != nil {
				m.err = err
				return
			}
			if len(gate.pending) > 0 {
				if err := m.pauseForApproval(gate, turn, &req, skipAutoExecution); err != nil {
					m.err = err
					return
				}
				break
			}
			if !m.hasExecutableToolCalls(calls) {
				// Every call is manual (client-executed) or unknown: stop and
				// surface them as pending client tools.
				m.state.PendingToolCalls = append(m.state.PendingToolCalls, calls...)
				m.state.Status = ConversationStatusAwaitingClientTools
				break
			}
		}
		if stop, err := IsStopConditionMet(m.ctx, m.input.StopWhen, steps); err != nil {
			m.err = err
			return
		} else if stop {
			resume, err := m.runStopHook(&req, forceResumeCount)
			if err != nil {
				m.err = err
				return
			}
			if resume {
				// A Stop-hook handler forced resumption (optionally after
				// injecting an AppendPrompt message). Do NOT treat this as a
				// halt: fall through to the same tool-execution + continue
				// path used when stopWhen didn't fire at all, so the run
				// proceeds with a fresh model call next iteration.
				forceResumeCount++
			} else {
				forceResumeCount = 0
				if !allowFinalResponseEnabled(m.input.AllowFinalResponse) {
					m.state.Status = ConversationStatusComplete
					break
				}
				// The final-response path executes real tools, so it applies
				// the same approval gate as a normal round: a gated call
				// pauses instead of running unguarded, and PermissionRequest
				// deny still fires (upstream #94). Each response is gated at
				// most once.
				if gate == nil {
					gate, err = m.gateToolCalls(calls, turn, &req)
					if err != nil {
						m.err = err
						return
					}
					if len(gate.pending) > 0 {
						if err := m.pauseForApproval(gate, turn, &req, false); err != nil {
							m.err = err
							return
						}
						break
					}
				}
				outputs, executed, err := m.executeToolCallsForTurn(gate.calls, turn, &req)
				if err != nil {
					m.err = err
					return
				}
				if isPausedStatus(m.state.Status) {
					break
				}
				// NextTurnParams from the executed calls shape the final
				// text-coercion request too (mirrors the in-loop behavior).
				if err := m.applyNextTurnParams(executed, &req); err != nil {
					m.err = err
					return
				}
				finalResp, err := m.sendFinalResponseRequest(req, resp, outputs, turn+1)
				if err != nil {
					m.err = err
					return
				}
				m.mu.Lock()
				m.resp = finalResp
				m.steps = append(m.steps, StepResult{Text: ExtractTextFromResponse(finalResp), Response: finalResp, Usage: usagePtr(finalResp), FinishReason: string(finalResp.Status)})
				m.mu.Unlock()
				finalItems, err := responseInputItemsWithError(finalResp)
				if err != nil {
					m.err = err
					return
				}
				m.state = appendResponseItemsToState(m.state, finalResp, finalItems)
				m.state.Status = ConversationStatusComplete
				break
			}
		}
		if gate == nil {
			gate, err = m.gateToolCalls(calls, turn, &req)
			if err != nil {
				m.err = err
				return
			}
			if len(gate.pending) > 0 {
				// Mixed approval turn: execute the auto-approved calls and
				// persist their outputs as unsent results *before* pausing
				// for the approval-required calls, matching upstream
				// handleApprovalCheck -> executeAutoApproveTools ordering.
				if err := m.pauseForApproval(gate, turn, &req, false); err != nil {
					m.err = err
					return
				}
				break
			}
		}
		outputs, executed, err := m.executeToolCallsForTurn(gate.calls, turn, &req)
		if err != nil {
			m.err = err
			return
		}
		if isPausedStatus(m.state.Status) {
			break
		}
		if err := m.applyNextTurnParams(executed, &req); err != nil {
			m.err = err
			return
		}
		if len(outputs) > 0 {
			// A tool round with observable progress resets the consecutive
			// forceResume counter so an earlier override doesn't count
			// against a later, independent one (mirrors upstream).
			forceResumeCount = 0
		}
		base := requestInputItems(req.Input)
		base = append(base, responseItems...)
		base = append(base, outputs...)
		req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
		if resp.ID != "" {
			m.state.PreviousResponseID = &resp.ID
		}
	}
	// Mini-class models intermittently return an empty final turn after a
	// successful tool round (the tool call itself was the answer). Retry
	// once so a completed run doesn't surface an empty answer when the model
	// simply needs a nudge. StrictFinalResponse opts out of the retry
	// (legacy behavior): unlike upstream, this never turns into a hard
	// error — go-sdk's OpenResponsesResult carries a separate `OutputText`
	// convenience field alongside `Output` items, so an empty `Output` array
	// is not on its own a reliable "invalid response" signal the way it is
	// upstream, where `output` is the sole content carrier. See
	// upstreamer-changelog.md for this compatibility note.
	if m.state.Status == ConversationStatusComplete && m.toolRoundsExecuted > 0 && !m.input.StrictFinalResponse && isEmptyFinalResponse(m.resp) {
		retryResp, err := m.retryCurrentRequest(req, len(m.steps)+1)
		if err != nil {
			m.err = err
			return
		}
		m.mu.Lock()
		m.resp = retryResp
		m.steps = append(m.steps, StepResult{Text: ExtractTextFromResponse(retryResp), Response: retryResp, Usage: usagePtr(retryResp), FinishReason: string(retryResp.Status)})
		m.mu.Unlock()
		retryItems, err := responseInputItemsWithError(retryResp)
		if err != nil {
			m.err = err
			return
		}
		m.state = appendResponseItemsToState(m.state, retryResp, retryItems)
	}
	m.syncToolChoiceState()
	if m.input.StateAccessor != nil {
		if err := m.input.StateAccessor.Save(m.ctx, m.state); err != nil {
			m.err = err
		}
	}
}

// hasExecutableToolCalls reports whether any call resolves to a tool the
// engine can run itself (not manual/client-executed, not unknown).
func (m *ModelResult) hasExecutableToolCalls(calls []ParsedToolCall) bool {
	for _, call := range calls {
		if t := FindToolByName(m.input.Tools, call.Name); t != nil && IsAutoResolvableTool(t) {
			return true
		}
	}
	return false
}

// isEmptyFinalResponse reports whether resp carries no assistant-visible
// content at all: no Output items and no text via ExtractTextFromResponse
// (which also checks the SDK's OutputText convenience field).
func isEmptyFinalResponse(resp components.OpenResponsesResult) bool {
	return len(resp.Output) == 0 && ExtractTextFromResponse(resp) == ""
}

// isPausedStatus reports whether status represents a mid-turn pause that
// should stop the loop without sending a (necessarily incomplete) follow-up
// request: an interruption, a HITL pause, or unresolved manual/client tool
// calls (upstream #64's awaiting_client_tools).
func isPausedStatus(status ConversationStatus) bool {
	return status == ConversationStatusInterrupted || status == ConversationStatusAwaitingHITL || status == ConversationStatusAwaitingClientTools
}

func consumeCreateResponse(res *operations.CreateResponsesResponse, onEvent func(components.StreamEvents)) (components.OpenResponsesResult, []components.StreamEvents, error) {
	if res == nil {
		return components.OpenResponsesResult{}, nil, errors.New("nil response")
	}
	if res.OpenResponsesResult != nil {
		return *res.OpenResponsesResult, nil, nil
	}
	if res.EventStream == nil {
		return components.OpenResponsesResult{}, nil, errors.New("empty response")
	}
	var events []components.StreamEvents
	var completed *components.OpenResponsesResult
	var failed error
	stream := res.EventStream
	defer stream.Close()
	for stream.Next() {
		val := stream.Value()
		if val == nil {
			continue
		}
		data := val.GetData()
		events = append(events, data)
		if onEvent != nil {
			onEvent(data)
		}
		switch {
		case data.StreamEventsResponseCompleted != nil:
			resp := data.StreamEventsResponseCompleted.Response
			completed = &resp
		case data.StreamEventsResponseIncomplete != nil:
			// response.incomplete is terminal too: the response (with its
			// status and incomplete_details) is surfaced to the caller, and
			// its function_call items are never executed.
			resp := data.StreamEventsResponseIncomplete.Response
			completed = &resp
		case data.StreamEventsResponseFailed != nil:
			detail, _ := json.Marshal(data.StreamEventsResponseFailed.Response.Error)
			failed = fmt.Errorf("response failed: %s", detail)
		}
	}
	if err := stream.Err(); err != nil {
		return components.OpenResponsesResult{}, events, err
	}
	if failed != nil {
		return components.OpenResponsesResult{}, events, failed
	}
	if completed == nil {
		return components.OpenResponsesResult{}, events, errors.New("stream ended without response.completed")
	}
	return *completed, events, nil
}

func isAwaitingResume(state ConversationState) bool {
	return state.Status == ConversationStatusAwaitingApproval || state.Status == ConversationStatusAwaitingHITL
}

// staysPausedWithoutDecisions reports whether a state loaded as
// awaiting_approval / awaiting_hitl stays paused when the caller supplied no
// approve/reject decisions (upstream #131):
//
//   - No pending calls: nothing is owed a decision, so continue with a
//     normal request instead of stranding the conversation.
//   - awaiting_approval: always paused. Only a recorded approve/reject
//     decision releases an approval gate; a caller-supplied
//     function_call_output for the gated call does not.
//   - awaiting_hitl: paused unless input carries a function_call_output for
//     a pending call — the documented way to resume a HITL tool.
func staysPausedWithoutDecisions(state ConversationState, fresh []components.InputsUnion1) bool {
	if len(state.PendingToolCalls) == 0 {
		return false
	}
	if state.Status != ConversationStatusAwaitingHITL {
		return true
	}
	pending := map[string]bool{}
	for _, call := range state.PendingToolCalls {
		pending[call.CallID] = true
		pending[callKey(call)] = true
	}
	for _, item := range fresh {
		if item.FunctionCallOutputItem != nil && pending[item.FunctionCallOutputItem.CallID] {
			return false
		}
	}
	return true
}

// normalizeApprovalDecisions de-duplicates the approve/reject lists, so a
// call ID listed twice cannot execute an approval-gated tool twice, and
// refuses an ID that is both approved and rejected — it has no safe
// interpretation (upstream #131).
func normalizeApprovalDecisions(approve, reject []string) ([]string, []string, error) {
	dedup := func(ids []string) []string {
		if ids == nil {
			return nil
		}
		seen := map[string]bool{}
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
		return out
	}
	approve, reject = dedup(approve), dedup(reject)
	rejected := map[string]bool{}
	for _, id := range reject {
		rejected[id] = true
	}
	var conflicts []string
	for _, id := range approve {
		if rejected[id] {
			conflicts = append(conflicts, id)
		}
	}
	if len(conflicts) > 0 {
		return nil, nil, fmt.Errorf("%w: %s; pass each pending call ID in exactly one of ApproveToolCalls or RejectToolCalls", ErrConflictingApprovalDecision, strings.Join(conflicts, ", "))
	}
	return approve, reject, nil
}

// ErrConflictingApprovalDecision is wrapped by the error CallModel returns
// when the same tool call ID appears in both ApproveToolCalls and
// RejectToolCalls.
var ErrConflictingApprovalDecision = errors.New("tool call IDs cannot be both approved and rejected")

// maxPendingIDsInError caps how many pending call IDs a ConversationPausedError
// lists; the full list is available from PendingToolCalls.
const maxPendingIDsInError = 10

// ConversationPausedError is returned by Text, Response, ToolCalls, and every
// stream consumer when a CallModel resume left the conversation paused —
// awaiting approval (no or partial approve/reject decisions) or awaiting HITL
// input — so there is no response to return. RequiresApproval,
// PendingToolCalls, and State keep working (upstream #131).
type ConversationPausedError struct {
	Status             ConversationStatus
	PendingToolCallIDs []string
	// InputDropped is true when the call supplied Input that was neither
	// sent to the model nor saved to state because the conversation stayed
	// paused.
	InputDropped bool
}

func (e *ConversationPausedError) Error() string {
	shown := e.PendingToolCallIDs
	hidden := 0
	if len(shown) > maxPendingIDsInError {
		hidden = len(shown) - maxPendingIDsInError
		shown = shown[:maxPendingIDsInError]
	}
	idList := strings.Join(shown, ", ")
	if hidden > 0 {
		idList = fmt.Sprintf("%s, ... (%d more)", idList, hidden)
	}
	what, howToResume := "awaiting approval", "Resume with ApproveToolCalls and/or RejectToolCalls for the pending calls."
	if e.Status == ConversationStatusAwaitingHITL {
		what = "awaiting HITL input"
		howToResume = "Resume by passing a function_call_output for a pending call ID in Input, or with ApproveToolCalls / RejectToolCalls (approving re-runs OnToolCalled)."
	}
	msg := fmt.Sprintf("conversation is %s (status '%s'); no response is available. Pending tool call IDs: %s. %s Use RequiresApproval() or PendingToolCalls() to inspect a paused conversation.", what, e.Status, idList, howToResume)
	if e.InputDropped {
		msg += " The input supplied with this call was not sent to the model and was not saved to state."
	}
	return msg
}

// pausedError describes the pause when the conversation is waiting on the
// caller (awaiting_approval / awaiting_hitl), or nil when it is not paused.
func (m *ModelResult) pausedError() error {
	status := m.state.Status
	if status != ConversationStatusAwaitingApproval && status != ConversationStatusAwaitingHITL {
		return nil
	}
	ids := make([]string, 0, len(m.state.PendingToolCalls))
	for _, call := range m.state.PendingToolCalls {
		ids = append(ids, callKey(call))
	}
	return &ConversationPausedError{Status: status, PendingToolCallIDs: ids, InputDropped: inputSupplied(m.input.Input)}
}

func inputSupplied(input any) bool {
	switch v := input.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []components.InputsUnion1:
		return len(v) > 0
	case components.InputsUnion:
		return (v.Str != nil && *v.Str != "") || len(v.ArrayOfInputsUnion1) > 0
	}
	return true
}

// allowFinalResponseEnabled reports whether the forced final ("toolChoice:
// none") turn is enabled for v. Default-on: nil, bare true, and any string
// (including "") enable it; only explicit `false` opts out (upstream #68).
func allowFinalResponseEnabled(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return true
}

func callKey(call ParsedToolCall) string {
	if call.ID != "" {
		return call.ID
	}
	return call.CallID
}

func hasDecision(ids []string, call ParsedToolCall) bool {
	key := callKey(call)
	for _, id := range ids {
		if id == key || id == call.CallID || id == call.ID {
			return true
		}
	}
	return false
}

// toolSourceOf reports whether t is an MCP-branded or a local client tool.
func toolSourceOf(t Tool) ToolSource {
	if IsMcpTool(t) {
		return ToolSourceMCP
	}
	return ToolSourceClient
}

func (m *ModelResult) prepareResumeRequest(req *components.ResponsesRequest) (bool, error) {
	unsent := append([]UnsentToolResult{}, m.state.UnsentToolResults...)
	remaining := []ParsedToolCall{}
	hitlPaused := map[string]bool{}
	turn := len(m.steps)
	turnCtx := BuildTurnContext(nil, turn, req)
	for _, call := range m.state.PendingToolCalls {
		switch {
		case hasDecision(m.input.RejectToolCalls, call):
			const reason = "Rejected by user"
			if call.PreToolUseApplied {
				// The hook already saw (and possibly rewrote) this call;
				// report the rejection as its failure outcome.
				m.emitPreparedFailure(call, reason)
			}
			unsent = append(unsent, CreateRejectedResult(call, reason))
		case hasDecision(m.input.ApproveToolCalls, call):
			t := FindToolByName(m.input.Tools, call.Name)
			if t == nil || !IsAutoResolvableTool(t) {
				unsent = append(unsent, CreateRejectedResult(call, "Tool not found or not executable"))
				continue
			}
			effective := call
			if !call.PreToolUseApplied && m.hooksManager != nil {
				// Legacy state, or a call that paused before PreToolUse ran:
				// run the hook now, and re-gate a mutation whose new input
				// may itself require approval (upstream
				// prepareAfterInitialApproval on resume).
				entry, pendingCall, err := m.prepareCall(t, call, turnCtx)
				if err != nil {
					return false, err
				}
				if pendingCall != nil {
					remaining = append(remaining, *pendingCall)
					continue
				}
				if entry.kind != gatedReady {
					unsent = append(unsent, CreateRejectedResult(entry.call, entry.reason))
					continue
				}
				effective = entry.call
			}
			source := toolSourceOf(t)
			execCtx := BuildToolExecuteContext(effective, turnCtx, m.store, func(v any) {
				m.toolStream.Push(ToolStreamEvent{Type: "tool.preliminary", CallID: call.CallID, Name: call.Name, Source: source, Event: v, Turn: turn})
			})
			effectiveCall, result, blocked, err := m.runToolWithHooks(t, effective, execCtx, true)
			if err != nil {
				return false, err
			}
			m.toolRoundsExecuted++
			if blocked {
				unsent = append(unsent, CreateRejectedResult(effectiveCall, result.Error.Error()))
				m.toolStream.Push(ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Error: result.Error.Error(), Turn: turn})
				continue
			}
			if errors.Is(result.Error, ErrHITLPause) {
				effectiveCall.PreToolUseApplied = effective.PreToolUseApplied
				remaining = append(remaining, effectiveCall)
				hitlPaused[callKey(effectiveCall)] = true
				continue
			}
			if result.Error != nil {
				unsent = append(unsent, CreateRejectedResult(effectiveCall, result.Error.Error()))
			} else {
				// An approved call's result is mapped through ToModelOutput
				// like any other result path (upstream #155).
				mapped, err := m.modelOutput(t, effectiveCall, result.Output)
				if err != nil {
					return false, err
				}
				unsent = append(unsent, CreateUnsentResult(effectiveCall, mapped))
			}
			m.toolStream.Push(ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Result: result.Output, Turn: turn})
		default:
			remaining = append(remaining, call)
		}
	}
	if len(remaining) > 0 {
		m.state.PendingToolCalls = remaining
		m.state.UnsentToolResults = unsent
		// Any still-unresolved approval keeps the conversation awaiting
		// approval; only HITL calls that paused again move it to
		// awaiting_hitl (upstream processApprovalDecisions).
		m.state.Status = ConversationStatusAwaitingHITL
		for _, call := range remaining {
			if !hitlPaused[callKey(call)] {
				m.state.Status = ConversationStatusAwaitingApproval
				break
			}
		}
		return true, nil
	}
	outputs, err := UnsentResultsToAPIFormatWithError(unsent)
	if err != nil {
		return false, err
	}
	if len(outputs) == 0 {
		m.state.Status = ConversationStatusComplete
		return true, nil
	}
	items := append([]components.InputsUnion1{}, m.state.Messages...)
	items = append(items, outputs...)
	m.state.Messages = items
	m.state.PendingToolCalls = nil
	m.state.UnsentToolResults = nil
	m.state.Status = ConversationStatusInProgress
	req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(items))
	return false, nil
}

// gatedKind classifies a tool call after the approval gate.
type gatedKind int

const (
	// gatedReady: the call may execute this round.
	gatedReady gatedKind = iota
	// gatedBlocked: PreToolUse blocked the call (or produced invalid input,
	// or a PermissionRequest denied its mutated input); it never runs and
	// the model receives the reason as its output.
	gatedBlocked
	// gatedDenied: a PermissionRequest hook denied the original call.
	gatedDenied
)

// gatedCall is one non-pending call after the approval gate, in response
// order. call carries the effective (possibly PreToolUse-mutated) input.
type gatedCall struct {
	call     ParsedToolCall
	kind     gatedKind
	reason   string
	prepared bool // PreToolUse already ran during gating
}

// toolGate is the outcome of gating one response's tool calls.
type toolGate struct {
	calls   []gatedCall
	pending []ParsedToolCall
}

// gateToolCalls runs the approval gate over one response's tool calls,
// mirroring upstream handleApprovalCheck (#94):
//
//  1. Partition on the parsed arguments the tool body would receive
//     (ToolRequiresApproval).
//  2. PermissionRequest decides each approval-required call: allow promotes
//     it, deny synthesizes a rejection, ask_user (the default, and the only
//     outcome without hooks) leaves it pending.
//  3. Every surviving auto-resolvable call runs PreToolUse now — before it
//     can execute — so approval sees the arguments execute will actually
//     receive. A mutation is validated, and when the mutated input itself
//     requires approval (a predicate or call-level check), PermissionRequest
//     runs again; ask_user then pauses the *mutated* call, marked
//     PreToolUseApplied so a resume does not re-run the hook.
func (m *ModelResult) gateToolCalls(calls []ParsedToolCall, turn int, req *components.ResponsesRequest) (*toolGate, error) {
	turnCtx := BuildTurnContext(nil, turn, req)
	gate := &toolGate{}
	if len(m.input.Tools) == 0 {
		for _, call := range calls {
			gate.calls = append(gate.calls, gatedCall{call: call, kind: gatedReady})
		}
		return gate, nil
	}
	needsApproval := map[int]bool{}
	for i, call := range calls {
		needs, err := toolRequiresApprovalByName(m.ctx, m.input.Tools, call, turnCtx, m.input.Approval)
		if err != nil {
			return nil, err
		}
		needsApproval[i] = needs
	}
	type phaseOne struct {
		call    ParsedToolCall
		denied  bool
		reason  string
		pending bool
	}
	phase := make([]phaseOne, len(calls))
	for i, call := range calls {
		phase[i] = phaseOne{call: call}
		if !needsApproval[i] {
			continue
		}
		decision, reason, err := m.emitPermissionRequest(call)
		if err != nil {
			return nil, err
		}
		switch decision {
		case PermissionDecisionAllow:
		case PermissionDecisionDeny:
			if reason == "" {
				reason = "Denied by PermissionRequest hook"
			}
			phase[i].denied = true
			phase[i].reason = reason
		default:
			phase[i].pending = true
		}
	}
	for _, p := range phase {
		switch {
		case p.pending:
			gate.pending = append(gate.pending, p.call)
		case p.denied:
			gate.calls = append(gate.calls, gatedCall{call: p.call, kind: gatedDenied, reason: p.reason})
		default:
			t := FindToolByName(m.input.Tools, p.call.Name)
			if t == nil || !IsAutoResolvableTool(t) || m.hooksManager == nil {
				gate.calls = append(gate.calls, gatedCall{call: p.call, kind: gatedReady})
				continue
			}
			entry, pendingCall, err := m.prepareCall(t, p.call, turnCtx)
			if err != nil {
				return nil, err
			}
			if pendingCall != nil {
				gate.pending = append(gate.pending, *pendingCall)
				continue
			}
			gate.calls = append(gate.calls, entry)
		}
	}
	return gate, nil
}

// prepareCall runs PreToolUse for one call that already passed the initial
// approval check, then re-gates a mutation (upstream
// prepareToolCallForApproval + prepareAfterInitialApproval). Exactly one of
// the results is meaningful: pending is non-nil when the mutated call must
// pause for approval; otherwise entry is ready (prepared) or blocked.
func (m *ModelResult) prepareCall(t Tool, call ParsedToolCall, turnCtx TurnContext) (gatedCall, *ParsedToolCall, error) {
	preResult, err := m.hooksManager.EmitPreToolUse(PreToolUsePayload{ToolName: call.Name, ToolInput: m.resolveHookToolInput(t, call)}, m.hookEmitOptions(call.Name))
	if err != nil {
		return gatedCall{}, nil, fmt.Errorf("PreToolUse hook: %w", err)
	}
	if preResult.Blocked {
		reason := preResult.BlockReason
		if reason == "" {
			reason = "Blocked by PreToolUse hook"
		}
		return gatedCall{call: call, kind: gatedBlocked, reason: reason, prepared: true}, nil, nil
	}
	if !preResult.Mutated {
		return gatedCall{call: call, kind: gatedReady, prepared: true}, nil, nil
	}
	effective := call
	effective.Arguments = preResult.FinalPayload.ToolInput
	effective.RawArgs = ""
	if _, ok := parseCallInput(t, effective); !ok {
		reason := fmt.Sprintf("PreToolUse produced invalid input for %q", effective.Name)
		m.emitPreparedFailure(effective, reason)
		return gatedCall{call: effective, kind: gatedBlocked, reason: reason, prepared: true}, nil, nil
	}
	needs, err := mutatedInputRequiresApproval(m.ctx, m.input.Tools, effective, turnCtx, m.input.Approval)
	if err != nil {
		return gatedCall{}, nil, err
	}
	if !needs {
		return gatedCall{call: effective, kind: gatedReady, prepared: true}, nil, nil
	}
	decision, reason, err := m.emitPermissionRequest(effective)
	if err != nil {
		return gatedCall{}, nil, err
	}
	switch decision {
	case PermissionDecisionAllow:
		return gatedCall{call: effective, kind: gatedReady, prepared: true}, nil, nil
	case PermissionDecisionDeny:
		if reason == "" {
			reason = "Denied by PermissionRequest hook"
		}
		m.emitPreparedFailure(effective, reason)
		return gatedCall{call: effective, kind: gatedBlocked, reason: reason, prepared: true}, nil, nil
	}
	effective.PreToolUseApplied = true
	return gatedCall{}, &effective, nil
}

// emitPreparedFailure reports a call that PreToolUse already saw but that
// will not run (invalid mutation, denied mutation, or rejected on resume)
// through PostToolUseFailure.
func (m *ModelResult) emitPreparedFailure(call ParsedToolCall, reason string) {
	if m.hooksManager == nil {
		return
	}
	t := FindToolByName(m.input.Tools, call.Name)
	if _, err := m.hooksManager.EmitPostToolUseFailure(PostToolUseFailurePayload{ToolName: call.Name, ToolInput: m.resolveHookToolInput(t, call), Error: errors.New(reason)}, m.hookEmitOptions(call.Name)); err != nil {
		log.Printf("[PostToolUseFailure] hook error: %v", err)
	}
}

// pauseForApproval persists an approval pause for gate: the pending calls
// are saved with status awaiting_approval, and every other call of the
// response gets a result saved as unsent so the resume can replay it
// alongside the decisions without re-executing anything. Auto-approved calls
// execute now — unless skipAutoExecution (a stop condition already met with
// AllowFinalResponse false), in which case they are saved as skipped.
func (m *ModelResult) pauseForApproval(gate *toolGate, turn int, req *components.ResponsesRequest, skipAutoExecution bool) error {
	var results []UnsentToolResult
	var denied []UnsentToolResult
	for _, entry := range gate.calls {
		if entry.kind == gatedDenied {
			denied = append(denied, CreateRejectedResult(entry.call, entry.reason))
			continue
		}
		if skipAutoExecution {
			results = append(results, CreateRejectedResult(entry.call, "Tool execution skipped: stop condition met"))
			continue
		}
		if entry.kind == gatedBlocked {
			results = append(results, CreateRejectedResult(entry.call, entry.reason))
			continue
		}
		res, err := m.executeAutoApproveTool(entry, turn, req)
		if err != nil {
			return err
		}
		if res != nil {
			results = append(results, *res)
		}
	}
	m.state.UnsentToolResults = append(m.state.UnsentToolResults, results...)
	m.state.UnsentToolResults = append(m.state.UnsentToolResults, denied...)
	m.state.PendingToolCalls = gate.pending
	m.state.Status = ConversationStatusAwaitingApproval
	return nil
}

// executeAutoApproveTool runs one auto-executable (non-approval-required)
// call of a turn that also contains approval-required calls, returning its
// result as an UnsentToolResult (success -> unsent, error -> rejected), or
// nil when the call cannot run without approval/manual output or a HITL tool
// paused.
//
// Mirrors upstream `model-result.ts` `executeAutoApproveTools`: it is invoked by
// `handleApprovalCheck` so that, when a turn mixes auto-approved and
// approval-required tool calls, the auto-approved outputs are produced and
// recorded before the loop pauses with `awaiting_approval`. The returned
// results are stored on `state.UnsentToolResults` and are flushed to the model
// on resume alongside the approve/reject decisions.
func (m *ModelResult) executeAutoApproveTool(entry gatedCall, turn int, req *components.ResponsesRequest) (*UnsentToolResult, error) {
	call := entry.call
	t := FindToolByName(m.input.Tools, call.Name)
	if t == nil || !IsAutoResolvableTool(t) {
		// Not executable without approval/manual output — skip (upstream
		// returns null and contributes no unsent result this round).
		return nil, nil
	}
	source := toolSourceOf(t)
	execCtx := BuildToolExecuteContext(call, BuildTurnContext(nil, turn, req), m.store, func(v any) {
		m.toolStream.Push(ToolStreamEvent{Type: "tool.preliminary", CallID: call.CallID, Name: call.Name, Source: source, Event: v, Turn: turn})
	})
	effectiveCall, result, blocked, err := m.runToolWithHooks(t, call, execCtx, entry.prepared)
	if err != nil {
		return nil, err
	}
	m.toolRoundsExecuted++
	if blocked {
		r := CreateRejectedResult(effectiveCall, result.Error.Error())
		return &r, nil
	}
	if errors.Is(result.Error, ErrHITLPause) {
		// HITL tool paused during auto-approve — no unsent result this round.
		return nil, nil
	}
	if result.Error != nil {
		r := CreateRejectedResult(effectiveCall, result.Error.Error())
		return &r, nil
	}
	m.toolStream.Push(ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Result: result.Output, Turn: turn})
	mapped, err := m.modelOutput(t, effectiveCall, result.Output)
	if err != nil {
		return nil, err
	}
	r := CreateUnsentResult(effectiveCall, mapped)
	return &r, nil
}

// executeToolCallsForTurn runs a round of gated tool calls in response order.
//
// Mirrors upstream `model-result.ts` `executeToolRound` + `saveToolResultsToState`
// ordering: each produced `function_call_output` is persisted to
// `m.state.Messages` *as it is produced*, so that if a later HITL tool in the
// same round pauses, the already-executed regular-tool outputs survive the
// pause and are replayed on resume. A HITL tool that returns ErrHITLPause does
// not stop the round: the remaining calls still run and record their outputs,
// and only then does the loop pause (awaiting_hitl, with just the paused calls
// pending) instead of sending an incomplete output set to the model. Blocked and denied calls
// never run; the model receives their reason as the call's output.
func (m *ModelResult) executeToolCallsForTurn(calls []gatedCall, turn int, req *components.ResponsesRequest) ([]components.InputsUnion1, []executedToolCall, error) {
	var outputs []components.InputsUnion1
	var executed []executedToolCall
	var hitlPaused, unresolved []ParsedToolCall
	for _, entry := range calls {
		call := entry.call
		if entry.kind != gatedReady {
			result := ToolExecutionResult{CallID: call.CallID, Name: call.Name, Error: errors.New(entry.reason)}
			out, ferr := FormatToolOutputWithError(result)
			if ferr != nil {
				return nil, nil, ferr
			}
			source := ToolSourceClient
			if t := FindToolByName(m.input.Tools, call.Name); t != nil {
				source = toolSourceOf(t)
			}
			m.toolStream.Push(ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Error: entry.reason, Turn: turn})
			outputItem := components.CreateInputsUnion1FunctionCallOutputItem(out)
			outputs = append(outputs, outputItem)
			m.state = AppendToMessages(m.state, outputItem)
			continue
		}
		t := FindToolByName(m.input.Tools, call.Name)
		if t == nil || IsManualTool(t) {
			// Unresolved manual (client-executed) tool call: neither an
			// `execute` fn nor an `OnToolCalled` hook. Persist as
			// awaiting_client_tools (upstream #64) rather than the generic
			// `interrupted` status, so callers can discriminate "the caller
			// must execute this externally" from an arbitrary interruption.
			unresolved = append(unresolved, call)
			continue
		}
		source := toolSourceOf(t)
		execCtx := BuildToolExecuteContext(call, BuildTurnContext(nil, turn, req), m.store, func(v any) {
			m.toolStream.Push(ToolStreamEvent{Type: "tool.preliminary", CallID: call.CallID, Name: call.Name, Source: source, Event: v, Turn: turn})
		})
		effectiveCall, result, blocked, err := m.runToolWithHooks(t, call, execCtx, entry.prepared)
		if err != nil {
			return nil, nil, err
		}
		m.toolRoundsExecuted++
		if blocked {
			out, ferr := FormatToolOutputWithError(result)
			if ferr != nil {
				return nil, nil, ferr
			}
			m.toolStream.Push(ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Error: result.Error.Error(), Turn: turn})
			outputItem := components.CreateInputsUnion1FunctionCallOutputItem(out)
			outputs = append(outputs, outputItem)
			m.state = AppendToMessages(m.state, outputItem)
			continue
		}
		if errors.Is(result.Error, ErrHITLPause) {
			// Keep executing the rest of the round: every other call still
			// gets its output persisted before the pause, like upstream's
			// executeToolRound, which settles the whole round before
			// persistHitlPause.
			hitlPaused = append(hitlPaused, effectiveCall)
			continue
		}
		event := ToolStreamEvent{Type: "tool.result", CallID: call.CallID, Name: call.Name, Source: source, Result: result.Output, Turn: turn}
		if result.Error != nil {
			event.Error = result.Error.Error()
		}
		m.toolStream.Push(event)
		modelResult := result
		if result.Error == nil {
			mapped, err := m.modelOutput(t, effectiveCall, result.Output)
			if err != nil {
				return nil, nil, err
			}
			modelResult.Output = mapped
			executed = append(executed, executedToolCall{call: effectiveCall, result: result})
		}
		out, err := FormatToolOutputWithError(modelResult)
		if err != nil {
			return nil, nil, err
		}
		m.toolStream.Push(ToolStreamEvent{Type: "tool.call.output", CallID: call.CallID, Name: call.Name, Source: source, Output: result.Output, Error: event.Error, Turn: turn})
		outputItem := components.CreateInputsUnion1FunctionCallOutputItem(out)
		outputs = append(outputs, outputItem)
		// Persist this output to state immediately so it survives a later HITL
		// pause in the same round (upstream saveToolResultsToState per output).
		m.state = AppendToMessages(m.state, outputItem)
	}
	switch {
	case len(hitlPaused) > 0:
		// A HITL pause takes precedence and surfaces only the paused calls
		// (upstream persistHitlPause).
		m.state.PendingToolCalls = append(m.state.PendingToolCalls, hitlPaused...)
		m.state.Status = ConversationStatusAwaitingHITL
	case len(unresolved) > 0:
		m.state.PendingToolCalls = append(m.state.PendingToolCalls, unresolved...)
		m.state.Status = ConversationStatusAwaitingClientTools
	}
	return outputs, executed, nil
}

// modelOutput returns the model-facing form of a successful result: the
// tool's ToModelOutput content when it declares one, else output unchanged.
func (m *ModelResult) modelOutput(t Tool, call ParsedToolCall, output any) (any, error) {
	mapper, ok := t.(modelOutputMapper)
	if !ok {
		return output, nil
	}
	content, mapped, err := mapper.mapModelOutput(m.ctx, call, output)
	if err != nil {
		return nil, err
	}
	if !mapped {
		return output, nil
	}
	return content, nil
}

// isForcedToolChoice reports whether a caller-configured tool choice
// requires the turn to call a tool: "required", a specific tool, or
// allowed_tools with mode "required".
func isForcedToolChoice(tc *components.OpenAIResponsesToolChoiceUnion) bool {
	if tc == nil {
		return false
	}
	switch {
	case tc.OpenAIResponsesToolChoiceAuto != nil, tc.OpenAIResponsesToolChoiceNone != nil:
		return false
	case tc.OpenAIResponsesToolChoiceRequired != nil:
		return true
	case tc.ToolChoiceAllowed != nil:
		return tc.ToolChoiceAllowed.Mode.ModeRequired != nil
	}
	return tc.OpenAIResponsesToolChoiceFunction != nil || tc.OpenAIResponsesToolChoice != nil ||
		tc.OpenAIResponsesToolChoiceApplyPatch != nil || tc.OpenAIResponsesToolChoiceShell != nil
}

// forcedToolChoiceKey is a stable identity for a concrete forced choice; ""
// means tools are not forced.
func forcedToolChoiceKey(tc *components.OpenAIResponsesToolChoiceUnion) string {
	if !isForcedToolChoice(tc) {
		return ""
	}
	b, err := json.Marshal(tc)
	if err != nil {
		return ""
	}
	return string(b)
}

// relaxForcedToolChoice spends the force-a-call part of a tool choice:
// "required" and a specific tool become "auto"; allowed_tools with mode
// "required" keeps its tool set with mode "auto". Everything else passes
// through unchanged.
func relaxForcedToolChoice(tc *components.OpenAIResponsesToolChoiceUnion) *components.OpenAIResponsesToolChoiceUnion {
	if !isForcedToolChoice(tc) {
		return tc
	}
	if tc.ToolChoiceAllowed != nil {
		allowed := *tc.ToolChoiceAllowed
		allowed.Mode = components.CreateModeModeAuto(components.ModeAutoAuto)
		relaxed := components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(allowed)
		return &relaxed
	}
	auto := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(components.OpenAIResponsesToolChoiceAutoAuto)
	return &auto
}

// applyToolChoicePolicy sets req.ToolChoice for the next caller-choice
// dispatch: a forced choice that already produced a tool call in this
// logical run is relaxed so the model can synthesize a final answer instead
// of being forced to call tools until the step budget runs out (upstream
// #100, DEV-785). Returns the configured forced key ("" when unforced) for
// commitToolChoice.
func (m *ModelResult) applyToolChoicePolicy(req *components.ResponsesRequest) string {
	key := forcedToolChoiceKey(m.configuredToolChoice)
	if key != "" && key == m.consumedToolChoiceKey {
		req.ToolChoice = relaxForcedToolChoice(m.configuredToolChoice)
	} else {
		req.ToolChoice = m.configuredToolChoice
	}
	return key
}

// commitToolChoice records the dispatched choice's outcome: a forced choice
// is consumed only when the response called a tool; an unforced turn clears
// any consumed key, re-arming the forced value if it appears again.
func (m *ModelResult) commitToolChoice(forcedKey string, hasToolCalls bool) {
	if forcedKey == "" {
		m.consumedToolChoiceKey = ""
		return
	}
	if hasToolCalls {
		m.consumedToolChoiceKey = forcedKey
	}
}

// syncToolChoiceState writes the consumed forced-choice key into state, or
// clears it when the run reached a terminal (complete/interrupted) exit: a
// later conversational turn is a new logical run and may force its first
// tool call again.
func (m *ModelResult) syncToolChoiceState() {
	if m.state.Status == ConversationStatusComplete || m.state.Status == ConversationStatusInterrupted {
		m.consumedToolChoiceKey = ""
	}
	m.state.ConsumedForcedToolChoiceKey = m.consumedToolChoiceKey
}

// finalResponseDirective resolves the AllowFinalResponse option to the
// directive text appended as a final user message: default-on (nil) and
// bare true get DefaultFinalResponseDirective; a string (including "")
// overrides the wording — "" means "append nothing".
func finalResponseDirective(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return DefaultFinalResponseDirective
}

// noneToolChoice is the API tool_choice value that forbids tool calls while
// leaving `tools` in the request — stripping `tools` entirely would bust the
// prompt-cache prefix.
func noneToolChoice() *components.OpenAIResponsesToolChoiceUnion {
	choice := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceNone(components.OpenAIResponsesToolChoiceNoneNone)
	return &choice
}

func (m *ModelResult) sendFinalResponseRequest(req components.ResponsesRequest, resp components.OpenResponsesResult, outputs []components.InputsUnion1, turn int) (components.OpenResponsesResult, error) {
	finalReq := req
	// Forbid tool calls without dropping `tools` — removing it would
	// invalidate the prompt-cache prefix (upstream #68).
	if len(finalReq.Tools) > 0 {
		finalReq.ToolChoice = noneToolChoice()
	}
	base := requestInputItems(req.Input)
	items, err := responseInputItemsWithError(resp)
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	base = append(base, items...)
	base = append(base, outputs...)
	if directive := finalResponseDirective(m.input.AllowFinalResponse); directive != "" {
		msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(directive)))}
		base = append(base, components.CreateInputsUnion1EasyInputMessage(msg))
	}
	finalReq.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.start", Turn: turn})
	startedAt := time.Now()
	res, err := m.client.SendResponse(m.ctx, finalReq, m.input.MetadataLevel, operations.WithSetHeaders(map[string]string{"x-openrouter-callmodel": "true"}))
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	finalResp, events, err := consumeCreateResponse(res, func(ev components.StreamEvents) {
		if ev.TextDeltaEvent != nil {
			m.textStream.Push(ev.TextDeltaEvent.Delta)
		}
		m.fullStream.Push(ResponseStreamEvent{Type: "response.event", Turn: turn, Event: &ev})
	})
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	m.emitPostModelCall(finalResp, startedAt, ModelCallTurnTypeFinal, turn)
	text := ExtractTextFromResponse(finalResp)
	if len(events) == 0 && text != "" {
		m.textStream.Push(text)
	}
	m.fullStream.Push(ResponseStreamEvent{Type: "response.completed", Turn: turn, Response: &finalResp})
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.end", Turn: turn})
	return finalResp, nil
}

// retryCurrentRequest re-sends req (the same accumulated input) once, used
// when a follow-up after tool execution returned an empty output array.
// ToolChoice is forced to none when tools are present (mirroring
// sendFinalResponseRequest) so the retry coerces a text turn instead of
// risking a fresh (unexecuted) function_call.
func (m *ModelResult) retryCurrentRequest(req components.ResponsesRequest, turn int) (components.OpenResponsesResult, error) {
	retryReq := req
	if len(retryReq.Tools) > 0 {
		retryReq.ToolChoice = noneToolChoice()
	}
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.start", Turn: turn})
	startedAt := time.Now()
	res, err := m.client.SendResponse(m.ctx, retryReq, m.input.MetadataLevel, operations.WithSetHeaders(map[string]string{"x-openrouter-callmodel": "true"}))
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	retryResp, events, err := consumeCreateResponse(res, func(ev components.StreamEvents) {
		if delta, ok := textDeltaText(ev); ok {
			m.textStream.Push(delta)
		}
		m.fullStream.Push(ResponseStreamEvent{Type: "response.event", Turn: turn, Event: &ev})
	})
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	m.emitPostModelCall(retryResp, startedAt, ModelCallTurnTypeRetry, turn)
	text := ExtractTextFromResponse(retryResp)
	if len(events) == 0 && text != "" {
		m.textStream.Push(text)
	}
	m.fullStream.Push(ResponseStreamEvent{Type: "response.completed", Turn: turn, Response: &retryResp})
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.end", Turn: turn})
	return retryResp, nil
}

func usagePtr(resp components.OpenResponsesResult) *components.Usage {
	if usage, ok := resp.Usage.GetOrZero(); ok {
		return &usage
	}
	return nil
}

// extractModelCallUsage converts an SDK Usage into the hooks ModelCallUsage
// shape, or nil when resp carried no usage at all.
func extractModelCallUsage(resp components.OpenResponsesResult) *ModelCallUsage {
	usage := usagePtr(resp)
	if usage == nil {
		return nil
	}
	out := &ModelCallUsage{
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		TotalTokens:     usage.TotalTokens,
		CachedTokens:    usage.InputTokensDetails.CachedTokens,
		ReasoningTokens: usage.OutputTokensDetails.ReasoningTokens,
	}
	if cost, ok := usage.Cost.GetOrZero(); ok {
		out.Cost = &cost
	}
	return out
}

// hookEmitOptions builds the per-emit EmitOptions for lifecycle hook emits.
// Threads this run's session identity into every emit so a HooksManager
// instance shared across concurrent runs never leaks one run's id into
// another's handlers (the manager-level SetSessionID default is a single
// mutable field and would be clobbered by the last run to start).
func (m *ModelResult) hookEmitOptions(toolName string) EmitOptions {
	return EmitOptions{ToolName: toolName, SessionID: m.state.ID}
}

// emitSessionStartOnce emits SessionStart exactly once per run.
func (m *ModelResult) emitSessionStartOnce() {
	if m.hooksManager == nil || m.sessionStartEmitted {
		return
	}
	m.sessionStartEmitted = true
	m.hooksManager.SetSessionID(m.state.ID)
	if _, err := m.hooksManager.EmitSessionStart(SessionStartPayload{}, m.hookEmitOptions("")); err != nil {
		log.Printf("[SessionStart] hook error: %v", err)
	}
}

// emitSessionEndOnce emits SessionEnd exactly once, and only when a matching
// SessionStart actually fired. Safe to call from multiple teardown paths;
// never returns an error since teardown must not mask the run's own outcome.
func (m *ModelResult) emitSessionEndOnce(reason SessionEndReason) {
	if m.hooksManager == nil || !m.sessionStartEmitted || m.sessionEndEmitted {
		return
	}
	m.sessionEndEmitted = true
	payload := SessionEndPayload{Reason: reason}
	if m.sessionUsage.modelCalls > 0 {
		totals := m.snapshotSessionUsage()
		payload.TotalUsage = &totals
	}
	if _, err := m.hooksManager.EmitSessionEnd(payload, m.hookEmitOptions("")); err != nil {
		log.Printf("[SessionEnd] hook error: %v", err)
	}
}

// finishHooksSession emits SessionEnd (if not already emitted) and drains
// pending hook work. Never panics: teardown must not mask the run's own
// error. Call unconditionally on every exit path (success or error) so
// fire-and-forget hook work is never silently dropped — including no-tools
// paths that error before any tool ever runs.
func (m *ModelResult) finishHooksSession(reason SessionEndReason) {
	if m.hooksManager == nil {
		return
	}
	m.emitSessionEndOnce(reason)
	m.hooksManager.Drain()
}

// emitPostModelCall emits PostModelCall for a completed model response and
// folds its usage into the session aggregate. One emit per materialized response.
func (m *ModelResult) emitPostModelCall(resp components.OpenResponsesResult, startedAt time.Time, turnType ModelCallTurnType, turnNumber int) {
	// The usage aggregate is accumulated independently of the hook system,
	// so Usage() is correct for callers who configured no hooks at all
	// (upstream #97).
	usage := extractModelCallUsage(resp)
	m.recordModelCallUsage(usage)
	if m.hooksManager == nil {
		return
	}
	payload := PostModelCallPayload{
		SessionID:  m.state.ID,
		ResponseID: resp.ID,
		Model:      resp.Model,
		DurationMs: float64(time.Since(startedAt).Milliseconds()),
		TurnType:   turnType,
		TurnNumber: turnNumber,
		Usage:      usage,
	}
	if _, err := m.hooksManager.EmitPostModelCall(payload, m.hookEmitOptions("")); err != nil {
		log.Printf("[PostModelCall] hook error: %v", err)
	}
}

// recordModelCallUsage folds one materialized model response's usage into
// the run's aggregate. A usage-less response still counts as a model call.
func (m *ModelResult) recordModelCallUsage(usage *ModelCallUsage) {
	m.sessionUsage.modelCalls++
	if usage != nil {
		m.sessionUsage.inputTokens += usage.InputTokens
		m.sessionUsage.outputTokens += usage.OutputTokens
		m.sessionUsage.totalTokens += usage.TotalTokens
		m.sessionUsage.cachedTokens += usage.CachedTokens
		m.sessionUsage.reasoningTokens += usage.ReasoningTokens
		if usage.Cost != nil {
			m.sessionUsage.cost += *usage.Cost
			m.sessionUsage.hasCost = true
		}
	}
}

// snapshotSessionUsage returns the aggregate in the SessionUsageTotals shape
// shared by Usage() and the SessionEnd hook payload, so the two cannot drift.
func (m *ModelResult) snapshotSessionUsage() SessionUsageTotals {
	totals := SessionUsageTotals{
		ModelCallUsage: ModelCallUsage{
			InputTokens:     m.sessionUsage.inputTokens,
			OutputTokens:    m.sessionUsage.outputTokens,
			TotalTokens:     m.sessionUsage.totalTokens,
			CachedTokens:    m.sessionUsage.cachedTokens,
			ReasoningTokens: m.sessionUsage.reasoningTokens,
		},
		ModelCalls: m.sessionUsage.modelCalls,
	}
	if m.sessionUsage.hasCost {
		cost := m.sessionUsage.cost
		totals.Cost = &cost
	}
	return totals
}

// maxForceResumeOverrides caps consecutive Stop-hook forceResume overrides so
// a misbehaving handler cannot spin the loop forever.
const maxForceResumeOverrides = 3

// runStopHook emits the Stop hook when a stopWhen condition halts the loop,
// and decides whether the loop should resume.
//
//   - AppendPrompt values from all handlers are concatenated (newline
//     separated) and injected as a user message, independently of ForceResume.
//   - ForceResume is honored if ANY handler returns it, capped at
//     maxForceResumeOverrides consecutive overrides without tool progress.
//
// Returns true when the loop should resume, false to stop for real. No
// HooksManager means "no hook to consult" -> always stop.
func (m *ModelResult) runStopHook(req *components.ResponsesRequest, forceResumeCount int) (bool, error) {
	if m.hooksManager == nil {
		return false, nil
	}

	stopResult, err := m.hooksManager.EmitStop(StopPayload{Reason: StopReasonMaxTurns}, m.hookEmitOptions(""))
	if err != nil {
		return false, fmt.Errorf("stop hook: %w", err)
	}

	shouldForceResume := false
	var appendPrompts []string
	for _, r := range stopResult.Results {
		if r.ForceResume {
			shouldForceResume = true
		}
		if r.AppendPrompt != "" {
			appendPrompts = append(appendPrompts, r.AppendPrompt)
		}
	}
	if len(appendPrompts) > 0 {
		m.injectAppendPromptMessage(req, strings.Join(appendPrompts, "\n"))
	}

	if !shouldForceResume {
		return false, nil
	}
	if forceResumeCount >= maxForceResumeOverrides {
		// Don't let the hook loop the engine forever. Log and stop.
		log.Printf("[Stop hook] forceResume honored %d times without new progress; stopping to prevent an infinite loop.", maxForceResumeOverrides)
		return false, nil
	}
	return true, nil
}

// injectAppendPromptMessage appends prompt as a user message to both the
// in-memory conversation state (so progress is observable even without a
// StateAccessor — a bare ForceResume needs state to change to avoid looping)
// and the in-flight request's accumulated input (so it reaches the next
// model call).
func (m *ModelResult) injectAppendPromptMessage(req *components.ResponsesRequest, prompt string) {
	msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(prompt)))}
	item := components.CreateInputsUnion1EasyInputMessage(msg)
	m.state = AppendToMessages(m.state, item)

	base := requestInputItems(req.Input)
	base = append(base, item)
	req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
}

// emitPermissionRequest emits the PermissionRequest hook before the SDK
// blocks for user approval. Returns the hook's collective decision:
// allow (proceed as if auto-approved), deny (synthesize a rejection without
// running the tool), or ask_user (fall through to the existing approval
// flow — the default, and what a nil HooksManager always returns).
// Last-wins when multiple handlers return conflicting decisions.
func (m *ModelResult) emitPermissionRequest(call ParsedToolCall) (PermissionDecision, string, error) {
	if m.hooksManager == nil {
		return PermissionDecisionAskUser, "", nil
	}
	// Raw-string arguments mean the model produced invalid JSON. Fail closed
	// (fall through to the human approval flow) rather than emitting a
	// malformed payload — mirrors the guard in runToolWithHooks.
	if call.RawArgs != "" && call.Arguments == nil {
		if _, ok := toolInputFromRawArgs(call.RawArgs); !ok {
			return PermissionDecisionAskUser, "", nil
		}
	}

	// Derive risk level from the approval gate's shape: a callback (tool- or
	// call-level requireApproval function) => high (caller actively decides
	// per call), blanket true => medium, otherwise low.
	t := FindToolByName(m.input.Tools, call.Name)
	riskLevel := RiskLevelLow
	if m.input.Approval != nil {
		riskLevel = RiskLevelHigh
	} else if t != nil {
		if req, err := ToolRequiresApproval(m.ctx, t, call, TurnContext{}, nil); err == nil && req {
			riskLevel = RiskLevelMedium
		}
	}

	emit, err := m.hooksManager.EmitPermissionRequest(PermissionRequestPayload{ToolName: call.Name, ToolInput: m.resolveHookToolInput(t, call), RiskLevel: riskLevel}, m.hookEmitOptions(call.Name))
	if err != nil {
		return PermissionDecisionAskUser, "", fmt.Errorf("PermissionRequest hook: %w", err)
	}
	if len(emit.Results) == 0 {
		return PermissionDecisionAskUser, "", nil
	}
	last := emit.Results[len(emit.Results)-1]
	return last.Decision, last.Reason, nil
}

// toolInputFromRawArgs reports whether rawArgs is valid JSON, mirroring the
// "raw-string arguments" fail-closed guard shared by runToolWithHooks and
// emitPermissionRequest.
func toolInputFromRawArgs(rawArgs string) (map[string]any, bool) {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

// maybeRunUserPromptSubmit runs the UserPromptSubmit hook against the latest
// user-role message in req's accumulated input (mirroring upstream's
// extractPromptAndApplier). Both plain-string content and structured content
// arrays are supported (upstream #179): for a content array the hook sees
// every text block joined with "\n", and a MutatedPrompt replaces the first
// text block, drops the remaining text blocks so unmutated text does not
// survive, and preserves non-text blocks (images, files, audio, video) — or
// appends an input_text block when there was none. An input with no user
// message has nothing for the hook to inspect, so it is skipped without
// error.
//
// Returns an error if any handler rejects the prompt.
func (m *ModelResult) maybeRunUserPromptSubmit(req *components.ResponsesRequest) error {
	if m.hooksManager == nil || req.Input == nil {
		return nil
	}
	items := requestInputItems(req.Input)
	idx, prompt, ok := latestUserMessage(items)
	if !ok {
		return nil
	}

	emit, err := m.hooksManager.EmitUserPromptSubmit(UserPromptSubmitPayload{Prompt: prompt}, m.hookEmitOptions(""))
	if err != nil {
		return fmt.Errorf("UserPromptSubmit hook: %w", err)
	}
	if emit.Blocked {
		reason := emit.BlockReason
		if reason == "" {
			reason = "Prompt rejected by hook"
		}
		return errors.New(reason)
	}
	if !emit.Mutated {
		return nil
	}
	items[idx] = applyMutatedPrompt(items[idx], emit.FinalPayload.Prompt)
	req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(items))
	return nil
}

// latestUserMessage finds the last user-role message in items — string
// content or a structured content array — returning its index and the text
// a UserPromptSubmit hook should inspect.
func latestUserMessage(items []components.InputsUnion1) (int, string, bool) {
	for i := len(items) - 1; i >= 0; i-- {
		if msg := items[i].EasyInputMessage; msg != nil && msg.Role.EasyInputMessageRoleUser != nil {
			content, ok := msg.Content.GetOrZero()
			if !ok {
				continue
			}
			if content.Str != nil {
				return i, *content.Str, true
			}
			if content.ArrayOfEasyInputMessageContentUnion1 != nil {
				var texts []string
				for _, part := range content.ArrayOfEasyInputMessageContentUnion1 {
					if part.InputText != nil {
						texts = append(texts, part.InputText.Text)
					}
				}
				return i, strings.Join(texts, "\n"), true
			}
			if parts, ok := anyContentParts(content.Any); ok {
				var texts []string
				for _, part := range parts {
					if text, ok := textContentPart(part); ok {
						texts = append(texts, text)
					}
				}
				return i, strings.Join(texts, "\n"), true
			}
			continue
		}
		if msg := items[i].InputMessageItem; msg != nil && msg.Role.InputMessageItemRoleUser != nil {
			parts, ok := msg.Content.GetOrZero()
			if !ok {
				continue
			}
			var texts []string
			for _, part := range parts {
				if part.InputText != nil {
					texts = append(texts, part.InputText.Text)
				}
			}
			return i, strings.Join(texts, "\n"), true
		}
	}
	return -1, "", false
}

// anyContentParts normalizes an untyped content value to a slice of parts
// when it is an array.
func anyContentParts(v any) ([]any, bool) {
	switch parts := v.(type) {
	case []any:
		return parts, true
	case []map[string]any:
		out := make([]any, len(parts))
		for i, p := range parts {
			out[i] = p
		}
		return out, true
	}
	return nil, false
}

// textContentPart reports whether an untyped content part is a text block
// ({type: input_text|text, text: string}).
func textContentPart(part any) (string, bool) {
	m, ok := part.(map[string]any)
	if !ok {
		return "", false
	}
	typ, _ := m["type"].(string)
	text, isString := m["text"].(string)
	if (typ == "input_text" || typ == "text") && isString {
		return text, true
	}
	return "", false
}

// applyMutatedPrompt writes a UserPromptSubmit mutation back into the user
// message at item, preserving its shape (string stays string, content array
// stays a content array).
func applyMutatedPrompt(item components.InputsUnion1, mutated string) components.InputsUnion1 {
	inputText := components.InputText{Text: mutated, Type: components.InputTextTypeInputText}
	if item.EasyInputMessage != nil {
		msg := *item.EasyInputMessage
		content, _ := msg.Content.GetOrZero()
		switch {
		case content.ArrayOfEasyInputMessageContentUnion1 != nil:
			replaced := false
			var updated []components.EasyInputMessageContentUnion1
			for _, part := range content.ArrayOfEasyInputMessageContentUnion1 {
				if part.InputText != nil {
					if !replaced {
						text := *part.InputText
						text.Text = mutated
						updated = append(updated, components.CreateEasyInputMessageContentUnion1InputText(text))
						replaced = true
					}
					continue
				}
				updated = append(updated, part)
			}
			if !replaced {
				updated = append(updated, components.CreateEasyInputMessageContentUnion1InputText(inputText))
			}
			msg.Content = optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2ArrayOfEasyInputMessageContentUnion1(updated)))
		case content.Str == nil && content.Any != nil:
			parts, _ := anyContentParts(content.Any)
			replaced := false
			var updated []any
			for _, part := range parts {
				if _, ok := textContentPart(part); ok {
					if !replaced {
						copied := map[string]any{}
						for k, v := range part.(map[string]any) {
							copied[k] = v
						}
						copied["text"] = mutated
						updated = append(updated, copied)
						replaced = true
					}
					continue
				}
				updated = append(updated, part)
			}
			if !replaced {
				updated = append(updated, map[string]any{"type": "input_text", "text": mutated})
			}
			msg.Content = optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Any(updated)))
		default:
			msg.Content = optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(mutated)))
		}
		return components.CreateInputsUnion1EasyInputMessage(msg)
	}
	if item.InputMessageItem != nil {
		msg := *item.InputMessageItem
		parts, _ := msg.Content.GetOrZero()
		replaced := false
		var updated []components.InputMessageItemContentUnion
		for _, part := range parts {
			if part.InputText != nil {
				if !replaced {
					text := *part.InputText
					text.Text = mutated
					updated = append(updated, components.CreateInputMessageItemContentUnionInputText(text))
					replaced = true
				}
				continue
			}
			updated = append(updated, part)
		}
		if !replaced {
			updated = append(updated, components.CreateInputMessageItemContentUnionInputText(inputText))
		}
		msg.Content = optionalnullable.From(&updated)
		return components.CreateInputsUnion1InputMessageItem(msg)
	}
	return item
}

// runToolWithHooks executes one tool call and emits the PreToolUse/
// PostToolUse/PostToolUseFailure lifecycle hooks around it, so every
// execution path (auto-approve, manual approval, approved-on-resume) fires
// them consistently. skipPreToolUse is set for a call whose PreToolUse
// already ran while it was gated for approval. Hooks inspect the parsed
// input the tool body receives (upstream #179). Returns the (possibly
// input-mutated) call actually executed, the execution result, whether
// PreToolUse blocked execution (in which case result carries a synthetic
// rejection and the tool never ran), and a fatal (non-tool) error such as a
// request-encoding failure — this last one should abort the run exactly like
// a direct ExecuteTool error would, not be treated as a per-call rejection.
func (m *ModelResult) runToolWithHooks(t Tool, call ParsedToolCall, execCtx ToolExecuteContext, skipPreToolUse bool) (effectiveCall ParsedToolCall, result ToolExecutionResult, blocked bool, fatalErr error) {
	effectiveCall = call
	if m.hooksManager == nil {
		m.threadToolCallIntoTurn(&execCtx, effectiveCall)
		res, err := ExecuteTool(m.ctx, t, effectiveCall, execCtx)
		if err != nil {
			return effectiveCall, ToolExecutionResult{}, false, err
		}
		return effectiveCall, res, false, nil
	}

	if !skipPreToolUse {
		preResult, err := m.hooksManager.EmitPreToolUse(PreToolUsePayload{ToolName: call.Name, ToolInput: m.resolveHookToolInput(t, call)}, m.hookEmitOptions(call.Name))
		if err != nil {
			return effectiveCall, ToolExecutionResult{}, false, fmt.Errorf("PreToolUse hook: %w", err)
		}
		if preResult.Blocked {
			reason := preResult.BlockReason
			if reason == "" {
				reason = "Blocked by PreToolUse hook"
			}
			return effectiveCall, ToolExecutionResult{CallID: call.CallID, Name: call.Name, Error: errors.New(reason)}, true, nil
		}
		if preResult.Mutated {
			effectiveCall.Arguments = preResult.FinalPayload.ToolInput
			effectiveCall.RawArgs = ""
		}
	}

	startedAt := time.Now()
	execCtx.ToolCall = effectiveCall
	m.threadToolCallIntoTurn(&execCtx, effectiveCall)
	res, err := ExecuteTool(m.ctx, t, effectiveCall, execCtx)
	if err != nil {
		return effectiveCall, ToolExecutionResult{}, false, err
	}
	durationMs := float64(time.Since(startedAt).Milliseconds())

	postInput := m.resolveHookToolInput(t, effectiveCall)
	if res.Error != nil {
		if _, hookErr := m.hooksManager.EmitPostToolUseFailure(PostToolUseFailurePayload{ToolName: effectiveCall.Name, ToolInput: postInput, Error: res.Error}, m.hookEmitOptions(effectiveCall.Name)); hookErr != nil {
			log.Printf("[PostToolUseFailure] hook error: %v", hookErr)
		}
	} else {
		if _, hookErr := m.hooksManager.EmitPostToolUse(PostToolUsePayload{ToolName: effectiveCall.Name, ToolInput: postInput, ToolOutput: res.Output, DurationMs: durationMs}, m.hookEmitOptions(effectiveCall.Name)); hookErr != nil {
			log.Printf("[PostToolUse] hook error: %v", hookErr)
		}
	}
	return effectiveCall, res, false, nil
}

// threadToolCallIntoTurn fills TurnContext.ToolCall from the executed call
// when the caller did not provide one, so Execute/OnToolCalled see the
// wire-shaped function_call they are answering on every path (upstream #91).
func (m *ModelResult) threadToolCallIntoTurn(execCtx *ToolExecuteContext, call ParsedToolCall) {
	if execCtx.Turn.ToolCall != nil {
		return
	}
	execCtx.Turn.ToolCall = toolCallItem(call)
}

// toolCallItem converts a ParsedToolCall back to a wire-shaped
// function_call item.
func toolCallItem(call ParsedToolCall) *components.OutputFunctionCallItem {
	args := call.RawArgs
	if args == "" {
		if raw, err := callRawArgs(call); err == nil {
			args = string(raw)
		}
	}
	item := &components.OutputFunctionCallItem{Arguments: args, CallID: call.CallID, Name: call.Name, Type: components.OutputFunctionCallItemTypeFunctionCall}
	if call.ID != "" && call.ID != call.CallID {
		id := call.ID
		item.ID = &id
	}
	return item
}

// resolveHookToolInput parses a call's arguments the way the tool body will
// receive them so lifecycle hooks (PreToolUse, PostToolUse,
// PostToolUseFailure, PermissionRequest) inspect the same value execute
// gets. Falls back to the raw arguments (null/missing coerced to an empty
// map) when parsing fails, so a PreToolUse hook can inspect or repair
// invalid input (upstream resolveHookToolInput, #179).
func (m *ModelResult) resolveHookToolInput(t Tool, call ParsedToolCall) map[string]any {
	if t != nil && IsClientTool(t) {
		if parsed, ok := parseCallInput(t, call); ok {
			return parsed
		}
	}
	return toolInputMap(call)
}

// toolInputMap best-effort converts a ParsedToolCall's arguments to
// map[string]any for hook payloads, coercing null/missing arguments to an
// empty map (mirroring upstream's PreToolUse payload construction).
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

// responseErr is the error returned by the response getters: the run's
// error, or the explicit pause error when a resume left the conversation
// paused with no response to return.
func (m *ModelResult) responseErr() error {
	if m.err != nil {
		return m.err
	}
	return m.pausedErr
}

func (m *ModelResult) Text(ctx context.Context) (string, error) {
	m.ensure()
	return ExtractTextFromResponse(m.resp), m.responseErr()
}
func (m *ModelResult) Response(ctx context.Context, opts ...GetResponseOptions) (components.OpenResponsesResult, error) {
	m.ensure()
	return m.resp, m.responseErr()
}

// Usage returns aggregate token and cost usage across every model call this
// run made — the initial request, each tool-round follow-up, the empty-final
// retry, the AllowFinalResponse final turn, and an approval-resume request —
// in the same SessionUsageTotals shape as the SessionEnd hook's TotalUsage
// (upstream getUsage, #97). It waits for the run to finish like Response,
// but never fails: a failed run still consumed tokens, so it returns the
// totals accrued so far (zeroed when no model call completed) and logs the
// swallowed cause. Response only reports the final round's usage.
func (m *ModelResult) Usage(ctx context.Context) SessionUsageTotals {
	m.ensure()
	if m.err != nil {
		log.Printf("[Usage] run failed; reporting totals accrued so far: %v", m.err)
	}
	return m.snapshotSessionUsage()
}
func (m *ModelResult) TextStream(ctx context.Context) (<-chan string, func() error) {
	m.start()
	return m.textStream.Subscribe(32)
}
func (m *ModelResult) ReasoningStream(ctx context.Context) (<-chan string, func() error) {
	m.start()
	return m.reasoningStream.Subscribe(32)
}
func (m *ModelResult) ToolStream(ctx context.Context) (<-chan ToolStreamEvent, func() error) {
	m.start()
	// The broadcaster already applies the same buffer size its sibling streams
	// pass explicitly.
	return m.toolStream.Subscribe()
}
func (m *ModelResult) ToolCallsStream(ctx context.Context) (<-chan ParsedToolCall, func() error) {
	m.start()
	return m.toolCallStream.Subscribe(32)
}
func (m *ModelResult) ToolCalls(ctx context.Context) ([]ParsedToolCall, error) {
	m.ensure()
	return append([]ParsedToolCall{}, m.toolCalls...), m.responseErr()
}
func (m *ModelResult) FullResponsesStream(ctx context.Context) (<-chan ResponseStreamEvent, func() error) {
	m.start()
	return m.fullStream.Subscribe(32)
}
func (m *ModelResult) NewMessagesStream(ctx context.Context) (<-chan components.InputsUnion1, func() error) {
	m.start()
	return m.newMessages.Subscribe(32)
}
func (m *ModelResult) ItemsStream(ctx context.Context) (<-chan components.OutputItems, func() error) {
	m.ensure()
	ch := make(chan components.OutputItems, len(m.resp.Output))
	for _, item := range m.resp.Output {
		ch <- item
	}
	close(ch)
	return ch, func() error { return m.responseErr() }
}
func (m *ModelResult) ContextUpdates(ctx context.Context) (<-chan map[string]map[string]any, func() error) {
	ch := make(chan map[string]map[string]any, 1)
	if m.store != nil {
		ch <- m.store.Snapshot()
	}
	close(ch)
	return ch, func() error { return nil }
}
func (m *ModelResult) RequiresApproval(ctx context.Context) (bool, error) {
	m.ensure()
	return m.state.Status == ConversationStatusAwaitingApproval, m.err
}
func (m *ModelResult) PendingToolCalls(ctx context.Context) ([]ParsedToolCall, error) {
	m.ensure()
	return append([]ParsedToolCall{}, m.state.PendingToolCalls...), m.err
}
func (m *ModelResult) State(ctx context.Context) (ConversationState, error) {
	m.ensure()
	return m.state, m.err
}
func (m *ModelResult) Cancel() {
	if m.cancel != nil {
		m.cancel()
	}
}

func FindToolByName(tools []Tool, name string) Tool {
	for _, t := range tools {
		if t.ToolName() == name {
			return t
		}
	}
	return nil
}

func responseInputItemsWithError(resp components.OpenResponsesResult) ([]components.InputsUnion1, error) {
	items := make([]components.InputsUnion1, 0, len(resp.Output))
	for _, item := range resp.Output {
		b, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("marshal response output item: %w", err)
		}
		b = flattenMessageContentForUnion(b)
		var input components.InputsUnion1
		if err := json.Unmarshal(b, &input); err != nil {
			return nil, fmt.Errorf("convert response output item to input item: %w", err)
		}
		items = append(items, input)
	}
	return items, nil
}

// flattenMessageContentForUnion rewrites a marshaled `message` item whose
// content is an array of output_text blocks into the equivalent
// string-content form. go-sdk v0.5.4's InputsUnion1 unmarshaller panics
// (reflect on slice value) on array-content assistant messages — the exact
// shape every live response echoes back on follow-up turns — but accepts the
// same message with string content. Text is preserved; annotations are not
// (they are response-side metadata the next request does not need). Remove
// once the pinned go-sdk's union decoding handles array content.
func flattenMessageContentForUnion(b []byte) []byte {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return b
	}
	if raw["type"] != "message" {
		return b
	}
	blocks, ok := raw["content"].([]any)
	if !ok {
		return b
	}
	var text strings.Builder
	for _, block := range blocks {
		m, ok := block.(map[string]any)
		if !ok {
			return b // unknown block shape: leave untouched
		}
		if m["type"] != "output_text" {
			return b // non-text content: leave untouched
		}
		if s, ok := m["text"].(string); ok {
			text.WriteString(s)
		}
	}
	raw["content"] = text.String()
	flattened, err := json.Marshal(raw)
	if err != nil {
		return b
	}
	return flattened
}

func appendResponseItemsToState(state ConversationState, resp components.OpenResponsesResult, items []components.InputsUnion1) ConversationState {
	state = AppendToMessages(state, items...)
	if resp.ID != "" {
		state.PreviousResponseID = &resp.ID
	}
	return state
}

func requestInputItems(input *components.InputsUnion) []components.InputsUnion1 {
	if input == nil {
		return nil
	}
	if input.ArrayOfInputsUnion1 != nil {
		return append([]components.InputsUnion1{}, input.ArrayOfInputsUnion1...)
	}
	if input.Str != nil {
		msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(*input.Str)))}
		return []components.InputsUnion1{components.CreateInputsUnion1EasyInputMessage(msg)}
	}
	return nil
}

func (m *ModelResult) String() string {
	m.ensure()
	return fmt.Sprintf("ModelResult{text=%q, calls=%d}", ExtractTextFromResponse(m.resp), len(m.toolCalls))
}

func applyOnResponseReceivedHooks(ctx context.Context, tools []Tool, history []components.InputsUnion1, fresh []components.InputsUnion1, store *ToolContextStore) ([]components.InputsUnion1, error) {
	if len(fresh) == 0 || len(tools) == 0 {
		return fresh, nil
	}
	callNames := map[string]string{}
	for _, item := range history {
		if item.OutputFunctionCallItem != nil {
			callNames[item.OutputFunctionCallItem.CallID] = item.OutputFunctionCallItem.Name
		}
		if item.FunctionCallItem != nil {
			callNames[item.FunctionCallItem.CallID] = item.FunctionCallItem.Name
		}
	}
	out := append([]components.InputsUnion1{}, fresh...)
	for i, item := range out {
		if item.FunctionCallOutputItem == nil {
			continue
		}
		outputItem := *item.FunctionCallOutputItem
		toolName := callNames[outputItem.CallID]
		if toolName == "" {
			continue
		}
		tool := FindToolByName(tools, toolName)
		if tool == nil || !IsHITLTool(tool) {
			continue
		}
		value := functionOutputValue(outputItem.Output)
		updated, err := tool.HandleResponseReceived(ctx, value, ToolExecuteContext{ToolCall: ParsedToolCall{CallID: outputItem.CallID, Name: toolName}, Store: store})
		if err != nil {
			return nil, fmt.Errorf("handle response for HITL tool %s: %w", toolName, err)
		}
		encoded, err := encodeFunctionOutput(updated)
		if err != nil {
			return nil, err
		}
		outputItem.Output = encoded
		out[i] = components.CreateInputsUnion1FunctionCallOutputItem(outputItem)
	}
	return out, nil
}

func functionOutputValue(output components.FunctionCallOutputItemOutputUnion2) any {
	if output.Str != nil {
		var decoded any
		if err := json.Unmarshal([]byte(*output.Str), &decoded); err == nil {
			return decoded
		}
		return *output.Str
	}
	if output.ArrayOfFunctionCallOutputItemOutputUnion1 != nil {
		return output.ArrayOfFunctionCallOutputItemOutputUnion1
	}
	return nil
}

func encodeFunctionOutput(output any) (components.FunctionCallOutputItemOutputUnion2, error) {
	if s, ok := output.(string); ok {
		return components.CreateFunctionCallOutputItemOutputUnion2Str(s), nil
	}
	b, err := json.Marshal(output)
	if err != nil {
		return components.FunctionCallOutputItemOutputUnion2{}, fmt.Errorf("marshal function call output: %w", err)
	}
	return components.CreateFunctionCallOutputItemOutputUnion2Str(string(b)), nil
}
