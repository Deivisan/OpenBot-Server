package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// fakeRoutineExecutor records the runs RunNow executes and answers a
// fixed error (nil = success).
type fakeRoutineExecutor struct {
	calls []routines.RunContext
	err   error
}

func (f *fakeRoutineExecutor) Execute(ctx context.Context, run routines.RunContext) error {
	f.calls = append(f.calls, run)
	return f.err
}

func testRoutineRouter(t *testing.T, s *routines.Store, exec *fakeRoutineExecutor) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithRoutinesTest(routines.NewScheduler(s, exec))
	return router
}

func testRoutineRun(t *testing.T, result Result) routines.RoutineRun {
	t.Helper()
	run, ok := result.Body.(routines.RoutineRun)
	if !ok {
		t.Fatalf("body = %T, want routines.RoutineRun", result.Body)
	}
	return run
}

func testRoutineStrptr(s string) *string { return &s }

// TestRoutineTestRouteRecurring: a manual test of a recurring routine
// answers 201 with the finished run (kind manual, source test) and
// executes it exactly once, not quiet.
func TestRoutineTestRouteRecurring(t *testing.T) {
	ctx := context.Background()
	s := openOnceStore(t)
	created, err := s.SaveRoutine(ctx, "a1", "", routines.RoutineInput{
		Name:        testRoutineStrptr("Morning briefing"),
		Instruction: testRoutineStrptr("Summarise the news"),
		Timezone:    testRoutineStrptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	exec := &fakeRoutineExecutor{}
	router := testRoutineRouter(t, s, exec)

	res := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines/"+created.ID+"/test", nil)
	if res.Status != 201 {
		t.Fatalf("status = %d body %v, want 201", res.Status, res.Body)
	}
	run := testRoutineRun(t, res)
	if run.RoutineID == nil || *run.RoutineID != created.ID {
		t.Fatalf("run routineId = %v, want %s", run.RoutineID, created.ID)
	}
	if run.BotID == nil || *run.BotID != "a1" {
		t.Fatalf("run botId = %v, want a1", run.BotID)
	}
	if run.Kind == nil || *run.Kind != "manual" {
		t.Fatalf("run kind = %v, want manual", run.Kind)
	}
	if run.Source == nil || *run.Source != "test" {
		t.Fatalf("run source = %v, want test", run.Source)
	}
	if run.Status == nil || *run.Status != "succeeded" {
		t.Fatalf("run status = %v, want succeeded", run.Status)
	}
	if len(exec.calls) != 1 || exec.calls[0].Quiet {
		t.Fatalf("executor calls = %+v, want 1 non-quiet run", exec.calls)
	}
}

// TestRoutineTestRouteOnce: a manual test of a one-shot answers 201
// with the finished run and leaves the one-shot active — it still
// fires at its scheduled time.
func TestRoutineTestRouteOnce(t *testing.T) {
	ctx := context.Background()
	s := openOnceStore(t)
	created, err := s.CreateOnce(ctx, routines.Owner{Kind: "agent", ID: "a1"}, routines.OnceInput{
		Name:        testRoutineStrptr("Once"),
		Instruction: testRoutineStrptr("fire once"),
		Active:      func() *bool { b := true; return &b }(),
		Timezone:    testRoutineStrptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`),
	})
	if err != nil {
		t.Fatalf("CreateOnce: %v", err)
	}
	exec := &fakeRoutineExecutor{}
	router := testRoutineRouter(t, s, exec)

	res := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines/"+created.ID+"/test", nil)
	if res.Status != 201 {
		t.Fatalf("status = %d body %v, want 201", res.Status, res.Body)
	}
	run := testRoutineRun(t, res)
	if run.RoutineID == nil || *run.RoutineID != created.ID {
		t.Fatalf("run routineId = %v, want %s", run.RoutineID, created.ID)
	}
	if run.Status == nil || *run.Status != "succeeded" {
		t.Fatalf("run status = %v, want succeeded", run.Status)
	}
	loaded, err := s.LoadOnce(ctx, routines.Owner{Kind: "agent", ID: "a1"}, created.ID)
	if err != nil {
		t.Fatalf("LoadOnce: %v", err)
	}
	if !loaded.Active {
		t.Fatalf("one-shot must stay active after a manual test")
	}
}

// TestRoutineTestRouteNotFound: an unknown routine id (or agent) is
// 404 `not_found`, not the 500 the Bun dispatcher answers for the
// same input error.
func TestRoutineTestRouteNotFound(t *testing.T) {
	ctx := context.Background()
	s := openOnceStore(t)
	router := testRoutineRouter(t, s, &fakeRoutineExecutor{})

	res := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines/nope/test", nil)
	if res.Status != 404 || errorCode(t, res) != "not_found" {
		t.Fatalf("status = %d body %v, want 404 not_found", res.Status, res.Body)
	}
	res = router.Dispatch(ctx, "POST", "/v1/agents/a2/routines/nope/test", nil)
	if res.Status != 404 || errorCode(t, res) != "not_found" {
		t.Fatalf("unknown agent: status = %d body %v, want 404 not_found", res.Status, res.Body)
	}
}

// TestRoutineTestRouteExecutorError: when the turn fails (a busy agent
// included — RunOnce surfaces turn_busy as an execute error), the
// route still answers 201 with the failed run; there is no 409.
func TestRoutineTestRouteExecutorError(t *testing.T) {
	ctx := context.Background()
	s := openOnceStore(t)
	created, err := s.SaveRoutine(ctx, "a1", "", routines.RoutineInput{
		Name:        testRoutineStrptr("Morning briefing"),
		Instruction: testRoutineStrptr("Summarise the news"),
		Timezone:    testRoutineStrptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	exec := &fakeRoutineExecutor{err: errors.New("turns: turn busy")}
	router := testRoutineRouter(t, s, exec)

	res := router.Dispatch(ctx, "POST", "/v1/agents/a1/routines/"+created.ID+"/test", nil)
	if res.Status != 201 {
		t.Fatalf("status = %d body %v, want 201 with the failed run", res.Status, res.Body)
	}
	run := testRoutineRun(t, res)
	if run.Status == nil || *run.Status != "failed" {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	if run.Error == nil || *run.Error == "" {
		t.Fatalf("run error = %v, want the turn failure text", run.Error)
	}
}
