package queue

import (
	"context"
	"testing"
	"time"
)

// TestEditHoldBlocksHeadAndExpires: an open edit session holds the
// head from the worker (Bun QUEUE_EDIT_HOLD_MS), and the hold expires
// 10 minutes after begin — the session id stays set, but the line
// resumes.
func TestEditHoldBlocksHeadAndExpires(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("edit begin")
	}
	if _, ok := rt.PeekHead(ctx, "a1"); ok {
		t.Fatal("held head must not be runnable")
	}
	if rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("held entry must not run")
	}

	// Expire the hold by moving its start 11 minutes back: the entry
	// is runnable again even though the session id is still set.
	entry := testEntry("d1")
	editID := "e1"
	entry.Editing = true
	entry.EditID = &editID
	entry.EditStartedAt = time.Now().Add(-11 * time.Minute)
	rt2 := NewRuntime(nil)
	rt2.Enqueue(ctx, "a1", entry)
	if _, ok := rt2.PeekHead(ctx, "a1"); !ok {
		t.Fatal("expired hold must not block the head")
	}
	if !rt2.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("expired hold must not block running")
	}
}

// TestEditBeginRefreshesHold: a re-begin with the same edit id
// refreshes the hold (Bun beginQueueEdit resets #editHolds).
func TestEditBeginRefreshesHold(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("edit begin")
	}
	got, _ := rt.Get(ctx, "a1", "d1")
	first := got.EditStartedAt
	if first.IsZero() {
		t.Fatal("begin must stamp the hold start")
	}
	// Move the hold back so a refresh is observable, then re-begin.
	rt.mu.Lock()
	rt.queues["a1"].entries[0].EditStartedAt = first.Add(-9 * time.Minute)
	rt.mu.Unlock()
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("re-begin with the same edit id")
	}
	got, _ = rt.Get(ctx, "a1", "d1")
	if !got.EditStartedAt.After(first.Add(-9 * time.Minute)) {
		t.Fatalf("re-begin must refresh the hold start, got %v", got.EditStartedAt)
	}
	if _, ok := rt.PeekHead(ctx, "a1"); ok {
		t.Fatal("refreshed hold must block the head again")
	}
}

// TestWakeAfterEditHold: the wake scheduled at begin resumes the line
// with the last retained drain hooks once the session ends.
func TestWakeAfterEditHold(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	runner := &fakeRunner{}
	hooks := Hooks{Runner: runner}
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	// Retain the hooks by running the worker once (it consumes d1).
	rt.EnsureWorker(ctx, "a1", hooks)
	waitFor(t, 5*time.Second, "d1 to run", func() bool {
		return len(runner.ranIDs()) == 1
	})

	rt.Enqueue(ctx, "a1", testEntry("d2"))
	if !rt.EditBegin(ctx, "a1", "d2", "e1") {
		t.Fatal("edit begin")
	}
	if !rt.EditCancel(ctx, "a1", "d2", "e1") {
		t.Fatal("edit cancel")
	}
	// The wake claims the worker with the retained hooks: d2 runs.
	rt.wakeAfterEditHold("a1")
	waitFor(t, 5*time.Second, "d2 to run after wake", func() bool {
		return len(runner.ranIDs()) == 2
	})
	if got := runner.ranIDs(); got[1] != "d2" {
		t.Fatalf("ran = %v, want [d1 d2]", got)
	}
}

// TestWakeAfterEditHoldWithoutHooks is a no-op, never a panic.
func TestWakeAfterEditHoldWithoutHooks(t *testing.T) {
	rt := NewRuntime(nil)
	rt.Enqueue(context.Background(), "a1", testEntry("d1"))
	rt.wakeAfterEditHold("a1")
}

