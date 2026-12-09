package teamapi

import (
	"context"
)

// Agent-event capabilities (lane agent_events): the consolidated
// decision + attach point for the eight event-only agent
// capabilities the parity inventory (§6 agents, §10.10) still
// listed as MISSING or undecided — agent-activity,
// agent-background-work-v1, agent-create-operation-v1,
// agent-error-link-v1, agent-plan-steps-v1, agent-welcome-v1,
// agent-runtime-snapshots and agent-analytics. Entry point:
// WithAgentEventCapabilities (the established With* pattern —
// ensure the manifest def idempotently, announce ONLY with a real
// producer wired). The turns half of the producers lives in
// turns/agent_events.go (the ACP-fed tracker); this file owns the
// gates and the per-peer encode projections.
//
// Per-capability ruling at the fork pin (5221b9a222), with the
// activation condition for each (evidence in
// docs/lanes/agent_events.md):
//
//   - agent-activity: DESTRAVED by the turns tracker — it folds
//     the real ACP tool_call stream (the same feed the subagent
//     fold and ui-blocks consume) into Bun-shaped turn-progress
//     events (#emitTurnProgress, turn-lifecycle.ts:4902). Announced
//     here only when deps.ActivityHook is wired (the coordinator
//     wires tracker + hook together; a hook without the tracker
//     emits nothing and must never be passed alone).
//   - agent-runtime-snapshots: still NO producer — the daemon
//     emits no runtime-snapshot events (daemon.go usage comment)
//     and the sync bridge leaves runtime-snapshot-request to other
//     transports. Announced only when deps.SnapshotSink is wired
//     to a real snapshot producer; the coordinator does not wire
//     it today.
//   - agent-background-work-v1: the tracker records real entries
//     from ACP background-launch signals (the ones the subagent
//     fold keys on), but they ride the runtime-snapshot event, so
//     announcing requires BOTH the snapshot sink AND a live
//     background feed (deps.BackgroundFeed). Without the snapshot
//     transport the entries have nowhere to go.
//   - agent-plan-steps-v1: NO plan producer exists in this host
//     (no plan itemType message, no ACP plan kind), so the pure
//     builder + tracker slot ship unannounced. Announced only
//     with the snapshot sink AND deps.PlanFeed wired — nothing
//     supplies a PlanFeed today.
//   - agent-error-link-v1: the Bun link source is a provider
//     notification `link` param restricted to accounts.google.com
//     (Codex sign-in, turn-lifecycle.ts:294); this opencode-only
//     host never produces one. The pure projection
//     (AgentExtWithErrorLinkForPeer) ships since agent_ext; here
//     it is gated on deps.ErrorLinkSource, which nothing wires.
//   - agent-create-operation-v1: decoder + dedupe registry live
//     in agent_ext.go (pure, tested); there is still no
//     POST /v1/agents creation route or producer on this host.
//     Announced only with deps.CreateProducer AND a live create
//     handler (the agent_tail_caps.go:892 gate, mirrored).
//   - agent-welcome-v1: producer (turns DeliverWelcome) and peer
//     projections exist; no agent-creation caller delivers
//     welcomes yet. Delegates to WithAgentWelcome (which also
//     flips queue-welcome-v1) only when deps.WelcomeDriver is
//     set — the coordinator passes one only together with the
//     creation caller.
//   - agent-analytics: already announced by WithAnalyticsExt
//     (route + SQLStore producer, gated on the v15 schema). This
//     attach only re-checks the same gate so a coordinator that
//     wires the route by any path gets the identical ruling; it
//     never announces without the schema and the served route.
//
// Announce rule (repo invariant): a capability is announced only
// when its producer is real and its behavior is covered by
// hermetic tests. Call WithAgentEventCapabilities once at startup
// AFTER the attaches that own the routes it re-checks
// (WithAnalyticsExt) and after WithWelcomeNaming. Idempotent: a
// second call re-decides the same announcements (announcing an
// already-announced capability leaves it announced). It returns
// the capability names THIS call announced (welcome entries come
// from the WithAgentWelcome delegate), for the daemon to log.

