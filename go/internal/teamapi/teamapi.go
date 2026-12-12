// Package teamapi is the Go Team API dispatcher: the HTTP route table the
// app speaks, the capability manifest generated from that table, and the
// guard that ties the two together.
//
// The wire model mirrors the Rust host (branch `rust`,
// `crates/openbot-rpc/src/rpc.rs`): the app issues an HTTP-style request
// `{method, path, body}` and the host answers `{status, body}`. Paths are
// matched by method and by segments; a `{name}` segment captures one path
// segment. A route whose capability is announced must have a handler —
// announcing a route the host cannot serve shows the app a button that
// always fails, so the guard ([Router.Validate]) is a startup/test gate,
// not a suggestion.
//
// Route states:
//   - served: a handler exists; the route answers with real data.
//   - known but unserved: the route is declared in the capability manifest
//     but has no producer yet; it answers an honest 400 `unsupported` and
//     its capability is NOT announced.
//   - unknown: no route matches; 404 `not_found`.
//
// The first batch serves the read routes agents list/read and the tasks
// list (threads are tasks: `projection_agent_threads` is the task
// registry). Everything else in the manifest is declared but unserved.
package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// Error is an RPC error: code + message + HTTP status. It renders as the
// `error` object of the Rust error frame
// (`{code, message, retryable, status}`, `retryable` when status >= 500).
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func errNotFound(message string) *Error {
	return &Error{Code: "not_found", Message: message, Status: 404}
}

func errAgentNotFound() *Error {
	return &Error{Code: "agent_not_found", Message: "Agent not found.", Status: 404}
}

func errUnsupported(message string) *Error {
	return &Error{Code: "unsupported", Message: message, Status: 400}
}

func errInvalid(message string) *Error {
	return &Error{Code: "invalid_request", Message: message, Status: 400}
}

// Result is one dispatched answer: an HTTP status and a JSON body.
type Result struct {
	Status int
	Body   any
}

// errorResult renders an Error as a Result, mirroring the Rust error
// frame's `error` object.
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

// PeerContext is the authenticated peer's identity for one request,
// carried from the Signal/WebRTC glue (internal/remote). SessionID and
// MemberID come from the peer announcement + verified ticket; Protocol
// is the host's current team protocol (the phone never sends the
// negotiated protocol per request — the v2 frame has no such field, the
// capability lists travel in the payload instead); Capabilities are the
// phone's per-request claimed capabilities (RPCPayload.Capabilities).
// Member-scoped routes read Request.Member; routes that need the full
// viewer (push registration) read Request.Peer.
type PeerContext struct {
	SessionID    string
	MemberID     string
	Protocol     int
	Capabilities []string
	// Role is the member's team role ("owner" | "admin" | "member")
	// attested by Signal peer-ready and the verified client ticket.
	// "" means unknown (local socket, or a peer that predates role
	// threading): unknown roles never administer the server.
	Role string
}

// Request is one dispatched request. Member is the requesting member
// id (pins are per-member); the bridge fills it from the peer's auth
// context via DispatchMember/DispatchPeer. Dispatch passes "". Peer
// carries the full authenticated peer context when the call arrived
// over the bridge. HiddenAgents is the snapshot of user-hidden agent
// ids for this request (nil when the router has no hidden store or
// nothing is hidden); list handlers drop those ids.
type Request struct {
	Method       string
	Path         string
	Params       map[string]string
	Body         json.RawMessage
	Query        url.Values
	Member       string
	Peer         PeerContext
	HiddenAgents map[string]bool
}

// Handler serves one route. It returns a Result, or an *Error which the
// dispatcher renders.
type Handler func(ctx context.Context, req Request) (Result, error)

