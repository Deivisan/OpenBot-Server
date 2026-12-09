// Per-agent settings limits (agent-task-limit-v1) and the usage-limit
// seams (agent-usage-limit-v1).
//
// agent-task-limit-v1: POST /v1/admin/agents/task-limit {agentId} ->
// {taskLimit: 1..4|null} and .../update {agentId, taskLimit} -> same.
// The value persists as the `taskLimit` field of agent_json (like the
// memory flags in agent_memories.go): null deletes the key, an absent
// or malformed key reads as null.
//
// agent-usage-limit-v1: POST /v1/agent-usage-limit/list {} ->
// {usageLimits:[{agentId,resetsAt:count|null}], usageLimitedModels:
// [choice], failedModels:[choice]} (each list capped at 500) and
// POST /v1/agent-usage-limit/switch {agentId, provider, model,
// reasoningEffort, providerAccountId?} -> {}. This host has no usage
// gate producer today, so both surfaces sit on seams: a nil snapshot
// func serves honest empty lists, a nil switcher refuses the switch
// with an honest 400 and the capability stays unannounced (routes.go).
// The validators mirror the contracts' regexes (the Rust host's
// limits.rs spells them out): provider OPEN_PROVIDER_ID, the codec
// MODEL pattern, provider account `default|a[0-9a-f]{16}`, and the
// reasoningEffort string(32) bound. Wire lengths are UTF-16 units
// (JS .length), never bytes or runes.
package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"
)

// Agent task-limit bounds (agent-task-limit-v1.ts): the only integer
// range the codec accepts.
const (
	AgentTaskLimitMin = 1
	AgentTaskLimitMax = 4
)

// AgentUsageLimitListCap is AGENT_USAGE_LIMIT_LIST_LIMIT
// (agent-usage-limit-v1.ts): each list of the usage snapshot holds at
// most this many entries on the wire.
const AgentUsageLimitListCap = 500

// AgentUsageReasoningEffortMaxUTF16 is the codec string(32) bound for
// `reasoningEffort`, counted in UTF-16 units.
const AgentUsageReasoningEffortMaxUTF16 = 32

// agentWireIdentifierMaxUTF16 is the admin-wire identifier cap
// (128 UTF-16 units) for ids on these contracts. validIdentifier
// (decodeStringField/decodeAgentID) allows up to 160 bytes and is the
// charset gate; this is the length gate the contracts add on top.
const agentWireIdentifierMaxUTF16 = 128

// IsValidAgentTaskLimit reports whether limit is an accepted
// agent-task-limit choice.
func IsValidAgentTaskLimit(limit int) bool {
	return limit >= AgentTaskLimitMin && limit <= AgentTaskLimitMax
}

// checkContractAgentID applies the admin-wire identifier length cap
// (128 UTF-16 units) on top of the validIdentifier charset gate the
// shared decoders already applied.
func checkContractAgentID(agentID string) error {
	if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16 {
		return errInvalid("invalid agentId")
	}
	return nil
}

// decodeTaskLimitValue decodes the update body's `taskLimit` field:
// null clears (nil), otherwise a JSON number integral in 1..4.
// Anything else (0, 5, 2.5, "3", bool) is a 400.
func decodeTaskLimitValue(encoded json.RawMessage) (*int, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var n float64
	if err := json.Unmarshal(encoded, &n); err != nil {
		return nil, errInvalid("taskLimit is invalid")
	}
	if n != math.Trunc(n) || n < AgentTaskLimitMin || n > AgentTaskLimitMax {
		return nil, errInvalid("taskLimit is invalid")
	}
	value := int(n)
	return &value, nil
}

// --- agent_json taskLimit (mirrors AgentMemoryFlags) -------------------------

