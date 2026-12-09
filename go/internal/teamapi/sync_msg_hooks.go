// Sync-v1 mutation sets for messages and reads: the name/key mapping
// behind the daemon's syncChanged/syncChangedLog helpers
// (daemon/events.go), plus the read-transition observer.
//
// Sets (the collection/log bases are the ones the producers register
// in sync_tables_producers.go — conversationMetaSyncCollection,
// agentMessagesSyncLog, conversationReadsSyncCollection):
//
//   - message append -> Changed("conversation-meta.v1:<agentID>", nil)
//     (whole scoped collection) + ChangedLog("agent-messages.v1:<agentID>")
//   - mark-read cursor move -> Changed("conversation-reads.v1",
//     [agentID]) — keyed, because the collection is unscoped with one
//     entry per agent (readKeys by agent id), so a flush only
//     re-reads the moved agent's entry.
//
// The turns driver calls the first set through its
// AttachSyncMessageAppendedHook seam (turns/sync_msg_hooks.go) after
// every successful message insert; the daemon glue is one line
// (daemon/sync_msg_hooks.go emitSyncMessageAppended). This file owns
// the names so the turns/daemon seams stay name-free func(agentID)
// hooks, exactly like the reads-events chain.
//
// Reads: the observed mark-read handler (reads_events.go
// markThreadReadObserved) already reports every successful mark as
// (agentID, prevThrough, nextThrough) to ONE ThreadReadsObserver,
// and reads.go's base handler needs no anchor — adding a second
// prev-cursor read there would duplicate the observed handler. The
// sync observer below is a second consumer of the same report: it
// applies ReadsCursorChanged (reads_events.go, the Bun
// `state.throughMessageId !== previous` predicate — called, never
// re-implemented) and fires only on a real cursor move. A same-
// cursor re-mark, a backwards attempt and an unknown-boundary mark
// (prev == next on both hosts) fire nothing.
//
// Coordinator wiring (shared files this lane must not edit):
//
//	daemon.go New, replacing the thread-reads attach lines
//	`d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)`
//	and `d.router.WithThreadReadsEvents(d.sqlStore, d.turns)` with
//	the composite form (the driver keeps its bridge event; the sync
//	observer feeds d.syncChanged, whose signature is SyncChangedFunc):
//
//	    d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)
//	    d.turns.AttachSyncMessageAppendedHook(d.emitSyncMessageAppended)
//	    d.router.WithThreadReadsEvents(d.sqlStore, teamapi.CombineThreadReadsObservers(
//	        d.turns,
//	        teamapi.NewSyncConversationReadsObserver(d.syncChanged),
//	    ))
//
// Passing NewSyncConversationReadsObserver alone would REPLACE the
// driver as the observed handler's observer and lose the
// agent-thread-reads-changed bridge event — the composite is the
// point. Nil hooks attach nothing (the constructor returns nil), so
// a hub-less host composes down to just the driver.
package teamapi

// Sync collection/log bases for the message/read mutation sets. The
// producers in sync_tables_producers.go register these same bases.
const (
	SyncConversationMetaCollection  = "conversation-meta.v1"
	SyncAgentMessagesLog            = "agent-messages.v1"
	SyncConversationReadsCollection = "conversation-reads.v1"
)

// SyncChangedFunc is the daemon's hub flush for one collection:
// keys nil flushes the whole (scoped) collection, a non-nil slice
// flushes only those keys (SyncHub.Changed semantics — an empty
// non-nil slice would flush nothing, so callers pass nil or a real
// key list, never an empty one).
type SyncChangedFunc func(name string, keys []string)

// SyncChangedLogFunc is the daemon's hub flush for one log
// (SyncHub.ChangedLog semantics).
type SyncChangedLogFunc func(name string)

// SyncConversationMetaName is the scoped collection name for one
// agent's conversation meta.
func SyncConversationMetaName(agentID string) string {
	return SyncConversationMetaCollection + ":" + agentID
}

