// Vault member save (vault-member-save-v1, inventory §6 vault, lane
// L3): a marker capability with no HTTP route or field of its own.
//
// Contract (fork pin):
//
//   - vault-member-save-v1.ts exports only
//     VAULT_MEMBER_SAVE_CAPABILITY = "vault-member-save-v1".
//   - docs/architecture/servers.md (§6 capability table):
//     "No route or field of its own. The host takes a password save on
//     browser-secret-vault-v1 and a request_vault_item or API key card
//     answer from any member, not only from an owner or admin. The
//     item goes to all agents of the host."
//   - Bun announcement gate (team-api-server.ts #servedCapabilities):
//     announced iff the vault service option is present.
//   - Client gate (src/renderer/.../browser-secret-vault.ts): a remote
//     member is blocked with reason "role" only when they cannot
//     administer the server AND the host does not announce
//     vault-member-save-v1.
//
// What this producer is: SaveVaultTypedLoginForMember below is the Go
// spelling of the Bun typed-login save (VaultService.#saveTypedLogin
// over VaultTypedLogin {origin, username, password}), gated by
// VaultMemberSaveAllowed. It creates or updates exactly one login
// through the same internal/vault core (obk1-sealed at rest, never
// plaintext in the store file or the answer) and returns only
// {id, kind, name, created, changed} — no secret ever leaves.
//
// Its wire consumers do not exist in the Go host yet, so the
// capability is deliberately NOT announced here (announce only with
// producer + test, and a producer nobody can reach over the wire is
// not live):
//
//   - browser-secret-vault-v1 (POST /v1/browser-secrets/respond-and-save,
//     inventory browser area L6): needs the pending browser-secret
//     request registry, which the Go host does not have. That lane
//     calls SaveVaultTypedLoginForMember with the peer from
//     Request.Peer and the agentId from the validated body.
//   - request_vault_item / API key card prompt answers (ui-block-vault-v1,
//     inventory L5): needs the pending-prompt producer. Bun's
//     #addEntered forces agent scope to null (shared) and its
//     #saveApiKey answer path is agent-scoped; both ride on that
//     producer and are deferred with it. When they land they call the
//     same gate (VaultMemberSaveAllowed) before touching the vault.
//
// Coordinator line for the announcement: when the respond-and-save
// route lands, flip the def ensured by WithVaultMemberSave to
// announced (one setAnnouncedLocked line inside it, gated on the
// vault being non-nil, mirroring the Bun vault-present gate), and
// update the two capability-list assertions this lane notes in its
// report (admin_test.go / daemon admin_test.go keep vault-import off
// their announced lists until the import wiring lands; the same
// treatment applies here). Until then WithVaultMemberSave only
// ensures the manifest entry exists, unannounced, so the guard keeps
// checking it.
//
// Permission semantics (the gate): on a host WITH this capability,
// any authenticated member may save (owner, admin, or plain member —
// the role no longer matters). The local control socket (empty peer)
// is the owner's socket and may also save. An unidentified remote
// peer (a session with no member id) may not: the bridge only ever
// dispatches authenticated peers with a member id, so the refusal is
// defense in depth, and it is what the gate tests pin. This relaxes
// only the typed-login save; every vault-v1..v4 admin route stays
// admin-only (list, reveal, delete, reset and the direct save route
// are unchanged).
//
// The saved item goes to all agents (no agent scope) unless Bun's
// hidden-collision rule fires: when no login usable by the saving
// agent matches but a login scoped away from that agent does, the new
// login is scoped to the saving agent alone so another agent's private
// login is not leaked host-wide by the shared save. AddedBy is left
// empty here: Bun stamps the agent's name, and the Go vault routes
// never stamp a member/agent name either (the daemon has no agent
// name lookup at this seam); notes start empty, like Bun.
package teamapi

