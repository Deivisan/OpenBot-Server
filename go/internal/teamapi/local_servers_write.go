// Local servers, write slice (local-servers-v1, inventory §6
// admin/host lane L3): the create/delete producers over the Bun
// local-server registry file, next to the read-only list in
// host_resources_local_servers.go.
//
// Wire contract (team-protocol/local-servers-v1.ts):
//   - POST /v1/admin/host/local-servers/create {name} ->
//     {serverId, name, published}
//   - POST /v1/admin/host/local-servers/delete {serverId} -> {}
//   - POST /v1/admin/host/local-servers {} -> list (read lane)
//
// What the Bun producer does (local-servers/local-servers.ts):
// create() trims the name, validates it with validateServerName
// (team-store.ts: 6..32 UTF-16 units trimmed, slug of at least 6),
// refuses at LOCAL_SERVER_LIMIT (5) registry entries, mints a
// 32-byte secret (base64url), seals it with the secret-storage
// cipher and stores the entry {id: randomUUID, name, createdAt,
// encryptedSecret: cipher.encrypt(secret) base64, serverId: null,
// fingerprint: null, publicKey: null} through LocalServerRegistry,
// then spawns a supervised child server process, waits for its
// ready line, pins {serverId, fingerprint, publicKey} into the
// entry (registry.update, #pin), attaches it and publishes it.
// delete() stops the child, trashes its folders, removes the entry
// remembering its serverId in removedHostIds (the account-removal
// queue), and detaches it. Unknown serverId answers
// localServerNotFound, which the route maps to 409.
//
// What this host does (registry-only producer, the Rust host_files
// precedent): there is no child-process supervisor here, so create
// writes the registry entry exactly as the Bun writes it before
// spawning — same file (openbot-local-servers-v1.json in userData),
// same entry shape and key order ({version, servers,
// removedHostIds?} / {id, name, createdAt, encryptedSecret,
// serverId, fingerprint, publicKey}), ids minted per Bun
// (randomUUID) and the secret sealed per Bun (32 random bytes as
// base64url, sealed with store.Cipher.Seal — the obk1 file-key
// envelope, base64, the headless spelling of the Bun
// secret-storage cipher) — but spawns nothing and publishes
// nothing: published is always false and no child ever registers.
// Because no child assigns one, the wire serverId is minted at
// create (a second UUID, distinct from the entry id); delete
// finds the entry by that serverId and removes it, remembering
// the id in removedHostIds exactly like the Bun registry.remove.
// fingerprint/publicKey stay null until a pin lands through
// pinLocalServer (the registry.update mirror of Bun #pin), which
// only a future supervisor producer can honestly call — there is
// no wire update route in the contract. The encryptedSecret is
// sealed on create and preserved byte-for-byte by every later
// rewrite; it is never decoded (outside the cipher's own Open in
// tests), logged, or served.
//
// Errors mirror the Bun route mapping (route-local-servers.ts):
// parse-level failures (exact-body shape, non-string fields, the
// codec bounds string(120)/identifier) are 400; producer outcomes
// that Bun throws as source-text errors are 409 — invalid server
// name via validateServerName, the limit, unknown serverId on
// delete, identity mismatch on pin, and an unreadable registry
// (Bun: LocalServerRegistry goes read-only after a failed parse
// and refuses writes; this host likewise refuses to write over a
// file it cannot fully decode, and never overwrites it). A
// missing registry file starts empty, like the Bun load.
//
// Gating mirrors Bun requireOwner (route-local-servers.ts), the
// read lane's precedent: the Admin flag stops remote non-admins
// at the dispatcher and the handler refuses remote non-owner
// peers with 403 owner_required; the local socket is never gated.
//
// Announce policy: WithLocalServersWrite registers create/delete
// (and the list route too when the read attach has not run yet),
// then announces local-servers-v1 ONLY when all three routes
// serve and a sealing cipher is available — announcing without
// the cipher would advertise a create that cannot honestly store
// its secret. WithLocalServers alone still announces nothing and
// create/delete stay 404, exactly as the read lane left them.
package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Local-server write routes (local-servers-v1.ts LOCAL_SERVERS_ROUTES).
const (
	LocalServersCreateRoute = "/v1/admin/host/local-servers/create"
	LocalServersDeleteRoute = "/v1/admin/host/local-servers/delete"
)

