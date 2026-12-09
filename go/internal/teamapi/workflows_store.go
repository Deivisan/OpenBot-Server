package teamapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Workflows core surface (inventory §6 workflows, §11 L5): the
// `workflows-v1` graph CRUD over the same SQLite tables the Bun host
// writes (migration 0046-workflows.ts plus the paused column of the
// later paused migration, at fork pin 5221b9a222). A Bun-written
// userData database already carries these tables and rows, so
// workflows created by the Bun host are read here (and vice versa).
// Tables are created with CREATE TABLE IF NOT EXISTS on first use, the
// pattern the channels store follows for shared Bun/Go databases.
//
// Scope of this lane: list/get/create/rename/delete/save-graph and
// the version history (versions/version-graph/restore-version) over
// this store — the base CRUD. The run engine routes (start-run,
// run-step, stop-step, stop-run, retry-step, decide, runs, run) and
// the webhook-secret rotation have no producer yet and stay declared
// but unserved; `workflows-v1` is therefore NOT announced until the
// runs land (see workflows.go). The satellite modules (media,
// github, chats, channels, answers, files, presence) stay deferred.
//
// Deliberate simplifications against the Bun store, all inert while
// no run engine exists here:
//   - schedule triggers carry next_due_at NULL (Bun computes the next
//     occurrence; no scheduler consumes it in this host yet) and
//     graph saves do not normalize schedules (prepareWorkflowSchedules)
//     — the wire schedule shape is validated, not rewritten.
//   - webhook trigger side rows (workflow_trigger_webhooks) and route
//     revocations are not written; the triggers list still joins that
//     table when a Bun-written database carries it.
//   - assertKnownValues (per-node-kind field schemas) is not enforced
//     on write; the wire field bounds (count, name and value lengths)
//     are. Unknown field values therefore persist here; the runner
//     lane owns that refusal.
//   - workflowGraphFormat computes rules 2 (output names) and 4 (clip
//     assets) but not rule 3 (trigger-field answers, which needs the
//     answers satellite's source analysis); format can under-report
//     3 as 1. hostFormat is the Bun WORKFLOW_FORMAT (4).
//   - Bun-written nodes of a kind this host does not know are read
//     back leniently (kind preserved) instead of becoming locked note
//     placeholders; such workflows stay editable here.

// ErrWorkflowNotFound marks an unknown workflow id. Handlers map it
// to 404 (Bun answers the same for a workflow the viewer cannot see).
var ErrWorkflowNotFound = &Error{Code: "not_found", Message: "workflow not found", Status: 404}

// ErrWorkflowVersionNotFound marks an unknown version id.
var ErrWorkflowVersionNotFound = &Error{Code: "not_found", Message: "workflow version not found", Status: 404}

// WorkflowPoint is one canvas coordinate (wire `at:{x,y}` and stroke
// points). Coordinates are bounded by |v| <= 1_000_000 on decode.
type WorkflowPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// WorkflowNodeSize is the optional node size: any subset of
// width/height/font (each finite, > 0, <= 100_000).
type WorkflowNodeSize struct {
	Width  *float64 `json:"width,omitempty"`
	Height *float64 `json:"height,omitempty"`
	Font   *float64 `json:"font,omitempty"`
}

// WorkflowNode is one graph node. Fields holds the node-kind fields
// (string | number | boolean values only); Schedule is the raw
// trigger schedule JSON (validated on decode, kept verbatim).
type WorkflowNode struct {
	ID       string            `json:"id"`
	Kind     string            `json:"kind"`
	At       WorkflowPoint     `json:"at"`
	Size     *WorkflowNodeSize `json:"size,omitempty"`
	Locked   bool              `json:"locked,omitempty"`
	Fields   map[string]any    `json:"fields"`
	Schedule json.RawMessage   `json:"schedule,omitempty"`
}

// WorkflowEdge is one typed connection between two step nodes.
type WorkflowEdge struct {
	ID     string  `json:"id"`
	From   string  `json:"from"`
	To     string  `json:"to"`
	Type   string  `json:"type"`
	Branch *string `json:"branch,omitempty"`
}

// WorkflowStroke is one freehand canvas stroke.
type WorkflowStroke struct {
	ID     string          `json:"id"`
	Brush  string          `json:"brush"`
	Color  string          `json:"color"`
	Width  float64         `json:"width"`
	Points []WorkflowPoint `json:"points"`
}

// WorkflowGraph is the editor graph: nodes, edges and strokes, in the
// order the editor sent them.
type WorkflowGraph struct {
	Nodes   []WorkflowNode   `json:"nodes"`
	Edges   []WorkflowEdge   `json:"edges"`
	Strokes []WorkflowStroke `json:"strokes"`
}

// WorkflowLastRun is the summary's latest run projection.
type WorkflowLastRun struct {
	Status string `json:"status"`
	At     string `json:"at"`
}

// WorkflowSummary is one list row (cap 10_000 on the wire codec).
// Paused is emitted only when true (the codec's `paused` field
// accepts only the literal true).
type WorkflowSummary struct {
	ID        string           `json:"id"`
	Title     string           `json:"title"`
	Steps     int64            `json:"steps"`
	UpdatedAt string           `json:"updatedAt"`
	LastRun   *WorkflowLastRun `json:"lastRun"`
	Paused    bool             `json:"paused,omitempty"`
}

// WorkflowTriggerState is one trigger row of a workflow detail.
type WorkflowTriggerState struct {
	NodeID     string  `json:"nodeId"`
	Type       string  `json:"type"`
	NextDueAt  *string `json:"nextDueAt"`
	WebhookURL *string `json:"webhookUrl"`
}

// WorkflowDetail is the get/create/restore answer plus the
// save-graph conflict: summary, graph, optimistic-lock revision and
// the trigger states.
type WorkflowDetail struct {
	Summary    WorkflowSummary        `json:"summary"`
	Graph      WorkflowGraph          `json:"graph"`
	Revision   int64                  `json:"revision"`
	Triggers   []WorkflowTriggerState `json:"triggers"`
	Format     int64                  `json:"format"`
	HostFormat int64                  `json:"hostFormat"`
}

