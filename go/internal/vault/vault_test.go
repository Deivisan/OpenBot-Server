package vault

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptr(s string) *string { return &s }

func TestNewEmpty(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := v.Status(); got != StatusReady {
		t.Fatalf("status = %q, want ready", got)
	}
	st := v.State()
	if len(st.Items) != 0 {
		t.Fatalf("items = %d, want 0", len(st.Items))
	}
	// Key file created 0600; store file not created until the first save.
	fi, err := os.Stat(v.KeyPath())
	if err != nil {
		t.Fatalf("key file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key perm = %o, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(v.StorePath()); !os.IsNotExist(err) {
		t.Fatalf("store file should not exist before the first save")
	}
	if !v.MadeKeyFile() {
		t.Fatalf("MadeKeyFile = false, want true on a fresh dir")
	}
}

func TestSaveLoginRoundTrip(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st, err := v.Save(SaveInput{
		Kind:       KindLogin,
		Website:    "https://example.com",
		Username:   "deivi",
		Notes:      "main account",
		Password:   ptr("s3cr3t-pw"),
		TwoStepKey: ptr("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"),
		AddedBy:    "deivi",
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(st.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(st.Items))
	}
	it := st.Items[0]
	if it.Kind != KindLogin || it.Website != "https://example.com" || !it.HasPassword || !it.HasTwoStep {
		t.Fatalf("summary = %+v, want login with hasPassword+hasTwoStep", it)
	}
	id := it.ID

	// Summaries never leak secrets.
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "s3cr3t-pw") {
		t.Fatalf("state JSON leaks the password: %s", raw)
	}
	// The file on disk holds sealed values, not plaintext.
	blob, _ := os.ReadFile(v.StorePath())
	if strings.Contains(string(blob), "s3cr3t-pw") {
		t.Fatalf("store file leaks the password")
	}
	if !strings.Contains(string(blob), `"kind": "login"`) {
		t.Fatalf("store file missing the item: %s", blob)
	}

	// Reveal works, and the vault survives a reopen.
	if got, err := v.Reveal(id, FieldPassword); err != nil || got != "s3cr3t-pw" {
		t.Fatalf("Reveal = %q, %v", got, err)
	}
	v2, err := New(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(v2.State().Items) != 1 {
		t.Fatalf("after reopen items = %d, want 1", len(v2.State().Items))
	}
	if got, err := v2.Reveal(id, FieldPassword); err != nil || got != "s3cr3t-pw" {
		t.Fatalf("Reveal after reopen = %q, %v", got, err)
	}
	if got, err := v2.Reveal(id, FieldKey); !errors.Is(err, ErrField) {
		t.Fatalf("Reveal key on a login = %q, %v, want ErrField", got, err)
	}
	if _, err := v2.Reveal("no-such-id", FieldPassword); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Reveal unknown id err = %v, want ErrNotFound", err)
	}
}

func TestSaveCardBrand(t *testing.T) {
	cases := []struct {
		number string
		brand  string
		last4  string
	}{
		{"4111111111111111", "visa", "1111"},
		{"4111 1111 1111 1111", "visa", "1111"},
		{"5555555555554444", "mastercard", "4444"},
		{"2223000048400011", "mastercard", "0011"},
		{"378282246310005", "amex", "0005"},
		{"6011111111111117", "discover", "1117"},
		{"6011-1111-1111-1117", "discover", "1117"},
		{"9999999999999999", "", "9999"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		v, err := New(dir)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		st, err := v.Save(SaveInput{
			Kind:          KindCard,
			ContactFields: ContactFields{Label: "card"},
			NameOnCard:    "Deivi",
			ExpMonth:      12,
			ExpYear:       2030,
			Number:        ptr(tc.number),
		})
		if err != nil {
			t.Fatalf("Save %s: %v", tc.number, err)
		}
		it := st.Items[0]
		gotBrand := ""
		if it.Brand != nil {
			gotBrand = *it.Brand
		}
		if gotBrand != tc.brand || it.Last4 != tc.last4 {
			t.Fatalf("number %s: brand=%q last4=%q, want %q %q", tc.number, gotBrand, it.Last4, tc.brand, tc.last4)
		}
	}
}

func TestSaveContactAndAPIKey(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st, err := v.Save(SaveInput{
		Kind: KindContact,
		ContactFields: ContactFields{
			Label:    "home",
			FullName: "Deivi Santana",
			City:     "Feira de Santana",
			Country:  "BR",
			Email:    "deivi@example.com",
		},
	})
	if err != nil {
		t.Fatalf("Save contact: %v", err)
	}
	if st.Items[0].Kind != KindContact || st.Items[0].FullName != "Deivi Santana" {
		t.Fatalf("contact summary = %+v", st.Items[0])
	}

	st, err = v.Save(SaveInput{Kind: KindAPIKey, Name: "MY_API_KEY", Notes: "n", Key: ptr("k3y-value")})
	if err != nil {
		t.Fatalf("Save apiKey: %v", err)
	}
	if !st.Items[1].HasKey || st.Items[1].Name != "MY_API_KEY" {
		t.Fatalf("apiKey summary = %+v", st.Items[1])
	}
	if got, err := v.Reveal(st.Items[1].ID, FieldKey); err != nil || got != "k3y-value" {
		t.Fatalf("Reveal key = %q, %v", got, err)
	}
	if _, err := v.Save(SaveInput{Kind: KindAPIKey, Name: "my-key"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("lowercase apiKey name err = %v, want ErrValidation", err)
	}
}

func TestSaveUpdateKeepsSecret(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st, err := v.Save(SaveInput{Kind: KindLogin, Website: "https://a.com", Username: "u", Password: ptr("pw-1")})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	id := st.Items[0].ID
	// Update without a password keeps the secret.
	if _, err := v.Save(SaveInput{Kind: KindLogin, ID: &id, Website: "https://b.com", Username: "u"}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, err := v.Reveal(id, FieldPassword); err != nil || got != "pw-1" {
		t.Fatalf("Reveal after update = %q, %v", got, err)
	}
	// An explicit empty password clears it.
	if _, err := v.Save(SaveInput{Kind: KindLogin, ID: &id, Website: "https://b.com", Username: "u", Password: ptr("")}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, err := v.Reveal(id, FieldPassword); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Reveal after clear err = %v, want ErrNoSecret", err)
	}
	// Kind mismatch on update.
	if _, err := v.Save(SaveInput{Kind: KindCard, ID: &id, ContactFields: ContactFields{Label: "x"}, ExpMonth: 1, ExpYear: 2030}); !errors.Is(err, ErrValidation) {
		t.Fatalf("kind mismatch err = %v, want ErrValidation", err)
	}
	if _, err := v.Save(SaveInput{Kind: KindLogin, ID: ptr("missing"), Website: "w"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update unknown err = %v, want ErrNotFound", err)
	}
}

func TestDeleteAndReset(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st, err := v.Save(SaveInput{Kind: KindLogin, Website: "https://a.com", Username: "u"})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	id := st.Items[0].ID
	if _, err := v.Save(SaveInput{Kind: KindContact, ContactFields: ContactFields{Label: "c"}}); err != nil {
		t.Fatalf("Save contact: %v", err)
	}
	st, err = v.Delete(id)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(st.Items) != 1 || st.Items[0].Kind != KindContact {
		t.Fatalf("after delete items = %+v", st.Items)
	}
	if _, err := v.Delete(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice err = %v, want ErrNotFound", err)
	}
	st, err = v.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if len(st.Items) != 0 {
		t.Fatalf("after reset items = %d, want 0", len(st.Items))
	}
	// The store file still exists, now empty.
	blob, _ := os.ReadFile(v.StorePath())
	if !strings.Contains(string(blob), `"items": []`) {
		t.Fatalf("store file after reset: %s", blob)
	}
}

func TestUnreadable(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Corrupt the store file, then reopen.
	if err := os.WriteFile(v.StorePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	v2, err := New(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := v2.Status(); got != StatusUnreadable {
		t.Fatalf("status = %q, want unreadable", got)
	}
	if v2.LoadError() == nil {
		t.Fatalf("LoadError = nil, want an error")
	}
	if _, err := v2.Save(SaveInput{Kind: KindLogin, Website: "w"}); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Save on unreadable err = %v, want ErrUnreadable", err)
	}
	if _, err := v2.Delete("x"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Delete on unreadable err = %v, want ErrUnreadable", err)
	}
	if _, err := v2.Reveal("x", FieldPassword); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Reveal on unreadable err = %v, want ErrUnreadable", err)
	}
	// Reset recovers the vault.
	st, err := v2.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if v2.Status() != StatusReady || len(st.Items) != 0 {
		t.Fatalf("after reset status=%q items=%d", v2.Status(), len(st.Items))
	}
	if _, err := v2.Save(SaveInput{Kind: KindLogin, Website: "w"}); err != nil {
		t.Fatalf("Save after reset: %v", err)
	}
}

func TestUnreadableWrongKey(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := v.Save(SaveInput{Kind: KindLogin, Website: "w", Password: ptr("pw")}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Replace the key file with a different key: the sealed secret no
	// longer opens, so the store is unreadable on reopen.
	keyPath := filepath.Join(dir, "secret-storage.key")
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	v2, err := New(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := v2.Status(); got != StatusUnreadable {
		t.Fatalf("status = %q, want unreadable", got)
	}
}

func TestValidation(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cases := []struct {
		name string
		in   SaveInput
	}{
		{"bad kind", SaveInput{Kind: "foo"}},
		{"website too long", SaveInput{Kind: KindLogin, Website: strings.Repeat("w", TextLimit+1)}},
		{"password too long", SaveInput{Kind: KindLogin, Website: "w", Password: ptr(strings.Repeat("p", PasswordLimit+1))}},
		{"twoStepKey too long", SaveInput{Kind: KindLogin, Website: "w", TwoStepKey: ptr(strings.Repeat("k", TwoStepKeyLimit+1))}},
		{"expMonth 0", SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, ExpMonth: 0, ExpYear: 2030}},
		{"expMonth 13", SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, ExpMonth: 13, ExpYear: 2030}},
		{"expYear negative", SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, ExpMonth: 1, ExpYear: -1}},
		{"number too short", SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, ExpMonth: 1, ExpYear: 2030, Number: ptr("123")}},
		{"securityCode too long", SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, ExpMonth: 1, ExpYear: 2030, SecurityCode: ptr("123456789")}},
		{"apiKey bad name", SaveInput{Kind: KindAPIKey, Name: "lower"}},
		{"apiKey key too long", SaveInput{Kind: KindAPIKey, Name: "OK_KEY", Key: ptr(strings.Repeat("k", APIKeyLimit+1))}},
		{"addedBy too long", SaveInput{Kind: KindLogin, Website: "w", AddedBy: strings.Repeat("a", TextLimit+1)}},
		{"too many agents", SaveInput{Kind: KindLogin, Website: "w", Agents: make([]string, AgentScopeLimit+1)}},
	}
	for _, tc := range cases {
		if _, err := v.Save(tc.in); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: err = %v, want ErrValidation", tc.name, err)
		}
	}
}

func TestManagers(t *testing.T) {
	ms := DisconnectedManagers()
	if len(ms) != 3 {
		t.Fatalf("managers = %d, want 3", len(ms))
	}
	want := []PasswordManagerID{ManagerOnePassword, ManagerBitwarden, ManagerProtonPass}
	for i, m := range ms {
		if m.Manager != want[i] || m.State != ManagerDisconnected {
			t.Fatalf("manager %d = %+v, want %s/disconnected", i, m, want[i])
		}
		if m.Step != nil || m.SignInURL != nil || m.LoginCount != nil || m.ExpiresAt != nil || m.Error != nil || m.ErrorCode != nil {
			t.Fatalf("manager %s has a non-null nullable field: %+v", m.Manager, m)
		}
	}
	raw, _ := json.Marshal(ms)
	if !strings.Contains(string(raw), `"methods":[]`) || !strings.Contains(string(raw), `"vaultNames":[]`) {
		t.Fatalf("manager JSON must use [] not null: %s", raw)
	}
	if !strings.Contains(string(raw), `"signInUrl":null`) {
		t.Fatalf("manager JSON must have signInUrl null: %s", raw)
	}
}

func TestCodes(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// RFC 6238 secret: base32 of "12345678901234567890".
	st, err := v.Save(SaveInput{
		Kind:       KindLogin,
		Website:    "https://totp.example",
		Username:   "u",
		TwoStepKey: ptr("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"),
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	id := st.Items[0].ID
	// A login without a twoStepKey produces no code.
	if _, err := v.Save(SaveInput{Kind: KindLogin, Website: "https://plain.example", Username: "u"}); err != nil {
		t.Fatalf("Save plain: %v", err)
	}
	codes := v.Codes(time.Unix(59, 0))
	if len(codes.Codes) != 1 {
		t.Fatalf("codes = %d, want 1", len(codes.Codes))
	}
	c := codes.Codes[0]
	if c.ID != id || c.Code != "94287082" || c.Period != 30 || c.RemainingMs != 1000 {
		t.Fatalf("code = %+v, want {id, 94287082, 30, 1000}", c)
	}
	codes = v.Codes(time.Unix(1111111109, 0))
	if codes.Codes[0].Code != "07081804" {
		t.Fatalf("code at 1111111109 = %q, want 07081804", codes.Codes[0].Code)
	}
	codes = v.Codes(time.Unix(60, 0))
	if codes.Codes[0].RemainingMs != 30000 {
		t.Fatalf("remainingMs at 60 = %d, want 30000", codes.Codes[0].RemainingMs)
	}
	// A bad twoStepKey is skipped, not fatal.
	if _, err := v.Save(SaveInput{Kind: KindLogin, Website: "https://bad.example", Username: "u", TwoStepKey: ptr("!!!not-base32!!!")}); err != nil {
		t.Fatalf("Save bad key: %v", err)
	}
	if got := len(v.Codes(time.Unix(59, 0)).Codes); got != 1 {
		t.Fatalf("codes with a bad key = %d, want 1", got)
	}
}

func TestSummaryJSON(t *testing.T) {
	dir := t.TempDir()
	v, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st, err := v.Save(SaveInput{Kind: KindCard, ContactFields: ContactFields{Label: "c"}, NameOnCard: "N", ExpMonth: 1, ExpYear: 2030, Number: ptr("9999999999999999")})
	if err != nil {
		t.Fatalf("Save card: %v", err)
	}
	st, err = v.Save(SaveInput{Kind: KindLogin, Website: "w", Username: "u", Password: ptr("pw")})
	if err != nil {
		t.Fatalf("Save login: %v", err)
	}
	raw, _ := json.Marshal(v.State())
	s := string(raw)
	if !strings.Contains(s, `"brand":null`) {
		t.Fatalf("card summary must have brand null: %s", s)
	}
	if !strings.Contains(s, `"billingContactId":null`) {
		t.Fatalf("card summary must have billingContactId null: %s", s)
	}
	if !strings.Contains(s, `"fillSites":[]`) {
		t.Fatalf("card summary must have fillSites []: %s", s)
	}
	// The login summary must not carry card fields.
	var decoded struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if _, ok := decoded.Items[1]["brand"]; ok {
		t.Fatalf("login summary must not have brand: %s", s)
	}
	if _, ok := decoded.Items[1]["last4"]; ok {
		t.Fatalf("login summary must not have last4: %s", s)
	}
	_ = st
}
