package teamapi

import "encoding/json"

// Workflow producer attach (lane workflow_producers): turns the four
// wf_misc seams into served producers. WithWorkflowMisc already
// declared the portable/github routes (nil handlers = honest 400) and
// registered the unannounced defs; this attach swaps real handlers in
// — the portable exporter, the GitHub directory/ledger/run-last
// producer, the routine-results routes — and flips each capability
// announced only when its producer is wired, mirroring Bun's
// #servedCapabilities gates:
//
//   - workflows-portable-v1  iff Portable != nil (route + exporter)
//   - workflows-github-v1    iff GitHub != nil (4 routes + directory)
//   - routine-results-v1     iff RoutineResults != nil (3 routes)
//   - workflows-chats-v1     iff workflows attached && RoutineResults
//   - workflow-presence-v1   iff Presence transport != nil (the hub
//     plus the bridge hook that feeds it spot controls)
//
// Call it once at startup, AFTER WithWorkflowMisc (the routes/defs it
// swaps must exist) and after WithWorkflowRuns when the GitHub
// producer's Runs field is set. Idempotent: a second call re-derives
// the same handlers and announcements without duplicating routes.

// WorkflowProducersDeps is the attach surface for
// WithWorkflowProducerCapabilities. Every producer field is optional;
// nil means "not wired" (route stays honest-400 or absent, capability
// stays unannounced). Store is the same *WorkflowStore the other
// workflow attaches received.
type WorkflowProducersDeps struct {
	Store          *WorkflowStore
	Portable       WorkflowPortableExporter
	GitHub         WorkflowGitHubDirectory
	RoutineResults *RoutineResultsProducer
	Presence       *WorkflowPresenceTransport
}

// WithWorkflowProducerCapabilities attaches the workflow producers and
// returns the capability names this attach announced. It returns nil
// (changing nothing) when the store is nil or WithWorkflowMisc has not
// run yet, so a misordered attach cannot half-serve the routes.
func (r *Router) WithWorkflowProducerCapabilities(deps WorkflowProducersDeps) []string {
	if deps.Store == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// Prerequisite: wf_misc's defs/routes must exist (step-settings is
	// its marker); without them there is nothing to swap into.
	miscSeen := false
	workflowsSeen := false
	routineSeen := false
	for _, def := range r.defs {
		switch def.Name {
		case WorkflowsStepSettingsCapability:
			miscSeen = true
		case WorkflowsCapability:
			workflowsSeen = true
		case RoutineResultsCapability:
			routineSeen = true
		}
	}
	if !miscSeen {
		return nil
	}

	portableHandler := wfMiscPortableHandler(WorkflowMiscDeps{Store: deps.Store, Portable: deps.Portable})
	githubDeps := WorkflowMiscDeps{Store: deps.Store, GitHub: deps.GitHub}
	githubHandlers := map[string]Handler{
		WorkflowGitHubCatalogRoute: wfMiscGitHubCatalogHandler(githubDeps),
		WorkflowGitHubOptionsRoute: wfMiscGitHubOptionsHandler(githubDeps),
		WorkflowGitHubHistoryRoute: wfMiscGitHubHistoryHandler(githubDeps),
		WorkflowGitHubRunLastRoute: wfMiscGitHubRunLastHandler(githubDeps),
	}
	for i := range r.routes {
		route := &r.routes[i]
		if route.Method != "POST" {
			continue
		}
		if route.Pattern == WorkflowPortableExportRoute && portableHandler != nil {
			route.Handler = portableHandler
		}
		if handler, ok := githubHandlers[route.Pattern]; ok && handler != nil {
			route.Handler = handler
		}
	}

	if deps.Portable != nil {
		r.setAnnouncedLocked(WorkflowsPortableCapability)
	}
	if deps.GitHub != nil {
		r.setAnnouncedLocked(WorkflowsGitHubCapability)
	}
	if deps.Presence != nil {
		r.setAnnouncedLocked(WorkflowPresenceCapability)
	}

	if deps.RoutineResults != nil && !routineSeen {
		r.routes = append(r.routes,
			Route{Method: "POST", Pattern: RoutineResultOptionsRoute, Capability: RoutineResultsCapability, Admin: true, Handler: deps.RoutineResults.OptionsHandler()},
			Route{Method: "POST", Pattern: RoutineResultDestinationRoute, Capability: RoutineResultsCapability, Admin: true, Handler: deps.RoutineResults.DestinationHandler()},
			Route{Method: "POST", Pattern: RoutineResultSetDestinationRoute, Capability: RoutineResultsCapability, Admin: true, Handler: deps.RoutineResults.SetDestinationHandler()},
		)
		r.defs = append(r.defs, CapabilityDef{
			Name: RoutineResultsCapability,
			Routes: []RouteRef{
				{Method: "POST", Path: RoutineResultOptionsRoute},
				{Method: "POST", Path: RoutineResultDestinationRoute},
				{Method: "POST", Path: RoutineResultSetDestinationRoute},
			},
			Announced: true,
		})
		// Bun gate: workflows-chats-v1 iff workflows && routineResults.
		if workflowsSeen {
			r.setAnnouncedLocked(WorkflowsChatsCapability)
		}
	}

	return workflowProducerAnnouncedNames(r.defs)
}

func workflowProducerAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if !def.Announced {
			continue
		}
		switch def.Name {
		case WorkflowsPortableCapability, WorkflowsGitHubCapability, WorkflowsChatsCapability,
			WorkflowPresenceCapability, RoutineResultsCapability:
			out = append(out, def.Name)
		}
	}
	return out
}

// --- presence transport --------------------------------------------------
//
// The bridge half of workflow-presence-v1. Bun's events-socket handler
// parses each text frame: a workflow-spot control goes to the relay
// (capability-gated), everything else falls through to sync/events
// (team-api-server.ts). This adapter is that parse+relay step for the
// Go bridge: HandleControl reports handled=true only for spot frames
// (malformed spot payloads return the decode error for the bridge to
// refuse), and every relayed event goes out through Send as one
// workflow-spot-changed JSON frame to the seat's peer key. The
// coordinator wires Send to the bridge's events-channel send and calls
// HandleControl from the events frame handler, Leave on disconnect,
// Recheck on workflows-changed, and Sweep on its tick (see the lane
// report for the exact lines).

// WorkflowPresenceTransport binds a WorkflowPresenceHub to a bridge
// send func. Key is the bridge's stable per-connection key (the hub's
// seat key); memberID is the authenticated member behind it.
type WorkflowPresenceTransport struct {
	Hub  *WorkflowPresenceHub
	Send func(key string, event WorkflowSpotEvent)
}

// NewWorkflowPresenceTransport builds the transport. A nil hub is
// replaced with an admit-all hub (local seat only); Send may be nil
// (events are dropped — only useful in tests).
func NewWorkflowPresenceTransport(hub *WorkflowPresenceHub, send func(key string, event WorkflowSpotEvent)) *WorkflowPresenceTransport {
	if hub == nil {
		hub = NewWorkflowPresenceHub(nil)
	}
	return &WorkflowPresenceTransport{Hub: hub, Send: send}
}

// HandleControl consumes one events-channel text frame. It returns
// handled=false when the frame is not a workflow-spot control (the
// bridge continues its normal dispatch), handled=true with a nil error
// after relaying, or handled=true with the decode error when the frame
// claims to be a spot control but is malformed.
func (t *WorkflowPresenceTransport) HandleControl(key, memberID string, raw json.RawMessage) (bool, error) {
	if t == nil || t.Hub == nil {
		return false, nil
	}
	var frame struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil || frame.Type != WorkflowSpotControlType {
		return false, nil
	}
	input, err := DecodeWorkflowSpotInput(raw)
	if err != nil {
		return true, err
	}
	send := t.Send
	seat := WorkflowPresenceSeat{
		MemberID: memberID,
		Deliver: func(event WorkflowSpotEvent) {
			if send != nil {
				send(key, event)
			}
		},
	}
	t.Hub.Update(key, seat, input)
	return true, nil
}

// Leave drops the seat behind key (peer disconnect).
func (t *WorkflowPresenceTransport) Leave(key string) {
	if t == nil || t.Hub == nil {
		return
	}
	t.Hub.Leave(key)
}

// Recheck re-validates open seats (workflows-changed; "" = all).
func (t *WorkflowPresenceTransport) Recheck(workflowID string) {
	if t == nil || t.Hub == nil {
		return
	}
	t.Hub.Recheck(workflowID)
}

// Sweep expires stale seats (bridge tick).
func (t *WorkflowPresenceTransport) Sweep() {
	if t == nil || t.Hub == nil {
		return
	}
	t.Hub.Sweep()
}

// Clear drops every seat (shutdown).
func (t *WorkflowPresenceTransport) Clear() {
	if t == nil || t.Hub == nil {
		return
	}
	t.Hub.Clear()
}
