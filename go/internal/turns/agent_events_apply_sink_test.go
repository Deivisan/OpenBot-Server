package turns

// Hermetic tests for the agent-events apply sink composition and
// recorder registration (lane agent_events_apply): synthetic ACP
// updates through the composed fold+tracker+plan sink, the bare-
// feed wrapper, and the idempotent recorder attach. No store, no
// ACP process, no network.

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// agentEventsApplyFakeRecorder is a counting AgentEventsFinal-
// UsageRecorder fake.
type agentEventsApplyFakeRecorder struct {
	starts  int
	usages  int
	msgs    int
	reroute int
}

func (f *agentEventsApplyFakeRecorder) AnalyticsFinalStartTurn(ctx context.Context, agentID, sessionID, turnID, provider, model string) error {
	f.starts++
	return nil
}

func (f *agentEventsApplyFakeRecorder) AnalyticsFinalRecordUsage(ctx context.Context, sample teamapi.AgentEventsFinalUsageSample) error {
	f.usages++
	return nil
}

func (f *agentEventsApplyFakeRecorder) AnalyticsFinalRecordMessage(ctx context.Context, sample teamapi.AgentEventsFinalMessageSample) error {
	f.msgs++
	return nil
}

func (f *agentEventsApplyFakeRecorder) AnalyticsFinalReroute(ctx context.Context, agentID, sessionID, turnID, model string) error {
	f.reroute++
	return nil
}

func agentEventsApplyTodos() []any {
	return []any{
		map[string]any{"content": "First", "status": "in_progress"},
		map[string]any{"content": "Second", "status": "pending"},
	}
}

func TestAgentEventsApplyObserveComposesFoldTrackerPlan(t *testing.T) {
	t.Parallel()
	d := &Driver{}
	tracker := NewAgentEventsTracker()
	d.AttachAgentEventsTracker(tracker)
	fired := 0
	d.AttachAgentEventsFinalSnapshotHook(func() { fired++ })
	progress := 0
	d.AttachAgentEventsHook(func(map[string]any) { progress++ })

	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	d.ObserveAgentEventsApplyToolCall(rec, finalTodoUpdate("completed", agentEventsApplyTodos()))
	if fired != 1 {
		t.Fatalf("snapshot hook fired %d times, want 1 on first plan step", fired)
	}
	rows := tracker.PlanSteps(nil)
	if len(rows) != 1 || rows[0].Current != 1 || rows[0].Total != 2 {
		t.Fatalf("plan rows = %+v, want one row current=1 total=2", rows)
	}
	// Identical re-report folds but does not re-fire.
	d.ObserveAgentEventsApplyToolCall(rec, finalTodoUpdate("completed", agentEventsApplyTodos()))
	if fired != 1 {
		t.Fatalf("snapshot hook fired %d times, want still 1 (no step change)", fired)
	}
	// The closure form composes identically (tracker branch runs).
	d.AgentEventsApplyToolCallSink(rec)(agentEventsWireReadUpdate("call-read", "completed"))
	if progress == 0 {
		t.Fatal("tracker turn-progress hook never fired through the apply sink")
	}
	// Nil record / nil driver are no-ops.
	d.ObserveAgentEventsApplyToolCall(nil, finalTodoUpdate("completed", agentEventsApplyTodos()))
	var nilDriver *Driver
	nilDriver.ObserveAgentEventsApplyToolCall(rec, finalTodoUpdate("completed", agentEventsApplyTodos()))
	nilDriver.AgentEventsApplyToolCallSink(rec)(finalTodoUpdate("completed", agentEventsApplyTodos()))
	if fired != 1 {
		t.Fatalf("nil-safe calls fired the hook (fired=%d)", fired)
	}
}

