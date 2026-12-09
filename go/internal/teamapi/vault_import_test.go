package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// vaultImportFixture builds a router with only the vault-import route
// attached over a real temp-dir vault (obk1-sealed store).
func vaultImportFixture(t *testing.T) (*Router, *vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithVaultImport(v)
	found := false
	for _, name := range announced {
		if name == VaultImportCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("WithVaultImport announced = %v, want %s", announced, VaultImportCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithVaultImport: %v", err)
	}
	if !hostCapabilityAnnounced(router, VaultImportCapability) {
		t.Fatalf("%s not in Capabilities() after attach", VaultImportCapability)
	}
	return router, v, dir
}

func vaultImportBody(t *testing.T, csv string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"csv": csv})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func vaultImportCounts(t *testing.T, res Result) (int, int) {
	t.Helper()
	body := decodeBody(t, res.Body)
	imported, _ := body["imported"].(float64)
	skipped, _ := body["skipped"].(float64)
	return int(imported), int(skipped)
}

func TestVaultImportRouteAbsentBeforeAttach(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	res := dispatch(t, router, "POST", VaultImportRoute, `{"csv":"url,password\nhttps://example.com,fake-x"}`)
	if res.Status != 404 {
		t.Fatalf("import before attach status = %d, want 404", res.Status)
	}
	// A nil vault attaches nothing and announces nothing.
	if announced := router.WithVaultImport(nil); len(announced) != 0 {
		t.Fatalf("WithVaultImport(nil) announced = %v, want none", announced)
	}
	if hostCapabilityAnnounced(router, VaultImportCapability) {
		t.Fatalf("%s announced without a vault", VaultImportCapability)
	}
}

