package remote

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// Agent-events apply wiring (lane agent_events_apply): the single
// idempotent Attach that lights the agent_events_final producers
// (runtime-snapshot emitter + todowrite plan feed + background
// feed + analytics usage recorder) without editing shared files.
// It lives in this package because only remote imports both turns
// (the Driver) and teamapi (Router/Store) — turns cannot import
// remote (remote imports turns) and teamapi imports neither.
//
// Attach(router, glue, store) does, in order:
//
//  1. ensure a tracker on the Driver (a preset Tracker, else a new
//     one; an already-attached tracker — the daemon's existing
//     AgentEventsWiring — is kept, never replaced);
//  2. arm the snapshot hook on the Driver BEFORE the router attach
//     (arming marks the plan feed live, which the announce gate in
//     teamapi.AttachAgentEventsFinal reads);
//  3. register the analytics usage recorder when the store
//     implements teamapi.AgentEventsFinalUsageRecorder
//     (*SQLStore in production) — first registration wins;
//  4. build snapshot sources from the store roster + Driver state
//     readers and call router.AttachAgentEventsFinal, which
//     announces agent-runtime-snapshots / agent-background-work-v1
//     / agent-plan-steps-v1 only with a wired emitter + live feeds
//     (and agent-error-link-v1 only with an injected source —
//     never injected here: this host has no error-link producer);
//  5. register the runtime-snapshot-request handler on the glue.
//
// The glue is resolved lazily (daemon.New builds remoteGlue after
// the attach points): pass it now, preset ResolveGlue, or call
// AttachGlue once NewGlue returns. Attach is idempotent: once an
// emitter was built, later calls return the cached attachment
// untouched. With no transport source at all (nil glue, no
// resolver, no Emitter/Unicast field) nothing is announced and
// the call stays retryable — the emitter is only built when a
// real fan-out or unicast exists. Coordinator lines: see
// docs/lanes/agent_events_apply.md.

// AgentEventsApplyWiring bundles the Driver, the optional preset
// tracker/emitter/unicast/context seams and the late glue
// resolver. The zero value (or a wiring with nil Driver) attaches
// nothing. Exactly the transport sources are optional inputs;
// production wiring sets Driver + ResolveGlue and passes the
// store to Attach.
type AgentEventsApplyWiring struct {
	Driver      *turns.Driver
	Tracker     *turns.AgentEventsTracker // preset; used only when the Driver has none
	ResolveGlue func() *Glue              // late glue (daemon builds it after attaches)
	Emitter     teamapi.AgentEventsPeerEmitter
	Unicast     func(peerID string, payload map[string]any) bool
	Context     func() context.Context // lifecycle ctx for hook/request emits; nil = glue ctx, else Background
	Logf        func(format string, args ...any)

	attachMu sync.Mutex // serializes Attach
	emitter  atomic.Pointer[teamapi.AgentEventsFinalSnapshotEmitter]

	mu          sync.Mutex // guards glue, handlerGlue, attached, announced
	glue        *Glue
	handlerGlue *Glue
	attached    bool
	announced   []string
}

// AgentEventsApplyAttachment is the Attach result: the emitter the
// coordinator wires into the turn-completed hook (or reuse
// EmitSnapshot), plus the capabilities the attach announced.
type AgentEventsApplyAttachment struct {
	Announced []string
	Emitter   *teamapi.AgentEventsFinalSnapshotEmitter
}

// NewAgentEventsApplyWiring builds a wiring around a Driver. A nil
// driver yields a wiring whose Attach is a no-op.
func NewAgentEventsApplyWiring(driver *turns.Driver) *AgentEventsApplyWiring {
	return &AgentEventsApplyWiring{Driver: driver}
}