// WorkflowVersion is one stored graph snapshot row.
type WorkflowVersion struct {
	ID       string `json:"id"`
	At       string `json:"at"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
}

// workflowHostFormat is the Bun WORKFLOW_FORMAT (ipc-workflow-format).
const workflowHostFormat = 4

// workflowAutoVersionInterval mirrors WORKFLOW_AUTO_VERSION_INTERVAL_MS
// (5 minutes): a save mints an `auto` version only when the newest
// version is older than this (or none exists).
const workflowAutoVersionInterval = 5 * time.Minute

// workflowMaxVersions mirrors WORKFLOW_MAX_VERSIONS: versions are
// pruned to the newest 50 on every insert.
const workflowMaxVersions = 50

// workflowNodeKinds are the 12 kinds the Bun schema and codecs accept.
var workflowNodeKinds = map[string]bool{
	"text": true, "prompt": true, "asset": true, "llm": true,
	"agent": true, "image": true, "trigger": true, "condition": true,
	"approval": true, "output": true, "note": true, "shape": true,
}

// workflowAnnotationKinds are the non-step kinds: edges may not touch
// them, and they do not count as summary steps.
var workflowAnnotationKinds = map[string]bool{"text": true, "note": true, "shape": true}

type workflowPorts struct{ in, out []string }

var workflowAllPorts = []string{"text", "image", "file"}

// workflowPortsByKind mirrors WORKFLOW_PORTS (ipc-workflows.ts).
var workflowPortsByKind = map[string]workflowPorts{
	"trigger":   {in: nil, out: []string{"text"}},
	"prompt":    {in: []string{"text"}, out: []string{"text"}},
	"asset":     {in: workflowAllPorts, out: workflowAllPorts},
	"llm":       {in: workflowAllPorts, out: []string{"text"}},
	"agent":     {in: workflowAllPorts, out: []string{"text"}},
	"image":     {in: []string{"text", "image", "file"}, out: []string{"image", "file"}},
	"condition": {in: []string{"text"}, out: []string{"text"}},
	"approval":  {in: []string{"text"}, out: []string{"text"}},
	"output":    {in: workflowAllPorts, out: nil},
	"text":      {in: nil, out: nil},
	"note":      {in: nil, out: nil},
	"shape":     {in: nil, out: nil},
}

var workflowRunStatuses = map[string]bool{
	"running": true, "approval": true, "stopping": true,
	"done": true, "failed": true, "stopped": true,
}

// workflowGraphProblem mirrors workflowGraphProblem (ipc-workflows.ts):
// "" when runnable, else the problem key ("annotation", "port",
// "branch", "condition-branch" or "duplicate").
func workflowGraphProblem(graph *WorkflowGraph) string {
	kinds := make(map[string]string, len(graph.Nodes))
	for _, node := range graph.Nodes {
		kinds[node.ID] = node.Kind
	}
	seen := map[string]bool{}
	for _, edge := range graph.Edges {
		fromKind, fromOK := kinds[edge.From]
		toKind, toOK := kinds[edge.To]
		if !fromOK || !toOK {
			return "port"
		}
		if workflowAnnotationKinds[fromKind] || workflowAnnotationKinds[toKind] {
			return "annotation"
		}
		if !workflowPortContains(workflowPortsByKind[fromKind].out, edge.Type) ||
			!workflowPortContains(workflowPortsByKind[toKind].in, edge.Type) {
			return "port"
		}
		if fromKind == "condition" {
			if edge.Branch == nil {
				return "condition-branch"
			}
		} else if edge.Branch != nil {
			return "branch"
		}
		branch := ""
		if edge.Branch != nil {
			branch = *edge.Branch
		}
		key := edge.From + "\x00" + edge.To + "\x00" + edge.Type + "\x00" + branch
		if seen[key] {
			return "duplicate"
		}
		seen[key] = true
	}
	return ""
}

func workflowPortContains(ports []string, port string) bool {
	for _, candidate := range ports {
		if candidate == port {
			return true
		}
	}
	return false
}

// errWorkflowGraphRefused renders a graph problem as the Bun store's
// refused WorkflowStoreError (400 on the wire).
func errWorkflowGraphRefused(problem string) error {
	switch problem {
	case "annotation":
		return errInvalid("workflow graph edge touches an annotation node")
	case "port":
		return errInvalid("workflow graph edge port is not connected")
	case "branch":
		return errInvalid("workflow graph edge branch is only allowed from a condition")
	case "condition-branch":
		return errInvalid("workflow graph condition edge needs a branch")
	case "duplicate":
		return errInvalid("workflow graph has a duplicate edge")
	default:
		return errInvalid("invalid workflow graph")
	}
}

var workflowNameTemplate = regexp.MustCompile(`\{\{\s*[A-Za-z_][A-Za-z0-9_]{0,39}\s*\}\}`)

// workflowGraphFormat mirrors workflowGraphFormat rules 2 and 4 (see
// the file header for the rule-3 simplification).
func workflowGraphFormat(graph *WorkflowGraph) int64 {
	format := int64(1)
	for _, node := range graph.Nodes {
		if node.Kind == "asset" {
			if media, ok := node.Fields["media"].(string); ok && (media == "video" || media == "audio") {
				return workflowHostFormat
			}
		}
		if node.Kind != "output" {
			continue
		}
		if message, ok := node.Fields["message"].(string); ok && strings.TrimSpace(message) != "" {
			format = 2
		}
		for _, name := range []string{"title", "labels", "person"} {
			if value, ok := node.Fields[name].(string); ok && workflowNameTemplate.MatchString(value) {
				format = 2
			}
		}
	}
	return format
}

// workflowNodeAgentID mirrors nodeAgentId: the fields.agentId string
// of an `agent` node, "" otherwise.
func workflowNodeAgentID(node WorkflowNode) string {
	if node.Kind != "agent" {
		return ""
	}
	if agentID, ok := node.Fields["agentId"].(string); ok && agentID != "" {
		return agentID
	}
	return ""
}

// workflowGraphAgentIDs is graphAgentIds: every agent node id, in
// node order (duplicates kept, like the Bun flatMap).
func workflowGraphAgentIDs(graph *WorkflowGraph) []string {
	ids := []string{}
	for _, node := range graph.Nodes {
		if agentID := workflowNodeAgentID(node); agentID != "" {
			ids = append(ids, agentID)
		}
	}
	return ids
}

// WorkflowStore is the workflows SQL store over the shared userData
// database.
type WorkflowStore struct {
	db       *store.DB
	createID func() string
}

// NewWorkflowStore builds the store over an open database.
func NewWorkflowStore(db *store.DB) *WorkflowStore {
	return &WorkflowStore{db: db, createID: newUUID}
}

// workflowSchema mirrors Bun migration 0046 (WORKFLOW_SCHEMA_SQL) for
// the base-CRUD tables, plus the paused column the later paused
// migration adds to `workflows`. IF NOT EXISTS throughout, because
// the same text is the migration and the tail of the latest schema.
// The run/step/webhook tables stay with their own producers: they
// are read here only when a Bun-written database already has them.
var workflowSchema = []string{
	`CREATE TABLE IF NOT EXISTS workflows (
		workflow_id TEXT PRIMARY KEY,
		title TEXT NOT NULL CHECK(length(title) BETWEEN 1 AND 160),
		graph_revision INTEGER NOT NULL DEFAULT 0 CHECK(graph_revision >= 0),
		strokes_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(strokes_json)),
		next_run_number INTEGER NOT NULL DEFAULT 1 CHECK(next_run_number >= 1),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
		, paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0, 1)))`,
	`CREATE TABLE IF NOT EXISTS workflow_nodes (
		workflow_id TEXT NOT NULL REFERENCES workflows(workflow_id) ON DELETE CASCADE,
		node_id TEXT NOT NULL,
		position INTEGER NOT NULL CHECK(position >= 0),
		kind TEXT NOT NULL CHECK(kind IN ('text', 'prompt', 'asset', 'llm', 'agent', 'image', 'trigger', 'condition',
			'approval', 'output', 'note', 'shape')),
		agent_id TEXT,
		x REAL NOT NULL,
		y REAL NOT NULL,
		width REAL,
		height REAL,
		font REAL,
		locked INTEGER NOT NULL DEFAULT 0 CHECK(locked IN (0, 1)),
		fields_json TEXT NOT NULL CHECK(json_valid(fields_json)),
		schedule_json TEXT CHECK(schedule_json IS NULL OR (kind = 'trigger' AND json_valid(schedule_json))),
		PRIMARY KEY(workflow_id, node_id)
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_nodes_agent ON workflow_nodes(agent_id) WHERE agent_id IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS workflow_edges (
		workflow_id TEXT NOT NULL,
		edge_id TEXT NOT NULL,
		position INTEGER NOT NULL CHECK(position >= 0),
		from_node_id TEXT NOT NULL,
		to_node_id TEXT NOT NULL,
		port_type TEXT NOT NULL CHECK(port_type IN ('text', 'image', 'file')),
		branch TEXT CHECK(branch IS NULL OR branch IN ('yes', 'no')),
		CHECK(from_node_id <> to_node_id),
		PRIMARY KEY(workflow_id, edge_id),
		FOREIGN KEY(workflow_id, from_node_id) REFERENCES workflow_nodes(workflow_id, node_id) ON DELETE CASCADE,
		FOREIGN KEY(workflow_id, to_node_id) REFERENCES workflow_nodes(workflow_id, node_id) ON DELETE CASCADE
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_edges_from ON workflow_edges(workflow_id, from_node_id)`,
	`CREATE INDEX IF NOT EXISTS workflow_edges_to ON workflow_edges(workflow_id, to_node_id)`,
	`CREATE TABLE IF NOT EXISTS workflow_versions (
		version_id TEXT PRIMARY KEY,
		workflow_id TEXT NOT NULL REFERENCES workflows(workflow_id) ON DELETE CASCADE,
		graph_revision INTEGER NOT NULL CHECK(graph_revision >= 0),
		kind TEXT NOT NULL CHECK(kind IN ('auto', 'restore', 'run')),
		graph_json TEXT NOT NULL CHECK(json_valid(graph_json)),
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_versions_recent ON workflow_versions(workflow_id, created_at DESC, version_id)`,
	`CREATE TABLE IF NOT EXISTS workflow_triggers (
		workflow_id TEXT NOT NULL,
		node_id TEXT NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('manual', 'schedule', 'webhook')),
		timezone TEXT,
		schedule_json TEXT CHECK(schedule_json IS NULL OR json_valid(schedule_json)),
		next_due_at TEXT,
		updated_at TEXT NOT NULL,
		PRIMARY KEY(workflow_id, node_id),
		FOREIGN KEY(workflow_id, node_id) REFERENCES workflow_nodes(workflow_id, node_id) ON DELETE CASCADE
	)`,
	`CREATE INDEX IF NOT EXISTS workflow_triggers_due
		ON workflow_triggers(next_due_at) WHERE next_due_at IS NOT NULL`,
}

// EnsureSchema creates the workflow tables when missing. It is cheap
// when they exist and runs at the start of every store method, so a
// database without workflow tables reads as empty instead of failing.
func (s *WorkflowStore) EnsureSchema(ctx context.Context) error {
	for _, ddl := range workflowSchema {
		if _, err := s.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("workflows: ensure schema: %w", err)
		}
	}
	return nil
}

func (s *WorkflowStore) workflowTableExists(ctx context.Context, name string) bool {
	exists, err := s.db.TableExists(ctx, name)
	return err == nil && exists
}

// workflowSummarySelect mirrors SUMMARY_SELECT. The last-run columns
// read workflow_runs when the table exists (a Bun-written database);
// a Go-only database without the runs tables projects a null
// lastRun instead of failing.
func (s *WorkflowStore) workflowSummarySelect(ctx context.Context) string {
	lastRunStatus := "NULL"
	lastRunAt := "NULL"
	if s.workflowTableExists(ctx, "workflow_runs") {
		lastRunStatus = `(SELECT r.status FROM workflow_runs AS r WHERE r.workflow_id = w.workflow_id
			ORDER BY r.started_at DESC, r.run_id DESC LIMIT 1)`
		lastRunAt = `(SELECT COALESCE(r.ended_at, r.started_at) FROM workflow_runs AS r WHERE r.workflow_id = w.workflow_id
			ORDER BY r.started_at DESC, r.run_id DESC LIMIT 1)`
	}
	return `SELECT w.workflow_id, w.title, w.graph_revision, w.strokes_json, w.updated_at, w.paused,
		(SELECT COUNT(*) FROM workflow_nodes AS n
			WHERE n.workflow_id = w.workflow_id AND n.kind NOT IN ('text', 'note', 'shape')) AS steps,
		` + lastRunStatus + ` AS last_run_status,
		` + lastRunAt + ` AS last_run_at
		FROM workflows AS w`
}

func workflowSummaryFromRow(row map[string]any) WorkflowSummary {
	summary := WorkflowSummary{
		ID:        rowString(row, "workflow_id"),
		Title:     rowString(row, "title"),
		Steps:     rowInt(row, "steps"),
		UpdatedAt: rowString(row, "updated_at"),
		Paused:    rowInt(row, "paused") == 1,
	}
	status := rowString(row, "last_run_status")
	at := rowString(row, "last_run_at")
	if workflowRunStatuses[status] && at != "" {
		summary.LastRun = &WorkflowLastRun{Status: status, At: at}
	}
	return summary
}

// List returns every workflow summary, newest first (Bun store.list
// order: updated_at DESC, workflow_id).
func (s *WorkflowStore) List(ctx context.Context) ([]WorkflowSummary, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, s.workflowSummarySelect(ctx)+" ORDER BY w.updated_at DESC, w.workflow_id")
	if err != nil {
		return nil, err
	}
	out := make([]WorkflowSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, workflowSummaryFromRow(row))
	}
	return out, nil
}

// AgentIDsByWorkflow returns the graph agent ids per workflow (the
// node agent_id column), for the handlers' hidden-agent visibility
// filter. Workflows without agent nodes are absent from the map.
func (s *WorkflowStore) AgentIDsByWorkflow(ctx context.Context) (map[string][]string, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT workflow_id, agent_id FROM workflow_nodes
		 WHERE kind = 'agent' AND agent_id IS NOT NULL AND agent_id <> ''
		 ORDER BY workflow_id, position, node_id`)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, row := range rows {
		id := rowString(row, "workflow_id")
		out[id] = append(out[id], rowString(row, "agent_id"))
	}
	return out, nil
}