// Route is one entry of the route table. Capability is the owning
// capability name ("" for baseline routes owned by no single capability,
// e.g. GET /v1/agents, which the base protocol decoders speak). Handler
// nil means the route is known but has no producer yet: it answers an
// honest 400 and its capability is not announced. Admin marks routes
// only an admin peer (or the local socket) may call: DispatchQuery
// answers 403 `admin_required` to a remote non-admin peer before the
// handler runs.
type Route struct {
	Method     string
	Pattern    string
	Capability string
	Handler    Handler
	Admin      bool
}

// RouteRef identifies one route of a capability manifest entry.
type RouteRef struct {
	Method string
	Path   string
}

// CapabilityDef is one manifest entry: the full route set a capability
// owns (from the pinned contracts) and whether this host announces it.
// Announced is an explicit claim; Validate fails the build when an
// announced capability is missing a handler for any of its routes.
type CapabilityDef struct {
	Name      string
	Routes    []RouteRef
	Announced bool
}

// Router dispatches Team API requests against the route table.
//
// The table mutates after construction: the daemon attaches producers
// (WithSessionSettings/WithSpeech/WithConnectors/AddRoutes) at startup.
// A RWMutex guards routes and defs so a late attach is safe while the
// bridge dispatches: lookup copies the Route value under RLock and the
// handler runs after the lock is released.
type Router struct {
	version string
	store   Store
	routes  []Route
	defs    []CapabilityDef
	mu      sync.RWMutex
	// hidden is the user-hidden agents source (nil = nothing hidden).
	// Set by WithHiddenAgents; read under RLock per request.
	hidden HiddenAgentStore
	// attachmentFacts is the dims/thumbhash side-projection source.
	// Set by WithAttachmentFacts; read under RLock per request.
	attachmentFacts *AttachmentFacts
	// instanceTransferSvc is the ONE instance-transfer service
	// shared by the Router routes and the bridge binary REF seam.
	instanceTransferSvc *InstanceTransferService
}

// NewRouter builds the dispatcher for a store. Version is the
// `appVersion` reported by /v1/compatibility (the host version).
func NewRouter(store Store, version string) *Router {
	return &Router{
		version: version,
		store:   store,
		routes:  routes(store),
		defs:    capabilityDefs(),
	}
}

// Store returns the router's store (the bridge REF seam resolves
// agents/workspaces through it; nil for literal-constructed routers).
func (r *Router) Store() Store {
	if r == nil {
		return nil
	}
	return r.store
}

// matchSegments reports whether pattern segments match path segments,
// capturing `{name}` segments into params. Pattern and path must have the
// same segment count.
func matchSegments(pattern, path string) (map[string]string, bool) {
	patternSegments := splitPath(pattern)
	pathSegments := splitPath(path)
	if len(patternSegments) != len(pathSegments) {
		return nil, false
	}
	params := make(map[string]string, len(patternSegments))
	for i, segment := range patternSegments {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			params[segment[1:len(segment)-1]] = pathSegments[i]
			continue
		}
		if segment != pathSegments[i] {
			return nil, false
		}
	}
	return params, true
}

func splitPath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// AddRoutes appends routes the core table does not own (connectors,
// push registration). The daemon calls it once at startup; the routes
// ride with the manifest the coordinator added for their capabilities.
func (r *Router) AddRoutes(routes []Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
}

// lookupLocked finds the route for method+path. The caller holds at
// least RLock. It returns a copy of the Route: the handler runs after
// the lock is released, so a later attach must never invalidate a
// route already in flight.
func (r *Router) lookupLocked(method, path string) (Route, map[string]string, bool) {
	pathKnown := false
	// Exact (static) patterns win over parameterized ones: a literal
	// route such as GET /v1/agents/usage must not be shadowed by
	// /v1/agents/{id}, regardless of registration order (routes
	// appended at startup come after the core table).
	for i := range r.routes {
		if r.routes[i].Pattern != path {
			continue
		}
		pathKnown = true
		if r.routes[i].Method == method {
			return r.routes[i], nil, true
		}
	}
	for i := range r.routes {
		params, ok := matchSegments(r.routes[i].Pattern, path)
		if !ok {
			continue
		}
		pathKnown = true
		if r.routes[i].Method == method {
			return r.routes[i], params, true
		}
	}
	return Route{}, nil, pathKnown
}

