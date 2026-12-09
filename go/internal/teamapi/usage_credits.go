// Usage/credits surface (inventory section 6, usage/credits: 9 modules,
// all MISSING at the inventory tip). This file is the types/store half;
// usage_credits_routes.go attaches the routes (the With* pattern).
//
// What the Bun producers actually read (fork src/main/team-api/*,
// src/backend/agent-service.ts, src/backend/agent/provider-runtime.ts):
//
//   - usage-credits-v1 (route-usage-credits.ts): agents.getUsage() (the
//     sign-in usage limits, ProviderRuntime usage snapshots) filtered to
//     rows without accountId, plus providerAccounts.usage() filtered to
//     account rows (admin members only), keeping only rows whose
//     creditsAvailable is defined. The event usage-credits-changed maps
//     to the same capability.
//   - media-approval-credits-v1 (route-media-approval-credits.ts): a
//     plain preference file (openbot-media-approval-credits-v1.json,
//     {version:1, ...setting}) with a complete default. No runtime
//     snapshot involved — this host can own the producer outright.
//   - agent-usage-limit-v1 (route-agent-usage-limit.ts): the runtime
//     snapshot's usageLimits/usageLimitedModels/failedModels plus an
//     updateAgent(leaveUsageLimit) switch.
//   - context-usage-v1, usage-groups-v1, usage-read-failed-v1,
//     usage-read-failed-reason-v1, usage-tertiary-v1: side-projections
//     (withX transformers) onto runtime-snapshot / usage payloads —
//     contextStates on runtime-snapshot events, and limits[] groups /
//     tertiary / readFailed / readFailedReason on GET /v1/agents/usage,
//     GET /v1/agents/{id}/usage and usage-changed events.
//   - openbot-credits-events-v1: the openbot-credits-changed event,
//     forwarded when account credit topics change
//     (application-services.ts forwardAccountCreditsChanged).
//
// Announce policy (announce only with producer + test):
//   - media-approval-credits-v1: announced when WithUsageCredits wires
//     a Dir — the preference store below is the complete producer
//     (Bun desktop parity; Bun headless does not pass the slot, so the
//     headless host stays gated-off there, Go is ahead by owning the
//     file).
//   - usage-credits-v1: announced ONLY when a UsageCreditsFunc seam is
//     wired. The seam is narrow on purpose: it returns final wire rows
//     (only rows with known creditsAvailable, exactly Bun creditsOf)
//     and owns Bun's visibility split (sign-in rows for any member,
//     account rows admin-only). With no seam the list route still
//     serves honest empty accounts, unannounced.
//   - agent-usage-limit-v1: NOT registered here — the agents lane
//     already landed it (agent_settings_limits.go /
//     WithAgentUsageLimit in agent_settings_routes.go: snapshot seam
//     honest-empty, switcher seam honest-400, announced only with a
//     switcher). Registering it again would duplicate routes. Its
//     remaining producer gap is the same one below: this host keeps no
//     runtime usage snapshot (usageLimits holds, usageLimitedModels,
//     failedModels) and has no updateAgent producer behind the switch.
//
// Deferred modules (precise producer each one needs; all unannounced):
//   - context-usage-v1: per-thread context token accounting
//     (usedTokens/windowTokens/categories/compaction) projected onto
//     runtime-snapshot events. This host emits no runtime-snapshot
//     events and the turn driver reports no token counts — producer:
//     turn-driver context accounting + a snapshot emitter.
//   - usage-groups-v1: limits[].groups (named model groups with
//     primary/secondary windows, max 16) on the usage payloads above.
//     Producer: the AccountUsage snapshot (ProviderRuntime.getUsage).
//   - usage-read-failed-v1: limits[].readFailed=true marking (with
//     primary/secondary null) and the capability-off filtering of
//     usageWithoutReadFailed. Producer: the same AccountUsage snapshot.
//   - usage-read-failed-reason-v1: limits[].readFailedReason
//     ("accountVerification") beside readFailed. Same producer.
//   - usage-tertiary-v1: limits[].tertiary window on the usage route
//     and usage-changed events. Same producer. (isUsageRoute in Bun
//     also covers the baseline GET /v1/agents/usage, which this host
//     does not serve yet — the providers lane owns that surface.)
//   - openbot-credits-events-v1: the openbot-credits-changed event.
//     Producer: an account-credits watcher (Bun account activity ->
//     credits topic -> forward). This host has no account credits
//     producer or emitter; announcing would advertise events that
//     never fire. Same for the usage-credits-changed event half of
//     usage-credits-v1.
//
// No numbers are fabricated anywhere below: defaults are the Bun
// preference defaults, and the credits seam returns [] until a real
// usage-snapshot producer is wired.
package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability names (the pinned *-v1 contracts). AgentUsageLimitCapability
// lives in agent_settings_routes.go (agents lane) and is not repeated.
const (
	UsageCreditsCapability          = "usage-credits-v1"
	MediaApprovalCreditsCapability  = "media-approval-credits-v1"
	ContextUsageCapability          = "context-usage-v1"
	OpenBotCreditsEventsCapability  = "openbot-credits-events-v1"
	UsageGroupsCapability           = "usage-groups-v1"
	UsageReadFailedCapability       = "usage-read-failed-v1"
	UsageReadFailedReasonCapability = "usage-read-failed-reason-v1"
	UsageTertiaryCapability         = "usage-tertiary-v1"
)

