package remote

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Auth is the Team v2 Ed25519 handshake (openbot-team-v2-auth), ported
// from the harness: the phone proves its ticket with a signature over
// the auth transcript, the host answers with its own signature, and the
// nonces are confirmed before the peer is trusted.
//
// Auth failure closes ONLY the peer (DisconnectPeer), never the Signal
// socket (AGENTS.md: device-bugs-2026-12-08).

// handleAuthInit verifies a phone ticket and its Ed25519 signature over
// the auth transcript, then answers auth-ready with the host nonce and
// the host signature. Any failure disconnects the peer.
func (g *Glue) handleAuthInit(peerID string, frame map[string]any) {
	ticket, _ := frame["ticket"].(string)
	clientPubPEM, _ := frame["clientPublicKey"].(string)
	clientNonce, _ := frame["clientNonce"].(string)
	signature, _ := frame["signature"].(string)

	fail := func() {
		g.b.DisconnectPeer(peerID)
	}
	g.mu.Lock()
	p, ok := g.peers[peerID]
	if !ok {
		g.mu.Unlock()
		return
	}
	// Snapshot the handshake inputs under the lock; the account calls
	// below may block and must not hold it.
	sessionID := p.sessionID
	clientFP := p.clientFP
	hostFP := p.hostFP
	peerRole := p.role
	g.mu.Unlock()

	claims, err := g.account.VerifyClientTicket(g.ctx, ticket)
	if err != nil {
		fail()
		return
	}
	// Claims the issuer includes must agree with this host and this
	// peer; absent claims are not fatal (the issuer decides what it
	// attests).
	if v, ok := claims["hostId"].(string); ok && v != "" && v != g.account.HostID() {
		fail()
		return
	}
	if v, ok := claims["sessionId"].(string); ok && v != "" && v != sessionID {
		fail()
		return
	}
	// The ticket role is the member's team role (owner/admin/member —
	// the same domain VerifyClientTicket and the Signal peer-ready
	// decoder enforce). It must agree with the role Signal attested
	// for this peer; a mismatch means the ticket is not this peer's.
	// The old check admitted only owner/host, so admin/member peers
	// could never authenticate even though their tickets verify:
	// the ticket role is the member role, not the host role (fork
	// central-auth-manager.ts validates owner/admin/member).
	if v, ok := claims["role"].(string); ok && v != "" {
		if v != "owner" && v != "admin" && v != "member" {
			fail()
			return
		}
		if peerRole != "" && v != peerRole {
			fail()
			return
		}
	}
	if v, ok := claims["clientPublicKey"].(string); ok && v != "" && v != clientPubPEM {
		fail()
		return
	}
	// The transcript the client signs has "" in the hostNonce slot.
	transcript := webrtc.AuthTranscript(g.account.HostID(), sessionID, ticket, clientPubPEM, clientNonce, "", clientFP, hostFP)
	if !webrtc.VerifyTranscript(clientPubPEM, transcript, signature) {
		fail()
		return
	}

	hostNonce := randNonce()
	hostTranscript := webrtc.AuthTranscript(g.account.HostID(), sessionID, ticket, clientPubPEM, clientNonce, hostNonce, clientFP, hostFP)
	priv, err := g.account.HostPrivateKey()
	if err != nil {
		fail()
		return
	}
	hostSig := webrtc.SignTranscript(priv, hostTranscript)

	g.mu.Lock()
	if p, ok := g.peers[peerID]; ok {
		p.clientNonce = clientNonce
		p.hostNonce = hostNonce
		p.clientPubPEM = clientPubPEM
	}
	g.mu.Unlock()

	g.sendJSON(peerID, webrtc.ChannelRPC, map[string]any{
		"version":   2,
		"type":      "auth-ready",
		"hostNonce": hostNonce,
		"signature": hostSig,
	})
}

// handleAuthComplete verifies the nonces and replies auth-confirmed,
// then sends event-reset{nextSequence} before the first event of this
// peer. Any mismatch disconnects the peer.
func (g *Glue) handleAuthComplete(peerID string, frame map[string]any) {
	clientNonce, _ := frame["clientNonce"].(string)
	hostNonce, _ := frame["hostNonce"].(string)

	g.mu.Lock()
	p, ok := g.peers[peerID]
	if !ok || p.clientNonce != clientNonce || p.hostNonce != hostNonce {
		g.mu.Unlock()
		g.b.DisconnectPeer(peerID)
		return
	}
	p.authenticated = true
	p.nextSeq = 1
	sessionID := p.sessionID
	g.mu.Unlock()
	g.syncPeerAuthenticated(peerID)

	// The session's path is back: a connected, not-away phone drops
	// held events (it saw them in the app). Nil push = no-op.
	if g.push != nil && sessionID != "" {
		g.push.Reconnected(sessionID)
	}

	g.sendJSON(peerID, webrtc.ChannelRPC, map[string]any{
		"version": 2,
		"type":    "auth-confirmed",
	})
	// event-reset before the first event of this peer (AGENTS.md); the
	// reset frame itself carries sequence 1.
	g.sendEvent(peerID, map[string]any{
		"type":         "event-reset",
		"nextSequence": 1,
	})
}
