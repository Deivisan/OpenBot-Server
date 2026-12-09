package teamapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// wfAnswersOpenStore builds a WorkflowStore over a real temp
// SQLite database (hermetic, like the runs tests).
func wfAnswersOpenStore(t *testing.T) *WorkflowStore {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewWorkflowStore(db)
}

func wfAnswersNode(id, kind string, fields map[string]any) WorkflowNode {
	if fields == nil {
		fields = map[string]any{}
	}
	return WorkflowNode{ID: id, Kind: kind, Fields: fields}
}

func wfAnswersEdge(id, from, to, port string, branch *string) WorkflowEdge {
	return WorkflowEdge{ID: id, From: from, To: to, Type: port, Branch: branch}
}

func wfAnswersGraph(nodes []WorkflowNode, edges []WorkflowEdge) WorkflowGraph {
	return WorkflowGraph{Nodes: nodes, Edges: edges, Strokes: []WorkflowStroke{}}
}

// wfAnswersSeedRun creates one workflow and starts one run over
// the graph, returning the workflow id and the stored run.
func wfAnswersSeedRun(t *testing.T, s *WorkflowStore, graph WorkflowGraph) (string, StoredWorkflowRun) {
	t.Helper()
	ctx := context.Background()
	detail, err := s.Create(ctx, "answers-test", &graph, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	run, created, err := s.StartRun(ctx, NewWorkflowRun{
		WorkflowID: detail.Summary.ID, Source: "manual",
		IdempotencyKey: "manual:wf-answers-seed", Revision: detail.Revision, Graph: &graph,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !created {
		t.Fatal("StartRun: created = false, want a fresh run")
	}
	return detail.Summary.ID, run
}

func wfAnswersAddStep(t *testing.T, s *WorkflowStore, workflowID string, runID *string, nodeID, kind, status string, output *string) StoredWorkflowStep {
	t.Helper()
	step, err := s.AddStep(context.Background(), NewWorkflowStep{
		WorkflowID: workflowID, RunID: runID, NodeID: nodeID, Kind: kind,
		RequestID: newUUID(), Status: status, Input: "", Output: output,
	})
	if err != nil {
		t.Fatalf("AddStep(%s): %v", nodeID, err)
	}
	return step
}

func wfAnswersRunRequest(workflowID string, run StoredWorkflowRun, step StoredWorkflowStep, node WorkflowNode, input string) WorkflowTurnRequest {
	return WorkflowTurnRequest{
		WorkflowID: workflowID, RunID: &run.ID, StepID: step.ID,
		NodeID: node.ID, Kind: node.Kind, Input: input, Node: node,
		Timeout: time.Second,
	}
}

func wfAnswersRequireEmpty(t *testing.T, got map[string]any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("WorkflowAnswers: %v", err)
	}
	if got == nil {
		t.Fatal("answers = nil, want an honest empty non-nil record")
	}
	if len(got) != 0 {
		t.Fatalf("answers = %v, want empty", got)
	}
}

// Spec-filtered derivation through a condition pass-through: only
// spec-coerced fields survive (choice canonicalized, integer from
// a string, blank optional dropped, unknown keys ignored).
func TestWorkflowStoreAnswersSpecFiltered(t *testing.T) {
	s := wfAnswersOpenStore(t)
	conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "priority = high"})
	graph := wfAnswersGraph([]WorkflowNode{
		wfAnswersNode("t1", "trigger", map[string]any{"trigger": "manual"}),
		wfAnswersNode("a1", "agent", map[string]any{
			"agentId": "agent-1",
			"answer":  "priority: choice high|normal|low\ncount?: integer\nnote?: text",
		}),
		wfAnswersNode("mid", "condition", map[string]any{}),
		conditionNode,
	}, []WorkflowEdge{
		wfAnswersEdge("e1", "t1", "a1", "text", nil),
		wfAnswersEdge("e2", "a1", "mid", "text", nil),
		wfAnswersEdge("e3", "mid", "c1", "text", workflowStrPtr("yes")),
	})
	workflowID, run := wfAnswersSeedRun(t, s, graph)
	wfAnswersAddStep(t, s, workflowID, &run.ID, "a1", "agent", "done",
		workflowStrPtr(`{"priority":"HIGH","count":"3","note":"  ","extra":"drop"}`))
	condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

	source := NewWorkflowStoreAnswerSource(s)
	got, err := source.WorkflowAnswers(context.Background(), wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
	if err != nil {
		t.Fatalf("WorkflowAnswers: %v", err)
	}
	if len(got) != 2 || got["priority"] != "high" || got["count"] != float64(3) {
		t.Fatalf("answers = %v, want exactly {priority: high, count: 3}", got)
	}
	// The StepAnswer convenience agrees.
	again, err := source.StepAnswer(context.Background(), condition.ID)
	if err != nil || len(again) != 2 || again["priority"] != "high" {
		t.Fatalf("StepAnswer = %v, err = %v, want the same record", again, err)
	}
}

// Gaps stay honest: a failed source step, a non-JSON output and
// values that do not fit the spec all contribute nothing (no
// zero-valued placeholders).
func TestWorkflowStoreAnswersGapsHonest(t *testing.T) {
	cases := []struct {
		name   string
		status string
		output string
	}{
		{"source failed", "failed", `{"priority":"high"}`},
		{"source stopped", "stopped", `{"priority":"high"}`},
		{"source empty output", "done", ``},
		{"source non-json output", "done", `just text`},
		{"source values off-spec", "done", `{"priority":"banana","count":"abc"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := wfAnswersOpenStore(t)
			conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "priority = high"})
			graph := wfAnswersGraph([]WorkflowNode{
				wfAnswersNode("a1", "agent", map[string]any{
					"agentId": "agent-1",
					"answer":  "priority: choice high|normal|low\ncount?: integer",
				}),
				conditionNode,
			}, []WorkflowEdge{
				wfAnswersEdge("e1", "a1", "c1", "text", nil),
			})
			workflowID, run := wfAnswersSeedRun(t, s, graph)
			wfAnswersAddStep(t, s, workflowID, &run.ID, "a1", "agent", tc.status, workflowStrPtr(tc.output))
			condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

			got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
				wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
			wfAnswersRequireEmpty(t, got, err)
		})
	}
}

// Two spec sources merge in step-sequence order: the later-done
// source's field wins the shared name.
func TestWorkflowStoreAnswersLaterSourceWins(t *testing.T) {
	s := wfAnswersOpenStore(t)
	conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "name = second"})
	graph := wfAnswersGraph([]WorkflowNode{
		wfAnswersNode("a1", "agent", map[string]any{"agentId": "agent-1", "answer": "name: text"}),
		wfAnswersNode("mid", "condition", map[string]any{}),
		wfAnswersNode("a2", "agent", map[string]any{"agentId": "agent-2", "answer": "name: text\nother?: text"}),
		conditionNode,
	}, []WorkflowEdge{
		wfAnswersEdge("e1", "a1", "mid", "text", nil),
		wfAnswersEdge("e2", "mid", "c1", "text", workflowStrPtr("yes")),
		wfAnswersEdge("e3", "a2", "c1", "text", nil),
	})
	workflowID, run := wfAnswersSeedRun(t, s, graph)
	wfAnswersAddStep(t, s, workflowID, &run.ID, "a1", "agent", "done", workflowStrPtr(`{"name":"first"}`))
	wfAnswersAddStep(t, s, workflowID, &run.ID, "a2", "agent", "done", workflowStrPtr(`{"name":"second","other":"x"}`))
	condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

	got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
		wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
	if err != nil {
		t.Fatalf("WorkflowAnswers: %v", err)
	}
	if got["name"] != "second" || got["other"] != "x" || len(got) != 2 {
		t.Fatalf("answers = %v, want {name: second, other: x}", got)
	}
}

// A webhook trigger source unwraps its {"data": ...} envelope
// before the spec read (givenAnswer).
func TestWorkflowStoreAnswersWebhookDataUnwrap(t *testing.T) {
	s := wfAnswersOpenStore(t)
	conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "token = abc"})
	graph := wfAnswersGraph([]WorkflowNode{
		wfAnswersNode("w1", "trigger", map[string]any{"trigger": "webhook", "answer": "token: text"}),
		conditionNode,
	}, []WorkflowEdge{
		wfAnswersEdge("e1", "w1", "c1", "text", nil),
	})
	workflowID, run := wfAnswersSeedRun(t, s, graph)
	wfAnswersAddStep(t, s, workflowID, &run.ID, "w1", "trigger", "done",
		workflowStrPtr(`{"data":{"token":"abc","junk":1}}`))
	condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

	got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
		wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
	if err != nil {
		t.Fatalf("WorkflowAnswers: %v", err)
	}
	if got["token"] != "abc" || len(got) != 1 {
		t.Fatalf("answers = %v, want exactly {token: abc}", got)
	}
}

// Built-in trigger sources: schedule lines and the github event
// record project through their field paths.
func TestWorkflowStoreAnswersBuiltinTriggers(t *testing.T) {
	t.Run("schedule with local line", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		conditionNode := wfAnswersNode("c1", "condition", map[string]any{})
		graph := wfAnswersGraph([]WorkflowNode{
			wfAnswersNode("s1", "trigger", map[string]any{"trigger": "schedule"}),
			conditionNode,
		}, []WorkflowEdge{wfAnswersEdge("e1", "s1", "c1", "text", nil)})
		workflowID, run := wfAnswersSeedRun(t, s, graph)
		wfAnswersAddStep(t, s, workflowID, &run.ID, "s1", "trigger", "done", workflowStrPtr(
			"Run time: 2026-12-09T08:00:00.000Z\nLocal time of this run: Wednesday, 2026-12-09 08:00 in America/Sao_Paulo"))
		condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

		got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
			wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
		if err != nil {
			t.Fatalf("WorkflowAnswers: %v", err)
		}
		want := map[string]any{
			"run_time":   "2026-12-09T08:00:00.000Z",
			"local_date": "2026-12-09",
			"local_time": "08:00",
			"weekday":    "Wednesday",
		}
		if len(got) != len(want) {
			t.Fatalf("answers = %v, want %v", got, want)
		}
		for name, value := range want {
			if got[name] != value {
				t.Fatalf("answers[%q] = %v, want %v (all: %v)", name, got[name], value, got)
			}
		}
	})

	t.Run("github event record", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		conditionNode := wfAnswersNode("c1", "condition", map[string]any{})
		graph := wfAnswersGraph([]WorkflowNode{
			wfAnswersNode("g1", "trigger", map[string]any{"trigger": "github"}),
			conditionNode,
		}, []WorkflowEdge{wfAnswersEdge("e1", "g1", "c1", "text", nil)})
		workflowID, run := wfAnswersSeedRun(t, s, graph)
		wfAnswersAddStep(t, s, workflowID, &run.ID, "g1", "trigger", "done", workflowStrPtr(
			`{"data":{"repository":"o/r","actor":"bob","number":7,"pullRequest":true,"labels":["bug","ui"]}}`))
		condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

		got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
			wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
		if err != nil {
			t.Fatalf("WorkflowAnswers: %v", err)
		}
		if got["repository"] != "o/r" || got["actor"] != "bob" ||
			got["number"] != float64(7) || got["pull_request"] != true {
			t.Fatalf("answers = %v, want repository/actor/number/pull_request read", got)
		}
		labels, ok := got["labels"].([]string)
		if !ok || len(labels) != 2 || labels[0] != "bug" || labels[1] != "ui" {
			t.Fatalf("answers[labels] = %v (%T), want [bug ui]", got["labels"], got["labels"])
		}
		if _, present := got["title"]; present {
			t.Fatalf("answers = %v, want optional title absent", got)
		}
	})
}

// Unknown steps, missing stores and zero values answer an honest
// empty record — never an error, never a fabricated answer.
func TestWorkflowStoreAnswersUnknownStepHonestEmpty(t *testing.T) {
	s := wfAnswersOpenStore(t)
	source := NewWorkflowStoreAnswerSource(s)
	got, err := source.WorkflowAnswers(context.Background(), WorkflowTurnRequest{StepID: "no-such-step"})
	wfAnswersRequireEmpty(t, got, err)

	got, err = source.StepAnswer(context.Background(), "no-such-step")
	wfAnswersRequireEmpty(t, got, err)

	got, err = NewWorkflowStoreAnswerSource(nil).WorkflowAnswers(context.Background(), WorkflowTurnRequest{StepID: "x"})
	wfAnswersRequireEmpty(t, got, err)

	var zero *WorkflowStoreAnswerSource
	got, err = zero.WorkflowAnswers(context.Background(), WorkflowTurnRequest{StepID: "x"})
	wfAnswersRequireEmpty(t, got, err)
}

// Run scope is exact: a solo done source never leaks into a run,
// and a solo condition reads the workflow's latest done steps.
func TestWorkflowStoreAnswersRunScopeAndSolo(t *testing.T) {
	seedGraph := func() (WorkflowGraph, WorkflowNode) {
		conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "priority = high"})
		graph := wfAnswersGraph([]WorkflowNode{
			wfAnswersNode("a1", "agent", map[string]any{
				"agentId": "agent-1", "answer": "priority: choice high|normal|low",
			}),
			conditionNode,
		}, []WorkflowEdge{wfAnswersEdge("e1", "a1", "c1", "text", nil)})
		return graph, conditionNode
	}

	t.Run("solo source does not leak into a run", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		graph, conditionNode := seedGraph()
		workflowID, run := wfAnswersSeedRun(t, s, graph)
		wfAnswersAddStep(t, s, workflowID, nil, "a1", "agent", "done", workflowStrPtr(`{"priority":"high"}`))
		condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)

		got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(),
			wfAnswersRunRequest(workflowID, run, condition, conditionNode, ""))
		wfAnswersRequireEmpty(t, got, err)
	})

	t.Run("solo condition reads latest done", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		graph, conditionNode := seedGraph()
		workflowID, _ := wfAnswersSeedRun(t, s, graph)
		wfAnswersAddStep(t, s, workflowID, nil, "a1", "agent", "done", workflowStrPtr(`{"priority":"high"}`))
		condition := wfAnswersAddStep(t, s, workflowID, nil, "c1", "condition", "running", nil)

		req := WorkflowTurnRequest{
			WorkflowID: workflowID, StepID: condition.ID,
			NodeID: conditionNode.ID, Kind: "condition", Node: conditionNode,
		}
		got, err := NewWorkflowStoreAnswerSource(s).WorkflowAnswers(context.Background(), req)
		if err != nil {
			t.Fatalf("WorkflowAnswers: %v", err)
		}
		if got["priority"] != "high" || len(got) != 1 {
			t.Fatalf("answers = %v, want exactly {priority: high}", got)
		}
	})
}

// Integration through the satellite runner: with the store
// source wired, the check evaluates the stored spec-filtered
// answer (branch no); unwired, the runner's documented fallback
// reads the input's last JSON object (branch yes). The contrast
// is the fidelity gap this satellite closes.
func TestWorkflowStoreAnswersRunnerIntegration(t *testing.T) {
	s := wfAnswersOpenStore(t)
	conditionNode := wfAnswersNode("c1", "condition", map[string]any{"check": "priority = high"})
	graph := wfAnswersGraph([]WorkflowNode{
		wfAnswersNode("a1", "agent", map[string]any{
			"agentId": "agent-1", "answer": "priority: choice high|normal|low",
		}),
		conditionNode,
	}, []WorkflowEdge{wfAnswersEdge("e1", "a1", "c1", "text", nil)})
	workflowID, run := wfAnswersSeedRun(t, s, graph)
	wfAnswersAddStep(t, s, workflowID, &run.ID, "a1", "agent", "done", workflowStrPtr(`{"priority":"low"}`))
	condition := wfAnswersAddStep(t, s, workflowID, &run.ID, "c1", "condition", "running", nil)
	req := wfAnswersRunRequest(workflowID, run, condition, conditionNode, `{"priority":"high"}`)

	wired := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{Answers: NewWorkflowStoreAnswerSource(s)})
	result, err := wired.RunStep(context.Background(), req)
	if err != nil {
		t.Fatalf("wired RunStep: %v", err)
	}
	if result.Status != workflowTurnCompleted || result.Branch == nil || *result.Branch != "no" {
		t.Fatalf("wired result = %+v, want completed branch no from the stored answer", result)
	}

	bare := NewWorkflowSatelliteRunner(WorkflowSatelliteDeps{})
	result, err = bare.RunStep(context.Background(), req)
	if err != nil {
		t.Fatalf("bare RunStep: %v", err)
	}
	if result.Status != workflowTurnCompleted || result.Branch == nil || *result.Branch != "yes" {
		t.Fatalf("bare result = %+v, want completed branch yes from the input fallback", result)
	}
}

// --- outputs ledger --------------------------------------------------------

// wfAnswersFakePoster is a counting inner poster for the ledger
// wrapper tests.
type wfAnswersFakePoster struct {
	outcome string
	err     error
	calls   int
	last    WorkflowOutputRequest
}

func (f *wfAnswersFakePoster) PostWorkflowOutput(_ context.Context, req WorkflowOutputRequest) (WorkflowOutputResult, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return WorkflowOutputResult{}, f.err
	}
	return WorkflowOutputResult{Outcome: f.outcome}, nil
}

// wfAnswersSeedOutputStep seeds one run whose output step o1 is
// done, returning the workflow id, the run and the step row.
func wfAnswersSeedOutputStep(t *testing.T, s *WorkflowStore) (string, StoredWorkflowRun, StoredWorkflowStep) {
	t.Helper()
	graph := wfAnswersGraph([]WorkflowNode{
		wfAnswersNode("t1", "trigger", map[string]any{"trigger": "manual"}),
		wfAnswersNode("o1", "output", map[string]any{}),
	}, []WorkflowEdge{
		wfAnswersEdge("e1", "t1", "o1", "text", nil),
	})
	workflowID, run := wfAnswersSeedRun(t, s, graph)
	step := wfAnswersAddStep(t, s, workflowID, &run.ID, "o1", "output", "done", workflowStrPtr("body"))
	return workflowID, run, step
}

func wfAnswersOutputRequest(workflowID string, run StoredWorkflowRun, step StoredWorkflowStep, target string) WorkflowOutputRequest {
	return WorkflowOutputRequest{
		Target: target, WorkflowID: workflowID, RunID: &run.ID,
		StepID: step.ID, NodeID: "o1",
		ConnectionID: "conn-1", PlaceID: "place-1", Text: "body",
	}
}

func wfAnswersRequireDelivery(t *testing.T, s *WorkflowStore, stepID string) WorkflowOutputDelivery {
	t.Helper()
	delivery, found, err := s.WorkflowOutputByStep(context.Background(), stepID)
	if err != nil {
		t.Fatalf("WorkflowOutputByStep: %v", err)
	}
	if !found || delivery == nil {
		t.Fatalf("WorkflowOutputByStep(%s): not found, want a ledger row", stepID)
	}
	return *delivery
}

// Ledger write/read round-trip: add derives workflow/run from the
// step row, the first insert wins, claim is single-winner, end
// settles sent with sent_at (and refuses non-ledger statuses and
// re-ends), and reads answer honestly for unknown steps/workflows.
func TestWorkflowStoreOutputsLedgerRoundTrip(t *testing.T) {
	s := wfAnswersOpenStore(t)
	ctx := context.Background()
	workflowID, run, step := wfAnswersSeedOutputStep(t, s)

	delivery, err := s.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{
		StepID: step.ID, Target: "channel",
		ConnectionID: "conn-1", PlaceID: "place-1", Text: "body",
	})
	if err != nil {
		t.Fatalf("AddWorkflowOutput: %v", err)
	}
	if delivery.StepID != step.ID || delivery.WorkflowID != workflowID ||
		delivery.RunID == nil || *delivery.RunID != run.ID ||
		delivery.Target != "channel" || delivery.ConnectionID != "conn-1" ||
		delivery.PlaceID != "place-1" || delivery.Text != "body" ||
		delivery.Status != WorkflowOutputDeliveryPending || delivery.Attempts != 0 ||
		delivery.Reason != nil || delivery.SentAt != nil ||
		delivery.CreatedAt == "" || delivery.UpdatedAt == "" {
		t.Fatalf("delivery = %+v, want pending channel row derived from the step", delivery)
	}

	// INSERT OR IGNORE: a second add for the same step answers the
	// stored row unchanged (Bun addOutput first-wins).
	again, err := s.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{
		StepID: step.ID, Target: "discord",
		ConnectionID: "conn-2", PlaceID: "place-2", Text: "other",
	})
	if err != nil {
		t.Fatalf("AddWorkflowOutput(second): %v", err)
	}
	if again.Text != "body" || again.Target != "channel" || again.ConnectionID != "conn-1" {
		t.Fatalf("second delivery = %+v, want the first row unchanged", again)
	}

	// Unknown step: the write refuses with the step-not-found error;
	// the read answers (nil, false, nil).
	if _, err := s.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{
		StepID: "no-such-step", ConnectionID: "c", PlaceID: "p", Text: "x",
	}); !errors.Is(err, ErrWorkflowStepNotFound) {
		t.Fatalf("AddWorkflowOutput(unknown step) err = %v, want ErrWorkflowStepNotFound", err)
	}
	if _, err := s.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{}); err == nil {
		t.Fatal("AddWorkflowOutput(empty stepId) err = nil, want a validation error")
	}
	if got, found, err := s.WorkflowOutputByStep(ctx, "no-such-step"); err != nil || found || got != nil {
		t.Fatalf("WorkflowOutputByStep(unknown) = %v, %v, %v, want nil, false, nil", got, found, err)
	}

	// Claim: exactly one winner, attempts bumped once.
	claimed, err := s.ClaimWorkflowOutput(ctx, step.ID)
	if err != nil || !claimed {
		t.Fatalf("ClaimWorkflowOutput = %v, %v, want true, nil", claimed, err)
	}
	if claimed, err := s.ClaimWorkflowOutput(ctx, step.ID); err != nil || claimed {
		t.Fatalf("ClaimWorkflowOutput(second) = %v, %v, want false, nil", claimed, err)
	}
	current := wfAnswersRequireDelivery(t, s, step.ID)
	if current.Status != WorkflowOutputDeliverySending || current.Attempts != 1 {
		t.Fatalf("delivery after claim = %+v, want sending with 1 attempt", current)
	}

	// End refuses poster outcomes ("posted" is not a ledger status)
	// and settles exactly once.
	if _, err := s.EndWorkflowOutput(ctx, step.ID, WorkflowOutputPosted, nil); err == nil {
		t.Fatal("EndWorkflowOutput(posted) err = nil, want a validation error")
	}
	ended, err := s.EndWorkflowOutput(ctx, step.ID, WorkflowOutputDeliverySent, nil)
	if err != nil || !ended {
		t.Fatalf("EndWorkflowOutput(sent) = %v, %v, want true, nil", ended, err)
	}
	current = wfAnswersRequireDelivery(t, s, step.ID)
	if current.Status != WorkflowOutputDeliverySent || current.SentAt == nil || current.Reason != nil {
		t.Fatalf("delivery after end = %+v, want sent with sent_at and no reason", current)
	}
	if ended, err := s.EndWorkflowOutput(ctx, step.ID, WorkflowOutputDeliveryFailed, workflowStrPtr("late")); err != nil || ended {
		t.Fatalf("EndWorkflowOutput(re-end) = %v, %v, want false, nil", ended, err)
	}

	// List: the workflow's row newest-first; unknown workflow is an
	// honest empty (non-nil) list.
	list, err := s.ListWorkflowOutputs(ctx, workflowID, 0)
	if err != nil || len(list) != 1 || list[0].StepID != step.ID || list[0].Status != WorkflowOutputDeliverySent {
		t.Fatalf("ListWorkflowOutputs = %v, %v, want the one sent row", list, err)
	}
	list, err = s.ListWorkflowOutputs(ctx, "no-such-workflow", 0)
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("ListWorkflowOutputs(unknown) = %v, %v, want an empty non-nil list", list, err)
	}
}

// Poster wrapper: a posted channel delivery is ledgered
// pending -> sending -> sent around exactly one inner post, and a
// repeat attempt resumes the sent row without posting again.
func TestWorkflowStoreOutputsPosterPostedAndResume(t *testing.T) {
	s := wfAnswersOpenStore(t)
	workflowID, run, step := wfAnswersSeedOutputStep(t, s)
	fake := &wfAnswersFakePoster{outcome: WorkflowOutputPosted}
	poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
	req := wfAnswersOutputRequest(workflowID, run, step, "channel")

	result, err := poster.PostWorkflowOutput(context.Background(), req)
	if err != nil || result.Outcome != WorkflowOutputPosted || fake.calls != 1 {
		t.Fatalf("PostWorkflowOutput = %+v, %v (calls %d), want posted with one inner call", result, err, fake.calls)
	}
	if fake.last.Target != "channel" || fake.last.Text != "body" {
		t.Fatalf("inner poster saw %+v, want the request verbatim", fake.last)
	}
	delivery := wfAnswersRequireDelivery(t, s, step.ID)
	if delivery.Status != WorkflowOutputDeliverySent || delivery.Attempts != 1 ||
		delivery.SentAt == nil || delivery.Target != "channel" ||
		delivery.WorkflowID != workflowID || delivery.RunID == nil || *delivery.RunID != run.ID {
		t.Fatalf("delivery = %+v, want sent channel row with one attempt", delivery)
	}

	result, err = poster.PostWorkflowOutput(context.Background(), req)
	if err != nil || result.Outcome != WorkflowOutputPosted || fake.calls != 1 {
		t.Fatalf("resume PostWorkflowOutput = %+v, %v (calls %d), want posted resume with no new inner call", result, err, fake.calls)
	}
}

// Poster wrapper failure mapping: gone settles failed with the
// outcome as reason (and resumes as gone), uncertain settles
// uncertain, and an inner error ends the claim uncertain/
// "interrupted" while propagating the error.
func TestWorkflowStoreOutputsPosterFailureOutcomes(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		workflowID, run, step := wfAnswersSeedOutputStep(t, s)
		fake := &wfAnswersFakePoster{outcome: WorkflowOutputGone}
		poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
		req := wfAnswersOutputRequest(workflowID, run, step, "channel")

		result, err := poster.PostWorkflowOutput(context.Background(), req)
		if err != nil || result.Outcome != WorkflowOutputGone {
			t.Fatalf("PostWorkflowOutput = %+v, %v, want gone", result, err)
		}
		delivery := wfAnswersRequireDelivery(t, s, step.ID)
		if delivery.Status != WorkflowOutputDeliveryFailed || delivery.Reason == nil || *delivery.Reason != WorkflowOutputGone {
			t.Fatalf("delivery = %+v, want failed with reason gone", delivery)
		}
		result, err = poster.PostWorkflowOutput(context.Background(), req)
		if err != nil || result.Outcome != WorkflowOutputGone || fake.calls != 1 {
			t.Fatalf("resume = %+v, %v (calls %d), want gone resume with no new inner call", result, err, fake.calls)
		}
	})

	t.Run("uncertain", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		workflowID, run, step := wfAnswersSeedOutputStep(t, s)
		fake := &wfAnswersFakePoster{outcome: WorkflowOutputUncertain}
		poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
		req := wfAnswersOutputRequest(workflowID, run, step, "discord")

		result, err := poster.PostWorkflowOutput(context.Background(), req)
		if err != nil || result.Outcome != WorkflowOutputUncertain {
			t.Fatalf("PostWorkflowOutput = %+v, %v, want uncertain", result, err)
		}
		delivery := wfAnswersRequireDelivery(t, s, step.ID)
		if delivery.Status != WorkflowOutputDeliveryUncertain || delivery.SentAt != nil {
			t.Fatalf("delivery = %+v, want uncertain without sent_at", delivery)
		}
	})

	t.Run("inner error", func(t *testing.T) {
		s := wfAnswersOpenStore(t)
		workflowID, run, step := wfAnswersSeedOutputStep(t, s)
		boom := errors.New("boom")
		fake := &wfAnswersFakePoster{err: boom}
		poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
		req := wfAnswersOutputRequest(workflowID, run, step, "channel")

		_, err := poster.PostWorkflowOutput(context.Background(), req)
		if !errors.Is(err, boom) {
			t.Fatalf("PostWorkflowOutput err = %v, want the inner error propagated", err)
		}
		delivery := wfAnswersRequireDelivery(t, s, step.ID)
		if delivery.Status != WorkflowOutputDeliveryUncertain || delivery.Reason == nil || *delivery.Reason != "interrupted" {
			t.Fatalf("delivery = %+v, want uncertain/interrupted after an inner error", delivery)
		}
	})
}

// A leftover sending row (a claim from before a restart) is ended
// uncertain/"restart" by the first post that touches it again and
// never reaches the inner poster (Bun resumeOutput).
func TestWorkflowStoreOutputsPosterRestartSending(t *testing.T) {
	s := wfAnswersOpenStore(t)
	ctx := context.Background()
	workflowID, run, step := wfAnswersSeedOutputStep(t, s)
	if _, err := s.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{
		StepID: step.ID, Target: "channel",
		ConnectionID: "conn-1", PlaceID: "place-1", Text: "body",
	}); err != nil {
		t.Fatalf("AddWorkflowOutput: %v", err)
	}
	if claimed, err := s.ClaimWorkflowOutput(ctx, step.ID); err != nil || !claimed {
		t.Fatalf("ClaimWorkflowOutput = %v, %v, want true, nil", claimed, err)
	}

	fake := &wfAnswersFakePoster{outcome: WorkflowOutputPosted}
	poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
	result, err := poster.PostWorkflowOutput(ctx, wfAnswersOutputRequest(workflowID, run, step, "channel"))
	if err != nil || result.Outcome != WorkflowOutputUncertain || fake.calls != 0 {
		t.Fatalf("PostWorkflowOutput = %+v, %v (calls %d), want uncertain with no inner call", result, err, fake.calls)
	}
	delivery := wfAnswersRequireDelivery(t, s, step.ID)
	if delivery.Status != WorkflowOutputDeliveryUncertain || delivery.Reason == nil || *delivery.Reason != "restart" {
		t.Fatalf("delivery = %+v, want uncertain/restart", delivery)
	}
}

// A react ledger row records the emoji as its text (Bun sendChat),
// while the inner poster still receives the request verbatim.
func TestWorkflowStoreOutputsPosterReactText(t *testing.T) {
	s := wfAnswersOpenStore(t)
	workflowID, run, step := wfAnswersSeedOutputStep(t, s)
	fake := &wfAnswersFakePoster{outcome: WorkflowOutputPosted}
	poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})
	req := wfAnswersOutputRequest(workflowID, run, step, "discord")
	req.Action = "react"
	req.Emoji = "🔥"

	result, err := poster.PostWorkflowOutput(context.Background(), req)
	if err != nil || result.Outcome != WorkflowOutputPosted {
		t.Fatalf("PostWorkflowOutput = %+v, %v, want posted", result, err)
	}
	delivery := wfAnswersRequireDelivery(t, s, step.ID)
	if delivery.Text != "🔥" || delivery.Target != "discord" || delivery.Status != WorkflowOutputDeliverySent {
		t.Fatalf("delivery = %+v, want the emoji ledger text on a sent discord row", delivery)
	}
	if fake.last.Text != "body" || fake.last.Emoji != "🔥" {
		t.Fatalf("inner poster saw %+v, want the request verbatim", fake.last)
	}
}

// Non-ledgered targets (chat-channel, github) delegate untouched
// and record nothing; a ledgered target with no inner poster
// keeps the runner's honest missing-producer outcomes and also
// records nothing.
func TestWorkflowStoreOutputsPosterNonLedgeredAndNoNext(t *testing.T) {
	for _, target := range []string{"chat-channel", "github"} {
		t.Run(target+" delegates untouched", func(t *testing.T) {
			s := wfAnswersOpenStore(t)
			workflowID, run, step := wfAnswersSeedOutputStep(t, s)
			fake := &wfAnswersFakePoster{outcome: WorkflowOutputPosted}
			poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s, Next: fake})

			result, err := poster.PostWorkflowOutput(context.Background(), wfAnswersOutputRequest(workflowID, run, step, target))
			if err != nil || result.Outcome != WorkflowOutputPosted || fake.calls != 1 {
				t.Fatalf("PostWorkflowOutput = %+v, %v (calls %d), want delegated posted", result, err, fake.calls)
			}
			if _, found, err := s.WorkflowOutputByStep(context.Background(), step.ID); err != nil || found {
				t.Fatalf("WorkflowOutputByStep = found %v, err %v, want no ledger row", found, err)
			}
		})
	}

	for _, tc := range []struct{ target, want string }{
		{"channel", WorkflowOutputGone},
		{"discord", WorkflowOutputNotRunning},
		{"telegram", WorkflowOutputNotRunning},
		{"slack", WorkflowOutputNotRunning},
	} {
		t.Run(tc.target+" without inner poster", func(t *testing.T) {
			s := wfAnswersOpenStore(t)
			workflowID, run, step := wfAnswersSeedOutputStep(t, s)
			poster := NewWorkflowStoreOutputPoster(WorkflowStoreOutputPosterDeps{Store: s})

			result, err := poster.PostWorkflowOutput(context.Background(), wfAnswersOutputRequest(workflowID, run, step, tc.target))
			if err != nil || result.Outcome != tc.want {
				t.Fatalf("PostWorkflowOutput = %+v, %v, want outcome %q", result, err, tc.want)
			}
			if _, found, err := s.WorkflowOutputByStep(context.Background(), step.ID); err != nil || found {
				t.Fatalf("WorkflowOutputByStep = found %v, err %v, want no ledger row", found, err)
			}
		})
	}
}
