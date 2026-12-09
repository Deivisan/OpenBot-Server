// Agent settings cluster, persistence layer (routes in
// agent_access_routes.go): per-agent own flags in agent_json, the
// host agent-defaults preference file, and the agent-access
// preference file. Covers agent-access-v1, agent-defaults-v1,
// agent-new-chat-v1, agent-host-settings-v1, agent-admin-v1,
// agent-plan-card-v1, agent-pending-runtime-v1,
// agent-model-inputs-v1 (seam type) and agent-update-v1 (seam type).
//
// Persistence follows the Bun host (fork pin 5221b9a222):
//
//   - Per-agent flags are fields of the agent record (ipc-agents.ts
//     AgentSummary / UpdateAgentInput), so here they live in
//     agent_json — the AgentMemoryFlags / AgentTaskLimit precedent:
//     allowAutomation, allowNewChat, quickAcknowledgement,
//     busyMessageMode, computerUse, access and pendingRuntime are
//     optional own values; null/absent means "follow the host
//     default" (agentAutomationAllowed / agentNewChatAllowed /
//     agentQuickAcknowledgementEnabled in ipc-agents.ts). Clearing a
//     flag deletes the key (a JSON null would not survive the Bun
//     summary validator for the boolean fields).
//   - autoApprove is NOT an AgentSummary field in Bun; the approval
//     automation preference (ipc-approvals.ts) carries it per agent
//     with defaultAutoApprove=true. This host has no approval
//     preference producer, so the per-agent override rides
//     agent_json `autoApprove` (absent reads true, the Bun default)
//     and autoApproveLocked is honestly false: no lock producer
//     exists here (the field only ever widens permission in
//     agentPermissionLevel). Documented divergence for the
//     coordinator: if the approvals preference lands, move the read.
//   - The host defaults (agent-defaults-v1) and the access matrix
//     (agent-access-v1) are host-wide settings. The fork's contract
//     packages do not name their Bun files (they live in the desktop
//     main package), so this host persists them as its own
//     preference files in userData — openbot-agent-defaults-v1.json
//     and openbot-agent-access-v1.json, the
//     openbot-*-v1.json naming of the memory-preferences precedent —
//     written atomically through store.WriteJSONAtomic. Only
//     validated values are written; reads validate field-by-field
//     and fall back to the compiled defaults (a corrupt file reads
//     as defaults, never an error).
//
// Semantics mirrored from the contracts (ipc-agents.ts,
// ipc-agent-admin.ts, ipc-agent-access.ts, ipc-queue.ts):
//
//   - DEFAULT_AGENT_DEFAULTS: allowAutomation/allowNewChat/
//     quickAcknowledgement false, planStartAfterMs 10000 (null or a
//     multiple of 1000 in 5000..2147483647), automationRunsPerHour
//     30 (1..10000), commitCoAuthor true; busy mode default
//     "steer" (DEFAULT_BUSY_MESSAGE_MODE).
//   - computerUse enabled = stored != false (agentComputerUseEnabled).
//   - access default "full" (DEFAULT_AGENT_ACCESS); "workspace" is
//     the restrictive mode.
//   - Access levels none<view<chat<manage; an agent unlisted in
//     `everyone` defaults to "manage" (everyoneLevel in the UI) and
//     unlisted in a role defaults to "none" (roleLevel); a member's
//     effective level is the max of everyone and their roles
//     (memberLevel). Role names are trimmed and must be non-blank
//     (<=100 UTF-16 units); at most 100 roles with unique ids; at
//     most 1000 level entries and 1000 member ids per role.
package teamapi

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability names (the pinned *-v1 contracts).
const (
	AgentAccessCapability         = "agent-access-v1"
	AgentDefaultsCapability       = "agent-defaults-v1"
	AgentNewChatCapability        = "agent-new-chat-v1"
	AgentHostSettingsCapability   = "agent-host-settings-v1"
	AgentAdminCapability          = "agent-admin-v1"
	AgentPlanCardCapability       = "agent-plan-card-v1"
	AgentPendingRuntimeCapability = "agent-pending-runtime-v1"
	AgentModelInputsCapability    = "agent-model-inputs-v1"
	AgentUpdateCapability         = "agent-update-v1"
)

