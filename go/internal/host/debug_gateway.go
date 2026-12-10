package host

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// Debug gateway (Camada 1) on the local control socket: read-only
// dumps for the bugs in docs/bugs-current.md (B2 "thinking" never
// closes, B3 whether the connected peer claims
// conversation-delta-item-type-v1). The contract is the one sketched
// in docs/next-session.md § "Gateway de debug":
//
//	GET /v1/debug/peer          last peer claims (raw + expanded)
//	GET /v1/debug/capabilities  live announced capability set
//	GET /v1/debug/events        ring buffer (type/seq/bytes/itemType)
//	GET /v1/debug/turns         active turns + last status
//
// This file is only the HTTP surface over a DebugProvider. It has no
// dependency on the daemon, the remote glue or the turn driver (only
// the standard library plus the local types below), so the
// coordinator wires a real provider in the daemon assembly and this
// handler stays testable with a fake. Nothing is invented here: when
// no provider is attached every route answers 503
// ("debug_unavailable") instead of fabricating peer, event or turn
// data. These are control-socket routes, not team-API capabilities:
// nothing here is announced through the router.
//
// Real producer seams the coordinator's provider reads (verified in
// this tree): peerState.sessionID/caps/nextSeq and peerProtocol=10
// (internal/remote/remote.go, peer.go — caps already hold the
// V10-expanded claim set, the raw claimed/absent lists must be kept
// alongside), Router.Capabilities() (internal/teamapi), the per-peer
// sequence and byte count in sendEvent plus the payload's itemType
// field (internal/remote/events.go), and
// Driver.AgentEventsFinalActiveTurns (internal/turns).

// DebugProvider is the live-state source the debug gateway renders.
// Implementations must be safe for concurrent use (the control
// socket serves requests concurrently) and must return snapshots,
// not references to mutable state.
type DebugProvider interface {
	// PeerDebug returns the last authenticated peer: identity,
	// protocol, session and capability claims, raw (as claimed,
	// including any V10 marker/absent encoding) and expanded
	// (baseline − absent, ready for gates). The zero PeerInfo means
	// no peer has been seen yet.
	PeerDebug() PeerInfo
	// CapabilitiesDebug returns the capability set announced live
	// (the host's served set, e.g. Router.Capabilities()).
	CapabilitiesDebug() []string
	// EventsDebug returns ring-buffer entries with Seq > since, in
	// seq order, at most limit of them (limit is already clamped by
	// the gateway; see debugEventsDefaultLimit/MaxLimit).
	EventsDebug(since, limit int) []EventEntry
	// TurnsDebug returns the currently active turns and the last
	// finished turn's status/id ("" when no turn has finished).
	TurnsDebug() TurnsInfo
}

// PeerInfo is one peer dump for /v1/debug/peer. Protocol is a string
// here (the teamapi/remote protocol is an int, peerProtocol=10) so
// the dump can carry a future named/honest-empty value without a
// type change; the provider formats it.
type PeerInfo struct {
	PeerID       string   `json:"peerId"`
	SessionID    string   `json:"sessionId"`
	Protocol     string   `json:"protocol"`
	CapsRaw      []string `json:"capsRaw"`
	CapsExpanded []string `json:"capsExpanded"`
}

// EventEntry is one ring-buffer row for /v1/debug/events: the wire
// type, the per-peer sequence sendEvent assigned, the marshaled
// byte count and the payload itemType ("" when the payload carries
// none — exactly the B3 signal when missing on a delta).
type EventEntry struct {
	Seq      int    `json:"seq"`
	Type     string `json:"type"`
	Bytes    int    `json:"bytes"`
	ItemType string `json:"itemType"`
}

