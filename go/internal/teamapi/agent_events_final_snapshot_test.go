package teamapi

// Hermetic tests for the agent-events final snapshot producer,
// projector, emitter and attach (lane agent_events_final): fake
// sources and a fake fan-out only — no network, no real userData,
// no keys. Store-backed defaults run on the t.TempDir() SQLite
// fixture from sqlstore_test.go.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

type agentEventsFinalFakePendingSource struct {
	holds []*acp.PendingRequest
}

func (s *agentEventsFinalFakePendingSource) PendingRequests() []*acp.PendingRequest {
	return s.holds
}

func (s *agentEventsFinalFakePendingSource) RespondToApproval(id json.RawMessage, decision string) error {
	return nil
}

func (s *agentEventsFinalFakePendingSource) RespondToPrompt(id json.RawMessage, answers map[string][]string) error {
	return nil
}

type agentEventsFinalFakeEmitter struct {
	peers    []PeerContext
	payloads []map[string]any // per peer, after projection (nil = dropped)
	calls    int
}

func (e *agentEventsFinalFakeEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, PeerContext) map[string]any) {
	e.calls++
	for _, peer := range e.peers {
		raw, _ := json.Marshal(payload)
		var fresh map[string]any
		_ = json.Unmarshal(raw, &fresh)
		e.payloads = append(e.payloads, project(fresh, peer))
	}
}

func agentEventsFinalTestSources() AgentEventsFinalSnapshotSources {
	since := int64(1_700_000_000_000)
	taskID := "task-1"
	return AgentEventsFinalSnapshotSources{
		Roster: func(ctx context.Context) ([]AgentEventsFinalRosterEntry, error) {
			return []AgentEventsFinalRosterEntry{
				{ID: "a1", Name: "Ada", Notifications: true, Preview: "hello", AvatarSeed: "seed-1", ThreadID: "th1"},
				{ID: "a2", Name: "Bo", AvatarSeed: "seed-2"},
			}, nil
		},
		ActiveTurns: func() []AgentEventsFinalActiveTurnRow {
			return []AgentEventsFinalActiveTurnRow{{AgentID: "a1", ThreadID: "th1", TurnID: "turn-1"}}
		},
		FailedTurns: func() []AgentEventsFinalFailedTurnRow {
			return []AgentEventsFinalFailedTurnRow{{AgentID: "a2", TurnID: "turn-9"}}
		},
		SubagentTurns: func(agentIDs []string) []AgentEventsFinalSubagentTurnRow {
			return []AgentEventsFinalSubagentTurnRow{{AgentID: "a1", TurnID: "turn-1"}}
		},
		WorkItems: func(ctx context.Context, agentIDs []string) []AgentEventsFinalWorkItemRow {
			return []AgentEventsFinalWorkItemRow{{ID: "d1", AgentID: "a1", Status: "running", Text: "do it"}}
		},
		BackgroundWork: func(agentIDs []string) []AgentEventsBackgroundEntry {
			return []AgentEventsBackgroundEntry{{BotID: "a1", TaskID: &taskID, Since: since}}
		},
		PlanSteps: func(agentIDs []string) []AgentEventsPlanStepEntry {
			return []AgentEventsPlanStepEntry{{BotID: "a1", TurnID: "turn-1", Current: 2, Total: 5}}
		},
		Pending: &agentEventsFinalFakePendingSource{holds: []*acp.PendingRequest{
			questionHold(`"q-1"`, "a1"),
			approvalHold(`1`, "a1"),
		}},
	}
}

