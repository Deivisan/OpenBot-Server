// MCP tail capabilities (lane mcp_tail): audit + consolidated attach
// for the MCP surfaces the parity inventory (§6 mcp, §9 mcp-v1 base,
// L4) still listed as served-but-unannounced. Entry point:
// WithMCPTailCapabilities (the established With* pattern — ensure the
// manifest def idempotently, upsert routes in place, announce ONLY
// with route + real producer + hermetic test).
//
// Per-capability ruling at the fork pin (5221b9a) and in this host:
//
//   - mcp-servers-v1 (base routes of mcp-v1.ts: list/save/delete/
//     toggle/test). Bun route-mcp.ts gates on the mcpServers option
//     (400 mcpUnsupported when absent or the peer did not claim
//     mcp-servers-v1); the headless host passes no mcpServers to
//     TeamApiServer (packages/server-headless/src/main.ts:1088-1167 —
//     the AgentService callback `mcpServers: () => []` at main.ts:662
//     is a credential callback, not the team-API option), and
//     #servedCapabilities announces it only with the option
//     (team-api-server.ts:3612). This host has NO user-MCP-servers
//     store and NO spawner for user configs: internal/mcp.Server is
//     the agent-tool bridge whose session/new entry carries a bearer
//     token (internal/mcp/mcp.go Servers()) in acp.MCPServer shape,
//     NOT the mcpServerConfigWire shape — listing it would leak the
//     bridge token to the app. So: gated 400, unannounced, until a
//     real MCPTailServersProducer is wired.
//   - mcp-access-v1 (POST /v1/mcp-access[/set]). Bun route-mcp-access.ts
//     needs mcpServers + mcpAccess options and both peer claims; the
//     producer is McpAccessControl over openbot-mcp-access-v1.json
//     (mcp-access-store.ts) plus the owners store. Neither exists
//     here. Gated 400, unannounced.
//   - mcp-sign-in-v1 (sign-in start/status/cancel, sign-out, sign-ins).
//     Bun route-mcp-sign-in.ts needs mcpServers + mcpSignIns
//     (McpHostSignIns: browser-tab OAuth flow with a 5-minute timeout).
//     No sign-in state machine exists here. Gated 400, unannounced.
//   - mcp-sign-in-app-v1 (sign-in-app get/save/remove). Same
//     mcpServers + mcpSignIns pair; the producer stores the OAuth
//     client app (id + saved-secret flag + scope). The secret itself
//     is never part of any response shape. Gated 400, unannounced.
//   - mcp-many-servers-v1: NO own routes — side projection raising
//     the servers/sign-ins list limit from the frozen 32 to 100
//     (mcp-many-servers-v1.ts; route-mcp.ts requireMcpListFits). Bun
//     has NO gate case for it, so the fallthrough announces it even
//     headless (team-api-server.ts:3891). Parity: announced here and
//     by WithMCPAdmin; the limit itself is enforced by the
//     producer-backed handlers below (409 past 32 without the peer
//     claim, past 100 with it).
//   - mcp-accounts-v1: NO own routes — side projection on sign-in
//     URLs (#account-<id> fragments, mcp-accounts.ts). Bun gate:
//     mcpServers + mcpSignIns (team-api-server.ts:3619-3620). The
//     fragment semantics live producer-side (stored configs) and no
//     route+test in THIS lane covers them, so the def stays
//     declared-but-unannounced here even when the sign-in seam is
//     wired. Announcing it is the producer lane's decision.
//   - mcp-member-access-v1: NO own routes — per-member visibility
//     and secret masking (route-mcp.ts visibleMcpServers /
//     maskedMcpServer, mcp-member-access.ts). Bun gate: mcpServers +
//     mcpServerOwners. There is no owners store here, and masking
//     semantics are NOT fabricated in this route layer: the producer
//     contract (below) puts caller-visible projection producer-side.
//     Stays declared-but-unannounced.
//
// WithMCPAdmin (mcp_admin.go, already wired by the daemon) registers
// the same 15 routes in their gated state. This attach UPSERTS them
// in place — never duplicates — so the coordinator calls it AFTER
// WithMCPAdmin: with empty deps the handlers stay the identical
// gated 400 (peer-independent, before any body or role check, the
// Bun order), and with a real producer wired they become the real
// handlers. Call it once at startup. It returns the capability names
// THIS call newly announced, for the daemon to log.
//
// Divergence from the Bun codecs, documented: the team-protocol
// `fields`/`record` decoders drop unknown keys (sparseRecord); the
// Go decoders here reject them (decodeExactBody, the lane pattern).
// Stricter on the wire is safe: a conforming app never sends extras.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
)

// Route paths (the pinned contracts: mcp-v1.ts MCP_ROUTES,
// mcp-access-v1.ts, mcp-sign-in-v1.ts, mcp-sign-in-app-v1.ts).
const (
	MCPTailServersListRoute     = "/v1/mcp-servers"
	MCPTailServersSaveRoute     = "/v1/mcp-servers/save"
	MCPTailServersDeleteRoute   = "/v1/mcp-servers/delete"
	MCPTailServersToggleRoute   = "/v1/mcp-servers/toggle"
	MCPTailServersTestRoute     = "/v1/mcp-servers/test"
	MCPTailAccessReadRoute      = "/v1/mcp-access"
	MCPTailAccessSetRoute       = "/v1/mcp-access/set"
	MCPTailSignInStartRoute     = "/v1/admin/mcp-servers/sign-in/start"
	MCPTailSignInStatusRoute    = "/v1/admin/mcp-servers/sign-in/status"
	MCPTailSignInCancelRoute    = "/v1/admin/mcp-servers/sign-in/cancel"
	MCPTailSignOutRoute         = "/v1/admin/mcp-servers/sign-out"
	MCPTailSignInsRoute         = "/v1/admin/mcp-servers/sign-ins"
	MCPTailSignInAppRoute       = "/v1/admin/mcp-servers/sign-in-app"
	MCPTailSignInAppSaveRoute   = "/v1/admin/mcp-servers/sign-in-app/save"
	MCPTailSignInAppRemoveRoute = "/v1/admin/mcp-servers/sign-in-app/remove"
)

