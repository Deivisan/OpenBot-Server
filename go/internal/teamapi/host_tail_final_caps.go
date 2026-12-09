// Host tail decision + gated attach (lane host_tail_final; fork pin
// 5221b9a222). Resolves the three surfaces the parity dump still
// lists MISSING: hosted-site-event-markers, near-payment-v1 and
// remote-desktop. This file is the scope decision record for the
// tail; it announces NOTHING.
//
// Decision table (producer = what writes the real values on the Bun
// host; "headless" = packages/server-headless, the shipped host
// this Go host mirrors):
//
//   - hosted-site-event-markers — IN SCOPE, gated/def-only.
//     Marker only (conversation itemType
//     `hosted-site-event:<publish|replace|delete>:<status>:<opId>`
//   - JSON details; contracts ipc-conversation-events.ts:29,127).
//     Bun producer: the desktop HostedSiteCoordinator appending
//     system messages (hosted-site-coordinator.ts:379,459). The
//     headless host passes no hostedSites option
//     (server-headless/main.ts:1088; switch gate
//     team-api-server.ts:3690 for hosted-sites-v1), so no publish
//     flow exists there either. Go: pure builders/parser/gate
//     already in routines_markers.go; no coordinator/publish
//     producer, and the daemon does not even wire
//     WithHostedSitesCapabilities yet (hosted_sites_caps.go).
//     Declared, NEVER announced here. Activation: hosted-sites
//     producer lands AND the conversation projection gates the
//     marker via RoutinesMarkersMarkerSupported — then announce.
//   - near-payment-v1 — IN SCOPE, gated/def-only.
//     Projection only, no own routes/events: withNearPayments
//     copies a validated ConversationNearPayment onto encoded
//     nodes with the same message id (near-payment-v1.ts:46-59;
//     applied team-api-server.ts and team-webrtc-host-peer.ts
//     only for claiming peers). Bun producer: the desktop
//     near-wallet service stamping payments into messages
//     (near-wallet-service.ts); headless passes no nearWallet
//     (switch gate team-api-server.ts:3659), so nothing stamps
//     nearPayment headless. Go: pure projection already in
//     routines_markers.go (RoutinesMarkersWithNearPayments); no
//     wallet, no stamp source. Declared, NEVER announced here.
//     Activation: a real wallet service stamps payments AND the
//     encoders apply the projection for claiming peers.
//   - remote-desktop — OUT OF SCOPE (ELECTRON-ONLY, excluded).
//     v1 marker (v1.ts:16; registry current.ts:664) for the
//     desktop upgrade/screen surface (TEAM_API_ROUTES
//     .remoteDesktopUpgrade /v1/remote-desktop and remoteScreen
//     routes, team-api-routes.ts:20,72-81). Producer is the
//     vendored Sunshine/Moonlight gateway of the desktop app
//     (remote-screen-gateway.ts; route-remote-screen.ts). The
//     headless host never passes a remoteScreen option, so Bun
//     headless answers its routes 503 host_unavailable and the
//     inventory excludes the baseline surface from the Go
//     denominator (go-parity-inventory.md §7/§9: "ELECTRON-ONLY").
//     The sibling capability remote-desktop-setup is explicitly
//     switch-gated on remoteScreen checkSetup+test
//     (team-api-server.ts:3610-3611) — also never proposed by Bun
//     headless. This lane registers the six HTTP remote-screen
//     routes as honest gated 503s (exact Bun texts/order below),
//     declares both caps, and announces NEITHER. The
//     /v1/remote-desktop WebSocket upgrade itself stays outside
//     the Router (it is a bridge/gateway concern, not HTTP):
//     declaring it here only records the pin ref, no handler.
//
// Gated-handler parity with Bun-without-remoteScreen
// (route-remote-screen.ts:46-116): the 503 gate runs BEFORE any
// body parse (setup/test check the producer first, then read the
// body), so even a malformed body answers the named 503. The one
// earlier gate is protocol<4 on setup/test → 426
// protocol_mismatch "Update the client to use remote desktop
// setup." (route-remote-screen.ts:39-45); mirrored here for peers
// carrying a nonzero protocol (the local socket carries 0 and
// answers 503, like every other route in this package). Bun's
// requireControlRole only fires when a remoteControlAccess
// policy is configured; this host configures none (the headless
// host passes none either), so no role gate applies.
//
// Capability constants are reused, not redeclared:
// HostedSiteEventMarkersCapability / RemoteDesktopCapability /
// RemoteDesktopSetupCapability (baseline_caps_ext.go) and
// RoutinesMarkersNearPaymentCapability (routines_markers.go).
// The daemon already ensures these defs via WithBaselineCapsExt
// and WithRoutineMarkerCapabilities (daemon.go); this attach
// merges idempotently (ensureCapabilityDefLocked) so wiring
// order does not matter, and adds only the gated routes.
package teamapi

