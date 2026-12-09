// MCP producers (lane mcp_producers): the real store-backed
// producers behind the mcp_tail seams (MCPTailServersProducer,
// MCPTailAccessProducer, MCPTailSignInsProducer in
// mcp_tail_caps.go). Entry points: LoadMCPProducersStore (the
// persistent store) and the NewMCPProducers*Producer constructors
// plus the WithMCPProducers attach in mcp_producers_attach.go.
//
// Fork evidence at the pin (5221b9a, read-only):
//
//   - Servers: McpServerStore (src/backend/mcp-server-store.ts) over
//     SQLite projection_mcp_servers: save applies
//     normalizeMcpConfig + mcpConfigErrors (ipc-mcp-servers.ts:
//     trimmed name 1..80, reserved names openbot/openbot_browser/
//     computer_use, stdio needs a command, http needs an http(s)
//     URL and token-shaped header names), the 100-server limit
//     (INPUT_LIMITS.mcpServers), unique name, and gone-id errors
//     (error.backend.mcpServerGone/NameTaken/Limit). New ids are
//     `mcp-<uuid>` (createMcpServerId). setEnabled on an unknown id
//     answers the same gone error; remove is idempotent.
//   - Visibility/masking (route-mcp.ts + mcp-member-access.ts):
//     canAdministerServer callers see everything; a member sees a
//     server by level — none hides it, use masks non-empty
//     env/header values with MASKED_MCP_SECRET, manage shows it
//     whole; saves restore masked secrets from the stored row;
//     test of a stored row by a non-manage member probes the STORED
//     config. Mutations of a row require manage (403
//     error.team.mcpServerNotYours). New rows get an owner record
//     (mcp-server-owners-store.ts) when the owners option exists.
//   - Access (mcp-access-store.ts): {revision, servers} in
//     openbot-mcp-access-v1.json; DEFAULT_MCP_SERVER_ACCESS is
//     {agents:null, everyone:"use", roles:{}}; a set checks the
//     revision (McpAccessStale -> route-level 409), prunes entries
//     of servers that no longer exist, dedupes agents
//     (copyMcpServerAccess) and bumps revision by 1. The level of a
//     member is "manage" for admins and for the server's owner,
//     else max(everyone, roles containing the member) by rank.
//     Snapshot includes the full servers map only for non-member
//     roles (member.role === "member" answers {revision, mine}).
//   - Sign-ins (mcp-gateway.ts signIns/signOut/signInApp*,
//     mcp-oauth-provider.ts): the list covers http rows only,
//     signedIn comes from the OAuth record store keyed by
//     mcpOAuthAccountKey = normalizeResource(url) +
//     `#account-<id>` fragment (mcp-accounts.ts
//     /^#account-[A-Za-z0-9-]{1,64}$/). normalizeResource accepts
//     only https (or loopback http) and drops the hash. The
//     sign-in app needs an http row, a non-blank trimmed clientId;
//     clientId/scope are stored trimmed, a null secret keeps the
//     saved one, an empty secret clears it; the secret lives in
//     the cipher-sealed OAuth record (mcp-oauth-store.ts), here
//     sealed with the host obk1 cipher, never in plaintext and
//     never in a response shape.
//
// Divergences from Bun, deliberate and documented:
//
//   - One JSON file (openbot-mcp-producers-v1.json, 0600) holds
//     servers+access+owners+sign-in flags+sign-in apps instead of
//     SQLite + two preference files + the sealed OAuth envelope
//     (the AgentAccessStore file precedent in this host). Server
//     configs in the file carry env/header values in plaintext
//     like Bun's SQLite columns; only the OAuth client secret is
//     sealed, mirroring Bun's encrypted OAuth store.
//   - A stored server row that fails the wire bounds on load is
//     dropped (Bun disables the row and keeps it listed). The
//     file is written only by this producer, so a dropped row
//     means corruption or a hand-edited file.
//   - Member-created rows do not get Bun's limitNewServer entry
//     (agents limited to the member's managed agents): this host
//     has no newServerScope producer. The owner record IS written,
//     so the creator manages the row; the access entry stays the
//     default until an admin sets it.
//   - isAgentMemoryAppServerId fixed ids have no producer in this
//     host: a non-empty unknown id on save always answers the
//     gone error.
//   - URL normalization for sign-in keys uses net/url canonical
//     form instead of the JS URL serializer; equal inputs still
//     produce equal keys, exotic spellings may differ from Bun.
package teamapi

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// MCPProducersFileName is the producers preference file (userData).
const MCPProducersFileName = "openbot-mcp-producers-v1.json"

