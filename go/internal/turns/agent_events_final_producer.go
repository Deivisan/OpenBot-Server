package turns

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Agent-events final producers (lane agent_events_final): the real
// feeds behind the four capabilities the agent_events lane left
// gated for lack of a producer — agent-plan-steps-v1 (the todowrite
// producer below), agent-runtime-snapshots (the snapshot hook this
// file arms), agent-background-work-v1 (already folded by the
// tracker; re-exported here with its feed-live report) and the
// analytics writer glue for agent-analytics/host-analytics. The
// teamapi half (snapshot builder/emitter, usage writer, attach) is
// teamapi/agent_events_final_*.go; the coordinator lines this file
// needs are listed at the bottom and in docs/lanes/
// agent_events_final.md.
//
// Evidence (fork pin 5221b9a222):
//
//   - Plan producer: the OpenCode flavor declares
//     planTool "todowrite" (acp-flavor-opencode.ts:319) and the ACP
//     client turns a completed todowrite tool update into a plan via
//     acpToolPlanSteps(rawOutput) (acp-client.ts:4144-4146), reading
//     rawOutput.metadata.todos[{content,status}], dropping cancelled
//     entries (plan-updates.ts acpToolPlanSteps/acpPlanSteps). The
//     turn lifecycle then applies the clamped plan (#applyPlan,
//     turn-lifecycle.ts:4656) and emits a runtime snapshot when the
//     derived (current,total) step changes. This host's ACP stream
//     carries the exact same completed tool update
//     (acp.ToolCallUpdate.RawOutput), so the producer is real today:
//     AgentEventsFinalPlanFromToolUpdate is the port, fed by
//     ObserveAgentEventsFinalToolCall into the tracker's existing
//     SetPlan slot (agent_events.go). Native ACP session/update plan
//     notifications feed the same path.
//   - Active/failed/subagent turns and queue work are read straight
//     from driver state (the Bun snapshot sources ConversationRuntime
//     .loadedSnapshot.activeTurnId, TurnLifecycle.failedTurns /
//     subagentTurns and MailboxStore.listRuntimeWork). Failed turns
//     follow the Bun own-lane rule (turn-lifecycle.ts:3539-3540):
//     set on failure, cleared by the next non-failed outcome;
//     quiet (routine) turns never touch the map.
//   - Analytics glue: Bun feeds AgentUsage from turn lifecycle
//     (usage-collection.ts: startTurn on turn/started, opencode
//     record from the openbot/usage notification whose tokens come
//     from response.usage of the prompt answer, acp-client.ts:3263)
//     and message activity from recordUsageMessage. The recorder
//     seam lives in teamapi (AgentEventsFinalUsageRecorder); this
//     file only adapts driver-side facts (session id from the turn
//     client, model from the store seam) and stays a no-op without
//     a recorder attached.

// agentEventsFinalProvider is the only provider this host runs
// (the opencode lock); usage samples carry it verbatim.
const agentEventsFinalProvider = "opencode"

