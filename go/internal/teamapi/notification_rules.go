// Notification rules: the per-member rules that decide which
// notifications reach which devices (notification-rules-v1).
//
// Sources of truth (fork pin e65d5921e7):
//   - Wire contract: packages/contracts/src/team-protocol/
//     notification-rules-v1.ts (capability, routes, codecs) over
//     packages/contracts/src/ipc-notification-rules.ts (shapes and the
//     decodeNotificationDefaults/decodeNotificationException validators
//     the Bun route actually parses with).
//   - Evaluation semantics: packages/team-client/src/
//     notification-rules.ts (notificationAllowed /
//     notificationRulesAllow / effectiveNotificationKinds).
//   - Persistence: src/main/notification-rules-store.ts — one JSON
//     preference file (openbot-notification-rules-v1.json,
//     {version:1, members:{key:{defaults, exceptions}}}) keyed by the
//     member notification key (the owner maps to "owner", the Bun
//     OWNER_NOTIFICATION_KEY, in host-service.ts #notificationKey).
//   - Push gating: src/main/push-notifications.ts consults the rules
//     per registration through the memberRules(memberId) option, which
//     host-service.ts binds to savedRules(key) ?? null — only a member
//     with a SAVED entry is rules-gated; everyone else takes the legacy
//     levels path.
//
// Evaluation order (the pure functions below):
//  1. Exception chain, most specific first: channel, agent, server.
//  2. Devices: if ANY exception in the chain disables the device, the
//     notification is blocked (even a level "default" exception counts).
//  3. Mute: if any exception in the chain has an active mute
//     (until == null, or until > now) the notification is blocked,
//     except the mute-exempt kinds input and approval.
//  4. Kinds: the first exception whose level resolves to a kind list
//     wins (custom uses its kinds; all/needs-me/nothing expand through
//     kindsForLevel; default falls through). When every exception is
//     level "default" (or none exists), defaults.kinds decides.
//  5. Hidden agents (notificationRulesAllow only): a hidden agent's
//     notification passes only when the agent has its own non-default
//     exception, or the kind is a needs-me kind.
//
// Push seam (coordinator wiring — push core is a shared file this lane
// must not edit, and push.Options has no rules hook yet). This lane
// ships the teamapi-side half, with Bun-identical signatures:
//   - (*NotificationRulesStore).SavedRules(key) *NotificationRules
//     (nil when the member never saved — the Bun memberRules return
//     value verbatim),
//   - NotificationRulesAllow(rules, target, device, nowMS, hidden),
//   - NotificationRulesAwayAfterMS(rules) (ms, gated),
//   - TargetForNotice(push.Notice) NotificationTarget and
//     (*NotificationRulesStore).ThreadNoticeExempt for the Bun
//     thread-gate exception.
//
// Coordinator wiring, exactly:
//
//  1. internal/push/push.go: push cannot import teamapi (teamapi
//     imports push), so the hook is a narrow push-local seam the
//     daemon adapts to, e.g. an Options func returning a small
//     push-owned verdict struct, or a `MemberRules func(memberID
//     string) *Rules` mirror type in push with a daemon-side
//     conversion from teamapi.NotificationRules. The coordinator
//     picks the shape; the semantics below are fixed by Bun.
//  2. internal/push reachesLocked (the decision point today): when the
//     coordinator's hook returns non-nil rules for the registration's
//     member, (a) the thread gate admits a non-routine thread notice
//     with threadReplies=false when the registration announced
//     notification-rules-v1 and ThreadNoticeExempt holds — before the
//     hold check, exactly like the Bun target filter; (b) the away
//     window becomes NotificationRulesAwayAfterMS (not gated = reaches
//     immediately, bypassing LastUseElsewhere/AtHostComputer, the Bun
//     #reaches null return); (c) after reachesLocked admits the
//     registration, suppression by kind/device/mute/hidden happens in
//     Notify/sendWithRetry via NotificationRulesAllow(..., "phone", ...)
//     so a rules-blocked notice is dropped, never held.
//  3. internal/daemon/daemon.go: build the store next to the push
//     service and pass WithNotificationRules the levels store so
//     legacy derivation and the legacy replace stay in sync (see the
//     routes file header). Flip the capability to announced in the
//     same change that lands (1)+(2) — announcing before push consults
//     the rules would advertise filtering that never happens.
//
// Divergences from Bun, deliberate:
//   - The Bun store observes legacy level writes and folds them into
//     a SAVED member's rules (#applyLegacy). The Go levels store has
//     no observer hook, so a levels-route write after a member saved
//     rules does not fold (unsaved members still derive live, which is
//     the read path that matters). Coordinator follow-up: an observer
//     on AgentNotificationLevelsStore or a recompute in With*.
//   - The Bun routes gate on the peer declaring the capability
//     (400 notificationRulesUnsupported). The Go dispatcher has no
//     per-request capability gate for member routes (the manifest
//     announce state is the gate, and this lane serves unannounced
//     like the Rust headless host), so the handlers gate on member
//     identity (notificationLevelsKey) only.
package teamapi

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability and routes (notification-rules-v1.ts).
const (
	NotificationRulesCapability     = "notification-rules-v1"
	NotificationRulesRoute          = "/v1/notification-rules"
	NotificationRulesDefaultsRoute  = "/v1/notification-rules/defaults"
	NotificationRulesExceptionRoute = "/v1/notification-rules/exception"
	NotificationRulesRemoveRoute    = "/v1/notification-rules/exception/remove"
	NotificationRulesFile           = "openbot-notification-rules-v1.json"
	NotificationExceptionLimit      = 1000
	NotificationServerScopeID       = "server"
	DefaultNotificationAwaySeconds  = 30
	notificationKindsMaxDecode      = 64
	notificationIdentifierMaxUTF16  = 128
	// notificationUnsafeIntegerFloat is 2^53 as a float64: the first
	// magnitude float64 cannot represent safely. A JSON number at or
	// above it is not a safe integer (Number.isSafeInteger). Compared
	// in float64 space because 9007199254740991 itself rounds to 2^53.
	notificationUnsafeIntegerFloat = 9007199254740992.0
)

