package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Welcome + thread naming (agent-welcome-v1, queue-welcome-v1,
// agent-thread-naming-v1; fork pin 0850).
//
// Bun semantics (team-api-server.ts capabilities; agent-service.ts
// #sendUserMessage(welcome) / #startTask / #nameThread; mailbox-store.ts
// listQueue/listActiveQueues/openWelcomeDelivery; contract
// agent-welcome.ts agentWelcomeMessage; thread-title.ts):
//
//   - agent-welcome-v1 owns no HTTP routes. When the peer claimed it,
//     the app sends agentWelcomeMessage(...) as the new agent's hidden
//     initial message; the host enqueues it flagged `welcome`, drains
//     it as a turn whose user message carries item_type
//     "agent_welcome" (AGENT_WELCOME_ITEM_TYPE), and the greeting
//     question/answer rides the normal turn. A real user message sent
//     while the welcome is still pending skips it (queued: cancelled;
//     running: interrupted and its reply dropped). This host has NO
//     agent-creation route yet (POST /v1/agents is unserved), so there
//     is no live caller for the driver producer
//     (AgentWelcomeDriver below, implemented in
//     internal/turns/welcome_naming.go): agent-welcome-v1 stays
//     UNANNOUNCED until the creation path calls DeliverWelcome and
//     WithAgentWelcome flips the manifest entry (see its doc).
//   - queue-welcome-v1 is the `welcome: true` side projection on a
//     queue snapshot (never `welcome: false`) while a welcome delivery
//     is queued/starting/running for that agent: active-queues list
//     entries, queue/edit answers and queue-changed event snapshots.
//     The projection wiring below is live the moment a welcome is
//     pending, but with no creation caller it can never appear in
//     production today, so queue-welcome-v1 also stays unannounced
//     until WithAgentWelcome is called with the creation caller in
//     place (queue-hold precedent: never announce a flag that cannot
//     appear). withQueueWelcome (queue-welcome-v1.ts) throws on a
//     present non-true flag, so the projection only ever sets true.
//   - agent-thread-naming-v1 owns no routes either: it is the
//     `naming: true` side projection on a task snapshot while the
//     auto-naming pipeline pends (Bun AgentTasks.#publicTask +
//     agentTaskWire: the flag leaves the host only for a peer that
//     claimed the capability). The pipeline itself (startNaming
//     before the first turn, background LLM title after it,
//     finishNaming) lives in internal/turns/welcome_naming.go and
//     ends in the existing NameThreadAutomatically store verb. It IS
//     reachable end-to-end once WithWelcomeNaming swaps the
//     start/from-queued handlers for the naming-aware driver seam, so
//     agent-thread-naming-v1 is announced exactly then.
//
// Store verbs added here (methods on SQLStore, this file only):
//
//   - HasWelcomeMessage: the durable dedupe probe for the welcome
//     producer (one agent_welcome message per thread).
//   - ThreadNamingInfo: the registry row the naming eligibility
//     check reads (origin/title_source/branch/routine/archived).
//   - CreateTaskAutoTitled: CreateTask with title_source='auto'
//     (Bun: user-origin tasks are created 'auto', agent-origin
//     'agent' — see AgentTasks.create). The shared CreateTask still
//     writes 'user' (Rust parity, sqlstore.go), which the auto-only
//     NameThreadAutomatically verb refuses by design; the naming
//     start path creates through this seam instead of editing the
//     shared verb. Retiring this copy means flipping the one literal
//     in CreateTask and letting the driver fall back to it.

// Capability names (agent-welcome-v1.ts, queue-welcome-v1.ts,
// agent-thread-naming-v1.ts in the pinned fork).
const (
	AgentWelcomeCapability       = "agent-welcome-v1"
	QueueWelcomeCapability       = "queue-welcome-v1"
	AgentThreadNamingCapability  = "agent-thread-naming-v1"
	AgentWelcomeItemType         = "agent_welcome"
	agentNamingListPattern       = "/v1/agent-tasks/list"
	agentNamingStartPattern      = "/v1/agent-tasks/start"
	agentNamingPromotePattern    = "/v1/agent-tasks/from-queued-message"
	agentWelcomeActivePattern    = "/v1/agent-active-queues/list"
	agentWelcomeQueueEditPattern = "/v1/agents/{id}/queue/edit"
)

// WelcomeNamingSource is the pending-state seam the projections read:
// the turn driver (internal/turns) owns both pending sets. A nil
// capability list on the peer (local socket, tests) passes the gates
// below (queueHoldPeerHas precedent).
type WelcomeNamingSource interface {
	IsNamingPending(taskID string) bool
	IsWelcomePending(agentID string) bool
}

// NamingStartDriver is the naming-aware start seam:
// StartTaskWithNaming mirrors StartTask but registers naming pending
// before the first turn and forks the title pipeline after it;
// PromoteQueuedWithNaming is the from-queued-message twin (Bun
// runQueuedMessageAsTask). implemented by the turns Driver.
type NamingStartDriver interface {
	StartTaskWithNaming(ctx context.Context, agentID, text, clientMessageID string) (Task, error)
	PromoteQueuedWithNaming(ctx context.Context, agentID, deliveryID string) (Task, error)
}

// AgentWelcomeDriver is the welcome producer seam: DeliverWelcome
// enqueues (or starts) the one hidden welcome turn for a freshly
// created agent. text is the client-built welcome message (Bun: the
// app sends agentWelcomeMessage(...) as the creation input's
// initialMessage when the capability is claimed; the host stamps
// and delivers it, it never builds the text itself). It answers the
// turn id when a turn started now, "" with queued=true when the
// delivery was queued behind a busy agent, and ("", false, nil)
// when the welcome was already delivered or skipped (dedupe).
// SkipWelcome applies the Bun skip: a real user message while the
// welcome pends cancels/interrupts it.
type AgentWelcomeDriver interface {
	DeliverWelcome(ctx context.Context, agentID, text string) (turnID string, queued bool, err error)
	SkipWelcome(agentID string) bool
}

// HasWelcomeMessage reports whether the thread already carries a
// welcome message (item_type 'agent_welcome'), the durable half of
// the welcome dedupe (Bun: one welcome delivery per agent creation,
// guarded by the create operation idempotency key; this host has no
// command log, so the persisted message is the durable witness and
// the driver adds an in-process claim for the queued/skipped cases).
// A database without the messages table reads as no welcome.
func (s *SQLStore) HasWelcomeMessage(ctx context.Context, threadID string) (bool, error) {
	if !s.tableExists(ctx, "projection_thread_messages") {
		return false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT 1 AS found FROM projection_thread_messages
		 WHERE thread_id = ? AND item_type = ? LIMIT 1`,
		threadID, AgentWelcomeItemType)
	if err != nil {
		if isNoSuchTable(err) {
			return false, nil
		}
		return false, err
	}
	return len(rows) > 0, nil
}

// NamingInfo is one registry row as the naming pipeline reads it
// (Bun AgentThreadRecord).
type NamingInfo struct {
	Origin      string
	Title       string
	TitleSource string
	Branch      bool
	RoutineID   string
	Closed      bool
}

// ThreadNamingInfo reads the registry row of one thread for the
// naming eligibility check. found is false when the thread has no
// registry row (or the registry table is absent). A branch link is
// complete only when all three branch columns are set (Bun
// decodeThread; hasCompleteBranchLink).
func (s *SQLStore) ThreadNamingInfo(ctx context.Context, agentID, threadID string) (NamingInfo, bool, error) {
	if !s.tableExists(ctx, "projection_agent_threads") {
		return NamingInfo{}, false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT origin, title, title_source, archived_at, routine_id,
		        branch_source_thread_id, branch_source_message_id, branch_through_message_id
		 FROM projection_agent_threads
		 WHERE thread_id = ? AND agent_id = ? LIMIT 1`,
		threadID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return NamingInfo{}, false, nil
		}
		return NamingInfo{}, false, err
	}
	if len(rows) == 0 {
		return NamingInfo{}, false, nil
	}
	row := rows[0]
	return NamingInfo{
		Origin:      rowString(row, "origin"),
		Title:       rowString(row, "title"),
		TitleSource: rowString(row, "title_source"),
		Branch:      hasCompleteBranchLink(row),
		RoutineID:   rowString(row, "routine_id"),
		Closed:      rowString(row, "archived_at") != "",
	}, true, nil
}

