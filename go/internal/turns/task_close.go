package turns

import (
	"context"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// ErrThreadStillRunning is the teamapi value the closeTaskDriver
// handler renders when a task's turn outlives the stop wait.
var ErrThreadStillRunning = teamapi.ErrThreadStillRunning

// taskStopWait bounds how long CloseTask waits for the interrupted
// turn to unwind before refusing the close (Bun TASK_STOP_WAIT_MS).
// A var so tests can shorten it.
var taskStopWait = 15 * time.Second

// CloseTask closes one task the Bun way (agent-service.ts closeTask):
// cancel the task's queued messages and interrupt its active turn
// (#stopTask parity — the queued cancel runs first so a drain worker
// waking on the freed slot cannot pick up an entry the close just
// removed), wait up to taskStopWait for the turn to unwind, and only
// then archive the task. A turn that does not unwind in time answers
// ErrThreadStillRunning and the task stays open.
func (d *Driver) CloseTask(ctx context.Context, agentID, taskID string) error {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return ErrAgentNotFound
	}
	threadID, err := d.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return ErrTaskNotFound
	}
	_, activeTurnID, err := d.store.ThreadMeta(ctx, agentID, threadID)
	if err != nil {
		return err
	}

	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	cancelled := 0
	if rt != nil {
		cancelled = rt.CancelByThread(ctx, agentID, threadID)
	}

	// The turn this close must stop: the one the thread row names, or
	// the agent's current turn when it runs on this thread (the row
	// can lag the driver by a turn-bookkeeping write).
	var rec *turnRecord
	if activeTurnID != nil {
		d.mu.Lock()
		rec = d.turns[*activeTurnID]
		d.mu.Unlock()
		if rec != nil && rec.agentID != agentID {
			rec = nil
		}
	}
	if rec == nil {
		if cur := d.currentTurn(agentID); cur != nil && cur.threadID == threadID {
			rec = cur
		}
	}
	if rec != nil {
		if rec.client != nil {
			rec.client.Cancel()
		}
		if rec.cancel != nil {
			rec.cancel()
		}
		timer := time.NewTimer(taskStopWait)
		select {
		case <-rec.done:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		timer.Stop()
		select {
		case <-rec.done:
		default:
			if cancelled > 0 {
				d.emitQueueChanged(ctx, agentID)
			}
			return ErrThreadStillRunning
		}
	}
	if cancelled > 0 {
		d.emitQueueChanged(ctx, agentID)
	}
	return d.store.CloseTask(ctx, agentID, threadID)
}
