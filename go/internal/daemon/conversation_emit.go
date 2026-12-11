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

// emitPlanConversation delivers a persisted plan change: the sync
// flush (upsert with the existing message ID and order) keeps every
// subscriber's log current, and the page event reaches peers that
// load chat by page.
//
// B8 (device, app 1.4.15): a sync-subscribed mobile peer received
// the plan upsert over sync-log-changes, yet its store never
// surfaced the card mid-turn — the sync-read/loadLatest chain did
// not apply the streaming plan row (it only appeared at completion),
// even though the wire frames are contract-correct (verified with
// the fork's sync-client/store in simulation). The
// conversation-page event is applied directly by the mobile store
// (applyPage), bypassing that chain, so pagination peers now get
// BOTH paths: sync for the log base, page for the live render.
// Page applies retain the held window when they overlap (in-place
// replaceEqualDeep), so this does not reintroduce the reload jump.
// Legacy peers without pagination get the full snapshot, mirroring
// the completion emission.
func (d *Daemon) emitPlanConversation(agentID, threadID string) {
	if d.remoteGlue == nil {
		return
	}
	if d.syncHub != nil {
		frames := d.syncHub.ChangedConversation(d.ctx, agentID)
		d.remoteGlue.EmitSyncMap(frames)
	}
	d.remoteGlue.EmitMapForPeers(nil, func(_ map[string]any, peer teamapi.PeerContext) map[string]any {
		if slices.Contains(peer.Capabilities, teamapi.ConversationPaginationCapability) {
			result := d.router.DispatchQuery(d.ctx, http.MethodGet, "/v1/agents/"+agentID+"/conversation-page", peer, nil, nil)
			return planPageEvent(result, threadID)
		}
		if d.sqlStore == nil {
			return nil
		}
		snapshot, err := teamapi.BuildConversationSnapshot(d.ctx, d.sqlStore, agentID, threadID)
		if err != nil {
			return nil
		}
		return map[string]any{"type": "conversation", "snapshot": snapshot}
	})
}

// planPageEvent shapes a conversation-page result for the wire, or
// nil when the result is not the current thread's page.
func planPageEvent(result teamapi.Result, threadID string) map[string]any {
	page, ok := result.Body.(map[string]any)
	if result.Status != http.StatusOK || !ok || page["threadId"] != threadID {
		return nil
	}
	return map[string]any{"type": "conversation-page", "page": page}
}