// mcpProducersServersLimit is INPUT_LIMITS.mcpServers.
const mcpProducersServersLimit = 100

// mcpProducersMaskedSecret is MASKED_MCP_SECRET (ipc-mcp-servers.ts):
// eight U+2022 bullets.
var mcpProducersMaskedSecret = strings.Repeat("•", 8)

// Bun error texts (fork i18n en, error.backend/error.team).
const (
	mcpProducersGoneText        = "This MCP server no longer exists."
	mcpProducersLimitText       = "OpenBot keeps up to 100 MCP servers."
	mcpProducersNotYoursText    = "Only the person who added this MCP server, or an admin, can change it."
	mcpProducersAppNoServerText = "Save this MCP server as a URL server before you add a sign-in app."
	mcpProducersAppClientIDText = "Enter the client ID of the sign-in app."
	mcpProducersUnavailableText = "This computer cannot keep a sign-in app."
	mcpProducersNoTestText      = "MCP server testing is not available on this host."
	mcpProducersNoSignInText    = "MCP sign-in is not available on this host."
	mcpProducersNoSecretText    = "MCP sign-in app secrets are not available on this host."
)

// mcpProducersReservedNameLower covers RESERVED_MCP_SERVER_NAMES
// plus COMPUTER_USE_MCP_SERVER_NAME (compared trimmed+lowercased).
var mcpProducersReservedNames = map[string]bool{
	"openbot": true, "openbot_browser": true, "computer_use": true,
}

// mcpProducersHeaderNamePattern is isMcpHeaderName's token shape.
var mcpProducersHeaderNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// mcpProducersAccountFragmentPattern is MCP_ACCOUNT_FRAGMENT
// (mcp-accounts.ts, applied to the trimmed "#..." tail).
var mcpProducersAccountFragmentPattern = regexp.MustCompile(`^#account-[A-Za-z0-9-]{1,64}$`)

// ErrMCPProducersNotYours is the route-level 403 (Bun
// error.team.mcpServerNotYours).
var ErrMCPProducersNotYours = &Error{Code: "forbidden", Message: mcpProducersNotYoursText, Status: http.StatusForbidden}

// ---------------------------------------------------------------------
// Persistent store (one 0600 JSON file, load-once, write-on-mutate)
// ---------------------------------------------------------------------

// mcpProducersAppRecord is one saved sign-in app, keyed by the
// sign-in resource key. SecretSealed holds the obk1-sealed client
// secret ("" = none saved); the plaintext never touches disk here.
type mcpProducersAppRecord struct {
	ClientID     string `json:"clientId"`
	Scope        string `json:"scope"`
	SecretSealed string `json:"secretSealed"`
}

// mcpProducersFile is the on-disk shape (version 1).
type mcpProducersFile struct {
	Version        int                              `json:"version"`
	Servers        []MCPTailServerConfig            `json:"servers"`
	AccessRevision int                              `json:"accessRevision"`
	Access         map[string]MCPTailServerAccess   `json:"access"`
	Owners         map[string]string                `json:"owners"`
	SignIns        map[string]bool                  `json:"signIns"`
	SignInApps     map[string]mcpProducersAppRecord `json:"signInApps"`
}

func mcpProducersEmptyFile() mcpProducersFile {
	return mcpProducersFile{
		Version: 1, Servers: []MCPTailServerConfig{},
		Access: map[string]MCPTailServerAccess{}, Owners: map[string]string{},
		SignIns: map[string]bool{}, SignInApps: map[string]mcpProducersAppRecord{},
	}
}

// MCPProducersStore is the persistent MCP producers store: one
// JSON file under the daemon's userData dir (tests use TempDir).
// A missing file reads as the empty store; a corrupt or foreign
// file is a load error (the attach then wires nothing — gated —
// instead of silently discarding saved servers). Safe for
// concurrent use; every mutation persists atomically (0600)
// before it becomes visible.
type MCPProducersStore struct {
	Path   string
	cipher *store.Cipher

	mu   sync.Mutex
	file mcpProducersFile
}

