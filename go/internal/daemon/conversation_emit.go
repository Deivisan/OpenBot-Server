package daemon

import (
	"context"
	"net/http"
	"slices"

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
//     revision, strictly ahead of every delta revision (each
//     InsertMessage bumps last_event_sequence; the assistant
//     answer inserts before finishTurn). The mobile store
//     discards a completion page whose revision is not ahead of
//     the revision it already holds (conversation-store.ts
//     revision guard) and then refuses to retry — the stuck
//     "thinking" state. NOTE: an earlier variant ALSO reserved
//     +1 here; device testing showed that forces a SECOND app
//     reload at completion (sync-log already reloaded at the
//     insert revision) and the list rebuild loses its scroll
//     anchor (bug B1 jump). The insert bump is already ahead of
//     every delta, so no reserve: one reload, at the insert.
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

// conversationStore is the snapshot read surface
// (*teamapi.SQLStore satisfies it; the reserve lives on SQLStore
// for the delta tracker, not here — see file doc).
type conversationStore interface {
	teamapi.ConversationSnapshotStore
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
	// No reserve here (see file doc): the assistant insert that
	// precedes finishTurn already bumped the thread revision
	// past every delta revision, and reserving again would make
	// the app reload a second time at completion, losing its
	// scroll anchor.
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

// emitPlanConversation delivers a persisted plan via one path per peer.
// Sync subscribers receive an upsert with the existing message ID and
// order. The page event covers clients that load chat by RPC and is
// applied directly by the mobile conversation store.
func (d *Daemon) emitPlanConversation(agentID, threadID string) {
	if d.remoteGlue == nil {
		return
	}
	synced := map[string]bool{}
	if d.syncHub != nil {
		frames := d.syncHub.ChangedConversation(d.ctx, agentID)
		d.remoteGlue.EmitSyncMap(frames)
		synced = conversationSyncRecipients(frames, agentID)
	}
	d.remoteGlue.EmitMapForPeersExcept(nil, synced, func(_ map[string]any, peer teamapi.PeerContext) map[string]any {
		result := d.router.DispatchQuery(d.ctx, http.MethodGet, "/v1/agents/"+agentID+"/conversation-page", peer, nil, nil)
		return planConversationEvent(result, threadID, peer)
	})
}

func conversationSyncRecipients(frames map[string][]teamapi.SyncServerMessage, agentID string) map[string]bool {
	recipients := make(map[string]bool)
	metaName, logName := teamapi.SyncConversationMetaName(agentID), teamapi.SyncAgentMessagesLogName(agentID)
	for peerID, messages := range frames {
		var meta, log bool
		for _, msg := range messages {
			switch msg := msg.(type) {
			case *teamapi.SyncChangesMessage:
				meta = meta || msg.Collection == metaName && msg.Synced
			case *teamapi.SyncLogChangesMessage:
				log = log || msg.Log == logName && msg.Synced
			}
		}
		if meta && log {
			recipients[peerID] = true
		}
	}
	return recipients
}

func planConversationEvent(result teamapi.Result, threadID string, peer teamapi.PeerContext) map[string]any {
	page, ok := result.Body.(map[string]any)
	if result.Status != http.StatusOK || !ok || page["threadId"] != threadID {
		return nil
	}
	if slices.Contains(peer.Capabilities, teamapi.ConversationPaginationCapability) {
		return map[string]any{"type": "conversation-page", "page": page}
	}
	return map[string]any{"type": "conversation", "snapshot": page}
}
