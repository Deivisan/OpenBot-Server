package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// fakeWorkflowRunner is the hermetic WorkflowTurnRunner: it
// records every dispatch/interrupt, fails the next N calls on
// demand, parks the next N calls until an interrupt (or context
// cancel) releases them, and otherwise completes instantly with a
// canned output. It never touches SQLite or ACP.
type fakeWorkflowRunner struct {
	mu            sync.Mutex
	calls         []WorkflowTurnRequest
	interrupts    []WorkflowInterruptRequest
	output        string
	failNext      int
	blockNext     int
	release       chan struct{}
	releaseClosed bool
	entered       chan struct{}
}

func newFakeWorkflowRunner() *fakeWorkflowRunner {
	return &fakeWorkflowRunner{
		output:  "agent answer",
		release: make(chan struct{}),
		entered: make(chan struct{}, 64),
	}
}

func (f *fakeWorkflowRunner) RunStep(ctx context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	fail := f.failNext > 0
	if fail {
		f.failNext--
	}
	block := f.blockNext > 0
	if block {
		f.blockNext--
	}
	f.mu.Unlock()

	select {
	case f.entered <- struct{}{}:
	default:
	}
	if fail {
		return WorkflowTurnResult{TurnID: "turn-fake", Status: workflowTurnFailed, Error: "boom"}, nil
	}
	if block {
		select {
		case <-f.release:
			return WorkflowTurnResult{Status: workflowTurnInterrupted}, nil
		case <-ctx.Done():
			return WorkflowTurnResult{Status: workflowTurnInterrupted}, nil
		}
	}
	return WorkflowTurnResult{TurnID: "turn-fake", Status: workflowTurnCompleted, Output: f.output}, nil
}

func (f *fakeWorkflowRunner) InterruptStep(ctx context.Context, req WorkflowInterruptRequest) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupts = append(f.interrupts, req)
	if !f.releaseClosed {
		f.releaseClosed = true
		close(f.release)
	}
	return true
}

func (f *fakeWorkflowRunner) setOutput(output string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.output = output
}

func (f *fakeWorkflowRunner) setFailNext(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext = n
}

func (f *fakeWorkflowRunner) setBlockNext(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockNext = n
}

func (f *fakeWorkflowRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeWorkflowRunner) call(i int) WorkflowTurnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func (f *fakeWorkflowRunner) interruptSnapshot() []WorkflowInterruptRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowInterruptRequest(nil), f.interrupts...)
}

func (f *fakeWorkflowRunner) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("fake workflow runner: no dispatch entered within 5s")
	}
}

// fakeWorkflowSecretRotator is the hermetic secret seam.
type fakeWorkflowSecretRotator struct {
	mu    sync.Mutex
	calls [][2]string
}

func (f *fakeWorkflowSecretRotator) RotateWorkflowSecret(ctx context.Context, workflowID, nodeID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [2]string{workflowID, nodeID})
	return "whsec-fake", nil
}

func (f *fakeWorkflowSecretRotator) snapshot() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]string(nil), f.calls...)
}

// openWorkflowRunsRouter builds a router with the workflows core
// surface and the run engine attached over a real temp SQLite
// database.
func openWorkflowRunsRouter(t *testing.T, deps WorkflowRunsDeps) (*Router, *WorkflowStore) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if deps.Store == nil {
		deps.Store = NewWorkflowStore(db)
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithWorkflows(WorkflowsDeps{Store: deps.Store})
	producer := router.WithWorkflowRuns(deps)
	if producer == nil {
		t.Fatal("WithWorkflowRuns returned nil producer")
	}
	t.Cleanup(func() { producer.Close() })
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithWorkflowRuns: %v", err)
	}
	return router, deps.Store
}

