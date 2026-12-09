package turns

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Agent-event producers (lane agent_events): the turns half of the
// event-only agent capabilities the parity inventory (§6 agents,
// §10.10) listed as MISSING — agent-activity,
// agent-background-work-v1 and agent-plan-steps-v1 (the teamapi half,
// WithAgentEventCapabilities, owns the announce gates and the peer
// projections; agent-runtime-snapshots, agent-error-link-v1,
// agent-create-operation-v1 and agent-welcome-v1 have no producer in
// this package and stay gated there).
//
// Evidence (fork pin 5221b9a222):
//
//   - agent-activity: Bun #emitTurnProgress (turn-lifecycle.ts:4902)
//     emits {type:"turn-progress", agentId, threadId, turnId, detail,
//     running?, activity?, error?, retry?} per tool item, with
//     running present only while a tool call is open, gated by
//     TEAM_AGENT_ACTIVITY_CAPABILITY (team-api-server.ts:4242). The
//     detail/activity derivation is Bun toolProgressText/toolActivity
//     (thread-items.ts:677,769) over ThreadItems; this host's ACP
//     stream carries tool_call/tool_call_update updates instead
//     (acp.ToolCallUpdate), already forwarded to the multiplexed
//     sink in uiBlockToolCallSink (uiblocks_ext.go). The tracker
//     below adapts the derivation to the ACP shape (kind/title/
//     rawInput instead of Bun item type/tool fields) — the generic
//     descriptor branches only; the Bun-only openBot/browser/
//     computer-use branches have no ACP producer today. The retry
//     field (Bun openbot/turn-progress notification, turn-lifecycle
//     .ts:2395) has no Go ACP source and is never emitted. Quiet
//     turns keep tracking but emit nothing (the chunk/subagent
//     convention in this driver).
//   - agent-background-work-v1: Bun buildRuntimeSnapshot carries
//     turn.backgroundWork(agentIds) (runtime-snapshot.ts:238), the
//     #waitingThreads list (turn-lifecycle.ts:585): threads parked
//     while provider work continues in the background, as
//     {agentId, taskId|null, since}. The Go signals for the same
//     fact already exist on this ACP stream and are the ones the
//     subagent fold keys on: a launch whose rawInput carries
//     background/run_in_background (subagents_producer.go:641) and
//     a completed update whose rawOutput.metadata reports
//     status "running" with a sessionID (markOpenCodeBackground,
//     subagents_producer.go:690). The tracker records those as
//     entries and drops them on the terminal tool/child update —
//     background entries deliberately survive FinishTurn, unlike
//     the subagent fold state, which finishSubagents drops.
//   - agent-plan-steps-v1: Bun derives {current,total} from the
//     plan message via conversationPlanStep
//     (ipc-conversation-plan.ts:46; runtime-snapshot.ts:212). This
//     host has NO plan producer (no plan itemType message is ever
//     written and the ACP stream has no plan kind), so the tracker
//     ships only the pure builder plus a SetPlan slot for the
//     future producer; nothing feeds it today and the capability
//     stays unannounced (see teamapi/agent_events.go).
//
// Coordinator lines this file needs (shared files, this lane must
// not edit them):
//
//  1. uiblocks_ext.go uiBlockToolCallSink, after d.foldToolCall(rec,
//     upd):
//
//         d.observeAgentEventsToolCall(rec, upd)
//
//  2. daemon.go New, after the turn driver exists (tracker + hook
//     together — the hook broadcasts through the remote glue):
//
//         agentEvents := turns.NewAgentEventsTracker()
//         d.turns.AttachAgentEventsTracker(agentEvents)
//         d.turns.AttachAgentEventsHook(func(ev map[string]any) {
//             if d.remoteGlue != nil {
//                 d.remoteGlue.EmitMap(ev)
//             }
//         })
//         // and pass agentEvents + the same hook into
//         // teamapi.AgentEventsDeps (see the daemon snippet in
//         // docs/lanes/agent_events.md).
//
// With no tracker attached observeAgentEventsToolCall is a no-op and
// the wire is unchanged.

