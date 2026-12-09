package remote

import (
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

// peerContext builds the authenticated peer's teamapi context for one
// RPC request: session id, member id and team role from the peer
// announcement + verified ticket, protocol from the host maximum,
// capabilities from the phone's per-request claimed list
// (RPCPayload.Capabilities — the phone sends
// teamCapabilitiesForProtocol on every request).
func (g *Glue) peerContext(peerID string, req webrtc.RPCRequest) teamapi.PeerContext {
	g.mu.Lock()
	p, ok := g.peers[peerID]
	g.mu.Unlock()
	peer := teamapi.PeerContext{
		Protocol:     peerProtocol,
		Capabilities: req.Payload.Capabilities,
	}
	if !ok {
		return peer
	}
	peer.SessionID = p.sessionID
	peer.MemberID = p.membershipID
	peer.Role = p.role
	return peer
}
