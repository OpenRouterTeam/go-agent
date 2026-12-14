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

// maxPendingIDsInError bounds the call ids listed in a paused-run error.
const maxPendingIDsInError = 10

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

func (a sessionUsageAggregate) snapshot() SessionUsageTotals {
	totals := SessionUsageTotals{
		ModelCallUsage: ModelCallUsage{
			InputTokens:     a.inputTokens,
			OutputTokens:    a.outputTokens,
			TotalTokens:     a.totalTokens,
			CachedTokens:    a.cachedTokens,
			ReasoningTokens: a.reasoningTokens,
		},
		ModelCalls: a.modelCalls,
	}
	if a.hasCost {
		cost := a.cost
		totals.Cost = &cost
	}
	return totals
}

type ModelResult struct {
	ctx      context.Context
	cancel   context.CancelFunc
	client   ResponseSender
	input    CallModelInput
	tools    []Tool
	req      components.ResponsesRequest
	store    *ToolContextStore
	once     sync.Once
	done     chan struct{}
	mu       sync.RWMutex
	resp     components.OpenResponsesResult
	hasFinal bool
	state    ConversationState
	// steps are the executed tool rounds (upstream allToolExecutionRounds),
	// the input to StopWhen conditions.
	steps     []StepResult
	toolCalls []ParsedToolCall
	err       error
	pausedErr error

	textStream      *ReusableStream[string]
	reasoningStream *ReusableStream[string]
	toolStream      *ToolEventBroadcaster
	toolCallStream  *ReusableStream[ParsedToolCall]
	fullStream      *ReusableStream[ResponseStreamEvent]
	newMessages     *ReusableStream[components.InputsUnion1]

	hooksManager        *HooksManager
	sessionID           string
	sessionStartEmitted bool
	sessionEndEmitted   bool
	usageMu             sync.Mutex
	sessionUsage        sessionUsageAggregate
	turnIndex           int

	approved []string
	rejected []string
	// fresh is the caller-supplied input for this call (not yet persisted).
	fresh                   []components.InputsUnion1
	hasFreshInput           bool
	pendingFresh            []components.InputsUnion1
	resumingFromClientTools bool
	resumingFromAsyncTools  bool
	isResumeContinuation    bool
	stayedPaused            bool

	// approval gate bookkeeping
	prepared   map[string]preparedCall
	hookDenied map[string]string
	gates      map[string]bool

	doom        doomLoopRuntime
	steerMu     sync.Mutex
	steer       []string
	toolChoice  toolChoicePolicy
	asyncMu     sync.Mutex
	registry    *AsyncToolRegistry
	roundGate   *Semaphore
	background  *Semaphore
	perToolMu   sync.Mutex
	perToolGate map[string]*Semaphore
	// inflightCancels tracks round-synchronous per-call cancel funcs so
	// Cancel / run failure can abort cooperative tool bodies.
	inflightMu      sync.Mutex
	inflightCancels map[string]context.CancelCauseFunc
}

func newModelResult(ctx context.Context, client ResponseSender, input CallModelInput, req components.ResponsesRequest, state ConversationState) *ModelResult {
	ctx2, cancel := context.WithCancel(ctx)
	replay := ReusableStreamOptions{Replay: input.StreamReplay}
	m := &ModelResult{
		ctx: ctx2, cancel: cancel, client: client, input: input, tools: input.Tools, req: req, state: state,
		store:           NewToolContextStore(input.Context),
		done:            make(chan struct{}),
		textStream:      NewReusableStreamWithOptions[string](replay),
		reasoningStream: NewReusableStreamWithOptions[string](replay),
		toolStream:      NewToolEventBroadcasterWithOptions(ToolEventBroadcasterOptions{Replay: input.StreamReplay}),
		toolCallStream:  NewReusableStreamWithOptions[ParsedToolCall](replay),
		fullStream:      NewReusableStreamWithOptions[ResponseStreamEvent](replay),
		newMessages:     NewReusableStreamWithOptions[components.InputsUnion1](replay),
		hooksManager:    ResolveHooks(input.Hooks),
		prepared:        map[string]preparedCall{},
		hookDenied:      map[string]string{},
		gates:           map[string]bool{},
		perToolGate:     map[string]*Semaphore{},
	}
	if input.ToolConcurrency != nil && input.ToolConcurrency.Round > 0 {
		m.roundGate = NewSemaphore(input.ToolConcurrency.Round)
	}
	backgroundLimit := DefaultBackgroundToolConcurrency
	if input.ToolConcurrency != nil && input.ToolConcurrency.Background > 0 {
		backgroundLimit = input.ToolConcurrency.Background
	}
	m.background = NewSemaphore(backgroundLimit)
	m.doom.init(input.DoomLoop)
	return m
}

func NewModelResultFromResponse(resp components.OpenResponsesResult) *ModelResult {
	mr := newModelResult(context.Background(), nil, CallModelInput{}, components.ResponsesRequest{}, CreateInitialState())
	mr.resp = resp
	mr.hasFinal = true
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

// dedupeIDs removes duplicate call ids, keeping first-occurrence order.
func dedupeIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// filterActiveTools applies CallModelInput.ActiveTools: server tools are
// always kept; nil means no filtering.
func filterActiveTools(tools []Tool, active []string) []Tool {
	if active == nil {
		return tools
	}
	return FilterToolsByActive(tools, active)
}

func CallModel(ctx context.Context, client ResponseSender, input CallModelInput) (*ModelResult, error) {
	if client == nil {
		return nil, errors.New("client is required")
	}
	if err := AssertUniqueClientToolNames(input.Tools); err != nil {
		return nil, err
	}
	approved := dedupeIDs(input.ApproveToolCalls)
	rejected := dedupeIDs(input.RejectToolCalls)
	if len(approved) > 0 || len(rejected) > 0 {
		if input.State == nil && input.StateAccessor == nil {
			return nil, errors.New("ApproveToolCalls and RejectToolCalls require state. Provide State or a StateAccessor to persist approval decisions")
		}
		rejectedSet := map[string]bool{}
		for _, id := range rejected {
			rejectedSet[id] = true
		}
		var conflicts []string
		for _, id := range approved {
			if rejectedSet[id] {
				conflicts = append(conflicts, id)
			}
		}
		if len(conflicts) > 0 {
			return nil, fmt.Errorf("tool call IDs cannot be both approved and rejected: %s. Pass each pending call ID in exactly one of ApproveToolCalls or RejectToolCalls", strings.Join(conflicts, ", "))
		}
	}
	resolved, err := ResolveAsyncFunctions(ctx, input, TurnContext{})
	if err != nil {
		return nil, err
	}
	input = resolved
	input.ApproveToolCalls = approved
	input.RejectToolCalls = rejected
	input.Tools = filterActiveTools(input.Tools, input.ActiveTools)
	if len(input.Tools) == 0 {
		input.Tools = nil
	}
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
	var fresh []components.InputsUnion1
	hasFresh := false
	if input.Input != nil {
		fresh, err = inputItemsOnly(input.Input)
		if err != nil {
			return nil, err
		}
		hasFresh = len(fresh) > 0
	}
	req := input.Request
	if input.Model != "" {
		req.Model = openrouter.Pointer(input.Model)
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
	req.Tools = nil
	for _, t := range input.Tools {
		req.Tools = append(req.Tools, t.ToAPITool())
	}
	if len(req.Tools) > 0 && taskToolEnabled(input) && NeedsTaskTool(input.Tools) {
		req.Tools = append(req.Tools, BuildTaskToolAPIDefinition())
	}
	m := newModelResult(ctx, client, input, req, state)
	m.approved = approved
	m.rejected = rejected
	m.fresh = fresh
	m.hasFreshInput = hasFresh
	return m, nil
}

func taskToolEnabled(input CallModelInput) bool {
	return input.AsyncTools == nil || input.AsyncTools.Checkins == nil || *input.AsyncTools.Checkins
}

func userMessage(text string) components.InputsUnion1 {
	msg := components.EasyInputMessage{Role: components.CreateEasyInputMessageRoleUnionEasyInputMessageRoleUser(components.EasyInputMessageRoleUserUser), Content: optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(text)))}
	return components.CreateInputsUnion1EasyInputMessage(msg)
}