// AgentEventsTurnProgress is one turn-progress event (Bun
// #emitTurnProgress wire shape). Running is emitted only while a
// tool call is open on the turn; Activity/Error only when set.
type AgentEventsTurnProgress struct {
	AgentID  string
	ThreadID string
	TurnID   string
	Detail   string
	Running  bool
	Activity string
	Error    string
}

// Map renders the wire object exactly like Bun: running only when
// true, activity/error only when non-empty. Detail/error are cut to
// the client validator bounds (detail 2000, error 500 UTF-16 units —
// ipc-agent-events isAgentEvent turn-progress case); an untruncated
// tool description/output made the frame invalid and dropped the peer.
func (e AgentEventsTurnProgress) Map() map[string]any {
	out := map[string]any{
		"type":     "turn-progress",
		"agentId":  e.AgentID,
		"threadId": e.ThreadID,
		"turnId":   e.TurnID,
		"detail":   uiBlockTruncateUTF16(e.Detail, 2000),
	}
	if e.Running {
		out["running"] = true
	}
	if e.Activity != "" {
		out["activity"] = e.Activity
	}
	if e.Error != "" {
		out["error"] = uiBlockTruncateUTF16(e.Error, 500)
	}
	return out
}

// AgentEventsBackgroundEntry is one background-work record (Bun
// {agentId, taskId, since} of runtime-snapshot.ts:238). TaskID is
// nil for the agent's own chat thread (the Bun ownChat path) and is
// resolved by Driver.AgentEventsBackgroundWork; the standalone
// tracker always leaves it nil.
type AgentEventsBackgroundEntry struct {
	AgentID  string
	ThreadID string
	TurnID   string
	TaskID   *string
	Since    int64 // Unix milliseconds, when the work was launched
}

// AgentEventsPlanStep is one step of a conversation plan (contracts
// ConversationPlanStep, ipc-conversation-plan.ts:10). Status is
// "pending", "inProgress" or "completed"; unknown statuses count
// as pending (the Bun clamp normalization).
type AgentEventsPlanStep struct {
	ID     string
	Text   string
	Status string
}

// AgentEventsPlanStepEntry is one runtime-snapshot planSteps row
// (Bun {agentId, turnId, current, total}, runtime-snapshot.ts:212).
type AgentEventsPlanStepEntry struct {
	AgentID string
	TurnID  string
	Current int
	Total   int
}

// AgentEventsConversationPlanStep mirrors conversationPlanStep
// (ipc-conversation-plan.ts:46): nil unless the plan has at least
// two steps and one is not completed; current is the 1-based index
// of the first inProgress step, else of the first step that is not
// completed.
func AgentEventsConversationPlanStep(steps []AgentEventsPlanStep) (current, total int, ok bool) {
	total = len(steps)
	if total < 2 {
		return 0, 0, false
	}
	next := -1
	for i, step := range steps {
		if step.Status == "inProgress" {
			next = i
			break
		}
	}
	if next < 0 {
		for i, step := range steps {
			if step.Status != "completed" {
				next = i
				break
			}
		}
	}
	if next < 0 {
		return 0, 0, false
	}
	return next + 1, total, true
}

// agentEventsBackgroundLimit mirrors the Bun read cap
// work.slice(-INPUT_LIMITS.agents) (turn-lifecycle.ts:585;
// INPUT_LIMITS.agents = 100, input-limits.ts:77).
const agentEventsBackgroundLimit = 100

// agentEventsBackgroundHardCap bounds the tracker map between
// reads; entries beyond it evict oldest-first by launch time. The
// Bun has no such bound (#waitingThreads is pruned by thread
// lifecycle); the cap only guards a producer that never reports
// terminal updates.
const agentEventsBackgroundHardCap = 1000

type agentEventsTurnState struct {
	agentID string
	open    map[string]bool // toolCallIDs currently open
}

type agentEventsBackgroundRecord struct {
	key       string // toolCallID or sessionID, whichever launched it
	toolCall  string
	sessionID string
	agentID   string
	threadID  string
	turnID    string
	since     int64
}

