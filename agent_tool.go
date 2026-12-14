package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	agentTextPreviewChars = 200
	agentArgsPreviewChars = 80
)

func agentPreview(value any, maxChars int) string {
	text, ok := value.(string)
	if !ok {
		b, err := json.Marshal(value)
		if err != nil {
			text = fmt.Sprint(value)
		} else {
			text = string(b)
		}
	}
	runes := []rune(text)
	if len(runes) > maxChars {
		return string(runes[:maxChars]) + "…"
	}
	return text
}

// AgentTranscriptSource is the live transcript over an agent tool's child
// conversation, rendered from the child's in-memory conversation state.
type AgentTranscriptSource struct {
	mu        sync.Mutex
	readState func() *ConversationState
	started   int
	ended     int
	activity  string
}

// NewAgentTranscriptSource builds a transcript source over readState.
func NewAgentTranscriptSource(readState func() *ConversationState) *AgentTranscriptSource {
	return &AgentTranscriptSource{readState: readState, activity: "starting"}
}

func (s *AgentTranscriptSource) noteTurnStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
	s.activity = fmt.Sprintf("turn %d in progress", s.started)
}

func (s *AgentTranscriptSource) noteTurnEnd(lastText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended++
	if lastText != "" {
		s.activity = "responded: " + agentPreview(lastText, 80)
	} else {
		s.activity = "thinking"
	}
}

func (s *AgentTranscriptSource) setActivity(a string) {
	s.mu.Lock()
	s.activity = a
	s.mu.Unlock()
}

// StatusExtras adds turnsCompleted / turnsStarted / currentActivity to the
// task status view.
func (s *AgentTranscriptSource) StatusExtras() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"turnsCompleted": s.ended, "turnsStarted": s.started, "currentActivity": s.activity}
}

// Render renders the child conversation, truncated to maxChars keeping the
// tail.
func (s *AgentTranscriptSource) Render(maxChars int) string {
	state := s.readState()
	if state == nil {
		return ""
	}
	var lines []string
	for _, item := range state.Messages {
		b, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var raw map[string]any
		if json.Unmarshal(b, &raw) != nil {
			continue
		}
		typ, _ := raw["type"].(string)
		role, _ := raw["role"].(string)
		switch {
		case role == "user":
			if content, ok := raw["content"].(string); ok {
				lines = append(lines, "user: "+agentPreview(content, agentTextPreviewChars))
			}
		case role == "assistant" && (typ == "message" || typ == ""):
			var text string
			switch c := raw["content"].(type) {
			case string:
				text = c
			case []any:
				var sb strings.Builder
				for _, part := range c {
					if p, ok := part.(map[string]any); ok {
						if t, ok := p["text"].(string); ok {
							sb.WriteString(t)
						}
					}
				}
				text = sb.String()
			}
			text = strings.TrimSpace(text)
			if text != "" {
				lines = append(lines, "assistant: "+agentPreview(text, agentTextPreviewChars))
			}
		case typ == "function_call":
			lines = append(lines, fmt.Sprintf("→ %v(%s)", raw["name"], agentPreview(raw["arguments"], agentArgsPreviewChars)))
		case typ == "function_call_output":
			lines = append(lines, "  ⇒ "+agentPreview(raw["output"], agentArgsPreviewChars))
		}
	}
	return TruncateTranscriptTail(strings.Join(lines, "\n"), maxChars)
}

// AgentToolConfig configures NewAgentTool (upstream `tool.agent()`): a
// long-running tool whose work is a child CallModel conversation.
type AgentToolConfig[In any] struct {
	Name        string
	Description string
	InputSchema map[string]any
	Strict      *bool
	// OutputSchema is required: the mapped child result is validated when
	// it settles.
	OutputSchema map[string]any
	// Agent builds the child run from this call's arguments. State,
	// StateAccessor, ApproveToolCalls and RejectToolCalls are supplied /
	// cleared by the engine; parent hooks are never inherited.
	Agent func(ctx context.Context, params In, ec ToolExecuteContext) (CallModelInput, error)
	// Result maps the finished child to this tool's output. Default:
	// map{"text": <child text>}.
	Result func(ctx context.Context, child *ModelResult) (any, error)
	// Grace holds the round before placeholdering (nil = 250ms).
	Grace           *time.Duration
	Timeout         time.Duration
	MaxConcurrency  int
	Ack             any
	Check           *ToolCheckConfig
	ContextSchema   map[string]any
	NextTurnParams  NextTurnParamsFunctions[In]
	RequireApproval bool
	Approval        ToolApprovalCheck
	LoopKey         *ToolLoopKey
}

var childPauseStatuses = map[ConversationStatus]bool{
	ConversationStatusAwaitingApproval:    true,
	ConversationStatusAwaitingHITL:        true,
	ConversationStatusAwaitingClientTools: true,
	ConversationStatusAwaitingAsyncTools:  true,
}

