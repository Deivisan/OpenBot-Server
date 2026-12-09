// Host identity writer (host-admin-v1 + host-appearance-v1): the
// persistence producer behind teamapi.HostIdentityUpdater and the
// host-appearance updater seam. It mirrors the Bun TeamStore
// updateIdentity (team-store.ts): mutate the active host record in
// openbot-team-server-v2.json (serverName / serverLogo /
// serverAppearance), write logo bytes to
// openbot-team-server-v2.json.assets/logo/<uuid>.<ext>, and keep the
// in-memory identity cache coherent.
//
// Fidelity notes (Bun fork openbot-0850, read 2026-12-09):
//   - File shape: StoredTeamFile {version:2, activeAccountId, hosts:
//     [StoredTeam]}; the host record carries serverName, serverLogo
//     {version, mimeType} and serverAppearance {shape, color}.
//   - The team file is rewritten preserving every unknown field
//     (top level, host level, members, invites, ...): the file is
//     decoded into raw JSON maps and only the active host's three
//     keys are set/deleted before an atomic re-write.
//   - Modes: Bun writeFileAtomically opens files 0600 and creates
//     directories 0700 (atomic-json-file.ts, TeamStoreFiles.mkdir);
//     the team store holds the host private key, so the JSON write
//     is 0600 and the logo write/temp is 0600 in a 0700 directory.
//   - Logo naming: <randomUUID>.<png|jpg|webp> (avatarFileExtension:
//     jpeg -> "jpg"), in <teamFile>.assets/logo under userData.
//   - On a failed persist the freshly written logo is removed; on
//     success the replaced logo file is removed (best-effort).
//   - validateServerName runs again here (the route validated the
//     wire input; direct callers get the same gate): trimmed length
//     6..32 (UTF-16 units, JS .length) and slugifyTeamServerName
//     length >= 6. Failures are the Bun en texts and the route maps
//     every writer error to 409 (host_admin.go identityUpdate), so
//     errors returned here must never embed paths or file contents:
//     filesystem failures collapse to ErrIdentityWrite.
//   - No identity configured (no loaded identity, or the file no
//     longer carries the active host) refuses with
//     ErrIdentityNotConfigured, the Bun #requireState text.
//
// The active host is the record the loaded Client cached
// (identity.hostID, selected by loadIdentity at Load), matched by
// serverId in the freshly re-read file — never "the first host" on
// disk, so a multi-host file updates the host this process serves.
//
// Appearance lives in the same team-store record (Bun
// updateIdentity({appearance})); there is deliberately no separate
// preference file for it.
package account

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Identity writer error texts (Bun en/error/team.ts via
// sourceText("error.team.*"); validateServerName in team-store.ts).
var (
	// ErrIdentityNotConfigured is Bun error.team.serverNotConfigured
	// (#requireState): no host identity is loaded/configured.
	ErrIdentityNotConfigured = errors.New("The team server is not configured.")
	// ErrInvalidServerNameLength is Bun error.team.serverNameLength
	// with INPUT_LIMITS.serverNameMin/serverName (6..32, UTF-16 units
	// over the trimmed name).
	ErrInvalidServerNameLength = errors.New("Server name must contain 6 to 32 characters.")
	// ErrInvalidServerNameSlug is Bun error.team.serverNameHostname:
	// slugifyTeamServerName(trimmed) is shorter than 6.
	ErrInvalidServerNameSlug = errors.New("Server name must produce a valid public hostname.")
	// ErrInvalidIdentityLogo is Bun error.team.logoInvalid
	// (#writeLogoEffect re-validation: png/jpeg/webp signature,
	// at most 512 KiB).
	ErrInvalidIdentityLogo = errors.New("Choose a valid PNG, JPEG, or WebP image up to 512 KB.")
	// ErrInvalidServerAppearance is the Bun route text
	// ("Invalid server appearance."). The teamapi route validates
	// first (400); the writer re-validates as defense in depth.
	ErrInvalidServerAppearance = errors.New("Invalid server appearance.")
	// ErrIdentityWrite collapses every filesystem failure. The
	// underlying cause is deliberately not wrapped: these errors
	// reach the client as the 409 message and must not leak paths.
	ErrIdentityWrite = errors.New("Server identity could not be saved.")
)

// Compile-time proof the writer satisfies both teamapi seams. The
// daemon constructs one writer from the loaded account client and
// passes it as both HostAdminDeps.Identity and the
// host-appearance updater (see the coordinator lines in the lane
// report).
var (
	_ teamapi.HostIdentityUpdater   = (*IdentityWriter)(nil)
	_ teamapi.HostAppearanceUpdater = (*IdentityWriter)(nil)
)

// IdentityWriter persists host identity changes (name, logo,
// appearance) into the team store of one loaded Client. The zero
// value is not usable; construct with NewIdentityWriter. Safe for
// concurrent use: writes are serialized, and the Client cache is
// only touched under the client's own lock.
type IdentityWriter struct {
	client *Client

	mu          sync.Mutex
	logoVersion string
	logoMime    string
	appearance  *teamapi.ServerAppearance
}

// NewIdentityWriter builds the writer over a loaded client and
// snapshots the current logo/appearance it can read from the team
// store (best-effort: the authoritative read happens on every
// update, so a snapshot failure only means the getters report
// "unknown" until the first successful write). A nil client yields
// a usable writer whose updates all fail ErrIdentityNotConfigured
// (never a typed nil: the daemon can pass the value straight into
// the teamapi seams).
func NewIdentityWriter(c *Client) *IdentityWriter {
	w := &IdentityWriter{client: c}
	if c == nil {
		return w
	}
	if version, mime, appearance, ok := snapshotIdentityExtras(c.userData, c.HostID()); ok {
		w.logoVersion = version
		w.logoMime = mime
		w.appearance = appearance
	}
	return w
}

// LogoVersion is the cached logo version ("" = no logo known).
func (w *IdentityWriter) LogoVersion() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.logoVersion
}