type agentEventsPlanKey struct {
	agentID  string
	threadID string
	turnID   string
}

// AgentEventsTracker folds the ACP tool-call stream into
// turn-progress events, background-work entries and (future) plan
// steps. The zero value is NOT usable; build with
// NewAgentEventsTracker. Safe for concurrent Observe calls (the ACP
// forwarder spawns one goroutine per update); per-turn ordering is
// best-effort, exactly like the subagent fold.
type AgentEventsTracker struct {
	mu         sync.Mutex
	turns      map[string]*agentEventsTurnState        // turnID -> state
	background map[string]*agentEventsBackgroundRecord // launch key -> record
	plans      map[agentEventsPlanKey][]AgentEventsPlanStep
}

// NewAgentEventsTracker builds an empty tracker.
func NewAgentEventsTracker() *AgentEventsTracker {
	return &AgentEventsTracker{
		turns:      make(map[string]*agentEventsTurnState),
		background: make(map[string]*agentEventsBackgroundRecord),
		plans:      make(map[agentEventsPlanKey][]AgentEventsPlanStep),
	}
}

// Observe folds one ACP update and returns the turn-progress
// events to broadcast (at most one for tool_call updates, none for
// child updates and identity-less updates). now stamps background
// launches; production passes time.Now().
func (t *AgentEventsTracker) Observe(agentID, threadID, turnID string, upd acp.ToolCallUpdate, now time.Time) []AgentEventsTurnProgress {
	if t == nil || agentID == "" || turnID == "" {
		return nil
	}
	if upd.UpdateKind == acp.ChildSessionUpdateKind {
		t.observeChildTerminal(upd)
		return nil
	}
	if upd.ToolCallID == "" {
		return nil
	}
	kind := upd.Kind
	completed := upd.Status == "completed" || upd.Status == "failed"
	failed := upd.Status == "failed"

	t.mu.Lock()
	state := t.turns[turnID]
	if state == nil {
		state = &agentEventsTurnState{agentID: agentID, open: make(map[string]bool)}
		t.turns[turnID] = state
	}
	if completed {
		delete(state.open, upd.ToolCallID)
	} else {
		state.open[upd.ToolCallID] = true
	}
	running := len(state.open) > 0
	t.noteBackgroundLocked(agentID, threadID, turnID, upd, completed, now.UnixMilli())
	t.mu.Unlock()

	detail, activity := agentEventsToolProgress(upd, kind, completed)
	if detail == "" {
		return nil
	}
	ev := AgentEventsTurnProgress{
		AgentID: agentID, ThreadID: threadID, TurnID: turnID,
		Detail: detail, Running: running, Activity: activity,
	}
	if failed {
		ev.Error = strings.TrimSpace(subagentResultText(upd.RawOutput, upd.Content))
	}
	return []AgentEventsTurnProgress{ev}
}

// observeChildTerminal drops a background entry when its child
// session reports a terminal status (the foldChildStatusLocked
// terminal set, subagents_producer.go:890).
func (t *AgentEventsTracker) observeChildTerminal(upd acp.ToolCallUpdate) {
	record := subagentRecord(upd.Raw)
	if record == nil || subagentStr(record, "type") != "status" {
		return
	}
	switch subagentStr(record, "status") {
	case "completed", "failed", "interrupted":
	default:
		return
	}
	childID := subagentStr(record, "childSessionId")
	if childID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, rec := range t.background {
		if rec.sessionID == childID || key == childID {
			delete(t.background, key)
		}
	}
}

