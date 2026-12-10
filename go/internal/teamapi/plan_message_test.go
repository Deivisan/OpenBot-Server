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
	latest := "- [x] Preparar\n- [x] Executar"
	if err := sqlStore.UpsertPlanMessage(ctx, threadID, msgID, turnID, latest); err != nil {
		t.Fatalf("upsert plan 2: %v", err)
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
