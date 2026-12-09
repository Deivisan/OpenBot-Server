// Computer activity surface (computer-activity-v1.ts over
// admin-wire.ts; Bun route-computer-activity.ts):
//   - POST /v1/client/activity {idleSeconds} -> {phones}
//
// Who produces what (fork evidence): the PRODUCER is the desktop app
// (main process): RemoteServerManager.ComputerActivityReport reads
// powerMonitor.getSystemIdleTime() and reports, per joined server
// that advertises this capability, the whole seconds since the last
// keyboard/mouse input on THAT computer (any app). The web client
// cannot read OS idle time and never sends it. The host is the
// INGESTOR: PushNotificationService.computerInput(sessionId,
// memberId, idleSeconds) keeps the input time of each reporting
// session in memory (pruning entries at least
// max(awayAfterMs, LONGEST_AWAY_MS) old at the next report, and
// deleting a session's entry at session end), merges it into the
// last-use-elsewhere lookup so a phone of the same member stays
// quiet until that input ages past the away window, and answers
// {phones}: whether any registration belongs to the calling member
// (the desktop then pauses reporting to hosts with no phone — the
// privacy gate of scripts/computer-activity-e2e.ts). The route is in
// Bun's PASSIVE_ROUTES: reporting input never counts as client use
// (it does not move lastClientUseAt, hence does not keep a hosted
// server alive).
//
// Bun HEADLESS state (the parity target): packages/server-headless
// constructs a real PushNotificationService and passes it to
// TeamApiServer (main.ts:1058-1084,1136), so #servedCapabilities
// (team-api-server.ts:3873-3880) ANNOUNCES computer-activity-v1 and
// routeComputerActivity answers it. The headless host has no local
// desktop producer of its own (its atHostComputer is always false),
// but the route is a client-reported ingestion surface, so it is
// fully served headless — the federation shape, not Electron-only.
//
// Go mapping (this file is the ingestion store + route; the push
// service is the consumer, through its existing Options seam):
//   - ComputerActivityTracker is the #computerInput map (in-memory
//     only, session-keyed, same pruning and kept window) plus the
//     LastUseElsewhere merge source. It is exported so the daemon
//     can hand Tracker.LastUseElsewhere to push.Options (merged with
//     any future session-use source; the coordinator line is in the
//     lane report) and call Tracker.Remove when a session ends.
//   - Phones is the registration scan (Bun: any stored registration
//     with stored.memberId === memberId). The coordinator backs it
//     with the push registrations (store list or a Service method);
//     this lane never touches internal/push.
//   - Announce policy (the repo invariant: announce only with route
//   - producer + test): announced ONLY when Phones is wired — the
//     Bun announce gate is exactly "pushNotifications present". The
//     route still attaches without it and then answers an honest 400
//     unsupported (the declared-unserved mapping), after the peer
//     gates, and records nothing.
//
// Gates mirror the Bun route order, mapped to the Go frame (the
// lanes' precedents): the authenticated peer (session + member,
// pushPeer 401, the push-registration precedent), then the
// peer-claim gate — a peer claiming a non-nil capability list
// without computer-activity-v1 gets the Bun fallthrough answer
// (routeComputerActivity returns "unmatched", the server answers
// 404 routeNotFound), while a nil list (local socket, tests) passes
// (the browser-empty/queue-hold precedent). Body validation follows
// the contract codec (adminRoute fields({idleSeconds: count})): a
// safe non-negative integer; failures answer 400 "Invalid admin
// count." (the admin-wire decoder text), the usual Go mapping for
// decoder throws Bun surfaces masked. Key exactness is the Go
// exact-body precedent (decodeExactBody). No Admin flag: the Bun
// route has no requireAdmin (any authenticated member reports).
package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Capability and route names (computer-activity-v1.ts).
const (
	ComputerActivityCapability = "computer-activity-v1"
	ComputerActivityRoute      = "/v1/client/activity"
)

// ComputerActivityLongestAwayMs is LONGEST_AWAY_MS
// (notification-rule-filters.ts): the largest NOTIFICATION_AWAY_SECONDS
// choice (600s, ipc-notification-rules.ts) in milliseconds. The kept
// window for a reported input is max(awayAfterMs, this).
const ComputerActivityLongestAwayMs int64 = 600_000

