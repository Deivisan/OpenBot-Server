package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Channels base surface (§6 channels + §9 baseline group): the durable
// channel chats the app speaks over CHANNEL_ROUTES (channels-v1.ts).
// This file is the SQL store; channels.go holds the wire handlers.
//
// The store mirrors the Bun ChannelStore (src/backend/channel-store.ts
// at the fork pin) over the same projection tables (migrations
// 0018-channels.ts). A Bun-written userData database already carries
// these tables and rows, so channels created by the Bun host are read
// here, and channels saved here are readable by Bun. Tables are created
// with CREATE TABLE IF NOT EXISTS on first use, the pattern the queue
// mirror and the messaging/agent-memory lanes already follow for
// shared Bun/Go databases.
//
// Scope of the core surface: channel CRUD (save/archive/restore/delete),
// the list summaries and the read page over stored messages/tasks, and
// per-member read cursors. The task executor behind the `send` command
// (channel-service.ts: dispatch, assignments, waits, starts) has no Go
// producer yet, so no tasks or messages are minted here; rows written
// by the Bun host pass through the read page untouched. Channel
// memories/routines (migration 0019 tables, the settings routes) stay
// with their own lane.

// ErrChannelNotFound marks an unknown channel id. Handlers map it to
// 404 `not_found` (Bun requireVisibleChannel answers the same for a
// channel the viewer cannot see).
var ErrChannelNotFound = &Error{Code: "not_found", Message: "Channel not found.", Status: 404}

// errChannelMemberUnavailable marks a save that adds an agent the host
// does not know (Bun channelMemberUnavailable).
var errChannelMemberUnavailable = &Error{Code: "invalid_request", Message: "A channel member is unavailable.", Status: 400}

// ChannelMember is one channel member (`{agentId}`).
type ChannelMember struct {
	AgentID string `json:"agentId"`
}

// ChannelIcon is the optional picture icon (`{name, hue}`), validated
// by the channel-picture-v1 projection rules.
type ChannelIcon struct {
	Name string `json:"name"`
	Hue  int    `json:"hue"`
}

// ChannelBrowser is the browser-in-channel setting: members, none, or
// one member agent.
type ChannelBrowser struct {
	Kind    string  `json:"kind"`
	AgentID *string `json:"agentId,omitempty"`
}

// Channel is one stored channel (the Bun `Channel` projection). The
// JSON marshal merges the modeled fields over any preserved unknown
// keys (e.g. `folders` from the channel-folders lane), so a Go update
// of a Bun-written channel never drops fields this host does not model.
type Channel struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Title        string          `json:"title"`
	Instructions string          `json:"instructions"`
	Members      []ChannelMember `json:"members"`
	LeadAgentID  *string         `json:"leadAgentId"`
	Isolated     *bool           `json:"isolated,omitempty"`
	Browser      *ChannelBrowser `json:"browser,omitempty"`
	Icon         *ChannelIcon    `json:"icon"`
	ImageURL     *string         `json:"imageUrl"`
	Archived     bool            `json:"archived"`
	Revision     int64           `json:"revision"`
	CreatedAt    string          `json:"createdAt"`

	extra map[string]json.RawMessage
}

// MarshalJSON renders the modeled fields, preserving unknown keys from
// the stored row underneath them.
func (c *Channel) MarshalJSON() ([]byte, error) {
	type plain Channel
	merged := make(map[string]json.RawMessage, len(c.extra)+12)
	for key, value := range c.extra {
		merged[key] = value
	}
	encoded, err := json.Marshal((*plain)(c))
	if err != nil {
		return nil, err
	}
	var modeled map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &modeled); err != nil {
		return nil, err
	}
	for key, value := range modeled {
		merged[key] = value
	}
	// `plain` has no MarshalJSON of its own, so the recursion above is
	// one level only; keys the modeled struct always emits (icon,
	// imageUrl) win over preserved extras, which matches the Bun
	// projection (the side transformers own those fields).
	delete(merged, "extra")
	return json.Marshal(merged)
}

