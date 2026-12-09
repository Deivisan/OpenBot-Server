package teamapi

import (
	"context"
	"errors"
	"testing"
)

// Lane sync_barrier: HandleBarrier drains every client's queue (the Bun
// per-client SerialQueue fan-out), while Handle keeps its caller-only
// compatibility shape. All cases run against the in-memory fakes from
// sync_tables_test.go — no network, no store, no real userData.

// syncBarrierUpsertKeys extracts the upsert keys of every changes
// frame in msgs, in order. Barrier frames are ignored by design here;
// tests assert their presence separately.
func syncBarrierUpsertKeys(msgs []SyncServerMessage) []string {
	keys := []string{}
	for _, msg := range msgs {
		if changes, ok := msg.(*SyncChangesMessage); ok {
			for _, upsert := range changes.Upserts {
				keys = append(keys, upsert.Key)
			}
		}
	}
	return keys
}

func syncBarrierCountBarriers(msgs []SyncServerMessage) int {
	count := 0
	for _, msg := range msgs {
		if _, ok := msg.(*SyncBarrierMessage); ok {
			count++
		}
	}
	return count
}

func syncBarrierEqualStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestSyncBarrierHandleBarrierDrainsAllClients(t *testing.T) {
	ctx := context.Background()
	entries := []SyncEntry{{Key: "a1", Value: 1}}
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return entries, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("cA", SyncViewer{MemberID: "mA"})
	hub.OpenClient("cB", SyncViewer{MemberID: "mB"})
	syncSubscribe(t, hub, "cA", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	syncSubscribe(t, hub, "cB", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	// Mutation pending (dirty, not yet flushed — the Bun changed()
	// state a barrier preempts): a1 updated, a2 added.
	entries = []SyncEntry{{Key: "a1", Value: 2}, {Key: "a2", Value: 3}}
	if !hub.markCollection("agents.v1", nil) {
		t.Fatal("markCollection rejected agents.v1")
	}

	// Barrier from cB: cA gets its refresh at barrier time, cB gets its
	// refresh plus the barrier last. Exactly two clients, no duplicates.
	frames, err := hub.HandleBarrier(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "b1"})
	if err != nil {
		t.Fatalf("HandleBarrier: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames clients = %d, want 2 (%v)", len(frames), frames)
	}
	for _, id := range []string{"cA", "cB"} {
		if got := syncBarrierUpsertKeys(frames[id]); !syncBarrierEqualStrings(got, []string{"a1", "a2"}) {
			t.Fatalf("%s upserts = %v, want [a1 a2]", id, got)
		}
	}
	if count := syncBarrierCountBarriers(frames["cA"]); count != 0 {
		t.Fatalf("cA barriers = %d, want 0 (only the caller gets one)", count)
	}
	cB := frames["cB"]
	if len(cB) != 2 || syncBarrierCountBarriers(cB) != 1 {
		t.Fatalf("cB frames = %v, want changes+barrier", cB)
	}
	barrier, ok := cB[len(cB)-1].(*SyncBarrierMessage)
	if !ok || barrier.ID != "b1" {
		t.Fatalf("cB last frame = %+v, want barrier b1", cB[len(cB)-1])
	}

	// Once only: a second barrier with no new mutation delivers nothing
	// new to cA (versions already advanced by the first flush).
	frames, err = hub.HandleBarrier(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "b2"})
	if err != nil {
		t.Fatalf("second HandleBarrier: %v", err)
	}
	if len(frames) != 1 || len(frames["cB"]) != 1 {
		t.Fatalf("second barrier = %v, want only cB's barrier", frames)
	}
	if _, present := frames["cA"]; present {
		t.Fatalf("second barrier redelivered cA frames: %v", frames["cA"])
	}

	// A later mutation still fans out in the other direction: barrier
	// from cA delivers to cB.
	entries = []SyncEntry{{Key: "a1", Value: 4}, {Key: "a2", Value: 3}}
	if !hub.markCollection("agents.v1", nil) {
		t.Fatal("second markCollection rejected agents.v1")
	}
	frames, err = hub.HandleBarrier(ctx, "cA", SyncClientMessage{Type: "sync-barrier", ID: "b3"})
	if err != nil {
		t.Fatalf("third HandleBarrier: %v", err)
	}
	if got := syncBarrierUpsertKeys(frames["cB"]); !syncBarrierEqualStrings(got, []string{"a1"}) {
		t.Fatalf("cB upserts = %v, want [a1]", got)
	}
	if count := syncBarrierCountBarriers(frames["cB"]); count != 0 {
		t.Fatalf("cB barriers = %d, want 0", count)
	}
	cA := frames["cA"]
	last, ok := cA[len(cA)-1].(*SyncBarrierMessage)
	if !ok || last.ID != "b3" {
		t.Fatalf("cA last frame = %+v, want barrier b3", cA[len(cA)-1])
	}
}