// Access/defaults bounds from the pinned contracts.
const (
	// AgentAccessLevelsCap is the team codec levels bound (1000
	// entries per levels record).
	AgentAccessLevelsCap = 1000
	// AgentAccessRolesCap is the team codec roles bound.
	AgentAccessRolesCap = 100
	// AgentAccessMembersCap is the per-role memberIds bound.
	AgentAccessMembersCap = 1000
	// AgentAccessRoleNameMaxUTF16 is AGENT_ACCESS_ROLE_NAME_LIMIT.
	AgentAccessRoleNameMaxUTF16 = 100
	// AgentDefaultsMaxAgents is AGENT_DEFAULTS_MAX_AGENTS.
	AgentDefaultsMaxAgents = 1000
	// AgentModelInputsListCap is the model-inputs codec list bound.
	AgentModelInputsListCap = 10_000
	// AgentModelInputsMaxUTF16 is the codec string(160) bound for a
	// model id in the model-inputs list.
	AgentModelInputsMaxUTF16 = 160
)

// Busy message modes (BUSY_MESSAGE_MODES / DEFAULT_BUSY_MESSAGE_MODE
// in ipc-queue.ts).
const (
	AgentBusyModeQueue = "queue"
	AgentBusyModeSteer = "steer"
	// DefaultAgentBusyMessageMode is the host default busy mode.
	DefaultAgentBusyMessageMode = AgentBusyModeSteer
)

// IsValidAgentBusyMessageMode reports whether mode is queue/steer.
func IsValidAgentBusyMessageMode(mode string) bool {
	return mode == AgentBusyModeQueue || mode == AgentBusyModeSteer
}

// Agent access levels (AGENT_ACCESS_LEVELS in ipc-agent-access.ts).
const (
	AgentAccessLevelNone   = "none"
	AgentAccessLevelView   = "view"
	AgentAccessLevelChat   = "chat"
	AgentAccessLevelManage = "manage"
)

// AgentAccessLevelRank mirrors agentAccessRank: none<view<chat<
// manage, -1 for anything else.
func AgentAccessLevelRank(level string) int {
	switch level {
	case AgentAccessLevelNone:
		return 0
	case AgentAccessLevelView:
		return 1
	case AgentAccessLevelChat:
		return 2
	case AgentAccessLevelManage:
		return 3
	}
	return -1
}

// IsValidAgentAccessLevel reports whether level is a known level.
func IsValidAgentAccessLevel(level string) bool {
	return AgentAccessLevelRank(level) >= 0
}

// --- host agent defaults (agent-defaults-v1) ----------------------------------

// AgentDefaults is the host-wide agent defaults record
// (AgentDefaults in ipc-agents.ts).
type AgentDefaults struct {
	AllowAutomation       bool `json:"allowAutomation"`
	AllowNewChat          bool `json:"allowNewChat"`
	QuickAcknowledgement  bool `json:"quickAcknowledgement"`
	PlanStartAfterMs      *int `json:"planStartAfterMs"`
	AutomationRunsPerHour int  `json:"automationRunsPerHour"`
	CommitCoAuthor        bool `json:"commitCoAuthor"`
}

// Plan-start / automation bounds (ipc-agents.ts).
const (
	AgentPlanStartMinMs     = 5_000
	AgentPlanStartMaxMs     = 2_147_483_647
	AgentAutomationRunsMin  = 1
	AgentAutomationRunsMax  = 10_000
	DefaultPlanStartAfterMs = 10_000
	DefaultAutomationRuns   = 30
)

// DefaultAgentDefaults is DEFAULT_AGENT_DEFAULTS (ipc-agents.ts).
var DefaultAgentDefaults = AgentDefaults{
	AllowAutomation:       false,
	AllowNewChat:          false,
	QuickAcknowledgement:  false,
	PlanStartAfterMs:      agentDefaultPlanStartPtr(),
	AutomationRunsPerHour: DefaultAutomationRuns,
	CommitCoAuthor:        true,
}

// agentDefaultPlanStartPtr returns a fresh pointer to the compiled
// plan-start default (callers must never share — and mutate — the
// package-level DefaultAgentDefaults pointer).
func agentDefaultPlanStartPtr() *int {
	value := DefaultPlanStartAfterMs
	return &value
}

func cloneAgentPlanStartPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// IsValidPlanStartAfterMs reports whether value passes
// isPlanStartAfterMs: null, or a safe integer multiple of 1000 in
// 5000..2147483647.
func IsValidPlanStartAfterMs(value *int) bool {
	if value == nil {
		return true
	}
	v := *value
	return v >= AgentPlanStartMinMs && v <= AgentPlanStartMaxMs && v%1000 == 0
}

// IsValidAutomationRunsPerHour reports whether value passes
// isAutomationRunsPerHour: a safe integer in 1..10000.
func IsValidAutomationRunsPerHour(value int) bool {
	return value >= AgentAutomationRunsMin && value <= AgentAutomationRunsMax
}

// IsValidAgentDefaultsValues reports whether every field of d passes
// its ipc-agents validator.
func IsValidAgentDefaultsValues(d AgentDefaults) bool {
	return IsValidPlanStartAfterMs(d.PlanStartAfterMs) &&
		IsValidAutomationRunsPerHour(d.AutomationRunsPerHour)
}

// AgentDefaultsFileName is the Go host's preference file for the
// agent defaults (userData).
const AgentDefaultsFileName = "openbot-agent-defaults-v1.json"

// agentDefaultsFile is the on-disk shape.
type agentDefaultsFile struct {
	Version         int           `json:"version"`
	Defaults        AgentDefaults `json:"defaults"`
	BusyMessageMode string        `json:"busyMessageMode"`
}

// AgentDefaultsStore is the agent-defaults preference file. Load
// reads on demand (field-validated, falling back to the compiled
// defaults); Save validates then writes atomically.
type AgentDefaultsStore struct {
	Path string

	mu sync.Mutex
}

// Load returns the saved defaults plus the host busy mode, with each
// field validated independently (an invalid field falls back to its
// compiled default, mirroring the lenient per-field reads of the
// memory preference stores).
func (s *AgentDefaultsStore) Load() (AgentDefaults, string) {
	defaults := DefaultAgentDefaults
	defaults.PlanStartAfterMs = cloneAgentPlanStartPtr(defaults.PlanStartAfterMs)
	busy := DefaultAgentBusyMessageMode
	var f agentDefaultsFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != 1 {
		return defaults, busy
	}
	if IsValidPlanStartAfterMs(f.Defaults.PlanStartAfterMs) {
		defaults.PlanStartAfterMs = f.Defaults.PlanStartAfterMs
	}
	if IsValidAutomationRunsPerHour(f.Defaults.AutomationRunsPerHour) {
		defaults.AutomationRunsPerHour = f.Defaults.AutomationRunsPerHour
	}
	defaults.AllowAutomation = f.Defaults.AllowAutomation
	defaults.AllowNewChat = f.Defaults.AllowNewChat
	defaults.QuickAcknowledgement = f.Defaults.QuickAcknowledgement
	defaults.CommitCoAuthor = f.Defaults.CommitCoAuthor
	if IsValidAgentBusyMessageMode(f.BusyMessageMode) {
		busy = f.BusyMessageMode
	}
	return defaults, busy
}

// Save persists defaults + busy mode after validation.
func (s *AgentDefaultsStore) Save(defaults AgentDefaults, busy string) error {
	if !IsValidAgentDefaultsValues(defaults) || !IsValidAgentBusyMessageMode(busy) {
		return errInvalid("Invalid agent defaults.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return store.WriteJSONAtomic(s.Path, agentDefaultsFile{
		Version: 1, Defaults: defaults, BusyMessageMode: busy,
	}, 0o644)
}

// --- agent access matrix (agent-access-v1) ------------------------------------

// AgentAccessFileName is the Go host's preference file for the
// access matrix (userData).
const AgentAccessFileName = "openbot-agent-access-v1.json"

// AgentAccessRole is one role of the access matrix
// (AgentAccessRole in ipc-agent-access.ts).
type AgentAccessRole struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Agents    map[string]string `json:"agents"`
	MemberIDs []string          `json:"memberIds"`
}

