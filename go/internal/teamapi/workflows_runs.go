package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Workflow execution engine (inventory §6 workflows, §11 L5): the
// nine routes workflows.go declared honest-400 — start-run,
// run-step, stop-step, stop-run, retry-step, decide, runs, run and
// rotate-webhook-secret — now served over the run store in
// workflows_runs_store.go and a narrow turn seam. This file is new
// and self-contained: WithWorkflowRuns swaps the handlers
// WithWorkflows registered for those paths (the WithChannelsSend
// precedent) and flips workflows-v1 to announced only when every
// producer behind all 18 routes exists: the core CRUD (already
// attached by WithWorkflows), this engine with a non-nil Runner,
// and a webhook-secret producer (Rotator or Cipher).
//
// Bun semantics mirrored (workflows.ts at the fork pin):
//   - One engine lock serializes start/run/stop/retry/decide (Bun
//     `locked`); the lock is never held across a turn — runner
//     steps run on pump goroutines under the producer lifetime
//     context (below), and a stale completion (the step was
//     stopped while its turn ran) never overwrites the newer
//     state: settles are conditional on the step still being open.
//   - startRun is idempotent on (workflowId, "manual:"+requestId),
//     mints a `run` graph version, and advances the walk
//     synchronously for deterministic kinds (trigger/prompt/asset/
//     output-without-target settle inline, approval parks at
//     `approval`, everything else goes to the turn seam). Advance
//     recomputes the run status from the latest step per node:
//     open steps -> running (approval when all open steps await a
//     decision), else failed > stopped > done, and `stopping`
//     finishes to `stopped` once no step is open.
//   - runStep runs one node solo (run_id NULL), refusing approval
//     nodes, unsupported nodes and nodes whose settled sources
//     failed or stopped. retryStep only accepts failed/stopped
//     steps, reopens their run and adds a new attempt under the
//     caller's requestId. decide settles an approval step done
//     (output = its input) and advances, or stopped and stops the
//     whole run. stopStep/stopRun interrupt through the seam and
//     settle stopped; an unknown run/step is 404, a non-retryable
//     retry or a decide on a non-approval step is a refused 400
//     (Bun WorkflowStoreError missing -> 404, refused -> 400).
//   - Visibility follows the core lane: a workflow hidden by a
//     hidden agent answers 404 to every run route, and a run/step
//     of such a workflow answers the run/step 404. Output/error
//     text is clipped at the codec's 32_000 bound on the wire
//     (Bun's memberStep/memberRun clip).
//
// Turn lifetimes (the known bug class in this host): a runner
// goroutine runs under the producer lifetime context created in
// WithWorkflowRuns — never under the request context that decoded
// start-run/run-step. The HTTP caller that started the run may
// disconnect at once; the turn ends only on its own timeout
// (defaultTurnTimeout), an explicit stop (runner interrupt plus
// the local turn-context cancel), or producer Close. The cancel
// func is always called by the goroutine that owns the turn.
//
// Documented divergences from the Bun engine (all inert until the
// owning satellite lands; none silently fakes a result):
//   - The walk is a subset of workflow-walk.ts nextActions: no loop
//     edges (a cyclic graph advances until its steps settle or the
//     2_000-step wire bound stops the pass), no reused upstream
//     steps for from-node runs (inputs for out-of-scope sources
//     fall back to the workflow's latest done steps instead), and
//     no answer-template filling ({{name}} placeholders stay
//     literal in agent/output text).
//   - Step settings/sources columns stay NULL (the step-settings
//     satellite owns them), so agent answer-field contracts are
//     not enforced; the runner returns the step output verbatim.
//   - Condition nodes always go through the turn seam (the runner
//     returns the branch); the Bun check-DSL evaluation
//     (parseWorkflowCheck) is not ported. Output nodes with a
//     non-empty fields.target likewise go through the seam (the
//     channel/github/chat producers are satellites); a target-less
//     output settles done with its input.
//   - Retry always reopens the failed step's run (no
//     retry-in-a-new-run walksAlike path).
//   - Scheduled/webhook/github run origins are not started here
//     (no scheduler, no webhook ingress, no github satellite); a
//     trigger step therefore outputs the run payload or "".
//   - The `waiting` step flag (queued agent deliveries) is never
//     set: the turn seam reports no queue state.
//
// Rotate-webhook-secret: routines.WebhookStore.RotateWebhookSecret
// is NOT reused directly — it rotates a routine webhook row
// (projection_routine_webhooks) and answers routine-not-found for a
// workflow node. The workflow secret lives in
// workflow_trigger_webhooks, sealed with the same obk1 envelope.
// The default producer therefore generates with
// routines.GenerateWebhookSecret, seals with the deps Cipher and
// upserts through the run store (Bun rotateWorkflowSecret), or
// delegates to a deps Rotator when the coordinator wires one.
//
// Coordinator wiring (exact lines, see the lane report): the
// daemon builds a WorkflowTurnRunner adapter over turns.Driver
// (agent/llm/condition/image/output-with-target kinds; its
// InterruptStep maps to the driver's per-agent interrupt) and
// calls WithWorkflowRuns after WithWorkflows, passing the same
// *WorkflowStore, the host Cipher, and the same OnChanged as
// WithWorkflows. Only then does the attach announce workflows-v1.

// Workflow turn statuses a WorkflowTurnRunner reports.
const (
	workflowTurnCompleted   = "completed"
	workflowTurnInterrupted = "interrupted"
	workflowTurnFailed      = "failed"
)

// Refused workflow run errors (Bun WorkflowStoreError "refused" ->
// 400 invalid_request on this host's machine codes).
var (
	errWorkflowNotRetryable      = &Error{Code: "invalid_request", Message: "workflow step is not retryable", Status: 400}
	errWorkflowNoDecision        = &Error{Code: "invalid_request", Message: "workflow step is not awaiting a decision", Status: 400}
	errWorkflowApprovalAlone     = &Error{Code: "invalid_request", Message: "approval step cannot run alone", Status: 400}
	errWorkflowSourceNotDone     = &Error{Code: "invalid_request", Message: "workflow step source did not finish", Status: 400}
	errWorkflowNodeUnsupported   = &Error{Code: "invalid_request", Message: "This version of OpenBot cannot run image, file and message steps yet.", Status: 400}
	errWorkflowStepExecutionGone = &Error{Code: "invalid_request", Message: "workflow step execution is not available on this host", Status: 400}
)

// workflowRunStepKinds are the nine executable node kinds (Bun
// isWorkflowStepKind): annotations never become steps.
var workflowRunStepKinds = map[string]bool{
	"prompt": true, "asset": true, "llm": true, "agent": true,
	"image": true, "trigger": true, "condition": true,
	"approval": true, "output": true,
}