// AgentEventsFinalPlanFromToolUpdate ports acpToolPlanSteps +
// planFromNotification for the OpenCode todowrite tool: a completed
// update whose tool name is the flavor planTool ("todowrite") and
// whose rawOutput.metadata.todos is an array yields the clamped
// plan steps (cancelled entries dropped, non-string content
// dropped, status clamped completed/inProgress/pending, ids are
// the kept-list indexes as strings). ok=false means "not a plan
// producer update" (the Bun null case); an all-filtered list also
// returns ok=false — the Bun empty-array plan clamps to null and
// clears, which can never change the derived step, so reporting
// "no plan" is observationally identical here.
func AgentEventsFinalPlanFromToolUpdate(upd acp.ToolCallUpdate) ([]AgentEventsPlanStep, bool) {
	name := strings.ToLower(strings.TrimSpace(firstNonEmpty(upd.Name, upd.Title)))
	if name != "todowrite" {
		return nil, false
	}
	// Bun's result shape is rawOutput.metadata.todos (completed update).
	// The OpenCode ACP this host runs passes the list as the call
	// argument (rawInput.todos) and only sends pending/in_progress
	// updates with rawOutput nil, so waiting for a completed rawOutput
	// never yields a plan. Accept both shapes, on any status.
	// Bun parses the completed result (rawOutput.metadata.todos); the
	// OpenCode ACP carries the list in the call argument
	// (rawInput.todos) on pending/in_progress updates, so fall back to
	// rawInput for any status when the result shape is absent.
	var todos []any
	var ok bool
	if upd.Status == "completed" {
		todos, ok = agentEventsPlanTodos(upd.RawOutput)
	}
	if !ok {
		todos, ok = agentEventsPlanTodos(upd.RawInput)
	}
	if !ok {
		return nil, false
	}
	steps := make([]AgentEventsPlanStep, 0, min(len(todos), 100))
	for _, entry := range todos {
		record, isRecord := entry.(map[string]any)
		if !isRecord {
			continue
		}
		if status, _ := record["status"].(string); status == "cancelled" {
			continue
		}
		content, isString := record["content"].(string)
		if !isString {
			continue
		}
		steps = appendAgentEventsPlanStep(steps, content, record["status"])
	}
	if len(steps) == 0 {
		return nil, false
	}
	return steps, true
}

// agentEventsPlanTodos extracts the todowrite todos array from a tool
// call value: the Bun result shape rawOutput.metadata.todos, or the
// OpenCode ACP argument shape rawInput.todos.
func agentEventsPlanTodos(value any) ([]any, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	if metadata, ok := record["metadata"].(map[string]any); ok {
		if todos, ok := metadata["todos"].([]any); ok {
			return todos, true
		}
	}
	if todos, ok := record["todos"].([]any); ok {
		return todos, true
	}
	return nil, false
}

// agentEventsFinalPlanStatus mirrors planStepStatus
// (plan-updates.ts): completed stays completed, inProgress and
// in_progress become inProgress, everything else is pending.
func agentEventsFinalPlanStatus(value any) string {
	status, _ := value.(string)
	switch status {
	case "completed":
		return "completed"
	case "inProgress", "in_progress":
		return "inProgress"
	default:
		return "pending"
	}
}

func appendAgentEventsPlanStep(steps []AgentEventsPlanStep, content string, status any) []AgentEventsPlanStep {
	if len(steps) >= 100 {
		return steps
	}
	text := uiBlockTruncateUTF16(strings.Join(strings.Fields(content), " "), 2000)
	if text == "" {
		return steps
	}
	return append(steps, AgentEventsPlanStep{
		ID: strconv.Itoa(len(steps)), Text: text, Status: agentEventsFinalPlanStatus(status),
	})
}

// ObserveFinalPlanTool folds one ACP update into the tracker plan
// slot (SetPlan) when it is a todowrite plan update, reporting
// whether the derived (current,total) step changed — the Bun
// #applyPlan trigger for emitting a runtime snapshot. Identity-
// less updates and non-plan updates change nothing.
func (t *AgentEventsTracker) ObserveFinalPlanTool(agentID, threadID, turnID string, upd acp.ToolCallUpdate) bool {
	if t == nil || agentID == "" || turnID == "" {
		return false
	}
	steps, ok := AgentEventsFinalPlanFromToolUpdate(upd)
	if !ok {
		return false
	}
	return t.observeFinalPlan(agentID, threadID, turnID, steps)
}

func (t *AgentEventsTracker) observeFinalPlan(agentID, threadID, turnID string, steps []AgentEventsPlanStep) bool {
	beforeCurrent, beforeTotal, beforeOK := t.finalPlanStepOf(agentID, turnID)
	t.SetPlan(agentID, threadID, turnID, steps)
	afterCurrent, afterTotal, afterOK := AgentEventsConversationPlanStep(steps)
	return beforeOK != afterOK || beforeCurrent != afterCurrent || beforeTotal != afterTotal
}