// Wire bounds from the pinned codecs (mcp-v1.ts configFields,
// mcp-sign-in-v1.ts, mcp-sign-in-app-v1.ts, mcp-access-v1.ts; all
// lengths in UTF-16 units, the JS .length the codecs measure).
const (
	mcpTailIdentifierMax     = 128
	mcpTailNameMax           = 80
	mcpTailCommandMax        = 4096
	mcpTailArgMax            = 4096
	mcpTailArgsMax           = 64
	mcpTailPairKeyMax        = 255
	mcpTailPairValueMax      = 8192
	mcpTailEnvMax            = 64
	mcpTailEnvPassthroughMax = 64
	mcpTailWorkDirMax        = 4096
	mcpTailURLMax            = 2048
	mcpTailHeadersMax        = 32
	mcpTailClientIDMax       = 1024
	mcpTailClientSecretMax   = 4096
	mcpTailScopeMax          = 2048
	mcpTailAccessAgentsMax   = 1000
	mcpTailAccessRolesMax    = 100
	mcpTailAccessServersMax  = 1000
	mcpTailToolCountMax      = 10000
	mcpTailTestErrorMax      = 2000
)

// Frozen list limits (mcp-many-servers-v1.ts): 32 without the
// mcp-many-servers-v1 claim, 100 with it.
const (
	mcpTailFrozenListLimit = 32
	mcpTailManyListLimit   = 100
)

// mcpTailListTooLongText is the Bun 409 text
// (error.team.mcpServerListNeedsUpdate, {limit} interpolated).
func mcpTailListTooLongText(limit int) string {
	return fmt.Sprintf("Update OpenBot on this device to use more than %d MCP servers on this server.", limit)
}

// Access-level values (mcp-access-v1.ts `level`) and the Bun route
// refusal texts (route-mcp-access.ts, error.team.mcpAccessStale).
const (
	mcpTailLevelNone   = "none"
	mcpTailLevelUse    = "use"
	mcpTailLevelManage = "manage"

	mcpTailAccessChangeInvalidText = "Invalid MCP access change."
	mcpTailAccessStaleText         = "Someone changed the access to this MCP server. Make your change again."
)

// ErrMCPTailAccessStale marks a revision mismatch on the access set
// (Bun McpAccessStale → 409 error.team.mcpAccessStale). A producer
// returns it (possibly wrapped); the route answers the named 409.
var ErrMCPTailAccessStale = &Error{Code: "conflict", Message: mcpTailAccessStaleText, Status: http.StatusConflict}

// ---------------------------------------------------------------------
// Wire types (the pinned contract shapes)
// ---------------------------------------------------------------------

// MCPTailKeyValue is one env/header pair (mcp-v1.ts `pair`).
type MCPTailKeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// MCPTailServerConfig is mcpServerConfigWire (mcp-v1.ts configFields).
// Carry env/headers values only inside the producer boundary: this
// type crosses the wire in both directions, exactly like the Bun
// config, where masked-secret restore and member masking happen in
// the producer (see the seam contract below).
type MCPTailServerConfig struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Transport        string            `json:"transport"`
	Enabled          bool              `json:"enabled"`
	Command          string            `json:"command"`
	Args             []string          `json:"args"`
	Env              []MCPTailKeyValue `json:"env"`
	EnvPassthrough   []string          `json:"envPassthrough"`
	WorkingDirectory string            `json:"workingDirectory"`
	URL              string            `json:"url"`
	Headers          []MCPTailKeyValue `json:"headers"`
}

// MCPTailTestResult is the mcp-v1 testResult / sign-in status result.
type MCPTailTestResult struct {
	ToolCount int     `json:"toolCount"`
	Error     *string `json:"error"`
}

// MCPTailServerAccess is one server's access entry
// (mcp-access-v1.ts `access`): agents is null or a ≤1000 identifier
// list, everyone a level, roles a ≤100 entry map of identifier→level.
type MCPTailServerAccess struct {
	Agents   *[]string         `json:"agents"`
	Everyone string            `json:"everyone"`
	Roles    map[string]string `json:"roles"`
}

// MCPTailAccessSnapshot is the mcp-access-v1 snapshot response
// ({revision, mine, servers?}).
type MCPTailAccessSnapshot struct {
	Revision int                            `json:"revision"`
	Mine     map[string]string              `json:"mine"`
	Servers  map[string]MCPTailServerAccess `json:"servers"`
}

// MCPTailSetAccess is the mcp-access-v1 set request (minus the route
// envelope): the expected revision, the server, the new entry.
type MCPTailSetAccess struct {
	Revision    int
	MCPServerID string
	Access      MCPTailServerAccess
}

// MCPTailSignInState is one row of the sign-ins list
// (mcp-sign-in-v1.ts `signIns`): the codec projects exactly these
// two fields.
type MCPTailSignInState struct {
	MCPServerID string `json:"mcpServerId"`
	SignedIn    bool   `json:"signedIn"`
}

