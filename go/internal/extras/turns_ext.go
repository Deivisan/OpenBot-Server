// Changed hook for library-folders-events-v1 (lane turns2): the
// `{type: "library-folders-changed"}` event (library-folders-events-v1.ts).
//
// Bun parity: the headless host wires
// `libraryFolders.onChanged(() => agentService.notifyLibraryFoldersChanged())`
// (packages/server-headless/src/main.ts) — the store hook fires
// after a persisted mutation, and the team-api server broadcasts
// the event to peers that claimed library-folders-events-v1. The Go
// store (store.go LibraryFoldersStore) mutates for real (Mutate /
// RemoveAgent, revision-bumping and persisting) but had no hook, so
// the event was never emitted and the capability stayed
// unannounced. This file adds the hook; the daemon emitter and the
// announcement flip ride the turns_ext wiring batch.
//
// This file does not compile until the coordinator adds the field
// to store.go's LibraryFoldersStore struct:
//
//	// turnsExtOnChanged, when set, fires after a persisted mutation
//	// (turns_ext.go, library-folders-events-v1).
//	turnsExtOnChanged func()
//
// and the two notify calls in store.go (exact anchors in the lane
// report): at the end of Mutate and RemoveAgent, right after
// `s.snapshot = next` on the revision-changed path:
//
//	s.turnsExtNotifyChanged()
//
// The notify sits only on the revision-changed, persist-succeeded
// path — a refused or no-op action changes nothing and emits
// nothing (Bun: onChanged fires from the store's commit, and this
// store already returns early on same-revision no-ops).
//
// Coordinator wiring (daemon/admin.go AttachAdmin, after the extras
// service is built): svc.Library.SetTurnsExtOnChanged(d.emitTurnsExtLibraryFoldersChanged)
// — the setter is called once at startup before serving, like the
// other store hooks in this host; the store carries no mutex today
// (pre-existing), so the hook is not fired under any lock here.
package extras

// SetTurnsExtOnChanged attaches the hook fired after a persisted
// library-folders mutation (the daemon passes its
// emitTurnsExtLibraryFoldersChanged). A nil receiver or a nil hook
// is a no-op (nil detaches: mutations then emit nothing and
// library-folders-events-v1 must stay unannounced).
func (s *LibraryFoldersStore) SetTurnsExtOnChanged(fn func()) {
	if s == nil {
		return
	}
	s.turnsExtOnChanged = fn
}

// turnsExtNotifyChanged fires the attached changed hook, if any.
// Called from Mutate/RemoveAgent after the new snapshot is
// persisted and installed.
func (s *LibraryFoldersStore) turnsExtNotifyChanged() {
	if s == nil || s.turnsExtOnChanged == nil {
		return
	}
	s.turnsExtOnChanged()
}