// Bounds: the wire codec name = string(120) and identifier (128
// UTF-16 units) for parse-level 400s, and the producer's
// validateServerName bounds (INPUT_LIMITS.serverNameMin/Max =
// 6/32 UTF-16 units over the trimmed name, slug at least 6 of
// TEAM_HOST_SLUG_MAX_LENGTH-capped slugifyTeamServerName) for the
// semantic 409s.
const (
	localServerCreateNameMaxUTF16 = 120
	localServerNameMinUTF16       = 6
	localServerNameMaxUTF16       = 32
	localServerSlugMinUTF16       = 6
	localServerSlugMaxUTF16       = 44
	localServerSecretBytes        = 32 // Bun randomBytes(32)
	localServerIdentifierMaxUTF16 = 128
)

// localServerEntryIDPattern is the Bun registry folderId pattern
// (local-server-registry.ts): a lowercase-hex UUID in any version.
var localServerEntryIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// errLocalServersRegistryUnreadable marks a registry file this
// lane refuses to write over (missing is empty; corrupt, wrong
// version or malformed entries are unreadable, like the Bun
// registry going read-only). Its message never carries file
// contents.
var errLocalServersRegistryUnreadable = errors.New("local server registry is unreadable")

// localServerConflict is a Bun source-text producer failure the
// route answers 409 (limit, not-found, invalid name, read-only).
func localServerConflict(message string) *Error {
	return &Error{Code: "conflict", Message: message, Status: http.StatusConflict}
}

// LocalServersWriteDeps is the attach surface for
// WithLocalServersWrite. Dir is userData (the registry file and
// the secret-storage key live there). Cipher seals the created
// secrets; when nil the attach resolves store.EnsureCipher over
// Dir (creating the key file on first use, like the Bun
// secret-storage cipher) and stays unannounced when that fails.
type LocalServersWriteDeps struct {
	Dir    string
	Cipher *store.Cipher
}

