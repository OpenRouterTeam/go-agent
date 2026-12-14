package agent

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestAsyncToolRegistryTimeoutAbortsRunningBody(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_t1")
	// Work that only settles when its context fires — a cooperative body.
	work := StartToolTaskWork(task.Context(), func(ctx context.Context) (any, error) {
		<-ctx.Done()
		return nil, context.Cause(ctx)
	})
	notify := registry.SettleNotify()
	registry.TrackBackground(task, work, TrackBackgroundOptions{Timeout: time.Millisecond})
	<-notify

	// The body's context MUST have fired — a timed-out task is told to stop.
	if !task.Aborted() {
		t.Fatal("timed-out task context not aborted")
	}
	if cause := task.AbortCause(); cause == nil || !strings.Contains(cause.Error(), "timed out after 1ms") {
		t.Fatalf("abort cause = %v", cause)
	}
	settled := registry.TakeSettled()
	if len(settled) != 1 || settled[0].CallID != "call_t1" || settled[0].Status != ToolTaskOutcomeTimedOut {
		t.Fatalf("settled = %+v", settled)
	}
	if !strings.Contains(settled[0].Error, `Tool "render_video" task timed out after 1ms`) {
		t.Fatalf("error = %q", settled[0].Error)
	}
	// Leak guard still holds after settlement.
	if task.HasController() {
		t.Fatal("settled task retains its cancel func")
	}
	if task.Status() != ToolTaskStatusFailed {
		t.Fatalf("timed_out persists as failed, got %s", task.Status())
	}
}

func TestAsyncToolRegistryWorkBeforeDeadlineWins(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_t2")
	work := make(chan ToolTaskWorkResult, 1)
	work <- ToolTaskWorkResult{Result: map[string]any{"url": "https://done"}}
	notify := registry.SettleNotify()
	registry.TrackBackground(task, work, TrackBackgroundOptions{Timeout: time.Hour})
	<-notify
	settled := registry.TakeSettled()
	if len(settled) != 1 || settled[0].Status != ToolTaskOutcomeCompleted {
		t.Fatalf("settled = %+v", settled)
	}
	if res, _ := settled[0].Result.(map[string]any); res["url"] != "https://done" {
		t.Fatalf("result = %#v", settled[0].Result)
	}
	if task.Aborted() {
		t.Fatal("completion must not abort the task")
	}
	if len(registry.TakeSettled()) != 0 {
		t.Fatal("TakeSettled must clear the queue")
	}
}