// CreateTaskAutoTitled is CreateTask with title_source 'auto' (Bun
// AgentTasks.create for a user-origin task): the only title source
// the auto-naming pipeline may overwrite (NameThreadAutomatically).
// Everything else mirrors CreateTask exactly (thread row, registry
// row, agent repoint in one transaction).
func (s *SQLStore) CreateTaskAutoTitled(ctx context.Context, agentID, title string) (taskID, threadID string, err error) {
	if _, err := s.RequireAgent(ctx, agentID); err != nil {
		return "", "", err
	}
	if !s.tableExists(ctx, "projection_agent_threads") {
		return "", "", fmt.Errorf("teamapi: cannot start the task (no task registry)")
	}
	threadID = "openbot-thread-" + newUUID()
	taskID = newUUID()
	now := nowRFC3339Millis()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_threads
		   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
		threadID, agentID, title, now, now); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_agent_threads
		   (thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error,
		    created_at, updated_at, archived_at, last_event_sequence,
		    branch_source_thread_id, branch_source_message_id, branch_through_message_id, routine_id)
		 VALUES (?, ?, ?, 'user', ?, 'auto', NULL, NULL, ?, ?, NULL, 0, NULL, NULL, NULL, NULL)`,
		threadID, agentID, taskID, title, now, now); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projection_agents SET thread_id = ?, updated_at = ?,
		   agent_json = json_set(agent_json, '$.threadId', ?, '$.updatedAt', ?)
		 WHERE agent_id = ?`,
		threadID, now, threadID, now, agentID); err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return taskID, threadID, nil
}

