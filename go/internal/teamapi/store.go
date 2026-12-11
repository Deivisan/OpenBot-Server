package teamapi

import (
	"context"
	"encoding/json"
	"unicode/utf16"
)

// Store is the read/write surface the Team API needs. It is deliberately
// narrow: the real implementation lives in `internal/store` (SQLite
// projections the Bun host writes) behind the `SQLStore` adapter in
// `sqlstore.go`; the semantics below are the contract that adapter must
// satisfy:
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
//   - RequireAgent returns the agent's current thread id from
//     `projection_agents` (ErrAgentNotFound when unknown). The thread id
//     may be empty when the agent has no conversation yet; that is not
//     an unknown agent.
//   - ResolveTaskThread resolves a public taskId to its thread id: a
//     direct hit on `projection_threads` first, then the registry
//     (`legacy_task_id`, or the thread id when the legacy id is null).
//     Unknown agent is ErrAgentNotFound; unknown task is ErrTaskNotFound.
//   - CanonicalTaskID returns COALESCE(legacy_task_id, thread_id) for a
//     thread, falling back to fallback when the registry has no row.
//   - ThreadMeta reads `last_event_sequence` and `active_turn_id` from
//     `projection_threads`; a missing thread reads as revision 0 and no
//     active turn.
//   - TaskRow loads one registry row by public taskId (same resolution as
//     ResolveTaskThread); unknown agent is ErrAgentNotFound, unknown task
//     is ErrTaskNotFound.
//   - MessageRow loads one row of `projection_thread_messages`; nil, nil
//     when the message is not in the thread.
//   - ListMessages lists message rows newest-first (page order key
//     descending). before limits the page to rows strictly below that
//     order key (nil = from the top); limit caps the rows returned.
//   - ListMessagesFrom lists message rows oldest-first (page order
//     key ascending) at or after the given order key (nil = from the
//     bottom); limit caps the rows returned. It serves the `around`
//     window, which ListMessages cannot reach: a newest-first fetch
//     with a small limit drops an old anchor before the filter ever
//     sees it.
//   - ReadState / ListReadStates compute the read state
//     (`{taskId, unreadCount, firstUnreadMessageId, throughMessageId}`):
//     unread means visible non-user messages after the stored cursor
//     (thought rows and commentary excluded, mirroring the Bun unread
//     filter); a cursor pointing at a gone message resets to the latest
//     message, and no cursor means everything is unread.
//   - MarkRead moves the read cursor forward to throughID (never
//     backwards; an unknown boundary leaves the state unchanged) and
//     returns the resulting state.
//   - RenameThread renames a thread: `projection_threads` title plus the
//     registry title (`title_source = 'user'`).
//   - DeleteThread deletes a thread and its messages, pins, read state
//     and agent-written child rows; when the thread is the agent's
//     current one the agent is repointed at another live thread first
//     (or a fresh thread is rotated when it was the only one).
//   - CloseTask archives a task (`archived_at` = now, outcome defaults
//     to `completed`); ReopenTask clears both.
//   - SearchMessages searches visible message text (LIKE on the
//     lowercased collapsed text, event/routine noise excluded, archived
//     side threads and channel threads skipped); agentID nil searches
//     every agent.
//   - ListPins returns the pinned messages of the agent's current
//     thread; SetPin pins or unpins one message there (max 50 pins).
//   - AgentModel returns the agent's `model` column from
//     `projection_agents` ("" when the agent is unknown or the column is
//     empty). It feeds the session-settings `providerIdentity` derivation
//     (Rust: the provider before the first '/', `acp:<custom>` for
//     acp-provider agents).
type Store interface {
	ListAgents(ctx context.Context) ([]json.RawMessage, error)
	Agent(ctx context.Context, id string) (json.RawMessage, bool, error)
	AgentModel(ctx context.Context, id string) (string, error)
	ListTasks(ctx context.Context, agentID string) ([]Task, error)
	RequireAgent(ctx context.Context, agentID string) (string, error)
	ResolveTaskThread(ctx context.Context, agentID, taskID string) (string, error)
	CanonicalTaskID(ctx context.Context, threadID, fallback string) (string, error)
	ThreadMeta(ctx context.Context, agentID, threadID string) (uint64, *string, error)
	TaskRow(ctx context.Context, agentID, taskID string) (Task, error)
	MessageRow(ctx context.Context, threadID, messageID string) (*MessageRow, error)
	ListMessages(ctx context.Context, threadID string, before *OrderKey, limit int) ([]MessageRow, error)
	ListMessagesFrom(ctx context.Context, threadID string, from *OrderKey, limit int) ([]MessageRow, error)
	ReadState(ctx context.Context, taskID, threadID string) (ReadState, error)
	ListReadStates(ctx context.Context, agentID string) ([]ReadState, error)
	MarkRead(ctx context.Context, taskID, threadID, throughID string) (ReadState, error)
	RenameThread(ctx context.Context, agentID, threadID, title string) error
	DeleteThread(ctx context.Context, agentID, threadID string) error
	CloseTask(ctx context.Context, agentID, threadID string) error
	ReopenTask(ctx context.Context, agentID, threadID string) error
	SearchMessages(ctx context.Context, query string, agentID *string, offset, limit int) (int, []SearchHit, error)
	ListPins(ctx context.Context, agentID string) ([]Pin, error)
	SetPin(ctx context.Context, agentID, threadID, messageID string, pinned bool) error
}