// noteBackgroundLocked applies the background-launch signals to
// the entry map. Caller holds t.mu.
func (t *AgentEventsTracker) noteBackgroundLocked(agentID, threadID, turnID string, upd acp.ToolCallUpdate, completed bool, since int64) {
	input := subagentRecordValue(upd.RawInput)
	backgroundLaunch := false
	if input != nil {
		if flag, _ := input["background"].(bool); flag {
			backgroundLaunch = true
		}
		if flag, _ := input["run_in_background"].(bool); flag {
			backgroundLaunch = true
		}
	}
	if backgroundLaunch && upd.ToolCallID != "" && !completed {
		t.addBackgroundLocked(&agentEventsBackgroundRecord{
			key: upd.ToolCallID, toolCall: upd.ToolCallID,
			agentID: agentID, threadID: threadID, turnID: turnID, since: since,
		})
		return
	}
	// markOpenCodeBackground signal: a completed update whose
	// rawOutput.metadata still reports the child as running.
	if upd.Status == "completed" {
		if metadata := subagentRecordField(subagentRecordValue(upd.RawOutput), "metadata"); metadata != nil {
			if subagentStr(metadata, "status") == "running" {
				if sessionID := subagentStr(metadata, "sessionID"); sessionID != "" {
					t.addBackgroundLocked(&agentEventsBackgroundRecord{
						key: sessionID, toolCall: upd.ToolCallID, sessionID: sessionID,
						agentID: agentID, threadID: threadID, turnID: turnID, since: since,
					})
					return
				}
			}
		}
	}
	// A terminal update without the still-running signal retires
	// any launch entry for the same tool call.
	if completed {
		for key, rec := range t.background {
			if rec.toolCall == upd.ToolCallID {
				delete(t.background, key)
			}
		}
	}
}

// addBackgroundLocked inserts one entry, evicting oldest-first
// past the hard cap. Caller holds t.mu.
func (t *AgentEventsTracker) addBackgroundLocked(rec *agentEventsBackgroundRecord) {
	if rec.key == "" {
		return
	}
	if _, exists := t.background[rec.key]; !exists {
		for len(t.background) >= agentEventsBackgroundHardCap {
			oldestKey := ""
			var oldest int64
			for key, existing := range t.background {
				if oldestKey == "" || existing.since < oldest {
					oldestKey, oldest = key, existing.since
				}
			}
			if oldestKey == "" {
				break
			}
			delete(t.background, oldestKey)
		}
	}
	t.background[rec.key] = rec
}

// FinishTurn drops the turn's open-tool state. Background entries
// deliberately survive: continuing in the background after the
// parent turn ends is the fact the capability reports.
func (t *AgentEventsTracker) FinishTurn(turnID string) {
	if t == nil || turnID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.turns, turnID)
}

// ForgetAgent drops every tracker record for one agent (turns,
// background entries, plans). The daemon calls it when an agent
// is deleted; no Go producer calls it today.
func (t *AgentEventsTracker) ForgetAgent(agentID string) {
	if t == nil || agentID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for turnID, state := range t.turns {
		if state.agentID == agentID {
			delete(t.turns, turnID)
		}
	}
	for key, rec := range t.background {
		if rec.agentID == agentID {
			delete(t.background, key)
		}
	}
	for key := range t.plans {
		if key.agentID == agentID {
			delete(t.plans, key)
		}
	}
}

// BackgroundWork returns the live background entries for the
// given agents (all agents when the list is empty), oldest first,
// capped at the Bun read limit. TaskID stays nil (own-chat); the
// Driver method resolves it.
func (t *AgentEventsTracker) BackgroundWork(agentIDs []string) []AgentEventsBackgroundEntry {
	if t == nil {
		return nil
	}
	allowed := agentEventsAgentSet(agentIDs)
	t.mu.Lock()
	defer t.mu.Unlock()
	records := make([]*agentEventsBackgroundRecord, 0, len(t.background))
	for _, rec := range t.background {
		if allowed == nil || allowed[rec.agentID] {
			records = append(records, rec)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].since != records[j].since {
			return records[i].since < records[j].since
		}
		return records[i].key < records[j].key
	})
	if len(records) > agentEventsBackgroundLimit {
		records = records[len(records)-agentEventsBackgroundLimit:]
	}
	out := make([]AgentEventsBackgroundEntry, 0, len(records))
	for _, rec := range records {
		out = append(out, AgentEventsBackgroundEntry{
			AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.turnID,
			Since: rec.since,
		})
	}
	return out
}

