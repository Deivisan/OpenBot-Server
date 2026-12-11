// Routines surface extensions and small misc codecs (lane routines2):
// routine-check-scripts-v1, routine-pause-reasons-v1,
// routine-quiet-answers-v1, routine-run-place-v1, routine-thread-turn-v1,
// feedback-withdraw-v1, phone-feedback-v1, memory-changes-v1,
// library-folders-events-v1, setting-link-markers-v1, large-agent-lists-v1,
// model-switch-error-v1, media-approval-choice-v1, video-generation-v1,
// workspace-directory-v1 and server-recap-v1 (pin 5221b9a222).
//
// Announce policy (repo invariant: route + real producer + hermetic
// test, or no announcement):
//
//   - routine-run-place-v1: announced when deps.Routines is wired. The
//     producer is the routines store's real `run_in` column (Bun
//     route-routine-run-place.ts over routineRecords.list/get +
//     updateRoutine); the set path goes through SaveRoutine with only
//     RunIn supplied. Known limitation: a webhook-kind routine rides
//     the same SaveRoutine in this host, where Bun writes the webhook
//     trigger back directly — the schedule-only save may refuse it
//     (400 from the store validation) until the routines lane grows a
//     run-in-only update.
//   - routine-pause-reasons-v1: announced when deps.PauseReasons is
//     wired. The *SQLStore implementation below reads the real Bun
//     `orchestration_events` `routine.paused-by-run` payload pinned to
//     each inactive routine's last_event_sequence (Bun routine-store.ts
//     routineColumns). This host's scheduler does not emit those marks
//     yet, so on a Go-only database the list is honestly empty; rows a
//     Bun host wrote on the shared database are served verbatim.
//   - routine-check-scripts-v1: announced when deps.CheckScripts is
//     wired. The *SQLStore implementation below reads/clears the real
//     `check_script` column (Bun agent routine table, routine-tables.ts
//     checkScriptColumn:true). No Go producer sets the field yet (the
//     recurring create route rejects the key); Bun-written values on
//     the shared database are listed and removable. A database whose
//     routines table predates the column lists empty and removes as a
//     no-op on an existing routine, mirroring Bun's column guard.
//   - workspace-directory-v1: announced when deps.WorkspaceResolver
//     is wired. The producer is the real agent workspace filesystem,
//     confined to the resolved root (Bun workspace-paths.ts
//     listWorkspaceDirectory, simplified: symlinks are shown only when
//     their target stays inside the workspace).
//   - media-approval-choice-v1: announced only when
//     deps.MediaApproval is wired. This host has no pending media /
//     credits-hold producer (the ACP holds behind pending inputs are
//     generic approvals with no media offer), so unwired it answers
//     the honest 400 after the Bun gates, never a fabricated offer.
//   - server-recap-v1: announced only when deps.Recap is wired. The
//     Bun producer aggregates `agent_usage_activity`
//     (database/agent-usage.ts readRecaps), a table no Go lane writes
//     yet; unwired the route answers the honest 400.
//   - large-agent-lists-v1: announced when a Store is passed. The
//     producer is ListAgents itself (SQLStore caps at 500 rows, past
//     the codec's 100-agent limit); the bridge-side close of
//     non-capable peers is a remote-lane follow-up (see
//     RoutExtNeedsLargeAgentLists).
//
// Not announced (no producer/emitter in this host yet; pure
// projection/event types below, with the activation condition):
//
//   - routine-quiet-answers-v1: marker for `routine_quiet_answer`
//     messages. The turn driver persists quiet answers as ordinary
//     assistant messages and never stamps the item type, and the wire
//     ConversationMessage carries no itemType field.
//   - routine-thread-turn-v1: `routine-thread-turn-completed` event.
//     The turn driver carries Routine internally (turns.Event) but no
//     emitter wraps routine completions for peers today (daemon
//     notices.go only feeds push). Types + projection below.
//   - memory-changes-v1 / video-generation-v1: side-projections over
//     conversation messages (Bun withConversationMemoryChanges /
//     withConversationVideoGeneration). No Go producer writes the
//     per-message fields and ConversationMessage has no such fields;
//     the pure map projections below mirror the codecs (validation +
//     1_000_000-char wire budget) for the lane that wires them.
//   - library-folders-events-v1: `library-folders-changed` event. The
//     extras library store mutates without a changed hook and the
//     daemon has no emitter for it; type + decoder below.
//   - setting-link-markers-v1: marker for `setting-link:<id>` system
//     messages. No Go producer posts setting-link cards; prefix/id
//     helpers below (the ID table mirrors contracts/setting-links.ts).
//   - model-switch-error-v1: `model-switch-error` event. The turn
//     driver logs a SetModel failure and deliberately never blocks
//     or emits on it (turns.go); event constructor + decoder below.
//
// feedback-withdraw-v1 / phone-feedback-v1 are NOT re-registered
// here: feedback_routes.go already owns both routes behind producer
// seams (WithFeedbackRoutes) and this host has no GitHub feedback
// sender and no feedback approval holds, exactly like the Bun
// headless host. WithRoutExt only ensures their manifest entries
// exist (unannounced, no routes) so the deferral is explicit in one
// place; the coordinator wires WithFeedbackRoutes when the producers
// land.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Capability names (the pinned *-v1 contracts). feedback-withdraw-v1
// and phone-feedback-v1 constants live in feedback_routes.go.
const (
	RoutExtRoutineCheckScriptsCapability  = "routine-check-scripts-v1"
	RoutExtRoutinePauseReasonsCapability  = "routine-pause-reasons-v1"
	RoutExtRoutineQuietAnswersCapability  = "routine-quiet-answers-v1"
	RoutExtRoutineRunPlaceCapability      = "routine-run-place-v1"
	RoutExtRoutineThreadTurnCapability    = "routine-thread-turn-v1"
	RoutExtLibraryFoldersEventsCapability = "library-folders-events-v1"
	RoutExtSettingLinkMarkersCapability   = "setting-link-markers-v1"
	RoutExtLargeAgentListsCapability      = "large-agent-lists-v1"
	RoutExtModelSwitchErrorCapability     = "model-switch-error-v1"
	RoutExtMediaApprovalChoiceCapability  = "media-approval-choice-v1"
	RoutExtCreditsHoldOwnCapability       = "credits-hold-own-v1"
	RoutExtVideoGenerationCapability      = "video-generation-v1"
	RoutExtWorkspaceDirectoryCapability   = "workspace-directory-v1"
	RoutExtServerRecapCapability          = "server-recap-v1"
	// RoutExtMemoryChangesCapability reuses MemoryChangesCapability
	// (agent_memories_routes.go) — declared there, not redeclared.
)

// RoutExtRoutinesStore is the run-place producer seam: the routines
// store's list + save surface. *routines.Store satisfies it.
type RoutExtRoutinesStore interface {
	ListRoutines(ctx context.Context, agentID string) ([]routines.Routine, error)
	SaveRoutine(ctx context.Context, agentID, routineID string, input routines.RoutineInput) (routines.Routine, error)
}

// RoutExtCheckScriptEntry is one routine-check-scripts-v1 list row.
type RoutExtCheckScriptEntry struct {
	RoutineID   string `json:"routineId"`
	CheckScript string `json:"checkScript"`
}

// RoutExtCheckScriptStore is the check-scripts producer seam.
// *SQLStore implements it below (RoutExt* methods).
type RoutExtCheckScriptStore interface {
	RoutExtListCheckScripts(ctx context.Context, agentID string) ([]RoutExtCheckScriptEntry, error)
	RoutExtRemoveCheckScript(ctx context.Context, agentID, routineID string) (bool, error)
}

// RoutExtPauseReasonRecord is one paused-by-run row before the shown
// filter: the schedule kind decides visibility in the handler.
type RoutExtPauseReasonRecord struct {
	RoutineID    string
	ScheduledFor string
	ScheduleKind string
}

// RoutExtPauseStore is the pause-reasons producer seam. *SQLStore
// implements it below (RoutExtListPauseReasons).
type RoutExtPauseStore interface {
	RoutExtListPauseReasons(ctx context.Context, agentID string) ([]RoutExtPauseReasonRecord, error)
}

// RoutExtDeps is everything WithRoutExt needs. Store passed to
// WithRoutExt answers agent existence (and ListAgents for the
// large-agent-lists announcement). Every producer is optional:
// capability announced only when its producer is non-nil.
type RoutExtDeps struct {
	Routines          RoutExtRoutinesStore
	CheckScripts      RoutExtCheckScriptStore
	PauseReasons      RoutExtPauseStore
	WorkspaceResolver AgentWorkspaceResolver
	MediaApproval     RoutExtMediaApprovalSource
	Recap             RoutExtServerRecapSource
	// RecapTimeZone is the IANA zone the recap seam buckets by
	// (Bun recapTimeZone()). Empty defaults to "UTC".
	RecapTimeZone string
}

