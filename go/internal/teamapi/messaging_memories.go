// Messaging memories: facts an agent saves about one connection
// (a Slack workspace, a Discord server, a Telegram chat) with
// messaging_remember, mirroring the Bun MessagingMemoryStore
// (src/backend/messaging/messaging-memory-store.ts over
// src/backend/memory-store.ts, fork pin e65d5921e7). Every
// conversation of the connection sees them; the OpenBot user's own
// chats and the agents' private memories do not.
//
// The Go store mirrors the projection only: the Bun dispatch writes
// a `messaging-memory.created/updated/deleted` orchestration event
// per change (aggregate `messaging-memory`), and the Go host has no
// orchestration event log, so last_event_sequence is always 0 and
// no event is recorded. The table itself is the Bun DDL from
// migration 0036, minus the REFERENCES clause (the other Go mirrors
// drop foreign keys the same way; a Bun-written database already
// has the table, and CREATE TABLE IF NOT EXISTS never recreates it).
package teamapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

// MessagingMemoryLimit mirrors Bun INPUT_LIMITS.messagingMemories:
// a connection holds at most 32 saved facts.
const MessagingMemoryLimit = 32

// MessagingMemoryTextMax mirrors Bun INPUT_LIMITS.agentMemoryText:
// a saved fact is at most 500 UTF-16 units, like a JS string length.
const MessagingMemoryTextMax = 500

// MessagingMemoryIdentifierMax mirrors Bun INPUT_LIMITS.identifier:
// a memory id is at most 128 UTF-16 units.
const MessagingMemoryIdentifierMax = 128

// The Bun verbatim error texts (packages/i18n/src/messages/en):
// error.messaging.memoryLimit, error.backend.memoryGone,
// error.backend.memoryTextRequired, error.backend.memoryTextTooLong.
var ErrMessagingMemoryGone = errors.New("This memory no longer exists.")
var ErrMessagingMemoryTextRequired = errors.New("Memory text is required.")
var ErrMessagingMemoryTextTooLong = errors.New("Memory text is too long.")

// MessagingMemoryLimitError is the Bun limit text with the limit
// filled in (error.messaging.memoryLimit).
func MessagingMemoryLimitError(limit int) error {
	return fmt.Errorf("A connected workspace can have up to %d memories. Delete one first.", limit)
}

// MessagingMemory is one row of projection_messaging_memories: the
// saved fact (Bun MemoryEntry). NormalizedText is the duplicate key
// (Bun normalizeMemoryText is the identity); it is not part of the
// entry the app reads, only of the row.
type MessagingMemory struct {
	ID             string
	ConnectionID   string
	Text           string
	NormalizedText string
	Origin         string
	SourceTurnID   string
	CreatedAt      string
	UpdatedAt      string
}

const messagingMemoriesSchema = `CREATE TABLE IF NOT EXISTS projection_messaging_memories (
	memory_id TEXT PRIMARY KEY,
	connection_id TEXT NOT NULL,
	text TEXT NOT NULL,
	normalized_text TEXT NOT NULL,
	origin TEXT NOT NULL CHECK(origin IN ('automatic', 'manual')),
	source_turn_id TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	last_event_sequence INTEGER NOT NULL,
	UNIQUE(connection_id, normalized_text)
);
CREATE INDEX IF NOT EXISTS messaging_memories_connection
	ON projection_messaging_memories(connection_id, updated_at DESC, memory_id)`

const messagingMemoryColumns = `memory_id, connection_id, text, normalized_text,
	origin, source_turn_id, created_at, updated_at`

func decodeMessagingMemory(row map[string]any) MessagingMemory {
	return MessagingMemory{
		ID:             rowString(row, "memory_id"),
		ConnectionID:   rowString(row, "connection_id"),
		Text:           rowString(row, "text"),
		NormalizedText: rowString(row, "normalized_text"),
		Origin:         rowString(row, "origin"),
		SourceTurnID:   rowString(row, "source_turn_id"),
		CreatedAt:      rowString(row, "created_at"),
		UpdatedAt:      rowString(row, "updated_at"),
	}
}

