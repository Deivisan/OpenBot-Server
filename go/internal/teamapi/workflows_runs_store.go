package teamapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Workflow run persistence (inventory §6 workflows, §11 L5): the
// runs/steps tables behind the nine routes workflows.go declared
// honest-400 (start-run, run-step, stop-step, stop-run, retry-step,
// decide, runs, run, rotate-webhook-secret). This file is new and
// self-contained: the methods live on *WorkflowStore here (not in
// workflows_store.go, which stays with the core lane) over the same
// shared userData database the Bun host writes (migration
// 0046-workflows.ts plus the later source/settings columns of the
// fork-pinned latest schema). Tables are created with CREATE TABLE
// IF NOT EXISTS on first use, the pattern the channels store follows
// for shared Bun/Go databases; a Bun-written database already
// carries these tables and rows, so runs started by the Bun host
// are read here (and vice versa).
//
// Deliberate scope cuts against the Bun run store, all documented in
// workflows_runs.go: no webhook receipts, no output deliveries, no
// github side tables — the producers for those satellites do not
// exist in this host yet. The run `source` check therefore uses the
// latest-schema list (manual/schedule/webhook/github/discord/
// telegram/slack) so Bun-written rows stay insertable.

var (
	// ErrWorkflowRunNotFound marks an unknown workflow run id.
	ErrWorkflowRunNotFound = &Error{Code: "not_found", Message: "workflow run not found", Status: 404}
	// ErrWorkflowStepNotFound marks an unknown workflow step id.
	ErrWorkflowStepNotFound = &Error{Code: "not_found", Message: "workflow step not found", Status: 404}
	// ErrWorkflowNodeNotFound marks an unknown graph node id.
	ErrWorkflowNodeNotFound = &Error{Code: "not_found", Message: "workflow node not found", Status: 404}
	// ErrWorkflowWebhookNotFound marks a webhook rotate against a
	// node that is not a webhook trigger (Bun's webhookMissing).
	ErrWorkflowWebhookNotFound = &Error{Code: "not_found", Message: "workflow webhook trigger not found", Status: 404}
)

// WorkflowRun is one run row (the workflows-v1 `run` codec).
type WorkflowRun struct {
	ID            string  `json:"id"`
	WorkflowID    string  `json:"workflowId"`
	Number        int64   `json:"number"`
	TriggerNodeID *string `json:"triggerNodeId"`
	Source        string  `json:"source"`
	Status        string  `json:"status"`
	Error         *string `json:"error"`
	StartedAt     string  `json:"startedAt"`
	EndedAt       *string `json:"endedAt"`
}

// WorkflowStep is one step attempt row (the workflows-v1 `step`
// codec). Waiting mirrors the codec's optional field; this host's
// turn seam has no queued-delivery state to report, so it is never
// set (documented in workflows_runs.go).
type WorkflowStep struct {
	ID         string  `json:"id"`
	WorkflowID string  `json:"workflowId"`
	RunID      *string `json:"runId"`
	NodeID     string  `json:"nodeId"`
	Attempt    int64   `json:"attempt"`
	AgentID    *string `json:"agentId"`
	Status     string  `json:"status"`
	Output     *string `json:"output"`
	Branch     *string `json:"branch"`
	Error      *string `json:"error"`
	StartedAt  *string `json:"startedAt"`
	EndedAt    *string `json:"endedAt"`
	Waiting    bool    `json:"waiting,omitempty"`
}

// StoredWorkflowRun is one stored run plus the graph snapshot it
// started from (Bun StoredWorkflowRun). The extra fields never
// serialize.
type StoredWorkflowRun struct {
	WorkflowRun
	Graph        *WorkflowGraph `json:"-"`
	FromNodeID   *string        `json:"-"`
	ScheduledFor *string        `json:"-"`
	Payload      *string        `json:"-"`
}

