package routines

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// TickInterval is the scheduler cadence: one pass every 30 s, mirroring
// the Rust host's scheduler_loop. AlignDelay is the initial sleep that
// aligns the cadence to the next half minute, so a restart does not
// shift it. Both are fields on Scheduler so tests can shorten them.
const (
	DefaultTickInterval = 30 * time.Second
	DefaultAlignDelay   = 20 * time.Second
)

// MaxDuePerTick bounds how many routines one tick fires (the Rust host's
// `LIMIT 8` on the due query).
const MaxDuePerTick = 8

// RunContext is what the scheduler hands to the Executor for one run.
type RunContext struct {
	// Routine is the routine's wire value at fire time.
	Routine Routine
	// RunID is the inserted run row.
	RunID string
	// Kind is "scheduled" or "manual".
	Kind string
	// Source is the run source (e.g. "test" for a manual test run).
	Source *string
	// Quiet marks a scheduled run: it persists its answer but emits no
	// live notification event (the Rust host's routine_quiet rule: a
	// scheduled run is quiet, a manual test is not).
	Quiet bool
	// ScheduledFor is the run's scheduled timestamp (RFC3339 millis):
	// part of the routine identity stamped on the persisted prompt
	// (Bun drain-scheduler payload shape). Empty is tolerated by the
	// prompt validator's bounds but scheduled fires always set it.
	ScheduledFor string
}

// Executor runs one routine's instruction as a normal agent turn. The
// scheduler inserts the run row and drives its lifecycle
// (queued → running → succeeded/failed); the executor only sends the
// turn and reports its outcome. The daemon supplies the executor at
// wiring time (the ACP turn); this package never calls the ACP itself.
type Executor interface {
	Execute(ctx context.Context, run RunContext) error
}

// Scheduler fires due routines on a tick. It mirrors the Rust host's
// `scheduler_tick` / `scheduler_loop`: one pass every 30 s, serialised
// by a lock so overlapping ticks cannot run the same routine twice, and
// firing happens even with no app connected.
type Scheduler struct {
	store *Store
	exec  Executor

	mu sync.Mutex

	// Align is the initial sleep before the first tick; Interval is the
	// cadence between ticks. Defaults are DefaultAlignDelay and
	// DefaultTickInterval; tests may shorten them.
	Align    time.Duration
	Interval time.Duration

	// OnChanged, when set, fires once per agent per tick whose routines
	// changed (a trigger advanced, a routine retired, a one-shot
	// completed) — the `routines-changed` event. The daemon sets it to
	// the bridge emitter; without it the scheduler still fires, it
	// just notifies nobody. Fires are deduped per agent per tick (the
	// Bun scheduler's `changedAgents` set) and emitted after the tick
	// lock is released, because the hook sends on the bridge and may
	// block on data-channel backpressure.
	OnChanged func(agentID string)

	// OnConversationChanged, when set, fires with the routine's
	// agent id after a run persists conversation-visible rows
	// (routine markers), so sync subscribers converge without
	// waiting for the next unrelated flush. The daemon wires it to
	// the conversation changed flush (Bun persistConversationChanges
	// parity).
	OnConversationChanged func(agentID string)
}

// changed fires the routines-changed hook for one agent, if set.
// It is a no-op without a hook or with an empty agent id.
func (sch *Scheduler) changed(agentID string) {
	if sch.OnChanged != nil && agentID != "" {
		sch.OnChanged(agentID)
	}
}

// conversationChanged fires the conversation hook for one agent, if
// set. No-op without a hook or with an empty agent id.
func (sch *Scheduler) conversationChanged(agentID string) {
	if sch.OnConversationChanged != nil && agentID != "" {
		sch.OnConversationChanged(agentID)
	}
}

// routineAgentID returns the agent id of a due routine (AgentID first,
// BotID as fallback — RoutineFromRow fills both with the same id).
func routineAgentID(r Routine) string {
	if r.AgentID != nil && *r.AgentID != "" {
		return *r.AgentID
	}
	if r.BotID != nil {
		return *r.BotID
	}
	return ""
}

// NewScheduler builds a Scheduler over a Store and an Executor.
func NewScheduler(store *Store, exec Executor) *Scheduler {
	return &Scheduler{
		store:    store,
		exec:     exec,
		Align:    DefaultAlignDelay,
		Interval: DefaultTickInterval,
	}
}

