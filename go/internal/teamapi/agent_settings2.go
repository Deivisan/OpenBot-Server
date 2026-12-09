// Agent settings part 2: backup models (agent-backup-models-v1 +
// agent-backup-model-effort-v1), speed (agent-speed-v1), fast mode
// (agent-fast-mode-v1) and notification levels
// (agent-notification-levels-v1). The routes live in
// agent_settings2_routes.go; this file is the persistence layer.
//
// Persistence follows the Bun host (fork pin 5221b9a222):
//
//   - backupModels, fastMode, ultrafast and usageLimitReturn are
//     fields of the agent record (agent-store.ts updateAgent over
//     ipc-agents.ts AgentSummary), so here they live in agent_json —
//     the AgentMemoryFlags / AgentTaskLimit precedent (a null clear
//     deletes the key, an absent or malformed key reads as unset).
//   - notification levels are NOT per-agent fields: the Bun
//     AgentNotificationLevelStore (agent-notification-level-store.ts)
//     keeps one preference file per member,
//     openbot-agent-notification-levels-v1.json
//     ({version:2, members:{key:{server, agents:{agentId:level}}}}),
//     with the local desktop reading/writing the "owner" key. The
//     file store below mirrors that format (v1 files accepted on
//     read, v2 written) so a userData written by either host reads
//     back in the other.
//
// Semantics mirrored from the Bun producer (agent-host-settings.ts,
// route-agent-admin.ts, agent-store.ts):
//
//   - backup read answers {backupModels: agent.backupModels ?? null,
//     usageLimitReturn: agent.usageLimitReturn ?? null}; the update
//     writes (or, with null, deletes) only backupModels. Choice
//     validation combines the team codec regexes (provider
//     OPEN_PROVIDER_ID, model pattern, provider account
//     `default|a[0-9a-f]{16}` — the agent_settings_limits.go
//     validators) with the IPC effort enum (isReasoningEffort), which
//     is what the Bun host accepts before persisting into agent_json
//     (a non-enum effort would make the Bun summary validator reject
//     the whole agent). Order holds at most 8 choices
//     (AGENT_BACKUP_MODEL_LIMIT).
//   - fastMode read answers {fastMode: agent.fastMode ?? null} (the
//     ultrafast flag is never exposed on this route); the team route
//     drops any ultrafast input, so an update always clears
//     ultrafast. Speed is derived (agentSpeed): absent fastMode ->
//     null, false -> "standard", true+ultrafast -> "ultrafast",
//     true -> "fast"; a speed update maps back through
//     agentFastModeSettings and clears ultrafast unless the speed is
//     "ultrafast" (agent-store: a falsy fastMode deletes ultrafast).
//   - fast/speed model lists come from the models catalog seam in
//     the routes file (Bun listFastModels excludes provider "claude"
//     and requires a fastServiceTier; listSpeedModels keeps every
//     provider with a tier and adds ultrafastServiceTier when set).
package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Agent settings part 2 bounds (the pinned contracts).
const (
	// AgentBackupModelLimit is AGENT_BACKUP_MODEL_LIMIT
	// (ipc-agents.ts): one backup order holds at most 8 choices
	// (the team codec list(choice, 8)).
	AgentBackupModelLimit = 8
	// AgentNotificationLevelsLimit is
	// AGENT_NOTIFICATION_LEVEL_LIMIT (ipc-agent-notification-levels.ts,
	// AGENT_NOTIFICATION_LEVELS_LIMIT in the team codec): one member
	// keeps at most 1000 per-agent levels; the Bun store keeps the
	// newest 1000 entries.
	AgentNotificationLevelsLimit = 1000
	// AgentFastModelsListCap is the team codecs' list bound for the
	// fast-mode and speed model lists (list(..., 1_000)).
	AgentFastModelsListCap = 1000
	// AgentFastServiceTierMaxUTF16 is the codec string(64) bound for
	// fastServiceTier / ultrafastServiceTier, in UTF-16 units.
	AgentFastServiceTierMaxUTF16 = 64
)

// AgentReasoningEfforts are AGENT_REASONING_EFFORTS
// (ipc-agent-identity.ts): the reasoning efforts the Bun host
// accepts when persisting a backup choice or a usage-limit return
// into agent_json.
var AgentReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// IsAgentReasoningEffort reports whether value is one of
// AgentReasoningEfforts (isReasoningEffort).
func IsAgentReasoningEffort(value string) bool {
	for _, effort := range AgentReasoningEfforts {
		if effort == value {
			return true
		}
	}
	return false
}

