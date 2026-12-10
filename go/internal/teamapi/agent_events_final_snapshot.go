package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Runtime-snapshot producer + final attach (lane
// agent_events_final): builds the Bun runtime-snapshot event
// (buildRuntimeSnapshot, runtime-snapshot.ts:159-243 @5221b9a222)
// from this host's real sources and fans it out per peer — the
// transport the agent_events lane lacked (SnapshotSink nobody
// supplied). Entry point: AttachAgentEventsFinal, which announces
// agent-runtime-snapshots / agent-background-work-v1 /
// agent-plan-steps-v1 only with a wired emitter + live feeds, and
// agent-error-link-v1 only with an injected link source. The turns
// half (todowrite plan producer, active/failed/subagent/work
// readers, background feed) is turns/agent_events_final_producer.go.
//
// Snapshot sources and their producers on this host:
//
//   - agents: projection_agents roster (AgentEventsFinalRoster).
//   - activeTurns/failedTurns/subagentTurns/work: Driver state
//     readers in turns/agent_events_final_producer.go.
//   - backgroundWork/planSteps: the ACP tracker (real background
//     launches; todowrite plans). Wire rows carry botId keys,
//     matching the v1 codecs (agent-background-work-v1.ts /
//     agent-plan-steps-v1.ts ENTRY_KEYS) and the existing
//     AgentEventsBackgroundSource builders.
//   - pendingPrompts/pendingApprovals: the ACP pending registry
//     via WirePendingPrompt/WirePendingApproval, compacted to the
//     runtime bounds (240 UTF-16) like compactRuntimeApproval.
//   - latestMessages: newest assistant/agent row per agent main
//     thread with the Bun itemType exclusions
//     (runtime-snapshot.ts:191-201).
//   - contextStates/threadContextStates: optional seam (the usage
//     lane's compaction states); omitted when unwired.
//   - pendingBrowserTakeovers: NO producer on this host (browser
//     takeover registry is another lane) — always the empty array
//     the validator requires, never fabricated entries.
//   - usageLimits/usageLimitedModels/failedModels: omitted when no
//     seam is wired (the usage-limit gate has no snapshot producer
//     here yet); field absence is what the codec expects.
//
// Byte fitting follows the first stages of Bun fitRuntimeSnapshot
// (drop thread/context states, blank previews/avatarUrls, drop
// work, blank latest texts) against the 256 KiB cap; deeper Bun
// stages (prompt/approval shrinking) are not ported — an
// still-oversized snapshot is dropped by the emitter instead of
// sent, exactly like the Bun send path skips oversized payloads.

// Agent-events final capability literals are the existing consts
// (AgentRuntimeSnapshotsCapability, AgentExtBackgroundWorkCapability,
// AgentExtPlanStepsCapability, AgentExtErrorLinkCapability,
// AgentAnalyticsCapability, HostAnalyticsCapability).

const (
	// agentEventsFinalRuntimeTextLimit is AGENT_RUNTIME_TEXT_LIMIT.
	agentEventsFinalRuntimeTextLimit = 240
	// agentEventsFinalAttentionLimit is AGENT_RUNTIME_ATTENTION_LIMIT.
	agentEventsFinalAttentionLimit = 4
	// agentEventsFinalSnapshotBytesLimit is
	// AGENT_RUNTIME_SNAPSHOT_BYTES_LIMIT (256 KiB).
	agentEventsFinalSnapshotBytesLimit = 256 * 1024
	// agentEventsFinalHostAgentsCap is INPUT_LIMITS.hostAgents.
	agentEventsFinalHostAgentsCap = 500
	// agentEventsFinalAgentNameLimit is INPUT_LIMITS.agentName.
	agentEventsFinalAgentNameLimit = 80
)

// AgentEventsFinalRosterEntry is one snapshot agents row
// (AgentRuntimeRosterEntry, ipc-agent-runtime.ts:33-45). ThreadID
// is internal wiring for the latestMessages default and never
// renders on the wire.
type AgentEventsFinalRosterEntry struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Notifications bool     `json:"notifications"`
	Preview       string   `json:"preview"`
	UpdatedAt     *string  `json:"updatedAt"`
	AvatarSeed    string   `json:"avatarSeed"`
	AvatarHue     *float64 `json:"avatarHue"`
	AvatarURL     *string  `json:"avatarUrl"`
	ThreadID      string   `json:"-"`
}

