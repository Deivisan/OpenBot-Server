package turns

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Subagent producer: fold provider subagent activity into per-turn
// []teamapi.ConversationSubagent state, emit it live as
// `turn/subagents/updated`, and persist the clamped list onto the
// assistant message at turn end. This mirrors the Bun producers:
//
//   - src/backend/agent/acp-subagent-updates.ts
//     (foldAcpSubagentTool for spawn_agent/delegate_task/Agent-style
//     tool calls, foldOpenCodeChildUpdate for opencode child-session
//     updates, noteOpenCodeLaunch/markOpenCodeBackground),
//   - src/backend/agent/subagent-updates.ts
//     (foldClaudeSubagentCall/Message/Result/TaskMessage for Claude
//     Agent/Task + task_started/task_updated/task_notification, and
//     foldCodexSubagentItem/foldCodexSubagentActivity/
//     foldCodexChildItem for Codex spawnAgent items),
//   - turn-lifecycle.ts #applySubagents/#trackSubagents for the
//     emit + persist shape (SUBAGENTS_UPDATED_METHOD =
//     "turn/subagents/updated").
//
// Deliberate divergences from Bun, Go-host shaped:
//
//   - Persistence attaches the clamped list to the assistant
//     message row (message_id "<turnID>:assistant", message_json
//     "subagents" key) instead of Bun's separate
//     "<turnID>:subagents" itemType=subagents message — the Go
//     projection in teamapi/subagents.go already attaches onto the
//     assistant message, and teamapi's AttachMessageSubagents owns
//     the write. The Bun-only side effects of #applySubagents
//     (runtime-snapshot tracking, unread background reports, the
//     `subagent-failed` bridge event) have no Go producer yet and
//     stay out of scope.
//   - The ACP tool fold also accepts the opencode "task" tool name
//     (the Bun opencode flavor sets no subagentTools and relies on
//     child updates alone). Both keyings are reconciled through the
//     launch/alias mechanics below, so a task that arrives via both
//     streams still folds into one subagent. Dropping "task" from
//     subagentToolNames restores exact Bun behavior.
//   - Tool-name matching is case-insensitive on the bare name and
//     on the "name: …" title prefix (opencode lowercases tool
//     names; Claude spells them "Agent"/"Task").
//
// Coordinator lines this file needs (shared files, this lane must
// not edit them), in turns.go:
//
//  1. Driver struct: one field next to capsMu/clientCaps —
//
//         // subagents folds provider subagent activity per turn
//         // (subagents_producer.go); zero value usable.
//         subagents subagentState
//
//  2. Event struct: one field after Retry —
//
//         Subagents []teamapi.ConversationSubagent
//
//     and in Map(), after the Retry block —
//
//         if len(e.Subagents) > 0 {
//             out["subagents"] = e.Subagents
//         }
//
//     (Map already renders type/agentId/botId/threadId/turnId for
//     every event, which is exactly the Bun notification params
//     {threadId, turnId, subagents} plus the bridge ids.)
//
//  3. runTurn, right after client.SetChunkSink(...):
//
//         client.SetToolCallSink(func(upd acp.ToolCallUpdate) {
//             d.foldToolCall(rec, upd)
//         })
//
//  4. finishTurn, as its first statement (before rec.result is
//     recorded/emitted, so the final stopped state is persisted
//     before turn-completed goes out):
//
//         d.finishSubagents(rec)
//
// finishTurn runs after runTurn's completed-path assistant insert,
// so the attach lands on the persisted row; on failed/interrupted
// turns no assistant row exists and the attach is a silent no-op
// (AttachMessageSubagents), matching the insert's best-effort
// posture. No TurnStore interface change is needed: finishSubagents
// asserts the optional subagentAttachStore seam, which *teamapi.
// SQLStore satisfies via teamapi/subagents_producer_store.go.
//
// Announcement condition (coordinator): subagents-v1 may flip to
// announced only when ALL of the following hold — (a) the acp
// coordinator lines landed (client.go field + handleSessionUpdate/
// dispatch forwarding + child-session-updates meta, see
// acp/subagents_producer.go), (b) turns lines (1)-(4) above landed,
// (c) teamapi lines landed (ConversationMessage.Subagents field +
// projectMessageRow fill; the Bun capability gate per peer is the
// coordinator's call — the fill attaches whenever a row carries a
// list), and (d) the batch compile + tests pass. Until then
// teamapi.DeclareSubagentsCapability keeps the entry unannounced
// and the wire is unchanged: no capability, no key, no event.

// SubagentsUpdatedEventType is the wire type of the live subagent
// event (Bun SUBAGENTS_UPDATED_METHOD).
const SubagentsUpdatedEventType = "turn/subagents/updated"

// Internal fold kinds beyond the acp sink kinds. The Go host's
// provider is opencode, so only acp.* kinds arrive in production
// today; the Claude/Codex kinds mirror the Bun folders for when
// those providers' notifications surface as session updates.
const (
	subagentKindClaudeTask     = "claude_task"
	subagentKindClaudeMessage  = "claude_message"
	subagentKindCodexItem      = "codex_item"
	subagentKindCodexActivity  = "codex_activity"
	subagentKindCodexChildItem = "codex_child_item"
)

// subagentToolNames are the ACP tool names that spawn a subagent
// (Bun flavors: spawn_agent, delegate_task, Agent; plus Claude's
// Task and opencode's task — see the file doc divergence note).
var subagentToolNames = []string{"task", "agent", "spawn_agent", "spawnagent", "delegate_task"}

// Bounds mirroring the Bun folders (the wire clamp in teamapi is
// the second line of defense).
const (
	subagentStreamLimit = 2_000 // OPENCODE_STREAM_LIMIT per streamed step
	subagentLaunchLimit = 24    // OPENCODE_LAUNCH_LIMIT remembered launches
)