const workflowRunsAgentGraph = `{
  "nodes":[
    {"id":"t1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"manual"}},
    {"id":"p1","kind":"prompt","at":{"x":10,"y":0},"fields":{"text":"hello"}},
    {"id":"a1n","kind":"agent","at":{"x":20,"y":0},"fields":{"agentId":"a1","task":"Do it"}},
    {"id":"o1","kind":"output","at":{"x":30,"y":0},"fields":{}}
  ],
  "edges":[
    {"id":"e1","from":"t1","to":"p1","type":"text"},
    {"id":"e2","from":"p1","to":"a1n","type":"text"},
    {"id":"e3","from":"a1n","to":"o1","type":"text"}
  ],
  "strokes":[]
}`

const workflowRunsApprovalGraph = `{
  "nodes":[
    {"id":"t1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"manual"}},
    {"id":"p1","kind":"prompt","at":{"x":10,"y":0},"fields":{"text":"please"}},
    {"id":"ap1","kind":"approval","at":{"x":20,"y":0},"fields":{"question":"ok?"}},
    {"id":"o1","kind":"output","at":{"x":30,"y":0},"fields":{}}
  ],
  "edges":[
    {"id":"e1","from":"t1","to":"p1","type":"text"},
    {"id":"e2","from":"p1","to":"ap1","type":"text"},
    {"id":"e3","from":"ap1","to":"o1","type":"text"}
  ],
  "strokes":[]
}`

const workflowRunsWebhookGraph = `{
  "nodes":[
    {"id":"w1","kind":"trigger","at":{"x":0,"y":0},"fields":{"trigger":"webhook"}},
    {"id":"p1","kind":"prompt","at":{"x":10,"y":0},"fields":{"text":"hi"}}
  ],
  "edges":[
    {"id":"e1","from":"w1","to":"p1","type":"text"}
  ],
  "strokes":[]
}`

func workflowRunDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
	return result
}

// waitWorkflowRunStatus polls the run route until the run reaches
// the wanted status and returns the full run detail body.
func waitWorkflowRunStatus(t *testing.T, router *Router, runID, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		result := workflowRunDispatch(t, router, "/v1/workflows/run", `{"runId":"`+runID+`"}`)
		if result.Status == 200 {
			body := workflowBody(t, result)
			run := body["run"].(map[string]any)
			if run["status"] == want {
				return body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s: status did not become %q within 10s (last status %d body %v)", runID, want, result.Status, result.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func workflowStepsByNode(detail map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, raw := range detail["steps"].([]any) {
		step := raw.(map[string]any)
		out[step["nodeId"].(string)] = step
	}
	return out
}

func startWorkflowRun(t *testing.T, router *Router, workflowID, requestID string) (string, map[string]any) {
	t.Helper()
	result := workflowRunDispatch(t, router, "/v1/workflows/start-run",
		`{"workflowId":"`+workflowID+`","requestId":"`+requestID+`"}`)
	if result.Status != 200 {
		t.Fatalf("start-run: status %d body %v, want 200", result.Status, result.Body)
	}
	body := workflowBody(t, result)
	run, ok := body["run"].(map[string]any)
	if !ok || run["id"] == nil {
		t.Fatalf("start-run: body %v, want run.id", body)
	}
	return run["id"].(string), body
}

func TestWorkflowsRunsStartCompletesViaRunner(t *testing.T) {
	fake := newFakeWorkflowRunner()
	rotator := &fakeWorkflowSecretRotator{}
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake, Rotator: rotator})

	announced := false
	for _, name := range router.Capabilities() {
		if name == WorkflowsCapability {
			announced = true
		}
	}
	if !announced {
		t.Fatalf("capabilities %v: workflows-v1 not announced with runner+rotator wired", router.Capabilities())
	}

	id, _ := mustCreateWorkflow(t, router, `{"title":"agent flow","graph":`+workflowRunsAgentGraph+`}`)
	runID, _ := startWorkflowRun(t, router, id, "req-1")
	detail := waitWorkflowRunStatus(t, router, runID, "done")
	steps := workflowStepsByNode(detail)
	if got := steps["t1"]["status"]; got != "done" {
		t.Fatalf("trigger step: %v, want done", steps["t1"])
	}
	if got := steps["p1"]["output"]; got != "hello" {
		t.Fatalf("prompt step output: %v, want hello", steps["p1"])
	}
	if got := steps["a1n"]["status"]; got != "done" {
		t.Fatalf("agent step: %v, want done", steps["a1n"])
	}
	if got := steps["a1n"]["output"]; got != "agent answer" {
		t.Fatalf("agent step output: %v, want agent answer", steps["a1n"])
	}
	if got := steps["o1"]["output"]; got != "agent answer" {
		t.Fatalf("output step output: %v, want agent answer", steps["o1"])
	}
	if fake.callCount() != 1 {
		t.Fatalf("runner calls: %d, want 1", fake.callCount())
	}
	call := fake.call(0)
	if call.Kind != "agent" || call.AgentID == nil || *call.AgentID != "a1" {
		t.Fatalf("runner call: kind %q agent %v, want agent/a1", call.Kind, call.AgentID)
	}
	if !strings.Contains(call.Input, "Do it") || !strings.Contains(call.Input, "hello") {
		t.Fatalf("runner input %q, want task and prompt output", call.Input)
	}

	// Idempotent replay: same requestId answers the same run and
	// does not re-dispatch the agent step.
	againID, _ := startWorkflowRun(t, router, id, "req-1")
	if againID != runID {
		t.Fatalf("idempotent start-run: run %q, want %q", againID, runID)
	}
	if fake.callCount() != 1 {
		t.Fatalf("runner calls after replay: %d, want 1", fake.callCount())
	}
}

