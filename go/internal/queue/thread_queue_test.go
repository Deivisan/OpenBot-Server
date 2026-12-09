package queue

import (
	"context"
	"testing"
)

func threadEntry(id, threadID string) Entry {
	e := testEntry(id)
	e.ThreadID = threadID
	return e
}

func deliveryIDs(deliveries []Delivery) []string {
	ids := make([]string, 0, len(deliveries))
	for _, d := range deliveries {
		ids = append(ids, d.ID)
	}
	return ids
}

// TestListThreadQueueByThreadBucketsPerThread: deliveries land
// under their own thread's bucket (mapped to the public task id),
// positions renumber per bucket, and the threadless legacy entry
// rides the agent-id fallback bucket.
func TestListThreadQueueByThreadBucketsPerThread(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", threadEntry("d-a1", "th-a"))
	rt.Enqueue(ctx, "a1", threadEntry("d-b1", "th-b"))
	rt.Enqueue(ctx, "a1", threadEntry("d-a2", "th-a"))
	rt.Enqueue(ctx, "a1", threadEntry("d-legacy", ""))
	rt.Enqueue(ctx, "a1", threadEntry("d-b2", "th-b"))

	mapped := map[string]string{"th-a": "task-a", "th-b": "task-b", "": "a1"}
	list := rt.ListThreadQueueByThread(ctx, "a1", func(threadID string) string {
		return mapped[threadID]
	})
	if list.AgentID != "a1" {
		t.Fatalf("agentId = %q, want a1", list.AgentID)
	}
	if len(list.Threads) != 3 {
		t.Fatalf("buckets = %+v, want 3 (th-a, th-b, legacy)", list.Threads)
	}
	wantTask := []string{"task-a", "task-b", "a1"}
	wantIDs := [][]string{{"d-a1", "d-a2"}, {"d-b1", "d-b2"}, {"d-legacy"}}
	for i, bucket := range list.Threads {
		if bucket.TaskID != wantTask[i] {
			t.Fatalf("bucket %d taskId = %q, want %q", i, bucket.TaskID, wantTask[i])
		}
		got := deliveryIDs(bucket.Deliveries)
		if len(got) != len(wantIDs[i]) {
			t.Fatalf("bucket %d deliveries = %v, want %v", i, got, wantIDs[i])
		}
		for j, id := range got {
			if id != wantIDs[i][j] {
				t.Fatalf("bucket %d delivery %d = %q, want %q", i, j, id, wantIDs[i][j])
			}
			if bucket.Deliveries[j].Position == nil || *bucket.Deliveries[j].Position != j+1 {
				t.Fatalf("bucket %d delivery %s position = %v, want per-bucket %d",
					i, id, bucket.Deliveries[j].Position, j+1)
			}
		}
	}
}

// TestListThreadQueueByThreadNilMapperAndEmpty: a nil mapper uses
// the thread id as the bucket taskId; an empty queue answers no
// buckets (Bun flatMap over tasks without queue entries).
func TestListThreadQueueByThreadNilMapperAndEmpty(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()

	empty := rt.ListThreadQueueByThread(ctx, "a1", nil)
	if empty.Threads == nil || len(empty.Threads) != 0 {
		t.Fatalf("empty list = %+v, want threads []", empty)
	}

	rt.Enqueue(ctx, "a1", threadEntry("d1", "th1"))
	list := rt.ListThreadQueueByThread(ctx, "a1", nil)
	if len(list.Threads) != 1 || list.Threads[0].TaskID != "th1" {
		t.Fatalf("nil-mapper list = %+v, want one th1 bucket", list)
	}
}

// TestReorderThreadQueueForThreadScopesToThread: reordering one
// thread's deliveries only permutes that thread's slots; the other
// thread's delivery keeps its place in the agent line.
func TestReorderThreadQueueForThreadScopesToThread(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", threadEntry("a1", "th-a"))
	rt.Enqueue(ctx, "a1", threadEntry("b1", "th-b"))
	rt.Enqueue(ctx, "a1", threadEntry("a2", "th-a"))
	rt.Enqueue(ctx, "a1", threadEntry("a3", "th-a"))

	rt.ReorderThreadQueueForThread(ctx, "a1", "th-a", []string{"a3", "a1"})
	got := deliveryIDs(rt.Snapshot(ctx, "a1").Deliveries)
	want := []string{"a3", "b1", "a1", "a2"}
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}

	// An empty thread id reorders nothing.
	rt.ReorderThreadQueueForThread(ctx, "a1", "", []string{"a2"})
	got = deliveryIDs(rt.Snapshot(ctx, "a1").Deliveries)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order after empty-thread reorder = %v, want %v", got, want)
		}
	}
}