func inputItemsOnly(input any) ([]components.InputsUnion1, error) {
	switch v := input.(type) {
	case string:
		return []components.InputsUnion1{userMessage(v)}, nil
	case components.InputsUnion:
		if v.Str != nil {
			return []components.InputsUnion1{userMessage(*v.Str)}, nil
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

// wait starts the run and blocks until it finishes or ctx is done (the
// caller stops waiting; the run itself keeps going — use Cancel to stop it).
func (m *ModelResult) wait(ctx context.Context) error {
	m.start()
	if ctx == nil {
		<-m.done
		return nil
	}
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ModelResult) start() { m.once.Do(func() { go m.run() }) }

// streamErr is the terminal error every stream consumer sees: the run's
// error, or the paused-run error when a resume left the conversation paused.
func (m *ModelResult) streamErr() error {
	if m.err != nil {
		return m.err
	}
	return m.pausedErr
}

func (m *ModelResult) run() {
	defer close(m.done)
	// Complete every stream with the *final* error (read at defer-execution
	// time via a closure, not captured at registration). This is what lets an
	// SDK stream/transport error propagate to every ModelResult consumer
	// (text/tool/full) instead of completing them with a stale nil error.
	defer func() {
		err := m.streamErr()
		m.textStream.Complete(err)
		m.reasoningStream.Complete(err)
		// Error(nil) is the broadcaster's no-error completion.
		m.toolStream.Error(err)
		m.toolCallStream.Complete(err)
		m.fullStream.Complete(err)
		m.newMessages.Complete(err)
	}()
	reason := SessionEndReasonComplete
	// Session teardown must run on every exit path — success, early return,
	// or error — so fire-and-forget hook work from a run that fails before
	// any tool ever executes (a "no-tools" path) is still drained. Never
	// masks m.err: finishHooksSession only logs its own failures.
	defer func() {
		if m.err != nil {
			reason = SessionEndReasonError
			// A failing (or aborted) run must not leave tool bodies or
			// background tasks running against a dead conversation.
			m.abortAllToolWork(m.err.Error())
		}
		m.finishHooksSession(reason)
	}()
	if m.client == nil {
		return
	}
	if err := m.execute(&reason); err != nil {
		m.err = err
	}
}

// execute is the tool-execution loop (upstream executeToolsIfNeeded).
func (m *ModelResult) execute(reason *SessionEndReason) error {
	m.sessionID = m.state.ID
	m.doom.restore(m, m.state, len(m.approved) > 0 || len(m.rejected) > 0)
	m.toolChoice.activeConsumedKey = m.state.ConsumedForcedToolChoiceKey

	resumable := isAwaitingResume(m.state)
	var currentResp components.OpenResponsesResult
	if resumable && (len(m.approved) > 0 || len(m.rejected) > 0) {
		// An approval/HITL resume-with-decisions bypasses SessionStart and
		// UserPromptSubmit: it is a continuation of the same logical
		// session. PreToolUse/PostToolUse/PostModelCall still fire.
		if m.hooksManager != nil {
			m.hooksManager.SetSessionID(m.state.ID)
		}
		m.isResumeContinuation = true
		resp, sent, err := m.processApprovalDecisions()
		if err != nil {
			return err
		}
		if isAwaitingResume(m.state) {
			if !m.hasFinal {
				m.pausedErr = m.buildPausedError()
			}
			return nil
		}
		if m.doom.stop != nil {
			*reason = SessionEndReasonDoomLoop
			m.toolChoice.reset()
			return m.saveState()
		}
		if !sent {
			// Every decision resolved but nothing needs sending.
			return nil
		}
		currentResp = resp
	} else {
		if resumable && m.staysPausedWithoutDecisions() {
			m.stayedPaused = true
			m.pausedErr = m.buildPausedError()
			return nil
		}
		if m.state.InterruptedBy != nil {
			m.state.InterruptedBy = nil
			m.state.Status = ConversationStatusInProgress
		}
		m.resumingFromClientTools = m.state.Status == ConversationStatusAwaitingClientTools
		m.resumingFromAsyncTools = m.state.Status == ConversationStatusAwaitingAsyncTools
		if !m.resumingFromClientTools && !m.resumingFromAsyncTools {
			m.state.Status = ConversationStatusInProgress
			if err := m.saveState(); err != nil {
				return err
			}
		}
		m.emitSessionStartOnce()
		fresh := m.fresh
		if m.hooksManager != nil && len(fresh) > 0 {
			mutated, err := m.maybeRunUserPromptSubmit(fresh)
			if err != nil {
				return err
			}
			fresh = mutated
		}
		hooked, err := applyOnResponseReceivedHooks(m.ctx, m.tools, m.state.Messages, fresh, m.store)
		if err != nil {
			return err
		}
		m.pendingFresh = hooked
		items := append([]components.InputsUnion1{}, m.state.Messages...)
		items = append(items, hooked...)
		if len(items) > 0 {
			m.req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(items))
		}
		m.req = m.toolChoice.applyResolved(m.req)
		resp, err := m.sendTurn(m.req, ModelCallTurnTypeInitial, 0)
		if err != nil {
			return err
		}
		currentResp = resp
	}

	if err := m.saveResponseToState(currentResp); err != nil {
		return err
	}
	m.checkDoomLoopForResponse(currentResp)

	if len(m.tools) == 0 || !ResponseHasToolCalls(currentResp) {
		if m.doom.stop != nil {
			*reason = SessionEndReasonDoomLoop
		}
		m.setFinal(currentResp)
		return m.markStateComplete()
	}

	calls := ExtractToolCallsFromResponse(currentResp)
	skipAuto := false
	if b, ok := m.input.AllowFinalResponse.(bool); ok && !b {
		stop, err := m.shouldStopExecution()
		if err != nil {
			return err
		}
		skipAuto = stop
	}
	paused, err := m.handleApprovalCheck(calls, 0, currentResp, skipAuto)
	if err != nil || paused {
		return err
	}
	if !m.hasExecutableToolCalls(calls) {
		return m.persistClientToolsPause(currentResp, calls)
	}

	round := 0
	stoppedByStopWhen := false
	forceResumeCount := 0
	for {
		if m.ctx.Err() != nil {
			return context.Cause(m.ctx)
		}
		interrupted, err := m.checkForInterruption(currentResp)
		if err != nil {
			return err
		}
		if interrupted {
			*reason = SessionEndReasonUser
			return nil
		}
		if m.doom.stop != nil {
			if err := m.sealDoomLoopStop(currentResp, nil); err != nil {
				return err
			}
			*reason = SessionEndReasonDoomLoop
			break
		}
		stop, err := m.shouldStopExecution()
		if err != nil {
			return err
		}
		if stop {
			resume, err := m.runStopHook(forceResumeCount)
			if err != nil {
				return err
			}
			if resume {
				forceResumeCount++
				continue
			}
			*reason = SessionEndReasonMaxTurns
			stoppedByStopWhen = true
			break
		}
		roundCalls := ExtractToolCallsFromResponse(currentResp)
		if len(roundCalls) == 0 {
			break
		}
		paused, err := m.handleApprovalCheck(roundCalls, round+1, currentResp, false)
		if err != nil || paused {
			return err
		}
		if !m.hasExecutableToolCalls(roundCalls) {
			return m.persistClientToolsPause(currentResp, roundCalls)
		}
		turnNumber := round + 1
		turnCtx := BuildTurnContext(nil, turnNumber, &m.req)
		if m.input.BeforeTurn != nil {
			if err := m.input.BeforeTurn(m.ctx, turnCtx); err != nil {
				return err
			}
		}
		if err := m.resolveAsyncFunctionsForTurn(turnCtx); err != nil {
			return err
		}
		out, err := m.executeToolRound(roundCalls, turnCtx)
		if err != nil {
			return err
		}
		if len(out.outputs) > 0 {
			forceResumeCount = 0
		}
		m.recordRound(roundCalls, currentResp, out)
		if err := m.saveToolResultsToState(out.outputs); err != nil {
			return err
		}
		if len(out.pausedCalls) > 0 {
			return m.persistHitlPause(currentResp, out.pausedCalls)
		}
		if len(out.deferred) > 0 {
			return m.persistAsyncToolPause(currentResp, out.deferred)
		}
		resolved := resolvedCallIDs(out.outputs)
		var unresolved []ParsedToolCall
		for _, c := range roundCalls {
			if !resolved[callKey(c)] {
				unresolved = append(unresolved, c)
			}
		}
		if len(unresolved) > 0 {
			return m.persistClientToolsPause(currentResp, unresolved)
		}
		if m.doom.stop != nil {
			if err := m.sealDoomLoopStop(currentResp, resolved); err != nil {
				return err
			}
			*reason = SessionEndReasonDoomLoop
			break
		}
		if err := m.flushSteer(); err != nil {
			return err
		}
		if _, err := m.flushAsyncToolDeliveries(); err != nil {
			return err
		}
		if err := m.applyNextTurnParams(out.executed); err != nil {
			return err
		}
		next, err := m.makeFollowupRequest(currentResp, out.outputs, turnNumber)
		if err != nil {
			return err
		}
		currentResp = next
		forceResumeCount = 0
		if m.input.AfterTurn != nil {
			step := StepResult{Text: ExtractTextFromResponse(next), ToolCalls: ExtractToolCallsFromResponse(next), Response: next, Usage: usagePtr(next), FinishReason: string(next.Status)}
			if err := m.input.AfterTurn(m.ctx, turnCtx, step); err != nil {
				return err
			}
		}
		if err := m.saveResponseToState(currentResp); err != nil {
			return err
		}
		m.checkDoomLoopForResponse(currentResp)
		round++
	}

	if stoppedByStopWhen && allowFinalResponseEnabled(m.input.AllowFinalResponse) {
		pending := ExtractToolCallsFromResponse(currentResp)
		if len(pending) > 0 && m.hasExecutableToolCalls(pending) {
			turnNumber := round + 1
			// Gate these calls exactly like a normal round: this path executes
			// real tools, so it needs the same approval check (upstream #94).
			paused, err := m.handleApprovalCheck(pending, turnNumber, currentResp, false)
			if err != nil || paused {
				return err
			}
			turnCtx := BuildTurnContext(nil, turnNumber, &m.req)
			if m.input.BeforeTurn != nil {
				if err := m.input.BeforeTurn(m.ctx, turnCtx); err != nil {
					return err
				}
			}
			if err := m.resolveAsyncFunctionsForTurn(turnCtx); err != nil {
				return err
			}
			out, err := m.executeToolRound(pending, turnCtx)
			if err != nil {
				return err
			}
			m.recordRound(pending, currentResp, out)
			if err := m.saveToolResultsToState(out.outputs); err != nil {
				return err
			}
			if len(out.pausedCalls) > 0 {
				return m.persistHitlPause(currentResp, out.pausedCalls)
			}
			if len(out.deferred) > 0 {
				return m.persistAsyncToolPause(currentResp, out.deferred)
			}
			resolved := resolvedCallIDs(out.outputs)
			if m.doom.stop != nil {
				if err := m.sealDoomLoopStop(currentResp, resolved); err != nil {
					return err
				}
				*reason = SessionEndReasonDoomLoop
			} else {
				if err := m.applyNextTurnParams(out.executed); err != nil {
					return err
				}
				// Pair unexecuted (manual) calls with stub outputs in the
				// request only; stubs are not persisted to state.
				requestOutputs := append([]components.InputsUnion1{}, out.outputs...)
				for _, c := range pending {
					if !resolved[callKey(c)] {
						requestOutputs = append(requestOutputs, functionCallOutput(callKey(c), "Tool execution skipped: step limit reached."))
					}
				}
				final, err := m.makeFinalResponseRequest(currentResp, requestOutputs, turnNumber)
				if err != nil {
					return err
				}
				currentResp = final
				if m.input.AfterTurn != nil {
					step := StepResult{Text: ExtractTextFromResponse(final), Response: final, Usage: usagePtr(final), FinishReason: string(final.Status)}
					if err := m.input.AfterTurn(m.ctx, turnCtx, step); err != nil {
						return err
					}
				}
				if err := m.saveResponseToState(currentResp); err != nil {
					return err
				}
			}
		}
	}

	next, err := m.handleRunEndAsyncTasks(currentResp)
	if err != nil {
		return err
	}
	currentResp = next

	// Mini-class models intermittently return an empty final turn after a
	// successful tool round (the tool call itself was the answer). Retry
	// once so a completed run doesn't surface an empty answer when the model
	// simply needs a nudge. StrictFinalResponse opts out of the retry. Unlike
	// upstream this never turns into a hard error: go-sdk's
	// OpenResponsesResult carries a separate `OutputText` convenience field
	// alongside `Output` items, so an empty `Output` array is not on its own a
	// reliable "invalid response" signal the way it is upstream.
	if len(m.steps) > 0 && !m.input.StrictFinalResponse && isEmptyFinalResponse(currentResp) {
		retry, err := m.retryCurrentRequest(len(m.steps) + 1)
		if err != nil {
			return err
		}
		currentResp = retry
		if err := m.saveResponseToState(currentResp); err != nil {
			return err
		}
	}
	m.setFinal(currentResp)
	return m.markStateComplete()
}

// checkForInterruption polls the StateAccessor for an external interruption
// flag (InterruptedBy) at the top of each loop iteration. When set, the run
// saves status interrupted with the partial response and stops.
func (m *ModelResult) checkForInterruption(resp components.OpenResponsesResult) (bool, error) {
	if m.input.StateAccessor == nil {
		return false, nil
	}
	fresh, err := m.input.StateAccessor.Load(m.ctx)
	if err != nil {
		return false, err
	}
	if fresh == nil || fresh.InterruptedBy == nil {
		return false, nil
	}
	m.toolChoice.reset()
	m.state.Status = ConversationStatusInterrupted
	m.state.PartialResponse = &PartialResponse{Response: resp, Text: ExtractTextFromResponse(resp), ToolCalls: ExtractToolCallsFromResponse(resp)}
	if err := m.saveState(); err != nil {
		return false, err
	}
	m.setFinal(resp)
	return true, nil
}

func resolvedCallIDs(outputs []components.InputsUnion1) map[string]bool {
	out := map[string]bool{}
	for _, item := range outputs {
		if item.FunctionCallOutputItem != nil {
			out[item.FunctionCallOutputItem.CallID] = true
		}
	}
	return out
}

func (m *ModelResult) setFinal(resp components.OpenResponsesResult) {
	m.mu.Lock()
	m.resp = resp
	m.hasFinal = true
	m.mu.Unlock()
}

// recordRound appends an executed round to the StopWhen step history.
func (m *ModelResult) recordRound(calls []ParsedToolCall, resp components.OpenResponsesResult, out roundResult) {
	step := StepResult{Text: ExtractTextFromResponse(resp), ToolCalls: calls, Response: resp, Usage: usagePtr(resp), FinishReason: string(resp.Status), ClientToolResults: out.results}
	for _, item := range resp.Output {
		if item.OutputMessageItem != nil || item.OutputReasoningItem != nil || item.OutputFunctionCallItem != nil {
			continue
		}
		step.ServerToolResults = append(step.ServerToolResults, item)
	}
	m.mu.Lock()
	m.steps = append(m.steps, step)
	m.mu.Unlock()
}

func (m *ModelResult) shouldStopExecution() (bool, error) {
	m.mu.RLock()
	steps := append([]StepResult{}, m.steps...)
	m.mu.RUnlock()
	if m.input.MaxTurns > 0 && len(steps) >= m.input.MaxTurns {
		return true, nil
	}
	if len(m.input.StopWhen) == 0 {
		if m.input.MaxTurns <= 0 && len(steps) >= DefaultMaxTurns {
			return true, nil
		}
		return false, nil
	}
	return IsStopConditionMet(m.ctx, m.input.StopWhen, steps)
}

// isEmptyFinalResponse reports whether resp carries no assistant-visible
// content at all: no Output items and no text via ExtractTextFromResponse
// (which also checks the SDK's OutputText convenience field).
func isEmptyFinalResponse(resp components.OpenResponsesResult) bool {
	return len(resp.Output) == 0 && ExtractTextFromResponse(resp) == ""
}

func isAwaitingResume(state ConversationState) bool {
	return state.Status == ConversationStatusAwaitingApproval || state.Status == ConversationStatusAwaitingHITL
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
	if call.CallID != "" {
		return call.CallID
	}
	return call.ID
}

// consumeCreateResponse reads a Responses API result to its terminal event.
// response.completed and response.incomplete both yield the response (an
// incomplete one carries status "incomplete" so its tool calls are never
// executed); response.failed is an error.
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
	var terminal *components.OpenResponsesResult
	var failure error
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
		if data.StreamEventsResponseCompleted != nil {
			resp := data.StreamEventsResponseCompleted.Response
			terminal = &resp
			break
		}
		if data.StreamEventsResponseIncomplete != nil {
			resp := data.StreamEventsResponseIncomplete.Response
			terminal = &resp
			break
		}
		if data.StreamEventsResponseFailed != nil {
			b, _ := json.Marshal(data.StreamEventsResponseFailed.Response.Error)
			failure = fmt.Errorf("Response failed: %s", string(b))
			break
		}
	}
	if failure != nil {
		return components.OpenResponsesResult{}, events, failure
	}
	if terminal != nil {
		return *terminal, events, nil
	}
	if err := stream.Err(); err != nil {
		return components.OpenResponsesResult{}, events, err
	}
	return components.OpenResponsesResult{}, events, errors.New("stream ended without completion event")
}

