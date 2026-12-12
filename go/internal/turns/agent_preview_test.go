package turns

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func readAgentPreview(t *testing.T, s interface {
	Agent(ctx context.Context, id string) (json.RawMessage, bool, error)
}, id string) string {
	t.Helper()
	raw, found, err := s.Agent(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("agent %q: found=%v err=%v", id, found, err)
	}
	var agent map[string]any
	if err := json.Unmarshal(raw, &agent); err != nil {
		t.Fatal(err)
	}
	preview, _ := agent["preview"].(string)
	return preview
}

func TestPublishAgentPreview(t *testing.T) {
	s, db := testStoreDB(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at, last_event_sequence, branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		VALUES ('side-1', 'a1', NULL, 'user', 'Side', 'auto', NULL, NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL, 1, NULL, NULL, NULL, NULL)`)
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('side-1', 'a1', 'Side', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 1)`)

	d, log := newTestDriver(t, s, "reply")
	calls := 0
	completedAtHook := -1
	d.AttachAgentChangedHook(func() {
		calls++
		completedAtHook = len(log.ofType("turn-completed"))
	})

	if _, err := d.RunOnceAgent(ctx, "a1", "PREVIEW-OK", RunOptions{}); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if got := readAgentPreview(t, s, "a1"); got != "PREVIEW-OK" {
		t.Fatalf("preview = %q, want the finished answer", got)
	}
	if calls != 1 || completedAtHook != 0 {
		t.Fatalf("publisher calls=%d completed-events-at-hook=%d, want 1 before turn-completed", calls, completedAtHook)
	}

	for _, tt := range []struct {
		name string
		text string
		opts RunOptions
	}{
		{name: "quiet turn", text: "QUIET-TEXT", opts: RunOptions{Quiet: true}},
		{name: "no-update marker", text: "[[no-update]]"},
		{name: "hermes silent marker", text: "[silent]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := d.RunOnceAgent(ctx, "a1", tt.text, tt.opts); err != nil {
				t.Fatalf("turn: %v", err)
			}
			if got := readAgentPreview(t, s, "a1"); got != "PREVIEW-OK" {
				t.Fatalf("preview = %q, want it unchanged", got)
			}
			if calls != 1 {
				t.Fatalf("publisher calls = %d, want no new call", calls)
			}
		})
	}

	reply, status, err := d.RunOnce(ctx, "a1", "side-1", "SIDE-ANSWER", RunOptions{})
	if err != nil || status != StatusCompleted || !strings.Contains(reply, "SIDE-ANSWER") {
		t.Fatalf("side turn: reply=%q status=%q err=%v", reply, status, err)
	}
	if got := readAgentPreview(t, s, "a1"); got != "PREVIEW-OK" {
		t.Fatalf("side thread changed the main preview: %q", got)
	}
	if calls != 1 {
		t.Fatalf("publisher calls = %d after a side thread", calls)
	}
}