// --- peer gates ------------------------------------------------------------

// namingPeerAllows reports whether a task snapshot may carry
// `naming: true` for this peer (Bun agentTaskWire: the flag survives
// only when the peer claimed agent-thread-naming-v1; a nil list —
// local socket, tests — passes).
func namingPeerAllows(peer PeerContext) bool {
	return queueHoldPeerHas(peer, AgentThreadNamingCapability)
}

// welcomePeerAllows reports whether a queue snapshot may carry
// `welcome: true` for this peer (Bun supportsQueueWelcome: protocol
// >= V10 and the peer claimed queue-welcome-v1; a nil list — local
// socket, tests — passes).
func welcomePeerAllows(peer PeerContext) bool {
	if peer.Capabilities == nil {
		return true
	}
	if peer.Protocol < 10 {
		return false
	}
	return queueHoldPeerHas(peer, QueueWelcomeCapability)
}

// --- wire transforms ---------------------------------------------------------

// decodeJSONObject round-trips a marshalable body into a JSON object.
// ok is false for any other shape (the caller then returns the body
// untouched, the typed-value precedent of ApplyQueueHoldForPeer).
func decodeJSONObject(body any) (map[string]any, bool) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, false
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded == nil {
		return nil, false
	}
	return decoded, true
}

// addNamingToTaskMap sets `naming: true` on one decoded task object
// when the pipeline pends for it (Bun #publicTask: naming only while
// the task is not closed; ListTasks only ever carries live tasks, and
// the start/promote answers are live by construction).
func addNamingToTaskMap(task map[string]any, src WelcomeNamingSource, peer PeerContext) {
	if !namingPeerAllows(peer) {
		return
	}
	id, _ := task["id"].(string)
	if id != "" && src.IsNamingPending(id) {
		task["naming"] = true
	}
}

// tasksListWithNaming projects the naming flag onto a
// /v1/agent-tasks/list answer ({agentId, tasks, limit}).
func tasksListWithNaming(body any, src WelcomeNamingSource, peer PeerContext) any {
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	tasks, ok := decoded["tasks"].([]any)
	if !ok {
		return body
	}
	for _, entry := range tasks {
		if task, ok := entry.(map[string]any); ok {
			addNamingToTaskMap(task, src, peer)
		}
	}
	return decoded
}

// singleTaskWithNaming projects the naming flag onto a single-task
// answer (start / from-queued-message).
func singleTaskWithNaming(body any, src WelcomeNamingSource, peer PeerContext) any {
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	addNamingToTaskMap(decoded, src, peer)
	return decoded
}

