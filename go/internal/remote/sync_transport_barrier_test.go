package remote

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Lane sync_barrier transport tests: the barrier path fans the hub's
// per-client flush map out per peer (sendEvent sequencing in
// production), never duplicating the caller's frames. Hermetic: fake
// hubs + capture sends, plus one Glue run over the fake bridge.

// syncBarrierFakeHub implements SyncHub plus the drain-all seam
// (HandleBarrier), returning canned per-client frames.
type syncBarrierFakeHub struct {
	mu            sync.Mutex
	known         map[string]bool
	barrierFrames map[string][]teamapi.SyncServerMessage
	barrierErr    error
	barrierIDs    []string
	handleCalls   int
	replies       []teamapi.SyncServerMessage
	handleErr     error
}

func newSyncBarrierFakeHub() *syncBarrierFakeHub {
	return &syncBarrierFakeHub{known: map[string]bool{}}
}

func (h *syncBarrierFakeHub) OpenClient(id string, _ teamapi.SyncViewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.known[id] = true
}

func (h *syncBarrierFakeHub) CloseClient(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.known, id)
}

func (h *syncBarrierFakeHub) SetViewer(id string, _ teamapi.SyncViewer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.known[id]
}

func (h *syncBarrierFakeHub) Handle(_ context.Context, _ string, _ teamapi.SyncClientMessage) ([]teamapi.SyncServerMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handleCalls++
	if h.handleErr != nil {
		return nil, h.handleErr
	}
	return h.replies, nil
}

func (h *syncBarrierFakeHub) HandleBarrier(_ context.Context, id string, _ teamapi.SyncClientMessage) (map[string][]teamapi.SyncServerMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.barrierIDs = append(h.barrierIDs, id)
	if h.barrierErr != nil {
		return nil, h.barrierErr
	}
	return h.barrierFrames, nil
}

func syncBarrierChanges(collection, key string) *teamapi.SyncChangesMessage {
	return &teamapi.SyncChangesMessage{
		Type:       "sync-changes",
		Collection: collection,
		Upserts:    []teamapi.SyncUpsert{{Key: key, Version: "v-" + key, Value: map[string]any{"id": key}}},
		Deletes:    []string{},
		Synced:     true,
	}
}

// syncBarrierPayloadKey reads the first upsert key of a captured
// changes payload ("" for non-changes/invalid payloads).
func syncBarrierPayloadKey(payload map[string]any) string {
	upserts, ok := payload["upserts"].([]any)
	if !ok || len(upserts) == 0 {
		return ""
	}
	upsert, ok := upserts[0].(map[string]any)
	if !ok {
		return ""
	}
	key, _ := upsert["key"].(string)
	return key
}

func syncBarrierClaimedTransport(t *testing.T, hub SyncHub, capture *syncCapture, peers ...string) *SyncTransport {
	t.Helper()
	tr := NewSyncTransport(hub, capture.send, nil, nil)
	if tr == nil {
		t.Fatal("NewSyncTransport returned nil")
	}
	for _, peerID := range peers {
		tr.PeerAuthenticated(peerID, "m1", "owner")
		tr.NoteCapabilities(peerID, "m1", "owner", []string{teamapi.SyncCapability})
	}
	return tr
}

func TestSyncBarrierMessageFansOutToAllPeers(t *testing.T) {
	hub := newSyncBarrierFakeHub()
	hub.barrierFrames = map[string][]teamapi.SyncServerMessage{
		"peer-a": {
			syncBarrierChanges("agents.v1", "a1"),
			syncBarrierChanges("agents.v1", "a2"),
		},
		"peer-b": {
			syncBarrierChanges("agents.v1", "b1"),
			&teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "bar-1"},
		},
	}
	capture := &syncCapture{}
	tr := syncBarrierClaimedTransport(t, hub, capture, "peer-a", "peer-b")

	handled, fatal := tr.HandleBarrierMessage("peer-b", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "bar-1"}, context.Background())
	if !handled || fatal {
		t.Fatalf("barrier: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if len(hub.barrierIDs) != 1 || hub.barrierIDs[0] != "peer-b" {
		t.Fatalf("seam calls = %v, want [peer-b]", hub.barrierIDs)
	}
	if hub.handleCalls != 0 {
		t.Fatalf("generic Handle called %d times on the seam path (would duplicate the caller)", hub.handleCalls)
	}

	// Sorted cross-peer emission (peer-a before peer-b), per-peer order
	// preserved: a1,a2 for A; b1 then the single barrier for B.
	if len(capture.sent) != 4 {
		t.Fatalf("sent = %d frames, want 4 (%v)", len(capture.sent), capture.sent)
	}
	wantPeers := []string{"peer-a", "peer-a", "peer-b", "peer-b"}
	wantKeys := []string{"a1", "a2", "b1", ""}
	for i, sent := range capture.sent {
		if sent.peerID != wantPeers[i] {
			t.Fatalf("sent[%d] peer = %q, want %q", i, sent.peerID, wantPeers[i])
		}
		if key := syncBarrierPayloadKey(sent.payload); key != wantKeys[i] {
			t.Fatalf("sent[%d] first key = %q, want %q (payload %v)", i, key, wantKeys[i], sent.payload)
		}
	}
	last := capture.sent[3]
	if last.payload["type"] != "sync-barrier" || last.payload["id"] != "bar-1" {
		t.Fatalf("last payload = %v, want the caller's barrier last", last.payload)
	}
	barriers := 0
	for _, sent := range capture.sent {
		if sent.payload["type"] == "sync-barrier" {
			barriers++
			if sent.peerID != "peer-b" {
				t.Fatalf("barrier delivered to %q, want only the caller peer-b", sent.peerID)
			}
		}
	}
	if barriers != 1 {
		t.Fatalf("barrier frames sent = %d, want exactly 1", barriers)
	}
}

