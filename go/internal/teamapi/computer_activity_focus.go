// Focus-use surface (focus-use-v1.ts over admin-wire.ts; Bun
// route-focus-use.ts):
//   - POST /v1/client/focus {} -> {}
//
// Who produces what (fork evidence): the PRODUCER is any client app
// that has focus while its server is online — the desktop main
// process, the web client and the mobile app each ping through
// createFocusUsePing (packages/team-client/focus-use.ts): once at
// once, then every FOCUS_USE_INTERVAL_MS (4 minutes), for as long as
// the app window/page has focus. The host is the INGESTOR:
// TeamApiServer.#recordFocusUse(sessionId) keeps the focus period of
// each session apart from the generic #sessionUse (a focused desktop
// must not stop a phone's push), extending #lastClientUseAt only
// while the ping is within FOCUS_USE_LIMIT_MS (30 minutes) of the
// later of the period start and the session's last user action.
// lastClientUseAt is what keeps a HOSTED server's idle reporting
// alive (HostedServerActivity). The route is in Bun's PASSIVE_ROUTES,
// so the generic client-use path never counts a focus ping.
//
// Bun HEADLESS state (the parity target): only a hosted server
// advertises focus-use-v1 — the desktop wiring passes
// focusUse: hostedServer !== null (application-services.ts:3830) to
// TeamApiServer, and #servedCapabilities gates the capability on
// focusUse === true (team-api-server.ts:3883). packages/server-headless
// never passes focusUse, so the capability is NOT announced and
// routeFocusUse falls through "unmatched" to the server's 404
// routeNotFound for every caller. The Go host is a headless server
// (there is no hosted mode and no lastClientUseAt consumer here), so
// parity is: the route is DECLARED, the capability is NEVER announced
// in this lane, and with no recorder wired the route answers the
// Bun-headless fallthrough 404 verbatim.
//
// The tracker below is the complete #recordFocusUse producer
// (period/gap/limit/prune, session-use seam) so a future hosted
// wiring can serve the route without new logic. Wiring a tracker
// makes the route record and answer 200 {} (the Bun hosted-mode
// behavior, claim gate and all) but STILL does not announce:
// announcement belongs to the hosted mode that consumes
// LastClientUseAt, which does not exist in this host. The daemon
// must not wire a tracker today; clients gate their pings on the
// announcement, so the 404 state is invisible to them either way.
//
// Gates mirror route-focus-use.ts mapped to the Go frame: no
// recorder (the headless state) or a non-nil claimed-capability list
// without focus-use-v1 is Bun's "unmatched" — the 404 above —
// checked before the body; a nil claimed list (local socket, tests)
// passes the claim check (the browser-empty/queue-hold precedent).
// The body is the contract's empty codec (Go exact-body precedent).
// No Admin flag and no authenticated-peer requirement on the session
// id: the Bun route uses only the context sessionId (the member is
// never read); an empty local-socket session id records under "",
// exactly the keying the Bun map would use.
package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Capability and route names (focus-use-v1.ts).
const (
	FocusUseCapability = "focus-use-v1"
	FocusUseRoute      = "/v1/client/focus"
)

// FocusUseIntervalMs is FOCUS_USE_INTERVAL_MS (focus-use-v1.ts): the
// client ping cadence while focused.
const FocusUseIntervalMs int64 = 4 * 60_000

const (
	// focusUseLimitMs is FOCUS_USE_LIMIT_MS: a ping moves
	// lastClientUseAt only within 30 minutes of the period start
	// (the later of period start and last user action).
	focusUseLimitMs int64 = 30 * 60_000
	// focusUseGapMs is FOCUS_GAP_MS (2 * FOCUS_USE_INTERVAL_MS): a
	// ping arriving later than this after the previous one starts a
	// new focus period.
	focusUseGapMs int64 = 2 * FocusUseIntervalMs
	// focusUseSessionLimit and focusUseSessionMaxAgeMs are the
	// pruneSessions bounds (SESSION_USE_LIMIT / SESSION_USE_MAX_AGE_MS)
	// the Bun focus map shares with the session-use map.
	focusUseSessionLimit          = 200
	focusUseSessionMaxAgeMs int64 = 60 * 60 * 1000
)

// focusUseEntry is one session's focus period (#sessionFocus value:
// {since, at}).
type focusUseEntry struct {
	since int64 // period start (later of start and last user action)
	at    int64 // last ping time
}