func TestAgentEventsFinalBuildSnapshotShape(t *testing.T) {
	event, err := AgentEventsFinalBuildSnapshot(context.Background(), agentEventsFinalTestSources())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if event["type"] != "runtime-snapshot" {
		t.Fatalf("type = %v, want runtime-snapshot", event["type"])
	}
	snapshot, ok := event["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot missing: %v", event)
	}
	for _, key := range []string{
		"agents", "activeTurns", "work", "latestMessages", "attentionComplete",
		"pendingPrompts", "pendingApprovals", "pendingBrowserTakeovers", "failedTurns",
		"subagentTurns", "backgroundWork", "planSteps",
	} {
		if _, present := snapshot[key]; !present {
			t.Fatalf("snapshot key %q missing (keys: %v)", key, snapshot)
		}
	}
	agents := snapshot["agents"].([]AgentEventsFinalRosterEntry)
	if len(agents) != 2 || agents[0].AvatarSeed != "seed-1" || agents[0].Preview != "hello" {
		t.Fatalf("agents = %+v", agents)
	}
	bg := snapshot["backgroundWork"].([]map[string]any)
	if len(bg) != 1 || bg[0]["botId"] != "a1" || bg[0]["taskId"] != "task-1" {
		t.Fatalf("backgroundWork = %+v, want botId/taskId wire rows", bg)
	}
	plan := snapshot["planSteps"].([]map[string]any)
	if len(plan) != 1 || plan[0]["botId"] != "a1" || plan[0]["current"] != 2 || plan[0]["total"] != 5 {
		t.Fatalf("planSteps = %+v", plan)
	}
	prompts := snapshot["pendingPrompts"].([]map[string]any)
	if len(prompts) != 1 || prompts[0]["agentId"] != "a1" {
		t.Fatalf("pendingPrompts = %+v, want the question hold", prompts)
	}
	approvals := snapshot["pendingApprovals"].([]map[string]any)
	if len(approvals) != 1 {
		t.Fatalf("pendingApprovals = %+v, want the approval hold", approvals)
	}
	if _, hasTruncated := approvals[0]["truncated"]; !hasTruncated {
		t.Fatalf("approval missing truncated flag: %+v", approvals[0])
	}
	if snapshot["attentionComplete"] != true {
		t.Fatalf("attentionComplete = %v, want true (2 holds fit the budget)", snapshot["attentionComplete"])
	}
	if takeovers := snapshot["pendingBrowserTakeovers"].([]map[string]any); len(takeovers) != 0 {
		t.Fatalf("takeovers = %+v, want honest empty (no producer)", takeovers)
	}
}

func TestAgentEventsFinalAttentionBudget(t *testing.T) {
	sources := agentEventsFinalTestSources()
	holds := []*acp.PendingRequest{}
	for i := 0; i < 5; i++ {
		holds = append(holds, questionHold(`"q"`, "a1"))
	}
	holds = append(holds, approvalHold(`2`, "a1"))
	sources.Pending = &agentEventsFinalFakePendingSource{holds: holds}
	event, err := AgentEventsFinalBuildSnapshot(context.Background(), sources)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	snapshot := event["snapshot"].(map[string]any)
	if snapshot["attentionComplete"] != false {
		t.Fatal("6 holds exceed the budget of 4: attentionComplete must be false")
	}
	prompts := snapshot["pendingPrompts"].([]map[string]any)
	approvals := snapshot["pendingApprovals"].([]map[string]any)
	if len(prompts) != 4 || len(approvals) != 0 {
		t.Fatalf("prompts=%d approvals=%d, want prompts-first budget 4/0", len(prompts), len(approvals))
	}
}

