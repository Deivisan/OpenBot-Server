// Providers tail capabilities (lane providers_tail): the decision
// point for the six provider capabilities the parity inventory (§6
// providers) still listed as MISSING, plus the versioned
// provider-many-accounts-v2 addendum (§8). Entry point:
// WithProvidersTailCapabilities.
//
// AUDIT (fork pin 5221b9a222; contracts in
// packages/contracts/src/team-protocol/, announcement switch in
// src/main/team-api-server.ts #servedCapabilities, headless options
// in packages/server-headless/src/main.ts:1088):
//
//   - antigravity-code-sign-in-v1, claude-api-key-v1,
//     codex-api-key-v1, mistral-code-sign-in-v1: one-line capability
//     markers with NO routes of their own. The switch gates all four
//     on `admin?.providers !== undefined` (team-api-server.ts:
//     3763-3769); the headless host passes no admin.providers, so
//     Bun headless does not announce them, and the flows they mark
//     (code-login / api-key state+set) answer the named gated 400
//     (route-providers.ts, mirrored by providers_gated.go).
//   - provider-account-pool-models-v1: one-line marker, no routes.
//     Gated on `providerAccounts !== undefined` (:3668); headless
//     passes none. Its producer is the gated accounts host (pool
//     list + per-account models projection).
//   - provider-accounts-events-v1: event-only — the
//     `provider-accounts-changed` event (parts: "all" | part list).
//     Gated on `providerAccounts !== undefined` (:3662); the event's
//     producer is the same absent accounts host. No emitter exists
//     on this host, so nothing is announced; the pure reload/event
//     parsers below mirror the contract for the producer lane.
//   - provider-many-accounts-v2 (outside the 294): a pure peer-limit
//     codec over the v1 list codec — v2 claims accept 100 accounts
//     per provider where v1 accepts 20 and the frozen codec 10
//     (provider-many-accounts-v2.ts peerProviderAccountLimit). Bun
//     has NO switch case for v1/v2, so the fallthrough announces
//     both. This host announces v1 already (providers_gated.go,
//     same fallthrough rationale, base list gated); v2 is NOT
//     announced here: under the opencode-only lock there is no
//     accounts producer at any limit, so a v2 claim would advertise
//     a list surface that answers 400. Activation condition: a real
//     providerAccounts producer lands (ungating accounts/list,
//     models and pool behind it) — then v2 announces together with
//     the other six, each with its hermetic tests. If the
//     coordinator prefers strict fallthrough parity with the v1
//     precedent instead, the flip is one setAnnouncedLocked line
//     in WithProvidersTailCapabilities; flagged in the lane report.
//
// The six *-v1 constants already live in providers_gated.go
// (ClaudeAPIKeyCapability, CodexAPIKeyCapability,
// AntigravityCodeSignInCapability, MistralCodeSignInCapability,
// ProviderAccountPoolModelsCapability,
// ProviderAccountsEventsCapability) and their manifest entries are
// ensured idempotently there; this attach re-ensures them (safe in
// any wiring order) and adds the missing v2 entry. It registers NO
// routes and announces NOTHING. Call it once at startup, before or
// after WithProvidersGated. It returns the capability names it
// announced (always empty today), for symmetry with the other
// With* attaches.
package teamapi

import (
	"slices"
)

// ProviderManyAccountsV2Capability is provider-many-accounts-v2
// (provider-many-accounts-v2.ts, outside the 294; inventory §8).
const ProviderManyAccountsV2Capability = "provider-many-accounts-v2"

// Account-list peer limits (provider-many-accounts-v1.ts / -v2.ts).
const (
	// ProvidersTailFrozenAccountsLimit is the frozen codec limit
	// (PROVIDER_FROZEN_ACCOUNTS_LIMIT): a peer claiming neither
	// many-accounts capability.
	ProvidersTailFrozenAccountsLimit = 10
	// ProvidersTailManyAccountsLimit is PROVIDER_MANY_ACCOUNTS_LIMIT
	// (provider-many-accounts-v1): a peer claiming v1 only.
	ProvidersTailManyAccountsLimit = 20
	// ProvidersTailManyAccountsV2Limit is
	// PROVIDER_MANY_ACCOUNTS_V2_LIMIT: a peer claiming v2.
	ProvidersTailManyAccountsV2Limit = 100
)

// ProvidersTailPeerAccountLimit mirrors peerProviderAccountLimit
// (provider-many-accounts-v2.ts): the per-provider account limit a
// peer's claimed capabilities allow on list responses.
func ProvidersTailPeerAccountLimit(claimsV2, claimsV1 bool) int {
	if claimsV2 {
		return ProvidersTailManyAccountsV2Limit
	}
	if claimsV1 {
		return ProvidersTailManyAccountsLimit
	}
	return ProvidersTailFrozenAccountsLimit
}

// ---------------------------------------------------------------------
// provider-accounts-events-v1 pure contract mirror
// ---------------------------------------------------------------------