// AgentEventsFinalLatestMessage is one latestMessages row.
type AgentEventsFinalLatestMessage struct {
	AgentID   string `json:"agentId"`
	ID        string `json:"id"`
	Text      string `json:"text"`
	CreatedAt string `json:"createdAt"`
}

// AgentEventsFinalActiveTurnRow is one activeTurns row (the
// turns-side AgentEventsFinalActiveTurns return shape).
type AgentEventsFinalActiveTurnRow struct {
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

// AgentEventsFinalFailedTurnRow is one failedTurns row.
type AgentEventsFinalFailedTurnRow struct {
	AgentID string `json:"agentId"`
	TurnID  string `json:"turnId"`
}

// AgentEventsFinalSubagentTurnRow is one subagentTurns row.
type AgentEventsFinalSubagentTurnRow struct {
	AgentID string `json:"agentId"`
	TurnID  string `json:"turnId"`
}

// AgentEventsFinalWorkItemRow is one work row
// (AgentRuntimeWorkItem).
type AgentEventsFinalWorkItemRow struct {
	ID      string  `json:"id"`
	AgentID string  `json:"agentId"`
	TurnID  *string `json:"turnId"`
	Status  string  `json:"status"`
	Text    string  `json:"text"`
	Error   *string `json:"error"`
}

// AgentEventsFinalSnapshotSources are the injectable snapshot
// producers. Every field is optional; a nil field omits its
// optional snapshot key (or yields the required empty array).
// AgentIDs passed to the funcs are the roster ids in roster order.
type AgentEventsFinalSnapshotSources struct {
	Roster         func(ctx context.Context) ([]AgentEventsFinalRosterEntry, error)
	LatestMessages func(ctx context.Context, agents []AgentEventsFinalRosterEntry) ([]AgentEventsFinalLatestMessage, error)
	ActiveTurns    func() []AgentEventsFinalActiveTurnRow
	FailedTurns    func() []AgentEventsFinalFailedTurnRow
	SubagentTurns  func(agentIDs []string) []AgentEventsFinalSubagentTurnRow
	WorkItems      func(ctx context.Context, agentIDs []string) []AgentEventsFinalWorkItemRow
	BackgroundWork func(agentIDs []string) []AgentEventsBackgroundEntry
	PlanSteps      func(agentIDs []string) []AgentEventsPlanStepEntry
	Pending        PendingInputSource
	// ContextStates/ThreadContextStates return ready wire values
	// (the usage lane's compaction states); nil/empty omits the key.
	ContextStates       func(ctx context.Context) (any, error)
	ThreadContextStates func(ctx context.Context) (any, error)
	// Takeovers returns pendingBrowserTakeovers rows (wire maps);
	// nil means the honest empty array (no producer on this host).
	Takeovers func() []map[string]any
}

// AgentEventsFinalRoster reads the projection_agents roster into
// snapshot entries (the default Roster source). Fields are taken
// from agent_json as written by the Bun/Go projections; preview
// truncates to the runtime bound, name to the agent-name bound.
// An empty avatarSeed falls back to the agent id (the display seed
// the projections themselves use when none was chosen).
func (s *SQLStore) AgentEventsFinalRoster(ctx context.Context) ([]AgentEventsFinalRosterEntry, error) {
	raws, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AgentEventsFinalRosterEntry, 0, len(raws))
	for _, raw := range raws {
		var record map[string]any
		if json.Unmarshal(raw, &record) != nil {
			continue
		}
		entry := AgentEventsFinalRosterEntry{
			ID:            agentEventsFinalString(record["id"]),
			Name:          truncateUTF16(agentEventsFinalString(record["name"]), agentEventsFinalAgentNameLimit),
			Notifications: agentEventsFinalBool(record["notifications"]),
			Preview:       truncateUTF16(agentEventsFinalString(record["preview"]), agentEventsFinalRuntimeTextLimit),
			AvatarSeed:    agentEventsFinalString(record["avatarSeed"]),
			ThreadID:      agentEventsFinalString(record["threadId"]),
		}
		if entry.ID == "" {
			continue
		}
		if entry.AvatarSeed == "" {
			entry.AvatarSeed = entry.ID
		}
		if updatedAt := agentEventsFinalStringPtr(record["updatedAt"]); updatedAt != nil {
			truncated := truncateUTF16(*updatedAt, 160)
			entry.UpdatedAt = &truncated
		}
		if hue, ok := record["avatarHue"].(float64); ok {
			entry.AvatarHue = &hue
		}
		entry.AvatarURL = agentEventsFinalStringPtr(record["avatarUrl"])
		out = append(out, entry)
		if len(out) >= agentEventsFinalHostAgentsCap {
			break
		}
	}
	return out, nil
}