// AgentBackupModelChoice is one entry of a backup order
// (AgentBackupModelChoice in ipc-agents.ts): the fallback model to
// offer when the primary hits its usage limit before producing
// output. ProviderAccountID and ReasoningEffort are omitted (not
// null) when unset, like the Bun copy helpers.
type AgentBackupModelChoice struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	ProviderAccountID *string `json:"providerAccountId,omitempty"`
	ReasoningEffort   *string `json:"reasoningEffort,omitempty"`
}

// AgentBackupModels is the persisted backup setting
// (AgentBackupModels in ipc-agents.ts): whether the host may switch
// automatically, plus the ordered fallback choices.
type AgentBackupModels struct {
	Automatic bool                     `json:"automatic"`
	Order     []AgentBackupModelChoice `json:"order"`
}

// AgentUsageLimitReturn is the wire shape of the agent's recorded
// return choice (AgentUsageLimitReturn in ipc-agents.ts, projected
// by the team codec to provider/model/reasoningEffort plus the
// optional providerAccountId). This lane only reads it (the turn
// lane writes it when a usage limit is hit); the Bun-only fields
// (cause, fastMode, ultrafast) are not exposed on the wire.
type AgentUsageLimitReturn struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	ReasoningEffort   string  `json:"reasoningEffort"`
	ProviderAccountID *string `json:"providerAccountId,omitempty"`
}

// IsValidAgentBackupModelChoice reports whether choice passes the
// backup validators: provider/model regexes and the provider
// account pattern from the team codec (the usage-limit lane's
// IsValid* helpers), and the reasoning-effort enum the Bun host
// requires before persisting (isAgentBackupModelChoice).
func IsValidAgentBackupModelChoice(choice AgentBackupModelChoice) bool {
	if !IsValidUsageProviderID(choice.Provider) || !IsValidUsageModel(choice.Model) {
		return false
	}
	if choice.ProviderAccountID != nil && !IsValidProviderAccountID(*choice.ProviderAccountID) {
		return false
	}
	if choice.ReasoningEffort != nil && !IsAgentReasoningEffort(*choice.ReasoningEffort) {
		return false
	}
	return true
}

// IsValidAgentBackupModels reports whether backup passes
// isAgentBackupModels: an order of at most AgentBackupModelLimit
// valid choices (automatic is any boolean).
func IsValidAgentBackupModels(backup *AgentBackupModels) bool {
	if backup == nil || len(backup.Order) > AgentBackupModelLimit {
		return false
	}
	for _, choice := range backup.Order {
		if !IsValidAgentBackupModelChoice(choice) {
			return false
		}
	}
	return true
}

// AgentSpeedOf mirrors agentSpeed (ipc-agent-admin.ts): the speed
// derived from the persisted fast-mode flags. A nil result means
// fastMode was never set on the agent.
func AgentSpeedOf(fastMode *bool, ultrafast bool) *string {
	if fastMode == nil {
		return nil
	}
	speed := "fast"
	if !*fastMode {
		speed = "standard"
	} else if ultrafast {
		speed = "ultrafast"
	}
	return &speed
}

// AgentFastModeOf mirrors agentFastModeSettings (ipc-agent-admin.ts):
// the flags a speed update persists. ok is false for a speed outside
// {"standard", "fast", "ultrafast"}.
func AgentFastModeOf(speed string) (fastMode bool, ultrafast bool, ok bool) {
	switch speed {
	case "standard":
		return false, false, true
	case "fast":
		return true, false, true
	case "ultrafast":
		return true, true, true
	}
	return false, false, false
}

// --- agent_json flags (backup models, fast mode) ------------------------------

