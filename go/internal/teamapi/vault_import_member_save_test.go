package teamapi

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// vaultMemberTestPeer is an identified plain member (the role the
// capability exists for): not an admin, still allowed to save.
func vaultMemberTestPeer() PeerContext {
	return PeerContext{SessionID: "s-member", MemberID: "member-1", Role: RoleMember}
}

func vaultMemberErrStatus(t *testing.T, err error) int {
	t.Helper()
	var rpcErr *Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error = %v, want a teamapi *Error", err)
	}
	return rpcErr.Status
}

func vaultMemberFixture(t *testing.T) (*vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	return v, dir
}

func TestVaultMemberSaveAllowedGate(t *testing.T) {
	cases := []struct {
		name string
		peer PeerContext
		want bool
	}{
		{"local socket", PeerContext{}, true},
		{"owner", PeerContext{SessionID: "s", MemberID: "m", Role: RoleOwner}, true},
		{"admin", PeerContext{SessionID: "s", MemberID: "m", Role: RoleAdmin}, true},
		{"plain member", PeerContext{SessionID: "s", MemberID: "m", Role: RoleMember}, true},
		{"member id without session", PeerContext{MemberID: "m", Role: RoleMember}, true},
		{"unknown role, identified member", PeerContext{SessionID: "s", MemberID: "m"}, true},
		{"unidentified remote session", PeerContext{SessionID: "s"}, false},
	}
	for _, tc := range cases {
		if got := VaultMemberSaveAllowed(tc.peer); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestVaultMemberSaveTypedLoginRoundTrip(t *testing.T) {
	v, dir := vaultMemberFixture(t)

	res, err := SaveVaultTypedLoginForMember(v, vaultMemberTestPeer(), "a1", VaultTypedLoginSave{
		Origin:   "https://example.com/login?next=/home",
		Username: "  ada  ",
		Password: "fake-member-pw-1",
	})
	if err != nil {
		t.Fatalf("member save: %v", err)
	}
	if !res.Created || !res.Changed || res.Kind != vault.KindLogin || res.Name != "example.com" || res.ID == "" {
		t.Fatalf("member save result = created:%v changed:%v kind:%q name:%q, want created login named by host", res.Created, res.Changed, res.Kind, res.Name)
	}
	items := v.State().Items
	if len(items) != 1 {
		t.Fatalf("vault items = %d, want 1", len(items))
	}
	item := items[0]
	// https typed logins store the host; the item is shared with all
	// agents (no scope), per the capability contract.
	if item.Website != "example.com" || item.Username != "ada" || !item.HasPassword {
		t.Fatalf("stored login summary wrong: website=%q username=%q hasPassword=%v", item.Website, item.Username, item.HasPassword)
	}
	if len(item.Agents) != 0 {
		t.Fatalf("member-saved login scope = %v, want shared (no agents)", item.Agents)
	}
	if !vaultImportRevealEquals(v, item.ID, "fake-member-pw-1") {
		t.Fatalf("member password did not round-trip")
	}
	blob, err := os.ReadFile(v.StorePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "fake-member-pw-1") {
		t.Fatalf("vault store file contains a plaintext secret")
	}
	reopened, err := vault.New(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !vaultImportRevealEquals(reopened, item.ID, "fake-member-pw-1") {
		t.Fatalf("member password did not survive reopen")
	}
}

func TestVaultMemberSaveDeniedAndUnavailable(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	in := VaultTypedLoginSave{Origin: "https://example.com", Username: "ada", Password: "fake-denied-pw"}

	// An unidentified remote peer is refused before anything saves.
	_, err := SaveVaultTypedLoginForMember(v, PeerContext{SessionID: "s-anon"}, "a1", in)
	if err == nil || vaultMemberErrStatus(t, err) != 403 {
		t.Fatalf("unidentified remote err status = %v, want 403", err)
	}
	if got := len(v.State().Items); got != 0 {
		t.Fatalf("denied save stored %d items, want 0", got)
	}
	// No vault at all: honest 400 unsupported.
	_, err = SaveVaultTypedLoginForMember(nil, vaultMemberTestPeer(), "a1", in)
	if err == nil || vaultMemberErrStatus(t, err) != 400 {
		t.Fatalf("nil vault err status = %v, want 400", err)
	}
	// Unreadable vault: honest 400, nothing saved.
	dir := t.TempDir()
	broken, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	if err := os.WriteFile(broken.StorePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := vault.New(dir)
	if err != nil {
		t.Fatalf("reopen corrupt: %v", err)
	}
	_, err = SaveVaultTypedLoginForMember(reopened, vaultMemberTestPeer(), "a1", in)
	if err == nil || vaultMemberErrStatus(t, err) != 400 {
		t.Fatalf("unreadable vault err status = %v, want 400", err)
	}
}

func TestVaultMemberSaveUpdateNoopAndScheme(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	peer := vaultMemberTestPeer()

	first, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com", Username: "ada", Password: "fake-member-pw-1",
	})
	if err != nil || !first.Created {
		t.Fatalf("first save created=%v err=%v", first.Created, err)
	}
	// Same host, same username, same password: Bun answers a no-op.
	again, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com/account", Username: "ada", Password: "fake-member-pw-1",
	})
	if err != nil {
		t.Fatalf("no-op save: %v", err)
	}
	if again.Created || again.Changed || again.ID != first.ID {
		t.Fatalf("no-op save = created:%v changed:%v sameID:%v, want false/false/true", again.Created, again.Changed, again.ID == first.ID)
	}
	if got := len(v.State().Items); got != 1 {
		t.Fatalf("items after no-op = %d, want 1", got)
	}
	// Same host, different password: update in place.
	updated, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com", Username: "ada", Password: "fake-member-pw-2",
	})
	if err != nil {
		t.Fatalf("update save: %v", err)
	}
	if updated.Created || !updated.Changed || updated.ID != first.ID {
		t.Fatalf("update save = created:%v changed:%v sameID:%v, want false/true/true", updated.Created, updated.Changed, updated.ID == first.ID)
	}
	if !vaultImportRevealEquals(v, first.ID, "fake-member-pw-2") {
		t.Fatalf("updated password did not round-trip")
	}
	// http is a different scheme: a new login, stored with its origin.
	httpSave, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "http://example.com/login", Username: "ada", Password: "fake-member-pw-3",
	})
	if err != nil {
		t.Fatalf("http save: %v", err)
	}
	if !httpSave.Created || len(v.State().Items) != 2 {
		t.Fatalf("http save created=%v items=%d, want true/2", httpSave.Created, len(v.State().Items))
	}
	for _, item := range v.State().Items {
		if item.ID == httpSave.ID && item.Website != "http://example.com" {
			t.Fatalf("http stored website = %q, want the http origin", item.Website)
		}
	}
}