// clientUseRouteNotFoundText is Bun's error.team.routeNotFound source
// text, the answer of the fallthrough 404 both client-use routes end
// at when their gate refuses (route-computer-activity.ts and
// route-focus-use.ts return "unmatched").
const clientUseRouteNotFoundText = "Route not found."

// computerInputEntry is one session's last reported computer input
// (#computerInput value: {memberId, at}).
type computerInputEntry struct {
	memberID string
	at       int64 // unix milliseconds
}

// ComputerActivityTracker is the in-memory ingestion store for
// client-reported computer activity (PushNotificationService
// #computerInput). The zero value is usable (lazy map init, real
// clock, the default away window).
type ComputerActivityTracker struct {
	mu          sync.Mutex
	now         func() int64 // unix milliseconds; nil = time.Now
	awayAfterMs int64        // desktop-use window; 0 = push.DefaultAwayAfter
	input       map[string]computerInputEntry
}

// NewComputerActivityTracker returns a tracker with the given
// desktop-use window (the push service's awayAfterMs; 0 applies the
// push default) and clock (nil = the real clock). The kept window is
// max(awayAfterMs, ComputerActivityLongestAwayMs), as in Bun.
func NewComputerActivityTracker(awayAfterMs int64, now func() int64) *ComputerActivityTracker {
	return &ComputerActivityTracker{now: now, awayAfterMs: awayAfterMs}
}

// nowMs reads the tracker clock (nil-safe).
func (t *ComputerActivityTracker) nowMs() int64 {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now().UnixMilli()
}

// keptMs is the retention window (Bun: Math.max(awayAfterMs,
// LONGEST_AWAY_MS)).
func (t *ComputerActivityTracker) keptMs() int64 {
	var awayAfterMs int64
	if t != nil {
		awayAfterMs = t.awayAfterMs
	}
	if awayAfterMs == 0 {
		awayAfterMs = push.DefaultAwayAfter.Milliseconds()
	}
	if awayAfterMs < ComputerActivityLongestAwayMs {
		return ComputerActivityLongestAwayMs
	}
	return awayAfterMs
}

// Record ingests one activity report (Bun computerInput minus the
// phones answer, which the route computes from its Phones seam):
// prune entries at least the kept window old, then keep this
// session's input time (now - idleSeconds) only while it is younger
// than the kept window, else drop the session's entry. A nil tracker
// records nothing.
func (t *ComputerActivityTracker) Record(sessionID, memberID string, idleSeconds int64) {
	if t == nil {
		return
	}
	now := t.nowMs()
	kept := t.keptMs()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.input == nil {
		t.input = make(map[string]computerInputEntry)
	}
	for other, in := range t.input {
		if now-in.at >= kept {
			delete(t.input, other)
		}
	}
	if idleSeconds < 0 {
		idleSeconds = 0
	}
	if idleSeconds > math.MaxInt64/1000 {
		delete(t.input, sessionID)
		return
	}
	at := now - idleSeconds*1000
	if now-at < kept {
		t.input[sessionID] = computerInputEntry{memberID: memberID, at: at}
	} else {
		delete(t.input, sessionID)
	}
}

// LastUseElsewhere returns the latest computer-input time reported
// by another session of the member (Bun #lastUseElsewhere's
// #computerInput half; the caller merges it with any session-use
// source, taking the max). The second result is false when no other
// session has reported.
func (t *ComputerActivityTracker) LastUseElsewhere(memberID, sessionID string) (int64, bool) {
	if t == nil {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var last int64
	found := false
	for other, in := range t.input {
		if other != sessionID && in.memberID == memberID && (!found || in.at > last) {
			last = in.at
			found = true
		}
	}
	return last, found
}

// Remove drops a session's reported input (Bun: remove(sessionId)
// deletes the #computerInput entry at session end). The coordinator
// calls it wherever it ends a push session.
func (t *ComputerActivityTracker) Remove(sessionID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.input, sessionID)
}

