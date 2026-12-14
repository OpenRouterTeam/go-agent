package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"
)

// PendingAsyncTool is a pending (or settled) async tool task tracked on
// ConversationState.PendingAsyncTools. One entry per background / deferred
// call that produced a placeholder output.
type PendingAsyncTool struct {
	// CallID is the originating function_call's call id.
	CallID string `json:"callId"`
	// TaskID is the durable task id (deferred: caller-supplied;
	// background/agent: generated).
	TaskID string `json:"taskId"`
	// Name is the tool's name.
	Name string `json:"name"`
	// Mode is how the task escapes the round.
	Mode ToolTaskMode `json:"mode"`
	// Status is the current lifecycle status (MCP-Tasks vocabulary).
	Status ToolTaskStatus `json:"status"`
	// StartedAt is Unix ms when the task started.
	StartedAt int64 `json:"startedAt"`
	// ExpiresAt is Unix ms after which the task is considered expired.
	ExpiresAt *int64 `json:"expiresAt,omitempty"`
	// PollAfterMs is the poll-interval hint surfaced to the model and
	// external pollers.
	PollAfterMs *int64 `json:"pollAfterMs,omitempty"`
	// Orphaned is set on a background task left running when the run ended
	// under onRunEnd: detach — its result will never be delivered.
	Orphaned bool `json:"orphaned,omitempty"`
	// ToolFingerprint is the deterministic SHA-256 fingerprint of the owning
	// tool's name and schemas, so settling tools can be verified to carry the
	// same contract — even across processes.
	ToolFingerprint string `json:"toolFingerprint,omitempty"`
	// LastLog is the most recent log entry, truncated (~200 chars) — the one
	// piece of progress that survives a process restart.
	LastLog *PendingAsyncToolLastLog `json:"lastLog,omitempty"`
}

// PendingAsyncToolLastLog is the persisted lastLog summary.
type PendingAsyncToolLastLog struct {
	At   int64  `json:"at"`
	Text string `json:"text"`
}

// SettledToolTask is the outcome of a settled async tool task, harvested by
// the engine at turn boundaries (flushAsyncToolDeliveries) or during
// end-of-run drain.
type SettledToolTask struct {
	CallID string                `json:"callId"`
	TaskID string                `json:"taskId"`
	Name   string                `json:"name"`
	Status ToolTaskOutcomeStatus `json:"status"`
	// Result is present when Status is completed.
	Result any `json:"result,omitempty"`
	// Error is present otherwise.
	Error string `json:"error,omitempty"`
	// Input is the call's arguments, when tracked — feeds PostToolUse at
	// settle.
	Input map[string]any `json:"input,omitempty"`
	// DurationMs is wall-clock ms from task start to settlement.
	DurationMs int64 `json:"durationMs"`
}

// ToolTaskWorkResult is the settlement of a background task's in-flight work.
type ToolTaskWorkResult struct {
	Result any
	Err    error
}

// StartToolTaskWork runs fn in a goroutine under ctx and returns a buffered
// channel receiving exactly one result — the shape TrackBackground expects.
// A panic in fn is reported as an error result.
func StartToolTaskWork(ctx context.Context, fn func(context.Context) (any, error)) <-chan ToolTaskWorkResult {
	ch := make(chan ToolTaskWorkResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- ToolTaskWorkResult{Err: fmt.Errorf("tool task panicked: %v", r)}
			}
		}()
		result, err := fn(ctx)
		ch <- ToolTaskWorkResult{Result: result, Err: err}
	}()
	return ch
}

// TrackBackgroundOptions configures AsyncToolRegistry.TrackBackground.
type TrackBackgroundOptions struct {
	// Timeout bounds the task's TOTAL runtime, anchored at the task's
	// StartedAt. Zero means no timeout.
	Timeout time.Duration
}