// SetPlan stores one turn's plan steps (a copy). The future plan
// producer calls this when a plan message lands; nothing in the
// Go host calls it today.
func (t *AgentEventsTracker) SetPlan(agentID, threadID, turnID string, steps []AgentEventsPlanStep) {
	if t == nil || agentID == "" || turnID == "" {
		return
	}
	copied := make([]AgentEventsPlanStep, len(steps))
	copy(copied, steps)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.plans[agentEventsPlanKey{agentID: agentID, threadID: threadID, turnID: turnID}] = copied
}

// PlanSteps returns the snapshot planSteps rows derivable from
// the stored plans for the given agents (all when empty), in
// deterministic agent/turn order. Empty until a producer feeds
// SetPlan — the capability gate depends on it staying empty
// until then.
func (t *AgentEventsTracker) PlanSteps(agentIDs []string) []AgentEventsPlanStepEntry {
	if t == nil {
		return nil
	}
	allowed := agentEventsAgentSet(agentIDs)
	t.mu.Lock()
	defer t.mu.Unlock()
	keys := make([]agentEventsPlanKey, 0, len(t.plans))
	for key := range t.plans {
		if allowed == nil || allowed[key.agentID] {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].agentID != keys[j].agentID {
			return keys[i].agentID < keys[j].agentID
		}
		return keys[i].turnID < keys[j].turnID
	})
	out := []AgentEventsPlanStepEntry{}
	for _, key := range keys {
		if current, total, ok := AgentEventsConversationPlanStep(t.plans[key]); ok {
			out = append(out, AgentEventsPlanStepEntry{
				AgentID: key.agentID, TurnID: key.turnID, Current: current, Total: total,
			})
		}
	}
	return out
}

func agentEventsAgentSet(agentIDs []string) map[string]bool {
	if len(agentIDs) == 0 {
		return nil
	}
	set := make(map[string]bool, len(agentIDs))
	for _, id := range agentIDs {
		set[id] = true
	}
	return set
}

// --- detail/activity derivation (toolProgressText/toolActivity
// adapted to the ACP shape; see the file doc) --------------------

// Detail texts are the Bun en/status/agent.ts source texts,
// verbatim.
const (
	agentEventsTextToolStepFailed       = "A tool step failed; reviewing the result and deciding what to try next…"
	agentEventsTextToolResultReviewing  = "Reviewing the latest tool result…"
	agentEventsTextScreenCapture        = "Asking to capture the screen…"
	agentEventsTextScreenCaptureDone    = "Reviewing the screen capture…"
	agentEventsTextSourcesSearching     = "Searching for current information…"
	agentEventsTextSourcesReviewing     = "Reviewing the sources and information I found…"
	agentEventsTextInformationGathering = "Gathering the relevant information…"
	agentEventsTextInformationReviewing = "Reviewing the information I gathered…"
	agentEventsTextWorkChecking         = "Checking the work…"
	agentEventsTextWorkReviewing        = "Reviewing the verification results…"
	agentEventsTextChangesMaking        = "Making the requested changes…"
	agentEventsTextChangesReviewing     = "Reviewing the changes I made…"
	agentEventsTextCoordinating         = "Coordinating with another agent…"
	agentEventsTextAgentReviewing       = "Reviewing the other agent’s response…"
	agentEventsTextCommandRunning       = "Running a command…"
	agentEventsTextToolStepWorking      = "Working through the next tool-assisted step…"
)

