// Producer plumbing for the turns2 lane (turns_ext): the
// routine-quiet-answers-v1 item-type stamp, the model-switch-error-v1
// event hook and the routine-thread-turn-v1 observer.
//
// What is real in this host today:
//
//   - Routine turns: Execute runs every routine instruction with
//     RunOptions{Quiet: run.Quiet, Routine: true, Origin: routine}.
//     Scheduled runs are quiet (persist the answer, stream nothing);
//     manual test runs are not. The turn record therefore knows both
//     facts the two codecs key on: quiet answers are the persisted
//     assistant replies of quiet routine turns, and thread-turn
//     announcements are the non-quiet routine completions.
//   - Model switch failures: runTurn applies the agent model with
//     SetModel best-effort and only logs a failure. That log site is
//     the producer for model-switch-error-v1 (Bun emits the event
//     from its model-switch path with the same {agentId, model,
//     reason} shape, truncating model to 512 and reason to 4000
//     UTF-16 units — the truncation lives in the teamapi wire
//     builder, see teamapi.TurnsExtModelSwitchErrorWire).
//
// This file does not compile until the coordinator adds the three
// Driver fields below to turns.go (the reads_events.go precedent —
// the same signature-level addition AttachPersonality needed):
//
//	// turnsExtMu guards the turns_ext hooks (turns_ext.go).
//	turnsExtMu             sync.Mutex
//	modelSwitchErrorHook   func(agentID, model, reason string)
//	routineThreadTurnHook  func(ev Event, taskID string)
//
// Coordinator wiring for this file (exact anchors in the lane report):
//
//  1. turns.go Driver struct, after the mcpIdentityHook field: the
//     three fields above.
//  2. turns.go runTurn, in the SetModel failure branch, after the
//     existing d.log(...) line:
//     d.emitTurnsExtModelSwitchError(rec.agentID, model, err)
//  3. turns.go runTurn, both assistant persist sites: replace the
//     "final_answer" literal with turnsExtAssistantItemType(rec.quiet, rec.routine).
//  4. turns.go finishTurn, right after d.emitEvent(ev):
//     d.observeTurnsExtRoutineThreadTurn(ev)
//  5. daemon.go New, after d.router.WithTurnDriver(d.turns):
//     d.turns.AttachModelSwitchErrorHook(d.emitTurnsExtModelSwitchError)
//     d.turns.AttachRoutineThreadTurnHook(d.emitTurnsExtRoutineThreadTurn)
//     d.router.WithTurnsExtEvents()
//
// With no hooks attached both observers are no-ops and the
// capabilities stay unannounced (teamapi.TurnsExtEventsDeps policy).
package turns

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// RoutineQuietAnswerItemType is the item type a quiet routine answer
// carries (contracts ROUTINE_QUIET_ANSWER_ITEM_TYPE, re-exported by
// teamapi.RoutExtRoutineQuietAnswerItemType).
const RoutineQuietAnswerItemType = teamapi.RoutExtRoutineQuietAnswerItemType

// turnsExtAssistantItemType picks the persisted item type of one
// assistant reply. A quiet routine turn's answer is stamped
// routine_quiet_answer (Bun settleQuietRoutineTurn: the answer of a
// scheduled quiet run that reported nothing shown); every other
// answer — user turns and manual (non-quiet) routine tests included —
// keeps final_answer. Only completed replies are persisted through
// the call sites that use this, so the stamp never lands on a
// streamed or failed row.
func turnsExtAssistantItemType(quiet, routine bool) string {
	if quiet && routine {
		return RoutineQuietAnswerItemType
	}
	return "final_answer"
}

// turnsExtTaskResolver is the strict task lookup the routine-thread
// observer needs: the registry row for a thread, with no
// fallback-to-thread-id (CanonicalTaskID falls back, which would
// invent a task for the agent's main thread). *teamapi.SQLStore
// implements it (TurnsExtTaskIDForThread).
type turnsExtTaskResolver interface {
	TurnsExtTaskIDForThread(ctx context.Context, threadID string) (taskID string, found bool, err error)
}

// AttachModelSwitchErrorHook attaches the downstream hook a SetModel
// failure forwards to (the daemon passes its
// emitTurnsExtModelSwitchError). Call it once at startup. A nil hook
// detaches: failures then only log, as before.
func (d *Driver) AttachModelSwitchErrorHook(hook func(agentID, model, reason string)) {
	d.turnsExtMu.Lock()
	defer d.turnsExtMu.Unlock()
	d.modelSwitchErrorHook = hook
}

// AttachRoutineThreadTurnHook attaches the downstream hook a routine
// thread-turn completion forwards to (the daemon passes its
// emitTurnsExtRoutineThreadTurn). Call it once at startup. A nil
// hook detaches: routine completions then ride the plain
// turn-completed event only.
func (d *Driver) AttachRoutineThreadTurnHook(hook func(ev Event, taskID string)) {
	d.turnsExtMu.Lock()
	defer d.turnsExtMu.Unlock()
	d.routineThreadTurnHook = hook
}

// emitTurnsExtModelSwitchError reports one failed SetModel apply to
// the attached hook. The failure never blocks or fails the turn
// (parity with the existing log-only behaviour); the hook owns the
// wire truncation and the peer capability gate. The hook runs
// without turnsExtMu held, so an emitter that logs or sends on the
// bridge can never deadlock a concurrent attach.
func (d *Driver) emitTurnsExtModelSwitchError(agentID, model string, err error) {
	if err == nil {
		return
	}
	d.turnsExtMu.Lock()
	hook := d.modelSwitchErrorHook
	d.turnsExtMu.Unlock()
	if hook != nil {
		hook(agentID, model, err.Error())
	}
}

// observeTurnsExtRoutineThreadTurn is the routine-thread-turn-v1
// producer decision, mirroring the Bun tasks layer
// (agent-tasks.ts turn-completed case): a completion announces a
// thread-turn wrapper only when the turn belongs to a task thread
// and the final was announced (!quiet). The Go equivalents: the
// completion must be a routine turn (ev.Routine — Execute sets it
// for scheduled and manual runs), must not be quiet (scheduled runs
// stay silent, exactly like Bun's announced = !quiet), and its
// thread must resolve to a task registry row (strict lookup, no
// fallback). The downstream hook (daemon) builds the pin event and
// applies the per-peer capability gate.
func (d *Driver) observeTurnsExtRoutineThreadTurn(ev Event) {
	if ev.Type != "turn-completed" || !ev.Routine || ev.Quiet {
		return
	}
	resolver, ok := d.store.(turnsExtTaskResolver)
	if !ok {
		return
	}
	taskID, found, err := resolver.TurnsExtTaskIDForThread(context.Background(), ev.ThreadID)
	if err != nil || !found {
		return
	}
	d.turnsExtMu.Lock()
	hook := d.routineThreadTurnHook
	d.turnsExtMu.Unlock()
	if hook != nil {
		hook(ev, taskID)
	}
}