// WithRoutExt appends the rout_ext routes and announces each
// capability whose producer is complete (see the file header). The
// routed surfaces are always appended (honest 400 while unwired,
// like WithFeedbackRoutes); the seven marker/event/projection
// capabilities get unannounced manifest entries. Call it once at
// startup. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithRoutExt(store Store, deps RoutExtDeps) []string {
	svc := &routExtService{store: store, deps: deps}
	runPlaceRoutes := []Route{
		{Method: "POST", Pattern: "/v1/routine-run-places", Capability: RoutExtRoutineRunPlaceCapability, Handler: svc.routExtRunPlaceList},
		{Method: "POST", Pattern: "/v1/routine-run-places/set", Capability: RoutExtRoutineRunPlaceCapability, Handler: svc.routExtRunPlaceSet},
	}
	pauseRoutes := []Route{
		{Method: "POST", Pattern: "/v1/routine-pause-reasons", Capability: RoutExtRoutinePauseReasonsCapability, Handler: svc.routExtPauseReasons},
	}
	checkRoutes := []Route{
		{Method: "POST", Pattern: "/v1/routine-check-scripts", Capability: RoutExtRoutineCheckScriptsCapability, Handler: svc.routExtCheckScriptsList, Admin: true},
		{Method: "POST", Pattern: "/v1/routine-check-scripts/remove", Capability: RoutExtRoutineCheckScriptsCapability, Handler: svc.routExtCheckScriptsRemove, Admin: true},
	}
	workspaceRoutes := []Route{
		{Method: "POST", Pattern: "/v1/workspace-directory", Capability: RoutExtWorkspaceDirectoryCapability, Handler: svc.routExtWorkspaceDirectory},
	}
	mediaRoutes := []Route{
		{Method: "POST", Pattern: "/v1/agent-approvals/media/read", Capability: RoutExtMediaApprovalChoiceCapability, Handler: svc.routExtMediaRead},
		{Method: "POST", Pattern: "/v1/agent-approvals/media/respond", Capability: RoutExtMediaApprovalChoiceCapability, Handler: svc.routExtMediaRespond},
		{Method: "POST", Pattern: "/v1/agent-approvals/media/hold", Capability: RoutExtMediaApprovalChoiceCapability, Handler: svc.routExtMediaHold},
		{Method: "POST", Pattern: "/v1/agent-approvals/media/muted", Capability: RoutExtMediaApprovalChoiceCapability, Handler: svc.routExtMediaMutedSet},
		{Method: "POST", Pattern: "/v1/agent-approvals/media/muted/read", Capability: RoutExtMediaApprovalChoiceCapability, Handler: svc.routExtMediaMutedRead},
	}
	// credits-hold-own-v1 (v0.88): the owner-pays answer lives on
	// its own route; the regular hold route rejects action "own"
	// (Bun parity, route-media-approval-choice.ts).
	creditsHoldOwnRoutes := []Route{
		{Method: "POST", Pattern: "/v1/agent-approvals/media/hold/own", Capability: RoutExtCreditsHoldOwnCapability, Handler: svc.routExtMediaHoldOwn},
	}
	recapRoutes := []Route{
		{Method: "POST", Pattern: "/v1/recap", Capability: RoutExtServerRecapCapability, Handler: svc.routExtServerRecap},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, runPlaceRoutes...)
	r.routes = append(r.routes, pauseRoutes...)
	r.routes = append(r.routes, checkRoutes...)
	r.routes = append(r.routes, workspaceRoutes...)
	r.routes = append(r.routes, mediaRoutes...)
	r.routes = append(r.routes, creditsHoldOwnRoutes...)
	r.routes = append(r.routes, recapRoutes...)
	r.ensureCapabilityDefLocked(RoutExtRoutineRunPlaceCapability, routeRefsOf(runPlaceRoutes))
	r.ensureCapabilityDefLocked(RoutExtRoutinePauseReasonsCapability, routeRefsOf(pauseRoutes))
	r.ensureCapabilityDefLocked(RoutExtRoutineCheckScriptsCapability, routeRefsOf(checkRoutes))
	r.ensureCapabilityDefLocked(RoutExtWorkspaceDirectoryCapability, routeRefsOf(workspaceRoutes))
	r.ensureCapabilityDefLocked(RoutExtMediaApprovalChoiceCapability, routeRefsOf(mediaRoutes))
	r.ensureCapabilityDefLocked(RoutExtCreditsHoldOwnCapability, routeRefsOf(creditsHoldOwnRoutes))
	r.ensureCapabilityDefLocked(RoutExtServerRecapCapability, routeRefsOf(recapRoutes))
	for _, name := range routExtDeferredCapabilities() {
		r.ensureCapabilityDefLocked(name, nil)
	}
	// large-agent-lists-v1 has no route of its own (the marker rides
	// ListAgents); ensure the entry so the announcement below lands.
	r.ensureCapabilityDefLocked(RoutExtLargeAgentListsCapability, nil)
	attached := []string{}
	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
			attached = append(attached, name)
		}
	}
	announce(RoutExtRoutineRunPlaceCapability, deps.Routines != nil)
	announce(RoutExtRoutinePauseReasonsCapability, deps.PauseReasons != nil)
	announce(RoutExtRoutineCheckScriptsCapability, deps.CheckScripts != nil)
	announce(RoutExtWorkspaceDirectoryCapability, deps.WorkspaceResolver != nil)
	announce(RoutExtMediaApprovalChoiceCapability, deps.MediaApproval != nil)
	announce(RoutExtCreditsHoldOwnCapability, deps.MediaApproval != nil)
	announce(RoutExtServerRecapCapability, deps.Recap != nil)
	announce(RoutExtLargeAgentListsCapability, store != nil)
	return attached
}

// routExtDeferredCapabilities lists the lane's modules with no
// complete producer in this host yet (see the file header). They get
// unannounced empty manifest entries so the deferral is explicit.
func routExtDeferredCapabilities() []string {
	return []string{
		RoutExtRoutineQuietAnswersCapability,
		RoutExtRoutineThreadTurnCapability,
		MemoryChangesCapability,
		RoutExtLibraryFoldersEventsCapability,
		RoutExtSettingLinkMarkersCapability,
		RoutExtModelSwitchErrorCapability,
		RoutExtVideoGenerationCapability,
		FeedbackWithdrawCapability,
		PhoneFeedbackCapability,
	}
}

type routExtService struct {
	store Store
	deps  RoutExtDeps
}

// routExtRequireAgent answers the Bun hidden/listed gate: a hidden
// agent id, a nil store, or an unknown agent all answer 404
// `agent_not_found` (Bun requireVisibleBodyAgent + requireListedAgent;
// the dispatcher checks hidden ids only for its listed prefixes, and
// none of this lane's routes is among them).
func (s *routExtService) routExtRequireAgent(ctx context.Context, req Request, agentID string) error {
	if req.HiddenAgents[agentID] || s.store == nil {
		return errAgentNotFound()
	}
	if _, found, err := s.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return errAgentNotFound()
	}
	return nil
}

// routExtIsScheduleKind reports whether a routines schedule kind is
// a schedule trigger (vs webhook/unknown), per routines.ScheduleKinds.
func routExtIsScheduleKind(kind string) bool {
	for _, allowed := range routines.ScheduleKinds {
		if kind == allowed {
			return true
		}
	}
	return false
}

// routExtRoutineShown mirrors the Bun `shown` filter of the
// run-place and pause-reasons routes: schedule routines are shown
// when released (kind != "once"); every other trigger kind is shown
// to server administrators only.
func routExtRoutineShown(kind string, admin bool) bool {
	if routExtIsScheduleKind(kind) {
		return kind != "once"
	}
	return admin
}

func routExtPeerAdmin(req Request) bool {
	return !req.Peer.IsRemote() || req.Peer.IsAdmin()
}

// --- routine-run-place-v1 ---------------------------------------------------

type routExtRunPlaceWire struct {
	RoutineID string `json:"routineId"`
	RunIn     string `json:"runIn"`
}

// routExtRunPlaceList serves POST /v1/routine-run-places {agentId} ->
// {routines:[{routineId, runIn}]} (shown routines only).
func (s *routExtService) routExtRunPlaceList(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	if s.deps.Routines == nil {
		return Result{}, errUnsupported("This connection cannot change where a routine runs.")
	}
	found, err := s.deps.Routines.ListRoutines(ctx, agentID)
	if err != nil {
		return Result{}, routineError(err)
	}
	admin := routExtPeerAdmin(req)
	out := make([]routExtRunPlaceWire, 0, len(found))
	for _, routine := range found {
		if !routExtRoutineShown(routines.ScheduleKind(routine.Trigger.Schedule), admin) {
			continue
		}
		runIn := "chat"
		if routine.RunIn != nil && *routine.RunIn != "" {
			runIn = *routine.RunIn
		}
		out = append(out, routExtRunPlaceWire{RoutineID: routine.ID, RunIn: runIn})
		if len(out) >= 10000 {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"routines": out}}, nil
}