// DeferredTaskEntry identifies a deferred task (work lives outside the
// process).
type DeferredTaskEntry struct {
	CallID          string
	TaskID          string
	Name            string
	ToolFingerprint string
	ExpiresAt       *int64
	PollAfterMs     *int64
}

// AsyncToolRegistry is the per-run registry of async tool tasks (background,
// deferred, agent).
//
// It owns the in-process half of async tool support:
//   - background/agent tasks: tracks the in-flight work + ToolTask (logs,
//     inbox, transcript source), queues settled outcomes for turn-boundary
//     harvesting, supports drain / cancel / abort-all at run end;
//   - deferred tasks: tracks identity only; the durable copy is mirrored to
//     ConversationState.PendingAsyncTools by the engine.
//
// The registry knows nothing about the tool loop or concurrency pools — the
// engine owns semaphores and decides when to harvest and how to deliver.
// Settlement is first-writer-wins: a task settles exactly once (cancel racing
// completion is safe), and settled tasks release their contexts. Safe for
// concurrent use. Lock order: registry before task.
type AsyncToolRegistry struct {
	mu           sync.Mutex
	tasks        map[string]*ToolTask // by callID
	order        []string             // callIDs in insertion order
	settledQueue []SettledToolTask
	taskCounter  int
	// settleCh is closed (and replaced) on every settlement — the broadcast
	// "any task settled" signal for Drain/WaitForSettle.
	settleCh chan struct{}
	now      func() time.Time
}

// NewAsyncToolRegistry returns an empty registry.
func NewAsyncToolRegistry() *AsyncToolRegistry {
	return &AsyncToolRegistry{
		tasks:    map[string]*ToolTask{},
		settleCh: make(chan struct{}),
		now:      time.Now,
	}
}

// GenerateTaskID generates a task id for background/agent tasks (deferred
// tasks bring their own): `task_<uuid-v4>`.
func (r *AsyncToolRegistry) GenerateTaskID() string {
	r.mu.Lock()
	r.taskCounter++
	counter := r.taskCounter
	r.mu.Unlock()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("task_%d_%d", r.now().UnixMilli(), counter)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("task_%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (r *AsyncToolRegistry) putLocked(task *ToolTask) {
	if _, exists := r.tasks[task.CallID()]; !exists {
		r.order = append(r.order, task.CallID())
	}
	r.tasks[task.CallID()] = task
	taskID := task.TaskID()
	task.setCancelHook(func(reason string) bool { return r.CancelTask(taskID, reason) })
}

// Register makes a task visible to steering / cancel / snapshots. Used for
// background tasks DURING their grace window — the work is in flight but not
// yet committed to async delivery. Untrack removes it again when the work
// settles in-window.
func (r *AsyncToolRegistry) Register(task *ToolTask) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.putLocked(task)
}

// Untrack removes a task registered via Register whose work settled inside
// the grace window, along with any settlement queued for it in the meantime
// (e.g. a CancelTask racing the in-window completion) — the call is yielding
// a synchronous output, so a later envelope would be a double delivery. The
// task's context is released.
func (r *AsyncToolRegistry) Untrack(callID string) {
	r.mu.Lock()
	task := r.tasks[callID]
	delete(r.tasks, callID)
	for i, id := range r.order {
		if id == callID {
			r.order = append(r.order[:i:i], r.order[i+1:]...)
			break
		}
	}
	kept := r.settledQueue[:0:0]
	for _, s := range r.settledQueue {
		if s.CallID != callID {
			kept = append(kept, s)
		}
	}
	r.settledQueue = kept
	r.mu.Unlock()
	if task != nil {
		task.setCancelHook(nil)
		task.releaseContext()
	}
}

