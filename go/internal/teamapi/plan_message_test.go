package teamapi

import (
	"context"
	"testing"
)

// K3: the agent task list is a conversation message with
// item_type='plan' and id '<turnId>:plan' (Bun #applyPlan +
// CONVERSATION_PLAN_ITEM_TYPE), rendered by the app's projectPlan.
// Repeated todowrite updates must replace the same row, and the row
// must project with itemType "plan" + the latest checklist text.
func TestPlanMessageUpsertAndProjection(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	const threadID = "th-plan"
	const turnID = "turn-p"
	const msgID = turnID + ":plan"

	first := "- [x] Preparar\n- [ ] Executar"
	if err := sqlStore.UpsertPlanMessage(ctx, threadID, msgID, turnID, first); err != nil {
		t.Fatalf("upsert plan 1: %v", err)
	}
	planPos := func() (ordinal int64, createdAt string, seq int64) {
		rows, err := sqlStore.db.Query(ctx,
			"SELECT ordinal, created_at, last_event_sequence FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
			threadID, msgID)
		if err != nil || len(rows) == 0 {
			t.Fatalf("plan position query: err=%v rows=%d", err, len(rows))
		}
		return rowInt(rows[0], "ordinal"), rowString(rows[0], "created_at"), rowInt(rows[0], "last_event_sequence")
	}
	ord1, created1, seq1 := planPos()
	latest := "- [x] Preparar\n- [x] Executar"
	if err := sqlStore.UpsertPlanMessage(ctx, threadID, msgID, turnID, latest); err != nil {
		t.Fatalf("upsert plan 2: %v", err)
	}
	// In-place update (device bug 2026-12-11): the row keeps its
	// position so the app's scroll anchor survives the reload; only
	// the text and the thread revision move.
	if ord2, created2, seq2 := planPos(); ord2 != ord1 || created2 != created1 {
		t.Fatalf("plan row moved: ordinal %d->%d created_at %q->%q", ord1, ord2, created1, created2)
	} else if seq2 <= seq1 {
		t.Fatalf("plan revision did not bump: %d -> %d", seq1, seq2)
	}

	rows, err := sqlStore.ListMessages(ctx, threadID, nil, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var planRows int
	for _, row := range rows {
		if row.MessageID != msgID {
			continue
		}
		planRows++
		msg := projectMessageRow(row)
		if msg == nil {
			t.Fatalf("plan row not projected")
		}
		if msg.ItemType != ConversationPlanItemType {
			t.Fatalf("itemType = %q, want %q", msg.ItemType, ConversationPlanItemType)
		}
		if msg.Author != "assistant" {
			t.Fatalf("author = %q, want assistant", msg.Author)
		}
		if msg.Text != latest {
			t.Fatalf("text = %q, want the latest checklist", msg.Text)
		}
	}
	if planRows != 1 {
		t.Fatalf("plan rows = %d, want 1 (upsert replaces, not appends)", planRows)
	}
}
