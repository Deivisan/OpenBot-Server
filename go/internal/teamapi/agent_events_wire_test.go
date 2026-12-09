package teamapi

// Hermetic tests for the agent-events wire adapter (lane
// agent_events_wire): a fake EmitMapForPeers emitter applying the
// real projector per simulated peer, like remote.Glue does. No
// network, no bridge, no real userData.

import (
	"testing"
)

// agentEventsWireFakeEmitter simulates the authenticated peers of
// remote.Glue: each payload is projected per peer and only
// non-nil projections are "delivered" to that peer.
type agentEventsWireFakeEmitter struct {
	peers     []PeerContext
	delivered map[string][]map[string]any
	calls     int
}

func newAgentEventsWireFakeEmitter(peers ...PeerContext) *agentEventsWireFakeEmitter {
	return &agentEventsWireFakeEmitter{
		peers:     peers,
		delivered: make(map[string][]map[string]any),
	}
}

func (f *agentEventsWireFakeEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, PeerContext) map[string]any) {
	f.calls++
	for _, peer := range f.peers {
		fresh := make(map[string]any, len(payload))
		for k, v := range payload {
			fresh[k] = v
		}
		if projected := project(fresh, peer); projected != nil {
			f.delivered[peer.SessionID] = append(f.delivered[peer.SessionID], projected)
		}
	}
}

func agentEventsWireTurnProgress() map[string]any {
	return map[string]any{
		"type": "turn-progress", "agentId": "a1", "threadId": "th1",
		"turnId": "turn-1", "detail": "Gathering the relevant information…",
		"running": true, "activity": "reading",
	}
}

func TestAgentEventsWirePeerHookGatesPerPeer(t *testing.T) {
	claiming := queueExtPeer(10, []string{AgentActivityCapability})
	claiming.SessionID = "s-claim"
	stranger := queueExtPeer(10, nil)
	stranger.SessionID = "s-stranger"
	emitter := newAgentEventsWireFakeEmitter(claiming, stranger)

	hook := AgentEventsPeerHook(emitter)
	if hook == nil {
		t.Fatal("hook nil with a live emitter")
	}
	hook(agentEventsWireTurnProgress())
	if got := emitter.delivered["s-claim"]; len(got) != 1 || got[0]["type"] != "turn-progress" {
		t.Fatalf("claiming peer delivered = %v, want 1 turn-progress", got)
	}
	if got := emitter.delivered["s-stranger"]; len(got) != 0 {
		t.Fatalf("non-claiming peer delivered = %v, want 0 (agent-activity gate)", got)
	}
	// Non-turn-progress payloads pass the projector untouched.
	hook(map[string]any{"type": "queue-changed"})
	if len(emitter.delivered["s-claim"]) != 2 || len(emitter.delivered["s-stranger"]) != 1 {
		t.Fatalf("pass-through delivered claim=%v stranger=%v, want 2/1",
			emitter.delivered["s-claim"], emitter.delivered["s-stranger"])
	}
	if emitter.calls != 2 {
		t.Fatalf("emitter calls = %d, want 2", emitter.calls)
	}
}

func TestAgentEventsWireNilEmitterHookStaysUnannounced(t *testing.T) {
	if hook := AgentEventsPeerHook(nil); hook != nil {
		t.Fatal("nil emitter produced a non-nil hook (would fake the announce gate)")
	}
	var typedNil *agentEventsWireFakeEmitter
	if hook := AgentEventsPeerHook(typedNil); hook != nil {
		t.Fatal("typed-nil emitter produced a non-nil hook (typed-nil trap)")
	}
	if AgentEventsEmitForPeers(nil, agentEventsWireTurnProgress()) {
		t.Fatal("emit reported success with a nil emitter")
	}
	if AgentEventsEmitForPeers(typedNil, agentEventsWireTurnProgress()) {
		t.Fatal("emit reported success with a typed-nil emitter")
	}
	fake := newAgentEventsWireFakeEmitter(queueExtPeer(10, []string{AgentActivityCapability}))
	if !AgentEventsEmitForPeers(fake, agentEventsWireTurnProgress()) || fake.calls != 1 {
		t.Fatalf("live emit calls = %d, want 1", fake.calls)
	}
	if AgentEventsEmitForPeers(fake, nil) {
		t.Fatal("emit reported success with a nil payload")
	}

	// End to end at the gate: a deps built from a nil-emitter hook
	// announces nothing.
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:        sqlStore,
		ActivityHook: AgentEventsPeerHook(nil),
	})
	if len(announced) != 0 || capabilityAnnounced(router, AgentActivityCapability) {
		t.Fatalf("announced = %v, want none without a wired emitter", announced)
	}
}

func TestAgentEventsWireLazyResolver(t *testing.T) {
	if hook := AgentEventsPeerHookFromResolver(nil); hook != nil {
		t.Fatal("nil resolver produced a non-nil hook")
	}
	claiming := queueExtPeer(10, []string{AgentActivityCapability})
	claiming.SessionID = "s-claim"
	fake := newAgentEventsWireFakeEmitter(claiming)

	// Bridge not built yet: hook exists (announce claim is the
	// wiring, not the bridge), events drop silently.
	var current AgentEventsPeerEmitter
	hook := AgentEventsPeerHookFromResolver(func() AgentEventsPeerEmitter { return current })
	if hook == nil {
		t.Fatal("lazy hook nil")
	}
	hook(agentEventsWireTurnProgress())
	if fake.calls != 0 {
		t.Fatalf("calls before bridge = %d, want 0", fake.calls)
	}
	// Bridge appears (daemon late remoteGlue): same hook delivers.
	current = fake
	hook(agentEventsWireTurnProgress())
	if fake.calls != 1 || len(fake.delivered["s-claim"]) != 1 {
		t.Fatalf("after bridge calls=%d delivered=%v, want 1/1", fake.calls, fake.delivered["s-claim"])
	}
}