// sendTurn dispatches one model request and materializes its response,
// streaming deltas to the text/reasoning/full streams and emitting
// PostModelCall. turnNumber is the hook-facing turn number.
func (m *ModelResult) sendTurn(req components.ResponsesRequest, turnType ModelCallTurnType, turnNumber int) (components.OpenResponsesResult, error) {
	// Fail fast with the cancellation cause before any network dispatch.
	if m.ctx.Err() != nil {
		return components.OpenResponsesResult{}, context.Cause(m.ctx)
	}
	turn := m.turnIndex
	m.turnIndex++
	dispatchCtx := m.ctx
	if m.input.RequestTimeout > 0 {
		var cancel context.CancelFunc
		dispatchCtx, cancel = context.WithTimeout(m.ctx, m.input.RequestTimeout)
		defer cancel()
	}
	m.toolChoice.beginDispatch(req.ToolChoice)
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.start", Turn: turn})
	startedAt := time.Now()
	res, err := m.client.SendResponse(dispatchCtx, req, m.input.MetadataLevel, operations.WithSetHeaders(map[string]string{"x-openrouter-callmodel": "true"}))
	if err != nil {
		if m.ctx.Err() != nil {
			return components.OpenResponsesResult{}, context.Cause(m.ctx)
		}
		return components.OpenResponsesResult{}, err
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
		return components.OpenResponsesResult{}, err
	}
	m.toolChoice.commitDispatch(ResponseHasToolCalls(resp))
	m.emitPostModelCall(resp, startedAt, turnType, turnNumber)
	text := ExtractTextFromResponse(resp)
	if len(events) == 0 && text != "" {
		m.textStream.Push(text)
	}
	m.fullStream.Push(ResponseStreamEvent{Type: "response.completed", Turn: turn, Response: &resp})
	m.fullStream.Push(ResponseStreamEvent{Type: "turn.end", Turn: turn})
	calls := ExtractToolCallsFromResponse(resp)
	for _, call := range calls {
		m.toolCallStream.Push(call)
	}
	m.mu.Lock()
	m.resp = resp
	m.toolCalls = append(m.toolCalls, calls...)
	m.mu.Unlock()
	return resp, nil
}

