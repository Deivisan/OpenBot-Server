package host

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// fakeDebugProvider is the hermetic DebugProvider for the gateway
// tests: fixed snapshots in, recorded EventsDebug arguments out. It
// honours the provider contract (seq > since, seq order, at most
// limit) so the tests observe exactly what the gateway forwards.
type fakeDebugProvider struct {
	peer       PeerInfo
	caps       []string
	events     []EventEntry
	turns      TurnsInfo
	lastSince  int
	lastLimit  int
	eventsHits int
}

var _ DebugProvider = (*fakeDebugProvider)(nil)

func (f *fakeDebugProvider) PeerDebug() PeerInfo { return f.peer }

func (f *fakeDebugProvider) CapabilitiesDebug() []string { return f.caps }

func (f *fakeDebugProvider) EventsDebug(since, limit int) []EventEntry {
	f.lastSince = since
	f.lastLimit = limit
	f.eventsHits++
	out := []EventEntry{}
	for _, entry := range f.events {
		if entry.Seq <= since {
			continue
		}
		out = append(out, entry)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (f *fakeDebugProvider) TurnsDebug() TurnsInfo { return f.turns }

// debugDo serves one request through a gateway handler with an
// httptest recorder: no listener, no network, no sleep.
func debugDo(t *testing.T, handler http.HandlerFunc, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(method, target, nil))
	return rec
}

// debugDecode unmarshals a recorder body into the test's own wire
// struct (field names pinned here, independently of the gateway's
// envelope types).
func debugDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var body T
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON (%v): %s", err, rec.Body.String())
	}
	return body
}

func TestDebugRoutesKeys(t *testing.T) {
	routes := DebugRoutes(&fakeDebugProvider{})
	want := []string{"/v1/debug/peer", "/v1/debug/capabilities", "/v1/debug/events", "/v1/debug/turns"}
	if len(routes) != len(want) {
		t.Fatalf("DebugRoutes returned %d routes, want %d", len(routes), len(want))
	}
	for _, path := range want {
		if _, ok := routes[path]; !ok {
			t.Errorf("DebugRoutes missing %q", path)
		}
	}
	// A nil provider still yields the full table (503, not 404).
	if got := len(DebugRoutes(nil)); got != len(want) {
		t.Errorf("DebugRoutes(nil) returned %d routes, want %d", got, len(want))
	}
}

func TestDebugPeer(t *testing.T) {
	tests := []struct {
		name string
		peer PeerInfo
	}{
		{
			name: "with raw and expanded caps",
			peer: PeerInfo{
				PeerID:       "peer-1",
				SessionID:    "sess-1",
				Protocol:     "10",
				CapsRaw:      []string{"capability-baseline-v1", "conversation-delta-item-type-v1"},
				CapsExpanded: []string{"capability-baseline-v1", "conversation-delta-item-type-v1", "agent-tasks-v1"},
			},
		},
		{
			name: "no peer yet (zero value, nil caps)",
			peer: PeerInfo{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := &fakeDebugProvider{peer: tt.peer}
			rec := debugDo(t, DebugRoutes(provider)["/v1/debug/peer"], http.MethodGet, "/v1/debug/peer")

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/debug/peer = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			if ctype := rec.Header().Get("Content-Type"); ctype != "application/json" {
				t.Errorf("content-type = %q, want application/json", ctype)
			}
			body := debugDecode[struct {
				OK   bool     `json:"ok"`
				Peer PeerInfo `json:"peer"`
			}](t, rec)
			if !body.OK {
				t.Errorf("ok = false, want true (body %s)", rec.Body.String())
			}
			// Wire field names, not just the decoded struct: a
			// renamed tag must fail here even though PeerInfo tags
			// drive both sides of this decode.
			for _, field := range []string{`"peerId"`, `"sessionId"`, `"protocol"`, `"capsRaw"`, `"capsExpanded"`} {
				if !strings.Contains(rec.Body.String(), field) {
					t.Errorf("body missing field %s: %s", field, rec.Body.String())
				}
			}
			if body.Peer.PeerID != tt.peer.PeerID || body.Peer.SessionID != tt.peer.SessionID || body.Peer.Protocol != tt.peer.Protocol {
				t.Errorf("peer identity = %+v, want id/session/protocol of %+v", body.Peer, tt.peer)
			}
			wantRaw := tt.peer.CapsRaw
			if wantRaw == nil {
				wantRaw = []string{}
			}
			wantExpanded := tt.peer.CapsExpanded
			if wantExpanded == nil {
				wantExpanded = []string{}
			}
			if !slices.Equal(body.Peer.CapsRaw, wantRaw) {
				t.Errorf("capsRaw = %v, want %v", body.Peer.CapsRaw, wantRaw)
			}
			if !slices.Equal(body.Peer.CapsExpanded, wantExpanded) {
				t.Errorf("capsExpanded = %v, want %v", body.Peer.CapsExpanded, wantExpanded)
			}
			if tt.peer.CapsRaw == nil && !strings.Contains(rec.Body.String(), `"capsRaw":[]`) {
				t.Errorf("nil capsRaw must render as [], body: %s", rec.Body.String())
			}
		})
	}
}

