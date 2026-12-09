// Provider-profile markers: provider-aware codec selection and peer
// projection (lane provider_markers; fork pin 5221b9a222).
// WithProviderMarkers is the entry point.
//
// AUDIT (fork evidence):
//
//   - The five literals are protocol-profile markers, not routes:
//     "opencode" (v4 vocabulary), "local-providers" (v5.ts:12),
//     "local-providers-v2" (v6.ts:13, TEAM_CURSOR_CLINE_CAPABILITY),
//     "local-providers-v3" (v7.ts:13, TEAM_PI_MUSE_CAPABILITY) and
//     "open-providers-v1" (v8.ts:12). Registry placement
//     (current.ts:669-674): opencode/local-providers/v2 are since-1
//     bootstrap, v3 is since-7 bootstrap, open is since-8.
//   - Bun headless announces all five by fallthrough:
//     #servedCapabilities (src/main/team-api-server.ts:3595) has no
//     case for any of them, so the final `return true` applies —
//     subject only to the protocol-visibility filter. That holds
//     even though the headless host offers only opencode (offProviders
//     removes every other provider, packages/server-headless/src/
//     main.ts:647-673): the markers claim a codec profile the host
//     can encode, not a provider roster.
//   - Per-peer selection: eventProtocol(claimed) (team-api-server.ts:
//     4141-4144) maps claimed markers to codec versions 8/7/6/5/4,
//     else 1; the encoder then selects per version (team-api-server.ts:
//     2090-2098) after hiding what the peer profile cannot express.
//     The hiding rules live in src/main/team-api/
//     provider-visibility.ts: FROZEN_PROVIDERS per protocol (v1:
//     codex/claude/grok; v4: +opencode; v5: +antigravity/acp; v6:
//     +cursor/cline; v7: +pi/muse; v8: open, no entry in the map),
//     hiddenProviderAgentIds over the agent roster, and a recursive
//     project() over the JSON value. v8's base codec is provider-open
//     (v8-base.ts:36-37, providers/authKinds "open" =
//     PROVIDER_ID_PATTERN /^[a-z][a-z0-9-]{0,63}$/, agent-providers.ts:
//     33; isProfileProvider, provider-aware-codec.ts).
//   - provider-many-accounts-v2 is a different shape: a pure peer
//     limit codec over the account-list responses (100 accounts per
//     provider where v1 accepts 20 and the frozen codec 10;
//     provider-many-accounts-v2.ts peerProviderAccountLimit, already
//     ported as ProvidersTailPeerAccountLimit). It has a registry
//     entry since 10 (current.ts:979) and no switch case, so Bun
//     announces it by the same fallthrough. This host already
//     announces provider-many-accounts-v1 on exactly that rationale
//     (providers_gated.go) while the base accounts/list route answers
//     the gated 400 in both hosts.
//
// This host's real provider set is the opencode-only lock
// ({"opencode"}, the ACP layer's only runnable provider). The two
// earlier deferrals (baseline_caps_ext.go, routines_markers.go)
// refused to announce because the host had no provider-aware codec
// selection; this file lands that selection as a pure layer:
//
//   - ProviderMarkersPeerProtocol: the claimed-marker -> codec
//     version selection (reuses RoutinesMarkersEventProtocol, the
//     existing eventProtocol mirror — not duplicated here).
//   - ProviderMarkersProject*: the provider-visibility projection
//     ported line by line, over JSON-decoded values (map[string]any /
//     []any / scalars). Agents whose provider sits outside the peer
//     profile's frozen vocabulary are hidden (roster ids), and any
//     object carrying a hidden provider self-hides.
//   - Marker truth is derived from the REAL host provider set via
//     ProviderMarkersDeps.HostProviders (nil = the lock default
//     {"opencode"}; an explicit slice is used as-is): a profile
//     marker is true iff some host provider is encodable at that
//     profile (frozen vocabulary membership, or the open pattern at
//     v8), and the named "opencode" marker additionally requires
//     opencode itself in the set. With {"opencode"} all five are
//     true — every profile can encode this host's agents, and the
//     projection hides anything outside a peer's profile, which is
//     exactly the Bun headless announcement state.
//   - provider-many-accounts-v2 announces when the host set is
//     non-empty (there is an accounts surface to limit), mirroring
//     the already-announced v1: the limit selection is real, the
//     base list stays gated in both hosts.
//
// Activation condition for the announcement to be end-to-end true:
// the coordinator applies ProviderMarkersProjectMapForPeer (or
// ProjectForPeer) on the per-peer event fan-out
// (internal/remote/events.go EmitMapForPeers) in the same batch
// that calls WithProviderMarkers — see the lane report for the
// exact lines. This file registers NO routes (the markers own none,
// matching the baseline lane's deferred entries) and reuses the
// existing capability constants (baseline_caps_ext.go,
// providers_tail_caps.go) instead of redeclaring them.
package teamapi

