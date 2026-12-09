package turns

// Hermetic tests for the agent-events tracker (lane agent_events):
// synthetic ACP tool-call updates in, Bun-shaped turn-progress
// events / background entries / plan steps out. No store, no ACP
// process, no network — the Driver glue test uses a bare Driver
// (the sync.Map state needs no fields from turns.go).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

var agentEventsTestNow = time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)

func agentEventsObserve(t *testing.T, tr *AgentEventsTracker, upd acp.ToolCallUpdate) []AgentEventsTurnProgress {
	t.Helper()
	return tr.Observe("a1", "th1", "turn-1", upd, agentEventsTestNow)
}

func TestAgentEventsTrackerTurnProgressRunningAndReviewing(t *testing.T) {
	tr := NewAgentEventsTracker()
	start := acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "call-1",
		Name: "read", Title: "read", Kind: "read", Status: "in_progress",
	}
	events := agentEventsObserve(t, tr, start)
	if len(events) != 1 {
		t.Fatalf("events = %v, want 1", events)
	}
	ev := events[0]
	if ev.Detail != "Gathering the relevant information…" {
		t.Fatalf("detail = %q", ev.Detail)
	}
	if ev.Activity != "reading" || !ev.Running || ev.Error != "" {
		t.Fatalf("event = %+v, want reading+running", ev)
	}
	wire := ev.Map()
	if wire["type"] != "turn-progress" || wire["agentId"] != "a1" ||
		wire["threadId"] != "th1" || wire["turnId"] != "turn-1" {
		t.Fatalf("wire ids = %v", wire)
	}
	if got, ok := wire["running"].(bool); !ok || !got {
		t.Fatalf("running = %v, want true while the tool is open", wire["running"])
	}

	done := start
	done.Status = "completed"
	events = agentEventsObserve(t, tr, done)
	if len(events) != 1 {
		t.Fatalf("done events = %v, want 1", events)
	}
	ev = events[0]
	if ev.Detail != "Reviewing the information I gathered…" || ev.Activity != "reviewing" {
		t.Fatalf("done event = %+v", ev)
	}
	if _, present := ev.Map()["running"]; present {
		t.Fatal("running must be omitted once no tool is open (Bun emit rule)")
	}
}

func TestAgentEventsTrackerFailedToolCarriesError(t *testing.T) {
	tr := NewAgentEventsTracker()
	upd := acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate, ToolCallID: "call-9",
		Name: "bash", Kind: "execute", Status: "failed",
		RawOutput: map[string]any{"output": "exit status 1"},
	}
	events := agentEventsObserve(t, tr, upd)
	if len(events) != 1 {
		t.Fatalf("events = %v, want 1", events)
	}
	ev := events[0]
	if ev.Detail != "A tool step failed; reviewing the result and deciding what to try next…" {
		t.Fatalf("detail = %q", ev.Detail)
	}
	if ev.Activity != "reviewing" || ev.Error != "exit status 1" {
		t.Fatalf("event = %+v, want reviewing + error text", ev)
	}
}

func TestAgentEventsTrackerShellAndDelegate(t *testing.T) {
	tr := NewAgentEventsTracker()
	shell := agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "s1",
		Name: "bash", Kind: "execute", Status: "in_progress",
	})
	if len(shell) != 1 || shell[0].Detail != "Running a command…" || shell[0].Activity != "running" {
		t.Fatalf("shell event = %+v", shell)
	}
	delegate := agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "d1",
		Name: "task", Title: "task: research", Kind: "other", Status: "pending",
	})
	if len(delegate) != 1 || delegate[0].Detail != "Coordinating with another agent…" || delegate[0].Activity != "delegating" {
		t.Fatalf("delegate event = %+v", delegate)
	}
	// A description in rawInput wins for running tools (Bun branch).
	desc := agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "x1",
		Name: "custom_tool", Kind: "other", Status: "in_progress",
		RawInput: map[string]any{"description": "  Checking the roster  "},
	})
	if len(desc) != 1 || desc[0].Detail != "Checking the roster" {
		t.Fatalf("description event = %+v", desc)
	}
	// Identity-less and child updates never emit activity events.
	if got := agentEventsObserve(t, tr, acp.ToolCallUpdate{UpdateKind: acp.ToolCallSessionUpdate, Name: "read"}); got != nil {
		t.Fatalf("identity-less update emitted %v", got)
	}
	child := agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ChildSessionUpdateKind,
		Raw:        json.RawMessage(`{"childSessionId":"c1","type":"status","status":"running"}`),
	})
	if child != nil {
		t.Fatalf("child update emitted %v", child)
	}
}

