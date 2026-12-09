package teamapi

import (
	"context"
	"net/http"
)

// ErrThreadStillRunning marks a task close refused because the task's
// turn is still running after the stop wait (Bun `threadStillRunning`,
// agent-service.ts closeTask: "This thread still runs. Stop it, then
// try again."). Handlers answer 409: the close is a conflict with the
// live turn, retryable once the turn ends.
var ErrThreadStillRunning = &Error{Code: "thread_still_running", Message: "This thread still runs. Stop it, then try again.", Status: http.StatusConflict}

// closeTaskDriver serves POST /v1/agent-tasks/close `{agentId, taskId}`
// -> `{}` when a turn driver is attached: the driver stops the task's
// running turn and queued messages first (Bun closeTask #stopTask
// parity), waits for the turn to unwind, and only then archives the
// task; a turn that outlives the wait answers ErrThreadStillRunning
// and the task stays open. Without a driver the route keeps the
// store-only handler (tasks.go closeTask), which archives directly.
func closeTaskDriver(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		if err := d.CloseTask(ctx, agentID, taskID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}