// Detail returns one workflow detail, or (nil, false, nil) when the
// id is unknown.
func (s *WorkflowStore) Detail(ctx context.Context, workflowID string) (*WorkflowDetail, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx, s.workflowSummarySelect(ctx)+" WHERE w.workflow_id = ?", workflowID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	row := rows[0]
	graph, err := s.workflowGraph(ctx, workflowID, rowString(row, "strokes_json"))
	if err != nil {
		return nil, false, err
	}
	triggers, err := s.workflowTriggers(ctx, workflowID)
	if err != nil {
		return nil, false, err
	}
	return &WorkflowDetail{
		Summary:    workflowSummaryFromRow(row),
		Graph:      graph,
		Revision:   rowInt(row, "graph_revision"),
		Triggers:   triggers,
		Format:     workflowGraphFormat(&graph),
		HostFormat: workflowHostFormat,
	}, true, nil
}

// workflowGraph assembles the graph from node/edge rows (position
// order, the editor's order) plus the strokes JSON column.
func (s *WorkflowStore) workflowGraph(ctx context.Context, workflowID, strokesJSON string) (WorkflowGraph, error) {
	graph := WorkflowGraph{
		Nodes:   []WorkflowNode{},
		Edges:   []WorkflowEdge{},
		Strokes: []WorkflowStroke{},
	}
	nodeRows, err := s.db.Query(ctx,
		"SELECT * FROM workflow_nodes WHERE workflow_id = ? ORDER BY position, node_id", workflowID)
	if err != nil {
		return graph, err
	}
	for _, row := range nodeRows {
		node := workflowNodeFromRow(row)
		if node != nil {
			graph.Nodes = append(graph.Nodes, *node)
		}
	}
	edgeRows, err := s.db.Query(ctx,
		"SELECT * FROM workflow_edges WHERE workflow_id = ? ORDER BY position, edge_id", workflowID)
	if err != nil {
		return graph, err
	}
	for _, row := range edgeRows {
		edge := WorkflowEdge{
			ID:   rowString(row, "edge_id"),
			From: rowString(row, "from_node_id"),
			To:   rowString(row, "to_node_id"),
			Type: rowString(row, "port_type"),
		}
		if branch := rowStringPtr(row, "branch"); branch != nil {
			edge.Branch = branch
		}
		graph.Edges = append(graph.Edges, edge)
	}
	if strokesJSON != "" {
		var strokes []WorkflowStroke
		if err := json.Unmarshal([]byte(strokesJSON), &strokes); err == nil && strokes != nil {
			for i := range strokes {
				if strokes[i].Points == nil {
					strokes[i].Points = []WorkflowPoint{}
				}
			}
			graph.Strokes = strokes
		}
	}
	return graph, nil
}

