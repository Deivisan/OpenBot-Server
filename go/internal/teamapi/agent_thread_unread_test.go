package teamapi

import (
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// TestAgentThreadUnreadRoute pins POST /v1/agent-threads/unread
// (agent-thread-unread-v1, v0.88): the per-agent unread rollup —
// only visible agents with unread threads appear, reads carry
// unreadCount > 0 only, agents with none are absent.
func TestAgentThreadUnreadRoute(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	store.addThread("a1", "t1", "Thread")
	syncAddTextMessage(store, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(store, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")
	// a2 threadless: absent. a3 hidden with unread: absent.
	store.addAgent("a2", `{"id":"a2"}`)
	store.addAgent("a3", `{"id":"a3"}`)
	store.addThread("a3", "t3", "Hidden")
	syncAddTextMessage(store, "t3", "m3", "2026-01-01T00:02:00Z", 1, "secret")

	router := NewRouter(store, "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a3": {AgentID: "a3", HiddenAt: "2026-12-09T00:00:00Z"},
	}})

	res := dispatch(t, router, "POST", "/v1/agent-threads/unread", `{}`)
	if res.Status != 200 {
		t.Fatalf("unread: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var wire struct {
		Agents []struct {
			AgentID string      `json:"agentId"`
			Reads   []ReadState `json:"reads"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	if len(wire.Agents) != 1 || wire.Agents[0].AgentID != "a1" {
		t.Fatalf("agents = %s, want only a1", raw)
	}
	reads := wire.Agents[0].Reads
	if len(reads) != 1 {
		t.Fatalf("a1 reads = %+v, want exactly the unread thread", reads)
	}
	if reads[0].UnreadCount != 2 || reads[0].FirstUnreadMessageID == nil || *reads[0].FirstUnreadMessageID != "m1" {
		t.Fatalf("a1 read state = %+v, want unread 2 firstUnread m1", reads[0])
	}
}
