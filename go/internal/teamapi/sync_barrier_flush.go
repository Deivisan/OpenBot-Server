package teamapi

import "context"

// sync-barrier drain-all seam (lane sync_barrier).
//
// The gap this closes: SyncHub.Handle on "sync-barrier" (sync_tables.go)
// calls Flush — which drains the dirty sets for EVERY client and advances
// each client's subscription versions — but returns only the caller's
// frames. The other clients' frames are silently discarded, so they only
// converge on a later mutation that happens to change their versions
// again.
//
// The Bun host has no such hole: each client owns a SerialQueue and a
// port (SyncHubClient.send), and receive("sync-barrier") first calls
// flush() — which enqueues a refresh on every client's own queue — and
// only then enqueues the barrier frame on the caller's queue
// (sync-hub.ts receive/flush/#refresh in the fork).
//
// HandleBarrier is the Go equivalent of that queue fan-out: it runs the
// same flush, appends the barrier frame to the caller's slice (last, as
// in Bun), and returns the full per-client map so the transport can
// write each client's frames to that client's own connection, in order.
// Handle itself is deliberately unchanged: it keeps returning only the
// caller's frames for compatibility with existing callers/tests. The
// transport barrier path (internal/remote) calls HandleBarrier instead.

// HandleBarrier serves one "sync-barrier" message for one connection
// and returns the flushed frames for EVERY open client, keyed by hub
// client id (the transport peer id under the current wiring). The
// caller's entry ends with the barrier frame; no other client receives
// a barrier frame — exactly the Bun ordering (per-client queue: dirty
// refreshes first, barrier last for the caller only).
//
// Error/edge semantics mirror Handle's barrier case:
//
//   - A msg whose Type is not "sync-barrier" answers
//     ErrInvalidSyncMessage (the caller dispatched the wrong type; the
//     transport is expected to call this only for barriers).
//   - An unknown client answers ErrSyncNotOpen and does NOT flush: the
//     dirty sets stay intact for the next flush/barrier, so a barrier
//     from a gone connection cannot eat other clients' frames.
//   - A client closed between the lookup and the post-flush lock
//     returns the flushed map without its barrier frame (and no error),
//     mirroring Handle; the transport's send drops it because the peer
//     is gone.
//   - With nothing dirty, the map holds exactly one entry: the caller
//     with just the barrier frame. Clients without frames are omitted,
//     as in Flush.
//
// Like Flush, this spawns no goroutines and runs producer reads on the
// caller's goroutine under each client's own lock; it never holds two
// client locks at once.
func (h *SyncHub) HandleBarrier(ctx context.Context, id string, msg SyncClientMessage) (map[string][]SyncServerMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if msg.Type != "sync-barrier" {
		return nil, ErrInvalidSyncMessage
	}
	c := h.client(id)
	if c == nil {
		return nil, ErrSyncNotOpen
	}
	flushed := h.Flush(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return flushed, nil
	}
	if flushed == nil {
		flushed = map[string][]SyncServerMessage{}
	}
	flushed[id] = append(flushed[id], &SyncBarrierMessage{Type: "sync-barrier", ID: msg.ID})
	return flushed, nil
}
