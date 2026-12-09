package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// emitThreadReadsChanged broadcasts one `agent-thread-reads-changed`
// event (`agent-thread-reads-events-v1`: exactly `{type, agentId}`)
// after a mark-read actually moved a thread's read cursor. It is the
// daemon end of the turns producer hook (turns/reads_events.go: the
// driver dedups transitions, this emitter owns the wire shape), the
// emitSkillsChanged/emitRoutinesChanged pattern: an invalid agent id
// is logged and dropped, never sent; without a bridge the event goes
// to the log — the app refetches reads on reconnect, so dropping it
// while nobody is connected loses nothing.
//
// Per-peer gating deviation: Bun scopes this event to the marking
// member's connections, skips peers that did not claim
// agent-thread-reads-events-v1, and filters blocked agents per
// viewer (team-api-server.ts). The Go bridge's EmitMap has none of
// those filters (remote/events.go broadcasts to every authenticated
// peer) and the Go read model is single-member, so the event goes to
// all peers like every other *Changed emitter here. The payload is
// a bare signal — it carries no read state a peer could not already
// fetch — so the broadcast leaks nothing beyond the refetch trigger.
//
// Wiring (coordinator, daemon.go New right after
// `d.router.WithTurnDriver(d.turns)` — this file only defines the
// method):
//
//	d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)
//	d.router.WithThreadReadsEvents(d.sqlStore, d.turns)
//
// The hook is a method value bound to the daemon, so it reads
// d.remoteGlue at call time: attaching it before the glue exists is
// safe.
func (d *Daemon) emitThreadReadsChanged(agentID string) {
	ev, err := teamapi.NewThreadReadsChangedEvent(agentID)
	if err != nil {
		d.logf("daemon: agent thread reads changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: agent thread reads changed agent=%s", agentID)
}