import (
	"context"
	"net/http"
)

// HostTailFinal scopes (the decision vocabulary for the tail).
const (
	// HostTailFinalScopeGatedDefOnly: server-mode surface declared
	// in the manifest with pure seams, never announced until its
	// producer lands.
	HostTailFinalScopeGatedDefOnly = "gated-def-only"
	// HostTailFinalScopeExcludedElectronOnly: desktop-facility
	// surface excluded from the server-mode denominator
	// (inventory §7); HTTP routes answer honest gated refusals.
	HostTailFinalScopeExcludedElectronOnly = "excluded-electron-only"
)

// HostTailFinalDecision is one row of the tail decision table: the
// capability, its scope, the Bun producer it waits on, and the
// condition that activates it.
type HostTailFinalDecision struct {
	Capability string
	Scope      string
	Producer   string
	Activation string
}

// HostTailFinalDecisions returns the tail decision rows in pin
// order (the three brief surfaces, then the remote-desktop-setup
// sibling that shares the remoteScreen producer).
func HostTailFinalDecisions() []HostTailFinalDecision {
	return []HostTailFinalDecision{
		{
			Capability: HostedSiteEventMarkersCapability,
			Scope:      HostTailFinalScopeGatedDefOnly,
			Producer:   "desktop HostedSiteCoordinator appending hosted-site-event markers; headless passes no hostedSites option",
			Activation: "hosted-sites producer wired and conversation projection gates markers peer-side",
		},
		{
			Capability: RoutinesMarkersNearPaymentCapability,
			Scope:      HostTailFinalScopeGatedDefOnly,
			Producer:   "desktop near-wallet service stamping nearPayment into messages; headless passes no nearWallet option",
			Activation: "wallet service stamps payments and encoders apply the projection for claiming peers",
		},
		{
			Capability: RemoteDesktopCapability,
			Scope:      HostTailFinalScopeExcludedElectronOnly,
			Producer:   "desktop Sunshine/Moonlight remote-screen gateway; headless passes no remoteScreen option",
			Activation: "never on this host: vendored desktop facility, excluded from the denominator",
		},
		{
			Capability: RemoteDesktopSetupCapability,
			Scope:      HostTailFinalScopeExcludedElectronOnly,
			Producer:   "same remoteScreen gateway (checkSetup/test); switch-gated and never proposed by Bun headless",
			Activation: "never on this host: rides the excluded remoteScreen producer",
		},
	}
}

// Remote-screen HTTP route paths (TEAM_API_ROUTES.remoteScreen,
// team-api-routes.ts:72-81). The viewer-session and upgrade paths
// are gateway/bridge surfaces, not Router routes, and are not
// registered here.
const (
	HostTailFinalRemoteScreenSetupRoute        = "/v1/remote-screen/setup"
	HostTailFinalRemoteScreenTestRoute         = "/v1/remote-screen/test"
	HostTailFinalRemoteScreenCapabilitiesRoute = "/v1/remote-screen/capabilities"
	HostTailFinalRemoteScreenSessionsRoute     = "/v1/remote-screen/sessions"
	HostTailFinalRemoteScreenDisplayRoute      = "/v1/remote-screen/display"
	HostTailFinalRemoteScreenSessionRoute      = "/v1/remote-screen/sessions/{sessionId}"
)

// Bun refusal texts (packages/i18n/src/messages/en/error/remote.ts),
// answered by route-remote-screen.ts when no remoteScreen
// producer is configured: setup/test have their own texts, every
// other remote-screen route the control text.
const (
	hostTailFinalSetupUnavailableMessage        = "Remote desktop setup is unavailable."
	hostTailFinalTestUnavailableMessage         = "Remote desktop testing is unavailable."
	hostTailFinalControlUnavailableMessage      = "Remote control is unavailable."
	hostTailFinalClientUpdateMessage            = "Update the client to use remote desktop setup."
	hostTailFinalRemoteDesktopUpgradeRefPattern = "/v1/remote-desktop"
)

// hostTailFinalUnavailable answers the Bun 503 host_unavailable
// gate (RemoteScreenError(503, "host_unavailable", ...)).
func hostTailFinalUnavailable(message string) *Error {
	return &Error{Code: "host_unavailable", Message: message, Status: http.StatusServiceUnavailable}
}

