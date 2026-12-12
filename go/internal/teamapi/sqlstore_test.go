package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// SQLStore integration tests: the adapter runs against a real SQLite
// database carrying the Bun projections, mirroring the Rust host's
// fixture-DB tests. This is the proof the SQL the handlers depend on is
// valid and behaves as the contract in store.go specifies.

const sqlStoreSchema = `
CREATE TABLE projection_agents (
	agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
	updated_at TEXT, agent_json TEXT, sort_order INTEGER
);
CREATE TABLE projection_agent_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, legacy_task_id TEXT,
	origin TEXT, title TEXT, title_source TEXT, outcome TEXT, error TEXT,
	created_at TEXT, updated_at TEXT, archived_at TEXT,
	last_event_sequence INTEGER, branch_source_thread_id TEXT,
	branch_source_message_id TEXT, branch_through_message_id TEXT,
	routine_id TEXT
);
CREATE TABLE projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
	message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT,
	status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT,
	group_first INTEGER, group_id TEXT, turn_rank INTEGER,
	message_json TEXT, item_type TEXT, last_event_sequence INTEGER NOT NULL,
	PRIMARY KEY (thread_id, message_id)
);
CREATE TABLE projection_thread_reads (
	thread_id TEXT, member_id TEXT, through_message_id TEXT,
	updated_at TEXT, PRIMARY KEY (thread_id, member_id)
);
CREATE TABLE projection_pinned_thread_messages (
	thread_id TEXT, message_id TEXT, pinned_at TEXT,
	pinned_by_kind TEXT, pinned_by_id TEXT, pinned_by_name TEXT,
	PRIMARY KEY (thread_id, message_id)
);
`

func sqlStoreFixture(t *testing.T) (*SQLStore, *store.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	for _, stmt := range strings.Split(sqlStoreSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("fixture exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th1', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin","threadId":"th1"}', 1)`)
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at)
		VALUES ('th1', 'a1', NULL, 'user', 'First chat', 'auto', NULL, NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL)`)
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('th1', 'a1', 'First chat', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 3)`)
	insertMessage := func(id, author, text, createdAt string, ordinal int64) {
		t.Helper()
		msg, _ := json.Marshal(map[string]any{"text": text})
		exec(`INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type, last_event_sequence)
			VALUES (?, 'th1', NULL, ?, 'completed', ?, ?, ?, NULL, 0)`,
			id, author, createdAt, ordinal, string(msg))
	}
	insertMessage("m1", "user", "hello", "2026-12-08T00:00:00Z", 1)
	insertMessage("m2", "assistant", "hi there", "2026-12-08T00:01:00Z", 2)
	insertMessage("m3", "assistant", "budget report", "2026-12-08T00:02:00Z", 3)
	return NewSQLStore(db), db
}

func TestSQLStoreAgentsAndTasks(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	agents, err := sqlStore.ListAgents(ctx)
	if err != nil || len(agents) != 1 || !strings.Contains(string(agents[0]), "Rodin") {
		t.Fatalf("ListAgents: %v %v, want one Rodin bot", agents, err)
	}
	bot, found, err := sqlStore.Agent(ctx, "a1")
	if err != nil || !found || !strings.Contains(string(bot), "Rodin") {
		t.Fatalf("Agent a1: %v found=%v err=%v", bot, found, err)
	}
	if _, found, _ := sqlStore.Agent(ctx, "nope"); found {
		t.Fatal("Agent nope: want not found")
	}

	tasks, err := sqlStore.ListTasks(ctx, "a1")
	if err != nil || len(tasks) != 1 || tasks[0].ID != "th1" || tasks[0].Title != "First chat" {
		t.Fatalf("ListTasks: %+v err=%v, want one task th1", tasks, err)
	}
	if _, err := sqlStore.ListTasks(ctx, "nope"); err != ErrAgentNotFound {
		t.Fatalf("ListTasks unknown agent: err %v, want ErrAgentNotFound", err)
	}
	task, err := sqlStore.TaskRow(ctx, "a1", "th1")
	if err != nil || task.ThreadID != "th1" || task.State != "idle" {
		t.Fatalf("TaskRow: %+v err=%v, want idle th1", task, err)
	}
	if _, err := sqlStore.TaskRow(ctx, "a1", "nope"); err != ErrTaskNotFound {
		t.Fatalf("TaskRow unknown: err %v, want ErrTaskNotFound", err)
	}
}