// channelModeledKeys are the JSON keys the Channel struct owns; every
// other key of a stored row is preserved verbatim in extra.
var channelModeledKeys = map[string]bool{
	"id": true, "name": true, "title": true, "instructions": true,
	"members": true, "leadAgentId": true, "isolated": true,
	"browser": true, "icon": true, "imageUrl": true,
	"archived": true, "revision": true, "createdAt": true,
}

// decodeChannelJSON parses one stored channel_json value.
func decodeChannelJSON(raw string) (*Channel, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		return nil, err
	}
	var channel Channel
	if err := json.Unmarshal([]byte(raw), &channel); err != nil {
		return nil, err
	}
	channel.extra = make(map[string]json.RawMessage)
	for key, value := range all {
		if !channelModeledKeys[key] {
			channel.extra[key] = value
		}
	}
	if channel.Members == nil {
		channel.Members = []ChannelMember{}
	}
	return &channel, nil
}

// ChannelDraftInput is a validated save draft. The pointer fields
// distinguish "absent from the draft" (keep the stored value, the Bun
// spread semantics) from an explicit value; IconPresent additionally
// distinguishes an explicit null icon (clear) from no icon key.
type ChannelDraftInput struct {
	Name         string
	Title        string
	Instructions string
	Members      []ChannelMember
	LeadAgentID  *string
	Isolated     *bool
	Browser      *ChannelBrowser
	IconPresent  bool
	Icon         *ChannelIcon
}

// ChannelPreview is the list summary's last-message preview.
type ChannelPreview struct {
	AuthorName string           `json:"authorName"`
	Author     ChannelAuthorRef `json:"author"`
	Status     string           `json:"status"`
	Text       string           `json:"text"`
	At         string           `json:"at"`
}

// ChannelAuthorRef is a preview author (`{kind, id}`).
type ChannelAuthorRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// ChannelThreadRef is one member agent thread of a channel
// (channel-attention-v1 `threads`).
type ChannelThreadRef struct {
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
}

// ChannelSummaryData is one list row before wire rendering: the
// channel plus the computed summary fields (Bun ChannelSummary).
type ChannelSummaryData struct {
	Channel     *Channel
	UnreadCount int64
	ActiveTasks int64
	OpenTasks   int64
	LastMessage *ChannelPreview
	Threads     []ChannelThreadRef
}

// ChannelPage is one read page (Bun ChannelPage without the extent
// fields; the older extent stays with the page-tasks lane).
type ChannelPage struct {
	Channel         *Channel
	Messages        []json.RawMessage
	Tasks           []json.RawMessage
	OlderCursor     *int64
	ThroughSequence int64
}

// ChannelStore is the channels SQL store over the shared userData
// database. agentExists reports whether an agent id is known; it is
// consulted only for members a save adds (Bun rejects unknown new
// members). A nil checker skips that check.
type ChannelStore struct {
	db          *store.DB
	agentExists func(ctx context.Context, id string) (bool, error)
}

// NewChannelStore builds the store over an open database.
func NewChannelStore(db *store.DB, agentExists func(ctx context.Context, id string) (bool, error)) *ChannelStore {
	return &ChannelStore{db: db, agentExists: agentExists}
}

