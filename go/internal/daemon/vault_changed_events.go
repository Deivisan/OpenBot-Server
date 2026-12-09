package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// emitVaultChanged broadcasts one `vault-changed` event
// (`{type: "vault-changed"}`, team-protocol vault-v1.ts VaultEvent)
// after a committed vault mutation, mirroring emitHostTurnLimitsChanged
// and Bun's agent-service notifyVaultChanged. The event is a pure
// refetch signal — the app re-lists the vault on receipt — so the
// state rides along only for the log line.
//
// The signature matches vault.ChangedHook, so the wiring is one
// subscription at vault construction (daemon.go, after
// `d.vault = v`):
//
//	d.vault.OnChanged(d.emitVaultChanged)
//
// The returned unsubscribe is deliberately dropped: the
// subscription lives as long as the daemon, which owns the vault.
// Method-value hooks read d.remoteGlue at call time, so subscribing
// before the bridge exists is safe, exactly like the other
// emit*Changed hooks in events.go.
//
// Firing discipline lives at the teamapi mutation sites (see
// teamapi/vault_changed.go): this emitter runs only after a
// committed save/delete/reset, a CSV import that imported at least
// one row, or a member save that changed a login. Without a bridge
// (control-socket-only host) the event goes to the log, like the
// other changed events.
func (d *Daemon) emitVaultChanged(state vault.State) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(vault.NewChangedEvent().Map())
		return
	}
	d.logf("daemon: vault changed items=%d", len(state.Items))
}
