package remote

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// syncFakeHub is a hermetic SyncHub: it records the lifecycle calls
// and answers Handle with canned replies (or a canned error).
type syncFakeHub struct {
	mu            sync.Mutex
	openedIDs     []string
	openedViewers []teamapi.SyncViewer
	closedIDs     []string
	viewerCalls   []teamapi.SyncViewer
	known         map[string]bool
	handleIDs     []string
	handleMsgs    []teamapi.SyncClientMessage
	replies       []teamapi.SyncServerMessage
	handleErr     error
}

func newSyncFakeHub() *syncFakeHub {
	return &syncFakeHub{known: map[string]bool{}}
}

func (h *syncFakeHub) OpenClient(id string, viewer teamapi.SyncViewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.openedIDs = append(h.openedIDs, id)
	h.openedViewers = append(h.openedViewers, viewer)
	h.known[id] = true
}

func (h *syncFakeHub) CloseClient(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closedIDs = append(h.closedIDs, id)
	delete(h.known, id)
}

func (h *syncFakeHub) SetViewer(id string, viewer teamapi.SyncViewer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.viewerCalls = append(h.viewerCalls, viewer)
	return h.known[id]
}

func (h *syncFakeHub) Handle(_ context.Context, id string, msg teamapi.SyncClientMessage) ([]teamapi.SyncServerMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handleIDs = append(h.handleIDs, id)
	h.handleMsgs = append(h.handleMsgs, msg)
	if h.handleErr != nil {
		return nil, h.handleErr
	}
	return h.replies, nil
}

func (h *syncFakeHub) handleCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.handleMsgs)
}

// syncCapture records SyncSendFunc writes.
type syncCapture struct {
	mu   sync.Mutex
	sent []syncCapturedFrame
}

type syncCapturedFrame struct {
	peerID  string
	payload map[string]any
}

func (c *syncCapture) send(peerID string, payload map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, syncCapturedFrame{peerID: peerID, payload: payload})
}

const syncSubscribeFrame = `{"version":2,"type":"event-control","control":{"type":"sync-subscribe","collection":"agents.v1","have":[["a1","v1"]]}}`

func syncCannedReplies() []teamapi.SyncServerMessage {
	return []teamapi.SyncServerMessage{
		&teamapi.SyncChangesMessage{
			Type:       "sync-changes",
			Collection: "agents.v1",
			Upserts:    []teamapi.SyncUpsert{{Key: "a1", Version: "v9", Value: map[string]any{"id": "a1"}}},
			Deletes:    []string{},
			Synced:     true,
		},
		&teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "b1"},
	}
}

