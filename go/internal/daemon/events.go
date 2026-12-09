package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// Changed-event emitters for the remote bridge.
//
// The producers (the skills marketplace, the routines-once routes, the
// routines scheduler) call a `func(agentID string)` hook. These two
// methods are the daemon side of those hooks: they build the event
// payload and broadcast it to every authenticated peer through the
// bridge. Without a bridge (control-socket-only host) the event goes
// to the log instead, exactly like turn events do — the event is a
// signal for the app to refetch, so dropping it when nobody is
// connected loses nothing.
//
// Wiring (coordinator, in daemon.go / admin.go — this file only defines
// the methods):
//   - admin.go AttachAdmin: replace the log-only OnSkillsChanged
//     closure with `d.emitSkillsChanged`.
//   - daemon.go New: `d.router.WithRoutinesOnce(d.routines)` becomes
//     `d.router.WithRoutinesOnce(d.routines, d.emitRoutinesChanged)`.
//   - daemon.go New: after `d.scheduler = routines.NewScheduler(...)`
//     add `d.scheduler.OnChanged = d.emitRoutinesChanged`.
//   - daemon.go New (this lane): the OnQueueChanged closure in the
//     AttachQueue call becomes `d.emitQueueChanged(agentID, snap)`.
//     The turn driver already feeds the same hook after every queue
//     mutation (enqueue, reorder, update, edit begin/save/cancel,
//     promote) and the drain worker after each finished entry, so the
//     one closure covers all producers.
//
// The hooks are method values bound to the daemon, so they read
// d.remoteGlue at call time: attaching them before the glue exists is
// safe.

// emitSkillsChanged broadcasts one `skills-changed` event
// (`skills-events-v1`: `{type, agentId}`) after an install, uninstall
// or set-enabled. An invalid agent id is logged and dropped, never
// sent.
func (d *Daemon) emitSkillsChanged(agentID string) {
	ev, err := skills.NewChangedEvent(agentID)
	if err != nil {
		d.logf("daemon: skills changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: skills changed agent=%s", agentID)
}

// emitRoutinesChanged broadcasts one `routines-changed` event
// (`{type, agentId, botId}`) after a one-shot create/update or a
// scheduler fire. An invalid agent id is logged and dropped, never
// sent.
func (d *Daemon) emitRoutinesChanged(agentID string) {
	ev, err := routines.NewChangedEvent(agentID)
	if err != nil {
		d.logf("daemon: routines changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: routines changed agent=%s", agentID)
}

// emitQueueChanged broadcasts one `queue-changed` event
// (`{type, snapshot}`) after a queue mutation. Unlike the two
// changed events above, the payload carries the full fresh
// QueueSnapshot (Bun emitQueue parity) — the app replaces its queue
// view instead of refetching. An invalid agent id is logged and
// dropped, never sent. Without a bridge the event goes to the log
// with the same text the old log-only closure used.
func (d *Daemon) emitQueueChanged(agentID string, snap queue.Snapshot) {
	ev, err := queue.NewChangedEvent(snap)
	if err != nil {
		d.logf("daemon: queue changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: queue changed agent=%s deliveries=%d", agentID, len(snap.Deliveries))
}