// Appearance returns a defensive copy of the cached appearance, or
// nil when none is set/known. Mutating the result cannot affect the
// writer.
func (w *IdentityWriter) Appearance() *teamapi.ServerAppearance {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return cloneServerAppearance(w.appearance)
}

func cloneServerAppearance(a *teamapi.ServerAppearance) *teamapi.ServerAppearance {
	if a == nil {
		return nil
	}
	out := *a
	if a.Color != nil {
		color := *a.Color
		out.Color = &color
	}
	return &out
}

// identityChange is one atomic updateIdentity call (Bun:
// {serverName?, logo?, appearance?} — undefined leaves the field,
// null clears logo/appearance).
type identityChange struct {
	serverName    *string
	logo          *teamapi.HostIdentityLogoUpdate
	appearance    *teamapi.ServerAppearance
	appearanceSet bool
}

// UpdateHostIdentity implements teamapi.HostIdentityUpdater
// (POST /v1/admin/host/identity). The update arrives validated by
// the route (trimmed name 6..32 UTF-16 units; logo signature/size);
// the Bun producer semantics re-run here (validateServerName incl.
// the slug rule, logo re-validation, refuse when unconfigured).
// Any error is answered 409 by the route with this message.
func (w *IdentityWriter) UpdateHostIdentity(ctx context.Context, update teamapi.HostIdentityUpdate) error {
	return w.apply(ctx, identityChange{serverName: update.ServerName, logo: update.Logo})
}

// UpdateHostAppearance implements teamapi.HostAppearanceUpdater
// (POST /v1/admin/host/appearance): a nil appearance clears the
// stored one (Bun updateIdentity({appearance: null}) deletes
// serverAppearance); a value sets it.
func (w *IdentityWriter) UpdateHostAppearance(ctx context.Context, appearance *teamapi.ServerAppearance) error {
	return w.apply(ctx, identityChange{appearance: appearance, appearanceSet: true})
}