// NotificationKinds are NOTIFICATION_KINDS in canonical wire order.
var NotificationKinds = []string{
	"input", "approval", "sign-in", "browser", "reply", "failed", "workflow", "channel", "thread",
}

// NeedsMeNotificationKinds are NEEDS_ME_NOTIFICATION_KINDS.
var NeedsMeNotificationKinds = []string{"input", "approval", "sign-in", "browser"}

// MuteExemptNotificationKinds are MUTE_EXEMPT_NOTIFICATION_KINDS: an
// active mute never blocks these.
var MuteExemptNotificationKinds = []string{"input", "approval"}

// notificationUpdateKinds are the UPDATE_KINDS of levelForKinds: any
// of these in a kind list reads back as level "all".
var notificationUpdateKinds = []string{"reply", "failed", "workflow", "channel", "thread"}

// NotificationAwaySeconds are NOTIFICATION_AWAY_SECONDS.
var NotificationAwaySeconds = []int64{30, 60, 120, 300, 600}

// NotificationRuleLevels are NOTIFICATION_RULE_LEVELS.
var NotificationRuleLevels = []string{"default", "all", "needs-me", "nothing", "custom"}

// NotificationScopes are NOTIFICATION_SCOPES.
var NotificationScopes = []string{"server", "agent", "channel"}

// NotificationDevicesAll is ALL_NOTIFICATION_DEVICES ({computer, phone} on).
var NotificationDevicesAll = NotificationDevices{Computer: true, Phone: true}

// NotificationDevices is one exception's device switches.
type NotificationDevices struct {
	Computer bool `json:"computer"`
	Phone    bool `json:"phone"`
}

// device reports the switch for a device name ("computer" | "phone");
// unknown devices are off, like indexing devices[device] in Bun.
func (d NotificationDevices) device(name string) bool {
	switch name {
	case "computer":
		return d.Computer
	case "phone":
		return d.Phone
	}
	return false
}

// NotificationMute is a NotificationMute: until nil means muted
// indefinitely, otherwise a unix-milliseconds deadline.
type NotificationMute struct {
	Until *int64 `json:"until"`
}

// NotificationException is one scope rule (NotificationException).
type NotificationException struct {
	Scope   string              `json:"scope"`
	ID      string              `json:"id"`
	Level   string              `json:"level"`
	Kinds   []string            `json:"kinds"`
	Devices NotificationDevices `json:"devices"`
	Mute    *NotificationMute   `json:"mute"`
}

// NotificationDefaults is the member-wide default (NotificationDefaults).
type NotificationDefaults struct {
	Kinds             []string `json:"kinds"`
	PhoneOnlyWhenAway bool     `json:"phoneOnlyWhenAway"`
	AwayAfterSeconds  int64    `json:"awayAfterSeconds"`
	UpdatedAt         int64    `json:"updatedAt"`
}

// NotificationRules is the full wire shape (NotificationRules): saved
// is false until the member writes anything (the read then derives
// from the legacy levels store, like the Bun rules()).
type NotificationRules struct {
	Saved      bool                    `json:"saved"`
	Defaults   NotificationDefaults    `json:"defaults"`
	Exceptions []NotificationException `json:"exceptions"`
}

// NotificationTarget is the evaluator input (NotificationTarget):
// AgentID/ChannelID "" means no agent/channel (the Bun null).
type NotificationTarget struct {
	Kind      string
	AgentID   string
	ChannelID string
}