// lookup finds the route for method+path. It returns the route, the path
// params, and whether any route matches the path under another method
// (for the 405 answer).
func (r *Router) lookup(method, path string) (Route, map[string]string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lookupLocked(method, path)
}

// Dispatch routes one request. Unknown path answers 404, a known path
// under a wrong method answers 405, and a known route with no producer
// answers an honest 400.
func (r *Router) Dispatch(ctx context.Context, method, path string, body json.RawMessage) Result {
	return r.DispatchMember(ctx, method, path, "", body)
}

// RoutePattern returns the registered template, never request path values.
func (r *Router) RoutePattern(method, path string) string {
	route, _, _ := r.lookup(method, path)
	return route.Pattern
}

// DispatchMember is Dispatch with the requesting member id. The bridge
// calls it once the peer is authenticated; member-scoped routes
// (sidebar pins) read it from Request.Member. Admin routes are gated
// here by role: a remote peer without an admin role gets 403
// `admin_required` (the local socket, with an empty peer, is never
// gated).
func (r *Router) DispatchMember(ctx context.Context, method, path, member string, body json.RawMessage) Result {
	return r.DispatchPeer(ctx, method, path, PeerContext{MemberID: member}, body)
}

// DispatchPeer is Dispatch with the authenticated peer's full context
// (session id, member id, protocol, claimed capabilities). The bridge
// calls it for every RPC request once the peer is authenticated; routes
// that need the viewer (push registration) read it from Request.Peer
// and refuse the call when the context is empty (unauthenticated).
func (r *Router) DispatchPeer(ctx context.Context, method, path string, peer PeerContext, body json.RawMessage) Result {
	return r.DispatchQuery(ctx, method, path, peer, nil, body)
}

// DispatchQuery is DispatchPeer with the request query string attached
// (the bridge and the e2e harness strip it before routing; handlers
// that page by query — conversation-page — read it from Request.Query).
func (r *Router) DispatchQuery(ctx context.Context, method, path string, peer PeerContext, query url.Values, body json.RawMessage) Result {
	route, params, pathKnown := r.lookup(method, path)
	if route.Pattern == "" {
		if pathKnown {
			return errorResult(&Error{Code: "method_not_allowed", Message: "method not allowed", Status: 405})
		}
		return errorResult(errNotFound("route not found"))
	}
	// Admin routes (requireAdmin, Bun request-helpers.ts): a remote
	// peer without an admin role gets 403 before the handler runs.
	// The local socket has no peer and is never gated.
	if route.Admin && peer.IsRemote() && !peer.IsAdmin() {
		return errorResult(errAdminRequired())
	}
	if route.Handler == nil {
		return errorResult(errUnsupported("route not served by this host"))
	}
	// Hidden agents (Bun team-api-server.ts #handle): a hidden agent id
	// in the path, query or body answers 404 `agent_not_found`, and
	// list handlers drop hidden ids from the snapshot in Request.
	hidden := r.hiddenSet()
	if len(hidden) > 0 {
		if id, ok := params["id"]; ok && hidden[id] {
			return errorResult(errAgentNotFound())
		}
		if id := query.Get("agentId"); id != "" && hidden[id] {
			return errorResult(errAgentNotFound())
		}
		if id := query.Get("botId"); id != "" && hidden[id] {
			return errorResult(errAgentNotFound())
		}
		if bodyAgentIDChecked(route.Pattern) {
			if id := bodyAgentID(body); id != "" && hidden[id] {
				return errorResult(errAgentNotFound())
			}
		}
	}
	result, err := route.Handler(ctx, Request{
		Method:       method,
		Path:         path,
		Params:       params,
		Body:         body,
		Query:        query,
		Member:       peer.MemberID,
		Peer:         peer,
		HiddenAgents: hidden,
	})
	if err != nil {
		if rpcErr, ok := err.(*Error); ok {
			return errorResult(rpcErr)
		}
		return errorResult(&Error{Code: "host_error", Message: "internal error", Status: 500})
	}
	result = r.applyAttachmentFactsEnrichment(result)
	result = applyReasoningApplyResult(result, peer)
	return result
}