func TestAgentEventsFinalProjectorGates(t *testing.T) {
	event, err := AgentEventsFinalBuildSnapshot(context.Background(), agentEventsFinalTestSources())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	// No runtime-snapshots claim: dropped entirely.
	if got := AgentEventsFinalProjectSnapshotForPeer(event, PeerContext{}); got != nil {
		t.Fatalf("non-claimant got %+v, want nil", got)
	}
	// Claimant of snapshots only: side fields stripped.
	only := AgentEventsFinalProjectSnapshotForPeer(event, PeerContext{
		Capabilities: []string{AgentRuntimeSnapshotsCapability},
	})
	snap := only["snapshot"].(map[string]any)
	if _, present := snap["backgroundWork"]; present {
		t.Fatal("backgroundWork leaked to a non-claimant")
	}
	if _, present := snap["planSteps"]; present {
		t.Fatal("planSteps leaked to a non-claimant")
	}
	// Full claimant: everything survives (source event untouched).
	full := AgentEventsFinalProjectSnapshotForPeer(event, PeerContext{
		Capabilities: []string{
			AgentRuntimeSnapshotsCapability,
			AgentExtBackgroundWorkCapability,
			AgentExtPlanStepsCapability,
		},
	})
	snap = full["snapshot"].(map[string]any)
	if _, present := snap["backgroundWork"]; !present {
		t.Fatal("backgroundWork stripped from a claimant")
	}
	if _, present := snap["planSteps"]; !present {
		t.Fatal("planSteps stripped from a claimant")
	}
	if _, present := event["snapshot"].(map[string]any)["backgroundWork"]; !present {
		t.Fatal("projector mutated the source event")
	}
	// Non-snapshot payloads pass through untouched.
	other := map[string]any{"type": "turn-completed"}
	if got := AgentEventsFinalProjectSnapshotForPeer(other, PeerContext{}); got["type"] != "turn-completed" {
		t.Fatalf("non-snapshot payload altered: %+v", got)
	}
}

// TestAgentEventsFinalProjectorInjectsWireBotID pins the unicast
// (runtime-snapshot-request) path: the projector receives the typed
// snapshot directly, without the EmitMapForPeers JSON round-trip, and
// must still emit per-row botId. Without it the client's v1 runtime
// validator (isV1RuntimeMessage requires botId) rejects the connect
// snapshot as malformed and drops the peer.
func TestAgentEventsFinalProjectorInjectsWireBotID(t *testing.T) {
	sources := agentEventsFinalTestSources()
	sources.LatestMessages = func(ctx context.Context, agents []AgentEventsFinalRosterEntry) ([]AgentEventsFinalLatestMessage, error) {
		return []AgentEventsFinalLatestMessage{{AgentID: "a1", ID: "m1", Text: "hi", CreatedAt: "t"}}, nil
	}
	event, err := AgentEventsFinalBuildSnapshot(context.Background(), sources)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	got := AgentEventsFinalProjectSnapshotForPeer(event, PeerContext{
		Capabilities: []string{AgentRuntimeSnapshotsCapability, AgentExtBackgroundWorkCapability, AgentExtPlanStepsCapability},
	})
	snap, _ := got["snapshot"].(map[string]any)
	if snap == nil {
		t.Fatalf("snapshot missing: %v", got)
	}
	cases := []struct {
		key string
	}{
		{"latestMessages"}, {"activeTurns"}, {"work"}, {"failedTurns"}, {"subagentTurns"},
	}
	for _, tc := range cases {
		rows, ok := snap[tc.key].([]any)
		if !ok || len(rows) == 0 {
			t.Fatalf("%s rows missing/typed: %T %v", tc.key, snap[tc.key], snap[tc.key])
		}
		row, ok := rows[0].(map[string]any)
		if !ok {
			t.Fatalf("%s row not a map: %T", tc.key, rows[0])
		}
		if row["botId"] == nil || row["botId"] == "" {
			t.Fatalf("%s row missing botId on the unicast path: %+v", tc.key, row)
		}
	}
}

