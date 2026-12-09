package turns

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// TestCloseTaskInterruptsRunningTurn: closing a task with a hanging
// turn interrupts the turn, cancels the task's queued messages, and
// archives the task (task row reads closed afterwards).
func TestCloseTaskInterruptsRunningTurn(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskID, threadID, err := s.CreateTask(ctx, "a1", "busy task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	turnID, err := d.StartTurn(ctx, "a1", threadID, "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	e := queue.NewEntry("d-close-1", "m-close-1", "queued behind", nil)
	e.ThreadID = threadID
	rt.Enqueue(ctx, "a1", e)

	if err := d.CloseTask(ctx, "a1", taskID); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	if got := len(rt.Snapshot(ctx, "a1").Deliveries); got != 0 {
		t.Fatalf("queued deliveries after close = %d, want 0 (cancelled)", got)
	}
	task, err := s.TaskRow(ctx, "a1", taskID)
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.State != "closed" || task.ClosedAt == nil {
		t.Fatalf("task after close = %+v, want closed with closedAt", task)
	}
}

// TestCloseTaskStillRunningRefuses: a turn that does not unwind
// within the stop wait refuses the close (thread_still_running) and
// the task stays open. The turn record is injected white-box: a real
// ACP turn always unwinds on context cancel, so the stubborn case
// needs a record whose done channel never closes.
func TestCloseTaskStillRunningRefuses(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	d := New(Options{Store: s})
	// No d.Close cleanup: the injected record has no client for
	// Close to cancel. Closing done + cancelling the lifetime is
	// the whole teardown this white-box record needs.
	defer d.cancel()

	taskID, threadID, err := s.CreateTask(ctx, "a1", "stuck task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	stuck := "turn-stuck"
	if err := s.SetActiveTurn(ctx, threadID, &stuck); err != nil {
		t.Fatalf("SetActiveTurn: %v", err)
	}
	rec := &turnRecord{
		id:       stuck,
		agentID:  "a1",
		threadID: threadID,
		done:     make(chan struct{}),
	}
	defer close(rec.done)
	d.mu.Lock()
	d.turns[stuck] = rec
	d.byAgent["a1"] = stuck
	d.mu.Unlock()

	oldWait := taskStopWait
	taskStopWait = 50 * time.Millisecond
	defer func() { taskStopWait = oldWait }()

	err = d.CloseTask(ctx, "a1", taskID)
	if !errors.Is(err, teamapi.ErrThreadStillRunning) {
		t.Fatalf("CloseTask err = %v, want ErrThreadStillRunning", err)
	}
	task, err := s.TaskRow(ctx, "a1", taskID)
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.ClosedAt != nil {
		t.Fatalf("task archived despite still-running turn: %+v", task)
	}
}

// TestCloseTaskUnknownTaskAndAgent: unknown ids keep the stop-task
// error contract (404 task / agent) and archive nothing.
func TestCloseTaskUnknownTaskAndAgent(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	if err := d.CloseTask(ctx, "a1", "no-such-task"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("unknown task err = %v, want ErrTaskNotFound", err)
	}
	if err := d.CloseTask(ctx, "no-such-agent", "no-such-task"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unknown agent err = %v, want ErrAgentNotFound", err)
	}
}

// TestCloseTaskWithoutTurnArchives: closing a quiet task archives it
// directly (the store-only path's behaviour, preserved).
func TestCloseTaskWithoutTurnArchives(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()

	taskID, _, err := s.CreateTask(ctx, "a1", "quiet task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := d.CloseTask(ctx, "a1", taskID); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}
	task, err := s.TaskRow(ctx, "a1", taskID)
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.State != "closed" {
		t.Fatalf("task state = %q, want closed", task.State)
	}
}
