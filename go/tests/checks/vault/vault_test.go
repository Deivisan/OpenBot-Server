package vaultcheck

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// strptr returns a pointer to s (SaveInput secret fields).
func strptr(s string) *string { return &s }

// newVault opens a fresh Vault on a scratch dir.
func newVault(t *testing.T) (*vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	if v.Status() != vault.StatusReady {
		t.Fatalf("new vault status = %q, want ready", v.Status())
	}
	return v, dir
}

// saveLogin saves a login item and returns its id (the new item is
// appended last).
func saveLogin(t *testing.T, v *vault.Vault) string {
	t.Helper()
	state, err := v.Save(vault.SaveInput{
		Kind:       vault.KindLogin,
		Website:    "example.com",
		Username:   "deivi",
		Notes:      "Test login.",
		Password:   strptr("s3cr3t-p4ss"),
		TwoStepKey: strptr("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"),
	})
	if err != nil {
		t.Fatalf("Save login: %v", err)
	}
	if len(state.Items) == 0 {
		t.Fatalf("Save login items = 0, want at least 1")
	}
	return state.Items[len(state.Items)-1].ID
}

func TestCheckVaultLoginCRUD(t *testing.T) {
	v, _ := newVault(t)

	// A fresh vault is ready and empty (never null items).
	state := v.State()
	if state.Status != vault.StatusReady {
		t.Fatalf("State status = %q, want ready", state.Status)
	}
	if state.Items == nil || len(state.Items) != 0 {
		t.Fatalf("State items = %v, want empty non-nil", state.Items)
	}

	id := saveLogin(t, v)

	// The summary carries no secret: has* flags only, and the wire
	// JSON never contains the password.
	state = v.State()
	item := state.Items[0]
	if item.Kind != vault.KindLogin || item.Website != "example.com" || item.Username != "deivi" {
		t.Fatalf("login summary = %+v", item)
	}
	if !item.HasPassword || !item.HasTwoStep {
		t.Fatalf("login summary hasPassword/hasTwoStep = %v/%v, want true/true", item.HasPassword, item.HasTwoStep)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if strings.Contains(string(raw), "s3cr3t-p4ss") {
		t.Fatalf("state JSON leaks the password: %s", raw)
	}

	// Reveal round-trips the sealed secret.
	secret, err := v.Reveal(id, vault.FieldPassword)
	if err != nil {
		t.Fatalf("Reveal password: %v", err)
	}
	if secret != "s3cr3t-p4ss" {
		t.Fatalf("Reveal password = %q, want s3cr3t-p4ss", secret)
	}

	// Update with a nil password pointer keeps the secret; other
	// fields change.
	idPtr := id
	state, err = v.Save(vault.SaveInput{
		Kind: vault.KindLogin, ID: &idPtr,
		Website: "example.org", Username: "deivi", Notes: "Updated.",
	})
	if err != nil {
		t.Fatalf("Save update keeping password: %v", err)
	}
	if state.Items[0].Website != "example.org" || !state.Items[0].HasPassword {
		t.Fatalf("update kept password = %+v", state.Items[0])
	}
	if secret, err := v.Reveal(id, vault.FieldPassword); err != nil || secret != "s3cr3t-p4ss" {
		t.Fatalf("Reveal after update = %q, %v", secret, err)
	}

	// An empty-string password clears the secret.
	state, err = v.Save(vault.SaveInput{
		Kind: vault.KindLogin, ID: &idPtr,
		Website: "example.org", Username: "deivi", Password: strptr(""),
	})
	if err != nil {
		t.Fatalf("Save update clearing password: %v", err)
	}
	if state.Items[0].HasPassword {
		t.Fatalf("clearing password kept hasPassword")
	}
	if _, err := v.Reveal(id, vault.FieldPassword); !errors.Is(err, vault.ErrNoSecret) {
		t.Fatalf("Reveal cleared password = %v, want ErrNoSecret", err)
	}

	// A kind mismatch on update refuses, and the item is untouched.
	if _, err := v.Save(vault.SaveInput{Kind: vault.KindCard, ID: &idPtr, ExpMonth: 1}); err == nil {
		t.Fatalf("Save kind mismatch: no error")
	} else if !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save kind mismatch = %v, want ErrValidation", err)
	}

	// Delete removes the item; deleting again is not found.
	state, err = v.Delete(id)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(state.Items) != 0 {
		t.Fatalf("Delete items = %d, want 0", len(state.Items))
	}
	if _, err := v.Delete(id); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("Delete again = %v, want ErrNotFound", err)
	}
	if _, err := v.Reveal(id, vault.FieldPassword); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("Reveal deleted = %v, want ErrNotFound", err)
	}
	// Updating an unknown id is not found.
	unknown := "deadbeef"
	if _, err := v.Save(vault.SaveInput{Kind: vault.KindLogin, ID: &unknown}); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("Save unknown id = %v, want ErrNotFound", err)
	}
}

