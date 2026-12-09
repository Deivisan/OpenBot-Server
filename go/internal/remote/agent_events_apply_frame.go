package remote

import (
	"encoding/json"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Runtime-snapshot transport seams (lane agent_events_apply): the
// unicast sender and the runtime-snapshot-request handler the
// agent_events_final emitter needs, added without editing the
// Glue struct or the sync transport — registry keyed by *Glue in
// a sync.Map (the turns-package precedent for per-instance state
// that must not touch shared structs).
//
// Coordinator anchor: handleSyncEventsFrame (sync_transport.go)
// gains one line at the top of its body,
//
//	g.handleAgentEventsApplySnapshotRequestFrame(peerID, data)
//
// before the syncTransport nil check, so snapshot requests are
// served even when the sync transport is unwired. Exact lines in
// docs/lanes/agent_events_apply.md.

// EmitMapToPeer sends one event payload to one peer (post-auth
// only, via sendEvent's own gate: unknown or unauthenticated
// peers drop silently). It is the unicast seam the
// runtime-snapshot request handler answers through
// (teamapi.AgentEventsFinalSnapshotEmitter.HandleRequest).
func (g *Glue) EmitMapToPeer(peerID string, payload map[string]any) {
	if g == nil {
		return
	}
	g.sendEvent(peerID, payload)
}

// agentEventsApplySnapshotHandlers stores the per-glue
// runtime-snapshot-request handler: *Glue -> func(peerID, peer) bool.
// A package-level registry keeps this lane out of the Glue struct
// in remote.go; entries are never removed (one glue per daemon
// lifetime), and SetSnapshotRequestHandler(nil) detaches.
var agentEventsApplySnapshotHandlers sync.Map

// SetSnapshotRequestHandler registers the handler that serves
// runtime-snapshot-request control frames (nil detaches). The
// handler receives the peer id and its PeerContext (identity plus
// claimed capabilities, copied under Glue.mu) and reports whether
// a snapshot was sent; the claim gate itself lives in the handler
// (teamapi emitter). Safe on a nil glue.
func (g *Glue) SetSnapshotRequestHandler(fn func(peerID string, peer teamapi.PeerContext) bool) {
	if g == nil {
		return
	}
	if fn == nil {
		agentEventsApplySnapshotHandlers.Delete(g)
		return
	}
	agentEventsApplySnapshotHandlers.Store(g, fn)
}

func (g *Glue) snapshotRequestHandlerNow() func(peerID string, peer teamapi.PeerContext) bool {
	if g == nil {
		return nil
	}
	value, ok := agentEventsApplySnapshotHandlers.Load(g)
	if !ok {
		return nil
	}
	fn, _ := value.(func(peerID string, peer teamapi.PeerContext) bool)
	return fn
}

// AgentEventsApplyIsSnapshotRequest reports whether one
// events-channel payload is a runtime-snapshot-request control
// frame: the v2 event-control envelope whose control.type is
// "runtime-snapshot-request" (the same envelope DecodeSyncControl-
// Frame accepts for sync frames; anything else — not JSON, wrong
// version/type, a sync or typing control — is not this frame).
func AgentEventsApplyIsSnapshotRequest(data any) bool {
	var raw []byte
	switch v := data.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return false
	}
	if len(raw) == 0 {
		return false
	}
	var envelope struct {
		Version int             `json:"version"`
		Type    string          `json:"type"`
		Control json.RawMessage `json:"control"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false
	}
	if envelope.Version != 2 || envelope.Type != "event-control" || len(envelope.Control) == 0 {
		return false
	}
	var control struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(envelope.Control, &control) == nil && control.Type == "runtime-snapshot-request"
}

// handleAgentEventsApplySnapshotRequestFrame serves one
// events-channel payload when a snapshot handler is registered
// and the frame is a runtime-snapshot-request. It reports true
// when the frame was consumed here (served to an authenticated
// peer, or dropped pre-auth like the sync transport drops its
// frames) and false when the caller should fall through to the
// other events-channel consumers. The peer context is snapshotted
// under Glue.mu with a defensive copy of the claimed capabilities
// (the EmitMapForPeers precedent); no lock is held across the
// handler call, which may build a snapshot and send on the bridge.
func (g *Glue) handleAgentEventsApplySnapshotRequestFrame(peerID string, data any) bool {
	handler := g.snapshotRequestHandlerNow()
	if handler == nil || !AgentEventsApplyIsSnapshotRequest(data) {
		return false
	}
	g.mu.Lock()
	p, ok := g.peers[peerID]
	if !ok || !p.authenticated {
		g.mu.Unlock()
		return true // consumed and dropped pre-auth (sync precedent)
	}
	peer := teamapi.PeerContext{
		SessionID:    p.sessionID,
		MemberID:     p.membershipID,
		Role:         p.role,
		Protocol:     peerProtocol,
		Capabilities: append([]string(nil), p.caps...),
	}
	g.mu.Unlock()
	handler(peerID, peer)
	return true
}