// subagentChange is one folded change to emit (Bun SubagentChange).
type subagentChange struct {
	TurnID    string
	Subagents []teamapi.ConversationSubagent
}

// subagentTurn is one turn's folded state (Bun SubagentTurn).
type subagentTurn struct {
	subagents []teamapi.ConversationSubagent
	ended     bool
}

// openCodeLaunch remembers one tool call's description/prompt so
// the matching child-session creation can inherit them (Bun
// OpenCodeLaunch, keyed by toolCallId, matched back by title).
type openCodeLaunch struct {
	callID     string
	title      string
	prompt     *string
	agentType  *string
	background bool
}

// subagentState is the per-driver folding state (Bun SubagentState
// plus the opencode launches). The zero value is usable: maps are
// lazily initialized under mu. All methods assume mu is held unless
// they lock themselves (foldSubagentUpdate, snapshot, drop,
// endTurn).
type subagentState struct {
	mu          sync.Mutex
	turns       map[string]*subagentTurn
	turnOf      map[string]string
	aliases     map[string]string
	streams     map[string]map[string]string
	launches    map[string]openCodeLaunch
	launchOrder []string
}

func (s *subagentState) ensureLocked() {
	if s.turns == nil {
		s.turns = make(map[string]*subagentTurn)
	}
	if s.turnOf == nil {
		s.turnOf = make(map[string]string)
	}
	if s.aliases == nil {
		s.aliases = make(map[string]string)
	}
	if s.streams == nil {
		s.streams = make(map[string]map[string]string)
	}
	if s.launches == nil {
		s.launches = make(map[string]openCodeLaunch)
	}
}

// subagentAttachStore is the optional persistence seam finishSubagents
// asserts on the driver store; *teamapi.SQLStore satisfies it.
type subagentAttachStore interface {
	AttachMessageSubagents(ctx context.Context, threadID, messageID string, subagents []teamapi.ConversationSubagent) error
}

// foldToolCall is the sink adapter runTurn registers on the turn's
// ACP client: it folds one acp observation into the turn's state
// and emits the clamped list when the fold changed something.
// Quiet turns fold and persist but emit nothing (the chunk
// convention). It runs in the acp forwarder's goroutine, never on
// the read loop.
func (d *Driver) foldToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	kind := upd.UpdateKind
	if kind == "" {
		kind = acp.ToolCallSessionUpdate
	}
	change := foldSubagentUpdate(&d.subagents, rec.id, kind, upd.Raw, subagentNow())
	if change == nil || rec.quiet {
		return
	}
	d.emitEvent(Event{
		Type: SubagentsUpdatedEventType, AgentID: rec.agentID, ThreadID: rec.threadID,
		TurnID: rec.id, Subagents: change.Subagents,
	})
}

// finishSubagents ends the turn's subagent state (running
// non-background subagents stop, Bun endSubagentTurn), persists the
// final clamped list onto the assistant message, drops the state,
// and emits the final change when the ending changed something.
// Coordinator line (4) in the file doc calls it from finishTurn.
func (d *Driver) finishSubagents(rec *turnRecord) {
	if d == nil || rec == nil {
		return
	}
	now := subagentNow()
	// Snapshot BEFORE ending: endTurn's change mirrors
	// subagentChange, which drops the turn state once ended with
	// nothing running — the clamped list it returns is taken
	// pre-drop, but a no-change endTurn drops silently, so the
	// pre-end snapshot is the only copy left to persist then.
	before := d.subagents.snapshot(rec.id)
	change := d.subagents.endTurn(rec.id, now)
	final := before
	if change != nil {
		final = change.Subagents
	}
	if len(final) > 0 {
		if store, ok := d.store.(subagentAttachStore); ok {
			if err := store.AttachMessageSubagents(context.Background(), rec.threadID, rec.id+":assistant", final); err != nil {
				d.log("turns: attach subagents agent=%s turn=%s: %v", rec.agentID, rec.id, err)
			}
		}
	}
	d.subagents.drop(rec.id)
	if change != nil && !rec.quiet {
		d.emitEvent(Event{
			Type: SubagentsUpdatedEventType, AgentID: rec.agentID, ThreadID: rec.threadID,
			TurnID: rec.id, Subagents: change.Subagents,
		})
	}
}

func subagentNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// foldSubagentUpdate folds one raw provider observation into the
// per-turn state. kind selects the folder: the acp sink kinds
// (tool_call, tool_call_update, opencode/session/child_update) or
// one of the internal Claude/Codex mirror kinds. raw is the update
// object (session/update params wrapped under "update" are also
// tolerated for the tool kinds). It returns the clamped change to
// emit, or nil when the observation changed nothing.
func foldSubagentUpdate(state *subagentState, turnID, kind string, raw json.RawMessage, now string) *subagentChange {
	if state == nil || len(raw) == 0 {
		return nil
	}
	if now == "" {
		now = subagentNow()
	}
	record := subagentRecord(raw)
	if record == nil {
		return nil
	}
	if kind == acp.ToolCallSessionUpdate || kind == acp.ToolCallUpdateSessionUpdate {
		if inner := subagentRecordField(record, "update"); inner != nil {
			if _, isUpdate := inner["sessionUpdate"].(string); isUpdate {
				record = inner
			}
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.ensureLocked()
	switch kind {
	case acp.ToolCallSessionUpdate, acp.ToolCallUpdateSessionUpdate:
		state.noteLaunchLocked(record)
		return state.foldAcpToolLocked(turnID, record, now)
	case acp.ChildSessionUpdateKind:
		return state.foldChildLocked(turnID, record, now)
	case subagentKindClaudeTask:
		return state.foldClaudeTaskLocked(record, now)
	case subagentKindClaudeMessage:
		return state.foldClaudeMessageLocked(record)
	case subagentKindCodexItem:
		return state.foldCodexItemLocked(turnID, record, now)
	case subagentKindCodexActivity:
		return state.foldCodexActivityLocked(turnID, record, now)
	case subagentKindCodexChildItem:
		return state.foldCodexChildItemLocked(record)
	default:
		return nil
	}
}

// snapshot returns the turn's clamped list (nil when the turn has
// no state or nothing survives the clamp). It does not drop state.
func (s *subagentState) snapshot(turnID string) []teamapi.ConversationSubagent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	return s.snapshotLocked(turnID)
}

func (s *subagentState) snapshotLocked(turnID string) []teamapi.ConversationSubagent {
	turn := s.turns[turnID]
	if turn == nil {
		return nil
	}
	return teamapi.ClampConversationSubagents(turn.subagents)
}

// drop removes one turn's folded state and indexes.
func (s *subagentState) drop(turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	s.dropTurnLocked(turnID)
}

func (s *subagentState) dropTurnLocked(turnID string) {
	turn := s.turns[turnID]
	if turn == nil {
		return
	}
	for _, subagent := range turn.subagents {
		delete(s.turnOf, subagent.ID)
		delete(s.streams, subagent.ID)
	}
	delete(s.turns, turnID)
	for alias, id := range s.aliases {
		if _, live := s.turnOf[id]; !live {
			delete(s.aliases, alias)
		}
	}
}

// endTurn marks the turn ended and stops every still-running
// subagent (Bun endSubagentTurn stops only non-background ones).
func (s *subagentState) endTurn(turnID, now string) *subagentChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	turn := s.turns[turnID]
	if turn == nil {
		return nil
	}
	turn.ended = true
	changed := false
	for i := range turn.subagents {
		if !turn.subagents[i].Background {
			changed = endSubagentLocked(&turn.subagents[i], teamapi.SubagentStatusStopped, now, "") || changed
		}
	}
	change := s.changeLocked(turnID)
	if !changed {
		return nil
	}
	return change
}

// changeLocked mirrors subagentChange: clamp the turn's list, and
// when the turn has ended with nothing running, drop its state
// (the returned clamped list is taken before the drop).
func (s *subagentState) changeLocked(turnID string) *subagentChange {
	turn := s.turns[turnID]
	if turn == nil {
		return nil
	}
	clamped := teamapi.ClampConversationSubagents(turn.subagents)
	if clamped == nil {
		clamped = []teamapi.ConversationSubagent{}
	}
	allEnded := true
	for _, subagent := range turn.subagents {
		if subagent.Status == teamapi.SubagentStatusRunning {
			allEnded = false
			break
		}
	}
	if turn.ended && allEnded {
		s.dropTurnLocked(turnID)
	}
	return &subagentChange{TurnID: turnID, Subagents: clamped}
}

// turnOfID resolves an identifier (following aliases such as
// childSessionId -> toolCallId) to its owning turn.
func (s *subagentState) turnOfID(id string) string {
	for hops := 0; hops < 8; hops++ {
		turnID, ok := s.turnOf[id]
		if ok {
			return turnID
		}
		next, aliased := s.aliases[id]
		if !aliased || next == id {
			return ""
		}
		id = next
	}
	return ""
}

// forID returns the live subagent record for an identifier
// (alias-resolved), or nil. The pointer is only valid under mu and
// until the next append to the turn's slice.
func (s *subagentState) forID(id string) *teamapi.ConversationSubagent {
	turnID := s.turnOfID(id)
	if turnID == "" {
		return nil
	}
	// Resolve to the canonical id the turn holds.
	canonical := id
	for hops := 0; hops < 8; hops++ {
		if _, ok := s.turnOf[canonical]; ok {
			break
		}
		next, aliased := s.aliases[canonical]
		if !aliased || next == canonical {
			break
		}
		canonical = next
	}
	turn := s.turns[turnID]
	if turn == nil {
		return nil
	}
	for i := range turn.subagents {
		if turn.subagents[i].ID == canonical {
			return &turn.subagents[i]
		}
	}
	return nil
}

func (s *subagentState) startLocked(turnID string, subagent teamapi.ConversationSubagent) *subagentChange {
	turn := s.turns[turnID]
	if turn == nil {
		turn = &subagentTurn{}
		s.turns[turnID] = turn
	}
	if subagent.Steps == nil {
		subagent.Steps = []teamapi.ConversationSubagentStep{}
	}
	turn.subagents = append(turn.subagents, subagent)
	s.turnOf[subagent.ID] = turnID
	return s.changeLocked(turnID)
}

func (s *subagentState) dropLocked(id string) *subagentChange {
	turnID := s.turnOfID(id)
	turn := s.turns[turnID]
	if turn == nil {
		return nil
	}
	kept := turn.subagents[:0]
	for _, subagent := range turn.subagents {
		if subagent.ID != id {
			kept = append(kept, subagent)
		}
	}
	turn.subagents = kept
	delete(s.turnOf, id)
	delete(s.streams, id)
	return s.changeLocked(turnID)
}

// pushStepLocked mirrors pushSubagentStep: trim, replace by id or
// append, keep only the last step-limit steps.
func pushStepLocked(subagent *teamapi.ConversationSubagent, step teamapi.ConversationSubagentStep) bool {
	text := strings.TrimSpace(step.Text)
	if text == "" {
		return false
	}
	step.Text = text
	for i := range subagent.Steps {
		if subagent.Steps[i].ID == step.ID {
			subagent.Steps[i] = step
			return true
		}
	}
	subagent.Steps = append(subagent.Steps, step)
	if len(subagent.Steps) > teamapi.ConversationSubagentStepLimit {
		subagent.Steps = append([]teamapi.ConversationSubagentStep(nil), subagent.Steps[len(subagent.Steps)-teamapi.ConversationSubagentStepLimit:]...)
	}
	return true
}