func TestWorkflowsRunsStopRunAndStep(t *testing.T) {
	fake := newFakeWorkflowRunner()
	fake.setBlockNext(1)
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake, Rotator: &fakeWorkflowSecretRotator{}})
	id, _ := mustCreateWorkflow(t, router, `{"title":"stop flow","graph":`+workflowRunsAgentGraph+`}`)
	runID, _ := startWorkflowRun(t, router, id, "req-stop")
	fake.waitEntered(t)

	ghostStep := workflowRunDispatch(t, router, "/v1/workflows/stop-step", `{"stepId":"ghost"}`)
	if ghostStep.Status != 404 || errorCode(t, ghostStep) != "not_found" {
		t.Fatalf("stop-step ghost: status %d code %s, want 404 not_found", ghostStep.Status, errorCode(t, ghostStep))
	}
	ghostRun := workflowRunDispatch(t, router, "/v1/workflows/stop-run", `{"runId":"ghost"}`)
	if ghostRun.Status != 404 || errorCode(t, ghostRun) != "not_found" {
		t.Fatalf("stop-run ghost: status %d code %s, want 404 not_found", ghostRun.Status, errorCode(t, ghostRun))
	}

	stopped := workflowRunDispatch(t, router, "/v1/workflows/stop-run", `{"runId":"`+runID+`"}`)
	if stopped.Status != 200 {
		t.Fatalf("stop-run: status %d body %v, want 200", stopped.Status, stopped.Body)
	}
	detail := waitWorkflowRunStatus(t, router, runID, "stopped")
	steps := workflowStepsByNode(detail)
	if got := steps["a1n"]["status"]; got != "stopped" {
		t.Fatalf("agent step after stop-run: %v, want stopped", steps["a1n"])
	}
	if len(fake.interruptSnapshot()) != 1 {
		t.Fatalf("runner interrupts: %d, want 1", len(fake.interruptSnapshot()))
	}
}

