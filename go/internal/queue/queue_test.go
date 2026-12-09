package queue

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func testEntry(id string) Entry {
	return NewEntry(id, "m-"+id, "hi "+id, nil)
}

func TestEnqueueSnapshotPositions(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.Enqueue(ctx, "a1", testEntry("d2"))
	rt.Enqueue(ctx, "a1", testEntry("d3"))

	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 3 {
		t.Fatalf("want 3 deliveries, got %d", len(snap.Deliveries))
	}
	for i, d := range snap.Deliveries {
		if d.Position == nil || *d.Position != i+1 {
			t.Fatalf("delivery %d: want position %d, got %v", i, i+1, d.Position)
		}
		if d.Status != StatusQueued {
			t.Fatalf("delivery %d: want status queued, got %s", i, d.Status)
		}
		if d.RecipientAgentID != "a1" || d.RecipientBotID != "a1" {
			t.Fatalf("delivery %d: recipient keys wrong: %+v", i, d)
		}
		if d.Sender.Kind != "user" {
			t.Fatalf("delivery %d: sender kind want user, got %s", i, d.Sender.Kind)
		}
		if d.Error != nil {
			t.Fatalf("delivery %d: error must be null", i)
		}
		if d.TurnID != nil {
			t.Fatalf("delivery %d: turnId must be null", i)
		}
	}

	// A running head has no position and does not consume a slot.
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}
	snap = rt.Snapshot(ctx, "a1")
	if snap.Deliveries[0].Position != nil {
		t.Fatalf("running head: position must be null, got %v", snap.Deliveries[0].Position)
	}
	if got := *snap.Deliveries[1].Position; got != 1 {
		t.Fatalf("second delivery: want position 1, got %d", got)
	}
	if got := *snap.Deliveries[2].Position; got != 2 {
		t.Fatalf("third delivery: want position 2, got %d", got)
	}

	// An unknown agent snapshots empty.
	if snap := rt.Snapshot(ctx, "nobody"); len(snap.Deliveries) != 0 {
		t.Fatalf("unknown agent: want empty deliveries, got %d", len(snap.Deliveries))
	}
}

func TestReorderKeepsRunningHeadAndUnnamedOrder(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	for _, id := range []string{"d1", "d2", "d3", "d4"} {
		rt.Enqueue(ctx, "a1", testEntry(id))
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}

	rt.Reorder(ctx, "a1", []string{"d4", "d2"})
	snap := rt.Snapshot(ctx, "a1")
	ids := []string{}
	for _, d := range snap.Deliveries {
		ids = append(ids, d.ID)
	}
	want := []string{"d1", "d4", "d2", "d3"}
	if len(ids) != len(want) {
		t.Fatalf("want order %v, got %v", want, ids)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("want order %v, got %v", want, ids)
		}
	}
	// Unknown ids in the reorder list are ignored.
	rt.Reorder(ctx, "a1", []string{"nope"})
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[1].ID != "d4" {
		t.Fatalf("unknown reorder id must not change order: %+v", snap.Deliveries)
	}
}

func TestSteerMovesToFrontOfQueuedLine(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	for _, id := range []string{"d1", "d2", "d3"} {
		rt.Enqueue(ctx, "a1", testEntry(id))
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}
	if !rt.Steer(ctx, "a1", "d3") {
		t.Fatal("steer d3")
	}
	snap := rt.Snapshot(ctx, "a1")
	ids := []string{snap.Deliveries[0].ID, snap.Deliveries[1].ID, snap.Deliveries[2].ID}
	if want := []string{"d1", "d3", "d2"}; ids[0] != want[0] || ids[1] != want[1] || ids[2] != want[2] {
		t.Fatalf("want order %v, got %v", want, ids)
	}
	// Steering a running entry or an unknown one is a no-op.
	if rt.Steer(ctx, "a1", "d1") {
		t.Fatal("steering a running entry must fail")
	}
	if rt.Steer(ctx, "a1", "nope") {
		t.Fatal("steering an unknown entry must fail")
	}
}