// MCPTailSignInStatus is the sign-in status response
// (mcp-sign-in-v1.ts status codec).
type MCPTailSignInStatus struct {
	TabID  *string            `json:"tabId"`
	Result *MCPTailTestResult `json:"result"`
}

// MCPTailSignInApp is the saved OAuth client app projection
// (mcp-sign-in-app-v1.ts `app`). There is deliberately NO secret
// field: the client secret is write-only on save and never reads
// back (secretSaved is the only trace of it).
type MCPTailSignInApp struct {
	ClientID    string `json:"clientId"`
	SecretSaved bool   `json:"secretSaved"`
	Scope       string `json:"scope"`
}

// MCPTailSignInAppState is the sign-in-app response state.
type MCPTailSignInAppState struct {
	RedirectURL *string           `json:"redirectUrl"`
	App         *MCPTailSignInApp `json:"app"`
}

// MCPTailSaveSignInApp is the sign-in-app save request. ClientSecret
// is handed to the producer once and never echoed, logged by this
// layer, or returned in any response type.
type MCPTailSaveSignInApp struct {
	MCPServerID  string
	ClientID     string
	ClientSecret *string
	Scope        string
}

// ---------------------------------------------------------------------
// Producer seams
// ---------------------------------------------------------------------
//
// No implementation ships with this lane: there is no user-MCP
// servers store, spawner, access store, owners store, or sign-in
// state machine in this host (see the file header), and fabricating
// one would be exactly the producer-this-lane must not invent. The
// coordinator wires a seam only together with the real producer
// behind it.
//
// Caller-visible projection contract (producer-side, mirroring the
// Bun route layer's mcp-member-access.ts duties): every method
// receives the caller (member id + attested role) and returns the
// list/state AS THIS CALLER MAY SEE IT — ownership/visibility
// filtering, secret masking for "use" members, and masked-secret
// restore on save are the producer's semantics, because the route
// layer here has no store to restore from. A producer that cannot
// honor that contract must not be wired; the single-owner local
// socket (empty member) is the only caller a pass-through producer
// may safely serve today.

type MCPTailCaller struct {
	MemberID string
	Role     string
}

// MCPTailServersProducer is the user-MCP-servers producer seam
// (Bun TeamApiMcpServers: list/save/remove/setEnabled/test over the
// AgentService). Implementations own config persistence, validation
// beyond the wire shape (mcpConfigErrors semantics), spawning, and
// the caller-visible projection.
type MCPTailServersProducer interface {
	ListMCPTailServers(ctx context.Context, caller MCPTailCaller) ([]MCPTailServerConfig, error)
	SaveMCPTailServer(ctx context.Context, caller MCPTailCaller, config MCPTailServerConfig) ([]MCPTailServerConfig, error)
	RemoveMCPTailServer(ctx context.Context, caller MCPTailCaller, mcpServerID string) ([]MCPTailServerConfig, error)
	SetMCPTailServerEnabled(ctx context.Context, caller MCPTailCaller, mcpServerID string, enabled bool) ([]MCPTailServerConfig, error)
	TestMCPTailServer(ctx context.Context, caller MCPTailCaller, config MCPTailServerConfig) (MCPTailTestResult, error)
}

// MCPTailAccessProducer is the per-server access producer seam
// (Bun TeamApiMcpAccess / McpAccessControl). Snapshot receives the
// candidate server ids (the route layer reads them from the servers
// producer); Set answers ErrMCPTailAccessStale on a revision race.
type MCPTailAccessProducer interface {
	MCPTailAccessSnapshot(ctx context.Context, caller MCPTailCaller, serverIDs []string) (MCPTailAccessSnapshot, error)
	SetMCPTailAccess(ctx context.Context, caller MCPTailCaller, change MCPTailSetAccess) (MCPTailAccessSnapshot, error)
}

// MCPTailSignInsProducer is the MCP host sign-ins seam (Bun
// TeamApiMcpSignIns / McpHostSignIns: start/status/cancel/signOut/
// list plus the sign-in-app trio). Start drives the browser OAuth
// flow; its in-flight state is producer-side.
type MCPTailSignInsProducer interface {
	StartMCPTailSignIn(ctx context.Context, caller MCPTailCaller, config MCPTailServerConfig) error
	MCPTailSignInStatus(ctx context.Context, caller MCPTailCaller, url string) (MCPTailSignInStatus, error)
	CancelMCPTailSignIn(ctx context.Context, caller MCPTailCaller, url string) error
	SignOutMCPTailServer(ctx context.Context, caller MCPTailCaller, mcpServerID string) ([]MCPTailSignInState, error)
	ListMCPTailSignIns(ctx context.Context, caller MCPTailCaller) ([]MCPTailSignInState, error)
	MCPTailSignInApp(ctx context.Context, caller MCPTailCaller, mcpServerID string) (MCPTailSignInAppState, error)
	SaveMCPTailSignInApp(ctx context.Context, caller MCPTailCaller, in MCPTailSaveSignInApp) (MCPTailSignInAppState, error)
	RemoveMCPTailSignInApp(ctx context.Context, caller MCPTailCaller, mcpServerID string) (MCPTailSignInAppState, error)
}

// MCPTailDeps is everything WithMCPTailCapabilities needs. Every
// field is optional; a nil producer keeps its capability group in
// the Bun-headless gated state (400 mcpUnsupported, unannounced).
// Pairs mirror the Bun #servedCapabilities gates: access needs
// Servers+Access, sign-in and sign-in-app need Servers+SignIns.
type MCPTailDeps struct {
	Servers MCPTailServersProducer
	Access  MCPTailAccessProducer
	SignIns MCPTailSignInsProducer
}

