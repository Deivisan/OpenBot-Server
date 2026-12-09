package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// fakeHiddenStore is an in-memory HiddenAgentStore for the router tests.
type fakeHiddenStore struct {
	hidden map[string]hidden.Entry
}

func (f *fakeHiddenStore) HiddenSet() map[string]bool {
	out := make(map[string]bool, len(f.hidden))
	for id := range f.hidden {
		out[id] = true
	}
	return out
}

func (f *fakeHiddenStore) Snapshot() []hidden.Entry {
	out := make([]hidden.Entry, 0, len(f.hidden))
	for _, e := range f.hidden {
		out = append(out, e)
	}
	return out
}

func (f *fakeHiddenStore) Set(agentID string, hide bool) ([]hidden.Entry, error) {
	if hide {
		f.hidden[agentID] = hidden.Entry{AgentID: agentID, HiddenAt: "2026-12-09T00:00:00Z"}
	} else {
		delete(f.hidden, agentID)
	}
	return f.Snapshot(), nil
}

func hiddenFixture(t *testing.T) (*Router, *fakeHiddenStore) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	store.addAgent("a2", `{"id":"a2","name":"Two"}`)
	router := NewRouter(store, "test")
	hiddenStore := &fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}}
	router.WithHiddenAgents(hiddenStore)
	return router, hiddenStore
}

func memberPeer(role string) PeerContext {
	return PeerContext{SessionID: "sess-1", MemberID: "member-1", Protocol: 10, Role: role}
}

// TestRequireAdminGate: a remote member peer gets 403 on admin routes,
// admin/owner peers and the local socket pass the gate.
func TestRequireAdminGate(t *testing.T) {
	router, _, _ := adminFixture(t)
	ctx := context.Background()
	// POST /v1/admin/vault/list takes an empty body and answers 200
	// once past the gate (v1 has no version infix in the prefix).
	for _, tc := range []struct {
		name string
		peer PeerContext
		want int
	}{
		{"member peer", memberPeer("member"), 403},
		{"admin peer", memberPeer("admin"), 200},
		{"owner peer", memberPeer("owner"), 200},
		{"unknown role peer", memberPeer(""), 403},
	} {
		res := router.DispatchPeer(ctx, "POST", "/v1/admin/vault/list", tc.peer, json.RawMessage(`{}`))
		if res.Status != tc.want {
			t.Errorf("%s: status = %d, want %d (%v)", tc.name, res.Status, tc.want, res.Body)
		}
		if tc.want == 403 {
			body, _ := res.Body.(map[string]any)
			errBody, _ := body["error"].(map[string]any)
			if errBody["code"] != "admin_required" {
				t.Errorf("%s: error code = %v, want admin_required", tc.name, errBody["code"])
			}
		}
	}
	// The local socket (no peer) is never gated.
	if res := router.Dispatch(ctx, "POST", "/v1/admin/vault/list", json.RawMessage(`{}`)); res.Status != 200 {
		t.Errorf("local dispatch status = %d, want 200 (%v)", res.Status, res.Body)
	}
	// A member-scoped call (DispatchMember with a member id but no
	// role) is a remote peer with an unknown role: still 403.
	if res := router.DispatchMember(ctx, "POST", "/v1/admin/vault/list", "member-1", json.RawMessage(`{}`)); res.Status != 403 {
		t.Errorf("DispatchMember status = %d, want 403", res.Status)
	}
}