func TestEditSessionBlocksRunning(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))

	// The worker peeks the head, then the app opens an edit session
	// before the worker marks it running. MarkRunning must refuse,
	// otherwise the entry turns running under the app's edit and
	// edit_save answers 404 for an edit the user already made.
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("edit begin")
	}
	if rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("edited entry must not run")
	}
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[0].Status != StatusQueued {
		t.Fatalf("edited entry must stay queued, got %s", snap.Deliveries[0].Status)
	}
	if !rt.Snapshot(ctx, "a1").Deliveries[0].Editing {
		t.Fatal("snapshot must flag the edit session")
	}

	// The edit completes, then the entry is runnable again.
	if !rt.EditSave(ctx, "a1", "d1", "e1", "edited", nil, nil, nil) {
		t.Fatal("edit save")
	}
	if got, _ := rt.Get(ctx, "a1", "d1"); got.Text != "edited" {
		t.Fatalf("edit save must apply the text, got %q", got.Text)
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("edited entry must run after save")
	}
	rt.Finish(ctx, "a1", "d1")
}

func TestEditCancelNeedsMatchingID(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	if !rt.EditBegin(ctx, "a1", "d1", "e1") {
		t.Fatal("edit begin")
	}
	if rt.EditCancel(ctx, "a1", "d1", "other") {
		t.Fatal("cancel with a stale edit id must fail")
	}
	if !rt.EditCancel(ctx, "a1", "d1", "e1") {
		t.Fatal("cancel with the matching edit id")
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("entry must run after cancel")
	}
}

func TestStaleWorkerReclaimOnlyOwnEpoch(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	epoch, ok := rt.ClaimWorker(ctx, "a1")
	if !ok {
		t.Fatal("first claim")
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running")
	}

	// Stale note from a *previous* worker: the slot stays with us.
	rt.NoteStaleWorker("a1", epoch-1, "d1")
	if _, ok := rt.ClaimWorker(ctx, "a1"); ok {
		t.Fatal("slot still held by the live worker")
	}
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[0].Status != StatusRunning {
		t.Fatalf("entry must stay running, got %s", snap.Deliveries[0].Status)
	}

	// Our own note: the running entry goes back to queued and the next
	// claim gets a new epoch.
	rt.NoteStaleWorker("a1", epoch, "d1")
	next, ok := rt.ClaimWorker(ctx, "a1")
	if !ok {
		t.Fatal("reclaimed slot")
	}
	if next == epoch {
		t.Fatal("a reclaim must mint a new epoch")
	}
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[0].Status != StatusQueued {
		t.Fatalf("entry must be queued again, got %s", snap.Deliveries[0].Status)
	}
	rt.Finish(ctx, "a1", "d1")
	if rt.ReleaseWorker(ctx, "a1") {
		t.Fatal("no work left: release must report false")
	}
}

func TestCancelRemovesOnlyQueued(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.Enqueue(ctx, "a1", testEntry("d2"))
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}
	if rt.Cancel(ctx, "a1", "d1") {
		t.Fatal("cancelling a running entry must fail")
	}
	if !rt.Cancel(ctx, "a1", "d2") {
		t.Fatal("cancelling a queued entry")
	}
	if rt.Cancel(ctx, "a1", "d2") {
		t.Fatal("cancelling twice must fail")
	}
	if snap := rt.Snapshot(ctx, "a1"); len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d1" {
		t.Fatalf("want only d1 left: %+v", snap.Deliveries)
	}
}

func TestTakeForPromotionAndRestore(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))

	entry, removed, err := rt.TakeForPromotion(ctx, "a1", "d1")
	if err != nil || !removed {
		t.Fatalf("take for promotion: removed=%v err=%v", removed, err)
	}
	if entry.ID != "d1" || entry.Text != "hi d1" {
		t.Fatalf("wrong entry taken: %+v", entry)
	}
	if _, ok := rt.Get(ctx, "a1", "d1"); ok {
		t.Fatal("taken entry must be out of the line")
	}
	if _, _, err := rt.TakeForPromotion(ctx, "a1", "d1"); err != ErrDeliveryNotFound {
		t.Fatalf("unknown delivery: want ErrDeliveryNotFound, got %v", err)
	}

	// Task creation failed: the entry goes back to the end of the line.
	if pos := rt.Restore(ctx, "a1", entry); pos != 1 {
		t.Fatalf("restored entry: want position 1, got %d", pos)
	}
	if snap := rt.Snapshot(ctx, "a1"); len(snap.Deliveries) != 1 || snap.Deliveries[0].Status != StatusQueued {
		t.Fatalf("restored entry must wait again: %+v", snap.Deliveries)
	}

	// A running entry is returned but left in place.
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}
	if _, removed, err := rt.TakeForPromotion(ctx, "a1", "d1"); err != nil || removed {
		t.Fatalf("running entry: removed=%v err=%v", removed, err)
	}
	if _, ok := rt.Get(ctx, "a1", "d1"); !ok {
		t.Fatal("running entry must stay in the line")
	}
}