func TestCheckVaultCardContactAPIKey(t *testing.T) {
	v, _ := newVault(t)

	t.Run("card", func(t *testing.T) {
		state, err := v.Save(vault.SaveInput{
			Kind: vault.KindCard, ContactFields: vault.ContactFields{Label: "Main card"}, NameOnCard: "Deivi Santana",
			ExpMonth: 12, ExpYear: 2030, Number: strptr("4111111111111111"),
			SecurityCode: strptr("123"), FillSites: []string{"example.com"},
		})
		if err != nil {
			t.Fatalf("Save card: %v", err)
		}
		item := state.Items[0]
		if item.Brand == nil || *item.Brand != "visa" {
			t.Fatalf("card brand = %v, want visa", item.Brand)
		}
		if item.Last4 != "1111" || item.ExpMonth != 12 || item.ExpYear != 2030 {
			t.Fatalf("card summary = %+v", item)
		}
		if len(item.FillSites) != 1 || item.FillSites[0] != "example.com" {
			t.Fatalf("card fillSites = %v", item.FillSites)
		}
		id := item.ID
		if number, err := v.Reveal(id, vault.FieldNumber); err != nil || number != "4111111111111111" {
			t.Fatalf("Reveal number = %q, %v", number, err)
		}
		if code, err := v.Reveal(id, vault.FieldSecurityCode); err != nil || code != "123" {
			t.Fatalf("Reveal securityCode = %q, %v", code, err)
		}
		// A password does not belong to a card.
		if _, err := v.Reveal(id, vault.FieldPassword); !errors.Is(err, vault.ErrField) {
			t.Fatalf("Reveal password on card = %v, want ErrField", err)
		}
		// The wire JSON carries brand as a string and fillSites as an
		// array (never null).
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal card summary: %v", err)
		}
		if !strings.Contains(string(raw), `"brand":"visa"`) || !strings.Contains(string(raw), `"fillSites":["example.com"]`) {
			t.Fatalf("card summary JSON = %s", raw)
		}
		if strings.Contains(string(raw), "4111111111111111") {
			t.Fatalf("card summary JSON leaks the number: %s", raw)
		}
	})

	t.Run("brands", func(t *testing.T) {
		cases := []struct {
			number string
			brand  string
		}{
			{"5555555555554444", "mastercard"},
			{"378282246310005", "amex"},
			{"6011111111111117", "discover"},
			{"9999999999999999", ""}, // unknown brand -> null
		}
		for _, tc := range cases {
			state, err := v.Save(vault.SaveInput{
				Kind: vault.KindCard, ContactFields: vault.ContactFields{Label: "Brand " + tc.brand}, NameOnCard: "D",
				ExpMonth: 1, ExpYear: 2030, Number: strptr(tc.number),
			})
			if err != nil {
				t.Fatalf("Save card %s: %v", tc.number, err)
			}
			item := state.Items[len(state.Items)-1]
			got := ""
			if item.Brand != nil {
				got = *item.Brand
			}
			if got != tc.brand {
				t.Fatalf("card %s brand = %q, want %q", tc.number, got, tc.brand)
			}
			if item.Last4 != tc.number[len(tc.number)-4:] {
				t.Fatalf("card %s last4 = %q", tc.number, item.Last4)
			}
		}
	})

	t.Run("contact", func(t *testing.T) {
		state, err := v.Save(vault.SaveInput{
			Kind: vault.KindContact,
			ContactFields: vault.ContactFields{
				Label: "Mom", FullName: "Maria Silva", Phone: "+5575999999999",
				Email: "maria@example.com", City: "Feira de Santana",
			},
		})
		if err != nil {
			t.Fatalf("Save contact: %v", err)
		}
		item := state.Items[len(state.Items)-1]
		if item.Kind != vault.KindContact || item.Label != "Mom" || item.FullName != "Maria Silva" ||
			item.Phone != "+5575999999999" || item.City != "Feira de Santana" {
			t.Fatalf("contact summary = %+v", item)
		}
	})

	t.Run("apiKey", func(t *testing.T) {
		state, err := v.Save(vault.SaveInput{
			Kind: vault.KindAPIKey, Name: "MY_KEY_1", Notes: "Test key.",
			Key: strptr("key-abc-123"),
		})
		if err != nil {
			t.Fatalf("Save apiKey: %v", err)
		}
		item := state.Items[len(state.Items)-1]
		if !item.HasKey || item.Name != "MY_KEY_1" {
			t.Fatalf("apiKey summary = %+v", item)
		}
		if key, err := v.Reveal(item.ID, vault.FieldKey); err != nil || key != "key-abc-123" {
			t.Fatalf("Reveal key = %q, %v", key, err)
		}
		// A lowercase name breaks the pattern.
		if _, err := v.Save(vault.SaveInput{
			Kind: vault.KindAPIKey, Name: "my-key", Key: strptr("x"),
		}); !errors.Is(err, vault.ErrValidation) {
			t.Fatalf("Save apiKey lowercase name = %v, want ErrValidation", err)
		}
		// A key does not belong to a login.
		loginID := saveLogin(t, v)
		if _, err := v.Reveal(loginID, vault.FieldKey); !errors.Is(err, vault.ErrField) {
			t.Fatalf("Reveal key on login = %v, want ErrField", err)
		}
		// An unknown secret field refuses.
		if _, err := v.Reveal(loginID, "twoStepKey"); !errors.Is(err, vault.ErrField) {
			t.Fatalf("Reveal twoStepKey = %v, want ErrField", err)
		}
	})
}