func workflowNodeFromRow(row map[string]any) *WorkflowNode {
	node := &WorkflowNode{
		ID:   rowString(row, "node_id"),
		Kind: rowString(row, "kind"),
		At: WorkflowPoint{
			X: workflowRowFloat(row, "x"),
			Y: workflowRowFloat(row, "y"),
		},
		Fields: map[string]any{},
	}
	if row["width"] != nil || row["height"] != nil || row["font"] != nil {
		size := &WorkflowNodeSize{}
		if row["width"] != nil {
			value := workflowRowFloat(row, "width")
			size.Width = &value
		}
		if row["height"] != nil {
			value := workflowRowFloat(row, "height")
			size.Height = &value
		}
		if row["font"] != nil {
			value := workflowRowFloat(row, "font")
			size.Font = &value
		}
		node.Size = size
	}
	if rowInt(row, "locked") == 1 {
		node.Locked = true
	}
	if raw := rowString(row, "fields_json"); raw != "" {
		var fields map[string]any
		if err := json.Unmarshal([]byte(raw), &fields); err == nil && fields != nil {
			node.Fields = fields
		}
	}
	if raw := rowString(row, "schedule_json"); raw != "" {
		node.Schedule = json.RawMessage(raw)
	}
	return node
}

func workflowRowFloat(row map[string]any, col string) float64 {
	switch v := row[col].(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case string:
		var f float64
		_, _ = fmt.Sscanf(v, "%g", &f)
		return f
	default:
		return 0
	}
}