func TestUpdateAppliesTextAndAttachments(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	entry := testEntry("d1")
	entry.Attachments = []json.RawMessage{
		json.RawMessage(`{"id":"att-1","name":"a.txt"}`),
		json.RawMessage(`{"id":"att-2","name":"b.txt"}`),
	}
	entry.AttachmentDraftIDs = []string{"att-1", "att-2"}
	entry.Body = json.RawMessage(`{"text":"hi d1","timeout_s":30}`)
	rt.Enqueue(ctx, "a1", entry)

	keep := []string{"att-2"}
	text := "updated"
	if !rt.Update(ctx, "a1", "d1", UpdateSpec{
		Text:              &text,
		KeepAttachmentIDs: &keep,
		NewSummaries:      []json.RawMessage{json.RawMessage(`{"id":"att-3","name":"c.txt"}`)},
		NewDraftIDs:       []string{"att-3"},
	}) {
		t.Fatal("update")
	}
	got, _ := rt.Get(ctx, "a1", "d1")
	if got.Text != "updated" {
		t.Fatalf("want text updated, got %q", got.Text)
	}
	if len(got.Attachments) != 2 {
		t.Fatalf("want 2 attachments (kept att-2 + new att-3), got %d", len(got.Attachments))
	}
	if len(got.AttachmentDraftIDs) != 2 || got.AttachmentDraftIDs[0] != "att-2" || got.AttachmentDraftIDs[1] != "att-3" {
		t.Fatalf("wrong draft ids: %v", got.AttachmentDraftIDs)
	}
	// The replay body keeps the per-turn timeout and the new text.
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if body["text"] != "updated" || body["timeout_s"] != float64(30) {
		t.Fatalf("body must keep timeout and new text: %v", body)
	}
	// Updating an unknown or running entry fails.
	if rt.Update(ctx, "a1", "nope", UpdateSpec{Text: &text}) {
		t.Fatal("updating an unknown entry must fail")
	}
}

func TestListThreadQueueShape(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.Enqueue(ctx, "a1", testEntry("d2"))

	list := rt.ListThreadQueue(ctx, "a1", "th1")
	if list.AgentID != "a1" {
		t.Fatalf("want agentId a1, got %s", list.AgentID)
	}
	if len(list.Threads) != 1 {
		t.Fatalf("want 1 thread, got %d", len(list.Threads))
	}
	if list.Threads[0].TaskID != "th1" {
		t.Fatalf("want taskId th1, got %s", list.Threads[0].TaskID)
	}
	if len(list.Threads[0].Deliveries) != 2 {
		t.Fatalf("want 2 deliveries, got %d", len(list.Threads[0].Deliveries))
	}

	// No thread id known: the task id falls back to the agent id.
	if list := rt.ListThreadQueue(ctx, "a1", ""); list.Threads[0].TaskID != "a1" {
		t.Fatalf("want taskId fallback to agent id, got %s", list.Threads[0].TaskID)
	}

	// Reorder answers the empty object.
	if got := rt.ReorderThreadQueue(ctx, "a1", []string{"d2", "d1"}); len(got) != 0 {
		t.Fatalf("reorder must answer {}, got %v", got)
	}
	if snap := rt.Snapshot(ctx, "a1"); snap.Deliveries[0].ID != "d2" {
		t.Fatalf("reorder must apply: %+v", snap.Deliveries)
	}
}

func TestListActiveQueuesOmitsEmptyAndOverLimit(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	for i := 0; i < 201; i++ {
		rt.Enqueue(ctx, "a2", testEntry("d2-"+strconv.Itoa(i)))
	}

	list := rt.ListActiveQueues(ctx, nil)
	if len(list.Queues) != 1 || list.Queues[0].AgentID != "a1" {
		t.Fatalf("want only a1 listed: %+v", list.Queues)
	}
	if len(list.Omitted) != 1 || list.Omitted[0] != "a2" {
		t.Fatalf("want a2 omitted: %v", list.Omitted)
	}

	// A named agent with nothing waiting is left out, not invented.
	list = rt.ListActiveQueues(ctx, []string{"a1", "empty-agent"})
	if len(list.Queues) != 1 || len(list.Omitted) != 0 {
		t.Fatalf("want only a1: %+v", list)
	}
}