// ActiveTurn is one running turn for /v1/debug/turns.
type ActiveTurn struct {
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

// TurnsInfo is the /v1/debug/turns payload: active turns plus the
// last finished turn's status and id ("" when none finished yet).
type TurnsInfo struct {
	Active     []ActiveTurn `json:"active"`
	LastStatus string       `json:"lastStatus"`
	LastTurnID string       `json:"lastTurnId"`
}

const (
	debugEventsDefaultLimit = 100
	debugEventsMaxLimit     = 1000
)

// Response envelopes. Plain structs (not maps) keep the wire shape
// pinned by the tags above; fields are never omitempty because a
// debug dump must show empty values as empty, not hide them.
type debugPeerResponse struct {
	OK   bool     `json:"ok"`
	Peer PeerInfo `json:"peer"`
}

type debugCapabilitiesResponse struct {
	OK           bool     `json:"ok"`
	Capabilities []string `json:"capabilities"`
}

type debugEventsResponse struct {
	OK     bool         `json:"ok"`
	Events []EventEntry `json:"events"`
}

type debugTurnsResponse struct {
	OK    bool      `json:"ok"`
	Turns TurnsInfo `json:"turns"`
}

type debugErrorResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// DebugRoutes returns the debug gateway handler table, keyed by
// path, ready to merge into the control handler's route map
// (App.Handler) or to register one by one. A nil provider still
// returns the full table: every route then answers 503
// debug_unavailable, which is the honest "no producer wired yet"
// answer. The handlers never panic on a nil provider.
func DebugRoutes(p DebugProvider) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/v1/debug/peer": func(w http.ResponseWriter, r *http.Request) {
			if !debugGuard(w, r, p) {
				return
			}
			peer := p.PeerDebug()
			peer.CapsRaw = debugNonNilStrings(peer.CapsRaw)
			peer.CapsExpanded = debugNonNilStrings(peer.CapsExpanded)
			writeDebugJSON(w, http.StatusOK, debugPeerResponse{OK: true, Peer: peer})
		},
		"/v1/debug/capabilities": func(w http.ResponseWriter, r *http.Request) {
			if !debugGuard(w, r, p) {
				return
			}
			writeDebugJSON(w, http.StatusOK, debugCapabilitiesResponse{
				OK:           true,
				Capabilities: debugNonNilStrings(p.CapabilitiesDebug()),
			})
		},
		"/v1/debug/events": func(w http.ResponseWriter, r *http.Request) {
			if !debugGuard(w, r, p) {
				return
			}
			since, limit := parseDebugEventsQuery(r)
			events := p.EventsDebug(since, limit)
			if events == nil {
				events = []EventEntry{}
			}
			writeDebugJSON(w, http.StatusOK, debugEventsResponse{OK: true, Events: events})
		},
		"/v1/debug/turns": func(w http.ResponseWriter, r *http.Request) {
			if !debugGuard(w, r, p) {
				return
			}
			turns := p.TurnsDebug()
			if turns.Active == nil {
				turns.Active = []ActiveTurn{}
			}
			writeDebugJSON(w, http.StatusOK, debugTurnsResponse{OK: true, Turns: turns})
		},
	}
}

// AttachDebug registers DebugRoutes(p) on mux. It is the
// ServeMux-shaped alternative to merging the map into
// App.Handler; use one or the other for a given server, not both
// (duplicate pattern registration panics). A nil mux is a no-op.
func AttachDebug(mux *http.ServeMux, p DebugProvider) {
	if mux == nil {
		return
	}
	for path, handler := range DebugRoutes(p) {
		mux.Handle(path, handler)
	}
}

// debugGuard enforces the two preconditions every debug route
// shares, in routing-then-handler order: a non-GET method is 405
// (with Allow: GET) even when no provider is attached, and a nil
// provider is 503 debug_unavailable. It reports whether the
// handler may proceed. Note the classic Go trap: a typed-nil
// provider passed as the interface is not == nil; pass an untyped
// nil (DebugRoutes(nil)) to mean "no producer".
func debugGuard(w http.ResponseWriter, r *http.Request, p DebugProvider) bool {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeDebugJSON(w, http.StatusMethodNotAllowed, debugErrorResponse{OK: false, Error: "method_not_allowed"})
		return false
	}
	if p == nil {
		writeDebugJSON(w, http.StatusServiceUnavailable, debugErrorResponse{OK: false, Error: "debug_unavailable"})
		return false
	}
	return true
}

// parseDebugEventsQuery reads ?since=&limit= with the same
// tolerance as handleLogs: a missing or non-numeric value falls
// back to the default (since 0, limit 100), since clamps at 0 and
// limit clamps into [1, 1000] with <= 0 meaning the default.
func parseDebugEventsQuery(r *http.Request) (since, limit int) {
	since = 0
	if raw := r.URL.Query().Get("since"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			since = parsed
		}
	}
	if since < 0 {
		since = 0
	}
	limit = debugEventsDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > debugEventsMaxLimit {
		limit = debugEventsMaxLimit
	}
	return since, limit
}

// debugNonNilStrings copies a provider slice into a non-nil slice
// so an empty claim/capability set renders as [] in JSON, never
// null. The copy also detaches the response from provider-owned
// backing arrays.
func debugNonNilStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// writeDebugJSON marshals before writing so a marshal failure can
// still become a 500 envelope instead of a half-written 200. The
// payloads here are plain structs of strings/ints/slices, so the
// failure path is defensive only; it never leaks the encode error.
func writeDebugJSON(w http.ResponseWriter, status int, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		value = debugErrorResponse{OK: false, Error: "encode_failed"}
		raw, err = json.Marshal(value)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error":"encode_failed"}`))
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte("\n"))
}