// Preference file name (application-services.ts
// MEDIA_APPROVAL_CREDITS_PREFERENCE_FILE).
const mediaApprovalCreditsPreferenceFile = "openbot-media-approval-credits-v1.json"

// --- media-approval-credits-v1 -----------------------------------------------

// Media approval credits bounds (ipc-media-approval-credits.ts):
// credits is a safe integer in 0..100000.
const (
	MediaApprovalCreditsMin = 0
	MediaApprovalCreditsMax = 100_000
)

// DefaultMediaApprovalCredits is DEFAULT_MEDIA_APPROVAL_CREDITS_SETTING
// (ipc-media-approval-credits.ts).
func DefaultMediaApprovalCredits() MediaApprovalCreditsSetting {
	return MediaApprovalCreditsSetting{
		Agents:         true,
		AskWhenBlocked: true,
		Credits:        50,
		ImageModel:     nil,
		VideoModel:     nil,
	}
}

// MediaApprovalCreditsSetting is the media-approval-credits-v1 snapshot
// (and the setting half of the preference file). ImageModel/VideoModel
// are credit-media model ids or null.
type MediaApprovalCreditsSetting struct {
	Agents         bool    `json:"agents"`
	AskWhenBlocked bool    `json:"askWhenBlocked"`
	Credits        int     `json:"credits"`
	ImageModel     *string `json:"imageModel"`
	VideoModel     *string `json:"videoModel"`
}

// MediaApprovalCreditsUpdate is one validated partial update
// (parseMediaApprovalCreditsUpdate). A nil pointer means the body
// omitted the field. ImageModelSet/VideoModelSet distinguish "clear to
// null" (a present null in the body) from "omitted": when the Set flag
// is true the pointer value (possibly nil) replaces the stored model.
type MediaApprovalCreditsUpdate struct {
	Agents         *bool
	AskWhenBlocked *bool
	Credits        *int
	ImageModel     *string
	ImageModelSet  bool
	VideoModel     *string
	VideoModelSet  bool
}

