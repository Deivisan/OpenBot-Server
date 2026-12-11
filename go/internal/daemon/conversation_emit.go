package daemon

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Conversation emission at turn completion (bugs B1/B2 in
// docs/bugs-current.md; contract measured in the Bun fork @
// 5221b9a222):
//
//   - Bun emits `emitConversation(snapshot, "turn.completed")`
//     immediately BEFORE `turn-completed`
//     (src/backend/agent/turn-lifecycle.ts:3927→3944; interrupted
//     :4295). The Go host emitted only sync-changes +
//     runtime-snapshot + turn-completed, forcing the app into a
//     reload that reset scroll to the top and left the activity
//     row stuck.
//   - The persist that precedes that emit assigns a NEW thread
//     revision, strictly ahead of every delta revision. The
//     mobile store discards a completion page whose revision is
//     not ahead of the revision it already holds
//     (conversation-store.ts revision guard) and then refuses to
//     retry — the stuck "thinking" state. So this helper reserves
//     a fresh revision BEFORE building the snapshot.
//   - Per-peer projection mirrors the Bun edge
//     (team-api-server.ts:2466-2478): peers claiming
//     `agent-runtime-snapshots` (every modern mobile client) get
//     `{type:"conversation-invalidated",botId,revision}` and
//     reconcile by reloading at that revision — no reload when
//     the store already holds it, and the following
//     turn-completed clears the activity. Legacy peers get the
//     full `{type:"conversation",snapshot}`.
//
// The helper never fails the turn: store errors are logged and
// the caller still emits turn-completed. Nil emitter/store is a
// silent no-op. Callers gate Quiet turns — scheduled routine
// answers must never reach the app live.

// agentRuntimeSnapshotsCapability is the peer claim that switches
// the full snapshot to conversation-invalidated (team-protocol
// agent-runtime-snapshots-v1; mobile claims it since v1).
const agentRuntimeSnapshotsCapability = "agent-runtime-snapshots"

// conversationEmitter is the bridge surface the emission needs
// (*remote.Glue satisfies it).
type conversationEmitter interface {
	EmitMapForPeers(payload map[string]any, project func(map[string]any, teamapi.PeerContext) map[string]any)
}

// conversationStore is the snapshot read surface plus the
// revision reserve (*teamapi.SQLStore satisfies it). The reserve
// stays out of teamapi.ConversationSnapshotStore so the read
// builders keep accepting the big Store interface.
type conversationStore interface {
	teamapi.ConversationSnapshotStore
	ReserveConversationDeltaRevision(ctx context.Context, threadID string) (int64, error)
}

// emitConversationOnCompletion emits the final conversation
// signal for one finished turn. Returns true when a projection
// was handed to the bridge. Safe with nil emitter/store/logf.
func emitConversationOnCompletion(
	ctx context.Context,
	emitter conversationEmitter,
	store conversationStore,
	agentID, threadID string,
	logf func(format string, args ...any),
) bool {
	if emitter == nil || store == nil || agentID == "" || threadID == "" {
		return false
	}
	fail := func(err error) bool {
		if logf != nil {
			logf("daemon: conversation snapshot for turn-completed (agent %s thread %s): %v", agentID, threadID, err)
		}
		return false
	}
	// Revision first: the snapshot/invalidated revision must be
	// ahead of every delta revision emitted during the turn.
	if _, err := store.ReserveConversationDeltaRevision(ctx, threadID); err != nil {
		return fail(err)
	}
	snapshot, err := teamapi.BuildConversationSnapshot(ctx, store, agentID, threadID)
	if err != nil {
		return fail(err)
	}
	revision, _ := snapshot["revision"].(uint64)

	emitter.EmitMapForPeers(
		map[string]any{"type": "conversation", "snapshot": snapshot},
		func(payload map[string]any, peer teamapi.PeerContext) map[string]any {
			for _, cap := range peer.Capabilities {
				if cap == agentRuntimeSnapshotsCapability {
					return map[string]any{
						"type":     "conversation-invalidated",
						"botId":    agentID,
						"revision": revision,
					}
				}
			}
			return payload
		},
	)
	return true
}
