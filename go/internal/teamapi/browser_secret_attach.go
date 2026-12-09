package teamapi

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Vault-saver adapter and router attach for the browser-secret
// pending registry (browser_secret_registry.go).
//
// Announcement gate mirrors Bun #servedCapabilities: the
// browser-secret-vault-v1 capability is served only when the vault
// option is present. Here the vault-backed producer is the
// registry plus its saver, so WithBrowserSecretVaultRegistry
// announces (through the existing WithBrowserTailCapabilities
// seam replacement) only when the registry is non-nil AND carries
// a real saver. A registry without a saver still answers Respond
// correctly (Bun's no-vault note on a typed save), but attaching it
// as the seam would announce a vault surface that cannot save —
// so the attach refuses and the honest-empty 409 handler plus the
// unannounced capability stand, exactly as before this lane.

// browserSecretVaultSaverAdapter adapts the vault core's member
// save (SaveVaultTypedLoginForMember, vault_import_member_save.go)
// to BrowserSecretVaultSaver. The password never leaves this call
// except into the sealed vault core.
type browserSecretVaultSaverAdapter struct {
	v *vault.Vault
}

var _ BrowserSecretVaultSaver = (*browserSecretVaultSaverAdapter)(nil)

// BrowserSecretVaultSaverFor returns the vault-core saver for v,
// or a nil interface when v is nil (typed-nil hygiene: callers can
// test the result with == nil).
func BrowserSecretVaultSaverFor(v *vault.Vault) BrowserSecretVaultSaver {
	if v == nil {
		return nil
	}
	return &browserSecretVaultSaverAdapter{v: v}
}

func (a *browserSecretVaultSaverAdapter) SaveTypedLogin(ctx context.Context, in BrowserSecretTypedLoginSave) (BrowserSecretVaultSaveResult, error) {
	if a == nil || a.v == nil {
		return BrowserSecretVaultSaveResult{}, errUnsupported("vault is not available on this host")
	}
	if err := ctx.Err(); err != nil {
		return BrowserSecretVaultSaveResult{}, err
	}
	res, err := SaveVaultTypedLoginForMember(a.v, in.Peer, in.AgentID, VaultTypedLoginSave{
		Origin:   in.Origin,
		Username: in.Username,
		Password: in.Password,
	})
	if err != nil {
		return BrowserSecretVaultSaveResult{}, err
	}
	return BrowserSecretVaultSaveResult{
		ID:      res.ID,
		Name:    res.Name,
		Created: res.Created,
		Changed: res.Changed,
	}, nil
}

// NewBrowserSecretRegistryWithVault builds a registry whose typed
// saves go to v through the member-save gate. A nil v leaves the
// registry saver-less (Respond still works; the capability must
// not announce). An explicit opts.VaultSaver wins over v.
func NewBrowserSecretRegistryWithVault(v *vault.Vault, opts BrowserSecretRegistryOptions) *BrowserSecretRegistry {
	if opts.VaultSaver == nil {
		opts.VaultSaver = BrowserSecretVaultSaverFor(v)
	}
	return NewBrowserSecretRegistry(opts)
}

// WithBrowserSecretVaultRegistry attaches reg as the
// browser-secret-vault-v1 producer and announces the capability —
// only when reg is live and vault-backed (see the header). It is a
// thin gate over WithBrowserTailCapabilities, which owns the route
// replacement, the handoff->vault claim order, the forced-submit
// validation and the 409 mapping. Call it once at startup AFTER
// WithBrowserEmpty and BEFORE any WithBrowserTailCapabilities call
// that carries the remote-chat-content store: a later tail call
// without SecretVault leaves the secret handler and announcement
// untouched, but a later tail call is what installs the store
// handler — reversing the order would reinstall the nil-store
// remote-chat handler over it. The single-call alternative is to
// pass SecretVault: reg in that same tail call, gated on a non-nil
// vault (see the coordinator lines in
// docs/lanes/browser_secret.md). It returns the capability names
// announced (nil when gated off).
func (r *Router) WithBrowserSecretVaultRegistry(reg *BrowserSecretRegistry) []string {
	if reg == nil || !reg.HasVaultSaver() {
		return nil
	}
	return r.WithBrowserTailCapabilities(BrowserTailOptions{SecretVault: reg})
}
