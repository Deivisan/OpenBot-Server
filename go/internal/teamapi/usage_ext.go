// Usage/credits extensions (lane usage2): the six modules the first
// usage lane deferred (usage_credits.go) plus the snapshot producer
// surface behind usage-credits-v1. This file is the types/projections
// half; WithUsageExt (below) attaches the two baseline usage routes.
//
// The pinned shapes (fork ~/Projetos/openbot-0850 @ 5221b9a222):
//
//   - usage-groups-v1, usage-tertiary-v1, usage-read-failed-v1,
//     usage-read-failed-reason-v1: side-projections (withX transformers
//     in packages/contracts/src/team-protocol/{usage-groups-v1,
//     usage-tertiary-v1,usage-read-failed-v1,usage-read-failed-reason-v1}.ts)
//     adding limits[] fields to AccountUsage payloads on GET
//     /v1/agents/usage, GET /v1/agents/{id}/usage and usage-changed
//     events (v8-adapter.ts, v8-base-adapter.ts). The payload type is
//     AccountUsage in ipc-agent-status.ts.
//   - context-usage-v1: withRuntimeSnapshotContextUsage projects
//     snapshot.contextStates/threadContextStates of runtime-snapshot
//     events (category filtering, key picking, sending-mode validity
//     filter isV1ContextState).
//   - openbot-credits-events-v1 / usage-credits-changed: bare events
//     {type:"openbot-credits-changed"} / {type:"usage-credits-changed"}
//     (openbot-credits-events-v1.ts, usage-credits-v1.ts).
//   - usage-credits-v1 list rows: route-usage-credits.ts creditsOf —
//     only limits with defined creditsAvailable become rows.
//
// Producers in the Bun host: ProviderRuntime.usage() builds the
// AccountUsage snapshot via normalizeAccountUsage
// (src/backend/agent/account-usage.ts); for the opencode provider it
// reads the OpenCode Go subscription endpoint
// (src/backend/opencode-usage.ts readOpenCodeGoUsage ->
// openCodeGoRateLimits), which is the ONLY provider this Go host
// serves. readFailed rows come from readFailedUsageLimit when a
// provider usage read fails; groups ride rateLimitsByLimitId/groups
// of the other providers (none of which the Go host serves).
//
// Announce policy (announce only with route + producer + test):
//   - The four limits[] projections are announced ONLY when
//     WithUsageExt wires a snapshot seam: the seam is the
//     AccountUsage producer (the Go analogue of ProviderRuntime.usage)
//     and the two usage routes below are their routes. Unwired, the
//     routes serve the honest empty snapshot {limits: []} (the Bun
//     no-credential NO_USAGE answer for opencode) and strip the
//     projection fields, unannounced.
//   - context-usage-v1: NOT announced. The pure projection is ported
//     and tested, but this host emits no runtime-snapshot events and
//     the turn driver reports no token counts (no compaction
//     accounting, no ACP usage updates parsed). Activation producer:
//     turn-driver context accounting + a snapshot emitter.
//   - openbot-credits-events-v1 (and the usage-credits-changed event
//     half of usage-credits-v1): NOT announced. Event types are
//     ported, but no producer fires them: Bun fires
//     openbot-credits-changed from ProviderRuntime credits flips
//     (agent-service.ts creditsChanged) and from the account live
//     socket "credits" topic (application-services.ts
//     forwardAccountCreditsChanged); this host has neither a
//     ProviderRuntime nor an account live socket.
//   - usage-credits-v1: announced by WithUsageCredits when its
//     Credits seam is wired (existing lane); this file provides
//     CreditsOfLimits + UsageCreditsFuncFromSnapshot so the SAME
//     snapshot seam feeds both that route and the usage routes
//     (the Bun route-usage-credits.ts creditsOf derivation).
//   - agent-usage-limit-v1: NOT touched here. Its routes/gate live
//     in agent_settings_routes.go (announced only with a switcher);
//     the missing producer is the agents lane's updateAgent path
//     (leaveUsageLimit switch) plus the UsageLimitGate snapshot —
//     this host has no agent-update route to build the switch on,
//     and a parallel agent_json writer here would risk Bun-written
//     agent state. The snapshot seam below is NOT a substitute: it
//     is provider quota usage, not per-agent limit holds.
package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Bounds from ipc-agent-status.ts (MAX_USAGE_GROUPS, INPUT_LIMITS.identifier).
const (
	usageExtMaxGroups          = 16
	usageExtIdentifierMaxUTF16 = 128
)

// UsageReadFailedReasonAccountVerification is the only
// AccountUsageReadFailedReason (ipc-agent-status.ts).
const UsageReadFailedReasonAccountVerification = "accountVerification"

// --- AccountUsage wire types (ipc-agent-status.ts) ---------------------------

// AccountUsageWindow is one quota window: {usedPercent,
// windowDurationMins, resetsAt}. Duration is an integral number of
// minutes or null; resetsAt is epoch seconds or null.
type AccountUsageWindow struct {
	UsedPercent        float64  `json:"usedPercent"`
	WindowDurationMins *float64 `json:"windowDurationMins"`
	ResetsAt           *float64 `json:"resetsAt"`
}

func (w *AccountUsageWindow) valid() bool {
	if w == nil {
		return true
	}
	if math.IsNaN(w.UsedPercent) || math.IsInf(w.UsedPercent, 0) {
		return false
	}
	if w.WindowDurationMins != nil {
		d := *w.WindowDurationMins
		if math.IsNaN(d) || math.IsInf(d, 0) || d != math.Trunc(d) || d < 0 {
			return false
		}
	}
	if w.ResetsAt != nil && (math.IsNaN(*w.ResetsAt) || math.IsInf(*w.ResetsAt, 0)) {
		return false
	}
	return true
}

// AccountUsageGroup is one named model group of a limit
// (AccountUsageGroup, MAX_USAGE_GROUPS caps groups and models alike).
type AccountUsageGroup struct {
	Name      string              `json:"name"`
	Models    []string            `json:"models"`
	Primary   *AccountUsageWindow `json:"primary"`
	Secondary *AccountUsageWindow `json:"secondary"`
}

func (g AccountUsageGroup) valid() bool {
	if !usageExtBoundedID(g.Name) || len(g.Models) > usageExtMaxGroups {
		return false
	}
	for _, model := range g.Models {
		if !usageExtBoundedID(model) {
			return false
		}
	}
	return g.Primary.valid() && g.Secondary.valid()
}