// --- pure evaluation (team-client/notification-rules.ts) --------------------

// KindsForLevel expands a server notification level (kindsForLevel):
// "all" is every kind, "needs-me" the needs-me kinds, anything else
// ("nothing") is empty.
func KindsForLevel(level string) []string {
	switch level {
	case "all":
		return append([]string{}, NotificationKinds...)
	case "needs-me":
		return append([]string{}, NeedsMeNotificationKinds...)
	}
	return []string{}
}

// LevelForKinds reads a level back from a kind list (levelForKinds):
// any update kind reads "all", else any needs-me kind reads
// "needs-me", else "nothing".
func LevelForKinds(kinds []string) string {
	if containsAny(kinds, notificationUpdateKinds) {
		return "all"
	}
	if containsAny(kinds, NeedsMeNotificationKinds) {
		return "needs-me"
	}
	return "nothing"
}

func containsAny(list, wanted []string) bool {
	for _, item := range list {
		for _, candidate := range wanted {
			if item == candidate {
				return true
			}
		}
	}
	return false
}

func containsKind(list []string, kind string) bool {
	for _, item := range list {
		if item == kind {
			return true
		}
	}
	return false
}

// DefaultNotificationDefaults is defaultNotificationDefaults: every
// kind on, phone only when away, away after 30s, never written.
func DefaultNotificationDefaults() NotificationDefaults {
	return NotificationDefaults{
		Kinds:             append([]string{}, NotificationKinds...),
		PhoneOnlyWhenAway: true,
		AwayAfterSeconds:  DefaultNotificationAwaySeconds,
		UpdatedAt:         0,
	}
}

// defaultNotificationRules is the unsaved read with no legacy store.
func defaultNotificationRules() NotificationRules {
	return NotificationRules{
		Saved:      false,
		Defaults:   DefaultNotificationDefaults(),
		Exceptions: []NotificationException{},
	}
}

// NotificationScopeKey is notificationScopeKey: "scope:id".
func NotificationScopeKey(scope, id string) string {
	return scope + ":" + id
}

// FindNotificationException is findNotificationException: the stored
// exception for a scope/id, or nil.
func FindNotificationException(rules NotificationRules, scope, id string) *NotificationException {
	for i := range rules.Exceptions {
		if rules.Exceptions[i].Scope == scope && rules.Exceptions[i].ID == id {
			return &rules.Exceptions[i]
		}
	}
	return nil
}

// notificationExceptionChain is exceptionChain: channel, agent,
// server — most specific first, absent scopes skipped.
func notificationExceptionChain(rules NotificationRules, target NotificationTarget) []NotificationException {
	chain := make([]NotificationException, 0, 3)
	if target.ChannelID != "" {
		if found := FindNotificationException(rules, "channel", target.ChannelID); found != nil {
			chain = append(chain, *found)
		}
	}
	if target.AgentID != "" {
		if found := FindNotificationException(rules, "agent", target.AgentID); found != nil {
			chain = append(chain, *found)
		}
	}
	if found := FindNotificationException(rules, "server", NotificationServerScopeID); found != nil {
		chain = append(chain, *found)
	}
	return chain
}

// exceptionKinds resolves one exception's level to a kind list
// (exceptionKinds): "default" falls through (nil), "custom" carries
// its own kinds, the rest expand through kindsForLevel.
func exceptionKinds(exception NotificationException) []string {
	switch exception.Level {
	case "default":
		return nil
	case "custom":
		return exception.Kinds
	}
	return KindsForLevel(exception.Level)
}

// NotificationMuteActive is notificationMuteActive: a mute is active
// when set and (indefinite, or its deadline is still ahead of now,
// unix milliseconds).
func NotificationMuteActive(mute *NotificationMute, nowMS int64) bool {
	return mute != nil && (mute.Until == nil || *mute.Until > nowMS)
}

// EffectiveNotificationKinds is effectiveNotificationKinds: the first
// chain exception that resolves to a kind list wins; otherwise the
// defaults' kinds.
func EffectiveNotificationKinds(rules NotificationRules, target NotificationTarget) []string {
	for _, exception := range notificationExceptionChain(rules, target) {
		if kinds := exceptionKinds(exception); kinds != nil {
			return append([]string{}, kinds...)
		}
	}
	return append([]string{}, rules.Defaults.Kinds...)
}