func TestWorkflowsRunsRetryAfterFailure(t *testing.T) {
	fake := newFakeWorkflowRunner()
	fake.setFailNext(1)
	fake.setOutput("second attempt")
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake, Rotator: &fakeWorkflowSecretRotator{}})
	id, _ := mustCreateWorkflow(t, router, `{"title":"retry flow","graph":`+workflowRunsAgentGraph+`}`)
	runID, _ := startWorkflowRun(t, router, id, "req-retry")
	detail := waitWorkflowRunStatus(t, router, runID, "failed")
	steps := workflowStepsByNode(detail)
	agentStep := steps["a1n"]
	if agentStep["status"] != "failed" || agentStep["error"] != "boom" {
		t.Fatalf("agent step after failure: %v, want failed/boom", agentStep)
	}
	agentStepID := agentStep["id"].(string)
	triggerStepID := steps["t1"]["id"].(string)

	retryDone := workflowRunDispatch(t, router, "/v1/workflows/retry-step",
		`{"stepId":"`+triggerStepID+`","requestId":"r-done"}`)
	if retryDone.Status != 400 || errorCode(t, retryDone) != "invalid_request" {
		t.Fatalf("retry done step: status %d code %s, want 400 invalid_request", retryDone.Status, errorCode(t, retryDone))
	}
	retryGhost := workflowRunDispatch(t, router, "/v1/workflows/retry-step",
		`{"stepId":"ghost","requestId":"r-ghost"}`)
	if retryGhost.Status != 404 || errorCode(t, retryGhost) != "not_found" {
		t.Fatalf("retry ghost: status %d code %s, want 404 not_found", retryGhost.Status, errorCode(t, retryGhost))
	}

	retried := workflowRunDispatch(t, router, "/v1/workflows/retry-step",
		`{"stepId":"`+agentStepID+`","requestId":"r2"}`)
	if retried.Status != 200 {
		t.Fatalf("retry-step: status %d body %v, want 200", retried.Status, retried.Body)
	}
	retriedStep := workflowBody(t, retried)
	if retriedStep["attempt"] != float64(2) {
		t.Fatalf("retry step attempt: %v, want 2", retriedStep)
	}
	detail = waitWorkflowRunStatus(t, router, runID, "done")
	steps = workflowStepsByNode(detail)
	if got := steps["a1n"]["output"]; got != "second attempt" {
		t.Fatalf("retried agent output: %v, want second attempt", steps["a1n"])
	}
	if fake.callCount() != 2 {
		t.Fatalf("runner calls: %d, want 2", fake.callCount())
	}

	// Replaying the retry requestId dedupes on (workflow, request).
	replay := workflowRunDispatch(t, router, "/v1/workflows/retry-step",
		`{"stepId":"`+agentStepID+`","requestId":"r2"}`)
	if replay.Status != 200 {
		t.Fatalf("retry replay: status %d body %v, want 200", replay.Status, replay.Body)
	}
	if workflowBody(t, replay)["id"] != retriedStep["id"] {
		t.Fatalf("retry replay step: %v, want %v", workflowBody(t, replay), retriedStep["id"])
	}
	if fake.callCount() != 2 {
		t.Fatalf("runner calls after replay: %d, want 2", fake.callCount())
	}
}

