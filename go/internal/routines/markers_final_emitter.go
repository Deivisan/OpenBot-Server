package routines

import "context"

// Real marker producers for routine-event-markers and
// routine-run-event-markers (lane markers_final; Bun pin
// 5221b9a222).
//
// Bun semantics (routine-scheduler.ts):
//   - Every routine create/update/delete (schedule-kind records,
//     including one-shots through createRoutine/updateRoutine)
//     appends ONE system conversation message to the agent's main
//     conversation inside the mutation transaction
//     (#mutateWithConversation, :1505-1559): itemType
//     `routine-event:<created|updated|deleted>:<routineId>`, text =
//     routine name, author/source "system", status "completed",
//     persisted with eventType `routine.<action>`. Callers may
//     suppress it with recordConversationEvent:false (imports,
//     marketplace install, run-place and check-script routes).
//   - Every run status transition except "queued" appends one such
//     message from #appendRunTransition (:1409-1431): itemType
//     `routine-run-event:<status>:<routineId>:<runId>`, text = the
//     run's routine name, persisted with `routine.run-<status>`.
//     "queued" writes the run row only (reconcileDelivery calls
//     updateRunStatus directly for it).
//
// This file is the Go producer seam for both families, built on the
// pure builders of routines_markers_emitter.go
// (RoutineMarkerMessage / RoutineRunMarkerMessage, unchanged):
//
//   - MarkerSink is the persistence seam. The teamapi adapter
//     (MarkersFinalSink) resolves the agent's main thread and
//     inserts the system row; this package never touches the
//     conversation tables itself.
//   - MarkerEmitter wraps a sink and emits through the builders.
//     A nil sink is inert: Emit* report posted=false with no error,
//     so a host without the conversation wiring keeps working and
//     announces nothing (the teamapi attach keys the announcement
//     on the same non-nil sink).
//   - markersFinalStampRun / markersFinalStampRoutine are the
//     best-effort hooks the coordinator calls from the scheduler
//     and the store (exact lines in docs/lanes/markers_final.md):
//     after each FinishRun transition in Scheduler.execute and in
//     the skip-policy drop, and after SaveRoutine/DeleteRoutine
//     commit (CreateOnce/UpdateOnce likewise). Stamp failures are
//     deliberately swallowed there: a lost marker must never fail
//     a routine mutation or a run (the Bun webhook recorder has
//     the same catch-and-continue posture, logged through its
//     emitError hook, which this package does not have).
//
// Honest divergences from Bun, recorded for the coordinator:
//   - Atomicity: Bun appends inside the conversation transaction;
//     Go stamps after the routines commit (the conversation insert
//     rides the sink, a second store boundary), so a crash between
//     commit and stamp loses the marker but never corrupts state.
//   - Suppression: Bun's recordConversationEvent:false surfaces
//     (run-place PATCH, check-scripts) have no Go equivalent yet —
//     a store-level stamp also fires for the run-in-only update in
//     rout_ext. The stamp is a valid marker either way; removing
//     the divergence means moving the emission to the handlers.
//   - Delete: Bun stamps "deleted" with the pre-delete name and,
//     in the same transaction, cancelled run markers for the
//     routine's active runs. Go's DeleteRoutine is idempotent and
//     does not transition runs (no queue delivery lifecycle here),
//     so only the deleted marker stamps, and only when the routine
//     actually existed (the coordinator loads its name first).
//   - Channel-owned one-shots stamp nothing: Bun routes those
//     through channel routines, whose conversation is not the
//     agent thread this sink resolves. Agent-owned stamps cover
//     the advertised capability.
//
// setting-link-markers-v1, hosted-site-event-markers and
// near-payment-v1 deliberately get no emitter here: their Bun
// producers (the Electron show_setting tool intercept, the
// hosted-site publish coordinator, the near wallet) have no Go
// source — see docs/lanes/markers_final.md. They stay gated.

// MarkerSink persists one conversation marker message for one
// agent. ctx is the caller's context (the scheduler tick, the
// store mutation): implementations must honor its cancellation
// instead of starting fresh work. Implementations resolve the
// agent's main conversation thread themselves.
type MarkerSink interface {
	AppendMarker(ctx context.Context, agentID string, msg MarkerMessage) error
}

// MarkerEmitter emits routine/run markers through a MarkerSink.
// The zero value (nil Sink) is inert.
type MarkerEmitter struct {
	Sink MarkerSink
}

// EmitRoutine stamps the marker for one routine mutation
// (created/updated/deleted) onto the agent's conversation. It
// reports posted=true only when the sink accepted the message. A
// builder rejection (unknown action, non-identifier id, overlong
// itemType) is a silent no-op (false, nil) — the same rejections
// as the Bun builder; an empty agent id or a sink failure is an
// error. A nil sink posts nothing and errors nothing.
func (e MarkerEmitter) EmitRoutine(ctx context.Context, agentID, action string, routine Routine) (bool, error) {
	if e.Sink == nil {
		return false, nil
	}
	if agentID == "" {
		return false, ErrInvalid("agentId is required")
	}
	msg, ok := RoutineMarkerMessage(action, routine)
	if !ok {
		return false, nil
	}
	if err := e.Sink.AppendMarker(ctx, agentID, msg); err != nil {
		return false, err
	}
	return true, nil
}

// EmitRun stamps the marker for one run status transition. status
// must be a marker status (every run status except "queued");
// "queued" and unknown statuses are silent no-ops, mirroring the
// Bun builder. The routine supplies the ids and the visible name
// (the run row carries the same routineName snapshot; the sink
// message text is the name verbatim).
func (e MarkerEmitter) EmitRun(ctx context.Context, routine Routine, runID, status string) (bool, error) {
	if e.Sink == nil {
		return false, nil
	}
	agentID := routineAgentID(routine)
	if agentID == "" {
		return false, ErrInvalid("agentId is required")
	}
	run := RoutineRun{
		ID:          runID,
		Status:      &status,
		RoutineID:   &routine.ID,
		RoutineName: &routine.Name,
	}
	msg, ok := RoutineRunMarkerMessage(run)
	if !ok {
		return false, nil
	}
	if err := e.Sink.AppendMarker(ctx, agentID, msg); err != nil {
		return false, err
	}
	return true, nil
}

// markersFinalStampRun is the scheduler-side best-effort hook: it
// stamps one run transition and drops every failure (see the file
// header). The coordinator calls it after each FinishRun in
// execute (running, then succeeded/failed) and in the skip-policy
// drop (cancelled).
func (sch *Scheduler) markersFinalStampRun(ctx context.Context, e MarkerEmitter, routine Routine, runID, status string) {
	_, _ = e.EmitRun(ctx, routine, runID, status)
}

// markersFinalStampRoutine is the store-side best-effort hook: it
// stamps one routine mutation and drops every failure. The
// coordinator calls it after the SaveRoutine/DeleteRoutine commit
// and after CreateOnce/UpdateOnce persist.
func (s *Store) markersFinalStampRoutine(ctx context.Context, e MarkerEmitter, agentID, action string, routine Routine) {
	_, _ = e.EmitRoutine(ctx, agentID, action, routine)
}
