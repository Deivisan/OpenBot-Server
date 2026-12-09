package turns

import (
	"context"
	"reflect"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Per-turn memory-changes stamp (memory-changes-v1, lane
// memory_changes_apply): the driver half of the Bun producer pair.
// Bun stages memory mutations per turn (AgentMemories.handleTool)
// and stamps them at turn end (AgentMemories.finishTurn, called
// from turn-lifecycle with the turn status): only a completed turn
// commits and stamps, a failed/interrupted turn drops its pending
// outcomes. This file is the Go seam for that stamp:
//
//   - every turnRecord begun by beginTurn carries a
//     FeedbackFinalMemoryChangesCollector;
//   - whoever executes a memory mutation inside a turn records the
//     outcome with RecordTurnMemoryChange (by turn id);
//   - finishTurn flushes the collector through the attached
//     FeedbackFinalMemoryChangesWriter (the SQL store in
//     production), which persists the `${turnId}:memory-changes`
//     system row the conversation projection rides on.
//
// Honest scope: no driver-internal staging producer exists in this
// host today — memory tool execution lives outside the driver's
// turn context (daemon MCP bridge / connectors), so nothing calls
// RecordTurnMemoryChange yet and completed turns stamp nothing.
// The seam is real and tested: the first staging producer records
// into it and stamps ride the snapshot with no further driver
// change. Background review passes do not use this path: the
// memory review job stamps its own synthetic review turn through
// teamapi's OnMemoryChanges hook. Records not begun by beginTurn
// (welcome/file turns) carry no collector and record/flush as
// no-ops.

// AttachMemoryChangesWriter wires the per-turn stamp writer (the
// daemon attaches the SQL store at startup, beside the other turn
// hooks). A nil or typed-nil writer detaches: collected outcomes
// are dropped at finishTurn.
func (d *Driver) AttachMemoryChangesWriter(w teamapi.FeedbackFinalMemoryChangesWriter) {
	if d == nil {
		return
	}
	if !memoryChangesWriterPresent(w) {
		w = nil
	}
	d.memoryChangesMu.Lock()
	defer d.memoryChangesMu.Unlock()
	d.memoryChangesWriter = w
}

func (d *Driver) memoryChangesWriterNow() teamapi.FeedbackFinalMemoryChangesWriter {
	if d == nil {
		return nil
	}
	d.memoryChangesMu.Lock()
	defer d.memoryChangesMu.Unlock()
	return d.memoryChangesWriter
}

// memoryChangesWriterPresent reports whether an injected writer is
// really there, including the typed-nil case (a nil *T in an
// interface is not == nil).
func memoryChangesWriterPresent(w teamapi.FeedbackFinalMemoryChangesWriter) bool {
	if w == nil {
		return false
	}
	value := reflect.ValueOf(w)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !value.IsNil()
	default:
		return true
	}
}

// RecordTurnMemoryChange adds one memory outcome to a live turn's
// pending stamp. It reports false when the turn is unknown (never
// begun, or already pruned); a turn without a collector (welcome /
// file turns) accepts the call as a no-op and still reports true —
// the record exists, it just has nowhere to stage.
func (d *Driver) RecordTurnMemoryChange(turnID string, change teamapi.RoutExtConversationMemoryChange) bool {
	if d == nil || turnID == "" {
		return false
	}
	d.mu.Lock()
	rec, ok := d.turns[turnID]
	d.mu.Unlock()
	if !ok || rec == nil {
		return false
	}
	rec.memoryChanges.Record(change)
	return true
}

// flushMemoryChanges persists the turn's stamp at finishTurn,
// mirroring Bun's finishTurn gate: only a completed turn stamps; a
// failed/interrupted turn drops its pending outcomes with the
// record. A flush failure is logged, never fatal to the turn (the
// turn result is already recorded; the collector keeps its
// outcomes so a later retry could re-stamp, but the record is
// pruned at the agent's next turn).
func (d *Driver) flushMemoryChanges(rec *turnRecord, result TurnResult) {
	if d == nil || rec == nil || rec.memoryChanges == nil {
		return
	}
	if result.Status != StatusCompleted || rec.memoryChanges.Len() == 0 {
		return
	}
	writer := d.memoryChangesWriterNow()
	if !memoryChangesWriterPresent(writer) {
		return
	}
	// Background context: the turn context may already be ending
	// (its deadline fired the completion), and the stamp is a
	// short local write that must not die with the turn.
	if err := rec.memoryChanges.Flush(context.Background(), writer, rec.threadID, rec.id); err != nil {
		d.log("turns: memory changes stamp turn=%s agent=%s: %v", rec.id, rec.agentID, err)
	}
}