// AgentAccessState is the persisted matrix: the optimistic-concurrency
// revision plus the everyone levels and roles.
type AgentAccessState struct {
	Revision int               `json:"revision"`
	Everyone map[string]string `json:"everyone"`
	Roles    []AgentAccessRole `json:"roles"`
}

// agentAccessFile is the on-disk shape.
type agentAccessFile struct {
	Version int `json:"version"`
	AgentAccessState
}

// AgentAccessStore is the agent-access preference file. Load reads
// on demand and sanitizes (invalid entries dropped, names trimmed,
// member ids and role ids deduplicated); a missing/corrupt file
// reads as the empty matrix at revision 0.
type AgentAccessStore struct {
	Path string

	mu sync.Mutex
}

// sanitizedAgentAccessLevels drops entries whose agent id cannot
// ride the wire (blank or over the 128 UTF-16 identifier bound) or
// whose level is unknown, keeping at most AgentAccessLevelsCap
// entries in sorted-key order (deterministic reads).
func sanitizedAgentAccessLevels(levels map[string]string) map[string]string {
	out := make(map[string]string, len(levels))
	keys := make([]string, 0, len(levels))
	for agentID := range levels {
		keys = append(keys, agentID)
	}
	sort.Strings(keys)
	for _, agentID := range keys {
		if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16 ||
			!IsValidAgentAccessLevel(levels[agentID]) {
			continue
		}
		out[agentID] = levels[agentID]
		if len(out) >= AgentAccessLevelsCap {
			break
		}
	}
	return out
}

// sanitizedAgentAccessRoles projects roles onto the wire-valid
// shape: identifier id, trimmed non-blank name <=100 UTF-16 units,
// sanitized level maps, deduplicated member ids (<=1000), unique
// role ids (first wins), at most AgentAccessRolesCap roles.
func sanitizedAgentAccessRoles(roles []AgentAccessRole) []AgentAccessRole {
	out := make([]AgentAccessRole, 0, len(roles))
	seen := make(map[string]bool, len(roles))
	for _, role := range roles {
		if strings.TrimSpace(role.ID) == "" || utf16Len(role.ID) > agentWireIdentifierMaxUTF16 {
			continue
		}
		name := strings.TrimSpace(role.Name)
		if name == "" || utf16Len(role.Name) > AgentAccessRoleNameMaxUTF16 {
			continue
		}
		if seen[role.ID] {
			continue
		}
		seen[role.ID] = true
		members := make([]string, 0, len(role.MemberIDs))
		memberSeen := make(map[string]bool, len(role.MemberIDs))
		for _, memberID := range role.MemberIDs {
			if strings.TrimSpace(memberID) == "" || utf16Len(memberID) > agentWireIdentifierMaxUTF16 ||
				memberSeen[memberID] {
				continue
			}
			memberSeen[memberID] = true
			members = append(members, memberID)
			if len(members) >= AgentAccessMembersCap {
				break
			}
		}
		out = append(out, AgentAccessRole{
			ID: role.ID, Name: name,
			Agents: sanitizedAgentAccessLevels(role.Agents), MemberIDs: members,
		})
		if len(out) >= AgentAccessRolesCap {
			break
		}
	}
	return out
}

// Load returns the sanitized persisted matrix.
func (s *AgentAccessStore) Load() AgentAccessState {
	empty := AgentAccessState{Revision: 0, Everyone: map[string]string{}, Roles: []AgentAccessRole{}}
	var f agentAccessFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != 1 {
		return empty
	}
	state := f.AgentAccessState
	if state.Revision < 0 {
		state.Revision = 0
	}
	state.Everyone = sanitizedAgentAccessLevels(state.Everyone)
	state.Roles = sanitizedAgentAccessRoles(state.Roles)
	return state
}