// StoredWorkflowStep is one stored step attempt plus the columns
// the runner needs but the wire codec does not carry (Bun
// StoredWorkflowStep).
type StoredWorkflowStep struct {
	WorkflowStep
	Kind       string  `json:"-"`
	Input      string  `json:"-"`
	DeliveryID *string `json:"-"`
	TurnID     *string `json:"-"`
	CreatedAt  string  `json:"-"`
	Sequence   int64   `json:"-"`
}

// WorkflowRunDetail is the run route answer (`{run, steps}`).
type WorkflowRunDetail struct {
	Run   WorkflowRun    `json:"run"`
	Steps []WorkflowStep `json:"steps"`
}

// WorkflowRunPage is the runs route answer (the `runPage` codec:
// runs capped at 50, solo steps at 50, cursor capped by the codec's
// string(64)).
type WorkflowRunPage struct {
	Runs       []WorkflowRunDetail `json:"runs"`
	SoloSteps  []WorkflowStep      `json:"soloSteps"`
	NextBefore *string             `json:"nextBefore"`
}

// workflowRunPageLimit is the runs codec's ordinal(50) bound.
const workflowRunPageLimit = 50

// workflowRunStepLimit is WORKFLOW_RUN_STEP_LIMIT: the run-detail
// steps list cap on the wire codec.
const workflowRunStepLimit = 2000

// Workflow run/step statuses (the Bun WORKFLOW_RUN_STATUSES /
// WORKFLOW_STEP_STATUSES unions). workflowRunStatuses already lives
// in workflows_store.go for the summary projection.

// workflowRunOpenStatuses are the non-terminal run statuses (Bun
// OPEN_RUN_STATUSES); workflowStepOpenStatuses the step ones
// (Bun OPEN_STEP_STATUSES).
var (
	workflowRunOpenStatuses  = []string{"running", "approval", "stopping"}
	workflowStepOpenStatuses = []string{"running", "approval"}
)

func workflowRunIsOpen(status string) bool {
	for _, candidate := range workflowRunOpenStatuses {
		if candidate == status {
			return true
		}
	}
	return false
}

func workflowStepIsOpen(status string) bool {
	for _, candidate := range workflowStepOpenStatuses {
		if candidate == status {
			return true
		}
	}
	return false
}

