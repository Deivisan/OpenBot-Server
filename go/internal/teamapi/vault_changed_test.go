package teamapi

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// vaultChangedRecorder is a fake vault.ChangedHook recording how
// many times the teamapi notify helpers fired the seam and the last
// state they delivered.
type vaultChangedRecorder struct {
	calls int
	state vault.State
}

func (r *vaultChangedRecorder) hook() vault.ChangedHook {
	return func(s vault.State) {
		r.calls++
		r.state = s
	}
}

func vaultChangedFixture(t *testing.T) (*vault.Vault, *vaultChangedRecorder) {
	t.Helper()
	v, _ := vaultMemberFixture(t)
	rec := &vaultChangedRecorder{}
	v.OnChanged(rec.hook())
	return v, rec
}

func TestNotifyVaultChangedHelpers(t *testing.T) {
	v, rec := vaultChangedFixture(t)

	notifyVaultChanged(v)
	if rec.calls != 1 {
		t.Fatalf("after notifyVaultChanged: %d calls, want 1", rec.calls)
	}

	// Import gate: Bun runs one `#change` for the whole file, so a
	// multi-row import fires exactly once, and an import that
	// imported nothing (all rows skipped) fires zero times.
	notifyVaultImported(v, 0)
	if rec.calls != 1 {
		t.Fatalf("after notifyVaultImported(0): %d calls, want 1 (no-op import must not fire)", rec.calls)
	}
	notifyVaultImported(v, 7)
	if rec.calls != 2 {
		t.Fatalf("after notifyVaultImported(7): %d calls, want 2 (exactly one emit per import)", rec.calls)
	}
	notifyVaultImported(v, -1)
	if rec.calls != 2 {
		t.Fatalf("after notifyVaultImported(-1): %d calls, want 2", rec.calls)
	}

	// Member-save gate: only a Changed result fires.
	notifyVaultMemberSaved(v, VaultMemberSaveResult{ID: "x", Created: false, Changed: false})
	if rec.calls != 2 {
		t.Fatalf("after no-op member result: %d calls, want 2", rec.calls)
	}
	notifyVaultMemberSaved(v, VaultMemberSaveResult{ID: "x", Created: true, Changed: true})
	if rec.calls != 3 {
		t.Fatalf("after changed member result: %d calls, want 3", rec.calls)
	}

	// Nil vaults are no-ops, never panics.
	notifyVaultChanged(nil)
	notifyVaultImported(nil, 3)
	notifyVaultMemberSaved(nil, VaultMemberSaveResult{Changed: true})
}

// TestVaultChangedMemberSaveSemantics drives the real member-save
// producer and applies the helper the way the wired call sites
// will: create and password-update fire once each, the
// same-password no-op (Bun returns the record unchanged) fires
// never.
func TestVaultChangedMemberSaveSemantics(t *testing.T) {
	v, rec := vaultChangedFixture(t)
	peer := vaultMemberTestPeer()

	first, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com", Username: "ada", Password: "fake-member-pw-1",
	})
	if err != nil || !first.Created || !first.Changed {
		t.Fatalf("first save = created:%v changed:%v err=%v", first.Created, first.Changed, err)
	}
	notifyVaultMemberSaved(v, first)
	if rec.calls != 1 {
		t.Fatalf("after create: %d calls, want 1", rec.calls)
	}
	if len(rec.state.Items) != 1 {
		t.Fatalf("hook state after create has %d items, want 1", len(rec.state.Items))
	}

	again, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com/account", Username: "ada", Password: "fake-member-pw-1",
	})
	if err != nil {
		t.Fatalf("no-op save: %v", err)
	}
	if again.Created || again.Changed {
		t.Fatalf("no-op save = created:%v changed:%v, want false/false", again.Created, again.Changed)
	}
	notifyVaultMemberSaved(v, again)
	if rec.calls != 1 {
		t.Fatalf("after same-password no-op: %d calls, want 1 (no-op must not fire)", rec.calls)
	}

	updated, err := SaveVaultTypedLoginForMember(v, peer, "a1", VaultTypedLoginSave{
		Origin: "https://example.com", Username: "ada", Password: "fake-member-pw-2",
	})
	if err != nil || updated.Created || !updated.Changed {
		t.Fatalf("update save = created:%v changed:%v err=%v", updated.Created, updated.Changed, err)
	}
	notifyVaultMemberSaved(v, updated)
	if rec.calls != 2 {
		t.Fatalf("after password update: %d calls, want 2", rec.calls)
	}
}
