package teamapi

// Hermetic gate/projection tests for WithAgentEventCapabilities
// (lane agent_events): no producers wired announces nothing; each
// producer claim announces exactly its capability; the snapshot
// side projections stay peer-gated. No network, no real userData.

import (
	"context"
	"testing"
)

type agentEventsFakeWelcomeDriver struct{}

func (agentEventsFakeWelcomeDriver) DeliverWelcome(ctx context.Context, agentID, text string) (string, bool, error) {
	return "turn-1", false, nil
}

func (agentEventsFakeWelcomeDriver) SkipWelcome(agentID string) bool { return true }

type agentEventsFakeCreateProducer struct{}

func (agentEventsFakeCreateProducer) CreateAgent(ctx context.Context, in AgentTailCreateAgentInput) (string, error) {
	return "agent-1", nil
}

func agentEventsAddRoute(t *testing.T, r *Router, method, pattern string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, Route{
		Method: method, Pattern: pattern,
		Handler: func(ctx context.Context, req Request) (Result, error) {
			return Result{Status: 200, Body: map[string]any{}}, nil
		},
	})
}

func agentEventsDefCount(router *Router, name string) int {
	n := 0
	for _, def := range router.defs {
		if def.Name == name {
			n++
		}
	}
	return n
}

var agentEventsAllCapabilities = []string{
	AgentActivityCapability, AgentExtBackgroundWorkCapability,
	AgentExtCreateOperationCapability, AgentExtErrorLinkCapability,
	AgentExtPlanStepsCapability, AgentWelcomeCapability,
	AgentRuntimeSnapshotsCapability, AgentAnalyticsCapability,
}

func TestAgentEventsNoProducersNothingAnnounced(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentEventCapabilities(AgentEventsDeps{Store: sqlStore})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	for _, name := range agentEventsAllCapabilities {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
		if agentEventsDefCount(router, name) != 1 {
			t.Fatalf("def %s count = %d, want exactly 1 declared", name, agentEventsDefCount(router, name))
		}
	}
	// Idempotent: a second attach neither duplicates defs nor announces.
	announced = router.WithAgentEventCapabilities(AgentEventsDeps{Store: sqlStore})
	if len(announced) != 0 {
		t.Fatalf("second attach announced = %v, want none", announced)
	}
	for _, name := range agentEventsAllCapabilities {
		if agentEventsDefCount(router, name) != 1 {
			t.Fatalf("def %s duplicated on re-attach", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentEventsActivityGate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:        sqlStore,
		ActivityHook: func(map[string]any) {},
	})
	if len(announced) != 1 || announced[0] != AgentActivityCapability {
		t.Fatalf("announced = %v, want only agent-activity", announced)
	}
	if !capabilityAnnounced(router, AgentActivityCapability) {
		t.Fatal("agent-activity not announced with the tracker hook wired")
	}
	for _, name := range agentEventsAllCapabilities {
		if name == AgentActivityCapability {
			continue
		}
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced by the activity hook alone", name)
		}
	}
}

func TestAgentEventsSnapshotGatesBackgroundAndPlan(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)

	// Snapshot sink alone: base marker only, no side projections.
	router := NewRouter(sqlStore, "test")
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:        sqlStore,
		SnapshotSink: func(map[string]any) {},
	})
	if !capabilityAnnounced(router, AgentRuntimeSnapshotsCapability) {
		t.Fatal("agent-runtime-snapshots not announced with the snapshot sink")
	}
	if capabilityAnnounced(router, AgentExtBackgroundWorkCapability) {
		t.Fatal("background-work announced without a background feed")
	}
	if capabilityAnnounced(router, AgentExtPlanStepsCapability) {
		t.Fatal("plan-steps announced without a plan feed")
	}

	// + background feed: background-work joins, plan-steps still out.
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:          sqlStore,
		SnapshotSink:   func(map[string]any) {},
		BackgroundFeed: func() bool { return true },
	})
	if !capabilityAnnounced(router, AgentExtBackgroundWorkCapability) {
		t.Fatal("background-work not announced with sink + feed")
	}
	if capabilityAnnounced(router, AgentExtPlanStepsCapability) {
		t.Fatal("plan-steps announced without a plan feed")
	}

	// + plan feed: plan-steps joins. A feed reporting false gates off.
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:          sqlStore,
		SnapshotSink:   func(map[string]any) {},
		BackgroundFeed: func() bool { return true },
		PlanFeed:       func() bool { return true },
	})
	if !capabilityAnnounced(router, AgentExtPlanStepsCapability) {
		t.Fatal("plan-steps not announced with sink + plan feed")
	}

	router2 := NewRouter(sqlStore, "test")
	router2.WithAgentEventCapabilities(AgentEventsDeps{
		Store:          sqlStore,
		SnapshotSink:   func(map[string]any) {},
		BackgroundFeed: func() bool { return false },
		PlanFeed:       func() bool { return false },
	})
	if capabilityAnnounced(router2, AgentExtBackgroundWorkCapability) || capabilityAnnounced(router2, AgentExtPlanStepsCapability) {
		t.Fatal("side projections announced with feeds reporting false")
	}
}

