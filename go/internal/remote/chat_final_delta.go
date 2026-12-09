package remote

import (
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// conversation-delta-item-type-v1 emitter on the Glue (lane
// chat_final): builds delta events from a complete streaming
// source record (teamapi.ChatHistoryBuildConversationDelta /
// ...AgentTaskDelta, the Bun delta-buffer #send shape) and
// fans them out per peer through
// teamapi.ChatFinalProjectDeltaForPeer, so a peer that claimed
// conversation-delta-item-type-v1 receives the source itemType
// and every other peer receives the same event without it.
//
// Activation condition (honest gate, see
// docs/lanes/chat_final.md): no caller exists yet. The turn
// driver streams agent_message_chunk without the streaming
// messageId/createdAt/itemType/revision a delta source needs,
// and deriving them here would fabricate message identity.
// The coordinator calls Router.WithChatFinalConversationDelta
// with this glue ONLY in the batch that wires a real source
// caller in turns; until then the emitter is dormant and the
// capability stays unannounced. The turn-event path
// (EmitTurnEvent) is unchanged.

// Compile-time check: the Glue is the delta emitter seam.
var _ teamapi.ChatFinalDeltaEmitter = (*Glue)(nil)

// Ready reports whether the emitter is wired to a glue (the
// daemon builds one only with an account; a nil glue is the
// not-ready signal the teamapi seam checks).
func (g *Glue) Ready() bool {
	return g != nil
}

// EmitConversationDelta builds one conversation-delta event
// from source and broadcasts it per peer. An incomplete
// source errors instead of inventing fields.
func (g *Glue) EmitConversationDelta(source map[string]any, delta string, revision int64) error {
	if g == nil {
		return errors.New("remote: conversation delta emitter is not wired")
	}
	event, err := teamapi.ChatHistoryBuildConversationDelta(source, delta, revision)
	if err != nil {
		return err
	}
	g.EmitMapForPeers(event, teamapi.ChatFinalProjectDeltaForPeer)
	return nil
}

// EmitAgentTaskConversationDelta is the agent-task twin of
// EmitConversationDelta (agent-tasks.ts translation, taskId
// included).
func (g *Glue) EmitAgentTaskConversationDelta(source map[string]any, delta string, revision int64, taskID string) error {
	if g == nil {
		return errors.New("remote: conversation delta emitter is not wired")
	}
	event, err := teamapi.ChatHistoryBuildAgentTaskDelta(source, delta, revision, taskID)
	if err != nil {
		return err
	}
	g.EmitMapForPeers(event, teamapi.ChatFinalProjectDeltaForPeer)
	return nil
}