// ErrAgentNotFound marks an unknown agent id. Handlers map it to
// 404 `agent_not_found`.
var ErrAgentNotFound = errAgentNotFound()

// ErrTaskNotFound marks an unknown task id. Handlers map it to
// 404 `not_found`.
var ErrTaskNotFound = &Error{Code: "not_found", Message: "task not found", Status: 404}

// ErrMessageNotFound marks an unknown message id. Handlers map it to
// 404 `not_found`.
var ErrMessageNotFound = &Error{Code: "not_found", Message: "This message is not in the chat.", Status: 404}

// ErrTurnBusy marks a second turn for an agent that already has one in
// flight. Handlers answer 409 `turn_busy`; the queue owns the line, so
// a busy start never enqueues.
var ErrTurnBusy = &Error{Code: "turn_busy", Message: "agent has a turn in flight", Status: 409}

// ErrDeliveryNotFound marks an unknown queue delivery id. Handlers map
// it to 404 `not_found`.
var ErrDeliveryNotFound = &Error{Code: "not_found", Message: "delivery not found", Status: 404}

// ErrQueueUnavailable marks a queue operation without an attached
// runtime. Handlers answer 400 `unsupported`.
var ErrQueueUnavailable = &Error{Code: "unsupported", Message: "queue unavailable", Status: 400}

// ErrInvalidText marks empty or over-long turn text. Handlers answer
// 400 `invalid_request`.
var ErrInvalidText = &Error{Code: "invalid_request", Message: "text is required and must fit 100000 UTF-16 units", Status: 400}

// ErrAttachmentNotFound marks an unknown attachment draft id. Handlers
// map it to 404 `attachment_not_found` (the e2e harness code).
var ErrAttachmentNotFound = &Error{Code: "attachment_not_found", Message: "attachment draft not found", Status: 404}

// ErrAttachmentHashMismatch marks a draft whose stored file no longer
// matches its recorded sha256. Handlers answer 400 `hash_mismatch`
// (the files-channel fault code for the same failure).
var ErrAttachmentHashMismatch = &Error{Code: "hash_mismatch", Message: "attachment failed sha256 verification", Status: 400}

// ErrAttachmentsUnavailable marks a turn with attachments when no file
// store is wired. Handlers answer 400 `unsupported`.
var ErrAttachmentsUnavailable = &Error{Code: "unsupported", Message: "attachments unavailable", Status: 400}

// MessageRow is one raw row of `projection_thread_messages`. Nullable
// grouping columns are nil pointers; the order key applies the COALESCE
// defaults of the Rust host (see OrderKey).
type MessageRow struct {
	MessageID   string
	TurnID      string
	Author      string
	Status      string
	CreatedAt   string
	Ordinal     int64
	GroupStart  *string
	GroupFirst  *int64
	GroupID     *string
	TurnRank    *int64
	MessageJSON string
}

// OrderKey is the 7-component page order key of a message row
// (`COALESCE(group_start, created_at), COALESCE(group_first, ordinal),
// COALESCE(group_id, ”), COALESCE(turn_rank, 0), created_at, ordinal,
// message_id`), mirroring the Rust host's PAGE_ORDER_KEY. Comparison is
// lexicographic, matching SQLite BINARY collation on the text fields.
type OrderKey struct {
	GroupStart string
	GroupFirst int64
	GroupID    string
	TurnRank   int64
	CreatedAt  string
	Ordinal    int64
	MessageID  string
}