func TestSQLStoreReadCloseReopen(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")

	read := router.Dispatch(ctx, "POST", "/v1/agent-tasks/read", json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
	if read.Status != 200 {
		t.Fatalf("read: status %d body %v, want 200", read.Status, read.Body)
	}
	var conversation struct {
		BotID    string `json:"botId"`
		Messages []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"messages"`
		Revision int `json:"revision"`
	}
	raw, _ := json.Marshal(read.Body)
	if err := json.Unmarshal(raw, &conversation); err != nil {
		t.Fatalf("decode read: %v", err)
	}
	if conversation.BotID != "a1" || len(conversation.Messages) != 3 || conversation.Revision != 3 {
		t.Fatalf("read: %+v, want 3 messages, revision 3", conversation)
	}

	closed := router.Dispatch(ctx, "POST", "/v1/agent-tasks/close", json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
	if closed.Status != 200 {
		t.Fatalf("close: status %d body %v, want 200", closed.Status, closed.Body)
	}
	rows, _ := db.Query(ctx, "SELECT archived_at, outcome FROM projection_agent_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "archived_at") == "" || rowString(rows[0], "outcome") != "completed" {
		t.Fatalf("close: row %v, want archived_at set and outcome completed", rows)
	}
	tasks, _ := sqlStore.ListTasks(ctx, "a1")
	if len(tasks) != 0 {
		t.Fatalf("list after close: %+v, want empty", tasks)
	}

	reopened := router.Dispatch(ctx, "POST", "/v1/agent-tasks/reopen", json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
	if reopened.Status != 200 {
		t.Fatalf("reopen: status %d body %v, want 200", reopened.Status, reopened.Body)
	}
	rows, _ = db.Query(ctx, "SELECT archived_at, outcome FROM projection_agent_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "archived_at") != "" || rowString(rows[0], "outcome") != "" {
		t.Fatalf("reopen: row %v, want archived_at/outcome cleared", rows)
	}
}

func TestSQLStoreRenameDelete(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")

	renamed := router.Dispatch(ctx, "POST", "/v1/agent-threads/rename", json.RawMessage(`{"agentId":"a1","taskId":"th1","title":"Renamed"}`))
	if renamed.Status != 200 {
		t.Fatalf("rename: status %d body %v, want 200", renamed.Status, renamed.Body)
	}
	rows, _ := db.Query(ctx, "SELECT title FROM projection_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "title") != "Renamed" {
		t.Fatalf("rename: thread row %v, want Renamed", rows)
	}
	rows, _ = db.Query(ctx, "SELECT title, title_source FROM projection_agent_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "title") != "Renamed" || rowString(rows[0], "title_source") != "user" {
		t.Fatalf("rename: registry row %v, want Renamed/user", rows)
	}

	// A second thread, so deleting the current one repoints the agent.
	_, err := db.Exec(ctx, `INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('th2', 'a1', 'Second', NULL, '2026-12-08T00:03:00Z', '2026-12-08T00:03:00Z', 0)`)
	if err != nil {
		t.Fatalf("add th2: %v", err)
	}
	deleted := router.Dispatch(ctx, "POST", "/v1/agent-threads/delete", json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
	if deleted.Status != 200 {
		t.Fatalf("delete: status %d body %v, want 200", deleted.Status, deleted.Body)
	}
	rows, _ = db.Query(ctx, "SELECT thread_id FROM projection_threads WHERE thread_id = 'th1'")
	if len(rows) != 0 {
		t.Fatal("delete: th1 row still exists")
	}
	rows, _ = db.Query(ctx, "SELECT message_id FROM projection_thread_messages WHERE thread_id = 'th1'")
	if len(rows) != 0 {
		t.Fatal("delete: th1 messages still exist")
	}
	rows, _ = db.Query(ctx, "SELECT thread_id FROM projection_agents WHERE agent_id = 'a1'")
	if len(rows) != 1 || rowString(rows[0], "thread_id") != "th2" {
		t.Fatalf("delete: agent thread %v, want th2", rows)
	}

	// Deleting the last live thread rotates a fresh one.
	deleted = router.Dispatch(ctx, "POST", "/v1/agent-threads/delete", json.RawMessage(`{"agentId":"a1","taskId":"th2"}`))
	if deleted.Status != 200 {
		t.Fatalf("delete last: status %d body %v, want 200", deleted.Status, deleted.Body)
	}
	rows, _ = db.Query(ctx, "SELECT thread_id FROM projection_agents WHERE agent_id = 'a1'")
	if len(rows) != 1 || rowString(rows[0], "thread_id") == "th2" || rowString(rows[0], "thread_id") == "" {
		t.Fatalf("delete last: agent thread %v, want a fresh thread", rows)
	}
}

func TestSQLStoreReadsAndPages(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")

	listed := router.Dispatch(ctx, "POST", "/v1/agent-threads/reads", json.RawMessage(`{"agentId":"a1"}`))
	if listed.Status != 200 {
		t.Fatalf("reads: status %d body %v, want 200", listed.Status, listed.Body)
	}
	var list struct {
		Reads []ReadState `json:"reads"`
	}
	raw, _ := json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode reads: %v", err)
	}
	if len(list.Reads) != 1 || list.Reads[0].UnreadCount != 2 {
		t.Fatalf("reads: %+v, want one state with 2 unread", list.Reads)
	}

	marked := router.Dispatch(ctx, "POST", "/v1/agent-threads/read", json.RawMessage(`{"agentId":"a1","taskId":"th1","throughMessageId":"m2"}`))
	if marked.Status != 200 {
		t.Fatalf("mark: status %d body %v, want 200", marked.Status, marked.Body)
	}
	var state ReadState
	raw, _ = json.Marshal(marked.Body)
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode mark: %v", err)
	}
	if state.UnreadCount != 1 || state.ThroughMessageID == nil || *state.ThroughMessageID != "m2" {
		t.Fatalf("mark m2: %+v, want unread 1 through m2", state)
	}
	// Rewinding is refused.
	rewound := router.Dispatch(ctx, "POST", "/v1/agent-threads/read", json.RawMessage(`{"agentId":"a1","taskId":"th1","throughMessageId":"m1"}`))
	raw, _ = json.Marshal(rewound.Body)
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode rewind: %v", err)
	}
	if state.UnreadCount != 1 || *state.ThroughMessageID != "m2" {
		t.Fatalf("mark older: %+v, want cursor still at m2", state)
	}

	page := router.Dispatch(ctx, "POST", "/v1/agent-threads/read-older", json.RawMessage(`{"agentId":"a1","taskId":"th1","beforeMessageId":"m3","limit":1}`))
	if page.Status != 200 {
		t.Fatalf("read-older: status %d body %v, want 200", page.Status, page.Body)
	}
	var decoded struct {
		Conversation struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		} `json:"conversation"`
		HasOlder bool `json:"hasOlder"`
	}
	raw, _ = json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 1 || decoded.Conversation.Messages[0].ID != "m2" || !decoded.HasOlder {
		t.Fatalf("read-older: %+v, want m2 and hasOlder true", decoded)
	}
}

func TestSQLStoreSearchAndPins(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")

	found := router.Dispatch(ctx, "POST", "/v1/messages/search-threads", json.RawMessage(`{"query":"budget"}`))
	if found.Status != 200 {
		t.Fatalf("search: status %d body %v, want 200", found.Status, found.Body)
	}
	var search struct {
		Results []struct {
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		} `json:"results"`
		Total int `json:"total"`
	}
	raw, _ := json.Marshal(found.Body)
	if err := json.Unmarshal(raw, &search); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if search.Total != 1 || len(search.Results) != 1 || search.Results[0].Message.ID != "m3" {
		t.Fatalf("search: %+v, want one hit on m3", search)
	}

	pinned := router.Dispatch(ctx, "POST", "/v1/message-pins/set", json.RawMessage(`{"agentId":"a1","taskId":null,"messageId":"m2","pinned":true}`))
	if pinned.Status != 200 {
		t.Fatalf("pin set: status %d body %v, want 200", pinned.Status, pinned.Body)
	}
	listed := router.Dispatch(ctx, "POST", "/v1/message-pins/list", json.RawMessage(`{"agentId":"a1"}`))
	var snapshot struct {
		Pins []Pin `json:"pins"`
	}
	raw, _ = json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode pins: %v", err)
	}
	if len(snapshot.Pins) != 1 || snapshot.Pins[0].MessageID != "m2" || snapshot.Pins[0].Text != "hi there" {
		t.Fatalf("pins: %+v, want one pin on m2", snapshot.Pins)
	}

	read := router.Dispatch(ctx, "POST", "/v1/message-pins/read-thread", json.RawMessage(`{"agentId":"a1","taskId":"th1","messageId":"m2","limit":10}`))
	if read.Status != 200 {
		t.Fatalf("pin read-thread: status %d body %v, want 200", read.Status, read.Body)
	}
	var threadPage struct {
		Conversation struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		} `json:"conversation"`
		HasOlder bool `json:"hasOlder"`
		HasNewer bool `json:"hasNewer"`
	}
	raw, _ = json.Marshal(read.Body)
	if err := json.Unmarshal(raw, &threadPage); err != nil {
		t.Fatalf("decode read-thread: %v", err)
	}
	if len(threadPage.Conversation.Messages) != 2 || threadPage.HasOlder || !threadPage.HasNewer {
		t.Fatalf("read-thread: %+v, want m1,m2, hasOlder false, hasNewer true", threadPage)
	}
}

func TestSQLStoreTurnWrites(t *testing.T) {
	s, _ := sqlStoreFixture(t)
	ctx := context.Background()

	// CreateTask: thread + registry row, agent repointed at it.
	taskID, threadID, err := s.CreateTask(ctx, "a1", "New task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if taskID == "" || !strings.HasPrefix(threadID, "openbot-thread-") {
		t.Fatalf("CreateTask = (%q, %q), want ids", taskID, threadID)
	}
	if got, err := s.RequireAgent(ctx, "a1"); err != nil || got != threadID {
		t.Fatalf("agent thread = %q (%v), want %q", got, err, threadID)
	}
	// FirstTaskThread returns the newest live task.
	if got, err := s.FirstTaskThread(ctx, "a1"); err != nil || got != threadID {
		t.Fatalf("FirstTaskThread = %q (%v), want %q", got, err, threadID)
	}
	// Legacy agent with no registry row: falls back to the agent's
	// own thread_id (device: 5 of 8 Bun-created agents have no
	// registry row and their sends 404ed agent_not_found).
	if _, err := s.db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('legacy1', 'th-legacy', 'opencode-go/muse-ember-1.1-free', '2026-12-08T00:00:00Z', '{"id":"legacy1"}', 9)`); err != nil {
		t.Fatalf("insert legacy agent: %v", err)
	}
	if got, err := s.FirstTaskThread(ctx, "legacy1"); err != nil || got != "th-legacy" {
		t.Fatalf("FirstTaskThread legacy = %q (%v), want th-legacy", got, err)
	}
	// The task reads back as idle with the given title.
	task, err := s.TaskRow(ctx, "a1", taskID)
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.Title != "New task" || task.State != "idle" {
		t.Fatalf("task = %+v, want idle New task", task)
	}

	// SetActiveTurn flips the task state to running and back.
	turnID := "turn-1"
	if err := s.SetActiveTurn(ctx, threadID, &turnID); err != nil {
		t.Fatalf("SetActiveTurn: %v", err)
	}
	task, err = s.TaskRow(ctx, "a1", taskID)
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.State != "running" || task.ActiveTurnID == nil || *task.ActiveTurnID != turnID {
		t.Fatalf("task = %+v, want running with active turn %q", task, turnID)
	}
	if err := s.SetActiveTurn(ctx, threadID, nil); err != nil {
		t.Fatalf("SetActiveTurn clear: %v", err)
	}
	if _, active, err := s.ThreadMeta(ctx, "a1", threadID); err != nil || active != nil {
		t.Fatalf("ThreadMeta active = %v (%v), want nil", active, err)
	}

	// InsertMessage appends user + assistant rows with ordinals and
	// bumps the thread revision.
	if err := s.InsertMessage(ctx, threadID, turnID, turnID, "user", "completed", "", "hello"); err != nil {
		t.Fatalf("InsertMessage user: %v", err)
	}
	if err := s.InsertMessage(ctx, threadID, turnID+":assistant", turnID, "assistant", "completed", "final_answer", "hi"); err != nil {
		t.Fatalf("InsertMessage assistant: %v", err)
	}
	rows, err := s.ListMessages(ctx, threadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("messages = %d, want 2", len(rows))
	}
	rev, _, err := s.ThreadMeta(ctx, "a1", threadID)
	if err != nil {
		t.Fatalf("ThreadMeta: %v", err)
	}
	if rev != 2 {
		t.Fatalf("revision = %d, want 2 (one bump per message)", rev)
	}

	// RepointAgentThread moves the agent back to the first thread.
	if err := s.RepointAgentThread(ctx, "a1", "th1"); err != nil {
		t.Fatalf("RepointAgentThread: %v", err)
	}
	if got, err := s.RequireAgent(ctx, "a1"); err != nil || got != "th1" {
		t.Fatalf("agent thread = %q (%v), want th1", got, err)
	}
}

// TestSQLStoreUTF16WireLimits pins the UTF-16 (JS .length) cuts on the
// task error (2000), pin text (1000) and pin thread title (120): astral
// runes count twice, so a rune-count cap would emit over-limit wire
// strings (100 emoji = 100 runes but 200 units).
func TestSQLStoreUTF16WireLimits(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	emoji := "\U0001F600"

	if _, err := db.Exec(ctx, `UPDATE projection_agent_threads SET error = ? WHERE thread_id = 'th1'`,
		strings.Repeat(emoji, 1100)); err != nil {
		t.Fatalf("set task error: %v", err)
	}
	task, err := sqlStore.TaskRow(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("TaskRow: %v", err)
	}
	if task.Error == nil || *task.Error != strings.Repeat(emoji, 1000) {
		got := "<nil>"
		if task.Error != nil {
			got = fmt.Sprintf("%d UTF-16 units", utf16Len(*task.Error))
		}
		t.Fatalf("task error = %s, want 1000 emoji (2000 UTF-16 units)", got)
	}

	if _, err := db.Exec(ctx, `UPDATE projection_threads SET title = ? WHERE thread_id = 'th1'`,
		strings.Repeat(emoji, 100)); err != nil {
		t.Fatalf("set thread title: %v", err)
	}
	msg, err := json.Marshal(map[string]any{"text": strings.Repeat(emoji, 600)})
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	if _, err := db.Exec(ctx, `UPDATE projection_thread_messages SET message_json = ? WHERE message_id = 'm2'`, string(msg)); err != nil {
		t.Fatalf("set message text: %v", err)
	}
	if err := sqlStore.SetPin(ctx, "a1", "th1", "m2", true); err != nil {
		t.Fatalf("SetPin: %v", err)
	}
	pins, err := sqlStore.ListPins(ctx, "a1")
	if err != nil || len(pins) != 1 {
		t.Fatalf("ListPins: %+v err=%v, want one pin", pins, err)
	}
	if pins[0].Text != strings.Repeat(emoji, 500) {
		t.Fatalf("pin text = %d UTF-16 units, want 500 emoji (1000 units)", utf16Len(pins[0].Text))
	}
	if pins[0].ThreadTitle == nil || *pins[0].ThreadTitle != strings.Repeat(emoji, 60) {
		got := "<nil>"
		if pins[0].ThreadTitle != nil {
			got = fmt.Sprintf("%d UTF-16 units", utf16Len(*pins[0].ThreadTitle))
		}
		t.Fatalf("pin thread title = %s, want 60 emoji (120 units)", got)
	}
}

func TestUpdateAgentPreview(t *testing.T) {
	s, db := sqlStoreFixture(t)
	ctx := context.Background()
	seed := `{"id":"a1","name":"Rodin","threadId":"th1","preview":"old","avatarSeed":"seed"}`
	if _, err := db.Exec(ctx, "UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'", seed); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 179) + "\U0001F600"
	raw, err := s.UpdateAgentPreview(ctx, "a1", long)
	if err != nil {
		t.Fatalf("UpdateAgentPreview: %v", err)
	}
	var agent map[string]any
	if err := json.Unmarshal(raw, &agent); err != nil {
		t.Fatal(err)
	}
	preview, _ := agent["preview"].(string)
	if got := utf16Len(preview); got != 179 {
		t.Fatalf("preview units = %d, want 179 (a 181-unit input loses the lone surrogate)", got)
	}
	if agent["name"] != "Rodin" || agent["avatarSeed"] != "seed" || agent["threadId"] != "th1" {
		t.Fatalf("other fields changed: %v", agent)
	}
	if updated, _ := agent["updatedAt"].(string); updated == "" {
		t.Fatal("updatedAt not bumped")
	}
	stored, found, err := s.Agent(ctx, "a1")
	if err != nil || !found || !strings.Contains(string(stored), `"preview":"`+strings.Repeat("x", 179)+`"`) {
		t.Fatalf("stored preview = %s (found=%v err=%v)", stored, found, err)
	}
	if _, err := s.UpdateAgentPreview(ctx, "unknown", "x"); err != ErrAgentNotFound {
		t.Fatalf("unknown agent error = %v, want ErrAgentNotFound", err)
	}
}

