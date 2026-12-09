// Providers admin surfaces, honest gated first step (inventory §6
// providers, 30 modules; §11 L4; §12 opencode-only lock).
//
// What the Bun HEADLESS host actually does today (fork pin, read-only
// evidence):
//
//   - packages/server-headless/src/main.ts: AgentService is built with
//     preferredProvider "opencode", bundledExecutables only for
//     opencode (plus codex when OPENBOT_HEADLESS_LIVE_VOICE=1), and
//     offProviders = every AGENT_PROVIDERS entry except opencode
//     (main.ts:647-673). Its credential callbacks answer
//     customProviders: () => [] and mcpServers: () => [] (main.ts:661-662).
//   - The TeamApiServer it constructs (main.ts:1088-1167) passes NO
//     admin.providers, NO providerAccounts, NO providerHostSignIns,
//     NO providerUsageResets, NO providerSignOut, NO
//     admin.defaultProvider / providerEnvironment / providerDetection /
//     claudeUserSetup / claudeCompactWindow, and NO mcpServers /
//     mcpSignIns / mcpAccess / signInRelay.
//   - team-api-server.ts #servedCapabilities therefore gates every
//     capability below OFF except the default-true fallthrough (see
//     "Announce policy"). The Bun route files then answer their named
//     400 BEFORE requireAdmin and before any body parse:
//     route-providers.ts:102-104 (providersUnsupported), route-provider-accounts.ts
//     (same text for accounts/models/pool/strategy/keys/code/host
//     sign-in/sign-out/usage-reset), route-provider-use.ts:24-25,
//     route-provider-default.ts:25-26, route-provider-environment.ts:26-27,
//     route-provider-detection.ts:33-34, route-claude-compact-window.ts:23-24,
//     route-claude-user-setup.ts:23-24, route-sign-in-relay.ts (all
//     branches). Messages are the EN source texts of
//     packages/i18n/src/messages/en/error/team.ts, verbatim below.
//
// Deliberate deviation from the brief's gloss, stated plainly: the
// account list does NOT answer an honest empty/opencode-only 200 here.
// In Bun headless, POST /v1/admin/providers/accounts/list is gated
// (providerAccounts undefined) and answers 400 providersUnsupported;
// the empty customProviders/mcpServers callbacks above are internal
// AgentService state, never reached through these routes. This file
// mirrors the route behavior, not the gloss.
//
// Admin flag: every gated route below is registered WITHOUT Admin
// because the Bun gate precedes requireAdmin — a remote member, an
// admin and the local socket all receive the same named 400 in the
// gated state. When a real producer lands, the coordinator flips the
// relevant routes to Admin: true (their Bun requireAdmin) inside the
// handler that replaces the gate.
//
// Announce policy (announce ONLY where Bun headless announces with
// the same producer state):
//   - provider-model-source-v1: ANNOUNCED. Bun has no gate case for
//     it in #servedCapabilities (fallthrough `return true`,
//     team-api-server.ts:3891); route-agents.ts:201-209 serves it from
//     agents.getStatus() providers carrying a modelSource. In headless
//     state that set is empty: opencode's catalog driver has no
//     `source` (provider-drivers.ts:1011-1018) and codex — the only
//     driver with one (:865-868) — is off. So Bun headless answers
//     {sources: []} to a peer claiming the capability. The Go handler
//     mirrors that: peer-claim gate, then the ModelSources seam
//     (nil = the honest empty list).
//   - provider-many-accounts-v1: ANNOUNCED, no routes. Also a Bun
//     fallthrough (no #servedCapabilities case); it is a side
//     projection raising the account-list limit 10 -> 20, and the
//     base list itself is gated above, exactly as in Bun headless.
//   - Every other capability in this file: served gated, NEVER
//     announced (Bun gates each on an option headless does not pass).
//   - No-HTTP-route modules (antigravity-code-sign-in-v1,
//     claude-api-key-v1, codex-api-key-v1, mistral-code-sign-in-v1,
//     provider-account-pool-models-v1, provider-accounts-events-v1):
//     manifest entries only, unannounced. Their Bun gates are
//     admin.providers (team-api-server.ts:3763-3769) or
//     providerAccounts (:3668, :3662); provider-accounts-events-v1 is
//     the provider-accounts-changed event, whose producer is the
//     gated accounts host.
//
// Deferred beyond this lane (not §6 providers): providers-v2/v3/v4/v5/v8
// and provider-sign-in-relay-v2 / provider-many-accounts-v2 /
// provider-account-relay-v2 (inventory §8 addenda) share
// route-providers.ts / route-sign-in-relay.ts gates with the routes
// here; they land when a versioned-providers lane registers them.
// live-voice-account-v1 is already declared-unannounced in the core
// table (owner-declined producer, §12).
package teamapi