// pushReportLocked mirrors pushSubagentReport.
func pushReportLocked(subagent *teamapi.ConversationSubagent, text string) {
	if last := len(subagent.Steps) - 1; last >= 0 {
		step := subagent.Steps[last]
		if step.Kind == teamapi.SubagentStepText && step.ID != subagent.ID+":result" && step.Text == strings.TrimSpace(text) {
			return
		}
	}
	pushStepLocked(subagent, teamapi.ConversationSubagentStep{
		ID: subagent.ID + ":result", Kind: teamapi.SubagentStepText, Text: text,
	})
}

// endSubagentLocked mirrors endSubagent: only a running subagent
// ends; the error is recorded only when non-empty.
func endSubagentLocked(subagent *teamapi.ConversationSubagent, status teamapi.ConversationSubagentStatus, endedAt, errText string) bool {
	if subagent.Status != teamapi.SubagentStatusRunning {
		return false
	}
	subagent.Status = status
	ended := endedAt
	subagent.EndedAt = &ended
	if errText != "" {
		errCopy := errText
		subagent.Error = &errCopy
	}
	return true
}

// --- ACP tool calls (foldAcpSubagentTool) -------------------------------

// noteLaunchLocked remembers one tool call's launch (Bun
// noteOpenCodeLaunch): only calls whose record input carries both a
// description and a prompt and no sessionID qualify; the map is
// capped at subagentLaunchLimit with oldest-first eviction.
func (s *subagentState) noteLaunchLocked(update map[string]any) {
	input := subagentRecordField(update, "rawInput")
	if input == nil {
		return
	}
	title := subagentFirstString(input, "description")
	prompt := subagentFirstString(input, "prompt")
	if title == nil || prompt == nil {
		return
	}
	if _, hasSession := input["sessionID"].(string); hasSession {
		return
	}
	callID := subagentStr(update, "toolCallId")
	if callID == "" {
		return
	}
	background, _ := input["background"].(bool)
	s.launches[callID] = openCodeLaunch{
		callID:     callID,
		title:      *title,
		prompt:     prompt,
		agentType:  subagentFirstString(input, "agent", "subagent_type"),
		background: background,
	}
	s.launchOrder = append(s.launchOrder, callID)
	for len(s.launchOrder) > subagentLaunchLimit {
		oldest := s.launchOrder[0]
		s.launchOrder = s.launchOrder[1:]
		delete(s.launches, oldest)
	}
}

// takeLaunchLocked returns (and forgets) the launch whose title
// matches a child session's title (Bun takeLaunch by title).
func (s *subagentState) takeLaunchLocked(title string) (openCodeLaunch, bool) {
	for _, callID := range s.launchOrder {
		launch, ok := s.launches[callID]
		if !ok {
			continue
		}
		if launch.title != title {
			continue
		}
		delete(s.launches, callID)
		for i, id := range s.launchOrder {
			if id == callID {
				s.launchOrder = append(s.launchOrder[:i], s.launchOrder[i+1:]...)
				break
			}
		}
		return launch, true
	}
	return openCodeLaunch{}, false
}

// subagentToolTitle reports whether name is a subagent tool and the
// title it carries ("" for a bare name, the remainder for
// "name: …"), mirroring subagentToolTitle with the case-insensitive
// divergence documented above.
func subagentToolTitle(name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	for _, tool := range subagentToolNames {
		if strings.EqualFold(trimmed, tool) {
			return "", true
		}
		if len(trimmed) > len(tool)+2 && strings.EqualFold(trimmed[:len(tool)], tool) && trimmed[len(tool):len(tool)+2] == ": " {
			return strings.TrimSpace(trimmed[len(tool)+2:]), true
		}
	}
	return "", false
}

// foldAcpToolLocked mirrors foldAcpSubagentTool.
func (s *subagentState) foldAcpToolLocked(turnID string, update map[string]any, now string) *subagentChange {
	callID := subagentStr(update, "toolCallId")
	if callID == "" {
		return nil
	}
	name := subagentStr(update, "name")
	if name == "" {
		name = subagentStr(update, "title")
	}
	title, isTool := subagentToolTitle(name)
	status := subagentStr(update, "status")
	existing := s.forID(callID)
	ended := status == "completed" || status == "failed"
	if existing == nil && (!isTool || ended) {
		return nil
	}
	// Background launches that already ran in the background are
	// dropped from the dock entirely (Bun: input background flags).
	var input map[string]any
	if record := subagentRecordField(update, "rawInput"); record != nil {
		input = record
	} else if !ended {
		input = subagentJSONRecord(subagentContentText(update["content"]))
	}
	if input != nil {
		runBG, _ := input["run_in_background"].(bool)
		bg, _ := input["background"].(bool)
		if runBG || bg {
			if existing != nil {
				return s.dropLocked(existing.ID)
			}
			return nil
		}
	}
	description := title
	if description == "" && input != nil {
		if value := subagentFirstString(input, "description", "title"); value != nil {
			description = *value
		}
	}
	prompt := (*string)(nil)
	agentType := (*string)(nil)
	if input != nil {
		prompt = subagentFirstString(input, "prompt", "task", "goal")
		agentType = subagentFirstString(input, "subagent_type", "agent", "role")
	}
	if existing == nil {
		if turnID == "" {
			return nil
		}
		return s.startLocked(turnID, teamapi.ConversationSubagent{
			ID: callID, Title: description, AgentType: agentType, Prompt: prompt,
			Status: teamapi.SubagentStatusRunning, StartedAt: now,
		})
	}
	changed := false
	if existing.Status == teamapi.SubagentStatusRunning {
		if description != "" && existing.Title != description {
			existing.Title = description
			changed = true
		}
		if prompt != nil && (existing.Prompt == nil || *existing.Prompt != *prompt) {
			existing.Prompt = prompt
			changed = true
		}
		if agentType != nil && (existing.AgentType == nil || *existing.AgentType != *agentType) {
			existing.AgentType = agentType
			changed = true
		}
	}
	// opencode background completion: rawOutput.metadata.sessionID
	// names the child session; alias it to this tool call and mark
	// background while still running (Bun markOpenCodeBackground,
	// folded in before the terminal transition below).
	if status == "completed" {
		if metadata := subagentRecordField(subagentRecordField(update, "rawOutput"), "metadata"); metadata != nil {
			metaStatus := subagentStr(metadata, "status")
			sessionID := subagentStr(metadata, "sessionID")
			if metaStatus == "running" && sessionID != "" {
				s.aliases[sessionID] = existing.ID
				if existing.Status == teamapi.SubagentStatusRunning && !existing.Background {
					existing.Background = true
					changed = true
				}
			}
		}
	}
	if status == "completed" {
		pushReportLocked(existing, subagentResultText(update["rawOutput"], update["content"]))
		changed = endSubagentLocked(existing, teamapi.SubagentStatusCompleted, now, "") || changed
	} else if status == "failed" {
		changed = endSubagentLocked(existing, teamapi.SubagentStatusFailed, now, subagentResultText(update["rawOutput"], update["content"])) || changed
	}
	if !changed {
		return nil
	}
	return s.changeLocked(s.turnOfID(existing.ID))
}