func TestAgentEventsErrorLinkAndCreateOperationGates(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")

	// Error link source alone announces only agent-error-link-v1.
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:           sqlStore,
		ErrorLinkSource: func() (string, bool) { return "https://example.com/fix", true },
	})
	if !capabilityAnnounced(router, AgentExtErrorLinkCapability) {
		t.Fatal("agent-error-link-v1 not announced with a link source")
	}
	if capabilityAnnounced(router, AgentExtCreateOperationCapability) {
		t.Fatal("create-operation announced without a creation producer")
	}

	// Create producer without the route: still gated off.
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:          sqlStore,
		CreateProducer: agentEventsFakeCreateProducer{},
	})
	if capabilityAnnounced(router, AgentExtCreateOperationCapability) {
		t.Fatal("create-operation announced without a POST /v1/agents handler")
	}

	// Producer + served route: announced.
	agentEventsAddRoute(t, router, "POST", AgentTailCreateRoute)
	router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:          sqlStore,
		CreateProducer: agentEventsFakeCreateProducer{},
	})
	if !capabilityAnnounced(router, AgentExtCreateOperationCapability) {
		t.Fatal("create-operation not announced with producer + route")
	}
}

func TestAgentEventsWelcomeDelegatesOnlyWithDriver(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithAgentEventCapabilities(AgentEventsDeps{Store: sqlStore})
	if capabilityAnnounced(router, AgentWelcomeCapability) {
		t.Fatal("agent-welcome-v1 announced without a welcome driver (no creation caller)")
	}
	announced := router.WithAgentEventCapabilities(AgentEventsDeps{
		Store:         sqlStore,
		WelcomeDriver: agentEventsFakeWelcomeDriver{},
	})
	found := false
	for _, name := range announced {
		if name == AgentWelcomeCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("announced = %v, want agent-welcome-v1 from the delegate", announced)
	}
	if !capabilityAnnounced(router, AgentWelcomeCapability) || !capabilityAnnounced(router, QueueWelcomeCapability) {
		t.Fatal("welcome pair not announced with a driver")
	}
}

func TestAgentEventsAnalyticsGate(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	agentEventsAddRoute(t, router, "GET", AnalyticsExtAgentRoute)

	// Route served but no v15 schema: gated off.
	router.WithAgentEventCapabilities(AgentEventsDeps{Store: sqlStore})
	if capabilityAnnounced(router, AgentAnalyticsCapability) {
		t.Fatal("agent-analytics announced without the v15 schema")
	}

	analyticsExtSeedSchema(t, db, true)
	router.WithAgentEventCapabilities(AgentEventsDeps{Store: sqlStore})
	if !capabilityAnnounced(router, AgentAnalyticsCapability) {
		t.Fatal("agent-analytics not announced with route + v15 schema")
	}
}