func TestSyncBarrierMessageEmptyAndGates(t *testing.T) {
	hub := newSyncBarrierFakeHub()
	hub.barrierFrames = map[string][]teamapi.SyncServerMessage{
		"peer-b": {&teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "empty-1"}},
	}
	capture := &syncCapture{}
	tr := syncBarrierClaimedTransport(t, hub, capture, "peer-a", "peer-b")

	// Non-barrier messages are not this path's (handled=false), and the
	// seam is untouched.
	handled, fatal := tr.HandleBarrierMessage("peer-b", teamapi.SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"}, context.Background())
	if handled || fatal {
		t.Fatalf("non-barrier: handled=%v fatal=%v, want false,false", handled, fatal)
	}
	if len(hub.barrierIDs) != 0 || hub.handleCalls != 0 {
		t.Fatalf("non-barrier reached the hub (seam=%v handle=%d)", hub.barrierIDs, hub.handleCalls)
	}

	// No mutation: the seam map holds only the caller's barrier.
	handled, fatal = tr.HandleBarrierMessage("peer-b", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "empty-1"}, context.Background())
	if !handled || fatal {
		t.Fatalf("empty barrier: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if len(capture.sent) != 1 || capture.sent[0].peerID != "peer-b" || capture.sent[0].payload["type"] != "sync-barrier" {
		t.Fatalf("empty barrier sent = %v, want one barrier to peer-b", capture.sent)
	}

	// Unclaimed peer: dropped before the seam (HandleFrame's gate,
	// re-checked so direct callers stay honest).
	tr.PeerAuthenticated("peer-c", "m3", "owner")
	handled, fatal = tr.HandleBarrierMessage("peer-c", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "empty-1"}, context.Background())
	if !handled || fatal {
		t.Fatalf("unclaimed barrier: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if len(hub.barrierIDs) != 1 {
		t.Fatalf("seam calls after unclaimed barrier = %v, want still 1", hub.barrierIDs)
	}
	if len(capture.sent) != 1 {
		t.Fatalf("unclaimed barrier sent frames: %v", capture.sent)
	}
}

func TestSyncBarrierMessageDisconnectedPeerInMap(t *testing.T) {
	hub := newSyncBarrierFakeHub()
	hub.barrierFrames = map[string][]teamapi.SyncServerMessage{
		"peer-a":    {syncBarrierChanges("agents.v1", "a1")},
		"peer-b":    {syncBarrierChanges("agents.v1", "b1"), &teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "bar-9"}},
		"peer-gone": {syncBarrierChanges("agents.v1", "g1")},
	}
	capture := &syncCapture{}
	// peer-gone is never authenticated/claimed: in production its
	// frames drop inside sendEvent; here the capture records the
	// attempt and the fan-out must simply not break.
	tr := syncBarrierClaimedTransport(t, hub, capture, "peer-a", "peer-b")

	handled, fatal := tr.HandleBarrierMessage("peer-b", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "bar-9"}, context.Background())
	if !handled || fatal {
		t.Fatalf("barrier with gone peer: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if len(capture.sent) != 4 {
		t.Fatalf("sent = %d, want 4 (a, b changes, b barrier, gone attempt)", len(capture.sent))
	}
	counts := map[string]int{}
	for _, sent := range capture.sent {
		counts[sent.peerID]++
	}
	if counts["peer-a"] != 1 || counts["peer-b"] != 2 || counts["peer-gone"] != 1 {
		t.Fatalf("per-peer counts = %v, want a=1 b=2 gone=1", counts)
	}
}

func TestSyncBarrierMessageFallbackWithoutSeam(t *testing.T) {
	// syncFakeHub (sync_transport_test.go) has no HandleBarrier: the
	// barrier path must fall back to caller-only Handle, exactly the
	// pre-lane behaviour, instead of failing the frame.
	hub := newSyncFakeHub()
	hub.replies = syncCannedReplies()
	capture := &syncCapture{}
	tr := syncBarrierClaimedTransport(t, hub, capture, "peer-a")

	handled, fatal := tr.HandleBarrierMessage("peer-a", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "b1"}, context.Background())
	if !handled || fatal {
		t.Fatalf("fallback barrier: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if hub.handleCount() != 1 {
		t.Fatalf("fallback Handle calls = %d, want 1", hub.handleCount())
	}
	if len(capture.sent) != 2 {
		t.Fatalf("fallback sent = %d, want 2 caller frames", len(capture.sent))
	}
	for _, sent := range capture.sent {
		if sent.peerID != "peer-a" {
			t.Fatalf("fallback frame to %q, want only caller peer-a", sent.peerID)
		}
	}
}