import (
	"slices"
	"strconv"
)

// ProviderMarkersDeps is the provider-aware selection input.
// HostProviders is the host's real provider set: nil selects the
// opencode-only lock default ({"opencode"}); a non-nil slice is
// used as-is (an empty slice means no provider producer at all, so
// no marker announces). Entries are normalized (empties dropped,
// duplicates removed, order preserved) before any decision.
type ProviderMarkersDeps struct {
	HostProviders []string
}

// ProviderMarkersDefaultHostProviders is the opencode-only lock set
// used when ProviderMarkersDeps.HostProviders is nil.
var providerMarkersDefaultHostProviders = []string{"opencode"}

// ProviderMarkersNormalizeHostProviders resolves the effective host
// provider set for the deps: nil means the lock default; otherwise
// the slice is deduplicated (order preserved) with empty entries
// dropped. The result is a fresh slice the caller may mutate.
func ProviderMarkersNormalizeHostProviders(in []string) []string {
	if in == nil {
		return slices.Clone(providerMarkersDefaultHostProviders)
	}
	out := make([]string, 0, len(in))
	for _, id := range in {
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// ---------------------------------------------------------------------
// Frozen provider vocabularies (provider-visibility.ts FROZEN_PROVIDERS)
// ---------------------------------------------------------------------

// providerMarkersFrozenProviders mirrors FROZEN_PROVIDERS: the exact
// provider vocabulary a peer at each protocol version can express.
// Protocol is clamped to 1..8 like the TS Math.max/Math.min; clamped
// 8 has no frozen entry (the open profile), reported via open=true.
func providerMarkersFrozenProviders(protocol int) (providers []string, open bool) {
	switch {
	case protocol >= 8:
		return nil, true
	case protocol >= 7:
		return []string{"codex", "claude", "grok", "opencode", "antigravity", "acp", "cursor", "cline", "pi", "muse"}, false
	case protocol >= 6:
		return []string{"codex", "claude", "grok", "opencode", "antigravity", "acp", "cursor", "cline"}, false
	case protocol >= 5:
		return []string{"codex", "claude", "grok", "opencode", "antigravity", "acp"}, false
	case protocol >= 4:
		return []string{"codex", "claude", "grok", "opencode"}, false
	default:
		return []string{"codex", "claude", "grok"}, false
	}
}

// ProviderMarkersProvidersForProtocol returns the frozen provider
// vocabulary for a protocol version (clamped to 1..8), as a fresh
// copy. open is true at v8, where any PROVIDER_ID_PATTERN id is
// encodable and providers is nil.
func ProviderMarkersProvidersForProtocol(protocol int) (providers []string, open bool) {
	frozen, open := providerMarkersFrozenProviders(protocol)
	if open {
		return nil, true
	}
	return slices.Clone(frozen), false
}

// providerMarkersAgentProviders is AGENT_PROVIDERS
// (agent-providers.ts:7-26): the 18 built-in provider ids the
// visibility rules test membership against. A foreign (open) id is
// NOT an agent provider, so it is never hidden by the frozen rules.
var providerMarkersAgentProviders = map[string]bool{
	"codex": true, "claude": true, "grok": true, "opencode": true,
	"antigravity": true, "cursor": true, "cline": true, "pi": true,
	"muse": true, "inception": true, "deepseek": true, "openrouter": true,
	"hermes": true, "acp": true, "kimi": true, "devin": true,
	"copilot": true, "mistral": true,
}

// ProviderMarkersIsAgentProvider mirrors isAgentProvider: value is
// one of the 18 built-in AGENT_PROVIDERS ids.
func ProviderMarkersIsAgentProvider(value any) bool {
	s, ok := value.(string)
	return ok && providerMarkersAgentProviders[s]
}

// ProviderMarkersIsOpenProviderID mirrors PROVIDER_ID_PATTERN
// (/^[a-z][a-z0-9-]{0,63}$/): 1..64 chars, first [a-z], rest
// [a-z0-9-]. The pattern is ASCII-only, so a byte check is exact.
func ProviderMarkersIsOpenProviderID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && ((c >= '0' && c <= '9') || c == '-'):
		default:
			return false
		}
	}
	return true
}