// apply is the single updateIdentity path: validate -> write new
// logo file -> persist team store -> update caches -> retire the
// replaced logo file. A persist failure removes the new logo file
// and leaves store and caches untouched (Bun attempt6 rollback).
func (w *IdentityWriter) apply(ctx context.Context, change identityChange) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || w.client == nil {
		return ErrIdentityNotConfigured
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	c := w.client
	c.mu.Lock()
	if c.identity == nil {
		c.mu.Unlock()
		return ErrIdentityNotConfigured
	}
	hostID := c.identity.hostID
	c.mu.Unlock()

	// Validate before touching disk (Bun order: requireState ->
	// validateServerName -> #writeLogoEffect).
	var trimmedName string
	if change.serverName != nil {
		name, err := validateIdentityServerName(*change.serverName)
		if err != nil {
			return err
		}
		trimmedName = name
	}
	if change.logo != nil && !change.logo.Clear {
		if !identityLogoValid(change.logo.MimeType, change.logo.Data) {
			return ErrInvalidIdentityLogo
		}
	}
	if change.appearanceSet && change.appearance != nil && !change.appearance.Valid() {
		return ErrInvalidServerAppearance
	}
	if change.serverName == nil && change.logo == nil && !change.appearanceSet {
		// Bun: an all-undefined input returns the current identity
		// unchanged. The route rejects this earlier; direct
		// callers get the honest no-op success.
		return nil
	}

	teamPath := filepath.Join(c.userData, TeamFileName)
	top, hosts, hostIdx, err := readIdentityTeamFile(teamPath, hostID)
	if err != nil {
		return err
	}
	host, err := decodeIdentityHost(hosts[hostIdx])
	if err != nil {
		return ErrIdentityWrite
	}
	prevLogoVersion, prevLogoMime := identityLogoRef(host["serverLogo"])

	// Write the new logo first (Bun #writeLogoEffect runs before
	// the state mutation); a uuid version can never collide with
	// the previous logo file.
	var newLogoVersion, newLogoMime string
	if change.logo != nil && !change.logo.Clear {
		version, err := identityLogoVersion()
		if err != nil {
			return ErrIdentityWrite
		}
		ext, ok := identityLogoExtension(change.logo.MimeType)
		if !ok {
			return ErrInvalidIdentityLogo
		}
		logoPath := filepath.Join(identityLogoDir(c.userData), version+"."+ext)
		if err := writeIdentityFileAtomic(logoPath, change.logo.Data); err != nil {
			return ErrIdentityWrite
		}
		newLogoVersion, newLogoMime = version, change.logo.MimeType
	}
	rollbackLogo := func() {
		if newLogoVersion != "" && newLogoVersion != prevLogoVersion {
			removeIdentityLogoFile(c.userData, newLogoVersion, newLogoMime)
		}
	}

	if change.serverName != nil {
		encoded, err := json.Marshal(trimmedName)
		if err != nil {
			rollbackLogo()
			return ErrIdentityWrite
		}
		host["serverName"] = encoded
	}
	if change.logo != nil {
		if change.logo.Clear {
			delete(host, "serverLogo")
		} else {
			encoded, err := json.Marshal(map[string]string{
				"version":  newLogoVersion,
				"mimeType": newLogoMime,
			})
			if err != nil {
				rollbackLogo()
				return ErrIdentityWrite
			}
			host["serverLogo"] = encoded
		}
	}
	if change.appearanceSet {
		if change.appearance == nil {
			delete(host, "serverAppearance")
		} else {
			encoded, err := json.Marshal(change.appearance)
			if err != nil {
				rollbackLogo()
				return ErrIdentityWrite
			}
			host["serverAppearance"] = encoded
		}
	}

	encodedHost, err := json.Marshal(host)
	if err != nil {
		rollbackLogo()
		return ErrIdentityWrite
	}
	hosts[hostIdx] = encodedHost
	encodedHosts, err := json.Marshal(hosts)
	if err != nil {
		rollbackLogo()
		return ErrIdentityWrite
	}
	top["hosts"] = encodedHosts
	// 0600: the file carries the host private key. Bun's atomic
	// writer also writes 0600 (atomic-json-file.ts open mode).
	if err := store.WriteJSONAtomic(teamPath, top, 0o600); err != nil {
		rollbackLogo()
		return ErrIdentityWrite
	}

	// Persisted: update the caches, then retire the replaced logo
	// (Bun removes the previous logo after a successful persist).
	if change.serverName != nil {
		c.mu.Lock()
		if c.identity != nil && c.identity.hostID == hostID {
			c.identity.name = trimmedName
		}
		c.mu.Unlock()
	}
	if change.logo != nil {
		w.logoVersion = newLogoVersion
		if change.logo.Clear {
			w.logoVersion = ""
			w.logoMime = ""
		} else {
			w.logoMime = newLogoMime
		}
		if prevLogoVersion != "" && prevLogoVersion != newLogoVersion {
			removeIdentityLogoFile(c.userData, prevLogoVersion, prevLogoMime)
		}
	}
	if change.appearanceSet {
		w.appearance = cloneServerAppearance(change.appearance)
	}
	return nil
}

