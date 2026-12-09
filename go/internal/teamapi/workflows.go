package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Workflows core surface (inventory §6 workflows, §11 L5): the
// `workflows-v1` base CRUD — list, get, create, rename, delete and
// save-graph (the update path), plus the version history
// (versions, version-graph, restore-version) and the pause flag
// (`workflows-pause-v1`), over the WorkflowStore in
// workflows_store.go. All routes are POST, per the pinned contracts
// (team-protocol/workflows-v1.ts, workflows-pause-v1.ts).
//
// Announced capabilities (route + producer + test each, the task
// rule):
//   - workflows-pause-v1: POST /v1/workflows/pause flips the stored
//     paused flag and returns the summary.
//   - workflow-folders-v1: see workflow_folders.go (WithWorkflowFolders).
//
// Deliberately NOT announced:
//   - workflows-v1: its run routes (start-run, run-step, stop-step,
//     stop-run, retry-step, decide, runs, run) and
//     rotate-webhook-secret have no producer in this host yet (the
//     run engine is a later lane), so the capability stays off while
//     the CRUD routes answer honestly. The deferred routes are
//     declared in the table with no handler (honest 400, not 404),
//     mirroring the Bun server-too-old answer for an unannounced
//     workflows surface. Announce workflows-v1 only when the runner
//     attaches handlers to those routes.
//   - the satellite modules (media/github/chats/channels/answers/
//     files/presence and their credit variants): producers deferred.
//
// Visibility: the Bun route hides workflows whose graph references a
// hidden (or unknown) agent. This host has no per-member agent
// access levels, so only the hidden-agent half is enforced here (the
// channels lane's simplification): a workflow whose graph names a
// hidden agent drops out of list and answers 404 to get/rename/
// delete/save/restore/versions, and a create/save that introduces a
// hidden agent answers 404 before writing. Non-admin remote peers
// also lose trigger webhook URLs (Bun memberDetail).

// WorkflowsDeps is the attach surface for WithWorkflows. OnChanged,
// when set, fires after a successful create/rename/delete/save/
// restore/pause with the workflow id (the daemon emits the
// `workflows-changed` {workflowId} bridge event from it). It never
// fires on a failed write or a save-graph conflict.
type WorkflowsDeps struct {
	Store     *WorkflowStore
	OnChanged func(workflowID string)
}

// Workflow route paths (WORKFLOWS_ROUTES + the pause route).
const (
	WorkflowListRoute           = "/v1/workflows/list"
	WorkflowGetRoute            = "/v1/workflows/get"
	WorkflowCreateRoute         = "/v1/workflows/create"
	WorkflowRenameRoute         = "/v1/workflows/rename"
	WorkflowDeleteRoute         = "/v1/workflows/delete"
	WorkflowSaveGraphRoute      = "/v1/workflows/save-graph"
	WorkflowVersionsRoute       = "/v1/workflows/versions"
	WorkflowVersionGraphRoute   = "/v1/workflows/version-graph"
	WorkflowRestoreVersionRoute = "/v1/workflows/restore-version"
	WorkflowPauseRoute          = "/v1/workflows/pause"
)

// Deferred workflow routes: declared with no handler until the run
// engine lands (honest 400 unsupported).
const (
	workflowStartRunRoute            = "/v1/workflows/start-run"
	workflowRunStepRoute             = "/v1/workflows/run-step"
	workflowStopStepRoute            = "/v1/workflows/stop-step"
	workflowStopRunRoute             = "/v1/workflows/stop-run"
	workflowRetryStepRoute           = "/v1/workflows/retry-step"
	workflowDecideRoute              = "/v1/workflows/decide"
	workflowRunsRoute                = "/v1/workflows/runs"
	workflowRunRoute                 = "/v1/workflows/run"
	workflowRotateWebhookSecretRoute = "/v1/workflows/rotate-webhook-secret"
)

// Workflow capability names. WorkflowsCapability gates the whole
// surface in Bun; it stays unannounced until the runner lands.
const (
	WorkflowsCapability      = "workflows-v1"
	WorkflowsPauseCapability = "workflows-pause-v1"
)