func (t *AgentEventsTracker) finalPlanStepOf(agentID, turnID string) (int, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, steps := range t.plans {
		if key.agentID == agentID && key.turnID == turnID {
			return AgentEventsConversationPlanStep(steps)
		}
	}
	return 0, 0, false
}

// --- Driver final state (sync.Map slot, the agent_events precedent) --

type agentEventsFinalState struct {
	mu               sync.Mutex
	snapshotHook     func()
	snapshotThrottle *SnapshotThrottler
	planLive         bool
	recorder         teamapi.AgentEventsFinalUsageRecorder
	failedTurns      map[string]string        // agentID -> latest failed turnID
	planTexts        map[string]planTextEntry // turnID -> last persisted plan text+steps (persistPlanMessage dedupe)
	planChangedHook  func(agentID, threadID string)
	agentChangedHook func()
	lastStatus       string // last finished non-quiet turn status
	lastTurnID       string // last finished non-quiet turn id
	// Agent probe latch for /v1/status (Rust semantics:
	// session_ready / last_error): ready sticks once any turn
	// client establishes a session; failed only latches while
	// never ready. See agent_status.go.
	agentReady  bool
	agentFailed bool
	agentModels int
	agentModel  string
}

var agentEventsFinalStates sync.Map // *Driver -> *agentEventsFinalState

func (d *Driver) agentEventsFinalState() *agentEventsFinalState {
	if d == nil {
		return &agentEventsFinalState{}
	}
	if existing, ok := agentEventsFinalStates.Load(d); ok {
		return existing.(*agentEventsFinalState)
	}
	st := &agentEventsFinalState{}
	actual, _ := agentEventsFinalStates.LoadOrStore(d, st)
	return actual.(*agentEventsFinalState)
}

// AttachAgentEventsFinalSnapshotHook registers the runtime-snapshot
// trigger invoked (without arguments; the emitter rebuilds the
// snapshot from live sources) when a todowrite plan update changes
// the derived step, mirroring #applyPlan's emitRuntimeSnapshot. A
// non-nil hook also marks the plan feed live for the announce gate;
// a nil hook detaches emission only. The coordinator passes the
// teamapi emitter's Emit method.
func (d *Driver) AttachAgentEventsFinalSnapshotHook(hook func()) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.snapshotHook = hook
	if hook != nil {
		st.planLive = true
	}
}

// AttachAgentEventsFinalSnapshotThrottle registers the
// runtime-snapshot throttler consulted by
// ObserveAgentEventsFinalToolCall. Nil detaches (fail-open:
// ShouldEmit on a nil throttler returns true, today's behavior).
func (d *Driver) AttachAgentEventsFinalSnapshotThrottle(t *SnapshotThrottler) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.snapshotThrottle = t
}

func (d *Driver) snapshotThrottle() *SnapshotThrottler {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.snapshotThrottle
}

// FlushAgentEventsFinalSnapshotThrottle marks any
// throttler-suppressed plan-step change as emitted (true when one
// was pending), so throttler state agrees with the
// turn-completed snapshot the daemon emits unconditionally.
func (d *Driver) FlushAgentEventsFinalSnapshotThrottle() bool {
	if d == nil {
		return false
	}
	return d.snapshotThrottle().Flush()
}

func (d *Driver) agentEventsFinalSnapshotHook() func() {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.snapshotHook
}