// Validate is the capability guard: every capability the manifest claims
// as announced must have a handler for each of its routes. It returns an
// error naming the first offending capability and route. Run it at startup
// and in tests; a failing Validate means the compatibility answer would
// advertise a button that fails.
func (r *Router) Validate() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, def := range r.defs {
		if !def.Announced {
			continue
		}
		for _, ref := range def.Routes {
			route, _, _ := r.lookupLocked(ref.Method, ref.Path)
			if route.Pattern == "" || route.Handler == nil {
				return fmt.Errorf("capability %q announced but route %s %s has no handler", def.Name, ref.Method, ref.Path)
			}
		}
	}
	return nil
}

// Capabilities returns the announced capabilities: manifest entries
// claimed as announced whose routes are all served. A claimed capability
// that fails validation is never listed here; Validate is the gate that
// reports it.
func (r *Router) Capabilities() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	announced := make([]string, 0, len(r.defs))
	for _, def := range r.defs {
		if !def.Announced {
			continue
		}
		served := true
		for _, ref := range def.Routes {
			route, _, _ := r.lookupLocked(ref.Method, ref.Path)
			if route.Pattern == "" || route.Handler == nil {
				served = false
				break
			}
		}
		if served {
			announced = append(announced, def.Name)
		}
	}
	return announced
}

// Absent lists the V10 baseline capabilities this host does not serve
// (baseline minus announced), mirroring Bun's encodeTeamCapabilitiesV10
// absent computation. The two permanently-absent entries on the Linux
// chroot (mac-apps-limit-v1, workspace-only-process-limit-v1) fall out
// of the subtraction naturally along with every other unserved baseline
// capability.
func (r *Router) Absent() []string {
	_, absent := EncodeCapabilitiesV10(r.Capabilities())
	return absent
}

// EncodeCapabilitiesV10 splits a served-capability list the way the Bun
// host does for protocol >= 10 (encodeTeamCapabilitiesV10): baseline
// capabilities (since <= 9, protocolV10BaselineCapabilities) are implied
// by omission from `capabilities` — except long-capability-lists-v1,
// which always stays — and the baseline capabilities NOT served are
// named in `absent`. The phone expands (baseline − absent) ∪
// capabilities back to the served set, and both lists stay under the
// decoder's hard 256-entry limits; sending the raw 265/266-entry signed-
// in list makes the phone reject the whole compatibility answer.
func EncodeCapabilitiesV10(served []string) (capabilities, absent []string) {
	servedSet := make(map[string]bool, len(served))
	for _, c := range served {
		servedSet[c] = true
	}
	for _, c := range served {
		if !protocolV10BaselineSet[c] || c == "long-capability-lists-v1" {
			capabilities = append(capabilities, c)
		}
	}
	for _, c := range protocolV10BaselineCapabilities {
		if !servedSet[c] {
			absent = append(absent, c)
		}
	}
	if capabilities == nil {
		capabilities = []string{}
	}
	if absent == nil {
		absent = []string{}
	}
	return capabilities, absent
}

// Compatibility builds the GET /v1/compatibility answer: the protocol
// floor (minimum 9, maximum 10, same as the Rust host), the announced
// capabilities V10-encoded against the baseline set, and the absent
// list (baseline capabilities not served).
func (r *Router) Compatibility() map[string]any {
	capabilities, absent := EncodeCapabilitiesV10(r.Capabilities())
	return map[string]any{
		"appVersion": r.version,
		"protocol": map[string]any{
			"minimum": 9,
			"maximum": 10,
		},
		"capabilities": capabilities,
		"absent":       absent,
	}
}