// AgentEventsDeps is everything WithAgentEventCapabilities needs.
// Every field is optional; a nil producer claim keeps its
// capability(s) declared-but-unannounced. Store answers the
// agent-analytics schema gate (the AnalyticsExtStore seam).
//
// ActivityHook is the broadcast hook the turns tracker forwards
// turn-progress events to (the daemon's remote-glue closure). It
// is the producer claim behind agent-activity: pass it ONLY
// together with turns.AttachAgentEventsTracker. SnapshotSink is
// the runtime-snapshot fan-out sink (one real snapshot event per
// call); pass it ONLY when a real snapshot producer emits.
// BackgroundFeed/PlanFeed report that the corresponding turns
// feed is live (coordinator closures over the tracker); they gate
// the two snapshot side projections together with SnapshotSink.
// ErrorLinkSource supplies the https link an error event should
// carry; nothing in this host supplies one today. CreateProducer
// is the agent-creation seam (agent_tail_caps.go) — announced
// only with a served POST /v1/agents handler too. WelcomeDriver
// delegates to WithAgentWelcome (pass only with the creation
// caller).
type AgentEventsDeps struct {
	Store Store

	ActivityHook    func(event map[string]any)
	SnapshotSink    func(event map[string]any)
	BackgroundFeed  func() bool
	PlanFeed        func() bool
	ErrorLinkSource func() (string, bool)

	CreateProducer AgentTailCreateProducer
	WelcomeDriver  AgentWelcomeDriver
}

// AgentEventsBackgroundEntry is one wire-shaped backgroundWork
// row of a runtime-snapshot source (the keys the
// agent-background-work-v1 codec picks: botId, taskId, since).
// TaskID nil is the Bun own-chat null.
type AgentEventsBackgroundEntry struct {
	BotID  string  `json:"botId"`
	TaskID *string `json:"taskId"`
	Since  int64   `json:"since"`
}

// AgentEventsPlanStepEntry is one wire-shaped planSteps row of a
// runtime-snapshot source (botId, turnId, current, total).
type AgentEventsPlanStepEntry struct {
	BotID   string `json:"botId"`
	TurnID  string `json:"turnId"`
	Current int    `json:"current"`
	Total   int    `json:"total"`
}

// AgentEventsBackgroundSource builds the source record the
// background-work transformer reads backgroundWork from:
// {snapshot:{backgroundWork:[{botId,taskId,since}]}}. Entries are
// copied, never aliased.
func AgentEventsBackgroundSource(entries []AgentEventsBackgroundEntry) map[string]any {
	rows := make([]any, 0, len(entries))
	for _, e := range entries {
		var taskID any
		if e.TaskID != nil {
			taskID = *e.TaskID
		}
		rows = append(rows, map[string]any{
			"botId": e.BotID, "taskId": taskID, "since": e.Since,
		})
	}
	return map[string]any{
		"type":     "runtime-snapshot",
		"snapshot": map[string]any{"backgroundWork": rows},
	}
}

// AgentEventsPlanStepsSource builds the source record the
// plan-steps transformer reads planSteps from:
// {snapshot:{planSteps:[{botId,turnId,current,total}]}}.
func AgentEventsPlanStepsSource(entries []AgentEventsPlanStepEntry) map[string]any {
	rows := make([]any, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, map[string]any{
			"botId": e.BotID, "turnId": e.TurnID,
			"current": e.Current, "total": e.Total,
		})
	}
	return map[string]any{
		"type":     "runtime-snapshot",
		"snapshot": map[string]any{"planSteps": rows},
	}
}

// agentEventsPeerHas reports whether the peer explicitly claimed
// the capability. Unlike the codec transformers' nil-capabilities
// legacy branch (AgentExtWithRuntimeSnapshotBackgroundWorkForPeer
// applies the projection when capabilities is nil), the peer wire
// always negotiates a list, so a missing claim — nil list
// included — means the field must not be projected.
func agentEventsPeerHas(peer PeerContext, name string) bool {
	for _, claimed := range peer.Capabilities {
		if claimed == name {
			return true
		}
	}
	return false
}

// AgentEventsWithSnapshotBackgroundWorkForPeer projects the
// backgroundWork rows of a runtime-snapshot event for one peer
// (agent-background-work-v1): claiming peers get the filtered
// sending-mode entries, others get the event unchanged.
func AgentEventsWithSnapshotBackgroundWorkForPeer(projected, source any, peer PeerContext) (any, error) {
	if !agentEventsPeerHas(peer, AgentExtBackgroundWorkCapability) {
		return projected, nil
	}
	return AgentExtWithRuntimeSnapshotBackgroundWork(projected, source, true)
}

// AgentEventsWithSnapshotPlanStepsForPeer is the plan-steps twin
// (agent-plan-steps-v1).
func AgentEventsWithSnapshotPlanStepsForPeer(projected, source any, peer PeerContext) (any, error) {
	if !agentEventsPeerHas(peer, AgentExtPlanStepsCapability) {
		return projected, nil
	}
	return AgentExtWithRuntimeSnapshotPlanSteps(projected, source, true)
}

// AgentEventsApplyErrorLink stamps a sourced link onto a
// projected error event (agent-error-link-v1): ok=false (no
// source value) passes the event through; a present link goes
// through the strict transformer in sending mode (invalid links
// drop silently, exactly like the Bun wire).
func AgentEventsApplyErrorLink(projected any, link string, ok bool) (any, error) {
	if !ok {
		return projected, nil
	}
	source := map[string]any{"type": "error", "link": link}
	return AgentExtWithErrorLink(projected, source, true)
}

