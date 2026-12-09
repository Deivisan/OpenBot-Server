package remote

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// TestPeerRoleThreaded: a member-role peer authenticates (the old
// auth check admitted only owner/host tickets) and its role reaches
// the router's PeerContext, where the admin gate refuses it.
func TestPeerRoleThreaded(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	account.role = "member"
	router := teamapi.NewRouter(nil, "0.0.0-test")
	router.WithHiddenAgents(hidden.Load(t.TempDir()))
	br := &fakeBridge{}
	g := NewGlue(Config{
		Account:            account,
		Router:             router,
		Files:              files.New(t.TempDir()),
		Bridge:             br,
		ReconnectDelay:     50 * time.Millisecond,
		TerminalRetryDelay: 50 * time.Millisecond,
	})
	if g == nil {
		t.Fatal("NewGlue returned nil")
	}

	priv, pub := pairPeerWithRole(t, g, "peer-1", "session-1", "member")
	authPeer(t, g, br, account, "peer-1", priv, pub)

	peer := g.peerContext("peer-1", webrtc.RPCRequest{})
	if peer.Role != "member" {
		t.Fatalf("peerContext.Role = %q, want member", peer.Role)
	}
	if peer.MemberID != "member-1" || peer.SessionID != "session-1" {
		t.Fatalf("peerContext = %+v, want member-1/session-1", peer)
	}

	// The admin gate sees the member role: set is 403, read is 200.
	ctx := context.Background()
	if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents/set", peer, json.RawMessage(`{"agentId":"a1","hidden":true}`)); res.Status != 403 {
		t.Errorf("hidden set as member status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/hidden-agents", peer, json.RawMessage(`{}`)); res.Status != 200 {
		t.Errorf("hidden read as member status = %d, want 200", res.Status)
	}
}

// TestPeerRoleMismatch: a ticket whose role disagrees with the role
// Signal attested for the peer fails auth (no auth-ready).
func TestPeerRoleMismatch(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	account.role = "owner" // ticket says owner...
	g, br := testGlue(t, account)
	// ...but Signal attested member for this peer.
	priv, pub := pairPeerWithRole(t, g, "peer-1", "session-1", "member")
	authPeerFails(t, g, br, account, "peer-1", priv, pub)
}

// authPeerFails runs the auth handshake (same transcript as authPeer)
// and requires that no auth-ready frame follows.
func authPeerFails(t *testing.T, g *Glue, br *fakeBridge, account *fakeAccount, peerID string, clientPriv ed25519.PrivateKey, clientPubPEM string) {
	t.Helper()
	clientNonce := randNonce()
	transcript := webrtc.AuthTranscript(account.HostID(), account.sessionID, "client-ticket-ok", clientPubPEM, clientNonce, "", "BB:CLIENT:FP", "AA:HOST:FP")
	sig := webrtc.SignTranscript(clientPriv, transcript)
	g.handleAuthInit(peerID, map[string]any{
		"version":         2,
		"type":            "auth-init",
		"ticket":          "client-ticket-ok",
		"clientPublicKey": clientPubPEM,
		"clientNonce":     clientNonce,
		"signature":       sig,
	})
	for _, f := range br.sentFrames(webrtc.ChannelRPC) {
		if f["type"] == "auth-ready" {
			t.Fatal("auth-ready sent for a role-mismatched ticket")
		}
	}
}
