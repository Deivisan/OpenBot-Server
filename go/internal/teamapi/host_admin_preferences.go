package teamapi

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"time"

	// The IANA database, embedded: the static host binary cannot rely on
	// the OS zoneinfo (the routines package imports it for the same
	// reason, so the binary pays for it once). LoadLocation falls back
	// to this database when the system one is missing.
	_ "time/tzdata"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Host-admin preference stores: the host-wide settings behind
// host-timezone-v1, host-turn-limits-v1 and host-agent-limit-v1. Each
// is one JSON file in userData with the Bun name and shape
// ({version:1, ...}, application-services.ts), so a database written
// by one host reads back in the other. The file is the state: Load
// reads it on demand (a missing, corrupt or wrong-shaped file reads
// as the default, like the Bun stores) and Set writes it atomically
// through store.WriteJSONAtomic. Only validated choices are written;
// the routes validate before Set and the stores re-validate.

// Wire bounds (pinned contracts + ipc-host-*.ts).
const (
	// HostTimezoneMaxUTF16 is the codec string(128) bound for a
	// timezone name, in UTF-16 units (JS .length).
	HostTimezoneMaxUTF16 = 128
	// HostTurnLimitMax is HOST_TURN_LIMIT_MAX (ipc-host-turn-limits.ts):
	// the largest numeric turn limit (the other choice is "unlimited").
	HostTurnLimitMax = 128
	// HostAutomaticTurnLimitMax bounds the automaticTurnLimit snapshot
	// field (1..1024 when set).
	HostAutomaticTurnLimitMax = 1_024
	// HostAgentTaskLimitMax is HOST_AGENT_TASK_LIMIT_MAX
	// (ipc-agent-tasks.ts): the largest host agent-task limit.
	HostAgentTaskLimitMax = 64
	// DefaultHostAgentTaskLimit is AGENT_TASK_LIMIT_DEFAULT: the
	// snapshot's defaultAgentTaskLimit and the effective fallback
	// when no host agent-task limit is stored.
	DefaultHostAgentTaskLimit = 4
	// HostAgentLimitDefault is HOST_AGENT_LIMIT_DEFAULT: the
	// effective agent limit when the stored limit is null.
	HostAgentLimitDefault = 100
	// HostAgentLimitMax is HOST_AGENT_LIMIT_MAX (INPUT_LIMITS.hostAgents).
	HostAgentLimitMax = 500
)