import (
	"context"
	"net/http"
)

// Capability names (the pinned *-v1 contracts, §6 providers).
const (
	ProvidersAdminCapability              = "providers-v1"
	ProviderAccountsCapability            = "provider-accounts-v1"
	ProviderAccountModelsCapability       = "provider-account-models-v1"
	ProviderAccountPoolCapability         = "provider-account-pool-v1"
	ProviderAccountPoolStrategyCapability = "provider-account-pool-strategy-v1"
	ProviderAccountPoolModelsCapability   = "provider-account-pool-models-v1"
	ProviderAccountsEventsCapability      = "provider-accounts-events-v1"
	ProviderAccountKeysCapability         = "provider-account-keys-v1"
	ProviderAccountAPIKeysCapability      = "provider-account-api-keys-v1"
	ProviderAccountCodeCapability         = "provider-account-code-v1"
	ProviderAccountRelayCapability        = "provider-account-relay-v1"
	ProviderHostSignInCapability          = "provider-host-sign-in-v1"
	ProviderSignOutCapability             = "provider-sign-out-v1"
	ProviderUsageResetCapability          = "provider-usage-reset-v1"
	ProviderUseCapability                 = "provider-use-v1"
	ProviderDefaultCapability             = "provider-default-v1"
	ProviderEnvironmentCapability         = "provider-environment-v1"
	ProviderDetectionCapability           = "provider-detection-v1"
	ProviderModelSourceCapability         = "provider-model-source-v1"
	ProviderManyAccountsCapability        = "provider-many-accounts-v1"
	CustomProviderEditCapability          = "custom-provider-edit-v1"
	CustomProviderHarnessCapability       = "custom-provider-harness-v1"
	CustomProviderHarnessChoiceCapability = "custom-provider-harness-choice-v1"
	ClaudeCompactWindowCapability         = "claude-compact-window-v1"
	ClaudeUserSetupCapability             = "claude-user-setup-v1"
	ClaudeAPIKeyCapability                = "claude-api-key-v1"
	CodexAPIKeyCapability                 = "codex-api-key-v1"
	AntigravityCodeSignInCapability       = "antigravity-code-sign-in-v1"
	MistralCodeSignInCapability           = "mistral-code-sign-in-v1"
	SignInRelayCapability                 = "sign-in-relay-v1"
	SignInRelayDeepLinkCapability         = "sign-in-relay-deep-link-v1"
)

// Bun refusal texts (packages/i18n/src/messages/en/error/team.ts),
// answered 400 by the gated Bun routes before any admin/body check.
const (
	providersUnsupportedMessage           = "Provider settings are not supported by this connection."
	providerUseUnsupportedMessage         = "Turning providers on and off is not supported by this connection."
	providerDefaultUnsupportedMessage     = "The default provider is not supported by this connection."
	providerEnvironmentUnsupportedMessage = "This connection does not support provider variables."
	providerDetectionUnsupportedMessage   = "This connection cannot find the model servers and agents of the server."
	providerModelSourceUnsupportedMessage = "This connection cannot show where the models of a provider come from."
	claudeCompactWindowUnsupportedMessage = "This connection does not support the Claude compaction size."
	claudeUserSetupUnsupportedMessage     = "This connection does not support the Claude Code setup switch."
	signInRelayUnsupportedMessage         = "This server cannot relay sign-ins. Update OpenBot on the host."
)

// Provider model-source wire bounds (provider-model-source-v1.ts:
// identifier provider, kind string(16), name string(80), list 64).
const (
	ProviderModelSourceListCap      = 64
	ProviderModelSourceKindMaxUTF16 = 16
	ProviderModelSourceNameMaxUTF16 = 80
)

// ProviderModelSource is the wire `source` variant: a provider-chosen
// catalog ({kind:"provider", name}) or the built-in catalog
// ({kind:"catalog"}).
type ProviderModelSource struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// ProviderModelSourceEntry is one wire sources[] row
// ({provider, source}).
type ProviderModelSourceEntry struct {
	Provider string              `json:"provider"`
	Source   ProviderModelSource `json:"source"`
}