func TestDebugCapabilities(t *testing.T) {
	tests := []struct {
		name string
		caps []string
	}{
		{name: "announced set", caps: []string{"agent-tasks-v1", "conversation-delta-item-type-v1"}},
		{name: "empty set (nil from provider)", caps: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := &fakeDebugProvider{caps: tt.caps}
			rec := debugDo(t, DebugRoutes(provider)["/v1/debug/capabilities"], http.MethodGet, "/v1/debug/capabilities")

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/debug/capabilities = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			body := debugDecode[struct {
				OK           bool     `json:"ok"`
				Capabilities []string `json:"capabilities"`
			}](t, rec)
			if !body.OK {
				t.Errorf("ok = false, want true")
			}
			want := tt.caps
			if want == nil {
				want = []string{}
			}
			if !slices.Equal(body.Capabilities, want) {
				t.Errorf("capabilities = %v, want %v", body.Capabilities, want)
			}
			if tt.caps == nil && !strings.Contains(rec.Body.String(), `"capabilities":[]`) {
				t.Errorf("nil capabilities must render as [], body: %s", rec.Body.String())
			}
		})
	}
}

func TestDebugEvents(t *testing.T) {
	ring := []EventEntry{
		{Seq: 1, Type: "turn-started", Bytes: 120},
		{Seq: 2, Type: "conversation-delta", Bytes: 340, ItemType: "commentary"},
		{Seq: 3, Type: "runtime-snapshot", Bytes: 10240},
		{Seq: 18, Type: "conversation-delta", Bytes: 90, ItemType: "commentary"},
		{Seq: 20, Type: "turn-completed", Bytes: 200},
	}
	tests := []struct {
		name      string
		target    string
		wantSince int
		wantLimit int
		wantSeqs  []int
	}{
		{name: "defaults without query", target: "/v1/debug/events", wantSince: 0, wantLimit: 100, wantSeqs: []int{1, 2, 3, 18, 20}},
		{name: "since filters older entries", target: "/v1/debug/events?since=2", wantSince: 2, wantLimit: 100, wantSeqs: []int{3, 18, 20}},
		{name: "limit truncates", target: "/v1/debug/events?since=2&limit=2", wantSince: 2, wantLimit: 2, wantSeqs: []int{3, 18}},
		{name: "limit zero falls back to default", target: "/v1/debug/events?limit=0", wantSince: 0, wantLimit: 100, wantSeqs: []int{1, 2, 3, 18, 20}},
		{name: "non-numeric values fall back to defaults", target: "/v1/debug/events?since=x&limit=abc", wantSince: 0, wantLimit: 100, wantSeqs: []int{1, 2, 3, 18, 20}},
		{name: "negative since and oversized limit clamp", target: "/v1/debug/events?since=-3&limit=99999", wantSince: 0, wantLimit: 1000, wantSeqs: []int{1, 2, 3, 18, 20}},
		{name: "since beyond the ring is empty", target: "/v1/debug/events?since=99", wantSince: 99, wantLimit: 100, wantSeqs: []int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := &fakeDebugProvider{events: ring}
			rec := debugDo(t, DebugRoutes(provider)["/v1/debug/events"], http.MethodGet, tt.target)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200 (body %s)", tt.target, rec.Code, rec.Body.String())
			}
			if provider.eventsHits != 1 || provider.lastSince != tt.wantSince || provider.lastLimit != tt.wantLimit {
				t.Errorf("provider saw (hits=%d since=%d limit=%d), want (1, %d, %d)",
					provider.eventsHits, provider.lastSince, provider.lastLimit, tt.wantSince, tt.wantLimit)
			}
			body := debugDecode[struct {
				OK     bool         `json:"ok"`
				Events []EventEntry `json:"events"`
			}](t, rec)
			if !body.OK {
				t.Errorf("ok = false, want true")
			}
			gotSeqs := make([]int, 0, len(body.Events))
			for _, entry := range body.Events {
				gotSeqs = append(gotSeqs, entry.Seq)
			}
			if !slices.Equal(gotSeqs, tt.wantSeqs) {
				t.Errorf("event seqs = %v, want %v (body %s)", gotSeqs, tt.wantSeqs, rec.Body.String())
			}
			if len(tt.wantSeqs) == 0 && !strings.Contains(rec.Body.String(), `"events":[]`) {
				t.Errorf("empty ring must render as [], body: %s", rec.Body.String())
			}
		})
	}

	t.Run("entry fields pass through untouched", func(t *testing.T) {
		t.Parallel()
		provider := &fakeDebugProvider{events: ring}
		rec := debugDo(t, DebugRoutes(provider)["/v1/debug/events"], http.MethodGet, "/v1/debug/events?since=1&limit=1")
		body := debugDecode[struct {
			OK     bool         `json:"ok"`
			Events []EventEntry `json:"events"`
		}](t, rec)
		want := EventEntry{Seq: 2, Type: "conversation-delta", Bytes: 340, ItemType: "commentary"}
		if len(body.Events) != 1 || body.Events[0] != want {
			t.Errorf("events = %+v, want [%+v]", body.Events, want)
		}
		for _, field := range []string{`"seq":2`, `"type":"conversation-delta"`, `"bytes":340`, `"itemType":"commentary"`} {
			if !strings.Contains(rec.Body.String(), field) {
				t.Errorf("body missing %s: %s", field, rec.Body.String())
			}
		}
	})
}

