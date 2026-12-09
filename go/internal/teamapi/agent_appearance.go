// Agent appearance colors (agent-colors-v1, chat-colors-v1): the
// per-agent avatar color and chat bubble color, attached by
// WithAgentAppearance (agent_appearance_routes.go).
//
// Persistence follows the Bun agent record (ipc-agents.ts
// AgentSummary): `avatarColor` and `chatColor` are optional fields of
// the agent_json blob, so here they live in agent_json — the
// AgentMemoryFlags / AgentTaskLimit precedent (a null clear deletes
// the key; an absent or malformed key reads as unset). The two fields
// are independent: setting the chat color never touches the avatar
// color (the Bun updateAgent patch writes each separately).
//
// Wire shapes follow the pinned contracts:
//   - agent-colors-v1: POST /v1/agent-colors {} -> {agents:[{agentId,
//     color}]} and /set {agentId, color|null} -> the fresh snapshot.
//     The agents list is capped at 1000 (codec list bound).
//   - chat-colors-v1: POST /v1/chat-colors {} -> {agents, members} and
//     /set {agentId, color|null} -> the fresh snapshot. Agents cap
//     1000, members cap 100 (the team codec list bounds).
//
// A color is exactly `#rrggbb` lowercase hex (COLOR_PATTERN in both
// contracts, isAvatarColor in ipc-agent-identity.ts); anything else
// (uppercase, short hex, named colors) is a 400.
//
// The members half of chat-colors is NOT per-agent state: member chat
// colors live on the team member roster, which this host does not
// carry in the SQL store (members arrive over Signal/account). It
// rides the MemberChatColorsFunc seam in the routes file: unwired it
// serves an honest empty members list (no member of this host has a
// recorded chat color until the roster producer lands), wired it
// serves the roster projection sanitized to the codec shape.
package teamapi

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Capability names (the pinned *-v1 contracts).
const (
	AgentColorsCapability = "agent-colors-v1"
	ChatColorsCapability  = "chat-colors-v1"
)

// Color list bounds from the team codecs (list(..., 1000) for agents,
// list(..., 100) for chat-color members).
const (
	AgentColorsListCap      = 1000
	ChatColorsAgentsListCap = 1000
	ChatColorsMembersCap    = 100
)

// avatarColorPattern is COLOR_PATTERN / AVATAR_COLOR_PATTERN:
// `#` followed by exactly six lowercase hex digits.
var avatarColorPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// IsValidAvatarColor reports whether color is a wire avatar/chat
// color (`#rrggbb` lowercase).
func IsValidAvatarColor(color string) bool {
	return avatarColorPattern.MatchString(color)
}

// AgentColorEntry is one agents[] entry of a colors snapshot
// (AgentColorEntry / AgentChatColorEntry).
type AgentColorEntry struct {
	AgentID string `json:"agentId"`
	Color   string `json:"color"`
}

// MemberChatColorEntry is one members[] entry of the chat-colors
// snapshot (MemberChatColorEntry).
type MemberChatColorEntry struct {
	MemberID string `json:"memberId"`
	Color    string `json:"color"`
}

// AgentColorsSnapshot is the agent-colors-v1 answer.
type AgentColorsSnapshot struct {
	Agents []AgentColorEntry `json:"agents"`
}

// ChatColorsSnapshot is the chat-colors-v1 answer.
type ChatColorsSnapshot struct {
	Agents  []AgentColorEntry      `json:"agents"`
	Members []MemberChatColorEntry `json:"members"`
}

// AgentAppearanceStore is the agent_json surface the appearance
// routes need. *SQLStore implements it; tests may fake it.
type AgentAppearanceStore interface {
	// AgentAvatarColors reads every agent's avatarColor (valid
	// entries only, roster order, capped at AgentColorsListCap).
	AgentAvatarColors(ctx context.Context) ([]AgentColorEntry, error)
	// SetAgentAvatarColor writes (or, with nil, deletes) one agent's
	// avatarColor. An unknown agent is ErrAgentNotFound; an invalid
	// color is a 400.
	SetAgentAvatarColor(ctx context.Context, agentID string, color *string) error
	// AgentChatColors reads every agent's chatColor (valid entries
	// only, roster order, capped at ChatColorsAgentsListCap).
	AgentChatColors(ctx context.Context) ([]AgentColorEntry, error)
	// SetAgentChatColor writes (or, with nil, deletes) one agent's
	// chatColor. An unknown agent is ErrAgentNotFound.
	SetAgentChatColor(ctx context.Context, agentID string, color *string) error
}

var _ AgentAppearanceStore = (*SQLStore)(nil)

// agentAppearanceReadAll loads every agent row's agent_json field map
// in roster order (sort_order, agent_id — the ListAgents order). A
// missing projections table reads as no agents; a malformed
// agent_json reads as an empty map for that row (the lenient
// per-field precedent).
func (s *SQLStore) agentAppearanceReadAll(ctx context.Context) ([]appearanceAgentRow, error) {
	rows, err := s.db.Query(ctx,
		"SELECT agent_id, agent_json FROM projection_agents ORDER BY sort_order ASC, agent_id ASC")
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]appearanceAgentRow, 0, len(rows))
	for _, row := range rows {
		agent := map[string]json.RawMessage{}
		if rawJSON := rowString(row, "agent_json"); rawJSON != "" {
			_ = json.Unmarshal([]byte(rawJSON), &agent)
		}
		out = append(out, appearanceAgentRow{id: rowString(row, "agent_id"), agent: agent})
	}
	return out, nil
}

