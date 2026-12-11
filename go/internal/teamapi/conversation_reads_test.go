package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// TestConversationReadsRoute pins GET /v1/agents/conversation-reads
// (Bun route-agents.ts visibleConversationReads): the exact static
// route must win over GET /v1/agents/{id} — reading
// "conversation-reads" as an agent id answered 404 agent_not_found
// on device, which failed the app's load "reads" stage and looped
// the connection into recovery. The body is a map agentId ->
// {unreadCount, firstUnreadMessageId, throughMessageId} for visible
// agents with a current thread; hidden agents drop, threadless
// agents are absent, and the wire projection carries no taskId or
// sync-only agentId (both contract codecs project to those 3 keys).
func TestConversationReadsRoute(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	store.addThread("a1", "t1", "Thread")
	syncAddTextMessage(store, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(store, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")
	// a2 has no current thread: absent from the map.
	store.addAgent("a2", `{"id":"a2"}`)
	// a3 is hidden: dropped like visibleConversationReads does.
	store.addAgent("a3", `{"id":"a3"}`)
	store.addThread("a3", "t3", "Hidden thread")
	syncAddTextMessage(store, "t3", "m3", "2026-01-01T00:02:00Z", 1, "secret")

	router := NewRouter(store, "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a3": {AgentID: "a3", HiddenAt: "2026-12-09T00:00:00Z"},
	}})

	res := dispatch(t, router, "GET", "/v1/agents/conversation-reads", "")
	if res.Status != 200 {
		t.Fatalf("conversation-reads: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var reads map[string]map[string]any
	if err := json.Unmarshal(raw, &reads); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	if len(reads) != 1 {
		t.Fatalf("reads = %s, want only a1", raw)
	}
	entry, ok := reads["a1"]
	if !ok {
		t.Fatalf("reads = %s, want key a1", raw)
	}
	if entry["unreadCount"] != float64(2) || entry["firstUnreadMessageId"] != "m1" || entry["throughMessageId"] != nil {
		t.Fatalf("a1 entry = %v, want unreadCount 2 firstUnread m1 through null", entry)
	}
	for _, extra := range []string{"taskId", "agentId"} {
		if _, present := entry[extra]; present {
			t.Fatalf("a1 entry carries %q (%s); HTTP projection is the 3 contract keys", extra, raw)
		}
	}

	// The parameterized route still serves real agent ids.
	res = dispatch(t, router, "GET", "/v1/agents/a1", "")
	if res.Status != 200 {
		t.Fatalf("readAgent a1: status %d body %v, want 200", res.Status, res.Body)
	}
}

// TestMarkConversationReadRoute pins POST /v1/agents/{id}/conversation/read
// (Bun route-agent-conversation.ts): moves the current-thread cursor
// and answers the 3-key state. The phone fires it on every
// conversation open; a missing route answered 404 route_not_found.
func TestMarkConversationReadRoute(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	store.addThread("a1", "t1", "Thread")
	syncAddTextMessage(store, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(store, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")
	router := NewRouter(store, "test")

	res := dispatch(t, router, "POST", "/v1/agents/a1/conversation/read", `{"throughMessageId":"m1"}`)
	if res.Status != 200 {
		t.Fatalf("mark read: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode state %s: %v", raw, err)
	}
	if state["unreadCount"] != float64(1) || state["throughMessageId"] != "m1" || state["firstUnreadMessageId"] != "m2" {
		t.Fatalf("state = %s, want unread 1 through m1 firstUnread m2", raw)
	}
	if _, present := state["taskId"]; present {
		t.Fatalf("state carries taskId (%s); HTTP projection is the 3 contract keys", raw)
	}

	// Null boundary: honest no-op state, still 200.
	res = dispatch(t, router, "POST", "/v1/agents/a1/conversation/read", `{"throughMessageId":null}`)
	if res.Status != 200 {
		t.Fatalf("mark read null: status %d body %v, want 200", res.Status, res.Body)
	}

	// Unknown agent: 404 agent_not_found.
	res = dispatch(t, router, "POST", "/v1/agents/ghost/conversation/read", `{"throughMessageId":"m1"}`)
	if res.Status != 404 {
		t.Fatalf("mark read ghost: status %d body %v, want 404", res.Status, res.Body)
	}
}

// TestMarkConversationReadWithoutRegistryTask pins the device
// unread-dot bug (2026-12-11): agent main threads have NO
// projection_agent_threads row (only topics register), and the
// task lookup gate silently skipped marking — the cursor froze at
// its Bun-era value and every bot kept an unread dot forever.
// Marking must key on the current thread like Bun's markRead, and
// conversation-reads must include the agent.
func TestMarkConversationReadWithoutRegistryTask(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	store.addThread("a1", "t1", "Thread")
	syncAddTextMessage(store, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(store, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")
	store.tasks["a1"] = nil // device shape: current thread unregistered
	router := NewRouter(store, "test")

	res := dispatch(t, router, "POST", "/v1/agents/a1/conversation/read", `{"throughMessageId":"m2"}`)
	if res.Status != 200 {
		t.Fatalf("mark read: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode state %s: %v", raw, err)
	}
	if state["unreadCount"] != float64(0) || state["throughMessageId"] != "m2" {
		t.Fatalf("state = %s, want unread 0 through m2 (mark must not be skipped)", raw)
	}

	res = dispatch(t, router, "GET", "/v1/agents/conversation-reads", "")
	if res.Status != 200 {
		t.Fatalf("conversation-reads: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, _ = json.Marshal(res.Body)
	var reads map[string]map[string]any
	if err := json.Unmarshal(raw, &reads); err != nil {
		t.Fatalf("decode reads %s: %v", raw, err)
	}
	entry, ok := reads["a1"]
	if !ok || entry["unreadCount"] != float64(0) || entry["throughMessageId"] != "m2" {
		t.Fatalf("reads = %s, want a1 present unread 0 through m2", raw)
	}
}

// TestListReadStatesScopesToCurrentAndRegistered pins the rollup
// scope (2026-12-11): ListReadStates (agent-threads/reads +
// agent-threads/unread) covers registry tasks plus the agent's
// current thread; orphaned legacy mains (no registry row, not
// current) never contribute unread dots.
func TestListReadStatesScopesToCurrentAndRegistered(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	// a2: current thread th2 with NO registry row (device shape).
	exec(`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a2', 'th2', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a2","threadId":"th2"}', 2)`)
	// th-old: legacy main superseded by th2 — no registry row.
	for _, th := range []string{"th2", "th-old"} {
		exec(`INSERT INTO projection_threads (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
			VALUES (?, 'a2', 'T', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 3)`, th)
		if err := sqlStore.InsertMessage(ctx, th, "m1", "turn1", "assistant", "completed", "", "one"); err != nil {
			t.Fatal(err)
		}
		if err := sqlStore.InsertMessage(ctx, th, "m2", "turn1", "assistant", "completed", "", "two"); err != nil {
			t.Fatal(err)
		}
		// Cursor behind the tail: one unread in each thread.
		exec(`INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at)
			VALUES (?, 'mem1', 'm1', '2026-12-08T00:00:00Z')`, th)
	}
	states, err := sqlStore.ListReadStates(ctx, "a2")
	if err != nil {
		t.Fatalf("ListReadStates: %v", err)
	}
	if len(states) != 1 || states[0].TaskID != "th2" || states[0].UnreadCount != 1 {
		t.Fatalf("states = %+v, want only current th2 unread 1 (th-old excluded)", states)
	}

	// End-to-end on the SQL store: conversation/read advances the
	// unregistered current thread's cursor.
	router := NewRouter(sqlStore, "test")
	res := dispatch(t, router, "POST", "/v1/agents/a2/conversation/read", `{"throughMessageId":"m2"}`)
	if res.Status != 200 {
		t.Fatalf("mark read sql: status %d body %v, want 200", res.Status, res.Body)
	}
	rows, err := db.Query(ctx, "SELECT through_message_id FROM projection_thread_reads WHERE thread_id = 'th2'")
	if err != nil || len(rows) == 0 {
		t.Fatalf("reads row: err=%v rows=%d", err, len(rows))
	}
	if got := rowString(rows[0], "through_message_id"); got != "m2" {
		t.Fatalf("cursor after mark = %q, want m2 (mark must persist)", got)
	}
	states, err = sqlStore.ListReadStates(ctx, "a2")
	if err != nil || len(states) != 1 || states[0].UnreadCount != 0 {
		t.Fatalf("states after mark = %+v err=%v, want th2 unread 0", states, err)
	}
}

// TestConversationReadsEmptyHost: no agents answers `{}` — never
// null (the contract validators require a dynamic record).
func TestConversationReadsEmptyHost(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	res := dispatch(t, router, "GET", "/v1/agents/conversation-reads", "")
	if res.Status != 200 {
		t.Fatalf("empty conversation-reads: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	if string(raw) != "{}" {
		t.Fatalf("empty conversation-reads body = %s, want {}", raw)
	}
}
