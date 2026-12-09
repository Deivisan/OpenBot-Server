package teamapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Direct messages store (lane channel_tail): the `direct-messages`
// baseline literal (contracts current.ts:662, TEAM_API_ROUTES.direct)
// over the Bun TeamChatStore tables (src/backend/team-chat-store.ts at
// the fork pin 5221b9a222; schema src/backend/migrations/
// 0008-baseline.ts:232-264: projection_direct_threads,
// projection_direct_messages, projection_direct_reads). The Go host
// previously had no producer at all (baseline_caps_ext.go deferred
// the literal; the Bun headless host itself passes no `chat` option,
// so its routes answer "Direct messages are unavailable." while the
// capability still announces by fallthrough). This store mirrors the
// Bun SQL over the shared database, so rows written by either host
// are readable by both; the event-sourced dispatch of the Bun store
// is replaced by a per-thread transaction (sequence = thread
// last_event_sequence + 1, the only observable the wire exposes).
//
// Wire shapes are the pinned contracts (packages/contracts/src/
// ipc-team-host.ts): DirectMessage, DirectThreadSummary,
// DirectConversationSnapshot, DirectConversationPage (anchor latest/
// before/around, pageInfo with olderCursor/olderCount/oldestAt) and
// DirectConversationReadState.

// Direct-message validation limits (INPUT_LIMITS, input-limits.ts).
const (
	channelTailDirectIdentifierUTF16 = 128
	channelTailDirectTextUTF16       = 20_000
	channelTailDirectPageMax         = 100
)

// Honest direct-message errors (Bun sourceText strings at the pin).
var (
	errChannelTailDirectSelf                 = &Error{Code: "invalid_request", Message: "You cannot open a direct message with yourself.", Status: 400}
	errChannelTailDirectTextRequired         = &Error{Code: "invalid_request", Message: "Write a message first.", Status: 400}
	errChannelTailDirectRecipientUnavailable = &Error{Code: "not_found", Message: "This team member is unavailable.", Status: 404}
	errChannelTailDirectSenderUnavailable    = &Error{Code: "forbidden", Message: "Your team access is unavailable.", Status: 403}
)

// ChannelTailDirectMessage is one direct message (DirectMessage).
type ChannelTailDirectMessage struct {
	ID                string `json:"id"`
	ThreadID          string `json:"threadId"`
	SenderMemberID    string `json:"senderMemberId"`
	RecipientMemberID string `json:"recipientMemberId"`
	Text              string `json:"text"`
	CreatedAt         string `json:"createdAt"`
	Sequence          int64  `json:"sequence"`
}

// ChannelTailDirectThreadSummary is one thread list row
// (DirectThreadSummary).
type ChannelTailDirectThreadSummary struct {
	ThreadID      string                   `json:"threadId"`
	OtherMemberID string                   `json:"otherMemberId"`
	LastMessage   ChannelTailDirectMessage `json:"lastMessage"`
	UnreadCount   int64                    `json:"unreadCount"`
	UpdatedAt     string                   `json:"updatedAt"`
}

// ChannelTailDirectReadState is DirectConversationReadState.
type ChannelTailDirectReadState struct {
	UnreadCount          int64   `json:"unreadCount"`
	FirstUnreadMessageID *string `json:"firstUnreadMessageId"`
	ThroughSequence      int64   `json:"throughSequence"`
}

// ChannelTailDirectSnapshot is DirectConversationSnapshot.
type ChannelTailDirectSnapshot struct {
	ThreadID      string                     `json:"threadId"`
	OtherMemberID string                     `json:"otherMemberId"`
	Messages      []ChannelTailDirectMessage `json:"messages"`
	Revision      int64                      `json:"revision"`
	ReadState     ChannelTailDirectReadState `json:"readState"`
}

// ChannelTailDirectPageInfo is the DirectConversationPage pageInfo.
type ChannelTailDirectPageInfo struct {
	HasOlder    bool    `json:"hasOlder"`
	OlderCursor *string `json:"olderCursor"`
	OlderCount  int64   `json:"olderCount,omitempty"`
	OldestAt    *string `json:"oldestAt,omitempty"`
}

// ChannelTailDirectPage is DirectConversationPage.
type ChannelTailDirectPage struct {
	ThreadID      string                     `json:"threadId"`
	OtherMemberID string                     `json:"otherMemberId"`
	Messages      []ChannelTailDirectMessage `json:"messages"`
	Revision      int64                      `json:"revision"`
	PageInfo      ChannelTailDirectPageInfo  `json:"pageInfo"`
	ReadState     ChannelTailDirectReadState `json:"readState"`
}

