package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Hermetic tests for the memory-changes apply wiring (lane
// memory_changes_apply): the review job stamps its pass through
// OnMemoryChanges, the stamp row round-trips through the
// conversation projection (store field + system branch), and the
// capability announces with writer + certification. All state is
// the sqlStoreFixture SQLite temp DB plus canned runner replies.

// memoryChangesApplyCapture records OnMemoryChanges calls and, when
// wired with a store, persists the stamp exactly like the daemon
// closure will.
type memoryChangesApplyCapture struct {
	calls []memoryChangesApplyCall
	errs  []error
}

type memoryChangesApplyCall struct {
	threadID string
	turnID   string
	changes  []RoutExtConversationMemoryChange
}

func (c *memoryChangesApplyCapture) hook(store *SQLStore) func(context.Context, string, string, []RoutExtConversationMemoryChange) {
	return func(ctx context.Context, threadID, turnID string, changes []RoutExtConversationMemoryChange) {
		cp := make([]RoutExtConversationMemoryChange, len(changes))
		copy(cp, changes)
		c.calls = append(c.calls, memoryChangesApplyCall{threadID: threadID, turnID: turnID, changes: cp})
		if store != nil {
			c.errs = append(c.errs, store.WriteMemoryChangesMessage(ctx, threadID, turnID, changes))
		}
	}
}

func memoryChangesApplyJob(t *testing.T, sqlStore *SQLStore, memories AgentMemoryStoreIface, reply string, capture *memoryChangesApplyCapture, changed *[]string) *MemoryReviewJob {
	t.Helper()
	return NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:            newFakeMemoryReviewRunner(reply),
		Memories:          memories,
		Store:             sqlStore,
		Interval:          func() int { return 1 },
		Limit:             func() int { return 256 },
		OnMemoryChanges:   capture.hook(sqlStore),
		OnMemoriesChanged: func(agentID string) { *changed = append(*changed, agentID) },
	})
}

