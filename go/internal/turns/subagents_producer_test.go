package turns

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

const subagentTestNow = "2026-12-09T00:00:00Z"

func subagentRaw(text string) json.RawMessage { return json.RawMessage(text) }

// TestFoldAcpTaskLifecycle: spawn (running) -> title/prompt update
// -> completed with report step. Mirrors foldAcpSubagentTool.
func TestFoldAcpTaskLifecycle(t *testing.T) {
	state := &subagentState{}
	change := foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"task","status":"pending","rawInput":{"description":"Research","prompt":"Go deep","subagent_type":"explore"}}`), subagentTestNow)
	if change == nil || len(change.Subagents) != 1 {
		t.Fatalf("spawn change = %+v", change)
	}
	sub := change.Subagents[0]
	if sub.ID != "tc-1" || sub.Status != teamapi.SubagentStatusRunning || sub.Title != "Research" {
		t.Fatalf("spawn = %+v", sub)
	}
	if sub.Prompt == nil || *sub.Prompt != "Go deep" || sub.AgentType == nil || *sub.AgentType != "explore" {
		t.Fatalf("spawn prompt/agentType = %v/%v", sub.Prompt, sub.AgentType)
	}
	if sub.StartedAt != subagentTestNow || sub.EndedAt != nil {
		t.Fatalf("spawn times = %q/%v", sub.StartedAt, sub.EndedAt)
	}

	change = foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","title":"task: Deeper research","status":"in_progress","rawInput":{"description":"Deeper research"}}`), subagentTestNow)
	if change == nil || change.Subagents[0].Title != "Deeper research" {
		t.Fatalf("update change = %+v", change)
	}

	change = foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed","rawOutput":{"output":"done report"}}`), subagentTestNow)
	if change == nil {
		t.Fatal("completed change = nil")
	}
	sub = change.Subagents[0]
	if sub.Status != teamapi.SubagentStatusCompleted || sub.EndedAt == nil {
		t.Fatalf("completed = %+v", sub)
	}
	if len(sub.Steps) != 1 || sub.Steps[0].ID != "tc-1:result" || sub.Steps[0].Text != "done report" {
		t.Fatalf("completed steps = %+v", sub.Steps)
	}
}

// TestFoldAcpDedupeAndTerminalGuards: duplicate spawns do not
// duplicate, terminal updates for unknown ids drop, and a terminal
// subagent never re-ends.
func TestFoldAcpDedupeAndTerminalGuards(t *testing.T) {
	state := &subagentState{}
	spawn := subagentRaw(`{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"Agent","status":"pending","rawInput":{"description":"D","prompt":"P"}}`)
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, spawn, subagentTestNow); change == nil {
		t.Fatal("first spawn = nil")
	}
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, spawn, subagentTestNow); change != nil {
		t.Fatalf("duplicate spawn change = %+v, want nil", change)
	}
	if got := state.snapshot("turn-1"); len(got) != 1 {
		t.Fatalf("snapshot len = %d, want 1", len(got))
	}
	// Terminal before spawn: dropped (Bun parity).
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"unknown","status":"failed","rawOutput":"boom"}`), subagentTestNow); change != nil {
		t.Fatalf("unknown terminal change = %+v, want nil", change)
	}
	// Complete, then fail: still completed, no change.
	foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed","rawOutput":"ok"}`), subagentTestNow)
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"failed","rawOutput":"late failure"}`), subagentTestNow); change != nil {
		t.Fatalf("fail-after-complete change = %+v, want nil", change)
	}
	if got := state.snapshot("turn-1"); got[0].Status != teamapi.SubagentStatusCompleted {
		t.Fatalf("status = %q, want completed", got[0].Status)
	}
	// Failed spawn records the error text.
	foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-2","title":"Task","status":"pending","rawInput":{"description":"D2","prompt":"P2"}}`), subagentTestNow)
	change := foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-2","status":"failed","rawOutput":{"error":"exploded"}}`), subagentTestNow)
	if change == nil {
		t.Fatal("failed change = nil")
	}
	for _, sub := range change.Subagents {
		if sub.ID == "tc-2" && (sub.Status != teamapi.SubagentStatusFailed || sub.Error == nil || *sub.Error != "exploded") {
			t.Fatalf("failed subagent = %+v", sub)
		}
	}
}