// agentEventsApplyEmitterIsNil probes an emitter interface value
// for the typed-nil trap (a (*Glue)(nil) boxed in the interface
// is != nil but would panic on use).
func agentEventsApplyEmitterIsNil(emitter teamapi.AgentEventsPeerEmitter) bool {
	if emitter == nil {
		return true
	}
	v := reflect.ValueOf(emitter)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func (w *AgentEventsApplyWiring) logf(format string, args ...any) {
	if w != nil && w.Logf != nil {
		w.Logf(format, args...)
	}
}

// resolveGlue returns the captured glue, else the resolver's
// (cached once non-nil). It returns a true nil *Glue while the
// bridge does not exist yet.
func (w *AgentEventsApplyWiring) resolveGlue() *Glue {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	glue := w.glue
	w.mu.Unlock()
	if glue != nil {
		return glue
	}
	if w.ResolveGlue == nil {
		return nil
	}
	glue = w.ResolveGlue()
	if glue == nil {
		return nil
	}
	w.mu.Lock()
	if w.glue == nil {
		w.glue = glue
	}
	w.mu.Unlock()
	return glue
}

// resolveEmitter is the adapter's live lookup: the preset Emitter
// wins, then the resolved glue; nil (true nil interface) while no
// transport exists. Events simply drop until then — the announce
// already happened against a guaranteed transport source.
func (w *AgentEventsApplyWiring) resolveEmitter() teamapi.AgentEventsPeerEmitter {
	if w == nil {
		return nil
	}
	if !agentEventsApplyEmitterIsNil(w.Emitter) {
		return w.Emitter
	}
	if glue := w.resolveGlue(); glue != nil {
		return glue
	}
	return nil
}

// agentEventsApplyEmitterAdapter resolves the late-built glue at
// call time (the daemon.New precedent from AgentEventsWiring).
type agentEventsApplyEmitterAdapter struct {
	resolve func() teamapi.AgentEventsPeerEmitter
}

func (a agentEventsApplyEmitterAdapter) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	if a.resolve == nil {
		return
	}
	if emitter := a.resolve(); !agentEventsApplyEmitterIsNil(emitter) {
		emitter.EmitMapForPeers(payload, project)
	}
}

var (
	_ teamapi.AgentEventsPeerEmitter = agentEventsApplyEmitterAdapter{}
	_ teamapi.AgentEventsPeerEmitter = (*Glue)(nil)
)

// context returns the lifecycle context for snapshot builds:
// the preset Context func, else the resolved glue's context,
// else Background (the entry point of last resort — the ACP
// forwarder and the bridge event path carry no request context
// for these emits).
func (w *AgentEventsApplyWiring) context() context.Context {
	if w != nil && w.Context != nil {
		if ctx := w.Context(); ctx != nil {
			return ctx
		}
	}
	if glue := w.resolveGlue(); glue != nil && glue.ctx != nil {
		return glue.ctx
	}
	return context.Background()
}

// SnapshotHook returns the func() the Driver's plan-change hook
// invokes (armed by Attach; usable standalone in tests/alternate
// sinks). It emits through the built emitter and is a no-op
// until Attach built one.
func (w *AgentEventsApplyWiring) SnapshotHook() func() {
	return func() {
		w.EmitSnapshot(w.context())
	}
}

// EmitSnapshot builds one runtime-snapshot and broadcasts it to
// claiming peers (the coordinator calls it on turn-completed,
// next to the glue's EmitTurnEvent). False when no emitter was
// built (Attach has not run with a transport source) or the
// build failed (logged by the emitter without payload content).
func (w *AgentEventsApplyWiring) EmitSnapshot(ctx context.Context) bool {
	if w == nil {
		return false
	}
	emitter := w.emitter.Load()
	if emitter == nil {
		return false
	}
	if ctx == nil {
		ctx = w.context()
	}
	return emitter.Emit(ctx)
}