// ---------------------------------------------------------------------
// Decoders (pinned codec shapes)
// ---------------------------------------------------------------------

func mcpTailCaller(req Request) MCPTailCaller {
	return MCPTailCaller{MemberID: req.Member, Role: req.Peer.Role}
}

// mcpTailJSONValue decodes one raw field into an any, distinguishing
// JSON null (which Go's typed unmarshal would silently accept).
func mcpTailJSONValue(raw json.RawMessage) (any, bool) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	return value, true
}

func mcpTailStringField(raw map[string]json.RawMessage, key string, maxUTF16 int) (string, error) {
	value, ok := mcpTailJSONValue(raw[key])
	text, isString := value.(string)
	if !ok || !isString || utf16Len(text) > maxUTF16 {
		return "", errInvalid("Invalid MCP text.")
	}
	return text, nil
}

// mcpTailIdentifier decodes a required identifier (mcp-v1.ts
// identifierText: non-empty, ≤128 UTF-16 units).
func mcpTailIdentifierField(raw map[string]json.RawMessage, key string) (string, error) {
	text, err := mcpTailStringField(raw, key, mcpTailIdentifierMax)
	if err != nil || text == "" {
		return "", errInvalid("Invalid MCP identifier.")
	}
	return text, nil
}

func mcpTailBoolField(raw map[string]json.RawMessage, key string) (bool, error) {
	value, ok := mcpTailJSONValue(raw[key])
	flag, isBool := value.(bool)
	if !ok || !isBool {
		return false, errInvalid("Invalid MCP flag.")
	}
	return flag, nil
}

func mcpTailStringListField(raw map[string]json.RawMessage, key string, maxEntries, maxEachUTF16 int) ([]string, error) {
	value, ok := mcpTailJSONValue(raw[key])
	items, isList := value.([]any)
	if !ok || !isList || len(items) > maxEntries {
		return nil, errInvalid("Invalid MCP list.")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, isString := item.(string)
		if !isString || utf16Len(text) > maxEachUTF16 {
			return nil, errInvalid("Invalid MCP text.")
		}
		out = append(out, text)
	}
	return out, nil
}

func mcpTailPairListField(raw map[string]json.RawMessage, key string, maxEntries int) ([]MCPTailKeyValue, error) {
	value, ok := mcpTailJSONValue(raw[key])
	items, isList := value.([]any)
	if !ok || !isList || len(items) > maxEntries {
		return nil, errInvalid("Invalid MCP list.")
	}
	out := make([]MCPTailKeyValue, 0, len(items))
	for _, item := range items {
		record, isRecord := item.(map[string]any)
		if !isRecord || len(record) != 2 {
			return nil, errInvalid("Invalid MCP record.")
		}
		keyText, keyOK := record["key"].(string)
		valueText, valueOK := record["value"].(string)
		if !keyOK || !valueOK || utf16Len(keyText) > mcpTailPairKeyMax || utf16Len(valueText) > mcpTailPairValueMax {
			return nil, errInvalid("Invalid MCP record.")
		}
		out = append(out, MCPTailKeyValue{Key: keyText, Value: valueText})
	}
	return out, nil
}

var mcpTailConfigKeys = []string{
	"id", "name", "transport", "enabled", "command", "args", "env",
	"envPassthrough", "workingDirectory", "url", "headers",
}

// mcpTailDecodeConfig decodes a {config} body (save/test/sign-in
// start): the mcpServerConfigWire field set and bounds, exact keys.
func mcpTailDecodeConfig(body json.RawMessage) (MCPTailServerConfig, error) {
	raw, err := decodeExactBody(body, "config")
	if err != nil {
		return MCPTailServerConfig{}, err
	}
	return mcpTailDecodeConfigValue(raw["config"])
}