func TestWorkflowsRunsDecideApproval(t *testing.T) {
	fake := newFakeWorkflowRunner()
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake, Rotator: &fakeWorkflowSecretRotator{}})
	id, _ := mustCreateWorkflow(t, router, `{"title":"approval flow","graph":`+workflowRunsApprovalGraph+`}`)

	runID, _ := startWorkflowRun(t, router, id, "req-decide-1")
	detail := waitWorkflowRunStatus(t, router, runID, "approval")
	steps := workflowStepsByNode(detail)
	approval := steps["ap1"]
	if approval["status"] != "approval" {
		t.Fatalf("approval step: %v, want approval", approval)
	}
	approvalID := approval["id"].(string)
	promptID := steps["p1"]["id"].(string)

	decidePrompt := workflowRunDispatch(t, router, "/v1/workflows/decide",
		`{"stepId":"`+promptID+`","approved":true}`)
	if decidePrompt.Status != 400 || errorCode(t, decidePrompt) != "invalid_request" {
		t.Fatalf("decide non-approval: status %d code %s, want 400 invalid_request", decidePrompt.Status, errorCode(t, decidePrompt))
	}
	decideGhost := workflowRunDispatch(t, router, "/v1/workflows/decide",
		`{"stepId":"ghost","approved":true}`)
	if decideGhost.Status != 404 || errorCode(t, decideGhost) != "not_found" {
		t.Fatalf("decide ghost: status %d code %s, want 404 not_found", decideGhost.Status, errorCode(t, decideGhost))
	}

	rejected := workflowRunDispatch(t, router, "/v1/workflows/decide",
		`{"stepId":"`+approvalID+`","approved":false}`)
	if rejected.Status != 200 {
		t.Fatalf("decide reject: status %d body %v, want 200", rejected.Status, rejected.Body)
	}
	detail = waitWorkflowRunStatus(t, router, runID, "stopped")
	if got := workflowStepsByNode(detail)["ap1"]["status"]; got != "stopped" {
		t.Fatalf("approval step after reject: %v, want stopped", workflowStepsByNode(detail)["ap1"])
	}

	runID2, _ := startWorkflowRun(t, router, id, "req-decide-2")
	detail = waitWorkflowRunStatus(t, router, runID2, "approval")
	approvalID2 := workflowStepsByNode(detail)["ap1"]["id"].(string)
	approved := workflowRunDispatch(t, router, "/v1/workflows/decide",
		`{"stepId":"`+approvalID2+`","approved":true}`)
	if approved.Status != 200 {
		t.Fatalf("decide approve: status %d body %v, want 200", approved.Status, approved.Body)
	}
	detail = waitWorkflowRunStatus(t, router, runID2, "done")
	steps = workflowStepsByNode(detail)
	if got := steps["ap1"]["output"]; got != "please" {
		t.Fatalf("approval step output after approve: %v, want its input please", steps["ap1"])
	}
	if got := steps["o1"]["output"]; got != "please" {
		t.Fatalf("output step after approve: %v, want please", steps["o1"])
	}
}