// AccountUsageLimit is one provider limit row. Primary/Secondary render
// null when the provider reported no window; the projection fields
// (Tertiary, Groups, ReadFailedReason) are omitted when absent, and
// ReadFailed only renders when true (Bun readFailed is `true`-only).
type AccountUsageLimit struct {
	ID               string              `json:"id"`
	AccountID        *string             `json:"accountId,omitempty"`
	Primary          *AccountUsageWindow `json:"primary"`
	Secondary        *AccountUsageWindow `json:"secondary"`
	Tertiary         *AccountUsageWindow `json:"tertiary,omitempty"`
	Groups           []AccountUsageGroup `json:"groups,omitempty"`
	SharedQuotaWith  *string             `json:"sharedQuotaWith,omitempty"`
	CreditsAvailable *bool               `json:"creditsAvailable,omitempty"`
	ReadFailed       bool                `json:"readFailed,omitempty"`
	ReadFailedReason *string             `json:"readFailedReason,omitempty"`
}

func (l AccountUsageLimit) valid() bool {
	if !usageExtBoundedID(l.ID) {
		return false
	}
	if l.AccountID != nil && !IsValidUsageCreditAccountID(*l.AccountID) {
		return false
	}
	if !l.Primary.valid() || !l.Secondary.valid() || !l.Tertiary.valid() {
		return false
	}
	if len(l.Groups) > usageExtMaxGroups {
		return false
	}
	for _, group := range l.Groups {
		if !group.valid() {
			return false
		}
	}
	if l.SharedQuotaWith != nil && !IsValidUsageProviderID(*l.SharedQuotaWith) {
		return false
	}
	// isAccountUsage: a reason is only valid beside readFailed=true.
	if l.ReadFailedReason != nil &&
		(!l.ReadFailed || *l.ReadFailedReason != UsageReadFailedReasonAccountVerification) {
		return false
	}
	return true
}

// AccountUsage is the {limits} snapshot of GET /v1/agents/usage and
// GET /v1/agents/{id}/usage (and of usage-changed events).
type AccountUsage struct {
	Limits []AccountUsageLimit `json:"limits"`
}

func usageExtBoundedID(value string) bool {
	return value != "" && utf16Len(value) <= usageExtIdentifierMaxUTF16
}

// sanitizeAccountUsage returns the wire-honest form of a producer
// snapshot: limits failing the contract validator are dropped (the
// codec would reject the whole payload) and Limits is non-nil so the
// wire renders [] instead of null. Group model lists render [] not
// null. Dropped readFailed rows here are invalid rows, not the
// capability filter (see UsageWithoutReadFailed).
func sanitizeAccountUsage(usage AccountUsage) AccountUsage {
	out := AccountUsage{Limits: make([]AccountUsageLimit, 0, len(usage.Limits))}
	for _, limit := range usage.Limits {
		if !limit.valid() {
			continue
		}
		for i := range limit.Groups {
			if limit.Groups[i].Models == nil {
				limit.Groups[i].Models = []string{}
			}
		}
		out.Limits = append(out.Limits, limit)
	}
	return out
}

// UsageWithoutReadFailed is usage-read-failed-v1.ts
// usageWithoutReadFailed: the capability-off form — readFailed rows
// are filtered out wholesale.
func UsageWithoutReadFailed(usage AccountUsage) AccountUsage {
	hasFailed := false
	for _, limit := range usage.Limits {
		if limit.ReadFailed {
			hasFailed = true
			break
		}
	}
	if !hasFailed {
		return usage
	}
	out := AccountUsage{Limits: make([]AccountUsageLimit, 0, len(usage.Limits))}
	for _, limit := range usage.Limits {
		if !limit.ReadFailed {
			out.Limits = append(out.Limits, limit)
		}
	}
	return out
}

// UsageEventWithoutReadFailed is usageEventWithoutReadFailed: the
// capability-off event form. send=false means the event is suppressed
// entirely (every limit was readFailed).
func UsageEventWithoutReadFailed(usage AccountUsage) (sent AccountUsage, send bool) {
	sent = UsageWithoutReadFailed(usage)
	if len(sent.Limits) == 0 && len(usage.Limits) > 0 {
		return AccountUsage{}, false
	}
	return sent, true
}

// stripUsageExtProjections removes the v1 projection fields from
// every limit (the wire a client without the capabilities gets).
func stripUsageExtProjections(usage AccountUsage) AccountUsage {
	out := AccountUsage{Limits: make([]AccountUsageLimit, len(usage.Limits))}
	copy(out.Limits, usage.Limits)
	for i := range out.Limits {
		out.Limits[i].Tertiary = nil
		out.Limits[i].Groups = nil
		out.Limits[i].ReadFailedReason = nil
	}
	return UsageWithoutReadFailed(out)
}

// ReadFailedUsageLimit builds the readFailed limit row
// (account-usage.ts readFailedUsageLimit): null windows, readFailed
// true, and the reason when the failure carries one.
func ReadFailedUsageLimit(id string, reason *string) AccountUsageLimit {
	return AccountUsageLimit{ID: id, ReadFailed: true, ReadFailedReason: reason}
}

// --- creditsOf (route-usage-credits.ts) --------------------------------------

// CreditsOfLimits derives usage-credits rows from snapshot limits,
// exactly Bun creditsOf: a row exists only where creditsAvailable is
// defined; provider is the limit id; accountId defaults to "default".
// includeAccounts=false keeps sign-in rows only (accountId absent) —
// the member-visible half; account rows are admin-only in Bun and the
// caller owns that gate.
func CreditsOfLimits(limits []AccountUsageLimit, includeAccounts bool) []UsageCreditAccount {
	out := make([]UsageCreditAccount, 0, len(limits))
	for _, limit := range limits {
		if limit.CreditsAvailable == nil {
			continue
		}
		accountID := "default"
		if limit.AccountID != nil {
			if !includeAccounts {
				continue
			}
			accountID = *limit.AccountID
		}
		out = append(out, UsageCreditAccount{
			Provider:  limit.ID,
			AccountID: accountID,
			Available: *limit.CreditsAvailable,
		})
	}
	return out
}