func TestAgentEventsSnapshotProjectionsForPeer(t *testing.T) {
	projected := map[string]any{
		"type":     "runtime-snapshot",
		"snapshot": map[string]any{"agents": []any{}},
	}
	claiming := queueExtPeer(10, []string{AgentExtBackgroundWorkCapability, AgentExtPlanStepsCapability})
	stranger := queueExtPeer(10, nil)

	bgSource := AgentEventsBackgroundSource([]AgentEventsBackgroundEntry{
		{BotID: "a1", Since: 1234},                          // valid (taskId null)
		{BotID: "", Since: 5},                               // invalid: empty botId
		{BotID: "a2", TaskID: strPtrUnused("t1"), Since: 9}, // valid with task
	})
	out, err := AgentEventsWithSnapshotBackgroundWorkForPeer(projected, bgSource, claiming)
	if err != nil {
		t.Fatalf("background projection: %v", err)
	}
	snap, _ := out.(map[string]any)["snapshot"].(map[string]any)
	rows, _ := snap["backgroundWork"].([]any)
	if len(rows) != 2 {
		t.Fatalf("background rows = %v, want the 2 valid entries (invalid dropped)", rows)
	}
	if _, mutated := projected["snapshot"].(map[string]any)["backgroundWork"]; mutated {
		t.Fatal("projection mutated its input")
	}
	out, err = AgentEventsWithSnapshotBackgroundWorkForPeer(projected, bgSource, stranger)
	if err != nil {
		t.Fatalf("background projection (stranger): %v", err)
	}
	if _, present := out.(map[string]any)["snapshot"].(map[string]any)["backgroundWork"]; present {
		t.Fatal("non-claiming peer received backgroundWork")
	}

	planSource := AgentEventsPlanStepsSource([]AgentEventsPlanStepEntry{
		{BotID: "a1", TurnID: "turn-1", Current: 2, Total: 3},
		{BotID: "a1", TurnID: "turn-2", Current: 0, Total: 3}, // invalid count
	})
	out, err = AgentEventsWithSnapshotPlanStepsForPeer(projected, planSource, claiming)
	if err != nil {
		t.Fatalf("plan projection: %v", err)
	}
	rows, _ = out.(map[string]any)["snapshot"].(map[string]any)["planSteps"].([]any)
	if len(rows) != 1 {
		t.Fatalf("plan rows = %v, want only the valid entry", rows)
	}
}

func strPtrUnused(s string) *string { return &s }

func TestAgentEventsTurnProgressPeerGate(t *testing.T) {
	claiming := queueExtPeer(10, []string{AgentActivityCapability})
	stranger := queueExtPeer(10, nil)
	payload := map[string]any{"type": "turn-progress", "agentId": "a1", "detail": "Working…"}
	if got := AgentEventsProjectTurnProgressForPeer(payload, claiming); got == nil {
		t.Fatal("claiming peer dropped a turn-progress event")
	}
	if got := AgentEventsProjectTurnProgressForPeer(payload, stranger); got != nil {
		t.Fatalf("non-claiming peer received turn-progress: %v", got)
	}
	other := map[string]any{"type": "queue-changed"}
	if got := AgentEventsProjectTurnProgressForPeer(other, stranger); got == nil {
		t.Fatal("non-turn-progress payload must pass through untouched")
	}
}

func TestAgentEventsErrorLinkProjection(t *testing.T) {
	projected := map[string]any{"type": "error", "message": "boom"}
	claiming := queueExtPeer(10, []string{AgentExtErrorLinkCapability})
	stranger := queueExtPeer(10, nil)
	source := map[string]any{"type": "error", "link": "https://accounts.google.com/signin"}

	out, err := AgentEventsWithErrorLinkForPeer(projected, source, claiming)
	if err != nil {
		t.Fatalf("error link projection: %v", err)
	}
	if out.(map[string]any)["link"] != "https://accounts.google.com/signin" {
		t.Fatalf("link = %v, want the sourced https link", out)
	}
	out, err = AgentEventsWithErrorLinkForPeer(projected, source, stranger)
	if err != nil {
		t.Fatalf("error link projection (stranger): %v", err)
	}
	if _, present := out.(map[string]any)["link"]; present {
		t.Fatal("non-claiming peer received the error link")
	}
	// Apply helper: no source value is a pass-through; a non-https
	// link drops silently in sending mode.
	if out, err := AgentEventsApplyErrorLink(projected, "", false); err != nil || out.(map[string]any)["link"] != nil {
		t.Fatalf("no-source apply = %v, %v", out, err)
	}
	if out, err := AgentEventsApplyErrorLink(projected, "http://example.com/insecure", true); err != nil {
		t.Fatalf("insecure apply: %v", err)
	} else if _, present := out.(map[string]any)["link"]; present {
		t.Fatal("non-https link was stamped onto the event")
	}
}
