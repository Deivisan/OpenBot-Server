package teamapi

import (
	"context"
	"encoding/json"
	"testing"
)

func taskListLimit(t *testing.T, router *Router, agentID string) int {
	t.Helper()
	res := router.Dispatch(context.Background(), "POST", "/v1/agent-tasks/list",
		json.RawMessage(`{"agentId":"`+agentID+`"}`))
	if res.Status != 200 {
		t.Fatalf("tasks list: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded struct {
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return decoded.Limit
}

// TestTasksListLimitDefaultAndPerAgent: unset taskLimit reads the
// default (4, AGENT_TASK_LIMIT_DEFAULT); a per-agent taskLimit wins;
// clearing it falls back to the default.
func TestTasksListLimitDefaultAndPerAgent(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	ctx := context.Background()

	if got := taskListLimit(t, router, "a1"); got != DefaultHostAgentTaskLimit {
		t.Fatalf("default limit = %d, want %d", got, DefaultHostAgentTaskLimit)
	}
	two := 2
	if err := sqlStore.SetAgentTaskLimit(ctx, "a1", &two); err != nil {
		t.Fatalf("SetAgentTaskLimit 2: %v", err)
	}
	if got := taskListLimit(t, router, "a1"); got != 2 {
		t.Fatalf("per-agent limit = %d, want 2", got)
	}
	if err := sqlStore.SetAgentTaskLimit(ctx, "a1", nil); err != nil {
		t.Fatalf("SetAgentTaskLimit clear: %v", err)
	}
	if got := taskListLimit(t, router, "a1"); got != DefaultHostAgentTaskLimit {
		t.Fatalf("cleared limit = %d, want default %d", got, DefaultHostAgentTaskLimit)
	}
}

// TestTasksListLimitACPProviderIsOne: the `acp` provider has no
// concurrent turns in the pinned descriptor table, so the limit is
// 1 even with a per-agent taskLimit set (Bun agentTaskLimit order).
func TestTasksListLimitACPProviderIsOne(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	ctx := context.Background()

	if _, err := db.Exec(ctx,
		`UPDATE projection_agents SET agent_json = '{"id":"a1","name":"Rodin","threadId":"th1","provider":"acp"}' WHERE agent_id = 'a1'`); err != nil {
		t.Fatalf("set acp provider: %v", err)
	}
	if got := taskListLimit(t, router, "a1"); got != 1 {
		t.Fatalf("acp limit = %d, want 1", got)
	}
	four := 4
	if err := sqlStore.SetAgentTaskLimit(ctx, "a1", &four); err != nil {
		t.Fatalf("SetAgentTaskLimit 4: %v", err)
	}
	if got := taskListLimit(t, router, "a1"); got != 1 {
		t.Fatalf("acp limit with taskLimit=4 = %d, want 1", got)
	}
}
