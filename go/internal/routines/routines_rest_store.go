package routines

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Routine-flow store (lane routines_rest; fork pin 5221b9a222,
// backend/routine-flows/routine-flow-store.ts + migration 0031).
//
// This is the persistence half of routine-flows-v1 / routine-flow-stop-v1:
// the Bun-shaped tables `routine_flow_links`, `routine_flow_positions` and
// `routine_flow_steps` over the shared SQLite database (created lazily, so
// rows a Bun host wrote are served verbatim and Go-written rows are visible
// to Bun). The graph rules mirror routine-flow-graph.ts exactly.
//
// NOT implemented here (no Go producer exists yet): the flow sweep that
// hands a finished agent's answer on to the next agents of a run
// (routine-flows.ts advance/sweep, via queue deliveries + turn answers).
// Steps therefore only come from rows already in the table and from the
// stop path below; a Go-executed run records no handoff steps until the
// sweep lane lands. The routes must not claim otherwise (see the teamapi
// attach for the announcement decision).

// FlowLinkLimit is INPUT_LIMITS.routineFlowLinks: the most links one
// routine may hold.
const FlowLinkLimit = 50

// EnsureFlowSchema creates the routine-flow tables when missing. The DDL
// mirrors migration 0031 (plus the sweep indexes of 0042 for the running
// scan the future sweep will need).
func (s *Store) EnsureFlowSchema(ctx context.Context) error {
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS routine_flow_links (
			link_id TEXT PRIMARY KEY,
			routine_id TEXT NOT NULL REFERENCES projection_agent_routines(routine_id) ON DELETE CASCADE,
			from_agent_id TEXT NOT NULL,
			to_agent_id TEXT NOT NULL,
			instruction TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			CHECK(from_agent_id <> to_agent_id),
			UNIQUE(routine_id, from_agent_id, to_agent_id)
		)`,
		`CREATE INDEX IF NOT EXISTS routine_flow_links_to ON routine_flow_links(to_agent_id)`,
		`CREATE TABLE IF NOT EXISTS routine_flow_positions (
			canvas_agent_id TEXT NOT NULL,
			node_key TEXT NOT NULL,
			x REAL NOT NULL,
			y REAL NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY(canvas_agent_id, node_key)
		)`,
		`CREATE TABLE IF NOT EXISTS routine_flow_steps (
			step_id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL REFERENCES projection_routine_runs(run_id) ON DELETE CASCADE,
			agent_id TEXT NOT NULL,
			delivery_id TEXT,
			input TEXT NOT NULL,
			output TEXT,
			status TEXT NOT NULL CHECK(status IN ('running', 'succeeded', 'failed', 'skipped', 'cancelled')),
			error TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(run_id, agent_id)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS routine_flow_steps_delivery
			ON routine_flow_steps(delivery_id) WHERE delivery_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS routine_flow_steps_agent ON routine_flow_steps(agent_id)`,
		`CREATE INDEX IF NOT EXISTS routine_flow_steps_running ON routine_flow_steps(created_at, step_id)`,
		`CREATE INDEX IF NOT EXISTS routine_flow_steps_updated ON routine_flow_steps(updated_at)`,
	} {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("routines: ensure flow schema: %w", err)
		}
	}
	return nil
}

// FlowLink is one handoff edge of a routine flow (wire shape of
// routine-flows-v1's `link` codec).
type FlowLink struct {
	ID          string `json:"id"`
	RoutineID   string `json:"routineId"`
	FromAgentID string `json:"fromAgentId"`
	ToAgentID   string `json:"toAgentId"`
	Instruction string `json:"instruction"`
	CreatedAt   string `json:"createdAt"`
}

// FlowPosition is one canvas node placement (wire shape of the codec's
// position entry).
type FlowPosition struct {
	NodeKey string  `json:"nodeKey"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
}

// FlowStep is one agent's part of one flow run (wire shape of the codec's
// `step` codec).
type FlowStep struct {
	ID         string  `json:"id"`
	RunID      string  `json:"runId"`
	AgentID    string  `json:"agentId"`
	DeliveryID *string `json:"deliveryId"`
	Input      string  `json:"input"`
	Output     *string `json:"output"`
	Status     string  `json:"status"`
	Error      *string `json:"error"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
}

var flowLinkColumns = `link_id, routine_id, from_agent_id, to_agent_id, instruction, created_at`

func flowLinkFromRow(row map[string]any) FlowLink {
	return FlowLink{
		ID: rowString(row, "link_id"), RoutineID: rowString(row, "routine_id"),
		FromAgentID: rowString(row, "from_agent_id"), ToAgentID: rowString(row, "to_agent_id"),
		Instruction: rowString(row, "instruction"), CreatedAt: rowString(row, "created_at"),
	}
}

var flowStepStatuses = map[string]bool{
	"running": true, "succeeded": true, "failed": true, "skipped": true, "cancelled": true,
}

func flowStepFromRow(row map[string]any) FlowStep {
	status := rowString(row, "status")
	if !flowStepStatuses[status] {
		status = "failed" // Bun toStep's fallback for an unknown status.
	}
	return FlowStep{
		ID: rowString(row, "step_id"), RunID: rowString(row, "run_id"),
		AgentID: rowString(row, "agent_id"), DeliveryID: rowStringPtr(row, "delivery_id"),
		Input: rowString(row, "input"), Output: rowStringPtr(row, "output"),
		Status: status, Error: rowStringPtr(row, "error"),
		CreatedAt: rowString(row, "created_at"), UpdatedAt: rowString(row, "updated_at"),
	}
}

func flowRowFloat(row map[string]any, col string) float64 {
	switch v := row[col].(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case int:
		return float64(v)
	default:
		return 0
	}
}

// --- graph (routine-flow-graph.ts) ------------------------------------------

// FlowDepths is routineFlowDepths: BFS depth of every agent reachable
// from the owner over the links (owner = 0).
func FlowDepths(ownerAgentID string, links []FlowLink) map[string]int {
	depth := map[string]int{ownerAgentID: 0}
	queue := []string{ownerAgentID}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		current := depth[next]
		for _, link := range links {
			if link.FromAgentID != next {
				continue
			}
			if existing, seen := depth[link.ToAgentID]; seen && existing >= current+1 {
				continue
			}
			depth[link.ToAgentID] = current + 1
			queue = append(queue, link.ToAgentID)
		}
	}
	return depth
}

func flowReaches(links []FlowLink, start, target string) bool {
	seen := map[string]bool{}
	queue := []string{start}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if next == target {
			return true
		}
		if seen[next] {
			continue
		}
		seen[next] = true
		for _, link := range links {
			if link.FromAgentID == next {
				queue = append(queue, link.ToAgentID)
			}
		}
	}
	return false
}

// FlowConnectProblem is routineFlowConnectProblem: the first reason a
// connect would break the flow graph, or "" when it is legal.
func FlowConnectProblem(ownerAgentID string, links []FlowLink, fromAgentID, toAgentID string) string {
	if fromAgentID == toAgentID {
		return "same-agent"
	}
	if toAgentID == ownerAgentID {
		return "into-owner"
	}
	if _, onPath := FlowDepths(ownerAgentID, links)[fromAgentID]; !onPath {
		return "not-on-path"
	}
	for _, link := range links {
		if link.FromAgentID == fromAgentID && link.ToAgentID == toAgentID {
			return "duplicate"
		}
	}
	if flowReaches(links, toAgentID, fromAgentID) {
		return "cycle"
	}
	return ""
}

func flowProblemMessage(problem string) string {
	switch problem {
	case "same-agent":
		return "a routine flow cannot link an agent to itself"
	case "into-owner":
		return "a routine flow cannot link back into the routine owner"
	case "not-on-path":
		return "a routine flow can only link from an agent already on the path"
	case "duplicate":
		return "that routine flow link already exists"
	case "cycle":
		return "that routine flow link would create a cycle"
	default:
		return "invalid routine flow link"
	}
}

// --- links ------------------------------------------------------------------

// FlowLinksForRoutines returns the links of the given routines, oldest
// first (Bun linksForRoutines order: created_at, link_id).
func (s *Store) FlowLinksForRoutines(ctx context.Context, routineIDs []string) ([]FlowLink, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	if len(routineIDs) == 0 {
		return []FlowLink{}, nil
	}
	placeholders := make([]string, len(routineIDs))
	args := make([]any, len(routineIDs))
	for i, id := range routineIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+flowLinkColumns+` FROM routine_flow_links
		 WHERE routine_id IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY created_at, link_id`, args...)
	if err != nil {
		if isNoSuchTable(err) {
			return []FlowLink{}, nil
		}
		return nil, err
	}
	out := make([]FlowLink, 0, len(rows))
	for _, row := range rows {
		out = append(out, flowLinkFromRow(row))
	}
	return out, nil
}

// FlowLinkByID returns one link by id (found=false when absent).
func (s *Store) FlowLinkByID(ctx context.Context, linkID string) (FlowLink, bool, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return FlowLink{}, false, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+flowLinkColumns+` FROM routine_flow_links WHERE link_id = ? LIMIT 1`, linkID)
	if err != nil {
		if isNoSuchTable(err) {
			return FlowLink{}, false, nil
		}
		return FlowLink{}, false, err
	}
	if len(rows) == 0 {
		return FlowLink{}, false, nil
	}
	return flowLinkFromRow(rows[0]), true, nil
}

// FlowRoutineOwner is the Bun store's routineOwner: the agent_id of a
// routine row, found=false when the routine does not exist.
func (s *Store) FlowRoutineOwner(ctx context.Context, routineID string) (string, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return "", false, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT agent_id FROM projection_agent_routines WHERE routine_id = ? LIMIT 1`, routineID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if len(rows) == 0 {
		return "", false, nil
	}
	return rowString(rows[0], "agent_id"), true, nil
}

// FlowRoutineIDsTouching lists the routines whose links mention the
// agent (either side), ordered (Bun routineIdsTouching).
func (s *Store) FlowRoutineIDsTouching(ctx context.Context, agentID string) ([]string, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT DISTINCT routine_id FROM routine_flow_links
		 WHERE from_agent_id = ? OR to_agent_id = ? ORDER BY routine_id`, agentID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []string{}, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowString(row, "routine_id"))
	}
	return out, nil
}

// FlowCreateLink inserts one link after the graph checks, in one
// transaction (Bun createLink). instruction is trimmed (nil = "").
func (s *Store) FlowCreateLink(ctx context.Context, ownerAgentID, routineID, fromAgentID, toAgentID string, instruction *string) (FlowLink, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return FlowLink{}, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return FlowLink{}, fmt.Errorf("routines: begin flow link: %w", err)
	}
	rollback := func(err error) (FlowLink, error) {
		_ = tx.Rollback()
		return FlowLink{}, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+flowLinkColumns+` FROM routine_flow_links WHERE routine_id = ? ORDER BY created_at, link_id`, routineID)
	if err != nil {
		return rollback(fmt.Errorf("routines: flow links: %w", err))
	}
	existing := []FlowLink{}
	for rows.Next() {
		var link FlowLink
		if err := rows.Scan(&link.ID, &link.RoutineID, &link.FromAgentID, &link.ToAgentID, &link.Instruction, &link.CreatedAt); err != nil {
			_ = rows.Close()
			return rollback(fmt.Errorf("routines: flow links scan: %w", err))
		}
		existing = append(existing, link)
	}
	_ = rows.Close()
	if len(existing) >= FlowLinkLimit {
		return rollback(ErrInvalid("routine flow link limit reached"))
	}
	if problem := FlowConnectProblem(ownerAgentID, existing, fromAgentID, toAgentID); problem != "" {
		return rollback(ErrInvalid("%s", flowProblemMessage(problem)))
	}
	text := ""
	if instruction != nil {
		text = strings.TrimSpace(*instruction)
	}
	link := FlowLink{
		ID: newUUID(), RoutineID: routineID, FromAgentID: fromAgentID, ToAgentID: toAgentID,
		Instruction: text, CreatedAt: nowRFC3339Millis(),
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO routine_flow_links (link_id, routine_id, from_agent_id, to_agent_id, instruction, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		link.ID, link.RoutineID, link.FromAgentID, link.ToAgentID, link.Instruction, link.CreatedAt); err != nil {
		return rollback(fmt.Errorf("routines: insert flow link: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit flow link: %w", err))
	}
	return link, nil
}

// FlowUpdateLinkInstruction rewrites one link's instruction (trimmed)
// and returns the updated link (Bun updateLinkInstruction; a vanished
// link is ErrInvalid, matching the Bun RoutineFlowError → 400).
func (s *Store) FlowUpdateLinkInstruction(ctx context.Context, linkID, instruction string) (FlowLink, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return FlowLink{}, err
	}
	if _, err := s.db.Exec(ctx,
		`UPDATE routine_flow_links SET instruction = ? WHERE link_id = ?`,
		strings.TrimSpace(instruction), linkID); err != nil {
		return FlowLink{}, fmt.Errorf("routines: update flow link: %w", err)
	}
	link, found, err := s.FlowLinkByID(ctx, linkID)
	if err != nil {
		return FlowLink{}, err
	}
	if !found {
		return FlowLink{}, ErrInvalid("routine flow link not found")
	}
	return link, nil
}

// FlowDeleteLink removes one link plus every link stranded by the
// removal (no longer reachable from the routine owner), in one
// transaction (Bun deleteLink). It returns the removed links, the
// linking first. A missing link is ErrInvalid (Bun RoutineFlowError).
func (s *Store) FlowDeleteLink(ctx context.Context, linkID string) ([]FlowLink, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	link, found, err := s.FlowLinkByID(ctx, linkID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrInvalid("routine flow link not found")
	}
	ownerID, _, err := s.FlowRoutineOwner(ctx, link.RoutineID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("routines: begin flow delete: %w", err)
	}
	rollback := func(err error) ([]FlowLink, error) {
		_ = tx.Rollback()
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+flowLinkColumns+` FROM routine_flow_links WHERE routine_id = ? ORDER BY created_at, link_id`, link.RoutineID)
	if err != nil {
		return rollback(fmt.Errorf("routines: flow links: %w", err))
	}
	remaining := []FlowLink{}
	for rows.Next() {
		var candidate FlowLink
		if err := rows.Scan(&candidate.ID, &candidate.RoutineID, &candidate.FromAgentID, &candidate.ToAgentID, &candidate.Instruction, &candidate.CreatedAt); err != nil {
			_ = rows.Close()
			return rollback(fmt.Errorf("routines: flow links scan: %w", err))
		}
		if candidate.ID != linkID {
			remaining = append(remaining, candidate)
		}
	}
	_ = rows.Close()
	removed := []FlowLink{link}
	for {
		stranded := flowStrandedLinks(ownerID, remaining)
		if len(stranded) == 0 {
			break
		}
		removed = append(removed, stranded...)
		strandedIDs := map[string]bool{}
		for _, gone := range stranded {
			strandedIDs[gone.ID] = true
		}
		next := remaining[:0]
		for _, candidate := range remaining {
			if !strandedIDs[candidate.ID] {
				next = append(next, candidate)
			}
		}
		remaining = next
	}
	for _, gone := range removed {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM routine_flow_links WHERE link_id = ?`, gone.ID); err != nil {
			return rollback(fmt.Errorf("routines: delete flow link: %w", err))
		}
	}
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit flow delete: %w", err))
	}
	return removed, nil
}

