package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Thread extensions store seams (agent-thread-branches-v1,
// agent-archived-threads-v1, and the agent-thread-naming-v1 store
// verb): the SQL methods the thread routes need, added here as
// methods on the existing SQLStore so the shared store files stay
// untouched. SQLStore gains ListArchivedTasksPage,
// ListThreadBranchLinks, BranchThreadTask and
// NameThreadAutomatically. The routes and capability announcements
// live in thread_extensions.go.
//
// Semantics mirror the Bun host (fork pin 5221b9a222):
//
//   - Archived paging (AgentThreadStore.archivedPage + AgentTasks.
//     archivedPage): archived registry rows only, newest updated_at
//     first (thread_id ascending on ties), page limit 50 with one
//     extra row probed for hasMore. The cursor is the last row of
//     the previous page ({updatedAt, threadId}); rows strictly
//     after it in that order form the next page. Archived tasks are
//     always state "closed" with a null active turn (Bun
//     #publicTask).
//
//   - Branching (AgentTasks.branch + AgentThreadStore.branchSource/
//     branch): the source is a task (or, with a null taskId, the
//     agent's current thread). A busy source (active turn, or an
//     active queue lane for an explicit task) answers 409; a full
//     thread room (50 open tasks) answers 409; the branch point
//     must be a finished assistant message, and the new thread
//     copies every message up to that message's turn group
//     (group_start/group_first/group_id tuple), with fresh message
//     ids, reply references remapped inside the copy, delivery and
//     reaction fields stripped, and attachment ids remapped to
//     fresh ids (the Go host persists attachments as message-JSON
//     summaries over staged files, so the copy remaps the summary
//     ids and shares the staged file — Bun copies the file bytes
//     into a new staged attachment). The branch title follows
//     branchTitle ("<root> #<n>") over the source title (with a
//     trailing " #<n>" stripped when the source is itself an
//     auto-titled branch), or the copied history's last user line
//     ("Branched chat" fallback) for a current-thread source.
//
//   - Branch idempotency: Bun dedupes on (agentId, requestId)
//     through its durable command log (branchCommandId). This host
//     has no command-log table, so the dedupe registry here is
//     process-lifetime only: a retry with the same requestId
//     returns the branch created earlier in this process, but a
//     retry after a host restart creates a second branch. The
//     registry is also the reason BranchThreadTask serialises on a
//     package mutex (Bun serialises branches with a permit).
//
//   - Naming (AgentThreadStore.nameAutomatically): the store verb
//     the future auto-naming pipeline calls — it renames only
//     title_source='auto' rows and marks them 'agent'. The
//     agent-thread-naming-v1 side projection (`naming: true` on a
//     task while naming is pending) has no producer in this host
//     yet (no naming pipeline runs), so the capability stays
//     unannounced; see thread_extensions.go.

// ArchivedThreadsPageLimit is the archived-page size
// (AGENT_ARCHIVED_THREADS_PAGE_LIMIT in agent-archived-threads-v1.ts).
const ArchivedThreadsPageLimit = 50

// ThreadBranchesLimit is the branches-list cap
// (AGENT_THREAD_BRANCHES_LIMIT in agent-thread-branches-v1.ts).
const ThreadBranchesLimit = 50

// threadOpenLimit mirrors INPUT_LIMITS.agentTasks (50): the most
// open (unarchived) tasks one agent may hold. SQLStore.CreateTask
// does not enforce it today (the driver start path owns room
// checks); branching enforces it like Bun #requireRoom.
const threadOpenLimit = 50

// ErrThreadBranchBusy marks a branch whose source thread has work
// in flight (Bun reason "source-busy", 409).
var ErrThreadBranchBusy = &Error{Code: "branch_source_busy", Message: "branch source is busy", Status: 409}

// ErrThreadLimitReached marks a branch at the open-thread room
// limit (Bun reason "thread-limit", 409).
var ErrThreadLimitReached = &Error{Code: "thread_limit", Message: "thread limit reached", Status: 409}

// ErrBranchMessageNotFound marks a branch point that is not a
// finished assistant message of the source thread (Bun reason
// "message-not-found", 404).
var ErrBranchMessageNotFound = &Error{Code: "not_found", Message: "branch message not found", Status: 404}

// ArchivedThreadCursor is one archived-page cursor
// ({updatedAt, threadId} in agent-archived-threads-v1.ts).
type ArchivedThreadCursor struct {
	UpdatedAt string
	ThreadID  string
}

// ThreadBranchLink is the branch link the branch route merges into
// the task answer and the branches list carries per task
// (agent-thread-branches-v1.ts `link`/`taskLink`): the public
// source (null when the source is the agent's current thread, or
// the title when the source row is gone) plus the copied range.
type ThreadBranchLink struct {
	SourceTaskID     *string `json:"sourceTaskId"`
	SourceTitle      *string `json:"sourceTitle"`
	SourceMessageID  string  `json:"sourceMessageId"`
	ThroughMessageID string  `json:"throughMessageId"`
}

// ThreadBranchListLink is one branches-list entry: the branch
// task's public id plus its link fields.
type ThreadBranchListLink struct {
	TaskID           string  `json:"taskId"`
	SourceTaskID     *string `json:"sourceTaskId"`
	SourceTitle      *string `json:"sourceTitle"`
	SourceMessageID  string  `json:"sourceMessageId"`
	ThroughMessageID string  `json:"throughMessageId"`
}

// ListArchivedTasksPage returns one page of an agent's archived
// tasks, newest first, plus hasMore. The page size is
// ArchivedThreadsPageLimit; one extra row is probed for hasMore
// (Bun archivedPage with limit+1). An unknown agent is
// ErrAgentNotFound; a database without the registry reads as an
// empty page, like ListTasks.
func (s *SQLStore) ListArchivedTasksPage(ctx context.Context, agentID string, before *ArchivedThreadCursor) ([]Task, bool, error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return nil, false, err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return []Task{}, false, nil
	}
	var lastUpdated, lastThread any
	if before != nil {
		lastUpdated = before.UpdatedAt
		lastThread = before.ThreadID
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, agent_id,
		        origin, title, outcome, error, created_at, updated_at, archived_at
		 FROM projection_agent_threads
		 WHERE agent_id = ? AND archived_at IS NOT NULL
		   AND (? IS NULL OR updated_at < ? OR (updated_at = ? AND thread_id > ?))
		 ORDER BY updated_at DESC, thread_id ASC LIMIT ?`,
		agentID, lastUpdated, lastUpdated, lastUpdated, lastThread, ArchivedThreadsPageLimit+1)
	if err != nil {
		return nil, false, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		if rowString(row, "thread_id") == "" {
			continue
		}
		// Archived tasks never carry an active turn on the wire
		// (Bun #publicTask: activeTurnId is null when closed).
		tasks = append(tasks, taskFromRow(row, nil, false))
	}
	hasMore := len(tasks) > ArchivedThreadsPageLimit
	if hasMore {
		tasks = tasks[:ArchivedThreadsPageLimit]
	}
	return tasks, hasMore, nil
}

// ListThreadBranchLinks returns the agent's branch links
// (agent-thread-branches-v1.ts list route): Bun derives them from
// the task snapshot (the newest 50 tasks, archived last), so this
// reads the same capped, ordered registry slice and keeps the rows
// carrying a complete branch link. A row with an incomplete link
// (only some branch columns set) is skipped, like a snapshot task
// without a branch.
func (s *SQLStore) ListThreadBranchLinks(ctx context.Context, agentID string) ([]ThreadBranchListLink, error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return []ThreadBranchListLink{}, nil
	}
	current, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id,
		        branch_source_thread_id, branch_source_message_id, branch_through_message_id
		 FROM projection_agent_threads
		 WHERE agent_id = ?
		 ORDER BY archived_at IS NOT NULL, updated_at DESC, thread_id ASC LIMIT ?`,
		agentID, ArchivedThreadsPageLimit)
	if err != nil {
		return nil, err
	}
	links := make([]ThreadBranchListLink, 0, len(rows))
	for _, row := range rows {
		sourceThread := rowString(row, "branch_source_thread_id")
		sourceMessage := rowString(row, "branch_source_message_id")
		through := rowString(row, "branch_through_message_id")
		if sourceThread == "" || sourceMessage == "" || through == "" {
			continue
		}
		link, err := s.publicBranchLink(ctx, agentID, current, sourceThread, sourceMessage, through)
		if err != nil {
			return nil, err
		}
		links = append(links, ThreadBranchListLink{
			TaskID:           rowString(row, "task_id"),
			SourceTaskID:     link.SourceTaskID,
			SourceTitle:      link.SourceTitle,
			SourceMessageID:  link.SourceMessageID,
			ThroughMessageID: link.ThroughMessageID,
		})
		if len(links) >= ThreadBranchesLimit {
			break
		}
	}
	return links, nil
}

