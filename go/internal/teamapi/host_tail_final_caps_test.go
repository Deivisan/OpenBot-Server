package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Hermetic tests for the host_tail_final lane: the decision rows,
// declared-never-announced defs merging idempotently with the
// baseline/routine-marker attaches, and the gated remote-screen
// 503s mirroring Bun-without-remoteScreen (gate before body
// parse, 426 for protocol<4 on setup/test). No network, no store
// writes.

func hostTailFinalErr(t *testing.T, res Result) (code, message string) {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("status %d body %v is not an error envelope", res.Status, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("status %d body %v has no error object", res.Status, res.Body)
	}
	code, _ = errObj["code"].(string)
	message, _ = errObj["message"].(string)
	return code, message
}

func hostTailFinalDef(t *testing.T, router *Router, name string) CapabilityDef {
	t.Helper()
	var found *CapabilityDef
	for i := range router.defs {
		if router.defs[i].Name == name {
			if found != nil {
				t.Fatalf("def %q declared more than once", name)
			}
			found = &router.defs[i]
		}
	}
	if found == nil {
		t.Fatalf("def %q missing from manifest", name)
	}
	return *found
}

func hostTailFinalRouteCount(router *Router) int {
	n := 0
	for _, route := range router.routes {
		if strings.HasPrefix(route.Pattern, "/v1/remote-screen/") {
			n++
		}
	}
	return n
}

func TestHostTailFinalDecisions(t *testing.T) {
	t.Parallel()
	rows := HostTailFinalDecisions()
	want := []struct{ capability, scope string }{
		{HostedSiteEventMarkersCapability, HostTailFinalScopeGatedDefOnly},
		{RoutinesMarkersNearPaymentCapability, HostTailFinalScopeGatedDefOnly},
		{RemoteDesktopCapability, HostTailFinalScopeExcludedElectronOnly},
		{RemoteDesktopSetupCapability, HostTailFinalScopeExcludedElectronOnly},
	}
	if len(rows) != len(want) {
		t.Fatalf("decisions = %d rows, want %d (%+v)", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i].Capability != w.capability || rows[i].Scope != w.scope {
			t.Errorf("row %d = %q/%q, want %q/%q", i, rows[i].Capability, rows[i].Scope, w.capability, w.scope)
		}
		if rows[i].Producer == "" || rows[i].Activation == "" {
			t.Errorf("row %d (%q) has empty producer/activation", i, rows[i].Capability)
		}
	}
}

func TestHostTailFinalAttachDeclaresNeverAnnounces(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostTailFinalCapabilities()
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none (no producer for any tail surface)", announced)
	}
	for _, name := range []string{
		HostedSiteEventMarkersCapability, RoutinesMarkersNearPaymentCapability,
		RemoteDesktopCapability, RemoteDesktopSetupCapability,
	} {
		if capabilityAnnounced(router, name) {
			t.Errorf("capability %q announced, want declared-only", name)
		}
		hostTailFinalDef(t, router, name)
	}
	if def := hostTailFinalDef(t, router, RemoteDesktopSetupCapability); len(def.Routes) != 2 {
		t.Fatalf("remote-desktop-setup routes = %v, want setup+test refs", def.Routes)
	}
	if def := hostTailFinalDef(t, router, RemoteDesktopCapability); len(def.Routes) != 5 {
		t.Fatalf("remote-desktop routes = %v, want upgrade ref + 4 gated HTTP refs", def.Routes)
	}
	if def := hostTailFinalDef(t, router, HostedSiteEventMarkersCapability); len(def.Routes) != 0 {
		t.Fatalf("hosted-site-event-markers routes = %v, want none (marker only)", def.Routes)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Idempotent re-attach: defs stay single, routes do not duplicate.
	router.WithHostTailFinalCapabilities()
	for _, name := range []string{
		HostedSiteEventMarkersCapability, RoutinesMarkersNearPaymentCapability,
		RemoteDesktopCapability, RemoteDesktopSetupCapability,
	} {
		hostTailFinalDef(t, router, name)
	}
	if n := hostTailFinalRouteCount(router); n != 6 {
		t.Fatalf("remote-screen routes after double attach = %d, want 6", n)
	}
}