// TestMemoryChangesApplyReviewStampRoundTrip: a review pass with
// forget + update + add ops stamps one system row whose projected
// message carries the collected changes; guarded and duplicate ops
// record nothing; re-writing the stamp is an idempotent no-op.
func TestMemoryChangesApplyReviewStampRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	toForget := seedAutomaticMemory(t, sqlStore, "a1", "The user lives in Lisbon")
	toUpdate := seedAutomaticMemory(t, sqlStore, "a1", "The user likes green tea")
	seedAutomaticMemory(t, sqlStore, "a1", "The user dog is Milo")
	manual, err := sqlStore.CreateAgentMemory(ctx, "a1", "The user wrote this manually", 256)
	if err != nil {
		t.Fatalf("seed manual: %v", err)
	}

	reply := `{
		"language":"en",
		"operations":[
			{"type":"forget","memoryId":"` + toForget.ID + `"},
			{"type":"update","memoryId":"` + toUpdate.ID + `","text":"The user prefers oolong tea"},
			{"type":"update","memoryId":"` + manual.ID + `","text":"The user rewrote the manual fact"},
			{"type":"add","text":"The user dog is Milo","inclusion":"searchable"},
			{"type":"add","text":"The user prefers morning runs","inclusion":"searchable"}
		]}`
	capture := &memoryChangesApplyCapture{}
	var changed []string
	job := memoryChangesApplyJob(t, sqlStore, sqlStore, reply, capture, &changed)
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)

	if len(capture.calls) != 1 {
		t.Fatalf("OnMemoryChanges calls = %d, want 1 (errs %v)", len(capture.calls), capture.errs)
	}
	call := capture.calls[0]
	if call.threadID != "th1" {
		t.Fatalf("stamp thread = %q, want th1", call.threadID)
	}
	if !strings.HasPrefix(call.turnID, "memory-review-") || !validIdentifier(call.turnID) {
		t.Fatalf("stamp turn id = %q, want memory-review-<uuid>", call.turnID)
	}
	if len(capture.errs) != 1 || capture.errs[0] != nil {
		t.Fatalf("stamp write errs = %v, want [nil]", capture.errs)
	}
	if len(changed) != 1 || changed[0] != "a1" {
		t.Fatalf("OnMemoriesChanged = %v, want [a1]", changed)
	}

	// Collector order follows the Bun passes (forget, update, add);
	// the guarded manual update and the duplicate add are absent.
	if len(call.changes) != 3 {
		t.Fatalf("changes = %+v, want 3 entries", call.changes)
	}
	forgotten, updated, saved := call.changes[0], call.changes[1], call.changes[2]
	if forgotten.MemoryID != toForget.ID || forgotten.Action != "forgotten" || forgotten.Text != "The user lives in Lisbon" {
		t.Fatalf("forgotten = %+v", forgotten)
	}
	if updated.MemoryID != toUpdate.ID || updated.Action != "updated" ||
		updated.Text != "The user prefers oolong tea" ||
		updated.PreviousText == nil || *updated.PreviousText != "The user likes green tea" {
		t.Fatalf("updated = %+v", updated)
	}
	savedID := memoryReviewTexts(t, sqlStore, "a1")["The user prefers morning runs"].ID
	if savedID == "" {
		t.Fatal("saved memory missing from store")
	}
	if saved.MemoryID != savedID || saved.Action != "saved" || saved.Text != "The user prefers morning runs" {
		t.Fatalf("saved = %+v, want id %s", saved, savedID)
	}

	// Round-trip: the stored stamp projects through the system
	// branch with the field attached (L3 + L4).
	row, err := sqlStore.MessageRow(ctx, "th1", call.turnID+":memory-changes")
	if err != nil || row == nil {
		t.Fatalf("stamp row = %v, %v", row, err)
	}
	message := projectMessageRow(*row)
	if message == nil {
		t.Fatal("stamp row did not project")
	}
	if message.Author != "system" || message.ItemType != FeedbackFinalMemoryChangesItemType || message.Status != "completed" {
		t.Fatalf("projected stamp = %+v", message)
	}
	wantText := "Memory: 1 saved, 1 updated, 1 forgotten."
	if message.Text != wantText {
		t.Fatalf("stamp text = %q, want %q", message.Text, wantText)
	}
	if len(message.MemoryChanges) != 3 {
		t.Fatalf("projected changes = %+v, want 3", message.MemoryChanges)
	}
	if got := message.MemoryChanges[1]; got.PreviousText == nil || *got.PreviousText != "The user likes green tea" {
		t.Fatalf("projected updated = %+v", got)
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal projected stamp: %v", err)
	}
	if !strings.Contains(string(encoded), `"memoryChanges":[{`) || !strings.Contains(string(encoded), `"itemType":"memory-changes"`) {
		t.Fatalf("wire shape missing stamp fields: %s", encoded)
	}

	// Idempotent re-write (crash-safe re-run): still one row.
	if err := sqlStore.WriteMemoryChangesMessage(ctx, call.threadID, call.turnID, call.changes); err != nil {
		t.Fatalf("re-write stamp: %v", err)
	}
	rows, err := db.Query(ctx,
		"SELECT COUNT(*) AS c FROM projection_thread_messages WHERE thread_id = ? AND message_id = ?",
		"th1", call.turnID+":memory-changes")
	if err != nil || len(rows) != 1 || rowInt(rows[0], "c") != 1 {
		t.Fatalf("stamp rows after re-write = %v, %v, want exactly 1", rows, err)
	}
}