// WithLocalServersWrite appends the create/delete routes (plus
// the list route when WithLocalServers has not run) and announces
// local-servers-v1 when the full surface serves — see the file
// header. Call it once at startup, after WithLocalServers when
// both are used. It returns the capability names it announced,
// for the daemon to log.
func (r *Router) WithLocalServersWrite(deps LocalServersWriteDeps) []string {
	if deps.Dir == "" {
		return nil
	}
	cipher := deps.Cipher
	if cipher == nil {
		if ensured, err := store.EnsureCipher(store.KeyPath(deps.Dir)); err == nil {
			cipher = ensured
		}
	}
	svc := &localServersWriteService{
		path:   filepath.Join(deps.Dir, localServersRegistryFileName),
		cipher: cipher,
	}
	writeRoutes := []Route{
		{Method: "POST", Pattern: LocalServersCreateRoute, Capability: LocalServersCapability, Handler: svc.create, Admin: true},
		{Method: "POST", Pattern: LocalServersDeleteRoute, Capability: LocalServersCapability, Handler: svc.remove, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	hasRoute := func(pattern string) bool {
		for _, route := range r.routes {
			if route.Method == "POST" && route.Pattern == pattern && route.Handler != nil {
				return true
			}
		}
		return false
	}
	if !hasRoute(LocalServersListRoute) {
		r.routes = append(r.routes, Route{
			Method:     "POST",
			Pattern:    LocalServersListRoute,
			Capability: LocalServersCapability,
			Handler:    localServersListHandler(LocalServersDeps{Dir: deps.Dir}),
			Admin:      true,
		})
	}
	for _, route := range writeRoutes {
		if !hasRoute(route.Pattern) {
			r.routes = append(r.routes, route)
		}
	}
	r.ensureCapabilityDefLocked(LocalServersCapability, routeRefsOf([]Route{
		{Method: "POST", Pattern: LocalServersListRoute},
		{Method: "POST", Pattern: LocalServersCreateRoute},
		{Method: "POST", Pattern: LocalServersDeleteRoute},
	}))
	if cipher != nil && hasRoute(LocalServersListRoute) && hasRoute(LocalServersCreateRoute) && hasRoute(LocalServersDeleteRoute) {
		r.setAnnouncedLocked(LocalServersCapability)
		return []string{LocalServersCapability}
	}
	return nil
}

// localServerStoredEntry is one registry entry in Bun file shape
// and key order (storedLocalServerSchema). EncryptedSecret is
// opaque sealed text here: carried verbatim, never decoded.
type localServerStoredEntry struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	CreatedAt       string  `json:"createdAt"`
	EncryptedSecret string  `json:"encryptedSecret"`
	ServerID        *string `json:"serverId"`
	Fingerprint     *string `json:"fingerprint"`
	PublicKey       *string `json:"publicKey"`
}

// localServersRegistryWriteFile is the on-disk registry the write
// lane maintains: {version:1, servers, removedHostIds?} — the
// removedHostIds key is omitted while empty, exactly like the Bun
// registry writer.
type localServersRegistryWriteFile struct {
	Version        int                      `json:"version"`
	Servers        []localServerStoredEntry `json:"servers"`
	RemovedHostIDs []string                 `json:"removedHostIds,omitempty"`
}

// localServersWriteService is the registry producer: one mutex
// serializes the read-modify-write cycle (Bun: the registry
// semaphore), the file is re-read per mutation (the read lane
// reads on demand too, so both lanes see one truth), and every
// write goes through store.WriteJSONAtomic at 0600.
type localServersWriteService struct {
	path   string
	cipher *store.Cipher
	mu     sync.Mutex
}

// create serves POST .../create {name} -> {serverId, name,
// published:false}. The name is trimmed, codec-bounded (400),
// then validated as Bun validateServerName (409); the secret is
// minted and sealed before any file write, and a missing cipher
// refuses honestly (400 unsupported) instead of storing anything
// weaker.
func (s *localServersWriteService) create(ctx context.Context, req Request) (Result, error) {
	if req.Peer.IsRemote() && req.Peer.Role != RoleOwner {
		return Result{}, errOwnerRequired()
	}
	raw, err := decodeExactBody(req.Body, "name")
	if err != nil {
		return Result{}, err
	}
	name, err := decodeRawString(raw, "name")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(name) > localServerCreateNameMaxUTF16 {
		return Result{}, errInvalid("name is too long")
	}
	trimmed := strings.TrimSpace(name)
	if err := validateLocalServerName(trimmed); err != nil {
		return Result{}, err
	}
	if s.cipher == nil {
		return Result{}, errUnsupported("local server secret storage unavailable")
	}
	secretBytes := make([]byte, localServerSecretBytes)
	if _, err := rand.Read(secretBytes); err != nil {
		return Result{}, localServerConflict("local server secret could not be generated")
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBytes)
	sealed, err := s.cipher.Seal(secret)
	if err != nil {
		return Result{}, localServerConflict("local server secret could not be sealed")
	}
	serverID := newUUID()
	entry := localServerStoredEntry{
		ID:              newUUID(),
		Name:            trimmed,
		CreatedAt:       nowRFC3339Millis(),
		EncryptedSecret: sealed,
		ServerID:        &serverID,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.loadForWrite()
	if err != nil {
		return Result{}, localServerConflict("local server registry is unreadable")
	}
	if len(file.Servers) >= LocalServerLimit {
		return Result{}, localServerConflict("local server limit reached")
	}
	file.Servers = append(file.Servers, entry)
	if err := s.save(file); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"serverId":  serverID,
		"name":      trimmed,
		"published": false,
	}}, nil
}

