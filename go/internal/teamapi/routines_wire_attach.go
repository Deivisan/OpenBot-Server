package teamapi

import (
	"context"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Routines-rest wiring (lane routines_wire): the coordinator-facing
// builder between the daemon's concrete producers and
// WithRoutinesRestCapabilities (routines_rest_caps.go). This file
// only maps dependencies — it registers no route of its own and
// announces nothing beyond what the underlying attach announces for
// the deps it is handed.
//
// Derivation (NewRoutinesRestWiring):
//   - Flows / Recovery ← RoutinesWireDeps.Routines (the daemon's one
//     *routines.Store) unless the matching Flows/Recovery field is
//     set, in which case it wins. Tests that need split stores use
//     the explicit fields; the daemon never does.
//   - AutomationRoot ← the explicit RoutinesWireDeps.AutomationRoot,
//     or routines.AutomationRoot(UserData) when only UserData is
//     given (the daemon's userData dir). Neither set = "" (the
//     run-command route then answers the honest 400 and the
//     capability stays unannounced, whatever the flag below says).
//   - AutomationServer is forwarded verbatim and is FALSE by
//     default (zero value): with it false,
//     routine-run-command-v1 is never announced, exactly as
//     WithRoutinesRestCapabilities requires. Set it true only once
//     the automation HTTP server (url/token/headers files + the
//     /run endpoint, Bun automation-server.ts) exists in Go —
//     until then the route may render the command but the
//     capability must stay off.
//   - Everything else (Store, Settings, Defaults, Webhook, Stopper,
//     OnFlowsChanged, platform, allowed-gate, Now) is forwarded
//     as-is; a nil producer keeps its capability unannounced (see
//     the announcement table in routines_rest_caps.go).
//
// The zero wiring is safe: Attach on RoutinesRestWiring{} registers
// the routes with no producers (honest 400s) and announces nothing.
type RoutinesWireDeps struct {
	// Store / Settings / Defaults feed the run-command gates and
	// the automation-allowed check (the daemon passes its SQLStore
	// for both Store and Settings).
	Store    Store
	Settings AgentPerAgentSettingsStore
	Defaults *AgentDefaultsStore

	// Routines is the single routines store used for both Flows
	// and Recovery unless Flows/Recovery below override it.
	Routines *routines.Store
	Flows    *routines.Store
	Recovery *routines.Store

	// Webhook is the webhook half of the recovery producer
	// (*routines.WebhookStore satisfies RoutinesRestWebhookStore).
	Webhook RoutinesRestWebhookStore
	// Stopper is the flow-stop producer seam (nil keeps
	// routine-flow-stop-v1 unannounced).
	Stopper RoutinesRestRunStopper
	// OnFlowsChanged receives the agents touched by a successful
	// flow mutation; pair it with RoutinesWireOnRoutineFlowsChanged
	// (routines_wire_events.go) so the daemon emits
	// `routine-flows-changed` per agent.
	OnFlowsChanged func(agentIDs []string)

	// UserData derives AutomationRoot via routines.AutomationRoot
	// when AutomationRoot is empty.
	UserData       string
	AutomationRoot string
	// AutomationServer marks the automation HTTP surface live;
	// required to announce routine-run-command-v1. False by
	// default — see the file header.
	AutomationServer   bool
	AutomationPlatform string
	AutomationAllowed  func(ctx context.Context, agentID string) (bool, error)
	Now                func() time.Time
}

// RoutinesRestWiring is the built routines-rest attach input: Deps
// is ready to hand to WithRoutinesRestCapabilities, or call Attach.
type RoutinesRestWiring struct {
	Deps RoutinesRestDeps
}

// NewRoutinesRestWiring maps the daemon-shaped deps onto
// RoutinesRestDeps (see the derivation rules in the file header).
func NewRoutinesRestWiring(deps RoutinesWireDeps) RoutinesRestWiring {
	flows := deps.Flows
	if flows == nil {
		flows = deps.Routines
	}
	recovery := deps.Recovery
	if recovery == nil {
		recovery = deps.Routines
	}
	root := deps.AutomationRoot
	if root == "" && deps.UserData != "" {
		root = routines.AutomationRoot(deps.UserData)
	}
	return RoutinesRestWiring{
		Deps: RoutinesRestDeps{
			Store:              deps.Store,
			Settings:           deps.Settings,
			Defaults:           deps.Defaults,
			Flows:              flows,
			Recovery:           recovery,
			Webhook:            deps.Webhook,
			Stopper:            deps.Stopper,
			OnFlowsChanged:     deps.OnFlowsChanged,
			AutomationRoot:     root,
			AutomationServer:   deps.AutomationServer,
			AutomationPlatform: deps.AutomationPlatform,
			AutomationAllowed:  deps.AutomationAllowed,
			Now:                deps.Now,
		},
	}
}

// Attach runs the routines-rest attach with the built deps and
// returns the capability names it announced (for the daemon log).
// A nil router attaches nothing.
func (w RoutinesRestWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	return r.WithRoutinesRestCapabilities(w.Deps)
}