// AgentEventsFinalPlanFeedLive reports whether the planSteps feed
// is live: a tracker is attached AND the composed final sink was
// armed via AttachAgentEventsFinalSnapshotHook (the coordinator
// installs both together with the ObserveAgentEventsFinalToolCall
// sink line). This is the deps.PlanFeed claim behind
// agent-plan-steps-v1.
func (d *Driver) AgentEventsFinalPlanFeedLive() bool {
	if d == nil {
		return false
	}
	tracker, _ := d.agentEventsSnapshot()
	if tracker == nil {
		return false
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.planLive
}

// AgentEventsFinalBackgroundFeedLive reports whether the
// background-work feed is live (a tracker is attached). This is the
// deps.BackgroundFeed claim behind agent-background-work-v1; the
// entries themselves come from AgentEventsBackgroundWork.
func (d *Driver) AgentEventsFinalBackgroundFeedLive() bool {
	if d == nil {
		return false
	}
	tracker, _ := d.agentEventsSnapshot()
	return tracker != nil
}

// ObserveAgentEventsFinalToolCall is the composed sink the
// coordinator installs in uiBlockToolCallSink in place of the
// current ObserveAgentEventsToolCall line (uiblocks_ext.go:185):
// subagent fold + agent-events tracker (existing behavior) FIRST,
// then the todowrite plan producer; a derived-step change fires
// the snapshot hook (non-quiet turns only, the driver convention).
func (d *Driver) ObserveAgentEventsFinalToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	d.ObserveAgentEventsToolCall(rec, upd)
	if steps, ok := AgentEventsFinalPlanFromToolUpdate(upd); ok {
		d.observeConversationPlan(rec, steps)
	}
}

func (d *Driver) observeConversationPlan(rec *turnRecord, steps []AgentEventsPlanStep) {
	if len(steps) == 0 {
		return
	}
	rec.mu.Lock()
	finished := rec.finished
	rec.mu.Unlock()
	if finished {
		return
	}
	tracker, _ := d.agentEventsSnapshot()
	if tracker == nil {
		return
	}
	// Publish the conversation change before broadcasting derived step
	// progress, as the Bun turn lifecycle does.
	d.persistPlanMessage(rec, steps)
	if tracker.observeFinalPlan(rec.agentID, rec.threadID, rec.id, steps) && !rec.quiet {
		if hook := d.agentEventsFinalSnapshotHook(); hook != nil {
			cur, tot, _ := tracker.finalPlanStepOf(rec.agentID, rec.id)
			if d.snapshotThrottle().ShouldEmit(cur, tot) {
				hook()
			}
		}
	}
}

// NoteAgentEventsFinalTurnFinished applies the Bun failedTurns rule
// for one finished turn (turn-lifecycle.ts:3539-3540): a failed
// own-lane outcome records the turn, any other outcome clears the
// agent's entry; quiet turns never touch it. The coordinator calls
// it from finishTurn (one line), next to the result write.
func (d *Driver) NoteAgentEventsFinalTurnFinished(rec *turnRecord, status string) bool {
	if d == nil || rec == nil || rec.quiet {
		return false
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	if st.failedTurns == nil {
		st.failedTurns = make(map[string]string)
	}
	if status == StatusFailed {
		st.failedTurns[rec.agentID] = rec.id
	} else {
		delete(st.failedTurns, rec.agentID)
	}
	var planEntry planTextEntry
	hasPlan := false
	if st.planTexts != nil {
		planEntry, hasPlan = st.planTexts[rec.id]
		delete(st.planTexts, rec.id)
	}
	st.lastStatus = string(status)
	st.lastTurnID = rec.id
	st.mu.Unlock()
	return hasPlan && d.completePlanMessage(rec, planEntry, status)
}

// LastAgentEventsFinalTurn reports the last finished non-quiet turn
// (status, turn id; "" when none finished yet). It feeds the
// /v1/debug/turns dump.
func (d *Driver) LastAgentEventsFinalTurn() (string, string) {
	if d == nil {
		return "", ""
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lastStatus, st.lastTurnID
}

// --- snapshot source readers (driver state) ---------------------------
//
// The row types live in teamapi (AgentEventsFinalActiveTurnRow and
// siblings in agent_events_final_snapshot.go) — the snapshot builder
// consumes them there; this package imports teamapi, never the
// reverse.

// AgentEventsFinalBackgroundWork converts the tracker's background
// entries to the teamapi wire rows the snapshot builder consumes
// (taskId resolved exactly like AgentEventsBackgroundWork).
func (d *Driver) AgentEventsFinalBackgroundWork(agentIDs []string) []teamapi.AgentEventsBackgroundEntry {
	entries := d.AgentEventsBackgroundWork(agentIDs)
	out := make([]teamapi.AgentEventsBackgroundEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, teamapi.AgentEventsBackgroundEntry{
			BotID:  entry.AgentID,
			TaskID: entry.TaskID,
			Since:  entry.Since,
		})
	}
	return out
}

// AgentEventsFinalPlanSteps converts the tracker's plan-step rows
// to the teamapi wire rows (empty until the todowrite producer
// feeds SetPlan through ObserveAgentEventsFinalToolCall).
func (d *Driver) AgentEventsFinalPlanSteps(agentIDs []string) []teamapi.AgentEventsPlanStepEntry {
	entries := d.AgentEventsPlanSteps(agentIDs)
	out := make([]teamapi.AgentEventsPlanStepEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, teamapi.AgentEventsPlanStepEntry{
			BotID:   entry.AgentID,
			TurnID:  entry.TurnID,
			Current: entry.Current,
			Total:   entry.Total,
		})
	}
	return out
}