// remove serves POST .../delete {serverId} -> {}. It finds the
// entry by wire serverId (Bun findByServerId), removes it and
// remembers the id in removedHostIds (Bun registry.remove with
// the serverId), preserving every other entry — sealed secrets
// included — byte-for-byte. An unknown id is the Bun
// localServerNotFound conflict (409).
func (s *localServersWriteService) remove(ctx context.Context, req Request) (Result, error) {
	if req.Peer.IsRemote() && req.Peer.Role != RoleOwner {
		return Result{}, errOwnerRequired()
	}
	raw, err := decodeExactBody(req.Body, "serverId")
	if err != nil {
		return Result{}, err
	}
	serverID, err := decodeRawString(raw, "serverId")
	if err != nil {
		return Result{}, err
	}
	if serverID == "" || utf16Len(serverID) > localServerIdentifierMaxUTF16 || !validIdentifier(serverID) {
		return Result{}, errInvalid("serverId is invalid")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.loadForWrite()
	if err != nil {
		return Result{}, localServerConflict("local server registry is unreadable")
	}
	index := -1
	for i := range file.Servers {
		if file.Servers[i].ServerID != nil && *file.Servers[i].ServerID == serverID {
			index = i
			break
		}
	}
	if index < 0 {
		return Result{}, localServerConflict("local server not found")
	}
	kept := make([]localServerStoredEntry, 0, len(file.Servers)-1)
	kept = append(kept, file.Servers[:index]...)
	kept = append(kept, file.Servers[index+1:]...)
	file.Servers = kept
	removed := false
	for _, known := range file.RemovedHostIDs {
		if known == serverID {
			removed = true
			break
		}
	}
	if !removed {
		file.RemovedHostIDs = append(file.RemovedHostIDs, serverID)
	}
	if err := s.save(file); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// pinLocalServer is the registry.update mirror of Bun #pin: the
// first pin stamps {serverId, fingerprint, publicKey} onto the
// entry (opaque pass-through strings, stored verbatim); a later
// pin must match exactly or it answers the Bun
// identityNotVerified conflict and writes nothing. No wire route
// calls it today — a supervisor producer that registers a child
// would. The entry lookup is by registry id (Bun update), never
// by serverId.
func (s *localServersWriteService) pinLocalServer(entryID, serverID, fingerprint, publicKey string) *Error {
	if serverID == "" || fingerprint == "" || publicKey == "" {
		return localServerConflict("local server identity not verified")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.loadForWrite()
	if err != nil {
		return localServerConflict("local server registry is unreadable")
	}
	for i := range file.Servers {
		if file.Servers[i].ID != entryID {
			continue
		}
		entry := &file.Servers[i]
		if entry.ServerID == nil || entry.Fingerprint == nil || entry.PublicKey == nil {
			sid, fp, pk := serverID, fingerprint, publicKey
			entry.ServerID, entry.Fingerprint, entry.PublicKey = &sid, &fp, &pk
			if err := s.save(file); err != nil {
				return &Error{Code: "host_error", Message: "internal error", Status: http.StatusInternalServerError}
			}
			return nil
		}
		if *entry.ServerID != serverID || *entry.Fingerprint != fingerprint || *entry.PublicKey != publicKey {
			return localServerConflict("local server identity not verified")
		}
		return nil
	}
	return localServerConflict("local server not found")
}

// loadForWrite reads the registry for a mutation. A missing file
// is the empty registry (Bun ENOENT load); anything else that is
// not a fully decodable v1 registry — corrupt JSON, wrong
// version, malformed entry ids — is unreadable, and the caller
// refuses the write without touching the file.
func (s *localServersWriteService) loadForWrite() (localServersRegistryWriteFile, error) {
	var file localServersRegistryWriteFile
	if err := store.ReadJSON(s.path, &file); err != nil {
		if os.IsNotExist(err) {
			return localServersRegistryWriteFile{Version: 1, Servers: []localServerStoredEntry{}}, nil
		}
		return localServersRegistryWriteFile{}, errLocalServersRegistryUnreadable
	}
	if file.Version != 1 {
		return localServersRegistryWriteFile{}, errLocalServersRegistryUnreadable
	}
	for _, entry := range file.Servers {
		if !localServerEntryIDPattern.MatchString(entry.ID) {
			return localServersRegistryWriteFile{}, errLocalServersRegistryUnreadable
		}
	}
	if file.Servers == nil {
		file.Servers = []localServerStoredEntry{}
	}
	return file, nil
}

// save persists the registry atomically at 0600 (the file holds
// sealed secrets; Bun writes 0600 too). An empty servers list
// renders [] and an empty removedHostIds is omitted, both like
// the Bun writer.
func (s *localServersWriteService) save(file localServersRegistryWriteFile) error {
	if file.Servers == nil {
		file.Servers = []localServerStoredEntry{}
	}
	file.Version = 1
	return store.WriteJSONAtomic(s.path, file, 0o600)
}

// validateLocalServerName is Bun validateServerName over the
// already-trimmed name: 6..32 UTF-16 units and a slug of at
// least 6. Failures are the Bun route's 409s.
func validateLocalServerName(trimmed string) error {
	if n := utf16Len(trimmed); n < localServerNameMinUTF16 || n > localServerNameMaxUTF16 {
		return localServerConflict("Server name must contain between 6 and 32 characters.")
	}
	if utf16Len(localServerSlug(trimmed)) < localServerSlugMinUTF16 {
		return localServerConflict("Server name must form a valid hostname.")
	}
	return nil
}

// localServerSlug approximates Bun slugifyTeamServerName (NFKD,
// strip combining marks, lowercase, runs of non-[a-z0-9] to one
// '-', trim '-', cap 44, trim trailing '-'). Without x/text the
// NFKD step is approximated for Latin-1 letters (à..å→a and kin);
// rarer decompositions fall back to separators, which only
// matters for names made almost entirely of such letters.
func localServerSlug(name string) string {
	slug := make([]byte, 0, len(name))
	lastDash := true // also trims leading dashes
	for _, r := range name {
		if folded, ok := foldLocalServerSlugRune(r); ok {
			slug = append(slug, folded)
			lastDash = false
			continue
		}
		if !lastDash {
			slug = append(slug, '-')
			lastDash = true
		}
	}
	for len(slug) > 0 && slug[len(slug)-1] == '-' {
		slug = slug[:len(slug)-1]
	}
	if len(slug) > localServerSlugMaxUTF16 {
		slug = slug[:localServerSlugMaxUTF16]
		for len(slug) > 0 && slug[len(slug)-1] == '-' {
			slug = slug[:len(slug)-1]
		}
	}
	return string(slug)
}

// foldLocalServerSlugRune maps one rune to its slug byte (ASCII
// letters/digits pass lowercased; Latin-1 accented letters fold
// to their base letter), reporting false for separators.
func foldLocalServerSlugRune(r rune) (byte, bool) {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return byte(r), true
	case r >= 'A' && r <= 'Z':
		return byte(r + ('a' - 'A')), true
	case (r >= 0xC0 && r <= 0xC5) || (r >= 0xE0 && r <= 0xE5):
		return 'a', true
	case r == 0xC7 || r == 0xE7:
		return 'c', true
	case (r >= 0xC8 && r <= 0xCB) || (r >= 0xE8 && r <= 0xEB):
		return 'e', true
	case (r >= 0xCC && r <= 0xCF) || (r >= 0xEC && r <= 0xEF):
		return 'i', true
	case r == 0xD1 || r == 0xF1:
		return 'n', true
	case (r >= 0xD2 && r <= 0xD6) || r == 0xD8 || (r >= 0xF2 && r <= 0xF6) || r == 0xF8:
		return 'o', true
	case (r >= 0xD9 && r <= 0xDC) || (r >= 0xF9 && r <= 0xFC):
		return 'u', true
	case r == 0xDD || r == 0xFD:
		return 'y', true
	default:
		return 0, false
	}
}
