// vault-changed emission helpers (teamapi side of the seam in
// internal/vault/changed.go).
//
// Bun emits the wire event `{type: "vault-changed"}` from
// VaultService through its onChanged listener set: agent-service
// notifyVaultChanged turns every listener call into the event, and
// application-services subscribes it alongside the apiKey sync. The
// per-mutation rules (vault-service.ts `#change`/`reset`):
//
//   - save: emits once per successful save (the put always replaces
//     the record, even for an identical value); a refusal (missing
//     item, unreadable store) emits nothing.
//   - delete: emits once on success; a missing id refuses in
//     `#change` and emits nothing.
//   - importCsv: ONE `#change` for the whole file — emits once iff
//     at least one row imported (imported == 0 returns the same
//     record and emits nothing, even though rows were skipped).
//   - typed-login member save: no-op when the existing password is
//     identical (`changed: false`, record returned unchanged — no
//     emit); created or password-updated saves emit once.
//   - reset: emits once after clearing (the Go reset route only
//     reaches the core from the unreadable state, like Bun).
//
// The Go core mutations in internal/vault cannot fire the seam
// themselves (new files only in this lane, and firing from inside
// the locked core would run hooks under v.mu), so each teamapi
// mutation site calls one of the helpers below after its core call
// succeeds. Exact coordinator sites (one line each):
//
//   - admin.go vaultSave:   notifyVaultChanged(v) after the
//     v.Save error check, before the result return.
//   - admin.go vaultDelete: notifyVaultChanged(v) after the
//     v.Delete error check, before the result return.
//   - admin.go vaultReset:  notifyVaultChanged(v) after the
//     v.Reset error check, before the result return.
//   - vault_import.go vaultImportHandler: notifyVaultImported(v,
//     imported) after the importVaultCSV error check, before the
//     result return.
//   - vault_import_member_save.go SaveVaultTypedLoginForMember:
//     notifyVaultMemberSaved(v, res) on the update and create
//     returns (both carry Changed: true); the same-password no-op
//     return stays untouched.
//
// One deliberate divergence survives: a CSV import that aborts
// midway (vault-core failure after earlier rows persisted — the Go
// core persists per row where Bun writes once) answers the error
// and does not emit, even though some rows landed. Bun's atomic
// `#change` either persists everything and emits once, or persists
// nothing and emits nothing; the Go host already documents this
// partial-persist divergence in vault_import.go. Clients re-list on
// the next read regardless.
package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// notifyVaultChanged fires the vault-changed seam for one committed
// mutation (admin save/delete/reset, and the member-save changed
// returns). A nil vault is a no-op.
func notifyVaultChanged(v *vault.Vault) {
	if v == nil {
		return
	}
	v.NotifyChanged()
}

// notifyVaultImported fires the seam after a CSV import, exactly
// once and only when at least one row imported (Bun importCsv runs
// a single `#change` and returns the unchanged record — no emit —
// when imported == 0). A nil vault is a no-op.
func notifyVaultImported(v *vault.Vault, imported int) {
	if imported > 0 {
		notifyVaultChanged(v)
	}
}

// notifyVaultMemberSaved fires the seam after a typed-login member
// save iff the save changed the vault (VaultMemberSaveResult.Changed:
// created or password-updated). The same-password no-op
// (Changed: false) emits nothing, mirroring Bun's `#saveTypedLogin`
// returning the unchanged record. A nil vault is a no-op.
func notifyVaultMemberSaved(v *vault.Vault, res VaultMemberSaveResult) {
	if res.Changed {
		notifyVaultChanged(v)
	}
}
