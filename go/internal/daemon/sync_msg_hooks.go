package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Sync-v1 mutation glue for messages: emitSyncMessageAppended is
// the daemon end of the turns append hook
// (turns/sync_msg_hooks.go AttachSyncMessageAppendedHook). The
// name/key mapping lives in teamapi.NotifySyncMessageAppended
// (conversation-meta.v1:<agentID> whole-collection flush, then the
// agent-messages.v1:<agentID> log flush); this method only binds
// the daemon's existing syncChanged/syncChangedLog helpers
// (events.go), which no-op while the hub or the bridge is absent —
// attaching the hook before either exists is safe, and a persist
// with nobody subscribed flushes to no frames.
//
// The reads half needs no daemon method: the sync reads observer
// (teamapi/sync_msg_hooks.go) takes d.syncChanged directly in the
// coordinator's daemon.go wiring, and the turns driver's existing
// ObserveThreadReadTransition dedup gates the bridge event; the
// observer applies the same ReadsCursorChanged predicate before
// firing conversation-reads.v1 for [agentID].
//
// Wiring (coordinator, daemon.go New next to the thread-reads
// attach — this file only defines the method):
//
//	d.turns.AttachSyncMessageAppendedHook(d.emitSyncMessageAppended)
//	d.router.WithThreadReadsEvents(d.sqlStore, teamapi.CombineThreadReadsObservers(
//	    d.turns,
//	    teamapi.NewSyncConversationReadsObserver(d.syncChanged),
//	))

// emitSyncMessageAppended flushes the sync sets for one appended
// message of agentID. An empty agent id fires nothing
// (teamapi.NotifySyncMessageAppended drops it).
func (d *Daemon) emitSyncMessageAppended(agentID string) {
	teamapi.NotifySyncMessageAppended(d.syncChanged, d.syncChangedLog, agentID)
}
