package teamapi

import (
	"context"
	"strings"
	"testing"
)

func TestSQLStoreSaveMessagingMemoryNew(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	memory, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "  The repo is openbot  ", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	if memory.ID == "" || strings.HasPrefix(memory.ID, "messaging-") {
		t.Fatalf("ID = %q, want a bare uuid", memory.ID)
	}
	// Bun validateMemoryText trims: the saved text is trimmed.
	if memory.Text != "The repo is openbot" {
		t.Fatalf("Text = %q, want trimmed", memory.Text)
	}
	if memory.Origin != "automatic" {
		t.Fatalf("Origin = %q, want automatic", memory.Origin)
	}
	if count, err := sqlStore.CountMessagingMemories(ctx, "messaging-1"); err != nil || count != 1 {
		t.Fatalf("Count = %d, %v, want 1", count, err)
	}
	listed, err := sqlStore.ListMessagingMemories(ctx, "messaging-1")
	if err != nil || len(listed) != 1 || listed[0].ID != memory.ID {
		t.Fatalf("List = %+v, %v, want the one memory", listed, err)
	}
	// A missing table reads as no memories.
	if empty, err := sqlStore.ListMessagingMemories(ctx, "messaging-nope"); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("List unknown = %v, %v, want empty non-nil", empty, err)
	}
	if count, err := sqlStore.CountMessagingMemories(ctx, "messaging-nope"); err != nil || count != 0 {
		t.Fatalf("Count unknown = %d, %v, want 0", count, err)
	}
}

func TestSQLStoreSaveMessagingMemoryDuplicate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	first, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "The repo is openbot", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	// Same text again returns the same fact instead of a near copy
	// (Bun MemoryStore.save duplicate branch), and the count stays 1.
	again, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "The repo is openbot", "", "")
	if err != nil || again.ID != first.ID {
		t.Fatalf("duplicate Save = %+v, %v, want id %q", again, err, first.ID)
	}
	if count, err := sqlStore.CountMessagingMemories(ctx, "messaging-1"); err != nil || count != 1 {
		t.Fatalf("Count = %d, %v, want 1", count, err)
	}
	// Saving the same text while replacing another id deletes the
	// replaced fact and still returns the duplicate.
	other, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Another fact", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory other: %v", err)
	}
	again, err = sqlStore.SaveMessagingMemory(ctx, "messaging-1", "The repo is openbot", other.ID, "")
	if err != nil || again.ID != first.ID {
		t.Fatalf("duplicate replace Save = %+v, %v, want id %q", again, err, first.ID)
	}
	if count, err := sqlStore.CountMessagingMemories(ctx, "messaging-1"); err != nil || count != 1 {
		t.Fatalf("Count = %d, %v, want 1 after the replaced fact was deleted", count, err)
	}
}

func TestSQLStoreSaveMessagingMemoryReplace(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	saved, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Old text", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	replaced, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "New text", saved.ID, "")
	if err != nil || replaced.ID != saved.ID || replaced.Text != "New text" {
		t.Fatalf("replace Save = %+v, %v, want same id with the new text", replaced, err)
	}
	if replaced.CreatedAt != saved.CreatedAt {
		t.Fatalf("CreatedAt = %q, want %q (replace keeps it)", replaced.CreatedAt, saved.CreatedAt)
	}
	if replaced.UpdatedAt < saved.UpdatedAt {
		t.Fatalf("UpdatedAt = %q, want >= %q", replaced.UpdatedAt, saved.UpdatedAt)
	}
	// Replace twice in a row: updatedAt is monotonic even inside
	// the same millisecond (Bun adds 1ms when now <= previous).
	again, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Newer text", saved.ID, "")
	if err != nil || again.UpdatedAt <= replaced.UpdatedAt {
		t.Fatalf("second replace UpdatedAt = %q, want > %q", again.UpdatedAt, replaced.UpdatedAt)
	}
	// Replacing an unknown id is the Bun memoryGone error.
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Text", "messaging-memory-nope", ""); err != ErrMessagingMemoryGone {
		t.Fatalf("replace unknown err = %v, want ErrMessagingMemoryGone", err)
	}
}

func TestSQLStoreSaveMessagingMemoryValidation(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "", "", ""); err != ErrMessagingMemoryTextRequired {
		t.Fatalf("empty text err = %v, want ErrMessagingMemoryTextRequired", err)
	}
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "   ", "", ""); err != ErrMessagingMemoryTextRequired {
		t.Fatalf("blank text err = %v, want ErrMessagingMemoryTextRequired", err)
	}
	tooLong := strings.Repeat("x", MessagingMemoryTextMax+1)
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", tooLong, "", ""); err != ErrMessagingMemoryTextTooLong {
		t.Fatalf("long text err = %v, want ErrMessagingMemoryTextTooLong", err)
	}
	// The cap counts UTF-16 units, like a JS string length: 500
	// astral characters are 1000 units and fail.
	astral := strings.Repeat("😀", MessagingMemoryTextMax)
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", astral, "", ""); err != ErrMessagingMemoryTextTooLong {
		t.Fatalf("astral text err = %v, want ErrMessagingMemoryTextTooLong", err)
	}
}

