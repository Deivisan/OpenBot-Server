package turns

// Hermetic tests for the agent-events final producers (lane
// agent_events_final): the todowrite plan parser, plan-change
// detection in the tracker, the composed final sink + snapshot
// hook, the feed-live gates, the failedTurns rule and the prompt
// usage parser. Synthetic ACP updates and bare Drivers only — no
// store, no ACP process, no network.

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func finalTodoUpdate(status string, todos []any) acp.ToolCallUpdate {
	return acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate, ToolCallID: "call-todo",
		Name: "todowrite", Title: "todowrite", Kind: "other", Status: status,
		RawOutput: map[string]any{
			"metadata": map[string]any{"todos": todos},
		},
	}
}

func TestAgentEventsFinalPlanFromTodoWrite(t *testing.T) {
	t.Parallel()
	upd := finalTodoUpdate("completed", []any{
		map[string]any{"content": "Read the spec", "status": "completed"},
		map[string]any{"content": "Write the code", "status": "in_progress"},
		map[string]any{"content": "Ship it", "status": "pending"},
		map[string]any{"content": "Dropped plan", "status": "cancelled"},
		map[string]any{"status": "pending"}, // no content: dropped
		map[string]any{"content": "Unknown status", "status": "weird"},
	})
	steps, ok := AgentEventsFinalPlanFromToolUpdate(upd)
	if !ok {
		t.Fatal("todowrite completed must produce a plan")
	}
	want := []AgentEventsPlanStep{
		{ID: "0", Text: "Read the spec", Status: "completed"},
		{ID: "1", Text: "Write the code", Status: "inProgress"},
		{ID: "2", Text: "Ship it", Status: "pending"},
		{ID: "3", Text: "Unknown status", Status: "pending"},
	}
	if len(steps) != len(want) {
		t.Fatalf("steps = %+v, want %+v", steps, want)
	}
	for i := range want {
		if steps[i] != want[i] {
			t.Fatalf("step %d = %+v, want %+v", i, steps[i], want[i])
		}
	}
	current, total, derived := AgentEventsConversationPlanStep(steps)
	if !derived || current != 2 || total != 4 {
		t.Fatalf("derived = (%d,%d,%v), want (2,4,true)", current, total, derived)
	}
}

func TestAgentEventsFinalPlanRejectsNonProducers(t *testing.T) {
	t.Parallel()
	todos := []any{map[string]any{"content": "x", "status": "pending"}}
	cases := map[string]acp.ToolCallUpdate{
		"not completed": finalTodoUpdate("in_progress", todos),
		"failed":        finalTodoUpdate("failed", todos),
		"other tool": func() acp.ToolCallUpdate {
			u := finalTodoUpdate("completed", todos)
			u.Name = "bash"
			u.Title = "bash"
			return u
		}(),
		"no metadata":     {UpdateKind: acp.ToolCallUpdateSessionUpdate, Name: "todowrite", Status: "completed", RawOutput: map[string]any{}},
		"todos not array": {UpdateKind: acp.ToolCallUpdateSessionUpdate, Name: "todowrite", Status: "completed", RawOutput: map[string]any{"metadata": map[string]any{"todos": "nope"}}},
		"all cancelled":   finalTodoUpdate("completed", []any{map[string]any{"content": "x", "status": "cancelled"}}),
		"empty todos":     finalTodoUpdate("completed", []any{}),
	}
	for name, upd := range cases {
		if steps, ok := AgentEventsFinalPlanFromToolUpdate(upd); ok {
			t.Fatalf("%s: steps = %+v, want ok=false", name, steps)
		}
	}
	// Name rides Title when the ACP update omits name (the Bun
	// update.name ?? title rule) and casing is folded.
	upd := finalTodoUpdate("completed", todos)
	upd.Name = ""
	upd.Title = "TodoWrite"
	if _, ok := AgentEventsFinalPlanFromToolUpdate(upd); !ok {
		t.Fatal("title-carried todowrite (mixed case) must produce a plan")
	}
}

