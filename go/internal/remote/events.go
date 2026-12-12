package remote

import (
	"encoding/json"
	"os"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// debugFramesLog gates the metadata-only transport trace
// (env OPENBOT_HEADLESS_DEBUG_FRAMES=1, the Bun frame-debug switch
// name). Off by default: the shipped binary must not log every
// lifecycle event. The debug probe ring (/v1/debug/events) always
// records — bounded, in-memory, no log volume.
var debugFramesLog = os.Getenv("OPENBOT_HEADLESS_DEBUG_FRAMES") == "1"

// Events broadcast turn and system events to authenticated peers on
// the events channel. Each peer gets its own sequence (1 after the
// event-reset that followed auth-complete); unauthenticated peers get
// nothing, and a send to a dead peer fails silently (its state was
// purged on disconnect, so the pending event is dropped with it).
//
// Live voice is out of scope (see doc.go): there is no live-voice
// emitter here. The daemon's turn driver feeds EmitTurnEvent and its
// turn-failure hook feeds EmitMap.

// agentTurnRetryCapability gates the error-frame retry offer
// (Bun strips `retry` for peers that never claimed it).
const agentTurnRetryCapability = "agent-turn-retry-v1"

// EmitTurnEvent broadcasts one turn driver event to peers.
// Internal-only driver signals never reach the wire:
// `agent_message_chunk` (chunks travel as conversation-delta via
// the delta tracker; the type exists in no contract event set)
// and `turn/subagents/updated` (internal backend notification;
// the app learns subagents from snapshots). Quiet routine runs
// drop everything except their completion, which flows through
// the projector chain: capable peers get the silent
// quiet-turn-completed (quiet-turn-v1 is announced), incapable
// peers get dropped by the projector — matching Bun.
func (g *Glue) EmitTurnEvent(ev turns.Event) {
	switch ev.Type {
	case "agent_message_chunk", "turn/subagents/updated":
		return
	}
	if ev.Quiet && ev.Type != "turn-completed" {
		return
	}
	g.EmitMapForPeers(ev.Map(), func(payload map[string]any, peer teamapi.PeerContext) map[string]any {
		projected := ReasoningApplyProjectTurnEventForPeer(payload, peer)
		if projected == nil {
			return nil
		}
		if _, hasRetry := projected["retry"]; hasRetry && !teamapi.TurnsExtPeerHasCapability(peer, agentTurnRetryCapability) {
			delete(projected, "retry")
		}
		return projected
	})
}

// EmitMap broadcasts one event payload (already a wire map, e.g. a
// queue failure frame) to every authenticated peer.
func (g *Glue) EmitMap(payload map[string]any) {
	g.mu.Lock()
	targets := make([]string, 0, len(g.peers))
	for id, p := range g.peers {
		if p.authenticated {
			targets = append(targets, id)
		}
	}
	g.mu.Unlock()
	for _, id := range targets {
		g.sendEvent(id, payload)
	}
}

// EmitMapForPeers broadcasts one event payload, projecting it per
// peer first: project receives a fresh deep copy of the payload
// (JSON round-trip — the same bytes the wire carries) and the
// peer's context (identity fields plus the last claimed capability
// list), and returns what that peer sees (nil drops the peer). The
// queue-changed fan-out uses it for the hold/welcome projections
// (teamapi.WireQueueChangedForPeer / WireQueueEventWelcomeForPeer).
func (g *Glue) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	g.EmitMapForPeersExcept(payload, nil, project)
}

// EmitMapForPeersExcept omits connections that already received the update
// over a subscription. The exclusion keys are transport peer IDs.
func (g *Glue) EmitMapForPeersExcept(payload map[string]any, skip map[string]bool, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	type target struct {
		id   string
		peer teamapi.PeerContext
	}
	g.mu.Lock()
	targets := make([]target, 0, len(g.peers))
	for id, p := range g.peers {
		if !p.authenticated || skip[id] {
			continue
		}
		targets = append(targets, target{id, teamapi.PeerContext{
			SessionID:    p.sessionID,
			MemberID:     p.membershipID,
			Role:         p.role,
			Protocol:     peerProtocol,
			Capabilities: append([]string(nil), p.caps...),
		}})
	}
	g.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	for _, t := range targets {
		var fresh map[string]any
		if err := json.Unmarshal(raw, &fresh); err != nil {
			continue
		}
		if projected := project(fresh, t.peer); projected != nil {
			g.sendEvent(t.id, projected)
		}
	}
}

// sendEvent sends one event frame on the events channel (post-auth
// only). The sequence rides at the top level of the wire frame
// ({version:2,type:"event",sequence,payload}), as the contract decoder
// requires; the payload itself carries no sequence field.
func (g *Glue) sendEvent(peerID string, payload map[string]any) {
	p := g.peer(peerID)
	if p == nil {
		return
	}
	p.eventMu.Lock()
	defer p.eventMu.Unlock()

	g.mu.Lock()
	ready := g.peers[peerID] == p && p.authenticated
	g.mu.Unlock()
	if !ready {
		return
	}

	seq := p.nextSeq
	raw, err := webrtc.MarshalEvent(payload, seq)
	if err != nil {
		return
	}
	p.nextSeq++
	itemType, _ := payload["itemType"].(string)
	evtType, _ := payload["type"].(string)
	g.debugProbe.Record(seq, evtType, len(raw), itemType)
	err = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
	if debugFramesLog {
		g.log("evt seq=%d type=%s bytes=%d sent=%t", seq, evtType, len(raw), err == nil)
	}
}

// sendEventReset sends the standalone event-reset frame
// ({version:2,type:"event-reset",nextSequence}) before the first event
// of a peer. The reset consumes the current sequence slot, so
// nextSequence is the sequence the first real event will carry. The
// auth handler holds p.eventMu through this write.
func (g *Glue) sendEventReset(peerID string, p *peerState) {
	if g.peer(peerID) != p {
		return
	}
	p.nextSeq++

	raw, err := webrtc.MarshalEventReset(p.nextSeq)
	if err != nil {
		return
	}
	err = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
	if debugFramesLog {
		g.log("wire out channel=events type=event-reset next=%d sent=%t", p.nextSeq, err == nil)
	}
}

func traceInboundFrame(data any) (string, int) {
	var text string
	switch v := data.(type) {
	case []byte:
		return "binary", len(v)
	case string:
		text = v
	default:
		return "unknown", 0
	}
	var frame struct {
		Type    string `json:"type"`
		Control struct {
			Type string `json:"type"`
		} `json:"control"`
	}
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		return "invalid", len(text)
	}
	kind := frame.Type
	if kind == "event-control" {
		kind = frame.Control.Type
	}
	if teamapi.IsSyncClientMessageType(kind) {
		return kind, len(text)
	}
	switch kind {
	case "request", "auth-init", "auth-complete", "event-ack", "runtime-snapshot-request",
		"team-typing", "file-open", "file-complete", "file-cancel", "file-ack":
		return kind, len(text)
	default:
		return "unknown", len(text)
	}
}