// ProvidersTailAccountsParts are PROVIDER_ACCOUNTS_PARTS
// (provider-accounts-events-v1.ts): the reloadable accounts parts.
var providersTailAccountsParts = []string{"accounts", "models", "pools", "poolStrategies", "liveVoice"}

// ProvidersTailAccountsPartsList returns a defensive copy of the
// known reload parts.
func ProvidersTailAccountsPartsList() []string {
	return slices.Clone(providersTailAccountsParts)
}

const (
	// providersTailAccountsPartsLimit is PARTS_LIMIT in the
	// contract: a reload array longer than this is invalid.
	providersTailAccountsPartsLimit = 32
	// providersTailAccountsPartNameLimit is PART_NAME_LIMIT: a part
	// name longer than this (UTF-16 units) counts as unknown.
	providersTailAccountsPartNameLimit = 64
)

// ProvidersTailAccountsReload is a parsed ProviderAccountsReload:
// either "all" (All) or a deduplicated part list (Parts).
type ProvidersTailAccountsReload struct {
	All   bool
	Parts []string
}

// ProvidersTailParseAccountsReload mirrors providerAccountsReload:
// "all" parses as All; a non-empty array of at most 32 entries
// parses to its known parts (deduplicated, order preserved) — any
// unknown, overlong or non-string entry widens the whole reload to
// All. Anything else (empty array, overlong array, other types) is
// not a reload.
func ProvidersTailParseAccountsReload(value any) (ProvidersTailAccountsReload, bool) {
	if s, ok := value.(string); ok {
		if s == "all" {
			return ProvidersTailAccountsReload{All: true}, true
		}
		return ProvidersTailAccountsReload{}, false
	}
	list, ok := value.([]any)
	if !ok || len(list) == 0 || len(list) > providersTailAccountsPartsLimit {
		return ProvidersTailAccountsReload{}, false
	}
	parts := make([]string, 0, len(list))
	unknownPart := false
	for _, entry := range list {
		name, isString := entry.(string)
		if !isString || utf16Len(name) > providersTailAccountsPartNameLimit || !slices.Contains(providersTailAccountsParts, name) {
			unknownPart = true
			continue
		}
		if !slices.Contains(parts, name) {
			parts = append(parts, name)
		}
	}
	if unknownPart {
		return ProvidersTailAccountsReload{All: true}, true
	}
	return ProvidersTailAccountsReload{Parts: parts}, true
}

// ProvidersTailIsAccountsReload mirrors isProviderAccountsReload:
// the parsed form must account for every element of the input (so
// [] is a valid reload that parses invalid, and a duplicated part
// is invalid because the dedupe shrinks the list).
func ProvidersTailIsAccountsReload(value any) bool {
	if list, ok := value.([]any); ok && len(list) == 0 {
		return true
	}
	reload, ok := ProvidersTailParseAccountsReload(value)
	if !ok {
		return false
	}
	if reload.All {
		s, isString := value.(string)
		return isString && s == "all"
	}
	list, isList := value.([]any)
	return isList && len(reload.Parts) == len(list)
}

// ProvidersTailAccountsChangedEvent is a parsed ProviderAccountsEvent
// ({type: "provider-accounts-changed", parts}).
type ProvidersTailAccountsChangedEvent struct {
	Reload ProvidersTailAccountsReload
}

// ProvidersTailParseAccountsChangedEvent mirrors providerAccountsEvent
// over a decoded JSON object: the type must be exactly
// "provider-accounts-changed" and parts must parse as a reload.
func ProvidersTailParseAccountsChangedEvent(value any) (ProvidersTailAccountsChangedEvent, bool) {
	record, ok := value.(map[string]any)
	if !ok || record["type"] != "provider-accounts-changed" {
		return ProvidersTailAccountsChangedEvent{}, false
	}
	reload, ok := ProvidersTailParseAccountsReload(record["parts"])
	if !ok {
		return ProvidersTailAccountsChangedEvent{}, false
	}
	return ProvidersTailAccountsChangedEvent{Reload: reload}, true
}

// ---------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------

// WithProvidersTailCapabilities ensures the manifest entries of the
// six MISSING provider markers/event plus provider-many-accounts-v2
// and announces NONE of them: under the opencode-only lock there is
// no producer for any of the seven (no admin.providers, no
// providerAccounts host, no accounts-changed emitter) — see the
// file header for the per-capability audit and activation
// conditions. Idempotent (ensureCapabilityDefLocked merges), safe
// to call before or after WithProvidersGated, and registers no
// routes. Returns the announced names — always empty today.
func (r *Router) WithProvidersTailCapabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range []string{
		AntigravityCodeSignInCapability,
		ClaudeAPIKeyCapability,
		CodexAPIKeyCapability,
		MistralCodeSignInCapability,
		ProviderAccountPoolModelsCapability,
		ProviderAccountsEventsCapability,
		ProviderManyAccountsV2Capability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	return []string{}
}