func TestAgentEventsTrackerBackgroundLifecycle(t *testing.T) {
	tr := NewAgentEventsTracker()
	launch := acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "bg-1",
		Name: "task", Title: "task: long research", Kind: "other", Status: "in_progress",
		RawInput: map[string]any{"background": true},
	}
	agentEventsObserve(t, tr, launch)
	entries := tr.BackgroundWork([]string{"a1"})
	if len(entries) != 1 {
		t.Fatalf("entries = %v, want 1 background entry", entries)
	}
	if entries[0].AgentID != "a1" || entries[0].ThreadID != "th1" || entries[0].TurnID != "turn-1" {
		t.Fatalf("entry = %+v", entries[0])
	}
	if entries[0].Since != agentEventsTestNow.UnixMilli() {
		t.Fatalf("since = %d, want %d", entries[0].Since, agentEventsTestNow.UnixMilli())
	}
	if entries[0].TaskID != nil {
		t.Fatal("tracker entries keep TaskID nil (Driver resolves it)")
	}
	// Background survives the parent turn ending — that is the point.
	tr.FinishTurn("turn-1")
	if got := tr.BackgroundWork(nil); len(got) != 1 {
		t.Fatalf("after FinishTurn entries = %v, want still 1", got)
	}
	// Agent filter excludes other agents.
	if got := tr.BackgroundWork([]string{"other"}); len(got) != 0 {
		t.Fatalf("filtered entries = %v, want 0", got)
	}
	// A terminal tool update retires the launch entry.
	done := launch
	done.Status = "completed"
	done.RawInput = nil
	agentEventsObserve(t, tr, done)
	if got := tr.BackgroundWork(nil); len(got) != 0 {
		t.Fatalf("after terminal update entries = %v, want 0", got)
	}
}

func TestAgentEventsTrackerBackgroundMetadataAndChildTerminal(t *testing.T) {
	tr := NewAgentEventsTracker()
	// markOpenCodeBackground signal: completed update, metadata
	// still running with a sessionID.
	agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate, ToolCallID: "call-7",
		Name: "task", Kind: "other", Status: "completed",
		RawOutput: map[string]any{"metadata": map[string]any{
			"status": "running", "sessionID": "sess-7",
		}},
	})
	if got := tr.BackgroundWork(nil); len(got) != 1 {
		t.Fatalf("entries = %v, want 1 from the metadata signal", got)
	}
	// Child terminal status retires it.
	agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ChildSessionUpdateKind,
		Raw:        json.RawMessage(`{"childSessionId":"sess-7","type":"status","status":"completed"}`),
	})
	if got := tr.BackgroundWork(nil); len(got) != 0 {
		t.Fatalf("after child terminal entries = %v, want 0", got)
	}
	// ForgetAgent clears everything for the agent.
	agentEventsObserve(t, tr, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "bg-2",
		Name: "task", Kind: "other", Status: "in_progress",
		RawInput: map[string]any{"run_in_background": true},
	})
	tr.ForgetAgent("a1")
	if got := tr.BackgroundWork(nil); len(got) != 0 {
		t.Fatalf("after ForgetAgent entries = %v, want 0", got)
	}
}

func TestAgentEventsConversationPlanStep(t *testing.T) {
	step := func(status string) AgentEventsPlanStep {
		return AgentEventsPlanStep{ID: status, Status: status}
	}
	tests := []struct {
		name    string
		steps   []AgentEventsPlanStep
		current int
		total   int
		ok      bool
	}{
		{name: "nil plan", steps: nil, ok: false},
		{name: "single step", steps: []AgentEventsPlanStep{step("inProgress")}, ok: false},
		{name: "in progress second", steps: []AgentEventsPlanStep{step("completed"), step("inProgress"), step("pending")}, current: 2, total: 3, ok: true},
		{name: "first not completed", steps: []AgentEventsPlanStep{step("pending"), step("pending")}, current: 1, total: 2, ok: true},
		{name: "all completed", steps: []AgentEventsPlanStep{step("completed"), step("completed")}, ok: false},
		{name: "unknown status counts pending", steps: []AgentEventsPlanStep{step("completed"), step("weird")}, current: 2, total: 2, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current, total, ok := AgentEventsConversationPlanStep(tt.steps)
			if ok != tt.ok || current != tt.current || total != tt.total {
				t.Fatalf("= (%d,%d,%v), want (%d,%d,%v)", current, total, ok, tt.current, tt.total, tt.ok)
			}
		})
	}
}