func TestWorkflowsRunsListReadAndSolo(t *testing.T) {
	fake := newFakeWorkflowRunner()
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake, Rotator: &fakeWorkflowSecretRotator{}})
	id, _ := mustCreateWorkflow(t, router, `{"title":"list flow","graph":`+workflowRunsAgentGraph+`}`)
	runA, _ := startWorkflowRun(t, router, id, "req-a")
	waitWorkflowRunStatus(t, router, runA, "done")
	// The page cursor orders by started_at (millisecond text): keep
	// the two runs in distinct milliseconds so newest-first is
	// deterministic.
	time.Sleep(20 * time.Millisecond)
	runB, _ := startWorkflowRun(t, router, id, "req-b")
	waitWorkflowRunStatus(t, router, runB, "done")

	solo := workflowRunDispatch(t, router, "/v1/workflows/run-step",
		`{"workflowId":"`+id+`","nodeId":"p1","requestId":"solo-1"}`)
	if solo.Status != 200 {
		t.Fatalf("run-step: status %d body %v, want 200", solo.Status, solo.Body)
	}
	soloStep := workflowBody(t, solo)
	if soloStep["output"] != "hello" || soloStep["runId"] != nil {
		t.Fatalf("solo step: %v, want done prompt with null runId", soloStep)
	}

	page1 := workflowRunDispatch(t, router, "/v1/workflows/runs", `{"workflowId":"`+id+`","limit":1}`)
	if page1.Status != 200 {
		t.Fatalf("runs page1: status %d body %v, want 200", page1.Status, page1.Body)
	}
	page1Body := workflowBody(t, page1)
	runs1 := page1Body["runs"].([]any)
	if len(runs1) != 1 || runs1[0].(map[string]any)["run"].(map[string]any)["id"] != runB {
		t.Fatalf("runs page1: %v, want newest run first", page1Body["runs"])
	}
	cursor, ok := page1Body["nextBefore"].(string)
	if !ok || cursor == "" {
		t.Fatalf("runs page1 nextBefore: %v, want cursor", page1Body["nextBefore"])
	}
	soloSteps := page1Body["soloSteps"].([]any)
	if len(soloSteps) != 1 || soloSteps[0].(map[string]any)["id"] != soloStep["id"] {
		t.Fatalf("runs page1 soloSteps: %v, want the solo step", soloSteps)
	}

	page2 := workflowRunDispatch(t, router, "/v1/workflows/runs",
		`{"workflowId":"`+id+`","limit":1,"before":"`+cursor+`"}`)
	if page2.Status != 200 {
		t.Fatalf("runs page2: status %d body %v, want 200", page2.Status, page2.Body)
	}
	page2Body := workflowBody(t, page2)
	runs2 := page2Body["runs"].([]any)
	if len(runs2) != 1 || runs2[0].(map[string]any)["run"].(map[string]any)["id"] != runA {
		t.Fatalf("runs page2: %v, want the older run", page2Body["runs"])
	}
	if page2Body["nextBefore"] != nil {
		t.Fatalf("runs page2 nextBefore: %v, want null", page2Body["nextBefore"])
	}
	if len(page2Body["soloSteps"].([]any)) != 0 {
		t.Fatalf("runs page2 soloSteps: %v, want empty past page one", page2Body["soloSteps"])
	}

	for _, tc := range []struct {
		name   string
		path   string
		body   string
		status int
		code   string
	}{
		{"run ghost", "/v1/workflows/run", `{"runId":"ghost"}`, 404, "not_found"},
		{"runs ghost workflow", "/v1/workflows/runs", `{"workflowId":"ghost","limit":1}`, 404, "not_found"},
		{"start ghost workflow", "/v1/workflows/start-run", `{"workflowId":"ghost","requestId":"r1"}`, 404, "not_found"},
		{"start ghost from-node", "/v1/workflows/start-run", `{"workflowId":"` + id + `","requestId":"r2","fromNodeId":"ghost"}`, 404, "not_found"},
		{"runs limit 0", "/v1/workflows/runs", `{"workflowId":"` + id + `","limit":0}`, 400, "invalid_request"},
		{"runs limit 51", "/v1/workflows/runs", `{"workflowId":"` + id + `","limit":51}`, 400, "invalid_request"},
		{"run-step trigger solo", "/v1/workflows/run-step", `{"workflowId":"` + id + `","nodeId":"t1","requestId":"x1"}`, 200, ""},
	} {
		result := workflowRunDispatch(t, router, tc.path, tc.body)
		if tc.code == "" {
			if result.Status != tc.status {
				t.Errorf("%s: status %d body %v, want %d", tc.name, result.Status, result.Body, tc.status)
			}
			continue
		}
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}
}

