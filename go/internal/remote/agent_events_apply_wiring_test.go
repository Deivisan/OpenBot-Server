package remote

// Hermetic tests for the agent-events apply wiring (lane
// agent_events_apply): Attach idempotency and announce gating,
// the lazy-glue snapshot-request frame path, the pure frame
// decoder, EmitMapToPeer and the end-to-end plan-feed → snapshot
// flow. Fakes + a t.TempDir() SQLite store only — no network, no
// real userData, no keys.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// agentEventsApplyFakeEmitter simulates the glue's authenticated
// peers: project per peer (JSON round-trip like EmitMapForPeers),
// deliver non-nil projections.
type agentEventsApplyFakeEmitter struct {
	mu        sync.Mutex
	peers     []teamapi.PeerContext
	delivered map[string][]map[string]any
	calls     int
}

func newAgentEventsApplyFakeEmitter() *agentEventsApplyFakeEmitter {
	return &agentEventsApplyFakeEmitter{
		peers: []teamapi.PeerContext{
			{SessionID: "s-claim", MemberID: "m1", Protocol: 10, Capabilities: []string{
				teamapi.AgentRuntimeSnapshotsCapability,
				teamapi.AgentExtBackgroundWorkCapability,
				teamapi.AgentExtPlanStepsCapability,
			}},
			{SessionID: "s-stranger", MemberID: "m2", Protocol: 10},
		},
		delivered: make(map[string][]map[string]any),
	}
}

func (f *agentEventsApplyFakeEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	for _, peer := range f.peers {
		var fresh map[string]any
		if err := json.Unmarshal(raw, &fresh); err != nil {
			continue
		}
		if projected := project(fresh, peer); projected != nil {
			f.delivered[peer.SessionID] = append(f.delivered[peer.SessionID], projected)
		}
	}
}

func (f *agentEventsApplyFakeEmitter) forPeer(sessionID string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.delivered[sessionID]...)
}