// ApplyQueueWelcomeForPeer adds `welcome: true` to one queue snapshot
// body (queue.Snapshot or any marshalable snapshot shape) when a
// welcome delivery pends for its agent and the peer may see the flag
// (Bun withQueueWelcome in sending mode). The flag is only ever set
// true (withQueueWelcome throws on any other present value), and a
// body without a deliveries array passes through untouched (typed
// value preserved), exactly like ApplyQueueHoldForPeer.
func ApplyQueueWelcomeForPeer(body any, welcomePending bool, peer PeerContext) any {
	if !welcomePending || !welcomePeerAllows(peer) {
		return body
	}
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	if _, isList := decoded["deliveries"].([]any); !isList {
		return body
	}
	decoded["welcome"] = true
	return decoded
}

// activeQueuesWithWelcome projects the flag onto every queued agent
// snapshot of an agent-active-queues/list answer ({queues, omitted}):
// each queue entry is a QueueSnapshot, so the flag rides per entry
// (Bun route-agent-active-queues withoutHostAddresses).
func activeQueuesWithWelcome(body any, src WelcomeNamingSource, peer PeerContext) any {
	if !welcomePeerAllows(peer) {
		return body
	}
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	queues, ok := decoded["queues"].([]any)
	if !ok {
		return body
	}
	for _, entry := range queues {
		queue, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		agentID, _ := queue["agentId"].(string)
		if agentID != "" && src.IsWelcomePending(agentID) {
			queue["welcome"] = true
		}
	}
	return decoded
}

// WireQueueEventWelcomeForPeer adds the flag to the snapshot of one
// queue-changed event ({type: "queue-changed", snapshot: {...}}) for
// one peer — Bun withQueueEventWelcome. Any other shape, no pending
// welcome, or a peer that may not see it passes through untouched.
// The queue-changed broadcast fans out per peer in the remote glue
// (daemon/events.go emitQueueChanged answers ev.Map() once today);
// the coordinator applies this helper there per peer:
//
//	WireQueueEventWelcomeForPeer(ev.Map(), d.turns.IsWelcomePending(agentID), peer)
func WireQueueEventWelcomeForPeer(event any, welcomePending bool, peer PeerContext) any {
	if !welcomePending || !welcomePeerAllows(peer) {
		return event
	}
	decoded, ok := decodeJSONObject(event)
	if !ok {
		return event
	}
	if decoded["type"] != "queue-changed" {
		return event
	}
	snapshot, ok := decoded["snapshot"].(map[string]any)
	if !ok {
		return event
	}
	if _, isList := snapshot["deliveries"].([]any); !isList {
		return event
	}
	snapshot["welcome"] = true
	return decoded
}

// --- handler wraps -----------------------------------------------------------

// wrapWelcomeNamingHandler wraps one route handler with a body
// transform (status >= 400 and errors pass through untouched).
func wrapWelcomeNamingHandler(inner Handler, project func(body any, req Request) any) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		res, err := inner(ctx, req)
		if err != nil || res.Status >= 400 {
			return res, err
		}
		res.Body = project(res.Body, req)
		return res, nil
	}
}

// startTaskWithNaming serves POST /v1/agent-tasks/start through the
// naming-aware seam (the startTask decode of turns.go, then
// StartTaskWithNaming; the answer carries naming:true while pending).
func startTaskWithNaming(d NamingStartDriver, src WelcomeNamingSource) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "text"}, []string{"clientMessageId"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		text, err := decodeTurnText(raw, "text")
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		ctx, cancel := context.WithTimeout(ctx, defaultTurnTimeout)
		defer cancel()
		task, err := d.StartTaskWithNaming(ctx, agentID, text, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: singleTaskWithNaming(task, src, req.Peer)}, nil
	}
}

// promoteQueuedWithNaming serves POST /v1/agent-tasks/from-queued-message
// through the naming-aware seam (the fromQueuedMessage decode of
// turns.go, then PromoteQueuedWithNaming).
func promoteQueuedWithNaming(d NamingStartDriver, src WelcomeNamingSource) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "deliveryId"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		deliveryID, err := decodeStringField(raw, "deliveryId")
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		task, err := d.PromoteQueuedWithNaming(ctx, agentID, deliveryID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: singleTaskWithNaming(task, src, req.Peer)}, nil
	}
}

// ensureWelcomeNamingDef appends one route-less manifest entry when
// absent. The caller holds r.mu.
func (r *Router) ensureWelcomeNamingDef(name string) {
	for _, def := range r.defs {
		if def.Name == name {
			return
		}
	}
	r.defs = append(r.defs, CapabilityDef{Name: name, Routes: []RouteRef{}, Announced: false})
}

