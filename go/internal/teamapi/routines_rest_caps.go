// Routine flows / flow-stop / recovery / run-command (lane
// routines_rest; fork pin 5221b9a222, contracts
// routine-{flows,flow-stop,recovery,results-whatsapp,run-command}-v1.ts).
//
//   - routine-flows-v1 (6 routes): canvas/positions/links over the
//     routines store's Bun-shaped flow tables
//     (internal/routines/routines_rest_store.go). The canvas joins the
//     agent's schedule + webhook routines, routines touching the agent
//     through links, recent runs, upcoming runs (7d/400) and the newest
//     run's steps, then applies Bun memberCanvas (hidden filter,
//     released-schedule filter, webhook url redaction for non-admins,
//     step clipping at 4000 UTF-16 units and the 1.5 MiB body-budget
//     shedding that ends in a 413). DEFERRED, documented: the handoff
//     sweep that executes flow steps (no Go producer sends a finished
//     agent's answer on to the next agents yet), so steps only reflect
//     rows already stored plus the stop path.
//   - routine-flow-stop-v1 (1 route): announced only with a Stopper
//     seam (the daemon's run canceller). Without one the route answers
//     the honest 400 and the capability stays unannounced.
//   - routine-recovery-v1 (3 admin routes): list/save/runs over the
//     routines store (schedule triggers) and the webhook store
//     (webhook triggers, secret returned on mint). Announced only with
//     both producers wired. A `channel` owner is the honest 404 (this
//     host has no channel routine store, like routines-once).
//     requestMessageId on runs has no Go column and is omitted (the
//     codec lists it optional).
//   - routine-run-command-v1 (1 admin route): the automation curl /
//     Invoke-RestMethod one-liner, built by the pure builder in
//     internal/routines from the injected automation root. Gates mirror
//     Bun: agent listed, routine listed, automation allowed for the
//     agent (own setting over host defaults); failures are the Bun 409.
//     Announced only with AutomationRoot set AND AutomationServer
//     true: this host has no automation HTTP server yet (the
//     url/token/headers files and the /run endpoint the command calls
//     are Bun automation-server.ts's), so until that lane lands the
//     route renders the command but the capability stays unannounced.
//   - routine-results-v1 is NOT re-registered here: the
//     workflow_producers lane already owns the producer
//     (workflow_producers_routines.go) behind
//     WithWorkflowProducerCapabilities.
//   - routine-results-whatsapp-v1: codec variant over the same three
//     routine-results routes (platforms += whatsapp). The existing
//     producer filters whatsapp connections out, so this lane declares
//     the def and the pure filter/validator below but announces NOTHING;
//     activation needs the coordinator to let the results producer
//     serve whatsapp when the peer claimed the variant (see the lane
//     report). The `routine-flows-changed` event likewise has no daemon
//     emitter yet: OnFlowsChanged is the seam the coordinator wires it
//     to.
//
// Manage gates: Bun requires per-agent "manage" level on the mutating
// flow routes. This host has no per-agent ACL on the dispatcher, so —
// following the rout_ext precedent — a remote non-admin peer is
// refused (403) on the mutating routes; canvas only requires a visible
// agent. Recovery and run-command are Admin routes (dispatcher-gated).
package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Capability names (pinned contracts).
const (
	RoutinesRestFlowsCapability            = "routine-flows-v1"
	RoutinesRestFlowStopCapability         = "routine-flow-stop-v1"
	RoutinesRestRecoveryCapability         = "routine-recovery-v1"
	RoutinesRestRunCommandCapability       = "routine-run-command-v1"
	RoutinesRestResultsWhatsAppCapability  = "routine-results-whatsapp-v1"
	routinesRestFlowsCanvasRoute           = "/v1/routine-flows/canvas"
	routinesRestFlowsSavePositionRoute     = "/v1/routine-flows/positions/save"
	routinesRestFlowsRemovePositionRoute   = "/v1/routine-flows/positions/remove"
	routinesRestFlowsConnectRoute          = "/v1/routine-flows/links/connect"
	routinesRestFlowsDisconnectRoute       = "/v1/routine-flows/links/disconnect"
	routinesRestFlowsUpdateLinkRoute       = "/v1/routine-flows/links/update"
	routinesRestFlowStopRoute              = "/v1/routine-flows/runs/stop"
	routinesRestRecoveryListRoute          = "/v1/admin/routine-recovery/routines/list"
	routinesRestRecoverySaveRoute          = "/v1/admin/routine-recovery/routines/save"
	routinesRestRecoveryRunsRoute          = "/v1/admin/routine-recovery/runs"
	routinesRestRunCommandRoute            = "/v1/admin/routines/run-command"
	routinesRestCanvasBodyBudget           = 1572864 // floor(2 MiB * 0.75)
	routinesRestStepTextLimit              = 4000
	routinesRestInstructionLimit           = 100000
	routinesRestCoordLimit                 = 1000000
	routinesRestRecentRunsLimit            = 10
	routinesRestRecoveryNameLimit          = 256
	routinesRestRecoveryRunInstructionLimi = 200000
)

// RoutinesRestRunStopper is the flow-stop producer seam: cancel the
// running turn/delivery behind one routine run (the daemon adapts its
// turns cancellation here). The runs row's status transition belongs
// to the stopper, like Bun's stopRoutineRun.
type RoutinesRestRunStopper interface {
	StopRoutineRun(ctx context.Context, agentID, routineID, runID string) error
}

// RoutinesRestWebhookStore is the webhook half of the recovery
// producer. *routines.WebhookStore satisfies it.
type RoutinesRestWebhookStore interface {
	ListWebhookRoutines(ctx context.Context, agentID string) ([]routines.WebhookRoutine, error)
	LoadWebhookRoutine(ctx context.Context, agentID, routineID string) (routines.WebhookRoutine, error)
	SaveWebhookRoutine(ctx context.Context, agentID, routineID string, input routines.WebhookSaveInput) (routines.WebhookRoutine, *string, error)
}

// RoutinesRestDeps is everything WithRoutinesRestCapabilities needs.
// Every producer is optional; a capability is announced only when its
// producer is complete (see the file header). Settings/Defaults feed
// the automation gate; OnFlowsChanged receives the agents touched by
// a successful flow mutation (the coordinator emits
// `routine-flows-changed` per agent).
type RoutinesRestDeps struct {
	Store          Store
	Settings       AgentPerAgentSettingsStore
	Defaults       *AgentDefaultsStore
	Flows          *routines.Store
	Recovery       *routines.Store
	Webhook        RoutinesRestWebhookStore
	Stopper        RoutinesRestRunStopper
	OnFlowsChanged func(agentIDs []string)
	AutomationRoot string
	// AutomationServer marks the automation HTTP surface (files +
	// /run endpoint) as live; required to announce run-command.
	AutomationServer   bool
	AutomationPlatform string // "" = runtime GOOS (windows → win32)
	AutomationAllowed  func(ctx context.Context, agentID string) (bool, error)
	Now                func() time.Time
}