// makeFollowupRequest sends the next turn with the accumulated conversation
// plus this round's tool outputs. A forced tool choice that already produced
// a tool call is relaxed to auto (upstream #100), and a pending doom-loop
// escalation applies one-turn overrides to this dispatch only.
func (m *ModelResult) makeFollowupRequest(resp components.OpenResponsesResult, outputs []components.InputsUnion1, turnNumber int) (components.OpenResponsesResult, error) {
	items, err := responseInputItemsWithError(resp)
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	base := requestInputItems(m.req.Input)
	base = append(base, items...)
	base = append(base, outputs...)
	m.req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
	m.req = m.toolChoice.apply(m.req)
	dispatch := m.applyDoomLoopEscalation(m.req)
	return m.sendTurn(dispatch, ModelCallTurnTypeToolRound, turnNumber)
}

// accumulateResponseIntoInput appends resp's output items to the
// accumulated request input (used by the end-of-run drain).
func (m *ModelResult) accumulateResponseIntoInput(resp components.OpenResponsesResult) error {
	items, err := responseInputItemsWithError(resp)
	if err != nil {
		return err
	}
	base := requestInputItems(m.req.Input)
	base = append(base, items...)
	m.req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
	return nil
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

func (m *ModelResult) makeFinalResponseRequest(resp components.OpenResponsesResult, outputs []components.InputsUnion1, turnNumber int) (components.OpenResponsesResult, error) {
	items, err := responseInputItemsWithError(resp)
	if err != nil {
		return components.OpenResponsesResult{}, err
	}
	base := requestInputItems(m.req.Input)
	base = append(base, items...)
	base = append(base, outputs...)
	if directive := finalResponseDirective(m.input.AllowFinalResponse); directive != "" {
		base = append(base, userMessage(directive))
	}
	finalReq := m.req
	// Forbid tool calls without dropping `tools` — removing it would
	// invalidate the prompt-cache prefix (upstream #68).
	if len(finalReq.Tools) > 0 {
		finalReq.ToolChoice = noneToolChoice()
	}
	finalReq.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
	m.req = finalReq
	return m.sendTurn(finalReq, ModelCallTurnTypeFinal, turnNumber)
}

// retryCurrentRequest re-sends the accumulated request once with
// tool_choice none (when tools are present) so the retry coerces a text turn.
func (m *ModelResult) retryCurrentRequest(turnNumber int) (components.OpenResponsesResult, error) {
	retryReq := m.req
	if len(retryReq.Tools) > 0 {
		retryReq.ToolChoice = noneToolChoice()
	}
	return m.sendTurn(retryReq, ModelCallTurnTypeRetry, turnNumber)
}

func (m *ModelResult) resolveAsyncFunctionsForTurn(turn TurnContext) error {
	if !HasAsyncFunctions(m.input) {
		return nil
	}
	resolved, err := ResolveAsyncFunctions(m.ctx, m.input, turn)
	if err != nil {
		return err
	}
	if resolved.Model != "" {
		m.req.Model = openrouter.Pointer(resolved.Model)
	}
	if resolved.AdditionalInstructions != "" {
		m.req.Instructions = optionalnullable.From(openrouter.String(resolved.AdditionalInstructions))
	}
	return nil
}

// applyNextTurnParams runs NextTurnParams for the calls whose tool body ran
// and returned without error, with the input each ran on (upstream #153).
func (m *ModelResult) applyNextTurnParams(executed []ParsedToolCall) error {
	if len(m.tools) == 0 || len(executed) == 0 {
		return nil
	}
	params, err := ExecuteNextTurnParamsFunctions(m.ctx, executed, m.tools, m.req)
	if err != nil {
		return err
	}
	if len(params) == 0 {
		return nil
	}
	next := ApplyNextTurnParamsToRequest(m.req, params)
	if _, ok := params["toolChoice"]; ok {
		// A tool-computed toolChoice becomes the new caller-level policy, not
		// a one-turn override.
		next = m.toolChoice.applyResolved(next)
	}
	m.req = next
	return nil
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
// shared across concurrent runs never leaks one run's id into another's.
func (m *ModelResult) hookEmitOptions(toolName string) EmitOptions {
	return EmitOptions{ToolName: toolName, SessionID: m.sessionID}
}

// emitSessionStartOnce emits SessionStart exactly once per run.
func (m *ModelResult) emitSessionStartOnce() {
	if m.hooksManager == nil || m.sessionStartEmitted {
		return
	}
	m.sessionStartEmitted = true
	m.hooksManager.SetSessionID(m.state.ID)
	hasApproval := m.input.Approval != nil
	for _, t := range m.tools {
		if rt := runtimeOf(t); rt != nil && (rt.approvalIsFunc() || rt.requireApprovalFlag()) {
			hasApproval = true
		}
	}
	payload := SessionStartPayload{Config: map[string]any{
		"hasTools":    len(m.tools) > 0,
		"hasApproval": hasApproval,
		"hasState":    m.input.StateAccessor != nil,
	}}
	if _, err := m.hooksManager.EmitSessionStart(payload, m.hookEmitOptions("")); err != nil {
		log.Printf("[SessionStart] hook error: %v", err)
	}
}

// emitSessionEndOnce emits SessionEnd exactly once, and only when a matching
// SessionStart actually fired.
func (m *ModelResult) emitSessionEndOnce(reason SessionEndReason) {
	if m.hooksManager == nil || !m.sessionStartEmitted || m.sessionEndEmitted {
		return
	}
	m.sessionEndEmitted = true
	payload := SessionEndPayload{Reason: reason}
	m.usageMu.Lock()
	agg := m.sessionUsage
	m.usageMu.Unlock()
	if agg.modelCalls > 0 {
		totals := agg.snapshot()
		payload.TotalUsage = &totals
	}
	if _, err := m.hooksManager.EmitSessionEnd(payload, m.hookEmitOptions("")); err != nil {
		log.Printf("[SessionEnd] hook error: %v", err)
	}
}

// finishHooksSession emits SessionEnd (if not already emitted) and drains
// pending hook work on every exit path.
func (m *ModelResult) finishHooksSession(reason SessionEndReason) {
	if m.hooksManager == nil {
		return
	}
	m.emitSessionEndOnce(reason)
	m.hooksManager.Drain()
}

// emitPostModelCall folds a materialized response's usage into the run's
// aggregate (independently of hooks, so Usage works without hooks; upstream
// #97) and emits PostModelCall.
func (m *ModelResult) emitPostModelCall(resp components.OpenResponsesResult, startedAt time.Time, turnType ModelCallTurnType, turnNumber int) {
	usage := extractModelCallUsage(resp)
	m.usageMu.Lock()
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
	m.usageMu.Unlock()
	if m.hooksManager == nil {
		return
	}
	payload := PostModelCallPayload{
		SessionID:  m.sessionID,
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

// maxForceResumeOverrides caps consecutive Stop-hook forceResume overrides so
// a misbehaving handler cannot spin the loop forever.
const maxForceResumeOverrides = 3

// runStopHook emits the Stop hook when a stop condition halts the loop and
// decides whether the loop should resume. AppendPrompt values are injected
// as a user message independently of ForceResume; ForceResume is honored if
// any handler returns it, capped at maxForceResumeOverrides consecutive
// overrides without progress.
func (m *ModelResult) runStopHook(forceResumeCount int) (bool, error) {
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
		if err := m.injectAppendPromptMessage(strings.Join(appendPrompts, "\n")); err != nil {
			return false, err
		}
	}
	if !shouldForceResume {
		return false, nil
	}
	if forceResumeCount >= maxForceResumeOverrides {
		log.Printf("[Stop hook] forceResume honored %d times without new progress; stopping to prevent an infinite loop.", maxForceResumeOverrides)
		return false, nil
	}
	return true, nil
}

// injectAppendPromptMessage appends prompt as a user message to both the
// conversation state and the in-flight request's accumulated input.
func (m *ModelResult) injectAppendPromptMessage(prompt string) error {
	item := userMessage(prompt)
	m.state = AppendToMessages(m.state, item)
	base := requestInputItems(m.req.Input)
	base = append(base, item)
	m.req.Input = openrouter.Pointer(components.CreateInputsUnionArrayOfInputsUnion1(base))
	return m.saveState()
}

// maybeRunUserPromptSubmit runs the UserPromptSubmit hook against the latest
// user-role message in the caller's fresh input — plain string content or a
// structured content array (`input_text` / `text` blocks, joined by newlines;
// upstream #179). A mutation is applied back into the same shape; a
// rejection aborts the run before any model call. Input with no user message
// is skipped.
func (m *ModelResult) maybeRunUserPromptSubmit(items []components.InputsUnion1) ([]components.InputsUnion1, error) {
	idx, prompt, ok := latestUserPrompt(items)
	if !ok {
		return items, nil
	}
	emit, err := m.hooksManager.EmitUserPromptSubmit(UserPromptSubmitPayload{Prompt: prompt}, m.hookEmitOptions(""))
	if err != nil {
		return nil, fmt.Errorf("UserPromptSubmit hook: %w", err)
	}
	if emit.Blocked {
		reason := emit.BlockReason
		if reason == "" {
			reason = "Prompt rejected by hook"
		}
		return nil, errors.New(reason)
	}
	if !emit.Mutated {
		return items, nil
	}
	out := append([]components.InputsUnion1{}, items...)
	updated, err := applyMutatedPrompt(out[idx], emit.FinalPayload.Prompt)
	if err != nil {
		return nil, err
	}
	out[idx] = updated
	return out, nil
}

// latestUserPrompt finds the last user-role message whose content is a
// string or a content array, returning its index and extracted text.
func latestUserPrompt(items []components.InputsUnion1) (int, string, bool) {
	for i := len(items) - 1; i >= 0; i-- {
		raw, ok := userMessageJSON(items[i])
		if !ok {
			continue
		}
		switch content := raw["content"].(type) {
		case string:
			return i, content, true
		case []any:
			var texts []string
			for _, part := range content {
				if text, ok := userTextPart(part); ok {
					texts = append(texts, text)
				}
			}
			return i, strings.Join(texts, "\n"), true
		}
	}
	return -1, "", false
}

func userTextPart(part any) (string, bool) {
	p, ok := part.(map[string]any)
	if !ok {
		return "", false
	}
	if p["type"] != "input_text" && p["type"] != "text" {
		return "", false
	}
	text, ok := p["text"].(string)
	return text, ok
}

func userMessageJSON(item components.InputsUnion1) (map[string]any, bool) {
	if item.EasyInputMessage == nil && item.InputMessageItem == nil {
		return nil, false
	}
	b, err := json.Marshal(item)
	if err != nil {
		return nil, false
	}
	var raw map[string]any
	if json.Unmarshal(b, &raw) != nil || raw["role"] != "user" {
		return nil, false
	}
	return raw, true
}

// applyMutatedPrompt writes mutated back into a user message: string content
// is replaced; for a content array the first text block is replaced, later
// text blocks dropped, and non-text blocks preserved (an input_text block is
// appended when none existed).
func applyMutatedPrompt(item components.InputsUnion1, mutated string) (components.InputsUnion1, error) {
	if item.EasyInputMessage != nil {
		if content, ok := item.EasyInputMessage.Content.GetOrZero(); ok && content.Str != nil {
			msg := *item.EasyInputMessage
			msg.Content = optionalnullable.From(openrouter.Pointer(components.CreateEasyInputMessageContentUnion2Str(mutated)))
			return components.CreateInputsUnion1EasyInputMessage(msg), nil
		}
	}
	raw, ok := userMessageJSON(item)
	if !ok {
		return item, nil
	}
	parts, _ := raw["content"].([]any)
	var updated []any
	replaced := false
	for _, part := range parts {
		if _, isText := userTextPart(part); isText {
			if !replaced {
				p := copyAnyMap(part.(map[string]any))
				p["text"] = mutated
				updated = append(updated, p)
				replaced = true
			}
			continue
		}
		updated = append(updated, part)
	}
	if !replaced {
		updated = append(updated, map[string]any{"type": "input_text", "text": mutated})
	}
	raw["content"] = updated
	b, err := json.Marshal(raw)
	if err != nil {
		return item, fmt.Errorf("apply mutated prompt: %w", err)
	}
	var out components.InputsUnion1
	if err := safeUnmarshalInputItem(b, &out); err != nil {
		return item, fmt.Errorf("apply mutated prompt: %w", err)
	}
	return out, nil
}

// safeUnmarshalInputItem decodes an input item, converting a decoder panic
// in the generated SDK into an error.
func safeUnmarshalInputItem(b []byte, out *components.InputsUnion1) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("decode input item: %v", r)
		}
	}()
	return json.Unmarshal(b, out)
}