import (
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// VaultMemberSaveCapability is the vault-member-save-v1 capability name.
const VaultMemberSaveCapability = "vault-member-save-v1"

// VaultTypedLoginSave is one typed-login save (VaultTypedLogin in
// vault-items.ts): the origin the user typed the password on, the
// username, and the password. The password is a secret: it is sealed
// by the vault core and never logged, returned, or stored in this
// struct beyond the call.
type VaultTypedLoginSave struct {
	Origin   string
	Username string
	Password string
}

// VaultMemberSaveResult answers a member save with only the item's id,
// kind and display name, plus whether it was created and whether an
// existing password changed (VaultAgentResult & {created, changed}).
type VaultMemberSaveResult struct {
	ID      string
	Kind    vault.Kind
	Name    string
	Created bool
	Changed bool
}

// VaultMemberSaveAllowed reports whether peer may use the member-save
// path on a host that serves vault-member-save-v1: the local socket
// (empty peer), or any identified remote member regardless of role.
// An unidentified remote peer (remote session, no member id) is
// refused. Callers on a host WITHOUT the capability must require
// admin instead (the vault admin routes' Admin gate).
func VaultMemberSaveAllowed(peer PeerContext) bool {
	if !peer.IsRemote() {
		return true
	}
	return peer.MemberID != ""
}

// WithVaultMemberSave ensures the vault-member-save-v1 manifest entry
// exists (unannounced: see the file header for why, and for the one
// line that flips it when the respond-and-save route lands). With no
// vault it is a no-op. It returns the capability names it announced —
// always empty today, kept for symmetry with the other attaches so
// the daemon log line stays meaningful when the flip lands.
func (r *Router) WithVaultMemberSave(v *vault.Vault) []string {
	if v == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(VaultMemberSaveCapability, nil)
	return nil
}

// SaveVaultTypedLoginForMember saves one typed login for peer through
// the vault core, replicating VaultService.#saveTypedLogin:
//
//   - the gate runs first (403 admin_required for an unidentified
//     remote peer — the same code the Admin gate uses, because on a
//     host without the capability only an admin could save at all);
//   - an unparseable origin (vaultWebsite rules) or a username over
//     512 UTF-16 units is a 400; a blank or over-1024 UTF-16 password
//     is a 400;
//   - the username is trimmed, then existing logins usable by agentID
//     (shared, or scoped to it) that match username + scheme +
//     origin (autofill anywhere) are considered: the first with the
//     same login host wins, else the first whose stored password
//     equals the typed one;
//   - an existing login found by host with the same password is a
//     no-op ({created:false, changed:false}); with a different
//     password it is updated in place, keeping website, notes,
//     two-step key and scope ({created:false, changed:true});
//   - otherwise a new login is stored shared (no agent scope) at the
//     typed-login website (the origin for http, the host for https),
//     scoped to agentID alone only under the hidden-collision rule
//     described in the file header ({created:true, changed:true}).
//
// agentID is the agent whose browser produced the login (""
// when the caller has no agent context; the hidden-collision scope
// then refuses with a 400 instead of guessing). The name answered is
// the login title (hostname or raw website) — never a secret.
func SaveVaultTypedLoginForMember(v *vault.Vault, peer PeerContext, agentID string, in VaultTypedLoginSave) (VaultMemberSaveResult, error) {
	if !VaultMemberSaveAllowed(peer) {
		return VaultMemberSaveResult{}, errAdminRequired()
	}
	if v == nil {
		return VaultMemberSaveResult{}, errUnsupported("vault is not available on this host")
	}
	if v.Status() == vault.StatusUnreadable {
		return VaultMemberSaveResult{}, mapVaultErr(vault.ErrUnreadable)
	}
	website, ok := vaultImportWebsite(in.Origin)
	if !ok || utf16Len(in.Username) > vault.TextLimit {
		return VaultMemberSaveResult{}, errInvalid("website is invalid")
	}
	if strings.TrimSpace(in.Password) == "" || utf16Len(in.Password) > vault.PasswordLimit {
		return VaultMemberSaveResult{}, errInvalid("password is required")
	}
	username := strings.TrimSpace(in.Username)

	usableFor := func(item vault.ItemSummary) bool {
		return len(item.Agents) == 0 || vaultMemberScopeContains(item.Agents, agentID)
	}
	matches := func(item vault.ItemSummary) bool {
		return item.Kind == vault.KindLogin &&
			item.Username == username &&
			vaultImportScheme(item.Website) == vaultImportScheme(website) &&
			vaultImportOriginMatches(item.Website, website)
	}
	var existing *vault.ItemSummary
	var passwordMatch *vault.ItemSummary
	hidden := false
	for _, item := range v.State().Items {
		if item.Kind != vault.KindLogin || !matches(item) {
			continue
		}
		candidate := item
		if usableFor(item) {
			if vaultImportLoginHost(item.Website) == vaultImportLoginHost(website) && existing == nil {
				existing = &candidate
			}
			if passwordMatch == nil {
				if stored, err := v.Reveal(item.ID, vault.FieldPassword); err == nil && vaultSecretEqual(stored, in.Password) {
					passwordMatch = &candidate
				}
			}
		} else {
			hidden = true
		}
	}
	if existing == nil {
		existing = passwordMatch
	}
	if existing != nil {
		// Bun: the same password is a no-op answer; a different one
		// updates the stored login in place.
		if stored, err := v.Reveal(existing.ID, vault.FieldPassword); err == nil && vaultSecretEqual(stored, in.Password) {
			return VaultMemberSaveResult{
				ID: existing.ID, Kind: vault.KindLogin,
				Name: vaultImportLoginTitle(existing.Website),
			}, nil
		}
		id := existing.ID
		password := in.Password
		if _, err := v.Save(vault.SaveInput{
			Kind:     vault.KindLogin,
			ID:       &id,
			AddedBy:  existing.AddedBy,
			Website:  existing.Website,
			Username: existing.Username,
			Notes:    existing.Notes,
			Password: &password,
		}); err != nil {
			return VaultMemberSaveResult{}, mapVaultErr(err)
		}
		res := VaultMemberSaveResult{
			ID: existing.ID, Kind: vault.KindLogin,
			Name: vaultImportLoginTitle(existing.Website), Changed: true,
		}
		return res, nil
	}
	if hidden && agentID == "" {
		return VaultMemberSaveResult{}, errInvalid("agentId is required")
	}
	storedWebsite := vaultTypedLoginWebsite(website)
	before := map[string]bool{}
	for _, item := range v.State().Items {
		before[item.ID] = true
	}
	password := in.Password
	in2 := vault.SaveInput{
		Kind:     vault.KindLogin,
		Website:  storedWebsite,
		Username: username,
		Password: &password,
	}
	if hidden {
		in2.Agents = []string{agentID}
	}
	state, err := v.Save(in2)
	if err != nil {
		return VaultMemberSaveResult{}, mapVaultErr(err)
	}
	for _, item := range state.Items {
		if item.Kind == vault.KindLogin && !before[item.ID] {
			res := VaultMemberSaveResult{
				ID: item.ID, Kind: vault.KindLogin,
				Name:    vaultImportLoginTitle(item.Website),
				Created: true, Changed: true,
			}
			return res, nil
		}
	}
	// Unreachable with the current core (Save answers the state
	// including the item it appended).
	return VaultMemberSaveResult{}, errUnsupported("vault save did not persist the login")
}

// vaultMemberScopeContains reports whether agents scopes item to
// agentID (vaultItemAllows in ipc-vault.ts).
func vaultMemberScopeContains(agents []string, agentID string) bool {
	for _, id := range agents {
		if id == agentID {
			return true
		}
	}
	return false
}

// vaultTypedLoginWebsite is typedLoginWebsite: an http origin keeps
// its scheme+host, an https website collapses to its host.
func vaultTypedLoginWebsite(website string) string {
	parsed := vaultImportURL(website)
	if parsed == nil {
		return website
	}
	if strings.EqualFold(parsed.Scheme, "http") {
		return parsed.Scheme + "://" + parsed.Host
	}
	return parsed.Host
}

// vaultImportOriginMatches mirrors websiteMatchesOrigin with
// autofill "anywhere" (password-vault.ts), with one documented
// divergence: Bun compares registrable domains via tldts
// (getDomain, allowPrivateDomains); the Go stdlib has no public
// suffix list in this module's direct dependencies, so
// vaultRegistrableDomain approximates it (last two labels, three for
// the common two-level suffixes). The approximation only widens the
// "same site family" match used to pick which existing login a typed
// password updates; exact-host matches are unaffected. Import dedup
// does not use this helper (it compares hostnames exactly, like Bun).
func vaultImportOriginMatches(savedWebsite, pageWebsite string) bool {
	saved := vaultImportURL(savedWebsite)
	page := vaultImportURL(pageWebsite)
	if saved == nil || page == nil {
		return false
	}
	savedScheme := strings.ToLower(saved.Scheme)
	pageScheme := strings.ToLower(page.Scheme)
	if pageScheme == "http" {
		return savedScheme == "http" && strings.EqualFold(page.Host, saved.Host)
	}
	if pageScheme != "https" {
		return false
	}
	if savedScheme == "http" {
		return strings.EqualFold(page.Hostname(), saved.Hostname())
	}
	if strings.EqualFold(page.Hostname(), saved.Hostname()) {
		return true
	}
	savedDomain := vaultRegistrableDomain(saved.Hostname())
	return savedDomain != "" && savedDomain == vaultRegistrableDomain(page.Hostname())
}

var vaultTwoLevelSuffixes = map[string]bool{
	"co.uk": true, "org.uk": true, "ac.uk": true, "gov.uk": true,
	"com.br": true, "org.br": true, "net.br": true,
	"com.au": true, "net.au": true, "org.au": true,
	"co.jp": true, "or.jp": true, "ne.jp": true,
	"com.cn": true, "net.cn": true, "org.cn": true,
	"co.nz": true, "org.nz": true,
	"co.kr": true, "or.kr": true,
	"com.tw": true, "com.hk": true, "com.sg": true, "com.mx": true,
	"co.in": true, "com.pl": true, "co.za": true,
}

// vaultRegistrableDomain approximates tldts getDomain: the last two
// labels, or three when the last two form a known two-level public
// suffix. A bare suffix or single label has no registrable domain.
func vaultRegistrableDomain(hostname string) string {
	host := strings.ToLower(hostname)
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return ""
	}
	if len(labels) >= 3 && vaultTwoLevelSuffixes[labels[len(labels)-2]+"."+labels[len(labels)-1]] {
		return strings.Join(labels[len(labels)-3:], ".")
	}
	return strings.Join(labels[len(labels)-2:], ".")
}