// UsageCreditsFuncFromSnapshot adapts an AccountUsage snapshot seam
// into the usage-credits producer seam (UsageCreditsFunc), applying
// creditsOf. Wire it as UsageCreditsDeps.Credits for
// usage-credits-v1; the route's own sanitizer still applies.
func UsageCreditsFuncFromSnapshot(snapshot UsageExtSnapshotFunc, includeAccounts bool) UsageCreditsFunc {
	return func(ctx context.Context) ([]UsageCreditAccount, error) {
		if snapshot == nil {
			return []UsageCreditAccount{}, nil
		}
		usage, err := snapshot(ctx)
		if err != nil {
			return nil, err
		}
		return CreditsOfLimits(sanitizeAccountUsage(usage).Limits, includeAccounts), nil
	}
}

// --- snapshot normalization (account-usage.ts + opencode-usage.ts) -----------

func usageExtFiniteNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func usageExtRecord(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok
}

// usageExtNormalizeWindow is normalizeUsageWindow: a window with a
// non-finite usedPercent is no window (null); percent clamps 0..100.
func usageExtNormalizeWindow(value any) *AccountUsageWindow {
	record, ok := usageExtRecord(value)
	if !ok {
		return nil
	}
	percent, ok := usageExtFiniteNumber(record["usedPercent"])
	if !ok {
		return nil
	}
	clamped := math.Max(0, math.Min(100, percent))
	window := &AccountUsageWindow{UsedPercent: clamped}
	if duration, ok := usageExtFiniteNumber(record["windowDurationMins"]); ok {
		window.WindowDurationMins = &duration
	}
	if resetsAt, ok := usageExtFiniteNumber(record["resetsAt"]); ok {
		window.ResetsAt = &resetsAt
	}
	return window
}

func usageExtNormalizeGroup(value any) AccountUsageGroup {
	record, _ := usageExtRecord(value)
	group := AccountUsageGroup{Models: []string{}}
	if record == nil {
		return group
	}
	if name, ok := record["name"].(string); ok {
		group.Name = truncateUTF16(name, usageExtIdentifierMaxUTF16)
	}
	if models, ok := record["models"].([]any); ok {
		for _, model := range models {
			if len(group.Models) >= usageExtMaxGroups {
				break
			}
			if text, ok := model.(string); ok {
				group.Models = append(group.Models, truncateUTF16(text, usageExtIdentifierMaxUTF16))
			}
		}
	}
	group.Primary = usageExtNormalizeWindow(record["primary"])
	group.Secondary = usageExtNormalizeWindow(record["secondary"])
	return group
}

type usageExtLimitEntry struct {
	id    string
	limit map[string]any
}

func usageExtLimitID(record map[string]any, fallback string) string {
	if recorded, ok := record["limitId"].(string); ok {
		return recorded
	}
	return fallback
}

func usageExtNormalizeLimit(id string, limit map[string]any) AccountUsageLimit {
	out := AccountUsageLimit{
		ID:        usageExtLimitID(limit, id),
		Primary:   usageExtNormalizeWindow(limit["primary"]),
		Secondary: usageExtNormalizeWindow(limit["secondary"]),
	}
	// creditsAvailable: present credits (even null) defines it;
	// available defaults false unless a boolean says otherwise
	// (limit.credits?.available ?? false).
	if raw, present := limit["credits"]; present {
		available := false
		if record, ok := usageExtRecord(raw); ok {
			if flag, ok := record["available"].(bool); ok {
				available = flag
			}
		}
		out.CreditsAvailable = &available
	}
	return out
}

func usageExtSelectModelLimits(entries []usageExtLimitEntry, fallback *usageExtLimitEntry, model string) []usageExtLimitEntry {
	normalized := strings.ToLower(strings.TrimSpace(model))
	var specific []usageExtLimitEntry
	for _, entry := range entries {
		for _, key := range []string{"limitName", "normalModelSlug"} {
			if candidate, ok := entry.limit[key].(string); ok &&
				strings.ToLower(strings.TrimSpace(candidate)) == normalized {
				specific = append(specific, entry)
				break
			}
		}
	}
	if len(specific) > 0 {
		return specific
	}
	if fallback != nil {
		return []usageExtLimitEntry{*fallback}
	}
	var codex []usageExtLimitEntry
	for _, entry := range entries {
		if entry.id == "codex" || usageExtLimitID(entry.limit, entry.id) == "codex" {
			codex = append(codex, entry)
		}
	}
	return codex
}

// NormalizeAccountUsage is account-usage.ts normalizeAccountUsage
// over a decoded rateLimits result (any): rateLimits (fallback
// entry, limitId or "codex"), rateLimitsByLimitId, groups,
// sharedQuotaWith and tertiary attach to a single-limit snapshot;
// with model set, selectModelRateLimits picks the matching entries.
// JSON object key order is lost in Go maps, so byLimitId entries are
// iterated in sorted-key order for determinism (the single-entry
// opencode result is unaffected).
func NormalizeAccountUsage(rateLimits any, model string) AccountUsage {
	record, _ := usageExtRecord(rateLimits)
	usage := AccountUsage{Limits: []AccountUsageLimit{}}
	if record == nil {
		return usage
	}
	var entries []usageExtLimitEntry
	if byID, ok := usageExtRecord(record["rateLimitsByLimitId"]); ok {
		keys := make([]string, 0, len(byID))
		for key := range byID {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if byID[key] == nil {
				continue
			}
			if limit, ok := usageExtRecord(byID[key]); ok {
				entries = append(entries, usageExtLimitEntry{id: key, limit: limit})
			}
		}
	}
	var fallback *usageExtLimitEntry
	if limit, ok := usageExtRecord(record["rateLimits"]); ok {
		fallback = &usageExtLimitEntry{id: usageExtLimitID(limit, "codex"), limit: limit}
	}
	var selected []usageExtLimitEntry
	switch {
	case model != "":
		selected = usageExtSelectModelLimits(entries, fallback, model)
	case fallback != nil:
		selected = []usageExtLimitEntry{*fallback}
	default:
		selected = entries
	}
	for _, entry := range selected {
		usage.Limits = append(usage.Limits, usageExtNormalizeLimit(entry.id, entry.limit))
	}
	if rawGroups, ok := record["groups"].([]any); ok && len(usage.Limits) == 1 {
		groups := make([]AccountUsageGroup, 0, len(rawGroups))
		for _, raw := range rawGroups {
			if len(groups) >= usageExtMaxGroups {
				break
			}
			groups = append(groups, usageExtNormalizeGroup(raw))
		}
		if len(groups) > 0 {
			usage.Limits[0].Groups = groups
		}
	}
	if len(usage.Limits) == 1 {
		if shared, ok := record["sharedQuotaWith"].(string); ok {
			usage.Limits[0].SharedQuotaWith = &shared
		}
		if tertiary := usageExtNormalizeWindow(record["tertiary"]); tertiary != nil {
			usage.Limits[0].Tertiary = tertiary
		}
	}
	return usage
}