// saveResponseToState appends a response's output (plus any pending fresh
// caller input, atomically) to the conversation state and persists it.
func (m *ModelResult) saveResponseToState(resp components.OpenResponsesResult) error {
	items, err := responseInputItemsWithError(resp)
	if err != nil {
		return err
	}
	if len(m.pendingFresh) > 0 {
		m.state = AppendToMessages(m.state, m.pendingFresh...)
		m.pendingFresh = nil
	}
	m.state = AppendToMessages(m.state, items...)
	if resp.ID != "" {
		id := resp.ID
		m.state.PreviousResponseID = &id
	}
	for _, item := range items {
		m.newMessages.Push(item)
	}
	if m.resumingFromClientTools {
		m.state.PendingToolCalls = nil
		m.resumingFromClientTools = false
		m.state.Status = ConversationStatusInProgress
	}
	if m.resumingFromAsyncTools {
		m.resumingFromAsyncTools = false
		m.state.Status = ConversationStatusInProgress
	}
	return m.saveState()
}

func (m *ModelResult) saveToolResultsToState(outputs []components.InputsUnion1) error {
	if len(outputs) == 0 {
		return nil
	}
	m.state = AppendToMessages(m.state, outputs...)
	return m.saveState()
}

// markStateComplete marks the conversation complete. A later turn is a new
// logical run and may force its first tool call again.
func (m *ModelResult) markStateComplete() error {
	m.toolChoice.reset()
	m.state.Status = ConversationStatusComplete
	return m.saveState()
}