// WithRoutinesRestCapabilities appends the routines_rest routes
// (idempotent: a pattern already present is not duplicated), ensures
// the manifest defs and announces each capability whose producer is
// complete. routine-results-whatsapp-v1 gets an unannounced def over
// the routine-results routes (owned by the workflow_producers attach).
// It returns the capability names it announced, for the daemon to log.
func (r *Router) WithRoutinesRestCapabilities(deps RoutinesRestDeps) []string {
	svc := &routinesRestService{deps: deps}
	flowRoutes := []Route{
		{Method: "POST", Pattern: routinesRestFlowsCanvasRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsCanvas},
		{Method: "POST", Pattern: routinesRestFlowsSavePositionRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsSavePosition},
		{Method: "POST", Pattern: routinesRestFlowsRemovePositionRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsRemovePosition},
		{Method: "POST", Pattern: routinesRestFlowsConnectRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsConnect},
		{Method: "POST", Pattern: routinesRestFlowsDisconnectRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsDisconnect},
		{Method: "POST", Pattern: routinesRestFlowsUpdateLinkRoute, Capability: RoutinesRestFlowsCapability, Handler: svc.flowsUpdateLink},
	}
	stopRoutes := []Route{
		{Method: "POST", Pattern: routinesRestFlowStopRoute, Capability: RoutinesRestFlowStopCapability, Handler: svc.flowStopRun},
	}
	recoveryRoutes := []Route{
		{Method: "POST", Pattern: routinesRestRecoveryListRoute, Capability: RoutinesRestRecoveryCapability, Admin: true, Handler: svc.recoveryList},
		{Method: "POST", Pattern: routinesRestRecoverySaveRoute, Capability: RoutinesRestRecoveryCapability, Admin: true, Handler: svc.recoverySave},
		{Method: "POST", Pattern: routinesRestRecoveryRunsRoute, Capability: RoutinesRestRecoveryCapability, Admin: true, Handler: svc.recoveryRuns},
	}
	runCommandRoutes := []Route{
		{Method: "POST", Pattern: routinesRestRunCommandRoute, Capability: RoutinesRestRunCommandCapability, Admin: true, Handler: svc.runCommand},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	known := map[string]bool{}
	for _, route := range r.routes {
		known[route.Method+" "+route.Pattern] = true
	}
	appendMissing := func(routes []Route) {
		for _, route := range routes {
			if !known[route.Method+" "+route.Pattern] {
				r.routes = append(r.routes, route)
				known[route.Method+" "+route.Pattern] = true
			}
		}
	}
	appendMissing(flowRoutes)
	appendMissing(stopRoutes)
	appendMissing(recoveryRoutes)
	appendMissing(runCommandRoutes)
	r.ensureCapabilityDefLocked(RoutinesRestFlowsCapability, routeRefsOf(flowRoutes))
	r.ensureCapabilityDefLocked(RoutinesRestFlowStopCapability, routeRefsOf(stopRoutes))
	r.ensureCapabilityDefLocked(RoutinesRestRecoveryCapability, routeRefsOf(recoveryRoutes))
	r.ensureCapabilityDefLocked(RoutinesRestRunCommandCapability, routeRefsOf(runCommandRoutes))
	// Declared, never announced here (see the header): the whatsapp
	// codec variant rides the routine-results routes.
	r.ensureCapabilityDefLocked(RoutinesRestResultsWhatsAppCapability, []RouteRef{
		{Method: "POST", Path: RoutineResultOptionsRoute},
		{Method: "POST", Path: RoutineResultDestinationRoute},
		{Method: "POST", Path: RoutineResultSetDestinationRoute},
	})
	announced := []string{}
	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
			announced = append(announced, name)
		}
	}
	announce(RoutinesRestFlowsCapability, deps.Flows != nil)
	announce(RoutinesRestFlowStopCapability, deps.Flows != nil && deps.Stopper != nil)
	announce(RoutinesRestRecoveryCapability, deps.Recovery != nil && deps.Webhook != nil)
	announce(RoutinesRestRunCommandCapability, deps.Recovery != nil && deps.AutomationRoot != "" && deps.AutomationServer)
	return announced
}

type routinesRestService struct {
	deps RoutinesRestDeps
}

func (s *routinesRestService) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

func (s *routinesRestService) changed(agentIDs []string) {
	if s.deps.OnFlowsChanged != nil && len(agentIDs) > 0 {
		s.deps.OnFlowsChanged(agentIDs)
	}
}

// routinesRestRequireVisibleAgent mirrors Bun requireVisible: hidden
// or unknown agents are the 404 `agent_not_found`. Existence goes
// through the routines store's ResolveOwner (the daemon wires the
// agents table check); with no store it refuses honestly.
func (s *routinesRestService) requireVisibleAgent(ctx context.Context, req Request, agentID string) error {
	if req.HiddenAgents[agentID] || s.deps.Flows == nil {
		return errAgentNotFound()
	}
	if _, err := s.deps.Flows.ResolveOwner(ctx, "agent", agentID); err != nil {
		return routineError(err)
	}
	return nil
}

func routinesRestRequireManage(req Request) error {
	if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		return errAdminRequired()
	}
	return nil
}

func routinesRestValidNodeKey(nodeKey string) bool {
	for _, prefix := range []string{"agent:", "routine:"} {
		if strings.HasPrefix(nodeKey, prefix) {
			rest := nodeKey[len(prefix):]
			return rest != "" && !strings.Contains(rest, ":") && utf16Len(rest) <= 128
		}
	}
	return false
}

func routinesRestNodeAgent(nodeKey string) string {
	if strings.HasPrefix(nodeKey, "agent:") {
		return nodeKey[len("agent:"):]
	}
	return ""
}

func routinesRestNodeRoutine(nodeKey string) string {
	if strings.HasPrefix(nodeKey, "routine:") {
		return nodeKey[len("routine:"):]
	}
	return ""
}

func routinesRestDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// routinesRestScheduleTriggerWire is the events-v1 schedule trigger
// ({kind:"schedule", schedule}) the flows canvas and recovery carry.
func routinesRestScheduleTriggerWire(schedule map[string]any) map[string]any {
	if schedule == nil {
		schedule = map[string]any{}
	}
	return map[string]any{"kind": "schedule", "schedule": schedule}
}

func routinesRestReleasedSchedule(schedule map[string]any) bool {
	// isReleasedRoutineSchedule: a valid schedule that is not `once`.
	return routines.ScheduleKind(schedule) != "once" && routines.ScheduleKind(schedule) != ""
}

// --- canvas wire shapes ------------------------------------------------------