// WithWorkflows attaches the base-CRUD routes, declares the deferred
// run routes with no handler, and announces workflows-pause-v1.
// Call it once at startup, after NewRouter, with the live store.
// workflows-v1 stays unannounced (see the file header). Until it is
// called the routes do not exist (404) and no workflow capability is
// announced — the same attach-or-absent shape as WithChannels.
func (r *Router) WithWorkflows(deps WorkflowsDeps) []string {
	if deps.Store == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == WorkflowsCapability {
			return workflowAnnouncedNames(r.defs)
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: WorkflowListRoute, Capability: WorkflowsCapability, Handler: listWorkflows(deps)},
		Route{Method: "POST", Pattern: WorkflowGetRoute, Capability: WorkflowsCapability, Handler: getWorkflow(deps)},
		Route{Method: "POST", Pattern: WorkflowCreateRoute, Capability: WorkflowsCapability, Handler: createWorkflow(deps)},
		Route{Method: "POST", Pattern: WorkflowRenameRoute, Capability: WorkflowsCapability, Handler: renameWorkflow(deps)},
		Route{Method: "POST", Pattern: WorkflowDeleteRoute, Capability: WorkflowsCapability, Handler: deleteWorkflow(deps)},
		Route{Method: "POST", Pattern: WorkflowSaveGraphRoute, Capability: WorkflowsCapability, Handler: saveWorkflowGraphRoute(deps)},
		Route{Method: "POST", Pattern: WorkflowVersionsRoute, Capability: WorkflowsCapability, Handler: workflowVersionsRoute(deps)},
		Route{Method: "POST", Pattern: WorkflowVersionGraphRoute, Capability: WorkflowsCapability, Handler: workflowVersionGraphRoute(deps)},
		Route{Method: "POST", Pattern: WorkflowRestoreVersionRoute, Capability: WorkflowsCapability, Handler: restoreWorkflowVersionRoute(deps)},
		Route{Method: "POST", Pattern: WorkflowPauseRoute, Capability: WorkflowsPauseCapability, Handler: pauseWorkflowRoute(deps)},
	)
	deferred := []string{
		workflowStartRunRoute, workflowRunStepRoute, workflowStopStepRoute,
		workflowStopRunRoute, workflowRetryStepRoute, workflowDecideRoute,
		workflowRunsRoute, workflowRunRoute, workflowRotateWebhookSecretRoute,
	}
	for _, path := range deferred {
		r.routes = append(r.routes, Route{Method: "POST", Pattern: path, Capability: WorkflowsCapability})
	}
	// The pause route belongs to its own capability (workflows-pause-v1);
	// workflows-v1 owns the other 18. Keep the pause ref out of the
	// workflows-v1 def so announcing it later needs only the runner.
	workflowRefs := []RouteRef{
		{Method: "POST", Path: WorkflowListRoute},
		{Method: "POST", Path: WorkflowGetRoute},
		{Method: "POST", Path: WorkflowCreateRoute},
		{Method: "POST", Path: WorkflowRenameRoute},
		{Method: "POST", Path: WorkflowDeleteRoute},
		{Method: "POST", Path: WorkflowSaveGraphRoute},
		{Method: "POST", Path: WorkflowVersionsRoute},
		{Method: "POST", Path: WorkflowVersionGraphRoute},
		{Method: "POST", Path: WorkflowRestoreVersionRoute},
		{Method: "POST", Path: workflowStartRunRoute},
		{Method: "POST", Path: workflowRunStepRoute},
		{Method: "POST", Path: workflowStopStepRoute},
		{Method: "POST", Path: workflowStopRunRoute},
		{Method: "POST", Path: workflowRetryStepRoute},
		{Method: "POST", Path: workflowDecideRoute},
		{Method: "POST", Path: workflowRunsRoute},
		{Method: "POST", Path: workflowRunRoute},
		{Method: "POST", Path: workflowRotateWebhookSecretRoute},
	}
	r.defs = append(r.defs,
		CapabilityDef{Name: WorkflowsCapability, Routes: workflowRefs},
		CapabilityDef{Name: WorkflowsPauseCapability, Routes: []RouteRef{{Method: "POST", Path: WorkflowPauseRoute}}, Announced: true},
	)
	return workflowAnnouncedNames(r.defs)
}

// workflowAnnouncedNames returns the workflow capabilities this
// attach announced (the caller holds the lock).
func workflowAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if def.Announced && (def.Name == WorkflowsCapability || def.Name == WorkflowsPauseCapability) {
			out = append(out, def.Name)
		}
	}
	return out
}

