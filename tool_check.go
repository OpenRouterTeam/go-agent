package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/OpenRouterTeam/go-sdk/optionalnullable"
)

// TaskToolName is the reserved name of the single, universal
// task-interaction tool. ONE static tool handles every running task —
// addressed by taskId — while the implementations stay tool-resident (each
// tool's check config): no per-tool context growth, tool-specific behavior
// preserved.
const TaskToolName = "task"

// TaskToolDescription is the wire description of the task tool.
const TaskToolDescription = "Interact with a long-running task started by another tool: check progress (status, recent logs, or the full transcript), steer it with a message, fetch its result, or cancel it. Task ids come from pending tool outputs."

// TaskToolAction is the task tool's action enum.
type TaskToolAction string

const (
	TaskToolActionCheck  TaskToolAction = "check"
	TaskToolActionSteer  TaskToolAction = "steer"
	TaskToolActionResult TaskToolAction = "result"
	TaskToolActionCancel TaskToolAction = "cancel"
)

// TaskToolView is the check view enum.
type TaskToolView string

const (
	TaskToolViewStatus     TaskToolView = "status"
	TaskToolViewLogs       TaskToolView = "logs"
	TaskToolViewTranscript TaskToolView = "transcript"
)

// TaskToolDefaultTail is the default logs-view tail; TaskToolMaxTail its cap.
const (
	TaskToolDefaultTail = 20
	TaskToolMaxTail     = 200
)

// TaskToolInput is the universal task tool's input (upstream
// TaskToolInputSchema). Optional fields are pointers/empty when absent.
type TaskToolInput struct {
	// TaskID is the task id from a pending tool output. Required.
	TaskID string `json:"taskId"`
	// Action defaults to check (see ActionOrDefault).
	Action TaskToolAction `json:"action,omitempty"`
	// View applies to action=check; defaults to status.
	View TaskToolView `json:"view,omitempty"`
	// Tail applies to view=logs: positive integer <= 200; default 20.
	Tail *int `json:"tail,omitempty"`
	// Message is the guidance for action=steer.
	Message *string `json:"message,omitempty"`
	// Reason is why, for action=cancel.
	Reason *string `json:"reason,omitempty"`
	// Params are extra parameters for the owning tool's custom check handler.
	Params map[string]any `json:"params,omitempty"`
}

// ActionOrDefault returns Action, defaulting to check.
func (in TaskToolInput) ActionOrDefault() TaskToolAction {
	if in.Action == "" {
		return TaskToolActionCheck
	}
	return in.Action
}

// ViewOrDefault returns View, defaulting to status.
func (in TaskToolInput) ViewOrDefault() TaskToolView {
	if in.View == "" {
		return TaskToolViewStatus
	}
	return in.View
}

// TailOrDefault returns Tail, defaulting to 20.
func (in TaskToolInput) TailOrDefault() int {
	if in.Tail == nil {
		return TaskToolDefaultTail
	}
	return *in.Tail
}

// ReasonOrEmpty returns Reason or "" when absent.
func (in TaskToolInput) ReasonOrEmpty() string {
	if in.Reason == nil {
		return ""
	}
	return *in.Reason
}

// ErrInvalidTaskToolInput is wrapped by every ParseTaskToolInput /
// ValidateTaskToolInput failure.
var ErrInvalidTaskToolInput = errors.New("invalid task tool input")

// ParseTaskToolInput decodes and validates raw task-tool arguments with the
// same rules as upstream's zod schema (unknown keys are stripped). Empty
// input is treated as {}.
func ParseTaskToolInput(raw json.RawMessage) (TaskToolInput, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return TaskToolInput{}, fmt.Errorf("%w: %v", ErrInvalidTaskToolInput, err)
	}
	if args == nil {
		return TaskToolInput{}, fmt.Errorf("%w: expected object", ErrInvalidTaskToolInput)
	}
	return ValidateTaskToolInput(args)
}

