// Vault CSV import (vault-import-v1, inventory §6 vault, lane L3) and the
// vault-member-save-v1 producer seam (see vault_import_member_save.go).
//
// Contract (fork pin, packages/contracts/src/team-protocol/):
//
//   - vault-import-v1.ts: capability "vault-import-v1", one route
//     POST /v1/admin/vault/import, request {csv: string(256*1024)}
//     (UTF-16 units, JS .length), response {imported: count,
//     skipped: count}. No state is returned: counts only.
//   - Bun route (src/main/team-api/route-vault-import.ts): POST only;
//     without a vault service or without the client claiming
//     vault-import-v1 it answers 400 vaultUnsupported; requireAdmin
//     (owner/admin only); the csv field is read with
//     stringField(body, "csv", false, VAULT_IMPORT_CSV_LIMIT) — a
//     required, non-blank string of at most 256 Ki UTF-16 units; a
//     fixed-source-text error from the service (csvInvalid /
//     csvTooLarge / vault errors) answers 400, anything else 500.
//
// Import semantics (src/main/vault-csv.ts parseLoginCsv +
// src/main/vault-service.ts VaultService.importCsv), replicated here:
//
//   - CSV dialect: hand parser (not encoding/csv): BOM stripped,
//     quoted fields with "" escapes, quote only opens at field start,
//     CRLF/LF/CR row breaks, unterminated quote is csvInvalid, rows
//     that are entirely blank are dropped.
//   - Columns are matched case-insensitively (trimmed header names):
//     website = url|login_uri|website|uri|web site (required),
//     password = password|login_password (required), username =
//     username|login_username|user name|login|email (every matching
//     column is consulted, first non-empty wins), notes =
//     notes|note|extra|comments, two-step key =
//     login_totp|totp|otpauth, type = type. A missing website or
//     password column, or no header row at all, is csvInvalid (400).
//   - Rows whose non-blank type is not login|password (case
//     insensitive) are otherRows: counted in skipped, never parsed
//     further.
//   - A row is valid only when vaultWebsite(row.website) holds
//     (trimmed value parses as an http/https URL with a hostname and
//     no userinfo; a bare host gets an implicit https:// for parsing
//     but the trimmed original is stored), the password is non-blank
//     after trim, and website/username/password fit 512/512/1024
//     UTF-16 units. Invalid rows are skipped, not fatal.
//   - twoStepKey is normalized with the Bun normalizeTwoStepKey
//     rules (plain base32 or otpauth://totp URL, >= 16 base32 chars,
//     default SHA-1/6/30 collapses to the bare base32 secret). An
//     unparseable key becomes "no key" — the row still imports.
//   - Dedup: a row duplicates a stored login when loginTitle
//     (hostname, or the raw website when unparseable) is equal, the
//     scheme is equal, and username and password are exactly equal.
//     A duplicate is upgraded only when the row carries a valid
//     two-step key and the stored login has none (counted imported);
//     every other duplicate is skipped. A non-duplicate row is
//     appended as a new login with notes truncated to 4096 UTF-16
//     units (counted imported). skipped starts at otherRows.
//
// Go seams and honest divergences:
//
//   - Import goes through the SAME vault core as the DONE vault
//     routes (internal/vault.Vault.Save): every password and two-step
//     key is sealed with the shared obk1 file key before it touches
//     disk (vault.json 0600, atomic write). No plaintext secret is
//     ever written, logged or included in the answer (counts only).
//     Password equality for dedup is decided by decrypting the
//     candidate through Vault.Reveal in memory, never by storing a
//     plaintext copy.
//   - The Go vault core persists per item (one Save per row); the Bun
//     store updates the whole record in one write. A vault-core
//     failure mid-import (unreadable store, I/O) therefore aborts
//     with the mapped error after earlier rows already persisted,
//     where Bun would have persisted nothing. Rows that pass the
//     Bun UTF-16 limits but break the Go core's byte-length
//     validation (its checkText counts bytes) are counted skipped
//     instead of aborting the import.
//   - vault-changed is not emitted: the Go host has no vault-changed
//     emitter for any vault route yet (the DONE admin vault routes
//     share the gap); clients re-list after an import.
//   - The 4 MiB desktop CSV limit (VAULT_CSV_LIMIT in vault-service,
//     used by the Electron file dialog) does not apply on the wire:
//     the team route limit is the codec's 256 Ki UTF-16 units.
//
// Announce policy (announce only with producer + test): vault-import-v1
// is announced by WithVaultImport (below) when a real *vault.Vault is
// attached. Coordinator wiring is required because admin.go already
// declares the import route with a nil handler (an honest 400) and
// Router.lookupLocked returns the FIRST matching route — if that nil
// entry stays, this route is unreachable. Coordinator lines (see the
// lane report): either set Handler: vaultImportHandler(vault) on the
// existing entry in vaultAdminRoutes and add "vault-import-v1" to the
// announced list in AddAdminRoutes, or delete the nil entry and call
// router.WithVaultImport(vault) after AddAdminRoutes in the daemon.
package teamapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// VaultImportCapability is the vault-import-v1 capability name.
const VaultImportCapability = "vault-import-v1"