// AgentBackupModelsStore is the agent_json surface the
// agent_settings2 routes need. *SQLStore implements it over
// agent_json; tests may fake it. Method names are distinct from the
// memories/task-limit flag accessors (AgentMemoryFlags,
// AgentTaskLimit) on purpose: the coordinator may later dedupe the
// shared read/write helpers.
type AgentBackupModelsStore interface {
	// AgentBackupModelsConfig reads backupModels and
	// usageLimitReturn: nil means unset (or malformed, read leniently
	// as unset); found=false means the agent row does not exist.
	AgentBackupModelsConfig(ctx context.Context, agentID string) (backup *AgentBackupModels, ret *AgentUsageLimitReturn, found bool, err error)
	// SetAgentBackupModelsConfig writes backupModels (nil deletes
	// the key). An unknown agent is ErrAgentNotFound; an invalid
	// value is a 400.
	SetAgentBackupModelsConfig(ctx context.Context, agentID string, backup *AgentBackupModels) error
	// AgentFastModeFlags reads fastMode and ultrafast: nil means
	// unset (or malformed, read leniently as unset); found=false
	// means the agent row does not exist.
	AgentFastModeFlags(ctx context.Context, agentID string) (fastMode *bool, ultrafast *bool, found bool, err error)
	// SetAgentFastModeFlags writes fastMode and ultrafast together
	// (ultrafast is stored only when fastMode && ultrafast, deleted
	// otherwise, mirroring agent-store). An unknown agent is
	// ErrAgentNotFound.
	SetAgentFastModeFlags(ctx context.Context, agentID string, fastMode bool, ultrafast bool) error
}

var _ AgentBackupModelsStore = (*SQLStore)(nil)

// agentSettings2Read loads one agent's agent_json as a raw field map
// (the AgentMemoryFlags read shape): found=false when the agent row
// (or the projections table) does not exist, and a malformed
// agent_json reads as found with an empty map.
func (s *SQLStore) agentSettings2Read(ctx context.Context, agentID string) (map[string]json.RawMessage, bool, error) {
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	agent := map[string]json.RawMessage{}
	rawJSON := rowString(rows[0], "agent_json")
	if rawJSON != "" {
		if err := json.Unmarshal([]byte(rawJSON), &agent); err != nil {
			return map[string]json.RawMessage{}, true, nil
		}
	}
	return agent, true, nil
}

// agentSettings2Write persists one agent's agent_json field map
// (the SetAgentMemoryFlags write shape). An unknown agent is
// ErrAgentNotFound.
func (s *SQLStore) agentSettings2Write(ctx context.Context, agentID string, agent map[string]json.RawMessage) error {
	if len(agent) == 0 {
		if idRaw, err := json.Marshal(agentID); err == nil {
			agent["id"] = idRaw
		}
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET agent_json = ?, updated_at = ? WHERE agent_id = ?",
		string(encoded), nowRFC3339Millis(), agentID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrAgentNotFound
	}
	return nil
}

// decodeStoredBackupModels reads one stored backupModels field
// leniently: a value the validators reject reads as unset (the
// Bun summary validator would reject the whole agent; the Go host
// stays lenient per-field like the rest of the projections).
func decodeStoredBackupModels(encoded json.RawMessage) *AgentBackupModels {
	if string(encoded) == "null" {
		return nil
	}
	var backup AgentBackupModels
	if err := json.Unmarshal(encoded, &backup); err != nil {
		return nil
	}
	if backup.Order == nil {
		backup.Order = []AgentBackupModelChoice{}
	}
	if !IsValidAgentBackupModels(&backup) {
		return nil
	}
	return &backup
}

// storedUsageLimitReturn is the persisted usageLimitReturn shape
// (ipc-agents.ts AgentUsageLimitReturn, including the fields the
// team codec does not project).
type storedUsageLimitReturn struct {
	Provider          *string `json:"provider"`
	Model             *string `json:"model"`
	ReasoningEffort   *string `json:"reasoningEffort"`
	ProviderAccountID *string `json:"providerAccountId"`
}

// decodeStoredUsageLimitReturn reads one stored usageLimitReturn
// leniently and projects it to the wire shape: the codec requires
// provider, model and reasoningEffort, so a stored value missing
// any of them (or failing the validators) reads as unset.
func decodeStoredUsageLimitReturn(encoded json.RawMessage) *AgentUsageLimitReturn {
	if string(encoded) == "null" {
		return nil
	}
	var stored storedUsageLimitReturn
	if err := json.Unmarshal(encoded, &stored); err != nil {
		return nil
	}
	if stored.Provider == nil || stored.Model == nil || stored.ReasoningEffort == nil {
		return nil
	}
	ret := &AgentUsageLimitReturn{
		Provider:          *stored.Provider,
		Model:             *stored.Model,
		ReasoningEffort:   *stored.ReasoningEffort,
		ProviderAccountID: stored.ProviderAccountID,
	}
	if !IsValidUsageProviderID(ret.Provider) || !IsValidUsageModel(ret.Model) ||
		!IsAgentReasoningEffort(ret.ReasoningEffort) {
		return nil
	}
	if ret.ProviderAccountID != nil && !IsValidProviderAccountID(*ret.ProviderAccountID) {
		return nil
	}
	return ret
}