// WorkflowTurnRequest is one dispatched step execution: the seam
// runs Input for the node (agentId set for agent nodes) and
// reports the step output. Node rides along so the adapter can
// reach generation/media fields without re-reading the graph.
type WorkflowTurnRequest struct {
	WorkflowID string
	RunID      *string
	StepID     string
	NodeID     string
	Kind       string
	AgentID    *string
	Input      string
	Node       WorkflowNode
	Timeout    time.Duration
}

// WorkflowTurnResult is one finished seam execution. Status is
// completed | interrupted | failed; Output is the step output on
// completed (Branch carries the condition verdict); Error is the
// failure text on failed. TurnID, when set, is recorded on the
// step row.
type WorkflowTurnResult struct {
	TurnID string
	Status string
	Output string
	Branch *string
	Error  string
}

// WorkflowInterruptRequest identifies the step to interrupt.
type WorkflowInterruptRequest struct {
	WorkflowID string
	RunID      *string
	StepID     string
	NodeID     string
	Kind       string
	AgentID    *string
	TurnID     *string
}

// WorkflowTurnRunner is the narrow seam between the workflow
// engine and the turn driver. teamapi cannot import
// internal/turns (the driver imports teamapi), so the coordinator
// wires an adapter in the daemon (the ChannelTurnRunner shape). An
// adapter must tolerate its context being cancelled after
// InterruptStep: report the step as interrupted rather than
// failed.
type WorkflowTurnRunner interface {
	RunStep(ctx context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error)
	InterruptStep(ctx context.Context, req WorkflowInterruptRequest) bool
}

// WorkflowWebhookSecretRotator is the rotate-webhook-secret seam
// (see the file header for why routines.RotateWebhookSecret does
// not fit). The default producer (Cipher set) needs no Rotator.
type WorkflowWebhookSecretRotator interface {
	RotateWorkflowSecret(ctx context.Context, workflowID, nodeID string) (string, error)
}

// WorkflowRunsDeps is the attach surface for WithWorkflowRuns.
// Store is the same *WorkflowStore WithWorkflows received. Runner
// is the turn seam; Rotator or Cipher produces webhook secrets.
// OnChanged mirrors WorkflowsDeps.OnChanged and fires on every
// committed run/step transition (Bun changed()). Logf receives
// pump failures (single handling rule: the pump logs there instead
// of returning errors nobody reads).
type WorkflowRunsDeps struct {
	Store              *WorkflowStore
	Runner             WorkflowTurnRunner
	Rotator            WorkflowWebhookSecretRotator
	Cipher             *store.Cipher
	OnChanged          func(workflowID string)
	OnWorkflowFinished WorkflowFinishedHook
	Logf               func(format string, args ...any)
}

// WorkflowRunProducer owns the execution engine: the serialization
// lock, the runner pump goroutines and the producer lifetime every
// turn derives from. The zero value is not usable; build it
// through WithWorkflowRuns. Close must be called at shutdown.
type WorkflowRunProducer struct {
	store              *WorkflowStore
	runner             WorkflowTurnRunner
	rotator            WorkflowWebhookSecretRotator
	cipher             *store.Cipher
	onChanged          func(workflowID string)
	onWorkflowFinished WorkflowFinishedHook
	logf               func(format string, args ...any)

	// ctx is the producer lifetime (see the file header).
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex // engine serialization (Bun `locked`)

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc // stepID -> turn cancel

	wg sync.WaitGroup // pump goroutines; Add happens before every go
}

// WithWorkflowRuns attaches the run engine by swapping the nine
// deferred route handlers WithWorkflows registered. Call it once,
// after WithWorkflows, with the live store. It announces
// workflows-v1 only when the deps serve all 18 routes end-to-end
// (Runner non-nil and a secret producer present — see the file
// header); with a nil Runner the deterministic kinds still settle
// and seam kinds fail honestly in their step row, and the
// capability stays unannounced. It returns nil (and changes
// nothing) when the store is nil or WithWorkflows has not run yet,
// so a misordered attach cannot half-serve the routes.
func (r *Router) WithWorkflowRuns(deps WorkflowRunsDeps) *WorkflowRunProducer {
	if deps.Store == nil {
		return nil
	}
	producer := newWorkflowRunProducer(deps)
	r.mu.Lock()
	defer r.mu.Unlock()
	handlers := map[string]Handler{
		workflowStartRunRoute:            producer.startRunHandler(),
		workflowRunStepRoute:             producer.runStepHandler(),
		workflowStopStepRoute:            producer.stopStepHandler(),
		workflowStopRunRoute:             producer.stopRunHandler(),
		workflowRetryStepRoute:           producer.retryStepHandler(),
		workflowDecideRoute:              producer.decideHandler(),
		workflowRunsRoute:                producer.runsHandler(),
		workflowRunRoute:                 producer.runHandler(),
		workflowRotateWebhookSecretRoute: producer.rotateWebhookSecretHandler(),
	}
	found := 0
	for i := range r.routes {
		if handler, ok := handlers[r.routes[i].Pattern]; ok && r.routes[i].Method == "POST" {
			r.routes[i].Handler = handler
			found++
		}
	}
	if found != len(handlers) {
		producer.Close()
		return nil
	}
	if deps.Runner != nil && (deps.Rotator != nil || deps.Cipher != nil) {
		for i := range r.defs {
			if r.defs[i].Name == WorkflowsCapability {
				r.defs[i].Announced = true
			}
		}
	}
	return producer
}

func newWorkflowRunProducer(deps WorkflowRunsDeps) *WorkflowRunProducer {
	ctx, cancel := context.WithCancel(context.Background())
	return &WorkflowRunProducer{
		store:     deps.Store,
		runner:    deps.Runner,
		rotator:   deps.Rotator,
		cipher:    deps.Cipher,
		onChanged: deps.OnChanged,
		logf:      deps.Logf,
		ctx:       ctx,
		cancel:    cancel,
		inflight:  map[string]context.CancelFunc{},
	}
}

// Close ends the producer lifetime: in-flight turn contexts are
// cancelled and Close waits for the pump goroutines to unwind.
// Steps left running at shutdown stay running in their rows (the
// Bun host settles interrupted steps from its sweep on restart;
// this host has no sweep yet — a documented restart gap). Close is
// safe to call twice.
func (p *WorkflowRunProducer) Close() {
	p.cancel()
	p.wg.Wait()
}

func (p *WorkflowRunProducer) log(format string, args ...any) {
	if p.logf != nil {
		p.logf(format, args...)
	}
}

func (p *WorkflowRunProducer) changed(workflowID string) {
	if p.onChanged != nil {
		p.onChanged(workflowID)
	}
}