func mcpTailDecodeConfigValue(encoded json.RawMessage) (MCPTailServerConfig, error) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(encoded, &raw) != nil || raw == nil || len(raw) != len(mcpTailConfigKeys) {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	for _, key := range mcpTailConfigKeys {
		if _, present := raw[key]; !present {
			return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
		}
	}
	var config MCPTailServerConfig
	var err error
	// id is the draftIdentifier: empty is allowed (new server), ≤128.
	if config.ID, err = mcpTailStringField(raw, "id", mcpTailIdentifierMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Name, err = mcpTailStringField(raw, "name", mcpTailNameMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Transport, err = mcpTailStringField(raw, "transport", 16); err != nil ||
		(config.Transport != "stdio" && config.Transport != "http") {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Enabled, err = mcpTailBoolField(raw, "enabled"); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Command, err = mcpTailStringField(raw, "command", mcpTailCommandMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Args, err = mcpTailStringListField(raw, "args", mcpTailArgsMax, mcpTailArgMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Env, err = mcpTailPairListField(raw, "env", mcpTailEnvMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.EnvPassthrough, err = mcpTailStringListField(raw, "envPassthrough", mcpTailEnvPassthroughMax, mcpTailPairKeyMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.WorkingDirectory, err = mcpTailStringField(raw, "workingDirectory", mcpTailWorkDirMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.URL, err = mcpTailStringField(raw, "url", mcpTailURLMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	if config.Headers, err = mcpTailPairListField(raw, "headers", mcpTailHeadersMax); err != nil {
		return MCPTailServerConfig{}, errInvalid("Invalid MCP server config.")
	}
	return config, nil
}

func mcpTailLevel(text string) bool {
	return text == mcpTailLevelNone || text == mcpTailLevelUse || text == mcpTailLevelManage
}

// mcpTailDecodeAccess decodes one mcp-access entry (exact
// {agents, everyone, roles}; agents nullable ≤1000 identifiers,
// roles ≤100 identifier→level entries).
func mcpTailDecodeAccess(encoded json.RawMessage) (MCPTailServerAccess, error) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(encoded, &raw) != nil || raw == nil || len(raw) != 3 {
		return MCPTailServerAccess{}, errInvalid("Invalid MCP access request.")
	}
	agentsRaw, hasAgents := raw["agents"]
	everyoneRaw, hasEveryone := raw["everyone"]
	rolesRaw, hasRoles := raw["roles"]
	if !hasAgents || !hasEveryone || !hasRoles {
		return MCPTailServerAccess{}, errInvalid("Invalid MCP access request.")
	}
	var access MCPTailServerAccess
	if string(agentsRaw) != "null" {
		agents, err := mcpTailStringListField(
			map[string]json.RawMessage{"agents": agentsRaw}, "agents", mcpTailAccessAgentsMax, mcpTailIdentifierMax)
		if err != nil {
			return MCPTailServerAccess{}, errInvalid("Invalid MCP access request.")
		}
		for _, id := range agents {
			if id == "" {
				return MCPTailServerAccess{}, errInvalid("Invalid MCP access request.")
			}
		}
		access.Agents = &agents
	}
	everyone, err := mcpTailStringField(map[string]json.RawMessage{"everyone": everyoneRaw}, "everyone", 16)
	if err != nil || !mcpTailLevel(everyone) {
		return MCPTailServerAccess{}, errInvalid("Invalid MCP access request.")
	}
	access.Everyone = everyone
	rolesValue, ok := mcpTailJSONValue(rolesRaw)
	rolesRecord, isRecord := rolesValue.(map[string]any)
	if !ok || !isRecord || len(rolesRecord) > mcpTailAccessRolesMax {
		return MCPTailServerAccess{}, errInvalid("Invalid MCP access levels.")
	}
	access.Roles = make(map[string]string, len(rolesRecord))
	for id, levelValue := range rolesRecord {
		level, isString := levelValue.(string)
		if utf16Len(id) == 0 || utf16Len(id) > mcpTailIdentifierMax || !isString || !mcpTailLevel(level) {
			return MCPTailServerAccess{}, errInvalid("Invalid MCP access levels.")
		}
		access.Roles[id] = level
	}
	return access, nil
}

// mcpTailDecodeCount decodes a codec count: a non-negative safe
// integer JSON number (the Bun Number.isSafeInteger guard).
func mcpTailDecodeCount(raw json.RawMessage) (int, error) {
	value, ok := mcpTailJSONValue(raw)
	number, isNumber := value.(float64)
	if !ok || !isNumber || number < 0 || number > 1<<53-1 || math.Trunc(number) != number {
		return 0, errInvalid("Invalid MCP access request.")
	}
	return int(number), nil
}

// ---------------------------------------------------------------------
// Producer-output normalization + list limits
// ---------------------------------------------------------------------

// mcpTailNormalizeConfig keeps producer rows inside the wire codec:
// nil slices become empty arrays (the Bun list decoder rejects
// null), never repaired beyond that.
func mcpTailNormalizeConfig(config MCPTailServerConfig) MCPTailServerConfig {
	if config.Args == nil {
		config.Args = []string{}
	}
	if config.Env == nil {
		config.Env = []MCPTailKeyValue{}
	}
	if config.EnvPassthrough == nil {
		config.EnvPassthrough = []string{}
	}
	if config.Headers == nil {
		config.Headers = []MCPTailKeyValue{}
	}
	return config
}

func mcpTailNormalizeConfigs(configs []MCPTailServerConfig) []MCPTailServerConfig {
	out := make([]MCPTailServerConfig, 0, len(configs))
	for _, config := range configs {
		out = append(out, mcpTailNormalizeConfig(config))
	}
	return out
}

func mcpTailNormalizeSignIns(states []MCPTailSignInState) []MCPTailSignInState {
	if states == nil {
		return []MCPTailSignInState{}
	}
	return states
}

func mcpTailNormalizeSnapshot(snapshot MCPTailAccessSnapshot) MCPTailAccessSnapshot {
	if snapshot.Mine == nil {
		snapshot.Mine = map[string]string{}
	}
	if snapshot.Servers == nil {
		snapshot.Servers = map[string]MCPTailServerAccess{}
	}
	for id, entry := range snapshot.Servers {
		if entry.Roles == nil {
			entry.Roles = map[string]string{}
		}
		if entry.Agents != nil && *entry.Agents == nil {
			empty := []string{}
			entry.Agents = &empty
		}
		snapshot.Servers[id] = entry
	}
	return snapshot
}

// mcpTailListLimit mirrors requireMcpListFits: the frozen 32 cap,
// raised to 100 for a peer that claimed mcp-many-servers-v1. A peer
// with no claim list (local socket) reads the frozen cap, exactly
// like a Bun peer that did not claim the capability.
func mcpTailListLimit(req Request) int {
	for _, name := range req.Peer.Capabilities {
		if name == MCPManyServersCapability {
			return mcpTailManyListLimit
		}
	}
	return mcpTailFrozenListLimit
}

func mcpTailCheckListFits(req Request, rows int) error {
	if limit := mcpTailListLimit(req); rows > limit {
		return &Error{Code: "conflict", Message: mcpTailListTooLongText(limit), Status: http.StatusConflict}
	}
	return nil
}

func mcpTailProducerErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMCPTailAccessStale) {
		return ErrMCPTailAccessStale
	}
	var rpcErr *Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return err
}

func mcpTailCheckTestResult(result MCPTailTestResult) error {
	if result.ToolCount < 0 || result.ToolCount > mcpTailToolCountMax ||
		(result.Error != nil && utf16Len(*result.Error) > mcpTailTestErrorMax) {
		return errors.New("mcp_tail: producer returned an out-of-codec test result")
	}
	return nil
}

func mcpTailServersResult(req Request, configs []MCPTailServerConfig) (Result, error) {
	if err := mcpTailCheckListFits(req, len(configs)); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: mcpTailNormalizeConfigs(configs)}, nil
}

func mcpTailSignInsResult(req Request, states []MCPTailSignInState) (Result, error) {
	if err := mcpTailCheckListFits(req, len(states)); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: mcpTailNormalizeSignIns(states)}, nil
}

// ---------------------------------------------------------------------
// Handlers: mcp-servers-v1 (base mcp-v1 routes)
// ---------------------------------------------------------------------

type mcpTailServersService struct {
	producer MCPTailServersProducer
}

func (s *mcpTailServersService) gate(req Request) error {
	return gatedPeerGate(req, MCPServersCapability, mcpUnsupportedMessage)
}

func (s *mcpTailServersService) listHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	configs, err := s.producer.ListMCPTailServers(ctx, mcpTailCaller(req))
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailServersResult(req, configs)
}

func (s *mcpTailServersService) saveHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	config, err := mcpTailDecodeConfig(req.Body)
	if err != nil {
		return Result{}, err
	}
	configs, err := s.producer.SaveMCPTailServer(ctx, mcpTailCaller(req), config)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailServersResult(req, configs)
}

func (s *mcpTailServersService) removeHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "mcpServerId")
	if err != nil {
		return Result{}, err
	}
	serverID, err := mcpTailIdentifierField(raw, "mcpServerId")
	if err != nil {
		return Result{}, err
	}
	configs, err := s.producer.RemoveMCPTailServer(ctx, mcpTailCaller(req), serverID)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailServersResult(req, configs)
}