// Compare orders two keys: -1 when k sorts before o, 0 when equal, 1 after.
func (k OrderKey) Compare(o OrderKey) int {
	if k.GroupStart != o.GroupStart {
		if k.GroupStart < o.GroupStart {
			return -1
		}
		return 1
	}
	if k.GroupFirst != o.GroupFirst {
		if k.GroupFirst < o.GroupFirst {
			return -1
		}
		return 1
	}
	if k.GroupID != o.GroupID {
		if k.GroupID < o.GroupID {
			return -1
		}
		return 1
	}
	if k.TurnRank != o.TurnRank {
		if k.TurnRank < o.TurnRank {
			return -1
		}
		return 1
	}
	if k.CreatedAt != o.CreatedAt {
		if k.CreatedAt < o.CreatedAt {
			return -1
		}
		return 1
	}
	if k.Ordinal != o.Ordinal {
		if k.Ordinal < o.Ordinal {
			return -1
		}
		return 1
	}
	if k.MessageID != o.MessageID {
		if k.MessageID < o.MessageID {
			return -1
		}
		return 1
	}
	return 0
}

// OrderKey returns the page order key of the row, with the COALESCE
// defaults applied.
func (r MessageRow) OrderKey() OrderKey {
	key := OrderKey{
		CreatedAt: r.CreatedAt,
		Ordinal:   r.Ordinal,
		MessageID: r.MessageID,
	}
	if r.GroupStart != nil {
		key.GroupStart = *r.GroupStart
	} else {
		key.GroupStart = r.CreatedAt
	}
	if r.GroupFirst != nil {
		key.GroupFirst = *r.GroupFirst
	} else {
		key.GroupFirst = r.Ordinal
	}
	if r.GroupID != nil {
		key.GroupID = *r.GroupID
	}
	if r.TurnRank != nil {
		key.TurnRank = *r.TurnRank
	}
	return key
}

// ConversationMessage is one message in the wire shape the chat pages
// serve (`ConversationMessage`): id, text (truncated at 50_000 chars),
// createdAt, author, status, and turnId when present. Thought rows,
// messages without text and authors outside user/assistant/agent are
// never projected. The optional fields below (source, senderBotId,
// replyToMessageId, attachments, delivery, reactions) are carried
// through from the stored message JSON when present and valid (see
// projectMessageRow); every one is omitempty so a plain message stays
// byte-identical to the pre-passthrough shape.
// ConversationPlanStep mirrors ConversationPlanStep
// (ipc-conversation-plan.ts): one todowrite item with its clamped
// status (pending|inProgress|completed).
type ConversationPlanStep struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	ActiveText string `json:"activeText,omitempty"`
	Status     string `json:"status"`
}

// ConversationPlan mirrors ConversationPlan (ipc-conversation-plan.ts):
// the structured plan the Bun host stamps on the plan message
// (message.plan). The app prefers it over parsing the checklist
// text, and keys the in-progress step's spinner on status
// "streaming" + an inProgress step.
type ConversationPlan struct {
	Explanation *string                `json:"explanation"`
	Steps       []ConversationPlanStep `json:"steps"`
}

// ConversationDelivery mirrors the `delivery` pick of
// ConversationMessage (ipc-conversation-messages.ts:
// Pick<QueueDelivery, "id" | "status" | "position">; v1.ts
// isV1ConversationDelivery): status is a queue-delivery status
// (queued|starting|running|completed|failed|interrupted|cancelled)
// and position is null or an integer >= 1, so Position has no
// omitempty and a nil pointer marshals as null.
type ConversationDelivery struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Position *int64 `json:"position"`
}