// LoadMCPProducersStore loads (or initializes empty) the store in
// dir. cipher seals sign-in-app client secrets; it may be nil, in
// which case secret-bearing app saves are refused honestly.
func LoadMCPProducersStore(dir string, cipher *store.Cipher) (*MCPProducersStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("mcp_producers: store dir is empty")
	}
	s := &MCPProducersStore{Path: dir + string(os.PathSeparator) + MCPProducersFileName, cipher: cipher, file: mcpProducersEmptyFile()}
	var f mcpProducersFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("mcp_producers: load %s: %w", MCPProducersFileName, err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("mcp_producers: load %s: foreign version %d", MCPProducersFileName, f.Version)
	}
	s.file = mcpProducersSanitizeFile(f)
	return s, nil
}

// mcpProducersSanitizeFile projects a decoded file onto the valid
// subset: wire-valid server rows in order, sanitized access
// entries (invalid ones dropped to the default), owners with
// non-empty member ids, true sign-in flags, app records with
// bounded clientId/scope.
func mcpProducersSanitizeFile(f mcpProducersFile) mcpProducersFile {
	out := mcpProducersEmptyFile()
	out.AccessRevision = f.AccessRevision
	if out.AccessRevision < 0 {
		out.AccessRevision = 0
	}
	for _, cfg := range f.Servers {
		if mcpProducersStoredConfigOK(cfg) {
			out.Servers = append(out.Servers, mcpProducersCloneConfig(cfg))
		}
	}
	for id, entry := range f.Access {
		if clean, ok := mcpProducersSanitizeAccess(entry); ok {
			out.Access[id] = clean
		}
	}
	for id, member := range f.Owners {
		if member != "" {
			out.Owners[id] = member
		}
	}
	for key, signedIn := range f.SignIns {
		if signedIn {
			out.SignIns[key] = true
		}
	}
	for key, app := range f.SignInApps {
		if utf16Len(app.ClientID) <= mcpTailClientIDMax && utf16Len(app.Scope) <= mcpTailScopeMax {
			out.SignInApps[key] = app
		}
	}
	return out
}

// cloneLocked deep-copies the in-memory file for a mutate-then-
// commit step. Caller holds s.mu.
func (s *MCPProducersStore) cloneLocked() mcpProducersFile {
	src := s.file
	next := mcpProducersEmptyFile()
	next.AccessRevision = src.AccessRevision
	next.Servers = make([]MCPTailServerConfig, 0, len(src.Servers))
	for _, cfg := range src.Servers {
		next.Servers = append(next.Servers, mcpProducersCloneConfig(cfg))
	}
	for id, entry := range src.Access {
		next.Access[id] = mcpProducersCloneAccess(entry)
	}
	for id, member := range src.Owners {
		next.Owners[id] = member
	}
	for key, v := range src.SignIns {
		next.SignIns[key] = v
	}
	for key, app := range src.SignInApps {
		next.SignInApps[key] = app
	}
	return next
}

// commitLocked persists next atomically and only then swaps it
// in, so a failed write leaves the live state untouched. Caller
// holds s.mu.
func (s *MCPProducersStore) commitLocked(next mcpProducersFile) error {
	if err := store.WriteJSONAtomic(s.Path, next, 0o600); err != nil {
		return fmt.Errorf("mcp_producers: persist: %w", err)
	}
	s.file = next
	return nil
}

// ---------------------------------------------------------------------
// Config validation / normalization (ipc-mcp-servers.ts)
// ---------------------------------------------------------------------

// mcpProducersCloneConfig copies the slice fields so callers can
// never alias the stored row.
func mcpProducersCloneConfig(cfg MCPTailServerConfig) MCPTailServerConfig {
	out := cfg
	out.Args = append([]string(nil), cfg.Args...)
	out.Env = append([]MCPTailKeyValue(nil), cfg.Env...)
	out.EnvPassthrough = append([]string(nil), cfg.EnvPassthrough...)
	out.Headers = append([]MCPTailKeyValue(nil), cfg.Headers...)
	if out.Args == nil {
		out.Args = []string{}
	}
	if out.Env == nil {
		out.Env = []MCPTailKeyValue{}
	}
	if out.EnvPassthrough == nil {
		out.EnvPassthrough = []string{}
	}
	if out.Headers == nil {
		out.Headers = []MCPTailKeyValue{}
	}
	return out
}