// visibleDetailLoad is workflowDetailVisible over the producer's
// store (the core lane's hidden-agent half).
func (p *WorkflowRunProducer) visibleDetailLoad(ctx context.Context, req Request, workflowID string) (*WorkflowDetail, error) {
	return workflowDetailVisible(ctx, WorkflowsDeps{Store: p.store}, req, workflowID)
}

func (p *WorkflowRunProducer) registerInflight(stepID string, cancel context.CancelFunc) {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	p.inflight[stepID] = cancel
}

func (p *WorkflowRunProducer) unregisterInflight(stepID string) {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	delete(p.inflight, stepID)
}

func (p *WorkflowRunProducer) inflightCancel(stepID string) context.CancelFunc {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	return p.inflight[stepID]
}

// --- handlers ---------------------------------------------------------------

// startRunHandler serves POST /v1/workflows/start-run
// `{workflowId, requestId, fromNodeId?}` -> run detail.
func (p *WorkflowRunProducer) startRunHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "requestId"}, []string{"fromNodeId"})
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		requestID, err := decodeWorkflowIdentifier(raw["requestId"], "requestId")
		if err != nil {
			return Result{}, err
		}
		var fromNodeID *string
		if encoded, ok := raw["fromNodeId"]; ok {
			value, err := decodeWorkflowIdentifier(encoded, "fromNodeId")
			if err != nil {
				return Result{}, err
			}
			fromNodeID = &value
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		detail, err := p.visibleDetailLoad(ctx, req, workflowID)
		if err != nil {
			return Result{}, err
		}
		var triggerNodeID *string
		if fromNodeID != nil {
			node := workflowFindNode(&detail.Graph, *fromNodeID)
			if node == nil {
				return Result{}, ErrWorkflowNodeNotFound
			}
			if node.Kind == "trigger" {
				triggerNodeID = fromNodeID
				fromNodeID = nil
			}
		}
		for _, node := range detail.Graph.Nodes {
			if workflowRunScope(&detail.Graph, triggerNodeID, fromNodeID)[node.ID] && workflowUnsupportedNode(node) {
				return Result{}, errWorkflowNodeUnsupported
			}
		}
		run, created, err := p.store.StartRun(ctx, NewWorkflowRun{
			WorkflowID:     workflowID,
			TriggerNodeID:  triggerNodeID,
			FromNodeID:     fromNodeID,
			Source:         "manual",
			IdempotencyKey: "manual:" + requestID,
			Revision:       detail.Revision,
			Graph:          &detail.Graph,
		})
		if err != nil {
			return Result{}, err
		}
		if created {
			if err := p.store.AddRunVersion(ctx, workflowID, detail.Revision, &detail.Graph); err != nil {
				return Result{}, err
			}
			p.changed(workflowID)
			if err := p.advanceLocked(ctx, run); err != nil {
				return Result{}, err
			}
		}
		body, err := p.runDetailBodyLocked(ctx, run.ID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: body}, nil
	}
}

// runStepHandler serves POST /v1/workflows/run-step
// `{workflowId, nodeId, requestId}` -> the solo step.
func (p *WorkflowRunProducer) runStepHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "nodeId", "requestId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		nodeID, err := decodeWorkflowIdentifier(raw["nodeId"], "nodeId")
		if err != nil {
			return Result{}, err
		}
		requestID, err := decodeWorkflowIdentifier(raw["requestId"], "requestId")
		if err != nil {
			return Result{}, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		detail, err := p.visibleDetailLoad(ctx, req, workflowID)
		if err != nil {
			return Result{}, err
		}
		node := workflowFindNode(&detail.Graph, nodeID)
		if node == nil {
			return Result{}, ErrWorkflowNodeNotFound
		}
		if workflowUnsupportedNode(*node) {
			return Result{}, errWorkflowNodeUnsupported
		}
		if node.Kind == "approval" {
			return Result{}, errWorkflowApprovalAlone
		}
		if agentID := workflowNodeAgentID(*node); agentID != "" && workflowHidden(req, []string{agentID}) {
			return Result{}, ErrWorkflowStepNotFound
		}
		settled, err := p.store.LatestSettledSteps(ctx, workflowID)
		if err != nil {
			return Result{}, err
		}
		for _, edge := range detail.Graph.Edges {
			if edge.To != nodeID {
				continue
			}
			if source, ok := settled[edge.From]; ok && (source.Status == "failed" || source.Status == "stopped") {
				return Result{}, errWorkflowSourceNotDone
			}
		}
		latestDone, err := p.store.LatestDoneSteps(ctx, workflowID)
		if err != nil {
			return Result{}, err
		}
		input := workflowStepInputFor(*node, workflowSoloInputText(&detail.Graph, nodeID, latestDone), detail.Summary.Title, nil)
		step, err := p.store.AddStep(ctx, NewWorkflowStep{
			WorkflowID: workflowID,
			NodeID:     nodeID,
			Kind:       node.Kind,
			RequestID:  requestID,
			AgentID:    workflowAgentIDPtr(*node),
			Status:     "running",
			Input:      input,
		})
		if err != nil {
			return Result{}, err
		}
		p.changed(workflowID)
		if workflowStepIsOpen(step.Status) && p.inflightCancel(step.ID) == nil {
			p.executeLocked(ctx, step, *node, nil, detail.Summary.Title)
		}
		fresh, found, err := p.store.StepByID(ctx, step.ID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, ErrWorkflowStepNotFound
		}
		return Result{Status: http.StatusOK, Body: publicWorkflowStep(*fresh)}, nil
	}
}