func TestAgentEventsFinalEmitterAndRequest(t *testing.T) {
	claimant := PeerContext{Capabilities: []string{
		AgentRuntimeSnapshotsCapability, AgentExtBackgroundWorkCapability, AgentExtPlanStepsCapability,
	}}
	outsider := PeerContext{Capabilities: []string{}}
	fake := &agentEventsFinalFakeEmitter{peers: []PeerContext{claimant, outsider}}
	emitter := &AgentEventsFinalSnapshotEmitter{
		Sources: agentEventsFinalTestSources(),
		Emitter: fake,
	}
	if !emitter.Emit(context.Background()) {
		t.Fatal("Emit must succeed with a wired emitter")
	}
	if fake.calls != 1 || len(fake.payloads) != 2 {
		t.Fatalf("fan-out calls=%d payloads=%d, want 1 broadcast over 2 peers", fake.calls, len(fake.payloads))
	}
	if fake.payloads[0] == nil {
		t.Fatal("claimant received nil payload")
	}
	if fake.payloads[1] != nil {
		t.Fatal("outsider received the snapshot (gate failed)")
	}
	// Request handling: no claim → nothing; claim → unicast wins.
	if emitter.HandleRequest(context.Background(), "p1", outsider) {
		t.Fatal("request without claim must be refused")
	}
	var unicastTo string
	emitter.Unicast = func(peerID string, payload map[string]any) bool {
		unicastTo = peerID
		return payload != nil
	}
	if !emitter.HandleRequest(context.Background(), "p1", claimant) {
		t.Fatal("claimed request must be served")
	}
	if unicastTo != "p1" {
		t.Fatalf("unicast went to %q, want p1", unicastTo)
	}
	// No emitter at all: honest false.
	empty := &AgentEventsFinalSnapshotEmitter{Sources: agentEventsFinalTestSources()}
	if empty.Emit(context.Background()) || empty.HandleRequest(context.Background(), "p1", claimant) {
		t.Fatal("emitter-less snapshotter must refuse")
	}
}