// Save persists the matrix after sanitization (the routes validate
// strictly before calling; the store re-sanitizes defensively).
func (s *AgentAccessStore) Save(state AgentAccessState) error {
	if state.Revision < 0 {
		return errInvalid("Invalid agent access change.")
	}
	clean := AgentAccessState{
		Revision: state.Revision,
		Everyone: sanitizedAgentAccessLevels(state.Everyone),
		Roles:    sanitizedAgentAccessRoles(state.Roles),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return store.WriteJSONAtomic(s.Path, agentAccessFile{Version: 1, AgentAccessState: clean}, 0o644)
}

// AgentAccessEffectiveLevel is one member's effective level for one
// agent (memberLevel): max(everyone ?? "manage", roles' levels ??
// "none") over the roles containing memberID. Exported for the
// coordinator: this is the predicate the hidden-agent filter would
// consult for access-blocked agents ("none" = blocked).
func AgentAccessEffectiveLevel(state AgentAccessState, memberID, agentID string) string {
	everyone := state.Everyone[agentID]
	if _, ok := state.Everyone[agentID]; !ok {
		everyone = AgentAccessLevelManage
	}
	best := AgentAccessLevelRank(everyone)
	for _, role := range state.Roles {
		member := false
		for _, id := range role.MemberIDs {
			if id == memberID {
				member = true
				break
			}
		}
		if !member {
			continue
		}
		level := AgentAccessLevelNone
		if value, ok := role.Agents[agentID]; ok {
			level = value
		}
		if rank := AgentAccessLevelRank(level); rank > best {
			best = rank
		}
	}
	switch best {
	case 0:
		return AgentAccessLevelNone
	case 1:
		return AgentAccessLevelView
	case 2:
		return AgentAccessLevelChat
	default:
		return AgentAccessLevelManage
	}
}

// AgentAccessMine computes the snapshot `mine` record for one member:
// an entry per agent mentioned by `everyone` or by a role containing
// the member, at the member's effective level. Hidden agents are
// dropped. The result is never nil.
func AgentAccessMine(state AgentAccessState, memberID string, hidden map[string]bool) map[string]string {
	mentioned := make(map[string]bool)
	for agentID := range state.Everyone {
		mentioned[agentID] = true
	}
	for _, role := range state.Roles {
		for _, id := range role.MemberIDs {
			if id == memberID {
				for agentID := range role.Agents {
					mentioned[agentID] = true
				}
			}
		}
	}
	out := make(map[string]string, len(mentioned))
	for agentID := range mentioned {
		if hidden[agentID] {
			continue
		}
		out[agentID] = AgentAccessEffectiveLevel(state, memberID, agentID)
	}
	return out
}

// visibleAgentAccessLevels drops hidden agents from a levels record.
func visibleAgentAccessLevels(levels map[string]string, hidden map[string]bool) map[string]string {
	if len(hidden) == 0 {
		return levels
	}
	out := make(map[string]string, len(levels))
	for agentID, level := range levels {
		if !hidden[agentID] {
			out[agentID] = level
		}
	}
	return out
}

// visibleAgentAccessRoles drops hidden agents from every role's
// levels (the roles themselves stay: a role with no visible agents
// is still a role).
func visibleAgentAccessRoles(roles []AgentAccessRole, hidden map[string]bool) []AgentAccessRole {
	if len(hidden) == 0 {
		return roles
	}
	out := make([]AgentAccessRole, len(roles))
	for i, role := range roles {
		out[i] = AgentAccessRole{
			ID: role.ID, Name: role.Name,
			Agents: visibleAgentAccessLevels(role.Agents, hidden), MemberIDs: role.MemberIDs,
		}
	}
	return out
}

// --- per-agent own settings (agent_json) --------------------------------------

// AgentPendingRuntime is the persisted pending runtime
// (AgentPendingRuntime in ipc-agents.ts): the model switch queued
// for the agent's next turn.
type AgentPendingRuntime struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	ReasoningEffort   string  `json:"reasoningEffort"`
	ProviderAccountID *string `json:"providerAccountId,omitempty"`
}

// IsValidAgentPendingRuntime reports whether runtime passes the
// persist validators: provider/model regexes and the provider
// account pattern from the team codec, plus the reasoning-effort
// enum the Bun summary validator requires (isAgentPendingRuntime).
func IsValidAgentPendingRuntime(runtime *AgentPendingRuntime) bool {
	if runtime == nil {
		return false
	}
	if !IsValidUsageProviderID(runtime.Provider) || !IsValidUsageModel(runtime.Model) ||
		!IsAgentReasoningEffort(runtime.ReasoningEffort) {
		return false
	}
	if runtime.ProviderAccountID != nil && !IsValidProviderAccountID(*runtime.ProviderAccountID) {
		return false
	}
	return true
}

