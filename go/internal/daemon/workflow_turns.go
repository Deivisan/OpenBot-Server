package daemon

import (
	"context"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// workflowTurnAdapter adapts the turns driver to the workflow
// engine's runner seam (teamapi.WorkflowTurnRunner). teamapi cannot
// import turns (the driver imports teamapi), so the wiring lives
// here. Agent steps run a real thread turn; llm/image/condition and
// output-with-target kinds have no producer in this host yet and
// settle failed honestly (the engine's documented satellite gap).
type workflowTurnAdapter struct{ driver *turns.Driver }

func (a workflowTurnAdapter) RunStep(ctx context.Context, req teamapi.WorkflowTurnRequest) (teamapi.WorkflowTurnResult, error) {
	if req.Kind != "agent" {
		return teamapi.WorkflowTurnResult{
			Status: turns.StatusFailed,
			Error:  "workflow step kind " + req.Kind + " has no producer in this host",
		}, nil
	}
	if req.AgentID == nil || *req.AgentID == "" {
		return teamapi.WorkflowTurnResult{
			Status: turns.StatusFailed,
			Error:  "agent step has no agent",
		}, nil
	}
	turnID, status, reply, err := a.driver.SendMessage(ctx, *req.AgentID, req.Input, req.Timeout)
	if err != nil {
		if status == "" && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return teamapi.WorkflowTurnResult{TurnID: turnID, Status: turns.StatusInterrupted}, nil
		}
		if status == "" {
			status = turns.StatusFailed
		}
		return teamapi.WorkflowTurnResult{TurnID: turnID, Status: status, Output: reply, Error: err.Error()}, nil
	}
	return teamapi.WorkflowTurnResult{TurnID: turnID, Status: status, Output: reply}, nil
}

// InterruptStep signals the turn without blocking: the engine calls
// it under its lock, while Driver.Interrupt waits for the turn to
// unwind — so the wait runs in its own goroutine and the producer's
// conditional settle discards the late response.
func (a workflowTurnAdapter) InterruptStep(_ context.Context, req teamapi.WorkflowInterruptRequest) bool {
	if req.AgentID == nil || *req.AgentID == "" {
		return false
	}
	agentID := *req.AgentID
	if req.TurnID != nil && *req.TurnID != "" {
		turnID := *req.TurnID
		go a.driver.InterruptTurn(agentID, turnID)
		return true
	}
	go a.driver.Interrupt(agentID)
	return true
}
