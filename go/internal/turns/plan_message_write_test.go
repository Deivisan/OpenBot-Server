package turns

import (
	"context"
	"strings"
	"testing"
)

func TestAgentEventsConversationPlanText(t *testing.T) {
	got := AgentEventsConversationPlanText([]AgentEventsPlanStep{
		{Text: "Preparar", Status: "completed"},
		{Text: "Executar", Status: "inProgress"},
		{Text: "   ", Status: "pending"},
	})
	want := "- [x] Preparar\n- [ ] Executar"
	if got != want {
		t.Fatalf("plan text = %q, want %q", got, want)
	}
}

// TestFlushThoughtPersistsCommentary pins the K2 write path: thought
// chunks accumulate into segments flushed as item_type=commentary rows
// with the Bun id shape (<turnId>:thought, then <turnId>:thought:N).
func TestFlushThoughtPersistsCommentary(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "")
	rec := &turnRecord{id: "turn-t", agentID: "a1", threadID: "th1"}

	rec.mu.Lock()
	rec.thought.WriteString("first thought")
	rec.thoughtOpen = true
	rec.mu.Unlock()
	d.flushThought(rec)

	rec.mu.Lock()
	rec.thought.WriteString("second thought")
	rec.thoughtOpen = true
	rec.mu.Unlock()
	d.flushThought(rec)

	rows, err := s.ListMessages(context.Background(), "th1", nil, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]string{}
	for _, row := range rows {
		if strings.Contains(row.MessageID, ":thought") {
			if !strings.Contains(row.MessageJSON, `"itemType":"commentary"`) {
				t.Fatalf("row %s not commentary: %s", row.MessageID, row.MessageJSON)
			}
			got[row.MessageID] = row.MessageJSON
		}
	}
	if _, ok := got["turn-t:thought"]; !ok {
		t.Fatalf("missing first segment; rows=%v", got)
	}
	if _, ok := got["turn-t:thought:1"]; !ok {
		t.Fatalf("missing second segment; rows=%v", got)
	}
}