// workflowRunsSchema mirrors Bun migration 0046 (WORKFLOW_SCHEMA_SQL)
// for the run tables, updated to the fork-pinned latest schema:
// the wider run-source check and the steps' settings_json /
// sources_json columns. IF NOT EXISTS throughout, because the same
// text is the migration and the tail of the latest schema. The
// output-delivery and github tables stay with their satellites.
var workflowRunsSchema = []string{
	`CREATE TABLE IF NOT EXISTS workflow_trigger_webhooks (
		workflow_id TEXT NOT NULL,
		node_id TEXT NOT NULL,
		route_id TEXT NOT NULL UNIQUE,
		secret_ciphertext TEXT NOT NULL,
		url TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY(workflow_id, node_id),
		FOREIGN KEY(workflow_id, node_id) REFERENCES workflow_triggers(workflow_id, node_id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS workflow_webhook_receipts (
		receipt_id TEXT PRIMARY KEY,
		workflow_id TEXT NOT NULL REFERENCES workflows(workflow_id) ON DELETE CASCADE,
		node_id TEXT NOT NULL,
		delivery_id TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('started', 'ignored')),
		reason TEXT CHECK(reason IS NULL OR reason IN ('busy', 'refused')),
		run_id TEXT,
		received_at TEXT NOT NULL,
		UNIQUE(workflow_id, node_id, delivery_id)
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_webhook_receipts_received ON workflow_webhook_receipts(received_at)`,
	`CREATE TABLE IF NOT EXISTS workflow_runs (
		run_id TEXT PRIMARY KEY,
		workflow_id TEXT NOT NULL REFERENCES workflows(workflow_id) ON DELETE CASCADE,
		number INTEGER NOT NULL CHECK(number >= 1),
		trigger_node_id TEXT,
		from_node_id TEXT,
		source TEXT NOT NULL CHECK(source IN ('manual', 'schedule', 'webhook', 'github', 'discord', 'telegram', 'slack')),
		scheduled_for TEXT,
		idempotency_key TEXT NOT NULL,
		graph_revision INTEGER NOT NULL CHECK(graph_revision >= 0),
		graph_json TEXT NOT NULL CHECK(json_valid(graph_json)),
		payload TEXT,
		status TEXT NOT NULL CHECK(status IN ('running', 'approval', 'stopping', 'done', 'failed', 'stopped')),
		error TEXT,
		started_at TEXT NOT NULL,
		ended_at TEXT,
		updated_at TEXT NOT NULL,
		UNIQUE(workflow_id, number),
		UNIQUE(workflow_id, idempotency_key)
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_runs_recent ON workflow_runs(workflow_id, started_at DESC, run_id)`,
	`CREATE INDEX IF NOT EXISTS workflow_runs_open
		ON workflow_runs(status) WHERE status IN ('running', 'approval', 'stopping')`,
	`CREATE TABLE IF NOT EXISTS workflow_steps (
		step_id TEXT PRIMARY KEY,
		workflow_id TEXT NOT NULL REFERENCES workflows(workflow_id) ON DELETE CASCADE,
		run_id TEXT REFERENCES workflow_runs(run_id) ON DELETE CASCADE,
		node_id TEXT NOT NULL,
		attempt INTEGER NOT NULL CHECK(attempt >= 1),
		request_id TEXT NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('prompt', 'asset', 'llm', 'agent', 'image', 'trigger', 'condition', 'approval',
			'output')),
		agent_id TEXT,
		status TEXT NOT NULL CHECK(status IN ('running', 'approval', 'done', 'failed', 'stopped', 'skipped')),
		delivery_id TEXT,
		turn_id TEXT,
		input TEXT NOT NULL DEFAULT '',
		output TEXT,
		branch TEXT CHECK(branch IS NULL OR branch IN ('yes', 'no')),
		error TEXT,
		started_at TEXT,
		ended_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		settings_json TEXT CHECK(settings_json IS NULL OR json_valid(settings_json)),
		sources_json TEXT CHECK(sources_json IS NULL OR json_valid(sources_json)),
		UNIQUE(workflow_id, request_id)
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS workflow_steps_attempt
		ON workflow_steps(run_id, node_id, attempt) WHERE run_id IS NOT NULL`,
	`CREATE UNIQUE INDEX IF NOT EXISTS workflow_steps_delivery
		ON workflow_steps(delivery_id) WHERE delivery_id IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS workflow_steps_solo
		ON workflow_steps(workflow_id, created_at DESC, step_id) WHERE run_id IS NULL`,
	`CREATE INDEX IF NOT EXISTS workflow_steps_open
		ON workflow_steps(status) WHERE status IN ('running', 'approval')`,
	`CREATE INDEX IF NOT EXISTS workflow_steps_agent ON workflow_steps(agent_id) WHERE agent_id IS NOT NULL`,
}

// EnsureRunsSchema creates the run tables when missing (the base
// workflow tables first: the webhook table references triggers).
// Like EnsureSchema it is cheap when they exist and runs at the
// start of every runs method.
func (s *WorkflowStore) EnsureRunsSchema(ctx context.Context) error {
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	for _, ddl := range workflowRunsSchema {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("workflows: ensure runs schema: %w", err)
		}
	}
	return nil
}

const workflowRunSelect = `
	SELECT run_id, workflow_id, number, trigger_node_id, from_node_id, source, scheduled_for,
		graph_json, payload, status, error, started_at, ended_at
	FROM workflow_runs`

const workflowStepSelect = `
	SELECT step_id, workflow_id, run_id, node_id, attempt, kind, agent_id, status, delivery_id, turn_id, input,
		output, branch, error, started_at, ended_at, created_at, rowid AS sequence
	FROM workflow_steps`