func agentEventsFinalString(value any) string {
	text, _ := value.(string)
	return text
}

func agentEventsFinalStringPtr(value any) *string {
	text, ok := value.(string)
	if !ok {
		return nil
	}
	return &text
}

func agentEventsFinalBool(value any) bool {
	flag, _ := value.(bool)
	return flag
}

// agentEventsFinalLatestExclusions are the Bun latest-message
// itemType exclusions (runtime-snapshot.ts:195-201) plus the
// chat-visual prefix.
var agentEventsFinalLatestExclusions = map[string]bool{
	"commentary":           true,
	"question_prompt":      true,
	"agent_attachment":     true,
	"plan":                 true,
	"subagents":            true,
	"routine_quiet_answer": true,
}

// AgentEventsFinalLatestMessages is the default LatestMessages
// source: per agent, the newest row on its main thread authored by
// the assistant/agent with no senderAgentId and a non-excluded
// itemType (Bun findLast over the loaded snapshot).
func (s *SQLStore) AgentEventsFinalLatestMessages(ctx context.Context, agents []AgentEventsFinalRosterEntry) ([]AgentEventsFinalLatestMessage, error) {
	out := []AgentEventsFinalLatestMessage{}
	for _, agent := range agents {
		if agent.ThreadID == "" {
			continue
		}
		rows, err := s.ListMessages(ctx, agent.ThreadID, nil, 50)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Author != "assistant" && row.Author != "agent" {
				continue
			}
			var message map[string]any
			if json.Unmarshal([]byte(row.MessageJSON), &message) != nil {
				continue
			}
			if agentEventsFinalString(message["senderAgentId"]) != "" {
				continue
			}
			itemType := agentEventsFinalString(message["itemType"])
			if agentEventsFinalLatestExclusions[itemType] || strings.HasPrefix(itemType, "visual-reply:") {
				continue
			}
			out = append(out, AgentEventsFinalLatestMessage{
				AgentID:   agent.ID,
				ID:        row.MessageID,
				Text:      truncateUTF16(agentEventsFinalString(message["text"]), agentEventsFinalRuntimeTextLimit),
				CreatedAt: row.CreatedAt,
			})
			break
		}
	}
	return out, nil
}

// AgentEventsFinalSourcesFromStore builds the store-backed default
// sources (roster + latestMessages) over the optional injected
// turns-side funcs the coordinator supplies.
func AgentEventsFinalSourcesFromStore(store *SQLStore) AgentEventsFinalSnapshotSources {
	sources := AgentEventsFinalSnapshotSources{}
	if store != nil {
		sources.Roster = store.AgentEventsFinalRoster
		sources.LatestMessages = store.AgentEventsFinalLatestMessages
	}
	return sources
}