func TestAgentEventsApplyWrapBareFeedComposition(t *testing.T) {
	t.Parallel()
	tracker := NewAgentEventsTracker()
	var order []string
	feed := WrapAgentEventsApplyToolCallSink(tracker, nil, func() {
		order = append(order, "plan")
	}, false, nil, func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		order = append(order, "next")
	})
	feed("a1", "th1", "turn-1", finalTodoUpdate("completed", agentEventsApplyTodos()))
	if len(order) != 2 || order[0] != "next" || order[1] != "plan" {
		t.Fatalf("order = %v, want [next plan] (fold first, plan hook after)", order)
	}
	rows := tracker.PlanSteps(nil)
	if len(rows) != 1 || rows[0].Current != 1 || rows[0].Total != 2 {
		t.Fatalf("plan rows = %+v, want one row current=1 total=2", rows)
	}
	// Identical re-report: next runs again, plan hook does not.
	feed("a1", "th1", "turn-1", finalTodoUpdate("completed", agentEventsApplyTodos()))
	if len(order) != 3 || order[2] != "next" {
		t.Fatalf("order = %v, want a second next without a second plan", order)
	}
	// Quiet: folds plan state, never fires the hook.
	quietFeed := WrapAgentEventsApplyToolCallSink(tracker, nil, func() {
		order = append(order, "plan")
	}, true, nil, nil)
	other := []any{
		map[string]any{"content": "Alpha", "status": "pending"},
		map[string]any{"content": "Beta", "status": "pending"},
	}
	quietFeed("a1", "th1", "turn-2", finalTodoUpdate("completed", other))
	if len(order) != 3 {
		t.Fatalf("quiet feed fired the plan hook: order = %v", order)
	}
	if rows := tracker.PlanSteps(nil); len(rows) != 2 {
		t.Fatalf("quiet plan must still fold: rows = %+v, want 2 turns", rows)
	}
	// Nil tracker collapses to exactly next.
	nextCalls := 0
	bare := WrapAgentEventsApplyToolCallSink(nil, nil, nil, false, nil, func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		nextCalls++
	})
	bare("a1", "th1", "turn-1", finalTodoUpdate("completed", agentEventsApplyTodos()))
	if nextCalls != 1 {
		t.Fatalf("nil tracker: next called %d times, want exactly 1", nextCalls)
	}
}

func TestAgentEventsApplyRecorderRegistrationIdempotent(t *testing.T) {
	t.Parallel()
	d := &Driver{}
	if d.AgentEventsApplyRecorderAttached() {
		t.Fatal("bare driver must report no recorder attached")
	}
	first := &agentEventsApplyFakeRecorder{}
	if !d.AttachAgentEventsApplyUsageRecorder(first) {
		t.Fatal("first recorder registration must succeed")
	}
	if !d.AgentEventsApplyRecorderAttached() {
		t.Fatal("recorder must report attached after registration")
	}
	second := &agentEventsApplyFakeRecorder{}
	if d.AttachAgentEventsApplyUsageRecorder(second) {
		t.Fatal("second registration must be refused (first wins)")
	}
	if d.agentEventsFinalRecorder() != teamapi.AgentEventsFinalUsageRecorder(first) {
		t.Fatal("registered recorder changed after the refused second attach")
	}
	if d.AttachAgentEventsApplyUsageRecorder(nil) {
		t.Fatal("nil recorder must never register")
	}
	// Typed-nil concrete must not register (the interface trap).
	var typedNil *teamapi.SQLStore
	fresh := &Driver{}
	if fresh.AttachAgentEventsApplyUsageRecorder(typedNil) {
		t.Fatal("typed-nil recorder must never register")
	}
	if fresh.AgentEventsApplyRecorderAttached() {
		t.Fatal("typed-nil registration leaked an attached recorder")
	}
	// Nil driver safety.
	var nilDriver *Driver
	if nilDriver.AttachAgentEventsApplyUsageRecorder(first) || nilDriver.AgentEventsApplyRecorderAttached() {
		t.Fatal("nil driver must report no registration")
	}
}
