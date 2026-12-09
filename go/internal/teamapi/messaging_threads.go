// Messaging links: one agent thread per (connection, channel,
// thread key), mirroring the Bun MessagingStore
// (src/backend/messaging/messaging-store.ts). Bun keeps the mapping
// in `projection_messaging_threads`, keyed by
// (connection_id, platform_channel_id, thread_key), and the chat
// thread itself is a normal row in `projection_threads` — it is NOT
// a task registry row: ensureLink inserts only into
// projection_threads, never into projection_agent_threads. The Go
// store mirrors that: EnsureMessagingLink creates the thread row
// and the link row in one transaction, and the turn driver runs on
// the link's thread id directly (turns.SendMessageToThread).
package teamapi

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// MessagingLink is one row of projection_messaging_threads: the
// agent thread a (connection, channel, thread key) talks on.
type MessagingLink struct {
	LinkID            string
	ConnectionID      string
	AgentID           string
	PlatformChannelID string
	ThreadKey         string
	IsDirect          bool
	ThreadID          string
	Title             string
	HistoryCursor     *string
	CreatedAt         string
	UpdatedAt         string
}

// MessagingLinkInput is the key EnsureMessagingLink resolves or
// creates: the connection the chat belongs to, the agent that
// answers it, the platform channel (the Telegram chat id), the
// thread key ("dm" for a direct chat, "t<N>" for a forum topic) and
// whether the chat is direct. Title is the thread title for a
// freshly created thread.
type MessagingLinkInput struct {
	ConnectionID      string
	AgentID           string
	PlatformChannelID string
	ThreadKey         string
	IsDirect          bool
	Title             string
}

// messagingLinksSchema creates the link table when it does not
// exist yet, mirroring the Bun columns (plus the unique key the
// Bun store enforces with linkByKey). The same
// CREATE TABLE IF NOT EXISTS pattern as the queue mirror and the
// routines store: the Go host shares the userData database with
// the Bun host, which may or may not have created the table.
const messagingLinksSchema = `CREATE TABLE IF NOT EXISTS projection_messaging_threads (
	link_id TEXT PRIMARY KEY, connection_id TEXT, agent_id TEXT,
	platform_channel_id TEXT, thread_key TEXT, is_direct INTEGER,
	thread_id TEXT, title TEXT, history_cursor TEXT,
	created_at TEXT, updated_at TEXT,
	UNIQUE (connection_id, platform_channel_id, thread_key)
)`

// EnsureMessagingLink returns the link for the key, creating the
// thread and the link when they do not exist yet (Bun
// MessagingStore.ensureLink). The link id is
// `messaging-link-<uuid>` and a fresh thread id is
// `openbot-thread-<uuid>`, like the Bun store and CreateTask.
//
// Compatibility: the first link an agent ever gets adopts the
// agent's live first task thread instead of creating a fresh one.
// Before per-chat threads existed every Telegram turn ran on that
// thread, so it already holds the Telegram history; adopting it
// keeps the conversation instead of orphaning it. The adopted
// thread keeps its title (only the link row carries the chat
// title) and stays the agent's first task thread, so the app and
// the old route keep working on it exactly as before. Once the
// agent has any link, every further key gets a fresh thread.
// Edge case: if the newest live task was created in the app rather
// than on Telegram, the first Telegram chat adopts that app thread
// — a one-time mix, accepted to preserve the pre-lane history.
func (s *SQLStore) EnsureMessagingLink(ctx context.Context, input MessagingLinkInput) (MessagingLink, error) {
	if _, err := s.RequireAgent(ctx, input.AgentID); err != nil {
		return MessagingLink{}, err
	}
	if _, err := s.db.Exec(ctx, messagingLinksSchema); err != nil {
		return MessagingLink{}, err
	}
	if link, err := s.MessagingLinkByKey(ctx, input.ConnectionID, input.PlatformChannelID, input.ThreadKey); err != nil {
		return MessagingLink{}, err
	} else if link != nil {
		return *link, nil
	}
	if !s.tableExists(ctx, "projection_threads") {
		return MessagingLink{}, fmt.Errorf("teamapi: cannot create the messaging thread (no thread table)")
	}

	// First link for this agent: adopt the live first task thread
	// when one exists (see the doc comment above).
	if count, err := s.messagingLinkCount(ctx, input.AgentID); err != nil {
		return MessagingLink{}, err
	} else if count == 0 {
		if threadID, err := s.FirstTaskThread(ctx, input.AgentID); err != nil {
			return MessagingLink{}, err
		} else if threadID != "" {
			return s.insertMessagingLink(ctx, input, threadID)
		}
	}

	threadID := "openbot-thread-" + newUUID()
	now := nowRFC3339Millis()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return MessagingLink{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
		threadID, input.AgentID, input.Title, now, now); err != nil {
		return MessagingLink{}, err
	}
	link, err := s.insertMessagingLinkTx(ctx, tx, input, threadID, now)
	if err != nil {
		// A concurrent ensure may have created the link first:
		// the rollback below drops this attempt's thread row,
		// and the winning link is returned instead of an error.
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			if link, rerr := s.MessagingLinkByKey(ctx, input.ConnectionID, input.PlatformChannelID, input.ThreadKey); rerr == nil && link != nil {
				return *link, nil
			}
		}
		return MessagingLink{}, err
	}
	if err := tx.Commit(); err != nil {
		// A concurrent ensure may have won the unique key: the
		// link is there now, return it instead of failing.
		if link, rerr := s.MessagingLinkByKey(ctx, input.ConnectionID, input.PlatformChannelID, input.ThreadKey); rerr == nil && link != nil {
			return *link, nil
		}
		return MessagingLink{}, err
	}
	return link, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// insertMessagingLink inserts only the link row (no thread row:
// the caller owns the thread, either adopted or created in the
// same transaction). A unique-key race resolves to the winning
// link instead of an error.
func (s *SQLStore) insertMessagingLink(ctx context.Context, input MessagingLinkInput, threadID string) (MessagingLink, error) {
	linkID := "messaging-link-" + newUUID()
	now := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx, messagingLinkInsert,
		linkID, input.ConnectionID, input.AgentID, input.PlatformChannelID, input.ThreadKey,
		boolToInt(input.IsDirect), threadID, input.Title, now, now); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			if link, rerr := s.MessagingLinkByKey(ctx, input.ConnectionID, input.PlatformChannelID, input.ThreadKey); rerr == nil && link != nil {
				return *link, nil
			}
		}
		return MessagingLink{}, err
	}
	return MessagingLink{
		LinkID: linkID, ConnectionID: input.ConnectionID, AgentID: input.AgentID,
		PlatformChannelID: input.PlatformChannelID, ThreadKey: input.ThreadKey,
		IsDirect: input.IsDirect, ThreadID: threadID, Title: input.Title,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

// messagingLinkInsert is the shared INSERT for the link row, used
// both standalone (adoption) and inside the fresh-thread
// transaction.
const messagingLinkInsert = `INSERT INTO projection_messaging_threads
	   (link_id, connection_id, agent_id, platform_channel_id, thread_key, is_direct,
	    thread_id, title, history_cursor, created_at, updated_at)
	 VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`

// insertMessagingLinkTx is insertMessagingLink inside the caller's
// transaction (the fresh-thread path, where the thread row is
// created in the same transaction).
func (s *SQLStore) insertMessagingLinkTx(ctx context.Context, tx *sql.Tx, input MessagingLinkInput, threadID, now string) (MessagingLink, error) {
	linkID := "messaging-link-" + newUUID()
	if _, err := tx.ExecContext(ctx, messagingLinkInsert,
		linkID, input.ConnectionID, input.AgentID, input.PlatformChannelID, input.ThreadKey,
		boolToInt(input.IsDirect), threadID, input.Title, now, now); err != nil {
		return MessagingLink{}, err
	}
	return MessagingLink{
		LinkID: linkID, ConnectionID: input.ConnectionID, AgentID: input.AgentID,
		PlatformChannelID: input.PlatformChannelID, ThreadKey: input.ThreadKey,
		IsDirect: input.IsDirect, ThreadID: threadID, Title: input.Title,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

// messagingLinkCount counts the agent's links (adoption check: the
// first link for an agent adopts the live first task thread).
func (s *SQLStore) messagingLinkCount(ctx context.Context, agentID string) (int, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS n FROM projection_messaging_threads WHERE agent_id = ?`, agentID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rowInt(rows[0], "n")), nil
}

// TouchMessagingLink advances a link's history cursor (Bun
// MessagingStore.touch(linkId, historyCursor)): the turn that
// started covers every message up to the cursor, so the next
// history fetch starts after it — and a host restart never
// re-gives their files. It also bumps updated_at, like the Bun
// touch. A link that does not exist is a no-op success: the Bun
// touch is a bare UPDATE with no row check either.
func (s *SQLStore) TouchMessagingLink(ctx context.Context, linkID, historyCursor string) error {
	if _, err := s.db.Exec(ctx, messagingLinksSchema); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`UPDATE projection_messaging_threads SET updated_at = ?, history_cursor = ? WHERE link_id = ?`,
		nowRFC3339Millis(), historyCursor, linkID)
	return err
}

// TurnMessages returns the messages of one turn on a thread,
// oldest first (Bun MessagingThreads.#turnMessages: the
// conversation messages filtered by turnId). A missing table reads
// as no messages, like ListMessages.
func (s *SQLStore) TurnMessages(ctx context.Context, threadID, turnID string) ([]MessageRow, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+pageColumns+` FROM projection_thread_messages
		  WHERE thread_id = ? AND turn_id = ?
		  ORDER BY ordinal ASC`,
		threadID, turnID)
	if err != nil {
		if isNoSuchTable(err) {
			return []MessageRow{}, nil
		}
		return nil, err
	}
	out := make([]MessageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, parseMessageRow(row))
	}
	return out, nil
}

// MessagingLinkByKey returns the link for the key, or (nil, nil)
// when no link exists yet (Bun MessagingStore.linkByKey).
func (s *SQLStore) MessagingLinkByKey(ctx context.Context, connectionID, platformChannelID, threadKey string) (*MessagingLink, error) {
	if !s.tableExists(ctx, "projection_messaging_threads") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT link_id, connection_id, agent_id, platform_channel_id, thread_key, is_direct,
		        thread_id, title, history_cursor, created_at, updated_at
		   FROM projection_messaging_threads
		  WHERE connection_id = ? AND platform_channel_id = ? AND thread_key = ?`,
		connectionID, platformChannelID, threadKey)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	link := decodeMessagingLink(rows[0])
	return &link, nil
}

func decodeMessagingLink(row map[string]any) MessagingLink {
	return MessagingLink{
		LinkID:            rowString(row, "link_id"),
		ConnectionID:      rowString(row, "connection_id"),
		AgentID:           rowString(row, "agent_id"),
		PlatformChannelID: rowString(row, "platform_channel_id"),
		ThreadKey:         rowString(row, "thread_key"),
		IsDirect:          rowInt(row, "is_direct") != 0,
		ThreadID:          rowString(row, "thread_id"),
		Title:             rowString(row, "title"),
		HistoryCursor:     rowStringPtr(row, "history_cursor"),
		CreatedAt:         rowString(row, "created_at"),
		UpdatedAt:         rowString(row, "updated_at"),
	}
}