func TestSQLStoreSaveMessagingMemoryLimit(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	for i := 0; i < MessagingMemoryLimit; i++ {
		if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Fact "+string(rune('a'+i)), "", ""); err != nil {
			t.Fatalf("SaveMessagingMemory %d: %v", i, err)
		}
	}
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "One too many", "", ""); err == nil || !strings.Contains(err.Error(), "up to 32 memories") {
		t.Fatalf("33rd save err = %v, want the Bun limit text", err)
	}
	// Replacing an existing fact past the limit still works: the
	// limit only caps new facts (Bun checks count only when there
	// is no previous row).
	listed, err := sqlStore.ListMessagingMemories(ctx, "messaging-1")
	if err != nil || len(listed) != MessagingMemoryLimit {
		t.Fatalf("List = %d, %v, want %d", len(listed), err, MessagingMemoryLimit)
	}
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Replaced", listed[0].ID, ""); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
}

func TestSQLStoreDeleteMessagingMemory(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	saved, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "A fact", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	if deleted, err := sqlStore.DeleteMessagingMemory(ctx, "messaging-1", saved.ID); err != nil || !deleted {
		t.Fatalf("Delete = %v, %v, want true", deleted, err)
	}
	if deleted, err := sqlStore.DeleteMessagingMemory(ctx, "messaging-1", saved.ID); err != nil || deleted {
		t.Fatalf("Delete again = %v, %v, want false", deleted, err)
	}
	if deleted, err := sqlStore.DeleteMessagingMemory(ctx, "messaging-nope", saved.ID); err != nil || deleted {
		t.Fatalf("Delete unknown connection = %v, %v, want false", deleted, err)
	}
	if count, err := sqlStore.CountMessagingMemories(ctx, "messaging-1"); err != nil || count != 0 {
		t.Fatalf("Count = %d, %v, want 0", count, err)
	}
}

func TestSQLStoreMessagingMemoryListOrder(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	first, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "First", "", "")
	if err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Second", "", ""); err != nil {
		t.Fatalf("SaveMessagingMemory: %v", err)
	}
	// Newest first (Bun list order): the second fact leads.
	listed, err := sqlStore.ListMessagingMemories(ctx, "messaging-1")
	if err != nil || len(listed) != 2 || listed[0].Text != "Second" || listed[1].Text != "First" {
		t.Fatalf("List = %+v, %v, want Second then First", listed, err)
	}
	// Replacing the first fact moves it to the front: its
	// updatedAt is now the newest.
	if _, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "First edited", first.ID, ""); err != nil {
		t.Fatalf("replace: %v", err)
	}
	listed, err = sqlStore.ListMessagingMemories(ctx, "messaging-1")
	if err != nil || len(listed) != 2 || listed[0].Text != "First edited" {
		t.Fatalf("List after replace = %+v, %v, want First edited first", listed, err)
	}
}

func TestSQLStoreMessagingMemoryBunRow(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	// A row written by the Bun host (migration 0036 columns) reads
	// back unchanged: the Go store adopts Bun-written memories.
	if _, err := db.Exec(ctx, messagingMemoriesSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_messaging_memories (
			 memory_id, connection_id, text, normalized_text, origin,
			 source_turn_id, created_at, updated_at, last_event_sequence
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"bun-memory-1", "messaging-1", "Bun fact", "Bun fact", "automatic",
		"turn-1", "2026-12-09T00:00:00.000Z", "2026-12-09T00:00:00.000Z", 7); err != nil {
		t.Fatalf("insert Bun row: %v", err)
	}
	listed, err := sqlStore.ListMessagingMemories(ctx, "messaging-1")
	if err != nil || len(listed) != 1 || listed[0].ID != "bun-memory-1" || listed[0].SourceTurnID != "turn-1" {
		t.Fatalf("List = %+v, %v, want the Bun row", listed, err)
	}
	// And the Go save can replace it by id.
	replaced, err := sqlStore.SaveMessagingMemory(ctx, "messaging-1", "Edited by Go", "bun-memory-1", "")
	if err != nil || replaced.ID != "bun-memory-1" {
		t.Fatalf("replace Bun row = %+v, %v", replaced, err)
	}
}