// TestFoldAcpBackgroundInputDropped: a background launch never
// enters the dock; a later background flag drops the record.
func TestFoldAcpBackgroundInputDropped(t *testing.T) {
	state := &subagentState{}
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-bg","title":"task","status":"pending","rawInput":{"description":"D","prompt":"P","background":true}}`), subagentTestNow); change != nil {
		t.Fatalf("background spawn change = %+v, want nil", change)
	}
	foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"task","status":"pending","rawInput":{"description":"D","prompt":"P"}}`), subagentTestNow)
	change := foldSubagentUpdate(state, "turn-1", acp.ToolCallUpdateSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"in_progress","rawInput":{"run_in_background":true}}`), subagentTestNow)
	if change == nil || len(change.Subagents) != 0 {
		t.Fatalf("background drop change = %+v, want empty list", change)
	}
}

// TestFoldClaudeTaskLifecycle: Agent spawn -> task_started alias ->
// backgrounded -> task_notification completed; and a failed
// notification carrying its summary as the error.
func TestFoldClaudeTaskLifecycle(t *testing.T) {
	state := &subagentState{}
	foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tool-1","title":"Agent","status":"pending","rawInput":{"description":"Write tests","prompt":"cover x","subagent_type":"general-purpose"}}`), subagentTestNow)
	if change := foldSubagentUpdate(state, "turn-1", subagentKindClaudeTask, subagentRaw(
		`{"type":"system","subtype":"task_started","task_id":"task-1","tool_use_id":"tool-1"}`), subagentTestNow); change != nil {
		t.Fatalf("task_started change = %+v, want nil (alias only)", change)
	}
	change := foldSubagentUpdate(state, "turn-1", subagentKindClaudeTask, subagentRaw(
		`{"type":"system","subtype":"task_updated","task_id":"task-1","patch":{"is_backgrounded":true}}`), subagentTestNow)
	if change == nil || !change.Subagents[0].Background {
		t.Fatalf("backgrounded change = %+v", change)
	}
	change = foldSubagentUpdate(state, "turn-1", subagentKindClaudeTask, subagentRaw(
		`{"type":"system","subtype":"task_notification","task_id":"task-1","status":"completed","summary":"all green"}`), subagentTestNow)
	if change == nil || change.Subagents[0].Status != teamapi.SubagentStatusCompleted {
		t.Fatalf("notification change = %+v", change)
	}
	steps := change.Subagents[0].Steps
	if len(steps) == 0 || steps[len(steps)-1].Text != "all green" {
		t.Fatalf("notification steps = %+v", steps)
	}

	foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tool-2","title":"Task","status":"pending","rawInput":{"description":"D2","prompt":"P2"}}`), subagentTestNow)
	change = foldSubagentUpdate(state, "turn-1", subagentKindClaudeTask, subagentRaw(
		`{"type":"system","subtype":"task_notification","tool_use_id":"tool-2","status":"failed","summary":"timed out"}`), subagentTestNow)
	if change == nil {
		t.Fatal("failed notification change = nil")
	}
	for _, sub := range change.Subagents {
		if sub.ID == "tool-2" && (sub.Status != teamapi.SubagentStatusFailed || sub.Error == nil || *sub.Error != "timed out") {
			t.Fatalf("failed subagent = %+v", sub)
		}
	}
}