// NotificationAllowed is notificationAllowed: device switches and
// mutes across the whole chain gate first, then the effective kinds.
func NotificationAllowed(rules NotificationRules, target NotificationTarget, device string, nowMS int64) bool {
	if device != "phone" && device != "computer" {
		// Only the two Bun device switches exist; an unknown
		// device never receives notifications.
		return false
	}
	chain := notificationExceptionChain(rules, target)
	for _, exception := range chain {
		if !exception.Devices.device(device) {
			return false
		}
	}
	if !containsKind(MuteExemptNotificationKinds, target.Kind) {
		for _, exception := range chain {
			if NotificationMuteActive(exception.Mute, nowMS) {
				return false
			}
		}
	}
	return containsKind(EffectiveNotificationKinds(rules, target), target.Kind)
}

// NotificationRulesAllow is notificationRulesAllow: NotificationAllowed
// plus the hidden-agent rule — a hidden agent's notification passes
// only with its own non-default exception or for a needs-me kind.
func NotificationRulesAllow(rules NotificationRules, target NotificationTarget, device string, nowMS int64, hiddenAgent bool) bool {
	if !NotificationAllowed(rules, target, device, nowMS) {
		return false
	}
	if !hiddenAgent || target.AgentID == "" {
		return true
	}
	own := FindNotificationException(rules, "agent", target.AgentID)
	return (own != nil && own.Level != "default") || containsKind(NeedsMeNotificationKinds, target.Kind)
}

// NotificationRulesAwayAfterMS is notificationRulesAwayAfterMs: the
// away window the rules impose on the phone, or gated=false when the
// rules say the phone is notified regardless of away state (the Bun
// null — push #reaches returns true immediately).
func NotificationRulesAwayAfterMS(rules NotificationRules) (ms int64, gated bool) {
	if !rules.Defaults.PhoneOnlyWhenAway {
		return 0, false
	}
	return rules.Defaults.AwayAfterSeconds * 1000, true
}

// --- legacy levels bridge (team-client/notification-rules.ts) --------------

// legacyNotificationException builds one exception the way
// notificationRulesFromLegacy does: devices everywhere on, no mute.
func legacyNotificationException(scope, id, level string) NotificationException {
	return NotificationException{
		Scope:   scope,
		ID:      id,
		Level:   level,
		Kinds:   []string{},
		Devices: NotificationDevicesAll,
		Mute:    nil,
	}
}

// NotificationRulesFromLegacy derives the unsaved rules view from a
// legacy levels snapshot (notificationRulesFromLegacy): a non-"all"
// server level becomes the server exception, every agent entry
// becomes an agent exception, defaults stay the defaults.
func NotificationRulesFromLegacy(levels *AgentNotificationLevelsSnapshot) NotificationRules {
	rules := defaultNotificationRules()
	if levels == nil {
		return rules
	}
	if levels.Server != nil && *levels.Server != "all" {
		rules.Exceptions = append(rules.Exceptions,
			legacyNotificationException("server", NotificationServerScopeID, *levels.Server))
	}
	for _, entry := range levels.Agents {
		rules.Exceptions = append(rules.Exceptions,
			legacyNotificationException("agent", entry.AgentID, entry.Level))
	}
	return rules
}

func legacyLevelOf(exception NotificationException) (string, bool) {
	kinds := exceptionKinds(exception)
	if kinds == nil {
		return "", false
	}
	return LevelForKinds(kinds), true
}

// LegacyLevelsFromNotificationRules projects rules back onto the
// legacy snapshot shape (legacyLevelsFromNotificationRules): the
// server exception when it resolves, else the defaults' level; agent
// exceptions that resolve, in stored order.
func LegacyLevelsFromNotificationRules(rules NotificationRules) AgentNotificationLevelsSnapshot {
	snapshot := AgentNotificationLevelsSnapshot{Agents: []AgentNotificationLevelEntry{}}
	server := LevelForKinds(rules.Defaults.Kinds)
	if found := FindNotificationException(rules, "server", NotificationServerScopeID); found != nil {
		if level, ok := legacyLevelOf(*found); ok {
			server = level
		}
	}
	snapshot.Server = &server
	for _, exception := range rules.Exceptions {
		if exception.Scope != "agent" {
			continue
		}
		if level, ok := legacyLevelOf(exception); ok {
			snapshot.Agents = append(snapshot.Agents,
				AgentNotificationLevelEntry{AgentID: exception.ID, Level: level})
		}
	}
	return snapshot
}

// PutNotificationException is putNotificationException: drop any
// entry with the same scope key, append the new one at the end, mark
// saved. The caller applies the exception limit (the Bun store does).
func PutNotificationException(rules NotificationRules, exception NotificationException) NotificationRules {
	key := NotificationScopeKey(exception.Scope, exception.ID)
	out := NotificationRules{Saved: true, Defaults: cloneNotificationDefaults(rules.Defaults)}
	for _, entry := range rules.Exceptions {
		if NotificationScopeKey(entry.Scope, entry.ID) != key {
			out.Exceptions = append(out.Exceptions, cloneNotificationException(entry))
		}
	}
	out.Exceptions = append(out.Exceptions, cloneNotificationException(exception))
	return out
}