// FocusUseTracker is the in-memory ingestion store for client focus
// pings (TeamApiServer #sessionFocus + #lastClientUseAt). The zero
// value is usable (lazy map init, real clock, no session-use source).
type FocusUseTracker struct {
	mu         sync.Mutex
	now        func() int64 // unix milliseconds; nil = time.Now
	sessionUse func(sessionID string) (int64, bool)
	focus      map[string]focusUseEntry

	lastClientUseAt    int64
	hasLastClientUseAt bool
}

// NewFocusUseTracker returns a tracker with the given clock (nil =
// the real clock) and session-use lookup (nil = no user action known;
// Bun #sessionUse.get(sessionId)?.at ?? 0). The session-use source
// belongs to the generic client-use tracking this host does not have
// yet; the coordinator supplies it when that lands.
func NewFocusUseTracker(now func() int64, sessionUse func(sessionID string) (int64, bool)) *FocusUseTracker {
	return &FocusUseTracker{now: now, sessionUse: sessionUse}
}

// nowMs reads the tracker clock (nil-safe).
func (t *FocusUseTracker) nowMs() int64 {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now().UnixMilli()
}

// Record ingests one focus ping (#recordFocusUse): continue the
// session's period when the gap since its last ping is at most
// focusUseGapMs, else start a new period now; lift the period start
// to the session's last user action when that is later; prune stale
// sessions over the limit; and advance lastClientUseAt only while
// the ping is within focusUseLimitMs of that start. A nil tracker
// records nothing.
func (t *FocusUseTracker) Record(sessionID string) {
	if t == nil {
		return
	}
	now := t.nowMs()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.focus == nil {
		t.focus = make(map[string]focusUseEntry)
	}
	start := now
	if previous, ok := t.focus[sessionID]; ok && now-previous.at <= focusUseGapMs {
		start = previous.since
	}
	since := start
	if t.sessionUse != nil {
		if usedAt, ok := t.sessionUse(sessionID); ok && usedAt > since {
			since = usedAt
		}
	}
	t.focus[sessionID] = focusUseEntry{since: since, at: now}
	if len(t.focus) > focusUseSessionLimit {
		for other, entry := range t.focus {
			if now-entry.at > focusUseSessionMaxAgeMs {
				delete(t.focus, other)
			}
		}
	}
	if now-since < focusUseLimitMs {
		t.lastClientUseAt = now
		t.hasLastClientUseAt = true
	}
}

// LastClientUseAt returns the last time a focus ping counted as
// client use (Bun lastClientUseAt), or false when none ever did. The
// hosted-mode idle reporter is its only consumer; this host has none
// yet.
func (t *FocusUseTracker) LastClientUseAt() (int64, bool) {
	if t == nil {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastClientUseAt, t.hasLastClientUseAt
}

// FocusUseDeps is everything the focus-use route needs.
//
//   - Tracker is the ingestion store (built with
//     NewFocusUseTracker). Nil is the Bun-headless state: the route
//     answers the fallthrough 404 and nothing is recorded. That is
//     the only wiring this host may use today (see the file header).
type FocusUseDeps struct {
	Tracker *FocusUseTracker
}

// WithFocusUse appends the focus-use route and its unannounced
// manifest entry (the With* pattern). The capability is NEVER
// announced here: Bun headless does not announce it, and this host
// has no hosted mode. Call it once at startup; a second call is a
// no-op returning (nil, nil). It returns the tracker it was given
// (nil in the headless-parity state) for the caller's logging.
func (r *Router) WithFocusUse(deps FocusUseDeps) (*FocusUseTracker, []string) {
	svc := &focusUseService{tracker: deps.Tracker}
	routes := []Route{
		{Method: "POST", Pattern: FocusUseRoute, Capability: FocusUseCapability, Handler: svc.ping},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == FocusUseCapability {
			return nil, nil
		}
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(FocusUseCapability, routeRefsOf(routes))
	return deps.Tracker, nil
}

type focusUseService struct {
	tracker *FocusUseTracker
}

// ping serves POST /v1/client/focus {} -> {}. With no recorder it is
// Bun's "unmatched" fallthrough (404, before any body read); with a
// recorder, an unclaimed capability is the same fallthrough, the
// empty body is validated, the ping is recorded, and the answer is
// 200 {} (route-focus-use.ts).
func (s *focusUseService) ping(_ context.Context, req Request) (Result, error) {
	if s.tracker == nil {
		return Result{}, errNotFound(clientUseRouteNotFoundText)
	}
	if !clientUsePeerClaimed(req.Peer, FocusUseCapability) {
		return Result{}, errNotFound(clientUseRouteNotFoundText)
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	s.tracker.Record(req.Peer.SessionID)
	return Result{Status: http.StatusOK, Body: json.RawMessage("{}")}, nil
}