// TestFoldCodexSpawnItem: spawnAgent receivers spawn once (title =
// first prompt line, model = agentType), agentsStates complete one.
func TestFoldCodexSpawnItem(t *testing.T) {
	state := &subagentState{}
	item := subagentRaw(`{"tool":"spawnAgent","receiverThreadIds":["r1","r2"],"prompt":"First line\nsecond line","model":"gpt-x"}`)
	change := foldSubagentUpdate(state, "turn-1", subagentKindCodexItem, item, subagentTestNow)
	if change == nil || len(change.Subagents) != 2 {
		t.Fatalf("spawn change = %+v", change)
	}
	if change.Subagents[0].Title != "First line" || change.Subagents[0].AgentType == nil || *change.Subagents[0].AgentType != "gpt-x" {
		t.Fatalf("spawned = %+v", change.Subagents[0])
	}
	if dup := foldSubagentUpdate(state, "turn-1", subagentKindCodexItem, item, subagentTestNow); dup != nil {
		t.Fatalf("duplicate spawn change = %+v, want nil", dup)
	}
	change = foldSubagentUpdate(state, "turn-1", subagentKindCodexItem, subagentRaw(
		`{"agentsStates":{"r1":{"status":"completed","message":"shipped"}}}`), subagentTestNow)
	if change == nil {
		t.Fatal("agentsStates change = nil")
	}
	var r1, r2 teamapi.ConversationSubagent
	for _, sub := range change.Subagents {
		switch sub.ID {
		case "r1":
			r1 = sub
		case "r2":
			r2 = sub
		}
	}
	if r1.Status != teamapi.SubagentStatusCompleted || r2.Status != teamapi.SubagentStatusRunning {
		t.Fatalf("r1=%q r2=%q", r1.Status, r2.Status)
	}
}

// TestFoldOpenCodeChildLifecycle: an ordinary tool call notes a
// launch; the child creation inherits it; child tool/message
// updates land as steps; child completion ends the subagent.
func TestFoldOpenCodeChildLifecycle(t *testing.T) {
	state := &subagentState{}
	if change := foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-launch","title":"some_tool","status":"pending","rawInput":{"description":"Research","prompt":"Go deep","agent":"explore"}}`), subagentTestNow); change != nil {
		t.Fatalf("launch-note change = %+v, want nil", change)
	}
	change := foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"status","status":"created","title":"Research"}`), subagentTestNow)
	if change == nil || len(change.Subagents) != 1 || change.Subagents[0].ID != "child-1" {
		t.Fatalf("child created change = %+v", change)
	}
	if change.Subagents[0].Prompt == nil || *change.Subagents[0].Prompt != "Go deep" {
		t.Fatalf("child prompt = %+v", change.Subagents[0])
	}
	change = foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"update","title":"Research","update":{"sessionUpdate":"tool_call","toolCallId":"step-1","kind":"read","title":"Research: /tmp/a.go","rawInput":{"filePath":"/tmp/a.go"}}}`), subagentTestNow)
	if change == nil || len(change.Subagents[0].Steps) != 1 || change.Subagents[0].Steps[0].Kind != teamapi.SubagentStepRead || change.Subagents[0].Steps[0].Text != "/tmp/a.go" {
		t.Fatalf("child step change = %+v", change)
	}
	// Streamed text: first chunk emits, continuation folds silently.
	foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"update","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"text":"Hel"}}}`), subagentTestNow)
	if change := foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"update","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"text":"lo"}}}`), subagentTestNow); change != nil {
		t.Fatalf("stream continuation change = %+v, want nil", change)
	}
	change = foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"status","status":"completed"}`), subagentTestNow)
	if change == nil || change.Subagents[0].Status != teamapi.SubagentStatusCompleted {
		t.Fatalf("child completed change = %+v", change)
	}
	found := false
	for _, step := range change.Subagents[0].Steps {
		if step.ID == "child-1:text:m1" && step.Text == "Hello" {
			found = true
		}
	}
	if !found {
		t.Fatalf("streamed step missing in %+v", change.Subagents[0].Steps)
	}
}

// TestFoldOpenCodeTaskChildReconciled: a task spawn via tool call
// and its child-session creation fold into ONE subagent (alias),
// and the child completion ends it.
func TestFoldOpenCodeTaskChildReconciled(t *testing.T) {
	state := &subagentState{}
	foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate, subagentRaw(
		`{"sessionUpdate":"tool_call","toolCallId":"tc-9","title":"task","status":"pending","rawInput":{"description":"Research","prompt":"Go"}}`), subagentTestNow)
	foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-9","type":"status","status":"created","title":"Research"}`), subagentTestNow)
	if got := state.snapshot("turn-1"); len(got) != 1 || got[0].ID != "tc-9" {
		t.Fatalf("reconciled snapshot = %+v, want single tc-9", got)
	}
	change := foldSubagentUpdate(state, "turn-1", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-9","type":"status","status":"failed","error":{"message":"child broke"}}`), subagentTestNow)
	if change == nil || change.Subagents[0].Status != teamapi.SubagentStatusFailed {
		t.Fatalf("child failed change = %+v", change)
	}
	if change.Subagents[0].Error == nil || *change.Subagents[0].Error != "child broke" {
		t.Fatalf("child error = %+v", change.Subagents[0].Error)
	}
}