// --- opencode child updates (foldOpenCodeChildUpdate) -------------------

func acpStepKind(kind string) teamapi.ConversationSubagentStepKind {
	switch kind {
	case "read":
		return teamapi.SubagentStepRead
	case "search":
		return teamapi.SubagentStepSearch
	case "edit", "delete", "move":
		return teamapi.SubagentStepEdit
	case "execute":
		return teamapi.SubagentStepCommand
	case "fetch":
		return teamapi.SubagentStepWeb
	case "think":
		return teamapi.SubagentStepThinking
	default:
		return teamapi.SubagentStepTool
	}
}

// foldChildLocked mirrors foldOpenCodeChildUpdate. turnID is the
// running turn the update was attributed to ("" when none is known:
// only updates to existing subagents may change state then).
func (s *subagentState) foldChildLocked(turnID string, params map[string]any, now string) *subagentChange {
	childID := subagentStr(params, "childSessionId")
	if childID == "" {
		return nil
	}
	childTitle := subagentStr(params, "title")
	depth, _ := params["depth"].(float64)
	nested := false
	if rawDepth, present := params["depth"]; present {
		if _, isNumber := rawDepth.(float64); isNumber {
			nested = depth > 1
		}
	}
	if nested {
		if parent := subagentStr(params, "parentSessionId"); parent != "" {
			if _, aliased := s.aliases[childID]; !aliased {
				top := parent
				if resolved, ok := s.aliases[parent]; ok {
					top = resolved
				}
				if _, tracked := s.turnOf[top]; tracked {
					s.aliases[childID] = top
				}
			}
		}
	}
	id := childID
	if resolved, ok := s.aliases[childID]; ok {
		id = resolved
	}
	subagent := s.forID(id)
	switch subagentStr(params, "type") {
	case "status":
		return s.foldChildStatusLocked(turnID, params, id, childTitle, subagent, nested, now)
	case "update":
		// Handled below.
	default:
		return nil
	}
	if subagent == nil || subagent.Status != teamapi.SubagentStatusRunning {
		return nil
	}
	update := subagentRecordField(params, "update")
	if update == nil {
		return nil
	}
	kind := subagentStr(update, "sessionUpdate")
	if kind == acp.ToolCallSessionUpdate || kind == acp.ToolCallUpdateSessionUpdate {
		return s.foldChildToolStepLocked(params, update, id, childTitle, subagent)
	}
	var stepKind teamapi.ConversationSubagentStepKind
	switch kind {
	case "agent_message_chunk":
		stepKind = teamapi.SubagentStepText
	case "agent_thought_chunk":
		stepKind = teamapi.SubagentStepThinking
	default:
		return nil
	}
	chunk := subagentStr(subagentRecordField(update, "content"), "text")
	if chunk == "" {
		return nil
	}
	streams := s.streams[id]
	if streams == nil {
		streams = make(map[string]string)
		s.streams[id] = streams
	}
	prefix := id + ":" + string(stepKind) + ":"
	stepID := ""
	if messageID := subagentStr(update, "messageId"); messageID != "" {
		stepID = prefix + messageID
	} else {
		for key := range streams {
			if strings.HasPrefix(key, prefix) {
				stepID = key
				break
			}
		}
		if stepID == "" {
			stepID = prefix + now
		}
	}
	previous := streams[stepID]
	if len(previous) >= subagentStreamLimit {
		return nil
	}
	streams[stepID] = previous + chunk
	started := true
	for _, step := range subagent.Steps {
		if step.ID == stepID {
			started = false
			break
		}
	}
	if !pushStepLocked(subagent, teamapi.ConversationSubagentStep{ID: stepID, Kind: stepKind, Text: previous + chunk}) {
		return nil
	}
	if !started {
		return nil
	}
	return s.changeLocked(s.turnOfID(id))
}