// ListMessagingMemories returns the saved facts of a connection,
// newest first (Bun MemoryStore.list: ORDER BY updated_at DESC,
// memory_id). An empty list is never nil. A missing table reads as
// no memories: the Bun host may never have created it.
func (s *SQLStore) ListMessagingMemories(ctx context.Context, connectionID string) ([]MessagingMemory, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return []MessagingMemory{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+messagingMemoryColumns+` FROM projection_messaging_memories
		 WHERE connection_id = ? ORDER BY updated_at DESC, memory_id`,
		connectionID)
	if err != nil {
		return nil, err
	}
	out := make([]MessagingMemory, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeMessagingMemory(row))
	}
	return out, nil
}

// CountMessagingMemories returns how many facts a connection holds
// (Bun MemoryStore.count). A missing table counts as zero.
func (s *SQLStore) CountMessagingMemories(ctx context.Context, connectionID string) (int, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS n FROM projection_messaging_memories WHERE connection_id = ?`,
		connectionID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rowInt(rows[0], "n")), nil
}

// messagingMemoryByNormalizedText finds the fact whose normalized
// text matches (Bun MemoryStore.#findByNormalizedText), or nil.
func (s *SQLStore) messagingMemoryByNormalizedText(ctx context.Context, connectionID, normalizedText string) (*MessagingMemory, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+messagingMemoryColumns+` FROM projection_messaging_memories
		 WHERE connection_id = ? AND normalized_text = ?`,
		connectionID, normalizedText)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	memory := decodeMessagingMemory(rows[0])
	return &memory, nil
}

// messagingMemoryByID finds one fact by id (Bun MemoryStore.get),
// or nil. A missing table reads as no fact.
func (s *SQLStore) messagingMemoryByID(ctx context.Context, connectionID, memoryID string) (*MessagingMemory, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+messagingMemoryColumns+` FROM projection_messaging_memories
		 WHERE connection_id = ? AND memory_id = ?`,
		connectionID, memoryID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	memory := decodeMessagingMemory(rows[0])
	return &memory, nil
}

// SaveMessagingMemory saves one fact (Bun
// MessagingMemoryStore.saveFromTool over MemoryStore.save): text is
// trimmed and must be non-empty and at most 500 UTF-16 units;
// memoryID "" mints a new fact, a set memoryID replaces that fact
// (unknown id is ErrMessagingMemoryGone); saving the text of an
// existing fact returns that fact instead of a near copy (and
// deletes the replaced id, when one was given); a new fact over the
// 32-fact limit fails. The origin is always "automatic" — tool
// saves are automatic in Bun; "manual" is only the app's own
// create. updatedAt is monotonic: a save in the same millisecond
// as the previous one lands 1ms later. sourceTurnID is "" when the
// caller does not know the turn (the MCP bridge has no turn id;
// Bun passes the turn id and the commandId
// `messaging-memory:tool:<turnId>:<callId>`).
func (s *SQLStore) SaveMessagingMemory(ctx context.Context, connectionID, text, memoryID, sourceTurnID string) (MessagingMemory, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return MessagingMemory{}, ErrMessagingMemoryTextRequired
	}
	if len(utf16.Encode([]rune(trimmed))) > MessagingMemoryTextMax {
		return MessagingMemory{}, ErrMessagingMemoryTextTooLong
	}
	if _, err := s.db.Exec(ctx, messagingMemoriesSchema); err != nil {
		return MessagingMemory{}, err
	}
	normalizedText := trimmed
	if duplicate, err := s.messagingMemoryByNormalizedText(ctx, connectionID, normalizedText); err != nil {
		return MessagingMemory{}, err
	} else if duplicate != nil && duplicate.ID != memoryID {
		if memoryID != "" {
			_, _ = s.DeleteMessagingMemory(ctx, connectionID, memoryID)
		}
		return *duplicate, nil
	}
	var previous *MessagingMemory
	if memoryID != "" {
		var err error
		previous, err = s.messagingMemoryByID(ctx, connectionID, memoryID)
		if err != nil {
			return MessagingMemory{}, err
		}
		if previous == nil {
			return MessagingMemory{}, ErrMessagingMemoryGone
		}
	} else {
		count, err := s.CountMessagingMemories(ctx, connectionID)
		if err != nil {
			return MessagingMemory{}, err
		}
		if count >= MessagingMemoryLimit {
			return MessagingMemory{}, MessagingMemoryLimitError(MessagingMemoryLimit)
		}
	}
	now := nowRFC3339Millis()
	updatedAt := now
	createdAt := now
	id := memoryID
	if previous != nil {
		id = previous.ID
		createdAt = previous.CreatedAt
	} else {
		id = newUUID()
	}
	// updatedAt is strictly increasing per connection: Bun only
	// guarantees monotonicity per fact (save: previous.updatedAt
	// + 1ms on replace), so two saves in the same millisecond tie
	// and list order falls to memory_id — nondeterministic. The Go
	// store clamps every save past the connection's newest
	// updatedAt, so newest-first list order is deterministic.
	// (The replaced row itself is still in the table when the max
	// is read, so its old updatedAt is included in the clamp.)
	if maxAt, err := s.messagingMemoryMaxUpdatedAt(ctx, connectionID); err != nil {
		return MessagingMemory{}, err
	} else if maxAt != "" && updatedAt <= maxAt {
		updatedAt = messagingMemoryNextUpdatedAt(maxAt)
	}
	memory := MessagingMemory{
		ID:             id,
		ConnectionID:   connectionID,
		Text:           trimmed,
		NormalizedText: normalizedText,
		Origin:         "automatic",
		SourceTurnID:   sourceTurnID,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
	// An unknown source turn stores NULL, like Bun's null
	// sourceTurnId — never an empty string.
	var sourceTurn any
	if memory.SourceTurnID != "" {
		sourceTurn = memory.SourceTurnID
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_messaging_memories (
			 memory_id, connection_id, text, normalized_text, origin,
			 source_turn_id, created_at, updated_at, last_event_sequence
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)
		 ON CONFLICT(memory_id) DO UPDATE SET
			 text = excluded.text,
			 normalized_text = excluded.normalized_text,
			 origin = excluded.origin,
			 source_turn_id = excluded.source_turn_id,
			 updated_at = excluded.updated_at,
			 last_event_sequence = excluded.last_event_sequence`,
		memory.ID, connectionID, memory.Text, memory.NormalizedText,
		memory.Origin, sourceTurn,
		memory.CreatedAt, memory.UpdatedAt); err != nil {
		return MessagingMemory{}, err
	}
	return memory, nil
}

