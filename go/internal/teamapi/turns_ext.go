// Turns surface extensions (lane turns2, pin 5221b9a222):
// routine-thread-turn-v1, routine-quiet-answers-v1,
// model-switch-error-v1, library-folders-events-v1 and the
// server-recap-v1 producer reader. The pure event/projection types
// for these codecs already live in rout_ext.go (lane routines2);
// this file adds the producers that rout_ext deliberately left
// unannounced, plus the recap reader behind its seam.
//
// Announcement policy (route/producer + test, or no announcement):
//
//   - routine-thread-turn-v1: announced by WithTurnsExtEvents. The
//     producer is the turns driver: a non-quiet routine completion
//     on a task thread (Driver.observeTurnsExtRoutineThreadTurn in
//     internal/turns) forwards to the daemon emitter, which
//     broadcasts the pin event per peer (capability-gated). Types
//     and the strict task lookup are here.
//   - model-switch-error-v1: announced by WithTurnsExtEvents. The
//     producer is the driver's SetModel failure site (today it only
//     logs): the failure forwards to the daemon emitter. Wire
//     builder + gate below.
//   - routine-quiet-answers-v1: announced by WithTurnsExtEvents.
//     The producer stamp is the driver's assistant persist
//     (turnsExtAssistantItemType: quiet+routine →
//     routine_quiet_answer); the wire exposure is the
//     ConversationMessage itemType field for stamped rows
//     (coordinator lines in store.go/conversation.go). Known
//     divergence: Bun also excludes quiet answers from snapshots
//     for peers without the capability (markerExclusionsForCapabilities);
//     the Go projection has no peer context on that path yet, so a
//     stamped answer reaches every peer as a normal message with
//     the marker itemType — visible, never hidden, never broken.
//   - library-folders-events-v1: announced by WithTurnsExtEvents.
//     The producer is the extras library store mutation (revision
//     change); the store hook lives in internal/extras/turns_ext.go
//     and the daemon emitter here in the wiring batch. Bun headless
//     wires the same chain (server-headless main.ts:
//     libraryFolders.onChanged → notifyLibraryFoldersChanged).
//   - server-recap-v1: announced by the existing WithRoutExt when
//     deps.Recap is wired (daemon passes the SQLStore). ServerRecap
//     below is the reader over the real tables (Bun
//     database/server-recap.ts readServerRecaps, adapted — see its
//     doc comment for the two documented adaptations).
//
// Deferred, with evidence (types/projections already in rout_ext.go):
//
//   - setting-link-markers-v1: the only producer is the agent's
//     show_setting tool (Bun openbot-tool-router.ts posts a
//     setting-link:<id> system message). The Go driver persists
//     only final_answer/quiet-answer assistant messages and folds
//     tool calls into subagents; no Go path writes a setting-link
//     row. Defer until a tool-result producer exists.
//   - memory-changes-v1: the producer is the Bun turn pipeline
//     stamping staged memory outcomes onto a system message
//     (memory-changes-message.ts from turn-lifecycle/memory-review).
//     The Go memory review job writes no such message and the
//     driver never stamps memoryChanges; ConversationMessage has no
//     such field. Defer until a per-turn memory-outcome producer.
//   - video-generation-v1: the producer is credit-media generation
//     (image-gen-runtime stamps videoGeneration on the message).
//     This host has no media generation and no pending media
//     (media-approval-choice-v1 below). Defer.
//   - media-approval-choice-v1: rout_ext.go's seam exists, but no Go
//     producer holds a pending media offer (ACP holds are generic
//     approvals). Defer; the seam stays unwired and honest-400.
//   - feedback-withdraw-v1 / phone-feedback-v1: confirmed absent in
//     both hosts' headless builds. Bun headless main.ts contains
//     zero "feedback" occurrences: AgentService is built without a
//     feedback sender (defaults null), so #sendFeedback takes the
//     form-link branch (no approval hold, no card) and
//     FeedbackWithdrawal answers signedOut without rewriting. The
//     Go host likewise has no send_feedback tool, no GitHub
//     feedback sender and no feedback approval holds
//     (feedback_routes.go header). Defer; routes stay behind their
//     seams, unannounced.