// AgentOwnSettingsValues are one agent's own (nullable) settings
// fields as stored in agent_json: a nil pointer means unset (follow
// the host default) — or malformed, read leniently as unset.
type AgentOwnSettingsValues struct {
	AllowAutomation      *bool
	AllowNewChat         *bool
	QuickAcknowledgement *bool
	BusyMessageMode      *string
	ComputerUse          *bool
	Access               *string
	AutoApprove          *bool
	PendingRuntime       *AgentPendingRuntime
	// Provider/Model/ReasoningEffort are the agent's CURRENT runtime
	// identity from agent_json, read leniently ("" when unset or
	// malformed). The pending-runtime update seeds its merge from
	// these when no pending runtime is stored yet (Bun derives the
	// swap from the previous agent state instead of demanding a
	// complete runtime on the first change).
	Provider        string
	Model           string
	ReasoningEffort string
}

// AgentOwnSettingsPatch is one write to an agent's own settings: a
// non-nil field sets that own value; the Clear* flags delete the key
// (the "default" choice / nullable busy mode). Access and
// pendingRuntime only ever set (no route clears them).
type AgentOwnSettingsPatch struct {
	AllowAutomation      *bool
	ClearAllowAutomation bool
	AllowNewChat         *bool
	ClearAllowNewChat    bool
	QuickAcknowledgement *bool
	ClearQuickAck        bool
	BusyMessageMode      *string
	ClearBusyMessageMode bool
	ComputerUse          *bool
	Access               *string
	AutoApprove          *bool
	PendingRuntime       *AgentPendingRuntime
}

// AgentOwnSettingsRow is one agent's id plus own settings (the
// agent-defaults overview agents[] source).
type AgentOwnSettingsRow struct {
	AgentID string
	Values  AgentOwnSettingsValues
}

// AgentPerAgentSettingsStore is the agent_json surface the
// access/defaults routes need. *SQLStore implements it; tests may
// fake it.
type AgentPerAgentSettingsStore interface {
	// AgentOwnSettings reads one agent's own settings fields:
	// found=false means the agent row does not exist.
	AgentOwnSettings(ctx context.Context, agentID string) (AgentOwnSettingsValues, bool, error)
	// SetAgentOwnSettings applies one patch: an unknown agent is
	// ErrAgentNotFound; an invalid value is a 400.
	SetAgentOwnSettings(ctx context.Context, agentID string, patch AgentOwnSettingsPatch) error
	// ListAgentOwnSettings reads every agent's own settings in
	// roster order.
	ListAgentOwnSettings(ctx context.Context) ([]AgentOwnSettingsRow, error)
}

var _ AgentPerAgentSettingsStore = (*SQLStore)(nil)

func decodeStoredOwnBool(agent map[string]json.RawMessage, key string) *bool {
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

func decodeStoredOwnString(agent map[string]json.RawMessage, key string) *string {
	encoded, ok := agent[key]
	if !ok || string(encoded) == "null" {
		return nil
	}
	var value string
	if json.Unmarshal(encoded, &value) != nil {
		return nil
	}
	return &value
}

func decodeOwnSettings(agent map[string]json.RawMessage) AgentOwnSettingsValues {
	values := AgentOwnSettingsValues{
		AllowAutomation:      decodeStoredOwnBool(agent, "allowAutomation"),
		AllowNewChat:         decodeStoredOwnBool(agent, "allowNewChat"),
		QuickAcknowledgement: decodeStoredOwnBool(agent, "quickAcknowledgement"),
		ComputerUse:          decodeStoredOwnBool(agent, "computerUse"),
		AutoApprove:          decodeStoredOwnBool(agent, "autoApprove"),
	}
	if mode := decodeStoredOwnString(agent, "busyMessageMode"); mode != nil && IsValidAgentBusyMessageMode(*mode) {
		values.BusyMessageMode = mode
	}
	if access := decodeStoredOwnString(agent, "access"); access != nil &&
		(*access == "full" || *access == "workspace") {
		values.Access = access
	}
	if encoded, ok := agent["pendingRuntime"]; ok && string(encoded) != "null" {
		var runtime AgentPendingRuntime
		if json.Unmarshal(encoded, &runtime) == nil && IsValidAgentPendingRuntime(&runtime) {
			values.PendingRuntime = &runtime
		}
	}
	if provider := decodeStoredOwnString(agent, "provider"); provider != nil {
		values.Provider = *provider
	}
	if model := decodeStoredOwnString(agent, "model"); model != nil {
		values.Model = *model
	}
	if effort := decodeStoredOwnString(agent, "reasoningEffort"); effort != nil {
		values.ReasoningEffort = *effort
	}
	return values
}

// AgentOwnSettings reads one agent's own settings fields.
func (s *SQLStore) AgentOwnSettings(ctx context.Context, agentID string) (AgentOwnSettingsValues, bool, error) {
	agent, found, err := s.agentAppearanceReadOne(ctx, agentID)
	if err != nil || !found {
		return AgentOwnSettingsValues{}, found, err
	}
	return decodeOwnSettings(agent), true, nil
}

// ListAgentOwnSettings reads every agent's own settings in roster
// order.
func (s *SQLStore) ListAgentOwnSettings(ctx context.Context) ([]AgentOwnSettingsRow, error) {
	rows, err := s.agentAppearanceReadAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AgentOwnSettingsRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, AgentOwnSettingsRow{AgentID: row.id, Values: decodeOwnSettings(row.agent)})
	}
	return out, nil
}