// stopStepHandler serves POST /v1/workflows/stop-step `{stepId}` ->
// {}. A settled step is a no-op success (Bun stopStep).
func (p *WorkflowRunProducer) stopStepHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"stepId"}, nil)
		if err != nil {
			return Result{}, err
		}
		stepID, err := decodeWorkflowIdentifier(raw["stepId"], "stepId")
		if err != nil {
			return Result{}, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		step, err := p.stepVisibleLocked(ctx, req, stepID)
		if err != nil {
			return Result{}, err
		}
		if err := p.stopNowLocked(ctx, *step); err != nil {
			return Result{}, err
		}
		if step.RunID != nil {
			run, found, err := p.store.RunByID(ctx, *step.RunID)
			if err != nil {
				return Result{}, err
			}
			if found {
				if err := p.advanceLocked(ctx, *run); err != nil {
					return Result{}, err
				}
			}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// stopRunHandler serves POST /v1/workflows/stop-run `{runId}` -> {}.
// A terminal run is a no-op success (Bun stopRunNow).
func (p *WorkflowRunProducer) stopRunHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"runId"}, nil)
		if err != nil {
			return Result{}, err
		}
		runID, err := decodeWorkflowIdentifier(raw["runId"], "runId")
		if err != nil {
			return Result{}, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		run, err := p.runVisibleLocked(ctx, req, runID)
		if err != nil {
			return Result{}, err
		}
		if err := p.stopRunNowLocked(ctx, *run); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// retryStepHandler serves POST /v1/workflows/retry-step
// `{stepId, requestId}` -> the new attempt step.
func (p *WorkflowRunProducer) retryStepHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"stepId", "requestId"}, nil)
		if err != nil {
			return Result{}, err
		}
		stepID, err := decodeWorkflowIdentifier(raw["stepId"], "stepId")
		if err != nil {
			return Result{}, err
		}
		requestID, err := decodeWorkflowIdentifier(raw["requestId"], "requestId")
		if err != nil {
			return Result{}, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		failed, err := p.stepVisibleLocked(ctx, req, stepID)
		if err != nil {
			return Result{}, err
		}
		if failed.Status != "failed" && failed.Status != "stopped" {
			return Result{}, errWorkflowNotRetryable
		}
		detail, err := p.visibleDetailLoad(ctx, req, failed.WorkflowID)
		if err != nil {
			return Result{}, ErrWorkflowStepNotFound
		}
		var run *StoredWorkflowRun
		if failed.RunID != nil {
			found, ok, err := p.store.RunByID(ctx, *failed.RunID)
			if err != nil {
				return Result{}, err
			}
			if ok {
				run = found
			}
		}
		node := workflowFindNodeKind(detail.Graph, failed.NodeID, failed.Kind)
		if node == nil && run != nil && run.Graph != nil {
			node = workflowFindNodeKind(*run.Graph, failed.NodeID, failed.Kind)
		}
		if node == nil {
			return Result{}, ErrWorkflowNodeNotFound
		}
		graph := &detail.Graph
		if run != nil && run.Graph != nil {
			graph = run.Graph
		}
		input := failed.Input
		if node.Kind == "agent" {
			latest := map[string]StoredWorkflowStep{}
			if run != nil {
				steps, err := p.store.StepsOfRun(ctx, run.ID)
				if err != nil {
					return Result{}, err
				}
				for _, step := range steps {
					latest[step.NodeID] = step
				}
			} else {
				done, err := p.store.LatestDoneSteps(ctx, failed.WorkflowID)
				if err != nil {
					return Result{}, err
				}
				latest = done
			}
			input = workflowStepInputFor(*node, workflowSoloInputText(graph, failed.NodeID, latest), detail.Summary.Title, nil)
		}
		if run != nil {
			reopened, err := p.store.ReopenRun(ctx, run.ID)
			if err != nil {
				return Result{}, err
			}
			if reopened {
				p.changed(failed.WorkflowID)
			}
		}
		step, err := p.store.AddStep(ctx, NewWorkflowStep{
			WorkflowID: failed.WorkflowID,
			RunID:      failed.RunID,
			NodeID:     failed.NodeID,
			Kind:       failed.Kind,
			RequestID:  requestID,
			AgentID:    workflowAgentIDPtr(*node),
			Status:     "running",
			Input:      input,
		})
		if err != nil {
			return Result{}, err
		}
		p.changed(failed.WorkflowID)
		if workflowStepIsOpen(step.Status) && p.inflightCancel(step.ID) == nil {
			p.executeLocked(ctx, step, *node, run, detail.Summary.Title)
		}
		if run != nil {
			freshRun, found, err := p.store.RunByID(ctx, run.ID)
			if err != nil {
				return Result{}, err
			}
			if found {
				if err := p.advanceLocked(ctx, *freshRun); err != nil {
					return Result{}, err
				}
			}
		}
		fresh, found, err := p.store.StepByID(ctx, step.ID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, ErrWorkflowStepNotFound
		}
		return Result{Status: http.StatusOK, Body: publicWorkflowStep(*fresh)}, nil
	}
}

// decideHandler serves POST /v1/workflows/decide
// `{stepId, approved}` -> {}.
func (p *WorkflowRunProducer) decideHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"stepId", "approved"}, nil)
		if err != nil {
			return Result{}, err
		}
		stepID, err := decodeWorkflowIdentifier(raw["stepId"], "stepId")
		if err != nil {
			return Result{}, err
		}
		var approvedFlag *bool
		if err := json.Unmarshal(raw["approved"], &approvedFlag); err != nil || approvedFlag == nil {
			return Result{}, errInvalid("approved must be a boolean")
		}
		approved := *approvedFlag
		p.mu.Lock()
		defer p.mu.Unlock()
		step, err := p.stepVisibleLocked(ctx, req, stepID)
		if err != nil {
			return Result{}, err
		}
		if step.Status != "approval" {
			return Result{}, errWorkflowNoDecision
		}
		var end WorkflowStepEnd
		if approved {
			output := step.Input
			end = WorkflowStepEnd{Status: "done", Output: &output}
		} else {
			end = WorkflowStepEnd{Status: "stopped"}
		}
		settled, err := p.settleLocked(ctx, *step, end)
		if err != nil {
			return Result{}, err
		}
		if !settled || step.RunID == nil {
			return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
		}
		run, found, err := p.store.RunByID(ctx, *step.RunID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
		}
		if approved {
			err = p.advanceLocked(ctx, *run)
		} else {
			err = p.stopRunNowLocked(ctx, *run)
		}
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// runsHandler serves POST /v1/workflows/runs
// `{workflowId, limit, before?}` -> the run page.
func (p *WorkflowRunProducer) runsHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "limit"}, []string{"before"})
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		limitCount, err := decodeWorkflowCount(raw["limit"], "limit")
		if err != nil {
			return Result{}, err
		}
		if limitCount < 1 || limitCount > workflowRunPageLimit {
			return Result{}, errInvalid("invalid limit")
		}
		limit := int(limitCount)
		var before *string
		if encoded, ok := raw["before"]; ok {
			var value string
			if err := json.Unmarshal(encoded, &value); err != nil || utf16Len(value) > 64 {
				return Result{}, errInvalid("invalid before")
			}
			before = &value
		}
		if _, err := p.visibleDetailLoad(ctx, req, workflowID); err != nil {
			return Result{}, err
		}
		runs, hasMore, err := p.store.RunsPage(ctx, workflowID, before, limit)
		if err != nil {
			return Result{}, err
		}
		page := WorkflowRunPage{
			Runs:      make([]WorkflowRunDetail, 0, len(runs)),
			SoloSteps: []WorkflowStep{},
		}
		for _, run := range runs {
			detail, err := p.runDetailBodyLocked(ctx, run.ID)
			if err != nil {
				return Result{}, err
			}
			page.Runs = append(page.Runs, detail)
		}
		if before == nil {
			solo, err := p.store.SoloSteps(ctx, workflowID, limit)
			if err != nil {
				return Result{}, err
			}
			for _, step := range solo {
				page.SoloSteps = append(page.SoloSteps, publicWorkflowStep(step))
			}
		}
		if hasMore && len(runs) > 0 {
			last := runs[len(runs)-1]
			cursor := last.StartedAt + "|" + last.ID
			page.NextBefore = &cursor
		}
		return Result{Status: http.StatusOK, Body: page}, nil
	}
}