// HandleSnapshotRequest serves one runtime-snapshot-request for
// one peer (claim gate inside the teamapi emitter). It is the
// handler registered on the glue by Attach/AttachGlue.
func (w *AgentEventsApplyWiring) HandleSnapshotRequest(ctx context.Context, peerID string, peer teamapi.PeerContext) bool {
	if w == nil {
		return false
	}
	emitter := w.emitter.Load()
	if emitter == nil {
		return false
	}
	if ctx == nil {
		ctx = w.context()
	}
	return emitter.HandleRequest(ctx, peerID, peer)
}

func (w *AgentEventsApplyWiring) snapshotRequestHandler() func(peerID string, peer teamapi.PeerContext) bool {
	return func(peerID string, peer teamapi.PeerContext) bool {
		return w.HandleSnapshotRequest(w.context(), peerID, peer)
	}
}

// wireHandler registers the request handler on glue once per
// distinct glue value. Safe to call repeatedly.
func (w *AgentEventsApplyWiring) wireHandler(glue *Glue) {
	if w == nil || glue == nil {
		return
	}
	w.mu.Lock()
	if w.handlerGlue == glue {
		w.mu.Unlock()
		return
	}
	w.handlerGlue = glue
	w.glue = glue
	w.mu.Unlock()
	glue.SetSnapshotRequestHandler(w.snapshotRequestHandler())
}

// AttachGlue captures a late-built glue and registers the
// runtime-snapshot-request handler on it (the coordinator calls
// it right after remote.NewGlue; the handler no-ops until Attach
// built the emitter). It reports whether this call newly wired
// that glue (handler registration or capture).
func (w *AgentEventsApplyWiring) AttachGlue(glue *Glue) bool {
	if w == nil || glue == nil {
		return false
	}
	w.mu.Lock()
	changed := w.glue != glue || w.handlerGlue != glue
	w.mu.Unlock()
	if !changed {
		return false
	}
	w.wireHandler(glue)
	return true
}

// Announced returns a copy of the capabilities the successful
// Attach announced (nil before).
func (w *AgentEventsApplyWiring) Announced() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.announced...)
}