func TestAgentEventsFinalTrackerPlanChangeDetection(t *testing.T) {
	t.Parallel()
	tr := NewAgentEventsTracker()
	pending := []any{
		map[string]any{"content": "First", "status": "pending"},
		map[string]any{"content": "Second", "status": "pending"},
	}
	if !tr.ObserveFinalPlanTool("a1", "th1", "turn-1", finalTodoUpdate("completed", pending)) {
		t.Fatal("first plan must report a change (no step -> step)")
	}
	rows := tr.PlanSteps(nil)
	if len(rows) != 1 || rows[0].Current != 1 || rows[0].Total != 2 {
		t.Fatalf("plan rows = %+v, want one row current=1 total=2", rows)
	}
	// Identical re-report: no change (the Bun snapshot trigger).
	if tr.ObserveFinalPlanTool("a1", "th1", "turn-1", finalTodoUpdate("completed", pending)) {
		t.Fatal("identical plan must not report a change")
	}
	// Advance the first step: derived step moves 1 -> 2.
	advanced := []any{
		map[string]any{"content": "First", "status": "completed"},
		map[string]any{"content": "Second", "status": "in_progress"},
	}
	if !tr.ObserveFinalPlanTool("a1", "th1", "turn-1", finalTodoUpdate("completed", advanced)) {
		t.Fatal("advanced plan must report a change")
	}
	rows = tr.PlanSteps([]string{"a1"})
	if len(rows) != 1 || rows[0].Current != 2 {
		t.Fatalf("plan rows = %+v, want current=2", rows)
	}
	// Agent filter excludes other agents.
	if rows := tr.PlanSteps([]string{"other"}); len(rows) != 0 {
		t.Fatalf("filtered plan rows = %+v, want none", rows)
	}
	// Completed plan derives no step.
	done := []any{
		map[string]any{"content": "First", "status": "completed"},
		map[string]any{"content": "Second", "status": "completed"},
	}
	if !tr.ObserveFinalPlanTool("a1", "th1", "turn-1", finalTodoUpdate("completed", done)) {
		t.Fatal("clearing the derived step must report a change")
	}
	if rows := tr.PlanSteps(nil); len(rows) != 0 {
		t.Fatalf("completed plan rows = %+v, want none", rows)
	}
}

func TestAgentEventsFinalComposedSinkFiresSnapshotHook(t *testing.T) {
	t.Parallel()
	d := &Driver{}
	tracker := NewAgentEventsTracker()
	d.AttachAgentEventsTracker(tracker)
	fired := 0
	d.AttachAgentEventsFinalSnapshotHook(func() { fired++ })
	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	todos := []any{
		map[string]any{"content": "First", "status": "in_progress"},
		map[string]any{"content": "Second", "status": "pending"},
	}
	d.ObserveAgentEventsFinalToolCall(rec, finalTodoUpdate("completed", todos))
	if fired != 1 {
		t.Fatalf("snapshot hook fired %d times, want 1 on first plan", fired)
	}
	// Same plan again: the fold+tracker run, but no snapshot.
	d.ObserveAgentEventsFinalToolCall(rec, finalTodoUpdate("completed", todos))
	if fired != 1 {
		t.Fatalf("snapshot hook fired %d times, want still 1 (no step change)", fired)
	}
	// Quiet turns fold state but never fire.
	quiet := &turnRecord{id: "turn-2", agentID: "a1", threadID: "th1", quiet: true}
	other := []any{
		map[string]any{"content": "Alpha", "status": "pending"},
		map[string]any{"content": "Beta", "status": "pending"},
	}
	d.ObserveAgentEventsFinalToolCall(quiet, finalTodoUpdate("completed", other))
	if fired != 1 {
		t.Fatalf("quiet turn fired the snapshot hook (fired=%d)", fired)
	}
	if rows := tracker.PlanSteps(nil); len(rows) != 2 {
		t.Fatalf("quiet plan must still fold: rows = %+v, want 2 turns", rows)
	}
}

func TestAgentEventsFinalFeedLiveGates(t *testing.T) {
	t.Parallel()
	d := &Driver{}
	if d.AgentEventsFinalPlanFeedLive() || d.AgentEventsFinalBackgroundFeedLive() {
		t.Fatal("bare driver must report no live feeds")
	}
	d.AttachAgentEventsTracker(NewAgentEventsTracker())
	if !d.AgentEventsFinalBackgroundFeedLive() {
		t.Fatal("tracker attached: background feed must be live")
	}
	if d.AgentEventsFinalPlanFeedLive() {
		t.Fatal("tracker alone must not mark the plan feed live (sink not armed)")
	}
	d.AttachAgentEventsFinalSnapshotHook(func() {})
	if !d.AgentEventsFinalPlanFeedLive() {
		t.Fatal("tracker + snapshot hook: plan feed must be live")
	}
	// Nil-driver safety (the sync.Map zero-value pattern).
	var nilDriver *Driver
	if nilDriver.AgentEventsFinalPlanFeedLive() || nilDriver.AgentEventsFinalBackgroundFeedLive() {
		t.Fatal("nil driver must report no live feeds")
	}
	nilDriver.ObserveAgentEventsFinalToolCall(nil, acp.ToolCallUpdate{})
	nilDriver.AttachAgentEventsFinalSnapshotHook(func() {})
}