// TestMemoryChangesApplyNoOpsNoStamp: a pass whose ops are all
// guard-refused or duplicates records no changes, so the hook
// never fires and no stamp row lands.
func TestMemoryChangesApplyNoOpsNoStamp(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	seedAutomaticMemory(t, sqlStore, "a1", "The user dog is Milo")
	manual, err := sqlStore.CreateAgentMemory(ctx, "a1", "Manual fact", 256)
	if err != nil {
		t.Fatalf("seed manual: %v", err)
	}
	reply := `{"operations":[
		{"type":"update","memoryId":"` + manual.ID + `","text":"Rewritten manual"},
		{"type":"add","text":"The user dog is Milo","inclusion":"searchable"}
	]}`
	capture := &memoryChangesApplyCapture{}
	var changed []string
	job := memoryChangesApplyJob(t, sqlStore, sqlStore, reply, capture, &changed)
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)

	if len(capture.calls) != 0 {
		t.Fatalf("OnMemoryChanges calls = %d (%+v), want 0", len(capture.calls), capture.calls)
	}
	if len(changed) != 0 {
		t.Fatalf("OnMemoriesChanged = %v, want none", changed)
	}
}

// memoryChangesApplyErrStore fails updates for one memory id.
type memoryChangesApplyErrStore struct {
	AgentMemoryStoreIface
	failUpdateID string
}

func (s *memoryChangesApplyErrStore) UpdateAgentMemory(ctx context.Context, agentID, memoryID, text string) (AgentMemory, error) {
	if memoryID == s.failUpdateID {
		return AgentMemory{}, errors.New("boom update")
	}
	return s.AgentMemoryStoreIface.UpdateAgentMemory(ctx, agentID, memoryID, text)
}

// TestMemoryChangesApplyStoreErrorNotChanged: a store error after
// the guard passed records notChanged with the previous text (this
// host's analogue of Bun's refused commit), so the stamp carries
// the "not changed because another thread changed it first"
// variant instead of hiding the refusal.
func TestMemoryChangesApplyStoreErrorNotChanged(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	target := seedAutomaticMemory(t, sqlStore, "a1", "The user likes green tea")
	memories := &memoryChangesApplyErrStore{AgentMemoryStoreIface: sqlStore, failUpdateID: target.ID}

	reply := `{"operations":[{"type":"update","memoryId":"` + target.ID + `","text":"The user prefers oolong tea"}]}`
	capture := &memoryChangesApplyCapture{}
	var changed []string
	job := memoryChangesApplyJob(t, sqlStore, memories, reply, capture, &changed)
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)

	if len(capture.calls) != 1 {
		t.Fatalf("OnMemoryChanges calls = %d, want 1", len(capture.calls))
	}
	changes := capture.calls[0].changes
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want one notChanged", changes)
	}
	if changes[0].MemoryID != target.ID || changes[0].Action != "notChanged" || changes[0].Text != "The user likes green tea" {
		t.Fatalf("notChanged = %+v", changes[0])
	}
	if text := FeedbackFinalMemoryChangesText(changes); !strings.Contains(text, "not changed because another thread changed it first") {
		t.Fatalf("stamp text = %q", text)
	}
	if len(changed) != 0 {
		t.Fatalf("OnMemoriesChanged = %v, want none (nothing committed)", changed)
	}
}

// TestMemoryChangesApplyProjectionAndAnnounce: a malformed stamp
// row stays hidden (never partial), and with the writer plus the
// projection certification landed the capability announces.
func TestMemoryChangesApplyProjectionAndAnnounce(t *testing.T) {
	malformed := MessageRow{
		MessageID: "turn-1:memory-changes", Author: "system", Status: "completed",
		MessageJSON: `{"id":"turn-1:memory-changes","author":"system","status":"completed","itemType":"memory-changes","text":"Memory: 1 saved.","memoryChanges":[{"memoryId":"mmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmm","action":"saved","text":"x"}]}`,
	}
	if message := projectMessageRow(malformed); message != nil {
		t.Fatalf("malformed stamp projected: %+v", message)
	}

	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{
		MemoryChangesWriter:          sqlStore,
		MemoryChangesProjectionWired: true,
	})
	if !memoryReviewContains(announced, MemoryChangesCapability) {
		t.Fatalf("announced = %v, want %s", announced, MemoryChangesCapability)
	}
	if !feedbackAnnounced(router, MemoryChangesCapability) {
		t.Fatal("memory-changes-v1 not announced with writer + certification")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
