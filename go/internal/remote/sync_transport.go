package remote

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// sync-v1 transport wiring (sync lane: teamapi.SyncHub + producers,
// deliberately unannounced until this transport + the daemon mutation
// hooks land). The contract has no HTTP routes: client frames ride the
// events channel as {version:2, type:"event-control", control:{...}}
// (webrtc-framing.ts decodeTeamProtocolV2EventFrame in the fork) and
// server frames ride back as event payloads (the phone decodes
// frame.payload, remote-peer.ts). In the Bun host the WebRTC peer
// forwards sync controls verbatim to the local events socket, where
// SyncHub answers; here the glue calls the hub directly.
//
// Wiring (coordinator lines in shared files; anchors in the lane
// report):
//
//   - OnEvent, ChannelEvents case → Glue.handleSyncEventsFrame
//     (inline, like the files channel: per-peer frame order matters
//     and Handle is synchronous under the hub's per-client lock).
//   - handleAuthComplete (after authenticated=true) →
//     Glue.syncPeerAuthenticated (hub.OpenClient).
//   - onDisconnected → Glue.syncPeerDisconnected (hub.CloseClient).
//   - peerContext → Glue.noteSyncCapabilities (the phone claims
//     capabilities per RPC frame; the tracked claim gates sync-v1
//     below and refreshes the viewer via hub.SetViewer).
//
// Until SetSyncTransport runs, every entry point here is a no-op
// (handleSyncEventsFrame reports not-handled), so the glue behaves
// exactly as before this lane.

// SyncHub is the transport seam over teamapi.SyncHub (the concrete
// hub from Router.WithSync satisfies it exactly; tests inject a fake).
type SyncHub interface {
	OpenClient(id string, viewer teamapi.SyncViewer)
	CloseClient(id string)
	SetViewer(id string, viewer teamapi.SyncViewer) bool
	Handle(ctx context.Context, id string, msg teamapi.SyncClientMessage) ([]teamapi.SyncServerMessage, error)
}

// SyncSendFunc writes one event payload to one peer. The glue passes
// its sendEvent (post-auth, sequenced); tests pass a capture.
type SyncSendFunc func(peerID string, payload map[string]any)

// SyncHiddenFunc resolves the hidden-agent set for a viewer. Nil (or
// returning nil) means every agent is visible, mirroring peerContext
// today. The daemon wires it to the hidden store it owns.
type SyncHiddenFunc func(memberID string) map[string]bool

// syncPeerState is the transport's per-connection record: the claims
// last seen on the peer's RPC frames and whether the hub client is
// open. Guarded by SyncTransport.mu.
type syncPeerState struct {
	caps   []string
	opened bool
}

// SyncTransport is the sync-v1 glue state: tracked per-peer claims,
// the hub lifecycle (open on auth-complete, close on disconnect,
// viewer refresh on claim change) and the events-channel frame path
// (decode → claim gate → hub.Handle → sequenced event payloads).
// It spawns no goroutines: every method runs on the caller's
// goroutine (the bridge emit path or the RPC goroutine), and no
// transport lock is held across hub calls or sends.
type SyncTransport struct {
	hub       SyncHub
	send      SyncSendFunc
	hiddenFor SyncHiddenFunc
	logf      func(format string, args ...any)

	mu    sync.Mutex
	peers map[string]*syncPeerState
}

// NewSyncTransport builds a transport. A nil hub or send returns nil
// (the setter then leaves the glue unwired). hiddenFor and logf are
// optional.
func NewSyncTransport(hub SyncHub, send SyncSendFunc, hiddenFor SyncHiddenFunc, logf func(format string, args ...any)) *SyncTransport {
	if hub == nil || send == nil {
		return nil
	}
	return &SyncTransport{
		hub:       hub,
		send:      send,
		hiddenFor: hiddenFor,
		logf:      logf,
		peers:     make(map[string]*syncPeerState),
	}
}