func (s *subagentState) foldChildStatusLocked(turnID string, params map[string]any, id, childTitle string, subagent *teamapi.ConversationSubagent, nested bool, now string) *subagentChange {
	status := subagentStr(params, "status")
	if status == "created" || status == "running" {
		if nested {
			return nil
		}
		if subagent != nil {
			if subagent.Status == teamapi.SubagentStatusRunning {
				return nil
			}
			subagent.Status = teamapi.SubagentStatusRunning
			subagent.EndedAt = nil
			subagent.Error = nil
			return s.changeLocked(s.turnOfID(id))
		}
		if turnID == "" {
			return nil
		}
		launch, hasLaunch := s.takeLaunchLocked(childTitle)
		started := teamapi.ConversationSubagent{
			ID: id, Title: childTitle, Status: teamapi.SubagentStatusRunning, StartedAt: now,
		}
		if hasLaunch {
			started.AgentType = launch.agentType
			started.Prompt = launch.prompt
			if launch.background {
				started.Background = true
			}
			// Reconcile with a same-launch tool-call subagent:
			// alias the child id onto it instead of starting a
			// second entry (see the file-doc divergence note).
			if existing := s.forID(launch.callID); existing != nil {
				s.aliases[id] = existing.ID
				return nil
			}
		}
		return s.startLocked(turnID, started)
	}
	if subagent == nil {
		return nil
	}
	delete(s.streams, id)
	var errText string
	if errRecord := subagentRecordField(params, "error"); errRecord != nil {
		errText = subagentStr(errRecord, "message")
	}
	ended := false
	switch status {
	case "completed":
		ended = endSubagentLocked(subagent, teamapi.SubagentStatusCompleted, now, "")
	case "failed":
		ended = endSubagentLocked(subagent, teamapi.SubagentStatusFailed, now, errText)
	case "interrupted":
		ended = endSubagentLocked(subagent, teamapi.SubagentStatusStopped, now, "")
	}
	if !ended {
		return nil
	}
	return s.changeLocked(s.turnOfID(id))
}

func (s *subagentState) foldChildToolStepLocked(params, update map[string]any, id, childTitle string, subagent *teamapi.ConversationSubagent) *subagentChange {
	toolCallID := subagentStr(update, "toolCallId")
	if toolCallID == "" {
		return nil
	}
	var previous *teamapi.ConversationSubagentStep
	for i := range subagent.Steps {
		if subagent.Steps[i].ID == toolCallID {
			previous = &subagent.Steps[i]
			break
		}
	}
	input := subagentRecordField(update, "rawInput")
	title := subagentStr(update, "title")
	target := ""
	if input != nil {
		if value := subagentFirstString(input, "command", "cmd", "filePath", "path", "pattern", "query", "url"); value != nil {
			target = *value
		}
	}
	if target == "" {
		if childTitle != "" && strings.HasPrefix(title, childTitle+": ") {
			target = strings.TrimSpace(title[len(childTitle)+2:])
		} else {
			target = title
		}
	}
	kind := acpStepKind(subagentStr(update, "kind"))
	rawKind, hasKind := update["kind"]
	if !hasKind || rawKind == nil {
		if previous != nil {
			kind = previous.Kind
		}
	}
	text := target
	if text == "" && previous != nil {
		text = previous.Text
	}
	if previous != nil && previous.Kind == kind && previous.Text == strings.TrimSpace(text) {
		return nil
	}
	if stream := s.streams[id]; stream != nil {
		for key := range stream {
			delete(stream, key)
		}
	}
	if !pushStepLocked(subagent, teamapi.ConversationSubagentStep{ID: toolCallID, Kind: kind, Text: text}) {
		return nil
	}
	return s.changeLocked(s.turnOfID(id))
}

// --- Claude (foldClaudeSubagentCall is the ACP tool fold above with
// Agent/Task names; message/result/task folds below) -------------------

// foldClaudeTaskLocked mirrors foldClaudeTaskMessage.
func (s *subagentState) foldClaudeTaskLocked(message map[string]any, now string) *subagentChange {
	if subagentStr(message, "type") != "system" {
		return nil
	}
	subtype := subagentStr(message, "subtype")
	taskID := subagentStr(message, "task_id")
	toolUseID := subagentStr(message, "tool_use_id")
	if subtype == "task_started" && taskID != "" && toolUseID != "" {
		if _, tracked := s.turnOf[toolUseID]; tracked {
			s.aliases[taskID] = toolUseID
		}
	}
	if toolUseID == "" && taskID != "" {
		toolUseID = s.aliases[taskID]
	}
	subagent := s.forID(toolUseID)
	if subagent == nil {
		return nil
	}
	if subtype == "task_started" || subtype == "task_updated" {
		backgrounded, _ := message["is_backgrounded"].(bool)
		if !backgrounded {
			if patch := subagentRecordField(message, "patch"); patch != nil {
				backgrounded, _ = patch["is_backgrounded"].(bool)
			}
		}
		if !backgrounded || subagent.Background {
			return nil
		}
		subagent.Background = true
		return s.changeLocked(s.turnOfID(subagent.ID))
	}
	if subtype != "task_notification" {
		return nil
	}
	summary := subagentStr(message, "summary")
	turnID := s.turnOfID(subagent.ID)
	if subagentStr(message, "status") == "completed" {
		pushReportLocked(subagent, summary)
		endSubagentLocked(subagent, teamapi.SubagentStatusCompleted, now, "")
	} else if subagentStr(message, "status") == "failed" {
		endSubagentLocked(subagent, teamapi.SubagentStatusFailed, now, summary)
	} else {
		endSubagentLocked(subagent, teamapi.SubagentStatusStopped, now, summary)
	}
	return s.changeLocked(turnID)
}

