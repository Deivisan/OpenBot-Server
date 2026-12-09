package daemon

import (
	"context"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// channelTurnRunner adapts the turns driver to the channels send
// producer seam (teamapi.ChannelTurnRunner). It mirrors the driver's
// thread-send shapes without importing turns into teamapi (cycle:
// turns imports teamapi). Ctx cancellation mid-turn maps to the
// contract's "interrupted" status with a nil error, matching the
// lane's documented adapter contract.
type channelTurnRunner struct{ driver *turns.Driver }

func (a channelTurnRunner) SendToChannelThread(ctx context.Context, req teamapi.ChannelTurnRequest) (teamapi.ChannelTurnResult, error) {
	var turnID, status, reply string
	var err error
	if len(req.AttachmentDraftIDs) > 0 {
		turnID, status, reply, err = a.driver.SendMessageToThreadWithFiles(ctx, req.AgentID, req.ThreadID, req.Text, req.AttachmentDraftIDs, req.Timeout)
	} else {
		turnID, status, reply, err = a.driver.SendMessageToThread(ctx, req.AgentID, req.ThreadID, req.Text, req.Timeout)
	}
	if err != nil && status == "" && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return teamapi.ChannelTurnResult{TurnID: turnID, Status: "interrupted"}, nil
	}
	return teamapi.ChannelTurnResult{TurnID: turnID, Status: status, Reply: reply}, err
}

func (a channelTurnRunner) InterruptChannelTurn(_ context.Context, req teamapi.ChannelInterruptRequest) bool {
	if req.TurnID != "" {
		return a.driver.InterruptTurn(req.AgentID, req.TurnID)
	}
	return a.driver.Interrupt(req.AgentID)
}