// routExtRunPlaceSet serves POST /v1/routine-run-places/set
// {agentId, routineId, runIn} -> {routineId, runIn}. The manage gate
// maps to server admin (no per-agent ACL in this host). Like the Bun
// route, any runIn other than "thread" lands on "chat" (the client
// codec already validated the enum before calling).
func (s *routExtService) routExtRunPlaceSet(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "routineId", "runIn")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		return Result{}, errAdminRequired()
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	runIn := "chat"
	var runInRaw string
	if err := json.Unmarshal(raw["runIn"], &runInRaw); err != nil {
		return Result{}, errInvalid("runIn must be a string")
	}
	if runInRaw == "thread" {
		runIn = "thread"
	}
	if s.deps.Routines == nil {
		return Result{}, errUnsupported("This connection cannot change where a routine runs.")
	}
	found, err := s.deps.Routines.ListRoutines(ctx, agentID)
	if err != nil {
		return Result{}, routineError(err)
	}
	admin := routExtPeerAdmin(req)
	var current *routines.Routine
	for i := range found {
		if found[i].ID == routineID {
			current = &found[i]
			break
		}
	}
	if current == nil || !routExtRoutineShown(routines.ScheduleKind(current.Trigger.Schedule), admin) {
		return Result{}, errNotFound("routine not found")
	}
	currentRunIn := "chat"
	if current.RunIn != nil && *current.RunIn != "" {
		currentRunIn = *current.RunIn
	}
	if currentRunIn != runIn {
		if _, err := s.deps.Routines.SaveRoutine(ctx, agentID, routineID, routines.RoutineInput{RunIn: &runIn}); err != nil {
			return Result{}, routineError(err)
		}
	}
	return Result{Status: http.StatusOK, Body: routExtRunPlaceWire{RoutineID: routineID, RunIn: runIn}}, nil
}

// --- routine-pause-reasons-v1 -----------------------------------------------

type routExtPauseReasonWire struct {
	RoutineID    string `json:"routineId"`
	ScheduledFor string `json:"scheduledFor"`
}

// routExtPauseReasons serves POST /v1/routine-pause-reasons {agentId}
// -> {routines:[{routineId, scheduledFor}]} (shown routines only).
func (s *routExtService) routExtPauseReasons(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	if s.deps.PauseReasons == nil {
		return Result{}, errUnsupported("This connection cannot show why a routine is paused.")
	}
	records, err := s.deps.PauseReasons.RoutExtListPauseReasons(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	admin := routExtPeerAdmin(req)
	out := make([]routExtPauseReasonWire, 0, len(records))
	for _, rec := range records {
		if !routExtRoutineShown(rec.ScheduleKind, admin) {
			continue
		}
		out = append(out, routExtPauseReasonWire{RoutineID: rec.RoutineID, ScheduledFor: rec.ScheduledFor})
		if len(out) >= 10000 {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"routines": out}}, nil
}

// --- routine-check-scripts-v1 -----------------------------------------------

// routExtCheckScriptsList serves POST /v1/routine-check-scripts
// {agentId} -> {routines:[{routineId, checkScript}]} (admin route).
func (s *routExtService) routExtCheckScriptsList(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	if s.deps.CheckScripts == nil {
		return Result{}, errUnsupported("Routine check scripts are not supported by this connection.")
	}
	entries, err := s.deps.CheckScripts.RoutExtListCheckScripts(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	out := make([]RoutExtCheckScriptEntry, 0, len(entries))
	for _, entry := range entries {
		if !routExtIsCheckScriptName(entry.CheckScript) {
			continue
		}
		out = append(out, entry)
		if len(out) >= 10000 {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"routines": out}}, nil
}

// routExtCheckScriptsRemove serves POST /v1/routine-check-scripts/remove
// {agentId, routineId} -> {routineId} (admin route). An unknown
// routine answers 404; a routine without a script is a no-op success.
func (s *routExtService) routExtCheckScriptsRemove(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "routineId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	if s.deps.CheckScripts == nil {
		return Result{}, errUnsupported("Routine check scripts are not supported by this connection.")
	}
	found, err := s.deps.CheckScripts.RoutExtRemoveCheckScript(ctx, agentID, routineID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errNotFound("routine not found")
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"routineId": routineID}}, nil
}

// routExtIsCheckScriptName mirrors isRoutineCheckScriptName
// (contracts ipc-routines.ts): at most 128 chars, first char
// [A-Za-z0-9_], then [A-Za-z0-9._-], no "..".
func routExtIsCheckScriptName(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i, r := range value {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
		if i > 0 {
			ok = ok || r == '.' || r == '-'
		}
		if !ok {
			return false
		}
	}
	return !strings.Contains(value, "..")
}

// routExtCheckScriptColumn reports whether the Bun-written
// projection_agent_routines carries the check_script column (a
// Go-created table predates it). Missing table reads as absent.
func (s *SQLStore) routExtCheckScriptColumn(ctx context.Context) bool {
	rows, err := s.db.Query(ctx, "PRAGMA table_info(projection_agent_routines)")
	if err != nil {
		return false
	}
	for _, row := range rows {
		if rowString(row, "name") == "check_script" {
			return true
		}
	}
	return false
}

