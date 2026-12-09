package remote

import (
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

var errConversationDeltaNotWired = errors.New("remote: conversation delta fan-out is not wired")

// conversation-delta-item-type-v1 fan-out adapter (lane
// conversation_delta): hands the turns streaming tracker a
// teamapi.ChatFinalDeltaEmitter whose Ready() is stronger than the
// Glue's own.
//
// The Glue emitter itself (chat_final_delta.go) builds each delta
// from a complete source record via the teamapi builders and fans it
// out per peer through teamapi.ConversationDeltaProjectForPeer
// (claimed peers keep itemType, others lose it). What was missing is
// a sink the tracker can hold whose readiness means "emissions will
// actually reach peers": Glue.Ready() only proves the glue pointer is
// non-nil. ConversationDeltaFanOut additionally requires a bridge, so
// tracker.Ready() (sink + database revision source) and the
// Router.WithConversationDeltaSource gate rest on a real producer
// chain: turns chunk -> tracker -> this adapter -> Glue builder ->
// per-peer projection -> events channel.
//
// Dormant until the coordinator feeds the tracker (see
// docs/lanes/conversation_delta.md); the plain agent_message_chunk /
// turn-completed path (EmitTurnEvent) is unchanged.
type ConversationDeltaFanOut struct {
	glue *Glue
}

// Compile-time check: the adapter is the tracker's sink seam.
var _ teamapi.ChatFinalDeltaEmitter = ConversationDeltaFanOut{}

// ConversationDeltaSink returns the fan-out sink over g, or nil when g
// is nil (typed-nil safe: callers get a nil interface, and the tracker
// reports not ready against it).
func ConversationDeltaSink(g *Glue) teamapi.ChatFinalDeltaEmitter {
	if g == nil {
		return nil
	}
	return ConversationDeltaFanOut{glue: g}
}

// Ready reports whether emissions through this adapter can reach
// peers: a glue with a bridge. A nil adapter (zero value) is not ready.
func (a ConversationDeltaFanOut) Ready() bool {
	return a.glue != nil && a.glue.b != nil
}

// EmitConversationDelta builds one conversation-delta event from a
// complete tracker source record and fans it out per peer. An
// incomplete source errors in the builder instead of inventing fields.
func (a ConversationDeltaFanOut) EmitConversationDelta(source map[string]any, delta string, revision int64) error {
	if !a.Ready() {
		return errConversationDeltaNotWired
	}
	return a.glue.EmitConversationDelta(source, delta, revision)
}

// EmitAgentTaskConversationDelta is the agent-task twin of
// EmitConversationDelta (taskId included).
func (a ConversationDeltaFanOut) EmitAgentTaskConversationDelta(source map[string]any, delta string, revision int64, taskID string) error {
	if !a.Ready() {
		return errConversationDeltaNotWired
	}
	return a.glue.EmitAgentTaskConversationDelta(source, delta, revision, taskID)
}