// usageExtBindingWindow is protocol.ts bindingWindow (weekly,
// monthly): both full -> the later reset wins (nil reset = infinite);
// otherwise the higher percent (ties to weekly).
func usageExtBindingWindow(weekly, monthly *AccountUsageWindow) *AccountUsageWindow {
	if weekly.UsedPercent >= 100 && monthly.UsedPercent >= 100 {
		weeklyReset := math.Inf(1)
		if weekly.ResetsAt != nil {
			weeklyReset = *weekly.ResetsAt
		}
		monthlyReset := math.Inf(1)
		if monthly.ResetsAt != nil {
			monthlyReset = *monthly.ResetsAt
		}
		if monthlyReset >= weeklyReset {
			return monthly
		}
		return weekly
	}
	if monthly.UsedPercent > weekly.UsedPercent {
		return monthly
	}
	return weekly
}

// OpenCodeGoUsage is opencode-usage.ts openCodeGoRateLimits over a
// decoded GET https://opencode.ai/zen/go/v1/usage body: rolling
// (300m) is primary, the binding of weekly (10080m) and monthly
// (43200m) is secondary, the other is tertiary. Percent clamps
// 0..100; resetsAt is an RFC3339 string (Date.parse in Bun; Go ports
// RFC3339/RFC3339Nano only) rendered as epoch seconds or null. No
// usable window answers the empty snapshot (Bun NO_USAGE).
func OpenCodeGoUsage(body any) AccountUsage {
	empty := AccountUsage{Limits: []AccountUsageLimit{}}
	record, _ := usageExtRecord(body)
	if record == nil {
		return empty
	}
	usage, _ := usageExtRecord(record["usage"])
	if usage == nil {
		return empty
	}
	window := func(key string, durationMins float64) *AccountUsageWindow {
		raw, _ := usageExtRecord(usage[key])
		if raw == nil {
			return nil
		}
		percent, ok := usageExtFiniteNumber(raw["percent"])
		if !ok {
			return nil
		}
		out := &AccountUsageWindow{
			UsedPercent:        math.Max(0, math.Min(100, percent)),
			WindowDurationMins: &durationMins,
		}
		if resetsAt, ok := raw["resetsAt"].(string); ok {
			if parsed, err := time.Parse(time.RFC3339Nano, resetsAt); err == nil {
				epoch := float64(parsed.UnixMilli()) / 1000
				out.ResetsAt = &epoch
			}
		}
		return out
	}
	rolling := window("rolling", 300)
	weekly := window("weekly", 10080)
	monthly := window("monthly", 43200)
	var secondary *AccountUsageWindow
	if weekly != nil && monthly != nil {
		secondary = usageExtBindingWindow(weekly, monthly)
	} else if weekly != nil {
		secondary = weekly
	} else {
		secondary = monthly
	}
	if rolling == nil && secondary == nil {
		return empty
	}
	limit := AccountUsageLimit{ID: "opencode", Primary: rolling, Secondary: secondary}
	if weekly != nil && monthly != nil {
		if secondary == weekly {
			limit.Tertiary = monthly
		} else {
			limit.Tertiary = weekly
		}
	}
	return AccountUsage{Limits: []AccountUsageLimit{limit}}
}

// --- side-projection ports (map-based, codecs' withX) ------------------------

func usageExtCopyRecord(record map[string]any) map[string]any {
	out := make(map[string]any, len(record))
	for key, value := range record {
		out[key] = value
	}
	return out
}

// usageExtInvalidWindow reports whether a decoded window value is a
// valid AccountUsageWindow (isAccountUsageWindow).
func usageExtWindowValid(value any) bool {
	record, ok := usageExtRecord(value)
	if !ok {
		return false
	}
	percent, has := record["usedPercent"]
	if !has {
		return false
	}
	if _, ok := usageExtFiniteNumber(percent); !ok {
		return false
	}
	duration, has := record["windowDurationMins"]
	if !has {
		return false
	}
	if duration != nil {
		d, ok := usageExtFiniteNumber(duration)
		if !ok || d != math.Trunc(d) || d < 0 {
			return false
		}
	}
	resetsAt, has := record["resetsAt"]
	if !has {
		return false
	}
	if resetsAt != nil {
		if _, ok := usageExtFiniteNumber(resetsAt); !ok {
			return false
		}
	}
	return true
}

// usageExtPickWindow is the codecs' v1Window: null stays null, a
// valid window renders {usedPercent, windowDurationMins, resetsAt}.
func usageExtPickWindow(value any) (any, bool) {
	if value == nil {
		return nil, true
	}
	if !usageExtWindowValid(value) {
		return nil, false
	}
	record, _ := usageExtRecord(value)
	return map[string]any{
		"usedPercent":        record["usedPercent"],
		"windowDurationMins": record["windowDurationMins"],
		"resetsAt":           record["resetsAt"],
	}, true
}

// usageExtGroupValid is isAccountUsageGroup over decoded JSON.
func usageExtGroupValid(value any) bool {
	record, ok := usageExtRecord(value)
	if !ok {
		return false
	}
	name, ok := record["name"].(string)
	if !ok || !usageExtBoundedID(name) {
		return false
	}
	models, ok := record["models"].([]any)
	if !ok || len(models) > usageExtMaxGroups {
		return false
	}
	for _, model := range models {
		text, ok := model.(string)
		if !ok || !usageExtBoundedID(text) {
			return false
		}
	}
	for _, key := range []string{"primary", "secondary"} {
		window, has := record[key]
		if !has {
			return false
		}
		if window != nil && !usageExtWindowValid(window) {
			return false
		}
	}
	return true
}

