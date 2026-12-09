package routines

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// saveDueOnceRoutine creates a one-shot routine for agentID and forces
// its next run into the past, so the next tick finds it due.
func saveDueOnceRoutine(t *testing.T, s *Store, agentID string, limitPolicy *string) Routine {
	t.Helper()
	ctx := context.Background()
	created, err := s.CreateOnce(ctx, Owner{Kind: "agent", ID: agentID}, OnceInput{
		Name:        strptr("Once"),
		Instruction: strptr("fire once"),
		Active:      boolptr(true),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`),
		LimitPolicy: limitPolicy,
	})
	if err != nil {
		t.Fatalf("CreateOnce: %v", err)
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_routine_once SET next_run_at = ? WHERE routine_id = ?",
		"2026-01-02T00:00:00.000Z", created.ID); err != nil {
		t.Fatalf("force due: %v", err)
	}
	return created
}

func TestSchedulerTickFiresOnceRoutine(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueOnceRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	sch.Align = 0
	sch.Interval = time.Hour // never reached in this test

	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(exec.calls))
	}
	if !exec.calls[0].Quiet {
		t.Fatalf("scheduled run must be quiet")
	}
	if exec.calls[0].Kind != "scheduled" {
		t.Fatalf("run kind = %q, want scheduled", exec.calls[0].Kind)
	}
	if exec.calls[0].Routine.AgentID == nil || *exec.calls[0].Routine.AgentID != "agent-1" {
		t.Fatalf("run agent = %v, want agent-1", exec.calls[0].Routine.AgentID)
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].Status == nil || *runs[0].Status != "succeeded" {
		t.Fatalf("runs = %+v, want 1 succeeded run", runs)
	}
	// The trigger is completed: the row is retired, so it never fires
	// again — but it stays listed (a fired one-shot is history, not a
	// deletion).
	loaded, err := s.LoadOnce(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID)
	if err != nil {
		t.Fatalf("LoadOnce: %v", err)
	}
	if loaded.Active {
		t.Fatalf("once routine should be retired (active=false) after firing")
	}
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T01:30:00Z")); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d after second tick, want still 1", len(exec.calls))
	}
}

func TestSchedulerTickOnceSkipWhenBusy(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueOnceRoutine(t, s, "agent-1", strptr("skip"))
	// A run is still going: the occurrence must be dropped, not stacked.
	// The executor needs the agent on the routine, like the tick does.
	fired := created
	fired.AgentID = strptr("agent-1")
	fired.BotID = strptr("agent-1")
	if _, err := s.InsertRun(ctx, fired, "scheduled", nil, "2026-01-02T00:00:00.000Z"); err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("executor calls = %d, want 0 (skip policy, run busy)", len(exec.calls))
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2 (busy + cancelled)", len(runs))
	}
	if runs[0].Status == nil || *runs[0].Status != "cancelled" {
		t.Fatalf("newest run status = %v, want cancelled", runs[0].Status)
	}
	if runs[0].Error == nil || *runs[0].Error != "the previous run was still going" {
		t.Fatalf("cancelled run error = %v, want the previous run was still going", runs[0].Error)
	}
}

func TestSchedulerTickCapsOnceWithinBudget(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for range 8 {
		saveDueRoutine(t, s, "agent-1", nil)
	}
	saveDueOnceRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	sch.Align = 0
	sch.Interval = time.Hour

	// The tick budget is 8 in total: the 8 recurring routines take it
	// all, so the one-shot waits for the next tick.
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 8 {
		t.Fatalf("executor calls = %d, want 8", len(exec.calls))
	}
	// The recurring triggers re-armed at 01:00 (hourly past 00:30), so
	// the second tick runs at 00:45: the recurring routines are not due
	// again yet, and the one-shot takes the budget.
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:45:00Z")); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(exec.calls) != 9 {
		t.Fatalf("executor calls = %d after second tick, want 9 (the one-shot)", len(exec.calls))
	}
}

func TestSchedulerTickFailsOnceExecutionWithoutRefire(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueOnceRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{err: errors.New("executor failed")}
	sch := NewScheduler(s, exec)
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(exec.calls))
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].Status == nil || *runs[0].Status != "failed" {
		t.Fatalf("runs = %+v, want 1 failed run", runs)
	}
	// Retired before executing, so the next tick must not retry it.
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T01:30:00Z")); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d after second tick, want still 1", len(exec.calls))
	}
}

// TestSchedulerTickEmitsRoutinesChanged proves a tick reports each
// changed agent exactly once through OnChanged — one recurring fire
// and two one-shots for agent-1 plus one one-shot for agent-2 yield
// two hook calls, not four — and a later tick with nothing due fires
// nothing.
func TestSchedulerTickEmitsRoutinesChanged(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	saveDueRoutine(t, s, "agent-1", nil)
	saveDueOnceRoutine(t, s, "agent-1", nil)
	saveDueOnceRoutine(t, s, "agent-1", nil)
	saveDueOnceRoutine(t, s, "agent-2", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	sch.Align = 0
	sch.Interval = time.Hour
	var changed []string
	sch.OnChanged = func(agentID string) { changed = append(changed, agentID) }

	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 4 {
		t.Fatalf("executor calls = %d, want 4", len(exec.calls))
	}
	if len(changed) != 2 {
		t.Fatalf("changed = %v, want 2 (one per agent)", changed)
	}
	seen := map[string]bool{}
	for _, id := range changed {
		seen[id] = true
	}
	if !seen["agent-1"] || !seen["agent-2"] {
		t.Fatalf("changed = %v, want agent-1 and agent-2", changed)
	}

	// Nothing due on the next tick (the recurring trigger advanced to
	// 01:00, the one-shots retired): no further events.
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:45:00Z")); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(changed) != 2 {
		t.Fatalf("changed = %v, want no further events", changed)
	}
}

// TestSchedulerRunNowEmitsRoutinesChanged proves a manual test run
// (RunNow) reports the agent through OnChanged, because a run row now
// exists for the routine.
func TestSchedulerRunNowEmitsRoutinesChanged(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	var changed []string
	sch.OnChanged = func(agentID string) { changed = append(changed, agentID) }

	if _, err := sch.RunNow(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if len(changed) != 1 || changed[0] != "agent-1" {
		t.Fatalf("changed = %v, want [agent-1]", changed)
	}
}

// TestSchedulerRunNowOnceRoutine proves a manual test run (RunNow) works
// on a one-shot routine: it executes with the agent id, inserts a
// manual run, reports routines-changed, and does NOT retire the
// one-shot — the Bun test never completes the trigger, so the one-shot
// still fires at its scheduled time afterwards.
func TestSchedulerRunNowOnceRoutine(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueOnceRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	var changed []string
	sch.OnChanged = func(agentID string) { changed = append(changed, agentID) }

	run, err := sch.RunNow(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("RunNow once: %v", err)
	}
	if run.Status == nil || *run.Status != "succeeded" {
		t.Fatalf("run status = %v, want succeeded", run.Status)
	}
	if len(exec.calls) != 1 || exec.calls[0].Quiet {
		t.Fatalf("manual test run must not be quiet (calls=%d)", len(exec.calls))
	}
	if exec.calls[0].Kind != "manual" {
		t.Fatalf("run kind = %q, want manual", exec.calls[0].Kind)
	}
	if exec.calls[0].Routine.AgentID == nil || *exec.calls[0].Routine.AgentID != "agent-1" {
		t.Fatalf("run agent = %v, want agent-1", exec.calls[0].Routine.AgentID)
	}
	if len(changed) != 1 || changed[0] != "agent-1" {
		t.Fatalf("changed = %v, want [agent-1]", changed)
	}
	// The one-shot is NOT retired by the manual test: it stays active
	// and still fires at its scheduled time (Bun parity).
	loaded, err := s.LoadOnce(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID)
	if err != nil {
		t.Fatalf("LoadOnce: %v", err)
	}
	if !loaded.Active {
		t.Fatalf("once routine should stay active after a manual test")
	}
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 2 {
		t.Fatalf("executor calls = %d after tick, want 2", len(exec.calls))
	}
	if !exec.calls[1].Quiet || exec.calls[1].Kind != "scheduled" {
		t.Fatalf("scheduled run = quiet=%v kind=%q, want quiet scheduled", exec.calls[1].Quiet, exec.calls[1].Kind)
	}
}

// TestSchedulerRunNowOnceNotFound proves RunNow 404s an unknown id and a
// one-shot owned by another agent, and that a retired one-shot can still
// be tested manually: the Bun test looks the record up with no active
// filter.
func TestSchedulerRunNowOnceNotFound(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueOnceRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)

	if _, err := sch.RunNow(ctx, "agent-1", "no-such-routine"); err == nil {
		t.Fatal("RunNow unknown id must fail")
	} else if rerr, ok := err.(*Error); !ok || rerr.Status != http.StatusNotFound {
		t.Fatalf("RunNow unknown id error = %v, want 404", err)
	}
	if _, err := sch.RunNow(ctx, "agent-2", created.ID); err == nil {
		t.Fatal("RunNow with another agent must fail")
	} else if rerr, ok := err.(*Error); !ok || rerr.Status != http.StatusNotFound {
		t.Fatalf("RunNow other-agent error = %v, want 404", err)
	}
	if err := s.RetireOnce(ctx, created.ID); err != nil {
		t.Fatalf("RetireOnce: %v", err)
	}
	if _, err := sch.RunNow(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("RunNow retired once: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(exec.calls))
	}
}