// IsValidHostTimezone reports whether name is an acceptable server
// timezone (Bun validTimezone: Intl accepts it). The Go spelling is
// time.LoadLocation, with two Intl divergences guarded explicitly:
// "" resolves to UTC in Go but is invalid for Intl, and "Local" is a
// Go sentinel Intl rejects.
func IsValidHostTimezone(name string) bool {
	if name == "" || name == "Local" || utf16Len(name) > HostTimezoneMaxUTF16 {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// --- host-timezone-v1 (openbot-server-timezone-v1.json) -----------------------

// HostTimezoneStore is the server-timezone preference
// (openbot-server-timezone-v1.json, server-timezone-preference-store.ts).
// SystemTimezone, when set, reports the system zone for the snapshot
// (the Bun localTimezone); nil uses the process zone (see
// hostSystemTimezone).
type HostTimezoneStore struct {
	Path           string
	SystemTimezone func() string
}

type hostTimezoneFile struct {
	Version  int     `json:"version"`
	Timezone *string `json:"timezone"`
}

// Load returns the stored zone, or nil when unset (or the file is
// unusable: missing, corrupt, wrong version, or a zone LoadLocation
// no longer accepts — the Bun decode reads all of those as null).
func (s *HostTimezoneStore) Load() *string {
	var f hostTimezoneFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		return nil
	}
	if f.Version != 1 || f.Timezone == nil || !IsValidHostTimezone(*f.Timezone) {
		return nil
	}
	tz := *f.Timezone
	return &tz
}

// Set stores a zone (nil clears the override: the system zone
// applies). An invalid zone is an error; the routes map it to 400
// before calling.
func (s *HostTimezoneStore) Set(timezone *string) (*string, error) {
	if timezone != nil && !IsValidHostTimezone(*timezone) {
		return nil, errInvalid("Invalid server timezone.")
	}
	if err := store.WriteJSONAtomic(s.Path, hostTimezoneFile{Version: 1, Timezone: timezone}, 0o644); err != nil {
		return nil, err
	}
	return timezone, nil
}

// Effective returns the zone in force: the stored override, or the
// system zone (Bun ServerTimezonePreferenceStore.effective).
func (s *HostTimezoneStore) Effective() string {
	if tz := s.Load(); tz != nil {
		return *tz
	}
	return s.system()
}

// Snapshot is the settings-route answer {timezone, systemTimezone}.
func (s *HostTimezoneStore) Snapshot() map[string]any {
	var tz any
	if stored := s.Load(); stored != nil {
		tz = *stored
	}
	return map[string]any{
		"timezone":       tz,
		"systemTimezone": s.system(),
	}
}

func (s *HostTimezoneStore) system() string {
	if s.SystemTimezone != nil {
		if name := s.SystemTimezone(); name != "" {
			return name
		}
		return "UTC"
	}
	return hostSystemTimezone()
}

// hostSystemTimezone is the default system-zone report: $TZ when it
// names a loadable zone (a leading "=" is the Bun applyServerTimezone
// escape for a literal zone, stripped here), else the process local
// zone when it has an IANA name, else UTC (Bun localTimezone falls
// back to "UTC").
func hostSystemTimezone() string {
	if env := strings.TrimPrefix(os.Getenv("TZ"), "="); env != "" && IsValidHostTimezone(env) {
		return env
	}
	if name := time.Local.String(); name != "" && name != "Local" {
		return name
	}
	return "UTC"
}

// --- host-turn-limits-v1 (openbot-host-turn-limits-v1.json) -------------------

// HostTurnLimit is one turnLimit wire value: "unlimited" or an integer
// in 1..HostTurnLimitMax (host-turn-limits-v1.ts). The zero value is
// not a valid limit; constructors and decoders only produce validated
// values.
type HostTurnLimit struct {
	Unlimited bool
	Value     int
}

// IsValidHostTurnLimitValue reports whether value is an accepted
// numeric turn limit.
func IsValidHostTurnLimitValue(value int) bool {
	return value >= 1 && value <= HostTurnLimitMax
}

// IsValidHostAgentTaskLimit reports whether value is an accepted host
// agent-task limit (1..64).
func IsValidHostAgentTaskLimit(value int) bool {
	return value >= 1 && value <= HostAgentTaskLimitMax
}

// IsValidHostAgentLimit reports whether value is an accepted host
// agent limit (1..500).
func IsValidHostAgentLimit(value int) bool {
	return value >= 1 && value <= HostAgentLimitMax
}

// MarshalJSON renders the wire value: "unlimited" or the number.
func (l HostTurnLimit) MarshalJSON() ([]byte, error) {
	if l.Unlimited {
		return []byte(`"unlimited"`), nil
	}
	return json.Marshal(l.Value)
}

// UnmarshalJSON accepts "unlimited" or an integer in range; anything
// else is an error (the store decoders map it to the null default).
func (l *HostTurnLimit) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		if text != "unlimited" {
			return errInvalid("Invalid turn limit.")
		}
		*l = HostTurnLimit{Unlimited: true}
		return nil
	}
	var n float64
	if err := json.Unmarshal(data, &n); err != nil || n != math.Trunc(n) || !IsValidHostTurnLimitValue(int(n)) {
		return errInvalid("Invalid turn limit.")
	}
	*l = HostTurnLimit{Value: int(n)}
	return nil
}

type hostTurnLimitsFile struct {
	Version        int            `json:"version"`
	TurnLimit      *HostTurnLimit `json:"turnLimit"`
	AgentTaskLimit *int           `json:"agentTaskLimit"`
}

// HostTurnLimitsStore is the turn-limits preference
// (openbot-host-turn-limits-v1.json, host-turn-limits-preference-store.ts).
// AutomaticTurnLimit, when set, is the automaticTurnLimit producer
// (Bun: hostMemory.turnLimit()); nil serves null in the snapshot.
type HostTurnLimitsStore struct {
	Path               string
	AutomaticTurnLimit func() *int
}

// Load returns the stored pair. Fields decode independently (Bun
// savedLimit): a missing file, wrong version or corrupt field reads
// that field as null, never the whole pair.
func (s *HostTurnLimitsStore) Load() (turnLimit *HostTurnLimit, agentTaskLimit *int) {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return nil, nil
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return nil, nil
	}
	if encoded, ok := raw["turnLimit"]; ok && string(encoded) != "null" {
		var limit HostTurnLimit
		if err := json.Unmarshal(encoded, &limit); err == nil {
			turnLimit = &limit
		}
	}
	if encoded, ok := raw["agentTaskLimit"]; ok && string(encoded) != "null" {
		if value, err := decodeHostAdminBoundedInt(encoded, 1, HostAgentTaskLimitMax, "Invalid turn limit."); err == nil {
			agentTaskLimit = value
		}
	}
	return turnLimit, agentTaskLimit
}

// Set stores the pair (either may be nil to clear). Out-of-range
// values are errors; the routes map them to 400 before calling.
func (s *HostTurnLimitsStore) Set(turnLimit *HostTurnLimit, agentTaskLimit *int) error {
	if turnLimit != nil && !turnLimit.Unlimited && !IsValidHostTurnLimitValue(turnLimit.Value) {
		return errInvalid("Invalid turn limit.")
	}
	if agentTaskLimit != nil && !IsValidHostAgentTaskLimit(*agentTaskLimit) {
		return errInvalid("Invalid turn limit.")
	}
	return store.WriteJSONAtomic(s.Path, hostTurnLimitsFile{
		Version:        1,
		TurnLimit:      turnLimit,
		AgentTaskLimit: agentTaskLimit,
	}, 0o644)
}

