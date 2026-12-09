package turns

// Hermetic tests for the agent-events wire hook (lane
// agent_events_wire): synthetic ACP updates through the real
// fold + tracker, out through a fake EmitMapForPeers emitter that
// applies the real per-peer projector. No ACP process, no
// network, no real userData (testStore is a temp-dir SQLite).

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// agentEventsWireFakeEmitter simulates remote.Glue's authenticated
// peers: project per peer, deliver non-nil projections.
type agentEventsWireFakeEmitter struct {
	mu        sync.Mutex
	peers     []teamapi.PeerContext
	delivered map[string][]map[string]any
	calls     int
}

func newAgentEventsWireFakeEmitter() *agentEventsWireFakeEmitter {
	return &agentEventsWireFakeEmitter{
		peers: []teamapi.PeerContext{
			{SessionID: "s-claim", MemberID: "m1", Protocol: 10, Capabilities: []string{teamapi.AgentActivityCapability}},
			{SessionID: "s-stranger", MemberID: "m2", Protocol: 10},
		},
		delivered: make(map[string][]map[string]any),
	}
}

func (f *agentEventsWireFakeEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *agentEventsWireFakeEmitter) forPeer(sessionID string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.delivered[sessionID]...)
}

func agentEventsWireAnnouncedHas(announced []string, name string) bool {
	for _, n := range announced {
		if n == name {
			return true
		}
	}
	return false
}

func agentEventsWireReadUpdate(id, status string) acp.ToolCallUpdate {
	return acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: id,
		Name: "read", Title: "read", Kind: "read", Status: status,
	}
}

// TestAgentEventsWireObserveRunsFoldAndTracker is the end-to-end
// proof: one ACP update through ObserveAgentEventsToolCall runs
// BOTH the existing subagent fold (live subagents event on the
// driver log) and the tracker (turn-progress delivered only to
// the claiming peer), and the wiring announces agent-activity —
// but not the snapshot-side capabilities (no SnapshotSink).
func TestAgentEventsWireObserveRunsFoldAndTracker(t *testing.T) {
	store := testStore(t)
	log := &eventLog{}
	d := New(Options{Version: "test", WorkDir: t.TempDir(), Store: store, Emit: log.add, Logf: t.Logf})
	t.Cleanup(d.Close)
	emitter := newAgentEventsWireFakeEmitter()
	router := teamapi.NewRouter(store, "test")
	wiring := NewAgentEventsWiring(d, emitter)
	announced := wiring.Attach(router, store)
	if !agentEventsWireAnnouncedHas(announced, teamapi.AgentActivityCapability) {
		t.Fatalf("announced = %v, want agent-activity", announced)
	}
	if agentEventsWireAnnouncedHas(announced, teamapi.AgentExtBackgroundWorkCapability) ||
		agentEventsWireAnnouncedHas(announced, teamapi.AgentRuntimeSnapshotsCapability) {
		t.Fatalf("announced = %v, snapshot-side caps must stay gated (no SnapshotSink)", announced)
	}
	if wiring.CurrentTracker() == nil {
		t.Fatal("Attach did not materialize a tracker")
	}

	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	d.ObserveAgentEventsToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate,
		ToolCallID: "tc-1", Name: "task", Title: "task: research", Kind: "other", Status: "pending",
		Raw: subagentRaw(`{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"task","status":"pending","rawInput":{"description":"D1","prompt":"P1"}}`),
	})
	if events := log.ofType(SubagentsUpdatedEventType); len(events) != 1 {
		t.Fatalf("fold events = %d, want 1 (the pre-existing fold still runs)", len(events))
	}
	claiming := emitter.forPeer("s-claim")
	if len(claiming) != 1 {
		t.Fatalf("claiming deliveries = %v, want 1 turn-progress", claiming)
	}
	ev := claiming[0]
	if ev["type"] != "turn-progress" || ev["agentId"] != "a1" || ev["turnId"] != "turn-1" ||
		ev["activity"] != "delegating" || ev["running"] != true {
		t.Fatalf("turn-progress = %v", ev)
	}
	if got := emitter.forPeer("s-stranger"); len(got) != 0 {
		t.Fatalf("non-claiming peer deliveries = %v, want 0", got)
	}
	// Nil-safety of the wrapper itself.
	var nilDriver *Driver
	nilDriver.ObserveAgentEventsToolCall(rec, agentEventsWireReadUpdate("x", "pending"))
	d.ObserveAgentEventsToolCall(nil, agentEventsWireReadUpdate("x", "pending"))
}