func TestDebugTurns(t *testing.T) {
	tests := []struct {
		name string
		info TurnsInfo
	}{
		{
			name: "active turns plus last finished",
			info: TurnsInfo{
				Active: []ActiveTurn{
					{AgentID: "agent-1", ThreadID: "thread-1", TurnID: "turn-9"},
					{AgentID: "agent-2", ThreadID: "thread-2", TurnID: "turn-10"},
				},
				LastStatus: "completed",
				LastTurnID: "turn-8",
			},
		},
		{
			name: "no turns yet (nil active)",
			info: TurnsInfo{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := &fakeDebugProvider{turns: tt.info}
			rec := debugDo(t, DebugRoutes(provider)["/v1/debug/turns"], http.MethodGet, "/v1/debug/turns")

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/debug/turns = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			body := debugDecode[struct {
				OK    bool      `json:"ok"`
				Turns TurnsInfo `json:"turns"`
			}](t, rec)
			if !body.OK {
				t.Errorf("ok = false, want true")
			}
			wantActive := tt.info.Active
			if wantActive == nil {
				wantActive = []ActiveTurn{}
			}
			if len(body.Turns.Active) != len(wantActive) {
				t.Fatalf("active = %+v, want %+v", body.Turns.Active, wantActive)
			}
			for i, want := range wantActive {
				if body.Turns.Active[i] != want {
					t.Errorf("active[%d] = %+v, want %+v", i, body.Turns.Active[i], want)
				}
			}
			if body.Turns.LastStatus != tt.info.LastStatus || body.Turns.LastTurnID != tt.info.LastTurnID {
				t.Errorf("last = (%q, %q), want (%q, %q)",
					body.Turns.LastStatus, body.Turns.LastTurnID, tt.info.LastStatus, tt.info.LastTurnID)
			}
			if tt.info.Active == nil && !strings.Contains(rec.Body.String(), `"active":[]`) {
				t.Errorf("nil active must render as [], body: %s", rec.Body.String())
			}
			for _, field := range []string{`"active"`, `"lastStatus"`, `"lastTurnId"`} {
				if !strings.Contains(rec.Body.String(), field) {
					t.Errorf("body missing field %s: %s", field, rec.Body.String())
				}
			}
			// Element field names only exist when active is non-empty
			// (an empty render `"active":[]` carries no element keys).
			if len(wantActive) > 0 {
				for _, field := range []string{`"agentId"`, `"threadId"`, `"turnId"`} {
					if !strings.Contains(rec.Body.String(), field) {
						t.Errorf("body missing field %s: %s", field, rec.Body.String())
					}
				}
			}
		})
	}
}