// runHandler serves POST /v1/workflows/run `{runId}` -> run detail.
func (p *WorkflowRunProducer) runHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"runId"}, nil)
		if err != nil {
			return Result{}, err
		}
		runID, err := decodeWorkflowIdentifier(raw["runId"], "runId")
		if err != nil {
			return Result{}, err
		}
		if _, err := p.runVisibleLocked(ctx, req, runID); err != nil {
			return Result{}, err
		}
		body, err := p.runDetailBodyLocked(ctx, runID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: body}, nil
	}
}

// rotateWebhookSecretHandler serves POST
// /v1/workflows/rotate-webhook-secret `{workflowId, nodeId}` ->
// `{secret}` (admin-only for remote peers, like the Bun route).
func (p *WorkflowRunProducer) rotateWebhookSecretHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "nodeId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		nodeID, err := decodeWorkflowIdentifier(raw["nodeId"], "nodeId")
		if err != nil {
			return Result{}, err
		}
		if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
			return Result{}, errAdminRequired()
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		detail, err := p.visibleDetailLoad(ctx, req, workflowID)
		if err != nil {
			return Result{}, err
		}
		isWebhook := false
		for _, trigger := range detail.Triggers {
			if trigger.NodeID == nodeID && trigger.Type == "webhook" {
				isWebhook = true
			}
		}
		if !isWebhook {
			return Result{}, ErrWorkflowWebhookNotFound
		}
		secret, err := p.rotateSecretLocked(ctx, workflowID, nodeID)
		if err != nil {
			return Result{}, err
		}
		if secret == "" || utf16Len(secret) > 128 {
			return Result{}, &Error{Code: "host_error", Message: "workflow webhook secret producer returned an invalid secret", Status: 500}
		}
		p.changed(workflowID)
		return Result{Status: http.StatusOK, Body: map[string]any{"secret": secret}}, nil
	}
}

// rotateSecretLocked mints and stores one workflow webhook secret
// through the deps Rotator, or the default Cipher path (see the
// file header). The caller holds the engine lock.
func (p *WorkflowRunProducer) rotateSecretLocked(ctx context.Context, workflowID, nodeID string) (string, error) {
	if p.rotator != nil {
		return p.rotator.RotateWorkflowSecret(ctx, workflowID, nodeID)
	}
	if p.cipher == nil {
		return "", errUnsupported("workflow webhook secret rotation is not available on this host")
	}
	secret, err := routines.GenerateWebhookSecret()
	if err != nil {
		return "", err
	}
	sealed, err := p.cipher.Seal(secret)
	if err != nil {
		return "", err
	}
	written, err := p.store.RotateWorkflowSecretRow(ctx, workflowID, nodeID, sealed, newUUID())
	if err != nil {
		return "", err
	}
	if !written {
		return "", ErrWorkflowWebhookNotFound
	}
	return secret, nil
}

// --- visibility helpers -------------------------------------------------------

// runVisibleLocked loads a run and answers ErrWorkflowRunNotFound
// when it is unknown or its workflow is invisible to the peer.
// The caller holds the engine lock (reads are also safe without
// it; the lock keeps the check and the following transition in one
// serialized step).
func (p *WorkflowRunProducer) runVisibleLocked(ctx context.Context, req Request, runID string) (*StoredWorkflowRun, error) {
	run, found, err := p.store.RunByID(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrWorkflowRunNotFound
	}
	if _, err := p.visibleDetailLoad(ctx, req, run.WorkflowID); err != nil {
		return nil, ErrWorkflowRunNotFound
	}
	return run, nil
}

// stepVisibleLocked is runVisibleLocked for a step id.
func (p *WorkflowRunProducer) stepVisibleLocked(ctx context.Context, req Request, stepID string) (*StoredWorkflowStep, error) {
	step, found, err := p.store.StepByID(ctx, stepID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrWorkflowStepNotFound
	}
	if _, err := p.visibleDetailLoad(ctx, req, step.WorkflowID); err != nil {
		return nil, ErrWorkflowStepNotFound
	}
	return step, nil
}

// runDetailBodyLocked renders one run detail, capping the steps at
// the wire bound from the tail (Bun memberRun). The caller holds
// the engine lock, or accepts a fresh read (runs/run handlers).
func (p *WorkflowRunProducer) runDetailBodyLocked(ctx context.Context, runID string) (WorkflowRunDetail, error) {
	run, found, err := p.store.RunByID(ctx, runID)
	if err != nil {
		return WorkflowRunDetail{}, err
	}
	if !found {
		return WorkflowRunDetail{}, ErrWorkflowRunNotFound
	}
	steps, err := p.store.StepsOfRun(ctx, runID)
	if err != nil {
		return WorkflowRunDetail{}, err
	}
	if len(steps) > workflowRunStepLimit {
		steps = steps[len(steps)-workflowRunStepLimit:]
	}
	out := WorkflowRunDetail{Run: publicWorkflowRun(*run), Steps: make([]WorkflowStep, 0, len(steps))}
	for _, step := range steps {
		out.Steps = append(out.Steps, publicWorkflowStep(step))
	}
	return out, nil
}

// --- engine -------------------------------------------------------------------