// AgentEventsFinalActiveTurns lists turns started but not finished
// (the Bun loadedSnapshot activeTurnId source). Sorted by agentId
// then turnId for deterministic snapshots.
func (d *Driver) AgentEventsFinalActiveTurns() []teamapi.AgentEventsFinalActiveTurnRow {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	recs := make([]*turnRecord, 0, len(d.turns))
	for _, rec := range d.turns {
		recs = append(recs, rec)
	}
	d.mu.Unlock()
	out := []teamapi.AgentEventsFinalActiveTurnRow{}
	for _, rec := range recs {
		rec.mu.Lock()
		finished := rec.finished
		rec.mu.Unlock()
		if finished {
			continue
		}
		select {
		case <-rec.done:
			continue
		default:
		}
		out = append(out, teamapi.AgentEventsFinalActiveTurnRow{
			AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AgentID != out[j].AgentID {
			return out[i].AgentID < out[j].AgentID
		}
		return out[i].TurnID < out[j].TurnID
	})
	return out
}

// AgentEventsFinalFailedTurns lists the latest failed turn per
// agent (Bun failedTurns map), sorted by agentId.
func (d *Driver) AgentEventsFinalFailedTurns() []teamapi.AgentEventsFinalFailedTurnRow {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]teamapi.AgentEventsFinalFailedTurnRow, 0, len(st.failedTurns))
	for agentID, turnID := range st.failedTurns {
		out = append(out, teamapi.AgentEventsFinalFailedTurnRow{AgentID: agentID, TurnID: turnID})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out
}