// AgentTaskLimitStore is the task-limit surface the routes need.
// *SQLStore implements it over agent_json; tests may fake it.
type AgentTaskLimitStore interface {
	// AgentTaskLimit reads the agent's `taskLimit` field: nil limit
	// with found=true means unset (or malformed, read leniently as
	// unset, the AgentMemoryFlags precedent); found=false means the
	// agent row does not exist.
	AgentTaskLimit(ctx context.Context, agentID string) (limit *int, found bool, err error)
	// SetAgentTaskLimit writes the field: nil deletes the key (a JSON
	// null would not survive the Bun summary validator, the same
	// reasoning SetAgentMemoryFlags uses for memorySource).
	SetAgentTaskLimit(ctx context.Context, agentID string, limit *int) error
}

var _ AgentTaskLimitStore = (*SQLStore)(nil)

// AgentTaskLimit reads the agent's `taskLimit` field from agent_json.
func (s *SQLStore) AgentTaskLimit(ctx context.Context, agentID string) (*int, bool, error) {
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
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rowString(rows[0], "agent_json")), &raw); err != nil {
		return nil, true, nil
	}
	encoded, ok := raw["taskLimit"]
	if !ok || string(encoded) == "null" {
		return nil, true, nil
	}
	var value int
	if err := json.Unmarshal(encoded, &value); err != nil || !IsValidAgentTaskLimit(value) {
		return nil, true, nil
	}
	return &value, true, nil
}

