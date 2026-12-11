// Sync-v1 mutation hook for message appends: the turns half of
// "a message was persisted" -> daemon syncChanged(conversation-meta)
// + syncChangedLog(agent-messages).
//
// The sync hub and its transport already exist (teamapi.SyncHub,
// daemon d.syncChanged/d.syncChangedLog in daemon/events.go); the
// missing piece was the producer signal at the persist sites. This
// file is that seam: attach a func(agentID string) hook once at
// startup (the daemon passes its emitSyncMessageAppended, which maps
// the agent id to the scoped collection/log names in teamapi), and
// call notifySyncMessageAppended(agentID) after every successful
// message insert. Success only: a failed insert changed nothing on
// disk, so it must not flush the sync collections (the hub would
// re-read and diff to nothing, but the spurious flush re-reads the
// conversation-meta snapshot — messageCount paging included — for
// free).
//
// Performance contract: notify fires once per persisted message
// (at most two per turn: the user message in beginTurn and the
// assistant answer in runTurn), never per streamed chunk. The ACP
// chunk sink (turns.go SetChunkSink) must NOT call it — chunks are
// not persisted rows, and a per-chunk Changed would flood every
// subscribed peer with meta + log flushes for the whole turn.
//
// Concurrency: the hook is invoked synchronously on the caller's
// goroutine (beginTurn's goroutine for the user message, the runTurn
// goroutine for the answer) with no lock held, so the hub flush
// observes the already-committed insert (the store insert returned
// before notify runs) and no goroutine is spawned for a signal that
// must stay ordered after its persist. The hook must be safe for
// concurrent calls from different agents' turns; the daemon hook
// (SyncHub.Changed/ChangedLog) is — hub state is mutex-guarded and
// the flush takes no driver locks.
//
// Storage: the hook hangs off a package-level registry keyed by
// *Driver (the welcome_naming.go precedent) so this file needs no
// Driver struct change in turns.go. One driver per process in
// production; tests build their own.
//
// Coordinator wiring (shared files this lane must not edit):
//
//  1. daemon.go New, next to the thread-reads attach (after
//     `d.router.WithTurnDriver(d.turns)`):
//
//     d.turns.AttachSyncMessageAppendedHook(d.emitSyncMessageAppended)
//
//     Safe before the sync hub/bridge exist: the hook is a method
//     value that reads d.syncHub/d.remoteGlue at call time and
//     no-ops while either is nil (events.go syncChanged).
//
//  2. turns.go beginTurn (user message, agentID in scope): add the
//     `else { d.notifySyncMessageAppended(agentID) }` branch to both
//     inserts — InsertMessageWithAttachments (attachments branch)
//     and InsertMessage (plain branch). The reply branch above them
//     delegates to persistThreadReplyCoreUserMessage, which covers
//     itself in (4); do not notify at that call site too.
//
//  3. turns.go runTurn (assistant answer, rec.agentID in scope):
//     same else-branch on InsertMessageWithAttachments and on
//     InsertMessage.
//
//  4. thread_reply_core.go persistThreadReplyCoreUserMessage
//     (agentID param in scope): notify on the seam success (before
//     the early return), on the fallback attachments success, and
//     on the fallback plain success.
//
//  5. thread_files.go beginThreadFilesReplyTurn (agentID in scope):
//     else-branch on the seam InsertMessageWithAttachmentsAndReplyTo.
//
//  6. welcome_naming.go beginWelcomeTurn (agentID in scope):
//     else-branch on the welcome InsertMessage.
//
// Exact replacement snippets for each site are in the lane report.
// The future ui-blocks question_prompt persist (uiblocks.go, store
// seam not landed yet) must call notifySyncMessageAppended on
// success the same way when it arrives.
package turns

import (
	"context"
	"sync"
)

// syncMsgHooksState is the per-driver hook slot.
type syncMsgHooksState struct {
	mu   sync.Mutex
	hook func(agentID string)
}

var syncMsgHooksStates sync.Map // *Driver -> *syncMsgHooksState

// syncMsgHooks returns the driver's hook slot, creating it on first
// use. A nil driver gets a throwaway slot (attach/notify on nil are
// no-ops, never panics).
func (d *Driver) syncMsgHooks() *syncMsgHooksState {
	if d == nil {
		return &syncMsgHooksState{}
	}
	if existing, ok := syncMsgHooksStates.Load(d); ok {
		return existing.(*syncMsgHooksState)
	}
	st := &syncMsgHooksState{}
	actual, _ := syncMsgHooksStates.LoadOrStore(d, st)
	return actual.(*syncMsgHooksState)
}

// AttachSyncMessageAppendedHook attaches the downstream hook a
// successful message persist forwards to (the daemon passes its
// emitSyncMessageAppended). Call it once at startup. A nil hook
// detaches: persists then observe-and-drop. Safe for concurrent use
// with notifySyncMessageAppended.
func (d *Driver) AttachSyncMessageAppendedHook(hook func(agentID string)) {
	if d == nil {
		return
	}
	st := d.syncMsgHooks()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.hook = hook
}

// notifySyncMessageAppended reports one successfully persisted
// message for agentID to the attached hook, on the caller's
// goroutine and with no lock held (so a hook that flushes the sync
// hub — producer reads included — never blocks a concurrent attach
// or another agent's persist). An empty agent id is dropped here:
// the scoped collection/log names would carry an empty param, which
// the hub's name parser rejects anyway, so the signal could only
// ever be a wasted flush. With no hook attached this is a no-op.
// setActiveTurn writes the thread's active-turn projection, logging
// failures instead of dropping them: the row feeds "running"
// badges and snapshot running claims, so a silent write failure
// leaves a phantom running turn (or a missing one at start).
func (d *Driver) setActiveTurn(ctx context.Context, threadID string, turnID *string) {
	if d == nil || d.store == nil {
		return
	}
	if err := d.store.SetActiveTurn(ctx, threadID, turnID); err != nil {
		active := "<nil>"
		if turnID != nil {
			active = *turnID
		}
		d.log("turns: set active turn thread=%s active=%s: %v", threadID, active, err)
	}
}

func (d *Driver) notifySyncMessageAppended(agentID string) {
	if d == nil || agentID == "" {
		return
	}
	st := d.syncMsgHooks()
	st.mu.Lock()
	hook := st.hook
	st.mu.Unlock()
	if hook != nil {
		hook(agentID)
	}
}
