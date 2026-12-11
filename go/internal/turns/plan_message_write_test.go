package turns

import (
	"context"
	"strings"
	"testing"
)

// Structured progress can change without changing the checklist
// text. Identical provider repeats must not republish the plan.
func TestPersistPlanMessageNotifiesPerChange(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "")
	notifies := 0
	d.AttachSyncMessageAppendedHook(func(agentID string) { notifies++ })
	published := 0
	d.AttachPlanChangedHook(func(agentID, threadID string) {
		published++
		if agentID != "a1" || threadID != "th-plan-live" {
			t.Fatalf("hook args = %q %q, want a1 th-plan-live", agentID, threadID)
		}
	})
	rec := &turnRecord{id: "turn-plan-live", agentID: "a1", threadID: "th-plan-live"}

	stepsOpen := []AgentEventsPlanStep{
		{Text: "Preparar", Status: "completed"},
		{Text: "Executar", Status: "pending"},
	}
	d.persistPlanMessage(rec, stepsOpen)
	d.persistPlanMessage(rec, stepsOpen) // identical: deduped
	if published != 1 || notifies != 0 {
		t.Fatalf("after duplicate writes: %d publications, %d generic notifies, want 1 and 0", published, notifies)
	}
	stepsOpen[1].Status = "inProgress" // same text, different live highlight
	d.persistPlanMessage(rec, stepsOpen)
	row, err := s.MessageRow(context.Background(), rec.threadID, rec.id+":plan")
	if err != nil || row == nil || !strings.Contains(row.MessageJSON, `"status":"inProgress"`) {
		t.Fatalf("active step was not persisted: row=%+v err=%v", row, err)
	}
	stepsDone := []AgentEventsPlanStep{
		{Text: "Preparar", Status: "completed"},
		{Text: "Executar", Status: "completed"},
	}
	d.persistPlanMessage(rec, stepsDone)
	if published != 3 || notifies != 0 {
		t.Fatalf("after status changes: %d publications, %d generic notifies, want 3 and 0", published, notifies)
	}
	rows, err := s.ListMessages(context.Background(), "th-plan-live", nil, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.MessageID == "turn-plan-live:plan" {
			found = true
			if !strings.Contains(row.MessageJSON, "- [x] Executar") {
				t.Fatalf("plan row = %s, want latest checklist", row.MessageJSON)
			}
		}
	}
	if !found {
		t.Fatalf("plan row missing after writes: %v", rows)
	}
	// Turn finish flips the row streaming -> completed and drops
	// the dedupe entry: the same text writes (streaming) again.
	d.NoteAgentEventsFinalTurnFinished(rec, StatusCompleted)
	rows, err = s.ListMessages(context.Background(), "th-plan-live", nil, 10)
	if err != nil {
		t.Fatalf("list after finish: %v", err)
	}
	for _, row := range rows {
		if row.MessageID == "turn-plan-live:plan" && row.Status != "completed" {
			t.Fatalf("plan status after finish = %q, want completed flip", row.Status)
		}
	}
	d.persistPlanMessage(rec, stepsDone)
	if published != 4 || notifies != 0 {
		t.Fatalf("after finish+rewrite: %d publications, %d generic notifies, want 4 and 0", published, notifies)
	}
}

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
