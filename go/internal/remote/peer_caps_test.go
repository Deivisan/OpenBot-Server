package remote

import (
	"slices"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// TestPeerContextExpandsV10Claims pins the V10 claim expansion at the
// peer boundary: a protocol-10 phone sends only non-baseline claims
// in `capabilities` plus the baseline it does NOT hold in `absent`.
// Without expansion the per-peer gates (sync collections, push
// registration, analytics) refused baseline capabilities the peer
// actually claims (device: hidden-agents.v1 sync-unavailable, push
// 400s). A request carrying no lists reuses the cached claims.
func TestPeerContextExpandsV10Claims(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	router := teamapi.NewRouter(nil, "0.0.0-test")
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
	priv, pub := pairPeerWithRole(t, g, "peer-1", "session-1", "owner")
	authPeer(t, g, br, account, "peer-1", priv, pub)

	// V10 list (baseline marker present, absent omitted on the wire
	// meaning "claims every baseline"): expansion adds the baseline.
	req := webrtc.RPCRequest{Payload: webrtc.RPCPayload{
		Capabilities: []string{"sync-v1", "capability-baseline-v1"},
	}}
	peer := g.peerContext("peer-1", req)
	for _, want := range []string{"sync-v1", "agent-hidden-v1", "push-notifications-v1", "host-analytics"} {
		if !slices.Contains(peer.Capabilities, want) {
			t.Errorf("expanded caps missing %q (have %d caps)", want, len(peer.Capabilities))
		}
	}

	// A baseline cap named in absent stays out.
	req.Payload.Absent = []string{"agent-hidden-v1"}
	peer = g.peerContext("peer-1", req)
	if slices.Contains(peer.Capabilities, "agent-hidden-v1") {
		t.Errorf("absent agent-hidden-v1 still claimed")
	}
	if !slices.Contains(peer.Capabilities, "push-notifications-v1") {
		t.Errorf("push-notifications-v1 lost after absent update")
	}

	// No lists on the request: cached claims are reused, not emptied.
	peer = g.peerContext("peer-1", webrtc.RPCRequest{})
	if !slices.Contains(peer.Capabilities, "push-notifications-v1") {
		t.Errorf("empty-list request dropped cached caps (%d caps)", len(peer.Capabilities))
	}
}
