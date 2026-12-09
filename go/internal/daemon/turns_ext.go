// Turns-ext event emitters for the remote bridge (lane turns2):
//
//   - emitTurnsExtRoutineThreadTurn broadcasts one
//     `routine-thread-turn-completed` event (routine-thread-turn-v1)
//     per capable peer. The producer decision lives in the turns
//     driver (Driver.observeTurnsExtRoutineThreadTurn): non-quiet
//     routine completion on a task thread.
//   - emitTurnsExtModelSwitchError broadcasts one
//     `model-switch-error` event (model-switch-error-v1) per
//     capable peer. The producer is the driver's SetModel failure
//     site (today logged only); the wire truncation lives in
//     teamapi.TurnsExtModelSwitchErrorWire.
//   - emitTurnsExtLibraryFoldersChanged broadcasts one
//     `library-folders-changed` event (library-folders-events-v1)
//     per capable peer. The producer is the extras library store
//     hook (extras.LibraryFoldersStore.SetTurnsExtOnChanged).
//
// Per-peer gating mirrors Bun (team-api-server.ts): an optional
// event reaches only peers that claimed its capability; the rest
// get nothing. EmitMapForPeers applies the projection per peer.
// Without a bridge (control-socket-only host) each emitter logs
// instead, exactly like the other changed emitters in events.go —
// the event is a signal for the app to refetch, so dropping it when
// nobody is connected loses nothing. Invalid payloads (codec
// rejects: bad ids, empty model/reason) are logged and dropped,
// never sent.
//
// Coordinator wiring (shared files this lane must not edit):
//
//  1. daemon.go New, right after `d.router.WithTurnDriver(d.turns)`:
//
//     d.turns.AttachModelSwitchErrorHook(d.emitTurnsExtModelSwitchError)
//     d.turns.AttachRoutineThreadTurnHook(d.emitTurnsExtRoutineThreadTurn)
//     d.router.WithTurnsExtEvents()
//
//     The hooks are method values bound to the daemon, so they read
//     d.remoteGlue at call time: attaching them before the glue is
//     built later in New is safe.
//
//  2. daemon/admin.go AttachAdmin, after the extras service is
//     built (next to the hidden-store hook):
//
//     if svc.Library != nil {
//     svc.Library.SetTurnsExtOnChanged(d.emitTurnsExtLibraryFoldersChanged)
//     }
//
// Until the batch lands the four capabilities stay unannounced and
// the producers observe-and-drop.
package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// emitTurnsExtRoutineThreadTurn broadcasts one
// routine-thread-turn-completed event for a routine turn completion
// the driver observed (see turns.Driver.observeTurnsExtRoutineThreadTurn).
// TurnsExtRoutineThreadTurnWire applies the codec projection (task
// identifier, origin enum); a dropped projection is logged, never
// sent.
func (d *Daemon) emitTurnsExtRoutineThreadTurn(ev turns.Event, taskID string) {
	payload, ok := teamapi.TurnsExtRoutineThreadTurnWire(teamapi.RoutExtThreadTurnInput{
		AgentID:  ev.AgentID,
		ThreadID: ev.ThreadID,
		TurnID:   ev.TurnID,
		Status:   ev.Status,
		Origin:   ev.Origin,
		Routine:  ev.Routine,
	}, taskID)
	if !ok {
		d.logf("daemon: routine thread turn dropped: agent=%s turn=%s task=%s", ev.AgentID, ev.TurnID, taskID)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMapForPeers(payload, func(m map[string]any, peer teamapi.PeerContext) map[string]any {
			return teamapi.TurnsExtGateEventForPeer(m, peer, teamapi.RoutExtRoutineThreadTurnCapability)
		})
		return
	}
	d.logf("daemon: routine thread turn agent=%s turn=%s task=%s", ev.AgentID, ev.TurnID, taskID)
}

// emitTurnsExtModelSwitchError broadcasts one model-switch-error
// event for a failed per-turn SetModel apply. The reason rides the
// wire only (truncated to the codec limits by the wire builder);
// the no-bridge log line carries agent and model, no error text.
func (d *Daemon) emitTurnsExtModelSwitchError(agentID, model, reason string) {
	payload, ok := teamapi.TurnsExtModelSwitchErrorWire(agentID, model, reason)
	if !ok {
		d.logf("daemon: model switch error dropped: agent=%s model=%s", agentID, model)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMapForPeers(payload, func(m map[string]any, peer teamapi.PeerContext) map[string]any {
			return teamapi.TurnsExtGateEventForPeer(m, peer, teamapi.RoutExtModelSwitchErrorCapability)
		})
		return
	}
	d.logf("daemon: model switch error agent=%s model=%s", agentID, model)
}

// emitTurnsExtLibraryFoldersChanged broadcasts one
// library-folders-changed event after a persisted library-folder
// mutation (extras store hook). The payload is the signal only —
// peers refetch /v1/library-folders on receipt.
func (d *Daemon) emitTurnsExtLibraryFoldersChanged() {
	payload := teamapi.NewRoutExtLibraryFoldersChangedEvent()
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMapForPeers(payload, func(m map[string]any, peer teamapi.PeerContext) map[string]any {
			return teamapi.TurnsExtGateEventForPeer(m, peer, teamapi.RoutExtLibraryFoldersEventsCapability)
		})
		return
	}
	d.logf("daemon: library folders changed")
}