func TestAgentEventsFinalFailedTurnsRule(t *testing.T) {
	t.Parallel()
	d := &Driver{}
	rec := &turnRecord{id: "turn-1", agentID: "a1"}
	d.NoteAgentEventsFinalTurnFinished(rec, StatusFailed)
	failed := d.AgentEventsFinalFailedTurns()
	if len(failed) != 1 || failed[0].AgentID != "a1" || failed[0].TurnID != "turn-1" {
		t.Fatalf("failed = %+v, want a1/turn-1", failed)
	}
	// A later failed turn replaces the entry.
	rec2 := &turnRecord{id: "turn-2", agentID: "a1"}
	d.NoteAgentEventsFinalTurnFinished(rec2, StatusFailed)
	if failed = d.AgentEventsFinalFailedTurns(); len(failed) != 1 || failed[0].TurnID != "turn-2" {
		t.Fatalf("failed = %+v, want latest turn-2", failed)
	}
	// Success clears (Bun own-lane rule).
	rec3 := &turnRecord{id: "turn-3", agentID: "a1"}
	d.NoteAgentEventsFinalTurnFinished(rec3, StatusCompleted)
	if failed = d.AgentEventsFinalFailedTurns(); len(failed) != 0 {
		t.Fatalf("failed = %+v, want cleared after success", failed)
	}
	// Quiet outcomes never touch the map.
	rec4 := &turnRecord{id: "turn-4", agentID: "a1", quiet: true}
	d.NoteAgentEventsFinalTurnFinished(rec4, StatusFailed)
	if failed = d.AgentEventsFinalFailedTurns(); len(failed) != 0 {
		t.Fatalf("quiet failure leaked into failedTurns: %+v", failed)
	}
}

func TestAgentEventsFinalParsePromptUsage(t *testing.T) {
	t.Parallel()
	response := map[string]any{
		"stopReason": "end_turn",
		"cost":       0.25,
		"usage": map[string]any{
			"inputTokens":       1000.0,
			"cachedReadTokens":  200.0,
			"cachedWriteTokens": 50.0,
			"outputTokens":      300.0,
			"thoughtTokens":     20.0,
		},
	}
	tokens, cost, ok := AgentEventsFinalParsePromptUsage(response)
	if !ok {
		t.Fatal("usage record must parse")
	}
	if tokens.UncachedInput == nil || *tokens.UncachedInput != 1000 ||
		tokens.CachedInput == nil || *tokens.CachedInput != 200 ||
		tokens.CacheCreation == nil || *tokens.CacheCreation != 50 ||
		tokens.Output == nil || *tokens.Output != 320 {
		t.Fatalf("tokens = %+v, want 1000/200/50/320 (output+thought)", tokens)
	}
	if cost == nil || *cost != 0.25 {
		t.Fatalf("cost = %v, want 0.25", cost)
	}

	// Missing cache fields default to 0 (Bun ?? 0); missing output
	// stays null; non-integer/negative counts are null (count()).
	sparse := map[string]any{"usage": map[string]any{"inputTokens": 5.5, "outputTokens": -1.0}}
	tokens, cost, ok = AgentEventsFinalParsePromptUsage(sparse)
	if !ok {
		t.Fatal("sparse usage record must still parse")
	}
	if tokens.UncachedInput != nil || tokens.Output != nil {
		t.Fatalf("invalid counts must be null: %+v", tokens)
	}
	if tokens.CachedInput == nil || *tokens.CachedInput != 0 ||
		tokens.CacheCreation == nil || *tokens.CacheCreation != 0 {
		t.Fatalf("missing cache counts must default to 0: %+v", tokens)
	}
	if cost != nil {
		t.Fatalf("cost = %v, want nil without a cost field", *cost)
	}

	if _, _, ok := AgentEventsFinalParsePromptUsage(map[string]any{"stopReason": "end_turn"}); ok {
		t.Fatal("response without usage must not parse")
	}
	if _, _, ok := AgentEventsFinalParsePromptUsage(nil); ok {
		t.Fatal("nil response must not parse")
	}
}

func TestAgentEventsFinalAccountUsageCoversModel(t *testing.T) {
	t.Parallel()
	if !agentEventsFinalAccountUsageCoversModel("opencode-go/gpt-5") ||
		!agentEventsFinalAccountUsageCoversModel("OpenCode-Go/x") {
		t.Fatal("opencode-go/ prefix must be covered (case-insensitive)")
	}
	if agentEventsFinalAccountUsageCoversModel("anthropic/claude") ||
		agentEventsFinalAccountUsageCoversModel("") {
		t.Fatal("non-opencode-go models must not be covered")
	}
}

// Compile-time shape check: the turns readers satisfy the teamapi
// snapshot source func types the coordinator passes by method value.
var (
	_ func() []teamapi.AgentEventsFinalActiveTurnRow           = (&Driver{}).AgentEventsFinalActiveTurns
	_ func() []teamapi.AgentEventsFinalFailedTurnRow           = (&Driver{}).AgentEventsFinalFailedTurns
	_ func([]string) []teamapi.AgentEventsFinalSubagentTurnRow = (&Driver{}).AgentEventsFinalSubagentTurns
	_ func([]string) []teamapi.AgentEventsBackgroundEntry      = (&Driver{}).AgentEventsFinalBackgroundWork
	_ func([]string) []teamapi.AgentEventsPlanStepEntry        = (&Driver{}).AgentEventsFinalPlanSteps
	_ func() bool                                              = (&Driver{}).AgentEventsFinalPlanFeedLive
	_ func() bool                                              = (&Driver{}).AgentEventsFinalBackgroundFeedLive
)