// channelSchema mirrors Bun migration 0018 (CHANNEL_SCHEMA_SQL) column
// for column; IF NOT EXISTS throughout because the same text is the
// migration and the tail of the latest Bun schema.
var channelSchema = []string{
	`CREATE TABLE IF NOT EXISTS projection_channels (
		channel_id TEXT PRIMARY KEY,
		channel_json TEXT NOT NULL CHECK(json_valid(channel_json))
	)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_messages (
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
		message_id TEXT NOT NULL,
		sequence INTEGER NOT NULL,
		message_json TEXT NOT NULL CHECK(json_valid(message_json)),
		PRIMARY KEY(channel_id, message_id)
	)`,
	`CREATE INDEX IF NOT EXISTS channel_messages_sequence ON projection_channel_messages(channel_id, sequence)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_tasks (
		task_id TEXT PRIMARY KEY,
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
		task_json TEXT NOT NULL CHECK(json_valid(task_json))
	)`,
	`CREATE INDEX IF NOT EXISTS channel_tasks_channel ON projection_channel_tasks(channel_id)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_assignments (
		assignment_id TEXT PRIMARY KEY,
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
		task_id TEXT NOT NULL REFERENCES projection_channel_tasks(task_id),
		delivery_id TEXT UNIQUE,
		assignment_json TEXT NOT NULL CHECK(json_valid(assignment_json))
	)`,
	`CREATE INDEX IF NOT EXISTS channel_assignments_channel ON projection_channel_assignments(channel_id)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_contexts (
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
		agent_id TEXT NOT NULL,
		thread_id TEXT NOT NULL UNIQUE,
		session_id TEXT,
		through_sequence INTEGER NOT NULL DEFAULT 0,
		summary_version INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(channel_id, agent_id)
	)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_summaries (
		channel_id TEXT PRIMARY KEY REFERENCES projection_channels(channel_id),
		version INTEGER NOT NULL,
		through_sequence INTEGER NOT NULL,
		text TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS projection_channel_reads (
		channel_id TEXT NOT NULL REFERENCES projection_channels(channel_id),
		member_id TEXT NOT NULL,
		through_sequence INTEGER NOT NULL,
		PRIMARY KEY(channel_id, member_id)
	)`,
}

// EnsureSchema creates the channel tables when missing. It is cheap
// when they exist and runs at the start of every store method, so a
// database without channel tables reads as empty instead of failing.
func (s *ChannelStore) EnsureSchema(ctx context.Context) error {
	for _, ddl := range channelSchema {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("channels: ensure schema: %w", err)
		}
	}
	return nil
}

// Get returns the stored channel, or (nil, false, nil) when unknown.
func (s *ChannelStore) Get(ctx context.Context, channelID string) (*Channel, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT channel_json FROM projection_channels WHERE channel_id = ? LIMIT 1", channelID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	channel, err := decodeChannelJSON(rowString(rows[0], "channel_json"))
	if err != nil {
		return nil, false, err
	}
	return channel, true, nil
}

// Exists reports whether the channel row is present.
func (s *ChannelStore) Exists(ctx context.Context, channelID string) (bool, error) {
	_, found, err := s.Get(ctx, channelID)
	return found, err
}