func TestDebugNilProvider(t *testing.T) {
	routes := DebugRoutes(nil)
	paths := []string{"/v1/debug/peer", "/v1/debug/capabilities", "/v1/debug/events", "/v1/debug/turns"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			rec := debugDo(t, routes[path], http.MethodGet, path)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("GET %s with nil provider = %d, want 503 (body %s)", path, rec.Code, rec.Body.String())
			}
			body := debugDecode[struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}](t, rec)
			if body.OK || body.Error != "debug_unavailable" {
				t.Errorf("body = %+v, want {ok:false error:debug_unavailable}", body)
			}
		})
	}
}

func TestDebugMethodNotAllowed(t *testing.T) {
	paths := []string{"/v1/debug/peer", "/v1/debug/capabilities", "/v1/debug/events", "/v1/debug/turns"}
	for _, path := range paths {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			t.Run(method+" "+path, func(t *testing.T) {
				t.Parallel()
				provider := &fakeDebugProvider{}
				rec := debugDo(t, DebugRoutes(provider)[path], method, path)
				if rec.Code != http.StatusMethodNotAllowed {
					t.Fatalf("%s %s = %d, want 405 (body %s)", method, path, rec.Code, rec.Body.String())
				}
				if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
					t.Errorf("Allow = %q, want GET", allow)
				}
				body := debugDecode[struct {
					OK    bool   `json:"ok"`
					Error string `json:"error"`
				}](t, rec)
				if body.OK || body.Error != "method_not_allowed" {
					t.Errorf("body = %+v, want {ok:false error:method_not_allowed}", body)
				}
				if provider.eventsHits != 0 {
					t.Errorf("provider must not be consulted on a rejected method")
				}
			})
		}
	}

	// Method is routing-level: it wins over the nil-provider 503.
	t.Run("POST with nil provider is still 405", func(t *testing.T) {
		t.Parallel()
		rec := debugDo(t, DebugRoutes(nil)["/v1/debug/peer"], http.MethodPost, "/v1/debug/peer")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /v1/debug/peer with nil provider = %d, want 405", rec.Code)
		}
	})
}

func TestAttachDebug(t *testing.T) {
	t.Parallel()
	provider := &fakeDebugProvider{peer: PeerInfo{PeerID: "peer-9", SessionID: "sess-9", Protocol: "10"}}
	mux := http.NewServeMux()
	AttachDebug(mux, provider)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/debug/peer", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("mux GET /v1/debug/peer = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	body := debugDecode[struct {
		OK   bool     `json:"ok"`
		Peer PeerInfo `json:"peer"`
	}](t, rec)
	if !body.OK || body.Peer.PeerID != "peer-9" || body.Peer.SessionID != "sess-9" {
		t.Errorf("peer = %+v (ok=%v), want peer-9/sess-9", body.Peer, body.OK)
	}

	// A nil mux is a documented no-op, not a panic.
	AttachDebug(nil, provider)
}