func TestWorkflowsRunsRotateWebhookSecret(t *testing.T) {
	rotator := &fakeWorkflowSecretRotator{}
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: newFakeWorkflowRunner(), Rotator: rotator})
	id, _ := mustCreateWorkflow(t, router, `{"title":"webhook flow","graph":`+workflowRunsWebhookGraph+`}`)

	rotated := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"`+id+`","nodeId":"w1"}`)
	if rotated.Status != 200 {
		t.Fatalf("rotate: status %d body %v, want 200", rotated.Status, rotated.Body)
	}
	if got := workflowBody(t, rotated)["secret"]; got != "whsec-fake" {
		t.Fatalf("rotate secret: %v, want whsec-fake", workflowBody(t, rotated))
	}
	calls := rotator.snapshot()
	if len(calls) != 1 || calls[0] != [2]string{id, "w1"} {
		t.Fatalf("rotator calls: %v, want one (workflow, w1)", calls)
	}

	notWebhook := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"`+id+`","nodeId":"p1"}`)
	if notWebhook.Status != 404 || errorCode(t, notWebhook) != "not_found" {
		t.Fatalf("rotate non-webhook: status %d code %s, want 404 not_found", notWebhook.Status, errorCode(t, notWebhook))
	}
	ghost := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"ghost","nodeId":"w1"}`)
	if ghost.Status != 404 || errorCode(t, ghost) != "not_found" {
		t.Fatalf("rotate ghost workflow: status %d code %s, want 404 not_found", ghost.Status, errorCode(t, ghost))
	}
	if len(rotator.snapshot()) != 1 {
		t.Fatalf("rotator calls after refusals: %d, want 1", len(rotator.snapshot()))
	}
}

func TestWorkflowsRunsRotateWithCipher(t *testing.T) {
	cipher, err := store.EnsureCipher(filepath.Join(t.TempDir(), "secret-storage.key"))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: newFakeWorkflowRunner(), Cipher: cipher})
	id, _ := mustCreateWorkflow(t, router, `{"title":"cipher flow","graph":`+workflowRunsWebhookGraph+`}`)

	first := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"`+id+`","nodeId":"w1"}`)
	if first.Status != 200 {
		t.Fatalf("rotate with cipher: status %d body %v, want 200", first.Status, first.Body)
	}
	secret1, _ := workflowBody(t, first)["secret"].(string)
	if !strings.HasPrefix(secret1, "whsec_") || len(secret1) <= len("whsec_") {
		t.Fatalf("cipher secret: %q, want whsec_ prefixed", secret1)
	}
	second := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"`+id+`","nodeId":"w1"}`)
	if second.Status != 200 {
		t.Fatalf("second rotate: status %d body %v, want 200", second.Status, second.Body)
	}
	secret2, _ := workflowBody(t, second)["secret"].(string)
	if secret2 == secret1 {
		t.Fatalf("rotation did not mint a new secret: %q", secret1)
	}
}

func TestWorkflowsRunsUnannouncedWithoutSecretProducer(t *testing.T) {
	fake := newFakeWorkflowRunner()
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{Runner: fake})
	for _, name := range router.Capabilities() {
		if name == WorkflowsCapability {
			t.Fatalf("capabilities %v: workflows-v1 announced without a secret producer", router.Capabilities())
		}
	}
	id, _ := mustCreateWorkflow(t, router, `{"title":"webhook flow","graph":`+workflowRunsWebhookGraph+`}`)
	rotated := workflowRunDispatch(t, router, "/v1/workflows/rotate-webhook-secret",
		`{"workflowId":"`+id+`","nodeId":"w1"}`)
	if rotated.Status != 400 || errorCode(t, rotated) != "unsupported" {
		t.Fatalf("rotate without producer: status %d code %s, want 400 unsupported", rotated.Status, errorCode(t, rotated))
	}
}

func TestWorkflowsRunsNoRunnerFailsStepHonestly(t *testing.T) {
	router, _ := openWorkflowRunsRouter(t, WorkflowRunsDeps{})
	for _, name := range router.Capabilities() {
		if name == WorkflowsCapability {
			t.Fatalf("capabilities %v: workflows-v1 announced without a runner", router.Capabilities())
		}
	}
	id, _ := mustCreateWorkflow(t, router, `{"title":"no runner","graph":`+workflowRunsAgentGraph+`}`)
	runID, _ := startWorkflowRun(t, router, id, "req-norunner")
	detail := waitWorkflowRunStatus(t, router, runID, "failed")
	steps := workflowStepsByNode(detail)
	if got := steps["a1n"]["status"]; got != "failed" {
		t.Fatalf("agent step without runner: %v, want failed", steps["a1n"])
	}
	if errText, _ := steps["a1n"]["error"].(string); !strings.Contains(errText, "not available") {
		t.Fatalf("agent step error: %v, want honest not-available text", steps["a1n"]["error"])
	}
}