// TrackBackground tracks an already-started background/agent task. work
// delivers the tool's in-flight result (output-validated); it should be
// buffered (see StartToolTaskWork) so an abandoned producer never blocks. A
// closed channel without a value settles as failed. When opts.Timeout is set
// the task is raced against it, so a body that ignores its context still
// settles as timed_out instead of hanging the drain. The deadline is anchored
// at task.StartedAt (a grace window may already have elapsed), so the
// timeout bounds the task's TOTAL runtime.
func (r *AsyncToolRegistry) TrackBackground(task *ToolTask, work <-chan ToolTaskWorkResult, opts TrackBackgroundOptions) {
	r.Register(task)

	var timerC <-chan time.Time
	var timer *time.Timer
	if opts.Timeout > 0 {
		elapsed := time.Duration(r.now().UnixMilli()-task.StartedAt()) * time.Millisecond
		remaining := opts.Timeout - elapsed
		if remaining < 0 {
			remaining = 0
		}
		timer = time.NewTimer(remaining)
		timerC = timer.C
	}
	go func() {
		if timer != nil {
			defer timer.Stop()
		}
		select {
		case res, ok := <-work:
			switch {
			case !ok:
				r.Settle(task.CallID(), ToolTaskOutcome{Status: ToolTaskOutcomeFailed, Error: "tool task work ended without a result"})
			case res.Err != nil:
				status := ToolTaskOutcomeFailed
				if task.Aborted() {
					status = ToolTaskOutcomeCancelled
				}
				r.Settle(task.CallID(), ToolTaskOutcome{Status: status, Error: res.Err.Error()})
			default:
				r.Settle(task.CallID(), ToolTaskOutcome{Status: ToolTaskOutcomeCompleted, Result: res.Result})
			}
		case <-timerC:
			timeoutErr := fmt.Errorf("Tool %q task timed out after %dms", task.ToolName(), opts.Timeout.Milliseconds())
			r.settleAndAbort(task.CallID(), ToolTaskOutcome{Status: ToolTaskOutcomeTimedOut, Error: timeoutErr.Error()}, timeoutErr)
		}
	}()
}

// TrackDeferred tracks a deferred task (identity only; work lives outside the
// process).
func (r *AsyncToolRegistry) TrackDeferred(entry DeferredTaskEntry) *ToolTask {
	task := NewToolTask(ToolTaskOptions{
		TaskID:          entry.TaskID,
		CallID:          entry.CallID,
		ToolName:        entry.Name,
		ToolFingerprint: entry.ToolFingerprint,
		Mode:            ToolTaskModeDefer,
		ExpiresAt:       entry.ExpiresAt,
		PollAfterMs:     entry.PollAfterMs,
		Now:             r.now,
	})
	r.Register(task)
	return task
}

// Settle settles a tracked task first-writer-wins and queues the outcome for
// harvesting. Returns true when this call settled the task.
func (r *AsyncToolRegistry) Settle(callID string, outcome ToolTaskOutcome) bool {
	return r.settleAndAbort(callID, outcome, nil)
}

// settleAndAbort aborts the task's context with abortCause (when non-nil)
// and settles it, atomically under the registry lock so a racing body
// settlement observes the task as already settled.
func (r *AsyncToolRegistry) settleAndAbort(callID string, outcome ToolTaskOutcome, abortCause error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	task := r.tasks[callID]
	if task == nil || task.Status() != ToolTaskStatusWorking {
		return false // first writer wins
	}
	if abortCause != nil {
		task.Abort(abortCause)
	}
	if !task.Settle(outcome) {
		return false
	}
	settledAt, _ := task.SettledAt()
	settled := SettledToolTask{
		CallID:     callID,
		TaskID:     task.TaskID(),
		Name:       task.ToolName(),
		Status:     outcome.Status,
		Input:      task.Input(),
		DurationMs: settledAt - task.StartedAt(),
	}
	if outcome.Status == ToolTaskOutcomeCompleted {
		settled.Result = outcome.Result
	} else {
		settled.Error = outcome.Error
	}
	r.settledQueue = append(r.settledQueue, settled)
	close(r.settleCh)
	r.settleCh = make(chan struct{})
	return true
}