func mcpProducersCloneAccess(entry MCPTailServerAccess) MCPTailServerAccess {
	out := MCPTailServerAccess{Everyone: entry.Everyone, Roles: map[string]string{}}
	if entry.Agents != nil {
		agents := append([]string(nil), (*entry.Agents)...)
		if agents == nil {
			agents = []string{}
		}
		out.Agents = &agents
	}
	for id, level := range entry.Roles {
		out.Roles[id] = level
	}
	return out
}

func mcpProducersNormalizePairs(pairs []MCPTailKeyValue) []MCPTailKeyValue {
	out := make([]MCPTailKeyValue, 0, len(pairs))
	for _, pair := range pairs {
		key := strings.TrimSpace(pair.Key)
		if key != "" {
			out = append(out, MCPTailKeyValue{Key: key, Value: pair.Value})
		}
	}
	return out
}

// mcpProducersNormalizeConfig is normalizeMcpConfig: trim the
// name, keep only the transport-relevant fields, drop blank
// args/env entries (stdio) — the stored row is canonical.
func mcpProducersNormalizeConfig(cfg MCPTailServerConfig) MCPTailServerConfig {
	out := mcpProducersCloneConfig(cfg)
	out.Name = strings.TrimSpace(out.Name)
	if out.Transport == "stdio" {
		out.Command = strings.TrimSpace(out.Command)
		args := make([]string, 0, len(out.Args))
		for _, arg := range out.Args {
			if strings.TrimSpace(arg) != "" {
				args = append(args, arg)
			}
		}
		out.Args = args
		out.Env = mcpProducersNormalizePairs(out.Env)
		passthrough := make([]string, 0, len(out.EnvPassthrough))
		for _, name := range out.EnvPassthrough {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				passthrough = append(passthrough, trimmed)
			}
		}
		out.EnvPassthrough = passthrough
		out.WorkingDirectory = strings.TrimSpace(out.WorkingDirectory)
		out.URL = ""
		out.Headers = []MCPTailKeyValue{}
	} else {
		out.Command = ""
		out.Args = []string{}
		out.Env = []MCPTailKeyValue{}
		out.EnvPassthrough = []string{}
		out.WorkingDirectory = ""
		out.URL = strings.TrimSpace(out.URL)
		out.Headers = mcpProducersNormalizePairs(out.Headers)
	}
	return out
}

// mcpProducersConfigError is mcpConfigErrors' first error in the
// store's check order (name, command, url, headers), or "" when
// the config is valid. The route codec already bounded the wire
// lengths; this is the semantic half.
func mcpProducersConfigError(cfg MCPTailServerConfig) string {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return "Enter a name for this MCP server."
	}
	if utf16Len(name) > mcpTailNameMax {
		return fmt.Sprintf("Use %d characters or fewer for the name.", mcpTailNameMax)
	}
	if mcpProducersReservedNames[strings.ToLower(name)] {
		return fmt.Sprintf("OpenBot already uses the name %s.", name)
	}
	if cfg.Transport == "stdio" {
		if strings.TrimSpace(cfg.Command) == "" {
			return "Enter the command that launches this server."
		}
		return ""
	}
	if !mcpProducersIsHTTPURL(cfg.URL) {
		return "Enter an http or https address."
	}
	for _, header := range cfg.Headers {
		if key := strings.TrimSpace(header.Key); key != "" && !mcpProducersHeaderNamePattern.MatchString(key) {
			return "Header names cannot contain spaces or symbols such as : ( ) /. Use a name such as Authorization, and put the key or token in Value."
		}
	}
	return ""
}