// Tick is one scheduler pass at `now`: it fires every trigger that is
// due. It mirrors the Rust host's `scheduler_tick`, plus the Bun
// scheduler's once handling (the Rust tick never sees one-shot rows,
// but the Bun `due` has no schedule-kind filter, so a one-shot whose
// instant passed is due like any other routine):
//
//   - Due means active routines whose trigger's next run is at or before
//     now, oldest first, at most MaxDuePerTick in total: the recurring
//     pass takes its share first and the one-shot pass takes what is
//     left of the budget.
//   - The trigger is advanced FIRST (next occurrence, or retire the
//     routine when its schedule has passed): a failing run must not make
//     the routine fire again on the next tick. A one-shot trigger is
//     completed first instead (the row is deactivated, Bun's
//     `completeTrigger`): a `once` schedule has no next occurrence, so
//     advancing it would retire the routine without ever running it.
//   - `limitPolicy: "skip"` with a run still going drops this occurrence:
//     a "scheduled" run is inserted and finished as "cancelled" with
//     "the previous run was still going".
//   - Otherwise a "scheduled" run is inserted and executed; the run
//     finishes "succeeded" or "failed" with the executor's error.
//
// A tick never fails the loop: per-routine errors are skipped (the next
// tick retries), and Tick returns nil unless a due query itself fails.
//
// A fire changes stored routine state (trigger advanced, routine
// retired, one-shot completed), so each fired agent is reported once
// through OnChanged after the tick lock is released.
func (sch *Scheduler) Tick(ctx context.Context, now time.Time) error {
	sch.mu.Lock()
	due, err := sch.store.DueRoutines(ctx, now)
	if err != nil {
		sch.mu.Unlock()
		return err
	}
	changed := map[string]bool{}
	for _, routine := range due {
		if sch.fireDue(ctx, routine, now) {
			if id := routineAgentID(routine); id != "" {
				changed[id] = true
			}
		}
	}
	if remaining := MaxDuePerTick - len(due); remaining > 0 {
		onceDue, err := sch.store.DueOnce(ctx, now, remaining)
		if err != nil {
			sch.mu.Unlock()
			return err
		}
		for _, routine := range onceDue {
			if sch.fireDueOnce(ctx, routine) {
				if id := routineAgentID(routine); id != "" {
					changed[id] = true
				}
			}
		}
	}
	sch.mu.Unlock()
	for agentID := range changed {
		sch.changed(agentID)
	}
	return nil
}

func (sch *Scheduler) fireDue(ctx context.Context, routine Routine, now time.Time) bool {
	// Advance the trigger first.
	next, err := NextOccurrence(routine.Trigger.Schedule, routine.Timezone, now)
	if err != nil {
		// A schedule that has passed: retire the routine.
		if err := sch.store.RetireRoutine(ctx, routine.ID); err != nil {
			return false
		}
		return true
	}
	if err := sch.store.AdvanceTrigger(ctx, routine.ID, next); err != nil {
		return false
	}
	sch.fireScheduled(ctx, routine)
	return true
}

// fireDueOnce fires one due one-shot routine: the run row is inserted
// first (Bun's createRun-before-completeTrigger order), and only then
// is the trigger completed. If the insert fails the trigger stays
// active so the next tick retries, instead of deactivating the routine
// with no run row. A `once` schedule has no next occurrence, so the
// recurring path (advance, or retire without running) would never
// execute it. It reports whether the stored state changed.
func (sch *Scheduler) fireDueOnce(ctx context.Context, routine Routine) bool {
	now := nowRFC3339Millis()
	if sch.skipWhenBusy(ctx, routine) {
		return true
	}
	runID, err := sch.store.InsertRun(ctx, routine, "scheduled", nil, now)
	if err != nil {
		return false
	}
	_ = sch.store.RetireOnce(ctx, routine.ID)
	sch.executeInsertedRun(ctx, routine, runID, "scheduled", nil, now, true)
	return true
}

// skipWhenBusy reports whether a due fire must be dropped under the
// "skip" limit policy (a run is still going): it inserts the
// cancelled accounting run row, stamps the marker and flushes
// conversation state. Shared by the recurring and one-shot paths.
func (sch *Scheduler) skipWhenBusy(ctx context.Context, routine Routine) bool {
	if routine.LimitPolicy == nil || *routine.LimitPolicy != LimitPolicySkip {
		return false
	}
	busy, err := sch.store.BusyRuns(ctx, routine.ID)
	if err != nil || busy == 0 {
		return false
	}
	scheduledFor := ""
	if routine.Trigger.NextRunAt != nil {
		scheduledFor = *routine.Trigger.NextRunAt
	}
	runID, err := sch.store.InsertRun(ctx, routine, "scheduled", nil, scheduledFor)
	if err != nil {
		return true
	}
	msg := "the previous run was still going"
	_ = sch.store.FinishRun(ctx, runID, "cancelled", &msg)
	sch.MarkersWireStampRun(ctx, routine, runID, "cancelled")
	sch.conversationChanged(routineAgentID(routine))
	return true
}

