package turns

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Issue #35 (helper half): the live registry finds the turn the
// thread is running even when ThreadMeta has no active turn yet (the
// beginTurn → runTurn SetActiveTurn window), and never offers
// another thread's turn.
func TestLiveTurnForThreadFindsWindowTurn(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()

	turnID, err := d.StartTurn(ctx, "a1", "th1", "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	rec := d.liveTurnForThread("a1", "th1", nil)
	if rec == nil || rec.id != turnID {
		t.Fatalf("liveTurnForThread = %+v, want the running turn %s", rec, turnID)
	}
	if got := d.liveTurnForThread("a1", "th-other", nil); got != nil {
		t.Fatalf("liveTurnForThread(other thread) = %+v, want nil", got)
	}
	if got := d.liveTurnForThread("a-other", "th1", nil); got != nil {
		t.Fatalf("liveTurnForThread(other agent) = %+v, want nil", got)
	}

	if !d.stopTaskTurn("a1", "th1", nil) {
		t.Fatal("stopTaskTurn = false, want the window turn interrupted")
	}
	result, err := d.Wait(ctx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
	if got := d.liveTurnForThread("a1", "th1", nil); got != nil {
		t.Fatalf("liveTurnForThread after finish = %+v, want nil", got)
	}
}

// Issue #35 (route half, passes once StopTask calls stopTaskTurn):
// a stop that lands before runTurn persists the active turn still
// interrupts the turn instead of answering {} with it running.
func TestStopTaskInterruptsTurnBeforeActiveTurnPersists(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()

	taskID, threadID, err := s.CreateTask(ctx, "a1", "window task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	turnID, err := d.StartTurn(ctx, "a1", threadID, "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	// Simulate the window: the persisted active turn is not visible
	// yet even though the turn is registered and running.
	if err := s.SetActiveTurn(ctx, threadID, nil); err != nil {
		t.Fatalf("SetActiveTurn(nil): %v", err)
	}
	if err := d.StopTask(ctx, "a1", taskID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := d.Wait(waitCtx, "a1", turnID)
	if err != nil {
		t.Fatalf("Wait: %v (turn still running after stop?)", err)
	}
	if result.Status != StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", result.Status)
	}
}

// Issue #32 (helper half): registering an idle turn's delivery makes
// the receipt id resolvable in the queue while the turn runs, and
// finishing removes it again.
func TestRegisterIdleDeliveryResolvesDuringTurn(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	turnID, err := d.StartTurn(ctx, "a1", "th1", "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	deliveryID := d.turnDeliveryID(turnID)
	if deliveryID == "" {
		t.Fatal("turnDeliveryID = \"\", want the record's delivery id")
	}
	position, registered := d.registerIdleDelivery(ctx, "a1", "th1", turnID, deliveryID, "busy work")
	if !registered || position != 1 {
		t.Fatalf("registerIdleDelivery = (%d, %v), want (1, true)", position, registered)
	}
	entry, ok := rt.Get(ctx, "a1", deliveryID)
	if !ok {
		t.Fatal("registered delivery does not resolve in the queue")
	}
	if entry.Status != queue.StatusRunning || entry.ThreadID != "th1" || entry.MessageID != turnID {
		t.Fatalf("entry = %+v, want running on th1 with messageId = turn id", entry)
	}
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != deliveryID {
		t.Fatalf("snapshot = %+v, want the one registered delivery", snap.Deliveries)
	}

	d.finishIdleDelivery(ctx, "a1", deliveryID, registered)
	if _, ok := rt.Get(ctx, "a1", deliveryID); ok {
		t.Fatal("finished idle delivery still resolves, want gone")
	}
	if !d.Interrupt("a1") {
		t.Fatal("Interrupt = false, want the hanging turn interrupted for cleanup")
	}
}

// Issue #32 (route half, passes once SendTask registers the idle
// delivery): the receipt position counts the deliveries already
// queued ahead of the finished turn instead of the hardcoded 1, and
// the line keeps only the genuinely queued entry afterwards.
func TestSendTaskIdleReceiptCountsQueuedAhead(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskID, threadID, err := s.CreateTask(ctx, "a1", "idle task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	ahead := queue.NewEntry("d-ahead", "m-ahead", "queued ahead", nil)
	ahead.ThreadID = threadID
	rt.Enqueue(ctx, "a1", ahead)

	receipt, err := d.SendTask(ctx, "a1", taskID, "follow up", "")
	if err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	deliveries, _ := receipt["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != StatusCompleted {
		t.Fatalf("delivery = %+v, want status completed", delivery)
	}
	if delivery["position"] != 2 {
		t.Fatalf("delivery = %+v, want position 2 (one queued ahead)", delivery)
	}
	if id, _ := delivery["id"].(string); id == "" || id == "d-ahead" {
		t.Fatalf("delivery id = %q, want the idle turn's own registered id", id)
	}
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].ID != "d-ahead" {
		t.Fatalf("snapshot after send = %+v, want only the queued-ahead entry", snap.Deliveries)
	}
}

// Issue #34 (driver half): the strict per-thread reorder refuses
// unknown/dropped ids with the 409 sentinel and moves nothing; a
// full-lane reorder applies inside the thread's slots.
func TestQueueReorderStrictForThreadRefusesStale(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	_, threadA, err := s.CreateTask(ctx, "a1", "task a")
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	_, threadB, err := s.CreateTask(ctx, "a1", "task b")
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}
	for _, tc := range []struct{ id, thread string }{
		{"a1", threadA}, {"b1", threadB}, {"a2", threadA},
	} {
		e := queue.NewEntry(tc.id, "m-"+tc.id, "hi "+tc.id, nil)
		e.ThreadID = tc.thread
		rt.Enqueue(ctx, "a1", e)
	}

	err = d.queueReorderStrictForThread(ctx, "a1", threadA, []string{"a2", "ghost"})
	if !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("unknown-id reorder err = %v, want ErrQueueOrderStale", err)
	}
	assertQueueOrder(t, rt, ctx, []string{"a1", "b1", "a2"})

	if err := d.queueReorderStrictForThread(ctx, "a1", threadA, []string{"a2"}); !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("dropped-id reorder err = %v, want ErrQueueOrderStale", err)
	}
	assertQueueOrder(t, rt, ctx, []string{"a1", "b1", "a2"})

	if err := d.queueReorderStrictForThread(ctx, "a1", threadA, []string{"a2", "a1"}); err != nil {
		t.Fatalf("full-lane reorder = %v, want nil", err)
	}
	assertQueueOrder(t, rt, ctx, []string{"a2", "b1", "a1"})
}

func assertQueueOrder(t *testing.T, rt *queue.Runtime, ctx context.Context, want []string) {
	t.Helper()
	snap := rt.Snapshot(ctx, "a1")
	if len(snap.Deliveries) != len(want) {
		t.Fatalf("order = %+v, want %v", snap.Deliveries, want)
	}
	for i, delivery := range snap.Deliveries {
		if delivery.ID != want[i] {
			t.Fatalf("order[%d] = %q, want %q (full: %+v)", i, delivery.ID, want[i], snap.Deliveries)
		}
	}
}

// Issue #34 (route half, passes once QueueReorder goes through the
// strict form): the public driver method refuses a stale order.
func TestQueueReorderRefusesUnknownID(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskID, threadID, err := s.CreateTask(ctx, "a1", "task a")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	e := queue.NewEntry("d-1", "m-d-1", "hi", nil)
	e.ThreadID = threadID
	rt.Enqueue(ctx, "a1", e)

	err = d.QueueReorder(ctx, "a1", taskID, []string{"d-1", "ghost"})
	if !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("QueueReorder err = %v, want ErrQueueOrderStale", err)
	}
	assertQueueOrder(t, rt, ctx, []string{"d-1"})
}