func TestSyncBarrierHandleBarrierWithoutMutation(t *testing.T) {
	ctx := context.Background()
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return []SyncEntry{{Key: "a1", Value: 1}}, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	hub.OpenClient("c2", SyncViewer{MemberID: "m2"})
	syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	syncSubscribe(t, hub, "c2", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	// Wrong type is rejected before any flush.
	if _, err := hub.HandleBarrier(ctx, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"}); !errors.Is(err, ErrInvalidSyncMessage) {
		t.Fatalf("wrong-type err = %v, want ErrInvalidSyncMessage", err)
	}

	// Nothing dirty: only the caller, only its barrier.
	frames, err := hub.HandleBarrier(ctx, "c1", SyncClientMessage{Type: "sync-barrier", ID: "empty-1"})
	if err != nil {
		t.Fatalf("HandleBarrier: %v", err)
	}
	if len(frames) != 1 || len(frames["c1"]) != 1 {
		t.Fatalf("empty barrier = %v, want only c1's barrier", frames)
	}
	barrier, ok := frames["c1"][0].(*SyncBarrierMessage)
	if !ok || barrier.ID != "empty-1" {
		t.Fatalf("frame = %+v, want barrier empty-1", frames["c1"][0])
	}
	if _, present := frames["c2"]; present {
		t.Fatalf("c2 got frames on an empty barrier: %v", frames["c2"])
	}
}

func TestSyncBarrierHandleBarrierDisconnectedClient(t *testing.T) {
	ctx := context.Background()
	entries := []SyncEntry{{Key: "a1", Value: 1}}
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return entries, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("cA", SyncViewer{MemberID: "mA"})
	hub.OpenClient("cB", SyncViewer{MemberID: "mB"})
	syncSubscribe(t, hub, "cA", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	syncSubscribe(t, hub, "cB", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	hub.CloseClient("cA")
	entries = []SyncEntry{{Key: "a1", Value: 2}}
	if !hub.markCollection("agents.v1", nil) {
		t.Fatal("markCollection rejected agents.v1")
	}

	// The disconnected client is skipped; the barrier still serves cB.
	frames, err := hub.HandleBarrier(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "b1"})
	if err != nil {
		t.Fatalf("HandleBarrier after disconnect: %v", err)
	}
	if _, present := frames["cA"]; present {
		t.Fatalf("disconnected cA present in barrier map: %v", frames["cA"])
	}
	if got := syncBarrierUpsertKeys(frames["cB"]); !syncBarrierEqualStrings(got, []string{"a1"}) {
		t.Fatalf("cB upserts = %v, want [a1]", got)
	}

	// A barrier FROM the disconnected client answers ErrSyncNotOpen and
	// must not eat the pending dirty frames: cB still receives them on
	// its own next barrier.
	entries = []SyncEntry{{Key: "a1", Value: 3}}
	if !hub.markCollection("agents.v1", nil) {
		t.Fatal("second markCollection rejected agents.v1")
	}
	if _, err := hub.HandleBarrier(ctx, "cA", SyncClientMessage{Type: "sync-barrier", ID: "gone"}); !errors.Is(err, ErrSyncNotOpen) {
		t.Fatalf("gone-caller err = %v, want ErrSyncNotOpen", err)
	}
	frames, err = hub.HandleBarrier(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "b2"})
	if err != nil {
		t.Fatalf("HandleBarrier after gone caller: %v", err)
	}
	if got := syncBarrierUpsertKeys(frames["cB"]); !syncBarrierEqualStrings(got, []string{"a1"}) {
		t.Fatalf("cB upserts after gone caller = %v, want [a1] (dirty preserved)", got)
	}
}

func TestSyncBarrierHandleStillCallerOnly(t *testing.T) {
	ctx := context.Background()
	entries := []SyncEntry{{Key: "a1", Value: 1}}
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return entries, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("cA", SyncViewer{MemberID: "mA"})
	hub.OpenClient("cB", SyncViewer{MemberID: "mB"})
	syncSubscribe(t, hub, "cA", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	syncSubscribe(t, hub, "cB", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	entries = []SyncEntry{{Key: "a1", Value: 2}}
	if !hub.markCollection("agents.v1", nil) {
		t.Fatal("markCollection rejected agents.v1")
	}

	// Compatibility contract: Handle returns only the caller's frames
	// (changes + barrier). The transport barrier path must use
	// HandleBarrier instead — that is the whole point of the seam.
	msgs, err := hub.Handle(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "legacy-1"})
	if err != nil {
		t.Fatalf("Handle barrier: %v", err)
	}
	if got := syncBarrierUpsertKeys(msgs); !syncBarrierEqualStrings(got, []string{"a1"}) {
		t.Fatalf("caller upserts = %v, want [a1]", got)
	}
	if count := syncBarrierCountBarriers(msgs); count != 1 {
		t.Fatalf("caller barriers = %d, want 1", count)
	}
	// Documented loss under the legacy caller-only return: the flush
	// already drained cA, so a later seam barrier finds nothing for it.
	// (This is exactly what routing the transport through HandleBarrier
	// avoids; the test pins Handle's shape, not the desired fan-out.)
	frames, err := hub.HandleBarrier(ctx, "cB", SyncClientMessage{Type: "sync-barrier", ID: "legacy-2"})
	if err != nil {
		t.Fatalf("HandleBarrier after Handle: %v", err)
	}
	if _, present := frames["cA"]; present {
		t.Fatalf("cA frames survived a Handle flush: %v", frames["cA"])
	}
}