// Save applies one validated draft: it creates the channel when it
// does not exist (unless update is set, which then answers
// ErrChannelNotFound, the Bun save-update rule) or replaces the draft
// fields of the stored channel. The revision follows Bun commit
// semantics: creation persists revision 1 (the fresh channel starts
// at 0 and the commit increments), every later save increments by one.
// Absent optional draft fields keep their stored values; an explicit
// null icon clears the icon. A browser member who is not in the member
// list coerces to `none` (Bun withBrowserMember).
func (s *ChannelStore) Save(ctx context.Context, channelID string, draft ChannelDraftInput, update bool) (*Channel, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	existing, found, err := s.Get(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !found && update {
		return nil, ErrChannelNotFound
	}
	if s.agentExists != nil {
		known := map[string]bool{}
		if found {
			for _, member := range existing.Members {
				known[member.AgentID] = true
			}
		}
		for _, member := range draft.Members {
			if known[member.AgentID] {
				continue
			}
			ok, err := s.agentExists(ctx, member.AgentID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errChannelMemberUnavailable
			}
		}
	}
	channel := existing
	if !found {
		channel = &Channel{
			ID:        channelID,
			CreatedAt: nowRFC3339Millis(),
			Revision:  0,
			Members:   []ChannelMember{},
		}
	}
	channel.Name = draft.Name
	channel.Title = draft.Title
	channel.Instructions = draft.Instructions
	channel.Members = draft.Members
	channel.LeadAgentID = draft.LeadAgentID
	if draft.Isolated != nil {
		channel.Isolated = draft.Isolated
	}
	if draft.Browser != nil {
		channel.Browser = coerceBrowserMember(draft.Browser, draft.Members)
	}
	if draft.IconPresent {
		channel.Icon = draft.Icon
	}
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_channels (channel_id, channel_json) VALUES (?, ?)
		 ON CONFLICT(channel_id) DO UPDATE SET channel_json = excluded.channel_json`,
		channelID, string(encoded)); err != nil {
		return nil, err
	}
	return channel, nil
}

// coerceBrowserMember mirrors Bun withBrowserMember: a `member`
// browser naming an agent outside the member list reads as `none`.
func coerceBrowserMember(browser *ChannelBrowser, members []ChannelMember) *ChannelBrowser {
	if browser.Kind != "member" {
		return browser
	}
	for _, member := range members {
		if browser.AgentID != nil && member.AgentID == *browser.AgentID {
			return browser
		}
	}
	return &ChannelBrowser{Kind: "none"}
}

// SetArchived flips the archived flag (the archive/restore commands)
// and increments the revision. Task side effects of the Bun service
// (pausing open tasks on archive) need the task executor and stay
// deferred with it.
func (s *ChannelStore) SetArchived(ctx context.Context, channelID string, archived bool) (*Channel, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil || !found {
		return nil, errOrChannelNotFound(found, err)
	}
	channel.Archived = archived
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return nil, err
	}
	return channel, nil
}

func errOrChannelNotFound(found bool, err error) error {
	if err != nil {
		return err
	}
	if !found {
		return ErrChannelNotFound
	}
	return nil
}

// Delete removes the channel and every channel-owned projection row.
// Unknown channels answer ErrChannelNotFound. The Bun delete also
// tears down member threads, mailbox copies and receipts; those
// producers (threads/mailbox lanes) are not owned here.
func (s *ChannelStore) Delete(ctx context.Context, channelID string) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	found, err := s.Exists(ctx, channelID)
	if err != nil {
		return err
	}
	if !found {
		return ErrChannelNotFound
	}
	for _, table := range []string{
		"projection_channel_assignments",
		"projection_channel_contexts",
		"projection_channel_tasks",
		"projection_channel_messages",
		"projection_channel_summaries",
		"projection_channel_reads",
		"projection_channels",
	} {
		if _, err := s.db.Exec(ctx,
			"DELETE FROM "+table+" WHERE channel_id = ?", channelID); err != nil {
			return err
		}
	}
	return nil
}

// MarkRead moves the member's read cursor forward to throughSequence,
// clamped to the latest stored sequence and never backwards (Bun
// markRead). It returns the channel unchanged (revision untouched).
func (s *ChannelStore) MarkRead(ctx context.Context, channelID, memberID string, throughSequence int64) (*Channel, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil || !found {
		return nil, errOrChannelNotFound(found, err)
	}
	latest, err := s.storedSequence(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if throughSequence > latest {
		throughSequence = latest
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_channel_reads (channel_id, member_id, through_sequence)
		 VALUES (?, ?, ?)
		 ON CONFLICT(channel_id, member_id) DO UPDATE
		   SET through_sequence = MAX(through_sequence, excluded.through_sequence)`,
		channelID, memberID, throughSequence); err != nil {
		return nil, err
	}
	return channel, nil
}