// ValidateTaskToolInput validates already-decoded task-tool arguments.
func ValidateTaskToolInput(args map[string]any) (TaskToolInput, error) {
	var in TaskToolInput
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	switch v := args["taskId"].(type) {
	case string:
		in.TaskID = v
	case nil:
		bad("taskId: required string")
	default:
		bad("taskId: expected string")
	}
	if v, present := args["action"]; present {
		s, ok := v.(string)
		switch TaskToolAction(s) {
		case TaskToolActionCheck, TaskToolActionSteer, TaskToolActionResult, TaskToolActionCancel:
			if ok {
				in.Action = TaskToolAction(s)
			}
		default:
			bad(`action: expected one of "check"|"steer"|"result"|"cancel"`)
		}
	}
	if v, present := args["view"]; present {
		s, ok := v.(string)
		switch TaskToolView(s) {
		case TaskToolViewStatus, TaskToolViewLogs, TaskToolViewTranscript:
			if ok {
				in.View = TaskToolView(s)
			}
		default:
			bad(`view: expected one of "status"|"logs"|"transcript"`)
		}
	}
	if v, present := args["tail"]; present {
		f, ok := v.(float64)
		switch {
		case !ok:
			bad("tail: expected number")
		case f != math.Trunc(f) || math.IsInf(f, 0):
			bad("tail: expected integer")
		case f <= 0:
			bad("tail: must be positive")
		case f > TaskToolMaxTail:
			bad("tail: must be <= %d", TaskToolMaxTail)
		default:
			n := int(f)
			in.Tail = &n
		}
	}
	for _, key := range []string{"message", "reason"} {
		v, present := args[key]
		if !present {
			continue
		}
		s, ok := v.(string)
		if !ok {
			bad("%s: expected string", key)
			continue
		}
		if key == "message" {
			in.Message = &s
		} else {
			in.Reason = &s
		}
	}
	if v, present := args["params"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			bad("params: expected object")
		} else {
			in.Params = m
		}
	}
	if len(problems) > 0 {
		return TaskToolInput{}, fmt.Errorf("%w: %s", ErrInvalidTaskToolInput, strings.Join(problems, "; "))
	}
	return in, nil
}

// TaskToolInputJSONSchema returns the task tool's parameters schema, exactly
// as upstream's z.toJSONSchema(TaskToolInputSchema, {target: 'draft-7'})
// emits it. A fresh copy is returned on every call.
func TaskToolInputJSONSchema() map[string]any {
	return map[string]any{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type":    "object",
		"properties": map[string]any{
			"taskId": map[string]any{
				"description": "Task id from a pending tool output.",
				"type":        "string",
			},
			"action": map[string]any{
				"description": "'check' (default): progress views. 'steer': send guidance to the running task. 'result': the final result if settled, else current status. 'cancel': stop the task.",
				"type":        "string",
				"enum":        []any{"check", "steer", "result", "cancel"},
			},
			"view": map[string]any{
				"description": "For action=check: 'status' (default) is a one-line state; 'logs' returns recent progress entries; 'transcript' returns full detail.",
				"type":        "string",
				"enum":        []any{"status", "logs", "transcript"},
			},
			"tail": map[string]any{
				"description":      "For view=logs: how many recent entries. Default 20.",
				"type":             "integer",
				"exclusiveMinimum": 0,
				"maximum":          200,
			},
			"message": map[string]any{
				"description": "For action=steer: the guidance to send.",
				"type":        "string",
			},
			"reason": map[string]any{
				"description": "For action=cancel: why.",
				"type":        "string",
			},
			"params": map[string]any{
				"description":          "Extra parameters for the tool's custom check handler, when it declares one.",
				"type":                 "object",
				"propertyNames":        map[string]any{"type": "string"},
				"additionalProperties": map[string]any{},
			},
		},
		"required":             []any{"taskId"},
		"additionalProperties": false,
	}
}

// BuildTaskToolAPIDefinition returns the wire definition for the universal
// task tool. Static — identical regardless of how many long-running tools
// are registered. strict is explicitly null, as upstream.
func BuildTaskToolAPIDefinition() components.ResponsesRequestToolUnion {
	return components.CreateResponsesRequestToolUnionFunction(components.ResponsesRequestToolFunction{
		Name:        TaskToolName,
		Description: optionalnullable.From(taskToolStringPtr(TaskToolDescription)),
		Parameters:  TaskToolInputJSONSchema(),
		Strict:      optionalnullable.From[bool](nil),
		Type:        components.ResponsesRequestTypeFunction,
	})
}

func taskToolStringPtr(v string) *string { return &v }

// ToolLifecycle is how a unified tool's execution relates to the tool round.
type ToolLifecycle string

const (
	// ToolLifecycleSync (default): run is awaited in the round.
	ToolLifecycleSync ToolLifecycle = "sync"
	// ToolLifecycleBackground: the loop does not wait past the grace window.
	ToolLifecycleBackground ToolLifecycle = "background"
	// ToolLifecycleDeferred: run may park the call on a durable external
	// task; the run pauses (awaiting_async_tools).
	ToolLifecycleDeferred ToolLifecycle = "deferred"
)