// workflowHidden reports whether any graph agent id is hidden for
// this request (the Bun visibleGraph hidden half).
func workflowHidden(req Request, agentIDs []string) bool {
	if len(req.HiddenAgents) == 0 {
		return false
	}
	for _, id := range agentIDs {
		if req.HiddenAgents[id] {
			return true
		}
	}
	return false
}

// workflowDetailVisible loads a detail and answers
// ErrWorkflowNotFound when it is unknown or hidden — the Bun
// route's visibleDetail 404 shape.
func workflowDetailVisible(ctx context.Context, deps WorkflowsDeps, req Request, workflowID string) (*WorkflowDetail, error) {
	detail, found, err := deps.Store.Detail(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	if !found || workflowHidden(req, workflowGraphAgentIDs(&detail.Graph)) {
		return nil, ErrWorkflowNotFound
	}
	return detail, nil
}

// workflowDetailWire masks trigger webhook URLs for remote
// non-admin peers (Bun memberDetail); the local socket and admins
// see them.
func workflowDetailWire(req Request, detail *WorkflowDetail) WorkflowDetail {
	out := *detail
	if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		triggers := make([]WorkflowTriggerState, len(detail.Triggers))
		for i, trigger := range detail.Triggers {
			trigger.WebhookURL = nil
			triggers[i] = trigger
		}
		out.Triggers = triggers
	}
	return out
}

func workflowChanged(deps WorkflowsDeps, workflowID string) {
	if deps.OnChanged != nil {
		deps.OnChanged(workflowID)
	}
}

// listWorkflows serves POST /v1/workflows/list {} ->
// `{workflows}` with the visible summaries, newest first.
func listWorkflows(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		summaries, err := deps.Store.List(ctx)
		if err != nil {
			return Result{}, err
		}
		visible := summaries
		if len(req.HiddenAgents) > 0 {
			byWorkflow, err := deps.Store.AgentIDsByWorkflow(ctx)
			if err != nil {
				return Result{}, err
			}
			visible = make([]WorkflowSummary, 0, len(summaries))
			for _, summary := range summaries {
				if !workflowHidden(req, byWorkflow[summary.ID]) {
					visible = append(visible, summary)
				}
			}
		}
		if len(visible) > 10000 {
			visible = visible[:10000]
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"workflows": visible}}, nil
	}
}

// getWorkflow serves POST /v1/workflows/get `{workflowId}` -> detail.
func getWorkflow(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		detail, err := workflowDetailVisible(ctx, deps, req, workflowID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: workflowDetailWire(req, detail)}, nil
	}
}

// createWorkflow serves POST /v1/workflows/create `{title, graph?,
// paused?}` -> detail. The codec's paused field accepts only the
// literal true (absent means not paused).
func createWorkflow(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"title"}, []string{"graph", "paused"})
		if err != nil {
			return Result{}, err
		}
		title, err := decodeWorkflowTitle(raw["title"])
		if err != nil {
			return Result{}, err
		}
		paused := false
		if encoded, ok := raw["paused"]; ok {
			var flag bool
			if err := json.Unmarshal(encoded, &flag); err != nil || !flag {
				return Result{}, errInvalid("invalid workflow paused flag")
			}
			paused = true
		}
		var graph *WorkflowGraph
		if encoded, ok := raw["graph"]; ok {
			graph, err = decodeWorkflowGraph(encoded)
			if err != nil {
				return Result{}, err
			}
			if workflowHidden(req, workflowGraphAgentIDs(graph)) {
				return Result{}, ErrWorkflowNotFound
			}
		}
		detail, err := deps.Store.Create(ctx, title, graph, paused)
		if err != nil {
			return Result{}, err
		}
		workflowChanged(deps, detail.Summary.ID)
		return Result{Status: http.StatusOK, Body: workflowDetailWire(req, detail)}, nil
	}
}

// renameWorkflow serves POST /v1/workflows/rename `{workflowId,
// title}` -> summary.
func renameWorkflow(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "title"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		title, err := decodeWorkflowTitle(raw["title"])
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		summary, err := deps.Store.Rename(ctx, workflowID, title)
		if err != nil {
			return Result{}, err
		}
		workflowChanged(deps, workflowID)
		return Result{Status: http.StatusOK, Body: summary}, nil
	}
}