// fireScheduled is the shared tail of a due fire: the "skip" drop and
// the scheduled execution. The caller has already advanced (recurring)
// or completed (one-shot) the trigger.
func (sch *Scheduler) fireScheduled(ctx context.Context, routine Routine) {
	scheduledFor := ""
	if routine.Trigger.NextRunAt != nil {
		scheduledFor = *routine.Trigger.NextRunAt
	}
	// "skip" means: drop this occurrence when a run is still going.
	if sch.skipWhenBusy(ctx, routine) {
		return
	}
	sch.execute(ctx, routine, "scheduled", nil, scheduledFor, true)
}

// execute inserts a run row, marks it running, hands it to the Executor,
// and records the outcome. It is shared by the tick ("scheduled") and
// the manual test ("manual").
func (sch *Scheduler) execute(ctx context.Context, routine Routine, kind string, source *string, scheduledFor string, quiet bool) (string, error) {
	runID, err := sch.store.InsertRun(ctx, routine, kind, source, scheduledFor)
	if err != nil {
		return "", err
	}
	return sch.executeInsertedRun(ctx, routine, runID, kind, source, scheduledFor, quiet)
}

// executeInsertedRun runs the already-inserted run row: mark running,
// publish the running marker, execute, then record and publish the
// outcome. Split out of execute so fireDueOnce can insert first and
// complete the one-shot trigger second (Bun createRun-before-
// completeTrigger order).
func (sch *Scheduler) executeInsertedRun(ctx context.Context, routine Routine, runID, kind string, source *string, scheduledFor string, quiet bool) (string, error) {
	if err := sch.store.FinishRun(ctx, runID, "running", nil); err != nil {
		return runID, err
	}
	sch.MarkersWireStampRun(ctx, routine, runID, "running")
	err := sch.exec.Execute(ctx, RunContext{
		Routine:      routine,
		RunID:        runID,
		Kind:         kind,
		Source:       source,
		Quiet:        quiet,
		ScheduledFor: scheduledFor,
	})
	if err != nil {
		msg := err.Error()
		_ = sch.store.FinishRun(ctx, runID, "failed", &msg)
		sch.MarkersWireStampRun(ctx, routine, runID, "failed")
		sch.conversationChanged(routineAgentID(routine))
		return runID, err
	}
	_ = sch.store.FinishRun(ctx, runID, "succeeded", nil)
	sch.MarkersWireStampRun(ctx, routine, runID, "succeeded")
	sch.conversationChanged(routineAgentID(routine))
	return runID, nil
}

// RunNow runs a routine immediately as a manual test (the `test`
// endpoint): it inserts a "manual" run with source "test", executes it
// (not quiet), and returns the finished run's wire value. Mirrors the
// Rust host's `run_routine_now` and the Bun scheduler's `test`
// (routine-scheduler.ts): a manual test only creates the run — it never
// completes the trigger, so a tested one-shot stays active and still
// fires at its scheduled time. The Bun store is unified, so its test
// finds a one-shot by id; Go splits recurring and once rows across two
// tables, so a recurring miss falls back to LoadOnce with the agent as
// owner (only a not-found falls through — any other load error is
// returned as-is). The once wire value carries no owner, so the agent
// id is set on the loaded routine before executing: the executor and
// the run row both need it, like DueOnce does. A run row exists even
// when the turn failed, so the agent's routines changed and OnChanged
// fires (the Bun scheduler emits `routines-changed` after a manual
// test too).
func (sch *Scheduler) RunNow(ctx context.Context, agentID, routineID string) (RoutineRun, error) {
	routine, err := sch.store.LoadRoutine(ctx, agentID, routineID)
	if err != nil {
		var rerr *Error
		if !errors.As(err, &rerr) || rerr.Status != http.StatusNotFound {
			return RoutineRun{}, err
		}
		once, loadErr := sch.store.LoadOnce(ctx, Owner{Kind: "agent", ID: agentID}, routineID)
		if loadErr != nil {
			return RoutineRun{}, loadErr
		}
		routine = once
		routine.AgentID = &agentID
		routine.BotID = &agentID
	}
	source := "test"
	runID, err := sch.execute(ctx, routine, "manual", &source, nowRFC3339Millis(), false)
	if runID != "" {
		sch.changed(agentID)
	}
	if err != nil {
		// The run row exists even when the turn failed; return it.
		if run, loadErr := sch.store.LoadRun(ctx, runID); loadErr == nil {
			return run, nil
		}
		return RoutineRun{}, err
	}
	return sch.store.LoadRun(ctx, runID)
}

// Loop runs ticks until ctx is done: align first, then a tick every
// Interval. It mirrors the Rust host's `scheduler_loop`.
func (sch *Scheduler) Loop(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(sch.Align):
	}
	for {
		_ = sch.Tick(ctx, time.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-time.After(sch.Interval):
		}
	}
}