// workflowTriggers reads the trigger states ordered by node id. The
// webhook URL joins workflow_trigger_webhooks when that table exists
// (Bun-written databases); next_due_at is masked to null while the
// workflow is paused (Bun CASE), and is null in this host because no
// scheduler computes it yet.
func (s *WorkflowStore) workflowTriggers(ctx context.Context, workflowID string) ([]WorkflowTriggerState, error) {
	triggers := []WorkflowTriggerState{}
	urlExpr := "NULL"
	join := ""
	if s.workflowTableExists(ctx, "workflow_trigger_webhooks") {
		urlExpr = "h.url"
		join = " LEFT JOIN workflow_trigger_webhooks AS h ON h.workflow_id = t.workflow_id AND h.node_id = t.node_id"
	}
	rows, err := s.db.Query(ctx, `SELECT t.node_id, t.kind,
		CASE WHEN w.paused = 1 THEN NULL ELSE t.next_due_at END AS next_due_at, `+urlExpr+` AS url
		FROM workflow_triggers AS t
		JOIN workflows AS w ON w.workflow_id = t.workflow_id`+join+`
		WHERE t.workflow_id = ? ORDER BY t.node_id`, workflowID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		triggers = append(triggers, WorkflowTriggerState{
			NodeID:     rowString(row, "node_id"),
			Type:       rowString(row, "kind"),
			NextDueAt:  rowStringPtr(row, "next_due_at"),
			WebhookURL: rowStringPtr(row, "url"),
		})
	}
	return triggers, nil
}

// Create inserts a workflow (title trimmed, like the Bun store) with
// its graph at revision 0 and returns the detail. A nil graph is the
// empty graph.
func (s *WorkflowStore) Create(ctx context.Context, title string, graph *WorkflowGraph, paused bool) (*WorkflowDetail, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	if graph == nil {
		graph = &WorkflowGraph{Nodes: []WorkflowNode{}, Edges: []WorkflowEdge{}, Strokes: []WorkflowStroke{}}
	}
	if problem := workflowGraphProblem(graph); problem != "" {
		return nil, errWorkflowGraphRefused(problem)
	}
	workflowID := s.createID()
	now := nowRFC3339Millis()
	pausedValue := int64(0)
	if paused {
		pausedValue = 1
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO workflows (workflow_id, title, paused, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		workflowID, strings.TrimSpace(title), pausedValue, now, now); err != nil {
		return nil, err
	}
	if err := s.writeGraphTx(ctx, tx, workflowID, graph, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	detail, found, err := s.Detail(ctx, workflowID)
	if err != nil || !found {
		if err == nil {
			err = ErrWorkflowNotFound
		}
		return nil, err
	}
	return detail, nil
}

// Rename trims and stores the new title, bumping updated_at. An
// unknown id answers ErrWorkflowNotFound.
func (s *WorkflowStore) Rename(ctx context.Context, workflowID, title string) (WorkflowSummary, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return WorkflowSummary{}, err
	}
	result, err := s.db.Exec(ctx,
		"UPDATE workflows SET title = ?, updated_at = ? WHERE workflow_id = ?",
		strings.TrimSpace(title), nowRFC3339Millis(), workflowID)
	if err != nil {
		return WorkflowSummary{}, err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return WorkflowSummary{}, err
	} else if changed == 0 {
		return WorkflowSummary{}, ErrWorkflowNotFound
	}
	detail, found, err := s.Detail(ctx, workflowID)
	if err != nil {
		return WorkflowSummary{}, err
	}
	if !found {
		return WorkflowSummary{}, ErrWorkflowNotFound
	}
	return detail.Summary, nil
}

// SetPaused flips the paused flag (the workflows-pause-v1 route) and
// returns the summary. The Bun unpause replan of schedule triggers
// needs the scheduler and stays with the runner lane; next_due_at
// stays null here (see the file header).
func (s *WorkflowStore) SetPaused(ctx context.Context, workflowID string, paused bool) (WorkflowSummary, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return WorkflowSummary{}, err
	}
	value := int64(0)
	if paused {
		value = 1
	}
	result, err := s.db.Exec(ctx,
		"UPDATE workflows SET paused = ?, updated_at = ? WHERE workflow_id = ?",
		value, nowRFC3339Millis(), workflowID)
	if err != nil {
		return WorkflowSummary{}, err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return WorkflowSummary{}, err
	} else if changed == 0 {
		return WorkflowSummary{}, ErrWorkflowNotFound
	}
	detail, found, err := s.Detail(ctx, workflowID)
	if err != nil {
		return WorkflowSummary{}, err
	}
	if !found {
		return WorkflowSummary{}, ErrWorkflowNotFound
	}
	return detail.Summary, nil
}

// Remove deletes the workflow and its graph/version/trigger rows.
// It reports whether a row existed (the Bun store.remove contract).
// Webhook-route revocations are the webhook satellite's side effect
// and are not written here.
func (s *WorkflowStore) Remove(ctx context.Context, workflowID string) (bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return false, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		"DELETE FROM workflow_triggers WHERE workflow_id = ?",
		"DELETE FROM workflow_edges WHERE workflow_id = ?",
		"DELETE FROM workflow_nodes WHERE workflow_id = ?",
		"DELETE FROM workflow_versions WHERE workflow_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, stmt, workflowID); err != nil {
			return false, err
		}
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM workflows WHERE workflow_id = ?", workflowID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed > 0, nil
}