// foldClaudeMessageLocked mirrors foldClaudeSubagentMessage: raw is
// {parentToolUseId, messageId, message:{content:[blocks]}}.
func (s *subagentState) foldClaudeMessageLocked(raw map[string]any) *subagentChange {
	subagent := s.forID(subagentStr(raw, "parentToolUseId"))
	if subagent == nil {
		return nil
	}
	message := subagentRecordField(raw, "message")
	if message == nil {
		return nil
	}
	content, isList := message["content"].([]any)
	if !isList {
		return nil
	}
	messageID := subagentStr(raw, "messageId")
	changed := false
	for index, blockValue := range content {
		block, isRecord := blockValue.(map[string]any)
		if !isRecord {
			continue
		}
		id := messageID + ":" + strconv.Itoa(index)
		var step *teamapi.ConversationSubagentStep
		switch subagentStr(block, "type") {
		case "thinking":
			if text := subagentStr(block, "thinking"); text != "" {
				step = &teamapi.ConversationSubagentStep{ID: id, Kind: teamapi.SubagentStepThinking, Text: text}
			}
		case "text":
			if text := subagentStr(block, "text"); text != "" {
				step = &teamapi.ConversationSubagentStep{ID: id, Kind: teamapi.SubagentStepText, Text: text}
			}
		case "tool_use":
			if name := subagentStr(block, "name"); name != "" {
				stepID := id
				if blockID := subagentStr(block, "id"); blockID != "" {
					stepID = blockID
				}
				kind, text := claudeToolStep(name, block["input"])
				step = &teamapi.ConversationSubagentStep{ID: stepID, Kind: kind, Text: text}
			}
		}
		if step != nil && pushStepLocked(subagent, *step) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.changeLocked(s.turnOfID(subagent.ID))
}

// claudeToolStep mirrors subagentToolStep.
func claudeToolStep(name string, input any) (teamapi.ConversationSubagentStepKind, string) {
	fields := subagentRecordValue(input)
	field := func(key string) string {
		if fields == nil {
			return ""
		}
		return subagentStr(fields, key)
	}
	switch name {
	case "Read", "NotebookRead":
		return teamapi.SubagentStepRead, firstNonEmpty(field("file_path"), field("notebook_path"))
	case "Grep", "Glob":
		return teamapi.SubagentStepSearch, field("pattern")
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		return teamapi.SubagentStepEdit, firstNonEmpty(field("file_path"), field("notebook_path"))
	case "Bash":
		return teamapi.SubagentStepCommand, field("command")
	case "WebSearch":
		return teamapi.SubagentStepWeb, field("query")
	case "WebFetch":
		return teamapi.SubagentStepWeb, field("url")
	default:
		return teamapi.SubagentStepTool, name
	}
}

// --- Codex (foldCodexSubagentItem/Activity/ChildItem) -------------------

func codexSubagentStatus(status string) (teamapi.ConversationSubagentStatus, bool) {
	switch status {
	case "completed":
		return teamapi.SubagentStatusCompleted, true
	case "errored", "failed":
		return teamapi.SubagentStatusFailed, true
	case "shutdown", "notFound", "interrupted":
		return teamapi.SubagentStatusStopped, true
	}
	return "", false
}

// foldCodexItemLocked mirrors foldCodexSubagentItem over the
// state's turn list.
func (s *subagentState) foldCodexItemLocked(turnID string, item map[string]any, now string) *subagentChange {
	if turnID == "" || subagentStr(item, "tool") != "spawnAgent" {
		// Non-spawn items still fold agentsStates below; a spawn
		// without a turn cannot start records.
		if subagentStr(item, "tool") == "spawnAgent" {
			return nil
		}
	}
	changed := false
	turn := s.turns[turnID]
	ensureTurn := func() *subagentTurn {
		if turn == nil {
			turn = &subagentTurn{}
			s.turns[turnID] = turn
		}
		return turn
	}
	var receivers []string
	if list, isList := item["receiverThreadIds"].([]any); isList {
		for _, value := range list {
			if text, isString := value.(string); isString && text != "" {
				receivers = append(receivers, text)
			}
		}
	}
	if subagentStr(item, "tool") == "spawnAgent" {
		prompt := subagentRawString(item, "prompt")
		for _, receiver := range receivers {
			if s.forID(receiver) != nil {
				continue
			}
			started := teamapi.ConversationSubagent{
				ID: receiver, Title: codexFirstLine(prompt), Prompt: prompt,
				Status: teamapi.SubagentStatusRunning, StartedAt: now,
			}
			if model := subagentStr(item, "model"); model != "" {
				started.AgentType = &model
			}
			ensureTurn().subagents = append(ensureTurn().subagents, started)
			s.turnOf[receiver] = turnID
			changed = true
		}
		if subagentStr(item, "status") == "failed" {
			for i := range ensureTurn().subagents {
				subagent := &ensureTurn().subagents[i]
				for _, receiver := range receivers {
					if subagent.ID == receiver {
						changed = endSubagentLocked(subagent, teamapi.SubagentStatusFailed, now, "") || changed
					}
				}
			}
		}
	}
	if states := subagentRecordField(item, "agentsStates"); states != nil && turn != nil {
		for i := range turn.subagents {
			subagent := &turn.subagents[i]
			stateRecord := subagentRecordField(states, subagent.ID)
			if stateRecord == nil {
				continue
			}
			message := subagentStr(stateRecord, "message")
			status, terminal := codexSubagentStatus(subagentStr(stateRecord, "status"))
			if !terminal {
				continue
			}
			if status == teamapi.SubagentStatusCompleted {
				pushReportLocked(subagent, message)
				changed = endSubagentLocked(subagent, status, now, "") || changed
			} else {
				changed = endSubagentLocked(subagent, status, now, message) || changed
			}
		}
	}
	if !changed {
		return nil
	}
	return s.changeLocked(turnID)
}

// foldCodexActivityLocked mirrors foldCodexSubagentActivity.
func (s *subagentState) foldCodexActivityLocked(turnID string, item map[string]any, now string) *subagentChange {
	id := subagentStr(item, "agentThreadId")
	if id == "" {
		return nil
	}
	kind := subagentStr(item, "kind")
	if kind == "started" || kind == "interacted" {
		if s.forID(id) != nil || turnID == "" {
			return nil
		}
		title := codexAgentName(subagentStr(item, "agentPath"))
		if title == "" {
			title = id
		}
		started := teamapi.ConversationSubagent{
			ID: id, Title: title, Status: teamapi.SubagentStatusRunning, StartedAt: now,
		}
		if model := subagentStr(item, "model"); model != "" {
			started.AgentType = &model
		}
		if prompt := subagentStr(item, "prompt"); prompt != "" {
			promptCopy := prompt
			started.Prompt = &promptCopy
		}
		return s.startLocked(turnID, started)
	}
	subagent := s.forID(id)
	if subagent == nil {
		return nil
	}
	var status teamapi.ConversationSubagentStatus
	switch kind {
	case "completed":
		status = teamapi.SubagentStatusCompleted
	case "interrupted":
		status = teamapi.SubagentStatusStopped
	default:
		return nil
	}
	if !endSubagentLocked(subagent, status, now, "") {
		return nil
	}
	return s.changeLocked(s.turnOfID(id))
}

// foldCodexChildItemLocked mirrors foldCodexChildItem: raw is
// {childThreadId, item:{...}}.
func (s *subagentState) foldCodexChildItemLocked(raw map[string]any) *subagentChange {
	childID := subagentStr(raw, "childThreadId")
	item := subagentRecordField(raw, "item")
	if childID == "" || item == nil {
		return nil
	}
	subagent := s.forID(childID)
	if subagent == nil || subagent.Status != teamapi.SubagentStatusRunning {
		return nil
	}
	step := codexChildStep(item)
	if step == nil {
		return nil
	}
	if !pushStepLocked(subagent, *step) {
		return nil
	}
	return s.changeLocked(s.turnOfID(childID))
}

func codexChildStep(item map[string]any) *teamapi.ConversationSubagentStep {
	id := subagentStr(item, "id")
	if id == "" {
		return nil
	}
	field := func(record map[string]any, key string) string {
		if record == nil {
			return ""
		}
		return subagentStr(record, key)
	}
	lines := func(value any) string {
		list, isList := value.([]any)
		if !isList {
			return ""
		}
		var parts []string
		for _, entry := range list {
			if text, isString := entry.(string); isString {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	step := func(kind teamapi.ConversationSubagentStepKind, text string) *teamapi.ConversationSubagentStep {
		return &teamapi.ConversationSubagentStep{ID: id, Kind: kind, Text: text}
	}
	switch subagentStr(item, "type") {
	case "commandExecution":
		return step(teamapi.SubagentStepCommand, field(item, "command"))
	case "fileChange":
		var paths []string
		if list, isList := item["changes"].([]any); isList {
			for _, entry := range list {
				if record, isRecord := entry.(map[string]any); isRecord {
					paths = append(paths, field(record, "path"))
				}
			}
		}
		return step(teamapi.SubagentStepEdit, strings.Join(paths, ", "))
	case "webSearch":
		return step(teamapi.SubagentStepWeb, firstNonEmpty(field(item, "query"), field(subagentRecordField(item, "action"), "url")))
	case "imageView":
		return step(teamapi.SubagentStepRead, field(item, "path"))
	case "mcpToolCall", "dynamicToolCall":
		return step(teamapi.SubagentStepTool, field(item, "tool"))
	case "agentMessage":
		return step(teamapi.SubagentStepText, field(item, "text"))
	case "reasoning":
		return step(teamapi.SubagentStepThinking, firstNonEmpty(lines(item["summary"]), lines(item["content"])))
	default:
		return nil
	}
}

func codexAgentName(agentPath string) string {
	parts := strings.Split(agentPath, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(parts[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func codexFirstLine(text *string) string {
	if text == nil {
		return ""
	}
	if index := strings.Index(*text, "\n"); index >= 0 {
		return (*text)[:index]
	}
	return *text
}

// --- generic decode helpers -------------------------------------------

func subagentRecord(raw json.RawMessage) map[string]any {
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil
	}
	return record
}

func subagentRecordValue(value any) map[string]any {
	record, _ := value.(map[string]any)
	return record
}

func subagentRecordField(record map[string]any, key string) map[string]any {
	if record == nil {
		return nil
	}
	return subagentRecordValue(record[key])
}

func subagentStr(record map[string]any, key string) string {
	if record == nil {
		return ""
	}
	text, _ := record[key].(string)
	return text
}

// subagentRawString returns a *string copy when the field is a
// string (even empty), nil otherwise (Bun isString checks).
func subagentRawString(record map[string]any, key string) *string {
	if record == nil {
		return nil
	}
	text, isString := record[key].(string)
	if !isString {
		return nil
	}
	value := text
	return &value
}

// subagentFirstString mirrors Bun firstString: the first key whose
// string value is non-blank after trimming (returned untrimmed), or
// nil when none qualifies.
func subagentFirstString(record map[string]any, keys ...string) *string {
	if record == nil {
		return nil
	}
	for _, key := range keys {
		if text, isString := record[key].(string); isString && strings.TrimSpace(text) != "" {
			value := text
			return &value
		}
	}
	return nil
}

func subagentContentText(content any) string {
	list, isList := content.([]any)
	if !isList {
		return ""
	}
	var parts []string
	for _, part := range list {
		record := subagentRecordValue(part)
		if record == nil {
			continue
		}
		if inner := subagentRecordField(record, "content"); inner != nil {
			if text := subagentStr(inner, "text"); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func subagentJSONRecord(text string) map[string]any {
	if !strings.HasPrefix(strings.TrimSpace(text), "{") {
		return nil
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		return nil
	}
	return record
}

func subagentResultText(rawOutput, content any) string {
	if text, isString := rawOutput.(string); isString {
		return text
	}
	if record := subagentRecordValue(rawOutput); record != nil {
		if value := subagentFirstString(record, "output", "result", "text", "error", "message"); value != nil {
			return *value
		}
	}
	return subagentContentText(content)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