type appearanceAgentRow struct {
	id    string
	agent map[string]json.RawMessage
}

// storedColor reads one stored color field leniently: absent, null,
// non-string or off-pattern reads as unset (nil) — the Bun summary
// validator would reject the whole agent; the Go host stays lenient
// per-field like the rest of the projections.
func storedColor(agent map[string]json.RawMessage, key string) *string {
	encoded, ok := agent[key]
	if !ok || string(encoded) == "null" {
		return nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || !IsValidAvatarColor(value) {
		return nil
	}
	return &value
}

func (s *SQLStore) appearanceColors(ctx context.Context, key string, capLimit int) ([]AgentColorEntry, error) {
	rows, err := s.agentAppearanceReadAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AgentColorEntry, 0, len(rows))
	for _, row := range rows {
		color := storedColor(row.agent, key)
		if color == nil {
			continue
		}
		out = append(out, AgentColorEntry{AgentID: row.id, Color: *color})
		if len(out) >= capLimit {
			break
		}
	}
	return out, nil
}

// AgentAvatarColors reads every agent's avatarColor field.
func (s *SQLStore) AgentAvatarColors(ctx context.Context) ([]AgentColorEntry, error) {
	return s.appearanceColors(ctx, "avatarColor", AgentColorsListCap)
}

// AgentChatColors reads every agent's chatColor field.
func (s *SQLStore) AgentChatColors(ctx context.Context) ([]AgentColorEntry, error) {
	return s.appearanceColors(ctx, "chatColor", ChatColorsAgentsListCap)
}

// agentAppearanceReadOne loads one agent's agent_json field map.
// found=false when the agent row (or the projections table) does not
// exist; a malformed agent_json reads as found with an empty map.
func (s *SQLStore) agentAppearanceReadOne(ctx context.Context, agentID string) (map[string]json.RawMessage, bool, error) {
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
	if rawJSON := rowString(rows[0], "agent_json"); rawJSON != "" {
		if err := json.Unmarshal([]byte(rawJSON), &agent); err != nil {
			return map[string]json.RawMessage{}, true, nil
		}
	}
	return agent, true, nil
}

// agentAppearanceWrite persists one agent's agent_json field map
// (the SetAgentMemoryFlags / SetAgentTaskLimit write shape). An
// unknown agent is ErrAgentNotFound.
func (s *SQLStore) agentAppearanceWrite(ctx context.Context, agentID string, agent map[string]json.RawMessage) error {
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

// setAppearanceColorField writes (or, with nil, deletes) one color
// field of one agent. The color is validated before anything is
// written.
func (s *SQLStore) setAppearanceColorField(ctx context.Context, agentID string, key string, color *string) error {
	if color != nil && !IsValidAvatarColor(*color) {
		return errInvalid("color is invalid")
	}
	agent, found, err := s.agentAppearanceReadOne(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return ErrAgentNotFound
	}
	if color == nil {
		delete(agent, key)
	} else {
		encoded, err := json.Marshal(*color)
		if err != nil {
			return err
		}
		agent[key] = encoded
	}
	return s.agentAppearanceWrite(ctx, agentID, agent)
}

// SetAgentAvatarColor writes (or, with nil, deletes) the agent's
// avatarColor field in agent_json.
func (s *SQLStore) SetAgentAvatarColor(ctx context.Context, agentID string, color *string) error {
	return s.setAppearanceColorField(ctx, agentID, "avatarColor", color)
}

// SetAgentChatColor writes (or, with nil, deletes) the agent's
// chatColor field in agent_json.
func (s *SQLStore) SetAgentChatColor(ctx context.Context, agentID string, color *string) error {
	return s.setAppearanceColorField(ctx, agentID, "chatColor", color)
}

// sanitizeAgentColorEntries projects entries onto the wire: invalid
// ids (blank or over the 128 UTF-16 identifier bound) and
// off-pattern colors are dropped, duplicate agent ids keep the first
// entry, the list is capped, and the result is never nil.
func sanitizeAgentColorEntries(entries []AgentColorEntry, capLimit int) []AgentColorEntry {
	out := make([]AgentColorEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.AgentID) == "" || utf16Len(entry.AgentID) > agentWireIdentifierMaxUTF16 {
			continue
		}
		if !IsValidAvatarColor(entry.Color) || seen[entry.AgentID] {
			continue
		}
		seen[entry.AgentID] = true
		out = append(out, entry)
		if len(out) >= capLimit {
			break
		}
	}
	return out
}

// sanitizeMemberChatColorEntries is sanitizeAgentColorEntries for
// the members list (memberId instead of agentId).
func sanitizeMemberChatColorEntries(entries []MemberChatColorEntry, capLimit int) []MemberChatColorEntry {
	out := make([]MemberChatColorEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.MemberID) == "" || utf16Len(entry.MemberID) > agentWireIdentifierMaxUTF16 {
			continue
		}
		if !IsValidAvatarColor(entry.Color) || seen[entry.MemberID] {
			continue
		}
		seen[entry.MemberID] = true
		out = append(out, entry)
		if len(out) >= capLimit {
			break
		}
	}
	return out
}

// filterHiddenColorEntries drops hidden agents from a colors list
// (the Bun visible snapshot: hidden agent ids never ride lists).
func filterHiddenColorEntries(entries []AgentColorEntry, hidden map[string]bool) []AgentColorEntry {
	if len(hidden) == 0 {
		return entries
	}
	out := make([]AgentColorEntry, 0, len(entries))
	for _, entry := range entries {
		if !hidden[entry.AgentID] {
			out = append(out, entry)
		}
	}
	return out
}