// Attach wires tracker + snapshot hook + usage recorder into the
// Driver, mounts the snapshot sources and calls
// router.AttachAgentEventsFinal — in that order, so no capability
// is announced before its feed exists — then registers the
// snapshot-request handler on the resolved glue. announce gate:
// agent-runtime-snapshots / agent-background-work-v1 /
// agent-plan-steps-v1 are announced only when a transport source
// exists AND the roster source is present AND the respective
// feed is live (the teamapi gate); agent-error-link-v1 is never
// announced here (no producer on this host).
//
// Idempotent: once an emitter was built, later calls return the
// cached attachment (same Announced, same Emitter) and touch
// nothing. A call with no transport source returns the (empty)
// attachment uncached, so AttachGlue + Attach retries cleanly.
func (w *AgentEventsApplyWiring) Attach(router *teamapi.Router, glue *Glue, store teamapi.Store) AgentEventsApplyAttachment {
	if w == nil || w.Driver == nil || router == nil {
		return AgentEventsApplyAttachment{}
	}
	w.attachMu.Lock()
	defer w.attachMu.Unlock()

	w.mu.Lock()
	attached := w.attached
	cached := append([]string(nil), w.announced...)
	w.mu.Unlock()
	if attached {
		return AgentEventsApplyAttachment{Announced: cached, Emitter: w.emitter.Load()}
	}

	// Resolve the glue for this call: explicit param wins, then a
	// previously captured/resolved one.
	if glue != nil {
		w.mu.Lock()
		w.glue = glue
		w.mu.Unlock()
	} else {
		glue = w.resolveGlue()
	}

	// 1. Tracker: keep the Driver's existing one (daemon wiring);
	//    install the preset or a fresh one only when absent.
	if !w.Driver.AgentEventsFinalBackgroundFeedLive() {
		tracker := w.Tracker
		if tracker == nil {
			tracker = turns.NewAgentEventsTracker()
		}
		w.Driver.AttachAgentEventsTracker(tracker)
	}

	// 2. Snapshot hook BEFORE the router attach: a non-nil hook
	//    marks the plan feed live for the announce gate, and the
	//    closure resolves the emitter at fire time.
	w.Driver.AttachAgentEventsFinalSnapshotHook(w.SnapshotHook())

	// 3. Analytics recorder from the store (first registration
	//    wins; stores without the writer seam leave it a no-op).
	if store != nil {
		if recorder, ok := store.(teamapi.AgentEventsFinalUsageRecorder); ok {
			w.Driver.AttachAgentEventsApplyUsageRecorder(recorder)
		}
	}

	// 4. Sources: store roster/latest + Driver state readers.
	var sqlStore *teamapi.SQLStore
	if concrete, ok := store.(*teamapi.SQLStore); ok && concrete != nil {
		sqlStore = concrete
	}
	sources := teamapi.AgentEventsFinalSourcesFromStore(sqlStore)
	sources.ActiveTurns = w.Driver.AgentEventsFinalActiveTurns
	sources.FailedTurns = w.Driver.AgentEventsFinalFailedTurns
	sources.SubagentTurns = w.Driver.AgentEventsFinalSubagentTurns
	sources.WorkItems = w.Driver.AgentEventsFinalWorkItems
	sources.BackgroundWork = w.Driver.AgentEventsFinalBackgroundWork
	sources.PlanSteps = w.Driver.AgentEventsFinalPlanSteps
	sources.Pending = w.Driver

	// Transport gate: build the emitter deps only with a real
	// fan-out/unicast source behind them. The glue-backed unicast
	// is passed only when a glue source exists; with a bare
	// preset Emitter the request handler falls back to broadcast.
	hasGlueSource := glue != nil || w.ResolveGlue != nil
	transportReady := hasGlueSource || !agentEventsApplyEmitterIsNil(w.Emitter) || w.Unicast != nil
	var emitterDep teamapi.AgentEventsPeerEmitter
	var unicastDep func(peerID string, payload map[string]any) bool
	if transportReady {
		emitterDep = agentEventsApplyEmitterAdapter{resolve: w.resolveEmitter}
		switch {
		case w.Unicast != nil:
			unicastDep = w.Unicast
		case hasGlueSource:
			unicastDep = func(peerID string, payload map[string]any) bool {
				resolved := w.resolveGlue()
				if resolved == nil {
					return false
				}
				resolved.EmitMapToPeer(peerID, payload)
				return true
			}
		}
	}

	attachment := router.AttachAgentEventsFinal(teamapi.AgentEventsFinalDeps{
		Store:          store,
		Sources:        sources,
		Emitter:        emitterDep,
		Unicast:        unicastDep,
		BackgroundFeed: w.Driver.AgentEventsFinalBackgroundFeedLive,
		PlanFeed:       w.Driver.AgentEventsFinalPlanFeedLive,
		// ErrorLinkSource deliberately nil: no producer on this
		// host (opencode flavor has no link harness; see
		// teamapi.AgentEventsFinalAccountLink).
		Logf: w.Logf,
	})

	// 5. Publish the emitter, then wire the request handler on
	//    the resolved glue (handler no-ops until emitter set —
	//    set it first so a racing request never sees a wired
	//    handler without an emitter... the reverse order is also
	//    safe because HandleSnapshotRequest guards on the
	//    atomic; publish-first keeps the invariant simple).
	if attachment.Emitter != nil {
		w.emitter.Store(attachment.Emitter)
		w.mu.Lock()
		w.attached = true
		w.announced = append([]string(nil), attachment.Announced...)
		w.mu.Unlock()
		w.logf("remote: agent events apply attached: %v", attachment.Announced)
	}
	if resolved := w.resolveGlue(); resolved != nil {
		w.wireHandler(resolved)
	}

	return AgentEventsApplyAttachment{
		Announced: append([]string(nil), attachment.Announced...),
		Emitter:   attachment.Emitter,
	}
}
