// Providers PARTIAL gate tests (lane providers_partial): the audit
// table is complete and copy-safe, the gate announces NOTHING today
// (no row has a real producer), opens only for a flipped row whose
// routes are all served, and is idempotent / order-independent.
// Hermetic: fake store, no network, no real userData.
package teamapi

import (
	"slices"
	"testing"
)

// providersPartialWantCaps pins the 26 audited capability strings as
// literals (22 provider modules — provider-account-keys-v1 carries
// two strings — plus the 3 MCP modules), independent of the
// production constants, so a constant typo fails here.
var providersPartialWantCaps = []string{
	"providers-v1",
	"custom-provider-edit-v1",
	"custom-provider-harness-v1",
	"custom-provider-harness-choice-v1",
	"provider-accounts-v1",
	"provider-account-models-v1",
	"provider-account-pool-v1",
	"provider-account-pool-strategy-v1",
	"provider-account-code-v1",
	"provider-account-keys-v1",
	"provider-account-api-keys-v1",
	"provider-account-relay-v1",
	"provider-host-sign-in-v1",
	"provider-sign-out-v1",
	"provider-usage-reset-v1",
	"provider-use-v1",
	"provider-default-v1",
	"provider-environment-v1",
	"provider-detection-v1",
	"claude-compact-window-v1",
	"claude-user-setup-v1",
	"sign-in-relay-v1",
	"sign-in-relay-deep-link-v1",
	"mcp-access-v1",
	"mcp-sign-in-v1",
	"mcp-sign-in-app-v1",
}

