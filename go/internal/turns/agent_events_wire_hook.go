package turns

import (
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Agent-events wire hook (lane agent_events_wire): makes the
// tracker from agent_events.go reachable from the one ACP sink
// the driver already multiplexes, without editing that sink from
// this lane. Two composable pieces:
//
//   - ObserveAgentEventsToolCall is the drop-in for the current
//     `d.foldToolCall(rec, upd)` line in uiBlockToolCallSink
//     (uiblocks_ext.go:185): it runs the existing subagent fold
//     FIRST and the agent-events tracker SECOND, in that order,
//     on the same forwarder goroutine. The ui-block producer
//     branch after it is untouched, so with no tracker attached
//     the sink behaves byte-identically to today (fold only).
//     The coordinator must REPLACE line 185 with this call, not
//     add it after the fold line — otherwise foldToolCall would
//     run twice per update.
//   - WrapAgentEventsToolCallSink is the same composition for
//     callers that hold a bare ACP feed instead of a turnRecord
//     (tests, alternate sinks): the wrapped base sink runs first,
//     then the tracker observes, then the hook broadcasts.
//     Quiet feeds still fold tracker state but emit nothing
//     (the driver chunk convention, agent_events.go).
//
// The broadcast side is turns.AgentEventsWiring (below): it
// attaches tracker + hook to the Driver and announces
// agent-activity through teamapi.WithAgentEventCapabilities —
// only with a real emitter behind the hook. The emitter is the
// remote glue's EmitMapForPeers behind the teamapi adapter
// interface (this package cannot import remote: remote imports
// turns). See docs/lanes/agent_events_wire.md for the exact
// coordinator lines; nothing announces until they land.

// ObserveAgentEventsToolCall folds one ACP tool-call update
// through the subagent fold and then the agent-events tracker
// (whose derived turn-progress events go to the attached hook).
// Nil driver/record are no-ops, matching foldToolCall. Safe for
// concurrent use like the sink it replaces: the fold serializes
// on subagentState, the tracker on its own mutex, and the hook
// runs lock-free on the caller's (forwarder) goroutine.
func (d *Driver) ObserveAgentEventsToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	d.foldToolCall(rec, upd)
	d.observeAgentEventsToolCall(rec, upd)
}

// AgentEventsToolCallFeed is one ACP tool-call observation tagged
// with its turn identity — the shape a bare ACP client sink sees
// before a turnRecord exists.
type AgentEventsToolCallFeed func(agentID, threadID, turnID string, upd acp.ToolCallUpdate)

// WrapAgentEventsToolCallSink composes base and the tracker: for
// each update it calls next FIRST (typically the fold, or a fake
// sink in tests), then tracker.Observe, then hook per derived
// event. A nil tracker makes it exactly next; a nil hook (or
// quiet) folds state but broadcasts nothing; a nil now stamps
// with time.Now. The returned feed is safe for concurrent calls
// when next and hook are (the tracker serializes itself).
func WrapAgentEventsToolCallSink(tracker *AgentEventsTracker, hook func(map[string]any), quiet bool, now func() time.Time, next AgentEventsToolCallFeed) AgentEventsToolCallFeed {
	return func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		if next != nil {
			next(agentID, threadID, turnID, upd)
		}
		if tracker == nil {
			return
		}
		stamp := time.Now()
		if now != nil {
			stamp = now()
		}
		events := tracker.Observe(agentID, threadID, turnID, upd, stamp)
		if hook == nil || quiet {
			return
		}
		for _, ev := range events {
			hook(ev.Map())
		}
	}
}

// AgentEventsWiring bundles everything the daemon needs to light
// agent-activity: the Driver to attach to, the tracker (created
// by Attach when nil), and the peer emitter behind the broadcast
// hook. Exactly one emitter source must be set:
//
//   - Emitter: captured now (bridge already built), or
//   - ResolveEmitter: consulted per event (daemon.New builds
//     remoteGlue after the attach points — see the teamapi
//     adapter doc). It must return a true nil, never a typed nil,
//     while the bridge does not exist yet.
//
// Attach is called once at startup. The zero value (or a wiring
// with no driver/emitter source) attaches nothing and announces
// nothing.
type AgentEventsWiring struct {
	Driver         *Driver
	Tracker        *AgentEventsTracker
	Emitter        teamapi.AgentEventsPeerEmitter
	ResolveEmitter func() teamapi.AgentEventsPeerEmitter

	mu sync.Mutex // guards Tracker materialization in Attach
}

// NewAgentEventsWiring builds a wiring around an emitter captured
// now. A nil driver or emitter yields a wiring whose Attach is a
// no-op (returns nil, announces nothing).
func NewAgentEventsWiring(driver *Driver, emitter teamapi.AgentEventsPeerEmitter) *AgentEventsWiring {
	return &AgentEventsWiring{Driver: driver, Emitter: emitter}
}

// CurrentTracker returns the tracker Attach materialized (or the
// preset one), nil before Attach on a fresh wiring.
func (w *AgentEventsWiring) CurrentTracker() *AgentEventsTracker {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Tracker
}

func (w *AgentEventsWiring) hook() func(map[string]any) {
	if w.ResolveEmitter != nil {
		return teamapi.AgentEventsPeerHookFromResolver(w.ResolveEmitter)
	}
	return teamapi.AgentEventsPeerHook(w.Emitter)
}

// Attach wires tracker + broadcast hook into the Driver and then
// announces through router.WithAgentEventCapabilities — in that
// order, so the capability is never announced before the feed
// exists. It returns the capabilities that call announced (the
// daemon logs them).
//
// Announce contract: with no hook (no emitter source, or a
// typed-nil emitter) Attach is a no-op and agent-activity stays
// declared-but-unannounced. With a resolver hook the announce
// happens now and events drop silently until the resolver yields
// a bridge. The snapshot-side capabilities (agent-background-work
// -v1, agent-plan-steps-v1) are NOT announced here: BackgroundFeed
// reports the live tracker, but no SnapshotSink is passed — they
// stay gated until a runtime-snapshot producer exists (see
// teamapi/agent_events.go).
func (w *AgentEventsWiring) Attach(router *teamapi.Router, store teamapi.Store) []string {
	if w == nil || w.Driver == nil || router == nil {
		return nil
	}
	hook := w.hook()
	if hook == nil {
		return nil
	}
	w.mu.Lock()
	if w.Tracker == nil {
		w.Tracker = NewAgentEventsTracker()
	}
	tracker := w.Tracker
	w.mu.Unlock()

	w.Driver.AttachAgentEventsTracker(tracker)
	w.Driver.AttachAgentEventsHook(hook)
	return router.WithAgentEventCapabilities(teamapi.AgentEventsDeps{
		Store:          store,
		ActivityHook:   hook,
		BackgroundFeed: func() bool { return tracker != nil },
	})
}

// AttachAgentEventsWiring is the one-call form of
// NewAgentEventsWiring(...).Attach(...) for coordinators that do
// not need the wiring value afterwards.
func AttachAgentEventsWiring(driver *Driver, router *teamapi.Router, store teamapi.Store, emitter teamapi.AgentEventsPeerEmitter) []string {
	return NewAgentEventsWiring(driver, emitter).Attach(router, store)
}