// AgentBackupModelsConfig reads the agent's backupModels and
// usageLimitReturn fields from agent_json.
func (s *SQLStore) AgentBackupModelsConfig(ctx context.Context, agentID string) (*AgentBackupModels, *AgentUsageLimitReturn, bool, error) {
	agent, found, err := s.agentSettings2Read(ctx, agentID)
	if err != nil || !found {
		return nil, nil, found, err
	}
	var backup *AgentBackupModels
	if encoded, ok := agent["backupModels"]; ok {
		backup = decodeStoredBackupModels(encoded)
	}
	var ret *AgentUsageLimitReturn
	if encoded, ok := agent["usageLimitReturn"]; ok {
		ret = decodeStoredUsageLimitReturn(encoded)
	}
	return backup, ret, true, nil
}

// SetAgentBackupModelsConfig writes (or, with nil, deletes) the
// agent's backupModels field in agent_json. The value is validated
// before anything is written.
func (s *SQLStore) SetAgentBackupModelsConfig(ctx context.Context, agentID string, backup *AgentBackupModels) error {
	if backup != nil && !IsValidAgentBackupModels(backup) {
		return errInvalid("Invalid backup models.")
	}
	agent, found, err := s.agentSettings2Read(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return ErrAgentNotFound
	}
	if backup == nil {
		delete(agent, "backupModels")
	} else {
		// An empty but present order marshals as [], never null.
		stored := *backup
		if stored.Order == nil {
			stored.Order = []AgentBackupModelChoice{}
		}
		encoded, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		agent["backupModels"] = encoded
	}
	return s.agentSettings2Write(ctx, agentID, agent)
}

// AgentFastModeFlags reads the agent's fastMode and ultrafast
// fields from agent_json.
func (s *SQLStore) AgentFastModeFlags(ctx context.Context, agentID string) (*bool, *bool, bool, error) {
	agent, found, err := s.agentSettings2Read(ctx, agentID)
	if err != nil || !found {
		return nil, nil, found, err
	}
	boolField := func(key string) *bool {
		encoded, ok := agent[key]
		if !ok || string(encoded) == "null" {
			return nil
		}
		var value bool
		if json.Unmarshal(encoded, &value) != nil {
			return nil
		}
		return &value
	}
	return boolField("fastMode"), boolField("ultrafast"), true, nil
}

// SetAgentFastModeFlags writes the agent's fastMode/ultrafast
// fields in agent_json: fastMode is always stored; ultrafast is
// stored only when fastMode && ultrafast and deleted otherwise
// (agent-store updateAgent: `if (!next.fastMode) delete
// next.ultrafast`, and the team route never passes ultrafast input
// on the fast-mode route).
func (s *SQLStore) SetAgentFastModeFlags(ctx context.Context, agentID string, fastMode bool, ultrafast bool) error {
	agent, found, err := s.agentSettings2Read(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return ErrAgentNotFound
	}
	encoded, err := json.Marshal(fastMode)
	if err != nil {
		return err
	}
	agent["fastMode"] = encoded
	if fastMode && ultrafast {
		agent["ultrafast"] = json.RawMessage("true")
	} else {
		delete(agent, "ultrafast")
	}
	return s.agentSettings2Write(ctx, agentID, agent)
}

// --- notification levels (preference file) ------------------------------------

// AgentNotificationLevelValues are SERVER_NOTIFICATION_LEVELS
// (ipc-team-host.ts): the levels a member can pick per server and
// per agent.
var AgentNotificationLevelValues = []string{"all", "needs-me", "nothing"}

// IsValidAgentNotificationLevel reports whether level is one of
// AgentNotificationLevelValues (isServerNotificationLevel).
func IsValidAgentNotificationLevel(level string) bool {
	for _, candidate := range AgentNotificationLevelValues {
		if candidate == level {
			return true
		}
	}
	return false
}