// SetAgentOwnSettings applies one patch to an agent's own settings
// in agent_json. Set wins over clear when both are given (callers
// never send both).
// PromotePendingRuntime applies a stored pending runtime to the
// agent's live identity (provider/model/reasoningEffort in
// agent_json + the model column) and clears the pending slot,
// returning the promoted model. Without a valid pending runtime it
// reports promoted=false and changes nothing. The turns driver
// calls this at turn start (Bun consumes the queued switch when the
// next turn drains); the picker's pending-only write previously
// never reached the model column, so turns kept the old model.
func (s *SQLStore) PromotePendingRuntime(ctx context.Context, agentID string) (string, bool, error) {
	agent, found, err := s.agentAppearanceReadOne(ctx, agentID)
	if err != nil || !found {
		return "", false, err
	}
	values := decodeOwnSettings(agent)
	if values.PendingRuntime == nil {
		return "", false, nil
	}
	runtime := values.PendingRuntime
	set := func(key, value string) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		agent[key] = encoded
		return nil
	}
	if err := set("provider", runtime.Provider); err != nil {
		return "", false, err
	}
	if err := set("model", runtime.Model); err != nil {
		return "", false, err
	}
	if err := set("reasoningEffort", runtime.ReasoningEffort); err != nil {
		return "", false, err
	}
	delete(agent, "pendingRuntime")
	if err := s.agentAppearanceWrite(ctx, agentID, agent); err != nil {
		return "", false, err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET model = ? WHERE agent_id = ?",
		runtime.Model, agentID); err != nil {
		return "", false, err
	}
	return runtime.Model, true, nil
}

func (s *SQLStore) SetAgentOwnSettings(ctx context.Context, agentID string, patch AgentOwnSettingsPatch) error {
	if patch.BusyMessageMode != nil && !IsValidAgentBusyMessageMode(*patch.BusyMessageMode) {
		return errInvalid("busyMessageMode is invalid")
	}
	if patch.Access != nil && *patch.Access != "full" && *patch.Access != "workspace" {
		return errInvalid("access is invalid")
	}
	if patch.PendingRuntime != nil && !IsValidAgentPendingRuntime(patch.PendingRuntime) {
		return errInvalid("Invalid pending runtime.")
	}
	agent, found, err := s.agentAppearanceReadOne(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return ErrAgentNotFound
	}
	setBool := func(key string, value *bool, clear bool) error {
		switch {
		case value != nil:
			encoded, err := json.Marshal(*value)
			if err != nil {
				return err
			}
			agent[key] = encoded
		case clear:
			delete(agent, key)
		}
		return nil
	}
	if err := setBool("allowAutomation", patch.AllowAutomation, patch.ClearAllowAutomation); err != nil {
		return err
	}
	if err := setBool("allowNewChat", patch.AllowNewChat, patch.ClearAllowNewChat); err != nil {
		return err
	}
	if err := setBool("quickAcknowledgement", patch.QuickAcknowledgement, patch.ClearQuickAck); err != nil {
		return err
	}
	if err := setBool("computerUse", patch.ComputerUse, false); err != nil {
		return err
	}
	if err := setBool("autoApprove", patch.AutoApprove, false); err != nil {
		return err
	}
	switch {
	case patch.BusyMessageMode != nil:
		encoded, err := json.Marshal(*patch.BusyMessageMode)
		if err != nil {
			return err
		}
		agent["busyMessageMode"] = encoded
	case patch.ClearBusyMessageMode:
		delete(agent, "busyMessageMode")
	}
	if patch.Access != nil {
		encoded, err := json.Marshal(*patch.Access)
		if err != nil {
			return err
		}
		agent["access"] = encoded
	}
	if patch.PendingRuntime != nil {
		encoded, err := json.Marshal(patch.PendingRuntime)
		if err != nil {
			return err
		}
		agent["pendingRuntime"] = encoded
	}
	return s.agentAppearanceWrite(ctx, agentID, agent)
}