// TakeSettled harvests (and clears) settled outcomes queued since the last
// call.
func (r *AsyncToolRegistry) TakeSettled() []SettledToolTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	settled := r.settledQueue
	r.settledQueue = nil
	if settled == nil {
		settled = []SettledToolTask{}
	}
	return settled
}

func (r *AsyncToolRegistry) hasInFlightLocked() bool {
	for _, task := range r.tasks {
		if task.Mode() != ToolTaskModeDefer && task.Status() == ToolTaskStatusWorking {
			return true
		}
	}
	return false
}

// HasInFlight reports whether any background/agent task is still working.
func (r *AsyncToolRegistry) HasInFlight() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hasInFlightLocked()
}

// HasUnharvestedSettled reports whether any settled outcome awaits
// harvesting.
func (r *AsyncToolRegistry) HasUnharvestedSettled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.settledQueue) > 0
}

// HasTasks reports whether any task (any mode) is tracked.
func (r *AsyncToolRegistry) HasTasks() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tasks) > 0
}

func (r *AsyncToolRegistry) getTaskLocked(taskID string) *ToolTask {
	for _, callID := range r.order {
		if task := r.tasks[callID]; task != nil && task.TaskID() == taskID {
			return task
		}
	}
	return nil
}

// GetTask finds the live task for a task id (nil when unknown).
func (r *AsyncToolRegistry) GetTask(taskID string) *ToolTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getTaskLocked(taskID)
}

// FindByCallID finds the live task for a call id (nil when unknown).
func (r *AsyncToolRegistry) FindByCallID(callID string) *ToolTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasks[callID]
}

func (r *AsyncToolRegistry) listLocked() []*ToolTask {
	out := make([]*ToolTask, 0, len(r.order))
	for _, callID := range r.order {
		if task := r.tasks[callID]; task != nil {
			out = append(out, task)
		}
	}
	return out
}

// ListTasks returns all live tasks in registration order.
func (r *AsyncToolRegistry) ListTasks() []*ToolTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listLocked()
}

// AppendLog appends a log entry to a task by call id (engine log sink).
// Unknown call ids are ignored.
func (r *AsyncToolRegistry) AppendLog(callID string, data any, kind TaskLogKind) {
	if task := r.FindByCallID(callID); task != nil {
		task.AppendLog(data, kind)
	}
}

func pendingFromTask(t *ToolTask) PendingAsyncTool {
	p := PendingAsyncTool{
		CallID:          t.CallID(),
		TaskID:          t.TaskID(),
		Name:            t.ToolName(),
		ToolFingerprint: t.ToolFingerprint(),
		Mode:            t.Mode(),
		Status:          t.Status(),
		StartedAt:       t.StartedAt(),
		ExpiresAt:       t.ExpiresAt(),
		PollAfterMs:     t.PollAfterMs(),
		Orphaned:        t.Orphaned(),
	}
	if last, ok := t.LastLog(); ok {
		p.LastLog = &PendingAsyncToolLastLog{At: last.At, Text: RenderPendingLastLog(last.Data)}
	}
	return p
}

// MarkWorkingAsOrphaned marks every still-working background/agent task as
// orphaned (detach mode) and returns their persisted entries.
func (r *AsyncToolRegistry) MarkWorkingAsOrphaned() []PendingAsyncTool {
	r.mu.Lock()
	defer r.mu.Unlock()
	orphaned := []PendingAsyncTool{}
	for _, task := range r.listLocked() {
		if task.Mode() != ToolTaskModeDefer && task.Status() == ToolTaskStatusWorking {
			task.SetOrphaned(true)
			p := pendingFromTask(task)
			// Upstream's orphan entries carry no expiresAt/pollAfterMs.
			p.ExpiresAt, p.PollAfterMs = nil, nil
			orphaned = append(orphaned, p)
		}
	}
	return orphaned
}