// AgentNotificationLevelsFile is the Bun preference file name
// (application-services.ts AGENT_NOTIFICATION_LEVELS_FILE).
const AgentNotificationLevelsFile = "openbot-agent-notification-levels-v1.json"

// agentNotificationLevelsOwnerKey is the Bun OWNER_NOTIFICATION_KEY
// ("owner"): the key the local socket reads and writes levels
// under, like the desktop host.
const agentNotificationLevelsOwnerKey = "owner"

// AgentNotificationLevelEntry is one agents[] entry of the
// notification-levels snapshot (AgentNotificationLevelEntry in
// ipc-agent-notification-levels.ts).
type AgentNotificationLevelEntry struct {
	AgentID string `json:"agentId"`
	Level   string `json:"level"`
}

// AgentNotificationLevelsSnapshot is the snapshot the three
// notification-levels routes answer (AgentNotificationLevelsSnapshot):
// the member's server level (null when unset) and the per-agent
// levels in insertion order.
type AgentNotificationLevelsSnapshot struct {
	Server *string                       `json:"server"`
	Agents []AgentNotificationLevelEntry `json:"agents"`
}

// orderedNotificationLevels is an insertion-ordered agentId -> level
// map (the Bun file's agents record, whose key order the snapshot
// and the 1000-entry keep-newest rule both depend on). Updating an
// existing key keeps its position, like a JS object.
type orderedNotificationLevels struct {
	entries []AgentNotificationLevelEntry
}

func (o *orderedNotificationLevels) len() int { return len(o.entries) }

// set inserts agentID at the end or updates it in place, then keeps
// the newest AgentNotificationLevelsLimit entries (the Bun
// `Object.entries(agents).slice(-LIMIT)` rule).
func (o *orderedNotificationLevels) set(agentID, level string) {
	for i := range o.entries {
		if o.entries[i].AgentID == agentID {
			o.entries[i].Level = level
			return
		}
	}
	o.entries = append(o.entries, AgentNotificationLevelEntry{AgentID: agentID, Level: level})
	for len(o.entries) > AgentNotificationLevelsLimit {
		o.entries = o.entries[1:]
	}
}

func (o *orderedNotificationLevels) delete(agentID string) {
	for i := range o.entries {
		if o.entries[i].AgentID == agentID {
			o.entries = append(o.entries[:i], o.entries[i+1:]...)
			return
		}
	}
}

// MarshalJSON writes the entries as a JSON object in order.
func (o orderedNotificationLevels) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, entry := range o.entries {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(entry.AgentID)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(entry.Level)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// UnmarshalJSON reads a JSON object keeping the key order (and the
// last value for a duplicated key, like JSON.parse). Values that
// are not valid levels are dropped here; the caller additionally
// drops unusable agent ids.
func (o *orderedNotificationLevels) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("agent notification levels: expected object")
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("agent notification levels: expected key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var level string
		if err := json.Unmarshal(raw, &level); err != nil {
			continue
		}
		if !IsValidAgentNotificationLevel(level) {
			continue
		}
		o.set(key, level)
	}
	_, err = dec.Token()
	return err
}

// notificationMemberLevels is one member's entry of the preference
// file (MemberLevels in agent-notification-level-store.ts).
type notificationMemberLevels struct {
	Server *string                   `json:"server"`
	Agents orderedNotificationLevels `json:"agents"`
}

// notificationLevelsFile is the v2 preference file shape
// ({version:2, members:{key:{server, agents}}}).
type notificationLevelsFile struct {
	Version int                                 `json:"version"`
	Members map[string]notificationMemberLevels `json:"members"`
}

// AgentNotificationLevelsStore is the notification-levels
// preference file (openbot-agent-notification-levels-v1.json in
// userData). Like the memory preference stores it reads the file on
// demand (a missing, corrupt or wrong-shaped file reads as empty,
// mirroring the Bun load) and writes atomically through
// store.WriteJSONAtomic; writes are serialized with an in-process
// mutex (the Bun store's semaphore). Only validated levels are
// written; the routes validate before calling and the store
// re-validates.
type AgentNotificationLevelsStore struct {
	Path string

	mu sync.Mutex
}