// readIdentityTeamFile reads the team store as raw maps (unknown
// fields survive the round-trip byte-for-byte at the value level)
// and locates the active host by serverId. A missing file or host
// is "not configured"; a corrupt one is a generic write failure
// (Load already refused a corrupt file at boot; this covers damage
// after boot without leaking parse details to the client).
func readIdentityTeamFile(path, hostID string) (map[string]json.RawMessage, []json.RawMessage, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, -1, ErrIdentityNotConfigured
		}
		return nil, nil, -1, ErrIdentityWrite
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return nil, nil, -1, ErrIdentityWrite
	}
	var hosts []json.RawMessage
	if encoded, ok := top["hosts"]; ok {
		if err := json.Unmarshal(encoded, &hosts); err != nil {
			return nil, nil, -1, ErrIdentityWrite
		}
	}
	for i := range hosts {
		var probe struct {
			ServerID string `json:"serverId"`
		}
		if err := json.Unmarshal(hosts[i], &probe); err == nil && probe.ServerID == hostID {
			return top, hosts, i, nil
		}
	}
	return nil, nil, -1, ErrIdentityNotConfigured
}

func decodeIdentityHost(encoded json.RawMessage) (map[string]json.RawMessage, error) {
	var host map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &host); err != nil || host == nil {
		return nil, fmt.Errorf("account: team host record is not an object")
	}
	return host, nil
}

// identityLogoRef extracts {version, mimeType} from a stored
// serverLogo value; anything malformed reads as "no logo" (the
// retirement path then simply removes nothing).
func identityLogoRef(encoded json.RawMessage) (version, mimeType string) {
	if len(encoded) == 0 {
		return "", ""
	}
	var logo struct {
		Version  string `json:"version"`
		MimeType string `json:"mimeType"`
	}
	if err := json.Unmarshal(encoded, &logo); err != nil {
		return "", ""
	}
	if _, ok := identityLogoExtension(logo.MimeType); !ok {
		return "", ""
	}
	return logo.Version, logo.MimeType
}