// RemoveNotificationException is removeNotificationException: drop
// the scope/id entry, mark saved (even when nothing matched — the
// Bun store writes the member either way).
func RemoveNotificationException(rules NotificationRules, scope, id string) NotificationRules {
	out := NotificationRules{Saved: true, Defaults: cloneNotificationDefaults(rules.Defaults)}
	for _, entry := range rules.Exceptions {
		if entry.Scope != scope || entry.ID != id {
			out.Exceptions = append(out.Exceptions, cloneNotificationException(entry))
		}
	}
	if out.Exceptions == nil {
		out.Exceptions = []NotificationException{}
	}
	return out
}

// limitNotificationExceptions is the Bun store's limitExceptions:
// while over the limit, drop the oldest non-server entry (the first
// one in list order), else the first entry overall.
func limitNotificationExceptions(exceptions []NotificationException) []NotificationException {
	kept := append([]NotificationException{}, exceptions...)
	for len(kept) > NotificationExceptionLimit {
		oldest := -1
		for i := range kept {
			if kept[i].Scope != "server" {
				oldest = i
				break
			}
		}
		if oldest < 0 {
			oldest = 0
		}
		kept = append(kept[:oldest], kept[oldest+1:]...)
	}
	return kept
}

// --- decoders (ipc-notification-rules.ts) ------------------------------------

// knownNotificationKindsValue is knownNotificationKinds: the raw list
// must be an array of at most 64 entries; the result is the known
// kinds in canonical order (unknown and duplicate entries drop).
func knownNotificationKindsValue(raw json.RawMessage) ([]string, bool) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil || list == nil || len(list) > notificationKindsMaxDecode {
		return nil, false
	}
	present := map[string]bool{}
	for _, item := range list {
		var kind string
		if err := json.Unmarshal(item, &kind); err == nil {
			present[kind] = true
		}
	}
	out := make([]string, 0, len(NotificationKinds))
	for _, kind := range NotificationKinds {
		if present[kind] {
			out = append(out, kind)
		}
	}
	return out, true
}

// decodeNotificationCount is the contracts' count, narrowed: a JSON
// number that is a safe integer in [min, 9007199254740991].
func decodeNotificationCount(raw json.RawMessage, min int64) (int64, bool) {
	if string(raw) == "null" {
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	if value < float64(min) || value >= notificationUnsafeIntegerFloat || value != float64(int64(value)) {
		return 0, false
	}
	return int64(value), true
}

// decodeNotificationDefaultsValue is decodeNotificationDefaults:
// kinds, phoneOnlyWhenAway, awayAfterSeconds (one of the choices),
// updatedAt (safe integer >= 0). Extra keys are ignored, like Bun.
func decodeNotificationDefaultsValue(raw json.RawMessage) (NotificationDefaults, bool) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return NotificationDefaults{}, false
	}
	kinds, ok := knownNotificationKindsValue(object["kinds"])
	if !ok {
		return NotificationDefaults{}, false
	}
	phoneOnly, ok := decodeBoolRaw(object["phoneOnlyWhenAway"])
	if !ok {
		return NotificationDefaults{}, false
	}
	away, ok := decodeNotificationCount(object["awayAfterSeconds"], 0)
	if !ok || !isNotificationAwaySeconds(away) {
		return NotificationDefaults{}, false
	}
	updatedAt, ok := decodeNotificationCount(object["updatedAt"], 0)
	if !ok {
		return NotificationDefaults{}, false
	}
	return NotificationDefaults{
		Kinds: kinds, PhoneOnlyWhenAway: phoneOnly,
		AwayAfterSeconds: away, UpdatedAt: updatedAt,
	}, true
}

func isNotificationAwaySeconds(seconds int64) bool {
	for _, choice := range NotificationAwaySeconds {
		if choice == seconds {
			return true
		}
	}
	return false
}