// SaveGraph applies the optimistic-lock graph save: a stale
// baseRevision answers the current detail as the conflict (and
// writes nothing); a matching one writes the graph, bumps the
// revision and mints an `auto` version when the last version is at
// least workflowAutoVersionInterval old (or none exists), pruning
// to workflowMaxVersions. An unknown id answers
// ErrWorkflowNotFound.
func (s *WorkflowStore) SaveGraph(ctx context.Context, workflowID string, baseRevision int64, graph *WorkflowGraph) (revision int64, conflict *WorkflowDetail, err error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return 0, nil, err
	}
	if problem := workflowGraphProblem(graph); problem != "" {
		return 0, nil, errWorkflowGraphRefused(problem)
	}
	now := time.Now().UTC()
	nowText := now.Format("2006-01-02T15:04:05.000Z")
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var current int64
	rowErr := tx.QueryRowContext(ctx,
		"SELECT graph_revision FROM workflows WHERE workflow_id = ?", workflowID).Scan(&current)
	if errors.Is(rowErr, sql.ErrNoRows) {
		return 0, nil, ErrWorkflowNotFound
	}
	if rowErr != nil {
		return 0, nil, rowErr
	}
	if current != baseRevision {
		// Roll back before the Detail read: the pool holds a single
		// connection, so a read inside the transaction would wait on
		// the connection the transaction itself holds.
		_ = tx.Rollback()
		detail, found, detailErr := s.Detail(ctx, workflowID)
		if detailErr != nil {
			return 0, nil, detailErr
		}
		if !found {
			return 0, nil, ErrWorkflowNotFound
		}
		return 0, detail, nil
	}
	if err := s.writeGraphTx(ctx, tx, workflowID, graph, nowText); err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE workflows SET graph_revision = graph_revision + 1, updated_at = ? WHERE workflow_id = ?",
		nowText, workflowID); err != nil {
		return 0, nil, err
	}
	var next int64
	if err := tx.QueryRowContext(ctx,
		"SELECT graph_revision FROM workflows WHERE workflow_id = ?", workflowID).Scan(&next); err != nil {
		return 0, nil, err
	}
	var lastAt sql.NullString
	if err := tx.QueryRowContext(ctx,
		"SELECT MAX(created_at) FROM workflow_versions WHERE workflow_id = ?", workflowID).Scan(&lastAt); err != nil {
		return 0, nil, err
	}
	mint := true
	if lastAt.Valid && lastAt.String != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, lastAt.String); parseErr == nil {
			mint = now.Sub(parsed) >= workflowAutoVersionInterval
		}
	}
	if mint {
		if err := s.addVersionTx(ctx, tx, workflowID, next, "auto", graph, nowText); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return next, nil, nil
}

// Versions lists the stored versions newest first (Bun order:
// created_at DESC, version_id DESC).
func (s *WorkflowStore) Versions(ctx context.Context, workflowID string) ([]WorkflowVersion, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT version_id, graph_revision, kind, created_at FROM workflow_versions
		 WHERE workflow_id = ? ORDER BY created_at DESC, version_id DESC`, workflowID)
	if err != nil {
		return nil, err
	}
	out := make([]WorkflowVersion, 0, len(rows))
	for _, row := range rows {
		out = append(out, WorkflowVersion{
			ID:       rowString(row, "version_id"),
			At:       rowString(row, "created_at"),
			Kind:     rowString(row, "kind"),
			Revision: rowInt(row, "graph_revision"),
		})
	}
	return out, nil
}

// VersionGraph returns the stored graph of one version, or
// (nil, false, nil) when the version is unknown.
func (s *WorkflowStore) VersionGraph(ctx context.Context, workflowID, versionID string) (*WorkflowGraph, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT graph_json FROM workflow_versions WHERE workflow_id = ? AND version_id = ? LIMIT 1",
		workflowID, versionID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	graph, err := decodeStoredWorkflowGraph(rowString(rows[0], "graph_json"))
	if err != nil {
		return nil, false, err
	}
	return graph, true, nil
}

// RestoreVersion snapshots the current graph as a `restore` version,
// writes the version's graph and bumps the revision (Bun store
// order), returning the restored detail. An unknown workflow
// answers ErrWorkflowNotFound; an unknown version answers
// ErrWorkflowVersionNotFound.
func (s *WorkflowStore) RestoreVersion(ctx context.Context, workflowID, versionID string) (*WorkflowDetail, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	nowText := nowRFC3339Millis()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var graphJSON string
	rowErr := tx.QueryRowContext(ctx,
		"SELECT graph_json FROM workflow_versions WHERE workflow_id = ? AND version_id = ?",
		workflowID, versionID).Scan(&graphJSON)
	if errors.Is(rowErr, sql.ErrNoRows) {
		// Distinguish the unknown workflow from the unknown version
		// inside the same transaction (reads stay on the tx conn).
		var exists int
		probeErr := tx.QueryRowContext(ctx,
			"SELECT 1 FROM workflows WHERE workflow_id = ?", workflowID).Scan(&exists)
		if errors.Is(probeErr, sql.ErrNoRows) {
			return nil, ErrWorkflowNotFound
		}
		if probeErr != nil {
			return nil, probeErr
		}
		return nil, ErrWorkflowVersionNotFound
	}
	if rowErr != nil {
		return nil, rowErr
	}
	graph, err := decodeStoredWorkflowGraph(graphJSON)
	if err != nil {
		return nil, err
	}
	if problem := workflowGraphProblem(graph); problem != "" {
		return nil, errWorkflowGraphRefused(problem)
	}
	// Current graph + revision for the restore snapshot. They are
	// read inside the transaction (tx connection), mirroring the
	// Bun store's in-transaction #requireDetail.
	current, err := s.detailInTx(ctx, tx, workflowID)
	if err != nil {
		return nil, err
	}
	if err := s.addVersionTx(ctx, tx, workflowID, current.Revision, "restore", &current.Graph, nowText); err != nil {
		return nil, err
	}
	if err := s.writeGraphTx(ctx, tx, workflowID, graph, nowText); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE workflows SET graph_revision = graph_revision + 1, updated_at = ? WHERE workflow_id = ?",
		nowText, workflowID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	detail, found, err := s.Detail(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrWorkflowNotFound
	}
	return detail, nil
}

// decodeStoredWorkflowGraph parses a workflow_versions graph_json
// (the handlers' graph wire shape, stored verbatim by both hosts).
// Missing slices normalize to empty so the wire renders [].
func decodeStoredWorkflowGraph(raw string) (*WorkflowGraph, error) {
	var graph WorkflowGraph
	if err := json.Unmarshal([]byte(raw), &graph); err != nil {
		return nil, fmt.Errorf("workflows: stored graph is invalid: %w", err)
	}
	if graph.Nodes == nil {
		graph.Nodes = []WorkflowNode{}
	}
	if graph.Edges == nil {
		graph.Edges = []WorkflowEdge{}
	}
	if graph.Strokes == nil {
		graph.Strokes = []WorkflowStroke{}
	}
	for i := range graph.Nodes {
		if graph.Nodes[i].Fields == nil {
			graph.Nodes[i].Fields = map[string]any{}
		}
	}
	for i := range graph.Strokes {
		if graph.Strokes[i].Points == nil {
			graph.Strokes[i].Points = []WorkflowPoint{}
		}
	}
	return &graph, nil
}

// detailInTx reads one detail with tx-local queries (the caller
// holds the transaction). It mirrors Detail without the schema
// probe, which would deadlock on the single-connection pool.
func (s *WorkflowStore) detailInTx(ctx context.Context, tx *sql.Tx, workflowID string) (*WorkflowDetail, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT w.title, w.graph_revision, w.strokes_json, w.updated_at, w.paused,
		 (SELECT COUNT(*) FROM workflow_nodes AS n
		   WHERE n.workflow_id = w.workflow_id AND n.kind NOT IN ('text', 'note', 'shape')) AS steps
		 FROM workflows AS w WHERE w.workflow_id = ?`, workflowID)
	var title, strokes, updated string
	var revision, steps, paused int64
	if err := row.Scan(&title, &revision, &strokes, &updated, &paused, &steps); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrWorkflowNotFound
		}
		return nil, err
	}
	graph := WorkflowGraph{Nodes: []WorkflowNode{}, Edges: []WorkflowEdge{}, Strokes: []WorkflowStroke{}}
	nodeRows, err := tx.QueryContext(ctx,
		"SELECT node_id, kind, x, y, width, height, font, locked, fields_json, schedule_json FROM workflow_nodes WHERE workflow_id = ? ORDER BY position, node_id", workflowID)
	if err != nil {
		return nil, err
	}
	for nodeRows.Next() {
		var id, kind, fieldsJSON string
		var x, y float64
		var width, height, font sql.NullFloat64
		var locked int64
		var schedule sql.NullString
		if err := nodeRows.Scan(&id, &kind, &x, &y, &width, &height, &font, &locked, &fieldsJSON, &schedule); err != nil {
			nodeRows.Close()
			return nil, err
		}
		node := WorkflowNode{
			ID: id, Kind: kind, At: WorkflowPoint{X: x, Y: y},
			Fields: map[string]any{},
		}
		if width.Valid || height.Valid || font.Valid {
			size := &WorkflowNodeSize{}
			if width.Valid {
				size.Width = &width.Float64
			}
			if height.Valid {
				size.Height = &height.Float64
			}
			if font.Valid {
				size.Font = &font.Float64
			}
			node.Size = size
		}
		node.Locked = locked == 1
		if fieldsJSON != "" {
			var fields map[string]any
			if err := json.Unmarshal([]byte(fieldsJSON), &fields); err == nil && fields != nil {
				node.Fields = fields
			}
		}
		if schedule.Valid && schedule.String != "" {
			node.Schedule = json.RawMessage(schedule.String)
		}
		graph.Nodes = append(graph.Nodes, node)
	}
	if err := nodeRows.Err(); err != nil {
		nodeRows.Close()
		return nil, err
	}
	// Close before the next query: the single-connection pool cannot
	// run a second statement while rows are open.
	nodeRows.Close()
	edgeRows, err := tx.QueryContext(ctx,
		"SELECT edge_id, from_node_id, to_node_id, port_type, branch FROM workflow_edges WHERE workflow_id = ? ORDER BY position, edge_id", workflowID)
	if err != nil {
		return nil, err
	}
	defer edgeRows.Close()
	for edgeRows.Next() {
		var id, from, to, port string
		var branch sql.NullString
		if err := edgeRows.Scan(&id, &from, &to, &port, &branch); err != nil {
			return nil, err
		}
		edge := WorkflowEdge{ID: id, From: from, To: to, Type: port}
		if branch.Valid {
			value := branch.String
			edge.Branch = &value
		}
		graph.Edges = append(graph.Edges, edge)
	}
	if err := edgeRows.Err(); err != nil {
		return nil, err
	}
	if strokes != "" {
		var strokeList []WorkflowStroke
		if err := json.Unmarshal([]byte(strokes), &strokeList); err == nil && strokeList != nil {
			graph.Strokes = strokeList
		}
	}
	summary := WorkflowSummary{
		ID: workflowID, Title: title, Steps: steps, UpdatedAt: updated, Paused: paused == 1,
	}
	return &WorkflowDetail{
		Summary:    summary,
		Graph:      graph,
		Revision:   revision,
		Triggers:   []WorkflowTriggerState{},
		Format:     workflowGraphFormat(&graph),
		HostFormat: workflowHostFormat,
	}, nil
}