func (s *mcpTailServersService) toggleHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "mcpServerId", "enabled")
	if err != nil {
		return Result{}, err
	}
	serverID, err := mcpTailIdentifierField(raw, "mcpServerId")
	if err != nil {
		return Result{}, err
	}
	enabled, err := mcpTailBoolField(raw, "enabled")
	if err != nil {
		return Result{}, err
	}
	configs, err := s.producer.SetMCPTailServerEnabled(ctx, mcpTailCaller(req), serverID, enabled)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailServersResult(req, configs)
}

func (s *mcpTailServersService) testHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	config, err := mcpTailDecodeConfig(req.Body)
	if err != nil {
		return Result{}, err
	}
	result, err := s.producer.TestMCPTailServer(ctx, mcpTailCaller(req), config)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	if err := mcpTailCheckTestResult(result); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: result}, nil
}

// ---------------------------------------------------------------------
// Handlers: mcp-access-v1
// ---------------------------------------------------------------------

type mcpTailAccessService struct {
	servers MCPTailServersProducer
	access  MCPTailAccessProducer
}

// gate mirrors route-mcp-access.ts:22 — BOTH claims are required.
func (s *mcpTailAccessService) gate(req Request) error {
	if err := gatedPeerGate(req, MCPServersCapability, mcpUnsupportedMessage); err != nil {
		return err
	}
	return gatedPeerGate(req, MCPAccessCapability, mcpUnsupportedMessage)
}

func (s *mcpTailAccessService) serverIDs(ctx context.Context, req Request) ([]string, error) {
	configs, err := s.servers.ListMCPTailServers(ctx, mcpTailCaller(req))
	if err != nil {
		return nil, mcpTailProducerErr(err)
	}
	ids := make([]string, 0, len(configs))
	for _, config := range configs {
		ids = append(ids, config.ID)
	}
	return ids, nil
}

func (s *mcpTailAccessService) readHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
		return Result{}, err
	}
	ids, err := s.serverIDs(ctx, req)
	if err != nil {
		return Result{}, err
	}
	snapshot, err := s.access.MCPTailAccessSnapshot(ctx, mcpTailCaller(req), ids)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: mcpTailNormalizeSnapshot(snapshot)}, nil
}

func (s *mcpTailAccessService) setHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.gate(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "revision", "mcpServerId", "access")
	if err != nil {
		return Result{}, errInvalid(mcpTailAccessChangeInvalidText)
	}
	revision, err := mcpTailDecodeCount(raw["revision"])
	serverID, idErr := mcpTailIdentifierField(raw, "mcpServerId")
	change, accessErr := mcpTailDecodeAccess(raw["access"])
	if err != nil || idErr != nil || accessErr != nil {
		return Result{}, errInvalid(mcpTailAccessChangeInvalidText)
	}
	ids, err := s.serverIDs(ctx, req)
	if err != nil {
		return Result{}, err
	}
	known := false
	for _, id := range ids {
		if id == serverID {
			known = true
			break
		}
	}
	if !known {
		return Result{}, errInvalid(mcpTailAccessChangeInvalidText)
	}
	snapshot, err := s.access.SetMCPTailAccess(ctx, mcpTailCaller(req), MCPTailSetAccess{
		Revision: revision, MCPServerID: serverID, Access: change,
	})
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: mcpTailNormalizeSnapshot(snapshot)}, nil
}

// ---------------------------------------------------------------------
// Handlers: mcp-sign-in-v1 + mcp-sign-in-app-v1
// ---------------------------------------------------------------------

type mcpTailSignInsService struct {
	producer MCPTailSignInsProducer
}

