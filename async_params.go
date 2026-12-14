package agent

import (
	"context"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type DynamicValue[T any] func(context.Context, TurnContext) (T, error)

type CallModelInput struct {
	Model              string
	ModelFunc          DynamicValue[string]
	Input              any
	Tools              []Tool
	StopWhen           []StopCondition
	AllowFinalResponse any
	// StrictFinalResponse: when true, skips the one-shot retry that would
	// otherwise fire when a completed run's final response has no output
	// after at least one tool round. Default false: that empty final is
	// retried once via a `toolChoice: none` resend. Either way an empty
	// final response is never a hard error here — unlike upstream's
	// `validateFinalResponse`, an empty `Output` items array is not on its
	// own a reliable invalidity signal against go-sdk's response shape,
	// which also carries a separate `OutputText` convenience field. See
	// upstreamer-changelog.md's compatibility note.
	StrictFinalResponse    bool
	State                  *ConversationState
	StateAccessor          StateAccessor
	Context                ContextInput
	Approval               ToolApprovalCheck
	ApproveToolCalls       []string
	RejectToolCalls        []string
	Request                components.ResponsesRequest
	MetadataLevel          *components.MetadataLevel
	MaxTurns               int
	BeforeTurn             func(context.Context, TurnContext) error
	AfterTurn              func(context.Context, TurnContext, StepResult) error
	AdditionalInstructions string
	InstructionsFunc       DynamicValue[string]
	// Hooks accepts either a *HooksManager or an InlineHookConfig. See
	// ResolveHooks. nil means no hooks.
	Hooks any
	// ActiveTools, when non-nil, narrows Tools to the named client tools
	// (server tools are always kept) before they are sent or registered for
	// execution — a filtered-out tool is neither visible to the model nor
	// executable. An empty non-nil slice disables every client tool. See
	// CreateToolSet (upstream #31).
	ActiveTools []string
	// DoomLoop enables doom-loop detection: nil/false = off, true = defaults,
	// DoomLoopConfig / *DoomLoopConfig = configured (upstream #73).
	DoomLoop any
	// StreamReplay selects how much history the result's fan-out streams
	// retain for late consumers (default StreamReplayFull) (upstream #109).
	StreamReplay StreamReplay
	// ToolTimeout is the run-level default per-execution tool deadline
	// (a tool's own Timeout wins). Zero means no deadline.
	ToolTimeout time.Duration
	// RequestTimeout bounds each model request the loop makes, with a fresh
	// budget per request (the Go analog of upstream composing the per-request
	// timeoutMs with the run signal). Zero means no per-request bound beyond
	// the caller's context.
	RequestTimeout time.Duration
	// ToolConcurrency bounds tool execution concurrency (round unbounded and
	// background pool 16 by default).
	ToolConcurrency *ToolConcurrency
	// AsyncTools configures background/deferred tool behavior.
	AsyncTools *AsyncToolsConfig
	// SharedContextSchema validates the shared context store entry written
	// through SetSharedContext / MergeSharedContext (upstream #161).
	SharedContextSchema map[string]any
}

// ToolConcurrency bounds simultaneous tool executions (upstream
// `toolConcurrency`). Round caps calls executing within one round (0 =
// unbounded); Background caps detached background bodies (0 = 16).
type ToolConcurrency struct {
	Round      int
	Background int
}

// AsyncRunEnd selects what happens to background tasks still in flight when
// a run finishes.
type AsyncRunEnd string

const (
	// AsyncRunEndDrain (default) waits for tasks (bounded by DrainTimeout),
	// injects their results, and gives the model up to MaxDrainTurns extra
	// tool_choice:none turns.
	AsyncRunEndDrain AsyncRunEnd = "drain"
	// AsyncRunEndDetach returns immediately; working tasks are marked
	// orphaned on persisted state and their results are dropped.
	AsyncRunEndDetach AsyncRunEnd = "detach"
	// AsyncRunEndCancel aborts in-flight tasks and finishes.
	AsyncRunEndCancel AsyncRunEnd = "cancel"
)

// AsyncToolsConfig configures async (background / deferred) tools (upstream
// `asyncTools`).
type AsyncToolsConfig struct {
	// Checkins: nil/true registers the universal task tool when a
	// long-running tool is present; false opts out.
	Checkins *bool
	// OnRunEnd defaults to AsyncRunEndDrain.
	OnRunEnd AsyncRunEnd
	// DrainTimeout bounds total drain waiting (default 30s).
	DrainTimeout time.Duration
	// MaxDrainTurns bounds extra drain turns (default 2).
	MaxDrainTurns int
	// MaxTranscriptChars bounds transcript check views (default 20000).
	MaxTranscriptChars int
}

type CallModelInputWithState = CallModelInput
type ResolvedCallModelInput = CallModelInput

func HasAsyncFunctions(input CallModelInput) bool {
	return input.ModelFunc != nil || input.InstructionsFunc != nil
}

func ResolveAsyncFunctions(ctx context.Context, input CallModelInput, turn TurnContext) (ResolvedCallModelInput, error) {
	if input.ModelFunc != nil {
		model, err := input.ModelFunc(ctx, turn)
		if err != nil {
			return input, err
		}
		input.Model = model
	}
	if input.InstructionsFunc != nil {
		instructions, err := input.InstructionsFunc(ctx, turn)
		if err != nil {
			return input, err
		}
		input.AdditionalInstructions = instructions
	}
	return input, nil
}
