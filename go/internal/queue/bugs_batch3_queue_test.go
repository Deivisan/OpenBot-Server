package queue

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Issue #34: a per-thread reorder that names an id outside the lane
// (or drops a lane delivery, or repeats an id) must be refused with
// ErrQueueOrderStale instead of silently skipping the unknown ids
// and applying a partial order. An entry held by an open edit
// session may be omitted (Bun queue-controls.ts).
func TestValidateThreadReorderRefusesStaleOrders(t *testing.T) {
	editID := "e1"
	held := threadEntry("held", "th-a")
	held.Editing = true
	held.EditID = &editID
	held.EditStartedAt = time.Now()
	expired := threadEntry("expired", "th-a")
	expired.Editing = true
	expired.EditID = &editID
	expired.EditStartedAt = time.Now().Add(-QueueEditHold - time.Minute)

	base := []Entry{
		threadEntry("a1", "th-a"),
		threadEntry("b1", "th-b"),
		threadEntry("a2", "th-a"),
		held,
	}
	cases := []struct {
		name string
		ids  []string
		want error
	}{
		{"full lane reorder", []string{"a2", "a1", "held"}, nil},
		{"held may be omitted", []string{"a2", "a1"}, nil},
		{"unknown id", []string{"a2", "a1", "nope"}, ErrQueueOrderStale},
		{"id from another thread", []string{"a2", "a1", "b1"}, ErrQueueOrderStale},
		{"lane id dropped", []string{"a2", "held"}, ErrQueueOrderStale},
		{"duplicated id", []string{"a1", "a1", "a2", "held"}, ErrQueueOrderStale},
		{"empty request on a live lane", nil, ErrQueueOrderStale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateThreadReorder(base, "th-a", tc.ids)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidateThreadReorder(%v) = %v, want %v", tc.ids, err, tc.want)
			}
		})
	}

	// An expired edit hold no longer protects the omission: the
	// delivery is a normal lane member again.
	withExpired := append(append([]Entry{}, base...), expired)
	if err := ValidateThreadReorder(withExpired, "th-a", []string{"a2", "a1", "held"}); !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("expired hold omitted = %v, want ErrQueueOrderStale", err)
	}
	if err := ValidateThreadReorder(withExpired, "th-a", []string{"a2", "a1", "held", "expired"}); err != nil {
		t.Fatalf("expired hold named = %v, want nil", err)
	}

	// An empty lane refuses any id and accepts an empty request.
	if err := ValidateThreadReorder(base, "th-none", []string{"a1"}); !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("empty lane with ids = %v, want ErrQueueOrderStale", err)
	}
	if err := ValidateThreadReorder(base, "th-none", nil); err != nil {
		t.Fatalf("empty lane empty request = %v, want nil", err)
	}
}

// The strict reorder is atomic: a refused request leaves the order
// untouched, a valid one permutes only its thread's slots.
func TestReorderThreadQueueStrictIsAtomic(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", threadEntry("a1", "th-a"))
	rt.Enqueue(ctx, "a1", threadEntry("b1", "th-b"))
	rt.Enqueue(ctx, "a1", threadEntry("a2", "th-a"))

	if err := rt.ReorderThreadQueueForThreadStrict(ctx, "a1", "th-a", []string{"a2", "ghost"}); !errors.Is(err, ErrQueueOrderStale) {
		t.Fatalf("stale reorder = %v, want ErrQueueOrderStale", err)
	}
	assertOrder(t, rt, ctx, []string{"a1", "b1", "a2"})

	if err := rt.ReorderThreadQueueForThreadStrict(ctx, "a1", "th-a", []string{"a2", "a1"}); err != nil {
		t.Fatalf("valid reorder = %v, want nil", err)
	}
	assertOrder(t, rt, ctx, []string{"a2", "b1", "a1"})
}

func assertOrder(t *testing.T, rt *Runtime, ctx context.Context, want []string) {
	t.Helper()
	got := deliveryIDs(rt.Snapshot(ctx, "a1").Deliveries)
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// Issue #32 (queue half): EnqueueRunning registers an already-running
// delivery that resolves by id, counts only queued entries for its
// position (Bun numbering), and never becomes a runnable head.
func TestEnqueueRunningResolvesAndCountsQueuedOnly(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", threadEntry("q1", "th1"))
	running := threadEntry("run1", "th1")
	if pos := rt.EnqueueRunning(ctx, "a1", running); pos != 2 {
		t.Fatalf("first running position = %d, want 2 (one queued ahead)", pos)
	}
	if pos := rt.EnqueueRunning(ctx, "a1", threadEntry("run2", "th1")); pos != 2 {
		t.Fatalf("second running position = %d, want 2 (running entries hold no queued slot)", pos)
	}
	entry, ok := rt.Get(ctx, "a1", "run1")
	if !ok || entry.Status != StatusRunning {
		t.Fatalf("Get(run1) = %+v, %v; want a running entry", entry, ok)
	}
	if _, ok := rt.PeekHead(ctx, "a1"); !ok {
		t.Fatal("PeekHead = false, want the queued head q1 (running entries are never runnable)")
	}
	rt.Finish(ctx, "a1", "run1")
	if _, ok := rt.Get(ctx, "a1", "run1"); ok {
		t.Fatal("finished running entry still resolves, want gone")
	}
}