// ProviderModelSourcesFunc is the model-sources producer seam (Bun:
// agents.getStatus() providers carrying modelSource, route-agents.ts).
// A nil func serves the honest empty list — the Bun headless state
// (see file header).
type ProviderModelSourcesFunc func(ctx context.Context) ([]ProviderModelSourceEntry, error)

// ProvidersGatedDeps is everything the gated providers routes need.
// ModelSources is the only producer seam; every other surface is
// gated by design (opencode-only host, no provider accounts).
type ProvidersGatedDeps struct {
	ModelSources ProviderModelSourcesFunc
}

// WithProvidersGated appends the §6 providers routes in their
// Bun-headless gated state and announces only the two capabilities
// Bun headless announces with this producer state
// (provider-model-source-v1, provider-many-accounts-v1). Call it
// once at startup. It returns the capability names it announced,
// for the daemon to log.
func (r *Router) WithProvidersGated(deps ProvidersGatedDeps) []string {
	svc := &providersGatedService{deps: deps}

	providersRoutes := gatedPostRoutes(ProvidersAdminCapability, providersUnsupportedMessage,
		"/v1/admin/providers/code-login/start",
		"/v1/admin/providers/code-login/cancel",
		"/v1/admin/providers/api-key/state",
		"/v1/admin/providers/api-key/set",
		"/v1/admin/providers/api-key/clear",
		"/v1/admin/providers/runtimes/status",
		"/v1/admin/providers/runtimes/download",
		"/v1/admin/providers/runtimes/cancel",
		"/v1/admin/providers/runtimes/check-updates",
		"/v1/admin/providers/custom/list",
		"/v1/admin/providers/custom/save",
		"/v1/admin/providers/custom/delete",
	)
	customEditRoutes := gatedPostRoutes(CustomProviderEditCapability, providersUnsupportedMessage,
		"/v1/admin/providers/custom-edit/list",
		"/v1/admin/providers/custom-edit/save",
		"/v1/admin/providers/custom-edit/update",
		"/v1/admin/providers/custom-edit/delete",
	)
	customHarnessRoutes := gatedPostRoutes(CustomProviderHarnessCapability, providersUnsupportedMessage,
		"/v1/admin/providers/custom-harness/list",
		"/v1/admin/providers/custom-harness/save",
		"/v1/admin/providers/custom-harness/delete",
	)
	customHarnessChoiceRoutes := gatedPostRoutes(CustomProviderHarnessChoiceCapability, providersUnsupportedMessage,
		"/v1/admin/providers/custom-harness-choice/list",
		"/v1/admin/providers/custom-harness-choice/save",
		"/v1/admin/providers/custom-harness-choice/update",
		"/v1/admin/providers/custom-harness-choice/delete",
	)
	accountsRoutes := gatedPostRoutes(ProviderAccountsCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/list",
		"/v1/admin/providers/accounts/usage",
		"/v1/admin/providers/accounts/sign-in/start",
		"/v1/admin/providers/accounts/sign-in/status",
		"/v1/admin/providers/accounts/sign-in/cancel",
		"/v1/admin/providers/accounts/rename",
		"/v1/admin/providers/accounts/remove",
		"/v1/admin/providers/accounts/agent",
	)
	accountModelsRoutes := gatedPostRoutes(ProviderAccountModelsCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/models",
	)
	accountPoolRoutes := gatedPostRoutes(ProviderAccountPoolCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/pool",
		"/v1/admin/providers/accounts/pool/update",
	)
	accountPoolStrategyRoutes := gatedPostRoutes(ProviderAccountPoolStrategyCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/pool/strategy",
		"/v1/admin/providers/accounts/pool/strategy/update",
	)
	accountCodeRoutes := gatedPostRoutes(ProviderAccountCodeCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/code/start",
		"/v1/admin/providers/accounts/code/submit",
		"/v1/admin/providers/accounts/code/status",
		"/v1/admin/providers/accounts/code/cancel",
	)
	accountKeysRoutes := gatedPostRoutes(ProviderAccountKeysCapability, providersUnsupportedMessage,
		"/v1/admin/providers/accounts/key/connect",
	)
	hostSignInRoutes := gatedPostRoutes(ProviderHostSignInCapability, providersUnsupportedMessage,
		"/v1/admin/providers/host-sign-in/start",
		"/v1/admin/providers/host-sign-in/status",
		"/v1/admin/providers/host-sign-in/cancel",
	)
	signOutRoutes := gatedPostRoutes(ProviderSignOutCapability, providersUnsupportedMessage,
		"/v1/admin/providers/sign-out",
	)
	usageResetRoutes := gatedPostRoutes(ProviderUsageResetCapability, providersUnsupportedMessage,
		"/v1/admin/providers/usage-reset/list",
		"/v1/admin/providers/usage-reset/consume",
	)
	providerUseRoutes := gatedPostRoutes(ProviderUseCapability, providerUseUnsupportedMessage,
		"/v1/admin/provider-use/list",
		"/v1/admin/provider-use/set",
	)
	providerDefaultRoutes := gatedPostRoutes(ProviderDefaultCapability, providerDefaultUnsupportedMessage,
		"/v1/admin/host/default-provider",
		"/v1/admin/host/default-provider/update",
	)
	providerEnvironmentRoutes := gatedPostRoutes(ProviderEnvironmentCapability, providerEnvironmentUnsupportedMessage,
		"/v1/admin/host/provider-environment",
		"/v1/admin/host/provider-environment/update",
	)
	providerDetectionRoutes := gatedPostRoutes(ProviderDetectionCapability, providerDetectionUnsupportedMessage,
		"/v1/admin/provider-detection/settings",
		"/v1/admin/provider-detection/settings/update",
		"/v1/admin/provider-detection/scan-model-servers",
		"/v1/admin/provider-detection/scan-agents",
		"/v1/admin/provider-detection/discover-models",
	)
	claudeCompactRoutes := gatedPostRoutes(ClaudeCompactWindowCapability, claudeCompactWindowUnsupportedMessage,
		"/v1/admin/host/claude-compact-window",
		"/v1/admin/host/claude-compact-window/update",
	)
	claudeUserSetupRoutes := gatedPostRoutes(ClaudeUserSetupCapability, claudeUserSetupUnsupportedMessage,
		"/v1/admin/host/claude-user-setup",
		"/v1/admin/host/claude-user-setup/update",
	)
	signInRelayRoutes := gatedPostRoutes(SignInRelayCapability, signInRelayUnsupportedMessage,
		"/v1/admin/sign-in-relay/mcp/start",
		"/v1/admin/sign-in-relay/provider/start",
		"/v1/admin/sign-in-relay/link/start",
		"/v1/admin/sign-in-relay/status",
		"/v1/admin/sign-in-relay/complete",
		"/v1/admin/sign-in-relay/cancel",
	)
	signInRelayDeepLinkRoutes := gatedPostRoutes(SignInRelayDeepLinkCapability, signInRelayUnsupportedMessage,
		"/v1/admin/sign-in-relay/mcp/start-deep-link",
	)
	accountRelayRoutes := gatedPostRoutes(ProviderAccountRelayCapability, signInRelayUnsupportedMessage,
		"/v1/admin/sign-in-relay/provider-account/start",
	)
	modelSourceRoutes := []Route{
		{Method: "POST", Pattern: "/v1/providers/model-sources", Capability: ProviderModelSourceCapability, Handler: svc.modelSources},
	}

	groups := []struct {
		capability string
		routes     []Route
	}{
		{ProvidersAdminCapability, providersRoutes},
		{CustomProviderEditCapability, customEditRoutes},
		{CustomProviderHarnessCapability, customHarnessRoutes},
		{CustomProviderHarnessChoiceCapability, customHarnessChoiceRoutes},
		{ProviderAccountsCapability, accountsRoutes},
		{ProviderAccountModelsCapability, accountModelsRoutes},
		{ProviderAccountPoolCapability, accountPoolRoutes},
		{ProviderAccountPoolStrategyCapability, accountPoolStrategyRoutes},
		{ProviderAccountCodeCapability, accountCodeRoutes},
		{ProviderAccountKeysCapability, accountKeysRoutes},
		{ProviderHostSignInCapability, hostSignInRoutes},
		{ProviderSignOutCapability, signOutRoutes},
		{ProviderUsageResetCapability, usageResetRoutes},
		{ProviderUseCapability, providerUseRoutes},
		{ProviderDefaultCapability, providerDefaultRoutes},
		{ProviderEnvironmentCapability, providerEnvironmentRoutes},
		{ProviderDetectionCapability, providerDetectionRoutes},
		{ClaudeCompactWindowCapability, claudeCompactRoutes},
		{ClaudeUserSetupCapability, claudeUserSetupRoutes},
		{SignInRelayCapability, signInRelayRoutes},
		{SignInRelayDeepLinkCapability, signInRelayDeepLinkRoutes},
		{ProviderAccountRelayCapability, accountRelayRoutes},
		{ProviderModelSourceCapability, modelSourceRoutes},
	}
	// No-HTTP-route capabilities (side markers / event): manifest
	// entries only, all unannounced in Bun headless. The api-keys
	// marker shares the account-keys connect route.
	noRouteCapabilities := []string{
		AntigravityCodeSignInCapability,
		ClaudeAPIKeyCapability,
		CodexAPIKeyCapability,
		MistralCodeSignInCapability,
		ProviderAccountPoolModelsCapability,
		ProviderAccountsEventsCapability,
		ProviderManyAccountsCapability,
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, group := range groups {
		r.routes = append(r.routes, group.routes...)
		r.ensureCapabilityDefLocked(group.capability, routeRefsOf(group.routes))
	}
	r.ensureCapabilityDefLocked(ProviderAccountAPIKeysCapability, routeRefsOf(accountKeysRoutes))
	for _, name := range noRouteCapabilities {
		r.ensureCapabilityDefLocked(name, nil)
	}
	attached := []string{}
	for _, name := range []string{ProviderModelSourceCapability, ProviderManyAccountsCapability} {
		r.setAnnouncedLocked(name)
		attached = append(attached, name)
	}
	return attached
}

type providersGatedService struct {
	deps ProvidersGatedDeps
}

// gatedPostRoutes builds the gated POST routes for one capability:
// every route answers the Bun named 400 (see file header).
func gatedPostRoutes(capability, message string, paths ...string) []Route {
	routes := make([]Route, 0, len(paths))
	for _, path := range paths {
		routes = append(routes, Route{
			Method:     "POST",
			Pattern:    path,
			Capability: capability,
			Handler:    gatedRefusalHandler(message),
		})
	}
	return routes
}

// gatedRefusalHandler answers the Bun gated refusal: 400 with the
// route family's named source text, before any body or role check.
func gatedRefusalHandler(message string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		return Result{}, errUnsupported(message)
	}
}

