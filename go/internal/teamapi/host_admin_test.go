package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- host-admin-v1 / host-timezone-v1 / host-turn-limits-v1(+events) /
// --- host-agent-limit-v1 ------------------------------------------------------

type fakeHostIdentityUpdater struct {
	calls []HostIdentityUpdate
	err   error
}

func (f *fakeHostIdentityUpdater) UpdateHostIdentity(ctx context.Context, update HostIdentityUpdate) error {
	f.calls = append(f.calls, update)
	return f.err
}

type wireHostTimezone struct {
	Timezone       *string `json:"timezone"`
	SystemTimezone string  `json:"systemTimezone"`
}

type wireHostTurnLimits struct {
	TurnLimit             *HostTurnLimit `json:"turnLimit"`
	AutomaticTurnLimit    *int           `json:"automaticTurnLimit"`
	AgentTaskLimit        *int           `json:"agentTaskLimit"`
	DefaultAgentTaskLimit int            `json:"defaultAgentTaskLimit"`
}

type wireHostAgentLimit struct {
	Limit        *int `json:"limit"`
	DefaultLimit int  `json:"defaultLimit"`
	AgentCount   int  `json:"agentCount"`
}

func hostCapabilityAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

// hostAdminFullFixture wires every producer seam (identity fake,
// turn-limits hook, fixed system zone) over a two-agent fake store.
func hostAdminFullFixture(t *testing.T) (*Router, *fakeStore, string, *int, *fakeHostIdentityUpdater) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	store.addAgent("a2", `{"id":"a2","name":"Two"}`)
	dir := t.TempDir()
	changed := 0
	identity := &fakeHostIdentityUpdater{}
	router := NewRouter(store, "test")
	announced := router.WithHostAdmin(HostAdminDeps{
		Dir:   dir,
		Store: store,
		SystemTimezone: func() string {
			return "America/Sao_Paulo"
		},
		OnHostTurnLimitsChanged: func() {
			changed++
		},
		Identity: identity,
	})
	for _, want := range []string{
		HostAdminCapability, HostTimezoneCapability, HostTurnLimitsCapability,
		HostAgentLimitCapability, HostTurnLimitsEventsCapability,
	} {
		found := false
		for _, name := range announced {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("announced = %v, want %s included", announced, want)
		}
		if !hostCapabilityAnnounced(router, want) {
			t.Fatalf("%s not in Capabilities() after full wiring", want)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithHostAdmin: %v", err)
	}
	return router, store, dir, &changed, identity
}