// VaultImportRoute is POST /v1/admin/vault/import.
const VaultImportRoute = "/v1/admin/vault/import"

// VaultImportCSVLimit is VAULT_IMPORT_CSV_LIMIT (256 * 1024), counted
// in UTF-16 code units (JS .length), like every wire string limit.
const VaultImportCSVLimit = 256 * 1024

// vaultImportHandler serves POST /v1/admin/vault/import {csv} ->
// {imported, skipped} (route-vault-import.ts). The route is Admin, so
// the dispatcher already refused remote non-admin peers; the handler
// only validates the body and runs the import.
func vaultImportHandler(v *vault.Vault) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		csv, err := decodeVaultImportCSV(req.Body)
		if err != nil {
			return Result{}, err
		}
		if v == nil {
			return Result{}, errUnsupported("vault is not available on this host")
		}
		imported, skipped, err := importVaultCSV(v, csv)
		if err != nil {
			return Result{}, err
		}
		notifyVaultImported(v, imported)
		return Result{Status: http.StatusOK, Body: map[string]any{
			"imported": imported,
			"skipped":  skipped,
		}}, nil
	}
}

// VaultImportRoutes returns the single vault-import-v1 route over v
// (Admin, like every vault route in route-vault.ts/route-vault-import).
// A nil vault is honest-empty: the route is still declared so the
// dispatcher answer stays 400, but WithVaultImport below refuses to
// attach (and announce) without a real vault.
func VaultImportRoutes(v *vault.Vault) []Route {
	return []Route{
		{Method: "POST", Pattern: VaultImportRoute, Capability: VaultImportCapability, Handler: vaultImportHandler(v), Admin: true},
	}
}

