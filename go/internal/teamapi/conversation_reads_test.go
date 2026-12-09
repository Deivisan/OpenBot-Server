package teamapi

import (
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