func (tr *SyncTransport) log(format string, args ...any) {
	if tr != nil && tr.logf != nil {
		tr.logf(format, args...)
	}
}

// viewer builds the hub viewer for one connection: the peer identity
// snapshotted by the glue, the host protocol, a defensive copy of the
// tracked claims and the hidden set from the hook (cloned: the store
// may hand out its live map).
func (tr *SyncTransport) viewer(memberID, role string, caps []string) teamapi.SyncViewer {
	v := teamapi.SyncViewer{
		MemberID:     memberID,
		Role:         role,
		Protocol:     peerProtocol,
		Capabilities: slices.Clone(caps),
	}
	if tr.hiddenFor != nil {
		if hidden := tr.hiddenFor(memberID); len(hidden) > 0 {
			v.HiddenAgents = make(map[string]bool, len(hidden))
			for id, hiddenFlag := range hidden {
				v.HiddenAgents[id] = hiddenFlag
			}
		}
	}
	return v
}

// peerStateFor returns the per-peer record, creating it when absent.
// The caller holds tr.mu.
func (tr *SyncTransport) peerStateFor(peerID string) *syncPeerState {
	st, ok := tr.peers[peerID]
	if !ok {
		st = &syncPeerState{}
		tr.peers[peerID] = st
	}
	return st
}

// PeerAuthenticated opens the hub client for a freshly authenticated
// connection (auth-complete). Claims reset: a new connection
// re-claims on its first RPC frames (NoteCapabilities), and a stale
// claim from a previous connection must never gate this one open.
func (tr *SyncTransport) PeerAuthenticated(peerID, memberID, role string) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	st := tr.peerStateFor(peerID)
	st.opened = true
	st.caps = nil
	tr.mu.Unlock()
	tr.hub.OpenClient(peerID, tr.viewer(memberID, role, nil))
}

// PeerDisconnected closes the hub client and drops the tracked
// claims (peer disconnect). Safe for unknown peers.
func (tr *SyncTransport) PeerDisconnected(peerID string) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	delete(tr.peers, peerID)
	tr.mu.Unlock()
	tr.hub.CloseClient(peerID)
}

// NoteCapabilities records the capabilities a peer claimed on an RPC
// frame. A changed claim on an open client refreshes the hub viewer
// (SetViewer: producers gate snapshot reads on the claim set);
// unchanged claims are a no-op beyond the map read.
func (tr *SyncTransport) NoteCapabilities(peerID, memberID, role string, caps []string) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	st := tr.peerStateFor(peerID)
	if slices.Equal(st.caps, caps) {
		tr.mu.Unlock()
		return
	}
	st.caps = slices.Clone(caps)
	opened := st.opened
	claimed := slices.Clone(st.caps)
	tr.mu.Unlock()
	if opened {
		tr.hub.SetViewer(peerID, tr.viewer(memberID, role, claimed))
	}
}

// claimsSyncV1 reports whether the peer's tracked claims include
// sync-v1 (the gate the sync lane's WithSync note requires).
func (tr *SyncTransport) claimsSyncV1(peerID string) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	st, ok := tr.peers[peerID]
	if !ok {
		return false
	}
	return slices.Contains(st.caps, teamapi.SyncCapability)
}