func workflowRunFromRow(row map[string]any) StoredWorkflowRun {
	run := StoredWorkflowRun{
		WorkflowRun: WorkflowRun{
			ID:            rowString(row, "run_id"),
			WorkflowID:    rowString(row, "workflow_id"),
			Number:        rowInt(row, "number"),
			TriggerNodeID: rowStringPtr(row, "trigger_node_id"),
			Source:        rowString(row, "source"),
			Status:        rowString(row, "status"),
			Error:         rowStringPtr(row, "error"),
			StartedAt:     rowString(row, "started_at"),
			EndedAt:       rowStringPtr(row, "ended_at"),
		},
		FromNodeID:   rowStringPtr(row, "from_node_id"),
		ScheduledFor: rowStringPtr(row, "scheduled_for"),
		Payload:      rowStringPtr(row, "payload"),
	}
	if graph, err := decodeStoredWorkflowGraph(rowString(row, "graph_json")); err == nil {
		run.Graph = graph
	} else {
		run.Graph = &WorkflowGraph{Nodes: []WorkflowNode{}, Edges: []WorkflowEdge{}, Strokes: []WorkflowStroke{}}
	}
	return run
}

func workflowStepFromRow(row map[string]any) StoredWorkflowStep {
	branch := rowStringPtr(row, "branch")
	if branch != nil && *branch != "yes" && *branch != "no" {
		branch = nil
	}
	return StoredWorkflowStep{
		WorkflowStep: WorkflowStep{
			ID:         rowString(row, "step_id"),
			WorkflowID: rowString(row, "workflow_id"),
			RunID:      rowStringPtr(row, "run_id"),
			NodeID:     rowString(row, "node_id"),
			Attempt:    rowInt(row, "attempt"),
			AgentID:    rowStringPtr(row, "agent_id"),
			Status:     rowString(row, "status"),
			Output:     rowStringPtr(row, "output"),
			Branch:     branch,
			Error:      rowStringPtr(row, "error"),
			StartedAt:  rowStringPtr(row, "started_at"),
			EndedAt:    rowStringPtr(row, "ended_at"),
		},
		Kind:       rowString(row, "kind"),
		Input:      rowString(row, "input"),
		DeliveryID: rowStringPtr(row, "delivery_id"),
		TurnID:     rowStringPtr(row, "turn_id"),
		CreatedAt:  rowString(row, "created_at"),
		Sequence:   rowInt(row, "sequence"),
	}
}

// NewWorkflowRun is the startRun input (Bun NewWorkflowRun minus the
// scheduled/webhook origins no producer here starts yet; Source is
// carried for the retry-in-run path).
type NewWorkflowRun struct {
	WorkflowID     string
	TriggerNodeID  *string
	FromNodeID     *string
	Source         string
	ScheduledFor   *string
	IdempotencyKey string
	Revision       int64
	Graph          *WorkflowGraph
	Payload        *string
}

