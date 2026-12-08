package teamapi

import (
	"context"
	"encoding/json"
	"unicode/utf16"
	"unicode/utf8"
)

// Store is the minimal read surface the Team API needs. It is deliberately
// narrow: the real implementation lives in `internal/store` (built in
// parallel by another lane) against the same SQLite projections the Bun
// host writes. This interface is the contract the store lane must satisfy;
// reconcile the two by making `internal/store` implement it, keeping these
// semantics:
//
//   - ListAgents reads `projection_agents` (`agent_id, thread_id, model,
//     updated_at, agent_json`), ordered by `sort_order ASC, agent_id ASC`,
//     capped at 500, and returns each row's parsed `agent_json` (the "bot"
//     value the base protocol decoders expect). Rows whose `agent_json` is
//     not valid JSON are skipped.
//   - Agent returns one agent's `agent_json` and found=false (nil error)
//     when the id is unknown.
//   - ListTasks reads `projection_agent_threads` for live tasks only
//     (`archived_at IS NULL`), newest first, capped at 50, and returns the
//     task values in wire shape. An unknown agent is ErrAgentNotFound; a
//     database that predates the registry table lists as empty (no error).
//     The public task id is COALESCE(legacy_task_id, thread_id).
//
// Reconciliation note (2026-12-08): the store lane owns the SQL, the
// driver choice (modernc.org/sqlite, pure Go, cross-compiles to arm64)
// and the obk1 envelope. If its method names differ, adapt this interface
// (not the handlers) and keep the semantics above.
type Store interface {
	ListAgents(ctx context.Context) ([]json.RawMessage, error)
	Agent(ctx context.Context, id string) (json.RawMessage, bool, error)
	ListTasks(ctx context.Context, agentID string) ([]Task, error)
}

// ErrAgentNotFound marks an unknown agent id. Handlers map it to
// 404 `agent_not_found`.
var ErrAgentNotFound = errAgentNotFound()

// Task is one live task (thread) in wire shape, mirroring the Rust
// `task_value` (`crates/openbot-features-a/src/tasks.rs`): the fields the
// `agent-tasks-v1` snapshot carries. Hold and progress are null until a
// producer exists for them; outcome is null unless completed, failed or
// interrupted.
type Task struct {
	ID             string  `json:"id"`
	AgentID        string  `json:"agentId"`
	ThreadID       string  `json:"threadId"`
	Origin         string  `json:"origin"` // "user" or "agent"
	Title          string  `json:"title"`
	State          string  `json:"state"` // "idle", "running", "queued", "closed"
	Outcome        *string `json:"outcome"`
	Hold           any     `json:"hold"`
	ActiveTurnID   *string `json:"activeTurnId"`
	Progress       any     `json:"progress"`
	Error          *string `json:"error"`
	QueuedMessages []any   `json:"queuedMessages"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
	ClosedAt       *string `json:"closedAt"`
}

// truncateUTF16 cuts s to at most max UTF-16 code units. Wire string
// limits are in JS `.length` units (UTF-16), not bytes or runes — see
// `docs/device-bugs-2026-12-08.md`. A trailing lone surrogate is dropped
// so the result stays valid UTF-8.
func truncateUTF16(s string, max int) string {
	if max < 0 {
		return ""
	}
	units := utf16.Encode([]rune(s))
	if len(units) <= max {
		return s
	}
	units = units[:max]
	// A trailing HIGH surrogate (0xD800-0xDBFF) lost its low half to the
	// cut; drop it so the result stays valid. A trailing low surrogate
	// is always paired: utf16.Encode only emits well-formed pairs, so a
	// low surrogate here still has its high half just before it.
	if len(units) > 0 {
		last := units[len(units)-1]
		if last >= 0xD800 && last <= 0xDBFF {
			units = units[:len(units)-1]
		}
	}
	return string(utf16.Decode(units))
}

// validIdentifier reports whether id is a usable agent/task identifier:
// non-empty, at most 160 characters, no whitespace or control characters.
// Mirrors the contracts' `identifier` decoder intent without guessing a
// narrower charset (ids are UUIDs or slugs in practice).
func validIdentifier(id string) bool {
	if id == "" || len(id) > 160 {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r == utf8.RuneError {
			return false
		}
	}
	return true
}