// DecodeSyncControlFrame decodes one events-channel payload. ok=true
// means the frame is a sync client message (teamapi's codec accepts
// it; msg is set). A sync-typed frame with invalid fields returns
// ok=true with a non-nil error (teamapi.ErrInvalidSyncMessage) — the
// Bun event-frame decoder rejects the whole frame there. Anything
// else (not JSON, wrong version/type, a non-sync control such as
// runtime-snapshot-request or team-typing) returns ok=false: the
// frame is not this transport's to serve.
func DecodeSyncControlFrame(data any) (msg teamapi.SyncClientMessage, ok bool, err error) {
	var raw []byte
	switch v := data.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return teamapi.SyncClientMessage{}, false, nil
	}
	if len(raw) == 0 {
		return teamapi.SyncClientMessage{}, false, nil
	}
	var envelope struct {
		Version int             `json:"version"`
		Type    string          `json:"type"`
		Control json.RawMessage `json:"control"`
	}
	if jsonErr := json.Unmarshal(raw, &envelope); jsonErr != nil {
		return teamapi.SyncClientMessage{}, false, nil
	}
	if envelope.Version != 2 || envelope.Type != "event-control" || len(envelope.Control) == 0 {
		return teamapi.SyncClientMessage{}, false, nil
	}
	decoded, found, decodeErr := teamapi.DecodeSyncClientMessage(envelope.Control)
	if decodeErr != nil {
		return teamapi.SyncClientMessage{}, true, decodeErr
	}
	if !found {
		return teamapi.SyncClientMessage{}, false, nil
	}
	return decoded, true, nil
}