func TestVaultMemberSaveSubdomainMatching(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	peer := vaultMemberTestPeer()
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Website: "https://example.com", Username: "ada",
		Password: strPtrForImportTest("fake-seed-pw-1"),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Same password from a subdomain: usable (same registrable
	// domain) and the password match picks the stored login: no-op.
	res, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://app.example.com", Username: "ada", Password: "fake-seed-pw-1",
	})
	if err != nil {
		t.Fatalf("subdomain same-password save: %v", err)
	}
	if res.Created || res.Changed || len(v.State().Items) != 1 {
		t.Fatalf("subdomain same-password = created:%v changed:%v items:%d, want false/false/1", res.Created, res.Changed, len(v.State().Items))
	}
	// Different password from a subdomain: Bun's existing pick needs
	// the same host or the same password, so a new login is created.
	res, err = SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://app.example.com", Username: "ada", Password: "fake-sub-pw-2",
	})
	if err != nil {
		t.Fatalf("subdomain new-password save: %v", err)
	}
	if !res.Created || len(v.State().Items) != 2 {
		t.Fatalf("subdomain new-password = created:%v items:%d, want true/2", res.Created, len(v.State().Items))
	}
}

func TestVaultMemberSaveHiddenScope(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	peer := vaultMemberTestPeer()
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Website: "https://shared.example", Username: "ada",
		Agents: []string{"other-agent"}, Password: strPtrForImportTest("fake-other-pw-1"),
	}); err != nil {
		t.Fatalf("seed scoped: %v", err)
	}

	// The matching login is scoped away from a1: the member's new
	// login is scoped to a1 alone instead of becoming host-wide.
	res, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://shared.example", Username: "ada", Password: "fake-hidden-pw-1",
	})
	if err != nil {
		t.Fatalf("hidden save: %v", err)
	}
	if !res.Created {
		t.Fatalf("hidden save created = false, want true")
	}
	for _, item := range v.State().Items {
		if item.ID == res.ID {
			if len(item.Agents) != 1 || item.Agents[0] != "a1" {
				t.Fatalf("hidden-scoped login agents = %v, want [a1]", item.Agents)
			}
		}
	}
	// Without an agent id the hidden scope cannot be decided: refuse.
	before := len(v.State().Items)
	_, err = SaveVaultTypedLoginForMember(v, peer, "", VaultTypedLoginSave{
		Origin: "https://shared.example", Username: "ada", Password: "fake-hidden-pw-2",
	})
	if err == nil || vaultMemberErrStatus(t, err) != 400 {
		t.Fatalf("hidden save without agent err = %v, want 400", err)
	}
	if got := len(v.State().Items); got != before {
		t.Fatalf("refused hidden save stored items: %d -> %d", before, got)
	}
}