// messagingMemoryMaxUpdatedAt returns the connection's newest
// updatedAt, or "" when it holds no facts.
func (s *SQLStore) messagingMemoryMaxUpdatedAt(ctx context.Context, connectionID string) (string, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return "", nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT MAX(updated_at) AS m FROM projection_messaging_memories
		 WHERE connection_id = ?`,
		connectionID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rowString(rows[0], "m"), nil
}

// messagingMemoryNextUpdatedAt is the Bun monotonic-updatedAt rule
// (MemoryStore.save): one millisecond after the previous updatedAt,
// so a replace in the same millisecond still sorts after it.
func messagingMemoryNextUpdatedAt(previousUpdatedAt string) string {
	previous, err := time.Parse("2006-01-02T15:04:05.000Z", previousUpdatedAt)
	if err != nil {
		return nowRFC3339Millis()
	}
	return previous.Add(time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
}

// DeleteMessagingMemory deletes one fact (Bun MemoryStore.delete):
// true when a row was deleted, false when no fact of the connection
// has that id. A missing table deletes nothing.
func (s *SQLStore) DeleteMessagingMemory(ctx context.Context, connectionID, memoryID string) (bool, error) {
	if !s.tableExists(ctx, "projection_messaging_memories") {
		return false, nil
	}
	res, err := s.db.Exec(ctx,
		`DELETE FROM projection_messaging_memories
		 WHERE connection_id = ? AND memory_id = ?`,
		connectionID, memoryID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}