func TestCheckVaultValidation(t *testing.T) {
	v, _ := newVault(t)

	// Unknown kind.
	if _, err := v.Save(vault.SaveInput{Kind: "secret"}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save unknown kind = %v, want ErrValidation", err)
	}
	// Notes over the limit.
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Notes: strings.Repeat("n", vault.NotesLimit+1),
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save long notes = %v, want ErrValidation", err)
	}
	// Password over the limit.
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Password: strptr(strings.Repeat("p", vault.PasswordLimit+1)),
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save long password = %v, want ErrValidation", err)
	}
	// Card month out of range, and a number too short for last4.
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindCard, ExpMonth: 0, Number: strptr("4111111111111111"),
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save card month 0 = %v, want ErrValidation", err)
	}
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindCard, ExpMonth: 1, Number: strptr("123"),
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save card short number = %v, want ErrValidation", err)
	}
	// Too many fill sites.
	sites := make([]string, vault.FillSiteLimit+1)
	for i := range sites {
		sites[i] = "example.com"
	}
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindCard, ExpMonth: 1, Number: strptr("4111111111111111"), FillSites: sites,
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save card too many fill sites = %v, want ErrValidation", err)
	}
	// Too many agents in scope.
	agents := make([]string, vault.AgentScopeLimit+1)
	for i := range agents {
		agents[i] = "agent-1"
	}
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Agents: agents,
	}); !errors.Is(err, vault.ErrValidation) {
		t.Fatalf("Save too many agents = %v, want ErrValidation", err)
	}
	// Nothing was saved by the refused writes.
	if n := len(v.State().Items); n != 0 {
		t.Fatalf("State items after refused saves = %d, want 0", n)
	}
}

func TestCheckVaultPersistence(t *testing.T) {
	v, dir := newVault(t)
	id := saveLogin(t, v)
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindCard, ContactFields: vault.ContactFields{Label: "Card"}, NameOnCard: "D",
		ExpMonth: 6, ExpYear: 2029, Number: strptr("4111111111111111"),
	}); err != nil {
		t.Fatalf("Save card: %v", err)
	}

	// A reload on the same dir reopens the same vault: the key file
	// opens every sealed value.
	reloaded, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New reload: %v", err)
	}
	if reloaded.Status() != vault.StatusReady {
		t.Fatalf("reloaded status = %q, want ready", reloaded.Status())
	}
	state := reloaded.State()
	if len(state.Items) != 2 {
		t.Fatalf("reloaded items = %d, want 2", len(state.Items))
	}
	if secret, err := reloaded.Reveal(id, vault.FieldPassword); err != nil || secret != "s3cr3t-p4ss" {
		t.Fatalf("Reveal after reload = %q, %v", secret, err)
	}
	// The store file is the vault.json the package documents.
	if _, err := os.Stat(filepath.Join(dir, vault.StoreFileName)); err != nil {
		t.Fatalf("store file missing: %v", err)
	}
}