// RoutExtListCheckScripts lists the agent's routines carrying a
// valid check_script (the Bun route-routine-check-scripts list over
// routineRecords). A missing table or column lists empty.
func (s *SQLStore) RoutExtListCheckScripts(ctx context.Context, agentID string) ([]RoutExtCheckScriptEntry, error) {
	if !s.routExtCheckScriptColumn(ctx) {
		return []RoutExtCheckScriptEntry{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT routine_id, check_script FROM projection_agent_routines
		 WHERE agent_id = ? AND check_script IS NOT NULL AND check_script <> ''
		 ORDER BY routine_id LIMIT 10000`, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []RoutExtCheckScriptEntry{}, nil
		}
		return nil, err
	}
	out := make([]RoutExtCheckScriptEntry, 0, len(rows))
	for _, row := range rows {
		entry := RoutExtCheckScriptEntry{
			RoutineID:   rowString(row, "routine_id"),
			CheckScript: rowString(row, "check_script"),
		}
		if entry.RoutineID != "" && routExtIsCheckScriptName(entry.CheckScript) {
			out = append(out, entry)
		}
	}
	return out, nil
}

// RoutExtRemoveCheckScript clears one routine's check_script and
// reports whether the routine exists for the agent. Clearing a
// routine that had no script is a no-op success (Bun parity); the
// updated_at bump rides only when a script was actually cleared.
func (s *SQLStore) RoutExtRemoveCheckScript(ctx context.Context, agentID, routineID string) (bool, error) {
	if !s.routExtCheckScriptColumn(ctx) {
		rows, err := s.db.Query(ctx,
			"SELECT routine_id FROM projection_agent_routines WHERE routine_id = ? AND agent_id = ? LIMIT 1",
			routineID, agentID)
		if err != nil {
			if isNoSuchTable(err) {
				return false, nil
			}
			return false, err
		}
		return len(rows) > 0, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT check_script FROM projection_agent_routines WHERE routine_id = ? AND agent_id = ? LIMIT 1",
		routineID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return false, nil
		}
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if current := rowString(rows[0], "check_script"); current != "" {
		if _, err := s.db.Exec(ctx,
			"UPDATE projection_agent_routines SET check_script = NULL, updated_at = ? WHERE routine_id = ? AND agent_id = ?",
			nowRFC3339Millis(), routineID, agentID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// RoutExtListPauseReasons reads the paused-by-run records of one
// agent's routines: inactive routines whose pinned
// orchestration_events row is a `routine.paused-by-run` event
// (Bun routine-store.ts routineColumns + pausedByRunColumn). A
// database without the events/triggers tables lists the routines
// with no pause reason, i.e. an empty result.
func (s *SQLStore) RoutExtListPauseReasons(ctx context.Context, agentID string) ([]RoutExtPauseReasonRecord, error) {
	if exists, err := s.db.TableExists(ctx, "projection_agent_routines"); err != nil || !exists {
		return []RoutExtPauseReasonRecord{}, nil
	}
	pausedExpr := "NULL"
	if exists, err := s.db.TableExists(ctx, "orchestration_events"); err == nil && exists {
		pausedExpr = "(SELECT payload_json FROM orchestration_events WHERE sequence = r.last_event_sequence AND event_type = 'routine.paused-by-run')"
	}
	scheduleExpr := "NULL"
	if exists, err := s.db.TableExists(ctx, "projection_routine_triggers"); err == nil && exists {
		scheduleExpr = "(SELECT schedule_json FROM projection_routine_triggers t WHERE t.routine_id = r.routine_id)"
	}
	rows, err := s.db.Query(ctx,
		"SELECT r.routine_id, r.active, "+pausedExpr+" AS paused_by_run, "+scheduleExpr+" AS schedule_json "+
			"FROM projection_agent_routines r WHERE r.agent_id = ? ORDER BY r.routine_id LIMIT 10000", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []RoutExtPauseReasonRecord{}, nil
		}
		return nil, err
	}
	out := make([]RoutExtPauseReasonRecord, 0)
	for _, row := range rows {
		if rowInt(row, "active") != 0 {
			continue
		}
		payload := rowString(row, "paused_by_run")
		if payload == "" {
			continue
		}
		var parsed struct {
			ScheduledFor string `json:"scheduledFor"`
		}
		if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
			continue
		}
		if parsed.ScheduledFor == "" || !routExtIsParseableInstant(parsed.ScheduledFor) {
			continue
		}
		kind := ""
		if scheduleJSON := rowString(row, "schedule_json"); scheduleJSON != "" {
			if decoded, err := routines.DecodeSchedule([]byte(scheduleJSON)); err == nil {
				kind = routines.ScheduleKind(decoded)
			}
		}
		out = append(out, RoutExtPauseReasonRecord{
			RoutineID:    rowString(row, "routine_id"),
			ScheduledFor: parsed.ScheduledFor,
			ScheduleKind: kind,
		})
	}
	return out, nil
}

// routExtIsParseableInstant mirrors Bun's `!Number.isNaN(Date.parse)`
// with the ISO forms the store writes (RFC3339 with optional
// fractional seconds).
func routExtIsParseableInstant(value string) bool {
	if _, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// --- workspace-directory-v1 -------------------------------------------------

// RoutExtWorkspaceDirectoryLimit is WORKSPACE_DIRECTORY_LIMIT
// (contracts ipc-attachments.ts) and the codec's entries list cap.
const RoutExtWorkspaceDirectoryLimit = 500

const routExtWorkspacePathLimit = 4096

type routExtWorkspaceEntryWire struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	ModifiedAt int64  `json:"modifiedAt"`
}

type routExtWorkspaceDirectoryWire struct {
	Name       string                      `json:"name"`
	Path       string                      `json:"path"`
	Root       string                      `json:"root"`
	ParentPath *string                     `json:"parentPath"`
	Entries    []routExtWorkspaceEntryWire `json:"entries"`
	Truncated  bool                        `json:"truncated"`
}

// routExtWorkspaceDirectory serves POST /v1/workspace-directory
// {agentId, path} -> the confined directory listing. Missing or
// outside paths answer 404 (Bun REFUSED_STATUS), a non-directory
// answers 400.
func (s *routExtService) routExtWorkspaceDirectory(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "path")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	var inputPath string
	if err := json.Unmarshal(raw["path"], &inputPath); err != nil || strings.TrimSpace(inputPath) == "" || utf16Len(inputPath) > routExtWorkspacePathLimit {
		return Result{}, errInvalid("path is invalid")
	}
	if s.deps.WorkspaceResolver == nil {
		return Result{}, errUnsupported("Showing folders is not supported by this connection.")
	}
	workspace, _, found, err := s.deps.WorkspaceResolver(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errAgentNotFound()
	}
	if workspace == "" {
		return Result{}, fmt.Errorf("rout_ext: agent workspace unavailable")
	}
	rootReal, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		if os.IsNotExist(err) {
			return Result{}, errNotFound("workspace directory not found")
		}
		return Result{}, err
	}
	decoded := inputPath
	if unescaped, uerr := url.PathUnescape(strings.TrimSpace(inputPath)); uerr == nil {
		decoded = unescaped
	}
	var candidate string
	if filepath.IsAbs(decoded) {
		candidate = filepath.Clean(decoded)
	} else {
		candidate = filepath.Join(rootReal, decoded)
	}
	candidateReal, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return Result{}, errNotFound("workspace path not found")
		}
		return Result{}, err
	}
	if candidateReal != rootReal && !strings.HasPrefix(candidateReal, rootReal+string(filepath.Separator)) {
		return Result{}, errNotFound("workspace path outside workspace")
	}
	info, err := os.Stat(candidateReal)
	if err != nil {
		return Result{}, err
	}
	if !info.IsDir() {
		return Result{}, errInvalid("path is not a directory")
	}
	dirents, err := os.ReadDir(candidateReal)
	if err != nil {
		return Result{}, err
	}
	type candidateEntry struct {
		name string
		path string
		real string
		kind string
	}
	candidates := make([]candidateEntry, 0, len(dirents))
	for _, dirent := range dirents {
		if strings.Contains(dirent.Name(), "\\") {
			continue
		}
		full := filepath.Join(candidateReal, dirent.Name())
		target := full
		if dirent.Type()&os.ModeSymlink != 0 {
			real, rerr := filepath.EvalSymlinks(full)
			if rerr != nil {
				continue
			}
			if real != rootReal && !strings.HasPrefix(real, rootReal+string(filepath.Separator)) {
				continue
			}
			target = real
		}
		stat, serr := os.Stat(target)
		if serr != nil {
			continue
		}
		var kind string
		switch {
		case stat.IsDir():
			kind = "directory"
		case stat.Mode().IsRegular():
			kind = "file"
		default:
			continue
		}
		candidates = append(candidates, candidateEntry{name: dirent.Name(), path: full, real: target, kind: kind})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].kind != candidates[j].kind {
			return candidates[i].kind == "directory"
		}
		return candidates[i].name < candidates[j].name
	})
	truncated := len(candidates) > RoutExtWorkspaceDirectoryLimit
	shown := candidates
	if len(shown) > RoutExtWorkspaceDirectoryLimit {
		shown = shown[:RoutExtWorkspaceDirectoryLimit]
	}
	entries := make([]routExtWorkspaceEntryWire, 0, len(shown))
	for _, cand := range shown {
		stat, serr := os.Stat(cand.real)
		if serr != nil {
			continue
		}
		entryPath := routExtWorkspaceRelPath(rootReal, cand.path)
		if utf16Len(entryPath) > routExtWorkspacePathLimit {
			continue
		}
		var size int64
		if cand.kind == "file" {
			size = stat.Size()
		}
		modified := stat.ModTime().UnixMilli()
		if modified < 0 {
			modified = 0
		}
		entries = append(entries, routExtWorkspaceEntryWire{
			Name:       cand.name,
			Path:       entryPath,
			Kind:       cand.kind,
			Size:       size,
			ModifiedAt: modified,
		})
	}
	name := filepath.Base(candidateReal)
	if candidateReal == rootReal {
		name = filepath.Base(workspace)
	}
	var parentPath *string
	if candidateReal != rootReal {
		parent := filepath.Dir(candidateReal)
		if parent != candidateReal {
			p := routExtWorkspaceRelPath(rootReal, parent)
			parentPath = &p
		}
	}
	return Result{Status: http.StatusOK, Body: routExtWorkspaceDirectoryWire{
		Name:       name,
		Path:       routExtWorkspaceRelPath(rootReal, candidateReal),
		Root:       truncateUTF16(workspace, routExtWorkspacePathLimit),
		ParentPath: parentPath,
		Entries:    entries,
		Truncated:  truncated,
	}}, nil
}

// routExtWorkspaceRelPath renders a confined path the Bun way: "."
// for the root, otherwise "./" plus URL-escaped relative segments.
func routExtWorkspaceRelPath(rootReal, target string) string {
	rel, err := filepath.Rel(rootReal, target)
	if err != nil || rel == "." {
		return "."
	}
	segments := strings.Split(filepath.ToSlash(rel), "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return "./" + strings.Join(segments, "/")
}

// --- media-approval-choice-v1 -----------------------------------------------

// RoutExtMediaApprovalSource is the media-approval producer seam:
// the pending media offer, the credits answers and the asks-muted
// preference. Errors ErrRoutExtMediaApprovalForbidden (403) and
// ErrRoutExtMediaApprovalInactive (409) map like Bun's
// ForbiddenAttentionAnswer / InactiveAttentionRequest.
var (
	ErrRoutExtMediaApprovalForbidden = errors.New("media approval answer forbidden")
	ErrRoutExtMediaApprovalInactive  = errors.New("media approval request is no longer pending")
)

type RoutExtMediaApprovalSource interface {
	PendingMediaApproval(ctx context.Context, agentID string, requestID json.RawMessage) (offer *RoutExtMediaOffer, hold *RoutExtCreditsHold, err error)
	RespondToMediaApproval(ctx context.Context, agentID string, requestID json.RawMessage, choice RoutExtMediaChoice, owner bool) error
	RespondToCreditsHold(ctx context.Context, agentID string, requestID json.RawMessage, action string, owner bool, canAdminister bool) (*RoutExtCreditsHold, error)
	MediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool) (bool, error)
	SetMediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool, muted bool) error
}

type RoutExtMediaPrice struct {
	Resolution    *string  `json:"resolution"`
	Unit          string   `json:"unit"`
	Credits       float64  `json:"credits"`
	SilentCredits *float64 `json:"silentCredits"`
}

type RoutExtMediaModel struct {
	ID                string              `json:"id"`
	Kind              string              `json:"kind"`
	Name              string              `json:"name"`
	Maker             string              `json:"maker"`
	Variant           *string             `json:"variant"`
	Aspects           []string            `json:"aspects"`
	DefaultAspect     *string             `json:"defaultAspect"`
	Resolutions       []string            `json:"resolutions"`
	DefaultResolution *string             `json:"defaultResolution"`
	Durations         []int               `json:"durations"`
	DefaultDuration   *int                `json:"defaultDuration"`
	Frames            int                 `json:"frames"`
	References        int                 `json:"references"`
	Audio             bool                `json:"audio"`
	MaxCount          int                 `json:"maxCount"`
	PromptRequired    bool                `json:"promptRequired"`
	Prices            []RoutExtMediaPrice `json:"prices"`
	Welcome           bool                `json:"welcome,omitempty"`
}

type RoutExtMediaChoice struct {
	Model      string  `json:"model"`
	Aspect     *string `json:"aspect"`
	Resolution *string `json:"resolution"`
	Duration   *int    `json:"duration"`
	Audio      bool    `json:"audio"`
}

type RoutExtMediaBalance struct {
	Available float64 `json:"available"`
	Welcome   float64 `json:"welcome"`
}

type RoutExtMediaOffer struct {
	Kind          string               `json:"kind"`
	Prompt        string               `json:"prompt"`
	AgentModel    string               `json:"agentModel"`
	Choice        RoutExtMediaChoice   `json:"choice"`
	DefaultModel  *string              `json:"defaultModel"`
	CanSetDefault bool                 `json:"canSetDefault"`
	Models        []RoutExtMediaModel  `json:"models"`
	Balance       *RoutExtMediaBalance `json:"balance,omitempty"`
}

type RoutExtCreditsHold struct {
	Reason    string   `json:"reason"`
	Images    int      `json:"images"`
	Videos    int      `json:"videos"`
	Cost      float64  `json:"cost"`
	Balance   *float64 `json:"balance"`
	CanEnable bool     `json:"canEnable"`
	// Own is the owner's own-credit amount (v0.88 hold codec
	// optional field). It is stripped from wire answers unless
	// the peer is the owner AND claims credits-hold-own-v1
	// (Bun shownHold edge rule).
	Own *float64 `json:"own,omitempty"`
}

var routExtCreditsHoldActions = []string{"continue", "enable", "skip", "mute"}

func routExtMediaErr(err error) error {
	switch {
	case errors.Is(err, ErrRoutExtMediaApprovalForbidden):
		return &Error{Code: "forbidden", Message: ErrRoutExtMediaApprovalForbidden.Error(), Status: http.StatusForbidden}
	case errors.Is(err, ErrRoutExtMediaApprovalInactive):
		return errPendingInactive(ErrRoutExtMediaApprovalInactive.Error())
	default:
		return err
	}
}

// routExtMediaAgent decodes {agentId, requestId} and applies the
// agent gates shared by read/respond/hold.
func (s *routExtService) routExtMediaAgent(ctx context.Context, req Request, body json.RawMessage, extraKeys ...string) (string, json.RawMessage, map[string]json.RawMessage, error) {
	keys := append([]string{"agentId", "requestId"}, extraKeys...)
	raw, err := decodeExactBody(body, keys...)
	if err != nil {
		return "", nil, nil, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return "", nil, nil, err
	}
	requestID, err := decodePendingRequestID(raw["requestId"])
	if err != nil {
		return "", nil, nil, err
	}
	if err := s.routExtRequireAgent(ctx, req, agentID); err != nil {
		return "", nil, nil, err
	}
	return agentID, requestID, raw, nil
}

// routExtMediaRead serves POST /v1/agent-approvals/media/read ->
// {media, hold}.
func (s *routExtService) routExtMediaRead(ctx context.Context, req Request) (Result, error) {
	agentID, requestID, _, err := s.routExtMediaAgent(ctx, req, req.Body)
	if err != nil {
		return Result{}, err
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	offer, hold, err := s.deps.MediaApproval.PendingMediaApproval(ctx, agentID, requestID)
	if err != nil {
		return Result{}, routExtMediaErr(err)
	}
	if offer != nil {
		offer.CanSetDefault = routExtPeerAdmin(req)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"media": offer, "hold": routExtShownHold(hold, req)}}, nil
}

// routExtMediaRespond serves POST /v1/agent-approvals/media/respond
// {agentId, requestId, choice} -> 204.
func (s *routExtService) routExtMediaRespond(ctx context.Context, req Request) (Result, error) {
	agentID, requestID, raw, err := s.routExtMediaAgent(ctx, req, req.Body, "choice")
	if err != nil {
		return Result{}, err
	}
	choice, err := routExtDecodeMediaChoice(raw["choice"])
	if err != nil {
		return Result{}, err
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	if err := s.deps.MediaApproval.RespondToMediaApproval(ctx, agentID, requestID, choice, req.Peer.Role == RoleOwner); err != nil {
		return Result{}, routExtMediaErr(err)
	}
	return Result{Status: http.StatusNoContent, Body: nil}, nil
}

// routExtMediaHold serves POST /v1/agent-approvals/media/hold
// {agentId, requestId, action} -> {hold}.
func (s *routExtService) routExtMediaHold(ctx context.Context, req Request) (Result, error) {
	agentID, requestID, raw, err := s.routExtMediaAgent(ctx, req, req.Body, "action")
	if err != nil {
		return Result{}, err
	}
	action, err := decodeRawString(raw, "action")
	if err != nil {
		return Result{}, err
	}
	valid := false
	for _, candidate := range routExtCreditsHoldActions {
		if candidate == action {
			valid = true
			break
		}
	}
	if !valid {
		return Result{}, errInvalid("action is invalid")
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	hold, err := s.deps.MediaApproval.RespondToCreditsHold(ctx, agentID, requestID, action, req.Peer.Role == RoleOwner, routExtPeerAdmin(req))
	if err != nil {
		return Result{}, routExtMediaErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"hold": routExtShownHold(hold, req)}}, nil
}

// routExtMediaHoldOwn serves POST /v1/agent-approvals/media/hold/own
// {agentId, requestId} -> {hold} (credits-hold-own-v1, v0.88): the
// owner-pays answer. The action is forced to "own" (the regular
// hold route rejects action "own" as invalid — Bun parity); the
// registry enforces owner-only (403).
func (s *routExtService) routExtMediaHoldOwn(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, RoutExtCreditsHoldOwnCapability, "credits hold own unsupported"); err != nil {
		return Result{}, err
	}
	agentID, requestID, _, err := s.routExtMediaAgent(ctx, req, req.Body)
	if err != nil {
		return Result{}, err
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	hold, err := s.deps.MediaApproval.RespondToCreditsHold(ctx, agentID, requestID, "own", req.Peer.Role == RoleOwner, routExtPeerAdmin(req))
	if err != nil {
		return Result{}, routExtMediaErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"hold": routExtShownHold(hold, req)}}, nil
}

// routExtShownHold applies the Bun shownHold edge rule: the
// hold's `own` amount rides the wire only when the peer is the
// owner AND claims credits-hold-own-v1; otherwise it is stripped
// (on a clone — the registry's minted hold is never mutated).
func routExtShownHold(hold *RoutExtCreditsHold, req Request) *RoutExtCreditsHold {
	if hold == nil || hold.Own == nil {
		return hold
	}
	if req.Peer.Role == RoleOwner {
		for _, capability := range req.Peer.Capabilities {
			if capability == RoutExtCreditsHoldOwnCapability {
				return hold
			}
		}
	}
	shown := *hold
	shown.Own = nil
	return &shown
}

// routExtMediaMutedSet serves POST /v1/agent-approvals/media/muted
// {muted} -> 204.
func (s *routExtService) routExtMediaMutedSet(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "muted")
	if err != nil {
		return Result{}, err
	}
	muted, err := decodeBoolField(raw, "muted")
	if err != nil {
		return Result{}, errInvalid("muted is invalid")
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	if err := s.deps.MediaApproval.SetMediaApprovalMuted(ctx, req.Member, routExtPeerAdmin(req), muted); err != nil {
		return Result{}, routExtMediaErr(err)
	}
	return Result{Status: http.StatusNoContent, Body: nil}, nil
}

// routExtMediaMutedRead serves POST
// /v1/agent-approvals/media/muted/read {} -> {muted}.
func (s *routExtService) routExtMediaMutedRead(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.MediaApproval == nil {
		return Result{}, errUnsupported("Media approval is not supported by this connection.")
	}
	muted, err := s.deps.MediaApproval.MediaApprovalMuted(ctx, req.Member, routExtPeerAdmin(req))
	if err != nil {
		return Result{}, routExtMediaErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"muted": muted}}, nil
}

// routExtDecodeMediaChoice decodes the codec choice object: model
// (credit-media model id), aspect/resolution (nullable spec),
// duration (nullable 1..600) and audio.
func routExtDecodeMediaChoice(encoded json.RawMessage) (RoutExtMediaChoice, error) {
	raw, err := decodeExactBody(encoded, "model", "aspect", "resolution", "duration", "audio")
	if err != nil {
		return RoutExtMediaChoice{}, errInvalid("choice is invalid")
	}
	var model string
	if err := json.Unmarshal(raw["model"], &model); err != nil || !routExtIsCreditMediaModelID(model) {
		return RoutExtMediaChoice{}, errInvalid("choice model is invalid")
	}
	aspect, err := routExtDecodeNullableSpec(raw["aspect"])
	if err != nil {
		return RoutExtMediaChoice{}, err
	}
	resolution, err := routExtDecodeNullableSpec(raw["resolution"])
	if err != nil {
		return RoutExtMediaChoice{}, err
	}
	duration, err := routExtDecodeNullableDuration(raw["duration"])
	if err != nil {
		return RoutExtMediaChoice{}, err
	}
	audio, err := decodeBoolField(raw, "audio")
	if err != nil {
		return RoutExtMediaChoice{}, errInvalid("choice audio is invalid")
	}
	return RoutExtMediaChoice{Model: model, Aspect: aspect, Resolution: resolution, Duration: duration, Audio: audio}, nil
}

func routExtDecodeNullableSpec(encoded json.RawMessage) (*string, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || !routExtIsCreditMediaSpec(value) {
		return nil, errInvalid("media spec is invalid")
	}
	return &value, nil
}

func routExtDecodeNullableDuration(encoded json.RawMessage) (*int, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var value float64
	if err := json.Unmarshal(encoded, &value); err != nil || value != float64(int(value)) || value < 1 || value > 600 {
		return nil, errInvalid("media duration is invalid")
	}
	out := int(value)
	return &out, nil
}

// routExtIsCreditMediaModelID mirrors /^[a-z0-9][a-z0-9.-]{0,79}$/.
func routExtIsCreditMediaModelID(value string) bool {
	if value == "" || len(value) > 80 {
		return false
	}
	for i, r := range value {
		lower := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !lower {
				return false
			}
			continue
		}
		if !lower && r != '.' && r != '-' {
			return false
		}
	}
	return true
}

// routExtIsCreditMediaSpec mirrors /^[A-Za-z0-9:.]{1,16}$/.
func routExtIsCreditMediaSpec(value string) bool {
	if value == "" || len(value) > 16 {
		return false
	}
	for _, r := range value {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == ':' || r == '.'
		if !ok {
			return false
		}
	}
	return true
}

// --- server-recap-v1 ----------------------------------------------------------

const routExtServerRecapEditionYear = 2026

type RoutExtRecapDayparts struct {
	Morning   []int `json:"morning"`
	Afternoon []int `json:"afternoon"`
	Evening   []int `json:"evening"`
	Night     []int `json:"night"`
}

type RoutExtRecapAgent struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Turns  int    `json:"turns"`
	Weekly []int  `json:"weekly"`
}

type RoutExtRecapModel struct {
	ID           string `json:"id"`
	Turns        int    `json:"turns"`
	Tokens       int    `json:"tokens"`
	OutputTokens int    `json:"outputTokens"`
	Weekly       []int  `json:"weekly"`
}

type RoutExtRecapRoutine struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ScheduledRuns int    `json:"scheduledRuns"`
	Weekly        []int  `json:"weekly"`
	Hourly        []int  `json:"hourly"`
}

type RoutExtServerRecap struct {
	Year         int                   `json:"year"`
	Start        string                `json:"start"`
	End          string                `json:"end"`
	TimeZone     string                `json:"timeZone"`
	Daily        []int                 `json:"daily"`
	UserDaily    []int                 `json:"userDaily"`
	Hourly       []int                 `json:"hourly"`
	Dayparts     RoutExtRecapDayparts  `json:"dayparts"`
	ActiveAgents int                   `json:"activeAgents"`
	Agents       []RoutExtRecapAgent   `json:"agents"`
	Models       []RoutExtRecapModel   `json:"models"`
	Tokens       int                   `json:"tokens"`
	OutputTokens int                   `json:"outputTokens"`
	OtherRuns    int                   `json:"otherRuns"`
	Routines     []RoutExtRecapRoutine `json:"routines"`
}

// RoutExtServerRecapSource is the recap producer seam (Bun
// AgentService.getServerRecap over the usage activity store).
type RoutExtServerRecapSource interface {
	ServerRecap(ctx context.Context, year int, timeZone string, memberID string, hiddenAgentIDs []string) (RoutExtServerRecap, error)
}

// routExtServerRecap serves POST /v1/recap {year} -> the recap. Only
// the edition year parses (Bun parseServerRecapRequest).
func (s *routExtService) routExtServerRecap(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "year")
	if err != nil {
		return Result{}, err
	}
	year, err := decodeCountField(raw, "year")
	if err != nil || year != routExtServerRecapEditionYear {
		return Result{}, errInvalid("server recap is unavailable")
	}
	if s.deps.Recap == nil {
		return Result{}, errUnsupported("Your Year with OpenBot is not supported by this client.")
	}
	timeZone := s.deps.RecapTimeZone
	if timeZone == "" {
		timeZone = "UTC"
	}
	hidden := make([]string, 0, len(req.HiddenAgents))
	for id := range req.HiddenAgents {
		hidden = append(hidden, id)
	}
	sort.Strings(hidden)
	recap, err := s.deps.Recap.ServerRecap(ctx, year, timeZone, req.Member, hidden)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: recap}, nil
}

// --- large-agent-lists-v1 (marker facts) --------------------------------------

// RoutExtAgentListLimitWithoutLargeLists is the codec's 100-agent
// limit: past it, a peer that did not declare
// large-agent-lists-v1 must be closed (1008,
// RoutExtLargeAgentListsCloseReason) instead of receiving the list.
const RoutExtAgentListLimitWithoutLargeLists = 100

// RoutExtLargeAgentListsCloseReason is the WebSocket close reason
// the Bun host uses for the refusal above.
const RoutExtLargeAgentListsCloseReason = "Update OpenBot to connect to this server"

// RoutExtNeedsLargeAgentLists reports whether agentCount crosses the
// codec limit (needsLargeAgentLists).
func RoutExtNeedsLargeAgentLists(agentCount int) bool {
	return agentCount > RoutExtAgentListLimitWithoutLargeLists
}

// --- routine-quiet-answers-v1 (marker facts) ----------------------------------

// RoutExtRoutineQuietAnswerItemType is the item type quiet routine
// answers carry (contracts ROUTINE_QUIET_ANSWER_ITEM_TYPE). Clients
// without routine-quiet-answers-v1 must not receive such messages;
// this host does not stamp the type yet (see the file header).
const RoutExtRoutineQuietAnswerItemType = "routine_quiet_answer"

// RoutExtIsRoutineQuietAnswerItemType reports whether an item type
// is the quiet-answer marker.
func RoutExtIsRoutineQuietAnswerItemType(itemType string) bool {
	return itemType == RoutExtRoutineQuietAnswerItemType
}

// --- routine-thread-turn-v1 (event-only; no emitter yet) ----------------------

// RoutExtRoutineThreadTurnEvent is the wire shape of a
// `routine-thread-turn-completed` event (routine-thread-turn-v1.ts).
type RoutExtRoutineThreadTurnEvent struct {
	Type     string  `json:"type"`
	AgentID  string  `json:"agentId"`
	ThreadID string  `json:"threadId"`
	TaskID   string  `json:"taskId"`
	TurnID   string  `json:"turnId"`
	Status   string  `json:"status"`
	Origin   *string `json:"origin,omitempty"`
}

// RoutExtThreadTurnInput is the turn-completed fact the projection
// consumes (the Bun AgentEvent thread-turn-completed turn).
type RoutExtThreadTurnInput struct {
	AgentID  string
	ThreadID string
	TurnID   string
	Status   string
	Origin   string
	Routine  bool
}

// NewRoutExtRoutineThreadTurnEvent builds the event from one routine
// turn completion, or nil when the turn was not a routine turn (Bun
// routineThreadTurnForPeer). An invalid task identifier or origin
// outside the codec enum drops the projection / the origin exactly
// like the Bun decoder contract.
func NewRoutExtRoutineThreadTurnEvent(turn RoutExtThreadTurnInput, taskID string) *RoutExtRoutineThreadTurnEvent {
	if !turn.Routine {
		return nil
	}
	if !routExtIsIdentifier(taskID) {
		return nil
	}
	event := &RoutExtRoutineThreadTurnEvent{
		Type:     "routine-thread-turn-completed",
		AgentID:  turn.AgentID,
		ThreadID: turn.ThreadID,
		TaskID:   taskID,
		TurnID:   turn.TurnID,
		Status:   turn.Status,
	}
	if IsValidQuietTurnOrigin(turn.Origin) {
		origin := turn.Origin
		event.Origin = &origin
	}
	return event
}

// DecodeRoutExtRoutineThreadTurnEvent mirrors routineThreadTurnEvent:
// a payload of another type decodes to (nil, nil); a payload of the
// right type with invalid fields is an invalid completion.
func DecodeRoutExtRoutineThreadTurnEvent(body json.RawMessage) (*RoutExtRoutineThreadTurnEvent, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("Invalid routine thread turn completion.")
	}
	var eventType string
	if err := json.Unmarshal(raw["type"], &eventType); err != nil || eventType != "routine-thread-turn-completed" {
		return nil, nil
	}
	field := func(key string) (string, error) {
		var value string
		if err := json.Unmarshal(raw[key], &value); err != nil {
			return "", errInvalid("Invalid routine thread turn completion.")
		}
		return value, nil
	}
	agentID, err := field("agentId")
	if err != nil {
		return nil, err
	}
	threadID, err := field("threadId")
	if err != nil {
		return nil, err
	}
	taskID, err := field("taskId")
	if err != nil {
		return nil, err
	}
	turnID, err := field("turnId")
	if err != nil {
		return nil, err
	}
	status, err := field("status")
	if err != nil {
		return nil, err
	}
	if agentID == "" || threadID == "" || turnID == "" || status == "" || !routExtIsIdentifier(taskID) {
		return nil, errInvalid("Invalid routine thread turn completion.")
	}
	event := &RoutExtRoutineThreadTurnEvent{
		Type: "routine-thread-turn-completed", AgentID: agentID, ThreadID: threadID,
		TaskID: taskID, TurnID: turnID, Status: status,
	}
	if encoded, ok := raw["origin"]; ok {
		var origin string
		if err := json.Unmarshal(encoded, &origin); err != nil || !IsValidQuietTurnOrigin(origin) {
			return nil, errInvalid("Invalid routine thread turn completion.")
		}
		event.Origin = &origin
	}
	return event, nil
}

// RoutExtRoutineThreadTurnToCurrent maps the event back to the
// current-protocol `thread-turn-completed` wrapper
// (routineThreadTurnToCurrent).
func (e RoutExtRoutineThreadTurnEvent) RoutExtRoutineThreadTurnToCurrent() map[string]any {
	turn := map[string]any{
		"type": "turn-completed", "agentId": e.AgentID, "threadId": e.ThreadID,
		"turnId": e.TurnID, "status": e.Status,
	}
	if e.Origin != nil {
		turn["origin"] = *e.Origin
	}
	return map[string]any{
		"type": "thread-turn-completed", "taskId": e.TaskID, "routine": true, "turn": turn,
	}
}

// routExtIsIdentifier mirrors the contracts' isIdentifier bound
// (non-empty, at most 128 UTF-16 units, no whitespace/control).
func routExtIsIdentifier(value string) bool {
	if value == "" || utf16Len(value) > 128 {
		return false
	}
	return validIdentifier(value)
}

// --- model-switch-error-v1 (event-only; no emitter yet) -----------------------

// RoutExtModelSwitchErrorModelLimit and ReasonLimit are the codec
// bounds (model-switch-error-v1.ts).
const (
	RoutExtModelSwitchErrorModelLimit  = 512
	RoutExtModelSwitchErrorReasonLimit = 4000
)

// RoutExtModelSwitchErrorEvent is the wire shape of a
// `model-switch-error` event.
type RoutExtModelSwitchErrorEvent struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"`
	Model   string `json:"model"`
	Reason  string `json:"reason"`
}

// NewRoutExtModelSwitchErrorEvent builds the event, truncating model
// and reason to the codec limits in UTF-16 units like Bun's slice.
func NewRoutExtModelSwitchErrorEvent(agentID, model, reason string) RoutExtModelSwitchErrorEvent {
	return RoutExtModelSwitchErrorEvent{
		Type:    "model-switch-error",
		AgentID: agentID,
		Model:   truncateUTF16(model, RoutExtModelSwitchErrorModelLimit),
		Reason:  truncateUTF16(reason, RoutExtModelSwitchErrorReasonLimit),
	}
}

// DecodeRoutExtModelSwitchErrorEvent mirrors modelSwitchErrorEvent:
// another type decodes to (nil, nil); invalid fields are an error.
func DecodeRoutExtModelSwitchErrorEvent(body json.RawMessage) (*RoutExtModelSwitchErrorEvent, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("Invalid model switch error event.")
	}
	var eventType string
	if err := json.Unmarshal(raw["type"], &eventType); err != nil || eventType != "model-switch-error" {
		return nil, nil
	}
	field := func(key string) (string, error) {
		var value string
		if err := json.Unmarshal(raw[key], &value); err != nil {
			return "", errInvalid("Invalid model switch error event.")
		}
		return value, nil
	}
	agentID, err := field("agentId")
	if err != nil {
		return nil, err
	}
	model, err := field("model")
	if err != nil {
		return nil, err
	}
	reason, err := field("reason")
	if err != nil {
		return nil, err
	}
	if !routExtIsIdentifier(agentID) || model == "" || utf16Len(model) > RoutExtModelSwitchErrorModelLimit ||
		reason == "" || utf16Len(reason) > RoutExtModelSwitchErrorReasonLimit {
		return nil, errInvalid("Invalid model switch error event.")
	}
	return &RoutExtModelSwitchErrorEvent{Type: "model-switch-error", AgentID: agentID, Model: model, Reason: reason}, nil
}

// --- library-folders-events-v1 (event-only; no emitter yet) -------------------

// RoutExtLibraryFoldersChangedEvent is the wire shape of the
// `library-folders-changed` event (no payload beyond the type).
type RoutExtLibraryFoldersChangedEvent struct {
	Type string `json:"type"`
}

// NewRoutExtLibraryFoldersChangedEvent builds the event map the
// bridge emitter broadcasts after a library-folder mutation.
func NewRoutExtLibraryFoldersChangedEvent() map[string]any {
	return map[string]any{"type": "library-folders-changed"}
}

// DecodeRoutExtLibraryFoldersEvent mirrors libraryFoldersEvent:
// another type decodes to (nil, nil).
func DecodeRoutExtLibraryFoldersEvent(body json.RawMessage) (*RoutExtLibraryFoldersChangedEvent, error) {
	var raw struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Type != "library-folders-changed" {
		return nil, nil
	}
	return &RoutExtLibraryFoldersChangedEvent{Type: "library-folders-changed"}, nil
}

// --- setting-link-markers-v1 (marker facts; no producer yet) ------------------

// RoutExtSettingLinkItemTypePrefix is SETTING_LINK_ITEM_TYPE_PREFIX
// (contracts setting-links.ts): a setting-link message carries
// itemType `setting-link:<id>`.
const RoutExtSettingLinkItemTypePrefix = "setting-link:"

// RoutExtSettingLinkScopes maps every known setting-link id to its
// scope ("app" | "agent"), mirroring SETTING_LINK_SCOPES.
var RoutExtSettingLinkScopes = routExtBuildSettingLinkScopes()

var routExtSettingLinkAppIDs = []string{
	"general.send-shortcut", "general.sort-chats", "general.agent-steps",
	"general.compact-message-actions", "general.external-links",
	"appearance.theme", "appearance.language", "appearance.interface-size",
	"appearance.interface-font", "appearance.code-font", "appearance.chat-color",
	"appearance.bubble-style", "appearance.chat-background", "appearance.logo-color",
	"notifications.desktop", "notifications.preview", "notifications.task-sound",
	"notifications.action-sounds",
	"voice.dictation", "voice.dictation-language", "voice.read-replies",
	"voice.speech-voice", "voice.speech-speed", "voice.talk-key",
	"voice.codex-live", "voice.server",
	"phones.devices",
	"app.launch-at-login", "app.restore-workspace", "app.fast-server-connection",
	"app.keep-awake", "app.keep-awake-on-battery",
	"island.show",
	"dock.show", "dock.agents",
	"computer-use.permissions",
	"updates.track", "updates.auto-install",
	"credits.explainer",
}

var routExtSettingLinkAgentIDs = []string{
	"agent.model", "agent.backup-models", "agent.chat-color",
	"agent.instructions", "agent.memories", "agent.skills", "agent.routines",
	"agent.notification-level", "agent.access", "agent.computer-use",
	"agent.local-scripts", "agent.folders", "agent.busy-message",
	"agent.browser-profile", "agent.new-chat", "agent.starts-new-chats",
	"agent.plan-card", "agent.builtin-memory",
}

func routExtBuildSettingLinkScopes() map[string]string {
	scopes := make(map[string]string, len(routExtSettingLinkAppIDs)+len(routExtSettingLinkAgentIDs))
	for _, id := range routExtSettingLinkAppIDs {
		scopes[id] = "app"
	}
	for _, id := range routExtSettingLinkAgentIDs {
		scopes[id] = "agent"
	}
	return scopes
}

// RoutExtIsSettingLinkID reports whether id is a known setting link.
func RoutExtIsSettingLinkID(id string) bool {
	_, ok := RoutExtSettingLinkScopes[id]
	return ok
}

// RoutExtSettingLinkScope returns the scope of a known setting link.
func RoutExtSettingLinkScope(id string) (string, bool) {
	scope, ok := RoutExtSettingLinkScopes[id]
	return scope, ok
}

// RoutExtSettingLinkItemType builds the item type for a known id.
func RoutExtSettingLinkItemType(id string) (string, bool) {
	if !RoutExtIsSettingLinkID(id) {
		return "", false
	}
	return RoutExtSettingLinkItemTypePrefix + id, true
}

// RoutExtIsSettingLinkMarker reports whether an item type carries
// the setting-link prefix — the Bun markerSupported visibility rule
// (prefix only; clients without the capability must not receive
// such messages).
func RoutExtIsSettingLinkMarker(itemType string) bool {
	return strings.HasPrefix(itemType, RoutExtSettingLinkItemTypePrefix)
}

// --- memory-changes-v1 (pure side-projection; no producer yet) ----------------

const routExtConversationWireBudget = 1000000

// RoutExtConversationMemoryChange is one per-message memory change
// (ipc-conversation-memory-changes.ts).
type RoutExtConversationMemoryChange struct {
	MemoryID     string  `json:"memoryId"`
	Action       string  `json:"action"`
	Text         string  `json:"text"`
	PreviousText *string `json:"previousText,omitempty"`
}

var routExtMemoryChangeActions = []string{"saved", "updated", "forgotten", "notChanged"}

// RoutExtIsConversationMemoryChanges validates a decoded
// memoryChanges value against the codec (at most 50 changes; memory
// id identifier; action enum; text/previousText bounded at 500
// UTF-16 units — INPUT_LIMITS.agentMemoryText).
func RoutExtIsConversationMemoryChanges(value any) bool {
	_, err := routExtDecodeMemoryChanges(value)
	return err == nil
}

func routExtDecodeMemoryChanges(value any) ([]RoutExtConversationMemoryChange, error) {
	list, ok := value.([]any)
	if !ok || len(list) > 50 {
		return nil, errInvalid("Invalid conversation memory changes.")
	}
	out := make([]RoutExtConversationMemoryChange, 0, len(list))
	for _, item := range list {
		change, err := routExtDecodeMemoryChange(item)
		if err != nil {
			return nil, err
		}
		out = append(out, change)
	}
	return out, nil
}

func routExtDecodeMemoryChange(value any) (RoutExtConversationMemoryChange, error) {
	record, ok := value.(map[string]any)
	if !ok {
		return RoutExtConversationMemoryChange{}, errInvalid("Invalid conversation memory changes.")
	}
	memoryID, _ := record["memoryId"].(string)
	action, _ := record["action"].(string)
	text, textOK := record["text"].(string)
	if !textOK {
		return RoutExtConversationMemoryChange{}, errInvalid("Invalid conversation memory changes.")
	}
	validAction := false
	for _, candidate := range routExtMemoryChangeActions {
		if candidate == action {
			validAction = true
			break
		}
	}
	if !routExtIsIdentifier(memoryID) || !validAction || utf16Len(text) > 500 {
		return RoutExtConversationMemoryChange{}, errInvalid("Invalid conversation memory changes.")
	}
	change := RoutExtConversationMemoryChange{MemoryID: memoryID, Action: action, Text: text}
	if previous, present := record["previousText"]; present {
		previousText, ok := previous.(string)
		if !ok || utf16Len(previousText) > 500 {
			return RoutExtConversationMemoryChange{}, errInvalid("Invalid conversation memory changes.")
		}
		change.PreviousText = &previousText
	}
	return change, nil
}

// RoutExtWithConversationMemoryChanges attaches validated
// memoryChanges from source messages to the projected messages by
// id, mirroring withConversationMemoryChanges (newest source first,
// first id wins, 1_000_000-char cumulative wire budget). Invalid
// source data is an error, never a silent drop — the coordinator
// wires this when a producer stamps memoryChanges on stored rows.
func RoutExtWithConversationMemoryChanges(projected, source map[string]any) (map[string]any, error) {
	if projected == nil || source == nil {
		return projected, nil
	}
	candidates, err := routExtMemoryChangeCandidates(source)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return projected, nil
	}
	lists := make(map[string]any)
	used := 0
	for _, cand := range candidates {
		if _, seen := lists[cand.id]; seen {
			continue
		}
		encoded, err := json.Marshal(cand.changes)
		if err != nil {
			return nil, err
		}
		if used+utf16Len(string(encoded)) > routExtConversationWireBudget {
			continue
		}
		lists[cand.id] = cand.changes
		used += utf16Len(string(encoded))
	}
	return routExtAttachByMessageID(projected, lists, "memoryChanges"), nil
}