type ConversationMessage struct {
	ID        string  `json:"id"`
	Text      string  `json:"text"`
	CreatedAt string  `json:"createdAt"`
	Author    string  `json:"author"`
	Status    string  `json:"status"`
	TurnID    *string `json:"turnId,omitempty"`
	ItemType  string  `json:"itemType,omitempty"`
	// Source is the stored message source, clamped to the contract
	// enum (user|assistant|agent|system|routine); omitted unless the
	// stored `source` key carries a valid value.
	Source string `json:"source,omitempty"`
	// SenderBotID is the sending agent id on the v1 wire
	// (senderBotId; the stored/current key is senderAgentId). Empty
	// unless a valid identifier rides the stored JSON.
	SenderBotID string `json:"senderBotId,omitempty"`
	// ReplyToMessageID is the stored `replyToMessageId` reply target,
	// set only when it is a valid identifier (a stored null or an
	// invalid value omits the key entirely).
	ReplyToMessageID *string `json:"replyToMessageId,omitempty"`
	// Attachments are the stored attachment summaries that pass the
	// AttachmentSummary validation (convExtParseAttachmentSummary),
	// capped at the contract limit of 10; invalid summaries drop out
	// individually, never the message.
	Attachments []ConvExtAttachmentSummary `json:"attachments,omitempty"`
	// Delivery is the stored queue-delivery pick when it carries a
	// valid id and a queue status; see ConversationDelivery.
	Delivery *ConversationDelivery `json:"delivery,omitempty"`
	// Reactions pass through from the stored `reactions` array (raw
	// elements, each validated as an object with a bounded emoji and
	// an object actor), capped at 100.
	Reactions []json.RawMessage `json:"reactions,omitempty"`
	// Plan carries the structured todowrite plan on plan rows
	// (itemType "plan"), mirroring Bun's message.plan.
	Plan *ConversationPlan `json:"plan,omitempty"`
	// MemoryChanges rides only the memory-changes stamp row
	// (itemType "memory-changes", memory-changes-v1): the validated
	// per-turn memory outcomes the stamp was written with.
	MemoryChanges []RoutExtConversationMemoryChange `json:"memoryChanges,omitempty"`
	// Routine carries the routine identity on a routine turn's user
	// prompt (itemType "routine", Bun drain-scheduler parity): the
	// app renders a compact routine marker row and skips the user
	// bubble. Absent on every non-routine message; an invalid stored
	// payload omits the key (plain-bubble fallback).
	Routine   *ConversationRoutinePayload `json:"routine,omitempty"`
	Subagents []ConversationSubagent      `json:"subagents,omitempty"`
}

// ReadState is one thread's read state (`ConversationReadState`).
type ReadState struct {
	TaskID               string  `json:"taskId"`
	UnreadCount          int     `json:"unreadCount"`
	FirstUnreadMessageID *string `json:"firstUnreadMessageId"`
	ThroughMessageID     *string `json:"throughMessageId"`
}

// Pin is one pinned message of the `message-pins-v1` snapshot. The Rust
// host always answers taskId/sender/senderAgentId as null; pinnedBy is
// `{kind:"person", sender:null}` or `{kind:"agent", agentId}`.
type Pin struct {
	MessageID     string  `json:"messageId"`
	TaskID        *string `json:"taskId"`
	ThreadTitle   *string `json:"threadTitle"`
	PinnedAt      string  `json:"pinnedAt"`
	PinnedBy      any     `json:"pinnedBy"`
	Author        string  `json:"author"`
	Sender        any     `json:"sender"`
	SenderAgentID *string `json:"senderAgentId"`
	CreatedAt     string  `json:"createdAt"`
	Text          string  `json:"text"`
}

// SearchHit is one `thread-message-search-v1` result: the agent, the
// projected message and the thread's task id (null when the thread has
// no task row).
type SearchHit struct {
	AgentID string              `json:"agentId"`
	Message ConversationMessage `json:"message"`
	TaskID  *string             `json:"taskId"`
}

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

// validIdentifier reports whether id is a usable wire identifier:
// non-empty, at most INPUT_LIMITS.identifier (128) UTF-16 units — the
// contracts' `isIdentifier` rule (isBoundedString, no charset
// restriction). Byte counting wrongly rejected astral ids and the old
// 160-byte cap wrongly accepted 129–160 byte ids that every decoder
// rejects (dropping whole messages client-side).
func validIdentifier(id string) bool {
	return id != "" && utf16Len(id) <= 128
}

// isProviderRef reports whether s is a usable agent provider ref:
// Bun's PROVIDER_ID_PATTERN (`^[a-z][a-z0-9-]{0,63}$`, covering both
// known AgentProviderIds and foreign ids). Provider fields must use
// this, not the generic validIdentifier (which accepts "Bad Provider"
// and would leak unsanitized provider rows to the app).
func isProviderRef(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if c < 'a' || c > 'z' {
				return false
			}
		} else if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}