package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"
)

// --- routine-thread-turn-v1 -------------------------------------------------

// TurnsExtShouldEmitRoutineThreadTurn mirrors the Bun tasks-layer
// announcement rule for the thread-turn wrapper
// (agent-tasks.ts: announced = !quiet && !continues, routine =
// task.routineId !== null): the Go driver knows routine (any
// Execute turn) and quiet (scheduled runs), but has no continuation
// flag — every Go routine turn is a fresh turn, so continues is
// always false here.
func TurnsExtShouldEmitRoutineThreadTurn(routine, quiet bool) bool {
	return routine && !quiet
}

// TurnsExtRoutineThreadTurnWire builds the wire map of one
// routine-thread-turn-completed event from the turn facts and the
// resolved task id (the rout_ext projection + codec validation).
// ok is false when the projection drops the turn (non-routine turn,
// invalid task identifier).
func TurnsExtRoutineThreadTurnWire(input RoutExtThreadTurnInput, taskID string) (map[string]any, bool) {
	event := NewRoutExtRoutineThreadTurnEvent(input, taskID)
	if event == nil {
		return nil, false
	}
	return turnsExtEventMap(*event), true
}

// turnsExtEventMap renders a wire struct as a map through JSON so
// the omitempty rules of the codec structs apply exactly (origin
// omitted when nil).
func turnsExtEventMap(event any) map[string]any {
	encoded, err := json.Marshal(event)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return out
}