// advanceLocked walks one run forward (Bun advance, subset per the
// file header): repeated passes in topological scope order create
// steps whose settled inputs are ready, execute them, and finally
// recompute the run status. The caller holds the engine lock.
func (p *WorkflowRunProducer) advanceLocked(ctx context.Context, run StoredWorkflowRun) error {
	if run.Graph == nil {
		return nil
	}
	if run.Status == "stopping" {
		return p.settleRunStatusLocked(ctx, run, true)
	}
	title := ""
	if detail, found, err := p.store.Detail(ctx, run.WorkflowID); err == nil && found {
		title = detail.Summary.Title
	}
	scope := workflowRunScope(run.Graph, run.TriggerNodeID, run.FromNodeID)
	order := workflowTopoOrder(run.Graph, scope)
	nodes := map[string]WorkflowNode{}
	for _, node := range run.Graph.Nodes {
		nodes[node.ID] = node
	}
	// Out-of-scope input fallback (documented divergence): the
	// workflow's latest done steps feed from-node inputs.
	fallback, err := p.store.LatestDoneSteps(ctx, run.WorkflowID)
	if err != nil {
		return err
	}
	for pass := 0; pass <= workflowRunStepLimit; pass++ {
		steps, err := p.store.StepsOfRun(ctx, run.ID)
		if err != nil {
			return err
		}
		if len(steps) >= workflowRunStepLimit {
			break
		}
		latest := map[string]StoredWorkflowStep{}
		for _, step := range steps {
			latest[step.NodeID] = step
		}
		progressed := false
		for _, nodeID := range order {
			node := nodes[nodeID]
			current, hasCurrent := latest[nodeID]
			if hasCurrent && workflowStepIsOpen(current.Status) {
				continue
			}
			var scopeIncoming []WorkflowEdge
			for _, edge := range run.Graph.Edges {
				if edge.To == nodeID && scope[edge.From] {
					scopeIncoming = append(scopeIncoming, edge)
				}
			}
			waiting := false
			newer := false
			answered := false
			for _, edge := range scopeIncoming {
				source, ok := latest[edge.From]
				if !ok || workflowStepIsOpen(source.Status) {
					waiting = true
					continue
				}
				if workflowEdgeActive(edge, source) {
					answered = true
				}
				if !hasCurrent || source.Sequence > current.Sequence {
					newer = true
				}
			}
			if waiting {
				continue
			}
			if hasCurrent && !newer {
				continue
			}
			attempt := int64(1)
			if hasCurrent {
				attempt = current.Attempt + 1
			}
			requestID := fmt.Sprintf("%s:%s:%d", run.ID, nodeID, attempt)
			if len(scopeIncoming) > 0 && !answered {
				step, err := p.store.AddStep(ctx, NewWorkflowStep{
					WorkflowID: run.WorkflowID,
					RunID:      workflowStrPtr(run.ID),
					NodeID:     nodeID,
					Kind:       node.Kind,
					RequestID:  requestID,
					AgentID:    workflowAgentIDPtr(node),
					Status:     "skipped",
					Input:      "",
				})
				if err != nil {
					return err
				}
				p.changed(run.WorkflowID)
				latest[nodeID] = step
				progressed = true
				continue
			}
			inputs := workflowEdgeInputTexts(run.Graph, nodeID, latest, fallback)
			input := workflowStepInputFor(node, workflowInputText(inputs), title, run.Payload)
			step, err := p.store.AddStep(ctx, NewWorkflowStep{
				WorkflowID: run.WorkflowID,
				RunID:      workflowStrPtr(run.ID),
				NodeID:     nodeID,
				Kind:       node.Kind,
				RequestID:  requestID,
				AgentID:    workflowAgentIDPtr(node),
				Status:     "running",
				Input:      input,
			})
			if err != nil {
				return err
			}
			p.changed(run.WorkflowID)
			progressed = true
			p.executeLocked(ctx, step, node, &run, title)
			if fresh, found, ferr := p.store.StepByID(ctx, step.ID); ferr == nil && found {
				latest[nodeID] = *fresh
			} else {
				latest[nodeID] = step
			}
		}
		if !progressed {
			break
		}
	}
	return p.settleRunStatusLocked(ctx, run, false)
}

// settleRunStatusLocked recomputes one run's status from its
// latest steps (Bun advance tail + setRunStatus). stopping forces
// the stopping/stopped pair. The caller holds the engine lock.
func (p *WorkflowRunProducer) settleRunStatusLocked(ctx context.Context, run StoredWorkflowRun, stopping bool) error {
	steps, err := p.store.StepsOfRun(ctx, run.ID)
	if err != nil {
		return err
	}
	latest := map[string]StoredWorkflowStep{}
	for _, step := range steps {
		latest[step.NodeID] = step
	}
	var open []StoredWorkflowStep
	anyFailed, anyStopped := false, false
	for _, step := range latest {
		if workflowStepIsOpen(step.Status) {
			open = append(open, step)
			continue
		}
		switch step.Status {
		case "failed":
			anyFailed = true
		case "stopped":
			anyStopped = true
		}
	}
	stopping = stopping || run.Status == "stopping"
	var status string
	switch {
	case len(open) > 0 && stopping:
		status = "stopping"
	case len(open) > 0:
		status = "running"
		allApproval := true
		for _, step := range open {
			if step.Status != "approval" {
				allApproval = false
				break
			}
		}
		if allApproval {
			status = "approval"
		}
	case stopping:
		status = "stopped"
	case anyFailed:
		status = "failed"
	case anyStopped:
		status = "stopped"
	default:
		status = "done"
	}
	changedFlag, err := p.store.SetRunStatus(ctx, run.ID, status, nil)
	if err != nil {
		return err
	}
	if changedFlag {
		p.changed(run.WorkflowID)
	}
	return nil
}

// executeLocked runs one freshly-created running step: the
// deterministic kinds settle inline (Bun execute switch subset),
// approval parks, and seam kinds launch a pump goroutine. The
// caller holds the engine lock; the goroutine never runs under it.
func (p *WorkflowRunProducer) executeLocked(ctx context.Context, step StoredWorkflowStep, node WorkflowNode, run *StoredWorkflowRun, title string) {
	if workflowUnsupportedNode(node) {
		p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "failed", Error: workflowStrPtr(errWorkflowNodeUnsupported.Message)})
		return
	}
	switch node.Kind {
	case "trigger":
		output := ""
		if run != nil && run.Payload != nil {
			output = *run.Payload
		}
		p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "done", Output: &output})
	case "prompt":
		output := workflowNodeFieldText(node, "text")
		p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "done", Output: &output})
	case "asset":
		output := workflowNodeFieldText(node, "fileId")
		p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "done", Output: &output})
	case "approval":
		moved, err := p.store.AwaitApproval(ctx, step.ID)
		if err != nil {
			p.log("workflows: await approval step=%s: %v", step.ID, err)
			return
		}
		if moved {
			p.changed(step.WorkflowID)
		}
	case "output":
		if target := workflowNodeFieldText(node, "target"); target == "" {
			output := step.Input
			p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "done", Output: &output})
			return
		}
		p.launchRunnerLocked(ctx, step, node, run, title)
	case "condition", "agent", "llm", "image":
		p.launchRunnerLocked(ctx, step, node, run, title)
	default:
		p.settleLogLocked(ctx, step, WorkflowStepEnd{Status: "failed", Error: workflowStrPtr(errWorkflowNodeUnsupported.Message)})
	}
}

func (p *WorkflowRunProducer) settleLogLocked(ctx context.Context, step StoredWorkflowStep, end WorkflowStepEnd) {
	if _, err := p.settleLocked(ctx, step, end); err != nil {
		p.log("workflows: settle step=%s: %v", step.ID, err)
	}
}