func TestAgentEventsTrackerPlanSteps(t *testing.T) {
	tr := NewAgentEventsTracker()
	if got := tr.PlanSteps(nil); len(got) != 0 {
		t.Fatalf("empty tracker plan steps = %v, want none (no producer feeds it)", got)
	}
	tr.SetPlan("a1", "th1", "turn-1", []AgentEventsPlanStep{
		{ID: "s1", Status: "completed"}, {ID: "s2", Status: "inProgress"}, {ID: "s3", Status: "pending"},
	})
	rows := tr.PlanSteps([]string{"a1"})
	if len(rows) != 1 || rows[0] != (AgentEventsPlanStepEntry{AgentID: "a1", TurnID: "turn-1", Current: 2, Total: 3}) {
		t.Fatalf("rows = %+v", rows)
	}
	if got := tr.PlanSteps([]string{"other"}); len(got) != 0 {
		t.Fatalf("filtered rows = %v, want 0", got)
	}
}

func TestAgentEventsDriverGlue(t *testing.T) {
	d := &Driver{}
	tr := NewAgentEventsTracker()
	var wire []map[string]any
	d.AttachAgentEventsTracker(tr)
	d.AttachAgentEventsHook(func(ev map[string]any) { wire = append(wire, ev) })
	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	d.observeAgentEventsToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "c1",
		Name: "read", Kind: "read", Status: "in_progress",
	})
	if len(wire) != 1 || wire[0]["type"] != "turn-progress" || wire[0]["detail"] != "Gathering the relevant information…" {
		t.Fatalf("wire = %v", wire)
	}
	// Quiet turns fold but never emit.
	quiet := &turnRecord{id: "turn-2", agentID: "a1", threadID: "th1", quiet: true}
	d.observeAgentEventsToolCall(quiet, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "c2",
		Name: "read", Kind: "read", Status: "in_progress",
	})
	if len(wire) != 1 {
		t.Fatalf("wire after quiet = %v, want still 1", wire)
	}
	// Background read with no store: entries exist, TaskID nil.
	d.observeAgentEventsToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "bg-1",
		Name: "task", Kind: "other", Status: "in_progress",
		RawInput: map[string]any{"background": true},
	})
	entries := d.AgentEventsBackgroundWork([]string{"a1"})
	if len(entries) != 1 || entries[0].TaskID != nil {
		t.Fatalf("entries = %+v", entries)
	}
	if got := d.AgentEventsPlanSteps(nil); len(got) != 0 {
		t.Fatalf("plan steps = %v, want none without a producer", got)
	}
	// Detached tracker: no panic, no emission, nil reads.
	d2 := &Driver{}
	d2.observeAgentEventsToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "c3",
		Name: "read", Kind: "read", Status: "in_progress",
	})
	if got := d2.AgentEventsBackgroundWork(nil); got != nil {
		t.Fatalf("detached background = %v, want nil", got)
	}
}

func TestAgentEventsTrackerNilSafety(t *testing.T) {
	var tr *AgentEventsTracker
	if got := tr.Observe("a1", "th1", "turn-1", acp.ToolCallUpdate{ToolCallID: "c"}, agentEventsTestNow); got != nil {
		t.Fatalf("nil tracker Observe = %v", got)
	}
	tr.FinishTurn("turn-1")
	tr.ForgetAgent("a1")
	tr.SetPlan("a1", "th1", "turn-1", nil)
	if got := tr.BackgroundWork(nil); got != nil {
		t.Fatalf("nil tracker BackgroundWork = %v", got)
	}
	if got := tr.PlanSteps(nil); got != nil {
		t.Fatalf("nil tracker PlanSteps = %v", got)
	}
	var d *Driver
	d.AttachAgentEventsTracker(NewAgentEventsTracker())
	d.AttachAgentEventsHook(nil)
	d.observeAgentEventsToolCall(nil, acp.ToolCallUpdate{})
	if got := d.AgentEventsBackgroundWork(nil); got != nil {
		t.Fatalf("nil driver background = %v", got)
	}
}
