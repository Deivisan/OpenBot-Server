package teamapi

import (
	"reflect"
)

// Routine-flows-changed event wiring (lane routines_wire): the
// bridge between the routines_rest OnFlowsChanged seam
// (func(agentIDs []string), fired after a successful flow mutation)
// and the remote fan-out (remote.Glue.EmitMap, daemon/events.go).
//
// Why an interface instead of *remote.Glue: remote imports this
// package, so teamapi cannot import remote back. *remote.Glue
// satisfies RoutinesWireEmitter structurally; the coordinator
// passes it (or a resolver returning it) from daemon code.
//
// Late-glue problem this solves: in daemon.New the capability
// attaches run BEFORE remoteGlue is built, so a hook capturing the
// glue value at attach time would capture nil forever. The resolver
// variants consult the glue per event (events before the bridge
// exists have no authenticated peers to miss, so they only log),
// exactly like AgentEventsPeerHookFromResolver and the
// emitRoutinesChanged method in daemon/events.go.
//
// The daemon-side method the coordinator adds (see
// docs/lanes/routines_wire.md) is a thin wrapper over
// RoutinesWireEmitRoutineFlowsChangedFromResolver: this file owns
// the wire shape, the id validation and the per-agent fan-out, so
// no event logic lives in the shared daemon files.

// RoutinesWireRoutineFlowsChangedType is the wire event type
// (`routine-flows-changed`, routine-flows-v1).
const RoutinesWireRoutineFlowsChangedType = "routine-flows-changed"

// RoutinesWireRoutineFlowsChangedEvent is the pure projector for
// one flows-changed event: {type, agentId, botId} for a valid agent
// id (non-empty, at most 128 UTF-16 units — the skills-events bound
// the routines-changed event uses). The second return is false for
// an invalid id (no event is built). botId rides along because the
// frozen v1 codec validates it while live consumers read agentId,
// mirroring routines.NewChangedEvent.
func RoutinesWireRoutineFlowsChangedEvent(agentID string) (map[string]any, bool) {
	if agentID == "" || utf16Len(agentID) > 128 {
		return nil, false
	}
	return map[string]any{
		"type":    RoutinesWireRoutineFlowsChangedType,
		"agentId": agentID,
		"botId":   agentID,
	}, true
}

// RoutinesWireEmitter is the remote fan-out surface the
// flows-changed hook needs. *remote.Glue satisfies it.
type RoutinesWireEmitter interface {
	EmitMap(payload map[string]any)
}

// routinesWireEmitterIsNil reports whether emitter is nil —
// including a typed nil (e.g. a (*remote.Glue)(nil) wrapped in the
// interface, which compares != nil but panics on method call).
func routinesWireEmitterIsNil(emitter RoutinesWireEmitter) bool {
	if emitter == nil {
		return true
	}
	v := reflect.ValueOf(emitter)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func routinesWireLog(logf func(format string, args ...any), format string, args ...any) {
	if logf != nil {
		logf(format, args...)
	}
}

// RoutinesWireEmitRoutineFlowsChanged emits one
// `routine-flows-changed` event per distinct valid agent id through
// emitter and returns how many events were emitted. Invalid ids
// (empty or over 128 UTF-16 units) are logged and dropped, never
// sent. A nil/typed-nil emitter emits nothing: each valid id is
// logged instead (the daemon/events.go no-bridge behavior). A nil
// logf is accepted (logging becomes a no-op).
func RoutinesWireEmitRoutineFlowsChanged(emitter RoutinesWireEmitter, agentIDs []string, logf func(format string, args ...any)) int {
	emitted := 0
	seen := map[string]bool{}
	for _, agentID := range agentIDs {
		if seen[agentID] {
			continue
		}
		seen[agentID] = true
		ev, ok := RoutinesWireRoutineFlowsChangedEvent(agentID)
		if !ok {
			routinesWireLog(logf, "daemon: routine flows changed: invalid agent id")
			continue
		}
		if routinesWireEmitterIsNil(emitter) {
			routinesWireLog(logf, "daemon: routine flows changed agent=%s", agentID)
			continue
		}
		emitter.EmitMap(ev)
		emitted++
	}
	return emitted
}

// RoutinesWireEmitRoutineFlowsChangedFromResolver is
// RoutinesWireEmitRoutineFlowsChanged with the emitter resolved
// once per batch (the daemon's late-built glue: resolve returns
// nil until the bridge exists). A nil resolver behaves like a nil
// emitter (log-only).
func RoutinesWireEmitRoutineFlowsChangedFromResolver(resolve func() RoutinesWireEmitter, agentIDs []string, logf func(format string, args ...any)) int {
	if resolve == nil {
		return RoutinesWireEmitRoutineFlowsChanged(nil, agentIDs, logf)
	}
	return RoutinesWireEmitRoutineFlowsChanged(resolve(), agentIDs, logf)
}

// RoutinesWireOnRoutineFlowsChanged builds the OnFlowsChanged hook
// for RoutinesRestDeps from an emitter captured now — the
// func(agentIDs []string) the routines_rest attach fires after a
// successful flow mutation.
func RoutinesWireOnRoutineFlowsChanged(emitter RoutinesWireEmitter, logf func(format string, args ...any)) func(agentIDs []string) {
	return func(agentIDs []string) {
		RoutinesWireEmitRoutineFlowsChanged(emitter, agentIDs, logf)
	}
}

// RoutinesWireOnRoutineFlowsChangedFromResolver is
// RoutinesWireOnRoutineFlowsChanged with a per-event resolver (the
// late-glue pattern): pass it as OnFlowsChanged when the attach
// runs before the bridge exists. A nil resolver returns a hook
// that only logs.
func RoutinesWireOnRoutineFlowsChangedFromResolver(resolve func() RoutinesWireEmitter, logf func(format string, args ...any)) func(agentIDs []string) {
	return func(agentIDs []string) {
		RoutinesWireEmitRoutineFlowsChangedFromResolver(resolve, agentIDs, logf)
	}
}