func flowStrandedLinks(ownerAgentID string, links []FlowLink) []FlowLink {
	if ownerAgentID == "" {
		return nil
	}
	reached := FlowDepths(ownerAgentID, links)
	var stranded []FlowLink
	for _, link := range links {
		if _, ok := reached[link.FromAgentID]; !ok {
			stranded = append(stranded, link)
		}
	}
	return stranded
}

// --- positions ---------------------------------------------------------------

// FlowPositions returns one canvas's node placements (nodeKey order).
func (s *Store) FlowPositions(ctx context.Context, canvasAgentID string) ([]FlowPosition, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT node_key, x, y FROM routine_flow_positions WHERE canvas_agent_id = ? ORDER BY node_key`,
		canvasAgentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []FlowPosition{}, nil
		}
		return nil, err
	}
	out := make([]FlowPosition, 0, len(rows))
	for _, row := range rows {
		out = append(out, FlowPosition{
			NodeKey: rowString(row, "node_key"),
			X:       flowRowFloat(row, "x"), Y: flowRowFloat(row, "y"),
		})
	}
	return out, nil
}

// FlowSavePosition upserts one node placement on a canvas.
func (s *Store) FlowSavePosition(ctx context.Context, canvasAgentID, nodeKey string, x, y float64) error {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`INSERT INTO routine_flow_positions (canvas_agent_id, node_key, x, y, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(canvas_agent_id, node_key) DO UPDATE SET
		 x = excluded.x, y = excluded.y, updated_at = excluded.updated_at`,
		canvasAgentID, nodeKey, x, y, nowRFC3339Millis())
	if err != nil {
		return fmt.Errorf("routines: save flow position: %w", err)
	}
	return nil
}

// FlowRemovePosition deletes one node placement (absent is a no-op).
func (s *Store) FlowRemovePosition(ctx context.Context, canvasAgentID, nodeKey string) error {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		`DELETE FROM routine_flow_positions WHERE canvas_agent_id = ? AND node_key = ?`,
		canvasAgentID, nodeKey)
	if err != nil {
		return fmt.Errorf("routines: remove flow position: %w", err)
	}
	return nil
}

// --- steps -------------------------------------------------------------------

const flowStepColumns = `step_id, run_id, agent_id, delivery_id, input, output, status, error, created_at, updated_at`

// FlowStepsForRun returns one run's steps (created_at, step_id order).
func (s *Store) FlowStepsForRun(ctx context.Context, runID string) ([]FlowStep, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+flowStepColumns+` FROM routine_flow_steps WHERE run_id = ?
		 ORDER BY created_at, step_id`, runID)
	if err != nil {
		if isNoSuchTable(err) {
			return []FlowStep{}, nil
		}
		return nil, err
	}
	out := make([]FlowStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, flowStepFromRow(row))
	}
	return out, nil
}

// FlowAddStep inserts one step (INSERT OR IGNORE on the run+agent
// uniqueness): created=false when the agent already has a step for the
// run (Bun addStep).
func (s *Store) FlowAddStep(ctx context.Context, runID, agentID, input, status string, output, stepErr *string) (FlowStep, bool, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return FlowStep{}, false, err
	}
	now := nowRFC3339Millis()
	step := FlowStep{
		ID: newUUID(), RunID: runID, AgentID: agentID, Input: input, Output: output,
		Status: status, Error: stepErr, CreatedAt: now, UpdatedAt: now,
	}
	var outputAny, errorAny any
	if output != nil {
		outputAny = *output
	}
	if stepErr != nil {
		errorAny = *stepErr
	}
	result, err := s.db.Exec(ctx,
		`INSERT OR IGNORE INTO routine_flow_steps
		 (step_id, run_id, agent_id, delivery_id, input, output, status, error, created_at, updated_at)
		 VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?)`,
		step.ID, runID, agentID, input, outputAny, status, errorAny, now, now)
	if err != nil {
		return FlowStep{}, false, fmt.Errorf("routines: add flow step: %w", err)
	}
	if affected, err := result.RowsAffected(); err == nil && affected == 0 {
		return FlowStep{}, false, nil
	}
	return step, true, nil
}

// FlowSettleStep moves one running step to a settled status
// (Bun settleStep); false when the step was not running.
func (s *Store) FlowSettleStep(ctx context.Context, stepID, status string, output, stepErr *string) (bool, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return false, err
	}
	var outputAny, errorAny any
	if output != nil {
		outputAny = *output
	}
	if stepErr != nil {
		errorAny = *stepErr
	}
	result, err := s.db.Exec(ctx,
		`UPDATE routine_flow_steps SET status = ?, output = ?, error = ?, updated_at = ?
		 WHERE step_id = ? AND status = 'running'`,
		status, outputAny, errorAny, nowRFC3339Millis(), stepID)
	if err != nil {
		return false, fmt.Errorf("routines: settle flow step: %w", err)
	}
	affected, err := result.RowsAffected()
	return err == nil && affected > 0, err
}

// FlowStopSteps is the step half of Bun's stopRun: settle every running
// step of the run as cancelled, then record a skipped step for every
// agent reachable over the run's links (links created at or before the
// run) that never started. It returns the steps it cancelled (their
// deliveries belong to the caller's stop seam).
func (s *Store) FlowStopSteps(ctx context.Context, run RoutineRun, ownerAgentID string, links []FlowLink) ([]FlowStep, error) {
	if err := s.EnsureFlowSchema(ctx); err != nil {
		return nil, err
	}
	runID := ""
	if run.ID != "" {
		runID = run.ID
	}
	steps, err := s.FlowStepsForRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	var cancelled []FlowStep
	started := map[string]bool{}
	for _, step := range steps {
		started[step.AgentID] = true
		if step.Status != "running" {
			continue
		}
		if _, err := s.FlowSettleStep(ctx, step.ID, "cancelled", nil, nil); err != nil {
			return cancelled, err
		}
		cancelled = append(cancelled, step)
	}
	runCreated := ""
	if run.CreatedAt != nil {
		runCreated = *run.CreatedAt
	}
	var active []FlowLink
	for _, link := range links {
		if link.CreatedAt <= runCreated {
			active = append(active, link)
		}
	}
	for agentID := range FlowDepths(ownerAgentID, active) {
		if agentID == ownerAgentID || started[agentID] {
			continue
		}
		if _, _, err := s.FlowAddStep(ctx, runID, agentID, "", "skipped", nil, nil); err != nil {
			return cancelled, err
		}
	}
	return cancelled, nil
}

// --- agentsOf (route-routine-flows requireVisibleFlow) ----------------------

// FlowAgentsOfRoutine is agentsOfRoutine: the routine owner plus every
// link endpoint (found=false when the routine has no owner row).
func (s *Store) FlowAgentsOfRoutine(ctx context.Context, routineID string) ([]string, bool, error) {
	owner, found, err := s.FlowRoutineOwner(ctx, routineID)
	if err != nil || !found {
		return nil, found, err
	}
	links, err := s.FlowLinksForRoutines(ctx, []string{routineID})
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{owner: true}
	out := []string{owner}
	for _, link := range links {
		for _, agentID := range []string{link.FromAgentID, link.ToAgentID} {
			if !seen[agentID] {
				seen[agentID] = true
				out = append(out, agentID)
			}
		}
	}
	return out, true, nil
}

// FlowAgentsOfLink resolves a link ref to its routine's agents
// (found=false when the link or its routine owner is gone).
func (s *Store) FlowAgentsOfLink(ctx context.Context, linkID string) ([]string, bool, error) {
	link, found, err := s.FlowLinkByID(ctx, linkID)
	if err != nil || !found {
		return nil, false, err
	}
	return s.FlowAgentsOfRoutine(ctx, link.RoutineID)
}

// FlowAgentsOfRun resolves a run ref: the routine's agents plus every
// step agent (found=false when the run or its routine owner is gone).
func (s *Store) FlowAgentsOfRun(ctx context.Context, runID string) ([]string, bool, error) {
	run, err := s.LoadRun(ctx, runID)
	if err != nil {
		if IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	routineID := ""
	if run.RoutineID != nil {
		routineID = *run.RoutineID
	}
	agents, found, err := s.FlowAgentsOfRoutine(ctx, routineID)
	if err != nil || !found {
		return nil, false, err
	}
	steps, err := s.FlowStepsForRun(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	for _, agentID := range agents {
		seen[agentID] = true
	}
	for _, step := range steps {
		if !seen[step.AgentID] {
			seen[step.AgentID] = true
			agents = append(agents, step.AgentID)
		}
	}
	return agents, true, nil
}

// --- upcoming runs (canvas) -------------------------------------------------

// FlowUpcomingWindow and FlowUpcomingLimit mirror routine-flows.ts
// (UPCOMING_WINDOW_MS / UPCOMING_LIMIT): seven days ahead, at most 400
// instants, active schedule routines only.
const (
	FlowUpcomingWindow = 7 * 24 * time.Hour
	FlowUpcomingLimit  = 400
)

// FlowUpcomingRuns expands a schedule routine's next instants in the
// window (Bun upcoming()). Non-schedule triggers yield none; a schedule
// that fails to expand yields the instants gathered so far.
func FlowUpcomingRuns(routine Routine, from time.Time) []string {
	if !routine.Active {
		return []string{}
	}
	schedule := routine.Trigger.Schedule
	if ScheduleKind(schedule) == "" {
		return []string{}
	}
	end := from.Add(FlowUpcomingWindow)
	out := []string{}
	next, err := NextOccurrence(schedule, routine.Timezone, from)
	for err == nil && next.Before(end) && len(out) < FlowUpcomingLimit {
		out = append(out, next.UTC().Format("2006-01-02T15:04:05.000Z"))
		next, err = NextOccurrence(schedule, routine.Timezone, next.Add(time.Millisecond))
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// --- automation run command (automation-command.ts) -------------------------

// AutomationRunCommandFileNames are the files under the automation root
// the generated command reads (AUTOMATION_*_FILE in automation-command.ts).
const (
	AutomationURLFile     = "url"
	AutomationTokenFile   = "token"
	AutomationHeadersFile = "headers"
)

// AutomationRoot joins a userData path with the automation directory
// (Bun automationRoot).
func AutomationRoot(userDataPath string) string {
	return filepath.Join(userDataPath, "automation")
}

// AutomationRunCommand renders the curl (POSIX) or Invoke-RestMethod
// (win32) one-liner that triggers a routine through the automation
// HTTP surface, byte-for-byte like automation-command.ts with an empty
// payload and no wait id (the team route's shape).
func AutomationRunCommand(root, agentID, routineID, platform string) string {
	path := "/v1/agents/" + automationPathEscape(agentID) + "/routines/" + automationPathEscape(routineID) + "/run"
	urlFile := filepath.Join(root, AutomationURLFile)
	body, _ := json.Marshal(map[string]string{"payload": ""})
	if platform == "win32" {
		return strings.Join([]string{
			"Invoke-RestMethod -Method Post",
			"-Uri ((Get-Content -Raw " + automationPowerShellQuote(urlFile) + ").Trim() + " + automationPowerShellQuote(path) + ")",
			"-Headers @{ Authorization = 'Bearer ' + (Get-Content -Raw " + automationPowerShellQuote(filepath.Join(root, AutomationTokenFile)) + ").Trim() }",
			"-ContentType 'application/json' -Body " + automationPowerShellQuote(string(body)),
		}, " ")
	}
	return strings.Join([]string{
		`curl -sS -X POST "$(cat ` + automationShellQuote(urlFile) + `)` + path + `"`,
		"-H @" + automationShellQuote(filepath.Join(root, AutomationHeadersFile)),
		"-H 'Content-Type: application/json' -d " + automationShellQuote(string(body)),
	}, " ")
}

func automationPathEscape(value string) string {
	// encodeURIComponent: everything except A-Za-z0-9 - _ . ! ~ * ' ( )
	// is percent-encoded (UTF-8).
	var b strings.Builder
	for _, c := range []byte(value) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func automationShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func automationPowerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