// StartRun inserts one run (Bun WorkflowRunStore.startRun): an
// existing (workflow_id, idempotency_key) row answers created=false
// with that run; otherwise the workflow's next_run_number numbers
// the new row. An unknown workflow answers ErrWorkflowNotFound.
func (s *WorkflowStore) StartRun(ctx context.Context, input NewWorkflowRun) (StoredWorkflowRun, bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return StoredWorkflowRun{}, false, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return StoredWorkflowRun{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var existingID string
	err = tx.QueryRowContext(ctx,
		"SELECT run_id FROM workflow_runs WHERE workflow_id = ? AND idempotency_key = ?",
		input.WorkflowID, input.IdempotencyKey).Scan(&existingID)
	if err == nil {
		if err := tx.Rollback(); err != nil {
			return StoredWorkflowRun{}, false, err
		}
		run, found, readErr := s.RunByID(ctx, existingID)
		if readErr != nil {
			return StoredWorkflowRun{}, false, readErr
		}
		if !found {
			return StoredWorkflowRun{}, false, ErrWorkflowRunNotFound
		}
		return *run, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return StoredWorkflowRun{}, false, err
	}
	var number int64
	err = tx.QueryRowContext(ctx,
		`UPDATE workflows SET next_run_number = next_run_number + 1
		 WHERE workflow_id = ? RETURNING next_run_number - 1`,
		input.WorkflowID).Scan(&number)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredWorkflowRun{}, false, ErrWorkflowNotFound
	}
	if err != nil {
		return StoredWorkflowRun{}, false, err
	}
	graphJSON, err := json.Marshal(input.Graph)
	if err != nil {
		return StoredWorkflowRun{}, false, err
	}
	runID := s.createID()
	now := nowRFC3339Millis()
	source := input.Source
	if source == "" {
		source = "manual"
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO workflow_runs (run_id, workflow_id, number, trigger_node_id, from_node_id, source, scheduled_for,
			idempotency_key, graph_revision, graph_json, payload, status, started_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'running', ?, ?)`,
		runID, input.WorkflowID, number, stringPtrOrNil(input.TriggerNodeID), stringPtrOrNil(input.FromNodeID),
		source, stringPtrOrNil(input.ScheduledFor), input.IdempotencyKey, input.Revision,
		string(graphJSON), stringPtrOrNil(input.Payload), now, now); err != nil {
		return StoredWorkflowRun{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return StoredWorkflowRun{}, false, err
	}
	run, found, err := s.RunByID(ctx, runID)
	if err != nil {
		return StoredWorkflowRun{}, false, err
	}
	if !found {
		return StoredWorkflowRun{}, false, ErrWorkflowRunNotFound
	}
	return *run, true, nil
}

func stringPtrOrNil(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// AddRunVersion snapshots the run's starting graph as a `run`
// version (Bun store.addRunVersion, called from startRun's created
// callback), pruning to the newest workflowMaxVersions.
func (s *WorkflowStore) AddRunVersion(ctx context.Context, workflowID string, revision int64, graph *WorkflowGraph) error {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.addVersionTx(ctx, tx, workflowID, revision, "run", graph, nowRFC3339Millis()); err != nil {
		return err
	}
	return tx.Commit()
}

// RunByID reads one stored run, or (nil, false, nil) when unknown.
func (s *WorkflowStore) RunByID(ctx context.Context, runID string) (*StoredWorkflowRun, bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx, workflowRunSelect+" WHERE run_id = ?", runID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	run := workflowRunFromRow(rows[0])
	return &run, true, nil
}

// RunPageRow is one stored run with its steps resolved by the
// caller (the store returns runs; steps ride StepsOfRun).
type workflowRunCursor struct {
	startedAt string
	runID     string
}

// parseWorkflowRunCursor mirrors Bun runCursor: the cursor is
// "<startedAt>|<runId>"; without a bar the whole value is the
// startedAt and the runId is "".
func parseWorkflowRunCursor(before string) workflowRunCursor {
	bar := strings.LastIndex(before, "|")
	if bar < 0 {
		return workflowRunCursor{startedAt: before}
	}
	return workflowRunCursor{startedAt: before[:bar], runID: before[bar+1:]}
}

// RunsPage returns one page of stored runs newest first (Bun
// WorkflowRunStore.page order: started_at DESC, run_id DESC) plus
// whether a further page exists (the limit+1 probe).
func (s *WorkflowStore) RunsPage(ctx context.Context, workflowID string, before *string, limit int) ([]StoredWorkflowRun, bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, false, err
	}
	var rows []map[string]any
	var err error
	if before == nil {
		rows, err = s.db.Query(ctx,
			workflowRunSelect+` WHERE workflow_id = ? ORDER BY started_at DESC, run_id DESC LIMIT ?`,
			workflowID, limit+1)
	} else {
		cursor := parseWorkflowRunCursor(*before)
		rows, err = s.db.Query(ctx,
			workflowRunSelect+` WHERE workflow_id = ?
			 AND (started_at < ? OR (started_at = ? AND run_id < ?))
			 ORDER BY started_at DESC, run_id DESC LIMIT ?`,
			workflowID, cursor.startedAt, cursor.startedAt, cursor.runID, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]StoredWorkflowRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, workflowRunFromRow(row))
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return out, hasMore, nil
}

// StepsOfRun returns one run's steps in Bun order (created_at,
// attempt, step_id).
func (s *WorkflowStore) StepsOfRun(ctx context.Context, runID string) ([]StoredWorkflowStep, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		workflowStepSelect+" WHERE run_id = ? ORDER BY created_at, attempt, step_id", runID)
	if err != nil {
		return nil, err
	}
	out := make([]StoredWorkflowStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, workflowStepFromRow(row))
	}
	return out, nil
}

// StepByID reads one stored step, or (nil, false, nil) when unknown.
func (s *WorkflowStore) StepByID(ctx context.Context, stepID string) (*StoredWorkflowStep, bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx, workflowStepSelect+" WHERE step_id = ?", stepID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	step := workflowStepFromRow(rows[0])
	return &step, true, nil
}

// SoloSteps returns the newest solo (run_id IS NULL) steps of a
// workflow (Bun page's soloSteps: created_at DESC, step_id DESC).
func (s *WorkflowStore) SoloSteps(ctx context.Context, workflowID string, limit int) ([]StoredWorkflowStep, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		workflowStepSelect+` WHERE workflow_id = ? AND run_id IS NULL
		 ORDER BY created_at DESC, step_id DESC LIMIT ?`, workflowID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]StoredWorkflowStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, workflowStepFromRow(row))
	}
	return out, nil
}

// latestStepsByStatus mirrors Bun latestDone/latestSettled: the
// newest step per node among the given statuses (an idempotent solo
// step keeps its place: rows are walked in order and later rows
// overwrite earlier ones in the map).
func (s *WorkflowStore) latestStepsByStatus(ctx context.Context, workflowID string, statuses []string) (map[string]StoredWorkflowStep, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return nil, err
	}
	placeholders := make([]string, len(statuses))
	args := []any{workflowID}
	for i, status := range statuses {
		placeholders[i] = "?"
		args = append(args, status)
	}
	rows, err := s.db.Query(ctx,
		workflowStepSelect+" WHERE workflow_id = ? AND status IN ("+strings.Join(placeholders, ", ")+")"+
			" ORDER BY created_at, attempt, step_id", args...)
	if err != nil {
		return nil, err
	}
	out := map[string]StoredWorkflowStep{}
	for _, row := range rows {
		step := workflowStepFromRow(row)
		out[step.NodeID] = step
	}
	return out, nil
}

// LatestDoneSteps returns the newest done step per node of a
// workflow (Bun latestDone, minus its reused-request-id filter:
// solo inputs only read these as answer sources, documented in
// workflows_runs.go).
func (s *WorkflowStore) LatestDoneSteps(ctx context.Context, workflowID string) (map[string]StoredWorkflowStep, error) {
	return s.latestStepsByStatus(ctx, workflowID, []string{"done"})
}

// LatestSettledSteps returns the newest done/failed/stopped step
// per node (Bun latestSettled).
func (s *WorkflowStore) LatestSettledSteps(ctx context.Context, workflowID string) (map[string]StoredWorkflowStep, error) {
	return s.latestStepsByStatus(ctx, workflowID, []string{"done", "failed", "stopped"})
}

// NewWorkflowStep is the addStep input (Bun NewWorkflowStep minus
// settings/sources: no producer here resolves per-step settings or
// answer sources yet, so both columns stay NULL — a documented
// simplification; the step-settings satellite owns them).
type NewWorkflowStep struct {
	WorkflowID string
	RunID      *string
	NodeID     string
	Kind       string
	RequestID  string
	AgentID    *string
	Status     string
	Input      string
	Output     *string
	Branch     *string
	Error      *string
}

// AddStep inserts one step attempt (Bun WorkflowRunStore.addStep):
// an existing (workflow_id, request_id) row answers that step
// unchanged (the idempotency the routes rely on). The attempt is 1
// for solo steps, else max(attempt)+1 for (run, node).
func (s *WorkflowStore) AddStep(ctx context.Context, input NewWorkflowStep) (StoredWorkflowStep, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return StoredWorkflowStep{}, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return StoredWorkflowStep{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var existingID string
	err = tx.QueryRowContext(ctx,
		"SELECT step_id FROM workflow_steps WHERE workflow_id = ? AND request_id = ?",
		input.WorkflowID, input.RequestID).Scan(&existingID)
	if err == nil {
		if err := tx.Rollback(); err != nil {
			return StoredWorkflowStep{}, err
		}
		step, found, readErr := s.StepByID(ctx, existingID)
		if readErr != nil {
			return StoredWorkflowStep{}, readErr
		}
		if !found {
			return StoredWorkflowStep{}, ErrWorkflowStepNotFound
		}
		return *step, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return StoredWorkflowStep{}, err
	}
	attempt := int64(1)
	if input.RunID != nil {
		if err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(attempt), 0) + 1 FROM workflow_steps WHERE run_id = ? AND node_id = ?",
			*input.RunID, input.NodeID).Scan(&attempt); err != nil {
			return StoredWorkflowStep{}, err
		}
	}
	stepID := s.createID()
	now := nowRFC3339Millis()
	var endedAt any
	if !workflowStepIsOpen(input.Status) {
		endedAt = now
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO workflow_steps (step_id, workflow_id, run_id, node_id, attempt, request_id, kind, agent_id, status,
		  input, settings_json, sources_json, output, branch, error, started_at, ended_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?, ?, ?, ?, ?, ?)`,
		stepID, input.WorkflowID, stringPtrOrNil(input.RunID), input.NodeID, attempt, input.RequestID,
		input.Kind, stringPtrOrNil(input.AgentID), input.Status, input.Input,
		stringPtrOrNil(input.Output), stringPtrOrNil(input.Branch), stringPtrOrNil(input.Error),
		now, endedAt, now, now); err != nil {
		return StoredWorkflowStep{}, err
	}
	if err := tx.Commit(); err != nil {
		return StoredWorkflowStep{}, err
	}
	step, found, err := s.StepByID(ctx, stepID)
	if err != nil {
		return StoredWorkflowStep{}, err
	}
	if !found {
		return StoredWorkflowStep{}, ErrWorkflowStepNotFound
	}
	return *step, nil
}