func TestReadStateIgnoresMarkersAndQuietAnswers(t *testing.T) {
	s, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := s.MarkRead(ctx, "th1", "th1", "m3"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	insert := func(id, author, itemType, text, createdAt string, ordinal int64) {
		t.Helper()
		msg, _ := json.Marshal(map[string]any{"text": text})
		item := "NULL"
		args := []any{id, author, createdAt, ordinal, string(msg)}
		if itemType != "" {
			item = "?"
			args = append(args, itemType)
		}
		query := `INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type, last_event_sequence)
			VALUES (?, 'th1', NULL, ?, 'completed', ?, ?, ?, ` + item + `, 0)`
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	insert("r-prompt", "user", "routine", "routine instruction", "2026-12-08T00:03:00Z", 4)
	insert("r-answer", "assistant", "routine_quiet_answer", "quiet answer", "2026-12-08T00:04:00Z", 5)
	insert("r-event", "system", "routine-run-event:succeeded:routine-1:run-1", "Routine", "2026-12-08T00:05:00Z", 6)
	insert("r-plan", "assistant", "plan", "plan", "2026-12-08T00:06:00Z", 7)
	insert("r-commentary", "assistant", "commentary", "thinking", "2026-12-08T00:07:00Z", 8)
	state, err := s.ReadState(ctx, "th1", "th1")
	if err != nil {
		t.Fatal(err)
	}
	if state.UnreadCount != 0 {
		t.Fatalf("unread = %d, want 0 (markers and quiet answers never count)", state.UnreadCount)
	}
	insert("r-final", "assistant", "", "the real answer", "2026-12-08T00:08:00Z", 9)
	state, err = s.ReadState(ctx, "th1", "th1")
	if err != nil {
		t.Fatal(err)
	}
	if state.UnreadCount != 1 {
		t.Fatalf("unread = %d, want 1 after a real answer", state.UnreadCount)
	}
}