func TestVaultImportRoundTrip(t *testing.T) {
	router, v, dir := vaultImportFixture(t)

	csv := "name,url,username,password,note,login_totp\r\n" +
		"Example,https://example.com,ada,fake-import-pw-1,\"note, with comma\",GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ\r\n" +
		"Bare host,sub.example.org,bob,fake-import-pw-2,plain note,\r\n" +
		"Third,http://third.example.net,carol,fake-import-pw-3,,\r\n"
	res := dispatch(t, router, "POST", VaultImportRoute, vaultImportBody(t, csv))
	if res.Status != 200 {
		t.Fatalf("import status = %d body %v, want 200", res.Status, res.Body)
	}
	imported, skipped := vaultImportCounts(t, res)
	if imported != 3 || skipped != 0 {
		t.Fatalf("import counts = %d/%d, want 3/0", imported, skipped)
	}
	items := v.State().Items
	if len(items) != 3 {
		t.Fatalf("vault items = %d, want 3", len(items))
	}
	byUsername := map[string]vault.ItemSummary{}
	for _, item := range items {
		byUsername[item.Username] = item
	}
	if item := byUsername["ada"]; item.Website != "https://example.com" || !item.HasPassword || !item.HasTwoStep {
		t.Fatalf("ada summary wrong: hasPassword=%v hasTwoStep=%v", item.HasPassword, item.HasTwoStep)
	}
	if item := byUsername["bob"]; item.Website != "sub.example.org" || !item.HasPassword || item.HasTwoStep {
		t.Fatalf("bob summary wrong: hasPassword=%v hasTwoStep=%v", item.HasPassword, item.HasTwoStep)
	}
	if !vaultImportRevealEquals(v, byUsername["ada"].ID, "fake-import-pw-1") {
		t.Fatalf("ada password did not round-trip")
	}
	if !vaultImportRevealEquals(v, byUsername["bob"].ID, "fake-import-pw-2") {
		t.Fatalf("bob password did not round-trip")
	}
	if !vaultImportRevealEquals(v, byUsername["carol"].ID, "fake-import-pw-3") {
		t.Fatalf("carol password did not round-trip")
	}
	// The notes comma survived the quoted-field parse (public field,
	// safe to assert).
	if got := byUsername["ada"].Notes; got != "note, with comma" {
		t.Fatalf("ada notes = %q, want the quoted note", got)
	}
	// Nothing plaintext at rest, and the vault survives a reopen.
	blob, err := os.ReadFile(v.StorePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, fake := range []string{"fake-import-pw-1", "fake-import-pw-2", "fake-import-pw-3", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"} {
		if strings.Contains(string(blob), fake) {
			t.Fatalf("vault store file contains a plaintext secret")
		}
	}
	reopened, err := vault.New(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(reopened.State().Items) != 3 {
		t.Fatalf("after reopen items = %d, want 3", len(reopened.State().Items))
	}
	if !vaultImportRevealEquals(reopened, byUsername["carol"].ID, "fake-import-pw-3") {
		t.Fatalf("carol password did not survive reopen")
	}
}

// vaultImportRevealEquals compares a revealed secret by equality
// only; failure messages never print the value.
func vaultImportRevealEquals(v *vault.Vault, id, want string) bool {
	value, err := v.Reveal(id, vault.FieldPassword)
	return err == nil && value == want
}

func TestVaultImportDedupRules(t *testing.T) {
	router, v, _ := vaultImportFixture(t)

	seedState, err := v.Save(vault.SaveInput{
		Kind: vault.KindLogin, Website: "https://example.com",
		Username: "ada", Notes: "seed notes", Password: strPtrForImportTest("fake-seed-pw-1"),
	})
	if err != nil {
		t.Fatalf("seed save: %v", err)
	}
	seedID := seedState.Items[0].ID

	csv := "url,username,password,login_totp,type\n" +
		// 1: exact duplicate, no new key -> skipped
		"https://example.com,ada,fake-seed-pw-1,,login\n" +
		// 2: exact duplicate carrying a valid key, stored has none -> upgraded, imported
		"https://example.com,ada,fake-seed-pw-1,GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ,login\n" +
		// 3: exact duplicate again, stored now has a key -> skipped
		"https://example.com,ada,fake-seed-pw-1,GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ,login\n" +
		// 4: same title/user, different password -> imported (new login)
		"https://example.com,ada,fake-other-pw-4,,login\n" +
		// 5: same title/user/password, different scheme -> imported (new login)
		"http://example.com,ada,fake-seed-pw-1,,login\n" +
		// 6: non-login type -> otherRows, skipped
		"https://example.com,ada,fake-seed-pw-1,,card\n" +
		// 7: non-web scheme -> invalid website, skipped
		"ftp://example.com,ada,fake-ftp-pw-7,,login\n" +
		// 8: blank password -> skipped
		"https://blank.example,ada,   ,,login\n" +
		// 9: intra-file duplicate pair -> first imported, second skipped
		"https://dup.example,u1,fake-dup-pw-9,,login\n" +
		"https://dup.example,u1,fake-dup-pw-9,,login\n"
	res := dispatch(t, router, "POST", VaultImportRoute, vaultImportBody(t, csv))
	if res.Status != 200 {
		t.Fatalf("import status = %d body %v, want 200", res.Status, res.Body)
	}
	imported, skipped := vaultImportCounts(t, res)
	if imported != 4 || skipped != 6 {
		t.Fatalf("import counts = %d/%d, want 4/6", imported, skipped)
	}
	items := v.State().Items
	if len(items) != 4 {
		t.Fatalf("vault logins = %d, want 4 (seed + rows 4, 5, 9)", len(items))
	}
	for _, item := range items {
		if item.ID == seedID {
			if !item.HasTwoStep {
				t.Fatalf("seed login was not upgraded with the row 2 key")
			}
			if item.Notes != "seed notes" {
				t.Fatalf("seed notes changed by the upgrade: %q", item.Notes)
			}
			if !vaultImportRevealEquals(v, seedID, "fake-seed-pw-1") {
				t.Fatalf("seed password changed by the upgrade")
			}
		}
	}
}

func strPtrForImportTest(s string) *string { return &s }

func TestVaultImportInvalidPayloads(t *testing.T) {
	router, v, _ := vaultImportFixture(t)

	cases := []struct {
		name string
		body string
	}{
		{"missing csv", `{}`},
		{"empty csv", `{"csv":""}`},
		{"blank csv", `{"csv":"   "}`},
		{"csv not a string", `{"csv":123}`},
		{"csv null", `{"csv":null}`},
		{"unexpected key", `{"csv":"url,password","extra":1}`},
		{"no password column", vaultImportBody(t, "name,url\nExample,https://example.com\n")},
		{"no website column", vaultImportBody(t, "name,password\nExample,fake-x\n")},
		{"unterminated quote", vaultImportBody(t, "url,password\n\"https://example.com,fake-x\n")},
		{"only blank rows", vaultImportBody(t, "\n\n")},
		// 131073 astral runes = 262146 UTF-16 units > 262144, even
		// though the rune count fits: the limit is UTF-16 aware.
		{"csv over UTF-16 limit", vaultImportBody(t, strings.Repeat("\U0001F600", VaultImportCSVLimit/2+1))},
	}
	for _, tc := range cases {
		res := dispatch(t, router, "POST", VaultImportRoute, tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400", tc.name, res.Status)
		}
	}
	if got := len(v.State().Items); got != 0 {
		t.Fatalf("invalid payloads imported %d items, want 0", got)
	}
}

func TestVaultImportUTF16RowLimitsSkip(t *testing.T) {
	router, v, _ := vaultImportFixture(t)

	// 257 astral runes = 514 UTF-16 units > 512: the row is skipped
	// (a rune-counting check would wrongly import it).
	longUser := strings.Repeat("\U0001F600", 257)
	// 1025 ASCII units of password > 1024: skipped.
	longPassword := strings.Repeat("p", 1025)
	// Website path pushes the trimmed website over 512 UTF-16 units.
	longWebsite := "https://example.com/" + strings.Repeat("a", 500)

	csv := "url,username,password\n" +
		"https://long-user.example," + longUser + ",fake-pw-a\n" +
		"https://long-pw.example,user," + longPassword + "\n" +
		longWebsite + ",user,fake-pw-c\n" +
		"https://ok.example,user,fake-pw-ok\n"
	res := dispatch(t, router, "POST", VaultImportRoute, vaultImportBody(t, csv))
	if res.Status != 200 {
		t.Fatalf("import status = %d, want 200", res.Status)
	}
	imported, skipped := vaultImportCounts(t, res)
	if imported != 1 || skipped != 3 {
		t.Fatalf("import counts = %d/%d, want 1/3", imported, skipped)
	}
	if got := len(v.State().Items); got != 1 {
		t.Fatalf("vault items = %d, want 1", got)
	}
}

func TestVaultImportAdminGate(t *testing.T) {
	router, _, _ := vaultImportFixture(t)
	ctx := context.Background()
	mkCSV := func(site string) json.RawMessage {
		return json.RawMessage(vaultImportBody(t, "url,username,password\n"+site+",u,fake-gate-pw\n"))
	}
	member := PeerContext{SessionID: "s-member", MemberID: "m1", Role: RoleMember}
	admin := PeerContext{SessionID: "s-admin", MemberID: "m2", Role: RoleAdmin}
	owner := PeerContext{SessionID: "s-owner", MemberID: "m3", Role: RoleOwner}

	res := router.DispatchPeer(ctx, "POST", VaultImportRoute, member, mkCSV("https://member.example"))
	if res.Status != 403 {
		t.Fatalf("member import status = %d, want 403", res.Status)
	}
	res = router.DispatchPeer(ctx, "POST", VaultImportRoute, admin, mkCSV("https://admin.example"))
	if res.Status != 200 {
		t.Fatalf("admin import status = %d, want 200", res.Status)
	}
	res = router.DispatchPeer(ctx, "POST", VaultImportRoute, owner, mkCSV("https://owner.example"))
	if res.Status != 200 {
		t.Fatalf("owner import status = %d, want 200", res.Status)
	}
	// The local socket (empty peer) is never gated.
	res = dispatch(t, router, "POST", VaultImportRoute, vaultImportBody(t, "url,username,password\nhttps://local.example,u,fake-gate-pw\n"))
	if res.Status != 200 {
		t.Fatalf("local import status = %d, want 200", res.Status)
	}
}

func TestVaultImportUnreadableVault(t *testing.T) {
	dir := t.TempDir()
	v, err := vault.New(dir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	if err := os.WriteFile(v.StorePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := vault.New(dir)
	if err != nil {
		t.Fatalf("reopen corrupt: %v", err)
	}
	if broken.Status() != vault.StatusUnreadable {
		t.Fatalf("status = %q, want unreadable", broken.Status())
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithVaultImport(broken)
	res := dispatch(t, router, "POST", VaultImportRoute,
		vaultImportBody(t, "url,username,password\nhttps://example.com,u,fake-pw\n"))
	if res.Status != 400 {
		t.Fatalf("import on unreadable vault status = %d, want 400", res.Status)
	}
}

func TestParseVaultLoginCSV(t *testing.T) {
	// BOM, CRLF, quoted comma + escaped quote, blank-row drop, and the
	// username fallback across every matching column.
	source := string(rune(0xFEFF)) + "type,url,login_username,email,password,notes\r\n" +
		"login,https://example.com,,fallback@example.test,\"fake,\"\"quoted\"\" pw\",note text\r\n" +
		"\r\n" +
		"note,https://other.example,ignored,ignored,fake-pw-other,\r\n" +
		",https://third.example,carol,,fake-pw-third,"
	parsed, err := parseVaultLoginCSV(source)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.otherRows != 1 || len(parsed.logins) != 2 {
		t.Fatalf("parsed = logins %d other %d, want 2/1", len(parsed.logins), parsed.otherRows)
	}
	first := parsed.logins[0]
	if first.website != "https://example.com" ||
		first.username != "fallback@example.test" ||
		first.password != `fake,"quoted" pw` ||
		first.notes != "note text" {
		t.Fatalf("first login parsed wrong (website/username/password/notes mismatch)")
	}
	if parsed.logins[1].username != "carol" {
		t.Fatalf("second login username fallback wrong")
	}
}

func TestNormalizeImportedTwoStepKey(t *testing.T) {
	valid := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"plain base32", valid, valid, true},
		{"spaced and dashed", "GEZD GNBV-GY3T QOJQ GEZD GNBV GY3T QOJQ", valid, true},
		{"lowercase", strings.ToLower(valid), valid, true},
		{"padded", valid + "======", valid, true},
		{"too short", "GEZDGNBV", "", false},
		{"not base32", "!!!not-a-key-at-all!!!", "", false},
		{"empty", "", "", false},
		{"otpauth default collapses", "otpauth://totp/Issuer?secret=" + valid + "&algorithm=SHA1&digits=6&period=30", valid, true},
		{"otpauth non-default kept", "otpauth://totp/Issuer?secret=" + valid + "&algorithm=SHA256&digits=8&period=60",
			"otpauth://totp/OpenBot?secret=" + valid + "&algorithm=SHA256&digits=8&period=60", true},
		{"otpauth bad host", "otpauth://hotp/Issuer?secret=" + valid, "", false},
		{"otpauth bad digits", "otpauth://totp/Issuer?secret=" + valid + "&digits=9", "", false},
	}
	for _, tc := range cases {
		got, ok := normalizeImportedTwoStepKey(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: normalize = (%q, %v), want (%q, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