// saveState folds engine-owned bookkeeping (doom-loop detector state, async
// task last logs, the consumed forced-tool-choice key) into the state and
// persists it through the StateAccessor when one is configured.
func (m *ModelResult) saveState() error {
	m.state.ConsumedForcedToolChoiceKey = m.toolChoice.activeConsumedKey
	m.doom.persist(m)
	m.syncAsyncLastLogs()
	m.state.UpdatedAt = time.Now().UnixMilli()
	if m.input.StateAccessor == nil {
		return nil
	}
	return m.input.StateAccessor.Save(m.ctx, m.state)
}

func (m *ModelResult) persistHitlPause(resp components.OpenResponsesResult, paused []ParsedToolCall) error {
	m.setFinal(resp)
	m.state.PendingToolCalls = paused
	m.state.Status = ConversationStatusAwaitingHITL
	return m.saveState()
}

// persistClientToolsPause stops the loop on unresolved manual (client
// executed) or unknown tool calls, surfacing them as awaiting_client_tools.
func (m *ModelResult) persistClientToolsPause(resp components.OpenResponsesResult, unresolved []ParsedToolCall) error {
	m.setFinal(resp)
	if len(unresolved) == 0 {
		return nil
	}
	m.state.PendingToolCalls = unresolved
	m.state.Status = ConversationStatusAwaitingClientTools
	return m.saveState()
}