// deleteWorkflow serves POST /v1/workflows/delete `{workflowId}` ->
// {}.
func deleteWorkflow(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		removed, err := deps.Store.Remove(ctx, workflowID)
		if err != nil {
			return Result{}, err
		}
		if removed {
			workflowChanged(deps, workflowID)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// saveWorkflowGraphRoute serves POST /v1/workflows/save-graph
// `{workflowId, baseRevision, graph}` -> `{ok:true, revision}` or
// `{ok:false, conflict}` (200 both ways, per the codec).
func saveWorkflowGraphRoute(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "baseRevision", "graph"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		baseRevision, err := decodeWorkflowCount(raw["baseRevision"], "baseRevision")
		if err != nil {
			return Result{}, err
		}
		graph, err := decodeWorkflowGraph(raw["graph"])
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		if workflowHidden(req, workflowGraphAgentIDs(graph)) {
			return Result{}, ErrWorkflowNotFound
		}
		revision, conflict, err := deps.Store.SaveGraph(ctx, workflowID, baseRevision, graph)
		if err != nil {
			return Result{}, err
		}
		if conflict != nil {
			if workflowHidden(req, workflowGraphAgentIDs(&conflict.Graph)) {
				return Result{}, ErrWorkflowNotFound
			}
			return Result{Status: http.StatusOK, Body: map[string]any{
				"ok": false, "conflict": workflowDetailWire(req, conflict),
			}}, nil
		}
		workflowChanged(deps, workflowID)
		return Result{Status: http.StatusOK, Body: map[string]any{
			"ok": true, "revision": revision,
		}}, nil
	}
}

// workflowVersionsRoute serves POST /v1/workflows/versions
// `{workflowId}` -> `{versions}`.
func workflowVersionsRoute(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		versions, err := deps.Store.Versions(ctx, workflowID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"versions": versions}}, nil
	}
}

// workflowVersionGraphRoute serves POST /v1/workflows/version-graph
// `{workflowId, versionId}` -> `{graph}`.
func workflowVersionGraphRoute(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "versionId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		versionID, err := decodeWorkflowIdentifier(raw["versionId"], "versionId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		graph, found, err := deps.Store.VersionGraph(ctx, workflowID, versionID)
		if err != nil {
			return Result{}, err
		}
		if !found || workflowHidden(req, workflowGraphAgentIDs(graph)) {
			return Result{}, ErrWorkflowVersionNotFound
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"graph": graph}}, nil
	}
}

// restoreWorkflowVersionRoute serves POST
// /v1/workflows/restore-version `{workflowId, versionId}` -> detail.
func restoreWorkflowVersionRoute(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "versionId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		versionID, err := decodeWorkflowIdentifier(raw["versionId"], "versionId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		graph, found, err := deps.Store.VersionGraph(ctx, workflowID, versionID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, ErrWorkflowVersionNotFound
		}
		if workflowHidden(req, workflowGraphAgentIDs(graph)) {
			return Result{}, ErrWorkflowNotFound
		}
		detail, err := deps.Store.RestoreVersion(ctx, workflowID, versionID)
		if err != nil {
			return Result{}, err
		}
		workflowChanged(deps, workflowID)
		return Result{Status: http.StatusOK, Body: workflowDetailWire(req, detail)}, nil
	}
}

// pauseWorkflowRoute serves POST /v1/workflows/pause `{workflowId,
// paused}` -> summary (workflows-pause-v1).
func pauseWorkflowRoute(deps WorkflowsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "paused"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		var pausedFlag *bool
		if err := json.Unmarshal(raw["paused"], &pausedFlag); err != nil || pausedFlag == nil {
			return Result{}, errInvalid("paused must be a boolean")
		}
		paused := *pausedFlag
		if _, err := workflowDetailVisible(ctx, deps, req, workflowID); err != nil {
			return Result{}, err
		}
		summary, err := deps.Store.SetPaused(ctx, workflowID, paused)
		if err != nil {
			return Result{}, err
		}
		workflowChanged(deps, workflowID)
		return Result{Status: http.StatusOK, Body: summary}, nil
	}
}

// --- decoders ---------------------------------------------------------------

// decodeWorkflowIdentifier validates one admin-wire identifier: a
// non-empty string of at most 128 UTF-16 units (JS .length).
func decodeWorkflowIdentifier(raw json.RawMessage, field string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errInvalid(field + " must be a string")
	}
	if value == "" || utf16Len(value) > 128 {
		return "", errInvalid("invalid " + field)
	}
	return value, nil
}