// AgentEventsFinalBuildSnapshot assembles one runtime-snapshot
// event ({type:"runtime-snapshot", snapshot:{...}}) from the
// sources, with the required keys always present and the Bun
// byte-fit first stages applied. Optional source failures abort
// the build with an error (the emitter drops the snapshot rather
// than sending a partial lie); the roster failure likewise.
func AgentEventsFinalBuildSnapshot(ctx context.Context, sources AgentEventsFinalSnapshotSources) (map[string]any, error) {
	var agents []AgentEventsFinalRosterEntry
	if sources.Roster != nil {
		read, err := sources.Roster(ctx)
		if err != nil {
			return nil, fmt.Errorf("agent events final: roster: %w", err)
		}
		agents = read
	}
	if agents == nil {
		agents = []AgentEventsFinalRosterEntry{}
	}
	if len(agents) > agentEventsFinalHostAgentsCap {
		agents = agents[:agentEventsFinalHostAgentsCap]
	}
	agentIDs := make([]string, 0, len(agents))
	for _, agent := range agents {
		agentIDs = append(agentIDs, agent.ID)
	}

	activeTurns := []AgentEventsFinalActiveTurnRow{}
	if sources.ActiveTurns != nil {
		if read := sources.ActiveTurns(); read != nil {
			activeTurns = read
		}
	}
	failedTurns := []AgentEventsFinalFailedTurnRow{}
	if sources.FailedTurns != nil {
		if read := sources.FailedTurns(); read != nil {
			failedTurns = read
		}
	}
	work := []AgentEventsFinalWorkItemRow{}
	if sources.WorkItems != nil {
		if read := sources.WorkItems(ctx, agentIDs); read != nil {
			work = read
		}
	}
	for i := range work {
		work[i].Text = truncateUTF16(work[i].Text, agentEventsFinalRuntimeTextLimit)
		if work[i].Error != nil {
			truncated := truncateUTF16(*work[i].Error, agentEventsFinalRuntimeTextLimit)
			work[i].Error = &truncated
		}
	}
	latest := []AgentEventsFinalLatestMessage{}
	if sources.LatestMessages != nil {
		read, err := sources.LatestMessages(ctx, agents)
		if err != nil {
			return nil, fmt.Errorf("agent events final: latestMessages: %w", err)
		}
		if read != nil {
			latest = read
		}
	}

	pendingPrompts, pendingApprovals, attentionComplete := agentEventsFinalAttention(sources)

	snapshot := map[string]any{
		"agents":                  agents,
		"activeTurns":             activeTurns,
		"work":                    work,
		"latestMessages":          latest,
		"attentionComplete":       attentionComplete,
		"pendingPrompts":          pendingPrompts,
		"pendingApprovals":        pendingApprovals,
		"pendingBrowserTakeovers": agentEventsFinalTakeovers(sources),
		"failedTurns":             failedTurns,
	}
	if sources.SubagentTurns != nil {
		rows := sources.SubagentTurns(agentIDs)
		if rows == nil {
			rows = []AgentEventsFinalSubagentTurnRow{}
		}
		snapshot["subagentTurns"] = rows
	}
	if sources.BackgroundWork != nil {
		entries := sources.BackgroundWork(agentIDs)
		rows := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			var taskID any
			if entry.TaskID != nil {
				taskID = *entry.TaskID
			}
			rows = append(rows, map[string]any{
				"botId": entry.BotID, "taskId": taskID, "since": entry.Since,
			})
		}
		snapshot["backgroundWork"] = rows
	}
	if sources.PlanSteps != nil {
		entries := sources.PlanSteps(agentIDs)
		rows := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			rows = append(rows, map[string]any{
				"botId": entry.BotID, "turnId": entry.TurnID,
				"current": entry.Current, "total": entry.Total,
			})
		}
		snapshot["planSteps"] = rows
	}
	if sources.ContextStates != nil {
		values, err := sources.ContextStates(ctx)
		if err != nil {
			return nil, fmt.Errorf("agent events final: contextStates: %w", err)
		}
		if values != nil {
			snapshot["contextStates"] = values
		}
	}
	if sources.ThreadContextStates != nil {
		values, err := sources.ThreadContextStates(ctx)
		if err != nil {
			return nil, fmt.Errorf("agent events final: threadContextStates: %w", err)
		}
		if values != nil {
			snapshot["threadContextStates"] = values
		}
	}

	event := map[string]any{"type": "runtime-snapshot", "snapshot": snapshot}
	if err := agentEventsFinalFitSnapshot(event); err != nil {
		return nil, err
	}
	return event, nil
}

func agentEventsFinalTakeovers(sources AgentEventsFinalSnapshotSources) []map[string]any {
	if sources.Takeovers == nil {
		return []map[string]any{}
	}
	if rows := sources.Takeovers(); rows != nil {
		return rows
	}
	return []map[string]any{}
}

