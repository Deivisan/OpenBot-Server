package remote

// Hermetic integration test for lane agent_events_wire_final: the
// coordinator line at the top of handleSyncEventsFrame (before the
// syncTransport nil check) must serve runtime-snapshot-request
// frames even when the sync transport is unwired, through a real
// Router + AgentEventsApplyWiring attach (the three capabilities
// announced) and the fake bridge. Pre-auth frames are consumed
// and dropped; non-snapshot frames fall through. Reuses the
// agent_events_apply test helpers (same package).

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

func TestAgentEventsWireFinalSyncFrameDispatchAnnouncesAndServes(t *testing.T) {
	sqlStore := agentEventsApplyTestStore(t)
	router := teamapi.NewRouter(sqlStore, "test")
	driver := &turns.Driver{}
	account := &fakeAccount{state: "signed_in", hostID: "host-1", hostName: "test"}
	glue, br := testGlue(t, account)
	// testGlue never installs a sync transport: the snapshot
	// dispatch must work before the syncTransport nil check.
	if glue.syncTransport != nil {
		t.Fatal("test setup: sync transport must be nil for this test")
	}

	wiring := NewAgentEventsApplyWiring(driver)
	wiring.ResolveGlue = func() *Glue { return glue }
	attachment := wiring.Attach(router, nil, sqlStore)
	for _, name := range []string{
		teamapi.AgentRuntimeSnapshotsCapability,
		teamapi.AgentExtBackgroundWorkCapability,
		teamapi.AgentExtPlanStepsCapability,
	} {
		if !agentEventsApplyHas(attachment.Announced, name) {
			t.Fatalf("attached announced = %v, want %q present", attachment.Announced, name)
		}
		found := false
		for _, capName := range router.Capabilities() {
			if capName == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("router capabilities = %v, want %q announced", router.Capabilities(), name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Authenticated peer claiming runtime-snapshots.
	pairPeer(t, glue, "peer-1", "sess-1")
	glue.mu.Lock()
	peer := glue.peers["peer-1"]
	peer.authenticated = true
	peer.sessionID = "sess-1"
	peer.membershipID = "member-1"
	peer.role = "owner"
	peer.caps = []string{teamapi.AgentRuntimeSnapshotsCapability}
	glue.mu.Unlock()

	frame := agentEventsApplySnapshotRequestFrame(t)
	if !glue.handleSyncEventsFrame("peer-1", frame) {
		t.Fatal("handleSyncEventsFrame must consume a snapshot-request even with nil syncTransport")
	}
	payloads := agentEventsApplyEventPayloads(br.sentFrames(webrtc.ChannelEvents))
	if len(payloads) != 1 || payloads[0]["type"] != "runtime-snapshot" {
		t.Fatalf("bridge event payloads = %+v, want one unicast runtime-snapshot", payloads)
	}

	// Pre-auth peer: consumed and dropped, nothing sent.
	pairPeer(t, glue, "peer-2", "sess-2")
	before := len(br.sentFrames(webrtc.ChannelEvents))
	if !glue.handleSyncEventsFrame("peer-2", frame) {
		t.Fatal("pre-auth snapshot-request must be consumed (dropped)")
	}
	if after := br.sentFrames(webrtc.ChannelEvents); len(after) != before {
		t.Fatalf("pre-auth peer leaked %d frames, want 0 new", len(after)-before)
	}

	// Non-snapshot control frames fall through to the sync
	// transport (unwired here, so not handled).
	syncFrame := `{"version":2,"type":"event-control","control":{"type":"sync-snapshot"}}`
	if glue.handleSyncEventsFrame("peer-1", syncFrame) {
		t.Fatal("non-snapshot frame must fall through")
	}

	// Nil glue: no panic, not handled (the dispatch line runs
	// before the nil check inside handleSyncEventsFrame).
	var nilGlue *Glue
	if nilGlue.handleSyncEventsFrame("peer-1", frame) {
		t.Fatal("nil glue must not handle frames")
	}
}