// decodeWorkflowTitle validates the workflow title codec: a string
// whose trim is non-empty and whose length is at most 160 UTF-16
// units. The store trims on write (Bun parity), so the raw value is
// returned.
func decodeWorkflowTitle(raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errInvalid("title must be a string")
	}
	if strings.TrimSpace(value) == "" || utf16Len(value) > 160 {
		return "", errInvalid("invalid workflow title")
	}
	return value, nil
}

// decodeWorkflowCount validates a contract count: a safe
// non-negative integer.
func decodeWorkflowCount(raw json.RawMessage, field string) (int64, error) {
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) ||
		value != math.Trunc(value) || value < 0 || value > 9007199254740991 {
		return 0, errInvalid("invalid " + field)
	}
	return int64(value), nil
}

// decodeWorkflowGraph decodes one graph per the workflows-v1 codec
// and the Bun route validators (isWorkflowGraph): nodes <= 200,
// edges <= 400, strokes <= 500, unique ids, edge endpoints present,
// schedule only on trigger nodes, and the 1 MiB known-graph byte
// cap. Unknown object keys are stripped (the Bun knownGraph pass).
func decodeWorkflowGraph(raw json.RawMessage) (*WorkflowGraph, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errInvalid("invalid workflow graph")
	}
	for _, key := range []string{"nodes", "edges", "strokes"} {
		if _, ok := fields[key]; !ok {
			return nil, errInvalid("invalid workflow graph")
		}
	}
	var nodesRaw []json.RawMessage
	if err := json.Unmarshal(fields["nodes"], &nodesRaw); err != nil || len(nodesRaw) > 200 {
		return nil, errInvalid("invalid workflow graph")
	}
	var edgesRaw []json.RawMessage
	if err := json.Unmarshal(fields["edges"], &edgesRaw); err != nil || len(edgesRaw) > 400 {
		return nil, errInvalid("invalid workflow graph")
	}
	var strokesRaw []json.RawMessage
	if err := json.Unmarshal(fields["strokes"], &strokesRaw); err != nil || len(strokesRaw) > 500 {
		return nil, errInvalid("invalid workflow graph")
	}
	graph := &WorkflowGraph{
		Nodes:   make([]WorkflowNode, 0, len(nodesRaw)),
		Edges:   make([]WorkflowEdge, 0, len(edgesRaw)),
		Strokes: make([]WorkflowStroke, 0, len(strokesRaw)),
	}
	nodeIDs := map[string]bool{}
	for _, rawNode := range nodesRaw {
		node, err := decodeWorkflowNode(rawNode)
		if err != nil {
			return nil, err
		}
		if nodeIDs[node.ID] {
			return nil, errInvalid("invalid workflow graph")
		}
		nodeIDs[node.ID] = true
		graph.Nodes = append(graph.Nodes, node)
	}
	edgeIDs := map[string]bool{}
	for _, rawEdge := range edgesRaw {
		edge, err := decodeWorkflowEdge(rawEdge)
		if err != nil {
			return nil, err
		}
		if edgeIDs[edge.ID] || !nodeIDs[edge.From] || !nodeIDs[edge.To] {
			return nil, errInvalid("invalid workflow graph")
		}
		edgeIDs[edge.ID] = true
		graph.Edges = append(graph.Edges, edge)
	}
	strokeIDs := map[string]bool{}
	for _, rawStroke := range strokesRaw {
		stroke, err := decodeWorkflowStroke(rawStroke)
		if err != nil {
			return nil, err
		}
		if strokeIDs[stroke.ID] {
			return nil, errInvalid("invalid workflow graph")
		}
		strokeIDs[stroke.ID] = true
		graph.Strokes = append(graph.Strokes, stroke)
	}
	encoded, err := json.Marshal(graph)
	if err != nil {
		return nil, errInvalid("invalid workflow graph")
	}
	if len(encoded) > 1024*1024 {
		return nil, errInvalid("workflow graph is too large")
	}
	return graph, nil
}

