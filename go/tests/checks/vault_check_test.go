// Check: Vault (#13) — hermetic proof of the local vault + password-manager
// connectors.
//
// Mirrors packages/server-headless/scripts/vault-check.ts (fork, pin
// e65d5921e7): the local vault saves a login and reads it back (list summary
// + reveal) through the real service over the obk1-encrypted store, the
// on-disk file must not contain the secret in plaintext, Bitwarden /
// 1Password / ProtonPass answer with an honest disconnected status when no
// CLI/account is present (never an error), and a fresh service over the same
// userData reveals the same secret after a restart. The secret is compared
// in memory and never printed.
//
// ASSUMED INTERFACE (package internal/vault — does not exist yet at this
// base; written by a parallel lane — the coordinator adjusts this check at
// merge time if the real API differs):
//
//	const Capability = "vault-v1" // primary; the full Bun set is vault-v1..v4,
//	  // vault-import-v1, password-managers-v1, bitwarden-connector-v1,
//	  // onepassword-connector-v1 (route gating, not asserted here)
//
//	type Item struct { ID, Kind, Website, Username, Notes string }
//	type ManagerStatus struct { Manager, State string } // State: "disconnected" | "connected" | ...
//
//	func NewService(storePath, keyPath string) (*Service, error)
//	  // Creates/loads the obk1 cipher from keyPath (store.EnsureCipher)
//	  // and prepares the sealed JSON store at storePath.
//	func (s *Service) Load(ctx context.Context) error
//	func (s *Service) Status(ctx context.Context) (string, error) // "ready" when loaded
//	func (s *Service) Save(ctx context.Context, item Item, password string) (Item, error)
//	func (s *Service) List(ctx context.Context) ([]Item, error) // summaries, no passwords
//	func (s *Service) Reveal(ctx context.Context, id, field string) (string, error)
//
//	func ManagerStatus(ctx context.Context, name string) (ManagerStatus, error)
//	func ListManagers(ctx context.Context) ([]ManagerStatus, error)
//
// The HTTP half of the Bun check (vault routes 200 with capability / 400
// vaultUnsupported without, over loopback) is NOT covered here — the P3
// routes are not wired yet; route gating belongs to the remote-e2e /
// integration gate.
package checks_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

func TestCheckVault(t *testing.T) {
	ctx := context.Background()
	work := newScratchDir(t)
	storePath := filepath.Join(work, "openbot-vault-v1.json")
	keyPath := filepath.Join(work, "secret-storage.key")
	secret := "vault-check-secret-" + randomToken(t, 16)

	svc, err := vault.NewService(storePath, keyPath)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.Load(ctx); err != nil {
		t.Fatalf("Service.Load: %v", err)
	}

	t.Run("vault status ready", func(t *testing.T) {
		status, err := svc.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status != "ready" {
			t.Fatalf("vault status = %q, want %q", status, "ready")
		}
	})

	t.Run("capability name", func(t *testing.T) {
		if vault.Capability != "vault-v1" {
			t.Fatalf("vault.Capability = %q, want %q", vault.Capability, "vault-v1")
		}
	})

	// Vault save. This is setup for the reveal/restart subtests, so it runs
	// in the parent body: a failure here stops the whole test with a clear
	// message instead of cascading confusing failures into the subtests.
	saved, err := svc.Save(ctx, vault.Item{
		Kind:     "login",
		Website:  "https://vault-check.example.test",
		Username: "vault-check-user",
		Notes:    "hermetic round-trip",
	}, secret)
	if err != nil {
		t.Fatalf("vault save login (Save): %v", err)
	}
	if saved.ID == "" {
		t.Fatalf("saved item has empty id")
	}

	t.Run("vault file has no plaintext secret", func(t *testing.T) {
		data, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatalf("read vault file: %v", err)
		}
		if strings.Contains(string(data), secret) {
			t.Fatalf("vault file contains the secret in plaintext (must be encrypted at rest)")
		}
	})

	t.Run("vault reveal round-trips", func(t *testing.T) {
		revealed, err := svc.Reveal(ctx, saved.ID, "password")
		if err != nil {
			t.Fatalf("Reveal: %v", err)
		}
		if revealed != secret {
			t.Fatalf("revealed password does not match the saved secret")
		}
	})

	t.Run("bitwarden status without CLI/account", func(t *testing.T) {
		status, err := vault.ManagerStatus(ctx, "bitwarden")
		if err != nil {
			t.Fatalf("ManagerStatus(bitwarden): %v (want an honest status, never an error)", err)
		}
		if status.State != "disconnected" {
			t.Fatalf("bitwarden state = %q, want %q", status.State, "disconnected")
		}
	})

	t.Run("1password status without CLI/account", func(t *testing.T) {
		status, err := vault.ManagerStatus(ctx, "1password")
		if err != nil {
			t.Fatalf("ManagerStatus(1password): %v (want an honest status, never an error)", err)
		}
		if status.State != "disconnected" {
			t.Fatalf("1password state = %q, want %q", status.State, "disconnected")
		}
	})

	t.Run("password-managers list without account", func(t *testing.T) {
		managers, err := vault.ListManagers(ctx)
		if err != nil {
			t.Fatalf("ListManagers: %v (want an honest list, never an error)", err)
		}
		var proton *vault.ManagerStatus
		for i := range managers {
			if managers[i].Manager == "protonpass" {
				proton = &managers[i]
			}
		}
		if proton == nil {
			t.Fatalf("password-managers list (%d) has no protonpass entry", len(managers))
		}
		if proton.State == "connected" {
			t.Fatalf("protonpass state = %q, want anything but connected (no account present)", proton.State)
		}
	})

	t.Run("vault survives restart (fresh instance reveals)", func(t *testing.T) {
		fresh, err := vault.NewService(storePath, keyPath)
		if err != nil {
			t.Fatalf("NewService (fresh instance): %v", err)
		}
		if err := fresh.Load(ctx); err != nil {
			t.Fatalf("fresh Service.Load: %v", err)
		}
		status, err := fresh.Status(ctx)
		if err != nil {
			t.Fatalf("fresh Status: %v", err)
		}
		if status != "ready" {
			t.Fatalf("fresh vault status = %q, want %q", status, "ready")
		}
		listed, err := fresh.List(ctx)
		if err != nil {
			t.Fatalf("fresh List: %v", err)
		}
		found := false
		for _, item := range listed {
			if item.ID == saved.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("fresh vault list (%d items) does not contain %q", len(listed), saved.ID)
		}
		revealed, err := fresh.Reveal(ctx, saved.ID, "password")
		if err != nil {
			t.Fatalf("fresh Reveal: %v", err)
		}
		if revealed != secret {
			t.Fatalf("fresh instance revealed a different secret (restart round-trip broken)")
		}
	})
}