// agentEventsToolProgress derives (detail, activity) for one ACP
// tool update. The branch order mirrors Bun toolProgressText:
// failed first, then capture_screen, then a running description,
// then the descriptor families (web, read, check, edit, delegate),
// then the unnamed-shell line, then the generic working/reviewing
// pair. Activity mirrors toolActivity: completed is reviewing,
// otherwise the kind map (execute running, edit editing, read
// reading, search searching, fetch browsing, subagent delegating,
// everything else working).
func agentEventsToolProgress(upd acp.ToolCallUpdate, kind string, completed bool) (detail, activity string) {
	activity = agentEventsActivity(upd, kind, completed)
	if upd.Status == "failed" {
		return agentEventsTextToolStepFailed, activity
	}
	descriptor := strings.ToLower(strings.Join([]string{kind, upd.Name, upd.Title}, " "))
	if strings.Contains(descriptor, "capture_screen") {
		if completed {
			return agentEventsTextScreenCaptureDone, activity
		}
		return agentEventsTextScreenCapture, activity
	}
	if !completed {
		if description := agentEventsInputDescription(upd); description != "" {
			return description, activity
		}
	}
	// ACP adaptation: the tool NAME is structured here (Bun fuzzes
	// a descriptor built from item type/title strings), so a known
	// subagent tool is classified by name before the fuzzy
	// descriptor families — otherwise "task: research" would land
	// in the web branch on the substring "search".
	if agentEventsIsSubagentTool(upd) {
		if completed {
			return agentEventsTextAgentReviewing, activity
		}
		return agentEventsTextCoordinating, activity
	}
	switch {
	case kind == "fetch" || agentEventsDescriptorHas(descriptor, "search", "browser", "fetch", "navigate", "open_url", "web"):
		if completed {
			return agentEventsTextSourcesReviewing, activity
		}
		return agentEventsTextSourcesSearching, activity
	case kind == "read" || agentEventsDescriptorHas(descriptor, "read", "find", "list", "get", "inspect", "snapshot"):
		if completed {
			return agentEventsTextInformationReviewing, activity
		}
		return agentEventsTextInformationGathering, activity
	case agentEventsDescriptorHas(descriptor, "test", "check", "lint", "build", "verify"):
		if completed {
			return agentEventsTextWorkReviewing, activity
		}
		return agentEventsTextWorkChecking, activity
	case kind == "edit" || kind == "delete" || kind == "move" ||
		agentEventsDescriptorHas(descriptor, "write", "edit", "patch", "create", "update", "delete", "move", "filechange"):
		if completed {
			return agentEventsTextChangesReviewing, activity
		}
		return agentEventsTextChangesMaking, activity
	case !completed && (kind == "execute" || agentEventsIsShellTool(upd)):
		return agentEventsTextCommandRunning, activity
	case completed:
		return agentEventsTextToolResultReviewing, activity
	default:
		return agentEventsTextToolStepWorking, activity
	}
}

func agentEventsActivity(upd acp.ToolCallUpdate, kind string, completed bool) string {
	if completed {
		return "reviewing"
	}
	switch kind {
	case "execute":
		return "running"
	case "edit", "delete", "move":
		return "editing"
	case "read":
		return "reading"
	case "search":
		return "searching"
	case "fetch":
		return "browsing"
	}
	if agentEventsIsSubagentTool(upd) {
		return "delegating"
	}
	return "working"
}

func agentEventsDescriptorHas(descriptor string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(descriptor, needle) {
			return true
		}
	}
	return false
}

// agentEventsIsSubagentTool reports whether the update names a
// subagent-spawning tool (the subagentToolTitle set the fold keys
// on, subagents_producer.go:602).
func agentEventsIsSubagentTool(upd acp.ToolCallUpdate) bool {
	name := upd.Name
	if name == "" {
		name = upd.Title
	}
	_, isTool := subagentToolTitle(name)
	return isTool
}

// agentEventsIsShellTool mirrors isShellCommand's name half: a
// bare bash/powershell tool name.
func agentEventsIsShellTool(upd acp.ToolCallUpdate) bool {
	name := strings.ToLower(strings.TrimSpace(firstNonEmpty(upd.Name, upd.Title)))
	return name == "bash" || name == "powershell"
}

// agentEventsInputDescription reads rawInput.description (the Bun
// item description branch), trimmed; non-string or blank values
// yield "".
func agentEventsInputDescription(upd acp.ToolCallUpdate) string {
	input := subagentRecordValue(upd.RawInput)
	if input == nil {
		return ""
	}
	text, _ := input["description"].(string)
	return strings.TrimSpace(text)
}

// --- Driver glue (sync.Map state, the sync_msg_hooks precedent) --