func TestAsyncToolRegistryFailedAndCancelledWork(t *testing.T) {
	registry := NewAsyncToolRegistry()
	failing := taskTestNew("call_f")
	work := make(chan ToolTaskWorkResult, 1)
	work <- ToolTaskWorkResult{Err: errors.New("render crashed")}
	notify := registry.SettleNotify()
	registry.TrackBackground(failing, work, TrackBackgroundOptions{})
	<-notify
	s := registry.TakeSettled()
	if len(s) != 1 || s[0].Status != ToolTaskOutcomeFailed || s[0].Error != "render crashed" {
		t.Fatalf("settled = %+v", s)
	}

	// Cancel racing the body: the registry's cancellation wins, the body's
	// own error settlement is a no-op.
	task := taskTestNew("call_c", func(o *ToolTaskOptions) { o.Input = map[string]any{"script": "hi"} })
	bodyDone := make(chan struct{})
	work2 := StartToolTaskWork(task.Context(), func(ctx context.Context) (any, error) {
		defer close(bodyDone)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	registry.TrackBackground(task, work2, TrackBackgroundOptions{})
	if !registry.HasInFlight() {
		t.Fatal("working background task should be in flight")
	}
	if !registry.CancelTask(task.TaskID(), "user asked") {
		t.Fatal("cancel failed")
	}
	<-bodyDone
	s = registry.TakeSettled()
	if len(s) != 1 || s[0].Status != ToolTaskOutcomeCancelled || s[0].Error != "user asked" {
		t.Fatalf("settled = %+v", s)
	}
	if s[0].Input["script"] != "hi" {
		t.Fatal("input not carried to settlement")
	}
	if registry.CancelTask(task.TaskID(), "again") {
		t.Fatal("cancelling a settled task must return false")
	}
}

func TestAsyncToolRegistryGraceWindowRegisterSteerCancel(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_g1")
	registry.Register(task)

	if registry.GetTask(task.TaskID()) != task || registry.FindByCallID("call_g1") != task {
		t.Fatal("registered task not reachable")
	}
	if len(registry.Snapshot()) != 1 {
		t.Fatal("registered task missing from snapshot")
	}
	ok, err := registry.SendToTask(task.TaskID(), "go faster")
	if !ok || err != nil {
		t.Fatalf("SendToTask = %v, %v", ok, err)
	}
	var received []any
	task.OnMessage(func(m any) { received = append(received, m) })
	if len(received) != 1 || received[0] != "go faster" {
		t.Fatalf("received = %#v", received)
	}
	if !registry.CancelTask(task.TaskID(), "changed my mind") {
		t.Fatal("cancel failed")
	}
	if !task.Aborted() {
		t.Fatal("cancel must abort the task context")
	}
	<-task.Context().Done()
	if context.Cause(task.Context()).Error() != "changed my mind" {
		t.Fatalf("cause = %v", context.Cause(task.Context()))
	}
	if ok, _ := registry.SendToTask(task.TaskID(), "late"); ok {
		t.Fatal("steering a settled task must return false")
	}
	if ok, _ := registry.SendToTask("task_nope", "x"); ok {
		t.Fatal("unknown task must return false")
	}
}

func TestAsyncToolRegistryUntrackDropsQueuedSettlement(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_g2")
	other := taskTestNew("call_other")
	registry.Register(task)
	registry.Register(other)
	registry.CancelTask(task.TaskID(), "racing in-window settle")
	registry.CancelTask(other.TaskID(), "")

	registry.Untrack("call_g2")
	settled := registry.TakeSettled()
	if len(settled) != 1 || settled[0].CallID != "call_other" || settled[0].Error != "Task task_call_other cancelled" {
		t.Fatalf("settled = %+v", settled)
	}
	if registry.GetTask(task.TaskID()) != nil {
		t.Fatal("untracked task still reachable")
	}
	registry.Untrack("call_other")
	if registry.HasTasks() {
		t.Fatal("registry should be empty")
	}
}

func TestAsyncToolRegistryTaskCancelRoutesThroughRegistry(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_h")
	registry.Register(task)
	var handle ToolTaskHandle = task
	if !handle.Cancel("via handle") {
		t.Fatal("handle cancel failed")
	}
	settled := registry.TakeSettled()
	if len(settled) != 1 || settled[0].Error != "via handle" {
		t.Fatalf("handle cancel must queue a settlement: %+v", settled)
	}
}

func TestAsyncToolRegistryDeferredTasks(t *testing.T) {
	registry := NewAsyncToolRegistry()
	poll := int64(60_000)
	task := registry.TrackDeferred(DeferredTaskEntry{
		CallID: "call_d", TaskID: "ticket_c1", Name: "legal_review",
		ToolFingerprint: "fp", PollAfterMs: &poll,
	})
	if task.Mode() != ToolTaskModeDefer || task.ToolFingerprint() != "fp" {
		t.Fatal("deferred task fields")
	}
	if registry.HasInFlight() {
		t.Fatal("deferred tasks are not in-flight work")
	}
	if !registry.HasTasks() {
		t.Fatal("deferred task should be tracked")
	}
	ok, err := registry.SendToTask("ticket_c1", "hello")
	if ok || !errors.Is(err, ErrDeferredTaskNotSteerable) {
		t.Fatalf("SendToTask deferred = %v, %v", ok, err)
	}
	snap := registry.Snapshot()
	if len(snap) != 1 || snap[0].Mode != ToolTaskModeDefer || snap[0].PollAfterMs == nil || *snap[0].PollAfterMs != 60_000 {
		t.Fatalf("snapshot = %+v", snap)
	}
	// AbortAll skips deferred tasks; local cancel still works.
	registry.AbortAll("")
	if task.Status() != ToolTaskStatusWorking {
		t.Fatal("AbortAll must not touch deferred tasks")
	}
	if !registry.CancelTask("ticket_c1", "") {
		t.Fatal("local deferred cancel failed")
	}
}

func TestAsyncToolRegistrySnapshotAndOrphans(t *testing.T) {
	registry := NewAsyncToolRegistry()
	a := taskTestNew("call_a", func(o *ToolTaskOptions) { o.ToolFingerprint = "fp_a" })
	b := taskTestNew("call_b")
	registry.Register(a)
	registry.Register(b)
	a.AppendLog(strings.Repeat("x", 250), TaskLogKindText)
	registry.AppendLog("call_b", map[string]any{"step": 1}, TaskLogKindEvent)
	registry.AppendLog("call_unknown", "ignored", "")
	registry.CancelTask(b.TaskID(), "")

	snap := registry.Snapshot()
	if len(snap) != 2 || snap[0].CallID != "call_a" || snap[1].CallID != "call_b" {
		t.Fatalf("snapshot order = %+v", snap)
	}
	if snap[0].LastLog == nil || snap[0].LastLog.Text != strings.Repeat("x", 200)+"…" {
		t.Fatalf("lastLog = %+v", snap[0].LastLog)
	}
	if snap[0].ToolFingerprint != "fp_a" || snap[1].Status != ToolTaskStatusCancelled {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap[1].LastLog == nil || snap[1].LastLog.Text != "Task task_call_b cancelled" {
		t.Fatalf("cancel should leave a system lastLog: %+v", snap[1].LastLog)
	}

	orphaned := registry.MarkWorkingAsOrphaned()
	if len(orphaned) != 1 || orphaned[0].CallID != "call_a" || !orphaned[0].Orphaned {
		t.Fatalf("orphaned = %+v", orphaned)
	}
	if !a.Orphaned() || b.Orphaned() {
		t.Fatal("only working tasks are orphaned")
	}
	if len(registry.ListTasks()) != 2 {
		t.Fatal("ListTasks")
	}
}

func TestAsyncToolRegistryAbortAllAndDrain(t *testing.T) {
	registry := NewAsyncToolRegistry()
	for _, id := range []string{"call_1", "call_2"} {
		task := taskTestNew(id)
		work := StartToolTaskWork(task.Context(), func(ctx context.Context) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		registry.TrackBackground(task, work, TrackBackgroundOptions{})
	}
	// Drain with a tiny budget while nothing can settle: false.
	if registry.Drain(context.Background(), time.Millisecond) {
		t.Fatal("drain should time out with work blocked")
	}
	// Drain honours ctx.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if registry.Drain(ctx, time.Hour) {
		t.Fatal("drain with cancelled ctx should report in-flight work")
	}

	registry.AbortAll("")
	if registry.HasInFlight() {
		t.Fatal("AbortAll left work in flight")
	}
	if !registry.Drain(context.Background(), time.Hour) {
		t.Fatal("drain after AbortAll must succeed")
	}
	settled := registry.TakeSettled()
	if len(settled) != 2 || settled[0].Status != ToolTaskOutcomeCancelled || settled[0].Error != "Run aborted" {
		t.Fatalf("settled = %+v", settled)
	}
}

func TestAsyncToolRegistryDrainWaitsForSettlement(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_w")
	release := make(chan struct{})
	work := StartToolTaskWork(task.Context(), func(ctx context.Context) (any, error) {
		<-release
		return "done", nil
	})
	registry.TrackBackground(task, work, TrackBackgroundOptions{})
	result := make(chan bool, 1)
	go func() { result <- registry.Drain(context.Background(), time.Hour) }()
	close(release)
	if !<-result {
		t.Fatal("drain should report everything settled")
	}
	if !registry.HasUnharvestedSettled() {
		t.Fatal("settlement should await harvesting")
	}
	if s := registry.TakeSettled(); len(s) != 1 || s[0].Result != "done" {
		t.Fatalf("settled = %+v", s)
	}
}

func TestAsyncToolRegistryWaitForSettle(t *testing.T) {
	registry := NewAsyncToolRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if registry.WaitForSettle(ctx) {
		t.Fatal("cancelled ctx should return false")
	}
	task := taskTestNew("call_s")
	registry.Register(task)
	done := make(chan bool, 1)
	notify := registry.SettleNotify()
	go func() { <-notify; done <- true }()
	registry.Settle("call_s", ToolTaskOutcome{Status: ToolTaskOutcomeCompleted, Result: 1})
	if !<-done {
		t.Fatal("settle notification missing")
	}
	if registry.Settle("call_s", ToolTaskOutcome{Status: ToolTaskOutcomeFailed, Error: "x"}) {
		t.Fatal("second settle must lose")
	}
}

func TestAsyncToolRegistryClosedWorkChannelFails(t *testing.T) {
	registry := NewAsyncToolRegistry()
	task := taskTestNew("call_x")
	work := make(chan ToolTaskWorkResult)
	close(work)
	notify := registry.SettleNotify()
	registry.TrackBackground(task, work, TrackBackgroundOptions{})
	<-notify
	if s := registry.TakeSettled(); len(s) != 1 || s[0].Status != ToolTaskOutcomeFailed {
		t.Fatalf("settled = %+v", s)
	}
}

func TestAsyncToolRegistryGenerateTaskID(t *testing.T) {
	registry := NewAsyncToolRegistry()
	re := regexp.MustCompile(`^task_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := registry.GenerateTaskID()
		if !re.MatchString(id) || seen[id] {
			t.Fatalf("bad/duplicate task id %q", id)
		}
		seen[id] = true
	}
}

func TestStartToolTaskWorkRecoversPanic(t *testing.T) {
	res := <-StartToolTaskWork(context.Background(), func(context.Context) (any, error) { panic("kaboom") })
	if res.Err == nil || !strings.Contains(res.Err.Error(), "kaboom") {
		t.Fatalf("panic not reported: %+v", res)
	}
}