// usageExtV1Groups is usage-groups-v1.ts v1Groups: null when the
// value is not a valid groups array (<= 16 valid groups).
func usageExtV1Groups(value any) ([]any, bool) {
	raw, ok := value.([]any)
	if !ok || len(raw) > usageExtMaxGroups {
		return nil, false
	}
	out := make([]any, 0, len(raw))
	for _, item := range raw {
		if !usageExtGroupValid(item) {
			return nil, false
		}
		record, _ := usageExtRecord(item)
		primary, _ := usageExtPickWindow(record["primary"])
		secondary, _ := usageExtPickWindow(record["secondary"])
		models := make([]any, 0)
		if list, ok := record["models"].([]any); ok {
			models = append(models, list...)
		}
		out = append(out, map[string]any{
			"name":      record["name"],
			"models":    models,
			"primary":   primary,
			"secondary": secondary,
		})
	}
	return out, true
}

// usageExtWithLimitField applies one limits[] field projection,
// mirroring the codecs' shared loop: projected limits align with
// source limits by index; a row is skipped unless both are records,
// the source carries the field, and the ids match. attach returns
// the merged row (handled=true) or false to leave the row alone;
// unhandled with sending=false is the codec's throw (message).
func usageExtWithLimitField(projected, source any, sending bool, field, message string, attach func(limit, from map[string]any) (map[string]any, bool)) (any, error) {
	projectedRecord, ok := usageExtRecord(projected)
	if !ok {
		return projected, nil
	}
	projectedLimits, ok := projectedRecord["limits"].([]any)
	if !ok {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	sourceLimits, ok := sourceRecord["limits"].([]any)
	if !ok {
		return projected, nil
	}
	out := usageExtCopyRecord(projectedRecord)
	limits := make([]any, len(projectedLimits))
	copy(limits, projectedLimits)
	for i, item := range projectedLimits {
		limit, ok := usageExtRecord(item)
		if !ok || i >= len(sourceLimits) {
			continue
		}
		from, ok := usageExtRecord(sourceLimits[i])
		if !ok {
			continue
		}
		if _, present := from[field]; !present {
			continue
		}
		projectedID, projectedHas := limit["id"]
		sourceID, sourceHas := from["id"]
		sameID := projectedHas == sourceHas
		if sameID && projectedHas {
			// Ids are strings on the wire; a non-string id never
			// matches (and comparing decoded slices/maps would panic).
			projectedText, projectedOK := projectedID.(string)
			sourceText, sourceOK := sourceID.(string)
			sameID = projectedOK && sourceOK && projectedText == sourceText
		}
		if !sameID {
			continue
		}
		merged, handled := attach(limit, from)
		if handled {
			limits[i] = merged
			continue
		}
		if !sending {
			return nil, errInvalid(message)
		}
	}
	out["limits"] = limits
	return out, nil
}

// WithUsageGroups is usage-groups-v1.ts withUsageGroups.
func WithUsageGroups(projected, source any, sending bool) (any, error) {
	return usageExtWithLimitField(projected, source, sending, "groups", "Invalid usage groups.",
		func(limit, from map[string]any) (map[string]any, bool) {
			groups, ok := usageExtV1Groups(from["groups"])
			if !ok {
				return nil, false
			}
			merged := usageExtCopyRecord(limit)
			merged["groups"] = groups
			return merged, true
		})
}

// WithUsageEventGroups is withUsageEventGroups (usage-changed events).
func WithUsageEventGroups(projected, source any, sending bool) (any, error) {
	record, ok := usageExtRecord(projected)
	if !ok || record["type"] != "usage-changed" {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	usageValue, present := record["usage"]
	if !present {
		return projected, nil
	}
	projectedUsage, err := WithUsageGroups(usageValue, sourceRecord["usage"], sending)
	if err != nil {
		return nil, err
	}
	out := usageExtCopyRecord(record)
	out["usage"] = projectedUsage
	return out, nil
}

// WithUsageTertiary is usage-tertiary-v1.ts withUsageTertiary.
func WithUsageTertiary(projected, source any, sending bool) (any, error) {
	return usageExtWithLimitField(projected, source, sending, "tertiary", "Invalid usage window.",
		func(limit, from map[string]any) (map[string]any, bool) {
			tertiary, ok := usageExtPickWindow(from["tertiary"])
			if !ok || tertiary == nil {
				return nil, false
			}
			merged := usageExtCopyRecord(limit)
			merged["tertiary"] = tertiary
			return merged, true
		})
}

// WithUsageEventTertiary is withUsageEventTertiary.
func WithUsageEventTertiary(projected, source any, sending bool) (any, error) {
	record, ok := usageExtRecord(projected)
	if !ok || record["type"] != "usage-changed" {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	usageValue, present := record["usage"]
	if !present {
		return projected, nil
	}
	projectedUsage, err := WithUsageTertiary(usageValue, sourceRecord["usage"], sending)
	if err != nil {
		return nil, err
	}
	out := usageExtCopyRecord(record)
	out["usage"] = projectedUsage
	return out, nil
}

// WithUsageReadFailed is usage-read-failed-v1.ts withUsageReadFailed:
// readFailed=true attaches only beside null primary/secondary.
func WithUsageReadFailed(projected, source any, sending bool) (any, error) {
	return usageExtWithLimitField(projected, source, sending, "readFailed", "Invalid usage read state.",
		func(limit, from map[string]any) (map[string]any, bool) {
			if from["readFailed"] != true {
				return nil, false
			}
			primary, primaryOK := limit["primary"]
			secondary, secondaryOK := limit["secondary"]
			if !primaryOK || !secondaryOK || primary != nil || secondary != nil {
				return nil, false
			}
			merged := usageExtCopyRecord(limit)
			merged["readFailed"] = true
			return merged, true
		})
}

// WithUsageEventReadFailed is withUsageEventReadFailed.
func WithUsageEventReadFailed(projected, source any, sending bool) (any, error) {
	record, ok := usageExtRecord(projected)
	if !ok || record["type"] != "usage-changed" {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	usageValue, present := record["usage"]
	if !present {
		return projected, nil
	}
	projectedUsage, err := WithUsageReadFailed(usageValue, sourceRecord["usage"], sending)
	if err != nil {
		return nil, err
	}
	out := usageExtCopyRecord(record)
	out["usage"] = projectedUsage
	return out, nil
}

// WithUsageReadFailedReason is usage-read-failed-reason-v1.ts
// withUsageReadFailedReason: the reason attaches only to rows the
// readFailed projection already marked, and only when valid. It
// never throws (no sending mode in the codec).
func WithUsageReadFailedReason(projected, source any) (any, error) {
	return usageExtWithLimitField(projected, source, true, "readFailedReason", "",
		func(limit, from map[string]any) (map[string]any, bool) {
			if limit["readFailed"] != true {
				return nil, false
			}
			reason, ok := from["readFailedReason"].(string)
			if !ok || reason != UsageReadFailedReasonAccountVerification {
				return nil, false
			}
			merged := usageExtCopyRecord(limit)
			merged["readFailedReason"] = reason
			return merged, true
		})
}

// WithUsageEventReadFailedReason is withUsageEventReadFailedReason.
func WithUsageEventReadFailedReason(projected, source any) (any, error) {
	record, ok := usageExtRecord(projected)
	if !ok || record["type"] != "usage-changed" {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	usageValue, present := record["usage"]
	if !present {
		return projected, nil
	}
	projectedUsage, err := WithUsageReadFailedReason(usageValue, sourceRecord["usage"])
	if err != nil {
		return nil, err
	}
	out := usageExtCopyRecord(record)
	out["usage"] = projectedUsage
	return out, nil
}

// --- context-usage-v1 --------------------------------------------------------

// Context category names (CONTEXT_USAGE_V1_CATEGORIES).
var usageExtContextCategories = map[string]bool{
	"systemPrompt": true,
	"memoryFiles":  true,
	"tools":        true,
	"skills":       true,
	"toolResults":  true,
	"messages":     true,
	"other":        true,
}

var usageExtContextStateKeys = []string{"botId", "threadId", "usage", "compaction"}
var usageExtContextUsageKeys = []string{"usedTokens", "windowTokens", "autoCompactAt", "nativeManaged", "estimated"}
var usageExtContextCategoryKeys = []string{"category", "tokens"}
var usageExtCompactionKeys = []string{"id", "startedAt", "status", "beforeTokens", "afterTokens", "expectedMs", "reason"}

// ContextUsageCategory is one context-usage-v1 category row.
type ContextUsageCategory struct {
	Category string  `json:"category"`
	Tokens   float64 `json:"tokens"`
}

// ContextUsage is the usage half of a context state (null renders
// null). AutoCompactAt is null or a fraction in [0,1].
type ContextUsage struct {
	UsedTokens    float64                `json:"usedTokens"`
	WindowTokens  float64                `json:"windowTokens"`
	AutoCompactAt *float64               `json:"autoCompactAt"`
	NativeManaged bool                   `json:"nativeManaged"`
	Estimated     *bool                  `json:"estimated,omitempty"`
	Categories    []ContextUsageCategory `json:"categories,omitempty"`
}

// ContextCompaction is the compaction half of a context state.
type ContextCompaction struct {
	ID           string   `json:"id"`
	StartedAt    float64  `json:"startedAt"`
	Status       string   `json:"status"` // running | completed | failed
	BeforeTokens *float64 `json:"beforeTokens,omitempty"`
	AfterTokens  *float64 `json:"afterTokens,omitempty"`
	ExpectedMs   *float64 `json:"expectedMs,omitempty"`
	Reason       *string  `json:"reason,omitempty"` // cacheExpiry only on the wire
}

// ContextState is one typed context-usage-v1 state (botId wire key).
type ContextState struct {
	BotID      string             `json:"botId"`
	ThreadID   string             `json:"threadId"`
	Usage      *ContextUsage      `json:"usage"`
	Compaction *ContextCompaction `json:"compaction"`
}

func usageExtIsCount(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

// Valid reports whether the state passes isV1ContextState
// (context-usage-v1.ts) in typed form.
func (s ContextState) Valid() bool {
	if !usageExtBoundedID(s.BotID) || !usageExtBoundedID(s.ThreadID) {
		return false
	}
	if s.Usage != nil {
		u := s.Usage
		if !usageExtIsCount(u.UsedTokens) || !usageExtIsCount(u.WindowTokens) || u.WindowTokens <= 0 {
			return false
		}
		// autoCompactAt is a required key (null or a fraction); a
		// Go nil renders null, which the codec accepts.
		if u.AutoCompactAt != nil && (!usageExtIsCount(*u.AutoCompactAt) || *u.AutoCompactAt > 1) {
			return false
		}
		seen := make(map[string]bool, len(u.Categories))
		for _, category := range u.Categories {
			if seen[category.Category] || !usageExtIsCount(category.Tokens) {
				return false
			}
			seen[category.Category] = true
		}
	}
	if s.Compaction != nil {
		c := s.Compaction
		if !usageExtBoundedID(c.ID) || !usageExtIsCount(c.StartedAt) {
			return false
		}
		switch c.Status {
		case "running", "completed", "failed":
		default:
			return false
		}
		for _, optional := range []*float64{c.BeforeTokens, c.AfterTokens, c.ExpectedMs} {
			if optional != nil && !usageExtIsCount(*optional) {
				return false
			}
		}
	}
	return true
}

func usageExtPickKeys(record map[string]any, keys []string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, present := record[key]; present {
			out[key] = value
		}
	}
	return out
}

// usageExtV1Usage is context-usage-v1.ts v1Usage.
func usageExtV1Usage(value any) any {
	record, ok := usageExtRecord(value)
	if !ok {
		return value
	}
	picked := usageExtPickKeys(record, usageExtContextUsageKeys)
	categories, present := record["categories"]
	if !present {
		return picked
	}
	list, isList := categories.([]any)
	if !isList {
		picked["categories"] = categories
		return picked
	}
	filtered := make([]any, 0, len(list))
	for _, row := range list {
		rowRecord, isRecord := usageExtRecord(row)
		if !isRecord {
			filtered = append(filtered, row)
			continue
		}
		category, isString := rowRecord["category"].(string)
		if !isString || usageExtContextCategories[category] {
			filtered = append(filtered, usageExtPickKeys(rowRecord, usageExtContextCategoryKeys))
		}
	}
	picked["categories"] = filtered
	return picked
}

// usageExtV1Compaction is v1Compaction (unknown reasons dropped).
func usageExtV1Compaction(value any) any {
	record, ok := usageExtRecord(value)
	if !ok {
		return value
	}
	picked := usageExtPickKeys(record, usageExtCompactionKeys)
	if reason, present := picked["reason"]; present && reason != "cacheExpiry" {
		delete(picked, "reason")
	}
	return picked
}

func usageExtContextCount(value any) bool {
	number, ok := usageExtFiniteNumber(value)
	return ok && number >= 0
}

// usageExtV1ContextStateMap is isV1ContextState over decoded JSON.
func usageExtV1ContextStateMap(value any) bool {
	record, ok := usageExtRecord(value)
	if !ok {
		return false
	}
	for _, key := range []string{"botId", "threadId"} {
		id, ok := record[key].(string)
		if !ok || !usageExtBoundedID(id) {
			return false
		}
	}
	usageValue, usageOK := record["usage"]
	if !usageOK {
		return false
	}
	if usageValue != nil {
		usage, ok := usageExtRecord(usageValue)
		if !ok || !usageExtContextCount(usage["usedTokens"]) {
			return false
		}
		window, ok := usageExtFiniteNumber(usage["windowTokens"])
		if !ok || window < 0 || window <= 0 {
			return false
		}
		if _, isBool := usage["nativeManaged"].(bool); !isBool {
			return false
		}
		if estimated, present := usage["estimated"]; present {
			if _, isBool := estimated.(bool); !isBool {
				return false
			}
		}
		autoCompactAt, has := usage["autoCompactAt"]
		if !has {
			return false
		}
		if autoCompactAt != nil {
			fraction, ok := usageExtFiniteNumber(autoCompactAt)
			if !ok || fraction < 0 || fraction > 1 {
				return false
			}
		}
		if categories, present := usage["categories"]; present {
			list, isList := categories.([]any)
			if !isList {
				return false
			}
			seen := make(map[string]bool, len(list))
			for _, row := range list {
				rowRecord, isRecord := usageExtRecord(row)
				var key string
				if isRecord {
					key = fmt.Sprintf("%T:%v", rowRecord["category"], rowRecord["category"])
				} else {
					key = "null"
				}
				if seen[key] {
					return false
				}
				seen[key] = true
				if !isRecord || !usageExtContextCount(rowRecord["tokens"]) {
					return false
				}
			}
		}
	}
	compactionValue, compactionOK := record["compaction"]
	if !compactionOK {
		return false
	}
	if compactionValue != nil {
		compaction, ok := usageExtRecord(compactionValue)
		if !ok {
			return false
		}
		id, ok := compaction["id"].(string)
		if !ok || !usageExtBoundedID(id) {
			return false
		}
		if !usageExtContextCount(compaction["startedAt"]) {
			return false
		}
		switch compaction["status"] {
		case "running", "completed", "failed":
		default:
			return false
		}
		for _, key := range []string{"beforeTokens", "afterTokens", "expectedMs"} {
			if optional, present := compaction[key]; present && !usageExtContextCount(optional) {
				return false
			}
		}
	}
	return true
}

// usageExtV1ContextStates is v1ContextStates: source must be an
// array; states pick the v1 keys; sending mode drops invalid states,
// receiving mode keeps them (the caller then surfaces the error).
func usageExtV1ContextStates(states any, sending bool) ([]any, error) {
	list, ok := states.([]any)
	if !ok {
		return nil, errInvalid("Invalid context states.")
	}
	projected := make([]any, 0, len(list))
	for _, item := range list {
		record, isRecord := usageExtRecord(item)
		if !isRecord {
			projected = append(projected, item)
			continue
		}
		picked := usageExtPickKeys(record, usageExtContextStateKeys)
		if usage, present := record["usage"]; present {
			picked["usage"] = usageExtV1Usage(usage)
		}
		if compaction, present := record["compaction"]; present {
			picked["compaction"] = usageExtV1Compaction(compaction)
		}
		projected = append(projected, picked)
	}
	if !sending {
		return projected, nil
	}
	filtered := make([]any, 0, len(projected))
	for _, item := range projected {
		if usageExtV1ContextStateMap(item) {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

// WithRuntimeSnapshotContextUsage is context-usage-v1.ts
// withRuntimeSnapshotContextUsage. The caller owns the runtime-
// snapshot event (this host emits none yet); the projection is what
// a future emitter applies before sending.
func WithRuntimeSnapshotContextUsage(projected, source any, sending bool) (any, error) {
	projectedRecord, ok := usageExtRecord(projected)
	if !ok || projectedRecord["type"] != "runtime-snapshot" {
		return projected, nil
	}
	sourceRecord, ok := usageExtRecord(source)
	if !ok {
		return projected, nil
	}
	snapshot, ok := usageExtRecord(projectedRecord["snapshot"])
	if !ok {
		return projected, nil
	}
	fromSnapshot, ok := usageExtRecord(sourceRecord["snapshot"])
	if !ok {
		return projected, nil
	}
	result := usageExtCopyRecord(snapshot)
	if states, present := fromSnapshot["contextStates"]; present {
		projectedStates, err := usageExtV1ContextStates(states, sending)
		if err != nil {
			return nil, err
		}
		result["contextStates"] = projectedStates
	}
	if states, present := fromSnapshot["threadContextStates"]; present {
		projectedStates, err := usageExtV1ContextStates(states, sending)
		if err != nil {
			return nil, err
		}
		result["threadContextStates"] = projectedStates
	}
	out := usageExtCopyRecord(projectedRecord)
	out["snapshot"] = result
	return out, nil
}

// --- bare credit events ------------------------------------------------------

// Event type names (openbot-credits-events-v1.ts, usage-credits-v1.ts).
const (
	EventOpenBotCreditsChanged = "openbot-credits-changed"
	EventUsageCreditsChanged   = "usage-credits-changed"
)

// OpenBotCreditsChangedEvent is the openbot-credits-events-v1 event:
// exactly {type}. No producer fires it in this host yet (see header).
type OpenBotCreditsChangedEvent struct {
	Type string `json:"type"`
}

// NewOpenBotCreditsChangedEvent builds the bare event.
func NewOpenBotCreditsChangedEvent() OpenBotCreditsChangedEvent {
	return OpenBotCreditsChangedEvent{Type: EventOpenBotCreditsChanged}
}

// ParseOpenBotCreditsChangedEvent mirrors openBotCreditsEvent: a
// record whose type is openbot-credits-changed parses to the bare
// event (extra keys dropped, as the codec returns only {type}).
func ParseOpenBotCreditsChangedEvent(data []byte) (OpenBotCreditsChangedEvent, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return OpenBotCreditsChangedEvent{}, errInvalid("openbot credits event is not valid JSON")
	}
	record, ok := usageExtRecord(raw)
	if !ok || record["type"] != EventOpenBotCreditsChanged {
		return OpenBotCreditsChangedEvent{}, errInvalid("unknown openbot credits event type")
	}
	return NewOpenBotCreditsChangedEvent(), nil
}

// UsageCreditsChangedEvent is the usage-credits-changed event half of
// usage-credits-v1: exactly {type}. Fires in Bun when a provider's
// creditsAvailable flips (ProviderRuntime #noteCredits); this host
// has no such producer yet.
type UsageCreditsChangedEvent struct {
	Type string `json:"type"`
}

// NewUsageCreditsChangedEvent builds the bare event.
func NewUsageCreditsChangedEvent() UsageCreditsChangedEvent {
	return UsageCreditsChangedEvent{Type: EventUsageCreditsChanged}
}

// ParseUsageCreditsChangedEvent mirrors usageCreditsEvent.
func ParseUsageCreditsChangedEvent(data []byte) (UsageCreditsChangedEvent, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return UsageCreditsChangedEvent{}, errInvalid("usage credits event is not valid JSON")
	}
	record, ok := usageExtRecord(raw)
	if !ok || record["type"] != EventUsageCreditsChanged {
		return UsageCreditsChangedEvent{}, errInvalid("unknown usage credits event type")
	}
	return NewUsageCreditsChangedEvent(), nil
}

// --- routes: GET /v1/agents/usage (+ scoped) ---------------------------------

// UsageExtSnapshotFunc is the AccountUsage producer seam (the Go
// analogue of ProviderRuntime.usage / AgentService.getUsage): it
// returns the full snapshot; route handlers own the Bun visibility
// split (global = sign-in rows only) and the capability gating.
type UsageExtSnapshotFunc func(ctx context.Context) (AccountUsage, error)

// UsageExtScopedSnapshotFunc is the per-agent snapshot seam
// (Bun getUsage(agentId): the agent's provider/account usage). Nil
// falls back to Snapshot.
type UsageExtScopedSnapshotFunc func(ctx context.Context, agentID string) (AccountUsage, error)

// UsageExtDeps is everything the usage routes need. Dir is userData
// (kept for parity with UsageCreditsDeps; the coordinator's snapshot
// reader discovers opencode credentials under its own data dir).
// Snapshot/SnapshotForAgent are the producer seams; both nil serves
// the honest empty snapshot and announces nothing.
type UsageExtDeps struct {
	Dir              string
	Snapshot         UsageExtSnapshotFunc
	SnapshotForAgent UsageExtScopedSnapshotFunc
}

// WithUsageExt appends the baseline usage routes (always: honest
// empty snapshot while unwired, like the usage-credits list) and
// announces the four limits[] projection capabilities ONLY when a
// snapshot seam is wired. context-usage-v1 and
// openbot-credits-events-v1 get unannounced empty manifest entries
// (their producers do not exist in this host — see the header).
// usage-credits-v1 and agent-usage-limit-v1 are owned by their
// existing lanes and are not re-registered here. Call it once at
// startup. It returns the capability names it announced.
func (r *Router) WithUsageExt(store Store, deps UsageExtDeps) []string {
	svc := &usageExtService{
		store:     store,
		deps:      deps,
		announced: deps.Snapshot != nil || deps.SnapshotForAgent != nil,
	}
	routes := []Route{
		{Method: "GET", Pattern: "/v1/agents/usage", Handler: svc.globalUsage},
		{Method: "GET", Pattern: "/v1/agents/{id}/usage", Handler: svc.scopedUsage},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	for _, name := range []string{
		UsageGroupsCapability,
		UsageTertiaryCapability,
		UsageReadFailedCapability,
		UsageReadFailedReasonCapability,
		ContextUsageCapability,
		OpenBotCreditsEventsCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	if !svc.announced {
		return nil
	}
	announced := []string{}
	for _, name := range []string{
		UsageGroupsCapability,
		UsageTertiaryCapability,
		UsageReadFailedCapability,
		UsageReadFailedReasonCapability,
	} {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	return announced
}

type usageExtService struct {
	store     Store
	deps      UsageExtDeps
	announced bool
}

func usageExtEmptyUsage() AccountUsage {
	return AccountUsage{Limits: []AccountUsageLimit{}}
}

// usageExtShape applies the host-level capability gate: with the
// projections announced the snapshot rides as-is; without, the wire
// is the capability-off form (readFailed rows gone, projection
// fields stripped).
func (s *usageExtService) usageExtShape(usage AccountUsage) AccountUsage {
	usage = sanitizeAccountUsage(usage)
	if s.announced {
		return usage
	}
	return stripUsageExtProjections(usage)
}

// globalUsage serves GET /v1/agents/usage -> {limits} (Bun
// route-agents.ts): sign-in rows only (accountId absent).
func (s *usageExtService) globalUsage(ctx context.Context, req Request) (Result, error) {
	if s.deps.Snapshot == nil {
		return Result{Status: 200, Body: usageExtEmptyUsage()}, nil
	}
	usage, err := s.deps.Snapshot(ctx)
	if err != nil {
		return Result{}, err
	}
	usage = s.usageExtShape(usage)
	signIns := AccountUsage{Limits: make([]AccountUsageLimit, 0, len(usage.Limits))}
	for _, limit := range usage.Limits {
		if limit.AccountID == nil {
			signIns.Limits = append(signIns.Limits, limit)
		}
	}
	return Result{Status: 200, Body: signIns}, nil
}

// scopedUsage serves GET /v1/agents/{id}/usage -> {limits} (Bun
// getUsage(agentId)): unknown agent answers 404 `agent_not_found`
// before any producer runs; the agent's snapshot rides unfiltered
// by sign-in visibility.
func (s *usageExtService) scopedUsage(ctx context.Context, req Request) (Result, error) {
	agentID := req.Params["id"]
	if !validIdentifier(agentID) {
		return Result{}, errInvalid("agentId is invalid")
	}
	if s.store != nil {
		_, found, err := s.store.Agent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, errAgentNotFound()
		}
	}
	var (
		usage AccountUsage
		err   error
	)
	switch {
	case s.deps.SnapshotForAgent != nil:
		usage, err = s.deps.SnapshotForAgent(ctx, agentID)
	case s.deps.Snapshot != nil:
		usage, err = s.deps.Snapshot(ctx)
	default:
		return Result{Status: 200, Body: usageExtEmptyUsage()}, nil
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: s.usageExtShape(usage)}, nil
}