// snapshotIdentityExtras best-effort reads the active host's logo
// ref and appearance for the constructor snapshot. Every failure
// is "unknown", never an error.
func snapshotIdentityExtras(userData, hostID string) (string, string, *teamapi.ServerAppearance, bool) {
	data, err := os.ReadFile(filepath.Join(userData, TeamFileName))
	if err != nil {
		return "", "", nil, false
	}
	var file struct {
		Hosts []struct {
			ServerID         string                    `json:"serverId"`
			ServerLogo       json.RawMessage           `json:"serverLogo"`
			ServerAppearance *teamapi.ServerAppearance `json:"serverAppearance"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", "", nil, false
	}
	for _, host := range file.Hosts {
		if host.ServerID != hostID {
			continue
		}
		version, mime := identityLogoRef(host.ServerLogo)
		var appearance *teamapi.ServerAppearance
		if host.ServerAppearance != nil && host.ServerAppearance.Valid() {
			appearance = cloneServerAppearance(host.ServerAppearance)
		}
		return version, mime, appearance, true
	}
	return "", "", nil, false
}

// identityLogoDir is Bun's logoRoot:
// join(dirname(teamPath), basename(teamPath)+".assets", "logo").
func identityLogoDir(userData string) string {
	return filepath.Join(userData, TeamFileName+".assets", "logo")
}

func identityLogoExtension(mimeType string) (string, bool) {
	switch mimeType {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpg", true
	case "image/webp":
		return "webp", true
	default:
		return "", false
	}
}

// identityLogoValid re-runs Bun isValidAvatarImage: known mime,
// 1..512 KiB, matching signature.
func identityLogoValid(mimeType string, data []byte) bool {
	if len(data) == 0 || len(data) > teamapi.HostIdentityLogoMaxBytes {
		return false
	}
	sig := func(prefix []byte) bool {
		if len(data) < len(prefix) {
			return false
		}
		for i, b := range prefix {
			if data[i] != b {
				return false
			}
		}
		return true
	}
	switch mimeType {
	case "image/png":
		return sig([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	case "image/jpeg":
		return sig([]byte{0xFF, 0xD8, 0xFF})
	case "image/webp":
		return len(data) >= 12 && sig([]byte{'R', 'I', 'F', 'F'}) &&
			data[8] == 'W' && data[9] == 'E' && data[10] == 'B' && data[11] == 'P'
	default:
		return false
	}
}

// identityLogoVersion mints an RFC 4122 v4 UUID (Bun randomUUID),
// the serverLogo.version / logo filename stem.
func identityLogoVersion() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// writeIdentityFileAtomic writes data to path atomically (temp in
// the same directory 0600 + fsync + rename), creating the
// directory 0700 like Bun's writeFileAtomically({createDirectory}).
func writeIdentityFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".identity-logo-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if dh, err := os.Open(dir); err == nil {
		_ = dh.Sync()
		_ = dh.Close()
	}
	return nil
}

// removeIdentityLogoFile deletes one logo file by (version,
// mimeType). The version comes from the team file (untrusted
// input): only a plain safe token is honored — no separators, no
// dots — and the resolved path is verified to stay inside the
// logo root. All failures are ignored (Bun catches removal to
// void; a stranded file is harmless, a traversal is not).
func removeIdentityLogoFile(userData, version, mimeType string) {
	ext, ok := identityLogoExtension(mimeType)
	if !ok || !identitySafeLogoVersion(version) {
		return
	}
	root := identityLogoDir(userData)
	path := filepath.Join(root, version+"."+ext)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel != filepath.Base(path) {
		return
	}
	_ = os.Remove(path)
}

func identitySafeLogoVersion(version string) bool {
	if version == "" || len(version) > 128 {
		return false
	}
	for i := 0; i < len(version); i++ {
		c := version[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// validateIdentityServerName is Bun validateServerName: trimmed
// length 6..32 in UTF-16 units (JS .length), then the slug rule.
// Returns the trimmed name to store.
func validateIdentityServerName(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if n := identityUTF16Len(trimmed); n < 6 || n > 32 {
		return "", ErrInvalidServerNameLength
	}
	if len(slugifyIdentityServerName(trimmed)) < 6 {
		return "", ErrInvalidServerNameSlug
	}
	return trimmed, nil
}

// identityUTF16Len counts UTF-16 code units (JS .length): astral
// runes count twice.
func identityUTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// slugifyIdentityServerName mirrors Bun slugifyTeamServerName
// (validation.ts): NFKD, strip combining marks U+0300-U+036F,
// lowercase, [^a-z0-9]+ -> "-", trim "-", slice to 44, trim
// trailing "-". Go's stdlib has no Unicode normalization, so NFKD
// is approximated by identitySlugRune: runes whose decomposition
// is an ASCII letter/digit (plus combining marks) map to that
// ASCII base; compatibility forms (ligatures, fullwidth, circled
// digits, fractions, roman numerals) map as NFKD would; every
// other rune has no ASCII decomposition in NFKD either and falls
// through as a separator, exactly like the Bun regex. The result
// is pure [a-z0-9-], so byte length == UTF-16 length.
func slugifyIdentityServerName(value string) string {
	var out strings.Builder
	pendingDash := false
	emit := func(b byte) {
		switch {
		case b >= 'A' && b <= 'Z':
			b += 'a' - 'A'
			fallthrough
		case b >= 'a' && b <= 'z', b >= '0' && b <= '9':
			if pendingDash && out.Len() > 0 {
				out.WriteByte('-')
			}
			pendingDash = false
			out.WriteByte(b)
		default:
			pendingDash = true
		}
	}
	for _, r := range value {
		if r >= 0x0300 && r <= 0x036F {
			continue // combining mark stripped by Bun before slugging
		}
		if mapped, ok := identitySlugRune(r); ok {
			for i := 0; i < len(mapped); i++ {
				emit(mapped[i])
			}
			continue
		}
		emit(byte(0)) // separator: pendingDash via the default arm
		pendingDash = true
	}
	slug := out.String()
	if len(slug) > 44 {
		slug = strings.TrimRight(slug[:44], "-")
	}
	return slug
}

// identitySlugRune returns the NFKD-ASCII expansion of r when it
// has one ("" with ok=false means "no ASCII decomposition" — the
// caller treats it as a separator, Bun parity).
func identitySlugRune(r rune) (string, bool) {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return string(r), true
	}
	if base, ok := identityDecomposedBase[r]; ok {
		return base, true
	}
	// Compatibility forms.
	switch {
	case r >= 0xFF10 && r <= 0xFF19: // fullwidth digits
		return string([]byte{byte('0' + (r - 0xFF10))}), true
	case r >= 0xFF21 && r <= 0xFF3A: // fullwidth A-Z
		return string([]byte{byte('A' + (r - 0xFF21))}), true
	case r >= 0xFF41 && r <= 0xFF5A: // fullwidth a-z
		return string([]byte{byte('a' + (r - 0xFF41))}), true
	case r >= 0x2460 && r <= 0x2473: // circled digits 1..20
		return fmt.Sprint(r - 0x2460 + 1), true
	case r >= 0x2474 && r <= 0x2487: // parenthesized digits 1..20
		return fmt.Sprint(r - 0x2474 + 1), true
	case r == 0x2070: // superscript zero
		return "0", true
	case r == 0x2071: // superscript i
		return "i", true
	case r >= 0x2074 && r <= 0x2079: // superscript digits 4..9
		return string([]byte{byte('4' + (r - 0x2074))}), true
	case r >= 0x2080 && r <= 0x2089: // subscript digits
		return string([]byte{byte('0' + (r - 0x2080))}), true
	case r >= 0x2160 && r <= 0x216B: // roman numerals I..XII
		return identityRoman[r-0x2160], true
	case r >= 0x2170 && r <= 0x217B: // roman numerals i..xii
		return identityRoman[r-0x2170], true
	case r >= 0x00B2 && r <= 0x00B3: // ² ³
		return string([]byte{byte('0' + (r - 0x00B2 + 2))}), true
	case r == 0x00B9: // ¹
		return "1", true
	case r == 0x00BC:
		return "1/4", true
	case r == 0x00BD:
		return "1/2", true
	case r == 0x00BE:
		return "3/4", true
	}
	return "", false
}

var identityRoman = [...]string{
	"i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x", "xi", "xii",
}

// identityDecomposedBase maps precomposed Latin letters whose
// canonical decomposition is an ASCII base letter plus combining
// marks (the common NFKD cases for server names). Letters with no
// decomposition (ß, æ, ø, ð, þ, ł, đ, ŋ, ħ, ŧ, ĸ, Ŋ...) are
// absent on purpose: slugify treats them as separators, matching
// Bun's [^a-z0-9] replacement after normalization.
var identityDecomposedBase = map[rune]string{
	'À': "A", 'Á': "A", 'Â': "A", 'Ã': "A", 'Ä': "A", 'Å': "A",
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a",
	'Ç': "C", 'ç': "c",
	'È': "E", 'É': "E", 'Ê': "E", 'Ë': "E",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e",
	'Ì': "I", 'Í': "I", 'Î': "I", 'Ï': "I",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'Ñ': "N", 'ñ': "n",
	'Ò': "O", 'Ó': "O", 'Ô': "O", 'Õ': "O", 'Ö': "O",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o",
	'Ù': "U", 'Ú': "U", 'Û': "U", 'Ü': "U",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u",
	'Ý': "Y", 'ý': "y", 'ÿ': "y",
	'Ā': "A", 'ā': "a", 'Ă': "A", 'ă': "a", 'Ą': "A", 'ą': "a",
	'Ć': "C", 'ć': "c", 'Ĉ': "C", 'ĉ': "c", 'Ċ': "C", 'ċ': "c", 'Č': "C", 'č': "c",
	'Ď': "D", 'ď': "d",
	'Ē': "E", 'ē': "e", 'Ĕ': "E", 'ĕ': "e", 'Ė': "E", 'ė': "e", 'Ę': "E", 'ę': "e", 'Ě': "E", 'ě': "e",
	'Ĝ': "G", 'ĝ': "g", 'Ğ': "G", 'ğ': "g", 'Ġ': "G", 'ġ': "g", 'Ģ': "G", 'ģ': "g",
	'Ĥ': "H", 'ĥ': "h",
	'Ĩ': "I", 'ĩ': "i", 'Ī': "I", 'ī': "i", 'Ĭ': "I", 'ĭ': "i", 'Į': "I", 'į': "i", 'İ': "I",
	'Ĳ': "IJ", 'ĳ': "ij",
	'Ĵ': "J", 'ĵ': "j",
	'Ķ': "K", 'ķ': "k",
	'Ĺ': "L", 'ĺ': "l", 'Ļ': "L", 'ļ': "l", 'Ľ': "L", 'ľ': "l", 'ŀ': "l",
	'Ń': "N", 'ń': "n", 'Ņ': "N", 'ņ': "n", 'Ň': "N", 'ň': "n",
	'Ō': "O", 'ō': "o", 'Ŏ': "O", 'ŏ': "o", 'Ő': "O", 'ő': "o",
	'Œ': "OE", 'œ': "oe",
	'Ŕ': "R", 'ŕ': "r", 'Ŗ': "R", 'ŗ': "r", 'Ř': "R", 'ř': "r",
	'Ś': "S", 'ś': "s", 'Ŝ': "S", 'ŝ': "s", 'Ş': "S", 'ş': "s", 'Š': "S", 'š': "s",
	'Ţ': "T", 'ţ': "t", 'Ť': "T", 'ť': "t",
	'Ũ': "U", 'ũ': "u", 'Ū': "U", 'ū': "u", 'Ŭ': "U", 'ŭ': "u", 'Ů': "U", 'ů': "u", 'Ű': "U", 'ű': "u", 'Ų': "U", 'ų': "u",
	'Ŷ': "Y", 'ŷ': "y", 'Ÿ': "Y",
	'Ź': "Z", 'ź': "z", 'Ż': "Z", 'ż': "z", 'Ž': "Z", 'ž': "z",
	'ſ': "s",
	// Latin ligatures (compatibility decompositions).
	'ﬀ': "ff", 'ﬁ': "fi", 'ﬂ': "fl", 'ﬃ': "ffi", 'ﬄ': "ffl", 'ﬅ': "st", 'ﬆ': "st",
}