func readHostTimezone(t *testing.T, router *Router) wireHostTimezone {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone", `{}`)
	if res.Status != 200 {
		t.Fatalf("timezone read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireHostTimezone](t, res)
}

func readHostTurnLimits(t *testing.T, router *Router) wireHostTurnLimits {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/turn-limits", `{}`)
	if res.Status != 200 {
		t.Fatalf("turn-limits read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireHostTurnLimits](t, res)
}

func readHostAgentLimit(t *testing.T, router *Router) wireHostAgentLimit {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-limit", `{}`)
	if res.Status != 200 {
		t.Fatalf("agent-limit read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[wireHostAgentLimit](t, res)
}

func TestHostAdminDefaultsAndRoundTrip(t *testing.T) {
	router, _, _, changed, _ := hostAdminFullFixture(t)

	// Defaults: no preference files yet.
	if got := readHostTimezone(t, router); got.Timezone != nil || got.SystemTimezone != "America/Sao_Paulo" {
		t.Fatalf("default timezone = %+v, want {null America/Sao_Paulo}", got)
	}
	if got := readHostTurnLimits(t, router); got.TurnLimit != nil || got.AutomaticTurnLimit != nil ||
		got.AgentTaskLimit != nil || got.DefaultAgentTaskLimit != DefaultHostAgentTaskLimit {
		t.Fatalf("default turn-limits = %+v, want all null + default 4", got)
	}
	if got := readHostAgentLimit(t, router); got.Limit != nil || got.DefaultLimit != HostAgentLimitDefault || got.AgentCount != 2 {
		t.Fatalf("default agent-limit = %+v, want {null 100 2}", got)
	}

	// Timezone round-trip, then clear.
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone/update", `{"timezone":"Europe/London"}`)
	if res.Status != 200 {
		t.Fatalf("timezone update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireHostTimezone](t, res); got.Timezone == nil || *got.Timezone != "Europe/London" {
		t.Fatalf("timezone update = %+v, want Europe/London", got)
	}
	if got := readHostTimezone(t, router); got.Timezone == nil || *got.Timezone != "Europe/London" {
		t.Fatalf("timezone after update = %+v, want Europe/London", got)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/timezone/update", `{"timezone":null}`)
	if res.Status != 200 || readHostTimezone(t, router).Timezone != nil {
		t.Fatalf("timezone clear status = %d, want 200 then null", res.Status)
	}

	// Turn-limits round-trip: numeric, unlimited, cleared. The
	// changed hook (host-turn-limits-changed producer) fires once
	// per successful update.
	turnUpdates := []string{
		`{"turnLimit":32,"agentTaskLimit":8}`,
		`{"turnLimit":"unlimited","agentTaskLimit":null}`,
		`{"turnLimit":null,"agentTaskLimit":null}`,
	}
	for _, body := range turnUpdates {
		res := dispatchJSON(t, router, "POST", "/v1/admin/host/turn-limits/update", body)
		if res.Status != 200 {
			t.Fatalf("turn-limits update %s status = %d, want 200 (%v)", body, res.Status, res.Body)
		}
	}
	if *changed != len(turnUpdates) {
		t.Fatalf("turn-limits changed hook = %d, want %d", *changed, len(turnUpdates))
	}
	if got := readHostTurnLimits(t, router); got.TurnLimit != nil || got.AgentTaskLimit != nil {
		t.Fatalf("turn-limits after clear = %+v, want null pair", got)
	}
	// Bounds are inclusive.
	for _, body := range []string{
		`{"turnLimit":1,"agentTaskLimit":64}`,
		`{"turnLimit":128,"agentTaskLimit":1}`,
	} {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/turn-limits/update", body); res.Status != 200 {
			t.Fatalf("turn-limits bound %s status = %d, want 200", body, res.Status)
		}
	}
	got := readHostTurnLimits(t, router)
	if got.TurnLimit == nil || got.TurnLimit.Unlimited || got.TurnLimit.Value != 128 {
		t.Fatalf("turn-limits after bound updates = %+v, want turnLimit 128", got)
	}

	// Agent-limit round-trip + clear.
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/agent-limit/update", `{"limit":42}`)
	if res.Status != 200 {
		t.Fatalf("agent-limit update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireHostAgentLimit](t, res); got.Limit == nil || *got.Limit != 42 || got.AgentCount != 2 {
		t.Fatalf("agent-limit update = %+v, want {42 100 2}", got)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/agent-limit/update", `{"limit":null}`)
	if res.Status != 200 || readHostAgentLimit(t, router).Limit != nil {
		t.Fatalf("agent-limit clear status = %d, want 200 then null", res.Status)
	}
}

func TestHostAdminAutomaticTurnLimitSeam(t *testing.T) {
	store := newFakeStore()
	for _, tc := range []struct {
		name string
		fn   func() *int
		want *int
	}{
		{"nil producer", nil, nil},
		{"valid producer", func() *int { v := 42; return &v }, func() *int { v := 42; return &v }()},
		{"out-of-range producer sanitized", func() *int { v := 9999; return &v }, nil},
		{"zero producer sanitized", func() *int { v := 0; return &v }, nil},
	} {
		router := NewRouter(store, "test")
		router.WithHostAdmin(HostAdminDeps{
			Dir:                t.TempDir(),
			AutomaticTurnLimit: tc.fn,
		})
		got := readHostTurnLimits(t, router)
		if (got.AutomaticTurnLimit == nil) != (tc.want == nil) {
			t.Fatalf("%s: automaticTurnLimit = %v, want %v", tc.name, got.AutomaticTurnLimit, tc.want)
		}
		if tc.want != nil && *got.AutomaticTurnLimit != *tc.want {
			t.Fatalf("%s: automaticTurnLimit = %d, want %d", tc.name, *got.AutomaticTurnLimit, *tc.want)
		}
	}
}

func TestHostAdminTimezoneValidation(t *testing.T) {
	router, _, _, _, _ := hostAdminFullFixture(t)
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone/update", `{"timezone":"UTC"}`); res.Status != 200 {
		t.Fatalf("seed update status = %d, want 200", res.Status)
	}
	longName, _ := json.Marshal(map[string]string{"timezone": strings.Repeat("A", 129)})
	astralOverflow, _ := json.Marshal(map[string]string{"timezone": strings.Repeat("😀", 65)}) // 130 UTF-16 units
	invalids := []string{
		`{"timezone":"Nowhere/Special"}`,
		`{"timezone":""}`,
		`{"timezone":"Local"}`,
		`{"timezone":"America/Sao_Paulo "}`,
		`{"timezone":42}`,
		`{"timezone":true}`,
		`{}`,
		`{"timezone":"UTC","extra":1}`,
		string(longName),
		string(astralOverflow),
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone/update", body); res.Status != 400 {
			t.Errorf("timezone update %s status = %d, want 400", body, res.Status)
		}
	}
	if got := readHostTimezone(t, router); got.Timezone == nil || *got.Timezone != "UTC" {
		t.Fatalf("timezone after invalids = %+v, want unchanged UTC", got)
	}
	// The read route takes an empty body only.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone", `{"x":1}`); res.Status != 400 {
		t.Fatalf("timezone read with body status = %d, want 400", res.Status)
	}
	if !IsValidHostTimezone("America/Sao_Paulo") || !IsValidHostTimezone("UTC") ||
		IsValidHostTimezone("") || IsValidHostTimezone("Local") || IsValidHostTimezone("Nowhere/Special") {
		t.Fatal("IsValidHostTimezone table mismatch")
	}
}

func TestHostAdminTurnLimitsValidation(t *testing.T) {
	router, _, _, changed, _ := hostAdminFullFixture(t)
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/turn-limits/update", `{"turnLimit":8,"agentTaskLimit":2}`); res.Status != 200 {
		t.Fatalf("seed update status = %d, want 200", res.Status)
	}
	seedHook := *changed
	invalids := []string{
		`{"turnLimit":0,"agentTaskLimit":2}`,
		`{"turnLimit":129,"agentTaskLimit":2}`,
		`{"turnLimit":2.5,"agentTaskLimit":2}`,
		`{"turnLimit":"3","agentTaskLimit":2}`,
		`{"turnLimit":"Unlimited","agentTaskLimit":2}`,
		`{"turnLimit":true,"agentTaskLimit":2}`,
		`{"turnLimit":8,"agentTaskLimit":0}`,
		`{"turnLimit":8,"agentTaskLimit":65}`,
		`{"turnLimit":8,"agentTaskLimit":2.5}`,
		`{"turnLimit":8,"agentTaskLimit":"4"}`,
		`{"turnLimit":8}`,
		`{"agentTaskLimit":2}`,
		`{"turnLimit":8,"agentTaskLimit":2,"extra":1}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/turn-limits/update", body); res.Status != 400 {
			t.Errorf("turn-limits update %s status = %d, want 400", body, res.Status)
		}
	}
	if *changed != seedHook {
		t.Fatalf("hook fired on invalid updates: %d, want unchanged %d", *changed, seedHook)
	}
	got := readHostTurnLimits(t, router)
	if got.TurnLimit == nil || got.TurnLimit.Value != 8 || got.AgentTaskLimit == nil || *got.AgentTaskLimit != 2 {
		t.Fatalf("turn-limits after invalids = %+v, want unchanged 8/2", got)
	}
}

func TestHostAdminAgentLimitValidation(t *testing.T) {
	router, _, _, _, _ := hostAdminFullFixture(t)
	invalids := []string{
		`{"limit":0}`,
		`{"limit":501}`,
		`{"limit":-1}`,
		`{"limit":2.5}`,
		`{"limit":"10"}`,
		`{"limit":true}`,
		`{}`,
		`{"limit":10,"extra":1}`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-limit/update", body); res.Status != 400 {
			t.Errorf("agent-limit update %s status = %d, want 400", body, res.Status)
		}
	}
	for _, body := range []string{`{"limit":1}`, `{"limit":500}`} {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/agent-limit/update", body); res.Status != 200 {
			t.Fatalf("agent-limit bound %s status = %d, want 200", body, res.Status)
		}
	}
	if got := readHostAgentLimit(t, router); got.Limit == nil || *got.Limit != 500 || got.AgentCount != 2 {
		t.Fatalf("agent-limit after bounds = %+v, want {500 100 2}", got)
	}
}

func TestHostAdminPersistenceReopen(t *testing.T) {
	router, _, dir, _, _ := hostAdminFullFixture(t)
	for _, tc := range []struct{ path, body string }{
		{"/v1/admin/host/timezone/update", `{"timezone":"Europe/London"}`},
		{"/v1/admin/host/turn-limits/update", `{"turnLimit":16,"agentTaskLimit":4}`},
		{"/v1/admin/host/agent-limit/update", `{"limit":7}`},
	} {
		if res := dispatchJSON(t, router, "POST", tc.path, tc.body); res.Status != 200 {
			t.Fatalf("update %s status = %d, want 200", tc.path, res.Status)
		}
	}
	for _, name := range []string{hostTimezonePreferenceFile, hostTurnLimitsPreferenceFile, hostAgentLimitPreferenceFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("preference file %s missing after updates: %v", name, err)
		}
	}

	// A fresh router over the same userData reads the saved values.
	store2 := newFakeStore()
	store2.addAgent("a1", `{"id":"a1"}`)
	store2.addAgent("a2", `{"id":"a2"}`)
	router2 := NewRouter(store2, "test")
	router2.WithHostAdmin(HostAdminDeps{Dir: dir, Store: store2, SystemTimezone: func() string { return "UTC" }})
	if got := readHostTimezone(t, router2); got.Timezone == nil || *got.Timezone != "Europe/London" {
		t.Fatalf("timezone after reopen = %+v, want Europe/London", got)
	}
	if got := readHostTurnLimits(t, router2); got.TurnLimit == nil || got.TurnLimit.Value != 16 ||
		got.AgentTaskLimit == nil || *got.AgentTaskLimit != 4 {
		t.Fatalf("turn-limits after reopen = %+v, want 16/4", got)
	}
	if got := readHostAgentLimit(t, router2); got.Limit == nil || *got.Limit != 7 {
		t.Fatalf("agent-limit after reopen = %+v, want 7", got)
	}

	// A corrupt preference file reads as the default (null), 200.
	if err := os.WriteFile(filepath.Join(dir, hostTimezonePreferenceFile), []byte("{nope"), 0o644); err != nil {
		t.Fatalf("corrupt timezone file: %v", err)
	}
	if got := readHostTimezone(t, router2); got.Timezone != nil {
		t.Fatalf("timezone after corrupt file = %+v, want null", got)
	}
}

func TestHostAdminAdminGate(t *testing.T) {
	router, _, _, _, identity := hostAdminFullFixture(t)
	ctx := context.Background()
	member := memberPeer("member")
	admin := memberPeer("admin")
	routes := []struct{ path, body string }{
		{"/v1/admin/host/identity", `{"serverName":"Valid Name"}`},
		{"/v1/admin/host/timezone", `{}`},
		{"/v1/admin/host/timezone/update", `{"timezone":"UTC"}`},
		{"/v1/admin/host/turn-limits", `{}`},
		{"/v1/admin/host/turn-limits/update", `{"turnLimit":null,"agentTaskLimit":null}`},
		{"/v1/admin/host/agent-limit", `{}`},
		{"/v1/admin/host/agent-limit/update", `{"limit":null}`},
	}
	for _, route := range routes {
		res := router.DispatchPeer(ctx, "POST", route.path, member, json.RawMessage(route.body))
		if res.Status != 403 {
			t.Errorf("member %s status = %d, want 403 (%v)", route.path, res.Status, res.Body)
		}
	}
	if len(identity.calls) != 0 {
		t.Fatalf("identity updater called by member peer: %d calls, want 0", len(identity.calls))
	}
	for _, route := range routes {
		res := router.DispatchPeer(ctx, "POST", route.path, admin, json.RawMessage(route.body))
		if res.Status != 200 {
			t.Errorf("admin %s status = %d, want 200 (%v)", route.path, res.Status, res.Body)
		}
	}
	if len(identity.calls) != 1 {
		t.Fatalf("identity updater calls after admin identity = %d, want 1", len(identity.calls))
	}
}

func logoBody(t *testing.T, mimeType string, data []byte) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"logo": map[string]any{"mimeType": mimeType, "data": base64.StdEncoding.EncodeToString(data)},
	})
	if err != nil {
		t.Fatalf("marshal logo body: %v", err)
	}
	return string(raw)
}

func TestHostAdminIdentityValidationAndUpdater(t *testing.T) {
	router, _, _, _, identity := hostAdminFullFixture(t)
	png := append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, []byte("payload")...)
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}

	// Name only: the updater receives the trimmed name.
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", `{"serverName":"  Meu Servidor  "}`)
	if res.Status != 200 {
		t.Fatalf("identity name-only status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(identity.calls) != 1 || identity.calls[0].ServerName == nil || *identity.calls[0].ServerName != "Meu Servidor" || identity.calls[0].Logo != nil {
		t.Fatalf("name-only update = %+v, want trimmed name, no logo", identity.calls)
	}

	// Logo only (valid PNG signature), then clear, then both.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", logoBody(t, "image/png", png)); res.Status != 200 {
		t.Fatalf("identity logo status = %d, want 200 (%v)", res.Status, res.Body)
	}
	call := identity.calls[1]
	if call.ServerName != nil || call.Logo == nil || call.Logo.Clear || call.Logo.MimeType != "image/png" || string(call.Logo.Data) != string(png) {
		t.Fatalf("logo update = %+v, want png bytes, no name", call)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", `{"logo":null}`); res.Status != 200 {
		t.Fatalf("identity logo-clear status = %d, want 200", res.Status)
	}
	if call := identity.calls[2]; call.Logo == nil || !call.Logo.Clear {
		t.Fatalf("logo-clear update = %+v, want Clear", call)
	}
	both, _ := json.Marshal(map[string]any{
		"serverName": "Outro Servidor",
		"logo":       map[string]any{"mimeType": "image/jpeg", "data": base64.StdEncoding.EncodeToString(jpeg)},
	})
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", string(both)); res.Status != 200 {
		t.Fatalf("identity both status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(identity.calls) != 4 {
		t.Fatalf("identity calls = %d, want 4", len(identity.calls))
	}

	// Invalid bodies: 400 each, updater never called again.
	oversizeData, _ := json.Marshal(map[string]any{
		"logo": map[string]any{"mimeType": "image/png", "data": strings.Repeat("A", HostIdentityLogoBase64MaxUTF16+1)},
	})
	longName, _ := json.Marshal(map[string]string{"serverName": strings.Repeat("a", 33)})
	astralName, _ := json.Marshal(map[string]string{"serverName": strings.Repeat("😀", 17)}) // 34 UTF-16 units
	invalids := []string{
		`{}`,
		`{"serverName":"abc"}`,
		`{"serverName":"     "}`,
		`{"serverName":null}`,
		`{"serverName":42}`,
		string(longName),
		string(astralName),
		`{"serverName":"Valid Name","extra":1}`,
		logoBody(t, "image/gif", png),
		logoBody(t, "image/png", jpeg), // signature mismatch
		`{"logo":{"mimeType":"image/png","data":"!!!"}}`,
		`{"logo":{"mimeType":"image/png","data":""}}`,
		`{"logo":{"mimeType":"image/png"}}`,
		`{"logo":{"data":"AAAA"}}`,
		`{"logo":{"mimeType":"image/png","data":"AAAA","extra":1}}`,
		string(oversizeData),
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", body); res.Status != 400 {
			t.Errorf("identity update %s status = %d, want 400", body, res.Status)
		}
	}
	if len(identity.calls) != 4 {
		t.Fatalf("identity calls after invalids = %d, want unchanged 4", len(identity.calls))
	}

	// An updater error (Bun validateServerName / not-configured) is
	// a 409 with the updater's message.
	identity.err = errors.New("slug too short")
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", `{"serverName":"Valid Name"}`); res.Status != 409 {
		t.Fatalf("identity updater-error status = %d, want 409 (%v)", res.Status, res.Body)
	}
}

func TestHostAdminIdentityNilUpdaterIsHonest400(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithHostAdmin(HostAdminDeps{Dir: t.TempDir()})
	if hostCapabilityAnnounced(router, HostAdminCapability) {
		t.Fatal("host-admin-v1 announced without an identity updater")
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/host/identity", `{"serverName":"Valid Name"}`)
	if res.Status != 400 {
		t.Fatalf("nil-updater identity status = %d, want honest 400 (%v)", res.Status, res.Body)
	}
}

func TestHostAdminAnnouncePolicy(t *testing.T) {
	// No Dir: the attach is a no-op (routes absent, 404).
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithHostAdmin(HostAdminDeps{}); announced != nil {
		t.Fatalf("announced without Dir = %v, want nil", announced)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/host/timezone", `{}`); res.Status != 404 {
		t.Fatalf("timezone without Dir status = %d, want 404", res.Status)
	}

	// Dir only (no identity updater, no changed hook): the three
	// preference capabilities announce; identity and events do not.
	router = NewRouter(newFakeStore(), "test")
	announced := router.WithHostAdmin(HostAdminDeps{Dir: t.TempDir()})
	want := map[string]bool{
		HostTimezoneCapability:   true,
		HostTurnLimitsCapability: true,
		HostAgentLimitCapability: true,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want exactly the 3 preference capabilities", announced)
	}
	for _, name := range announced {
		if !want[name] {
			t.Fatalf("unexpected announced capability %s in %v", name, announced)
		}
	}
	for _, name := range []string{HostAdminCapability, HostTurnLimitsEventsCapability} {
		if hostCapabilityAnnounced(router, name) {
			t.Fatalf("%s announced without its producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with partial wiring: %v", err)
	}
}