// WorkflowStepEnd is one settle (Bun WorkflowStepEnd): a terminal
// status plus the output/branch/error to store.
type WorkflowStepEnd struct {
	Status string
	Output *string
	Branch *string
	Error  *string
}

// SettleStep ends one open step (Bun settleStep: only from an open
// status, so a stale completion never overwrites a stop). It
// reports whether a row changed.
func (s *WorkflowStore) SettleStep(ctx context.Context, stepID string, end WorkflowStepEnd) (bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return false, err
	}
	now := nowRFC3339Millis()
	result, err := s.db.Exec(ctx,
		`UPDATE workflow_steps SET status = ?, output = ?, branch = ?, error = ?, ended_at = ?, updated_at = ?,
		  started_at = COALESCE(started_at, ?)
		 WHERE step_id = ? AND status IN ('running', 'approval')`,
		end.Status, stringPtrOrNil(end.Output), stringPtrOrNil(end.Branch), stringPtrOrNil(end.Error),
		now, now, now, stepID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// AwaitApproval moves one running step to `approval` (Bun
// awaitApproval). It reports whether a row changed.
func (s *WorkflowStore) AwaitApproval(ctx context.Context, stepID string) (bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return false, err
	}
	result, err := s.db.Exec(ctx,
		"UPDATE workflow_steps SET status = 'approval', updated_at = ? WHERE step_id = ? AND status = 'running'",
		nowRFC3339Millis(), stepID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// AttachWorkflowTurn records the turn a runner step ran under (Bun
// attachTurn: only when the stored turn differs).
func (s *WorkflowStore) AttachWorkflowTurn(ctx context.Context, stepID, turnID string) error {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx,
		"UPDATE workflow_steps SET turn_id = ?, updated_at = ? WHERE step_id = ? AND turn_id IS NOT ?",
		turnID, nowRFC3339Millis(), stepID, turnID)
	return err
}

// SetRunStatus applies one run status from an open status (Bun
// setRunStatus: ended_at is set exactly for terminal statuses, and
// a no-change rewrite is suppressed). It reports whether a row
// changed.
func (s *WorkflowStore) SetRunStatus(ctx context.Context, runID, status string, errText *string) (bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return false, err
	}
	now := nowRFC3339Millis()
	var endedAt any
	if !workflowRunIsOpen(status) {
		endedAt = now
	}
	result, err := s.db.Exec(ctx,
		`UPDATE workflow_runs SET status = ?, error = ?, ended_at = ?, updated_at = ?
		 WHERE run_id = ? AND status IN ('running', 'approval', 'stopping')
		   AND (status <> ? OR error IS NOT ?)`,
		status, stringPtrOrNil(errText), endedAt, now, runID, status, stringPtrOrNil(errText))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// ReopenRun returns a terminal run to `running` (Bun reopenRun:
// the retry path). It reports whether a row changed.
func (s *WorkflowStore) ReopenRun(ctx context.Context, runID string) (bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return false, err
	}
	result, err := s.db.Exec(ctx,
		`UPDATE workflow_runs SET status = 'running', error = NULL, ended_at = NULL, updated_at = ?
		 WHERE run_id = ? AND status IN ('done', 'failed', 'stopped')`,
		nowRFC3339Millis(), runID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// RotateWorkflowSecretRow upserts the webhook trigger's sealed
// secret (Bun WebhookRouteStore.rotateWorkflowSecret): the row is
// created only for a `webhook` trigger node, and an existing row
// keeps its route_id and url. It reports whether a row was written.
func (s *WorkflowStore) RotateWorkflowSecretRow(ctx context.Context, workflowID, nodeID, secretCiphertext, routeID string) (bool, error) {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return false, err
	}
	now := nowRFC3339Millis()
	result, err := s.db.Exec(ctx,
		`INSERT INTO workflow_trigger_webhooks (workflow_id, node_id, route_id, secret_ciphertext, url, created_at, updated_at)
		 SELECT workflow_id, node_id, ?, ?, NULL, ?, ? FROM workflow_triggers
		 WHERE workflow_id = ? AND node_id = ? AND kind = 'webhook'
		 ON CONFLICT(workflow_id, node_id) DO UPDATE SET secret_ciphertext = excluded.secret_ciphertext,
		   updated_at = excluded.updated_at`,
		routeID, secretCiphertext, now, now, workflowID, nodeID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// publicWorkflowRun projects a stored run to the wire shape,
// clipping the error text at the codec's stepText bound (Bun route
// clip).
func publicWorkflowRun(run StoredWorkflowRun) WorkflowRun {
	out := run.WorkflowRun
	out.Error = clipWorkflowText(out.Error)
	return out
}

// publicWorkflowStep projects a stored step to the wire shape,
// clipping output/error at the codec bound (Bun memberStep).
func publicWorkflowStep(step StoredWorkflowStep) WorkflowStep {
	out := step.WorkflowStep
	out.Output = clipWorkflowText(out.Output)
	out.Error = clipWorkflowText(out.Error)
	return out
}

func clipWorkflowText(value *string) *string {
	if value == nil {
		return nil
	}
	clipped := truncateUTF16(*value, 32000)
	return &clipped
}