func TestCheckVaultTOTP(t *testing.T) {
	v, _ := newVault(t)
	id := saveLogin(t, v)

	// RFC 6238 Appendix B (SHA1, 8 digits), secret
	// "12345678901234567890": t=59 -> 94287082, period 30, and 1000 ms
	// left in the step.
	codes := v.Codes(time.Unix(59, 0).UTC())
	if len(codes.Codes) != 1 {
		t.Fatalf("Codes = %d, want 1", len(codes.Codes))
	}
	code := codes.Codes[0]
	if code.ID != id || code.Code != "94287082" || code.Period != 30 || code.RemainingMs != 1000 {
		t.Fatalf("Codes(59) = %+v, want {id, 94287082, 30, 1000}", code)
	}
	// Across the period boundary the code changes and the remaining
	// time restarts.
	next := v.Codes(time.Unix(60, 0).UTC())
	if len(next.Codes) != 1 {
		t.Fatalf("Codes(60) = %d, want 1", len(next.Codes))
	}
	if next.Codes[0].Code == "94287082" {
		t.Fatalf("Codes(60) did not change: %s", next.Codes[0].Code)
	}
	if next.Codes[0].RemainingMs != 30000 {
		t.Fatalf("Codes(60) remaining = %d, want 30000", next.Codes[0].RemainingMs)
	}
	// A login without a two-step key contributes no code.
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Website: "plain.example", Username: "u",
		Password: strptr("x"),
	}); err != nil {
		t.Fatalf("Save plain login: %v", err)
	}
	if codes := v.Codes(time.Unix(59, 0).UTC()); len(codes.Codes) != 1 {
		t.Fatalf("Codes with a keyless login = %d, want 1", len(codes.Codes))
	}
	// An undecodable two-step key is skipped, never failing the list.
	if _, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Website: "bad.example", Username: "u",
		TwoStepKey: strptr("not-a-base32-secret!!!"),
	}); err != nil {
		t.Fatalf("Save bad-key login: %v", err)
	}
	if codes := v.Codes(time.Unix(59, 0).UTC()); len(codes.Codes) != 1 {
		t.Fatalf("Codes with a bad key = %d, want 1", len(codes.Codes))
	}
}

func TestCheckVaultUnreadableAndReset(t *testing.T) {
	v, dir := newVault(t)
	saveLogin(t, v)

	// Corrupt JSON marks the vault unreadable; only Reset recovers.
	if err := os.WriteFile(filepath.Join(dir, vault.StoreFileName), []byte("garbage{"), 0o600); err != nil {
		t.Fatalf("write corrupt store: %v", err)
	}
	broken, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New corrupt: %v", err)
	}
	if broken.Status() != vault.StatusUnreadable {
		t.Fatalf("corrupt status = %q, want unreadable", broken.Status())
	}
	if broken.LoadError() == nil {
		t.Fatalf("corrupt LoadError = nil, want an error")
	}
	if _, err := broken.Save(vault.SaveInput{Kind: vault.KindLogin}); !errors.Is(err, vault.ErrUnreadable) {
		t.Fatalf("Save unreadable = %v, want ErrUnreadable", err)
	}
	if _, err := broken.Reveal("x", vault.FieldPassword); !errors.Is(err, vault.ErrUnreadable) {
		t.Fatalf("Reveal unreadable = %v, want ErrUnreadable", err)
	}
	state, err := broken.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if state.Status != vault.StatusReady || len(state.Items) != 0 {
		t.Fatalf("Reset state = %+v, want ready + empty", state)
	}
	if broken.Status() != vault.StatusReady {
		t.Fatalf("status after Reset = %q, want ready", broken.Status())
	}
	// The vault is usable again after the reset.
	saveLogin(t, broken)

	// A wrong store version is unreadable too.
	if err := os.WriteFile(filepath.Join(dir, vault.StoreFileName), []byte(`{"version":99,"items":[]}`), 0o600); err != nil {
		t.Fatalf("write wrong-version store: %v", err)
	}
	versioned, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New wrong version: %v", err)
	}
	if versioned.Status() != vault.StatusUnreadable {
		t.Fatalf("wrong-version status = %q, want unreadable", versioned.Status())
	}
}