func (s *mcpTailSignInsService) startHandler(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, MCPSignInCapability, mcpUnsupportedMessage); err != nil {
		return Result{}, err
	}
	config, err := mcpTailDecodeConfig(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := s.producer.StartMCPTailSignIn(ctx, mcpTailCaller(req), config); err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *mcpTailSignInsService) urlField(req Request) (string, error) {
	raw, err := decodeExactBody(req.Body, "url")
	if err != nil {
		return "", err
	}
	return mcpTailStringField(raw, "url", mcpTailURLMax)
}

func (s *mcpTailSignInsService) statusHandler(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, MCPSignInCapability, mcpUnsupportedMessage); err != nil {
		return Result{}, err
	}
	url, err := s.urlField(req)
	if err != nil {
		return Result{}, err
	}
	status, err := s.producer.MCPTailSignInStatus(ctx, mcpTailCaller(req), url)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	if status.Result != nil {
		if err := mcpTailCheckTestResult(*status.Result); err != nil {
			return Result{}, err
		}
	}
	return Result{Status: http.StatusOK, Body: status}, nil
}

func (s *mcpTailSignInsService) cancelHandler(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, MCPSignInCapability, mcpUnsupportedMessage); err != nil {
		return Result{}, err
	}
	url, err := s.urlField(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.producer.CancelMCPTailSignIn(ctx, mcpTailCaller(req), url); err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *mcpTailSignInsService) byIDField(req Request) (string, error) {
	raw, err := decodeExactBody(req.Body, "mcpServerId")
	if err != nil {
		return "", err
	}
	return mcpTailIdentifierField(raw, "mcpServerId")
}

func (s *mcpTailSignInsService) signOutHandler(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, MCPSignInCapability, mcpUnsupportedMessage); err != nil {
		return Result{}, err
	}
	serverID, err := s.byIDField(req)
	if err != nil {
		return Result{}, err
	}
	states, err := s.producer.SignOutMCPTailServer(ctx, mcpTailCaller(req), serverID)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailSignInsResult(req, states)
}

func (s *mcpTailSignInsService) listHandler(ctx context.Context, req Request) (Result, error) {
	if err := gatedPeerGate(req, MCPSignInCapability, mcpUnsupportedMessage); err != nil {
		return Result{}, err
	}
	if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
		return Result{}, err
	}
	states, err := s.producer.ListMCPTailSignIns(ctx, mcpTailCaller(req))
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return mcpTailSignInsResult(req, states)
}

func (s *mcpTailSignInsService) appGate(req Request) error {
	return gatedPeerGate(req, MCPSignInAppCapability, mcpUnsupportedMessage)
}

func (s *mcpTailSignInsService) appHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.appGate(req); err != nil {
		return Result{}, err
	}
	serverID, err := s.byIDField(req)
	if err != nil {
		return Result{}, err
	}
	state, err := s.producer.MCPTailSignInApp(ctx, mcpTailCaller(req), serverID)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: state}, nil
}

func (s *mcpTailSignInsService) appSaveHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.appGate(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "mcpServerId", "clientId", "clientSecret", "scope")
	if err != nil {
		return Result{}, err
	}
	serverID, err := mcpTailIdentifierField(raw, "mcpServerId")
	if err != nil {
		return Result{}, err
	}
	clientID, err := mcpTailStringField(raw, "clientId", mcpTailClientIDMax)
	if err != nil {
		return Result{}, err
	}
	scope, err := mcpTailStringField(raw, "scope", mcpTailScopeMax)
	if err != nil {
		return Result{}, err
	}
	var secret *string
	if string(raw["clientSecret"]) != "null" {
		value, err := mcpTailStringField(raw, "clientSecret", mcpTailClientSecretMax)
		if err != nil {
			return Result{}, err
		}
		secret = &value
	}
	state, err := s.producer.SaveMCPTailSignInApp(ctx, mcpTailCaller(req), MCPTailSaveSignInApp{
		MCPServerID: serverID, ClientID: clientID, ClientSecret: secret, Scope: scope,
	})
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: state}, nil
}

func (s *mcpTailSignInsService) appRemoveHandler(ctx context.Context, req Request) (Result, error) {
	if err := s.appGate(req); err != nil {
		return Result{}, err
	}
	serverID, err := s.byIDField(req)
	if err != nil {
		return Result{}, err
	}
	state, err := s.producer.RemoveMCPTailSignInApp(ctx, mcpTailCaller(req), serverID)
	if err != nil {
		return Result{}, mcpTailProducerErr(err)
	}
	return Result{Status: http.StatusOK, Body: state}, nil
}

// ---------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------