type routinesRestRoutineInfoWire struct {
	ID          string         `json:"id"`
	AgentID     string         `json:"agentId"`
	Name        string         `json:"name"`
	Instruction string         `json:"instruction"`
	Active      bool           `json:"active"`
	Timezone    string         `json:"timezone"`
	Trigger     map[string]any `json:"trigger"`
	CreatedAt   string         `json:"createdAt"`
	UpdatedAt   string         `json:"updatedAt"`
	LimitPolicy *string        `json:"limitPolicy,omitempty"`
}

type routinesRestFlowRunWire struct {
	ID           string  `json:"id"`
	RoutineID    string  `json:"routineId"`
	TriggerID    *string `json:"triggerId"`
	Kind         string  `json:"kind"`
	ScheduledFor string  `json:"scheduledFor"`
	RoutineName  string  `json:"routineName"`
	Instruction  string  `json:"instruction"`
	Status       string  `json:"status"`
	Error        *string `json:"error"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
	AgentID      string  `json:"agentId"`
	DeliveryID   *string `json:"deliveryId"`
}

func routinesRestFlowRunStatus(status *string) string {
	switch routinesRestDeref(status) {
	case "queued", "running", "needs-attention", "succeeded", "failed", "interrupted", "cancelled":
		return *status
	default:
		return "failed"
	}
}

func makeRoutinesRestFlowRunWire(run routines.RoutineRun, instructionLimit int) routinesRestFlowRunWire {
	kind := routinesRestDeref(run.Kind)
	if kind != "scheduled" && kind != "manual" {
		kind = "manual"
	}
	scheduledFor := routinesRestDeref(run.ScheduledFor)
	if scheduledFor == "" {
		scheduledFor = routinesRestDeref(run.CreatedAt)
	}
	var errText *string
	if run.Error != nil {
		clipped := truncateUTF16(*run.Error, routinesRestInstructionLimit)
		errText = &clipped
	}
	return routinesRestFlowRunWire{
		ID: routinesRestDeref(ptrID(run.ID)), RoutineID: routinesRestDeref(run.RoutineID),
		TriggerID: run.TriggerID, Kind: kind,
		ScheduledFor: truncateUTF16(scheduledFor, 64),
		RoutineName:  truncateUTF16(routinesRestDeref(run.RoutineName), 256),
		Instruction:  truncateUTF16(routinesRestDeref(run.Instruction), instructionLimit),
		Status:       routinesRestFlowRunStatus(run.Status), Error: errText,
		CreatedAt: truncateUTF16(routinesRestDeref(run.CreatedAt), 64),
		UpdatedAt: truncateUTF16(routinesRestDeref(run.UpdatedAt), 64),
		AgentID:   routinesRestDeref(run.AgentID), DeliveryID: run.DeliveryID,
	}
}

func ptrID(id string) *string { return &id }

type routinesRestCanvasEntryWire struct {
	Routine    routinesRestRoutineInfoWire `json:"routine"`
	RecentRuns []routinesRestFlowRunWire   `json:"recentRuns"`
	Upcoming   []string                    `json:"upcomingRuns"`
	Steps      []routines.FlowStep         `json:"steps"`
}

type routinesRestCanvasWire struct {
	AgentID        string                        `json:"agentId"`
	Routines       []routinesRestCanvasEntryWire `json:"routines"`
	Links          []routines.FlowLink           `json:"links"`
	Positions      []routines.FlowPosition       `json:"positions"`
	PlacedAgentIDs []string                      `json:"placedAgentIds"`
}

// routinesRestCanvasRoutine is the normalized routine the canvas and
// recovery builders share (schedule or webhook backed).
type routinesRestCanvasRoutine struct {
	ID, AgentID, Name, Instruction, Timezone string
	Active                                   bool
	Trigger                                  map[string]any
	Schedule                                 map[string]any // non-nil for schedule kind
	Kind                                     string         // "schedule" | "webhook"
	LimitPolicy, MissedPolicy                *string
	CreatedAt, UpdatedAt                     *string
}

func routinesRestFromScheduleRoutine(routine routines.Routine) routinesRestCanvasRoutine {
	agentID := routinesRestDeref(routine.AgentID)
	if agentID == "" {
		agentID = routinesRestDeref(routine.BotID)
	}
	return routinesRestCanvasRoutine{
		ID: routine.ID, AgentID: agentID, Name: routine.Name, Instruction: routine.Instruction,
		Active: routine.Active, Timezone: routine.Timezone,
		Trigger:      routinesRestScheduleTriggerWire(routine.Trigger.Schedule),
		Schedule:     routine.Trigger.Schedule,
		Kind:         "schedule",
		LimitPolicy:  routine.LimitPolicy,
		MissedPolicy: routine.MissedPolicy,
		CreatedAt:    routine.CreatedAt,
		UpdatedAt:    routine.UpdatedAt,
	}
}

func routinesRestFromWebhookRoutine(routine routines.WebhookRoutine) routinesRestCanvasRoutine {
	return routinesRestCanvasRoutine{
		ID: routine.ID, AgentID: routine.AgentID, Name: routine.Name, Instruction: routine.Instruction,
		Active: routine.Active, Timezone: routine.Timezone,
		Trigger:      routine.TriggerWire(),
		Kind:         "webhook",
		LimitPolicy:  routine.LimitPolicy,
		MissedPolicy: routine.MissedPolicy,
		CreatedAt:    routine.CreatedAt,
		UpdatedAt:    routine.UpdatedAt,
	}
}

func (c routinesRestCanvasRoutine) infoWire() routinesRestRoutineInfoWire {
	return routinesRestRoutineInfoWire{
		ID: c.ID, AgentID: c.AgentID,
		Name: truncateUTF16(c.Name, 256), Instruction: truncateUTF16(c.Instruction, routinesRestInstructionLimit),
		Active: c.Active, Timezone: truncateUTF16(c.Timezone, 128), Trigger: c.Trigger,
		CreatedAt:   truncateUTF16(routinesRestDeref(c.CreatedAt), 64),
		UpdatedAt:   truncateUTF16(routinesRestDeref(c.UpdatedAt), 64),
		LimitPolicy: c.LimitPolicy,
	}
}

func (c routinesRestCanvasRoutine) shown(hidden map[string]bool) bool {
	if c.Kind == "schedule" && !routinesRestReleasedSchedule(c.Schedule) {
		return false
	}
	return !hidden[c.AgentID]
}

// flowsCanvas serves POST /v1/routine-flows/canvas {agentId} -> canvas.
func (s *routinesRestService) flowsCanvas(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	if err := s.requireVisibleAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	own, err := s.flowCanvasRoutines(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	ownIDs := map[string]bool{}
	for _, routine := range own {
		ownIDs[routine.ID] = true
	}
	touching, err := s.deps.Flows.FlowRoutineIDsTouching(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	all := append([]routinesRestCanvasRoutine{}, own...)
	for _, routineID := range touching {
		if ownIDs[routineID] {
			continue
		}
		routine, found, err := s.flowLoadCanvasRoutine(ctx, routineID)
		if err != nil {
			return Result{}, err
		}
		if found {
			all = append(all, routine)
		}
	}
	allIDs := make([]string, 0, len(all))
	for _, routine := range all {
		allIDs = append(allIDs, routine.ID)
	}
	links, err := s.deps.Flows.FlowLinksForRoutines(ctx, allIDs)
	if err != nil {
		return Result{}, err
	}
	positions, err := s.deps.Flows.FlowPositions(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	placed := []string{}
	for _, position := range positions {
		if id := routinesRestNodeAgent(position.NodeKey); id != "" {
			placed = append(placed, id)
		}
	}
	// Bun memberCanvas visibility.
	visible := map[string]bool{}
	for _, routine := range all {
		if !routine.shown(req.HiddenAgents) {
			continue
		}
		blocked := false
		for _, link := range links {
			if link.RoutineID == routine.ID && (req.HiddenAgents[link.FromAgentID] || req.HiddenAgents[link.ToAgentID]) {
				blocked = true
				break
			}
		}
		if !blocked {
			visible[routine.ID] = true
		}
	}
	admin := routExtPeerAdmin(req)
	entries := []routinesRestCanvasEntryWire{}
	now := s.now()
	for _, routine := range all {
		if !visible[routine.ID] {
			continue
		}
		entry, err := s.flowCanvasEntry(ctx, routine, now, admin)
		if err != nil {
			return Result{}, err
		}
		entries = append(entries, entry)
	}
	visibleLinks := []routines.FlowLink{}
	for _, link := range links {
		if visible[link.RoutineID] {
			visibleLinks = append(visibleLinks, link)
		}
	}
	visiblePositions := []routines.FlowPosition{}
	for _, position := range positions {
		if rid := routinesRestNodeRoutine(position.NodeKey); rid != "" {
			if visible[rid] {
				visiblePositions = append(visiblePositions, position)
			}
		} else if !req.HiddenAgents[routinesRestNodeAgent(position.NodeKey)] {
			visiblePositions = append(visiblePositions, position)
		}
	}
	placedVisible := []string{}
	for _, id := range placed {
		if !req.HiddenAgents[id] {
			placedVisible = append(placedVisible, id)
		}
	}
	canvas := routinesRestCanvasWire{
		AgentID: agentID, Routines: entries, Links: visibleLinks,
		Positions: visiblePositions, PlacedAgentIDs: placedVisible,
	}
	if err := routinesRestShedCanvas(&canvas); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: canvas}, nil
}

// flowCanvasRoutines lists the agent's own canvas routines (schedule
// first, then webhook when wired).
func (s *routinesRestService) flowCanvasRoutines(ctx context.Context, agentID string) ([]routinesRestCanvasRoutine, error) {
	found, err := s.deps.Flows.ListRoutines(ctx, agentID)
	if err != nil {
		return nil, routineError(err)
	}
	out := make([]routinesRestCanvasRoutine, 0, len(found))
	for _, routine := range found {
		out = append(out, routinesRestFromScheduleRoutine(routine))
	}
	if s.deps.Webhook != nil {
		webhooks, err := s.deps.Webhook.ListWebhookRoutines(ctx, agentID)
		if err != nil {
			return nil, err
		}
		for _, routine := range webhooks {
			out = append(out, routinesRestFromWebhookRoutine(routine))
		}
	}
	return out, nil
}

func (s *routinesRestService) flowLoadCanvasRoutine(ctx context.Context, routineID string) (routinesRestCanvasRoutine, bool, error) {
	owner, found, err := s.deps.Flows.FlowRoutineOwner(ctx, routineID)
	if err != nil || !found {
		return routinesRestCanvasRoutine{}, false, err
	}
	if routine, err := s.deps.Flows.LoadRoutine(ctx, owner, routineID); err == nil {
		return routinesRestFromScheduleRoutine(routine), true, nil
	} else if !routines.IsNotFound(err) {
		return routinesRestCanvasRoutine{}, false, err
	}
	if s.deps.Webhook != nil {
		if routine, err := s.deps.Webhook.LoadWebhookRoutine(ctx, owner, routineID); err == nil {
			return routinesRestFromWebhookRoutine(routine), true, nil
		} else if !routines.IsNotFound(err) {
			return routinesRestCanvasRoutine{}, false, err
		}
	}
	return routinesRestCanvasRoutine{}, false, nil
}

func (s *routinesRestService) flowCanvasEntry(ctx context.Context, routine routinesRestCanvasRoutine, now time.Time, admin bool) (routinesRestCanvasEntryWire, error) {
	info := routine.infoWire()
	if routine.Kind == "webhook" && !admin {
		trigger := map[string]any{}
		for key, value := range routine.Trigger {
			trigger[key] = value
		}
		trigger["url"] = nil
		info.Trigger = trigger
	}
	runs, err := s.deps.Flows.ListRuns(ctx, routine.AgentID, routine.ID, routinesRestRecentRunsLimit)
	if err != nil {
		return routinesRestCanvasEntryWire{}, routineError(err)
	}
	recent := make([]routinesRestFlowRunWire, 0, len(runs))
	for _, run := range runs {
		recent = append(recent, makeRoutinesRestFlowRunWire(run, routinesRestInstructionLimit))
	}
	var upcoming []string
	if routine.Kind == "schedule" {
		upcoming = routines.FlowUpcomingRuns(routines.Routine{
			Active: routine.Active, Timezone: routine.Timezone,
			Trigger: routines.Trigger{Schedule: routine.Schedule},
		}, now)
	} else {
		upcoming = []string{}
	}
	steps := []routines.FlowStep{}
	if len(runs) > 0 {
		found, err := s.deps.Flows.FlowStepsForRun(ctx, runs[0].ID)
		if err != nil {
			return routinesRestCanvasEntryWire{}, err
		}
		steps = found
	}
	for i := range steps {
		steps[i].Input = truncateUTF16(steps[i].Input, routinesRestStepTextLimit)
		if steps[i].Output != nil {
			clipped := truncateUTF16(*steps[i].Output, routinesRestStepTextLimit)
			steps[i].Output = &clipped
		}
		if steps[i].Error != nil {
			clipped := truncateUTF16(*steps[i].Error, routinesRestStepTextLimit)
			steps[i].Error = &clipped
		}
	}
	return routinesRestCanvasEntryWire{
		Routine: info, RecentRuns: recent, Upcoming: upcoming, Steps: steps,
	}, nil
}

// routinesRestShedCanvas mirrors Bun memberCanvas's body-budget
// shedding: blank step texts oldest-first, then run texts (keeping the
// newest run's), then a 413 when still over budget.
func routinesRestShedCanvas(canvas *routinesRestCanvasWire) error {
	size := func() int {
		encoded, _ := json.Marshal(canvas)
		return len(encoded)
	}
	bytes := size()
	if bytes <= routinesRestCanvasBodyBudget {
		return nil
	}
	order := make([]int, len(canvas.Routines))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		left, right := "", ""
		if len(canvas.Routines[order[a]].RecentRuns) > 0 {
			left = canvas.Routines[order[a]].RecentRuns[0].CreatedAt
		}
		if len(canvas.Routines[order[b]].RecentRuns) > 0 {
			right = canvas.Routines[order[b]].RecentRuns[0].CreatedAt
		}
		return left < right
	})
	for _, i := range order {
		if bytes <= routinesRestCanvasBodyBudget {
			break
		}
		for j := range canvas.Routines[i].Steps {
			canvas.Routines[i].Steps[j].Input = ""
			canvas.Routines[i].Steps[j].Output = nil
			canvas.Routines[i].Steps[j].Error = nil
		}
		bytes = size()
	}
	for _, i := range order {
		if bytes <= routinesRestCanvasBodyBudget {
			break
		}
		for j := range canvas.Routines[i].RecentRuns {
			if j == 0 {
				continue
			}
			canvas.Routines[i].RecentRuns[j].Instruction = ""
			canvas.Routines[i].RecentRuns[j].Error = nil
		}
		bytes = size()
	}
	if bytes > routinesRestCanvasBodyBudget {
		return &Error{Code: "too_large", Message: "routine canvas is too large", Status: http.StatusRequestEntityTooLarge}
	}
	return nil
}

// requireVisibleFlowAgents mirrors requireVisibleFlow: a missing ref
// or a hidden touched agent is the 404 `agent_not_found`; the manage
// gate is applied by the caller.
func (s *routinesRestService) flowAgentsVisible(req Request, agents []string, found bool) error {
	if !found {
		return errAgentNotFound()
	}
	for _, agentID := range agents {
		if req.HiddenAgents[agentID] {
			return errAgentNotFound()
		}
	}
	return nil
}

func (s *routinesRestService) flowsSavePosition(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"agentId", "nodeKey", "x", "y"}, nil)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	nodeKey, err := decodeStringField(raw, "nodeKey")
	if err != nil {
		return Result{}, err
	}
	if !routinesRestValidNodeKey(nodeKey) {
		return Result{}, errInvalid("invalid routine flow node")
	}
	x, err := routinesRestCoordinate(raw["x"])
	if err != nil {
		return Result{}, err
	}
	y, err := routinesRestCoordinate(raw["y"])
	if err != nil {
		return Result{}, err
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	if err := s.requireVisibleNode(ctx, req, agentID, nodeKey); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	if err := s.deps.Flows.FlowSavePosition(ctx, agentID, nodeKey, x, y); err != nil {
		return Result{}, err
	}
	s.changed([]string{agentID})
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func routinesRestCoordinate(encoded json.RawMessage) (float64, error) {
	var value float64
	if err := json.Unmarshal(encoded, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > routinesRestCoordLimit {
		return 0, errInvalid("invalid routine flow coordinate")
	}
	return value, nil
}

func (s *routinesRestService) flowsRemovePosition(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"agentId", "nodeKey"}, nil)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	nodeKey, err := decodeStringField(raw, "nodeKey")
	if err != nil {
		return Result{}, err
	}
	if !routinesRestValidNodeKey(nodeKey) {
		return Result{}, errInvalid("invalid routine flow node")
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	if err := s.requireVisibleNode(ctx, req, agentID, nodeKey); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	if err := s.deps.Flows.FlowRemovePosition(ctx, agentID, nodeKey); err != nil {
		return Result{}, err
	}
	s.changed([]string{agentID})
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *routinesRestService) requireVisibleNode(ctx context.Context, req Request, agentID, nodeKey string) error {
	if err := s.requireVisibleAgent(ctx, req, agentID); err != nil {
		return err
	}
	if nodeAgent := routinesRestNodeAgent(nodeKey); nodeAgent != "" {
		if err := s.requireVisibleAgent(ctx, req, nodeAgent); err != nil {
			return err
		}
	}
	if routineID := routinesRestNodeRoutine(nodeKey); routineID != "" {
		agents, found, err := s.deps.Flows.FlowAgentsOfRoutine(ctx, routineID)
		if err != nil {
			return err
		}
		if err := s.flowAgentsVisible(req, agents, found); err != nil {
			return err
		}
	}
	return nil
}

func (s *routinesRestService) flowsConnect(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"routineId", "fromAgentId", "toAgentId"}, []string{"instruction"})
	if err != nil {
		return Result{}, err
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	fromAgentID, err := decodeStringField(raw, "fromAgentId")
	if err != nil {
		return Result{}, err
	}
	toAgentID, err := decodeStringField(raw, "toAgentId")
	if err != nil {
		return Result{}, err
	}
	var instruction *string
	if encoded, ok := raw["instruction"]; ok && string(encoded) != "null" {
		var text string
		if err := json.Unmarshal(encoded, &text); err != nil || utf16Len(text) > routinesRestInstructionLimit {
			return Result{}, errInvalid("invalid routine flow link")
		}
		instruction = &text
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	if err := s.requireVisibleAgent(ctx, req, fromAgentID); err != nil {
		return Result{}, err
	}
	if err := s.requireVisibleAgent(ctx, req, toAgentID); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	owner, found, err := s.deps.Flows.FlowRoutineOwner(ctx, routineID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errAgentNotFound()
	}
	// Bun connect 400s (routineGone) when the routine cannot be loaded
	// (once/triggerless rows have no canvas routine shape).
	if _, loadFound, err := s.flowLoadCanvasRoutine(ctx, routineID); err != nil {
		return Result{}, err
	} else if !loadFound {
		return Result{}, errInvalid("routine not found")
	}
	link, err := s.deps.Flows.FlowCreateLink(ctx, owner, routineID, fromAgentID, toAgentID, instruction)
	if err != nil {
		return Result{}, routineError(err)
	}
	agents, _, _ := s.deps.Flows.FlowAgentsOfRoutine(ctx, routineID)
	s.changed(agents)
	return Result{Status: http.StatusOK, Body: link}, nil
}

func (s *routinesRestService) flowsDisconnect(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"linkId"}, nil)
	if err != nil {
		return Result{}, err
	}
	linkID, err := decodeStringField(raw, "linkId")
	if err != nil {
		return Result{}, err
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	agents, found, err := s.deps.Flows.FlowAgentsOfLink(ctx, linkID)
	if err != nil {
		return Result{}, err
	}
	if err := s.flowAgentsVisible(req, agents, found); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	if _, err := s.deps.Flows.FlowDeleteLink(ctx, linkID); err != nil {
		return Result{}, routineError(err)
	}
	s.changed(agents)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *routinesRestService) flowsUpdateLink(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"linkId", "instruction"}, nil)
	if err != nil {
		return Result{}, err
	}
	linkID, err := decodeStringField(raw, "linkId")
	if err != nil {
		return Result{}, err
	}
	var instruction string
	if err := json.Unmarshal(raw["instruction"], &instruction); err != nil || utf16Len(instruction) > routinesRestInstructionLimit {
		return Result{}, errInvalid("invalid routine flow link")
	}
	if s.deps.Flows == nil {
		return Result{}, errUnsupported("This server does not support routine flows. Update OpenBot on the computer that runs it.")
	}
	agents, found, err := s.deps.Flows.FlowAgentsOfLink(ctx, linkID)
	if err != nil {
		return Result{}, err
	}
	if err := s.flowAgentsVisible(req, agents, found); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	link, err := s.deps.Flows.FlowUpdateLinkInstruction(ctx, linkID, instruction)
	if err != nil {
		return Result{}, routineError(err)
	}
	s.changed(agents)
	return Result{Status: http.StatusOK, Body: link}, nil
}

// flowStopRun serves POST /v1/routine-flows/runs/stop {routineId, runId}.
func (s *routinesRestService) flowStopRun(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"routineId", "runId"}, nil)
	if err != nil {
		return Result{}, err
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	runID, err := decodeStringField(raw, "runId")
	if err != nil {
		return Result{}, err
	}
	if s.deps.Flows == nil || s.deps.Stopper == nil {
		return Result{}, errUnsupported("routine flow stop unsupported")
	}
	agents, found, err := s.deps.Flows.FlowAgentsOfRun(ctx, runID)
	if err != nil {
		return Result{}, err
	}
	if err := s.flowAgentsVisible(req, agents, found); err != nil {
		return Result{}, err
	}
	if err := routinesRestRequireManage(req); err != nil {
		return Result{}, err
	}
	run, err := s.deps.Flows.LoadRun(ctx, runID)
	if err != nil {
		if routines.IsNotFound(err) {
			return Result{}, errInvalid("routine run not found")
		}
		return Result{}, err
	}
	if routinesRestDeref(run.RoutineID) != routineID {
		return Result{}, errInvalid("routine run not found")
	}
	owner := routinesRestDeref(run.AgentID)
	if err := s.deps.Stopper.StopRoutineRun(ctx, owner, routineID, runID); err != nil {
		return Result{}, routineError(err)
	}
	links, err := s.deps.Flows.FlowLinksForRoutines(ctx, []string{routineID})
	if err != nil {
		return Result{}, err
	}
	if _, err := s.deps.Flows.FlowStopSteps(ctx, run, owner, links); err != nil {
		return Result{}, err
	}
	routineAgents, _, _ := s.deps.Flows.FlowAgentsOfRoutine(ctx, routineID)
	s.changed(routineAgents)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// --- recovery ----------------------------------------------------------------

type routinesRestRecoveryRoutineWire struct {
	ID           string         `json:"id"`
	Owner        map[string]any `json:"owner"`
	Name         string         `json:"name"`
	Instruction  string         `json:"instruction"`
	Active       bool           `json:"active"`
	Timezone     string         `json:"timezone"`
	Trigger      map[string]any `json:"trigger"`
	CreatedAt    string         `json:"createdAt"`
	UpdatedAt    string         `json:"updatedAt"`
	LimitPolicy  *string        `json:"limitPolicy,omitempty"`
	MissedPolicy *string        `json:"missedPolicy,omitempty"`
}

func routinesRestRecoveryWire(routine routinesRestCanvasRoutine) routinesRestRecoveryRoutineWire {
	wire := routinesRestRecoveryRoutineWire{
		ID: routine.ID, Owner: map[string]any{"kind": "agent", "id": routine.AgentID},
		Name:        truncateUTF16(routine.Name, 256),
		Instruction: truncateUTF16(routine.Instruction, routinesRestInstructionLimit),
		Active:      routine.Active, Timezone: truncateUTF16(routine.Timezone, 128),
		Trigger:   routine.Trigger,
		CreatedAt: truncateUTF16(routinesRestDeref(routine.CreatedAt), 64),
		UpdatedAt: truncateUTF16(routinesRestDeref(routine.UpdatedAt), 64),
	}
	if routine.LimitPolicy != nil && (*routine.LimitPolicy == "wait" || *routine.LimitPolicy == "skip") {
		wire.LimitPolicy = routine.LimitPolicy
	}
	if routine.MissedPolicy != nil && (*routine.MissedPolicy == "skip" || *routine.MissedPolicy == "run-once") {
		wire.MissedPolicy = routine.MissedPolicy
	}
	return wire
}

type routinesRestRecoveryRunWire struct {
	ID           string           `json:"id"`
	RoutineID    string           `json:"routineId"`
	TriggerID    *string          `json:"triggerId"`
	Kind         string           `json:"kind"`
	ScheduledFor string           `json:"scheduledFor"`
	RoutineName  string           `json:"routineName"`
	Instruction  string           `json:"instruction"`
	Status       string           `json:"status"`
	Error        *string          `json:"error"`
	CreatedAt    string           `json:"createdAt"`
	UpdatedAt    string           `json:"updatedAt"`
	Source       *string          `json:"source,omitempty"`
	Missed       *routines.Missed `json:"missed,omitempty"`
	DeliveryID   *string          `json:"deliveryId"`
}

func makeRoutinesRestRecoveryRunWire(run routines.RoutineRun) routinesRestRecoveryRunWire {
	flow := makeRoutinesRestFlowRunWire(run, routinesRestRecoveryRunInstructionLimi)
	wire := routinesRestRecoveryRunWire{
		ID: flow.ID, RoutineID: flow.RoutineID, TriggerID: flow.TriggerID, Kind: flow.Kind,
		ScheduledFor: flow.ScheduledFor, RoutineName: flow.RoutineName, Instruction: flow.Instruction,
		Status: flow.Status, Error: flow.Error, CreatedAt: flow.CreatedAt, UpdatedAt: flow.UpdatedAt,
		Missed: run.Missed, DeliveryID: flow.DeliveryID,
	}
	if run.Source != nil {
		switch *run.Source {
		case "test", "script", "webhook":
			wire.Source = run.Source
		}
	}
	return wire
}

func (s *routinesRestService) recoveryOwner(ctx context.Context, raw map[string]json.RawMessage) (string, error) {
	owner, err := decodeOnceOwner(raw)
	if err != nil {
		return "", err
	}
	if s.deps.Recovery == nil {
		return "", errUnsupported("This connection cannot show why a routine is paused.")
	}
	resolved, err := s.deps.Recovery.ResolveOwner(ctx, owner.Kind, owner.ID)
	if err != nil {
		return "", routineError(err)
	}
	return resolved.ID, nil
}

// recoveryList serves POST /v1/admin/routine-recovery/routines/list.
func (s *routinesRestService) recoveryList(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"owner"}, nil)
	if err != nil {
		return Result{}, err
	}
	agentID, err := s.recoveryOwner(ctx, raw)
	if err != nil {
		return Result{}, err
	}
	if s.deps.Webhook == nil || s.deps.Flows == nil {
		return Result{}, errUnsupported("This connection cannot show why a routine is paused.")
	}
	routinesFound, err := s.flowCanvasRoutines(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	out := []routinesRestRecoveryRoutineWire{}
	for _, routine := range routinesFound {
		if !routine.shown(nil) {
			continue
		}
		out = append(out, routinesRestRecoveryWire(routine))
		if len(out) >= 10000 {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: out}, nil
}

func routinesRestOptionalPolicy(raw map[string]json.RawMessage, key string, allowed ...string) (*string, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " is invalid")
	}
	for _, candidate := range allowed {
		if value == candidate {
			return &value, nil
		}
	}
	return nil, errInvalid(key + " is invalid")
}

func routinesRestRequiredText(raw map[string]json.RawMessage, key string, limit int) (string, error) {
	// Free text (name/instruction/timezone), not an identifier:
	// decodeStringField's no-whitespace rule does not apply here.
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	if strings.TrimSpace(value) == "" || utf16Len(value) > limit {
		return "", errInvalid(key + " is invalid")
	}
	return value, nil
}

// recoverySave serves POST /v1/admin/routine-recovery/routines/save.
func (s *routinesRestService) recoverySave(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body,
		[]string{"owner", "name", "instruction", "active", "timezone", "trigger"},
		[]string{"id", "limitPolicy", "missedPolicy"})
	if err != nil {
		return Result{}, err
	}
	agentID, err := s.recoveryOwner(ctx, raw)
	if err != nil {
		return Result{}, err
	}
	if s.deps.Webhook == nil {
		return Result{}, errUnsupported("This connection cannot show why a routine is paused.")
	}
	name, err := routinesRestRequiredText(raw, "name", routinesRestRecoveryNameLimit)
	if err != nil {
		return Result{}, err
	}
	instruction, err := routinesRestRequiredText(raw, "instruction", routinesRestInstructionLimit)
	if err != nil {
		return Result{}, err
	}
	timezone, err := routinesRestRequiredText(raw, "timezone", 128)
	if err != nil {
		return Result{}, err
	}
	active, err := decodeBoolField(raw, "active")
	if err != nil {
		return Result{}, err
	}
	routineID := ""
	if _, ok := raw["id"]; ok {
		routineID, err = decodeStringField(raw, "id")
		if err != nil {
			return Result{}, err
		}
	}
	limitPolicy, err := routinesRestOptionalPolicy(raw, "limitPolicy", "wait", "skip")
	if err != nil {
		return Result{}, err
	}
	missedPolicy, err := routinesRestOptionalPolicy(raw, "missedPolicy", "skip", "run-once")
	if err != nil {
		return Result{}, err
	}
	var trigger map[string]json.RawMessage
	if err := json.Unmarshal(raw["trigger"], &trigger); err != nil {
		return Result{}, errInvalid("trigger is invalid")
	}
	kind, err := decodeStringField(trigger, "kind")
	if err != nil {
		return Result{}, err
	}
	switch kind {
	case "schedule":
		if len(trigger) != 2 {
			return Result{}, errInvalid("trigger is invalid")
		}
		scheduleRaw, ok := trigger["schedule"]
		if !ok {
			return Result{}, errInvalid("trigger.schedule is required")
		}
		schedule, err := routines.DecodeSchedule(scheduleRaw)
		if err != nil || !routinesRestReleasedSchedule(schedule) {
			return Result{}, errInvalid("trigger.schedule is invalid")
		}
		saved, err := s.deps.Recovery.SaveRoutine(ctx, agentID, routineID, routines.RoutineInput{
			Name: &name, Instruction: &instruction, Active: &active, Timezone: &timezone,
			Schedule: scheduleRaw, LimitPolicy: limitPolicy, MissedPolicy: missedPolicy,
		})
		if err != nil {
			return Result{}, routineError(err)
		}
		wire := routinesRestRecoveryWire(routinesRestFromScheduleRoutine(saved))
		return Result{Status: http.StatusOK, Body: map[string]any{"routine": wire, "secret": nil}}, nil
	case "webhook":
		if len(trigger) > 3 {
			return Result{}, errInvalid("trigger is invalid")
		}
		eventRaw, hasEvent := trigger["eventType"]
		filtersRaw, hasFilters := trigger["filters"]
		if !hasEvent || !hasFilters {
			return Result{}, errInvalid("trigger is invalid")
		}
		var eventType *string
		if string(eventRaw) != "null" {
			var text string
			if err := json.Unmarshal(eventRaw, &text); err != nil {
				return Result{}, errInvalid("trigger.eventType is invalid")
			}
			eventType = &text
		}
		var filters []routines.WebhookFilter
		if err := json.Unmarshal(filtersRaw, &filters); err != nil || filters == nil {
			return Result{}, errInvalid("trigger.filters is invalid")
		}
		saved, secret, err := s.deps.Webhook.SaveWebhookRoutine(ctx, agentID, routineID, routines.WebhookSaveInput{
			Name: &name, Instruction: &instruction, Active: &active, Timezone: &timezone,
			EventType: eventType, Filters: filters, LimitPolicy: limitPolicy, MissedPolicy: missedPolicy,
		})
		if err != nil {
			return Result{}, routineError(err)
		}
		wire := routinesRestRecoveryWire(routinesRestFromWebhookRoutine(saved))
		return Result{Status: http.StatusOK, Body: map[string]any{"routine": wire, "secret": routinesRestSecretValue(secret)}}, nil
	default:
		return Result{}, errInvalid("trigger.kind is invalid")
	}
}

func routinesRestSecretValue(secret *string) any {
	if secret == nil {
		return nil
	}
	return *secret
}

// recoveryRuns serves POST /v1/admin/routine-recovery/runs.
func (s *routinesRestService) recoveryRuns(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeTurnBody(req.Body, []string{"owner", "routineId"}, []string{"limit"})
	if err != nil {
		return Result{}, err
	}
	agentID, err := s.recoveryOwner(ctx, raw)
	if err != nil {
		return Result{}, err
	}
	if s.deps.Webhook == nil {
		return Result{}, errUnsupported("This connection cannot show why a routine is paused.")
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	limit := 100
	if _, ok := raw["limit"]; ok {
		value, err := decodeCountField(raw, "limit")
		if err != nil || value < 1 || value > 100 {
			return Result{}, errInvalid("limit is invalid")
		}
		limit = value
	}
	runs, err := s.deps.Recovery.ListRuns(ctx, agentID, routineID, limit)
	if err != nil {
		return Result{}, routineError(err)
	}
	out := make([]routinesRestRecoveryRunWire, 0, len(runs))
	for _, run := range runs {
		out = append(out, makeRoutinesRestRecoveryRunWire(run))
	}
	return Result{Status: http.StatusOK, Body: out}, nil
}

// --- run-command -------------------------------------------------------------

func (s *routinesRestService) automationAllowed(ctx context.Context, agentID string) (bool, error) {
	if s.deps.AutomationAllowed != nil {
		return s.deps.AutomationAllowed(ctx, agentID)
	}
	defaults := DefaultAgentDefaults
	if s.deps.Defaults != nil {
		defaults, _ = s.deps.Defaults.Load()
	}
	if s.deps.Settings == nil {
		return defaults.AllowAutomation, nil
	}
	values, found, err := s.deps.Settings.AgentOwnSettings(ctx, agentID)
	if err != nil || !found {
		return false, err
	}
	return effectiveBool(values.AllowAutomation, defaults.AllowAutomation), nil
}

// runCommand serves POST /v1/admin/routines/run-command.
func (s *routinesRestService) runCommand(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "routineId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	routineID, err := decodeStringField(raw, "routineId")
	if err != nil {
		return Result{}, err
	}
	if s.deps.Recovery == nil || s.deps.AutomationRoot == "" {
		return Result{}, errUnsupported("This connection cannot give the run command of a routine.")
	}
	if req.HiddenAgents[agentID] {
		return Result{}, errAgentNotFound()
	}
	if s.deps.Store != nil {
		if _, found, err := s.deps.Store.Agent(ctx, agentID); err != nil {
			return Result{}, err
		} else if !found {
			return Result{}, errAgentNotFound()
		}
	} else if _, err := s.deps.Recovery.ResolveOwner(ctx, "agent", agentID); err != nil {
		return Result{}, routineError(err)
	}
	// Bun: the routine must be listed for the agent (schedule or
	// webhook), and automation must be allowed — both surface as 409.
	listed := false
	if found, err := s.deps.Recovery.ListRoutines(ctx, agentID); err != nil {
		return Result{}, routineError(err)
	} else {
		for _, routine := range found {
			if routine.ID == routineID {
				listed = true
				break
			}
		}
	}
	if !listed && s.deps.Webhook != nil {
		if webhooks, err := s.deps.Webhook.ListWebhookRoutines(ctx, agentID); err != nil {
			return Result{}, err
		} else {
			for _, routine := range webhooks {
				if routine.ID == routineID {
					listed = true
					break
				}
			}
		}
	}
	if !listed {
		return Result{}, &Error{Code: "conflict", Message: "routine not found", Status: http.StatusConflict}
	}
	allowed, err := s.automationAllowed(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if !allowed {
		return Result{}, &Error{Code: "conflict", Message: "automation is not allowed for this agent", Status: http.StatusConflict}
	}
	platform := s.deps.AutomationPlatform
	if platform == "" {
		if runtime.GOOS == "windows" {
			platform = "win32"
		} else {
			platform = runtime.GOOS
		}
	}
	command := routines.AutomationRunCommand(s.deps.AutomationRoot, agentID, routineID, platform)
	return Result{Status: http.StatusOK, Body: map[string]any{"command": command}}, nil
}

// --- routine-results-whatsapp-v1 (codec variant; no routes, no announce) ----

// RoutinesRestResultsWhatsAppPlatforms is
// ROUTINE_RESULTS_WHATSAPP_PLATFORMS (routine-results-v1's list plus
// whatsapp).
var RoutinesRestResultsWhatsAppPlatforms = []string{"slack", "discord", "telegram", "whatsapp"}

// RoutinesRestResultsPlatformAllowed mirrors the Bun route's platform
// filter: the whatsapp variant admits whatsapp connections, the base
// codec does not.
func RoutinesRestResultsPlatformAllowed(platform string, whatsapp bool) bool {
	platforms := RoutinesRestResultsWhatsAppPlatforms
	if !whatsapp {
		platforms = platforms[:3]
	}
	for _, allowed := range platforms {
		if platform == allowed {
			return true
		}
	}
	return false
}

// RoutinesRestFilterResultsConnections is the Bun route's options
// shaping (platform filter + places clipped at the codec limit) for
// either codec variant.
func RoutinesRestFilterResultsConnections(connections []RoutineResultConnection, whatsapp bool) []RoutineResultConnection {
	out := []RoutineResultConnection{}
	for _, connection := range connections {
		if !RoutinesRestResultsPlatformAllowed(connection.Platform, whatsapp) {
			continue
		}
		places := connection.Places
		if len(places) > 10000 {
			places = places[:10000]
		}
		connection.Places = places
		out = append(out, connection)
	}
	return out
}

// RoutinesRestResultsWhatsAppResponseValid mirrors
// routineResultsWhatsAppResponse's decoders (routine-results-whatsapp-
// v1.ts) over a JSON body: the options answer and the destination
// answer shapes, with the whatsapp-inclusive platform enum. Unknown
// paths are invalid. This is a pure validator for the wiring lane;
// this lane announces nothing (see the file header).
func RoutinesRestResultsWhatsAppResponseValid(path string, body []byte) bool {
	switch path {
	case RoutineResultOptionsRoute:
		var answer struct {
			Connections []RoutineResultConnection `json:"connections"`
		}
		if err := json.Unmarshal(body, &answer); err != nil || answer.Connections == nil || len(answer.Connections) > 32 {
			return false
		}
		for _, connection := range answer.Connections {
			if !RoutinesRestResultsPlatformAllowed(connection.Platform, true) ||
				!validIdentifier(connection.ConnectionID) || utf16Len(connection.ConnectionName) > 256 ||
				len(connection.Places) > 10000 {
				return false
			}
			for _, place := range connection.Places {
				if !validIdentifier(place.ID) || utf16Len(place.Name) > 256 {
					return false
				}
			}
		}
		return true
	case RoutineResultDestinationRoute, RoutineResultSetDestinationRoute:
		var answer struct {
			Destination *RoutineResultDestination `json:"destination"`
		}
		// The destination key must be present (null or object).
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(body, &probe); err != nil {
			return false
		}
		if _, ok := probe["destination"]; !ok {
			return false
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			return false
		}
		if answer.Destination == nil {
			return true
		}
		d := answer.Destination
		return RoutinesRestResultsPlatformAllowed(d.Platform, true) &&
			validIdentifier(d.ConnectionID) && validIdentifier(d.PlaceID) &&
			utf16Len(d.ConnectionName) <= 256 && utf16Len(d.PlaceName) <= 256
	default:
		return false
	}
}