// --- model-inputs + marketplace seams ------------------------------------------

// AgentModelInputEntry is one models[] entry of the model-inputs
// list (agent-model-inputs-v1): a provider model and the input kinds
// it accepts ("image" | "pdf").
type AgentModelInputEntry struct {
	Provider string   `json:"provider"`
	ID       string   `json:"id"`
	Inputs   []string `json:"inputs"`
}

// IsValidAgentModelInputKind reports whether kind is image/pdf.
func IsValidAgentModelInputKind(kind string) bool {
	return kind == "image" || kind == "pdf"
}

// sanitizeAgentModelInputs projects catalog entries onto the wire:
// entries with an unusable provider (identifier bound) or id
// (string(160) bound, non-blank) are dropped, inputs are filtered
// to the known kinds and deduplicated, and the list is capped. The
// result is never nil.
func sanitizeAgentModelInputs(entries []AgentModelInputEntry) []AgentModelInputEntry {
	out := make([]AgentModelInputEntry, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Provider) == "" || utf16Len(entry.Provider) > agentWireIdentifierMaxUTF16 ||
			!validIdentifier(entry.Provider) {
			continue
		}
		if strings.TrimSpace(entry.ID) == "" || utf16Len(entry.ID) > AgentModelInputsMaxUTF16 {
			continue
		}
		inputs := make([]string, 0, len(entry.Inputs))
		seen := make(map[string]bool, len(entry.Inputs))
		for _, kind := range entry.Inputs {
			if IsValidAgentModelInputKind(kind) && !seen[kind] {
				seen[kind] = true
				inputs = append(inputs, kind)
				if len(inputs) >= 2 {
					break
				}
			}
		}
		out = append(out, AgentModelInputEntry{Provider: entry.Provider, ID: entry.ID, Inputs: inputs})
		if len(out) >= AgentModelInputsListCap {
			break
		}
	}
	return out
}

// AgentModelInputsFunc is the model-inputs catalog seam behind
// /v1/agent-model-inputs/list (Bun: the providers' model options
// projected to their inputs). A nil func serves an honest empty
// list and keeps the capability unannounced; the providers lane
// owns the real catalog.
type AgentModelInputsFunc func(ctx context.Context) ([]AgentModelInputEntry, error)

// AgentMarketplaceUpdateRequest is the validated
// update-marketplace move (agent-update-v1).
type AgentMarketplaceUpdateRequest struct {
	AgentID   string
	ListingID string
	Timezone  string
}

// AgentMarketplaceUpdater is the marketplace update seam
// (agent-update-v1): applies the marketplace listing's latest
// version to an existing agent and returns the agent's (possibly
// renamed) display name. A nil updater makes the route answer the
// honest marketplace-gate 400 and keeps the capability unannounced,
// exactly like the Bun route without the marketplaceAgents service
// (the extras Gate pattern for agent-install-v1).
type AgentMarketplaceUpdater interface {
	UpdateMarketplaceAgent(ctx context.Context, req AgentMarketplaceUpdateRequest) (name string, err error)
}
