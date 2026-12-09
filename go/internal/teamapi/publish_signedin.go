// Signed-in publish gate (lane publish_signedin): one decision
// point for agent-publish-v1, agent-install-v1 and agent-update-v1
// over the account-backed marketplace wiring
// (marketplace_account_deps.go).
//
// Fork evidence at the pin (~/Projetos/openbot-0850):
// AgentTemplateService.publish/unpublish and the marketplace
// install/update go through CentralAuth requestAuthorized
// (src/main/agent-template-service.ts:196,379;
// src/main/agent-marketplace-service.ts) and the Bun host's
// requestAuthorized refuses before any request when there is no
// session token. The Go parity already shipped:
// internal/account's Client satisfies MarketplaceRemoteTokenSource
// (BearerToken/APIURL/State, marketplace_account_bearer.go in the
// account package, exchange = POST /v1/auth/access-token with the
// session-token fallback, account.fetchBearer parity), and
// MarketplaceRemoteDeps.RemoteFuncs binds the five remote funcs only
// with a signed-in account + store + publish source + constructible
// CentralAuth base URL.
//
// This lane adds no producer of its own and fabricates none: it
// names the attach-time gate decision (signed in? remote funcs
// bound? which capabilities announce?) so the coordinator can log
// one line at startup and tests can pin the matrix without
// reaching into the wiring internals. The daemon already calls
// NewMarketplaceAccountWiring at boot (daemon/admin.go) with the
// real *account.Client, which main only injects when
// State()=="signed_in" at Load (cmd/openbot-go-hostd/main.go) — so
// today the announcement is a boot-time decision: a sign-in that
// happens after boot announces only when the coordinator builds a
// fresh wiring with NewPublishSignedInWiring and Attach-es it
// again (there is no sign-in event producer on this host; until
// one exists, restart is the activation path). Independently of
// the announcement, the per-request gate stays closed whenever
// the account is signed out: MarketplaceRemoteClient.bearer
// rechecks State on every call and answers
// ErrMarketplaceRemoteSignedOut without sending a request.
package teamapi

// PublishSignedInCapabilities returns the three capability names
// this gate decides: agent-publish-v1 (extras Publisher + preview
// source), agent-install-v1 (extras Installer + open install Gate)
// and agent-update-v1 (AgentMarketplaceUpdater). The returned
// slice is a fresh copy on every call.
func PublishSignedInCapabilities() []string {
	return []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability}
}

// PublishSignedInGate reports whether account is a usable signed-in
// token source: non-nil (typed nils normalized away, like every
// other attach in this package) and State()=="signed_in" — the
// account client's loaded session-token + host-identity check. It
// is a purely local check: no network, no bearer exchange.
func PublishSignedInGate(account MarketplaceRemoteTokenSource) bool {
	if agentCreateAttachIsNil(account) {
		return false
	}
	return account.State() == "signed_in"
}

// PublishSignedInDecision is the attach-time ruling for the three
// marketplace capabilities. Capabilities is non-empty exactly when
// RemoteOK is true — the same moment Attach announces them.
type PublishSignedInDecision struct {
	// SignedIn is the local account gate (PublishSignedInGate).
	SignedIn bool
	// RemoteOK reports whether the five Remote* funcs bind:
	// signed-in account + constructible CentralAuth client +
	// creation store + publish AgentSource.
	RemoteOK bool
	// Reason is a short human-readable ruling for the startup log
	// (never carries token material).
	Reason string
	// Capabilities names what Attach will announce when RemoteOK
	// (PublishSignedInCapabilities); nil otherwise.
	Capabilities []string
}

// PublishSignedInReason values are stable substrings tests and log
// greps can rely on; they carry no credential material.
const (
	publishSignedInReasonOK         = "signed-in account with store, source and CentralAuth base URL"
	publishSignedInReasonNoAccount  = "no signed-in account"
	publishSignedInReasonIncomplete = "signed in but incomplete wiring (store/source/base URL)"
)

// NewPublishSignedInWiring resolves MarketplaceAccountDepsInput
// through NewMarketplaceAccountWiring and returns the wiring next
// to its PublishSignedInDecision. It performs no network I/O (the
// signed-in check is the account client's local State; the bearer
// exchange runs per request inside the marketplace client). The
// caller mounts the wiring exactly like NewMarketplaceAccountWiring
// (wiring.Attach(router, svc) once at startup after the extras
// routes); the decision is for the log line and for tests.
func NewPublishSignedInWiring(in MarketplaceAccountDepsInput) (MarketplaceAccountWiring, PublishSignedInDecision) {
	wiring := NewMarketplaceAccountWiring(in)
	decision := PublishSignedInDecision{
		SignedIn: PublishSignedInGate(in.Account),
		RemoteOK: wiring.RemoteOK,
	}
	switch {
	case wiring.RemoteOK:
		decision.Reason = publishSignedInReasonOK
		decision.Capabilities = PublishSignedInCapabilities()
	case !decision.SignedIn:
		decision.Reason = publishSignedInReasonNoAccount
	default:
		decision.Reason = publishSignedInReasonIncomplete
	}
	return wiring, decision
}