func decodeWorkflowNode(raw json.RawMessage) (WorkflowNode, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return WorkflowNode{}, errInvalid("invalid workflow node")
	}
	for _, key := range []string{"id", "kind", "at", "fields"} {
		if _, ok := fields[key]; !ok {
			return WorkflowNode{}, errInvalid("invalid workflow node")
		}
	}
	id, err := decodeWorkflowIdentifier(fields["id"], "id")
	if err != nil {
		return WorkflowNode{}, errInvalid("invalid workflow node")
	}
	var kind string
	if err := json.Unmarshal(fields["kind"], &kind); err != nil || !workflowNodeKinds[kind] {
		return WorkflowNode{}, errInvalid("invalid workflow node")
	}
	at, err := decodeWorkflowPoint(fields["at"])
	if err != nil {
		return WorkflowNode{}, err
	}
	nodeFields, err := decodeWorkflowFields(fields["fields"])
	if err != nil {
		return WorkflowNode{}, err
	}
	node := WorkflowNode{ID: id, Kind: kind, At: at, Fields: nodeFields}
	if encoded, ok := fields["size"]; ok {
		size, err := decodeWorkflowSize(encoded)
		if err != nil {
			return WorkflowNode{}, err
		}
		node.Size = size
	}
	if encoded, ok := fields["locked"]; ok {
		var locked bool
		if err := json.Unmarshal(encoded, &locked); err != nil {
			return WorkflowNode{}, errInvalid("invalid workflow node")
		}
		node.Locked = locked
	}
	if encoded, ok := fields["schedule"]; ok {
		if kind != "trigger" {
			return WorkflowNode{}, errInvalid("invalid workflow node")
		}
		if err := validateWorkflowSchedule(encoded); err != nil {
			return WorkflowNode{}, err
		}
		node.Schedule = encoded
	}
	return node, nil
}

func decodeWorkflowPoint(raw json.RawMessage) (WorkflowPoint, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return WorkflowPoint{}, errInvalid("invalid workflow point")
	}
	x, err := decodeWorkflowCoordinate(fields["x"])
	if err != nil {
		return WorkflowPoint{}, err
	}
	y, err := decodeWorkflowCoordinate(fields["y"])
	if err != nil {
		return WorkflowPoint{}, err
	}
	return WorkflowPoint{X: x, Y: y}, nil
}

func decodeWorkflowCoordinate(raw json.RawMessage) (float64, error) {
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > 1000000 {
		return 0, errInvalid("invalid workflow coordinate")
	}
	return value, nil
}

func decodeWorkflowSize(raw json.RawMessage) (*WorkflowNodeSize, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errInvalid("invalid workflow node size")
	}
	size := &WorkflowNodeSize{}
	for _, key := range []string{"width", "height", "font"} {
		encoded, ok := fields[key]
		if !ok {
			continue
		}
		value, err := decodeWorkflowPositiveSize(encoded)
		if err != nil {
			return nil, err
		}
		switch key {
		case "width":
			size.Width = &value
		case "height":
			size.Height = &value
		case "font":
			size.Font = &value
		}
	}
	return size, nil
}

func decodeWorkflowPositiveSize(raw json.RawMessage) (float64, error) {
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value > 100000 {
		return 0, errInvalid("invalid workflow size")
	}
	return value, nil
}

// decodeWorkflowFields validates the node fields record: at most 32
// entries, names of 1..64 UTF-16 units, values boolean, finite
// number, or string of at most 20_000 UTF-16 units.
func decodeWorkflowFields(raw json.RawMessage) (map[string]any, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, errInvalid("invalid workflow fields")
	}
	if len(entries) > 32 {
		return nil, errInvalid("invalid workflow fields")
	}
	out := make(map[string]any, len(entries))
	for name, encoded := range entries {
		if name == "" || utf16Len(name) > 64 {
			return nil, errInvalid("invalid workflow fields")
		}
		var value any
		decoder := json.NewDecoder(strings.NewReader(string(encoded)))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return nil, errInvalid("invalid workflow field")
		}
		switch v := value.(type) {
		case bool:
			out[name] = v
		case json.Number:
			f, err := v.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errInvalid("invalid workflow field")
			}
			out[name] = f
		case string:
			if utf16Len(v) > 20000 {
				return nil, errInvalid("invalid workflow field")
			}
			out[name] = v
		default:
			return nil, errInvalid("invalid workflow field")
		}
	}
	return out, nil
}