type routExtProjectionCandidate struct {
	id      string
	changes []RoutExtConversationMemoryChange
}

func routExtMemoryChangeCandidates(source map[string]any) ([]routExtProjectionCandidate, error) {
	ordered := routExtSourceMessagesNewestFirst(source)
	out := make([]routExtProjectionCandidate, 0, len(ordered))
	for _, message := range ordered {
		raw, present := message["memoryChanges"]
		if !present {
			continue
		}
		changes, err := routExtDecodeMemoryChanges(raw)
		if err != nil {
			return nil, err
		}
		if id, ok := message["id"].(string); ok {
			out = append(out, routExtProjectionCandidate{id: id, changes: changes})
		}
	}
	return out, nil
}

// routExtSourceMessagesNewestFirst mirrors the Bun candidate order:
// source messages reversed, then source references values.
func routExtSourceMessagesNewestFirst(source map[string]any) []map[string]any {
	out := []map[string]any{}
	if messages, ok := source["messages"].([]any); ok {
		for i := len(messages) - 1; i >= 0; i-- {
			if message, ok := messages[i].(map[string]any); ok {
				out = append(out, message)
			}
		}
	}
	if references, ok := source["references"].(map[string]any); ok {
		for _, value := range references {
			if message, ok := value.(map[string]any); ok {
				out = append(out, message)
			}
		}
	}
	return out
}