// WithWelcomeNaming wires the welcome/naming projections and the
// naming-aware start seams. Call it once at startup AFTER
// WithTurnDriver (it wraps/replaces the handlers that attach
// installs; before that the routes are nil and nothing wraps).
//
//   - /v1/agent-tasks/list answers gain `naming: true` per pending
//     task (peer-gated).
//   - /v1/agent-tasks/start and /from-queued-message are replaced by
//     the naming-aware seams when src implements NamingStartDriver
//     (the turns Driver does); their answers gain the flag too.
//     Without the seam the plain handlers stay, wrapped: the flag
//     can then only appear if some other path registered pending
//     naming, which today nothing does.
//   - /v1/agent-active-queues/list entries and
//     /v1/agents/{id}/queue/edit answers gain `welcome: true` while a
//     welcome pends for the agent (peer-gated).
//
// Announcements: agent-thread-naming-v1 is announced when src
// implements NamingStartDriver (the pipeline is then reachable
// end-to-end through the swapped handlers). queue-welcome-v1 and
// agent-welcome-v1 stay unannounced: no live caller delivers a
// welcome yet (there is no agent-creation route on this host), so
// the flag can never appear in production — WithAgentWelcome flips
// both entries when the creation caller lands. Returns the
// capabilities this call announced.
func (r *Router) WithWelcomeNaming(src WelcomeNamingSource) []string {
	if src == nil {
		return nil
	}
	seam, hasSeam := src.(NamingStartDriver)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureWelcomeNamingDef(AgentWelcomeCapability)
	r.ensureWelcomeNamingDef(QueueWelcomeCapability)
	r.ensureWelcomeNamingDef(AgentThreadNamingCapability)
	for i := range r.routes {
		if r.routes[i].Handler == nil {
			continue
		}
		switch r.routes[i].Pattern {
		case agentNamingListPattern:
			inner := r.routes[i].Handler
			r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
				return tasksListWithNaming(body, src, req.Peer)
			})
		case agentNamingStartPattern:
			if hasSeam {
				r.routes[i].Handler = startTaskWithNaming(seam, src)
			} else {
				inner := r.routes[i].Handler
				r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
					return singleTaskWithNaming(body, src, req.Peer)
				})
			}
		case agentNamingPromotePattern:
			if hasSeam {
				r.routes[i].Handler = promoteQueuedWithNaming(seam, src)
			} else {
				inner := r.routes[i].Handler
				r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
					return singleTaskWithNaming(body, src, req.Peer)
				})
			}
		case agentWelcomeActivePattern:
			inner := r.routes[i].Handler
			r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
				return activeQueuesWithWelcome(body, src, req.Peer)
			})
		case agentWelcomeQueueEditPattern:
			inner := r.routes[i].Handler
			r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
				return ApplyQueueWelcomeForPeer(body, src.IsWelcomePending(req.Params["id"]), req.Peer)
			})
		}
	}
	if hasSeam {
		r.setAnnouncedLocked(AgentThreadNamingCapability)
		return []string{AgentThreadNamingCapability}
	}
	return nil
}

// WithAgentWelcome flips the agent-welcome-v1 and queue-welcome-v1
// manifest entries to announced. It announces NOTHING about routes
// (both capabilities own none in the contracts) and stores no state:
// it is the manifest half of the welcome activation, to be called
// only together with the production caller of
// AgentWelcomeDriver.DeliverWelcome (the agent-creation path, which
// does not exist on this host yet) — announcing either capability
// before that caller lands would tell the app to send the hidden
// welcome text into a creation flow that cannot deliver it as a
// welcome. Call it once at startup, after WithWelcomeNaming (the
// projections it gates are already wired there). Returns the two
// capability names.
func (r *Router) WithAgentWelcome(d AgentWelcomeDriver) []string {
	if d == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureWelcomeNamingDef(AgentWelcomeCapability)
	r.ensureWelcomeNamingDef(QueueWelcomeCapability)
	r.setAnnouncedLocked(AgentWelcomeCapability)
	r.setAnnouncedLocked(QueueWelcomeCapability)
	return []string{AgentWelcomeCapability, QueueWelcomeCapability}
}