func TestHostTailFinalRemoteScreenGated503(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	router.WithHostTailFinalCapabilities()

	for _, tc := range []struct {
		name, method, path, body, wantMessage string
	}{
		{"setup", "POST", HostTailFinalRemoteScreenSetupRoute, `{}`, hostTailFinalSetupUnavailableMessage},
		{"test", "POST", HostTailFinalRemoteScreenTestRoute, `{"sessionId":"s1","action":"start"}`, hostTailFinalTestUnavailableMessage},
		{"capabilities", "GET", HostTailFinalRemoteScreenCapabilitiesRoute, ``, hostTailFinalControlUnavailableMessage},
		{"sessions create", "POST", HostTailFinalRemoteScreenSessionsRoute, `{}`, hostTailFinalControlUnavailableMessage},
		{"display select", "PUT", HostTailFinalRemoteScreenDisplayRoute, `{"displayId":"d1"}`, hostTailFinalControlUnavailableMessage},
		{"session close", "DELETE", "/v1/remote-screen/sessions/sess-1", ``, hostTailFinalControlUnavailableMessage},
		// Bun checks the producer before parsing the body: a
		// malformed body still answers the named 503, not a 400.
		{"setup malformed body", "POST", HostTailFinalRemoteScreenSetupRoute, `{`, hostTailFinalSetupUnavailableMessage},
		{"test malformed body", "POST", HostTailFinalRemoteScreenTestRoute, `not-json`, hostTailFinalTestUnavailableMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var body json.RawMessage
			if tc.body != "" {
				body = json.RawMessage(tc.body)
			}
			res := router.Dispatch(context.Background(), tc.method, tc.path, body)
			if res.Status != 503 {
				t.Fatalf("status = %d, want gated 503 (%v)", res.Status, res.Body)
			}
			code, message := hostTailFinalErr(t, res)
			if code != "host_unavailable" || message != tc.wantMessage {
				t.Fatalf("error = %q/%q, want host_unavailable %q", code, message, tc.wantMessage)
			}
		})
	}
}

func TestHostTailFinalSetupProtocolGate(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	router.WithHostTailFinalCapabilities()

	// Bun route-remote-screen.ts:39-45: setup/test at protocol<4
	// answers 426 before the producer gate.
	oldPeer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 2, Role: RoleMember}
	for _, path := range []string{HostTailFinalRemoteScreenSetupRoute, HostTailFinalRemoteScreenTestRoute} {
		res := router.DispatchPeer(context.Background(), "POST", path, oldPeer, json.RawMessage(`{}`))
		if res.Status != 426 {
			t.Fatalf("%s at protocol 2 status = %d, want 426 (%v)", path, res.Status, res.Body)
		}
		code, message := hostTailFinalErr(t, res)
		if code != "protocol_mismatch" || message != hostTailFinalClientUpdateMessage {
			t.Fatalf("%s error = %q/%q, want protocol_mismatch client-update text", path, code, message)
		}
	}

	// Protocol >= 4 and the local socket (protocol 0) fall through
	// to the producer gate.
	currentPeer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 9, Role: RoleMember}
	if res := router.DispatchPeer(context.Background(), "POST", HostTailFinalRemoteScreenSetupRoute, currentPeer, json.RawMessage(`{}`)); res.Status != 503 {
		t.Fatalf("setup at protocol 9 status = %d, want 503 (%v)", res.Status, res.Body)
	}
}

func TestHostTailFinalDefsMergeWithBaselineAndMarkers(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	// The daemon's existing attaches (daemon.go:860-865) ensure
	// most of these defs first; the tail attach must merge, not
	// duplicate, in either order.
	router.WithBaselineCapsExt(newFakeStore())
	router.WithRoutineMarkerCapabilities()
	router.WithHostTailFinalCapabilities()

	for _, name := range []string{
		HostedSiteEventMarkersCapability, RoutinesMarkersNearPaymentCapability,
		RemoteDesktopCapability, RemoteDesktopSetupCapability,
	} {
		hostTailFinalDef(t, router, name)
		if capabilityAnnounced(router, name) {
			t.Errorf("capability %q announced after merged attaches, want never", name)
		}
	}
	if n := hostTailFinalRouteCount(router); n != 6 {
		t.Fatalf("remote-screen routes = %d, want 6 gated routes", n)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