// ComputerActivityDeps is everything the computer-activity route
// needs.
//
//   - Tracker is the ingestion store; nil builds one from
//     AwayAfterMs/Now. The returned tracker is the one to hand to
//     the push service (LastUseElsewhere merge) — build it with
//     NewComputerActivityTracker BEFORE constructing the push
//     service when the merge must be wired at construction.
//   - Phones reports whether any push registration belongs to the
//     member (the {phones} answer). Nil leaves the capability
//     unannounced and the route answering an honest 400 unsupported:
//     the Bun announce gate is pushNotifications present, and the
//     phones scan is that producer here.
//   - AwayAfterMs/Now configure a built tracker (ignored when
//     Tracker is set).
type ComputerActivityDeps struct {
	Tracker     *ComputerActivityTracker
	Phones      func(memberID string) bool
	AwayAfterMs int64
	Now         func() int64
}

// WithComputerActivity appends the computer-activity route (the
// With* pattern: append routes, ensure the manifest entry
// idempotently, announce only with the complete producer). Call it
// once at startup; a second call is a no-op returning (nil, nil). It
// returns the tracker in use and the capability names it announced
// (for the daemon to log).
func (r *Router) WithComputerActivity(deps ComputerActivityDeps) (*ComputerActivityTracker, []string) {
	tracker := deps.Tracker
	if tracker == nil {
		tracker = NewComputerActivityTracker(deps.AwayAfterMs, deps.Now)
	}
	svc := &computerActivityService{tracker: tracker, phones: deps.Phones}
	routes := []Route{
		{Method: "POST", Pattern: ComputerActivityRoute, Capability: ComputerActivityCapability, Handler: svc.report},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == ComputerActivityCapability {
			return nil, nil
		}
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(ComputerActivityCapability, routeRefsOf(routes))
	announced := []string{}
	if deps.Phones != nil {
		r.setAnnouncedLocked(ComputerActivityCapability)
		announced = append(announced, ComputerActivityCapability)
	}
	return tracker, announced
}

type computerActivityService struct {
	tracker *ComputerActivityTracker
	phones  func(memberID string) bool
}

// report serves POST /v1/client/activity {idleSeconds} -> {phones}.
// Gate order mirrors route-computer-activity.ts: the ingestion
// producer must exist (here: the Phones seam, whose absence is the
// Go declared-unserved 400) and the peer must claim the capability
// (absence is Bun's "unmatched" fallthrough 404); the body is read
// only after both gates.
func (s *computerActivityService) report(_ context.Context, req Request) (Result, error) {
	peer, err := pushPeer(req)
	if err != nil {
		return Result{}, err
	}
	if !clientUsePeerClaimed(peer, ComputerActivityCapability) {
		return Result{}, errNotFound(clientUseRouteNotFoundText)
	}
	if s.phones == nil {
		return Result{}, errUnsupported("computer activity unsupported")
	}
	raw, err := decodeExactBody(req.Body, "idleSeconds")
	if err != nil {
		return Result{}, err
	}
	idleSeconds, err := decodeComputerActivityCount(raw["idleSeconds"])
	if err != nil {
		return Result{}, err
	}
	s.tracker.Record(peer.SessionID, peer.MemberID, idleSeconds)
	return Result{Status: http.StatusOK, Body: map[string]any{"phones": s.phones(peer.MemberID)}}, nil
}

// clientUsePeerClaimed reports whether the peer claimed capability.
// A nil list (local socket, tests) passes — there is no remote peer
// to protect (the browser-empty/queue-hold frame adaptation).
func clientUsePeerClaimed(peer PeerContext, capability string) bool {
	if peer.Capabilities == nil {
		return true
	}
	for _, claimed := range peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// decodeComputerActivityCount decodes the idleSeconds field (the
// contract's count decoder, admin-wire.ts): a JSON number that is a
// safe non-negative integer. Anything else is a 400 with the decoder
// text.
func decodeComputerActivityCount(encoded json.RawMessage) (int64, error) {
	invalid := func() (int64, error) {
		return 0, errInvalid("Invalid admin count.")
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return invalid()
	}
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 ||
		math.Trunc(number) != number || number > 9_007_199_254_740_991 {
		return invalid()
	}
	return int64(number), nil
}