func decodeWorkflowEdge(raw json.RawMessage) (WorkflowEdge, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	for _, key := range []string{"id", "from", "to", "type"} {
		if _, ok := fields[key]; !ok {
			return WorkflowEdge{}, errInvalid("invalid workflow edge")
		}
	}
	id, err := decodeWorkflowIdentifier(fields["id"], "id")
	if err != nil {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	from, err := decodeWorkflowIdentifier(fields["from"], "from")
	if err != nil {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	to, err := decodeWorkflowIdentifier(fields["to"], "to")
	if err != nil {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	if from == to {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	var portType string
	if err := json.Unmarshal(fields["type"], &portType); err != nil {
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	switch portType {
	case "text", "image", "file":
	default:
		return WorkflowEdge{}, errInvalid("invalid workflow edge")
	}
	edge := WorkflowEdge{ID: id, From: from, To: to, Type: portType}
	if encoded, ok := fields["branch"]; ok {
		var branch string
		if err := json.Unmarshal(encoded, &branch); err != nil || (branch != "yes" && branch != "no") {
			return WorkflowEdge{}, errInvalid("invalid workflow edge")
		}
		edge.Branch = &branch
	}
	return edge, nil
}

func decodeWorkflowStroke(raw json.RawMessage) (WorkflowStroke, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return WorkflowStroke{}, errInvalid("invalid workflow stroke")
	}
	for _, key := range []string{"id", "brush", "color", "width", "points"} {
		if _, ok := fields[key]; !ok {
			return WorkflowStroke{}, errInvalid("invalid workflow stroke")
		}
	}
	id, err := decodeWorkflowIdentifier(fields["id"], "id")
	if err != nil {
		return WorkflowStroke{}, errInvalid("invalid workflow stroke")
	}
	brush, err := decodeWorkflowIdentifier(fields["brush"], "brush")
	if err != nil {
		return WorkflowStroke{}, errInvalid("invalid workflow stroke")
	}
	color, err := decodeWorkflowIdentifier(fields["color"], "color")
	if err != nil {
		return WorkflowStroke{}, errInvalid("invalid workflow stroke")
	}
	width, err := decodeWorkflowPositiveSize(fields["width"])
	if err != nil {
		return WorkflowStroke{}, err
	}
	var pointsRaw []json.RawMessage
	if err := json.Unmarshal(fields["points"], &pointsRaw); err != nil || len(pointsRaw) > 2000 {
		return WorkflowStroke{}, errInvalid("invalid workflow stroke")
	}
	points := make([]WorkflowPoint, 0, len(pointsRaw))
	for _, rawPoint := range pointsRaw {
		point, err := decodeWorkflowPoint(rawPoint)
		if err != nil {
			return WorkflowStroke{}, err
		}
		points = append(points, point)
	}
	return WorkflowStroke{ID: id, Brush: brush, Color: color, Width: width, Points: points}, nil
}

// --- schedule validation -----------------------------------------------------

var workflowTimePattern = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// validateWorkflowSchedule mirrors the workflows-v1 codec schedule
// decoder: a `once` schedule (real YYYY-MM-DD date + HH:MM time) or
// one of the routineSchedule variants from events-v1. Only the shape
// is checked; the raw JSON is stored verbatim (no Bun normalization).
func validateWorkflowSchedule(raw json.RawMessage) error {
	fields, err := workflowScheduleFields(raw)
	if err != nil {
		return err
	}
	var kind string
	if err := json.Unmarshal(fields["kind"], &kind); err != nil {
		return errInvalid("invalid workflow schedule")
	}
	switch kind {
	case "once":
		date, err := workflowScheduleString(fields, "date")
		if err != nil {
			return err
		}
		if err := validateWorkflowDate(date); err != nil {
			return err
		}
		return workflowScheduleTime(fields, "time")
	case "hourly":
		return workflowScheduleIntRange(fields, "minute", 0, 59)
	case "daily":
		return workflowScheduleTime(fields, "time")
	case "weekdays":
		return workflowScheduleTime(fields, "time")
	case "weekly":
		if err := workflowScheduleIntRange(fields, "weekday", 0, 6); err != nil {
			return err
		}
		return workflowScheduleTime(fields, "time")
	case "monthly":
		if err := workflowScheduleIntRange(fields, "day", 1, 31); err != nil {
			return err
		}
		return workflowScheduleTime(fields, "time")
	case "interval":
		if err := workflowScheduleIntRange(fields, "amount", 1, 100000); err != nil {
			return err
		}
		if _, err := workflowScheduleOneOf(fields, "unit", "minutes", "hours", "days"); err != nil {
			return err
		}
		anchor, err := workflowScheduleString(fields, "anchorAt")
		if err != nil {
			return err
		}
		if anchor == "" || utf16Len(anchor) > 64 || !validWorkflowTimestamp(anchor) {
			return errInvalid("invalid workflow schedule")
		}
		return nil
	case "advanced":
		return validateWorkflowAdvancedSchedule(fields)
	case "custom":
		expression, err := workflowScheduleString(fields, "expression")
		if err != nil {
			return err
		}
		if expression == "" || utf16Len(expression) > 255 {
			return errInvalid("invalid workflow schedule")
		}
		return nil
	default:
		return errInvalid("invalid workflow schedule")
	}
}

func validateWorkflowAdvancedSchedule(fields map[string]json.RawMessage) error {
	if err := validateWorkflowIntList(fields["months"], 12, 1, 12); err != nil {
		return err
	}
	days, err := workflowScheduleFields(fields["days"])
	if err != nil {
		return err
	}
	var daysKind string
	if err := json.Unmarshal(days["kind"], &daysKind); err != nil {
		return errInvalid("invalid workflow schedule")
	}
	switch daysKind {
	case "every-day":
	case "days-of-week":
		if err := validateWorkflowIntList(days["days"], 7, 0, 6); err != nil {
			return err
		}
	case "days-of-month":
		if err := validateWorkflowIntList(days["days"], 31, 1, 31); err != nil {
			return err
		}
	default:
		return errInvalid("invalid workflow schedule")
	}
	times, err := workflowScheduleFields(fields["time"])
	if err != nil {
		return err
	}
	var timeKind string
	if err := json.Unmarshal(times["kind"], &timeKind); err != nil {
		return errInvalid("invalid workflow schedule")
	}
	switch timeKind {
	case "at-time":
		return workflowScheduleTime(times, "time")
	case "every":
		if err := workflowScheduleIntRange(times, "amount", 1, 100000); err != nil {
			return err
		}
		_, err := workflowScheduleOneOf(times, "unit", "minutes", "hours")
		return err
	default:
		return errInvalid("invalid workflow schedule")
	}
}

func workflowScheduleFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errInvalid("invalid workflow schedule")
	}
	return fields, nil
}

func workflowScheduleString(fields map[string]json.RawMessage, key string) (string, error) {
	encoded, ok := fields[key]
	if !ok {
		return "", errInvalid("invalid workflow schedule")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", errInvalid("invalid workflow schedule")
	}
	return value, nil
}

func workflowScheduleTime(fields map[string]json.RawMessage, key string) error {
	value, err := workflowScheduleString(fields, key)
	if err != nil {
		return err
	}
	if !workflowTimePattern.MatchString(value) {
		return errInvalid("invalid workflow schedule")
	}
	return nil
}

func workflowScheduleIntRange(fields map[string]json.RawMessage, key string, min, max int64) error {
	encoded, ok := fields[key]
	if !ok {
		return errInvalid("invalid workflow schedule")
	}
	return validateWorkflowIntValue(encoded, min, max)
}

func validateWorkflowIntValue(raw json.RawMessage, min, max int64) error {
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) ||
		value != math.Trunc(value) || value < float64(min) || value > float64(max) {
		return errInvalid("invalid workflow schedule")
	}
	return nil
}

func validateWorkflowIntList(raw json.RawMessage, maximum int, min, max int64) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 || len(items) > maximum {
		return errInvalid("invalid workflow schedule")
	}
	for _, item := range items {
		if err := validateWorkflowIntValue(item, min, max); err != nil {
			return err
		}
	}
	return nil
}

func workflowScheduleOneOf(fields map[string]json.RawMessage, key string, choices ...string) (string, error) {
	value, err := workflowScheduleString(fields, key)
	if err != nil {
		return "", err
	}
	for _, choice := range choices {
		if value == choice {
			return value, nil
		}
	}
	return "", errInvalid("invalid workflow schedule")
}

func validateWorkflowDate(value string) error {
	parts := strings.Split(value, "-")
	if len(parts) != 3 || len(parts[0]) != 4 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return errInvalid("invalid workflow schedule")
	}
	year, err1 := strconv.Atoi(parts[0])
	month, err2 := strconv.Atoi(parts[1])
	day, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return errInvalid("invalid workflow schedule")
	}
	parsed := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if parsed.Year() != year || int(parsed.Month()) != month || parsed.Day() != day {
		return errInvalid("invalid workflow schedule")
	}
	return nil
}

func validWorkflowTimestamp(value string) bool {
	if _, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}