func TestAgentEventsWireWrapComposesBaseSinkFirst(t *testing.T) {
	fixed := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	var order []string
	base := func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		order = append(order, "base:"+upd.ToolCallID)
	}
	var wire []map[string]any
	hook := func(ev map[string]any) {
		order = append(order, "hook")
		wire = append(wire, ev)
	}
	tracker := NewAgentEventsTracker()
	feed := WrapAgentEventsToolCallSink(tracker, hook, false, func() time.Time { return fixed }, base)
	feed("a1", "th1", "turn-1", agentEventsWireReadUpdate("c1", "in_progress"))
	if len(order) != 2 || order[0] != "base:c1" || order[1] != "hook" {
		t.Fatalf("order = %v, want base sink first, then tracker hook", order)
	}
	if len(wire) != 1 || wire[0]["type"] != "turn-progress" || wire[0]["activity"] != "reading" {
		t.Fatalf("wire = %v", wire)
	}

	// Quiet: base runs, tracker folds (background entry appears),
	// hook stays silent.
	quietTracker := NewAgentEventsTracker()
	quietFeed := WrapAgentEventsToolCallSink(quietTracker, hook, true, func() time.Time { return fixed }, base)
	launch := agentEventsWireReadUpdate("bg-1", "in_progress")
	launch.Name, launch.Title = "task", "task: long"
	launch.RawInput = map[string]any{"background": true}
	quietFeed("a1", "th1", "turn-1", launch)
	if len(wire) != 1 {
		t.Fatalf("wire after quiet = %v, want still 1", wire)
	}
	if got := quietTracker.BackgroundWork([]string{"a1"}); len(got) != 1 || got[0].Since != fixed.UnixMilli() {
		t.Fatalf("quiet background = %v, want 1 folded entry", got)
	}

	// Nil tracker: exactly the base sink, no hook, no panic.
	order = order[:0]
	bare := WrapAgentEventsToolCallSink(nil, hook, false, nil, base)
	bare("a1", "th1", "turn-1", agentEventsWireReadUpdate("c9", "pending"))
	if len(order) != 1 || order[0] != "base:c9" {
		t.Fatalf("nil-tracker order = %v, want base only", order)
	}
	// Nil base: tracker + hook still work.
	noBase := WrapAgentEventsToolCallSink(NewAgentEventsTracker(), hook, false, nil, nil)
	noBase("a1", "th1", "turn-1", agentEventsWireReadUpdate("c10", "pending"))
	if len(wire) != 2 {
		t.Fatalf("nil-base wire = %v, want the new event appended", wire)
	}
}

func TestAgentEventsWireAttachWithoutEmitterAnnouncesNothing(t *testing.T) {
	store := testStore(t)
	router := teamapi.NewRouter(store, "test")
	d := &Driver{}

	if announced := NewAgentEventsWiring(d, nil).Attach(router, store); len(announced) != 0 {
		t.Fatalf("announced = %v, want none without an emitter", announced)
	}
	if got := d.AgentEventsBackgroundWork(nil); got != nil {
		t.Fatalf("background after no-emitter attach = %v, want nil (tracker not attached)", got)
	}
	var typedNil *agentEventsWireFakeEmitter
	if announced := NewAgentEventsWiring(d, typedNil).Attach(router, store); len(announced) != 0 {
		t.Fatalf("typed-nil announced = %v, want none", announced)
	}
	// Nil wiring / driver / router are safe no-ops.
	var nilWiring *AgentEventsWiring
	if got := nilWiring.Attach(router, store); got != nil {
		t.Fatalf("nil wiring attach = %v", got)
	}
	if got := NewAgentEventsWiring(nil, newAgentEventsWireFakeEmitter()).Attach(router, store); got != nil {
		t.Fatalf("nil driver attach = %v", got)
	}
	if got := NewAgentEventsWiring(d, newAgentEventsWireFakeEmitter()).Attach(nil, store); got != nil {
		t.Fatalf("nil router attach = %v", got)
	}
}

func TestAgentEventsWireLazyResolverAnnouncesNowDeliversLater(t *testing.T) {
	store := testStore(t)
	router := teamapi.NewRouter(store, "test")
	d := &Driver{}
	emitter := newAgentEventsWireFakeEmitter()
	var current teamapi.AgentEventsPeerEmitter // bridge not built yet
	wiring := &AgentEventsWiring{
		Driver:         d,
		ResolveEmitter: func() teamapi.AgentEventsPeerEmitter { return current },
	}
	announced := wiring.Attach(router, store)
	if !agentEventsWireAnnouncedHas(announced, teamapi.AgentActivityCapability) {
		t.Fatalf("announced = %v, want agent-activity from the lazy hook wiring", announced)
	}
	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	d.ObserveAgentEventsToolCall(rec, agentEventsWireReadUpdate("c1", "in_progress"))
	if got := emitter.forPeer("s-claim"); len(got) != 0 {
		t.Fatalf("deliveries before bridge = %v, want 0", got)
	}
	current = emitter // remoteGlue built: same wiring starts delivering.
	d.ObserveAgentEventsToolCall(rec, agentEventsWireReadUpdate("c1", "completed"))
	claiming := emitter.forPeer("s-claim")
	if len(claiming) != 1 || claiming[0]["activity"] != "reviewing" {
		t.Fatalf("claiming after bridge = %v, want 1 reviewing turn-progress", claiming)
	}
	if got := emitter.forPeer("s-stranger"); len(got) != 0 {
		t.Fatalf("stranger deliveries = %v, want 0", got)
	}
}

func TestAgentEventsWireWrapConcurrentFeed(t *testing.T) {
	tracker := NewAgentEventsTracker()
	var baseCalls, hookCalls atomic.Int64
	base := func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		baseCalls.Add(1)
	}
	hook := func(ev map[string]any) { hookCalls.Add(1) }
	feed := WrapAgentEventsToolCallSink(tracker, hook, false, nil, base)

	const n = 32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			feed("a1", "th1", "turn-1", agentEventsWireReadUpdate(fmt.Sprintf("c%d", i), "in_progress"))
		}(i)
	}
	wg.Wait()
	if baseCalls.Load() != n || hookCalls.Load() != n {
		t.Fatalf("base=%d hook=%d, want %d/%d", baseCalls.Load(), hookCalls.Load(), n, n)
	}
}