// TestFoldClampCaps: at most 24 subagents and 40 steps survive
// (clamp + fold caps agree with the wire limits).
func TestFoldClampCaps(t *testing.T) {
	state := &subagentState{}
	for i := 0; i < 30; i++ {
		foldSubagentUpdate(state, "turn-1", acp.ToolCallSessionUpdate,
			subagentRaw(fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"tc-%d","title":"task","status":"pending","rawInput":{"description":"D%d","prompt":"P"}}`, i, i)), subagentTestNow)
	}
	if got := state.snapshot("turn-1"); len(got) != teamapi.ConversationSubagentLimit {
		t.Fatalf("snapshot len = %d, want %d", len(got), teamapi.ConversationSubagentLimit)
	}

	state = &subagentState{}
	foldSubagentUpdate(state, "turn-2", acp.ChildSessionUpdateKind, subagentRaw(
		`{"childSessionId":"child-1","type":"status","status":"created","title":"T"}`), subagentTestNow)
	for i := 0; i < 45; i++ {
		foldSubagentUpdate(state, "turn-2", acp.ChildSessionUpdateKind,
			subagentRaw(fmt.Sprintf(`{"childSessionId":"child-1","type":"update","update":{"sessionUpdate":"tool_call","toolCallId":"step-%d","kind":"read","rawInput":{"filePath":"/tmp/f%d"}}}`, i, i)), subagentTestNow)
	}
	got := state.snapshot("turn-2")
	if len(got) != 1 || len(got[0].Steps) != teamapi.ConversationSubagentStepLimit {
		t.Fatalf("steps snapshot = %+v", got)
	}
	if got[0].Steps[0].ID != "step-5" {
		t.Fatalf("first kept step = %q, want step-5 (last 40)", got[0].Steps[0].ID)
	}
}

// TestFinishSubagentsPersistsAndEmits drives the sink adapter and
// the finishTurn seam against a temp store: events carry the live
// list, the still-running subagent is stopped and persisted onto
// the assistant message_json, and the state is dropped.
func TestFinishSubagentsPersistsAndEmits(t *testing.T) {
	store := testStore(t)
	log := &eventLog{}
	d := New(Options{Version: "test", WorkDir: t.TempDir(), Store: store, Emit: log.add, Logf: t.Logf})
	t.Cleanup(d.Close)
	ctx := context.Background()
	rec := &turnRecord{id: "turn-1", agentID: "a1", threadID: "th1"}
	if err := store.InsertMessage(ctx, "th1", "turn-1:assistant", "turn-1", "assistant", "completed", "final_answer", "the answer"); err != nil {
		t.Fatalf("insert assistant: %v", err)
	}
	d.foldToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate,
		Raw:        subagentRaw(`{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"task","status":"pending","rawInput":{"description":"D1","prompt":"P1"}}`),
	})
	d.foldToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate,
		Raw:        subagentRaw(`{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed","rawOutput":"done"}`),
	})
	d.foldToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate,
		Raw:        subagentRaw(`{"sessionUpdate":"tool_call","toolCallId":"tc-2","title":"task","status":"pending","rawInput":{"description":"D2","prompt":"P2"}}`),
	})
	events := log.ofType(SubagentsUpdatedEventType)
	if len(events) != 3 {
		t.Fatalf("subagents events = %d, want 3 (%v)", len(events), log.types())
	}
	shape := events[0].Map()
	if shape["type"] != SubagentsUpdatedEventType || shape["turnId"] != "turn-1" {
		t.Fatalf("event map = %v", shape)
	}
	if subs, ok := shape["subagents"].([]teamapi.ConversationSubagent); !ok || len(subs) != 1 {
		t.Fatalf("event subagents = %v", shape["subagents"])
	}

	d.finishSubagents(rec)
	row, err := store.MessageRow(ctx, "th1", "turn-1:assistant")
	if err != nil || row == nil {
		t.Fatalf("message row = %v err=%v", row, err)
	}
	persisted := teamapi.SubagentsFromMessageJSON(row.MessageJSON)
	if len(persisted) != 2 {
		t.Fatalf("persisted = %+v, want 2 subagents (raw %s)", persisted, row.MessageJSON)
	}
	if !strings.Contains(row.MessageJSON, `"text":"the answer"`) {
		t.Fatalf("original text lost in %s", row.MessageJSON)
	}
	for _, sub := range persisted {
		switch sub.ID {
		case "tc-1":
			if sub.Status != teamapi.SubagentStatusCompleted {
				t.Fatalf("tc-1 persisted status = %q", sub.Status)
			}
		case "tc-2":
			if sub.Status != teamapi.SubagentStatusStopped || sub.EndedAt == nil {
				t.Fatalf("tc-2 persisted = %+v, want stopped at finish", sub)
			}
		}
	}
	if got := d.subagents.snapshot("turn-1"); got != nil {
		t.Fatalf("state after finish = %+v, want dropped", got)
	}
}