type agentChildAccessor struct {
	mu    sync.Mutex
	state *ConversationState
}

func (a *agentChildAccessor) Load(context.Context) (*ConversationState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return nil, nil
	}
	s := *a.state
	return &s, nil
}

func (a *agentChildAccessor) Save(_ context.Context, s ConversationState) error {
	a.mu.Lock()
	a.state = &s
	a.mu.Unlock()
	return nil
}

func (a *agentChildAccessor) read() *ConversationState {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return nil
	}
	s := *a.state
	return &s
}

// NewAgentTool creates a subagent tool: a background task whose work is a
// child CallModel run. The parent loop keeps going; each child turn becomes
// a task log entry; the child conversation is the check-in transcript;
// steering messages are injected into the child as user messages; and
// CancelTask / parent cancellation / Timeout cancel the child. Children run
// in memory and cannot pause (a paused child fails the task).
func NewAgentTool[In any](config AgentToolConfig[In]) (*TypedTool[In], error) {
	if config.Name == SharedContextKey {
		return nil, ErrReservedToolName
	}
	if config.Name == TaskToolName {
		return nil, ErrReservedTaskToolName
	}
	if config.OutputSchema == nil {
		return nil, fmt.Errorf("agent tool %q must declare an outputSchema. The child's mapped result is validated when it settles", config.Name)
	}
	if config.Agent == nil {
		return nil, fmt.Errorf("agent tool %q requires an Agent function", config.Name)
	}
	mapResult := config.Result
	if mapResult == nil {
		mapResult = func(ctx context.Context, child *ModelResult) (any, error) {
			text, err := child.Text(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"text": text}, nil
		}
	}
	name := config.Name
	run := func(ctx context.Context, params In, rc ToolRunContext) (any, error) {
		client := rc.Client()
		if client == nil {
			return nil, fmt.Errorf("agent tool %q: no client available on the run context. Agent tools must execute inside a CallModel run", name)
		}
		spec, err := config.Agent(ctx, params, rc.ToolExecuteContext)
		if err != nil {
			return nil, err
		}
		accessor := &agentChildAccessor{}
		transcript := NewAgentTranscriptSource(accessor.read)
		rc.SetTranscriptSource(transcript)
		userBefore, userAfter := spec.BeforeTurn, spec.AfterTurn
		spec.State = nil
		spec.StateAccessor = accessor
		spec.ApproveToolCalls = nil
		spec.RejectToolCalls = nil
		spec.BeforeTurn = func(c context.Context, turn TurnContext) error {
			transcript.noteTurnStart()
			if userBefore != nil {
				return userBefore(c, turn)
			}
			return nil
		}
		spec.AfterTurn = func(c context.Context, turn TurnContext, step StepResult) error {
			text := ExtractTextFromResponse(step.Response)
			transcript.noteTurnEnd(text)
			_ = rc.Log(map[string]any{"turn": turn.NumberOfTurns, "textPreview": agentPreview(strings.TrimSpace(text), agentTextPreviewChars)})
			if userAfter != nil {
				return userAfter(c, turn, step)
			}
			return nil
		}
		child, err := CallModel(ctx, client, spec)
		if err != nil {
			return nil, err
		}
		rc.OnMessage(func(message any) {
			if s, ok := message.(string); ok {
				child.QueueUserMessage(s)
				return
			}
			b, _ := json.Marshal(message)
			child.QueueUserMessage(string(b))
		})
		if _, err := child.Response(ctx); err != nil {
			if cause := context.Cause(ctx); cause != nil && errors.Is(err, context.Canceled) {
				return nil, cause
			}
			return nil, err
		}
		transcript.setActivity("finished")
		if st := accessor.read(); st != nil && childPauseStatuses[st.Status] {
			return nil, fmt.Errorf("agent tool %q: the child run paused with status '%s'. Agent children run in-memory and cannot pause — avoid HITL/manual/deferred/approval tools inside agents (use lifecycle: 'deferred' on the parent tool instead)", name, st.Status)
		}
		return mapResult(ctx, child)
	}
	return NewTool(ToolConfig[In]{
		Name:            config.Name,
		Description:     config.Description,
		InputSchema:     config.InputSchema,
		OutputSchema:    config.OutputSchema,
		Strict:          config.Strict,
		ContextSchema:   config.ContextSchema,
		NextTurnParams:  config.NextTurnParams,
		RequireApproval: config.RequireApproval,
		Approval:        config.Approval,
		LoopKey:         config.LoopKey,
		Timeout:         config.Timeout,
		MaxConcurrency:  config.MaxConcurrency,
		Ack:             config.Ack,
		Grace:           config.Grace,
		Check:           config.Check,
		Run:             run,
		Lifecycle:       ToolLifecycleBackground,
		agentKind:       true,
	})
}