// SyncAgentMessagesLogName is the scoped log name for one agent's
// messages.
func SyncAgentMessagesLogName(agentID string) string {
	return SyncAgentMessagesLog + ":" + agentID
}

// NotifySyncMessageAppended fires the message-append set for one
// agent: the scoped conversation-meta collection (whole-collection
// flush, keys nil), then the scoped agent-messages log. Meta goes
// first so a client that renders counts from meta never sees the
// log flush land without it in the same signal pair. Each flush is
// independent: a nil changed/changedLog func skips only its own
// half. An empty agent id fires nothing (the scoped names would
// carry an empty param the hub parser rejects). Callers invoke this
// once per persisted message, after the insert returns — never per
// streamed chunk.
func NotifySyncMessageAppended(changed SyncChangedFunc, changedLog SyncChangedLogFunc, agentID string) {
	if agentID == "" {
		return
	}
	if changed != nil {
		changed(SyncConversationMetaName(agentID), nil)
	}
	if changedLog != nil {
		changedLog(SyncAgentMessagesLogName(agentID))
	}
}

// syncConversationReadsObserver is the sync consumer of the
// mark-read transition report.
type syncConversationReadsObserver struct {
	changed SyncChangedFunc
}

var _ ThreadReadsObserver = (*syncConversationReadsObserver)(nil)

// NewSyncConversationReadsObserver builds the reads observer over
// the daemon's Changed flush (d.syncChanged). A nil changed func
// returns a nil observer (attach nothing), mirroring
// WithThreadReadsEvents' nil-observer policy.
func NewSyncConversationReadsObserver(changed SyncChangedFunc) ThreadReadsObserver {
	if changed == nil {
		return nil
	}
	return &syncConversationReadsObserver{changed: changed}
}

// ObserveThreadReadTransition fires the conversation-reads flush
// only on a real cursor move (ReadsCursorChanged — the reads_events
// predicate, reused verbatim). The key list is exactly [agentID]:
// the collection's readKeys are agent ids. An empty agent id fires
// nothing (an empty key is not a valid sync key).
func (o *syncConversationReadsObserver) ObserveThreadReadTransition(agentID string, prevThrough, nextThrough *string) {
	if o == nil || o.changed == nil || agentID == "" {
		return
	}
	if !ReadsCursorChanged(prevThrough, nextThrough) {
		return
	}
	o.changed(SyncConversationReadsCollection, []string{agentID})
}

// threadReadsCompositeObserver fans one transition report out to
// several observers in order.
type threadReadsCompositeObserver []ThreadReadsObserver

var _ ThreadReadsObserver = threadReadsCompositeObserver(nil)

// CombineThreadReadsObservers composes observers into the single
// observer WithThreadReadsEvents installs: the observed handler
// reports to one observer, so independent consumers (the turns
// driver for the bridge event, the sync reads observer for the hub
// flush) must be composed rather than swapped in for each other.
// Nil observers are skipped; zero active observers return nil (the
// base handler keeps serving, nothing announced by the caller), and
// a single active observer is returned as-is.
func CombineThreadReadsObservers(observers ...ThreadReadsObserver) ThreadReadsObserver {
	active := make([]ThreadReadsObserver, 0, len(observers))
	for _, obs := range observers {
		if obs != nil {
			active = append(active, obs)
		}
	}
	switch len(active) {
	case 0:
		return nil
	case 1:
		return active[0]
	}
	return threadReadsCompositeObserver(active)
}

// ObserveThreadReadTransition forwards the report to every composed
// observer in order. Observers must not retain the pointers (the
// ThreadReadsObserver contract).
func (c threadReadsCompositeObserver) ObserveThreadReadTransition(agentID string, prevThrough, nextThrough *string) {
	for _, obs := range c {
		obs.ObserveThreadReadTransition(agentID, prevThrough, nextThrough)
	}
}