// agentEventsFinalAttention mirrors AttentionRegistry
// .runtimeAttention: prompts first, then approvals, then
// takeovers, all sharing one budget of
// AGENT_RUNTIME_ATTENTION_LIMIT; complete iff the total fits.
func agentEventsFinalAttention(sources AgentEventsFinalSnapshotSources) (prompts []map[string]any, approvals []map[string]any, complete bool) {
	prompts = []map[string]any{}
	approvals = []map[string]any{}
	if sources.Pending == nil {
		return prompts, approvals, true
	}
	rawHolds := sources.Pending.PendingRequests()
	for _, hold := range rawHolds {
		if hold == nil {
			continue
		}
		if hold.IsQuestion() {
			prompts = append(prompts, WirePendingPrompt(hold))
		} else {
			approvals = append(approvals, agentEventsFinalCompactApproval(WirePendingApproval(hold)))
		}
	}
	takeovers := 0
	if sources.Takeovers != nil {
		takeovers = len(sources.Takeovers())
	}
	complete = len(prompts)+len(approvals)+takeovers <= agentEventsFinalAttentionLimit
	remaining := agentEventsFinalAttentionLimit
	if len(prompts) > remaining {
		prompts = prompts[:remaining]
	}
	remaining -= len(prompts)
	if len(approvals) > remaining {
		approvals = approvals[:remaining]
	}
	return prompts, approvals, complete
}

// agentEventsFinalCompactApproval applies compactRuntimeApproval's
// bounds to a WirePendingApproval map (240 UTF-16 on the text
// fields) and stamps the truncated flag.
func agentEventsFinalCompactApproval(wire map[string]any) map[string]any {
	out := make(map[string]any, len(wire)+1)
	truncated := false
	for key, value := range wire {
		if text, ok := value.(string); ok {
			if utf16Len(text) > agentEventsFinalRuntimeTextLimit {
				truncated = true
				text = truncateUTF16(text, agentEventsFinalRuntimeTextLimit)
			}
			out[key] = text
			continue
		}
		out[key] = value
	}
	out["truncated"] = truncated
	return out
}

func agentEventsFinalSnapshotBytes(event map[string]any) (int, error) {
	raw, err := json.Marshal(event)
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}

// agentEventsFinalFitSnapshot applies the first Bun fit stages
// until the event fits the byte cap; error when even the trimmed
// form is oversized (the emitter then drops it — the Bun send
// path skips oversized snapshots the same way).
func agentEventsFinalFitSnapshot(event map[string]any) error {
	snapshot, _ := event["snapshot"].(map[string]any)
	if snapshot == nil {
		return fmt.Errorf("agent events final: snapshot missing")
	}
	stages := []func(){
		func() { delete(snapshot, "threadContextStates") },
		func() { delete(snapshot, "contextStates") },
		func() {
			if agents, ok := snapshot["agents"].([]AgentEventsFinalRosterEntry); ok {
				trimmed := make([]AgentEventsFinalRosterEntry, len(agents))
				for i, agent := range agents {
					agent.Preview = ""
					agent.AvatarURL = nil
					trimmed[i] = agent
				}
				snapshot["agents"] = trimmed
			}
		},
		func() { snapshot["work"] = []AgentEventsFinalWorkItemRow{} },
		func() {
			if latest, ok := snapshot["latestMessages"].([]AgentEventsFinalLatestMessage); ok {
				trimmed := make([]AgentEventsFinalLatestMessage, len(latest))
				for i, message := range latest {
					message.Text = ""
					trimmed[i] = message
				}
				snapshot["latestMessages"] = trimmed
			}
		},
	}
	for _, stage := range stages {
		size, err := agentEventsFinalSnapshotBytes(event)
		if err != nil {
			return err
		}
		if size <= agentEventsFinalSnapshotBytesLimit {
			return nil
		}
		stage()
	}
	size, err := agentEventsFinalSnapshotBytes(event)
	if err != nil {
		return err
	}
	if size > agentEventsFinalSnapshotBytesLimit {
		return fmt.Errorf("agent events final: snapshot oversized (%d bytes)", size)
	}
	return nil
}

