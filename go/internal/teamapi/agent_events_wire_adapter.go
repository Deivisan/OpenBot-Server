package teamapi

import (
	"reflect"
)

// Agent-events wire adapter (lane agent_events_wire): the bridge
// between the turns tracker (turns/agent_events.go, which derives
// Bun-shaped turn-progress maps) and the remote fan-out
// (remote.Glue.EmitMapForPeers, remote/events.go:53). This file
// only adapts signatures — the per-peer gate itself is the existing
// AgentEventsProjectTurnProgressForPeer. Nothing here announces a
// capability: WithAgentEventCapabilities announces agent-activity
// only when the hook built here is non-nil AND the coordinator
// attached the tracker (turns.AgentEventsWiring.Attach).
//
// Why an interface instead of *remote.Glue: remote imports this
// package, so teamapi cannot import remote back. *remote.Glue
// satisfies AgentEventsPeerEmitter structurally; the coordinator
// passes it (or a resolver returning it) from daemon.go.
//
// Late-glue problem this solves: in daemon.New the turn driver and
// the capability attaches run BEFORE remoteGlue is built (it needs
// Config.Account and the files store). A hook capturing the glue
// value at attach time would capture nil forever. The lazy hook
// (AgentEventsPeerHookFromResolver) resolves the emitter per
// event, exactly like the emitAgentEvents closure the agent_events
// lane sketched for daemon.go — events before the bridge exists
// have no authenticated peers to miss, so dropping them is safe.

// AgentEventsPeerEmitter is the remote fan-out surface the
// turn-progress hook needs. *remote.Glue satisfies it.
type AgentEventsPeerEmitter interface {
	EmitMapForPeers(payload map[string]any, project func(map[string]any, PeerContext) map[string]any)
}

// agentEventsEmitterIsNil reports whether emitter is nil —
// including a typed nil (e.g. a (*remote.Glue)(nil) wrapped in the
// interface, which compares != nil but panics on method call).
func agentEventsEmitterIsNil(emitter AgentEventsPeerEmitter) bool {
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

// AgentEventsEmitForPeers forwards one tracker event to every
// authenticated peer through emitter, projecting per peer with
// AgentEventsProjectTurnProgressForPeer (turn-progress requires
// the agent-activity claim; other payloads pass through). It
// reports false — and emits nothing — when emitter is nil/typed-nil
// or the payload is nil.
func AgentEventsEmitForPeers(emitter AgentEventsPeerEmitter, ev map[string]any) bool {
	if agentEventsEmitterIsNil(emitter) || ev == nil {
		return false
	}
	emitter.EmitMapForPeers(ev, AgentEventsProjectTurnProgressForPeer)
	return true
}

// AgentEventsPeerHook builds the broadcast hook the turns tracker
// forwards turn-progress maps to, from an emitter captured now.
// A nil (or typed-nil) emitter returns a nil hook: that is the
// signal WithAgentEventCapabilities reads to keep agent-activity
// unannounced, so callers must not wrap the result in a non-nil
// closure of their own. Prefer AgentEventsPeerHookFromResolver
// when the bridge is built after the attach point (daemon.New).
func AgentEventsPeerHook(emitter AgentEventsPeerEmitter) func(map[string]any) {
	if agentEventsEmitterIsNil(emitter) {
		return nil
	}
	return func(ev map[string]any) {
		AgentEventsEmitForPeers(emitter, ev)
	}
}

// AgentEventsPeerHookFromResolver builds the hook from a resolver
// consulted on every event (the daemon's late-built remote glue:
// resolve returns nil until the bridge exists, then the glue; a
// typed nil must never be returned — guard in the resolver, as
// the daemon snippet in docs/lanes/agent_events_wire.md does). A
// nil resolver returns a nil hook (no announce). A non-nil
// resolver returns a non-nil hook even while it currently
// resolves nil: the announce claim is "tracker + hook wired",
// and events simply drop until the bridge appears.
func AgentEventsPeerHookFromResolver(resolve func() AgentEventsPeerEmitter) func(map[string]any) {
	if resolve == nil {
		return nil
	}
	return func(ev map[string]any) {
		AgentEventsEmitForPeers(resolve(), ev)
	}
}