func routExtAttachByMessageID(projected map[string]any, values map[string]any, key string) map[string]any {
	attach := func(message any) any {
		record, ok := message.(map[string]any)
		if !ok {
			return message
		}
		id, ok := record["id"].(string)
		if !ok {
			return message
		}
		value, ok := values[id]
		if !ok {
			return message
		}
		copied := make(map[string]any, len(record)+1)
		for k, v := range record {
			copied[k] = v
		}
		copied[key] = value
		return copied
	}
	result := make(map[string]any, len(projected))
	for k, v := range projected {
		result[k] = v
	}
	if messages, ok := result["messages"].([]any); ok {
		mapped := make([]any, len(messages))
		for i, message := range messages {
			mapped[i] = attach(message)
		}
		result["messages"] = mapped
	}
	if references, ok := result["references"].(map[string]any); ok {
		mapped := make(map[string]any, len(references))
		for id, value := range references {
			mapped[id] = attach(value)
		}
		result["references"] = mapped
	}
	return result
}

// --- video-generation-v1 (pure side-projection; no producer yet) --------------

// RoutExtVideoGenerationInfo is the per-message video generation
// fact (ipc-conversation-messages.ts VideoGenerationInfo).
type RoutExtVideoGenerationInfo struct {
	Prompt          *string  `json:"prompt,omitempty"`
	AspectRatio     string   `json:"aspectRatio"`
	DurationSeconds *float64 `json:"durationSeconds,omitempty"`
	Resolution      *string  `json:"resolution,omitempty"`
	Error           *string  `json:"error,omitempty"`
}