// TurnLimit returns the stored turn limit (nil = unset).
func (s *HostTurnLimitsStore) TurnLimit() *HostTurnLimit {
	turnLimit, _ := s.Load()
	return turnLimit
}

// AgentTaskLimit returns the effective host agent-task limit: the
// stored one, or DefaultHostAgentTaskLimit (Bun agentTaskLimit()).
func (s *HostTurnLimitsStore) AgentTaskLimit() int {
	_, agentTaskLimit := s.Load()
	if agentTaskLimit == nil {
		return DefaultHostAgentTaskLimit
	}
	return *agentTaskLimit
}

// Snapshot is the settings-route answer {turnLimit,
// automaticTurnLimit, agentTaskLimit, defaultAgentTaskLimit}. An
// automatic producer returning an out-of-range value serves null
// rather than a snapshot the client codec would reject.
func (s *HostTurnLimitsStore) Snapshot() map[string]any {
	turnLimit, agentTaskLimit := s.Load()
	var automatic any
	if s.AutomaticTurnLimit != nil {
		if value := s.AutomaticTurnLimit(); value != nil && *value >= 1 && *value <= HostAutomaticTurnLimitMax {
			automatic = *value
		}
	}
	var taskLimit any
	if agentTaskLimit != nil {
		taskLimit = *agentTaskLimit
	}
	return map[string]any{
		"turnLimit":             hostAdminTurnLimitWire(turnLimit),
		"automaticTurnLimit":    automatic,
		"agentTaskLimit":        taskLimit,
		"defaultAgentTaskLimit": DefaultHostAgentTaskLimit,
	}
}

// hostAdminTurnLimitWire renders a stored turn limit for the snapshot
// (nil, "unlimited", or the number).
func hostAdminTurnLimitWire(limit *HostTurnLimit) any {
	if limit == nil {
		return nil
	}
	if limit.Unlimited {
		return "unlimited"
	}
	return limit.Value
}

// decodeHostAdminBoundedInt decodes a nullable bounded-integer field:
// null clears (nil), otherwise a JSON number integral in min..max.
// Anything else (out of range, 2.5, "3", bool) is a 400 with message
// (the contracts' between() decoders; decodeTaskLimitValue precedent).
func decodeHostAdminBoundedInt(encoded json.RawMessage, min, max int, message string) (*int, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var n float64
	if err := json.Unmarshal(encoded, &n); err != nil {
		return nil, errInvalid(message)
	}
	if n != math.Trunc(n) || n < float64(min) || n > float64(max) {
		return nil, errInvalid(message)
	}
	value := int(n)
	return &value, nil
}

// --- host-agent-limit-v1 (openbot-host-agent-limit-v1.json) -------------------

// HostAgentLimitStore is the agent-limit preference
// (openbot-host-agent-limit-v1.json, host-agent-limit-preference-store.ts).
type HostAgentLimitStore struct {
	Path string
}

type hostAgentLimitFile struct {
	Version int  `json:"version"`
	Limit   *int `json:"limit"`
}

// Load returns the stored limit, or nil when unset (or the file is
// unusable — the Bun decode reads an invalid limit as null).
func (s *HostAgentLimitStore) Load() *int {
	var f hostAgentLimitFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		return nil
	}
	if f.Version != 1 || f.Limit == nil || !IsValidHostAgentLimit(*f.Limit) {
		return nil
	}
	limit := *f.Limit
	return &limit
}

// Set stores a limit (nil clears it: the defaultLimit applies). An
// out-of-range limit is an error; the routes map it to 400 first.
func (s *HostAgentLimitStore) Set(limit *int) (*int, error) {
	if limit != nil && !IsValidHostAgentLimit(*limit) {
		return nil, errInvalid("Invalid agent limit.")
	}
	if err := store.WriteJSONAtomic(s.Path, hostAgentLimitFile{Version: 1, Limit: limit}, 0o644); err != nil {
		return nil, err
	}
	return limit, nil
}

// Effective returns the limit in force: the stored one, or
// HostAgentLimitDefault (Bun agentLimit()).
func (s *HostAgentLimitStore) Effective() int {
	if limit := s.Load(); limit != nil {
		return *limit
	}
	return HostAgentLimitDefault
}

// Snapshot is the settings-route answer {limit, defaultLimit,
// agentCount}. A negative count is clamped to the count decoder's
// floor (0).
func (s *HostAgentLimitStore) Snapshot(agentCount int) map[string]any {
	var limit any
	if stored := s.Load(); stored != nil {
		limit = *stored
	}
	if agentCount < 0 {
		agentCount = 0
	}
	return map[string]any{
		"limit":        limit,
		"defaultLimit": HostAgentLimitDefault,
		"agentCount":   agentCount,
	}
}