// AgentEventsFinalSubagentTurns lists, per agent, one turn with
// folded subagent activity (Bun subagentTurns: the latest turnId
// per agent). The Go fold keeps per-turn state until the turn
// finishes; when several candidates survive, a still-running turn
// wins, else the lexicographically first turnId (deterministic
// approximation of Bun insertion order, documented).
func (d *Driver) AgentEventsFinalSubagentTurns(agentIDs []string) []teamapi.AgentEventsFinalSubagentTurnRow {
	if d == nil {
		return nil
	}
	allowed := agentEventsAgentSet(agentIDs)
	d.subagents.mu.Lock()
	candidates := make(map[string][]string) // agentID -> turnIDs
	for turnID, turn := range d.subagents.turns {
		if turn == nil || len(turn.subagents) == 0 {
			continue
		}
		d.mu.Lock()
		rec := d.turns[turnID]
		d.mu.Unlock()
		if rec == nil || (allowed != nil && !allowed[rec.agentID]) {
			continue
		}
		candidates[rec.agentID] = append(candidates[rec.agentID], turnID)
	}
	d.subagents.mu.Unlock()

	out := make([]teamapi.AgentEventsFinalSubagentTurnRow, 0, len(candidates))
	for agentID, turnIDs := range candidates {
		sort.Strings(turnIDs)
		picked := turnIDs[0]
		for _, turnID := range turnIDs {
			d.mu.Lock()
			rec := d.turns[turnID]
			d.mu.Unlock()
			if rec == nil {
				continue
			}
			select {
			case <-rec.done:
			default:
				picked = turnID
			}
		}
		out = append(out, teamapi.AgentEventsFinalSubagentTurnRow{AgentID: agentID, TurnID: picked})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out
}

// agentEventsFinalWorkLimit mirrors AGENT_RUNTIME_WORKING_ITEMS_LIMIT
// (ipc-agent-runtime.ts:17): the snapshot carries at most this many
// working items (failed-current items, which the Go queue does not
// retain, are not synthesized — see the file doc).
const agentEventsFinalWorkLimit = 3

// AgentEventsFinalWorkItems derives snapshot work rows from the
// queue runtime: the running delivery per agent (status "running";
// the Go queue has no retained failed deliveries to mirror Bun's
// current-failure rows, so those are omitted rather than invented).
func (d *Driver) AgentEventsFinalWorkItems(ctx context.Context, agentIDs []string) []teamapi.AgentEventsFinalWorkItemRow {
	if d == nil || d.queueRT == nil {
		return nil
	}
	out := []teamapi.AgentEventsFinalWorkItemRow{}
	for _, agentID := range agentIDs {
		if len(out) >= agentEventsFinalWorkLimit {
			break
		}
		snap := d.queueRT.Snapshot(ctx, agentID)
		for _, delivery := range snap.Deliveries {
			if delivery.Status != queue.StatusRunning {
				continue
			}
			var turnID *string
			if delivery.TurnID != nil && *delivery.TurnID != "" {
				turnID = delivery.TurnID
			}
			out = append(out, teamapi.AgentEventsFinalWorkItemRow{
				ID: delivery.ID, AgentID: agentID, TurnID: turnID,
				Status: "running", Text: delivery.Text,
			})
			break
		}
	}
	return out
}

// --- analytics recorder glue -------------------------------------------

// AttachAgentEventsFinalUsageRecorder registers the analytics
// writer (teamapi *SQLStore in production; a fake in tests). Nil
// detaches: every Record method below becomes a no-op.
func (d *Driver) AttachAgentEventsFinalUsageRecorder(recorder teamapi.AgentEventsFinalUsageRecorder) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.recorder = recorder
}