func (m *ModelResult) Text(ctx context.Context) (string, error) {
	if err := m.wait(ctx); err != nil {
		return "", err
	}
	if m.err != nil {
		return ExtractTextFromResponse(m.resp), m.err
	}
	if !m.hasFinal && m.pausedErr != nil {
		return "", m.pausedErr
	}
	return ExtractTextFromResponse(m.resp), nil
}

func (m *ModelResult) Response(ctx context.Context, opts ...GetResponseOptions) (components.OpenResponsesResult, error) {
	if err := m.wait(ctx); err != nil {
		return components.OpenResponsesResult{}, err
	}
	if m.err != nil {
		return m.resp, m.err
	}
	if !m.hasFinal && m.pausedErr != nil {
		return components.OpenResponsesResult{}, m.pausedErr
	}
	return m.resp, nil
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
	return m.toolStream.Subscribe()
}
func (m *ModelResult) ToolCallsStream(ctx context.Context) (<-chan ParsedToolCall, func() error) {
	m.start()
	return m.toolCallStream.Subscribe(32)
}
func (m *ModelResult) ToolCalls(ctx context.Context) ([]ParsedToolCall, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	if m.err == nil && !m.hasFinal && m.pausedErr != nil {
		return nil, m.pausedErr
	}
	return append([]ParsedToolCall{}, m.toolCalls...), m.err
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
	if err := m.wait(ctx); err != nil {
		ch := make(chan components.OutputItems)
		close(ch)
		return ch, func() error { return err }
	}
	ch := make(chan components.OutputItems, len(m.resp.Output))
	for _, item := range m.resp.Output {
		ch <- item
	}
	close(ch)
	return ch, func() error { return m.streamErr() }
}
func (m *ModelResult) ContextUpdates(ctx context.Context) (<-chan map[string]map[string]any, func() error) {
	ch := make(chan map[string]map[string]any, 1)
	if m.store != nil {
		ch <- m.store.Snapshot()
	}
	close(ch)
	return ch, func() error { return nil }
}