// AgentEventsFinalProjectSnapshotForPeer is the per-peer fan-out
// projection for runtime-snapshot events: peers without the
// agent-runtime-snapshots claim get nil (dropped, the Bun event
// gate team-api-server.ts:4243); claimants get the snapshot with
// backgroundWork/planSteps removed unless they also claimed the
// side capabilities, and context states removed unless they
// claimed context-usage-v1 (the v8 adapter options).
func AgentEventsFinalProjectSnapshotForPeer(payload map[string]any, peer PeerContext) map[string]any {
	if payload["type"] != "runtime-snapshot" {
		return payload
	}
	if !agentEventsPeerHas(peer, AgentRuntimeSnapshotsCapability) {
		return nil
	}
	// Normalize to the wire shape regardless of how the caller built the
	// payload. EmitMapForPeers (broadcast) already JSON round-trips before
	// calling us, but the runtime-snapshot-request unicast path
	// (HandleRequest -> EmitMapToPeer) hands over the typed snapshot
	// ([]AgentEventsFinalLatestMessage, ...). The per-row botId injection
	// below only understands []any/map[string]any, so without this
	// normalization the connect snapshot ships agentId-only rows, fails the
	// client's v1 runtime validator (isV1RuntimeMessage requires botId) as a
	// malformed event, and drops the peer right after auth.
	if raw, err := json.Marshal(payload); err == nil {
		var normalized map[string]any
		if json.Unmarshal(raw, &normalized) == nil {
			payload = normalized
		}
	}
	snapshot, _ := payload["snapshot"].(map[string]any)
	if snapshot == nil {
		return payload
	}
	trimmed := make(map[string]any, len(snapshot))
	for key, value := range snapshot {
		trimmed[key] = value
	}
	// Wire conversion (Bun encodeTeamProtocolV8BaseCurrentEvent):
	// the v8 codec requires `bots` and per-row `botId`; the snapshot
	// builders emit current keys (agents/agentId). Dual-key both so
	// current-shape consumers keep working while the wire validator
	// passes. Without this every runtime-snapshot (emitted on each
	// turn-completed) is malformed and drops the peer.
	if agents, ok := trimmed["agents"]; ok {
		trimmed["bots"] = agents
	}
	for key, value := range trimmed {
		rows, ok := value.([]any)
		if !ok {
			continue
		}
		for _, row := range rows {
			record, ok := row.(map[string]any)
			if !ok {
				continue
			}
			if agentID, ok := record["agentId"]; ok {
				if _, present := record["botId"]; !present {
					record["botId"] = agentID
				}
			}
		}
		_ = key
	}
	if !agentEventsPeerHas(peer, AgentExtBackgroundWorkCapability) {
		delete(trimmed, "backgroundWork")
	}
	if !agentEventsPeerHas(peer, AgentExtPlanStepsCapability) {
		delete(trimmed, "planSteps")
	}
	if !agentEventsPeerHas(peer, ContextUsageCapability) {
		delete(trimmed, "contextStates")
		delete(trimmed, "threadContextStates")
	}
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		out[key] = value
	}
	out["snapshot"] = trimmed
	return out
}

// AgentEventsFinalSnapshotEmitter emits built snapshots through
// the remote fan-out (AgentEventsPeerEmitter, satisfied by
// *remote.Glue) with the per-peer projection above. Unicast, when
// set, sends one built event to one peer (the coordinator wires
// it to a new Glue method; HandleRequest falls back to broadcast
// — still claim-gated by the projector — when it is nil).
type AgentEventsFinalSnapshotEmitter struct {
	Sources AgentEventsFinalSnapshotSources
	Emitter AgentEventsPeerEmitter
	Unicast func(peerID string, payload map[string]any) bool
	Logf    func(format string, args ...any)
}

func (e *AgentEventsFinalSnapshotEmitter) logf(format string, args ...any) {
	if e != nil && e.Logf != nil {
		e.Logf(format, args...)
	}
}