// loadNotificationLevelsLocked reads the whole file (the caller
// holds s.mu). A v1 file (members hold the agents record directly,
// server always null — the Bun decodeFile v1 branch) is accepted.
func (s *AgentNotificationLevelsStore) loadNotificationLevelsLocked() map[string]notificationMemberLevels {
	var raw struct {
		Version int                        `json:"version"`
		Members map[string]json.RawMessage `json:"members"`
	}
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return map[string]notificationMemberLevels{}
	}
	if raw.Version != 1 && raw.Version != 2 {
		return map[string]notificationMemberLevels{}
	}
	members := make(map[string]notificationMemberLevels, len(raw.Members))
	for key, encoded := range raw.Members {
		var member notificationMemberLevels
		if raw.Version == 1 {
			var agents orderedNotificationLevels
			if err := json.Unmarshal(encoded, &agents); err != nil {
				continue
			}
			member = notificationMemberLevels{Agents: agents}
		} else if err := json.Unmarshal(encoded, &member); err != nil {
			// A v2 member with a malformed agents record still
			// contributes its server level when that parses.
			var partial struct {
				Server *string `json:"server"`
			}
			if err := json.Unmarshal(encoded, &partial); err != nil || !validNotificationLevelPtr(partial.Server) {
				continue
			}
			member = notificationMemberLevels{Server: partial.Server}
		}
		if !validNotificationLevelPtr(member.Server) {
			member.Server = nil
		}
		member.Agents = sanitizedNotificationLevels(member.Agents)
		members[key] = member
	}
	return members
}

func validNotificationLevelPtr(level *string) bool {
	return level == nil || IsValidAgentNotificationLevel(*level)
}

// sanitizedNotificationLevels drops entries whose agent id cannot
// ride the wire snapshot (empty or over the 128 UTF-16 identifier
// bound), keeping the newest AgentNotificationLevelsLimit.
func sanitizedNotificationLevels(levels orderedNotificationLevels) orderedNotificationLevels {
	out := orderedNotificationLevels{}
	for _, entry := range levels.entries {
		if strings.TrimSpace(entry.AgentID) == "" || utf16Len(entry.AgentID) > agentWireIdentifierMaxUTF16 {
			continue
		}
		if !IsValidAgentNotificationLevel(entry.Level) {
			continue
		}
		out.set(entry.AgentID, entry.Level)
	}
	return out
}

// saveNotificationLevelsLocked writes the file (the caller holds
// s.mu), pruning members with no server level and no agent levels
// (the Bun #update filter).
func (s *AgentNotificationLevelsStore) saveNotificationLevelsLocked(members map[string]notificationMemberLevels) error {
	kept := make(map[string]notificationMemberLevels, len(members))
	for key, member := range members {
		if member.Server == nil && member.Agents.len() == 0 {
			continue
		}
		kept[key] = member
	}
	return store.WriteJSONAtomic(s.Path, notificationLevelsFile{Version: 2, Members: kept}, 0o644)
}

func snapshotOfNotificationMember(key string, members map[string]notificationMemberLevels, hidden map[string]bool) AgentNotificationLevelsSnapshot {
	snapshot := AgentNotificationLevelsSnapshot{Agents: []AgentNotificationLevelEntry{}}
	member, ok := members[key]
	if !ok {
		return snapshot
	}
	if member.Server != nil {
		server := *member.Server
		snapshot.Server = &server
	}
	for _, entry := range member.Agents.entries {
		if hidden[entry.AgentID] {
			continue
		}
		snapshot.Agents = append(snapshot.Agents, entry)
	}
	return snapshot
}

// Snapshot returns one member's levels, dropping hidden agents
// (the Bun snapshot(memberId, hiddenAgentIds) filter). The agents
// list is never nil.
func (s *AgentNotificationLevelsStore) Snapshot(key string, hidden map[string]bool) AgentNotificationLevelsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return snapshotOfNotificationMember(key, s.loadNotificationLevelsLocked(), hidden)
}

func validateNotificationLevelWrite(agentID string, level *string) error {
	if agentID != "" && (strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16) {
		return errInvalid("agentId is invalid")
	}
	if level != nil && !IsValidAgentNotificationLevel(*level) {
		return errInvalid("level is invalid")
	}
	return nil
}