// Snapshot returns every tracked task as a persisted entry (GetAsyncTasks /
// persistence).
func (r *AsyncToolRegistry) Snapshot() []PendingAsyncTool {
	r.mu.Lock()
	defer r.mu.Unlock()
	tasks := r.listLocked()
	out := make([]PendingAsyncTool, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, pendingFromTask(t))
	}
	return out
}

// ErrDeferredTaskNotSteerable is returned (wrapped) by SendToTask for
// deferred tasks.
var ErrDeferredTaskNotSteerable = errors.New("deferred task is not steerable in-process")

// SendToTask sends a steering message to a working task's run body. Deferred
// tasks are owned by an external system — steering them returns an error
// wrapping ErrDeferredTaskNotSteerable. Returns true when a working
// in-process task received the message.
func (r *AsyncToolRegistry) SendToTask(taskID string, message any) (bool, error) {
	task := r.GetTask(taskID)
	if task == nil || task.Status() != ToolTaskStatusWorking {
		return false, nil
	}
	if task.Mode() == ToolTaskModeDefer {
		return false, fmt.Errorf("%w: Task %q is deferred — its work runs in an external system; deliver steering messages there instead", ErrDeferredTaskNotSteerable, taskID)
	}
	task.Send(message)
	return true, nil
}

// CancelTask cancels one task by task id: settles it as cancelled
// immediately (first-writer-wins makes the racing body's own settlement a
// no-op) and aborts its context so cooperative bodies stop. An empty reason
// uses "Task <id> cancelled".
//
// Deferred tasks: cancellation is LOCAL-ONLY — the external system is not
// notified. Returns true when a working task was found and cancelled.
func (r *AsyncToolRegistry) CancelTask(taskID string, reason string) bool {
	r.mu.Lock()
	task := r.getTaskLocked(taskID)
	r.mu.Unlock()
	if task == nil || task.Status() != ToolTaskStatusWorking {
		return false
	}
	msg := reason
	if msg == "" {
		msg = fmt.Sprintf("Task %s cancelled", taskID)
	}
	return r.settleAndAbort(task.CallID(), ToolTaskOutcome{Status: ToolTaskOutcomeCancelled, Error: msg}, errors.New(msg))
}

// AbortAll aborts every in-flight background/agent task (run abort /
// onRunEnd: cancel). An empty reason uses "Run aborted".
func (r *AsyncToolRegistry) AbortAll(reason string) {
	msg := reason
	if msg == "" {
		msg = "Run aborted"
	}
	for _, task := range r.ListTasks() {
		if task.Mode() != ToolTaskModeDefer && task.Status() == ToolTaskStatusWorking {
			r.settleAndAbort(task.CallID(), ToolTaskOutcome{Status: ToolTaskOutcomeCancelled, Error: msg}, errors.New(msg))
		}
	}
}

// Drain waits until every in-flight task settles, timeout elapses, or ctx is
// done — whichever comes first. Returns true when everything settled.
func (r *AsyncToolRegistry) Drain(ctx context.Context, timeout time.Duration) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		return !r.HasInFlight()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		r.mu.Lock()
		if !r.hasInFlightLocked() {
			r.mu.Unlock()
			return true
		}
		ch := r.settleCh
		r.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			return !r.HasInFlight()
		case <-ctx.Done():
			return !r.HasInFlight()
		}
	}
}

// SettleNotify returns a channel closed on the next settlement of any task.
func (r *AsyncToolRegistry) SettleNotify() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settleCh
}

// WaitForSettle blocks until the next settle event (true) or ctx is done
// (false).
func (r *AsyncToolRegistry) WaitForSettle(ctx context.Context) bool {
	ch := r.SettleNotify()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

// RenderPendingLastLog renders a log entry's data to the small persisted
// lastLog.text form (strings verbatim, else JSON; capped at 200 runes + "…").
func RenderPendingLastLog(data any) string {
	text := toolTaskRenderData(data)
	runes := []rune(text)
	if len(runes) > 200 {
		return string(runes[:200]) + "…"
	}
	return text
}