// gatedPeerGate mirrors the Bun peer-capability claim gate: a peer
// that sent a capability list without this route's capability gets
// the named 400. A nil list (local socket, tests) passes — the
// pending-inputs precedent.
func gatedPeerGate(req Request, capability, message string) error {
	if req.Peer.Capabilities == nil {
		return nil
	}
	for _, c := range req.Peer.Capabilities {
		if c == capability {
			return nil
		}
	}
	return errUnsupported(message)
}

// sanitizeProviderModelSources projects seam entries onto the wire:
// provider is an identifier (<=128 UTF-16 units), kind is
// provider|catalog (<=16 units), a provider kind needs a name of
// 1..80 UTF-16 units, a catalog kind carries no name, duplicates
// keep the first row, and the list is capped at 64. Entries outside
// the codec are dropped, never repaired.
func sanitizeProviderModelSources(entries []ProviderModelSourceEntry) []ProviderModelSourceEntry {
	out := make([]ProviderModelSourceEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !validIdentifier(entry.Provider) || utf16Len(entry.Provider) > 128 {
			continue
		}
		if seen[entry.Provider] {
			continue
		}
		source := ProviderModelSource{Kind: entry.Source.Kind}
		switch entry.Source.Kind {
		case "provider":
			if entry.Source.Name == "" || utf16Len(entry.Source.Name) > ProviderModelSourceNameMaxUTF16 {
				continue
			}
			source.Name = entry.Source.Name
		case "catalog":
		default:
			continue
		}
		if utf16Len(source.Kind) > ProviderModelSourceKindMaxUTF16 {
			continue
		}
		seen[entry.Provider] = true
		out = append(out, ProviderModelSourceEntry{Provider: entry.Provider, Source: source})
		if len(out) >= ProviderModelSourceListCap {
			break
		}
	}
	return out
}

// modelSources serves POST /v1/providers/model-sources {} ->
// {sources: [{provider, source}]} (provider-model-source-v1.ts).
// Bun checks only the peer's claimed capability, then derives the
// list from provider status rows carrying a modelSource; with no
// seam wired the honest list is empty (the Bun headless state).
func (s *providersGatedService) modelSources(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, ProviderModelSourceCapability, providerModelSourceUnsupportedMessage); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	entries := []ProviderModelSourceEntry{}
	if s.deps.ModelSources != nil {
		raw, err := s.deps.ModelSources(ctx)
		if err != nil {
			return Result{}, err
		}
		entries = sanitizeProviderModelSources(raw)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"sources": entries}}, nil
}