// TestEditRetainClaimsDrafts: retain claims drafts for the session
// without touching the entry's attachments (Bun parity); the claims
// release on save and on cancel.
func TestEditRetainClaimsDrafts(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("edit begin")
	}
	if !rt.EditRetain(ctx, "a1", "d1", "e1", []string{"n1", "n2"}) {
		t.Fatal("edit retain")
	}
	if owner, ok := rt.RetainedBy("n1"); !ok || owner != "e1" {
		t.Fatalf("RetainedBy(n1) = %q/%v, want e1/true", owner, ok)
	}
	if _, ok := rt.RetainedBy("other"); ok {
		t.Fatal("unclaimed draft must have no owner")
	}
	// The entry's attachments are untouched by a retain.
	got, _ := rt.Get(ctx, "a1", "d1")
	if len(got.Attachments) != 0 || len(got.AttachmentDraftIDs) != 0 {
		t.Fatalf("retain must not touch the entry: %+v", got)
	}
	// A stale edit id cannot retain.
	if rt.EditRetain(ctx, "a1", "d1", "other", []string{"n3"}) {
		t.Fatal("retain with a stale edit id must fail")
	}
	if _, ok := rt.RetainedBy("n3"); ok {
		t.Fatal("failed retain must not claim")
	}
	// Save releases the claims.
	if !rt.EditSave(ctx, "a1", "d1", "e1", "edited", nil, nil, nil) {
		t.Fatal("edit save")
	}
	if _, ok := rt.RetainedBy("n1"); ok {
		t.Fatal("save must release the claims")
	}
	// Cancel releases the claims too.
	rt.Enqueue(ctx, "a1", testEntry("d2"))
	if !rt.EditBegin(ctx, "a1", "d2", "e2") {
		t.Fatal("edit begin d2")
	}
	if !rt.EditRetain(ctx, "a1", "d2", "e2", []string{"n9"}) {
		t.Fatal("edit retain d2")
	}
	if !rt.EditCancel(ctx, "a1", "d2", "e2") {
		t.Fatal("edit cancel")
	}
	if _, ok := rt.RetainedBy("n9"); ok {
		t.Fatal("cancel must release the claims")
	}
}

// TestFinishedEditRecordAndPrune: a finished outcome reads back until
// the delivery leaves the line.
func TestFinishedEditRecordAndPrune(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.RecordFinishedEdit("a1", "d1", "e1", "save", "abc")
	action, hash, ok := rt.FinishedEdit("a1", "d1", "e1")
	if !ok || action != "save" || hash != "abc" {
		t.Fatalf("FinishedEdit = %q/%q/%v, want save/abc/true", action, hash, ok)
	}
	if _, _, ok := rt.FinishedEdit("a1", "d1", "other"); ok {
		t.Fatal("another edit id must have no outcome")
	}
	if _, _, ok := rt.FinishedEdit("a1", "d2", "e1"); ok {
		t.Fatal("another delivery must have no outcome")
	}
	// The delivery finishing prunes the outcome.
	rt.Finish(ctx, "a1", "d1")
	if _, _, ok := rt.FinishedEdit("a1", "d1", "e1"); ok {
		t.Fatal("finish must prune the outcome")
	}
}

// TestSaveHash: the finished-save fingerprint is stable and content
// sensitive (Bun queueSaveHash).
func TestSaveHash(t *testing.T) {
	a := SaveHash("hi", []string{"k1"}, []string{"n1"})
	if a == "" {
		t.Fatal("empty hash")
	}
	if b := SaveHash("hi", []string{"k1"}, []string{"n1"}); b != a {
		t.Fatal("hash must be deterministic")
	}
	if b := SaveHash("hi!", []string{"k1"}, []string{"n1"}); b == a {
		t.Fatal("text must change the hash")
	}
	if b := SaveHash("hi", []string{"k2"}, []string{"n1"}); b == a {
		t.Fatal("keep must change the hash")
	}
	if b := SaveHash("hi", nil, nil); b != SaveHash("hi", []string{}, []string{}) {
		t.Fatal("nil and empty lists must hash the same")
	}
}