// ProviderMarkersProviderEncodableAt reports whether a provider id
// can be encoded at a protocol profile: frozen-vocabulary membership
// for v1..v7, the open pattern at v8 (isProfileProvider). Protocol
// is clamped to 1..8.
func ProviderMarkersProviderEncodableAt(provider string, protocol int) bool {
	frozen, open := providerMarkersFrozenProviders(protocol)
	if open {
		return ProviderMarkersIsOpenProviderID(provider)
	}
	return slices.Contains(frozen, provider)
}

// ProviderMarkersIsHiddenProvider mirrors isPeerHiddenProvider: the
// value is a built-in agent provider that the peer's frozen profile
// cannot express. At protocol 8 (open) nothing is hidden; foreign
// ids are never hidden (they are not agent providers).
func ProviderMarkersIsHiddenProvider(value any, protocol int) bool {
	frozen, open := providerMarkersFrozenProviders(protocol)
	if open {
		return false
	}
	s, ok := value.(string)
	if !ok || !providerMarkersAgentProviders[s] {
		return false
	}
	return !slices.Contains(frozen, s)
}

// ---------------------------------------------------------------------
// Peer codec selection (eventProtocol mirror, existing implementation)
// ---------------------------------------------------------------------

// ProviderMarkersPeerProtocol returns the event codec version a
// peer's claimed capabilities select: open-providers-v1→8,
// local-providers-v3→7, local-providers-v2→6, local-providers→5,
// opencode→4, otherwise 1 (eventProtocol, team-api-server.ts:
// 4141-4144). It delegates to RoutinesMarkersEventProtocol, the
// existing mirror, so the two lanes can never drift apart.
func ProviderMarkersPeerProtocol(claimed []string) int {
	return RoutinesMarkersEventProtocol(claimed)
}

// ---------------------------------------------------------------------
// Provider-visibility projection (provider-visibility.ts port)
// ---------------------------------------------------------------------

// ProviderMarkersAgentRef is one roster entry the hidden-id
// computation needs: an agent id and the provider it runs on.
type ProviderMarkersAgentRef struct {
	ID       string
	Provider string
}

// ProviderMarkersHiddenAgentIDs mirrors hiddenProviderAgentIds: the
// ids (input order, deduplicated) of roster agents whose provider
// the peer profile at protocol cannot express. The result is a
// fresh slice (empty, never nil, when nothing is hidden).
func ProviderMarkersHiddenAgentIDs(agents []ProviderMarkersAgentRef, protocol int) []string {
	out := []string{}
	for _, agent := range agents {
		if agent.ID == "" {
			continue
		}
		if ProviderMarkersIsHiddenProvider(agent.Provider, protocol) && !slices.Contains(out, agent.ID) {
			out = append(out, agent.ID)
		}
	}
	return out
}

// providerMarkersIsHiddenID mirrors isPeerHiddenId: an object whose
// id names the opencode/antigravity providers is hidden when that
// provider is hidden at the protocol; so is a providers-status row
// (listKey "providers" with a string state) naming a hidden
// provider.
func providerMarkersIsHiddenID(obj map[string]any, protocol int, listKey string) bool {
	id, _ := obj["id"].(string)
	if id == "opencode" || id == "antigravity" {
		return ProviderMarkersIsHiddenProvider(id, protocol)
	}
	if listKey != "providers" {
		return false
	}
	if _, isString := obj["state"].(string); !isString {
		return false
	}
	return ProviderMarkersIsHiddenProvider(id, protocol)
}

// providerMarkersProject is the recursive project() of
// provider-visibility.ts over JSON-decoded values. It never mutates
// its input: objects and arrays are rebuilt. A hidden object (or a
// hidden root) yields nil; callers distinguish "absent" from null by
// the same rules as the TS (null children stay null except inside
// array items, where a hidden non-null item drops out).
func providerMarkersProject(value any, hidden map[string]bool, protocol int, key, listKey string) any {
	switch node := value.(type) {
	case []any:
		out := make([]any, 0, len(node))
		for _, item := range node {
			if (key == "agentOrder" || key == "agentIds") && isHiddenRef(item, hidden) {
				continue
			}
			visible := providerMarkersProject(item, hidden, protocol, "", key)
			if visible == nil && item != nil {
				continue
			}
			out = append(out, visible)
		}
		return out
	case map[string]any:
		return providerMarkersProjectObject(node, hidden, protocol, key, listKey)
	default:
		return value
	}
}