// asyncLifecycleTool is implemented by tools that declare a lifecycle.
type asyncLifecycleTool interface {
	ToolLifecycle() ToolLifecycle
}

// IsLongRunningTool reports whether the tool can outlive its round: it
// declares a non-sync lifecycle.
func IsLongRunningTool(t Tool) bool {
	lt, ok := t.(asyncLifecycleTool)
	if !ok || lt == nil {
		return false
	}
	lc := lt.ToolLifecycle()
	return lc != "" && lc != ToolLifecycleSync
}

// HasTaskToolNameCollision reports whether a user (function) tool already
// claims the reserved task-tool name. Shared by registration
// (NeedsTaskTool) and the engine's interception guard so a collision
// disables BOTH.
func HasTaskToolNameCollision(tools []Tool) bool {
	for _, t := range tools {
		if t == nil || t.ToolType() == ToolTypeServer {
			continue
		}
		if t.ToolName() == TaskToolName {
			return true
		}
	}
	return false
}

// taskToolWarn is the diagnostics sink for NeedsTaskTool (tests override).
var taskToolWarn = func(msg string) { log.Print(msg) }

// NeedsTaskTool reports whether the tool list warrants registering the task
// tool: at least one long-running tool, and no user tool already claiming
// the name (warns when a collision disables it).
func NeedsTaskTool(tools []Tool) bool {
	anyLongRunning := false
	for _, t := range tools {
		if t != nil && IsLongRunningTool(t) {
			anyLongRunning = true
			break
		}
	}
	if HasTaskToolNameCollision(tools) {
		if anyLongRunning {
			taskToolWarn(fmt.Sprintf(`[AsyncTools] a user tool is named %q — the built-in task tool is disabled; models cannot check on long-running tasks.`, TaskToolName))
		}
		return false
	}
	return anyLongRunning
}

// ToolCheckExecuteFunc is a custom check handler: receives the (validated)
// params and a TurnContext populated with the check-call fields; its return
// value is the tool output the model sees.
type ToolCheckExecuteFunc func(ctx context.Context, params map[string]any, turn TurnContext) (any, error)

// ToolCheckConfig is the check-in configuration for a long-running tool.
// The upstream `true` form is &ToolCheckConfig{Enabled: true} (or
// DefaultToolCheck()): explicit opt-in to the SDK default handling.
//
// SECURITY: params are MODEL INPUT. Without a Schema the handler receives
// the raw record — declare one whenever Execute forwards params into
// steering/cancel or any other side effect.
type ToolCheckConfig struct {
	// Enabled marks the `true` form (defaults only).
	Enabled bool
	// Schema validates the model-supplied params on check calls.
	Schema map[string]any
	// Execute replaces the SDK default for action=check calls.
	Execute ToolCheckExecuteFunc
}

// DefaultToolCheck is the upstream `check: true` form.
func DefaultToolCheck() *ToolCheckConfig { return &ToolCheckConfig{Enabled: true} }

// ResolveCheckConfig resolves a tool's check config to (schema, execute);
// both are nil for an absent config or the `true` form.
func ResolveCheckConfig(check *ToolCheckConfig) (schema map[string]any, execute ToolCheckExecuteFunc) {
	if check == nil {
		return nil, nil
	}
	return check.Schema, check.Execute
}

// DefaultCheckOptions configures DefaultCheckResult.
type DefaultCheckOptions struct {
	// MaxTranscriptChars is the character budget for logs/transcript views;
	// <= 0 uses DefaultMaxTranscriptChars.
	MaxTranscriptChars int
}

