// Package extras is the Go implementation of the wave2 Extras surface
// (#18) plus the install/template/import surface that hangs off it:
// dashboard, sidebar pins/layout, library folders, agent templates
// (preview/publish/install), agent import and Hermes import.
//
// The wire model mirrors the pinned contracts (fork `Deivisan/openbot`,
// branch `headless-server-mode-0850` @ `e65d5921e7`):
//   - dashboard-v1.ts / ipc-dashboard.ts
//   - sidebar-pins-v1.ts, sidebar-folders-v1.ts, library-folders-v1.ts
//   - agent-publish-v1.ts, agent-install-v1.ts
//   - agent-import-v1.ts, hermes-import-v1.ts / ipc-hermes-import.ts
//
// and the Bun host behaviour in `packages/server-headless/src/main.ts`
// (issue #18 slice 1) and `src/main/team-api/route-agent-install.ts`.
//
// Persistence mirrors the Bun host: one JSON file per surface in the
// userData directory, written atomically (see store.go). A store that
// fails to load serves the empty snapshot instead of taking the host
// down — the Bun headless host warns and serves empty, the native boot
// aborts; a headless host cannot abort.
//
// Capability rule (same as teamapi): a capability is announced only when
// every route it owns has a real producer. Routes without a producer are
// declared and answer an honest 400 `unsupported`. The install/template
// routes are gated on the marketplaceAgents slot (see Gate): without the
// marketplaceAgents and agentTemplates services the Bun route answers
// 400 `agentInstallUnsupported`, so this host does the same and does not
// announce `agent-install-v1`.
package extras

import (
	"context"
	"encoding/json"
	"fmt"
)

// Error is an RPC error: code + message + HTTP status. It renders as the
// `error` object of the Rust error frame
// (`{code, message, retryable, status}`, `retryable` when status >= 500),
// the same shape teamapi uses.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func errUnsupported(message string) *Error {
	return &Error{Code: "unsupported", Message: message, Status: 400}
}

func errInvalid(message string) *Error {
	return &Error{Code: "invalid_request", Message: message, Status: 400}
}

func errNotFound(message string) *Error {
	return &Error{Code: "not_found", Message: message, Status: 404}
}

// errAgentNotFound is the 404 for a hidden (or unknown) agent,
// mirroring the teamapi `agent_not_found` the router answers for
// hidden agent ids in paths and bodies.
func errAgentNotFound() *Error {
	return &Error{Code: "agent_not_found", Message: "agent not found", Status: 404}
}

// Result is one dispatched answer: an HTTP status and a JSON body.
type Result struct {
	Status int
	Body   any
}

// errorResult renders an Error as a Result, mirroring the Rust error frame.
func errorResult(err *Error) Result {
	return Result{
		Status: err.Status,
		Body: map[string]any{
			"error": map[string]any{
				"code":      err.Code,
				"message":   err.Message,
				"retryable": err.Status >= 500,
				"status":    err.Status,
			},
		},
	}
}

// Request is one dispatched request (method + path + raw JSON body).
// Member is the requesting member id (pins are per-member); the
// coordinator fills it from the auth context.
type Request struct {
	Method string
	Path   string
	Member string
	Body   json.RawMessage
}

// Handler serves one route. It returns the JSON body, or an *Error which
// the dispatcher renders.
type Handler func(ctx context.Context, req Request) (any, error)

// Route is one entry of the extras route table. Handler nil means the
// route is known but has no producer yet: it answers an honest 400 and
// its capability is not announced.
type Route struct {
	Method     string
	Path       string
	Capability string
	Handler    Handler
}

// RouteRef identifies one route of a capability manifest entry.
type RouteRef struct {
	Method string
	Path   string
}

// Capability is one manifest entry: the full route set a capability owns
// (from the pinned contracts) and whether this host announces it.
type Capability struct {
	Name      string
	Routes    []RouteRef
	Announced bool
}