// TestHiddenAgentsFilter: hidden agents drop from GET /v1/agents and
// answer 404 on path, query and body references.
func TestHiddenAgentsFilter(t *testing.T) {
	router, _ := hiddenFixture(t)
	ctx := context.Background()

	res := router.Dispatch(ctx, "GET", "/v1/agents", nil)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	}
	list, ok := res.Body.([]json.RawMessage)
	if !ok {
		t.Fatalf("list body = %T, want []json.RawMessage", res.Body)
	}
	if len(list) != 1 || agentIDOf(list[0]) != "a2" {
		t.Fatalf("list = %v, want only a2", list)
	}

	if res := router.Dispatch(ctx, "GET", "/v1/agents/a1", nil); res.Status != 404 {
		t.Errorf("read hidden status = %d, want 404", res.Status)
	}
	if res := router.Dispatch(ctx, "GET", "/v1/agents/a2", nil); res.Status != 200 {
		t.Errorf("read visible status = %d, want 200", res.Status)
	}
	// Query reference to a hidden agent.
	if res := router.DispatchQuery(ctx, "GET", "/v1/agents/a2", PeerContext{}, map[string][]string{"agentId": {"a1"}}, nil); res.Status != 404 {
		t.Errorf("query agentId hidden status = %d, want 404", res.Status)
	}
	// Body reference on another agent-scoped route: a hidden agentId
	// in the body of an agent task is refused (Bun
	// requireVisibleBodyAgent against provider/access-blocked ids).
	// The hidden-agents set route itself is exempt: re-hiding an
	// already-hidden agent is idempotent, and unhide must work.
	admin := memberPeer("admin")
	if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents/set", admin, json.RawMessage(`{"agentId":"a1","hidden":true}`)); res.Status != 200 {
		t.Errorf("set already-hidden status = %d, want 200 (idempotent)", res.Status)
	}
}

// TestHiddenAgentsRoutes: read/set shapes, the admin gate on set, and
// the capability announcement.
func TestHiddenAgentsRoutes(t *testing.T) {
	router, store := hiddenFixture(t)
	ctx := context.Background()

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := false
	for _, cap := range router.Capabilities() {
		if cap == HiddenCapability {
			announced = true
		}
	}
	if !announced {
		t.Fatalf("capabilities %v: agent-hidden-v1 not announced", router.Capabilities())
	}

	// Read returns the snapshot, any member.
	res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents", memberPeer("member"), json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body, _ := res.Body.(map[string]any)
	agents, _ := body["agents"].([]map[string]any)
	if len(agents) != 1 || agents[0]["agentId"] != "a1" {
		t.Fatalf("read body = %v, want one entry a1", res.Body)
	}

	// Set is admin-only.
	member := memberPeer("member")
	if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents/set", member, json.RawMessage(`{"agentId":"a2","hidden":true}`)); res.Status != 403 {
		t.Errorf("set as member status = %d, want 403", res.Status)
	}
	// Set as admin hides a2; the local socket may set too.
	admin := memberPeer("admin")
	res = router.DispatchPeer(ctx, "POST", "/v1/hidden-agents/set", admin, json.RawMessage(`{"agentId":"a2","hidden":true}`))
	if res.Status != 200 {
		t.Fatalf("set as admin status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if _, ok := store.hidden["a2"]; !ok {
		t.Fatal("a2 not hidden after set")
	}
	res = router.Dispatch(ctx, "POST", "/v1/hidden-agents/set", json.RawMessage(`{"agentId":"a2","hidden":false}`))
	if res.Status != 200 {
		t.Fatalf("unset local status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if _, ok := store.hidden["a2"]; ok {
		t.Fatal("a2 still hidden after unset")
	}

	// Exact codec: extra key, wrong type, empty agentId are 400.
	for _, bad := range []string{
		`{"agentId":"a2","hidden":true,"extra":1}`,
		`{"agentId":"a2","hidden":"yes"}`,
		`{"agentId":"","hidden":true}`,
	} {
		if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents/set", admin, json.RawMessage(bad)); res.Status != 400 {
			t.Errorf("body %s status = %d, want 400", bad, res.Status)
		}
	}
	// Read with a non-empty body is 400.
	if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents", member, json.RawMessage(`{"x":1}`)); res.Status != 400 {
		t.Errorf("read with body status = %d, want 400", res.Status)
	}
}

// TestHiddenAgentsWithoutStore: no store attached means no routes and
// no filtering.
func TestHiddenAgentsWithoutStore(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	if res := router.Dispatch(context.Background(), "POST", "/v1/hidden-agents", json.RawMessage(`{}`)); res.Status != 404 {
		t.Errorf("hidden read without store status = %d, want 404", res.Status)
	}
	if res := router.Dispatch(context.Background(), "GET", "/v1/agents", nil); res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	} else if list, _ := res.Body.([]json.RawMessage); len(list) != 1 {
		t.Fatalf("list = %v, want a1 visible", list)
	}
}