// TestFinishSubagentsQuietStillPersists: quiet turns fold and
// persist but emit no live event.
func TestFinishSubagentsQuietStillPersists(t *testing.T) {
	store := testStore(t)
	log := &eventLog{}
	d := New(Options{Version: "test", WorkDir: t.TempDir(), Store: store, Emit: log.add, Logf: t.Logf})
	t.Cleanup(d.Close)
	ctx := context.Background()
	rec := &turnRecord{id: "turn-q", agentID: "a1", threadID: "th1", quiet: true}
	if err := store.InsertMessage(ctx, "th1", "turn-q:assistant", "turn-q", "assistant", "completed", "final_answer", "quiet answer"); err != nil {
		t.Fatalf("insert assistant: %v", err)
	}
	d.foldToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate,
		Raw:        subagentRaw(`{"sessionUpdate":"tool_call","toolCallId":"tc-q","title":"task","status":"pending","rawInput":{"description":"DQ","prompt":"PQ"}}`),
	})
	if events := log.ofType(SubagentsUpdatedEventType); len(events) != 0 {
		t.Fatalf("quiet events = %d, want 0", len(events))
	}
	d.finishSubagents(rec)
	row, err := store.MessageRow(ctx, "th1", "turn-q:assistant")
	if err != nil || row == nil {
		t.Fatalf("message row = %v err=%v", row, err)
	}
	persisted := teamapi.SubagentsFromMessageJSON(row.MessageJSON)
	if len(persisted) != 1 || persisted[0].Status != teamapi.SubagentStatusStopped {
		t.Fatalf("persisted = %+v, want 1 stopped", persisted)
	}
}