// Emit builds one snapshot and broadcasts it to claiming peers.
// False when no emitter is wired or the build fails (logged
// without payload content).
func (e *AgentEventsFinalSnapshotEmitter) Emit(ctx context.Context) bool {
	if e == nil || e.Emitter == nil {
		return false
	}
	event, err := AgentEventsFinalBuildSnapshot(ctx, e.Sources)
	if err != nil {
		e.logf("teamapi: agent events final snapshot build failed: %v", err)
		return false
	}
	e.Emitter.EmitMapForPeers(event, AgentEventsFinalProjectSnapshotForPeer)
	return true
}

// HandleRequest serves one runtime-snapshot-request control frame
// (team-api-server.ts:2836): only a peer that claimed
// agent-runtime-snapshots gets a snapshot; unicast when wired,
// broadcast otherwise. False = nothing sent (no claim, no
// emitter, or build failure).
func (e *AgentEventsFinalSnapshotEmitter) HandleRequest(ctx context.Context, peerID string, peer PeerContext) bool {
	if e == nil || (e.Emitter == nil && e.Unicast == nil) {
		return false
	}
	if !agentEventsPeerHas(peer, AgentRuntimeSnapshotsCapability) {
		return false
	}
	event, err := AgentEventsFinalBuildSnapshot(ctx, e.Sources)
	if err != nil {
		e.logf("teamapi: agent events final snapshot build failed: %v", err)
		return false
	}
	if e.Unicast != nil && peerID != "" {
		projected := AgentEventsFinalProjectSnapshotForPeer(event, peer)
		if projected == nil {
			return false
		}
		return e.Unicast(peerID, projected)
	}
	if e.Emitter == nil {
		return false
	}
	e.Emitter.EmitMapForPeers(event, AgentEventsFinalProjectSnapshotForPeer)
	return true
}

// --- error link (agent-error-link-v1) -----------------------------------

// AgentEventsFinalAccountLink mirrors accountLink
// (turn-lifecycle.ts:294-297): a parseable https URL whose
// hostname is accounts.google.com. This is the ONLY link source
// shape the Bun wire accepts; the extractor port is pure — which
// host facts feed it (a provider error notification's link param,
// or a flavor harness extracting from error text) is the caller's
// injected ErrorLinkSource. This host's opencode flavor defines
// no harness (only antigravity does, acp-flavor-antigravity.ts
// :477), so nothing here manufactures a link.
func AgentEventsFinalAccountLink(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" {
		return "", false
	}
	if !strings.EqualFold(parsed.Hostname(), "accounts.google.com") {
		return "", false
	}
	return raw, true
}

// AgentEventsFinalApplyErrorLink stamps the sourced link onto a
// projected error event: source(detail) yields the raw candidate;
// the accounts.google.com gate above decides; a rejected/absent
// link passes the event through unchanged (the AgentExt
// transformer drops invalid links silently).
func AgentEventsFinalApplyErrorLink(projected any, detail string, source func(detail string) (string, bool)) (any, error) {
	if source == nil {
		return projected, nil
	}
	raw, ok := source(detail)
	if !ok {
		return projected, nil
	}
	link, valid := AgentEventsFinalAccountLink(raw)
	if !valid {
		return projected, nil
	}
	return AgentEventsApplyErrorLink(projected, link, true)
}

// --- attach --------------------------------------------------------------

// AgentEventsFinalDeps is everything AttachAgentEventsFinal needs.
// Emitter is the remote fan-out; BackgroundFeed/PlanFeed are the
// turns feed-live reports; ErrorLinkSource is the injected link
// extractor (nil on this host today — see AgentEventsFinalAccountLink).
type AgentEventsFinalDeps struct {
	Store           Store
	Sources         AgentEventsFinalSnapshotSources
	Emitter         AgentEventsPeerEmitter
	Unicast         func(peerID string, payload map[string]any) bool
	BackgroundFeed  func() bool
	PlanFeed        func() bool
	ErrorLinkSource func(detail string) (string, bool)
	Logf            func(format string, args ...any)
}

// AgentEventsFinalAttachment is the attach result: the emitter the
// coordinator wires into the snapshot hook /
// runtime-snapshot-request handler, plus the announced names.
type AgentEventsFinalAttachment struct {
	Announced []string
	Emitter   *AgentEventsFinalSnapshotEmitter
}