func (d *Driver) agentEventsFinalRecorder() teamapi.AgentEventsFinalUsageRecorder {
	if d == nil {
		return nil
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.recorder
}

type agentEventsFinalModelStore interface {
	AgentModel(ctx context.Context, agentID string) (string, error)
}

func (d *Driver) agentEventsFinalTurnModel(ctx context.Context, agentID string) string {
	seam, ok := d.store.(agentEventsFinalModelStore)
	if !ok || seam == nil {
		return ""
	}
	model, err := seam.AgentModel(ctx, agentID)
	if err != nil {
		return ""
	}
	return model
}

func (d *Driver) agentEventsFinalSessionID(rec *turnRecord) string {
	if rec == nil || rec.client == nil {
		return ""
	}
	return rec.client.SessionID()
}

// RecordAgentEventsFinalTurnStarted writes the Bun startTurn
// activity row (usage-collection.ts turn/started). It needs the
// turn's provider session id and resolved model; without either
// (or without a recorder) it is a no-op — the row would pollute
// analytics buckets with an empty identity.
func (d *Driver) RecordAgentEventsFinalTurnStarted(ctx context.Context, rec *turnRecord) {
	recorder := d.agentEventsFinalRecorder()
	if recorder == nil || rec == nil {
		return
	}
	sessionID := d.agentEventsFinalSessionID(rec)
	model := d.agentEventsFinalTurnModel(ctx, rec.agentID)
	if sessionID == "" || model == "" {
		return
	}
	if err := recorder.AnalyticsFinalStartTurn(ctx, rec.agentID, sessionID, rec.id, agentEventsFinalProvider, model); err != nil {
		d.log("turns: analytics startTurn agent=%s: %v", rec.agentID, err)
	}
}

// RecordAgentEventsFinalPromptUsage records one prompt answer's
// usage (the Bun openbot/usage opencode branch): counterId is
// `${sessionId}:opencode:${promptId}` (promptId falls back to the
// turnId), cost counter `${sessionId}:opencode:cost`, and the
// reported cost is suppressed when the account usage covers the
// model (opencode-go/ prefix, accountUsageCoversModel). response
// is the decoded session/prompt answer map; the coordinator line
// that surfaces it lives in the ACP client (see lane report).
func (d *Driver) RecordAgentEventsFinalPromptUsage(ctx context.Context, rec *turnRecord, response map[string]any, promptID string) {
	recorder := d.agentEventsFinalRecorder()
	if recorder == nil || rec == nil || response == nil {
		return
	}
	tokens, reportedCost, ok := AgentEventsFinalParsePromptUsage(response)
	if !ok {
		return
	}
	sessionID := d.agentEventsFinalSessionID(rec)
	model := d.agentEventsFinalTurnModel(ctx, rec.agentID)
	if sessionID == "" || model == "" {
		return
	}
	if agentEventsFinalAccountUsageCoversModel(model) {
		reportedCost = nil
	}
	if promptID == "" {
		promptID = rec.id
	}
	sample := teamapi.AgentEventsFinalUsageSample{
		AgentID:       rec.agentID,
		SessionID:     sessionID,
		TurnID:        rec.id,
		Provider:      agentEventsFinalProvider,
		Model:         model,
		CounterID:     sessionID + ":opencode:" + promptID,
		CostCounterID: sessionID + ":opencode:cost",
		Tokens:        tokens,
		ReportedCost:  reportedCost,
	}
	if err := recorder.AnalyticsFinalRecordUsage(ctx, sample); err != nil {
		d.log("turns: analytics recordUsage agent=%s: %v", rec.agentID, err)
	}
}

// agentEventsFinalAccountUsageCoversModel mirrors
// accountUsageCoversModel for opencode (agent-providers.ts:686):
// models under the opencode-go/ prefix are covered by the account
// usage reading, so per-turn reported cost stays null.
func agentEventsFinalAccountUsageCoversModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "opencode-go/")
}

// AgentEventsFinalParsePromptUsage decodes one ACP prompt response
// usage object (Bun #reportPromptUsage + the opencode branch of
// collectProviderUsage): usage.inputTokens → uncachedInput,
// cachedReadTokens ?? 0 → cachedInput, cachedWriteTokens ?? 0 →
// cacheCreation, outputTokens + thoughtTokens → output (null when
// outputTokens is invalid). count() is the Bun safe-integer rule
// (usage-collection.ts). Also returns the response-level numeric
// cost when present (the caller applies the covered-model gate).
// ok=false when the response carries no usage record at all.
func AgentEventsFinalParsePromptUsage(response map[string]any) (teamapi.AnalyticsExtUsageTokens, *float64, bool) {
	var tokens teamapi.AnalyticsExtUsageTokens
	usage, isRecord := response["usage"].(map[string]any)
	if !isRecord {
		return tokens, nil, false
	}
	tokens.UncachedInput = agentEventsFinalUsageCount(usage["inputTokens"])
	tokens.CachedInput = agentEventsFinalUsageCountOrZero(usage["cachedReadTokens"])
	tokens.CacheCreation = agentEventsFinalUsageCountOrZero(usage["cachedWriteTokens"])
	output := agentEventsFinalUsageCount(usage["outputTokens"])
	if output != nil {
		thought := agentEventsFinalUsageCount(usage["thoughtTokens"])
		if thought == nil {
			thought = agentEventsFinalUsageCount(0)
		}
		*output += *thought
	}
	tokens.Output = output
	var cost *float64
	if raw, present := response["cost"]; present {
		if value, isNumber := agentEventsFinalUsageFloat(raw); isNumber {
			cost = &value
		}
	}
	return tokens, cost, true
}

