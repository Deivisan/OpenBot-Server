package remote

import (
	"encoding/json"
	"os"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// debugFramesLog gates the compact lifecycle log in sendEvent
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

// EmitTurnEvent broadcasts one turn driver event, skipping quiet
// routine runs (their chunks never reach the app).
func (g *Glue) EmitTurnEvent(ev turns.Event) {
	if ev.Quiet {
		return
	}
	g.EmitMapForPeers(ev.Map(), ReasoningApplyProjectTurnEventForPeer)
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
	type target struct {
		id   string
		peer teamapi.PeerContext
	}
	g.mu.Lock()
	targets := make([]target, 0, len(g.peers))
	for id, p := range g.peers {
		if !p.authenticated {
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
	g.mu.Lock()
	p, ok := g.peers[peerID]
	if !ok || !p.authenticated {
		g.mu.Unlock()
		return
	}
	seq := p.nextSeq
	p.nextSeq++
	g.mu.Unlock()

	raw, err := webrtc.MarshalEvent(payload, seq)
	if err != nil {
		return
	}
	// Compact lifecycle log (scroll/flicker + turn closure
	// tracing), env-gated: see debugFramesLog.
	if debugFramesLog {
		if typ, _ := payload["type"].(string); typ != "" {
			switch typ {
			case "turn-started", "turn-completed", "runtime-snapshot", "conversation", "conversation-invalidated", "sync-changes":
				g.log("evt seq=%d type=%s bytes=%d", seq, typ, len(raw))
			}
		}
	}
	itemType, _ := payload["itemType"].(string)
	evtType, _ := payload["type"].(string)
	g.debugProbe.Record(seq, evtType, len(raw), itemType)
	_ = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
}

// sendEventReset sends the standalone event-reset frame
// ({version:2,type:"event-reset",nextSequence}) before the first event
// of a peer. The reset consumes the current sequence slot, so
// nextSequence is the sequence the first real event will carry.
func (g *Glue) sendEventReset(peerID string) {
	g.mu.Lock()
	p, ok := g.peers[peerID]
	if !ok || !p.authenticated {
		g.mu.Unlock()
		return
	}
	p.nextSeq++
	next := p.nextSeq
	g.mu.Unlock()

	raw, err := webrtc.MarshalEventReset(next)
	if err != nil {
		return
	}
	_ = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
}
