package turns

import (
	"context"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// queueChangedRecorder records the snapshots the driver hands to the
// queue hooks' OnQueueChanged, in order.
type queueChangedRecorder struct {
	mu     sync.Mutex
	events []queue.Snapshot
}

func (r *queueChangedRecorder) hooks(agentID string) queue.Hooks {
	return queue.Hooks{OnQueueChanged: func(ctx context.Context, id string, snap queue.Snapshot) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, snap)
	}}
}

func (r *queueChangedRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func (r *queueChangedRecorder) last() queue.Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) == 0 {
		return queue.Snapshot{}
	}
	return r.events[len(r.events)-1]
}

// TestDriverEmitsQueueChangedOnMutations: every driver queue mutation
// hands exactly one fresh snapshot to the hooks (the daemon turns it
// into the queue-changed bridge event); actions that leave the
// snapshot unchanged emit nothing.
func TestDriverEmitsQueueChangedOnMutations(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	rec := &queueChangedRecorder{}
	d.AttachQueue(rt, rec.hooks)

	// Direct runtime enqueues are not driver mutations: no event.
	e1 := queue.NewEntry("d-1", "m-1", "first", nil)
	e1.ThreadID = "th1"
	e2 := queue.NewEntry("d-2", "m-2", "second", nil)
	e2.ThreadID = "th1"
	rt.Enqueue(ctx, "a1", e1)
	rt.Enqueue(ctx, "a1", e2)
	if rec.count() != 0 {
		t.Fatalf("events after direct enqueue = %d, want 0", rec.count())
	}

	// Reorder: one event, new order.
	if err := d.QueueReorder(ctx, "a1", "th1", []string{"d-2", "d-1"}); err != nil {
		t.Fatalf("QueueReorder: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("events after reorder = %d, want 1", rec.count())
	}
	if snap := rec.last(); len(snap.Deliveries) != 2 || snap.Deliveries[0].ID != "d-2" || snap.Deliveries[1].ID != "d-1" {
		t.Fatalf("snapshot after reorder = %+v, want [d-2 d-1]", snap.Deliveries)
	}
	if snap := rec.last(); snap.AgentID != "a1" || snap.BotID != "a1" {
		t.Fatalf("snapshot agent = %q/%q, want a1/a1", snap.AgentID, snap.BotID)
	}

	// Update: one event with the new text; a rejected update: none.
	if err := d.QueueUpdate(ctx, "a1", "d-1", "edited", nil, nil); err != nil {
		t.Fatalf("QueueUpdate: %v", err)
	}
	if rec.count() != 2 {
		t.Fatalf("events after update = %d, want 2", rec.count())
	}
	if snap := rec.last(); snap.Deliveries[1].Text != "edited" {
		t.Fatalf("snapshot after update = %+v, want d-1 edited", snap.Deliveries)
	}
	if err := d.QueueUpdate(ctx, "a1", "nope", "x", nil, nil); err == nil {
		t.Error("unknown delivery update: want an error")
	}
	if rec.count() != 2 {
		t.Fatalf("events after rejected update = %d, want 2", rec.count())
	}

	// Edit begin: one event with editing set; retain: none (the
	// snapshot does not change — only draft claims do).
	editReq := func(action teamapi.QueueEditAction, deliveryID, editID, text string, keep, drafts []string) teamapi.QueueEditRequest {
		return teamapi.QueueEditRequest{Action: action, DeliveryID: deliveryID, EditID: editID, Text: text, KeepAttachmentIDs: keep, AttachmentDraftIDs: drafts}
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-1", "e1", "", nil, nil)); err != nil {
		t.Fatalf("edit begin: %v", err)
	}
	if rec.count() != 3 {
		t.Fatalf("events after edit begin = %d, want 3", rec.count())
	}
	if snap := rec.last(); !snap.Deliveries[1].Editing {
		t.Fatalf("snapshot after begin = %+v, want d-1 editing", snap.Deliveries)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditRetain, "d-1", "e1", "", nil, nil)); err != nil {
		t.Fatalf("edit retain: %v", err)
	}
	if rec.count() != 3 {
		t.Fatalf("events after edit retain = %d, want 3", rec.count())
	}

	// Edit save: one event with the new text and editing cleared.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "saved", nil, nil)); err != nil {
		t.Fatalf("edit save: %v", err)
	}
	if rec.count() != 4 {
		t.Fatalf("events after edit save = %d, want 4", rec.count())
	}
	if snap := rec.last(); snap.Deliveries[1].Text != "saved" || snap.Deliveries[1].Editing {
		t.Fatalf("snapshot after save = %+v, want d-1 saved, not editing", snap.Deliveries)
	}
	// The finished-edit replay of the same save emits nothing.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditSave, "d-1", "e1", "saved", nil, nil)); err != nil {
		t.Fatalf("edit save replay: %v", err)
	}
	if rec.count() != 4 {
		t.Fatalf("events after edit replay = %d, want 4", rec.count())
	}

	// A second session: begin then cancel, one event each.
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditBegin, "d-2", "e2", "", nil, nil)); err != nil {
		t.Fatalf("second edit begin: %v", err)
	}
	if _, err := d.QueueEdit(ctx, "a1", editReq(teamapi.QueueEditCancel, "d-2", "e2", "", nil, nil)); err != nil {
		t.Fatalf("edit cancel: %v", err)
	}
	if rec.count() != 6 {
		t.Fatalf("events after begin+cancel = %d, want 6", rec.count())
	}
	if snap := rec.last(); snap.Deliveries[0].Editing {
		t.Fatalf("snapshot after cancel = %+v, want d-2 not editing", snap.Deliveries)
	}

	// Promote: one event with the delivery gone; an unknown promote:
	// none.
	if _, err := d.PromoteQueued(ctx, "a1", "d-2"); err != nil {
		t.Fatalf("PromoteQueued: %v", err)
	}
	if rec.count() != 7 {
		t.Fatalf("events after promote = %d, want 7", rec.count())
	}
	if snap := rec.last(); len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d-1" {
		t.Fatalf("snapshot after promote = %+v, want only d-1", snap.Deliveries)
	}
	if _, err := d.PromoteQueued(ctx, "a1", "nope"); err == nil {
		t.Error("unknown promote: want an error")
	}
	if rec.count() != 7 {
		t.Fatalf("events after rejected promote = %d, want 7", rec.count())
	}
}

// TestEnqueueSendEmitsQueueChanged: a busy send enqueues through the
// driver and hands the new delivery to the hooks in one event.
func TestEnqueueSendEmitsQueueChanged(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	rec := &queueChangedRecorder{}
	d.AttachQueue(rt, rec.hooks)

	// A hanging turn holds the agent slot; the hooks factory returns
	// no Runner, so EnsureQueueWorker is a no-op and the delivery
	// stays put for the assertions.
	if _, err := d.StartTurn(ctx, "a1", "th1", "busy work"); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	taskID, _, err := s.CreateTask(ctx, "a1", "queued task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := d.SendTask(ctx, "a1", taskID, "hello behind", ""); err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("events after busy send = %d, want 1", rec.count())
	}
	snap := rec.last()
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].Text != "hello behind" || snap.Deliveries[0].Status != queue.StatusQueued {
		t.Fatalf("snapshot after enqueue = %+v, want one queued 'hello behind'", snap.Deliveries)
	}
	if snap.Deliveries[0].Position == nil || *snap.Deliveries[0].Position != 1 {
		t.Fatalf("position = %v, want 1", snap.Deliveries[0].Position)
	}
}