// ChannelTailDirectPageAnchor is DirectConversationPageAnchor.
type ChannelTailDirectPageAnchor struct {
	Type      string // "latest" | "before" | "around"
	Cursor    string // before
	MessageID string // around
}

// ChannelTailDirectStore is the direct-messages SQL store over the
// shared userData database (Bun TeamChatStore tables).
type ChannelTailDirectStore struct {
	db *store.DB
}

// NewChannelTailDirectStore builds the store over an open database.
func NewChannelTailDirectStore(db *store.DB) *ChannelTailDirectStore {
	return &ChannelTailDirectStore{db: db}
}

// channelTailDirectSchema mirrors Bun migration 0008-baseline column
// for column; IF NOT EXISTS throughout, the pattern every other lane
// store follows for the shared Bun/Go database.
var channelTailDirectSchema = []string{
	`CREATE TABLE IF NOT EXISTS projection_direct_threads (
		thread_id TEXT PRIMARY KEY,
		member_a_id TEXT NOT NULL,
		member_b_id TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_message_id TEXT,
		last_event_sequence INTEGER NOT NULL,
		UNIQUE(member_a_id, member_b_id)
	)`,
	`CREATE INDEX IF NOT EXISTS direct_threads_member_a
		ON projection_direct_threads(member_a_id, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS direct_threads_member_b
		ON projection_direct_threads(member_b_id, updated_at DESC)`,
	`CREATE TABLE IF NOT EXISTS projection_direct_messages (
		message_id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL REFERENCES projection_direct_threads(thread_id) ON DELETE CASCADE,
		sender_member_id TEXT NOT NULL,
		recipient_member_id TEXT NOT NULL,
		text TEXT NOT NULL,
		created_at TEXT NOT NULL,
		message_json TEXT NOT NULL CHECK(json_valid(message_json)),
		last_event_sequence INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS direct_messages_thread
		ON projection_direct_messages(thread_id, last_event_sequence)`,
	`CREATE TABLE IF NOT EXISTS projection_direct_reads (
		thread_id TEXT NOT NULL REFERENCES projection_direct_threads(thread_id) ON DELETE CASCADE,
		member_id TEXT NOT NULL,
		last_read_sequence INTEGER NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY(thread_id, member_id)
	)`,
}

// EnsureSchema creates the direct-message tables when missing.
func (s *ChannelTailDirectStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("teamapi: direct store has no database")
	}
	for _, ddl := range channelTailDirectSchema {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("direct: ensure schema: %w", err)
		}
	}
	return nil
}

// ChannelTailDirectThreadID is Bun directThreadId: sha256 of the
// sorted member pair joined with a NUL byte, first 32 hex chars,
// "dm-" prefixed. (Bun sorts with localeCompare; member ids are
// uuid-shaped ASCII in this host, where byte order agrees.)
func ChannelTailDirectThreadID(leftMemberID, rightMemberID string) string {
	a, b := leftMemberID, rightMemberID
	if b < a {
		a, b = b, a
	}
	sum := sha256.Sum256([]byte(a + "\x00" + b))
	return "dm-" + hex.EncodeToString(sum[:])[:32]
}

// channelTailSortedDirectPair is sortedMemberIds.
func channelTailSortedDirectPair(a, b string) (string, string) {
	if b < a {
		return b, a
	}
	return a, b
}