// Capabilities returns the manifest for the extras surfaces. Only the
// four local-file surfaces are announced: dashboard, sidebar pins,
// sidebar folders and library folders all have a real producer (the JSON
// stores). agent-publish-v1 is not announced — preview is served from the
// agent roster, but publish/unpublish need the remote marketplace
// service. agent-install-v1, agent-import-v1 and hermes-import-v1 are
// not announced either: their producers (marketplace services, archive
// reader + agent writer, Hermes home reader + agent writer) are not
// wired yet; their routes are declared and answer honest 400s.
func Capabilities() []Capability {
	return []Capability{
		{
			Name:      "dashboard-v1",
			Routes:    []RouteRef{{Method: "GET", Path: "/v1/dashboard"}, {Method: "POST", Path: "/v1/dashboard/actions"}},
			Announced: true,
		},
		{
			Name:      "sidebar-pins-v1",
			Routes:    []RouteRef{{Method: "POST", Path: "/v1/sidebar-pins"}, {Method: "POST", Path: "/v1/sidebar-pins/set"}, {Method: "POST", Path: "/v1/sidebar-pins/seed"}},
			Announced: true,
		},
		{
			Name:      "sidebar-folders-v1",
			Routes:    []RouteRef{{Method: "GET", Path: "/v1/sidebar-folders"}, {Method: "POST", Path: "/v1/sidebar-folders/actions"}},
			Announced: true,
		},
		{
			Name:      "library-folders-v1",
			Routes:    []RouteRef{{Method: "GET", Path: "/v1/library-folders"}, {Method: "POST", Path: "/v1/library-folders/actions"}},
			Announced: true,
		},
		{
			Name: "agent-publish-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/template-preview"},
				{Method: "POST", Path: "/v1/admin/agents/template-publish"},
				{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
			},
			Announced: false,
		},
		{
			Name: "agent-install-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/install-marketplace"},
				{Method: "POST", Path: "/v1/admin/agents/install-template"},
			},
			Announced: false,
		},
		{
			Name: "agent-import-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-import/stage"},
				{Method: "POST", Path: "/v1/agent-import/apply"},
				{Method: "POST", Path: "/v1/agent-import/discard"},
			},
			Announced: false,
		},
		{
			Name: "hermes-import-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/hermes-import/read"},
				{Method: "POST", Path: "/v1/hermes-import/apply"},
				{Method: "POST", Path: "/v1/hermes-import/discard"},
			},
			Announced: false,
		},
	}
}

// Validate is the capability guard for this package: every announced
// capability must have a handler for each of its routes. It mirrors
// teamapi.Router.Validate and is run by the coordinator's verify step.
func Validate(routes []Route) error {
	byKey := make(map[string]bool, len(routes))
	for _, r := range routes {
		if r.Handler != nil {
			byKey[r.Method+" "+r.Path] = true
		}
	}
	for _, def := range Capabilities() {
		if !def.Announced {
			continue
		}
		for _, ref := range def.Routes {
			if !byKey[ref.Method+" "+ref.Path] {
				return fmt.Errorf("capability %q announced but route %s %s has no handler", def.Name, ref.Method, ref.Path)
			}
		}
	}
	return nil
}

// Gate is the marketplaceAgents slot: install-from-template (and
// install-from-marketplace) depend on the marketplaceAgents and
// agentTemplates services existing, exactly like the Bun route
// (`src/main/team-api/route-agent-install.ts`): without both services
// the route answers 400 `agentInstallUnsupported`. The coordinator
// flips the gate when the real services are wired; until then every
// install is an honest refusal and `agent-install-v1` stays
// unannounced.
type Gate struct {
	// MarketplaceAgents is true when the marketplace agent service
	// (central marketplace/license) is present.
	MarketplaceAgents bool
	// AgentTemplates is true when the agent template service is present.
	AgentTemplates bool
}

// Open reports whether installs may proceed.
func (g Gate) Open() bool { return g.MarketplaceAgents && g.AgentTemplates }

// Check returns nil when the gate is open, or the honest 400 otherwise.
func (g Gate) Check() error {
	if g.Open() {
		return nil
	}
	return errUnsupported("agent install is not supported by this host")
}
