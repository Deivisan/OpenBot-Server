package turns

// Exported persistent-sink wrapper (lane uiblock_bridge, C2 of
// docs/lanes/uiblock_transport.md): the daemon's ui-block
// wiring chains the persistent sink beside consumer B at
// producer construction —
//
//	Next: ChainUiBlockSinks(
//	    turnsDriver.UiBlockPersistSink(store, persistOpts),
//	    consumerB.Sink(),
//	)
//
// — but the sink builder itself (uiBlockPersistSink,
// uiblocks_ext.go) is unexported, which forced the coordinator
// to edit uiblocks_ext.go for a one-line export. This wrapper
// closes C2 from a new file instead: identical behavior (store
// nil / threadless logging, Skip seam, idempotent insert,
// sync-appended notify, prompt hook), nil-Driver safe exactly
// like the underlying builder.

// UiBlockPersistSink returns the UiBlockSink that persists
// each surfaced block as its question_prompt message (see
// uiBlockPersistSink in uiblocks_ext.go for the semantics).
// Exported so the coordinator can chain it with the answer
// consumers' sinks without editing uiblocks_ext.go.
func (d *Driver) UiBlockPersistSink(store UiBlockStore, opts UiBlockPersistOptions) UiBlockSink {
	return d.uiBlockPersistSink(store, opts)
}