func TestVaultMemberSaveInvalidInputs(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	peer := vaultMemberTestPeer()
	cases := []struct {
		name string
		in   VaultTypedLoginSave
	}{
		{"empty origin", VaultTypedLoginSave{Origin: "", Username: "ada", Password: "fake-pw"}},
		{"non-web origin", VaultTypedLoginSave{Origin: "ftp://example.com", Username: "ada", Password: "fake-pw"}},
		{"userinfo origin", VaultTypedLoginSave{Origin: "https://user:fake-pw@example.com", Username: "ada", Password: "fake-pw"}},
		// 257 astral runes = 514 UTF-16 units > 512 (rune counting
		// would wrongly accept): the limit is UTF-16 aware.
		{"username over UTF-16 limit", VaultTypedLoginSave{Origin: "https://example.com", Username: strings.Repeat("\U0001F600", 257), Password: "fake-pw"}},
		{"blank password", VaultTypedLoginSave{Origin: "https://example.com", Username: "ada", Password: "   "}},
		{"password over limit", VaultTypedLoginSave{Origin: "https://example.com", Username: "ada", Password: strings.Repeat("p", 1025)}},
	}
	for _, tc := range cases {
		_, err := SaveVaultTypedLoginForMember(v, peer, "a1", tc.in)
		if err == nil {
			t.Errorf("%s: saved without error, want 400", tc.name)
			continue
		}
		if status := vaultMemberErrStatus(t, err); status != 400 {
			t.Errorf("%s: status = %d, want 400", tc.name, status)
		}
	}
	if got := len(v.State().Items); got != 0 {
		t.Fatalf("invalid member saves stored %d items, want 0", got)
	}
}

func TestWithVaultMemberSaveEnsuresDefUnannounced(t *testing.T) {
	v, _ := vaultMemberFixture(t)
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithVaultMemberSave(v)
	if len(announced) != 0 {
		t.Fatalf("WithVaultMemberSave announced = %v, want none until a wire consumer lands", announced)
	}
	if hostCapabilityAnnounced(router, VaultMemberSaveCapability) {
		t.Fatalf("%s announced before any route can reach the producer", VaultMemberSaveCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if announced := router.WithVaultMemberSave(nil); len(announced) != 0 {
		t.Fatalf("WithVaultMemberSave(nil) announced = %v, want none", announced)
	}
}
