package teamapi

import (
	"context"
	"encoding/json"
	"testing"
)

// K2: the Bun host persists reasoning as item_type='commentary' rows
// with message_id '<turnId>:thought:<n>' (author assistant, status
// completed, with text), and the app renders the thinking block from
// exactly those rows (itemType "commentary" on the wire). The Go
// store listers and projectMessageRow used to drop every :thought
// row; now only NON-commentary thought rows stay internal.
func TestCommentaryThoughtRowsServed(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	const threadID = "th-commentary"
	const turnID = "turn-1"
	const thoughtID = turnID + ":thought:1"
	const thoughtText = "thinking out loud"
	const finalID = turnID + ":assistant"
	const finalText = "final answer"

	if err := sqlStore.InsertMessage(ctx, threadID, thoughtID, turnID, "assistant", "completed", "commentary", thoughtText); err != nil {
		t.Fatalf("insert commentary thought: %v", err)
	}
	if err := sqlStore.InsertMessage(ctx, threadID, finalID, turnID, "assistant", "completed", "final_answer", finalText); err != nil {
		t.Fatalf("insert final answer: %v", err)
	}
	// Negative control: a thought row that is NOT commentary stays
	// internal (never listed).
	const internalThoughtID = turnID + ":thought:2"
	if err := sqlStore.InsertMessage(ctx, threadID, internalThoughtID, turnID, "assistant", "completed", "", "internal draft"); err != nil {
		t.Fatalf("insert internal thought: %v", err)
	}

	// The conversation page (ListMessages, newest first) serves the
	// commentary row alongside the final answer — exactly those two.
	rows, err := sqlStore.ListMessages(ctx, threadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("ListMessages = %d rows, want 2 (commentary + final_answer): %+v", len(rows), rows)
	}
	byID := make(map[string]MessageRow, len(rows))
	for _, row := range rows {
		byID[row.MessageID] = row
	}
	thoughtRow, ok := byID[thoughtID]
	if !ok {
		t.Fatalf("ListMessages missing commentary row %q: %+v", thoughtID, rows)
	}
	finalRow, ok := byID[finalID]
	if !ok {
		t.Fatalf("ListMessages missing final answer %q: %+v", finalID, rows)
	}
	if _, ok := byID[internalThoughtID]; ok {
		t.Fatalf("ListMessages leaked non-commentary thought row %q", internalThoughtID)
	}

	// The oldest-first lister serves the same two rows.
	fromRows, err := sqlStore.ListMessagesFrom(ctx, threadID, nil, 10)
	if err != nil || len(fromRows) != 2 {
		t.Fatalf("ListMessagesFrom = %d rows err=%v, want 2", len(fromRows), err)
	}

	// The projection carries the commentary itemType and text the
	// app keys the thinking block on.
	projected := projectMessageRow(thoughtRow)
	if projected == nil {
		t.Fatalf("projectMessageRow(commentary %q) = nil, want visible thought", thoughtID)
	}
	if projected.ItemType != "commentary" || projected.Text != thoughtText ||
		projected.ID != thoughtID || projected.Author != "assistant" {
		t.Fatalf("projected commentary = %+v, want id %q itemType commentary text %q author assistant",
			projected, thoughtID, thoughtText)
	}

	// The final answer still projects, without an itemType.
	final := projectMessageRow(finalRow)
	if final == nil || final.Text != finalText || final.ItemType != "" {
		t.Fatalf("projected final = %+v, want text %q and no itemType", final, finalText)
	}

	// A non-commentary thought row stays hidden even when handed to
	// the projector directly.
	internalJSON, _ := json.Marshal(map[string]any{
		"id": internalThoughtID, "text": "internal draft", "itemType": "",
	})
	if got := projectMessageRow(MessageRow{
		MessageID: internalThoughtID, Author: "assistant", Status: "completed",
		MessageJSON: string(internalJSON),
	}); got != nil {
		t.Fatalf("projectMessageRow(non-commentary thought) = %+v, want nil", got)
	}

	// An empty-text commentary row stays hidden too (the app's
	// isTurnThought requires non-empty text).
	emptyJSON, _ := json.Marshal(map[string]any{
		"id": turnID + ":thought:3", "text": "", "itemType": "commentary",
	})
	if got := projectMessageRow(MessageRow{
		MessageID: turnID + ":thought:3", Author: "assistant", Status: "completed",
		MessageJSON: string(emptyJSON),
	}); got != nil {
		t.Fatalf("projectMessageRow(empty commentary) = %+v, want nil", got)
	}

	// Unread: commentary is NOT unread (readVisibleFilter unchanged) —
	// only the final answer counts.
	state, err := sqlStore.ReadState(ctx, threadID, threadID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if state.UnreadCount != 1 {
		t.Fatalf("ReadState unread = %d, want 1 (final answer only, commentary excluded)", state.UnreadCount)
	}
}