// channelTailDecodeDirectMessage validates one stored message_json
// (Bun decodeDirectMessage): every field present with the right type.
func channelTailDecodeDirectMessage(raw string) (ChannelTailDirectMessage, error) {
	var msg ChannelTailDirectMessage
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	str := func(key string) (string, bool) {
		encoded, ok := fields[key]
		if !ok {
			return "", false
		}
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil {
			return "", false
		}
		return value, true
	}
	var ok bool
	if msg.ID, ok = str("id"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	if msg.ThreadID, ok = str("threadId"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	if msg.SenderMemberID, ok = str("senderMemberId"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	if msg.RecipientMemberID, ok = str("recipientMemberId"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	if msg.Text, ok = str("text"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	if msg.CreatedAt, ok = str("createdAt"); !ok {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	encoded, present := fields["sequence"]
	if !present {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	var seq json.Number
	if err := json.Unmarshal(encoded, &seq); err != nil {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	value, err := seq.Int64()
	if err != nil {
		return msg, fmt.Errorf("direct: invalid direct-message payload")
	}
	msg.Sequence = value
	return msg, nil
}

// ListThreads is Bun TeamChatStore.listThreads.
func (s *ChannelTailDirectStore) ListThreads(ctx context.Context, memberID string) ([]ChannelTailDirectThreadSummary, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread.thread_id, thread.member_a_id, thread.member_b_id,
			thread.updated_at, message.message_json,
			(SELECT COUNT(*) FROM projection_direct_messages unread
			  WHERE unread.thread_id = thread.thread_id
			    AND unread.sender_member_id != ?
			    AND unread.last_event_sequence > COALESCE(read_state.last_read_sequence, 0)) AS unread_count
		 FROM projection_direct_threads thread
		 JOIN projection_direct_messages message ON message.message_id = thread.last_message_id
		 LEFT JOIN projection_direct_reads read_state
		   ON read_state.thread_id = thread.thread_id AND read_state.member_id = ?
		 WHERE thread.member_a_id = ? OR thread.member_b_id = ?
		 ORDER BY thread.updated_at DESC, thread.last_event_sequence DESC`,
		memberID, memberID, memberID, memberID)
	if err != nil {
		return nil, err
	}
	out := []ChannelTailDirectThreadSummary{}
	for _, row := range rows {
		last, err := channelTailDecodeDirectMessage(rowString(row, "message_json"))
		if err != nil {
			return nil, err
		}
		other := rowString(row, "member_a_id")
		if other == memberID {
			other = rowString(row, "member_b_id")
		}
		out = append(out, ChannelTailDirectThreadSummary{
			ThreadID:      rowString(row, "thread_id"),
			OtherMemberID: other,
			LastMessage:   last,
			UnreadCount:   rowInt(row, "unread_count"),
			UpdatedAt:     rowString(row, "updated_at"),
		})
	}
	return out, nil
}

// channelTailThreadRevision reads one thread's last_event_sequence
// (0 when the thread row does not exist).
func (s *ChannelTailDirectStore) channelTailThreadRevision(ctx context.Context, threadID, memberID string) (int64, error) {
	rows, err := s.db.Query(ctx,
		`SELECT last_event_sequence FROM projection_direct_threads
		 WHERE thread_id = ? AND (member_a_id = ? OR member_b_id = ?)`,
		threadID, memberID, memberID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rowInt(rows[0], "last_event_sequence"), nil
}

// channelTailReadStateFromDB is Bun #readStateFromDatabase.
func (s *ChannelTailDirectStore) channelTailReadStateFromDB(ctx context.Context, memberID, threadID string) (ChannelTailDirectReadState, error) {
	state := ChannelTailDirectReadState{}
	rows, err := s.db.Query(ctx,
		"SELECT last_read_sequence FROM projection_direct_reads WHERE thread_id = ? AND member_id = ?",
		threadID, memberID)
	if err != nil {
		return state, err
	}
	if len(rows) > 0 {
		state.ThroughSequence = rowInt(rows[0], "last_read_sequence")
	}
	rows, err = s.db.Query(ctx,
		`SELECT COUNT(*) AS unread_count FROM projection_direct_messages
		 WHERE thread_id = ? AND sender_member_id != ? AND last_event_sequence > ?`,
		threadID, memberID, state.ThroughSequence)
	if err != nil {
		return state, err
	}
	if len(rows) > 0 {
		state.UnreadCount = rowInt(rows[0], "unread_count")
	}
	rows, err = s.db.Query(ctx,
		`SELECT message_id FROM projection_direct_messages
		 WHERE thread_id = ? AND sender_member_id != ? AND last_event_sequence > ?
		 ORDER BY last_event_sequence, message_id LIMIT 1`,
		threadID, memberID, state.ThroughSequence)
	if err != nil {
		return state, err
	}
	if len(rows) > 0 {
		id := rowString(rows[0], "message_id")
		state.FirstUnreadMessageID = &id
	}
	return state, nil
}

// channelTailReadMessages decodes message_json rows in order.
func channelTailReadMessages(rows []map[string]any) ([]ChannelTailDirectMessage, error) {
	out := []ChannelTailDirectMessage{}
	for _, row := range rows {
		msg, err := channelTailDecodeDirectMessage(rowString(row, "message_json"))
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

// ReadConversation is Bun TeamChatStore.readConversation.
func (s *ChannelTailDirectStore) ReadConversation(ctx context.Context, memberID, otherMemberID string) (ChannelTailDirectSnapshot, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return ChannelTailDirectSnapshot{}, err
	}
	threadID := ChannelTailDirectThreadID(memberID, otherMemberID)
	revision, err := s.channelTailThreadRevision(ctx, threadID, memberID)
	if err != nil {
		return ChannelTailDirectSnapshot{}, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT message_json FROM projection_direct_messages
		 WHERE thread_id = ? ORDER BY last_event_sequence, message_id`, threadID)
	if err != nil {
		return ChannelTailDirectSnapshot{}, err
	}
	messages, err := channelTailReadMessages(rows)
	if err != nil {
		return ChannelTailDirectSnapshot{}, err
	}
	state, err := s.channelTailReadStateFromDB(ctx, memberID, threadID)
	if err != nil {
		return ChannelTailDirectSnapshot{}, err
	}
	return ChannelTailDirectSnapshot{
		ThreadID: threadID, OtherMemberID: otherMemberID,
		Messages: messages, Revision: revision, ReadState: state,
	}, nil
}

// channelTailEncodeDirectCursor is encodeDirectCursor: base64url
// (no padding) of {"version":1,"sequence":N}.
func channelTailEncodeDirectCursor(sequence int64) string {
	body := fmt.Sprintf(`{"version":1,"sequence":%d}`, sequence)
	return base64.RawURLEncoding.EncodeToString([]byte(body))
}

// channelTailDecodeDirectCursor validates a Bun direct cursor.
func channelTailDecodeDirectCursor(value string) (int64, error) {
	invalid := errInvalid("The direct-message page cursor is invalid.")
	body, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		body, err = base64.URLEncoding.DecodeString(value)
		if err != nil {
			return 0, invalid
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return 0, invalid
	}
	var version json.Number
	if err := json.Unmarshal(fields["version"], &version); err != nil || version.String() != "1" {
		return 0, invalid
	}
	var sequence json.Number
	if err := json.Unmarshal(fields["sequence"], &sequence); err != nil {
		return 0, invalid
	}
	value64, err := sequence.Int64()
	if err != nil || value64 < 0 {
		return 0, invalid
	}
	return value64, nil
}

// ReadConversationPage is Bun TeamChatStore.readConversationPage.
// The Bun route validates the limit to 1..100 (pageLimit) before the
// store; the store guard mirrors directPageLimit for direct callers.
func (s *ChannelTailDirectStore) ReadConversationPage(ctx context.Context, memberID, otherMemberID string, anchor ChannelTailDirectPageAnchor, limit int) (ChannelTailDirectPage, error) {
	page := ChannelTailDirectPage{
		Messages: []ChannelTailDirectMessage{},
		PageInfo: ChannelTailDirectPageInfo{},
	}
	if err := s.EnsureSchema(ctx); err != nil {
		return page, err
	}
	if limit < 1 {
		return page, errInvalid("The direct-message page limit is invalid.")
	}
	if limit > channelTailDirectPageMax {
		limit = channelTailDirectPageMax
	}
	threadID := ChannelTailDirectThreadID(memberID, otherMemberID)
	revision, err := s.channelTailThreadRevision(ctx, threadID, memberID)
	if err != nil {
		return page, err
	}
	var rows []map[string]any
	switch anchor.Type {
	case "", "latest":
		rows, err = s.db.Query(ctx,
			`SELECT message_json, last_event_sequence FROM projection_direct_messages
			 WHERE thread_id = ? ORDER BY last_event_sequence DESC, message_id DESC LIMIT ?`,
			threadID, limit)
		if err == nil {
			reverseDirectRows(rows)
		}
	case "before":
		sequence, derr := channelTailDecodeDirectCursor(anchor.Cursor)
		if derr != nil {
			return page, derr
		}
		rows, err = s.db.Query(ctx,
			`SELECT message_json, last_event_sequence FROM projection_direct_messages
			 WHERE thread_id = ? AND last_event_sequence < ?
			 ORDER BY last_event_sequence DESC, message_id DESC LIMIT ?`,
			threadID, sequence, limit)
		if err == nil {
			reverseDirectRows(rows)
		}
	case "around":
		var anchorRows []map[string]any
		anchorRows, err = s.db.Query(ctx,
			`SELECT last_event_sequence FROM projection_direct_messages
			 WHERE thread_id = ? AND message_id = ?`, threadID, anchor.MessageID)
		if err == nil && len(anchorRows) > 0 {
			sequence := rowInt(anchorRows[0], "last_event_sequence")
			olderLimit := limit/2 + 1
			var older, newer []map[string]any
			older, err = s.db.Query(ctx,
				`SELECT message_json, last_event_sequence FROM projection_direct_messages
				 WHERE thread_id = ? AND last_event_sequence <= ?
				 ORDER BY last_event_sequence DESC, message_id DESC LIMIT ?`,
				threadID, sequence, olderLimit)
			if err == nil {
				reverseDirectRows(older)
				newer, err = s.db.Query(ctx,
					`SELECT message_json, last_event_sequence FROM projection_direct_messages
					 WHERE thread_id = ? AND last_event_sequence > ?
					 ORDER BY last_event_sequence, message_id LIMIT ?`,
					threadID, sequence, maxInt(0, limit-len(older)))
			}
			if err == nil {
				rows = append(append([]map[string]any{}, older...), newer...)
			}
		}
	default:
		return page, errInvalid("The direct-message page anchor is invalid.")
	}
	if err != nil {
		return page, err
	}
	messages, err := channelTailReadMessages(rows)
	if err != nil {
		return page, err
	}
	firstSequence := int64(0)
	if len(rows) > 0 {
		firstSequence = rowInt(rows[0], "last_event_sequence")
	}
	pageInfo := ChannelTailDirectPageInfo{}
	if firstSequence > 0 {
		olderRows, oerr := s.db.Query(ctx,
			`SELECT COUNT(*) AS older_count,
				(SELECT created_at FROM projection_direct_messages WHERE thread_id = ?
				 ORDER BY last_event_sequence LIMIT 1) AS oldest_at
			 FROM projection_direct_messages WHERE thread_id = ? AND last_event_sequence < ?`,
			threadID, threadID, firstSequence)
		if oerr != nil {
			return page, oerr
		}
		if len(olderRows) > 0 {
			count := rowInt(olderRows[0], "older_count")
			if count > 0 {
				pageInfo.HasOlder = true
				pageInfo.OlderCount = count
				cursor := channelTailEncodeDirectCursor(firstSequence)
				pageInfo.OlderCursor = &cursor
			}
			if oldest := rowStringPtr(olderRows[0], "oldest_at"); oldest != nil && *oldest != "" {
				pageInfo.OldestAt = oldest
			}
		}
	}
	state, err := s.channelTailReadStateFromDB(ctx, memberID, threadID)
	if err != nil {
		return page, err
	}
	page.ThreadID = threadID
	page.OtherMemberID = otherMemberID
	page.Messages = messages
	page.Revision = revision
	page.PageInfo = pageInfo
	page.ReadState = state
	return page, nil
}

func reverseDirectRows(rows []map[string]any) {
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
}

// SendMessage is Bun TeamChatStore.sendMessage. The text is trimmed
// (Bun); an empty or over-limit text and a self-send are the Bun
// store errors, mapped here to the route's 400 shape. A repeated
// clientMessageId replays the stored message (the Bun dispatch key
// `direct-message:<sender>:<id>`), so a retried send never duplicates.
func (s *ChannelTailDirectStore) SendMessage(ctx context.Context, senderMemberID, recipientMemberID, text, clientMessageID string) (ChannelTailDirectMessage, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return ChannelTailDirectMessage{}, err
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ChannelTailDirectMessage{}, errChannelTailDirectTextRequired
	}
	if utf16Len(trimmed) > channelTailDirectTextUTF16 {
		return ChannelTailDirectMessage{}, errInvalid("A direct message can have up to 20000 characters.")
	}
	if senderMemberID == recipientMemberID {
		return ChannelTailDirectMessage{}, errChannelTailDirectSelf
	}
	memberA, memberB := channelTailSortedDirectPair(senderMemberID, recipientMemberID)
	threadID := ChannelTailDirectThreadID(memberA, memberB)
	createdAt := nowRFC3339Millis()

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ChannelTailDirectMessage{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Idempotent replay: the Bun dispatch key dedupes on
	// (sender, clientMessageId); the message PK is the client id.
	var existingJSON string
	err = tx.QueryRowContext(ctx,
		"SELECT message_json FROM projection_direct_messages WHERE message_id = ? AND sender_member_id = ?",
		clientMessageID, senderMemberID).Scan(&existingJSON)
	if err == nil {
		existing, derr := channelTailDecodeDirectMessage(existingJSON)
		if derr != nil {
			return ChannelTailDirectMessage{}, derr
		}
		return existing, nil
	}

	var lastSequence int64
	err = tx.QueryRowContext(ctx,
		"SELECT last_event_sequence FROM projection_direct_threads WHERE thread_id = ?",
		threadID).Scan(&lastSequence)
	threadExists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ChannelTailDirectMessage{}, err
	}
	sequence := lastSequence + 1
	message := ChannelTailDirectMessage{
		ID: clientMessageID, ThreadID: threadID,
		SenderMemberID: senderMemberID, RecipientMemberID: recipientMemberID,
		Text: trimmed, CreatedAt: createdAt, Sequence: sequence,
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return ChannelTailDirectMessage{}, err
	}
	if !threadExists {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO projection_direct_threads (
				thread_id, member_a_id, member_b_id, created_at, updated_at,
				last_message_id, last_event_sequence)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			threadID, memberA, memberB, createdAt, createdAt, message.ID, sequence); err != nil {
			return ChannelTailDirectMessage{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE projection_direct_threads
			 SET updated_at = ?, last_message_id = ?, last_event_sequence = ?
			 WHERE thread_id = ?`,
			createdAt, message.ID, sequence, threadID); err != nil {
			return ChannelTailDirectMessage{}, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_direct_messages (
			message_id, thread_id, sender_member_id, recipient_member_id, text,
			created_at, message_json, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		message.ID, message.ThreadID, message.SenderMemberID,
		message.RecipientMemberID, message.Text, message.CreatedAt,
		string(encoded), sequence); err != nil {
		// A concurrent retry may have won the PK race; replay it.
		var raced string
		if rerr := tx.QueryRowContext(ctx,
			"SELECT message_json FROM projection_direct_messages WHERE message_id = ? AND sender_member_id = ?",
			clientMessageID, senderMemberID).Scan(&raced); rerr == nil {
			return channelTailDecodeDirectMessage(raced)
		}
		return ChannelTailDirectMessage{}, err
	}
	if err := tx.Commit(); err != nil {
		return ChannelTailDirectMessage{}, err
	}
	return message, nil
}

// MarkRead is Bun TeamChatStore.markRead: the cursor only moves
// forward, clamped to the thread's last sequence; a thread the
// member does not belong to (or that does not exist) reads the zero
// state.
func (s *ChannelTailDirectStore) MarkRead(ctx context.Context, memberID, otherMemberID string, throughSequence int64) (ChannelTailDirectReadState, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return ChannelTailDirectReadState{}, err
	}
	zero := ChannelTailDirectReadState{}
	threadID := ChannelTailDirectThreadID(memberID, otherMemberID)
	rows, err := s.db.Query(ctx,
		`SELECT thread.last_event_sequence, read_state.last_read_sequence
		 FROM projection_direct_threads thread
		 LEFT JOIN projection_direct_reads read_state
		   ON read_state.thread_id = thread.thread_id AND read_state.member_id = ?
		 WHERE thread.thread_id = ? AND (thread.member_a_id = ? OR thread.member_b_id = ?)`,
		memberID, threadID, memberID, memberID)
	if err != nil {
		return zero, err
	}
	if len(rows) == 0 {
		return zero, nil
	}
	lastEventSequence := rowInt(rows[0], "last_event_sequence")
	lastRead := rowIntPtr(rows[0], "last_read_sequence")
	var lastReadValue int64
	if lastRead != nil {
		lastReadValue = *lastRead
	}
	clamped := throughSequence
	if clamped < 0 {
		clamped = 0
	}
	if clamped > lastEventSequence {
		clamped = lastEventSequence
	}
	next := lastReadValue
	if clamped > next {
		next = clamped
	}
	if lastReadValue >= next {
		return s.channelTailReadStateFromDB(ctx, memberID, threadID)
	}
	updatedAt := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_direct_reads (thread_id, member_id, last_read_sequence, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(thread_id, member_id) DO UPDATE SET
		   last_read_sequence = MAX(last_read_sequence, excluded.last_read_sequence),
		   updated_at = excluded.updated_at`,
		threadID, memberID, next, updatedAt); err != nil {
		return zero, err
	}
	return s.channelTailReadStateFromDB(ctx, memberID, threadID)
}