// WithMCPTailCapabilities ensures the manifest entries of the seven
// MCP lane capabilities, upserts the fifteen routes in place
// (appending them when WithMCPAdmin never ran), and announces each
// capability whose producer pair is complete — the Bun gate pairs:
// servers alone; access with servers; sign-in and sign-in-app with
// servers+sign-ins; many-servers by the Bun fallthrough (already
// announced by WithMCPAdmin, re-asserted idempotently). Accounts
// and member-access stay def-only unannounced (see the header).
//
// With a nil seam for a group, that group's routes answer the
// identical gated 400 as mcp_admin.go (no Admin flag, peer-
// independent). The access set route is Admin only when wired
// (Bun requireAdmin, after the gate). Call once at startup AFTER
// WithMCPAdmin. Returns the names THIS call newly announced.
func (r *Router) WithMCPTailCapabilities(deps MCPTailDeps) []string {
	serversWired := deps.Servers != nil
	accessWired := serversWired && deps.Access != nil
	signInWired := serversWired && deps.SignIns != nil

	var serversSvc *mcpTailServersService
	if serversWired {
		serversSvc = &mcpTailServersService{producer: deps.Servers}
	}
	var accessSvc *mcpTailAccessService
	if accessWired {
		accessSvc = &mcpTailAccessService{servers: deps.Servers, access: deps.Access}
	}
	var signInsSvc *mcpTailSignInsService
	if signInWired {
		signInsSvc = &mcpTailSignInsService{producer: deps.SignIns}
	}

	// Handler pickers: wired producer → real handler, else the
	// mcp_admin gated refusal verbatim.
	gated := gatedRefusalHandler(mcpUnsupportedMessage)
	serversHandler := func(wired Handler) Handler {
		if serversSvc == nil {
			return gated
		}
		return wired
	}
	accessHandler := func(wired Handler) Handler {
		if accessSvc == nil {
			return gated
		}
		return wired
	}
	signInHandler := func(wired Handler) Handler {
		if signInsSvc == nil {
			return gated
		}
		return wired
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		for _, def := range r.defs {
			if def.Name == name && def.Announced {
				return
			}
		}
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	// upsertRoute replaces the handler of an existing route in place
	// or appends it (the agent_ext upgrade pattern) — WithMCPAdmin's
	// gated rows are upgraded, never duplicated.
	upsertRoute := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				r.routes[i].Admin = route.Admin
				return
			}
		}
		r.routes = append(r.routes, route)
	}

	// --- mcp-servers-v1 (base routes) -----------------------------------
	serversRoutes := []Route{
		{Method: "GET", Pattern: MCPTailServersListRoute, Capability: MCPServersCapability, Handler: serversHandler(func(ctx context.Context, req Request) (Result, error) { return serversSvc.listHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailServersSaveRoute, Capability: MCPServersCapability, Handler: serversHandler(func(ctx context.Context, req Request) (Result, error) { return serversSvc.saveHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailServersDeleteRoute, Capability: MCPServersCapability, Handler: serversHandler(func(ctx context.Context, req Request) (Result, error) { return serversSvc.removeHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailServersToggleRoute, Capability: MCPServersCapability, Handler: serversHandler(func(ctx context.Context, req Request) (Result, error) { return serversSvc.toggleHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailServersTestRoute, Capability: MCPServersCapability, Handler: serversHandler(func(ctx context.Context, req Request) (Result, error) { return serversSvc.testHandler(ctx, req) })},
	}
	r.ensureCapabilityDefLocked(MCPServersCapability, routeRefsOf(serversRoutes))
	for _, route := range serversRoutes {
		upsertRoute(route)
	}
	if serversWired {
		announce(MCPServersCapability)
	}

	// --- mcp-access-v1 ---------------------------------------------------
	accessSetAdmin := accessWired // Bun: requireAdmin only past the gate
	accessRoutes := []Route{
		{Method: "POST", Pattern: MCPTailAccessReadRoute, Capability: MCPAccessCapability, Handler: accessHandler(func(ctx context.Context, req Request) (Result, error) { return accessSvc.readHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailAccessSetRoute, Capability: MCPAccessCapability, Admin: accessSetAdmin, Handler: accessHandler(func(ctx context.Context, req Request) (Result, error) { return accessSvc.setHandler(ctx, req) })},
	}
	r.ensureCapabilityDefLocked(MCPAccessCapability, routeRefsOf(accessRoutes))
	for _, route := range accessRoutes {
		upsertRoute(route)
	}
	if accessWired {
		announce(MCPAccessCapability)
	}

	// --- mcp-sign-in-v1 --------------------------------------------------
	signInRoutes := []Route{
		{Method: "POST", Pattern: MCPTailSignInStartRoute, Capability: MCPSignInCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.startHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignInStatusRoute, Capability: MCPSignInCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.statusHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignInCancelRoute, Capability: MCPSignInCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.cancelHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignOutRoute, Capability: MCPSignInCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.signOutHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignInsRoute, Capability: MCPSignInCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.listHandler(ctx, req) })},
	}
	r.ensureCapabilityDefLocked(MCPSignInCapability, routeRefsOf(signInRoutes))
	for _, route := range signInRoutes {
		upsertRoute(route)
	}
	if signInWired {
		announce(MCPSignInCapability)
	}

	// --- mcp-sign-in-app-v1 ----------------------------------------------
	signInAppRoutes := []Route{
		{Method: "POST", Pattern: MCPTailSignInAppRoute, Capability: MCPSignInAppCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.appHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignInAppSaveRoute, Capability: MCPSignInAppCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.appSaveHandler(ctx, req) })},
		{Method: "POST", Pattern: MCPTailSignInAppRemoveRoute, Capability: MCPSignInAppCapability, Handler: signInHandler(func(ctx context.Context, req Request) (Result, error) { return signInsSvc.appRemoveHandler(ctx, req) })},
	}
	r.ensureCapabilityDefLocked(MCPSignInAppCapability, routeRefsOf(signInAppRoutes))
	for _, route := range signInAppRoutes {
		upsertRoute(route)
	}
	if signInWired {
		announce(MCPSignInAppCapability)
	}

	// --- side projections: defs only, never announced by this lane ------
	for _, name := range []string{MCPAccountsCapability, MCPMemberAccessCapability, MCPManyServersCapability} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	// mcp-many-servers-v1: Bun fallthrough (no gate case) — announced
	// even with every producer unwired, matching WithMCPAdmin.
	announce(MCPManyServersCapability)

	return announced
}