// storedSequence returns the highest message sequence, 0 when none.
func (s *ChannelStore) storedSequence(ctx context.Context, channelID string) (int64, error) {
	rows, err := s.db.Query(ctx,
		"SELECT COALESCE(MAX(sequence), 0) AS sequence FROM projection_channel_messages WHERE channel_id = ?",
		channelID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rowInt(rows[0], "sequence"), nil
}

const channelPageLimit = 100

// shownMessageSQL mirrors the Bun SHOWN_MESSAGE_SQL: rows not marked
// deleted in their JSON.
const shownMessageSQL = `(instr(message_json, '"deleted"') = 0 OR json_extract(message_json, '$.deleted') IS NOT 1)`

// Page returns one read page: the channel, its messages ascending
// (the newest `limit` rows strictly below beforeSequence when set),
// all of its tasks in insertion order, the older cursor and the
// latest sequence (Bun pageWithoutExtent).
func (s *ChannelStore) Page(ctx context.Context, channelID string, beforeSequence *int64, limit int) (*ChannelPage, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil || !found {
		return nil, errOrChannelNotFound(found, err)
	}
	if limit <= 0 {
		limit = channelPageLimit
	}
	query := "SELECT sequence, message_json FROM projection_channel_messages WHERE channel_id = ? AND " + shownMessageSQL
	args := []any{channelID}
	if beforeSequence != nil {
		query += " AND sequence < ?"
		args = append(args, *beforeSequence)
	}
	query += " ORDER BY sequence DESC, message_id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	// Rows arrive newest-first; reversing yields the ascending page.
	// The (limit+1)-th row is the one beyond the page: it only proves
	// older rows exist (Bun shifts it off and cursors at the oldest
	// shown sequence).
	messages := make([]json.RawMessage, 0, len(rows))
	sequences := make([]int64, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		messages = append(messages, json.RawMessage(rowString(rows[i], "message_json")))
		sequences = append(sequences, rowInt(rows[i], "sequence"))
	}
	var olderCursor *int64
	if len(sequences) > limit {
		older := sequences[1]
		olderCursor = &older
		messages = messages[1:]
		sequences = sequences[1:]
	}
	taskRows, err := s.db.Query(ctx,
		"SELECT task_json FROM projection_channel_tasks WHERE channel_id = ? ORDER BY rowid", channelID)
	if err != nil {
		return nil, err
	}
	tasks := make([]json.RawMessage, 0, len(taskRows))
	for _, row := range taskRows {
		tasks = append(tasks, json.RawMessage(rowString(row, "task_json")))
	}
	latest, err := s.storedSequence(ctx, channelID)
	if err != nil {
		return nil, err
	}
	return &ChannelPage{
		Channel: channel, Messages: messages, Tasks: tasks,
		OlderCursor: olderCursor, ThroughSequence: latest,
	}, nil
}

// List returns every channel summary in insertion order (Bun
// store.list): unread count for the member, running/open task counts,
// the latest-message preview and the member agent threads.
func (s *ChannelStore) List(ctx context.Context, memberID string) ([]ChannelSummaryData, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT channel_id, channel_json FROM projection_channels ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	threadsByChannel, err := s.channelThreads(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelSummaryData, 0, len(rows))
	for _, row := range rows {
		channel, err := decodeChannelJSON(rowString(row, "channel_json"))
		if err != nil {
			return nil, err
		}
		summary := ChannelSummaryData{Channel: channel, Threads: []ChannelThreadRef{}}
		if summary.UnreadCount, err = s.unreadCount(ctx, channel.ID, memberID); err != nil {
			return nil, err
		}
		if summary.ActiveTasks, summary.OpenTasks, err = s.taskCounts(ctx, channel.ID); err != nil {
			return nil, err
		}
		if summary.LastMessage, err = s.lastPreview(ctx, channel.ID); err != nil {
			return nil, err
		}
		for _, thread := range threadsByChannel[channel.ID] {
			if channelHasMember(channel, thread.AgentID) {
				summary.Threads = append(summary.Threads, thread)
			}
		}
		out = append(out, summary)
	}
	return out, nil
}

func channelHasMember(channel *Channel, agentID string) bool {
	for _, member := range channel.Members {
		if member.AgentID == agentID {
			return true
		}
	}
	return false
}

// channelThreads reads the member-thread contexts when the table
// exists (a database that predates it lists no threads).
func (s *ChannelStore) channelThreads(ctx context.Context) (map[string][]ChannelThreadRef, error) {
	out := map[string][]ChannelThreadRef{}
	if !s.tableExists(ctx, "projection_channel_contexts") {
		return out, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT channel_id, agent_id, thread_id FROM projection_channel_contexts ORDER BY channel_id, agent_id")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		id := rowString(row, "channel_id")
		out[id] = append(out[id], ChannelThreadRef{
			AgentID:  rowString(row, "agent_id"),
			ThreadID: rowString(row, "thread_id"),
		})
	}
	return out, nil
}

func (s *ChannelStore) tableExists(ctx context.Context, name string) bool {
	exists, err := s.db.TableExists(ctx, name)
	return err == nil && exists
}

// taskCounts mirrors TASK_COUNTS_SQL: running tasks and open tasks
// (queued, waiting or running).
func (s *ChannelStore) taskCounts(ctx context.Context, channelID string) (running, open int64, err error) {
	rows, err := s.db.Query(ctx, `SELECT
		COALESCE(SUM(json_extract(task_json, '$.state') = 'running'), 0) AS running,
		COALESCE(SUM(json_extract(task_json, '$.state') IN ('queued', 'waiting', 'running')), 0) AS open
		FROM projection_channel_tasks WHERE channel_id = ?`, channelID)
	if err != nil || len(rows) == 0 {
		return 0, 0, err
	}
	return rowInt(rows[0], "running"), rowInt(rows[0], "open"), nil
}

// unreadCountSQL mirrors UNREAD_COUNT_SQL: shown messages after the
// member's read cursor, excluding the member's own messages and the
// noise item types (plan/subagents/channel-change/context-reset/
// commentary) and the routing/sign-in/setting-link event prefixes.
const unreadCountSQL = `SELECT COUNT(*) AS unread FROM projection_channel_messages AS m
	WHERE m.channel_id = ?
	  AND m.sequence > COALESCE(
	    (SELECT r.through_sequence FROM projection_channel_reads AS r
	      WHERE r.channel_id = ? AND r.member_id = ?), 0)
	  AND (instr(m.message_json, '"deleted"') = 0 OR json_extract(m.message_json, '$.deleted') IS NOT 1)
	  AND json_extract(m.message_json, '$.author.id') IS NOT ?
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'channel-change'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'context-reset'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'channel-routing-event:%'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'mcp-sign-in:%'
	  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'setting-link:%'`

func (s *ChannelStore) unreadCount(ctx context.Context, channelID, memberID string) (int64, error) {
	rows, err := s.db.Query(ctx, unreadCountSQL, channelID, channelID, memberID, memberID)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return rowInt(rows[0], "unread"), nil
}

// storedMessage is the slice of a stored channel message the summary
// preview needs.
type storedMessage struct {
	Author struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"author"`
	Message struct {
		Text           string            `json:"text"`
		CreatedAt      string            `json:"createdAt"`
		Status         string            `json:"status"`
		QuestionPrompt json.RawMessage   `json:"questionPrompt"`
		Attachments    []json.RawMessage `json:"attachments"`
	} `json:"message"`
}

// lastPreview returns the latest shown message preview (Bun
// CHANNEL_SUMMARY_ROWS_SQL + previewText), or nil when the channel has
// no shown message. The markdown-to-preview conversion is a plain
// whitespace collapse here; the Bun markdownPreviewText strip stays a
// known approximation (see the lane report).
func (s *ChannelStore) lastPreview(ctx context.Context, channelID string) (*ChannelPreview, error) {
	rows, err := s.db.Query(ctx, `SELECT m.message_json FROM projection_channel_messages AS m
		WHERE m.channel_id = ?
		  AND (instr(m.message_json, '"deleted"') = 0 OR json_extract(m.message_json, '$.deleted') IS NOT 1)
		  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan'
		  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents'
		  AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary'
		ORDER BY m.sequence DESC, m.message_id DESC LIMIT 1`, channelID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	var message storedMessage
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &message); err != nil {
		return nil, nil
	}
	text := previewText(message.Message.Text)
	if text == "" {
		switch {
		case len(message.Message.QuestionPrompt) > 0 && string(message.Message.QuestionPrompt) != "null":
			text = "Asked a question"
		case len(message.Message.Attachments) > 0:
			text = "Sent an attachment"
		default:
			text = "Sent a message"
		}
	}
	return &ChannelPreview{
		AuthorName: truncateUTF16(message.Author.Name, 120),
		Author:     ChannelAuthorRef{Kind: message.Author.Kind, ID: message.Author.ID},
		Status:     message.Message.Status,
		Text:       text,
		At:         truncateUTF16(message.Message.CreatedAt, 80),
	}, nil
}

// previewText collapses the source text (first 2560 UTF-16 units, the
// Bun CHANNEL_PREVIEW_SOURCE_LIMIT) to the 160-unit preview.
func previewText(text string) string {
	collapsed := strings.Join(strings.Fields(truncateUTF16(text, 2560)), " ")
	return truncateUTF16(collapsed, 160)
}
