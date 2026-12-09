package teamapi

import (
	"context"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// RoutinesTestRunner is the scheduler surface the routine test route
// calls: RunNow inserts a manual run with source "test", executes it
// (not quiet) and returns the finished run. It is the *routines.
// Scheduler itself; the interface keeps the attach point honest about
// what the route needs.
type RoutinesTestRunner interface {
	RunNow(ctx context.Context, agentID, routineID string) (routines.RoutineRun, error)
}

// WithRoutinesTest attaches the routines scheduler to the
// POST /v1/agents/{id}/routines/{routine_id}/test route. Call it once
// at startup, after NewRouter, with the live scheduler. Until it is
// called the route answers an honest 400. The route follows the pinned
// contract (`route-agent-routines.ts`): no body is read, the answer is
// 201 with the run, and there is no capability to announce — the
// recurring routines routes are baseline routes, like GET /v1/agents.
func (r *Router) WithRoutinesTest(runner RoutinesTestRunner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		if r.routes[i].Pattern == "/v1/agents/{id}/routines/{routine_id}/test" {
			r.routes[i].Handler = testRoutine(runner)
		}
	}
}

// testRoutine serves POST /v1/agents/{id}/routines/{routine_id}/test
// -> 201 with the finished run. The body is ignored: the Bun route
// never reads it, the test takes only the two path ids. An unknown
// routine (or agent) is 404 `not_found` through routineError; a failed
// turn is not an error here — RunNow returns the failed run, so the
// route answers 201 with it, and a busy agent never produces a 409.
func testRoutine(runner RoutinesTestRunner) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if !validIdentifier(agentID) {
			return Result{}, errInvalid("invalid agentId")
		}
		routineID := req.Params["routine_id"]
		if !validIdentifier(routineID) {
			return Result{}, errInvalid("invalid routineId")
		}
		run, err := runner.RunNow(ctx, agentID, routineID)
		if err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusCreated, Body: run}, nil
	}
}