func agentEventsFinalUsageCount(value any) *int64 {
	switch v := value.(type) {
	case float64:
		if v < 0 || v != float64(int64(v)) || v > 9_007_199_254_740_991 {
			return nil
		}
		n := int64(v)
		return &n
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < 0 || n > 9_007_199_254_740_991 {
			return nil
		}
		return &n
	case int:
		if v < 0 {
			return nil
		}
		n := int64(v)
		return &n
	case int64:
		if v < 0 || v > 9_007_199_254_740_991 {
			return nil
		}
		return &v
	}
	return nil
}

func agentEventsFinalUsageCountOrZero(value any) *int64 {
	if value == nil {
		zero := int64(0)
		return &zero
	}
	return agentEventsFinalUsageCount(value)
}

func agentEventsFinalUsageFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

// RecordAgentEventsFinalUserMessage writes the user-activity row
// for a persisted user message (recordUsageMessage). The
// coordinator calls it where the user row is inserted; messageID
// and createdAt are that row's identity/timestamp.
func (d *Driver) RecordAgentEventsFinalUserMessage(ctx context.Context, rec *turnRecord, messageID, createdAt string) {
	d.recordAgentEventsFinalMessage(ctx, rec, messageID, "user", "", createdAt)
}

// RecordAgentEventsFinalAssistantMessage writes the assistant-
// activity row for the turn's completed answer (recordUsageMessage
// assistant branch: completed, agentMessage/final_answer item).
// The filters (status/itemType, v15 guard) live in the writer.
func (d *Driver) RecordAgentEventsFinalAssistantMessage(ctx context.Context, rec *turnRecord) {
	if rec == nil {
		return
	}
	messageID := rec.id + ":assistant"
	createdAt := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	d.recordAgentEventsFinalMessage(ctx, rec, messageID, "assistant", turnsExtAssistantItemType(rec.quiet, rec.routine), createdAt)
}

func (d *Driver) recordAgentEventsFinalMessage(ctx context.Context, rec *turnRecord, messageID, author, itemType, createdAt string) {
	recorder := d.agentEventsFinalRecorder()
	if recorder == nil || rec == nil || messageID == "" {
		return
	}
	model := d.agentEventsFinalTurnModel(ctx, rec.agentID)
	if model == "" {
		return
	}
	if err := recorder.AnalyticsFinalRecordMessage(ctx, teamapi.AgentEventsFinalMessageSample{
		AgentID:   rec.agentID,
		MessageID: messageID,
		TurnID:    rec.id,
		Provider:  agentEventsFinalProvider,
		Model:     model,
		Author:    author,
		ItemType:  itemType,
		CreatedAt: createdAt,
	}); err != nil {
		d.log("turns: analytics recordMessage agent=%s: %v", rec.agentID, err)
	}
}

// Coordinator lines this file needs (shared files; exact anchors in
// docs/lanes/agent_events_final.md):
//
//  1. uiblocks_ext.go uiBlockToolCallSink: replace
//     d.ObserveAgentEventsToolCall(rec, upd) with
//     d.ObserveAgentEventsFinalToolCall(rec, upd).
//  2. turns.go finishTurn: after rec.result = result add
//     d.NoteAgentEventsFinalTurnFinished(rec, result.Status).
//  3. turns.go runTurn/begin paths: RecordAgentEventsFinalTurnStarted
//     at turn start, RecordAgentEventsFinalPromptUsage with the
//     prompt response, message recorders at the insert sites.
//  4. acp/client.go promptBlocksOnce: surface resultMap usage/cost
//     to the turns driver (new return or client accessor).
