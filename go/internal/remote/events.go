package remote

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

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
	g.EmitMap(ev.Map())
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

// sendEvent sends one event frame on the events channel (post-auth
// only). The payload gets a sequence number (1 after event-reset). The
// payload map is copied per peer so concurrent broadcasts never share
// the sequence slot.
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

	frame := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		frame[k] = v
	}
	frame["sequence"] = seq
	raw, err := webrtc.MarshalEvent(frame)
	if err != nil {
		return
	}
	_ = g.b.Send(peerID, webrtc.ChannelEvents, string(raw))
}