// syncBarrierEventPayloads returns one peer's events-channel payloads
// from the fake bridge, in send order.
func syncBarrierEventPayloads(br *fakeBridge, peerID string) []map[string]any {
	br.mu.Lock()
	defer br.mu.Unlock()
	out := []map[string]any{}
	for _, s := range br.sent {
		if s.peerID != peerID || s.channel != webrtc.ChannelEvents {
			continue
		}
		text, ok := s.data.(string)
		if !ok {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(text), &frame); err == nil {
			// sendEvent wraps the payload in the event frame
			// ({version, type:"event", sequence, payload}); tests
			// assert on the inner payload, with the frame's
			// top-level sequence merged in for convenience. The
			// standalone event-reset frame has no payload and is
			// returned as-is.
			if inner, ok := frame["payload"].(map[string]any); ok {
				merged := make(map[string]any, len(inner)+1)
				for k, v := range inner {
					merged[k] = v
				}
				if seq, ok := frame["sequence"]; ok {
					merged["sequence"] = seq
				}
				out = append(out, merged)
			} else {
				out = append(out, frame)
			}
		}
	}
	return out
}

func TestSyncBarrierGluePerPeerSequences(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	hub := newSyncBarrierFakeHub()
	hub.barrierFrames = map[string][]teamapi.SyncServerMessage{
		"peer-a": {syncBarrierChanges("agents.v1", "a1")},
		"peer-b": {syncBarrierChanges("agents.v1", "b1"), &teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "glue-1"}},
	}
	g.SetSyncTransport(hub, nil)

	for _, peerID := range []string{"peer-a", "peer-b"} {
		priv, pub := pairPeer(t, g, peerID, "session-1")
		account.clientPubPEM = pub
		authPeer(t, g, br, account, peerID, priv, pub)
		g.noteSyncCapabilities(peerID, []string{teamapi.SyncCapability})
	}

	// The transport send func wired by SetSyncTransport is
	// Glue.sendEvent: sequences are per peer (reset=1, then 2,3...).
	if g.syncTransport == nil {
		t.Fatal("sync transport not wired")
	}
	handled, fatal := g.syncTransport.HandleBarrierMessage("peer-b", teamapi.SyncClientMessage{Type: "sync-barrier", ID: "glue-1"}, context.Background())
	if !handled || fatal {
		t.Fatalf("glue barrier: handled=%v fatal=%v, want true,false", handled, fatal)
	}

	aEvents := syncBarrierEventPayloads(br, "peer-a")
	if len(aEvents) != 2 {
		t.Fatalf("peer-a events = %d, want 2 (reset + changes): %v", len(aEvents), aEvents)
	}
	if aEvents[1]["type"] != "sync-changes" || aEvents[1]["sequence"] != float64(2) {
		t.Fatalf("peer-a changes payload = %v, want sync-changes seq 2", aEvents[1])
	}
	bEvents := syncBarrierEventPayloads(br, "peer-b")
	if len(bEvents) != 3 {
		t.Fatalf("peer-b events = %d, want 3 (reset + changes + barrier): %v", len(bEvents), bEvents)
	}
	if bEvents[1]["type"] != "sync-changes" || bEvents[1]["sequence"] != float64(2) {
		t.Fatalf("peer-b changes payload = %v, want seq 2", bEvents[1])
	}
	if bEvents[2]["type"] != "sync-barrier" || bEvents[2]["id"] != "glue-1" || bEvents[2]["sequence"] != float64(3) {
		t.Fatalf("peer-b barrier payload = %v, want barrier glue-1 seq 3", bEvents[2])
	}

	// Glue-level helper: a gone peer inside the map drops silently in
	// sendEvent (no panic, no extra frames); peer-a continues its own
	// sequence (next is 3).
	g.EmitSyncBarrierMap(map[string][]teamapi.SyncServerMessage{
		"peer-gone": {syncBarrierChanges("agents.v1", "g1")},
		"peer-a":    {&teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "flush-1"}},
	})
	aEvents = syncBarrierEventPayloads(br, "peer-a")
	if len(aEvents) != 3 {
		t.Fatalf("peer-a events after EmitSyncBarrierMap = %d, want 3: %v", len(aEvents), aEvents)
	}
	if aEvents[2]["type"] != "sync-barrier" || aEvents[2]["sequence"] != float64(3) {
		t.Fatalf("peer-a flush payload = %v, want barrier seq 3", aEvents[2])
	}
	if gone := syncBarrierEventPayloads(br, "peer-gone"); len(gone) != 0 {
		t.Fatalf("gone peer received events: %v", gone)
	}
	if bAfter := syncBarrierEventPayloads(br, "peer-b"); len(bAfter) != 3 {
		t.Fatalf("peer-b events changed by peer-a flush: %v", bAfter)
	}
}