// DefaultCheckResult is the SDK default check handler: status / logs /
// transcript views over task (upstream reads turnContext.task; pass
// TurnContext's task handle here). A nil task yields an unknown_task error
// payload.
func DefaultCheckResult(input TaskToolInput, task ToolTaskHandle, opts DefaultCheckOptions) map[string]any {
	if task == nil {
		return map[string]any{
			"error": "unknown_task",
			"hint":  "No task context available for this check call.",
		}
	}
	maxChars := opts.MaxTranscriptChars
	if maxChars <= 0 {
		maxChars = DefaultMaxTranscriptChars
	}
	statusView := task.StatusView()
	out := make(map[string]any, len(statusView)+2)
	for k, v := range statusView {
		out[k] = v
	}

	switch input.ViewOrDefault() {
	case TaskToolViewLogs:
		// Same character budget as the transcript view; newest entries win —
		// drop from the OLDEST end when over budget.
		entries := task.TailLogs(input.TailOrDefault())
		budget := maxChars
		firstKept := len(entries)
		for i := len(entries) - 1; i >= 0; i-- {
			size := taskCheckDataSize(entries[i].Data)
			if size > budget {
				break
			}
			budget -= size
			firstKept = i
		}
		kept := append([]TaskLogEntry{}, entries[firstKept:]...)
		// Never answer with NOTHING when progress exists: return the newest
		// entry truncated to the budget.
		if len(kept) == 0 && len(entries) > 0 {
			newest := entries[len(entries)-1]
			body := []rune(toolTaskRenderData(newest.Data))
			limit := maxChars - 12
			if limit < 0 {
				limit = 0
			}
			if limit < len(body) {
				body = body[:limit]
			}
			newest.Data = string(body) + "…[truncated]"
			kept = []TaskLogEntry{newest}
		}
		out["logs"] = kept
		if len(kept) < len(entries) {
			out["note"] = fmt.Sprintf("Truncated to the %d most recent entries (character budget); use view: 'transcript' or a smaller tail for more.", len(kept))
		}
		return out
	case TaskToolViewTranscript:
		out["transcript"] = task.Transcript(maxChars)
		return out
	default:
		return out
	}
}

// taskCheckDataSize is the character size of a log entry's data (string
// length, else JSON length; 0 when unserializable).
func taskCheckDataSize(data any) int {
	if s, ok := data.(string); ok {
		return len([]rune(s))
	}
	if s, ok := toolTaskJSON(data); ok {
		return len([]rune(s))
	}
	return 0
}

// PersistedTaskCheckResult answers a task-tool call against a PERSISTED task
// (deferred / cross-process, after a restart — no live registry entry). Only
// status-grade data survives: identity, timing, lastLog.
func PersistedTaskCheckResult(input TaskToolInput, pending PendingAsyncTool) map[string]any {
	return persistedTaskCheckResultAt(input, pending, time.Now().UnixMilli())
}

func persistedTaskCheckResultAt(input TaskToolInput, pending PendingAsyncTool, now int64) map[string]any {
	base := map[string]any{
		"taskId":    pending.TaskID,
		"toolName":  pending.Name,
		"mode":      pending.Mode,
		"status":    pending.Status,
		"startedAt": pending.StartedAt,
		"elapsedMs": now - pending.StartedAt,
	}
	if pending.LastLog != nil {
		base["lastLog"] = pending.LastLog.Text
	}
	if pending.PollAfterMs != nil {
		base["pollAfterMs"] = *pending.PollAfterMs
	}
	if pending.ExpiresAt != nil {
		base["expiresAt"] = *pending.ExpiresAt
	}
	if pending.Orphaned {
		base["orphaned"] = true
		base["note"] = "This task was detached; its result will not be delivered."
	}
	// View-specific explanations must not displace the orphaned warning.
	withNote := func(viewNote string) string {
		if existing, ok := base["note"].(string); ok {
			return existing + " " + viewNote
		}
		return viewNote
	}
	switch input.ViewOrDefault() {
	case TaskToolViewLogs:
		logs := []map[string]any{}
		if pending.LastLog != nil {
			logs = append(logs, map[string]any{"at": pending.LastLog.At, "data": pending.LastLog.Text})
		}
		base["note"] = withNote("Full logs are not retained across processes.")
		base["logs"] = logs
	case TaskToolViewTranscript:
		note := "No transcript available — the task ran in a previous process."
		if pending.Mode == ToolTaskModeDefer {
			note = "No transcript available — this task is owned by an external system."
		}
		base["note"] = withNote(note)
		base["transcript"] = ""
	}
	return base
}

// TaskToolResultIfSettled answers action=result for a live task that already
// settled in-process; nil when the task is unknown or still working (the
// caller falls back to the status view).
func TaskToolResultIfSettled(input TaskToolInput, liveTask *ToolTask) map[string]any {
	if liveTask == nil {
		return nil
	}
	status := liveTask.Status()
	if status == ToolTaskStatusCompleted {
		return map[string]any{"taskId": input.TaskID, "status": string(ToolTaskStatusCompleted), "result": liveTask.Result()}
	}
	if status != ToolTaskStatusWorking {
		out := map[string]any{"taskId": input.TaskID, "status": string(status)}
		if msg, ok := liveTask.ErrorMessage(); ok {
			out["error"] = msg
		}
		return out
	}
	return nil
}