// addVersionTx inserts one version snapshot and prunes to the
// newest workflowMaxVersions (the Bun #addVersion pair).
func (s *WorkflowStore) addVersionTx(ctx context.Context, tx *sql.Tx, workflowID string, revision int64, kind string, graph *WorkflowGraph, nowText string) error {
	encoded, err := json.Marshal(graph)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO workflow_versions (version_id, workflow_id, graph_revision, kind, graph_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		s.createID(), workflowID, revision, kind, string(encoded), nowText); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`DELETE FROM workflow_versions WHERE workflow_id = ? AND version_id NOT IN (
		 SELECT version_id FROM workflow_versions WHERE workflow_id = ?
		 ORDER BY created_at DESC, version_id DESC LIMIT ?)`,
		workflowID, workflowID, workflowMaxVersions)
	return err
}

// writeGraphTx persists one graph inside tx (the Bun #writeGraph
// final state): trigger rows sync to the desired trigger nodes,
// removed nodes go, edges are rewritten in order, nodes upsert in
// order, and strokes_json + updated_at land on the workflows row.
func (s *WorkflowStore) writeGraphTx(ctx context.Context, tx *sql.Tx, workflowID string, graph *WorkflowGraph, nowText string) error {
	desired := map[string]workflowTriggerDesired{}
	for _, node := range graph.Nodes {
		if kind, ok := workflowTriggerKind(node); ok {
			desired[node.ID] = workflowTriggerDesired{node: node, kind: kind}
		}
	}
	existingRows, err := tx.QueryContext(ctx,
		"SELECT node_id, kind, schedule_json, timezone FROM workflow_triggers WHERE workflow_id = ?", workflowID)
	if err != nil {
		return err
	}
	type existingTrigger struct {
		kind         string
		scheduleJSON sql.NullString
		timezone     sql.NullString
	}
	existing := map[string]existingTrigger{}
	for existingRows.Next() {
		var nodeID, kind string
		var entry existingTrigger
		if err := existingRows.Scan(&nodeID, &kind, &entry.scheduleJSON, &entry.timezone); err != nil {
			existingRows.Close()
			return err
		}
		entry.kind = kind
		existing[nodeID] = entry
	}
	if err := existingRows.Err(); err != nil {
		existingRows.Close()
		return err
	}
	existingRows.Close()
	for nodeID := range existing {
		if _, keep := desired[nodeID]; !keep {
			if _, err := tx.ExecContext(ctx,
				"DELETE FROM workflow_triggers WHERE workflow_id = ? AND node_id = ?", workflowID, nodeID); err != nil {
				return err
			}
		}
	}
	kept := make(map[string]bool, len(graph.Nodes))
	for _, node := range graph.Nodes {
		kept[node.ID] = true
	}
	nodeRows, err := tx.QueryContext(ctx,
		"SELECT node_id FROM workflow_nodes WHERE workflow_id = ?", workflowID)
	if err != nil {
		return err
	}
	var removed []string
	for nodeRows.Next() {
		var nodeID string
		if err := nodeRows.Scan(&nodeID); err != nil {
			nodeRows.Close()
			return err
		}
		if !kept[nodeID] {
			removed = append(removed, nodeID)
		}
	}
	if err := nodeRows.Err(); err != nil {
		nodeRows.Close()
		return err
	}
	nodeRows.Close()
	if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_edges WHERE workflow_id = ?", workflowID); err != nil {
		return err
	}
	for _, nodeID := range removed {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM workflow_nodes WHERE workflow_id = ? AND node_id = ?", workflowID, nodeID); err != nil {
			return err
		}
	}
	upsertNode := `INSERT INTO workflow_nodes (workflow_id, node_id, position, kind, agent_id, x, y, width, height, font, locked,
		 fields_json, schedule_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(workflow_id, node_id) DO UPDATE SET position = excluded.position, kind = excluded.kind,
		 agent_id = excluded.agent_id, x = excluded.x, y = excluded.y, width = excluded.width,
		 height = excluded.height, font = excluded.font, locked = excluded.locked,
		 fields_json = excluded.fields_json, schedule_json = excluded.schedule_json`
	for position, node := range graph.Nodes {
		fieldsJSON, err := json.Marshal(workflowNodeFieldsMap(node))
		if err != nil {
			return err
		}
		var width, height, font any
		if node.Size != nil {
			if node.Size.Width != nil {
				width = *node.Size.Width
			}
			if node.Size.Height != nil {
				height = *node.Size.Height
			}
			if node.Size.Font != nil {
				font = *node.Size.Font
			}
		}
		locked := int64(0)
		if node.Locked {
			locked = 1
		}
		var scheduleJSON any
		if len(node.Schedule) > 0 {
			scheduleJSON = string(node.Schedule)
		}
		var agentID any
		if id := workflowNodeAgentID(node); id != "" {
			agentID = id
		}
		if _, err := tx.ExecContext(ctx, upsertNode,
			workflowID, node.ID, int64(position), node.Kind, agentID,
			node.At.X, node.At.Y, width, height, font, locked,
			string(fieldsJSON), scheduleJSON); err != nil {
			return err
		}
	}
	insertEdge := `INSERT INTO workflow_edges (workflow_id, edge_id, position, from_node_id, to_node_id, port_type, branch)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`
	for position, edge := range graph.Edges {
		var branch any
		if edge.Branch != nil {
			branch = *edge.Branch
		}
		if _, err := tx.ExecContext(ctx, insertEdge,
			workflowID, edge.ID, int64(position), edge.From, edge.To, edge.Type, branch); err != nil {
			return err
		}
	}
	upsertTrigger := `INSERT INTO workflow_triggers (workflow_id, node_id, kind, timezone, schedule_json, next_due_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(workflow_id, node_id) DO UPDATE SET kind = excluded.kind, timezone = excluded.timezone,
		 schedule_json = excluded.schedule_json, next_due_at = excluded.next_due_at, updated_at = excluded.updated_at`
	for nodeID, want := range desired {
		timezone := workflowNodeTimezone(want.node)
		var scheduleJSON any
		if want.kind == "schedule" && len(want.node.Schedule) > 0 {
			scheduleJSON = string(want.node.Schedule)
		}
		before, seen := existing[nodeID]
		beforeSchedule := ""
		if before.scheduleJSON.Valid {
			beforeSchedule = before.scheduleJSON.String
		}
		beforeTimezone := ""
		if before.timezone.Valid {
			beforeTimezone = before.timezone.String
		}
		wantSchedule := ""
		if scheduleJSON != nil {
			wantSchedule = scheduleJSON.(string)
		}
		if seen && before.kind == want.kind && beforeSchedule == wantSchedule && beforeTimezone == timezone {
			continue
		}
		// next_due_at stays NULL: no scheduler computes it in this
		// host yet (see the file header).
		if _, err := tx.ExecContext(ctx, upsertTrigger,
			workflowID, nodeID, want.kind, nullStringOrNil(timezone), scheduleJSON, nil, nowText); err != nil {
			return err
		}
	}
	strokesJSON, err := json.Marshal(graph.Strokes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"UPDATE workflows SET strokes_json = ?, updated_at = ? WHERE workflow_id = ?",
		string(strokesJSON), nowText, workflowID)
	return err
}

type workflowTriggerDesired struct {
	node WorkflowNode
	kind string
}

func nullStringOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// workflowTriggerKind mirrors triggerKind: a trigger node whose
// fields.trigger (default "manual") is manual/schedule/webhook.
func workflowTriggerKind(node WorkflowNode) (string, bool) {
	if node.Kind != "trigger" {
		return "", false
	}
	value, present := node.Fields["trigger"]
	if !present {
		return "manual", true
	}
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	switch text {
	case "manual", "schedule", "webhook":
		return text, true
	default:
		return "", false
	}
}

// workflowNodeTimezone mirrors nodeTimezone: fields.timezone when a
// non-empty string, else "".
func workflowNodeTimezone(node WorkflowNode) string {
	if value, ok := node.Fields["timezone"].(string); ok && value != "" {
		return value
	}
	return ""
}

func workflowNodeFieldsMap(node WorkflowNode) map[string]any {
	if node.Fields == nil {
		return map[string]any{}
	}
	return node.Fields
}