func isHiddenRef(item any, hidden map[string]bool) bool {
	s, ok := item.(string)
	return ok && hidden[s]
}

func providerMarkersProjectObject(obj map[string]any, hidden map[string]bool, protocol int, key, listKey string) any {
	if ProviderMarkersIsHiddenProvider(obj["provider"], protocol) ||
		providerMarkersIsHiddenID(obj, protocol, listKey) ||
		isHiddenRef(obj["id"], hidden) ||
		(obj["kind"] != "agent" && isAgentRefHidden(obj, hidden)) {
		return nil
	}
	if key == "auth" && ProviderMarkersIsHiddenProvider(obj["kind"], protocol) {
		return map[string]any{"kind": "unknown"}
	}
	_, hasCLIVersion := obj["cliVersion"]
	authObj, authIsObject := obj["auth"].(map[string]any)
	hiddenStatusProvider := hasCLIVersion && authIsObject &&
		ProviderMarkersIsHiddenProvider(authObj["kind"], protocol)

	out := make(map[string]any, len(obj))
	for field, child := range obj {
		if (key == "agentAssignments" || key == "agents") && hidden[field] {
			continue
		}
		if hiddenStatusProvider && (field == "cliVersion" || field == "message") {
			out[field] = nil
			continue
		}
		var visible any
		switch {
		case (field == "typingAgentId" || field == "leadAgentId") && isHiddenRef(child, hidden):
			visible = nil
		default:
			visible = providerMarkersProject(child, hidden, protocol, field, "")
		}
		if visible == nil && child != nil &&
			(field == "snapshot" || field == "page" || field == "approval" || field == "request") {
			return nil
		}
		out[field] = visible
	}
	return out
}

// isAgentRefHidden mirrors the TS agentId clause: a non-agent object
// referencing a hidden agent by agentId hides as a whole.
func isAgentRefHidden(obj map[string]any, hidden map[string]bool) bool {
	return isHiddenRef(obj["agentId"], hidden)
}

// ProviderMarkersProject applies the provider-visibility projection
// at a fixed protocol with an explicit hidden-id set (the TS
// hiddenAgentView for protocol >= 4 and legacyProviderView for
// protocol 1; the rules are the same function). value must be a
// JSON-decoded shape (map[string]any / []any / scalars); the input
// is never mutated. A hidden root object returns nil.
func ProviderMarkersProject(value any, hiddenIDs []string, protocol int) any {
	hidden := make(map[string]bool, len(hiddenIDs))
	for _, id := range hiddenIDs {
		hidden[id] = true
	}
	return providerMarkersProject(value, hidden, protocol, "", "")
}

// ProviderMarkersProjectForPeer selects the codec profile from the
// peer's claimed capabilities, computes the hidden ids from the
// agent roster, and projects value for that peer. An empty roster
// still hides objects that carry a hidden provider field directly;
// roster ids additionally hide id references (agentOrder, agentId,
// typingAgentId, ...).
func ProviderMarkersProjectForPeer(value any, claimed []string, agents []ProviderMarkersAgentRef) any {
	protocol := ProviderMarkersPeerProtocol(claimed)
	return ProviderMarkersProject(value, ProviderMarkersHiddenAgentIDs(agents, protocol), protocol)
}

// ProviderMarkersProjectMapForPeer is the map-shaped convenience
// for the per-peer event fan-out (the EmitMapForPeers project
// signature in internal/remote): it projects a wire-map payload for
// the peer in peer (claimed capabilities select the profile) and
// answers nil when the payload is nil or projects away entirely
// (the peer sees nothing). A non-map projection answers nil rather
// than a malformed frame.
func ProviderMarkersProjectMapForPeer(payload map[string]any, peer PeerContext, agents []ProviderMarkersAgentRef) map[string]any {
	if payload == nil {
		return nil
	}
	projected := ProviderMarkersProjectForPeer(payload, peer.Capabilities, agents)
	out, ok := projected.(map[string]any)
	if !ok {
		return nil
	}
	return out
}

// ---------------------------------------------------------------------
// Marker truth audit + attach
// ---------------------------------------------------------------------

// ProviderMarkersRow is one audited marker: the codec profile it
// names, whether the host's real provider set makes it true, and
// why. Rows are in pin registry order (current.ts:669-674, then the
// many-accounts addendum).
type ProviderMarkersRow struct {
	Marker   string
	Protocol int
	Announce bool
	Reason   string
}