func TestHoldSetClearProject(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))

	if snap := rt.SnapshotWithHold(ctx, "a1"); snap.Hold != nil {
		t.Fatalf("no hold set: snapshot must carry none, got %v", snap.Hold)
	}
	rt.SetRestart("a1", "opencode")
	hold, ok := rt.CurrentHold("a1")
	if !ok || hold["reason"] != "provider-restart" || hold["provider"] != "opencode" {
		t.Fatalf("wrong stored hold: %v %v", hold, ok)
	}
	snap := rt.SnapshotWithHold(ctx, "a1")
	held, ok := snap.Hold.(map[string]any)
	if !ok || held["reason"] != "provider-restart" || held["provider"] != "opencode" {
		t.Fatalf("snapshot must carry the hold: %v", snap.Hold)
	}
	// The plain snapshot never carries it.
	if snap := rt.Snapshot(ctx, "a1"); snap.Hold != nil {
		t.Fatalf("plain snapshot must not carry a hold: %v", snap.Hold)
	}
	rt.ClearHold("a1")
	if snap := rt.SnapshotWithHold(ctx, "a1"); snap.Hold != nil {
		t.Fatalf("cleared hold must be gone: %v", snap.Hold)
	}

	// Provider id rules: lowercase start, [a-z0-9-], at most 64.
	for _, id := range []string{"opencode", "a", "x-1-2", "a" + strings.Repeat("b", 63)} {
		if !IsProviderID(id) {
			t.Fatalf("want provider id %q to be valid", id)
		}
	}
	for _, id := range []string{"", "Opencode", "1abc", "has space", "under_score", "a" + string(make([]byte, 64))} {
		if IsProviderID(id) {
			t.Fatalf("want provider id %q to be invalid", id)
		}
	}
}

func TestIsBusy(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	if rt.IsBusy(ctx, "a1") {
		t.Fatal("empty queue is not busy")
	}
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	if !rt.IsBusy(ctx, "a1") {
		t.Fatal("waiting entry is busy")
	}
	rt.Finish(ctx, "a1", "d1")
	if rt.IsBusy(ctx, "a1") {
		t.Fatal("drained queue is not busy")
	}
}

func TestCancelByThread(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	a1 := testEntry("d1")
	a1.ThreadID = "th-a"
	a2 := testEntry("d2")
	a2.ThreadID = "th-a"
	b1 := testEntry("d3")
	b1.ThreadID = "th-b"
	legacy := testEntry("d4") // recorded before the link: no thread
	rt.Enqueue(ctx, "a1", a1)
	rt.Enqueue(ctx, "a1", a2)
	rt.Enqueue(ctx, "a1", b1)
	rt.Enqueue(ctx, "a1", legacy)
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running d1")
	}

	// Only the queued entry of th-a goes: the running head stays (the
	// caller interrupts it separately) and the other thread plus the
	// unlinked entry are untouched.
	if n := rt.CancelByThread(ctx, "a1", "th-a"); n != 1 {
		t.Fatalf("cancelled = %d, want 1", n)
	}
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 3 {
		t.Fatalf("want 3 deliveries left, got %d", len(snap.Deliveries))
	}
	for _, d := range snap.Deliveries {
		if d.ID == "d2" {
			t.Fatal("d2 (queued, th-a) must be gone")
		}
	}
	if n := rt.CancelByThread(ctx, "a1", ""); n != 0 {
		t.Fatalf("empty thread cancelled = %d, want 0", n)
	}
	if n := rt.CancelByThread(ctx, "a1", "th-nope"); n != 0 {
		t.Fatalf("unknown thread cancelled = %d, want 0", n)
	}
	if n := rt.CancelByThread(ctx, "a1", "th-b"); n != 1 {
		t.Fatalf("cancelled = %d, want 1", n)
	}
	snap = rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 2 {
		t.Fatalf("want 2 deliveries left, got %d", len(snap.Deliveries))
	}
}