func TestAgentEventsFinalAccountLinkGate(t *testing.T) {
	cases := map[string]bool{
		"https://accounts.google.com/signin/continue?sarp=1": true,
		"https://accounts.google.com":                        true,
		"http://accounts.google.com/signin":                  false,
		"https://evil-accounts.google.com/x":                 false,
		"https://accounts.google.com.evil.example/x":         false,
		"https://example.com/accounts.google.com":            false,
		"accounts.google.com/signin":                         false,
		"":                                                   false,
		"https://accounts.google.com@evil.example/":          false,
	}
	for raw, want := range cases {
		if _, ok := AgentEventsFinalAccountLink(raw); ok != want {
			t.Fatalf("AccountLink(%q) ok=%v, want %v", raw, ok, want)
		}
	}
	// End-to-end stamp: source yields a google link → projected;
	// source yields junk → passthrough.
	projected := map[string]any{"type": "error", "message": "boom"}
	stamped, err := AgentEventsFinalApplyErrorLink(projected, "detail", func(detail string) (string, bool) {
		return "https://accounts.google.com/signin/continue", true
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	record, ok := stamped.(map[string]any)
	if !ok || record["link"] != "https://accounts.google.com/signin/continue?sarp=1" &&
		record["link"] != "https://accounts.google.com/signin/continue" {
		t.Fatalf("stamped = %+v, want the google link", stamped)
	}
	plain, err := AgentEventsFinalApplyErrorLink(projected, "detail", func(detail string) (string, bool) {
		return "https://example.com/nope", true
	})
	if err != nil {
		t.Fatalf("apply junk: %v", err)
	}
	if plain.(map[string]any)["link"] != nil {
		t.Fatalf("junk link leaked: %+v", plain)
	}
}

func TestAgentEventsFinalAttachMatrix(t *testing.T) {
	sources := agentEventsFinalTestSources()
	fake := &agentEventsFinalFakeEmitter{}

	// Nothing wired: defs ensured, nothing announced.
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	att := router.AttachAgentEventsFinal(AgentEventsFinalDeps{Store: sqlStore})
	if len(att.Announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", att.Announced)
	}
	if att.Emitter != nil {
		t.Fatal("emitter built without fan-out/unicast")
	}
	for _, name := range []string{
		AgentRuntimeSnapshotsCapability, AgentExtBackgroundWorkCapability,
		AgentExtPlanStepsCapability, AgentExtErrorLinkCapability,
		AgentAnalyticsCapability, HostAnalyticsCapability,
	} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without its producer", name)
		}
		if agentEventsDefCount(router, name) != 1 {
			t.Fatalf("def %s count != 1", name)
		}
	}

	// Emitter without feeds: runtime-snapshots only.
	router2 := NewRouter(sqlStore, "test")
	att2 := router2.AttachAgentEventsFinal(AgentEventsFinalDeps{
		Store: sqlStore, Sources: sources, Emitter: fake,
	})
	if att2.Emitter == nil {
		t.Fatal("emitter must be returned for coordinator wiring")
	}
	if !capabilityAnnounced(router2, AgentRuntimeSnapshotsCapability) {
		t.Fatal("runtime-snapshots must announce with emitter+roster")
	}
	if capabilityAnnounced(router2, AgentExtBackgroundWorkCapability) ||
		capabilityAnnounced(router2, AgentExtPlanStepsCapability) {
		t.Fatal("side capabilities announced without live feeds")
	}

	// Full wiring: feeds + error-link source announce their own.
	router3 := NewRouter(sqlStore, "test")
	agentEventsAddRoute(t, router3, "GET", AnalyticsExtAgentRoute)
	agentEventsAddRoute(t, router3, "GET", AnalyticsExtHostRoute)
	att3 := router3.AttachAgentEventsFinal(AgentEventsFinalDeps{
		Store:          sqlStore,
		Sources:        sources,
		Emitter:        fake,
		BackgroundFeed: func() bool { return true },
		PlanFeed:       func() bool { return true },
		ErrorLinkSource: func(detail string) (string, bool) {
			return AgentEventsFinalAccountLink(detail)
		},
	})
	for _, name := range []string{
		AgentRuntimeSnapshotsCapability, AgentExtBackgroundWorkCapability,
		AgentExtPlanStepsCapability, AgentExtErrorLinkCapability,
	} {
		if !capabilityAnnounced(router3, name) {
			t.Fatalf("%s must announce with its producer wired (announced=%v)", name, att3.Announced)
		}
	}
	// Analytics stays gated on the v15 schema (fixture DB has none).
	if capabilityAnnounced(router3, AgentAnalyticsCapability) ||
		capabilityAnnounced(router3, HostAnalyticsCapability) {
		t.Fatal("analytics announced without the v15 schema")
	}
	if err := router3.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Idempotent re-attach: defs stay single.
	router3.AttachAgentEventsFinal(AgentEventsFinalDeps{
		Store: sqlStore, Sources: sources, Emitter: fake,
		BackgroundFeed: func() bool { return true },
		PlanFeed:       func() bool { return true },
	})
	if agentEventsDefCount(router3, AgentRuntimeSnapshotsCapability) != 1 {
		t.Fatal("runtime-snapshots def duplicated on re-attach")
	}
}

func TestAgentEventsFinalOversizedSnapshotDropped(t *testing.T) {
	sources := agentEventsFinalTestSources()
	sources.Roster = func(ctx context.Context) ([]AgentEventsFinalRosterEntry, error) {
		agents := make([]AgentEventsFinalRosterEntry, 0, 500)
		for i := 0; i < 500; i++ {
			// AvatarSeed is not blanked by any fit stage, so this
			// roster stays oversized even after trimming.
			agents = append(agents, AgentEventsFinalRosterEntry{
				ID: "a", Name: "n",
				Preview: strings.Repeat("p", 240), AvatarSeed: strings.Repeat("s", 2000),
			})
		}
		return agents, nil
	}
	fake := &agentEventsFinalFakeEmitter{}
	emitter := &AgentEventsFinalSnapshotEmitter{Sources: sources, Emitter: fake}
	if emitter.Emit(context.Background()) {
		t.Fatal("oversized snapshot must be dropped, not sent")
	}
	if fake.calls != 0 {
		t.Fatalf("fan-out called %d times for a dropped snapshot", fake.calls)
	}
}