// AgentEventsProjectTurnProgressForPeer is the per-peer fan-out
// projection for turn-progress events (the Bun event gate,
// team-api-server.ts:4242: turn-progress requires the
// agent-activity claim). A peer that did not claim it gets nil
// (dropped); claiming peers and non-turn-progress payloads pass
// through unchanged. The daemon wires it through
// Glue.EmitMapForPeers so non-claiming peers never see the event.
func AgentEventsProjectTurnProgressForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload["type"] != "turn-progress" {
		return payload
	}
	if !agentEventsPeerHas(peer, AgentActivityCapability) {
		return nil
	}
	return payload
}

// AgentEventsWithErrorLinkForPeer projects the error link for one
// peer: only a peer that claimed agent-error-link-v1 receives it.
func AgentEventsWithErrorLinkForPeer(projected, source any, peer PeerContext) (any, error) {
	if !agentEventsPeerHas(peer, AgentExtErrorLinkCapability) {
		return projected, nil
	}
	return AgentExtWithErrorLink(projected, source, true)
}

// WithAgentEventCapabilities ensures the manifest entries of the
// eight lane capabilities, delegates the welcome pair to
// WithAgentWelcome when a driver is supplied, and announces each
// capability whose producer claim is complete (see the file
// header for the per-capability gate). It returns the capability
// names this call announced, for the daemon to log.
func (r *Router) WithAgentEventCapabilities(deps AgentEventsDeps) []string {
	// agent-analytics schema gate (computed before the lock, like
	// WithAnalyticsExt / WithAgentTailCapabilities).
	analyticsReady := false
	if seam, ok := deps.Store.(AnalyticsExtStore); ok && seam != nil {
		if present, err := seam.AnalyticsExtSchemaPresent(context.Background()); err == nil && present {
			analyticsReady = true
		}
	}

	// Welcome delegation (locks internally): announces
	// agent-welcome-v1 and queue-welcome-v1 only with a driver —
	// the coordinator passes one only together with the creation
	// caller (see the file header).
	var welcomeAnnounced []string
	if deps.WelcomeDriver != nil {
		welcomeAnnounced = r.WithAgentWelcome(deps.WelcomeDriver)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	routeServed := func(method, pattern string) bool {
		route, _, _ := r.lookupLocked(method, pattern)
		return route.Pattern != "" && route.Handler != nil
	}

	// --- agent-activity (turns tracker + hook) -----------------------
	r.ensureCapabilityDefLocked(AgentActivityCapability, nil)
	if deps.ActivityHook != nil {
		announce(AgentActivityCapability)
	}

	// --- agent-runtime-snapshots (snapshot producer) -----------------
	r.ensureCapabilityDefLocked(AgentRuntimeSnapshotsCapability, nil)
	if deps.SnapshotSink != nil {
		announce(AgentRuntimeSnapshotsCapability)
	}

	// --- agent-background-work-v1 / agent-plan-steps-v1 --------------
	// Snapshot side projections: both need the snapshot transport;
	// each additionally needs its own live feed.
	r.ensureCapabilityDefLocked(AgentExtBackgroundWorkCapability, nil)
	if deps.SnapshotSink != nil && deps.BackgroundFeed != nil && deps.BackgroundFeed() {
		announce(AgentExtBackgroundWorkCapability)
	}
	r.ensureCapabilityDefLocked(AgentExtPlanStepsCapability, nil)
	if deps.SnapshotSink != nil && deps.PlanFeed != nil && deps.PlanFeed() {
		announce(AgentExtPlanStepsCapability)
	}

	// --- agent-error-link-v1 (error link source) ---------------------
	r.ensureCapabilityDefLocked(AgentExtErrorLinkCapability, nil)
	if deps.ErrorLinkSource != nil {
		announce(AgentExtErrorLinkCapability)
	}

	// --- agent-create-operation-v1 (creation producer + route) -------
	r.ensureCapabilityDefLocked(AgentExtCreateOperationCapability, nil)
	if deps.CreateProducer != nil && routeServed("POST", AgentTailCreateRoute) {
		announce(AgentExtCreateOperationCapability)
	}

	// --- agent-analytics (route + schema gate, idempotent) -----------
	r.ensureCapabilityDefLocked(AgentAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtAgentRoute}})
	if analyticsReady && routeServed("GET", AnalyticsExtAgentRoute) {
		announce(AgentAnalyticsCapability)
	}

	// --- agent-welcome-v1 (delegated above; def guaranteed here) -----
	r.ensureCapabilityDefLocked(AgentWelcomeCapability, nil)

	announced = append(announced, welcomeAnnounced...)
	return announced
}
