package turns

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// TestQueueListByThreadBucketsUnderPublicTaskIDs: the driver
// bucketing maps each entry's thread to its public task id, so
// deliveries queued on two tasks answer under their own tasks.
func TestQueueListByThreadBucketsUnderPublicTaskIDs(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskA, threadA, err := s.CreateTask(ctx, "a1", "task a")
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	taskB, threadB, err := s.CreateTask(ctx, "a1", "task b")
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}
	for _, tc := range []struct{ id, thread string }{
		{"d-a1", threadA}, {"d-b1", threadB}, {"d-a2", threadA},
	} {
		e := queue.NewEntry(tc.id, "m-"+tc.id, "hi "+tc.id, nil)
		e.ThreadID = tc.thread
		rt.Enqueue(ctx, "a1", e)
	}

	out, err := d.queueListByThread(ctx, "a1")
	if err != nil {
		t.Fatalf("queueListByThread: %v", err)
	}
	list, ok := out.(queue.ThreadQueueList)
	if !ok {
		t.Fatalf("queueListByThread = %T, want ThreadQueueList", out)
	}
	if len(list.Threads) != 2 {
		t.Fatalf("buckets = %+v, want 2", list.Threads)
	}
	byTask := map[string][]string{}
	for _, bucket := range list.Threads {
		ids := []string{}
		for _, delivery := range bucket.Deliveries {
			ids = append(ids, delivery.ID)
		}
		byTask[bucket.TaskID] = ids
	}
	if got := byTask[taskA]; len(got) != 2 || got[0] != "d-a1" || got[1] != "d-a2" {
		t.Fatalf("task A bucket = %v, want [d-a1 d-a2]", got)
	}
	if got := byTask[taskB]; len(got) != 1 || got[0] != "d-b1" {
		t.Fatalf("task B bucket = %v, want [d-b1]", got)
	}
}

// TestQueueReorderByThreadHonorsTaskID: reordering task A's
// deliveries permutes only A's entries; B's entry keeps its slot.
// An unknown task keeps the 404 contract.
func TestQueueReorderByThreadHonorsTaskID(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	taskA, threadA, err := s.CreateTask(ctx, "a1", "task a")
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

	if err := d.queueReorderByThread(ctx, "a1", taskA, []string{"a2", "a1"}); err != nil {
		t.Fatalf("queueReorderByThread: %v", err)
	}
	snap := rt.Snapshot(ctx, "a1")
	want := []string{"a2", "b1", "a1"}
	if len(snap.Deliveries) != len(want) {
		t.Fatalf("order = %+v, want %v", snap.Deliveries, want)
	}
	for i, delivery := range snap.Deliveries {
		if delivery.ID != want[i] {
			t.Fatalf("order[%d] = %q, want %q (full: %+v)", i, delivery.ID, want[i], snap.Deliveries)
		}
	}

	if err := d.queueReorderByThread(ctx, "a1", "no-such-task", []string{"a1"}); err != ErrTaskNotFound {
		t.Fatalf("unknown task err = %v, want ErrTaskNotFound", err)
	}
	if err := d.queueReorderByThread(ctx, "no-such-agent", taskA, []string{"a1"}); err != ErrAgentNotFound {
		t.Fatalf("unknown agent err = %v, want ErrAgentNotFound", err)
	}
}
