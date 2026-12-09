package remote

import (
	"context"
	"slices"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// sync-barrier fan-out (lane sync_barrier).
//
// The gap this closes: SyncTransport.HandleFrame (sync_transport.go)
// answers every frame with hub.Handle and writes the replies only to
// the calling peer. For "sync-barrier" that discards every other
// client's flushed frames: the hub flushes globally (dirty sets drained,
// versions advanced) but the transport only ever sends the caller's
// slice, so the other clients wait for a later mutation.
//
// In the Bun host each client has its own SerialQueue/port and the
// barrier's flush enqueues refreshes on every client's queue before the
// barrier frame lands on the caller's (sync-hub.ts receive/flush).
//
// HandleBarrierMessage is the transport half of the fix: it calls the
// hub's drain-all seam (teamapi.SyncHub.HandleBarrier) and writes each
// client's frames to that client via the transport send func — in
// production Glue.sendEvent, which assigns the per-peer sequence. Per
// the hub seam contract the caller's frames (including its barrier,
// last) appear exactly once in the map, so nothing is duplicated: this
// path never also calls Handle for the same barrier.
//
// Wiring (coordinator line in the shared sync_transport.go; see the
// lane report for the exact anchor): HandleFrame already decoded the
// frame and applied the pre-auth / invalid-frame / sync-v1-claim gates
// when it reaches the hub call. The barrier branch belongs right there,
// before the generic hub.Handle call:
//
//	if msg.Type == "sync-barrier" {
//	    return tr.HandleBarrierMessage(peerID, msg, ctx)
//	}
//
// HandleBarrierMessage re-checks the claim itself so direct callers
// (tests, a future Glue-level path) stay gated; the pre-auth and codec
// gates remain HandleFrame's, upstream of that line.

// syncBarrierHub is the optional drain-all seam over the transport's
// SyncHub interface (sync_transport.go). The concrete hub
// (teamapi.SyncHub, via Router.WithSync) satisfies it once
// sync_barrier_flush.go lands; test fakes may or may not. Detection is
// by type assertion so the shared interface stays untouched.
type syncBarrierHub interface {
	HandleBarrier(ctx context.Context, id string, msg teamapi.SyncClientMessage) (map[string][]teamapi.SyncServerMessage, error)
}

// HandleBarrierMessage serves one decoded "sync-barrier" message for
// peerID and reports (handled, fatal) with HandleFrame's vocabulary:
//
//   - handled=false: not a barrier (or an unwired transport); the caller
//     leaves the frame to the generic path.
//   - handled=true, fatal=false: served — every client's flushed frames
//     were written per peer, or the frame was dropped because the peer
//     never claimed sync-v1 (same gate as HandleFrame).
//   - handled=true, fatal=true: the hub seam (or the fallback Handle)
//     errored (not open / state too large); the caller disconnects the
//     peer, as HandleFrame does for hub errors today.
//
// A hub without the seam falls back to the pre-lane behaviour: Handle
// plus caller-only writes. That keeps older fakes (and any partial
// wiring) working, at the cost of the other clients' barrier-time
// frames — the fallback is logged nowhere because it is the known
// legacy shape, and the coordinator line plus the real hub remove it.
func (tr *SyncTransport) HandleBarrierMessage(peerID string, msg teamapi.SyncClientMessage, ctx context.Context) (handled, fatal bool) {
	if tr == nil || tr.hub == nil {
		return false, false
	}
	if msg.Type != "sync-barrier" {
		return false, false
	}
	if !tr.claimsSyncV1(peerID) {
		tr.log("remote: sync-barrier dropped, peer %s did not claim sync-v1", peerID)
		return true, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if barrierHub, ok := tr.hub.(syncBarrierHub); ok {
		frames, err := barrierHub.HandleBarrier(ctx, peerID, msg)
		if err != nil {
			tr.log("remote: sync-barrier handle failed (peer %s): %v", peerID, err)
			return true, true
		}
		tr.emitSyncBarrierMap(frames)
		return true, false
	}
	replies, handleErr := tr.hub.Handle(ctx, peerID, msg)
	if handleErr != nil {
		tr.log("remote: sync-barrier handle failed (peer %s): %v", peerID, handleErr)
		return true, true
	}
	tr.SendMessages(peerID, replies)
	return true, false
}

// emitSyncBarrierMap writes a barrier flush map to its peers through
// the transport send func (Glue.sendEvent in production: post-auth,
// per-peer sequenced, dead peers dropped silently). Peers are visited
// in sorted order so cross-peer emission is deterministic; each peer's
// frames keep the hub's order (SendMessages is sequential), which is
// what "sequence by peer" requires — the per-peer counter itself lives
// in sendEvent, not here. An empty/nil map is a no-op. The caller's
// barrier frame arrives inside the map (last for that peer) and is
// sent exactly once by this loop.
func (tr *SyncTransport) emitSyncBarrierMap(frames map[string][]teamapi.SyncServerMessage) {
	if tr == nil || len(frames) == 0 {
		return
	}
	peerIDs := make([]string, 0, len(frames))
	for peerID := range frames {
		peerIDs = append(peerIDs, peerID)
	}
	slices.Sort(peerIDs)
	for _, peerID := range peerIDs {
		tr.SendMessages(peerID, frames[peerID])
	}
}

// EmitSyncBarrierMap writes a barrier flush map directly through
// Glue.sendEvent (per-peer sequenced; gone/unauthenticated peers drop
// silently inside sendEvent). It mirrors EmitSyncMap (the daemon
// mutation path) with deterministic sorted peer order, and exists for
// coordinator paths that obtain the HandleBarrier map at Glue level
// instead of through SyncTransport.HandleBarrierMessage — both routes
// land on the same sendEvent stream. Per-peer frame order is the map
// slice order; the caller's barrier is already last in its slice.
func (g *Glue) EmitSyncBarrierMap(frames map[string][]teamapi.SyncServerMessage) {
	if g == nil || len(frames) == 0 {
		return
	}
	peerIDs := make([]string, 0, len(frames))
	for peerID := range frames {
		peerIDs = append(peerIDs, peerID)
	}
	slices.Sort(peerIDs)
	for _, peerID := range peerIDs {
		for _, msg := range frames[peerID] {
			payload, err := syncMessagePayload(msg)
			if err != nil {
				g.log("remote: sync frame marshal failed (peer %s): %v", peerID, err)
				continue
			}
			g.sendEvent(peerID, payload)
		}
	}
}