// AttachAgentEventsFinal ensures the six manifest entries and
// announces each capability whose producer claim is complete:
//
//   - agent-runtime-snapshots: emitter wired AND roster source
//     present (Sources.Roster or a Store-backed default).
//   - agent-background-work-v1: runtime-snapshots claim AND
//     BackgroundFeed live AND a BackgroundWork source.
//   - agent-plan-steps-v1: runtime-snapshots claim AND PlanFeed
//     live AND a PlanSteps source.
//   - agent-error-link-v1: ErrorLinkSource injected (real
//     extractor over provider error facts; nothing on this host
//     injects one today).
//   - agent-analytics / host-analytics: the analytics_ext gate
//     (store seam + v15 schema + served route), re-decided
//     idempotently exactly like WithAgentEventCapabilities.
//
// It returns the emitter even when nothing announced (nil only
// when no emitter could be built: no fan-out and no unicast), so
// the coordinator can wire the request handler ahead of the
// announce. Idempotent: a second call re-decides the same set.
func (r *Router) AttachAgentEventsFinal(deps AgentEventsFinalDeps) AgentEventsFinalAttachment {
	// Analytics schema gate (computed before the lock).
	analyticsReady := false
	if seam, ok := deps.Store.(AnalyticsExtStore); ok && seam != nil {
		if present, err := seam.AnalyticsExtSchemaPresent(context.Background()); err == nil && present {
			analyticsReady = true
		}
	}

	sources := deps.Sources
	if sources.Roster == nil {
		if sqlStore, ok := deps.Store.(*SQLStore); ok && sqlStore != nil {
			sources.Roster = sqlStore.AgentEventsFinalRoster
		}
	}
	if sources.LatestMessages == nil {
		if sqlStore, ok := deps.Store.(*SQLStore); ok && sqlStore != nil {
			sources.LatestMessages = sqlStore.AgentEventsFinalLatestMessages
		}
	}

	var emitter *AgentEventsFinalSnapshotEmitter
	if deps.Emitter != nil || deps.Unicast != nil {
		emitter = &AgentEventsFinalSnapshotEmitter{
			Sources: sources,
			Emitter: deps.Emitter,
			Unicast: deps.Unicast,
			Logf:    deps.Logf,
		}
	}

	backgroundLive := deps.BackgroundFeed != nil && deps.BackgroundFeed()
	planLive := deps.PlanFeed != nil && deps.PlanFeed()
	producerReady := emitter != nil && (deps.Sources.Roster != nil || sources.Roster != nil)

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	routeServed := func(method, pattern string) bool {
		route, _, _ := r.lookupLocked(method, pattern)
		return route.Pattern != "" && route.Handler != nil
	}

	r.ensureCapabilityDefLocked(AgentRuntimeSnapshotsCapability, nil)
	if producerReady {
		announce(AgentRuntimeSnapshotsCapability)
	}

	r.ensureCapabilityDefLocked(AgentExtBackgroundWorkCapability, nil)
	if producerReady && backgroundLive && deps.Sources.BackgroundWork != nil {
		announce(AgentExtBackgroundWorkCapability)
	}
	r.ensureCapabilityDefLocked(AgentExtPlanStepsCapability, nil)
	if producerReady && planLive && deps.Sources.PlanSteps != nil {
		announce(AgentExtPlanStepsCapability)
	}

	r.ensureCapabilityDefLocked(AgentExtErrorLinkCapability, nil)
	if deps.ErrorLinkSource != nil {
		announce(AgentExtErrorLinkCapability)
	}

	r.ensureCapabilityDefLocked(AgentAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtAgentRoute}})
	if analyticsReady && routeServed("GET", AnalyticsExtAgentRoute) {
		announce(AgentAnalyticsCapability)
	}
	r.ensureCapabilityDefLocked(HostAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtHostRoute}})
	if analyticsReady && routeServed("GET", AnalyticsExtHostRoute) {
		announce(HostAnalyticsCapability)
	}

	return AgentEventsFinalAttachment{Announced: announced, Emitter: emitter}
}