// SetAgentTaskLimit writes (or, with nil, deletes) the agent's
// `taskLimit` field in agent_json. An unknown agent is
// ErrAgentNotFound.
func (s *SQLStore) SetAgentTaskLimit(ctx context.Context, agentID string, limit *int) error {
	if limit != nil && !IsValidAgentTaskLimit(*limit) {
		return errInvalid("taskLimit is invalid")
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return ErrAgentNotFound
		}
		return err
	}
	if len(rows) == 0 {
		return ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	rawJSON := rowString(rows[0], "agent_json")
	if rawJSON != "" {
		if err := json.Unmarshal([]byte(rawJSON), &agent); err != nil {
			return err
		}
	}
	if len(agent) == 0 {
		if idRaw, err := json.Marshal(agentID); err == nil {
			agent["id"] = idRaw
		}
	}
	if limit == nil {
		delete(agent, "taskLimit")
	} else {
		encoded, err := json.Marshal(*limit)
		if err != nil {
			return err
		}
		agent["taskLimit"] = encoded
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

// --- agent-usage-limit-v1 wire shapes, validators and seams ------------------

// Regexes from agent-usage-limit-v1.ts (the Rust limits.rs spellings):
// provider OPEN_PROVIDER_ID, the codec MODEL pattern, and the
// provider account id `default|a[0-9a-f]{16}`.
var (
	usageProviderIDPattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	usageModelPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\],=-]{0,159}$`)
	providerAccountIDPattern = regexp.MustCompile(`^(?:default|a[0-9a-f]{16})$`)
)

// IsValidUsageProviderID reports whether value matches
// OPEN_PROVIDER_ID (`/^[a-z][a-z0-9-]{0,63}$/`).
func IsValidUsageProviderID(value string) bool {
	return usageProviderIDPattern.MatchString(value)
}

// IsValidUsageModel reports whether value matches the codec MODEL
// regex (1-160 chars, alphanumeric first character, then
// alphanumerics and `._:/[],=-`).
func IsValidUsageModel(value string) bool {
	return usageModelPattern.MatchString(value)
}

// IsValidProviderAccountID reports whether value is `default` or
// `a` followed by 16 lowercase hex digits.
func IsValidProviderAccountID(value string) bool {
	return providerAccountIDPattern.MatchString(value)
}

// AgentUsageLimitEntry is one usage-limit hold of the list snapshot:
// {agentId, resetsAt} where resetsAt is a count (epoch ms) or null
// when the hold has no known reset.
type AgentUsageLimitEntry struct {
	AgentID  string   `json:"agentId"`
	ResetsAt *float64 `json:"resetsAt"`
}

// AgentUsageModelChoice is one model choice of the snapshot lists:
// {provider, model, providerAccountId?, reasoningEffort?}.
type AgentUsageModelChoice struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	ProviderAccountID *string `json:"providerAccountId,omitempty"`
	ReasoningEffort   *string `json:"reasoningEffort,omitempty"`
}

// IsValidAgentUsageModelChoice reports whether choice passes the
// codec validators (provider/model regexes, account regex when
// present, reasoningEffort string(32) when present). The list route
// drops choices that fail instead of failing the whole snapshot
// (the Rust snapshot does the same).
func IsValidAgentUsageModelChoice(choice AgentUsageModelChoice) bool {
	if !IsValidUsageProviderID(choice.Provider) || !IsValidUsageModel(choice.Model) {
		return false
	}
	if choice.ProviderAccountID != nil && !IsValidProviderAccountID(*choice.ProviderAccountID) {
		return false
	}
	if choice.ReasoningEffort != nil && utf16Len(*choice.ReasoningEffort) > AgentUsageReasoningEffortMaxUTF16 {
		return false
	}
	return true
}

// AgentUsageLimitSnapshot is the agent-usage-limit-v1 list answer.
type AgentUsageLimitSnapshot struct {
	UsageLimits        []AgentUsageLimitEntry  `json:"usageLimits"`
	UsageLimitedModels []AgentUsageModelChoice `json:"usageLimitedModels"`
	FailedModels       []AgentUsageModelChoice `json:"failedModels"`
}

// sanitized returns the wire-honest form of the snapshot: invalid
// entries dropped (a NaN/Inf resetsAt cannot marshal, a malformed
// choice would fail the contract codec), each list capped at
// AgentUsageLimitListCap, and every list non-nil so the wire renders
// [] instead of null.
func (s AgentUsageLimitSnapshot) sanitized() AgentUsageLimitSnapshot {
	out := AgentUsageLimitSnapshot{
		UsageLimits:        make([]AgentUsageLimitEntry, 0, len(s.UsageLimits)),
		UsageLimitedModels: make([]AgentUsageModelChoice, 0, len(s.UsageLimitedModels)),
		FailedModels:       make([]AgentUsageModelChoice, 0, len(s.FailedModels)),
	}
	for _, entry := range s.UsageLimits {
		if strings.TrimSpace(entry.AgentID) == "" || utf16Len(entry.AgentID) > agentWireIdentifierMaxUTF16 {
			continue
		}
		if entry.ResetsAt != nil && (math.IsNaN(*entry.ResetsAt) || math.IsInf(*entry.ResetsAt, 0)) {
			continue
		}
		out.UsageLimits = append(out.UsageLimits, entry)
		if len(out.UsageLimits) >= AgentUsageLimitListCap {
			break
		}
	}
	out.UsageLimitedModels = validUsageModelChoices(s.UsageLimitedModels)
	out.FailedModels = validUsageModelChoices(s.FailedModels)
	return out
}

func validUsageModelChoices(choices []AgentUsageModelChoice) []AgentUsageModelChoice {
	out := make([]AgentUsageModelChoice, 0, len(choices))
	for _, choice := range choices {
		if !IsValidAgentUsageModelChoice(choice) {
			continue
		}
		out = append(out, choice)
		if len(out) >= AgentUsageLimitListCap {
			break
		}
	}
	return out
}

// AgentUsageLimitSnapshotFunc is the list producer seam: it returns
// the current usage snapshot (holds + model lists). A nil func
// serves honest empty lists; the producer (the usage gate) does not
// exist on this host yet.
type AgentUsageLimitSnapshotFunc func(ctx context.Context) (AgentUsageLimitSnapshot, error)

// AgentUsageLimitSwitchRequest is the validated leave-usage-limit
// move (the switch route body after the codec validators ran).
// ProviderAccountID is nil when the body omitted it or sent null.
type AgentUsageLimitSwitchRequest struct {
	AgentID           string
	Provider          string
	Model             string
	ReasoningEffort   string
	ProviderAccountID *string
}

// AgentUsageLimitSwitcher is the switch producer seam: it applies
// the model switch to the agent (and clears any usage hold). A nil
// switcher makes the route answer an honest 400 and keeps the
// capability unannounced.
type AgentUsageLimitSwitcher interface {
	SwitchAgentUsageLimit(ctx context.Context, req AgentUsageLimitSwitchRequest) error
}