// hostTailFinalRemoteScreenGate is the gated handler for the
// non-setup routes: Bun answers 503 before any body parse when
// no remoteScreen is configured, so the handler never reads the
// body.
func hostTailFinalRemoteScreenGate(message string) Handler {
	return func(_ context.Context, _ Request) (Result, error) {
		return Result{}, hostTailFinalUnavailable(message)
	}
}

// hostTailFinalSetupTestGate mirrors the setup/test order in
// route-remote-screen.ts: protocol<4 (426) precedes the producer
// gate (503), and both precede any body validation.
func hostTailFinalSetupTestGate(message string) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if req.Peer.Protocol != 0 && req.Peer.Protocol < 4 {
			return Result{}, &Error{Code: "protocol_mismatch", Message: hostTailFinalClientUpdateMessage, Status: http.StatusUpgradeRequired}
		}
		return Result{}, hostTailFinalUnavailable(message)
	}
}

// hostTailFinalRemoteDesktopRefs is the manifest ref set of the
// excluded remote-desktop surface: the pin upgrade ref (no HTTP
// handler — a gateway/bridge concern) plus the gated HTTP routes
// this attach registers.
var hostTailFinalRemoteDesktopRefs = []RouteRef{
	{Method: "GET", Path: hostTailFinalRemoteDesktopUpgradeRefPattern},
	{Method: "GET", Path: HostTailFinalRemoteScreenCapabilitiesRoute},
	{Method: "POST", Path: HostTailFinalRemoteScreenSessionsRoute},
	{Method: "PUT", Path: HostTailFinalRemoteScreenDisplayRoute},
	{Method: "DELETE", Path: HostTailFinalRemoteScreenSessionRoute},
}

// WithHostTailFinalCapabilities ensures the manifest entries of
// the tail surfaces and registers the gated remote-screen HTTP
// routes. It announces NONE of them — see the file header for
// the per-surface activation conditions. Registration is
// idempotent (a re-attach replaces the gated handlers instead of
// duplicating table entries, the WithBaselineCapsExt precedent),
// so the coordinator may call it alongside the baseline and
// routine-marker attaches in any order. It returns the announced
// names (always empty today), for the daemon to log.
func (r *Router) WithHostTailFinalCapabilities() []string {
	setupRoutes := []Route{
		{Method: "POST", Pattern: HostTailFinalRemoteScreenSetupRoute, Capability: RemoteDesktopSetupCapability, Handler: hostTailFinalSetupTestGate(hostTailFinalSetupUnavailableMessage)},
		{Method: "POST", Pattern: HostTailFinalRemoteScreenTestRoute, Capability: RemoteDesktopSetupCapability, Handler: hostTailFinalSetupTestGate(hostTailFinalTestUnavailableMessage)},
	}
	remoteRoutes := []Route{
		{Method: "GET", Pattern: HostTailFinalRemoteScreenCapabilitiesRoute, Capability: RemoteDesktopCapability, Handler: hostTailFinalRemoteScreenGate(hostTailFinalControlUnavailableMessage)},
		{Method: "POST", Pattern: HostTailFinalRemoteScreenSessionsRoute, Capability: RemoteDesktopCapability, Handler: hostTailFinalRemoteScreenGate(hostTailFinalControlUnavailableMessage)},
		{Method: "PUT", Pattern: HostTailFinalRemoteScreenDisplayRoute, Capability: RemoteDesktopCapability, Handler: hostTailFinalRemoteScreenGate(hostTailFinalControlUnavailableMessage)},
		{Method: "DELETE", Pattern: HostTailFinalRemoteScreenSessionRoute, Capability: RemoteDesktopCapability, Handler: hostTailFinalRemoteScreenGate(hostTailFinalControlUnavailableMessage)},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range append(append([]Route{}, setupRoutes...), remoteRoutes...) {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}
	r.ensureCapabilityDefLocked(RemoteDesktopSetupCapability, routeRefsOf(setupRoutes))
	r.ensureCapabilityDefLocked(RemoteDesktopCapability, hostTailFinalRemoteDesktopRefs)
	// Gated/def-only markers: declared, never announced (pure
	// builders/parser/projection already live in
	// routines_markers.go; producers do not exist here).
	r.ensureCapabilityDefLocked(HostedSiteEventMarkersCapability, nil)
	r.ensureCapabilityDefLocked(RoutinesMarkersNearPaymentCapability, nil)
	return []string{}
}