// publicBranchLink renders one stored branch link in its public
// form (Bun #publicBranch): when the source is the agent's current
// thread the source identity is hidden (nulls); otherwise the
// source task's public id and fitted title ride along, falling
// back to the raw source thread id (and a null title) when the
// source row is gone.
func (s *SQLStore) publicBranchLink(ctx context.Context, agentID, currentThreadID, sourceThreadID, sourceMessageID, throughMessageID string) (ThreadBranchLink, error) {
	link := ThreadBranchLink{SourceMessageID: sourceMessageID, ThroughMessageID: throughMessageID}
	if sourceThreadID == currentThreadID {
		return link, nil
	}
	link.SourceTaskID = &sourceThreadID
	if !s.tableExists(ctx, "projection_agent_threads") {
		return link, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(legacy_task_id, thread_id) AS task_id, title
		 FROM projection_agent_threads WHERE thread_id = ? AND agent_id = ? LIMIT 1`,
		sourceThreadID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return link, nil
		}
		return ThreadBranchLink{}, err
	}
	if len(rows) == 0 {
		return link, nil
	}
	if taskID := rowString(rows[0], "task_id"); taskID != "" {
		link.SourceTaskID = &taskID
	}
	if title := rowString(rows[0], "title"); title != "" {
		fitted := truncateChars(title, 120)
		link.SourceTitle = &fitted
	}
	return link, nil
}

// threadBranchMu serialises branching host-wide (Bun #branches
// permit) and guards threadBranchRequests, the process-lifetime
// (agentId, requestId) -> branch thread dedupe registry (Bun
// branchCommandId; see the file header for the durability gap).
var threadBranchMu sync.Mutex

var threadBranchRequests = map[string]string{}

// BranchThreadTask branches an agent thread at one message (Bun
// AgentTasks.branch): it creates a new live thread copying the
// source messages through the chosen assistant message and
// returns the new task plus its public branch link. sourceTaskID
// nil branches the agent's current thread. Errors: unknown agent
// ErrAgentNotFound, unknown source task ErrTaskNotFound, a branch
// point that is not a finished assistant message
// ErrBranchMessageNotFound, a busy source ErrThreadBranchBusy, a
// full thread room ErrThreadLimitReached. A repeated requestId
// returns the earlier branch (process-lifetime dedupe).
func (s *SQLStore) BranchThreadTask(ctx context.Context, agentID string, sourceTaskID *string, messageID, requestID string) (Task, ThreadBranchLink, error) {
	zeroTask := Task{}
	zeroLink := ThreadBranchLink{}
	threadBranchMu.Lock()
	defer threadBranchMu.Unlock()
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return zeroTask, zeroLink, err
	}
	key := agentID + "\x00" + requestID
	if prevThread, ok := threadBranchRequests[key]; ok {
		task, link, found, err := s.branchTaskForThread(ctx, agentID, prevThread)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		if found {
			return task, link, nil
		}
		// The earlier branch row is gone (deleted): branch again,
		// like Bun branchFor returning null for a missing thread.
	}

	// Resolve the source (Bun #branchSource).
	var sourceThreadID string
	var sourceTitle *string
	explicitTask := sourceTaskID != nil
	if explicitTask {
		row, found, err := s.threadRegistryRowByTask(ctx, agentID, *sourceTaskID)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		if !found {
			return zeroTask, zeroLink, ErrTaskNotFound
		}
		sourceThreadID = rowString(row, "thread_id")
		title := rowString(row, "title")
		if hasCompleteBranchLink(row) && rowString(row, "title_source") == "auto" {
			title = stripBranchNumberSuffix(title)
		}
		sourceTitle = &title
	} else {
		current, err := s.RequireAgent(ctx, agentID)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		if current == "" {
			return zeroTask, zeroLink, ErrTaskNotFound
		}
		sourceThreadID = current
	}

	// Busy source (Bun "source-busy"): an active turn on the source
	// thread, or (explicit tasks only) an active queue lane.
	_, activeTurnID, err := s.ThreadMeta(ctx, agentID, sourceThreadID)
	if err != nil {
		return zeroTask, zeroLink, err
	}
	if activeTurnID != nil {
		return zeroTask, zeroLink, ErrThreadBranchBusy
	}
	if explicitTask {
		active, err := s.threadLaneActive(ctx, sourceThreadID)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		if active {
			return zeroTask, zeroLink, ErrThreadBranchBusy
		}
	}

	if !s.tableExists(ctx, "projection_agent_threads") {
		return zeroTask, zeroLink, fmt.Errorf("teamapi: cannot branch the thread (no task registry)")
	}
	// Room (Bun "thread-limit").
	open, err := s.openThreadCount(ctx, agentID)
	if err != nil {
		return zeroTask, zeroLink, err
	}
	if open >= threadOpenLimit {
		return zeroTask, zeroLink, ErrThreadLimitReached
	}

	// Messages through the branch point (Bun "message-not-found").
	sourceRows, err := s.branchSourceRows(ctx, sourceThreadID, messageID)
	if err != nil {
		return zeroTask, zeroLink, err
	}

	// Title (Bun branch title or last-user-line title).
	title := ""
	if sourceTitle != nil {
		titles, err := s.threadTitles(ctx, agentID)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		title = branchTitleFor(*sourceTitle, titles)
	} else {
		title = branchTitleFromMessages(sourceRows)
	}

	// Copy with fresh ids (Bun copyBranchMessages).
	newThreadID := "openbot-thread-" + newUUID()
	idMap := make(map[string]string, len(sourceRows))
	for _, src := range sourceRows {
		idMap[src.row.MessageID] = newUUID()
	}
	attachmentIDs := map[string]string{}
	copied := make([]branchCopyRow, 0, len(sourceRows))
	var throughID string
	var throughKey OrderKey
	for i, src := range sourceRows {
		newID := idMap[src.row.MessageID]
		copiedJSON, err := copyBranchMessageJSON(src.row.MessageJSON, newID, idMap, attachmentIDs)
		if err != nil {
			return zeroTask, zeroLink, err
		}
		copiedRow := src.row
		copiedRow.MessageID = newID
		copiedRow.Ordinal = int64(i + 1)
		copied = append(copied, branchCopyRow{row: copiedRow, itemType: src.itemType, messageJSON: copiedJSON})
		if key := copiedRow.OrderKey(); throughID == "" || key.Compare(throughKey) > 0 {
			throughID, throughKey = newID, key
		}
	}
	if throughID == "" {
		return zeroTask, zeroLink, ErrBranchMessageNotFound
	}

	now := nowRFC3339Millis()
	sequence := int64(len(copied))
	if err := s.insertBranchThread(ctx, agentID, newThreadID, title, now, sequence, copied, sourceThreadID, messageID, throughID); err != nil {
		return zeroTask, zeroLink, err
	}
	threadBranchRequests[key] = newThreadID

	task, err := s.TaskRow(ctx, agentID, newThreadID)
	if err != nil {
		return zeroTask, zeroLink, err
	}
	current, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return zeroTask, zeroLink, err
	}
	link, err := s.publicBranchLink(ctx, agentID, current, sourceThreadID, messageID, throughID)
	if err != nil {
		return zeroTask, zeroLink, err
	}
	return task, link, nil
}

// branchTaskForThread loads a previously created branch for a
// requestId retry: the task row plus its public link. found is
// false when the branch row was deleted meanwhile.
func (s *SQLStore) branchTaskForThread(ctx context.Context, agentID, threadID string) (Task, ThreadBranchLink, bool, error) {
	rows, err := s.db.Query(ctx,
		`SELECT branch_source_thread_id, branch_source_message_id, branch_through_message_id
		 FROM projection_agent_threads WHERE thread_id = ? AND agent_id = ? LIMIT 1`,
		threadID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return Task{}, ThreadBranchLink{}, false, nil
		}
		return Task{}, ThreadBranchLink{}, false, err
	}
	if len(rows) == 0 {
		return Task{}, ThreadBranchLink{}, false, nil
	}
	task, err := s.TaskRow(ctx, agentID, threadID)
	if err != nil {
		return Task{}, ThreadBranchLink{}, false, err
	}
	current, err := s.RequireAgent(ctx, agentID)
	if err != nil {
		return Task{}, ThreadBranchLink{}, false, err
	}
	link, err := s.publicBranchLink(ctx, agentID, current,
		rowString(rows[0], "branch_source_thread_id"),
		rowString(rows[0], "branch_source_message_id"),
		rowString(rows[0], "branch_through_message_id"))
	if err != nil {
		return Task{}, ThreadBranchLink{}, false, err
	}
	return task, link, true, nil
}

// threadRegistryRowByTask loads one registry row by public task id
// (legacy_task_id, or the thread id when the legacy id is null),
// mirroring ResolveTaskThread's registry half.
func (s *SQLStore) threadRegistryRowByTask(ctx context.Context, agentID, taskID string) (map[string]any, bool, error) {
	if !s.tableExists(ctx, "projection_agent_threads") {
		return nil, false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, COALESCE(legacy_task_id, thread_id) AS task_id, agent_id,
		        origin, title, title_source, outcome, error, created_at, updated_at, archived_at,
		        branch_source_thread_id, branch_source_message_id, branch_through_message_id
		 FROM projection_agent_threads
		 WHERE agent_id = ? AND (legacy_task_id = ? OR (legacy_task_id IS NULL AND thread_id = ?))
		 LIMIT 1`, agentID, taskID, taskID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	return rows[0], true, nil
}

// hasCompleteBranchLink reports whether a registry row carries all
// three branch columns (Bun decodeThread rejects partial links;
// reads treat them as no branch).
func hasCompleteBranchLink(row map[string]any) bool {
	return rowString(row, "branch_source_thread_id") != "" &&
		rowString(row, "branch_source_message_id") != "" &&
		rowString(row, "branch_through_message_id") != ""
}

// threadLaneActive reports whether the queue mirror holds a
// queued/starting/running delivery on the thread (Bun
// MailboxStore.laneActive). A database without the mirror reads as
// no active lane.
func (s *SQLStore) threadLaneActive(ctx context.Context, threadID string) (bool, error) {
	if !s.tableExists(ctx, "projection_queue_deliveries") {
		return false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT 1 AS found FROM projection_queue_deliveries
		 WHERE thread_id = ? AND status IN ('queued', 'starting', 'running') LIMIT 1`,
		threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return false, nil
		}
		return false, err
	}
	return len(rows) > 0, nil
}

// openThreadCount counts an agent's live (unarchived) tasks.
func (s *SQLStore) openThreadCount(ctx context.Context, agentID string) (int, error) {
	rows, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS n FROM projection_agent_threads
		 WHERE agent_id = ? AND archived_at IS NULL`, agentID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rowInt(rows[0], "n")), nil
}

// threadTitles lists every registry title of an agent (Bun
// AgentThreadStore.titles, for the branch numbering).
func (s *SQLStore) threadTitles(ctx context.Context, agentID string) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT title FROM projection_agent_threads WHERE agent_id = ?`, agentID)
	if err != nil {
		return nil, err
	}
	titles := make([]string, 0, len(rows))
	for _, row := range rows {
		titles = append(titles, rowString(row, "title"))
	}
	return titles, nil
}

// branchSourceFile pairs a source message row with its item_type
// (parseMessageRow does not carry it).
type branchSourceFile struct {
	row      MessageRow
	itemType string
}

// branchCopyRow is one copied message ready to insert.
type branchCopyRow struct {
	row         MessageRow
	itemType    string
	messageJSON string
}

// branchSourceRows returns the source messages through the chosen
// message's turn group, oldest first (Bun branchSource): the
// chosen message must be a finished assistant message with a
// group_start, and every message whose (group_start, group_first,
// group_id) tuple sorts at or before the chosen one's copies.
func (s *SQLStore) branchSourceRows(ctx context.Context, threadID, messageID string) ([]branchSourceFile, error) {
	chosen, err := s.db.Query(ctx,
		`SELECT group_start, group_first, group_id FROM projection_thread_messages
		 WHERE thread_id = ? AND message_id = ? AND author = 'assistant'
		   AND status <> 'streaming' AND group_start IS NOT NULL LIMIT 1`,
		threadID, messageID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, ErrBranchMessageNotFound
		}
		return nil, err
	}
	if len(chosen) == 0 {
		return nil, ErrBranchMessageNotFound
	}
	var groupFirst any
	if ptr := rowIntPtr(chosen[0], "group_first"); ptr != nil {
		groupFirst = *ptr
	}
	rows, err := s.db.Query(ctx,
		`SELECT message_id, turn_id, author, status, item_type, created_at, ordinal,
		        group_start, group_first, group_id, turn_rank, message_json
		 FROM projection_thread_messages
		 WHERE thread_id = ? AND (group_start, group_first, group_id) <= (?, ?, ?)
		 ORDER BY ordinal ASC, message_id ASC`,
		threadID, rowString(chosen[0], "group_start"), groupFirst, rowString(chosen[0], "group_id"))
	if err != nil {
		if isNoSuchTable(err) {
			return nil, ErrBranchMessageNotFound
		}
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrBranchMessageNotFound
	}
	out := make([]branchSourceFile, 0, len(rows))
	for _, row := range rows {
		out = append(out, branchSourceFile{row: parseMessageRow(row), itemType: rowString(row, "item_type")})
	}
	return out, nil
}

// insertBranchThread writes the new thread, its copied messages
// and its registry row in one transaction, mirroring
// AgentThreadStore.branch (without the event-log dispatch this
// host does not keep: last_event_sequence starts at the copied
// message count so snapshot revisions stay ahead of later
// inserts, like every other Go thread write).
func (s *SQLStore) insertBranchThread(ctx context.Context, agentID, threadID, title, now string, sequence int64, copied []branchCopyRow, sourceThreadID, sourceMessageID, throughID string) error {
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, ?)`,
		threadID, agentID, title, now, now, sequence); err != nil {
		return err
	}
	for _, entry := range copied {
		row := entry.row
		var turnID, itemType any
		if row.TurnID != "" {
			turnID = row.TurnID
		}
		if entry.itemType != "" {
			itemType = entry.itemType
		}
		var groupStart, groupID any
		if row.GroupStart != nil {
			groupStart = *row.GroupStart
		}
		if row.GroupID != nil {
			groupID = *row.GroupID
		}
		var groupFirst, turnRank any
		if row.GroupFirst != nil {
			groupFirst = *row.GroupFirst
		}
		if row.TurnRank != nil {
			turnRank = *row.TurnRank
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO projection_thread_messages
			   (thread_id, message_id, turn_id, author, status, item_type, created_at,
			    ordinal, message_json, group_start, group_first, group_id, turn_rank, last_event_sequence)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			threadID, row.MessageID, turnID, row.Author, row.Status, itemType, row.CreatedAt,
			row.Ordinal, entry.messageJSON, groupStart, groupFirst, groupID, turnRank, sequence); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_agent_threads
		   (thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error,
		    created_at, updated_at, archived_at, last_event_sequence,
		    branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		 VALUES (?, ?, NULL, 'user', ?, 'auto', NULL, NULL, ?, ?, NULL, ?, ?, ?, ?, NULL)`,
		threadID, agentID, title, now, now, sequence, sourceThreadID, sourceMessageID, throughID); err != nil {
		return err
	}
	return tx.Commit()
}

// NameThreadAutomatically applies the auto-naming pipeline's title
// (Bun AgentThreadStore.nameAutomatically): only a title_source
// 'auto' row is renamed, and the rename marks it 'agent' so a
// later pipeline pass cannot overwrite it. A missing registry
// reads as a no-op. No route serves this today (see the file
// header); the naming pipeline in the turn driver is its caller.
func (s *SQLStore) NameThreadAutomatically(ctx context.Context, threadID, title string) error {
	if !s.tableExists(ctx, "projection_agent_threads") {
		return nil
	}
	now := nowRFC3339Millis()
	res, err := s.db.Exec(ctx,
		`UPDATE projection_agent_threads
		 SET title = ?, title_source = 'agent', updated_at = ?
		 WHERE thread_id = ? AND title_source = 'auto'`,
		title, now, threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return nil
	}
	// Keep the thread row's title in step, like RenameThread.
	_, _ = s.db.Exec(ctx,
		"UPDATE projection_threads SET title = ?, updated_at = ? WHERE thread_id = ?",
		title, now, threadID)
	return nil
}

// --- branch title helpers ---------------------------------------------------

// stripBranchNumberSuffix removes a trailing " #<digits>" from a
// branch title (Bun #branchSource: title.replace(/ #\d+$/, "")).
func stripBranchNumberSuffix(title string) string {
	hash := strings.LastIndex(title, " #")
	if hash < 0 {
		return title
	}
	digits := title[hash+2:]
	if digits == "" {
		return title
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return title
		}
	}
	return title[:hash]
}

// branchTitleFor numbers a branch of sourceTitle past every
// existing agent title (Bun branchTitle): the root is cut to
// 113 UTF-16 units plus an ellipsis when it exceeds the
// 120 - 6 room, the next number is one past the highest
// " #<1-4 digits>" suffix already in use under that root.
func branchTitleFor(sourceTitle string, titles []string) string {
	const room = 120 - 6
	root := sourceTitle
	if utf16Len(root) > room {
		root = truncateUTF16(root, room-1) + "…"
	}
	prefix := root + " #"
	last := 1
	for _, title := range titles {
		if !strings.HasPrefix(title, prefix) {
			continue
		}
		number := title[len(prefix):]
		if len(number) < 1 || len(number) > 4 {
			continue
		}
		value := 0
		digits := true
		for _, r := range number {
			if r < '0' || r > '9' {
				digits = false
				break
			}
			value = value*10 + int(r-'0')
		}
		if digits && value > last {
			last = value
		}
	}
	return fmt.Sprintf("%s%d", prefix, last+1)
}

// branchTitleFromMessages derives a current-thread branch title
// from the copied history (Bun: the last user text's task title,
// else the localized "Branched chat"): the first non-empty
// trimmed line of that text, fitted to 120 UTF-16 units. The Bun
// taskTitle also expands attachment references in the text; the
// Go copy keeps the raw line (documented divergence, titles only).
func branchTitleFromMessages(sourceRows []branchSourceFile) string {
	for i := len(sourceRows) - 1; i >= 0; i-- {
		if sourceRows[i].row.Author != "user" {
			continue
		}
		var parsed struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(sourceRows[i].row.MessageJSON), &parsed)
		for _, line := range strings.Split(parsed.Text, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				return truncateUTF16(trimmed, 120)
			}
		}
		break
	}
	return "Branched chat"
}

// copyBranchMessageJSON renders one copied message JSON (Bun
// copyBranchMessages): fresh id, delivery dropping, reply
// references remapped inside the copy (dropped when their target
// is outside it), and attachment/voice-recording ids remapped
// through the shared attachment map so one source attachment
// keeps one fresh id across the whole branch.
func copyBranchMessageJSON(raw, newID string, idMap, attachmentIDs map[string]string) (string, error) {
	var message map[string]json.RawMessage
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &message); err != nil {
			return "", err
		}
	}
	if message == nil {
		message = map[string]json.RawMessage{}
	}
	delete(message, "delivery")
	delete(message, "reaction")
	delete(message, "reactions")
	encodedID, err := json.Marshal(newID)
	if err != nil {
		return "", err
	}
	message["id"] = encodedID
	if encoded, ok := message["replyToMessageId"]; ok {
		var replyTo string
		if err := json.Unmarshal(encoded, &replyTo); err == nil {
			if mapped, found := idMap[replyTo]; found {
				mappedJSON, err := json.Marshal(mapped)
				if err != nil {
					return "", err
				}
				message["replyToMessageId"] = mappedJSON
			} else {
				delete(message, "replyToMessageId")
			}
		}
	}
	remap := func(encoded json.RawMessage) (json.RawMessage, error) {
		var attachment map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &attachment); err != nil {
			return encoded, nil
		}
		var oldID string
		if err := json.Unmarshal(attachment["id"], &oldID); err != nil || oldID == "" {
			return encoded, nil
		}
		fresh, seen := attachmentIDs[oldID]
		if !seen {
			fresh = newUUID()
			attachmentIDs[oldID] = fresh
		}
		encodedFresh, err := json.Marshal(fresh)
		if err != nil {
			return nil, err
		}
		attachment["id"] = encodedFresh
		return json.Marshal(attachment)
	}
	if encoded, ok := message["attachments"]; ok {
		var attachments []json.RawMessage
		if err := json.Unmarshal(encoded, &attachments); err == nil {
			for i, attachment := range attachments {
				remapped, err := remap(attachment)
				if err != nil {
					return "", err
				}
				attachments[i] = remapped
			}
			encodedAttachments, err := json.Marshal(attachments)
			if err != nil {
				return "", err
			}
			message["attachments"] = encodedAttachments
		}
	}
	if encoded, ok := message["voiceRecording"]; ok {
		remapped, err := remap(encoded)
		if err != nil {
			return "", err
		}
		message["voiceRecording"] = remapped
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