func decodeBoolRaw(raw json.RawMessage) (bool, bool) {
	if string(raw) == "null" {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

// isNotificationIdentifier is isIdentifier (ipc-bounded-values.ts):
// a string of length 1..128 UTF-16 units (INPUT_LIMITS.identifier).
// No trimming or charset rule — Bun accepts any in-bound string.
func isNotificationIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= notificationIdentifierMaxUTF16
}

// decodeNotificationMuteValue is decodeMute: null stays nil; an
// object must carry until (null, or a safe integer > 0).
func decodeNotificationMuteValue(raw json.RawMessage) (*NotificationMute, bool) {
	if string(raw) == "null" {
		return nil, true
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, false
	}
	untilRaw, present := object["until"]
	if !present {
		return nil, false
	}
	if string(untilRaw) == "null" {
		return &NotificationMute{Until: nil}, true
	}
	until, ok := decodeNotificationCount(untilRaw, 1)
	if !ok {
		return nil, false
	}
	return &NotificationMute{Until: &until}, true
}

// decodeNotificationExceptionValue is decodeNotificationException:
// scope/level from the closed lists, id pinned to "server" for the
// server scope (else an identifier), kinds/devices/mute decoded.
// Extra keys are ignored, like Bun.
func decodeNotificationExceptionValue(raw json.RawMessage) (NotificationException, bool) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return NotificationException{}, false
	}
	var scope, id, level string
	if err := json.Unmarshal(object["scope"], &scope); err != nil || !containsKind(NotificationScopes, scope) {
		return NotificationException{}, false
	}
	if err := json.Unmarshal(object["level"], &level); err != nil || !containsKind(NotificationRuleLevels, level) {
		return NotificationException{}, false
	}
	if err := json.Unmarshal(object["id"], &id); err != nil {
		return NotificationException{}, false
	}
	if scope == "server" {
		if id != NotificationServerScopeID {
			return NotificationException{}, false
		}
	} else if !isNotificationIdentifier(id) {
		return NotificationException{}, false
	}
	kinds, ok := knownNotificationKindsValue(object["kinds"])
	if !ok {
		return NotificationException{}, false
	}
	var devicesRaw map[string]json.RawMessage
	if err := json.Unmarshal(object["devices"], &devicesRaw); err != nil {
		return NotificationException{}, false
	}
	computer, okComputer := decodeBoolRaw(devicesRaw["computer"])
	phone, okPhone := decodeBoolRaw(devicesRaw["phone"])
	if !okComputer || !okPhone {
		return NotificationException{}, false
	}
	mute, ok := decodeNotificationMuteValue(object["mute"])
	if !ok {
		return NotificationException{}, false
	}
	return NotificationException{
		Scope: scope, ID: id, Level: level, Kinds: kinds,
		Devices: NotificationDevices{Computer: computer, Phone: phone},
		Mute:    mute,
	}, true
}

func cloneNotificationException(exception NotificationException) NotificationException {
	out := exception
	out.Kinds = append([]string{}, exception.Kinds...)
	if out.Mute != nil {
		mute := *exception.Mute
		if exception.Mute.Until != nil {
			until := *exception.Mute.Until
			mute.Until = &until
		}
		out.Mute = &mute
	}
	return out
}

func cloneNotificationDefaults(defaults NotificationDefaults) NotificationDefaults {
	defaults.Kinds = append([]string{}, defaults.Kinds...)
	return defaults
}

func cloneNotificationRules(rules NotificationRules) NotificationRules {
	out := NotificationRules{
		Saved:    rules.Saved,
		Defaults: cloneNotificationDefaults(rules.Defaults),
	}
	out.Exceptions = make([]NotificationException, 0, len(rules.Exceptions))
	for _, exception := range rules.Exceptions {
		out.Exceptions = append(out.Exceptions, cloneNotificationException(exception))
	}
	return out
}

// --- store (notification-rules-store.ts) -------------------------------------

// notificationSavedRules is one member's persisted entry
// ({defaults, exceptions} — the saved flag is implicit in having an
// entry, exactly like the Bun file).
type notificationSavedRules struct {
	Defaults   NotificationDefaults    `json:"defaults"`
	Exceptions []NotificationException `json:"exceptions"`
}

type notificationRulesFile struct {
	Version int                               `json:"version"`
	Members map[string]notificationSavedRules `json:"members"`
}

// NotificationRulesStore is the preference file
// (openbot-notification-rules-v1.json in userData). Like the levels
// store it reads the file on demand under an in-process mutex (the
// Bun store's semaphore) and writes atomically: a missing, corrupt
// or wrong-shaped file reads as empty, and a damaged member entry
// drops only that member (the Bun decodeFile tolerance). Levels, when
// set, supplies the legacy derivation for unsaved members and
// receives the legacy replace after every rules mutation (the Bun
// #change sync); a nil Levels leaves unsaved reads at the defaults.
type NotificationRulesStore struct {
	Path   string
	Levels *AgentNotificationLevelsStore

	mu sync.Mutex
}