// settleLocked applies one step end and fires OnChanged on a
// change. The caller holds the engine lock.
func (p *WorkflowRunProducer) settleLocked(ctx context.Context, step StoredWorkflowStep, end WorkflowStepEnd) (bool, error) {
	if end.Output != nil && utf16Len(*end.Output) > 32000 {
		clipped := truncateUTF16(*end.Output, 32000)
		end.Output = &clipped
	}
	if end.Error != nil && utf16Len(*end.Error) > 32000 {
		clipped := truncateUTF16(*end.Error, 32000)
		end.Error = &clipped
	}
	settled, err := p.store.SettleStep(ctx, step.ID, end)
	if err != nil {
		return false, err
	}
	if settled {
		p.changed(step.WorkflowID)
		if p.onWorkflowFinished != nil {
			p.onWorkflowFinished(ctx, step, end)
		}
	}
	return settled, nil
}

// launchRunnerLocked dispatches one seam step to its pump
// goroutine under the producer lifetime. The caller holds the
// engine lock; the goroutine re-acquires it only to settle.
func (p *WorkflowRunProducer) launchRunnerLocked(ctx context.Context, step StoredWorkflowStep, node WorkflowNode, run *StoredWorkflowRun, title string) {
	if p.runner == nil {
		p.settleLogLocked(ctx, step, WorkflowStepEnd{
			Status: "failed", Error: workflowStrPtr(errWorkflowStepExecutionGone.Message),
		})
		return
	}
	turnCtx, cancel := context.WithTimeout(p.ctx, defaultTurnTimeout)
	req := WorkflowTurnRequest{
		WorkflowID: step.WorkflowID,
		RunID:      step.RunID,
		StepID:     step.ID,
		NodeID:     step.NodeID,
		Kind:       step.Kind,
		AgentID:    step.AgentID,
		Input:      step.Input,
		Node:       node,
		Timeout:    defaultTurnTimeout,
	}
	p.registerInflight(step.ID, cancel)
	p.wg.Add(1)
	go p.runRunnerStep(turnCtx, cancel, req)
}

// runRunnerStep is the pump goroutine every seam step runs on. It
// always exits: the runner returns on turn end, interrupt,
// timeout, or producer Close. A stale completion (the step was
// stopped meanwhile) is dropped by the conditional settle.
func (p *WorkflowRunProducer) runRunnerStep(turnCtx context.Context, cancel context.CancelFunc, req WorkflowTurnRequest) {
	defer p.wg.Done()
	defer cancel()
	defer p.unregisterInflight(req.StepID)

	result, err := p.runner.RunStep(turnCtx, req)
	if p.ctx.Err() != nil {
		// Producer closing: leave the stored step running rather
		// than racing daemon shutdown writes (see Close).
		p.log("workflows: step ended during close step=%s status=%s err=%v", req.StepID, result.Status, err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current, found, gerr := p.store.StepByID(p.ctx, req.StepID)
	if gerr != nil {
		p.log("workflows: step reload step=%s: %v", req.StepID, gerr)
		return
	}
	if !found || !workflowStepIsOpen(current.Status) {
		// Stale: stop settled the step while its turn ran.
		return
	}
	if result.TurnID != "" {
		if aerr := p.store.AttachWorkflowTurn(p.ctx, req.StepID, result.TurnID); aerr != nil {
			p.log("workflows: attach turn step=%s: %v", req.StepID, aerr)
		}
	}
	var end WorkflowStepEnd
	switch {
	case err != nil:
		message := truncateUTF16(err.Error(), 32000)
		end = WorkflowStepEnd{Status: "failed", Error: &message}
	case result.Status == workflowTurnCompleted:
		output := result.Output
		var branch *string
		if result.Branch != nil && (*result.Branch == "yes" || *result.Branch == "no") {
			branch = result.Branch
		}
		end = WorkflowStepEnd{Status: "done", Output: &output, Branch: branch}
	case result.Status == workflowTurnInterrupted:
		end = WorkflowStepEnd{Status: "stopped"}
	case result.Status == workflowTurnFailed:
		message := result.Error
		if message == "" {
			message = "workflow step failed"
		}
		end = WorkflowStepEnd{Status: "failed", Error: &message}
	default:
		end = WorkflowStepEnd{Status: "failed", Error: workflowStrPtr("workflow step failed")}
	}
	settled, serr := p.settleLocked(p.ctx, *current, end)
	if serr != nil {
		p.log("workflows: settle step=%s: %v", req.StepID, serr)
		return
	}
	if !settled || current.RunID == nil {
		return
	}
	run, found, rerr := p.store.RunByID(p.ctx, *current.RunID)
	if rerr != nil || !found {
		if rerr != nil {
			p.log("workflows: run reload run=%s: %v", *current.RunID, rerr)
		}
		return
	}
	if aerr := p.advanceLocked(p.ctx, *run); aerr != nil {
		p.log("workflows: advance run=%s: %v", run.ID, aerr)
	}
}

// stopNowLocked interrupts one open step through the seam, cancels
// its local turn context and settles it stopped (Bun stopNow minus
// the paid-media exemption, which has no producer here). The
// caller holds the engine lock.
func (p *WorkflowRunProducer) stopNowLocked(ctx context.Context, step StoredWorkflowStep) error {
	if !workflowStepIsOpen(step.Status) {
		return nil
	}
	if p.runner != nil {
		p.runner.InterruptStep(ctx, WorkflowInterruptRequest{
			WorkflowID: step.WorkflowID,
			RunID:      step.RunID,
			StepID:     step.ID,
			NodeID:     step.NodeID,
			Kind:       step.Kind,
			AgentID:    step.AgentID,
			TurnID:     step.TurnID,
		})
	}
	if cancel := p.inflightCancel(step.ID); cancel != nil {
		cancel()
	}
	_, err := p.settleLocked(ctx, step, WorkflowStepEnd{Status: "stopped"})
	return err
}

// stopRunNowLocked stops a whole run (Bun stopRunNow): mark
// stopping, stop every open step, then advance to settle the run
// stopped. The caller holds the engine lock.
func (p *WorkflowRunProducer) stopRunNowLocked(ctx context.Context, run StoredWorkflowRun) error {
	marked, err := p.store.SetRunStatus(ctx, run.ID, "stopping", nil)
	if err != nil {
		return err
	}
	if !marked {
		// Terminal (or already stopping with no change): Bun
		// returns here; a stopping run's open steps are stopped
		// by the next stop/decide path, and there is no sweep in
		// this host to finish an already-stopping run (documented
		// restart gap in Close).
		return nil
	}
	p.changed(run.WorkflowID)
	steps, err := p.store.StepsOfRun(ctx, run.ID)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if workflowStepIsOpen(step.Status) {
			if err := p.stopNowLocked(ctx, step); err != nil {
				return err
			}
		}
	}
	run.Status = "stopping"
	return p.advanceLocked(ctx, run)
}

// --- graph helpers --------------------------------------------------------------

func workflowStrPtr(value string) *string { return &value }

func workflowFindNode(graph *WorkflowGraph, nodeID string) *WorkflowNode {
	for i := range graph.Nodes {
		if graph.Nodes[i].ID == nodeID {
			return &graph.Nodes[i]
		}
	}
	return nil
}

func workflowFindNodeKind(graph WorkflowGraph, nodeID, kind string) *WorkflowNode {
	for i := range graph.Nodes {
		if graph.Nodes[i].ID == nodeID && graph.Nodes[i].Kind == kind {
			return &graph.Nodes[i]
		}
	}
	return nil
}

func workflowAgentIDPtr(node WorkflowNode) *string {
	if id := workflowNodeAgentID(node); id != "" {
		return &id
	}
	return nil
}

func workflowNodeFieldText(node WorkflowNode, name string) string {
	if value, ok := node.Fields[name].(string); ok {
		return value
	}
	return ""
}

// workflowUnsupportedNode mirrors Bun unsupportedNode: an asset
// without a file, a `message` trigger, or a file-target output.
func workflowUnsupportedNode(node WorkflowNode) bool {
	switch node.Kind {
	case "asset":
		return workflowNodeFieldText(node, "fileId") == ""
	case "trigger":
		return workflowNodeFieldText(node, "trigger") == "message"
	case "output":
		return workflowNodeFieldText(node, "target") == "file"
	}
	return false
}

// workflowRunScope returns the step nodes a run walks (Bun
// runScope subset, see the file header): every step node when the
// run has no origin, else the steps reachable from the origin
// (trigger or from-node), origin included.
func workflowRunScope(graph *WorkflowGraph, triggerNodeID, fromNodeID *string) map[string]bool {
	scope := map[string]bool{}
	for _, node := range graph.Nodes {
		if workflowRunStepKinds[node.Kind] {
			scope[node.ID] = true
		}
	}
	origin := ""
	if triggerNodeID != nil {
		origin = *triggerNodeID
	} else if fromNodeID != nil {
		origin = *fromNodeID
	}
	if origin == "" || !scope[origin] {
		return scope
	}
	outgoing := map[string][]WorkflowEdge{}
	for _, edge := range graph.Edges {
		outgoing[edge.From] = append(outgoing[edge.From], edge)
	}
	reached := map[string]bool{origin: true}
	pending := []string{origin}
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, edge := range outgoing[id] {
			if !reached[edge.To] {
				reached[edge.To] = true
				pending = append(pending, edge.To)
			}
		}
	}
	for id := range scope {
		if !reached[id] {
			delete(scope, id)
		}
	}
	return scope
}