// providerMarkersAnyEncodable reports whether some host provider is
// encodable at the protocol profile.
func providerMarkersAnyEncodable(hostProviders []string, protocol int) bool {
	for _, id := range hostProviders {
		if ProviderMarkersProviderEncodableAt(id, protocol) {
			return true
		}
	}
	return false
}

// ProviderMarkersAudit decides the six markers from the host's real
// provider set (normalized per ProviderMarkersNormalizeHostProviders;
// deps.HostProviders nil means the {"opencode"} lock default). A
// profile marker is true iff some host provider is encodable at its
// profile; the named opencode marker additionally requires
// opencode in the set. provider-many-accounts-v2 is true iff the
// set is non-empty (the limit codec selection is real; the base
// accounts list stays gated, exactly as for the already-announced
// v1). The result is a fresh slice of value rows.
func ProviderMarkersAudit(deps ProviderMarkersDeps) []ProviderMarkersRow {
	host := ProviderMarkersNormalizeHostProviders(deps.HostProviders)
	marker := func(name string, protocol int, named string) ProviderMarkersRow {
		reason := ""
		announce := providerMarkersAnyEncodable(host, protocol)
		switch {
		case named != "" && !slices.Contains(host, named):
			announce = false
			reason = "host provider set has no " + named + " producer"
		case announce:
			reason = "host provider(s) encodable at protocol profile " + strconv.Itoa(protocol)
		case len(host) == 0:
			reason = "empty host provider set: no provider producer"
		default:
			reason = "no host provider encodable at protocol profile " + strconv.Itoa(protocol)
		}
		return ProviderMarkersRow{Marker: name, Protocol: protocol, Announce: announce, Reason: reason}
	}
	manyV2 := ProviderMarkersRow{
		Marker:   ProviderManyAccountsV2Capability,
		Protocol: 10,
		Announce: len(host) > 0,
	}
	if manyV2.Announce {
		manyV2.Reason = "peer account-limit selection (100) is real; base accounts list gated as in Bun headless (v1 precedent)"
	} else {
		manyV2.Reason = "empty host provider set: no accounts surface to limit"
	}
	return []ProviderMarkersRow{
		marker(OpenCodeCapability, 4, "opencode"),
		marker(LocalProvidersCapability, 5, ""),
		marker(LocalProvidersV2Capability, 6, ""),
		marker(LocalProvidersV3Capability, 7, ""),
		marker(OpenProvidersV1Capability, 8, ""),
		manyV2,
	}
}

// providerMarkersIsAnnouncedLocked reports whether the manifest
// already claims the capability. The caller holds r.mu.
func providerMarkersIsAnnouncedLocked(r *Router, name string) bool {
	for _, def := range r.defs {
		if def.Name == name && def.Announced {
			return true
		}
	}
	return false
}

// WithProviderMarkers ensures the manifest entries of the five
// provider-profile markers plus provider-many-accounts-v2 (zero
// routes, the pin shape the baseline/tail lanes already ensured —
// ensureCapabilityDefLocked merges idempotently in any call order)
// and announces exactly the markers ProviderMarkersAudit marks
// true for the host's real provider set (deps.HostProviders; nil
// is the {"opencode"} lock default, under which all six announce,
// matching the Bun headless fallthrough set). It registers NO
// routes. Safe to call once at startup before or after
// WithBaselineCapsExt / WithProvidersTailCapabilities, and safe to
// call twice: the second call newly announces nothing. It returns
// the capability names THIS call newly announced.
//
// Coordinator batch requirement: call this together with the
// ProviderMarkersProjectMapForPeer wiring on the per-peer event
// fan-out (see the lane report); announcing a profile whose hiding
// projection is not applied on the event stream would let a peer
// select a codec the host does not honor.
func (r *Router) WithProviderMarkers(deps ProviderMarkersDeps) []string {
	rows := ProviderMarkersAudit(deps)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range rows {
		r.ensureCapabilityDefLocked(row.Marker, nil)
	}
	announced := []string{}
	for _, row := range rows {
		if !row.Announce || providerMarkersIsAnnouncedLocked(r, row.Marker) {
			continue
		}
		r.setAnnouncedLocked(row.Marker)
		announced = append(announced, row.Marker)
	}
	return announced
}

// ProviderMarkersResolvedHostProviders returns the normalized host
// set an audit decides from, so the coordinator can log the
// effective lock set without reaching into normalization internals.
func ProviderMarkersResolvedHostProviders(deps ProviderMarkersDeps) []string {
	return ProviderMarkersNormalizeHostProviders(deps.HostProviders)
}