// loadLocked reads and decodes the whole file (the caller holds
// s.mu). Per member: defaults must decode or the member drops;
// invalid exceptions skip individually; scope keys dedupe last-wins
// at the first position (the Bun Map); the result is limited.
func (s *NotificationRulesStore) loadLocked() map[string]notificationSavedRules {
	var raw struct {
		Version int                        `json:"version"`
		Members map[string]json.RawMessage `json:"members"`
	}
	if err := store.ReadJSON(s.Path, &raw); err != nil || raw.Version != 1 {
		return map[string]notificationSavedRules{}
	}
	members := make(map[string]notificationSavedRules, len(raw.Members))
	for key, encoded := range raw.Members {
		var entry struct {
			Defaults   json.RawMessage   `json:"defaults"`
			Exceptions []json.RawMessage `json:"exceptions"`
		}
		if err := json.Unmarshal(encoded, &entry); err != nil || entry.Exceptions == nil {
			continue
		}
		defaults, ok := decodeNotificationDefaultsValue(entry.Defaults)
		if !ok {
			continue
		}
		exceptions := make([]NotificationException, 0, len(entry.Exceptions))
		for _, item := range entry.Exceptions {
			exception, ok := decodeNotificationExceptionValue(item)
			if !ok {
				continue
			}
			replaced := false
			for i := range exceptions {
				if NotificationScopeKey(exceptions[i].Scope, exceptions[i].ID) ==
					NotificationScopeKey(exception.Scope, exception.ID) {
					exceptions[i] = exception
					replaced = true
					break
				}
			}
			if !replaced {
				exceptions = append(exceptions, exception)
			}
		}
		members[key] = notificationSavedRules{
			Defaults: defaults, Exceptions: limitNotificationExceptions(exceptions),
		}
	}
	return members
}

func (s *NotificationRulesStore) saveLocked(members map[string]notificationSavedRules) error {
	if err := store.WriteJSONAtomic(s.Path, notificationRulesFile{Version: 1, Members: members}, 0o644); err != nil {
		return fmt.Errorf("notification rules: save %s: %w", s.Path, err)
	}
	return nil
}

// savedRulesLocked is the saved entry for a key (no legacy derivation).
func savedRulesLocked(members map[string]notificationSavedRules, key string) (notificationSavedRules, bool) {
	entry, ok := members[key]
	return entry, ok
}

func rulesFromSaved(entry notificationSavedRules) NotificationRules {
	return NotificationRules{
		Saved:      true,
		Defaults:   entry.Defaults,
		Exceptions: entry.Exceptions,
	}
}

// currentRulesLocked is the Bun rules(): the saved entry when present,
// else the legacy-derived view (or the plain defaults).
func (s *NotificationRulesStore) currentRulesLocked(members map[string]notificationSavedRules, key string) NotificationRules {
	if entry, ok := savedRulesLocked(members, key); ok {
		return rulesFromSaved(entry)
	}
	if s.Levels != nil {
		snapshot := s.Levels.Snapshot(key, nil)
		return NotificationRulesFromLegacy(&snapshot)
	}
	return defaultNotificationRules()
}

// Rules returns the member's rules: the saved entry, or the
// legacy-derived/default view when nothing was ever saved.
func (s *NotificationRulesStore) Rules(key string) NotificationRules {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneNotificationRules(s.currentRulesLocked(s.loadLocked(), key))
}

// SavedRules returns the member's saved rules, or nil when the member
// never saved — the exact value the Bun push service's memberRules
// option receives (host-service.ts: savedRules(key) ?? null). Push
// consults the rules only in the non-nil case.
func (s *NotificationRulesStore) SavedRules(key string) *NotificationRules {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := savedRulesLocked(s.loadLocked(), key)
	if !ok {
		return nil
	}
	rules := cloneNotificationRules(rulesFromSaved(entry))
	return &rules
}

// MemberRules is SavedRules under the Bun option name, for the
// coordinator's push wiring.
func (s *NotificationRulesStore) MemberRules(key string) *NotificationRules {
	return s.SavedRules(key)
}

// ThreadNoticeExempt reports the Bun thread-gate exception for a
// registration: it announced notification-rules-v1 AND the member
// has saved rules. A non-routine thread notice with
// threadReplies=false still reaches such a registration (the rules
// then decide per kind inside NotificationRulesAllow).
func (s *NotificationRulesStore) ThreadNoticeExempt(key string, capabilities map[string]bool) bool {
	if !capabilities[NotificationRulesCapability] {
		return false
	}
	return s.SavedRules(key) != nil
}

// replaceLegacyLocked syncs the legacy levels store after a rules
// write (the Bun #change replace): the projected snapshot becomes
// the member's levels, deleting agents the rules no longer carry.
// Each Set rewrites the levels file; the projection only ever
// produces valid levels and in-bound agent ids.
func (s *NotificationRulesStore) replaceLegacyLocked(key string, rules NotificationRules) error {
	if s.Levels == nil {
		return nil
	}
	desired := LegacyLevelsFromNotificationRules(rules)
	if _, err := s.Levels.SetServerNotificationLevel(key, desired.Server); err != nil {
		return err
	}
	desiredAgents := map[string]bool{}
	for _, entry := range desired.Agents {
		desiredAgents[entry.AgentID] = true
	}
	current := s.Levels.Snapshot(key, nil)
	for _, entry := range current.Agents {
		if !desiredAgents[entry.AgentID] {
			if _, err := s.Levels.SetAgentNotificationLevel(key, entry.AgentID, nil); err != nil {
				return err
			}
		}
	}
	for _, entry := range desired.Agents {
		level := entry.Level
		if _, err := s.Levels.SetAgentNotificationLevel(key, entry.AgentID, &level); err != nil {
			return err
		}
	}
	return nil
}

