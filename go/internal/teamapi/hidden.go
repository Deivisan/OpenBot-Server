package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// Hidden agents (agent-hidden-v1) and the router's hidden-agent filter.
//
// The Bun host computes the hidden set per viewer (team-api-server.ts
// hiddenAgentIds: provider-hidden + unrepresentable + access-blocked
// agents) and enforces it globally: a hidden agent id in the path or
// query answers 404 `agent_not_found` (#handle), a hidden agentId in
// the body answers 404 (requireVisibleBodyAgent), and lists filter
// hidden ids out. The Go host has no peer providers, no
// unrepresentable agents and no per-member access store, so its hidden
// set is exactly the user-hidden list from internal/hidden —
// everything below still applies to that set.
//
// The hidden list itself is served by POST /v1/hidden-agents (read,
// any member) and POST /v1/hidden-agents/set (admin only, Bun
// route-agent-hidden.ts: set requires canAdministerServer, 403
// error.team.membersCannotHideAgents). The wire snapshot is
// `{agents: [{agentId, hiddenAt}]}` (agent-hidden-v1.ts, cap 1000).

// HiddenAgentStore is the user-hidden agents source the router
// consults per request. internal/hidden.Store implements it.
type HiddenAgentStore interface {
	// HiddenSet returns the hidden agent ids as a fresh set.
	HiddenSet() map[string]bool
	// Snapshot returns the hidden agents sorted by hiddenAt, then
	// agent id (the Bun order).
	Snapshot() []hidden.Entry
	// Set hides or unhides one agent and returns the new snapshot.
	Set(agentID string, hidden bool) ([]hidden.Entry, error)
}

// HiddenCapability is the agent-hidden-v1 capability name.
const HiddenCapability = "agent-hidden-v1"

// HiddenReadRoute is POST /v1/hidden-agents (read the visible snapshot).
const HiddenReadRoute = "/v1/hidden-agents"

// HiddenSetRoute is POST /v1/hidden-agents/set (hide/unhide one agent).
const HiddenSetRoute = "/v1/hidden-agents/set"

// WithHiddenAgents attaches the hidden-agents routes and the
// per-request hidden filter. The capability is announced once the
// store is attached; without it the routes do not exist (404) and
// every agent is visible. Call it once at startup.
func (r *Router) WithHiddenAgents(s HiddenAgentStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hidden = s
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: HiddenReadRoute, Capability: HiddenCapability, Handler: hiddenRead(s)},
		Route{Method: "POST", Pattern: HiddenSetRoute, Capability: HiddenCapability, Handler: hiddenSetRoute(s), Admin: true},
	)
	r.setAnnouncedLocked(HiddenCapability)
}

// hiddenSet returns the current hidden-agent set (nil when no store).
func (r *Router) hiddenSet() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.hidden == nil {
		return nil
	}
	return r.hidden.HiddenSet()
}

// bodyAgentIDChecked reports whether the route takes an agentId in the
// body, so DispatchQuery can refuse a hidden agent before the handler
// runs (Bun requireVisibleBodyAgent). Only agent-scoped patterns are
// listed: other bodies (vault items, pins) may name agents without
// addressing them.
func bodyAgentIDChecked(pattern string) bool {
	// NOTE: /v1/hidden-agents/set is deliberately absent. The Bun
	// requireVisibleBodyAgent on that route checks the body agent
	// against provider-hidden and access-blocked ids — never the
	// user-hidden list being edited, which is not in that set
	// (team-api-server.ts #hiddenAgentIdsOf). Checking the user list
	// here would 404 every unhide, the only way to clear the flag.
	for _, prefix := range []string{
		"/v1/agent-tasks/",
		"/v1/agent-threads/",
		"/v1/agent-active-queues/",
		"/v1/agent-memories/",
		"/v1/agents/",
		"/v1/routines-once/",
		"/v1/admin/skills/",
		"/v1/admin/agents/",
	} {
		if strings.HasPrefix(pattern, prefix) {
			return true
		}
	}
	return false
}

// bodyAgentID extracts a top-level "agentId" string from the request
// body, or "" when the body has none / is not an object. Best effort:
// a malformed body is the handler's problem, not the hidden check's.
func bodyAgentID(body json.RawMessage) string {
	if len(body) == 0 {
		return ""
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw["agentId"], &id); err != nil {
		return ""
	}
	return id
}

// agentIDOf extracts the "id" field of one agent's `bot` value
// (GET /v1/agents items), or "" when the item has none.
func agentIDOf(raw json.RawMessage) string {
	var bot struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &bot); err != nil {
		return ""
	}
	return bot.ID
}

// hiddenRead serves POST /v1/hidden-agents (empty body) ->
// `{agents: [{agentId, hiddenAt}]}`: the visible snapshot, which in
// this host is the stored list itself (the stored set is the viewer
// set — no provider or access-blocked sources exist here).
func hiddenRead(s HiddenAgentStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agents": snapshotBody(s.Snapshot()),
		}}, nil
	}
}

// hiddenSetRoute serves POST /v1/hidden-agents/set
// `{agentId, hidden}` -> the new snapshot. The route is Admin, so the
// dispatcher already refused remote non-admin peers. The dispatcher
// does NOT refuse a hidden agentId in this body: the Bun check on
// this route guards provider-hidden/access-blocked ids, never the
// user list being edited — refusing it here would make unhide
// impossible.
func hiddenSetRoute(s HiddenAgentStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "hidden")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		var hide bool
		if err := json.Unmarshal(raw["hidden"], &hide); err != nil {
			return Result{}, errInvalid("hidden must be a boolean")
		}
		snapshot, err := s.Set(agentID, hide)
		if err != nil {
			return Result{}, errInvalid(err.Error())
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agents": snapshotBody(snapshot),
		}}, nil
	}
}

// snapshotBody renders hidden entries as the wire snapshot: a
// non-nil list so the wire renders [] instead of null.
func snapshotBody(snapshot []hidden.Entry) []map[string]any {
	out := make([]map[string]any, 0, len(snapshot))
	for _, e := range snapshot {
		out = append(out, map[string]any{"agentId": e.AgentID, "hiddenAt": e.HiddenAt})
	}
	return out
}

// decodeEmptyBody requires an empty body ({} or absent), the codec of
// the hidden-agents read route (adminRoute(empty, snapshot)).
func decodeEmptyBody(body json.RawMessage) error {
	if len(body) == 0 {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return errInvalid("request body must be a JSON object")
	}
	if len(raw) != 0 {
		return errInvalid("request body must be empty")
	}
	return nil
}