// agentEventsApplyTestStore opens a TempDir SQLite store with one
// roster agent (a1/th1) so snapshot sources have a roster.
func agentEventsApplyTestStore(t *testing.T) *teamapi.SQLStore {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.Exec(ctx, `CREATE TABLE projection_agents (
		agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
		updated_at TEXT, agent_json TEXT, sort_order INTEGER)`); err != nil {
		t.Fatalf("create roster table: %v", err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents
		(agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', 'th1', 'opencode/test-model', '2026-12-08T00:00:00Z',
		'{"id":"a1","name":"Ada","threadId":"th1"}', 1)`); err != nil {
		t.Fatalf("insert roster agent: %v", err)
	}
	return teamapi.NewSQLStore(db)
}

func agentEventsApplyHas(list []string, name string) bool {
	for _, entry := range list {
		if entry == name {
			return true
		}
	}
	return false
}

// agentEventsApplyEventPayloads unwraps the webrtc event
// envelopes ({version:2,type:"event",payload:{...}}) the fake
// bridge captured into their payload maps.
func agentEventsApplyEventPayloads(frames []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(frames))
	for _, frame := range frames {
		if payload, ok := frame["payload"].(map[string]any); ok {
			// Tests assert on the payload; merge the frame's
			// top-level sequence in (the wire shape itself is
			// asserted in remote_test.go's handshake test).
			merged := make(map[string]any, len(payload)+1)
			for k, v := range payload {
				merged[k] = v
			}
			if seq, ok := frame["sequence"]; ok {
				merged["sequence"] = seq
			}
			out = append(out, merged)
		}
	}
	return out
}

func agentEventsApplySnapshotRequestFrame(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"version": 2,
		"type":    "event-control",
		"control": map[string]any{"type": "runtime-snapshot-request"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAgentEventsApplyAttachAnnouncesAndIsIdempotent(t *testing.T) {
	sqlStore := agentEventsApplyTestStore(t)
	router := teamapi.NewRouter(sqlStore, "test")
	driver := &turns.Driver{}
	emitter := newAgentEventsApplyFakeEmitter()
	var unicastPeer string
	var unicastPayloads []map[string]any
	wiring := NewAgentEventsApplyWiring(driver)
	wiring.Emitter = emitter
	wiring.Unicast = func(peerID string, payload map[string]any) bool {
		unicastPeer = peerID
		unicastPayloads = append(unicastPayloads, payload)
		return true
	}

	attachment := wiring.Attach(router, nil, sqlStore)
	for _, name := range []string{
		teamapi.AgentRuntimeSnapshotsCapability,
		teamapi.AgentExtBackgroundWorkCapability,
		teamapi.AgentExtPlanStepsCapability,
	} {
		if !agentEventsApplyHas(attachment.Announced, name) {
			t.Fatalf("announced = %v, want %q present", attachment.Announced, name)
		}
	}
	// Honest gates: no error-link producer on this host; analytics
	// needs schema v15 + served routes (absent here).
	for _, name := range []string{
		teamapi.AgentExtErrorLinkCapability,
		teamapi.AgentAnalyticsCapability,
		teamapi.HostAnalyticsCapability,
	} {
		if agentEventsApplyHas(attachment.Announced, name) {
			t.Fatalf("announced = %v, want %q absent", attachment.Announced, name)
		}
	}
	if attachment.Emitter == nil {
		t.Fatal("attachment emitter must be built with a transport source")
	}
	if !driver.AgentEventsFinalPlanFeedLive() {
		t.Fatal("plan feed must be live after Attach (hook armed before gate)")
	}
	if !driver.AgentEventsApplyRecorderAttached() {
		t.Fatal("usage recorder must be registered from the SQLStore")
	}

	// Idempotent: a second Attach returns the cached attachment.
	again := wiring.Attach(router, nil, sqlStore)
	if again.Emitter != attachment.Emitter {
		t.Fatal("second Attach must return the cached emitter")
	}
	if len(again.Announced) != len(attachment.Announced) {
		t.Fatalf("second Attach announced = %v, want %v", again.Announced, attachment.Announced)
	}
	if got := wiring.Announced(); len(got) != len(attachment.Announced) {
		t.Fatalf("wiring.Announced() = %v, want %v", got, attachment.Announced)
	}

	// Broadcast emit reaches only the claiming peer.
	if !wiring.EmitSnapshot(context.Background()) {
		t.Fatal("EmitSnapshot must succeed with a built emitter")
	}
	claim := emitter.forPeer("s-claim")
	if len(claim) != 1 || claim[0]["type"] != "runtime-snapshot" {
		t.Fatalf("claiming peer payloads = %+v, want one runtime-snapshot", claim)
	}
	if stranger := emitter.forPeer("s-stranger"); len(stranger) != 0 {
		t.Fatalf("stranger peer got %+v, want nothing (no claim)", stranger)
	}

	// Request handling: claim → unicast; no claim → nothing.
	claimPeer := teamapi.PeerContext{SessionID: "s-claim", Protocol: 10, Capabilities: []string{
		teamapi.AgentRuntimeSnapshotsCapability, teamapi.AgentExtPlanStepsCapability,
	}}
	if !wiring.HandleSnapshotRequest(context.Background(), "peer-1", claimPeer) {
		t.Fatal("claiming request must be served")
	}
	if unicastPeer != "peer-1" || len(unicastPayloads) != 1 {
		t.Fatalf("unicast peer=%q payloads=%d, want peer-1/1", unicastPeer, len(unicastPayloads))
	}
	strangerPeer := teamapi.PeerContext{SessionID: "s-stranger", Protocol: 10}
	if wiring.HandleSnapshotRequest(context.Background(), "peer-2", strangerPeer) {
		t.Fatal("non-claiming request must not be served")
	}
	if len(unicastPayloads) != 1 {
		t.Fatalf("stranger request leaked a unicast: %d payloads", len(unicastPayloads))
	}
}

func TestAgentEventsApplyNoTransportAnnouncesNothingAndRetries(t *testing.T) {
	sqlStore := agentEventsApplyTestStore(t)
	router := teamapi.NewRouter(sqlStore, "test")
	driver := &turns.Driver{}
	wiring := NewAgentEventsApplyWiring(driver) // no emitter/unicast/resolver

	attachment := wiring.Attach(router, nil, sqlStore)
	if len(attachment.Announced) != 0 || attachment.Emitter != nil {
		t.Fatalf("no-transport attach = %+v, want empty announcement and nil emitter", attachment)
	}
	if wiring.EmitSnapshot(context.Background()) {
		t.Fatal("EmitSnapshot must fail before any emitter exists")
	}

	// Late glue (the daemon.New shape): capture + retry announces.
	account := &fakeAccount{state: "signed_in", hostID: "host-1", hostName: "test"}
	glue, _ := testGlue(t, account)
	if !wiring.AttachGlue(glue) {
		t.Fatal("AttachGlue must newly wire the late glue")
	}
	if wiring.AttachGlue(glue) {
		t.Fatal("second AttachGlue on the same glue must be a no-op")
	}
	retry := wiring.Attach(router, glue, sqlStore)
	if retry.Emitter == nil || !agentEventsApplyHas(retry.Announced, teamapi.AgentRuntimeSnapshotsCapability) {
		t.Fatalf("retry attach = %+v, want runtime-snapshots announced", retry.Announced)
	}
	if glue.snapshotRequestHandlerNow() == nil {
		t.Fatal("snapshot request handler must be registered on the glue")
	}
}

func TestAgentEventsApplyLazyGlueFramePath(t *testing.T) {
	sqlStore := agentEventsApplyTestStore(t)
	router := teamapi.NewRouter(sqlStore, "test")
	driver := &turns.Driver{}
	account := &fakeAccount{state: "signed_in", hostID: "host-1", hostName: "test"}
	glue, br := testGlue(t, account)

	wiring := NewAgentEventsApplyWiring(driver)
	wiring.ResolveGlue = func() *Glue { return glue }
	attachment := wiring.Attach(router, nil, sqlStore)
	if attachment.Emitter == nil {
		t.Fatal("lazy-glue attach must build the emitter (resolver is a transport source)")
	}
	if !agentEventsApplyHas(attachment.Announced, teamapi.AgentRuntimeSnapshotsCapability) {
		t.Fatalf("announced = %v, want runtime-snapshots present", attachment.Announced)
	}

	// An authenticated peer claiming runtime-snapshots.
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
	if !glue.handleAgentEventsApplySnapshotRequestFrame("peer-1", frame) {
		t.Fatal("snapshot-request frame must be consumed by the handler")
	}
	events := br.sentFrames(webrtc.ChannelEvents)
	payloads := agentEventsApplyEventPayloads(events)
	if len(payloads) != 1 || payloads[0]["type"] != "runtime-snapshot" {
		t.Fatalf("bridge event payloads = %+v, want one unicast runtime-snapshot", payloads)
	}
	if _, sequenced := payloads[0]["sequence"]; !sequenced {
		t.Fatalf("unicast snapshot must carry the event sequence: %+v", payloads[0])
	}

	// Pre-auth peer: consumed/dropped, nothing sent.
	pairPeer(t, glue, "peer-2", "sess-2")
	before := len(br.sentFrames(webrtc.ChannelEvents))
	if !glue.handleAgentEventsApplySnapshotRequestFrame("peer-2", frame) {
		t.Fatal("pre-auth snapshot-request must be consumed (dropped)")
	}
	if after := br.sentFrames(webrtc.ChannelEvents); len(after) != before {
		t.Fatalf("pre-auth peer leaked %d frames, want 0 new", len(after)-before)
	}

	// A glue with no handler registered falls through (false).
	lonely, _ := testGlue(t, &fakeAccount{state: "signed_in", hostID: "host-1", hostName: "test"})
	if lonely.handleAgentEventsApplySnapshotRequestFrame("peer-1", frame) {
		t.Fatal("frame without a registered handler must fall through")
	}
	// Non-snapshot frames fall through even with a handler.
	syncFrame := `{"version":2,"type":"event-control","control":{"type":"sync-snapshot"}}`
	if glue.handleAgentEventsApplySnapshotRequestFrame("peer-1", syncFrame) {
		t.Fatal("non-snapshot control frame must fall through to other consumers")
	}
}

func TestAgentEventsApplyDecoderTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		data any
		want bool
	}{
		{"valid string", `{"version":2,"type":"event-control","control":{"type":"runtime-snapshot-request"}}`, true},
		{"valid bytes", []byte(`{"version":2,"type":"event-control","control":{"type":"runtime-snapshot-request","x":1}}`), true},
		{"wrong version", `{"version":1,"type":"event-control","control":{"type":"runtime-snapshot-request"}}`, false},
		{"wrong envelope type", `{"version":2,"type":"event","control":{"type":"runtime-snapshot-request"}}`, false},
		{"wrong control type", `{"version":2,"type":"event-control","control":{"type":"sync-request"}}`, false},
		{"missing control", `{"version":2,"type":"event-control"}`, false},
		{"malformed json", `{"version":`, false},
		{"empty", "", false},
		{"nil", nil, false},
		{"other Go type", 42, false},
		{"plain event payload", `{"type":"runtime-snapshot"}`, false},
	}
	for _, tc := range cases {
		if got := AgentEventsApplyIsSnapshotRequest(tc.data); got != tc.want {
			t.Errorf("%s: decoder = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAgentEventsApplyEmitMapToPeerGates(t *testing.T) {
	account := &fakeAccount{state: "signed_in", hostID: "host-1", hostName: "test"}
	glue, br := testGlue(t, account)
	pairPeer(t, glue, "peer-1", "sess-1")
	// Unauthenticated: dropped by sendEvent's own gate.
	glue.EmitMapToPeer("peer-1", map[string]any{"type": "runtime-snapshot"})
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 0 {
		t.Fatalf("unauthenticated peer got %+v, want nothing", frames)
	}
	glue.mu.Lock()
	glue.peers["peer-1"].authenticated = true
	glue.mu.Unlock()
	glue.EmitMapToPeer("peer-1", map[string]any{"type": "runtime-snapshot"})
	glue.EmitMapToPeer("peer-1", map[string]any{"type": "runtime-snapshot"})
	frames := agentEventsApplyEventPayloads(br.sentFrames(webrtc.ChannelEvents))
	// Sequences start at the peer state's nextSeq (0 before the
	// post-auth event-reset; the reset itself is auth-path code,
	// not this seam) and increment per send.
	if len(frames) != 2 || frames[0]["sequence"] != float64(0) || frames[1]["sequence"] != float64(1) {
		t.Fatalf("frames = %+v, want sequences 0,1", frames)
	}
	// Unknown peer: silent drop. Nil glue: no panic.
	glue.EmitMapToPeer("ghost", map[string]any{"type": "runtime-snapshot"})
	var nilGlue *Glue
	nilGlue.EmitMapToPeer("peer-1", map[string]any{"type": "runtime-snapshot"})
	nilGlue.SetSnapshotRequestHandler(func(peerID string, peer teamapi.PeerContext) bool { return true })
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 2 {
		t.Fatalf("ghost/nil sends leaked frames: %+v", frames)
	}
}

func TestAgentEventsApplyPlanFeedSnapshotEndToEnd(t *testing.T) {
	sqlStore := agentEventsApplyTestStore(t)
	router := teamapi.NewRouter(sqlStore, "test")
	driver := &turns.Driver{}
	tracker := turns.NewAgentEventsTracker()
	emitter := newAgentEventsApplyFakeEmitter()
	wiring := NewAgentEventsApplyWiring(driver)
	wiring.Tracker = tracker
	wiring.Emitter = emitter
	attachment := wiring.Attach(router, nil, sqlStore)
	if attachment.Emitter == nil {
		t.Fatal("attach must build the emitter")
	}

	// One todowrite update through the bare composed feed: the
	// wiring's snapshot hook (plan-change) emits a snapshot whose
	// planSteps carry the derived row for roster agent a1.
	feed := turns.WrapAgentEventsApplyToolCallSink(tracker, nil, wiring.SnapshotHook(), false, nil, nil)
	feed("a1", "th1", "turn-1", acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate, ToolCallID: "call-todo",
		Name: "todowrite", Title: "todowrite", Kind: "other", Status: "completed",
		RawOutput: map[string]any{"metadata": map[string]any{"todos": []any{
			map[string]any{"content": "First", "status": "in_progress"},
			map[string]any{"content": "Second", "status": "pending"},
		}}},
	})
	claim := emitter.forPeer("s-claim")
	if len(claim) != 1 {
		t.Fatalf("claiming peer payloads = %+v, want one snapshot from the plan hook", claim)
	}
	snapshot, ok := claim[0]["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("payload snapshot missing: %+v", claim[0])
	}
	planSteps, ok := snapshot["planSteps"].([]any)
	if !ok || len(planSteps) != 1 {
		t.Fatalf("planSteps = %+v, want one row", snapshot["planSteps"])
	}
	row, _ := planSteps[0].(map[string]any)
	if row["botId"] != "a1" || row["turnId"] != "turn-1" || row["current"] != float64(1) || row["total"] != float64(2) {
		t.Fatalf("planSteps row = %+v, want a1/turn-1 current 1 total 2", row)
	}
}

func TestAgentEventsApplyWiringNilSafety(t *testing.T) {
	t.Parallel()
	var wiring *AgentEventsApplyWiring
	if got := wiring.Attach(nil, nil, nil); got.Emitter != nil || len(got.Announced) != 0 {
		t.Fatalf("nil wiring attach = %+v, want zero", got)
	}
	if wiring.EmitSnapshot(context.Background()) || wiring.HandleSnapshotRequest(context.Background(), "p", teamapi.PeerContext{}) {
		t.Fatal("nil wiring must never emit/serve")
	}
	if wiring.AttachGlue(nil) || wiring.SnapshotHook() == nil {
		t.Fatal("nil wiring AttachGlue must refuse; SnapshotHook must stay callable-safe")
	}
	wiring.SnapshotHook()() // must not panic
	bare := NewAgentEventsApplyWiring(nil)
	if got := bare.Attach(teamapi.NewRouter(nil, "test"), nil, nil); got.Emitter != nil {
		t.Fatal("driverless wiring must attach nothing")
	}
}