// creditMediaModelIDPattern is MODEL_ID in credit-media.ts:
// ^[a-z0-9][a-z0-9.-]{0,79}$ (1..80 chars, lowercase-led).
var creditMediaModelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,79}$`)

// IsValidCreditMediaModelID reports whether value is a credit-media
// model id (isCreditMediaModelId).
func IsValidCreditMediaModelID(value string) bool {
	return creditMediaModelIDPattern.MatchString(value)
}

// IsValidMediaApprovalCredits reports whether value is an accepted
// credits amount (isMediaApprovalCredits, callers guarantee an
// integral number).
func IsValidMediaApprovalCredits(value int) bool {
	return value >= MediaApprovalCreditsMin && value <= MediaApprovalCreditsMax
}

// decodeMediaApprovalCreditsValue decodes the update body's `credits`
// field: a JSON number, integral and in range. Null, booleans, strings
// and fractions are a 400 (the codec's `credits` decoder, backed by
// isMediaApprovalCredits' safe-integer rule; the range keeps every
// accepted value far inside the safe integers).
func decodeMediaApprovalCreditsValue(encoded json.RawMessage) (int, error) {
	if string(encoded) == "null" {
		return 0, errInvalid("Invalid media approval credits.")
	}
	var n float64
	if err := json.Unmarshal(encoded, &n); err != nil {
		return 0, errInvalid("Invalid media approval credits.")
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) ||
		n < MediaApprovalCreditsMin || n > MediaApprovalCreditsMax {
		return 0, errInvalid("Invalid media approval credits.")
	}
	return int(n), nil
}

// decodeMediaApprovalCreditsBool decodes a present boolean field.
func decodeMediaApprovalCreditsBool(encoded json.RawMessage) (*bool, error) {
	if string(encoded) == "null" {
		return nil, errInvalid("Invalid media approval credits.")
	}
	var value bool
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid("Invalid media approval credits.")
	}
	return &value, nil
}

// decodeMediaApprovalCreditsModel decodes a present model field:
// null clears (set=true, value=nil), a string must be a credit-media
// model id, anything else is a 400.
func decodeMediaApprovalCreditsModel(encoded json.RawMessage) (value *string, set bool, err error) {
	if string(encoded) == "null" {
		return nil, true, nil
	}
	var text string
	if err := json.Unmarshal(encoded, &text); err != nil {
		return nil, false, errInvalid("Invalid media approval credits.")
	}
	if !IsValidCreditMediaModelID(text) {
		return nil, false, errInvalid("Invalid media approval credits.")
	}
	return &text, true, nil
}

// decodeMediaApprovalCreditsUpdate builds the validated partial update
// from the update route body. Every field is optional; an empty body
// is the empty update (Bun returns the current setting). Unknown keys
// were already rejected by decodeAdminBody (the Go exact-body
// precedent; Bun's sparse fields decoder also only reads these keys).
func decodeMediaApprovalCreditsUpdate(raw map[string]json.RawMessage) (MediaApprovalCreditsUpdate, error) {
	var update MediaApprovalCreditsUpdate
	if encoded, ok := raw["agents"]; ok {
		value, err := decodeMediaApprovalCreditsBool(encoded)
		if err != nil {
			return MediaApprovalCreditsUpdate{}, err
		}
		update.Agents = value
	}
	if encoded, ok := raw["askWhenBlocked"]; ok {
		value, err := decodeMediaApprovalCreditsBool(encoded)
		if err != nil {
			return MediaApprovalCreditsUpdate{}, err
		}
		update.AskWhenBlocked = value
	}
	if encoded, ok := raw["credits"]; ok {
		value, err := decodeMediaApprovalCreditsValue(encoded)
		if err != nil {
			return MediaApprovalCreditsUpdate{}, err
		}
		update.Credits = &value
	}
	if encoded, ok := raw["imageModel"]; ok {
		value, set, err := decodeMediaApprovalCreditsModel(encoded)
		if err != nil {
			return MediaApprovalCreditsUpdate{}, err
		}
		update.ImageModel = value
		update.ImageModelSet = set
	}
	if encoded, ok := raw["videoModel"]; ok {
		value, set, err := decodeMediaApprovalCreditsModel(encoded)
		if err != nil {
			return MediaApprovalCreditsUpdate{}, err
		}
		update.VideoModel = value
		update.VideoModelSet = set
	}
	return update, nil
}

// parseMediaApprovalCreditsFile mirrors parseMediaApprovalCreditsSetting
// on the raw preference file: credits must be present and valid or the
// whole file reads as the default; agents/askWhenBlocked default true
// when absent or null and invalidate the whole file when present with
// a non-boolean type; models default null when absent or null and
// invalidate the whole file when malformed. ok=false means "default".
func parseMediaApprovalCreditsFile(raw map[string]json.RawMessage) (MediaApprovalCreditsSetting, bool) {
	encoded, ok := raw["credits"]
	if !ok {
		return MediaApprovalCreditsSetting{}, false
	}
	credits, err := decodeMediaApprovalCreditsValue(encoded)
	if err != nil {
		return MediaApprovalCreditsSetting{}, false
	}
	setting := DefaultMediaApprovalCredits()
	setting.Credits = credits
	for _, field := range []struct {
		key string
		dst *bool
	}{
		{"agents", &setting.Agents},
		{"askWhenBlocked", &setting.AskWhenBlocked},
	} {
		encoded, present := raw[field.key]
		if !present || string(encoded) == "null" {
			*field.dst = true
			continue
		}
		value, err := decodeMediaApprovalCreditsBool(encoded)
		if err != nil {
			return MediaApprovalCreditsSetting{}, false
		}
		*field.dst = *value
	}
	for _, field := range []struct {
		key string
		dst **string
	}{
		{"imageModel", &setting.ImageModel},
		{"videoModel", &setting.VideoModel},
	} {
		encoded, present := raw[field.key]
		if !present || string(encoded) == "null" {
			*field.dst = nil
			continue
		}
		value, _, err := decodeMediaApprovalCreditsModel(encoded)
		if err != nil {
			return MediaApprovalCreditsSetting{}, false
		}
		*field.dst = value
	}
	return setting, true
}

// MediaApprovalCreditsStore is the media-approval-credits preference
// (openbot-media-approval-credits-v1.json). The file is the state:
// Load reads it on demand (a missing, corrupt, wrong-version or
// malformed file reads as the default, the Bun PreferenceStore
// behavior) and Apply merges a validated update and writes it back
// atomically. Apply is serialized with mu (Bun: the store semaphore).
type MediaApprovalCreditsStore struct {
	Path string
	mu   sync.Mutex
}

type mediaApprovalCreditsFile struct {
	Version        int     `json:"version"`
	Agents         bool    `json:"agents"`
	AskWhenBlocked bool    `json:"askWhenBlocked"`
	Credits        int     `json:"credits"`
	ImageModel     *string `json:"imageModel"`
	VideoModel     *string `json:"videoModel"`
}

// Load returns the stored setting, or the Bun default when the file is
// unusable in any way.
func (s *MediaApprovalCreditsStore) Load() MediaApprovalCreditsSetting {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return DefaultMediaApprovalCredits()
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return DefaultMediaApprovalCredits()
	}
	setting, ok := parseMediaApprovalCreditsFile(raw)
	if !ok {
		return DefaultMediaApprovalCredits()
	}
	return setting
}

// Apply merges update into the stored setting, persists the result and
// returns it (Bun mediaApprovalCreditsControl.set: update then
// onChange; the onChange hook is a coordinator line — see
// usage_credits_routes.go). The merged value is re-validated before
// writing; an invalid merge is a 400 and writes nothing.
func (s *MediaApprovalCreditsStore) Apply(update MediaApprovalCreditsUpdate) (MediaApprovalCreditsSetting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	setting := s.Load()
	if update.Agents != nil {
		setting.Agents = *update.Agents
	}
	if update.AskWhenBlocked != nil {
		setting.AskWhenBlocked = *update.AskWhenBlocked
	}
	if update.Credits != nil {
		setting.Credits = *update.Credits
	}
	if update.ImageModelSet {
		setting.ImageModel = update.ImageModel
	}
	if update.VideoModelSet {
		setting.VideoModel = update.VideoModel
	}
	if !IsValidMediaApprovalCredits(setting.Credits) ||
		(setting.ImageModel != nil && !IsValidCreditMediaModelID(*setting.ImageModel)) ||
		(setting.VideoModel != nil && !IsValidCreditMediaModelID(*setting.VideoModel)) {
		return MediaApprovalCreditsSetting{}, errInvalid("Invalid media approval credits.")
	}
	file := mediaApprovalCreditsFile{
		Version:        1,
		Agents:         setting.Agents,
		AskWhenBlocked: setting.AskWhenBlocked,
		Credits:        setting.Credits,
		ImageModel:     setting.ImageModel,
		VideoModel:     setting.VideoModel,
	}
	if err := store.WriteJSONAtomic(s.Path, file, 0o644); err != nil {
		return MediaApprovalCreditsSetting{}, err
	}
	return setting, nil
}

// --- usage-credits-v1 --------------------------------------------------------

// usage-credits-v1 wire bounds (usage-credits-v1.ts): the provider is
// string(64) in UTF-16 units (JS .length), at most 64 providers with
// 10 accounts each, and the account id is `default|a[0-9a-f]{16}`.
const (
	UsageCreditsProviderMaxUTF16    = 64
	UsageCreditsAccountsPerProvider = 10
	UsageCreditsListCap             = UsageCreditsProviderMaxUTF16 * UsageCreditsAccountsPerProvider
)

var usageCreditAccountIDPattern = regexp.MustCompile(`^(?:default|a[0-9a-f]{16})$`)

// IsValidUsageCreditAccountID reports whether value is
// `default` or `a` followed by 16 lowercase hex digits.
func IsValidUsageCreditAccountID(value string) bool {
	return usageCreditAccountIDPattern.MatchString(value)
}

// UsageCreditAccount is one usage-credits-v1 wire row:
// {provider, accountId, available}. Rows exist only where the producer
// knows creditsAvailable (Bun creditsOf); the seam never fabricates a
// row for a provider whose availability is unknown.
type UsageCreditAccount struct {
	Provider  string `json:"provider"`
	AccountID string `json:"accountId"`
	Available bool   `json:"available"`
}

// valid reports whether the row passes the contract codec validators:
// provider string(64) in UTF-16 units (empty dropped as a meaningless
// producer row — the codec would accept it, but no honest producer
// emits one) and the account id pattern.
func (a UsageCreditAccount) valid() bool {
	return a.Provider != "" && utf16Len(a.Provider) <= UsageCreditsProviderMaxUTF16 &&
		IsValidUsageCreditAccountID(a.AccountID)
}

// sanitizeUsageCreditAccounts returns the wire-honest form of the
// producer rows: invalid rows dropped (they would fail the contract
// codec), capped at UsageCreditsListCap, non-nil so the wire renders
// [] instead of null.
func sanitizeUsageCreditAccounts(rows []UsageCreditAccount) []UsageCreditAccount {
	out := make([]UsageCreditAccount, 0, len(rows))
	for _, row := range rows {
		if !row.valid() {
			continue
		}
		out = append(out, row)
		if len(out) >= UsageCreditsListCap {
			break
		}
	}
	return out
}

// UsageCreditsFunc is the usage-credits producer seam: it returns the
// final wire rows (Bun: sign-in rows from agents.getUsage() plus, for
// admin members, account rows from providerAccounts.usage(), keeping
// only rows with defined creditsAvailable). The producer owns that
// visibility split and the account-id defaulting ("default" when the
// limit carries no accountId). A nil func serves honest empty
// accounts and keeps the capability unannounced.
type UsageCreditsFunc func(ctx context.Context) ([]UsageCreditAccount, error)