func mcpProducersIsHTTPURL(text string) bool {
	u, err := url.Parse(strings.TrimSpace(text))
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// mcpProducersStoredConfigOK is the isMcpServerConfig wire check
// used to sanitize rows on load.
func mcpProducersStoredConfigOK(cfg MCPTailServerConfig) bool {
	if cfg.ID == "" || utf16Len(cfg.ID) > mcpTailIdentifierMax ||
		utf16Len(cfg.Name) > mcpTailNameMax ||
		(cfg.Transport != "stdio" && cfg.Transport != "http") ||
		utf16Len(cfg.Command) > mcpTailCommandMax ||
		len(cfg.Args) > mcpTailArgsMax ||
		len(cfg.Env) > mcpTailEnvMax ||
		len(cfg.EnvPassthrough) > mcpTailEnvPassthroughMax ||
		utf16Len(cfg.WorkingDirectory) > mcpTailWorkDirMax ||
		utf16Len(cfg.URL) > mcpTailURLMax ||
		len(cfg.Headers) > mcpTailHeadersMax {
		return false
	}
	for _, arg := range cfg.Args {
		if utf16Len(arg) > mcpTailArgMax {
			return false
		}
	}
	for _, pair := range cfg.Env {
		if utf16Len(pair.Key) > mcpTailPairKeyMax || utf16Len(pair.Value) > mcpTailPairValueMax {
			return false
		}
	}
	for _, name := range cfg.EnvPassthrough {
		if utf16Len(name) > mcpTailPairKeyMax {
			return false
		}
	}
	for _, pair := range cfg.Headers {
		if utf16Len(pair.Key) > mcpTailPairKeyMax || utf16Len(pair.Value) > mcpTailPairValueMax {
			return false
		}
	}
	return true
}

// mcpProducersSanitizeAccess projects one stored access entry:
// deduped agents (copyMcpServerAccess), valid levels only.
func mcpProducersSanitizeAccess(entry MCPTailServerAccess) (MCPTailServerAccess, bool) {
	if !mcpTailLevel(entry.Everyone) || len(entry.Roles) > mcpTailAccessRolesMax {
		return MCPTailServerAccess{}, false
	}
	out := MCPTailServerAccess{Everyone: entry.Everyone, Roles: map[string]string{}}
	if entry.Agents != nil {
		if len(*entry.Agents) > mcpTailAccessAgentsMax {
			return MCPTailServerAccess{}, false
		}
		agents := make([]string, 0, len(*entry.Agents))
		seen := map[string]bool{}
		for _, id := range *entry.Agents {
			if id == "" || utf16Len(id) > mcpTailIdentifierMax {
				return MCPTailServerAccess{}, false
			}
			if !seen[id] {
				seen[id] = true
				agents = append(agents, id)
			}
		}
		out.Agents = &agents
	}
	for id, level := range entry.Roles {
		if id == "" || utf16Len(id) > mcpTailIdentifierMax || !mcpTailLevel(level) {
			return MCPTailServerAccess{}, false
		}
		out.Roles[id] = level
	}
	return out, true
}

func mcpProducersDefaultAccess() MCPTailServerAccess {
	return MCPTailServerAccess{Agents: nil, Everyone: mcpTailLevelUse, Roles: map[string]string{}}
}

func mcpProducersLevelRank(level string) int {
	switch level {
	case mcpTailLevelNone:
		return 0
	case mcpTailLevelUse:
		return 1
	default:
		return 2
	}
}

// ---------------------------------------------------------------------
// Caller levels + visibility (mcp-member-access.ts semantics)
// ---------------------------------------------------------------------

// mcpProducersAdminCaller reports whether the caller administers
// the server (Bun canAdministerServer, or the local socket): those
// callers see and manage everything. A remote peer is a member
// subject when its role is "member" — and also when the role is
// unknown (""), because an unattested remote member must not
// inherit admin sight: only the local socket (no member id) is
// sight-full by default. This is the one place the Go peer model
// (owner/admin/member/"") maps onto the Bun role model.
func mcpProducersAdminCaller(caller MCPTailCaller) bool {
	if caller.MemberID == "" {
		return true
	}
	return caller.Role == "owner" || caller.Role == "admin"
}

// mcpProducersLevel is mcpAccessLevel for one server: admin or
// owner -> manage; else max(everyone, member's role entries).
func mcpProducersLevel(f mcpProducersFile, caller MCPTailCaller, serverID string, roles []AgentAccessRole) string {
	if mcpProducersAdminCaller(caller) {
		return mcpTailLevelManage
	}
	if owner, ok := f.Owners[serverID]; ok && owner == caller.MemberID && caller.MemberID != "" {
		return mcpTailLevelManage
	}
	entry, ok := f.Access[serverID]
	if !ok {
		entry = mcpProducersDefaultAccess()
	}
	level := entry.Everyone
	for _, role := range roles {
		if mcpProducersLevelRank(level) == 2 {
			break
		}
		member := false
		for _, id := range role.MemberIDs {
			if id == caller.MemberID {
				member = true
				break
			}
		}
		if !member {
			continue
		}
		if granted, ok := entry.Roles[role.ID]; ok && mcpProducersLevelRank(granted) > mcpProducersLevelRank(level) {
			level = granted
		}
	}
	return level
}

func mcpProducersMaskedConfig(cfg MCPTailServerConfig) MCPTailServerConfig {
	out := mcpProducersCloneConfig(cfg)
	mask := func(pairs []MCPTailKeyValue) []MCPTailKeyValue {
		for i := range pairs {
			if pairs[i].Value != "" {
				pairs[i].Value = mcpProducersMaskedSecret
			}
		}
		return pairs
	}
	out.Env = mask(out.Env)
	out.Headers = mask(out.Headers)
	return out
}

// mcpProducersRestoreMasked is restoreMaskedMcpSecrets: masked
// values sent back by the client are replaced with the stored
// secret for the same key (a masked value whose key vanished
// stays masked — it then saves as the literal mask, like Bun).
func mcpProducersRestoreMasked(cfg MCPTailServerConfig, rows []MCPTailServerConfig) MCPTailServerConfig {
	var stored *MCPTailServerConfig
	for i := range rows {
		if rows[i].ID == cfg.ID {
			stored = &rows[i]
			break
		}
	}
	if stored == nil {
		return cfg
	}
	out := mcpProducersCloneConfig(cfg)
	restore := func(sent, kept []MCPTailKeyValue) []MCPTailKeyValue {
		for i := range sent {
			if sent[i].Value != mcpProducersMaskedSecret {
				continue
			}
			for _, candidate := range kept {
				if candidate.Key == sent[i].Key {
					sent[i].Value = candidate.Value
					break
				}
			}
		}
		return sent
	}
	out.Env = restore(out.Env, stored.Env)
	out.Headers = restore(out.Headers, stored.Headers)
	return out
}

func mcpProducersIndexOf(rows []MCPTailServerConfig, id string) int {
	for i := range rows {
		if rows[i].ID == id {
			return i
		}
	}
	return -1
}

// visibleLocked projects the stored rows for one caller. Caller
// holds s.mu (or works on a snapshot clone).
func mcpProducersVisible(f mcpProducersFile, caller MCPTailCaller, roles []AgentAccessRole) []MCPTailServerConfig {
	out := make([]MCPTailServerConfig, 0, len(f.Servers))
	for _, cfg := range f.Servers {
		if mcpProducersAdminCaller(caller) {
			out = append(out, mcpProducersCloneConfig(cfg))
			continue
		}
		switch mcpProducersLevel(f, caller, cfg.ID, roles) {
		case mcpTailLevelNone:
			continue
		case mcpTailLevelManage:
			out = append(out, mcpProducersCloneConfig(cfg))
		default:
			out = append(out, mcpProducersMaskedConfig(cfg))
		}
	}
	return out
}

// ---------------------------------------------------------------------
// Sign-in keys (mcp-oauth-provider.ts / mcp-accounts.ts)
// ---------------------------------------------------------------------

// mcpProducersNormalizeResource is normalizeResource: https (or
// loopback http) only, hash dropped. "" when the URL is not a
// sign-in resource at all.
func mcpProducersNormalizeResource(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	loopback := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return ""
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// mcpProducersAccountFragment is mcpAccountFragment applied to
// the raw text (first '#', trimmed tail matches the pattern).
func mcpProducersAccountFragment(raw string) string {
	idx := strings.Index(raw, "#")
	if idx < 0 {
		return ""
	}
	fragment := strings.TrimSpace(raw[idx:])
	if mcpProducersAccountFragmentPattern.MatchString(fragment) {
		return fragment
	}
	return ""
}

// mcpProducersSignInKey is mcpOAuthAccountKey with the Bun
// fallback to the raw URL when normalization fails.
func mcpProducersSignInKey(raw string) string {
	resource := mcpProducersNormalizeResource(raw)
	if resource == "" {
		return strings.TrimSpace(raw)
	}
	if fragment := mcpProducersAccountFragment(raw); fragment != "" {
		return resource + fragment
	}
	return resource
}

// mcpProducersAddressKey is serverAddress (normalizeResource or
// the raw URL): two rows share a sign-in address when their keys
// match, account fragments aside.
func mcpProducersAddressKey(raw string) string {
	if resource := mcpProducersNormalizeResource(raw); resource != "" {
		return resource
	}
	return raw
}