var routExtVideoAspectRatios = []string{"square", "portrait", "landscape"}

// RoutExtIsVideoGenerationInfo validates a decoded videoGeneration
// value against isVideoGenerationInfo.
func RoutExtIsVideoGenerationInfo(value any) bool {
	_, err := routExtDecodeVideoGeneration(value)
	return err == nil
}

func routExtDecodeVideoGeneration(value any) (RoutExtVideoGenerationInfo, error) {
	record, ok := value.(map[string]any)
	if !ok {
		return RoutExtVideoGenerationInfo{}, errInvalid("Invalid conversation video generation.")
	}
	info := RoutExtVideoGenerationInfo{}
	if prompt, present := record["prompt"]; present {
		text, ok := prompt.(string)
		if !ok {
			return info, errInvalid("Invalid conversation video generation.")
		}
		info.Prompt = &text
	}
	aspect, _ := record["aspectRatio"].(string)
	validAspect := false
	for _, candidate := range routExtVideoAspectRatios {
		if candidate == aspect {
			validAspect = true
			break
		}
	}
	if !validAspect {
		return info, errInvalid("Invalid conversation video generation.")
	}
	info.AspectRatio = aspect
	if duration, present := record["durationSeconds"]; present {
		number, ok := duration.(float64)
		if !ok || number <= 0 {
			return info, errInvalid("Invalid conversation video generation.")
		}
		info.DurationSeconds = &number
	}
	if resolution, present := record["resolution"]; present {
		text, ok := resolution.(string)
		if !ok || utf16Len(text) > 40 {
			return info, errInvalid("Invalid conversation video generation.")
		}
		info.Resolution = &text
	}
	if errText, present := record["error"]; present {
		text, ok := errText.(string)
		if !ok {
			return info, errInvalid("Invalid conversation video generation.")
		}
		info.Error = &text
	}
	return info, nil
}