// HandleFrame serves one events-channel payload for one peer and
// reports (handled, fatal):
//
//   - handled=false: not a sync control frame; the caller leaves it
//     to the other (present or future) events-channel consumers.
//   - handled=true, fatal=false: consumed — answered to the hub, or
//     dropped (pre-auth, or the peer never claimed sync-v1). The
//     drop mirrors the files channel's post-auth gate; a peer that
//     claims sync-v1 on a later RPC frame simply retries.
//   - handled=true, fatal=true: consumed and poisoned — a sync-typed
//     frame the codec rejected, or a hub.Handle error (not open,
//     state too large). The Bun host closes the peer on both (its
//     event-frame decoder throws; a receive on an unopened sync
//     client throws); the caller disconnects the peer.
//
// authenticated is the glue's snapshot of the peer's auth state.
// ctx is the glue lifecycle context (the connection's lifetime).
func (tr *SyncTransport) HandleFrame(peerID string, data any, authenticated bool, ctx context.Context) (handled, fatal bool) {
	if tr == nil || tr.hub == nil {
		return false, false
	}
	msg, isSync, decodeErr := DecodeSyncControlFrame(data)
	if decodeErr == nil && !isSync {
		return false, false
	}
	if !authenticated {
		tr.log("remote: sync frame dropped pre-auth (peer %s)", peerID)
		return true, false
	}
	if decodeErr != nil {
		tr.log("remote: sync frame rejected (peer %s): %v", peerID, decodeErr)
		return true, true
	}
	if !tr.claimsSyncV1(peerID) {
		tr.log("remote: sync frame dropped, peer %s did not claim sync-v1", peerID)
		return true, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if msg.Type == "sync-barrier" {
		return tr.HandleBarrierMessage(peerID, msg, ctx)
	}
	replies, handleErr := tr.hub.Handle(ctx, peerID, msg)
	if handleErr != nil {
		tr.log("remote: sync handle failed (peer %s): %v", peerID, handleErr)
		return true, true
	}
	tr.SendMessages(peerID, replies)
	return true, false
}

// SendMessages writes hub frames to one peer as event payloads (the
// phone's frame.payload decode). Each frame marshals through its
// wire shape into a fresh payload map; an unmarshalable frame is
// logged and skipped (hub values are JSON-safe by construction).
func (tr *SyncTransport) SendMessages(peerID string, msgs []teamapi.SyncServerMessage) {
	if tr == nil || tr.send == nil {
		return
	}
	for _, msg := range msgs {
		payload, err := syncMessagePayload(msg)
		if err != nil {
			tr.log("remote: sync frame marshal failed (peer %s): %v", peerID, err)
			continue
		}
		tr.send(peerID, payload)
	}
}

// syncMessagePayload renders one hub frame as its wire payload map.
func syncMessagePayload(msg teamapi.SyncServerMessage) (map[string]any, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// SetSyncTransport wires the sync-v1 transport into the glue (the
// daemon calls it once at startup, before Start, with the hub from
// Router.WithSync). A nil hub leaves the glue unwired: no client is
// opened and events-channel frames keep their previous behaviour.
func (g *Glue) SetSyncTransport(hub SyncHub, hiddenFor SyncHiddenFunc) {
	if g == nil {
		return
	}
	tr := NewSyncTransport(hub, g.sendEvent, hiddenFor, g.logf)
	g.mu.Lock()
	g.syncTransport = tr
	g.mu.Unlock()
}

// EmitSyncMap writes hub mutation frames (the map returned by
// hub.Changed / ChangedLog / ChangedAll, keyed by client id) to
// their peers as event payloads. It is the daemon mutation-hook
// counterpart of EmitMap: after a mutation, the daemon flushes the
// hub and emits the result here (see the hook list in the lane
// report). Nil-safe and a no-op for empty frames; peers that are
// gone or unauthenticated drop silently inside sendEvent.
func (g *Glue) EmitSyncMap(frames map[string][]teamapi.SyncServerMessage) {
	if g == nil || len(frames) == 0 {
		return
	}
	for peerID, msgs := range frames {
		for _, msg := range msgs {
			payload, err := syncMessagePayload(msg)
			if err != nil {
				g.log("remote: sync frame marshal failed (peer %s): %v", peerID, err)
				continue
			}
			g.sendEvent(peerID, payload)
		}
	}
}

// syncPeerSnapshot reads the identity the viewer is built from plus
// the auth state, under Glue.mu (short critical section; the caller
// must not hold it across hub/send calls).
func (g *Glue) syncPeerSnapshot(peerID string) (memberID, role string, authenticated, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, found := g.peers[peerID]
	if !found {
		return "", "", false, false
	}
	return p.membershipID, p.role, p.authenticated, true
}

// syncPeerAuthenticated opens the sync client for a peer that just
// completed auth (the handleAuthComplete coordinator line).
func (g *Glue) syncPeerAuthenticated(peerID string) {
	if g == nil || g.syncTransport == nil {
		return
	}
	memberID, role, _, ok := g.syncPeerSnapshot(peerID)
	if !ok {
		return
	}
	g.syncTransport.PeerAuthenticated(peerID, memberID, role)
}

// syncPeerDisconnected closes the sync client for a dropped peer
// (the onDisconnected coordinator line).
func (g *Glue) syncPeerDisconnected(peerID string) {
	if g == nil || g.syncTransport == nil {
		return
	}
	g.syncTransport.PeerDisconnected(peerID)
}

// noteSyncCapabilities tracks a peer's claimed capabilities from its
// RPC frames (the peerContext coordinator line) and refreshes the
// hub viewer when the claim changes.
func (g *Glue) noteSyncCapabilities(peerID string, caps []string) {
	if g == nil || g.syncTransport == nil {
		return
	}
	memberID, role, _, ok := g.syncPeerSnapshot(peerID)
	if !ok {
		return
	}
	g.syncTransport.NoteCapabilities(peerID, memberID, role, caps)
}

// handleSyncEventsFrame serves one events-channel payload (the
// OnEvent ChannelEvents coordinator line). It runs inline on the
// bridge emit path — like the files channel — so a peer's sync
// frames reach the hub in arrival order. A fatal outcome (invalid
// sync frame or hub error) disconnects only that peer, never the
// Signal socket.
func (g *Glue) handleSyncEventsFrame(peerID string, data any) bool {
	if g.handleAgentEventsApplySnapshotRequestFrame(peerID, data) {
		return true
	}
	if g == nil || g.syncTransport == nil {
		return false
	}
	_, _, authenticated, _ := g.syncPeerSnapshot(peerID)
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	handled, fatal := g.syncTransport.HandleFrame(peerID, data, authenticated, ctx)
	if fatal {
		g.b.DisconnectPeer(peerID)
	}
	return handled
}