// RequiresApproval reports whether the conversation is paused waiting on the
// caller: approval, HITL resume, client-executed manual tools, or external
// async task resolution — or has pending tool calls regardless of status.
// Branch on State().Status for the pause kind.
func (m *ModelResult) RequiresApproval(ctx context.Context) (bool, error) {
	if err := m.wait(ctx); err != nil {
		return false, err
	}
	switch m.state.Status {
	case ConversationStatusAwaitingApproval, ConversationStatusAwaitingHITL, ConversationStatusAwaitingClientTools, ConversationStatusAwaitingAsyncTools:
		return true, m.err
	}
	return len(m.state.PendingToolCalls) > 0, m.err
}
func (m *ModelResult) PendingToolCalls(ctx context.Context) ([]ParsedToolCall, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	return append([]ParsedToolCall{}, m.state.PendingToolCalls...), m.err
}
func (m *ModelResult) State(ctx context.Context) (ConversationState, error) {
	if err := m.wait(ctx); err != nil {
		return ConversationState{}, err
	}
	return m.state, m.err
}

// Usage returns aggregate token/cost usage across every model call this run
// made — the initial request, each tool-round follow-up, the empty-final
// retry, the AllowFinalResponse final turn, drain turns, and approval-resume
// requests (upstream getUsage, #97). It waits for the run to finish and
// never fails: a failed or paused run reports the totals accrued so far.
// Cost is present only when the server reported it for at least one call.
func (m *ModelResult) Usage(ctx context.Context) SessionUsageTotals {
	_ = m.wait(ctx)
	m.usageMu.Lock()
	defer m.usageMu.Unlock()
	return m.sessionUsage.snapshot()
}

// DoomLoopVerdict returns the doom-loop verdict that stopped the run, or nil.
func (m *ModelResult) DoomLoopVerdict(ctx context.Context) (*DoomLoopVerdict, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	if m.doom.stop == nil {
		return nil, m.err
	}
	v := *m.doom.stop
	return &v, m.err
}

// Cancel stops the run: the in-flight request/stream, in-flight tool work,
// and background tasks are all cancelled.
func (m *ModelResult) Cancel() {
	m.abortAllToolWork("Cancelled via ModelResult.Cancel()")
	if m.cancel != nil {
		m.cancel()
	}
}

// buildPausedError describes a pause that left no response to return.
func (m *ModelResult) buildPausedError() error {
	status := m.state.Status
	if status != ConversationStatusAwaitingApproval && status != ConversationStatusAwaitingHITL {
		return nil
	}
	var ids []string
	for _, c := range m.state.PendingToolCalls {
		ids = append(ids, callKey(c))
	}
	shown := ids
	hidden := 0
	if len(ids) > maxPendingIDsInError {
		shown = ids[:maxPendingIDsInError]
		hidden = len(ids) - maxPendingIDsInError
	}
	idList := strings.Join(shown, ", ")
	if hidden > 0 {
		idList = fmt.Sprintf("%s, ... (%d more)", idList, hidden)
	}
	what := "awaiting approval"
	howToResume := "Resume with ApproveToolCalls and/or RejectToolCalls for the pending calls."
	if status == ConversationStatusAwaitingHITL {
		what = "awaiting HITL input"
		howToResume = "Resume by passing a function_call_output for a pending call ID in Input, or with ApproveToolCalls / RejectToolCalls (approving re-runs OnToolCalled)."
	}
	msg := fmt.Sprintf("Conversation is %s (status '%s'); no response is available. Pending tool call IDs: %s. %s Use RequiresApproval() or PendingToolCalls() to inspect a paused conversation.", what, status, idList, howToResume)
	if m.hasFreshInput && m.stayedPaused {
		msg += " The input supplied with this call was not sent to the model and was not saved to state."
	}
	return errors.New(msg)
}

// staysPausedWithoutDecisions reports whether a state loaded as
// awaiting_approval / awaiting_hitl stays paused when no decisions were
// supplied (upstream #131): an approval gate is only released by a decision;
// a HITL pause also resumes when the input carries a function_call_output
// for a pending call. No pending calls means nothing to wait for.
func (m *ModelResult) staysPausedWithoutDecisions() bool {
	pending := map[string]bool{}
	for _, c := range m.state.PendingToolCalls {
		pending[c.CallID] = true
		pending[c.ID] = true
	}
	delete(pending, "")
	if len(pending) == 0 {
		return false
	}
	if m.state.Status != ConversationStatusAwaitingHITL {
		return true
	}
	for _, item := range m.fresh {
		if item.FunctionCallOutputItem != nil && pending[item.FunctionCallOutputItem.CallID] {
			return false
		}
	}
	return true
}

// FindToolByName returns the client tool named name (server tools have no
// client-side name and are skipped), or nil.
func FindToolByName(tools []Tool, name string) Tool {
	for _, t := range tools {
		if t == nil || IsServerTool(t) {
			continue
		}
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
		return []components.InputsUnion1{userMessage(*input.Str)}
	}
	return nil
}

func (m *ModelResult) String() string {
	m.ensure()
	return fmt.Sprintf("ModelResult{text=%q, calls=%d}", ExtractTextFromResponse(m.resp), len(m.toolCalls))
}

func functionCallOutput(callID string, output string) components.InputsUnion1 {
	item := components.FunctionCallOutputItem{CallID: callID, ID: optionalnullable.From(openrouter.String("output_" + callID)), Output: components.CreateFunctionCallOutputItemOutputUnion2Str(output), Type: components.FunctionCallOutputItemTypeFunctionCallOutputFunctionCallOutput}
	return components.CreateInputsUnion1FunctionCallOutputItem(item)
}

func errorOutput(callID string, message string) components.InputsUnion1 {
	b, _ := json.Marshal(map[string]any{"error": message})
	return functionCallOutput(callID, string(b))
}

func applyOnResponseReceivedHooks(ctx context.Context, tools []Tool, history []components.InputsUnion1, fresh []components.InputsUnion1, store *ToolContextStore) ([]components.InputsUnion1, error) {
	if len(fresh) == 0 || len(tools) == 0 {
		return fresh, nil
	}
	callNames := map[string]string{}
	for _, item := range append(append([]components.InputsUnion1{}, history...), fresh...) {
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
		updated, err := tool.HandleResponseReceived(ctx, value, ToolExecuteContext{ToolCall: ParsedToolCall{CallID: outputItem.CallID, Name: toolName}, Store: store, CallID: outputItem.CallID})
		if err != nil {
			return nil, fmt.Errorf("handle response for HITL tool %s: %w", toolName, err)
		}
		// Serialize the schema-validated value, so fields the output schema
		// strips are not forwarded to the model (upstream #180).
		validated, err := parseAgainstOutputSchema(updated, tool.OutputSchema())
		if err != nil {
			return nil, fmt.Errorf("handle response for HITL tool %s: %w", toolName, err)
		}
		encoded, err := encodeFunctionOutput(validated)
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