// agentEventsState is the per-driver tracker/hook slot. The
// sync.Map registry keyed by *Driver (the sync_msg_hooks.go /
// uiblocks_ext.go precedent) keeps this lane out of the Driver
// struct in turns.go.
type agentEventsState struct {
	mu      sync.Mutex
	tracker *AgentEventsTracker
	hook    func(map[string]any)
}

var agentEventsStates sync.Map // *Driver -> *agentEventsState

func (d *Driver) agentEventsState() *agentEventsState {
	if d == nil {
		return &agentEventsState{}
	}
	if existing, ok := agentEventsStates.Load(d); ok {
		return existing.(*agentEventsState)
	}
	st := &agentEventsState{}
	actual, _ := agentEventsStates.LoadOrStore(d, st)
	return actual.(*agentEventsState)
}

// AttachAgentEventsTracker registers the tracker the multiplexed
// tool-call sink feeds (coordinator line 1 in the file doc). A nil
// tracker detaches: no turn-progress is derived and the
// agent-activity capability must stay unannounced. Call once at
// startup; safe for concurrent use with the sink.
func (d *Driver) AttachAgentEventsTracker(t *AgentEventsTracker) {
	if d == nil {
		return
	}
	st := d.agentEventsState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.tracker = t
}

// AttachAgentEventsHook registers the broadcast hook each derived
// turn-progress event forwards to (the daemon passes its remote
// glue EmitMap closure). A nil hook detaches: events are derived
// (background/plan state still folds) but never leave the host.
// The hook runs on the ACP forwarder goroutine without locks
// held, exactly like the subagent fold's emit.
func (d *Driver) AttachAgentEventsHook(hook func(map[string]any)) {
	if d == nil {
		return
	}
	st := d.agentEventsState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.hook = hook
}

func (d *Driver) agentEventsSnapshot() (*AgentEventsTracker, func(map[string]any)) {
	if d == nil {
		return nil, nil
	}
	st := d.agentEventsState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.tracker, st.hook
}

// observeAgentEventsToolCall is the drive-by feed the coordinator
// adds to uiBlockToolCallSink after the subagent fold. Quiet
// turns fold tracker state but emit nothing (the driver chunk
// convention). A nil tracker or hook makes it a no-op beyond the
// fold.
func (d *Driver) observeAgentEventsToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	tracker, hook := d.agentEventsSnapshot()
	if tracker == nil {
		return
	}
	events := tracker.Observe(rec.agentID, rec.threadID, rec.id, upd, time.Now())
	if hook == nil || rec.quiet {
		return
	}
	for _, ev := range events {
		hook(ev.Map())
	}
}

// AgentEventsBackgroundWork returns the tracker's live background
// entries for the agents, with TaskID resolved through the strict
// task lookup (TurnsExtTaskIDForThread; own-chat threads and
// stores without the seam stay nil — the Bun ownChat path). Nil
// without an attached tracker.
func (d *Driver) AgentEventsBackgroundWork(agentIDs []string) []AgentEventsBackgroundEntry {
	tracker, _ := d.agentEventsSnapshot()
	if tracker == nil {
		return nil
	}
	entries := tracker.BackgroundWork(agentIDs)
	if d.store == nil {
		return entries
	}
	seam, ok := d.store.(turnsExtTaskResolver)
	if !ok || seam == nil {
		return entries
	}
	for i := range entries {
		if entries[i].ThreadID == "" || entries[i].TaskID != nil {
			continue
		}
		if taskID, found, err := seam.TurnsExtTaskIDForThread(context.Background(), entries[i].ThreadID); err == nil && found {
			resolved := taskID
			entries[i].TaskID = &resolved
		}
	}
	return entries
}

// AgentEventsPlanSteps returns the snapshot planSteps rows from
// the attached tracker (empty today: no producer feeds SetPlan).
func (d *Driver) AgentEventsPlanSteps(agentIDs []string) []AgentEventsPlanStepEntry {
	tracker, _ := d.agentEventsSnapshot()
	if tracker == nil {
		return nil
	}
	return tracker.PlanSteps(agentIDs)
}