// SetAgentNotificationLevel sets (or, with a nil level, deletes)
// one agent's level for a member and returns the member's full
// unfiltered snapshot after the write (the Bun set() return; the
// routes re-read through Snapshot to apply the hidden filter).
func (s *AgentNotificationLevelsStore) SetAgentNotificationLevel(key, agentID string, level *string) (AgentNotificationLevelsSnapshot, error) {
	if agentID == "" {
		return AgentNotificationLevelsSnapshot{}, errInvalid("agentId is invalid")
	}
	if err := validateNotificationLevelWrite(agentID, level); err != nil {
		return AgentNotificationLevelsSnapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	members := s.loadNotificationLevelsLocked()
	member := members[key]
	if level == nil {
		member.Agents.delete(agentID)
	} else {
		member.Agents.set(agentID, *level)
	}
	members[key] = member
	if err := s.saveNotificationLevelsLocked(members); err != nil {
		return AgentNotificationLevelsSnapshot{}, err
	}
	return snapshotOfNotificationMember(key, members, nil), nil
}

// SetServerNotificationLevel sets (or, with nil, clears) one
// member's server level and returns the member's full unfiltered
// snapshot after the write.
func (s *AgentNotificationLevelsStore) SetServerNotificationLevel(key string, level *string) (AgentNotificationLevelsSnapshot, error) {
	if err := validateNotificationLevelWrite("", level); err != nil {
		return AgentNotificationLevelsSnapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	members := s.loadNotificationLevelsLocked()
	member := members[key]
	if level == nil {
		member.Server = nil
	} else {
		server := *level
		member.Server = &server
	}
	members[key] = member
	if err := s.saveNotificationLevelsLocked(members); err != nil {
		return AgentNotificationLevelsSnapshot{}, err
	}
	return snapshotOfNotificationMember(key, members, nil), nil
}

// AgentFastModel is one entry of the fast-mode / speed model lists
// (AgentFastModel in ipc-agent-admin.ts). UltrafastServiceTier is
// served only by the speed route; the fast-mode codec has no such
// field.
type AgentFastModel struct {
	Provider             string  `json:"provider"`
	ID                   string  `json:"id"`
	FastServiceTier      string  `json:"fastServiceTier"`
	UltrafastServiceTier *string `json:"ultrafastServiceTier,omitempty"`
}

// AgentFastModelsFunc is the models-catalog seam behind
// /v1/agent-fast-mode/models and /v1/agent-speed/models (Bun
// listFastModels / listSpeedModels over agents.listModels()). A nil
// func serves honest empty lists; the providers lane owns the real
// catalog (with fastServiceTier per model) when it lands.
type AgentFastModelsFunc func(ctx context.Context) ([]AgentFastModel, error)

// sanitizeAgentFastModels projects catalog entries onto the wire:
// entries without a usable fastServiceTier (or with an out-of-codec
// provider/id/tier) are dropped (decodeAgentFastModels), the
// fast-mode route excludes provider "claude" (listFastModels) and
// never carries ultrafastServiceTier, and the list is capped at
// AgentFastModelsListCap. The result is never nil.
func sanitizeAgentFastModels(models []AgentFastModel, includeUltrafast bool, excludeClaude bool) []AgentFastModel {
	out := make([]AgentFastModel, 0, len(models))
	for _, model := range models {
		if excludeClaude && model.Provider == "claude" {
			continue
		}
		if !validIdentifier(model.Provider) || utf16Len(model.Provider) > agentWireIdentifierMaxUTF16 {
			continue
		}
		if !IsValidUsageModel(model.ID) {
			continue
		}
		if model.FastServiceTier == "" || utf16Len(model.FastServiceTier) > AgentFastServiceTierMaxUTF16 {
			continue
		}
		entry := AgentFastModel{
			Provider:        model.Provider,
			ID:              model.ID,
			FastServiceTier: model.FastServiceTier,
		}
		if includeUltrafast && model.UltrafastServiceTier != nil &&
			*model.UltrafastServiceTier != "" && utf16Len(*model.UltrafastServiceTier) <= AgentFastServiceTierMaxUTF16 {
			tier := *model.UltrafastServiceTier
			entry.UltrafastServiceTier = &tier
		}
		out = append(out, entry)
		if len(out) >= AgentFastModelsListCap {
			break
		}
	}
	return out
}