// TurnsExtTaskIDForThread is the strict task lookup for the
// routine-thread-turn producer: the task registry id of a thread
// (COALESCE(legacy_task_id, thread_id) over projection_agent_threads),
// found=false when the thread has no registry row or the table is
// absent. Unlike CanonicalTaskID it never falls back to the thread
// id — Bun's #taskOf returns false for a non-task thread, and the
// agent's main thread must not invent a task. *SQLStore implements
// it; the turns driver reaches it through its unexported resolver
// interface.
func (s *SQLStore) TurnsExtTaskIDForThread(ctx context.Context, threadID string) (string, bool, error) {
	if threadID == "" {
		return "", false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(legacy_task_id, thread_id) AS task_id
		 FROM projection_agent_threads WHERE thread_id = ? LIMIT 1`, threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if len(rows) == 0 {
		return "", false, nil
	}
	taskID := rowString(rows[0], "task_id")
	if taskID == "" {
		return "", false, nil
	}
	return taskID, true, nil
}

// --- model-switch-error-v1 --------------------------------------------------

// TurnsExtModelSwitchErrorWire builds the wire map of one
// model-switch-error event (teamapi.NewRoutExtModelSwitchErrorEvent:
// model truncated to 512, reason to 4000 UTF-16 units, Bun parity).
// ok is false when the codec would reject the event (agent id not
// an identifier, empty model or reason).
func TurnsExtModelSwitchErrorWire(agentID, model, reason string) (map[string]any, bool) {
	if !routExtIsIdentifier(agentID) || model == "" || reason == "" {
		return nil, false
	}
	event := NewRoutExtModelSwitchErrorEvent(agentID, model, reason)
	return turnsExtEventMap(event), true
}

// --- per-peer event gate ----------------------------------------------------

// TurnsExtPeerHasCapability reports whether a peer claimed the
// capability (the bridge's claimed-capability list; a local-socket
// peer with no claim list has none). Events in this file are
// remote-only, so no local-socket special case applies.
func TurnsExtPeerHasCapability(peer PeerContext, name string) bool {
	for _, claimed := range peer.Capabilities {
		if claimed == name {
			return true
		}
	}
	return false
}

// TurnsExtGateEventForPeer is the EmitMapForPeers projection for the
// turns_ext events: Bun delivers an optional event only to peers
// that claimed its capability (team-api-server.ts requiredCapability
// gate) and drops it for the rest. The payload passes through
// unchanged for a capable peer.
func TurnsExtGateEventForPeer(payload map[string]any, peer PeerContext, capability string) map[string]any {
	if payload == nil || !TurnsExtPeerHasCapability(peer, capability) {
		return nil
	}
	return payload
}

// --- announcement batch -----------------------------------------------------

// WithTurnsExtEvents announces the four event/marker capabilities
// whose producers this lane wires in the daemon (routine-thread-turn,
// model-switch-error, routine-quiet-answers, library-folders-events).
// It carries no routes and stores no seam: the producers live in the
// turns driver hooks, the extras store hook and the daemon emitters,
// so the coordinator must call this ONLY in the same batch that
// attaches those hooks (exact lines in the lane report — calling it
// earlier would announce events nobody emits). The defs already
// exist unannounced from WithRoutExt's deferred list; ensure is
// idempotent. It returns the announced names, for the daemon to log.
func (r *Router) WithTurnsExtEvents() []string {
	if r == nil {
		return nil
	}
	names := []string{
		RoutExtRoutineThreadTurnCapability,
		RoutExtModelSwitchErrorCapability,
		RoutExtRoutineQuietAnswersCapability,
		RoutExtLibraryFoldersEventsCapability,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		r.ensureCapabilityDefLocked(name, nil)
		r.setAnnouncedLocked(name)
	}
	return names
}

// --- server-recap-v1 ----------------------------------------------------------

// Server recap edition (Bun SERVER_RECAP_EDITION, ipc-server-recap.ts).
const (
	turnsExtRecapEditionYear = 2026
	turnsExtRecapStart       = "2026-08-01"
	turnsExtRecapEnd         = "2026-12-31"

	turnsExtRecapAgentsLimit   = 100
	turnsExtRecapModelsLimit   = 40
	turnsExtRecapRoutinesLimit = 100
	turnsExtRecapNameLimit     = 200
)

// ServerRecap reads the server recap for one person over the shared
// tables (the RoutExtServerRecapSource seam behind POST /v1/recap;
// year was already validated by the route). It ports Bun's
// readServerRecaps (database/server-recap.ts) with the adaptations
// this host's different writers force:
//
//   - Single person: the seam carries one member id (the route's
//     req.Member). Ownership mirrors senderOwners for that one
//     person, plus the Go read-model adaptation: Go user messages
//     carry no senderMember.id, so a sender-less user message is
//     owned by the unsigned person (memberID == "", the local
//     reader — Bun's personOf(localReader) unsigned bucket; on a
//     Bun-written database the signed-out messages land the same
//     way). A named member owns only rows whose known sender id
//     equals theirs; attributed rows of other members never leak.
//   - Chat activity only: Bun also attributes channel messages and
//     channel turns (projection_channel_messages/assignments) and
//     channel routine runs. Those tables exist here, but their Go
//     writers stamp different JSON shapes than the Bun joins expect,
//     so channel activity is omitted rather than misattributed
//     (documented divergence; daily counts undercount channel use).
//   - Routine-run ownership also accepts agents with owned chat
//     messages in range, not only usage-activity agents: this host
//     has no agent_usage_activity writer (the driver never recorded
//     turn activity), so on a Go-only database Bun-strict ownership
//     would zero every run. On a Bun-written database both sets
//     coincide for the agents the person actually drove.
//   - Usage-derived fields (agent turns, models, tokens) stay
//     Bun-strict: they read agent_usage_activity/agent_usage_records
//     when those tables exist and are zero when they do not (no Go
//     writer yet — a writer lane is the follow-up, not a fabricated
//     backfill here).
//
// An unparseable or empty time zone buckets in UTC and echoes "UTC";
// a valid IANA zone buckets in that zone and echoes as given.
func (s *SQLStore) ServerRecap(ctx context.Context, year int, timeZone, memberID string, hiddenAgentIDs []string) (RoutExtServerRecap, error) {
	return s.turnsExtServerRecapAt(ctx, timeZone, memberID, hiddenAgentIDs, time.Now())
}

func (s *SQLStore) turnsExtServerRecapAt(ctx context.Context, timeZone, memberID string, hiddenAgentIDs []string, now time.Time) (RoutExtServerRecap, error) {
	loc, effectiveZone := turnsExtRecapLocation(timeZone)
	end := turnsExtRecapEndDate(now, loc)
	dayCount := turnsExtRecapDayCount(turnsExtRecapStart, end)
	weekCount := turnsExtRecapWeekCount(turnsExtRecapStart, end)
	rangeStart := turnsExtRecapShiftDate(turnsExtRecapStart, -1)
	rangeEnd := turnsExtRecapShiftDate(end, 2)

	hidden := make(map[string]bool, len(hiddenAgentIDs))
	for _, id := range hiddenAgentIDs {
		hidden[id] = true
	}
	names, err := s.turnsExtRecapAgentNames(ctx)
	if err != nil {
		return RoutExtServerRecap{}, err
	}

	totals := newTurnsExtRecapTotals(dayCount, weekCount)
	totals.agentNames = names
	turnOwners, agentOwners, facts, err := s.turnsExtRecapChatActivity(ctx, rangeStart, rangeEnd, memberID, turnsExtRecapPlacer{loc: loc, end: end})
	if err != nil {
		return RoutExtServerRecap{}, err
	}
	turnsExtRecapApplyChat(totals, facts)

	usedAgents, err := s.turnsExtRecapUsageActivity(ctx, rangeStart, rangeEnd, hidden, turnOwners, names, turnsExtRecapPlacer{loc: loc, end: end}, totals)
	if err != nil {
		return RoutExtServerRecap{}, err
	}
	if err := s.turnsExtRecapUsageRecords(ctx, rangeStart, rangeEnd, hidden, turnOwners, turnsExtRecapPlacer{loc: loc, end: end}, totals); err != nil {
		return RoutExtServerRecap{}, err
	}
	if err := s.turnsExtRecapRoutineRuns(ctx, rangeStart, rangeEnd, hidden, usedAgents, agentOwners, turnsExtRecapPlacer{loc: loc, end: end}, totals); err != nil {
		return RoutExtServerRecap{}, err
	}

	return totals.assemble(effectiveZone, end), nil
}

func turnsExtRecapLocation(timeZone string) (*time.Location, string) {
	if timeZone != "" {
		if loc, err := time.LoadLocation(timeZone); err == nil {
			return loc, timeZone
		}
	}
	return time.UTC, "UTC"
}

func turnsExtRecapEndDate(now time.Time, loc *time.Location) string {
	today := now.In(loc).Format("2006-01-02")
	if today < turnsExtRecapStart {
		return turnsExtRecapStart
	}
	if today < turnsExtRecapEnd {
		return today
	}
	return turnsExtRecapEnd
}

func turnsExtRecapDayCount(start, end string) int {
	startTime, err1 := time.Parse("2006-01-02", start)
	endTime, err2 := time.Parse("2006-01-02", end)
	if err1 != nil || err2 != nil {
		return 0
	}
	return int(endTime.Sub(startTime).Hours()/24) + 1
}

func turnsExtRecapWeekday(start string, dayIndex int) int {
	startTime, err := time.Parse("2006-01-02", start)
	if err != nil {
		return 0
	}
	day := startTime.AddDate(0, 0, dayIndex)
	return (int(day.Weekday()) + 6) % 7
}

func turnsExtRecapWeekOf(start string, dayIndex int) int {
	return (turnsExtRecapWeekday(start, 0) + dayIndex) / 7
}

func turnsExtRecapWeekCount(start, end string) int {
	days := turnsExtRecapDayCount(start, end)
	if days <= 0 {
		return 0
	}
	return turnsExtRecapWeekOf(start, days-1) + 1
}

func turnsExtRecapShiftDate(date string, days int) string {
	parsed, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date + "T00:00:00.000Z"
	}
	return parsed.AddDate(0, 0, days).Format("2006-01-02T15:04:05.000Z")
}

type turnsExtRecapPlacer struct {
	loc *time.Location
	end string
}

// place buckets one occurred instant: day index, week index and the
// zoned hour, or ok=false outside the edition window (Bun `place`).
func (p turnsExtRecapPlacer) place(occurred string) (day, week, hour int, ok bool) {
	parsed, err := turnsExtParseInstant(occurred)
	if err != nil {
		return 0, 0, 0, false
	}
	zoned := parsed.In(p.loc)
	date := zoned.Format("2006-01-02")
	if date < turnsExtRecapStart || date > p.end {
		return 0, 0, 0, false
	}
	day = turnsExtRecapDayCount(turnsExtRecapStart, date) - 1
	week = turnsExtRecapWeekOf(turnsExtRecapStart, day)
	hour = zoned.Hour()
	return day, week, hour, true
}

func turnsExtParseInstant(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, nil
	}
	return time.Parse("2006-01-02T15:04:05.000Z", value)
}

func turnsExtRecapDaypart(hour int) string {
	switch {
	case hour >= 6 && hour < 12:
		return "morning"
	case hour >= 12 && hour < 18:
		return "afternoon"
	case hour >= 18 && hour < 22:
		return "evening"
	default:
		return "night"
	}
}

type turnsExtRecapAgentTotal struct {
	turns  int
	weekly []int
}

type turnsExtRecapModelTotal struct {
	turns        int
	tokens       int
	outputTokens int
	weekly       []int
}

type turnsExtRecapRoutineTotal struct {
	name          string
	scheduledRuns int
	weekly        []int
	hourly        []int
}

type turnsExtRecapTotals struct {
	daily        []int
	userDaily    []int
	hourly       []int
	dayparts     map[string][]int
	usedAgents   map[string]bool
	agents       map[string]*turnsExtRecapAgentTotal
	models       map[string]*turnsExtRecapModelTotal
	tokens       int
	outputTokens int
	otherRuns    int
	routines     map[string]*turnsExtRecapRoutineTotal
	weekCount    int
	agentNames   map[string]string
}

func newTurnsExtRecapTotals(dayCount, weekCount int) *turnsExtRecapTotals {
	zeros := func(n int) []int { return make([]int, n) }
	return &turnsExtRecapTotals{
		daily:      zeros(dayCount),
		userDaily:  zeros(dayCount),
		hourly:     zeros(24),
		dayparts:   map[string][]int{"morning": zeros(weekCount), "afternoon": zeros(weekCount), "evening": zeros(weekCount), "night": zeros(weekCount)},
		usedAgents: map[string]bool{},
		agents:     map[string]*turnsExtRecapAgentTotal{},
		models:     map[string]*turnsExtRecapModelTotal{},
		routines:   map[string]*turnsExtRecapRoutineTotal{},
		weekCount:  weekCount,
	}
}

func (t *turnsExtRecapTotals) add(values []int, index int) {
	if index >= 0 && index < len(values) {
		values[index]++
	}
}

func (t *turnsExtRecapTotals) model(id string) *turnsExtRecapModelTotal {
	entry := t.models[id]
	if entry == nil {
		entry = &turnsExtRecapModelTotal{weekly: make([]int, t.weekCount)}
		t.models[id] = entry
	}
	return entry
}

func (t *turnsExtRecapTotals) assemble(timeZone, end string) RoutExtServerRecap {
	totalAgents := len(t.agents)
	agents := make([]RoutExtRecapAgent, 0, len(t.agents))
	for id, total := range t.agents {
		agents = append(agents, RoutExtRecapAgent{
			ID: truncateUTF16(id, turnsExtRecapNameLimit), Name: truncateUTF16(t.agentNames[id], turnsExtRecapNameLimit),
			Turns: total.turns, Weekly: total.weekly,
		})
	}
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].Turns != agents[j].Turns {
			return agents[i].Turns > agents[j].Turns
		}
		return agents[i].ID < agents[j].ID
	})
	if len(agents) > turnsExtRecapAgentsLimit {
		agents = agents[:turnsExtRecapAgentsLimit]
	}
	models := make([]RoutExtRecapModel, 0, len(t.models))
	for id, total := range t.models {
		if total.turns == 0 && total.tokens == 0 {
			continue
		}
		models = append(models, RoutExtRecapModel{
			ID: truncateUTF16(id, turnsExtRecapNameLimit), Turns: total.turns,
			Tokens: total.tokens, OutputTokens: total.outputTokens, Weekly: total.weekly,
		})
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Turns != models[j].Turns {
			return models[i].Turns > models[j].Turns
		}
		if models[i].Tokens != models[j].Tokens {
			return models[i].Tokens > models[j].Tokens
		}
		return models[i].ID < models[j].ID
	})
	if len(models) > turnsExtRecapModelsLimit {
		models = models[:turnsExtRecapModelsLimit]
	}
	routines := make([]RoutExtRecapRoutine, 0, len(t.routines))
	for id, total := range t.routines {
		routines = append(routines, RoutExtRecapRoutine{
			ID: truncateUTF16(id, turnsExtRecapNameLimit), Name: truncateUTF16(total.name, turnsExtRecapNameLimit),
			ScheduledRuns: total.scheduledRuns, Weekly: total.weekly, Hourly: total.hourly,
		})
	}
	sort.Slice(routines, func(i, j int) bool {
		if routines[i].ScheduledRuns != routines[j].ScheduledRuns {
			return routines[i].ScheduledRuns > routines[j].ScheduledRuns
		}
		return routines[i].ID < routines[j].ID
	})
	if len(routines) > turnsExtRecapRoutinesLimit {
		routines = routines[:turnsExtRecapRoutinesLimit]
	}
	return RoutExtServerRecap{
		Year:     turnsExtRecapEditionYear,
		Start:    turnsExtRecapStart,
		End:      end,
		TimeZone: timeZone,
		Daily:    t.daily, UserDaily: t.userDaily, Hourly: t.hourly,
		Dayparts: RoutExtRecapDayparts{
			Morning: t.dayparts["morning"], Afternoon: t.dayparts["afternoon"],
			Evening: t.dayparts["evening"], Night: t.dayparts["night"],
		},
		ActiveAgents: totalAgents,
		Agents:       agents,
		Models:       models,
		Tokens:       t.tokens,
		OutputTokens: t.outputTokens,
		OtherRuns:    t.otherRuns,
		Routines:     routines,
	}
}

func (s *SQLStore) turnsExtRecapAgentNames(ctx context.Context) (map[string]string, error) {
	names := map[string]string{}
	if !s.tableExists(ctx, "projection_agents") {
		return names, nil
	}
	rows, err := s.db.Query(ctx, "SELECT agent_id, agent_json FROM projection_agents")
	if err != nil {
		if isNoSuchTable(err) {
			return names, nil
		}
		return nil, err
	}
	for _, row := range rows {
		id := rowString(row, "agent_id")
		var parsed struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal([]byte(rowString(row, "agent_json")), &parsed)
		if parsed.ID != "" {
			id = parsed.ID
		}
		if id != "" && parsed.Name != "" {
			names[id] = truncateUTF16(parsed.Name, turnsExtRecapNameLimit)
		}
	}
	return names, nil
}

// turnsExtRecapChatActivity reads the owned user messages (Bun
// readPeopleActivity, chat part): their instants feed the daily
// buckets, their turn ids own the usage rows, and their threads'
// agents own the routine runs (the documented adaptation). A
// sender-less message is owned only by the unsigned person
// (memberID == ""); a message whose known sender differs from
// memberID is not owned.
func (s *SQLStore) turnsExtRecapChatActivity(ctx context.Context, rangeStart, rangeEnd, memberID string, placer turnsExtRecapPlacer) (turnOwners map[string]bool, agentOwners map[string]bool, facts []turnsExtRecapMessageFact, err error) {
	turnOwners = map[string]bool{}
	agentOwners = map[string]bool{}
	if !s.tableExists(ctx, "projection_thread_messages") {
		return turnOwners, agentOwners, nil, nil
	}
	var b strings.Builder
	b.WriteString("SELECT m.created_at AS created_at, m.turn_id AS turn_id, sender.agent_id AS agent_id, " +
		"json_extract(m.message_json, '$.senderMember.id') AS sender_id " +
		"FROM projection_thread_messages m ")
	if s.tableExists(ctx, "projection_threads") {
		b.WriteString("LEFT JOIN projection_threads sender ON sender.thread_id = m.thread_id ")
	} else {
		b.WriteString("LEFT JOIN (SELECT NULL AS thread_id, NULL AS agent_id) sender ON 1 = 0 ")
	}
	b.WriteString("WHERE m.author = 'user' AND m.created_at >= ? AND m.created_at < ? " +
		"AND COALESCE(m.item_type, '') NOT IN ('routine', 'agent_welcome') " +
		"AND COALESCE(json_extract(m.message_json, '$.source'), 'user') = 'user' ")
	if s.tableExists(ctx, "projection_channel_contexts") {
		b.WriteString("AND m.thread_id NOT IN (SELECT thread_id FROM projection_channel_contexts) ")
	}
	if s.tableExists(ctx, "projection_messaging_threads") {
		b.WriteString("AND m.thread_id NOT IN (SELECT thread_id FROM projection_messaging_threads) ")
	}
	rows, err := s.db.Query(ctx, b.String(), rangeStart, rangeEnd)
	if err != nil {
		if isNoSuchTable(err) {
			return turnOwners, agentOwners, nil, nil
		}
		return nil, nil, nil, err
	}
	for _, row := range rows {
		sender := rowString(row, "sender_id")
		owned := sender == memberID || (sender == "" && memberID == "")
		if !owned {
			continue
		}
		occurred := rowString(row, "created_at")
		if turnID := rowString(row, "turn_id"); turnID != "" {
			turnOwners[turnID] = true
		}
		if agentID := rowString(row, "agent_id"); agentID != "" {
			agentOwners[agentID] = true
		}
		day, week, hour, ok := placer.place(occurred)
		if !ok {
			continue
		}
		facts = append(facts, turnsExtRecapMessageFact{day: day, week: week, hour: hour})
	}
	return turnOwners, agentOwners, facts, nil
}

type turnsExtRecapMessageFact struct {
	day, week, hour int
}

func turnsExtRecapApplyChat(totals *turnsExtRecapTotals, facts []turnsExtRecapMessageFact) {
	for _, fact := range facts {
		totals.add(totals.daily, fact.day)
		totals.add(totals.userDaily, fact.day)
		totals.add(totals.hourly, fact.hour)
		totals.add(totals.dayparts[turnsExtRecapDaypart(fact.hour)], fact.week)
	}
}

// turnsExtRecapUsageActivity applies agent_usage_activity rows
// (kind turn/assistant) owned through the chat turn map (Bun recap
// usage loop). A missing table applies nothing.
func (s *SQLStore) turnsExtRecapUsageActivity(ctx context.Context, rangeStart, rangeEnd string, hidden, turnOwners map[string]bool, names map[string]string, placer turnsExtRecapPlacer, totals *turnsExtRecapTotals) (map[string]bool, error) {
	if !s.tableExists(ctx, "agent_usage_activity") {
		return totals.usedAgents, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_id, turn_id, provider, model, kind, occurred_at FROM agent_usage_activity "+
			"WHERE occurred_at >= ? AND occurred_at < ? AND kind IN ('turn', 'assistant')", rangeStart, rangeEnd)
	if err != nil {
		if isNoSuchTable(err) {
			return totals.usedAgents, nil
		}
		return nil, err
	}
	for _, row := range rows {
		if !turnOwners[rowString(row, "turn_id")] {
			continue
		}
		agentID := rowString(row, "agent_id")
		if hidden[agentID] {
			continue
		}
		day, week, _, ok := placer.place(rowString(row, "occurred_at"))
		if !ok {
			continue
		}
		if rowString(row, "kind") == "assistant" {
			totals.add(totals.daily, day)
			continue
		}
		totals.usedAgents[agentID] = true
		if _, known := names[agentID]; known {
			entry := totals.agents[agentID]
			if entry == nil {
				entry = &turnsExtRecapAgentTotal{weekly: make([]int, totals.weekCount)}
				totals.agents[agentID] = entry
			}
			entry.turns++
			totals.add(entry.weekly, week)
		}
		modelID := rowString(row, "model")
		if modelID == "" {
			modelID = rowString(row, "provider")
		}
		entry := totals.model(modelID)
		entry.turns++
		totals.add(entry.weekly, week)
	}
	return totals.usedAgents, nil
}

// turnsExtRecapUsageRecords applies agent_usage_records token sums
// (Bun recordTokens over TOKEN_KEYS). A missing table applies
// nothing.
func (s *SQLStore) turnsExtRecapUsageRecords(ctx context.Context, rangeStart, rangeEnd string, hidden, turnOwners map[string]bool, placer turnsExtRecapPlacer, totals *turnsExtRecapTotals) error {
	if !s.tableExists(ctx, "agent_usage_records") {
		return nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_id, turn_id, provider, model, tokens_json, occurred_at FROM agent_usage_records "+
			"WHERE occurred_at >= ? AND occurred_at < ?", rangeStart, rangeEnd)
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return err
	}
	for _, row := range rows {
		turnID := rowString(row, "turn_id")
		if turnID == "" || !turnOwners[turnID] {
			continue
		}
		if hidden[rowString(row, "agent_id")] {
			continue
		}
		if _, _, _, ok := placer.place(rowString(row, "occurred_at")); !ok {
			continue
		}
		total, output := turnsExtRecapRecordTokens(rowString(row, "tokens_json"))
		modelID := rowString(row, "model")
		if modelID == "" {
			modelID = rowString(row, "provider")
		}
		entry := totals.model(modelID)
		entry.tokens += total
		entry.outputTokens += output
		totals.tokens += total
		totals.outputTokens += output
	}
	return nil
}

var turnsExtRecapTokenKeys = []string{"uncachedInput", "cachedInput", "cacheCreation", "output"}

func turnsExtRecapRecordTokens(tokensJSON string) (total, output int) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(tokensJSON), &parsed); err != nil {
		return 0, 0
	}
	value := func(key string) int {
		amount, ok := parsed[key].(float64)
		if !ok || math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
			return 0
		}
		return int(math.Round(amount))
	}
	for _, key := range turnsExtRecapTokenKeys {
		total += value(key)
	}
	return total, value("output")
}

// turnsExtRecapRoutineRuns applies succeeded agent routine runs
// (Bun recap runs loop, agent table only — see the header for the
// channel omission). Ownership: usage-activity agents plus the
// chat-ownership adaptation. Scheduled runs bucket by
// scheduled_for; every other kind counts as otherRuns.
func (s *SQLStore) turnsExtRecapRoutineRuns(ctx context.Context, rangeStart, rangeEnd string, hidden, usedAgents, agentOwners map[string]bool, placer turnsExtRecapPlacer, totals *turnsExtRecapTotals) error {
	if !s.tableExists(ctx, "projection_routine_runs") {
		return nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_id, routine_id, routine_name, run_kind, scheduled_for, created_at "+
			"FROM projection_routine_runs WHERE status = 'succeeded' AND updated_at >= ? AND updated_at < ? AND missed_count IS NULL",
		rangeStart, rangeEnd)
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return err
	}
	for _, row := range rows {
		agentID := rowString(row, "agent_id")
		if hidden[agentID] || (!usedAgents[agentID] && !agentOwners[agentID]) {
			continue
		}
		scheduled := rowString(row, "run_kind") == "scheduled"
		when := rowString(row, "created_at")
		if scheduled {
			when = rowString(row, "scheduled_for")
		}
		_, week, hour, ok := placer.place(when)
		if !ok {
			continue
		}
		if !scheduled {
			totals.otherRuns++
			continue
		}
		id := rowString(row, "routine_id")
		entry := totals.routines[id]
		if entry == nil {
			entry = &turnsExtRecapRoutineTotal{
				name: rowString(row, "routine_name"), weekly: make([]int, totals.weekCount), hourly: make([]int, 24),
			}
			totals.routines[id] = entry
		}
		entry.scheduledRuns++
		totals.add(entry.weekly, week)
		totals.add(entry.hourly, hour)
	}
	return nil
}