func TestDecodeSyncControlFrame(t *testing.T) {
	subscribe := `{"version":2,"type":"event-control","control":{"type":"sync-subscribe","collection":"agents.v1","have":[["a1","v1"]]}}`
	cases := []struct {
		name string
		data any
		ok   bool
		err  bool
		typ  string
	}{
		{"subscribe string", subscribe, true, false, "sync-subscribe"},
		{"subscribe bytes", []byte(subscribe), true, false, "sync-subscribe"},
		{"barrier", `{"version":2,"type":"event-control","control":{"type":"sync-barrier","id":"b1"}}`, true, false, "sync-barrier"},
		{"log-subscribe", `{"version":2,"type":"event-control","control":{"type":"sync-log-subscribe","log":"agent-messages.v1:a1","limit":50}}`, true, false, "sync-log-subscribe"},
		{"unsubscribe", `{"version":2,"type":"event-control","control":{"type":"sync-unsubscribe","collection":"agents.v1"}}`, true, false, "sync-unsubscribe"},
		{"version 1", `{"version":1,"type":"event-control","control":{"type":"sync-barrier","id":"b1"}}`, false, false, ""},
		{"event frame", `{"version":2,"type":"event","payload":{"type":"x"}}`, false, false, ""},
		{"missing control", `{"version":2,"type":"event-control"}`, false, false, ""},
		{"runtime-snapshot-request", `{"version":2,"type":"event-control","control":{"type":"runtime-snapshot-request"}}`, false, false, ""},
		{"team-typing", `{"version":2,"type":"event-control","control":{"type":"team-typing","botId":"a1","typing":true}}`, false, false, ""},
		{"invalid subscribe no have", `{"version":2,"type":"event-control","control":{"type":"sync-subscribe","collection":"agents.v1"}}`, true, true, ""},
		{"invalid barrier no id", `{"version":2,"type":"event-control","control":{"type":"sync-barrier"}}`, true, true, ""},
		{"not json", `hello`, false, false, ""},
		{"json array", `[1,2]`, false, false, ""},
		{"binary data", []byte{0, 1, 2}, false, false, ""},
		{"non-text data", 42, false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, ok, err := DecodeSyncControlFrame(tc.data)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (msg %+v, err %v)", ok, tc.ok, msg, err)
			}
			if tc.err {
				if err == nil {
					t.Fatalf("want error, got nil (msg %+v)", msg)
				}
				if !errors.Is(err, teamapi.ErrInvalidSyncMessage) {
					t.Fatalf("err = %v, want ErrInvalidSyncMessage", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if !tc.ok {
				return
			}
			if msg.Type != tc.typ {
				t.Fatalf("type = %q, want %q", msg.Type, tc.typ)
			}
		})
	}

	msg, ok, err := DecodeSyncControlFrame(syncSubscribeFrame)
	if err != nil || !ok {
		t.Fatalf("subscribe decode: ok=%v err=%v", ok, err)
	}
	if msg.Collection != "agents.v1" || len(msg.Have) != 1 || msg.Have[0].Key != "a1" || msg.Have[0].Version != "v1" {
		t.Fatalf("subscribe fields: %+v", msg)
	}
}

func TestSyncHandleFrameClaimGateAndWritePath(t *testing.T) {
	hub := newSyncFakeHub()
	hub.replies = syncCannedReplies()
	capture := &syncCapture{}
	tr := NewSyncTransport(hub, capture.send, nil, nil)
	if tr == nil {
		t.Fatal("NewSyncTransport returned nil")
	}
	tr.PeerAuthenticated("p1", "m1", "owner")

	// No claim yet: consumed, dropped, hub untouched.
	handled, fatal := tr.HandleFrame("p1", syncSubscribeFrame, true, context.Background())
	if !handled || fatal {
		t.Fatalf("unclaimed frame: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if hub.handleCount() != 0 {
		t.Fatalf("hub called without sync-v1 claim")
	}

	// A claim without sync-v1 still gates.
	tr.NoteCapabilities("p1", "m1", "owner", []string{"other-v1"})
	handled, fatal = tr.HandleFrame("p1", syncSubscribeFrame, true, context.Background())
	if !handled || fatal || hub.handleCount() != 0 {
		t.Fatalf("wrong-capability frame: handled=%v fatal=%v calls=%d", handled, fatal, hub.handleCount())
	}

	// Claim sync-v1: the frame reaches the hub and both replies are
	// written as payloads, in order.
	tr.NoteCapabilities("p1", "m1", "owner", []string{"other-v1", teamapi.SyncCapability})
	handled, fatal = tr.HandleFrame("p1", syncSubscribeFrame, true, context.Background())
	if !handled || fatal {
		t.Fatalf("claimed frame: handled=%v fatal=%v", handled, fatal)
	}
	if hub.handleCount() != 1 {
		t.Fatalf("hub handle calls = %d, want 1", hub.handleCount())
	}
	got := hub.handleMsgs[0]
	if got.Type != "sync-subscribe" || got.Collection != "agents.v1" || len(got.Have) != 1 || got.Have[0].Key != "a1" {
		t.Fatalf("hub message = %+v", got)
	}
	if len(capture.sent) != 2 {
		t.Fatalf("sent payloads = %d, want 2 (%v)", len(capture.sent), capture.sent)
	}
	first := capture.sent[0]
	if first.peerID != "p1" || first.payload["type"] != "sync-changes" || first.payload["collection"] != "agents.v1" || first.payload["synced"] != true {
		t.Fatalf("first payload = %v", first.payload)
	}
	upserts, _ := first.payload["upserts"].([]any)
	if len(upserts) != 1 {
		t.Fatalf("upserts = %v", first.payload["upserts"])
	}
	upsert, _ := upserts[0].(map[string]any)
	if upsert["key"] != "a1" || upsert["version"] != "v9" {
		t.Fatalf("upsert = %v", upsert)
	}
	if capture.sent[1].payload["type"] != "sync-barrier" || capture.sent[1].payload["id"] != "b1" {
		t.Fatalf("second payload = %v", capture.sent[1].payload)
	}
}

func TestSyncHandleFrameNotOursAndPreAuth(t *testing.T) {
	hub := newSyncFakeHub()
	capture := &syncCapture{}
	tr := NewSyncTransport(hub, capture.send, nil, nil)
	tr.PeerAuthenticated("p1", "m1", "owner")
	tr.NoteCapabilities("p1", "m1", "owner", []string{teamapi.SyncCapability})

	// Non-sync controls are not this transport's.
	handled, fatal := tr.HandleFrame("p1", `{"version":2,"type":"event-control","control":{"type":"runtime-snapshot-request"}}`, true, context.Background())
	if handled || fatal {
		t.Fatalf("runtime-snapshot control: handled=%v fatal=%v, want false,false", handled, fatal)
	}

	// Pre-auth sync frames are consumed and dropped (files-channel
	// gate parity); the hub never sees them.
	handled, fatal = tr.HandleFrame("p1", syncSubscribeFrame, false, context.Background())
	if !handled || fatal {
		t.Fatalf("pre-auth frame: handled=%v fatal=%v, want true,false", handled, fatal)
	}
	if hub.handleCount() != 0 || len(capture.sent) != 0 {
		t.Fatalf("pre-auth frame reached hub/sends (calls=%d sends=%d)", hub.handleCount(), len(capture.sent))
	}
}

func TestSyncHandleFrameFatalPaths(t *testing.T) {
	hub := newSyncFakeHub()
	capture := &syncCapture{}
	tr := NewSyncTransport(hub, capture.send, nil, nil)
	tr.PeerAuthenticated("p1", "m1", "owner")
	tr.NoteCapabilities("p1", "m1", "owner", []string{teamapi.SyncCapability})

	// Sync-typed but invalid fields: fatal before the hub (the Bun
	// event-frame decoder rejects the whole frame the same way).
	handled, fatal := tr.HandleFrame("p1", `{"version":2,"type":"event-control","control":{"type":"sync-subscribe","collection":"agents.v1"}}`, true, context.Background())
	if !handled || !fatal {
		t.Fatalf("invalid sync frame: handled=%v fatal=%v, want true,true", handled, fatal)
	}
	if hub.handleCount() != 0 {
		t.Fatalf("hub called for invalid frame")
	}

	// Hub errors (not open / state too large) are fatal too.
	hub.handleErr = teamapi.ErrSyncNotOpen
	handled, fatal = tr.HandleFrame("p1", syncSubscribeFrame, true, context.Background())
	if !handled || !fatal {
		t.Fatalf("hub error frame: handled=%v fatal=%v, want true,true", handled, fatal)
	}
}

func TestSyncTransportLifecycle(t *testing.T) {
	hub := newSyncFakeHub()
	capture := &syncCapture{}
	hidden := map[string]bool{"a9": true}
	tr := NewSyncTransport(hub, capture.send, func(string) map[string]bool { return hidden }, nil)

	tr.PeerAuthenticated("p1", "m1", "admin")
	if len(hub.openedIDs) != 1 || hub.openedIDs[0] != "p1" {
		t.Fatalf("opened = %v", hub.openedIDs)
	}
	viewer := hub.openedViewers[0]
	if viewer.MemberID != "m1" || viewer.Role != "admin" || viewer.Protocol != peerProtocol {
		t.Fatalf("viewer = %+v", viewer)
	}
	if len(viewer.Capabilities) != 0 {
		t.Fatalf("viewer caps = %v, want empty at auth (claims arrive per RPC)", viewer.Capabilities)
	}
	if !viewer.HiddenAgents["a9"] {
		t.Fatalf("viewer hidden = %v, want a9 hidden", viewer.HiddenAgents)
	}
	// The viewer's hidden map is a clone: mutating the store's map
	// afterwards must not leak into the hub's viewer.
	hidden["a8"] = true
	if viewer.HiddenAgents["a8"] {
		t.Fatalf("viewer hidden set aliases the store map")
	}

	// First claim refreshes the viewer; an identical re-claim does not.
	tr.NoteCapabilities("p1", "m1", "admin", []string{teamapi.SyncCapability})
	if len(hub.viewerCalls) != 1 {
		t.Fatalf("SetViewer calls = %d, want 1", len(hub.viewerCalls))
	}
	if !hub.viewerCalls[0].HasCapability(teamapi.SyncCapability) {
		t.Fatalf("refreshed viewer caps = %v", hub.viewerCalls[0].Capabilities)
	}
	tr.NoteCapabilities("p1", "m1", "admin", []string{teamapi.SyncCapability})
	if len(hub.viewerCalls) != 1 {
		t.Fatalf("identical claim re-notified the hub (calls=%d)", len(hub.viewerCalls))
	}

	// Re-auth on the same id resets the claims (fresh connection).
	tr.PeerAuthenticated("p1", "m1", "admin")
	if tr.claimsSyncV1("p1") {
		t.Fatalf("stale claim survived re-auth")
	}
	if len(hub.openedViewers[1].Capabilities) != 0 {
		t.Fatalf("re-opened viewer caps = %v, want empty", hub.openedViewers[1].Capabilities)
	}

	// Disconnect closes the hub client and forgets the peer.
	tr.NoteCapabilities("p1", "m1", "admin", []string{teamapi.SyncCapability})
	tr.PeerDisconnected("p1")
	if len(hub.closedIDs) != 1 || hub.closedIDs[0] != "p1" {
		t.Fatalf("closed = %v", hub.closedIDs)
	}
	if tr.claimsSyncV1("p1") {
		t.Fatalf("claim survived disconnect")
	}
}

func TestNewSyncTransportNilHub(t *testing.T) {
	if tr := NewSyncTransport(nil, func(string, map[string]any) {}, nil, nil); tr != nil {
		t.Fatalf("nil hub built a transport: %v", tr)
	}
	var dead *SyncTransport
	if handled, fatal := dead.HandleFrame("p1", syncSubscribeFrame, true, context.Background()); handled || fatal {
		t.Fatalf("nil transport handled a frame")
	}
	dead.PeerDisconnected("p1") // must not panic
}

func TestSyncTransportGlueLifecycle(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	hub := newSyncFakeHub()
	hub.replies = syncCannedReplies()
	g.SetSyncTransport(hub, nil)

	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM

	// Pre-auth: the frame is consumed and dropped; the hub is never
	// opened or called.
	if handled := g.handleSyncEventsFrame("peer-1", syncSubscribeFrame); !handled {
		t.Fatalf("pre-auth sync frame not handled")
	}
	if hub.handleCount() != 0 || len(hub.openedIDs) != 0 {
		t.Fatalf("hub touched pre-auth (opened=%v calls=%d)", hub.openedIDs, hub.handleCount())
	}

	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)
	// handleAuthComplete already ran the coordinator line.
	if len(hub.openedIDs) != 1 || hub.openedIDs[0] != "peer-1" {
		t.Fatalf("hub not opened on auth-complete: %v", hub.openedIDs)
	}
	if hub.openedViewers[0].MemberID != "member-1" || hub.openedViewers[0].Role != "owner" {
		t.Fatalf("viewer = %+v", hub.openedViewers[0])
	}

	// No RPC claim yet: gated.
	g.handleSyncEventsFrame("peer-1", syncSubscribeFrame)
	if hub.handleCount() != 0 {
		t.Fatalf("hub called before the sync-v1 claim")
	}

	// Coordinator line simulation (peerContext): the claim lands,
	// the viewer refreshes, and the next frame is served — its
	// replies ride the events channel after event-reset (seq 1),
	// sequenced 2 and 3 by sendEvent.
	g.noteSyncCapabilities("peer-1", []string{teamapi.SyncCapability})
	if len(hub.viewerCalls) != 1 || !hub.viewerCalls[0].HasCapability(teamapi.SyncCapability) {
		t.Fatalf("viewer not refreshed on claim: %+v", hub.viewerCalls)
	}
	if handled := g.handleSyncEventsFrame("peer-1", syncSubscribeFrame); !handled {
		t.Fatalf("claimed sync frame not handled")
	}
	if hub.handleCount() != 1 {
		t.Fatalf("hub handle calls = %d, want 1", hub.handleCount())
	}
	events := br.sentFrames(webrtc.ChannelEvents)
	if len(events) != 3 {
		t.Fatalf("event frames = %d, want 3 (event-reset + 2 sync replies): %v", len(events), events)
	}
	payload, _ := events[1]["payload"].(map[string]any)
	if payload["type"] != "sync-changes" || events[1]["sequence"] != float64(2) {
		t.Fatalf("sync payload = %v", payload)
	}
	payload, _ = events[2]["payload"].(map[string]any)
	if payload["type"] != "sync-barrier" || events[2]["sequence"] != float64(3) {
		t.Fatalf("barrier payload = %v", payload)
	}

	// The mutation path: hub.Changed frames go out per peer through
	// EmitSyncMap on the same sequenced stream.
	g.EmitSyncMap(map[string][]teamapi.SyncServerMessage{
		"peer-1": {&teamapi.SyncBarrierMessage{Type: "sync-barrier", ID: "flush-1"}},
	})
	events = br.sentFrames(webrtc.ChannelEvents)
	if len(events) != 4 {
		t.Fatalf("event frames after EmitSyncMap = %d, want 4", len(events))
	}
	payload, _ = events[3]["payload"].(map[string]any)
	if payload["type"] != "sync-barrier" || payload["id"] != "flush-1" || events[3]["sequence"] != float64(4) {
		t.Fatalf("EmitSyncMap payload = %v", payload)
	}

	// Disconnect: the real disconnect handler runs the coordinator
	// line (syncPeerDisconnected).
	g.OnEvent(webrtc.Event{Type: webrtc.EventDisconnected, PeerID: "peer-1"})
	if len(hub.closedIDs) != 1 || hub.closedIDs[0] != "peer-1" {
		t.Fatalf("hub not closed on disconnect: %v", hub.closedIDs)
	}
}

func TestSyncTransportUnwiredGlue(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, _ := testGlue(t, account)
	// No SetSyncTransport: every entry point is a no-op and frames
	// keep their previous (dropped) behaviour.
	if handled := g.handleSyncEventsFrame("peer-1", syncSubscribeFrame); handled {
		t.Fatalf("unwired glue handled a sync frame")
	}
	g.syncPeerAuthenticated("peer-1")
	g.syncPeerDisconnected("peer-1")
	g.noteSyncCapabilities("peer-1", []string{teamapi.SyncCapability})
	g.EmitSyncMap(nil)
}