// RoutExtWithConversationVideoGeneration attaches normalized
// videoGeneration facts from source messages to the projected
// messages by id, mirroring withConversationVideoGeneration
// (v1 shape: unknown keys dropped, absent optionals omitted,
// 1_000_000-char cumulative wire budget). Invalid source data is
// an error, never a silent drop.
func RoutExtWithConversationVideoGeneration(projected, source map[string]any) (map[string]any, error) {
	if projected == nil || source == nil {
		return projected, nil
	}
	ordered := routExtSourceMessagesNewestFirst(source)
	type candidate struct {
		id    string
		value RoutExtVideoGenerationInfo
	}
	candidates := make([]candidate, 0, len(ordered))
	for _, message := range ordered {
		raw, present := message["videoGeneration"]
		if !present {
			continue
		}
		info, err := routExtDecodeVideoGeneration(raw)
		if err != nil {
			return nil, err
		}
		if id, ok := message["id"].(string); ok {
			candidates = append(candidates, candidate{id: id, value: info})
		}
	}
	if len(candidates) == 0 {
		return projected, nil
	}
	values := make(map[string]any)
	used := 0
	for _, cand := range candidates {
		if _, seen := values[cand.id]; seen {
			continue
		}
		encoded, err := json.Marshal(cand.value)
		if err != nil {
			return nil, err
		}
		if used+utf16Len(string(encoded)) > routExtConversationWireBudget {
			continue
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return nil, err
		}
		values[cand.id] = decoded
		used += utf16Len(string(encoded))
	}
	return routExtAttachByMessageID(projected, values, "videoGeneration"), nil
}