// capabilityDefs is the manifest: every capability this package knows,
// its full route set from the pinned contracts, and whether it is
// announced. Only capabilities whose routes all have a real producer are
// announced; `agent-tasks-v1` owns seven routes and start/send/stop still
// need the ACP client (P1), so it stays unannounced even though list,
// read, close and reopen are served.
func capabilityDefs() []CapabilityDef {
	return []CapabilityDef{
		{
			Name:      "capability-baseline-v1",
			Announced: true,
		},
		{
			Name:      "long-capability-lists-v1",
			Announced: true,
		},
		{
			Name: "agent-tasks-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-tasks/list"},
				{Method: "POST", Path: "/v1/agent-tasks/read"},
				{Method: "POST", Path: "/v1/agent-tasks/start"},
				{Method: "POST", Path: "/v1/agent-tasks/send"},
				{Method: "POST", Path: "/v1/agent-tasks/stop"},
				{Method: "POST", Path: "/v1/agent-tasks/close"},
				{Method: "POST", Path: "/v1/agent-tasks/reopen"},
			},
			Announced: false,
		},
		{
			Name: "pending-approval-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-approvals/read"},
			},
			Announced: false,
		},
		{
			Name: "pending-prompts-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-prompts/list"},
			},
			Announced: false,
		},
		{
			Name: "agent-threads-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-threads/rename"},
				{Method: "POST", Path: "/v1/agent-threads/delete"},
			},
			Announced: true,
		},
		{
			Name: "agent-thread-reads-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-threads/reads"},
				{Method: "POST", Path: "/v1/agent-threads/read"},
			},
			Announced: true,
		},
		{
			Name: "agent-thread-unread-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-threads/unread"},
			},
			Announced: true,
		},
		{
			Name: "agent-thread-pages-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-threads/read-older"},
				{Method: "GET", Path: "/v1/agents/{id}/conversation-page"},
			},
			Announced: true,
		},
		{
			Name: "thread-message-search-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/messages/search-threads"},
			},
			Announced: true,
		},
		{
			Name: "message-pins-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/message-pins/list"},
				{Method: "POST", Path: "/v1/message-pins/set"},
				{Method: "POST", Path: "/v1/message-pins/read-thread"},
			},
			Announced: true,
		},
		{
			Name: "agent-thread-queue-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-thread-queue/list"},
				{Method: "POST", Path: "/v1/agent-thread-queue/reorder"},
				{Method: "POST", Path: "/v1/agents/{id}/queue/update"},
			},
			Announced: false,
		},
		{
			// agent-hidden-v1: the user-hidden agents list. Announced
			// once WithHiddenAgents attaches the store.
			Name: "agent-hidden-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/hidden-agents"},
				{Method: "POST", Path: "/v1/hidden-agents/set"},
			},
			Announced: false,
		},
		{
			Name: "queue-edit-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agents/{id}/queue/edit"},
			},
			Announced: false,
		},
		{
			Name: "agent-active-queues-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-active-queues/list"},
			},
			Announced: false,
		},
		{
			Name: "agent-queue-task-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-tasks/from-queued-message"},
			},
			Announced: false,
		},
		{
			Name: "agent-thread-files-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-threads/start-with-files"},
				{Method: "POST", Path: "/v1/agent-threads/send-with-files"},
			},
			Announced: false,
		},
		{
			Name: "agent-session-settings-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/session-settings"},
				{Method: "POST", Path: "/v1/admin/agents/session-settings/set"},
				{Method: "POST", Path: "/v1/admin/agents/session-settings/reset"},
			},
			Announced: false,
		},
		{
			Name: "routines-once-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/routines-once/list"},
				{Method: "POST", Path: "/v1/routines-once/create"},
				{Method: "POST", Path: "/v1/routines-once/update"},
			},
			Announced: false,
		},
		{
			// Connectors routes are appended by the daemon
			// (Router.WithConnectors, connectors.Routes); the manifest
			// entries exist so the guard can check them. Announced by
			// WithConnectors when the daemon wires the service — the
			// Bun gate (team-api-server.ts:3643-3645) announces both
			// capabilities whenever the connectors service exists,
			// with no token, relay or linked number; the routes
			// answer honest shapes in that state.
			Name: "connectors-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/connectors/github/status"},
				{Method: "POST", Path: "/v1/admin/connectors/github/connect"},
				{Method: "POST", Path: "/v1/admin/connectors/github/cancel"},
				{Method: "POST", Path: "/v1/admin/connectors/github/disconnect"},
				{Method: "POST", Path: "/v1/admin/connectors/github/repositories"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/overview"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/connect"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/complete"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/disconnect"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/reconnect"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/enabled"},
				{Method: "POST", Path: "/v1/admin/connectors/messaging/orchestrator"},
			},
			Announced: false,
		},
		{
			Name: "whatsapp-connector-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/overview"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/link/start"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/link/state"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/link/cancel"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/disconnect"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/reconnect"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/enabled"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/orchestrator"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/groups"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/senders/add"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/senders/remove"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/requests/answer"},
				{Method: "POST", Path: "/v1/admin/connectors/whatsapp/own-number"},
			},
			Announced: false,
		},
		{
			// iOS push registration (push-notifications-v1.ts).
			// Declared but unserved until WithPushRegistration
			// attaches the handlers (same as the Android entry).
			Name: "push-notifications-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/push-notifications/registration"},
				{Method: "POST", Path: "/v1/push-notifications/registration/remove"},
			},
			Announced: false,
		},
		{
			// Android push registration (the app calls register on
			// every burst). Declared but unserved until
			// WithPushRegistration attaches the handlers; until then
			// the routes answer honest 400, not 404.
			Name: "push-notifications-android-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/push-notifications/android-registration"},
				{Method: "POST", Path: "/v1/push-notifications/android-registration/remove"},
			},
			Announced: false,
		},
		{
			// Live voice (Codex) — out of scope by owner decision
			// (84d22ff); no producer will ever attach. Declared so the
			// host answers the Bun flag-off 400 `unsupported` instead
			// of 404, unannounced.
			Name: "live-voice-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/live-voice/start"},
				{Method: "POST", Path: "/v1/live-voice/stop"},
			},
			Announced: false,
		},
		{
			Name: "live-voice-account-v1",
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/admin/providers/accounts/live-voice"},
				{Method: "POST", Path: "/v1/admin/providers/accounts/live-voice/update"},
			},
			Announced: false,
		},
		{
			// Push thread replies (push-notification-threads-v1.ts).
			// Declared but unserved until WithPushThreads attaches
			// the handler (same as the registration entries).
			Name: "push-notification-threads-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/push-notifications/threads"},
			},
			Announced: false,
		},
		{
			// Push voice call (push-notification-voice-call-v1.ts).
			// Declared but unserved until WithPushThreads attaches
			// the handler.
			Name: "push-notification-voice-call-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/push-notifications/voice-call"},
			},
			Announced: false,
		},
		{
			// Skills admin (skills-admin-v1.ts): the library and the
			// marketplace producers live in internal/skills; the
			// routes are appended by Router.AddAdminRoutes and the
			// capability flips to announced there. Unannounced until
			// then.
			Name: "skill-library-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/skills/library/list"},
				{Method: "POST", Path: "/v1/admin/skills/library/delete"},
			},
			Announced: false,
		},
		{
			Name: "skills-admin-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/skills/list"},
				{Method: "POST", Path: "/v1/admin/skills/install"},
				{Method: "POST", Path: "/v1/admin/skills/uninstall"},
				{Method: "POST", Path: "/v1/admin/skills/set-enabled"},
			},
			Announced: false,
		},
		{
			Name: "skill-learning-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/host/skill-learning"},
				{Method: "POST", Path: "/v1/admin/host/skill-learning/update"},
				{Method: "POST", Path: "/v1/skill-suggestions/save"},
			},
			Announced: false,
		},
		{
			// Problems ride in the installed-skill `problem` field
			// of the admin list; there is no problems HTTP route.
			// Announced with the other skills capabilities once the
			// admin routes are attached.
			Name:      "skill-problems-v1",
			Routes:    []RouteRef{},
			Announced: false,
		},
		{
			// Events only (`skills-changed` {agentId}); there is no
			// events HTTP route. Announced with the other skills
			// capabilities once the admin routes are attached.
			Name:      "skills-events-v1",
			Routes:    []RouteRef{},
			Announced: false,
		},
		{
			Name: "github-skills-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/skills/github/read"},
			},
			Announced: false,
		},
		{
			// Vault v1 (vault-v1.ts): no apiKey kind, no twoStepKey
			// in the save input, no `key` reveal field, hasTwoStep
			// stripped from login summaries, agents stripped from
			// every summary.
			Name: "vault-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/vault/list"},
				{Method: "POST", Path: "/v1/admin/vault/save"},
				{Method: "POST", Path: "/v1/admin/vault/delete"},
				{Method: "POST", Path: "/v1/admin/vault/reveal"},
				{Method: "POST", Path: "/v1/admin/vault/reset"},
			},
			Announced: false,
		},
		{
			// Vault v2 adds the apiKey kind and the `key` reveal
			// field; hasTwoStep is still stripped from logins.
			Name: "vault-v2",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/vault/v2/list"},
				{Method: "POST", Path: "/v1/admin/vault/v2/save"},
				{Method: "POST", Path: "/v1/admin/vault/v2/delete"},
				{Method: "POST", Path: "/v1/admin/vault/v2/reveal"},
				{Method: "POST", Path: "/v1/admin/vault/v2/reset"},
			},
			Announced: false,
		},
		{
			// Vault v3 adds twoStepKey in the save input, the codes
			// route and hasTwoStep in login summaries.
			Name: "vault-v3",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/vault/v3/list"},
				{Method: "POST", Path: "/v1/admin/vault/v3/save"},
				{Method: "POST", Path: "/v1/admin/vault/v3/delete"},
				{Method: "POST", Path: "/v1/admin/vault/v3/reveal"},
				{Method: "POST", Path: "/v1/admin/vault/v3/reset"},
				{Method: "POST", Path: "/v1/admin/vault/v3/codes"},
			},
			Announced: false,
		},
		{
			// Vault v4 adds per-item agent scope (agents kept in
			// summaries and accepted in the save input).
			Name: "vault-v4",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/vault/v4/list"},
				{Method: "POST", Path: "/v1/admin/vault/v4/save"},
				{Method: "POST", Path: "/v1/admin/vault/v4/delete"},
				{Method: "POST", Path: "/v1/admin/vault/v4/reveal"},
				{Method: "POST", Path: "/v1/admin/vault/v4/reset"},
				{Method: "POST", Path: "/v1/admin/vault/v4/codes"},
			},
			Announced: false,
		},
		{
			// Vault CSV import: the Go vault has no CSV importer,
			// so the route stays declared-but-unserved (honest 400)
			// and the capability unannounced.
			Name: "vault-import-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/vault/import"},
			},
			Announced: false,
		},
		{
			// Extras local-file surfaces (extras.Capabilities):
			// announced once AddAdminRoutes attaches the service.
			Name: "dashboard-v1",
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/dashboard"},
				{Method: "POST", Path: "/v1/dashboard/actions"},
			},
			Announced: false,
		},
		{
			Name: "sidebar-pins-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/sidebar-pins"},
				{Method: "POST", Path: "/v1/sidebar-pins/set"},
				{Method: "POST", Path: "/v1/sidebar-pins/seed"},
			},
			Announced: false,
		},
		{
			Name: "sidebar-folders-v1",
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/sidebar-folders"},
				{Method: "POST", Path: "/v1/sidebar-folders/actions"},
			},
			Announced: false,
		},
		{
			Name: "library-folders-v1",
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/library-folders"},
				{Method: "POST", Path: "/v1/library-folders/actions"},
			},
			Announced: false,
		},
		{
			// Template publish needs the remote marketplace
			// service; preview is served from the agent roster but
			// the capability stays unannounced while publish and
			// unpublish have no producer.
			Name: "agent-publish-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/template-preview"},
				{Method: "POST", Path: "/v1/admin/agents/template-publish"},
				{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
			},
			Announced: false,
		},
		{
			// Installs are gated on the marketplaceAgents slot;
			// the gate is closed on this host.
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
		{
			// Agent memories (agent-memories-v1.ts): page,
			// selection and inclusion over projection_agent_memories
			// + agent_memory_selections. Routes are appended by
			// Router.WithAgentMemories, which flips this entry to
			// announced. The baseline CRUD
			// (/v1/agents/{id}/memories[...]) rides along unannounced
			// (no capability of its own).
			Name: "agent-memories-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/agent-memories/selection"},
				{Method: "POST", Path: "/v1/agent-memories/inclusion"},
				{Method: "POST", Path: "/v1/agent-memories/page"},
			},
			Announced: false,
		},
		{
			// Host agent-memory limit (agent-memory-limit-v1.ts):
			// the per-agent memory count cap preference. Announced
			// by WithAgentMemories.
			Name: "agent-memory-limit-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/host/agent-memory-limit"},
				{Method: "POST", Path: "/v1/admin/host/agent-memory-limit/update"},
			},
			Announced: false,
		},
		{
			// Per-agent memory source (agent-memory-source-v1.ts).
			// PARTIAL: reads and openbot/off updates are served, but
			// the external app choices (hindsight/mem0) have no MCP
			// account producer here, so the capability stays
			// unannounced while the routes answer honestly (400 on
			// app choices).
			Name: "agent-memory-source-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/memory-source"},
				{Method: "POST", Path: "/v1/admin/agents/memory-source/update"},
			},
			Announced: false,
		},
		{
			// Per-agent builtin memory toggle
			// (agent-builtin-memory-v1.ts): the agent's `memory`
			// flag in agent_json. Announced by WithAgentMemories.
			Name: "agent-builtin-memory-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/agents/builtin-memory"},
				{Method: "POST", Path: "/v1/admin/agents/builtin-memory/update"},
			},
			Announced: false,
		},
		{
			// Browsing memory preference (browsing-memory-v1.ts):
			// the {enabled} host setting. Announced by
			// WithAgentMemories; recording browsing steps needs the
			// browser host (follow-up).
			Name: "browsing-memory-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/host/browsing-memory"},
				{Method: "POST", Path: "/v1/admin/host/browsing-memory/update"},
			},
			Announced: false,
		},
		{
			// Memory review interval (memory-review-v1.ts). The
			// settings routes are served by WithAgentMemories, but
			// the review job (an LLM pass over the memories) has no
			// producer in this host, so the capability stays
			// unannounced: announcing it would advertise a review
			// that never runs.
			Name: "memory-review-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/host/memory-review"},
				{Method: "POST", Path: "/v1/admin/host/memory-review/update"},
			},
			Announced: false,
		},
		{
			// Conversation memory changes (memory-changes-v1.ts):
			// a side-projection attaching memoryChanges to
			// conversation messages, produced by the turn pipeline.
			// No HTTP routes and no producer yet (the turn driver
			// does not report staged memory outcomes), so the
			// capability stays unannounced. Mutations emit
			// memories-changed via the WithAgentMemories hook.
			Name:      "memory-changes-v1",
			Routes:    []RouteRef{},
			Announced: false,
		},
	}
}