// WithVaultImport appends the vault-import-v1 route and announces the
// capability. Call it once at startup INSTEAD of the nil-handler import
// entry admin.go currently declares (see the file header: the first
// matching route wins, so keeping both makes this one unreachable).
// With no vault it is a no-op. It returns the capability names it
// announced, for the daemon to log.
func (r *Router) WithVaultImport(v *vault.Vault) []string {
	if v == nil {
		return nil
	}
	routes := VaultImportRoutes(v)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(VaultImportCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(VaultImportCapability)
	return []string{VaultImportCapability}
}

// decodeVaultImportCSV decodes {csv}: exactly one key, a string,
// non-blank after trim (stringField allowEmpty=false), at most
// VaultImportCSVLimit UTF-16 units.
func decodeVaultImportCSV(body json.RawMessage) (string, error) {
	raw, err := decodeExactBody(body, "csv")
	if err != nil {
		return "", err
	}
	var csv string
	if err := json.Unmarshal(raw["csv"], &csv); err != nil {
		return "", errInvalid("csv must be a string")
	}
	if strings.TrimSpace(csv) == "" {
		return "", errInvalid("csv is required")
	}
	if utf16Len(csv) > VaultImportCSVLimit {
		return "", errInvalid("csv is too long")
	}
	return csv, nil
}

// importVaultCSV runs one Bun importCsv over the Go vault core and
// returns the counts. A CSV parse failure is a 400 (csvInvalid); a
// vault-core failure aborts with the mapVaultErr mapping after any
// earlier rows already persisted (see the header divergence note).
func importVaultCSV(v *vault.Vault, source string) (imported, skipped int, err error) {
	parsed, err := parseVaultLoginCSV(source)
	if err != nil {
		return 0, 0, err
	}
	if v.Status() == vault.StatusUnreadable {
		return 0, 0, mapVaultErr(vault.ErrUnreadable)
	}
	skipped = parsed.otherRows
	// The dedup view: every login the vault holds, in stored order,
	// extended as rows import — Bun searches the logins array it is
	// building, so a row can duplicate (or upgrade) a login imported
	// earlier in the same file.
	logins := vaultImportLoginViews(v)
	for _, row := range parsed.logins {
		website, ok := vaultImportWebsite(row.website)
		if !ok ||
			strings.TrimSpace(row.password) == "" ||
			utf16Len(website) > vault.TextLimit ||
			utf16Len(row.username) > vault.TextLimit ||
			utf16Len(row.password) > vault.PasswordLimit ||
			// The Go core validates lengths in bytes (its
			// checkText); a row inside the Bun UTF-16 limits
			// but outside the byte limits would fail Save
			// mid-import. Count it skipped like any invalid row.
			len(website) > vault.TextLimit ||
			len(row.username) > vault.TextLimit ||
			len(row.password) > vault.PasswordLimit {
			skipped++
			continue
		}
		notes := truncateUTF16(row.notes, vault.NotesLimit)
		if len(notes) > vault.NotesLimit {
			skipped++
			continue
		}
		twoStepKey, hasTwoStep := normalizeImportedTwoStepKey(row.twoStepKey)
		// Duplicate = first login with equal title, scheme,
		// username and password (Bun findIndex over the array
		// being built).
		dup := -1
		for i, login := range logins {
			if login.username != row.username ||
				vaultImportLoginTitle(login.website) != vaultImportLoginTitle(website) ||
				vaultImportScheme(login.website) != vaultImportScheme(website) {
				continue
			}
			stored, err := v.Reveal(login.id, vault.FieldPassword)
			if err != nil || !vaultSecretEqual(stored, row.password) {
				continue
			}
			dup = i
			break
		}
		if dup >= 0 {
			saved := logins[dup]
			if hasTwoStep && !saved.hasTwoStep {
				key := twoStepKey
				id := saved.id
				if _, err := v.Save(vault.SaveInput{
					Kind:       vault.KindLogin,
					ID:         &id,
					AddedBy:    saved.addedBy,
					Website:    saved.website,
					Username:   saved.username,
					Notes:      saved.notes,
					TwoStepKey: &key,
				}); err != nil {
					return imported, skipped, mapVaultErr(err)
				}
				logins[dup].hasTwoStep = true
				imported++
			} else {
				skipped++
			}
			continue
		}
		in := vault.SaveInput{
			Kind:     vault.KindLogin,
			Website:  website,
			Username: row.username,
			Notes:    notes,
			Password: &row.password,
		}
		if hasTwoStep {
			key := twoStepKey
			in.TwoStepKey = &key
		}
		state, err := v.Save(in)
		if err != nil {
			if errors.Is(err, vault.ErrLimit) {
				// The Go core caps the store at ItemLimit
				// items; Bun has no such cap in importCsv.
				// Count the row skipped and keep going so
				// later duplicate upgrades still apply.
				skipped++
				continue
			}
			return imported, skipped, mapVaultErr(err)
		}
		if view, ok := vaultImportNewLoginView(state, logins); ok {
			logins = append(logins, view)
			imported++
			continue
		}
		// Save succeeded but the new login cannot be located in the
		// returned state: the row did import (count it), and later
		// rows simply will not dedup against it this run. This is
		// unreachable with the current core (Save appends the new
		// item before answering).
		imported++
	}
	return imported, skipped, nil
}

// vaultSecretEqual compares two secrets in constant time (the
// differing-length case still leaks length only, which the UTF-16
// wire limits already bound). Used for every password-equality
// decision in this lane; values are never logged or returned.
func vaultSecretEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// vaultImportLoginView is one stored login as the dedup search sees
// it: public summary fields only (never a secret). Password equality
// is decided by decrypting through Vault.Reveal at comparison time.
type vaultImportLoginView struct {
	id         string
	website    string
	username   string
	notes      string
	addedBy    string
	hasTwoStep bool
}

func vaultImportLoginViews(v *vault.Vault) []vaultImportLoginView {
	views := []vaultImportLoginView{}
	for _, item := range v.State().Items {
		if item.Kind != vault.KindLogin {
			continue
		}
		views = append(views, vaultImportLoginView{
			id:         item.ID,
			website:    item.Website,
			username:   item.Username,
			notes:      item.Notes,
			addedBy:    item.AddedBy,
			hasTwoStep: item.HasTwoStep,
		})
	}
	return views
}

// vaultImportNewLoginView finds the login Save just appended (the one
// whose id no earlier view carries).
func vaultImportNewLoginView(state vault.State, known []vaultImportLoginView) (vaultImportLoginView, bool) {
	seen := make(map[string]bool, len(known))
	for _, login := range known {
		seen[login.id] = true
	}
	for _, item := range state.Items {
		if item.Kind == vault.KindLogin && !seen[item.ID] {
			return vaultImportLoginView{
				id:         item.ID,
				website:    item.Website,
				username:   item.Username,
				notes:      item.Notes,
				addedBy:    item.AddedBy,
				hasTwoStep: item.HasTwoStep,
			}, true
		}
	}
	return vaultImportLoginView{}, false
}

// ---------------------------------------------------------------------------
// CSV parsing (port of src/main/vault-csv.ts)
// ---------------------------------------------------------------------------

type vaultCSVLogin struct {
	website    string
	username   string
	password   string
	notes      string
	twoStepKey string
}

type vaultCSVParsed struct {
	logins    []vaultCSVLogin
	otherRows int
}

var (
	vaultCSVWebsiteColumns  = []string{"url", "login_uri", "website", "uri", "web site"}
	vaultCSVUsernameColumns = []string{"username", "login_username", "user name", "login", "email"}
	vaultCSVPasswordColumns = []string{"password", "login_password"}
	vaultCSVNotesColumns    = []string{"notes", "note", "extra", "comments"}
	vaultCSVTwoStepColumns  = []string{"login_totp", "totp", "otpauth"}
	vaultCSVTypeColumn      = "type"
)

// parseVaultLoginCSV mirrors parseLoginCsv: it returns a 400
// errInvalid (csvInvalid) for an unterminated quote, an all-blank
// file, or a header without website/password columns.
func parseVaultLoginCSV(source string) (vaultCSVParsed, error) {
	rows, err := parseVaultCSVRows(source)
	if err != nil {
		return vaultCSVParsed{}, err
	}
	if len(rows) == 0 {
		return vaultCSVParsed{}, errInvalid("csv is invalid")
	}
	header := rows[0]
	names := make([]string, len(header))
	for i, name := range header {
		names[i] = strings.ToLower(strings.TrimSpace(name))
	}
	column := func(choices []string) int {
		for i, name := range names {
			for _, choice := range choices {
				if name == choice {
					return i
				}
			}
		}
		return -1
	}
	websiteCol := column(vaultCSVWebsiteColumns)
	passwordCol := column(vaultCSVPasswordColumns)
	if websiteCol < 0 || passwordCol < 0 {
		return vaultCSVParsed{}, errInvalid("csv is invalid")
	}
	var usernameCols []int
	for i, name := range names {
		for _, choice := range vaultCSVUsernameColumns {
			if name == choice {
				usernameCols = append(usernameCols, i)
				break
			}
		}
	}
	notesCol := column(vaultCSVNotesColumns)
	twoStepCol := column(vaultCSVTwoStepColumns)
	typeCol := column([]string{vaultCSVTypeColumn})
	cell := func(cells []string, index int) string {
		if index < 0 || index >= len(cells) {
			return ""
		}
		return cells[index]
	}
	parsed := vaultCSVParsed{logins: []vaultCSVLogin{}}
	for _, cells := range rows[1:] {
		if typeCol >= 0 {
			kind := strings.ToLower(strings.TrimSpace(cell(cells, typeCol)))
			if kind != "" && kind != "login" && kind != "password" {
				parsed.otherRows++
				continue
			}
		}
		username := ""
		for _, index := range usernameCols {
			if value := strings.TrimSpace(cell(cells, index)); value != "" {
				username = value
				break
			}
		}
		parsed.logins = append(parsed.logins, vaultCSVLogin{
			website:    strings.TrimSpace(cell(cells, websiteCol)),
			username:   username,
			password:   cell(cells, passwordCol),
			notes:      strings.TrimSpace(cell(cells, notesCol)),
			twoStepKey: strings.TrimSpace(cell(cells, twoStepCol)),
		})
	}
	return parsed, nil
}

// parseVaultCSVRows mirrors parseRows in vault-csv.ts, rune-wise
// (the Bun loop is code-unit-wise over ASCII delimiters; rune-wise
// iteration is equivalent for well-formed UTF-8 input).
func parseVaultCSVRows(source string) ([][]string, error) {
	text := strings.TrimPrefix(source, string(rune(0xFEFF))) // BOM (U+FEFF) stripped like Bun
	runes := []rune(text)
	rows := [][]string{}
	var row []string
	var field strings.Builder
	quoted := false
	for i := 0; i < len(runes); i++ {
		char := runes[i]
		if quoted {
			if char == '"' && i+1 < len(runes) && runes[i+1] == '"' {
				field.WriteRune('"')
				i++
			} else if char == '"' {
				quoted = false
			} else {
				field.WriteRune(char)
			}
			continue
		}
		switch {
		case char == '"' && field.Len() == 0:
			quoted = true
		case char == ',':
			row = append(row, field.String())
			field.Reset()
		case char == '\n' || char == '\r':
			if char == '\r' && i+1 < len(runes) && runes[i+1] == '\n' {
				i++
			}
			row = append(row, field.String())
			field.Reset()
			rows = append(rows, row)
			row = nil
		default:
			field.WriteRune(char)
		}
	}
	if quoted {
		return nil, errInvalid("csv is invalid")
	}
	if field.Len() > 0 || len(row) > 0 {
		row = append(row, field.String())
		rows = append(rows, row)
	}
	kept := make([][]string, 0, len(rows))
	for _, cells := range rows {
		blank := true
		for _, cell := range cells {
			if strings.TrimSpace(cell) != "" {
				blank = false
				break
			}
		}
		if !blank {
			kept = append(kept, cells)
		}
	}
	return kept, nil
}

// ---------------------------------------------------------------------------
// Website helpers (port of websiteUrl / vaultWebsite / loginTitle /
// sameScheme from password-vault.ts, vault-inputs.ts, vault-service.ts)
// ---------------------------------------------------------------------------

// vaultImportURL parses a website the Bun way: a value without an
// explicit scheme:// gets an implicit https:// for parsing. It
// returns nil when Bun's new URL would have thrown.
func vaultImportURL(value string) *url.URL {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	candidate := trimmed
	if !hasURLSchemePrefix(trimmed) {
		candidate = "https://" + trimmed
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

// hasURLSchemePrefix reports whether value starts with
// scheme:// (the Bun regex /^[a-z][a-z0-9+.-]*:\/\//iu).
func hasURLSchemePrefix(value string) bool {
	schemeEnd := strings.Index(value, "://")
	if schemeEnd <= 0 {
		return false
	}
	for i, r := range value[:schemeEnd] {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '+' || r == '.' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// vaultImportWebsite mirrors vaultWebsite: the trimmed original is
// kept when it parses to an http/https URL with a hostname and no
// userinfo.
func vaultImportWebsite(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	parsed := vaultImportURL(trimmed)
	if parsed == nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return "", false
	}
	return trimmed, true
}

// vaultImportLoginTitle is loginTitle: the URL hostname, or the raw
// website when it does not parse.
func vaultImportLoginTitle(website string) string {
	if parsed := vaultImportURL(website); parsed != nil {
		return strings.ToLower(parsed.Hostname())
	}
	return website
}

// vaultImportScheme is sameScheme's left side: the URL protocol
// ("https:" in Bun, "https" here), or "" when unparseable — two
// unparseable websites therefore share a scheme, like Bun's
// undefined === undefined.
func vaultImportScheme(website string) string {
	if parsed := vaultImportURL(website); parsed != nil {
		return strings.ToLower(parsed.Scheme)
	}
	return ""
}

// vaultImportLoginHost is loginHost: the URL host (with port) minus a
// leading www., or "" when unparseable.
func vaultImportLoginHost(website string) string {
	parsed := vaultImportURL(website)
	if parsed == nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(parsed.Host), "www.")
}

// ---------------------------------------------------------------------------
// Two-step key normalization (port of normalizeTwoStepKey/keyParts in
// packages/contracts/src/two-step-code.ts)
// ---------------------------------------------------------------------------

// normalizeImportedTwoStepKey normalizes one imported key. It
// returns ("", false) for an unparseable key: Bun's import treats
// that as "no key" (normalizeTwoStepKey returns null), not as an
// invalid row. A default-parameter key collapses to the bare base32
// secret; a non-default otpauth key keeps the otpauth://totp/OpenBot
// form Bun stores (the Go core's codes producer only decodes the
// bare form, so such a key imports but yields no code — the same
// limit the DONE vault-v3 save seam already has).
func normalizeImportedTwoStepKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || utf16Len(trimmed) > 1024 {
		return "", false
	}
	if !strings.HasPrefix(strings.ToLower(trimmed), "otpauth://") {
		clean, ok := cleanImportedBase32(trimmed)
		if !ok {
			return "", false
		}
		return clean, true
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(parsed.Host, "totp") {
		return "", false
	}
	query := parsed.Query()
	clean, ok := cleanImportedBase32(query.Get("secret"))
	if !ok {
		return "", false
	}
	algorithm := "SHA1"
	if value := query.Get("algorithm"); value != "" {
		algorithm = strings.ToUpper(value)
	}
	var bunAlgorithm string
	switch algorithm {
	case "SHA1":
		bunAlgorithm = "SHA-1"
	case "SHA256":
		bunAlgorithm = "SHA-256"
	case "SHA512":
		bunAlgorithm = "SHA-512"
	default:
		return "", false
	}
	digits, ok := importedOTPInt(query.Get("digits"), 6, 6, 8)
	if !ok {
		return "", false
	}
	period, ok := importedOTPInt(query.Get("period"), 30, 10, 300)
	if !ok {
		return "", false
	}
	if bunAlgorithm == "SHA-1" && digits == 6 && period == 30 {
		return clean, true
	}
	return "otpauth://totp/OpenBot?secret=" + clean +
		"&algorithm=" + algorithm +
		"&digits=" + strconv.Itoa(digits) +
		"&period=" + strconv.Itoa(period), true
}

// cleanImportedBase32 mirrors cleanBase32: strip whitespace and
// dashes and trailing padding, uppercase, require at least 16
// characters of A-Z2-7.
func cleanImportedBase32(text string) (string, bool) {
	var b strings.Builder
	for _, r := range text {
		// JS \s whitespace and dashes are dropped; trailing
		// padding is stripped after the loop.
		if r == '-' || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.ToUpper(b.String())
	clean = strings.TrimRight(clean, "=")
	if len(clean) < 16 {
		return "", false
	}
	for _, r := range clean {
		if !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7') {
			return "", false
		}
	}
	return clean, true
}

func importedOTPInt(raw string, fallback, min, max int) (int, bool) {
	if raw == "" {
		return fallback, true
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, false
	}
	return value, true
}