// workflowTopoOrder orders scope nodes by their incoming edges
// (graph order breaks ties, cycles keep graph order at the tail —
// Bun graphOrder over forward edges, loop edges included here per
// the documented subset).
func workflowTopoOrder(graph *WorkflowGraph, scope map[string]bool) []string {
	remaining := map[string]int{}
	outgoing := map[string][]WorkflowEdge{}
	for _, node := range graph.Nodes {
		if scope[node.ID] {
			remaining[node.ID] = 0
		}
	}
	for _, edge := range graph.Edges {
		if scope[edge.From] && scope[edge.To] {
			remaining[edge.To]++
			outgoing[edge.From] = append(outgoing[edge.From], edge)
		}
	}
	ready := []string{}
	for _, node := range graph.Nodes {
		if scope[node.ID] && remaining[node.ID] == 0 {
			ready = append(ready, node.ID)
		}
	}
	order := []string{}
	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		order = append(order, id)
		for _, edge := range outgoing[id] {
			remaining[edge.To]--
			if remaining[edge.To] == 0 {
				ready = append(ready, edge.To)
			}
		}
	}
	if len(order) < len(scope) {
		emitted := map[string]bool{}
		for _, id := range order {
			emitted[id] = true
		}
		for _, node := range graph.Nodes {
			if scope[node.ID] && !emitted[node.ID] {
				order = append(order, node.ID)
			}
		}
	}
	return order
}

// workflowEdgeActive mirrors Bun edgeActive: a done source whose
// branch (for condition sources) matches the edge.
func workflowEdgeActive(edge WorkflowEdge, source StoredWorkflowStep) bool {
	if source.Status != "done" {
		return false
	}
	if source.Kind != "condition" {
		return true
	}
	return edge.Branch != nil && source.Branch != nil && *edge.Branch == *source.Branch
}

// workflowEdgeInputTexts collects the active incoming outputs of
// one node (latest-in-run first, then the done fallback).
func workflowEdgeInputTexts(graph *WorkflowGraph, nodeID string, latest, fallback map[string]StoredWorkflowStep) []string {
	var inputs []string
	for _, edge := range graph.Edges {
		if edge.To != nodeID {
			continue
		}
		source, ok := latest[edge.From]
		if !ok {
			source, ok = fallback[edge.From]
		}
		if !ok || !workflowEdgeActive(edge, source) {
			continue
		}
		if source.Output != nil {
			inputs = append(inputs, *source.Output)
		} else {
			inputs = append(inputs, "")
		}
	}
	return inputs
}

// workflowSoloInputText is workflowEdgeInputTexts over a done map
// (Bun soloInputs subset).
func workflowSoloInputText(graph *WorkflowGraph, nodeID string, latestDone map[string]StoredWorkflowStep) string {
	return workflowInputText(workflowEdgeInputTexts(graph, nodeID, latestDone, nil))
}

// workflowInputText joins step inputs (Bun inputText).
func workflowInputText(inputs []string) string {
	parts := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if trimmed := strings.TrimSpace(input); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	switch {
	case len(parts) == 0:
		return ""
	case len(parts) == 1:
		return parts[0]
	default:
		var b strings.Builder
		for i, part := range parts {
			if i > 0 {
				b.WriteString("\n\n")
			}
			fmt.Fprintf(&b, "Input %d:\n\n%s", i+1, part)
		}
		return b.String()
	}
}

// workflowStepInputFor computes one step's stored input (Bun
// stepInput subset: no template filling, see the file header).
func workflowStepInputFor(node WorkflowNode, inputsText, title string, payload *string) string {
	switch node.Kind {
	case "trigger":
		if payload != nil {
			return *payload
		}
		return ""
	case "output":
		if message := workflowNodeFieldText(node, "message"); strings.TrimSpace(message) != "" {
			return message
		}
		return inputsText
	case "agent":
		task := strings.TrimSpace(workflowNodeFieldText(node, "task"))
		if task == "" {
			task = "Do this step of the workflow with the input below."
		}
		text := fmt.Sprintf("The workflow %q gives you one step.\n%s", title, task)
		if inputsText != "" {
			text += "\n\n--- input ---\n" + inputsText
		}
		return text
	default:
		return inputsText
	}
}