func providersPartialDef(t *testing.T, router *Router, name string) CapabilityDef {
	t.Helper()
	router.mu.RLock()
	defer router.mu.RUnlock()
	for _, def := range router.defs {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("capability def %q missing", name)
	return CapabilityDef{}
}

func providersPartialRouteCount(t *testing.T, router *Router) int {
	t.Helper()
	router.mu.RLock()
	defer router.mu.RUnlock()
	return len(router.routes)
}

func TestProvidersPartialAuditCompleteness(t *testing.T) {
	rows := ProvidersPartialAudit()
	if len(rows) != len(providersPartialWantCaps) {
		t.Fatalf("audit rows = %d, want %d", len(rows), len(providersPartialWantCaps))
	}
	seen := map[string]bool{}
	totalRefs := 0
	for i, row := range rows {
		if i >= len(providersPartialWantCaps) || row.Capability != providersPartialWantCaps[i] {
			t.Errorf("row %d capability = %q, want %q (inventory order)", i, row.Capability, providersPartialWantCaps[i])
		}
		if seen[row.Capability] {
			t.Errorf("duplicate audit row for %q", row.Capability)
		}
		seen[row.Capability] = true
		if row.Announce {
			t.Errorf("%s Announce = true, want false (no real producer today)", row.Capability)
		}
		if row.Family == "" || row.Handler == "" || row.Producer == "" || row.Test == "" || row.Reason == "" {
			t.Errorf("%s has an empty audit field: %+v", row.Capability, row)
		}
		if len(row.Routes) == 0 {
			t.Errorf("%s has no routes in the audit table", row.Capability)
		}
		for _, ref := range row.Routes {
			if ref.Method != "POST" || ref.Path == "" {
				t.Errorf("%s route ref = %+v, want POST with a path", row.Capability, ref)
			}
		}
		totalRefs += len(row.Routes)
	}
	// 71 provider refs (the api-keys marker repeats the shared
	// connect ref) + 10 MCP refs.
	if totalRefs != 81 {
		t.Errorf("total audit route refs = %d, want 81", totalRefs)
	}
	// MCP rows are never this lane's to announce.
	for _, name := range []string{MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability} {
		for _, row := range rows {
			if row.Capability == name && row.Reason != providersPartialMCPReason {
				t.Errorf("%s reason = %q, want the MCP tail-ownership reason", name, row.Reason)
			}
		}
	}
}

func TestProvidersPartialAuditDefensiveCopy(t *testing.T) {
	rows := ProvidersPartialAudit()
	rows[0].Capability = "tampered-v1"
	rows[0].Routes[0].Path = "/tampered"
	rows[0].Announce = true

	fresh := ProvidersPartialAudit()
	if fresh[0].Capability != ProvidersAdminCapability {
		t.Errorf("audit capability leaked mutation: %q", fresh[0].Capability)
	}
	if fresh[0].Routes[0].Path != "/v1/admin/providers/code-login/start" {
		t.Errorf("audit route leaked mutation: %q", fresh[0].Routes[0].Path)
	}
	if fresh[0].Announce {
		t.Error("audit Announce leaked mutation")
	}
	// The gate table itself must be untouched: a fresh router still
	// announces nothing.
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithProvidersPartialCapabilities(); len(announced) != 0 {
		t.Errorf("gate announced %v after audit mutation, want none", announced)
	}
}

func TestProvidersPartialGateClosedOnFullWiring(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithProvidersGated(ProvidersGatedDeps{})
	router.WithProvidersTailCapabilities()
	router.WithMCPAdmin(MCPAdminDeps{})
	router.WithMCPTailCapabilities(MCPTailDeps{})

	announced := router.WithProvidersPartialCapabilities()
	if len(announced) != 0 {
		t.Fatalf("WithProvidersPartialCapabilities announced %v, want none (no real producer for any row)", announced)
	}
	for _, name := range providersPartialWantCaps {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced on Capabilities(), want declared-but-gated", name)
		}
		def := providersPartialDef(t, router, name)
		if def.Announced {
			t.Errorf("%s def Announced = true, want false", name)
		}
		// The def must carry the audit's route refs (merged by the
		// gated attache or by this one, whichever ran first).
		var wantRoutes []RouteRef
		for _, row := range providersPartialRows {
			if row.Capability == name {
				wantRoutes = row.Routes
			}
		}
		for _, ref := range wantRoutes {
			if !slices.Contains(def.Routes, ref) {
				t.Errorf("%s def missing route ref %+v", name, ref)
			}
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestProvidersPartialGateOpensOnlyWithServedRoutes(t *testing.T) {
	// Flip one row announceable for this test only (the production
	// ruling stays Announce=false; the producer lane flips it in the
	// same change that replaces the gated handlers).
	idx := -1
	for i := range providersPartialRows {
		if providersPartialRows[i].Capability == ProviderSignOutCapability {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("provider-sign-out-v1 row missing from the audit table")
	}
	providersPartialRows[idx].Announce = true
	t.Cleanup(func() { providersPartialRows[idx].Announce = false })

	// With routes served (gated attach ran): the gate opens once.
	served := NewRouter(newFakeStore(), "test")
	served.WithProvidersGated(ProvidersGatedDeps{})
	announced := served.WithProvidersPartialCapabilities()
	if !slices.Equal(announced, []string{ProviderSignOutCapability}) {
		t.Fatalf("announced = %v, want [%s]", announced, ProviderSignOutCapability)
	}
	if !hostCapabilityAnnounced(served, ProviderSignOutCapability) {
		t.Error("provider-sign-out-v1 not in Capabilities() after the gate opened")
	}
	// Second call newly announces nothing (idempotent flip).
	if again := served.WithProvidersPartialCapabilities(); len(again) != 0 {
		t.Errorf("second call announced %v, want none", again)
	}
	if err := served.Validate(); err != nil {
		t.Errorf("Validate with flipped+served row: %v", err)
	}

	// Without routes served (gated attach never ran): the gate
	// refuses, leaving the def declared-but-unannounced.
	unserved := NewRouter(newFakeStore(), "test")
	if announced := unserved.WithProvidersPartialCapabilities(); len(announced) != 0 {
		t.Errorf("announced %v without served routes, want none", announced)
	}
	if def := providersPartialDef(t, unserved, ProviderSignOutCapability); def.Announced {
		t.Error("provider-sign-out-v1 announced without served routes")
	}
	if err := unserved.Validate(); err != nil {
		t.Errorf("Validate with flipped+unserved row: %v", err)
	}
}

func TestProvidersPartialIdempotentAndOrderIndependent(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")

	// Partial attach first (before the gated attaches own routes):
	// defs ensured, nothing announced, no routes registered.
	routesBefore := providersPartialRouteCount(t, router)
	if announced := router.WithProvidersPartialCapabilities(); len(announced) != 0 {
		t.Fatalf("first pre-wiring call announced %v, want none", announced)
	}
	if announced := router.WithProvidersPartialCapabilities(); len(announced) != 0 {
		t.Fatalf("second pre-wiring call announced %v, want none", announced)
	}
	if got := providersPartialRouteCount(t, router); got != routesBefore {
		t.Errorf("partial attach registered routes: %d -> %d, want unchanged", routesBefore, got)
	}

	router.WithProvidersGated(ProvidersGatedDeps{})
	router.WithMCPAdmin(MCPAdminDeps{})

	// After wiring: still nothing announced, defs gain no duplicate
	// refs, and the route table is untouched by this attach.
	routesBefore = providersPartialRouteCount(t, router)
	if announced := router.WithProvidersPartialCapabilities(); len(announced) != 0 {
		t.Fatalf("post-wiring call announced %v, want none", announced)
	}
	if got := providersPartialRouteCount(t, router); got != routesBefore {
		t.Errorf("partial attach changed the route table: %d -> %d", routesBefore, got)
	}
	for _, name := range providersPartialWantCaps {
		def := providersPartialDef(t, router, name)
		if def.Announced {
			t.Errorf("%s announced, want gated", name)
		}
		seen := map[RouteRef]bool{}
		for _, ref := range def.Routes {
			if seen[ref] {
				t.Errorf("%s def has duplicate route ref %+v", name, ref)
			}
			seen[ref] = true
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestProvidersPartialRoutesStayGated(t *testing.T) {
	// The gate attach must not change handler behavior: with empty
	// producer deps every audited family still answers its named
	// Bun 400 (spot-checked per family, full tables live in
	// providers_gated_test.go / mcp_admin_test.go).
	router := NewRouter(newFakeStore(), "test")
	router.WithProvidersGated(ProvidersGatedDeps{})
	router.WithMCPAdmin(MCPAdminDeps{})
	router.WithMCPTailCapabilities(MCPTailDeps{})
	router.WithProvidersPartialCapabilities()

	cases := []gatedRouteCase{
		{"/v1/admin/providers/sign-out", wantProvidersUnsupportedText},
		{"/v1/admin/providers/accounts/key/connect", wantProvidersUnsupportedText},
		{"/v1/admin/host/default-provider", wantProviderDefaultUnsupportedText},
		{"/v1/admin/provider-detection/settings", wantProviderDetectionUnsupportedText},
		{"/v1/admin/sign-in-relay/mcp/start", wantSignInRelayUnsupportedText},
		{"/v1/admin/sign-in-relay/provider-account/start", wantSignInRelayUnsupportedText},
		{"/v1/mcp-access", wantMCPUnsupportedText},
		{"/v1/admin/mcp-servers/sign-in-app/save", wantMCPUnsupportedText},
		{"/v1/admin/mcp-servers/sign-in/start", wantMCPUnsupportedText},
	}
	for _, tc := range cases {
		res := dispatchJSON(t, router, "POST", tc.path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want 400 gated (%v)", tc.path, res.Status, res.Body)
			continue
		}
		if _, message := gatedError(t, res); message != tc.message {
			t.Errorf("%s message = %q, want %q", tc.path, message, tc.message)
		}
	}
}
