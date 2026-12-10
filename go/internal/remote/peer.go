package remote

import (
	"slices"
	"strconv"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// peerProtocol is the team protocol the host speaks to authenticated
// peers: the current maximum (10, the same value Compatibility()
// advertises). The phone never sends the negotiated protocol per
// request — the v2 frame carries no protocol field, only the version
// (2) and the per-request claimed capability lists — so the viewer
// protocol for member-scoped routes is the host's current protocol.
// PERGUNTA ao orquestrador: negotiate and store the protocol per peer
// from the compatibility exchange instead of using the host maximum?
// The push service only uses the protocol for the hidden-agents lookup
// (nil hook in this host) and for the stored registration record, so
// the constant is safe until that negotiation exists.
const peerProtocol = 10

// SetPeerCapabilitiesHook wires the per-frame capability observer
// (daemon → turns.Driver.NoteClientCapabilities). Nil-safe; until set,
// no client ever arms a permission hold.
func (g *Glue) SetPeerCapabilitiesHook(fn func(caps []string)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.onPeerCapabilities = fn
	g.mu.Unlock()
}

// peerContext builds the authenticated peer's teamapi context for one
// RPC request: session id, member id and team role from the peer
// announcement + verified ticket, protocol from the host maximum,
// capabilities from the phone's per-request claimed list
// (RPCPayload.Capabilities + Absent — the phone sends
// teamCapabilitiesForProtocol on every request). Protocol-10 lists
// are V10-encoded (baseline implied by omission), so the claim set
// is expanded (baseline − absent) before any gate sees it; a
// request carrying no lists at all reuses the peer's cached claims
// instead of presenting an empty set.
func (g *Glue) peerContext(peerID string, req webrtc.RPCRequest) teamapi.PeerContext {
	hasClaims := req.Payload.Absent != nil || len(req.Payload.Capabilities) > 0
	// Bun discrimination (team-webrtc-host-peer.ts): the peer sends
	// V10 lists only when its capability list carries the
	// capability-baseline-v1 marker; then absent may be omitted
	// (meaning "claims every baseline capability"). Without the
	// marker the list is a plain pre-V10 claim set, taken verbatim.
	claimed := req.Payload.Capabilities
	if slices.Contains(claimed, "capability-baseline-v1") {
		absent := req.Payload.Absent
		if absent == nil {
			absent = []string{}
		}
		claimed = teamapi.ExpandV10Claims(claimed, absent)
	}
	g.mu.Lock()
	p, ok := g.peers[peerID]
	if ok && hasClaims {
		p.caps = claimed
	}
	caps := claimed
	if !hasClaims && ok {
		caps = append([]string(nil), p.caps...)
	}
	g.mu.Unlock()
	peer := teamapi.PeerContext{
		Protocol:     peerProtocol,
		Capabilities: caps,
	}
	if hasClaims && g.onPeerCapabilities != nil {
		g.onPeerCapabilities(caps)
	}
	g.noteSyncCapabilities(peerID, caps)
	if !ok {
		return peer
	}
	peer.SessionID = p.sessionID
	peer.MemberID = p.membershipID
	peer.Role = p.role
	if hasClaims {
		g.debugProbe.SetPeer(peerID, peer.SessionID, strconv.Itoa(peerProtocol), req.Payload.Capabilities, claimed)
	}
	return peer
}