// changeLocked is the Bun #change: compute the next view from the
// current one, persist it limited, sync legacy, report whether a
// write happened (a nil next — the stale-defaults guard — writes
// nothing and reports the current view unchanged).
func (s *NotificationRulesStore) changeLocked(key string, update func(current NotificationRules) *NotificationRules) (NotificationRules, bool, error) {
	members := s.loadLocked()
	current := s.currentRulesLocked(members, key)
	next := update(cloneNotificationRules(current))
	if next == nil {
		return cloneNotificationRules(current), false, nil
	}
	saved := notificationSavedRules{
		Defaults:   next.Defaults,
		Exceptions: limitNotificationExceptions(next.Exceptions),
	}
	saved.Defaults.Kinds = append([]string{}, saved.Defaults.Kinds...)
	members[key] = saved
	if err := s.saveLocked(members); err != nil {
		return NotificationRules{}, false, err
	}
	rules := NotificationRules{Saved: true, Defaults: saved.Defaults, Exceptions: saved.Exceptions}
	if err := s.replaceLegacyLocked(key, rules); err != nil {
		return NotificationRules{}, false, err
	}
	return cloneNotificationRules(rules), true, nil
}

// SetDefaults replaces the member defaults (the Bun setDefaults): a
// stale write (saved already, and the incoming updatedAt is older)
// is dropped — the current rules come back unchanged and changed is
// false. Otherwise the member's exceptions carry over from the
// current view.
func (s *NotificationRulesStore) SetDefaults(key string, defaults NotificationDefaults) (NotificationRules, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeLocked(key, func(current NotificationRules) *NotificationRules {
		if current.Saved && defaults.UpdatedAt < current.Defaults.UpdatedAt {
			return nil
		}
		next := current
		next.Saved = true
		next.Defaults = defaults
		next.Defaults.Kinds = append([]string{}, defaults.Kinds...)
		return &next
	})
}

// SetException upserts one exception (the Bun setException via
// putNotificationException: same scope key replaced, appended last).
func (s *NotificationRulesStore) SetException(key string, exception NotificationException) (NotificationRules, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeLocked(key, func(current NotificationRules) *NotificationRules {
		next := PutNotificationException(current, cloneNotificationException(exception))
		return &next
	})
}

// RemoveException drops one exception (the Bun removeException). The
// member becomes saved even when nothing matched.
func (s *NotificationRulesStore) RemoveException(key, scope, id string) (NotificationRules, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeLocked(key, func(current NotificationRules) *NotificationRules {
		next := RemoveNotificationException(current, scope, id)
		return &next
	})
}

// RemoveMember drops a member's saved entry (the Bun removeMember,
// for member deletion). No legacy sync: the Bun store does not
// touch levels there either.
func (s *NotificationRulesStore) RemoveMember(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	members := s.loadLocked()
	if _, ok := members[key]; !ok {
		return nil
	}
	delete(members, key)
	return s.saveLocked(members)
}

// --- push seam ---------------------------------------------------------------

// TargetForNotice maps a push notice onto an evaluator target
// (notificationKindForAgentEvent + notificationTargetForAgentEvent as
// the Bun push service derives them): reply thread notices in a
// non-routine thread read kind "thread", the rest by their push kind.
// ChannelID stays "" — the Go Notice carries no channel (the Bun
// channelForThread lookup has no producer here), so channel-scope
// exceptions cannot match through this seam yet; the coordinator's
// push wiring owns that follow-up. An unknown push kind maps to ""
// (never in any kind list, so rules-gated members suppress it — the
// Bun !kind branch).
func TargetForNotice(notice push.Notice) NotificationTarget {
	kind := ""
	switch notice.Kind {
	case push.KindReply:
		if notice.Thread && !notice.Routine {
			kind = "thread"
		} else {
			kind = "reply"
		}
	case push.KindFailed:
		kind = "failed"
	case push.KindInput:
		kind = "input"
	case push.KindApproval:
		kind = "approval"
	case push.KindBrowser:
		kind = "browser"
	case push.KindSignIn:
		kind = "sign-in"
	case push.KindWorkflow:
		kind = "workflow"
	}
	target := NotificationTarget{Kind: kind}
	if notice.AgentID != "" {
		target.AgentID = notice.AgentID
	}
	return target
}
