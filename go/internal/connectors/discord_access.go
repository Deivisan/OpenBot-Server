package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// discord-access-v1 (contracts
// packages/team-protocol/discord-access-v1.ts, fork pin 5221b9a222):
//
//	POST /v1/admin/connectors/discord/access        {workspaceId} -> {allowedRoles}
//	POST /v1/admin/connectors/discord/roles         {workspaceId} -> {roles}
//	POST /v1/admin/connectors/discord/access/update {workspaceId, allowedRoles} -> {allowedRoles}
//
// Bun producer: src/main/team-api/route-discord-access.ts over
// MessagingService.discordAccess/listDiscordRoles/setDiscordAccess
// (src/backend/messaging/messaging-service.ts:881-925). Semantics
// mirrored here:
//
//   - Admin-only (Bun requireAdmin: Admin:true below).
//   - workspaceId is an identifier: required non-blank, at most 128
//     UTF-16 units (Bun stringField(...,128); codec identifier).
//   - Every operation first requires a connected Discord guild
//     (Bun #requireConnection): an unknown workspace answers the
//     honest 400 "This Discord server is not connected.", never a
//     generic 500.
//   - access/update read/write the injected store only (no Discord
//     call, like Bun); an empty allowedRoles list means everyone
//     may use OpenBot in the guild.
//   - roles needs the live Discord relay call (Bun: live adapter
//     with identity, op listRoles). No driver, no relay readiness,
//     or a relay refusal other than invalid_request answers the
//     honest 400 discordRelayUnavailable text; a Discord
//     invalid_request refusal answers discordRolesUnsupported.
//     Role names are clipped to 100 UTF-16 units (Bun roleName).
//   - Update validation is parseDiscordAllowedRoles: at most 50
//     roles, id matching ^[0-9]{1,24}$, name at most 100 UTF-16
//     units, no duplicated ids; any violation is the honest 400
//     "allowedRoles is invalid." Roles list answers are capped at
//     250 (codec list(role, 250); Discord decode limit).
//
// Announcement: this package does not announce discord-access-v1.
// The coordinator wires WithDiscordAccess(non-nil service) into
// connectors.Routes and the manifest gate in the same batch (see
// docs/lanes/discord_access.md); announcing without the routes and
// a real store+driver behind them would fail the capability guard.

// CapabilityDiscordAccess is the discord-access-v1 capability name.
const CapabilityDiscordAccess = "discord-access-v1"

// Discord access wire limits (contract lists and MESSAGING_LIMITS in
// packages/contracts/src/ipc-messaging.ts).
const (
	discordAccessMaxAllowedRoles = 50
	discordAccessMaxRoles        = 250
	discordAccessRoleNameLimit   = 100
	discordAccessWorkspaceLimit  = 128
)

// discordAccessRoleIDPattern is Bun's ROLE_ID / Discord snowflake
// shape (ipc-messaging.ts:228, discord-api.ts snowflake).
var discordAccessRoleIDPattern = regexp.MustCompile(`^[0-9]{1,24}$`)

// Honest error texts, verbatim from the Bun i18n catalog (en).
const (
	discordAccessNotConnectedText     = "This Discord server is not connected."
	discordAccessRelayUnavailableText = "OpenBot cannot receive Discord events on this computer. Sign in, give this computer a name, and try again."
	discordAccessRolesUnsupportedText = "OpenBot cannot list Discord roles yet. Try again later."
	discordAccessUnsupportedText      = "This server cannot set Discord roles. Update OpenBot on it."
)

// DiscordAccessRole is one role in the access/roles wire shapes
// (contract `role`: {id: identifier, name: string(100)}; the host
// additionally requires the numeric snowflake id shape).
type DiscordAccessRole struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DiscordAccessDriver is the live Discord seam roles listing needs
// (Bun DiscordAdapter.roles(): op listRoles through the relay).
// A nil driver, or one without a live relay path, makes the roles
// route answer the honest relay-unavailable error while access and
// update keep working over the store.
type DiscordAccessDriver interface {
	ListRoles(ctx context.Context, guildID string) ([]DiscordAccessRole, error)
}

// DiscordAccessService serves the three discord-access-v1 routes
// over an injected store, an injected live driver, and an injected
// connected-guild check. The zero value is not usable; build it with
// NewDiscordAccessService or NewDiscordAccessServiceForRegistry.
type DiscordAccessService struct {
	store     *discordAccessStore
	driver    DiscordAccessDriver
	connected func(workspaceID string) bool
}

// NewDiscordAccessService builds the service over a store directory
// ("" = memory-only, nothing survives a restart), a live driver
// (nil = roles always answers relay-unavailable), and a connected
// check reporting whether workspaceID is a known Discord guild
// (nil = no guild is ever connected, so every operation answers
// the honest not-connected error). A corrupt store file in dir is
// an error, never a silent wipe.
func NewDiscordAccessService(dir string, driver DiscordAccessDriver, connected func(workspaceID string) bool) (*DiscordAccessService, error) {
	store, err := newDiscordAccessStore(dir)
	if err != nil {
		return nil, err
	}
	return &DiscordAccessService{store: store, driver: driver, connected: connected}, nil
}

// NewDiscordAccessServiceForRegistry builds the production service
// over a messaging Registry: connected means the registry holds a
// Discord connection for the workspace (Bun #requireConnection over
// the connections table), and the driver is the registry's live
// DiscordCall path (its DiscordReady gate included). The daemon
// passes the userData directory as dir.
func NewDiscordAccessServiceForRegistry(registry *Registry, dir string) (*DiscordAccessService, error) {
	return NewDiscordAccessService(dir, discordAccessRegistryDriver{registry: registry}, func(workspaceID string) bool {
		return registry != nil && discordAccessRegistryHasGuild(registry, workspaceID)
	})
}

func discordAccessRegistryHasGuild(registry *Registry, workspaceID string) bool {
	for _, conn := range registry.Overview(PlatformDiscord) {
		if conn.WorkspaceID == workspaceID {
			return true
		}
	}
	return false
}

// discordAccessRegistryDriver adapts the registry's relay Discord
// call to the roles seam: it refuses honestly (typed unavailable /
// unknown_guild errors the service maps) until the relay path is
// live, then builds the guild's driver exactly like the transport
// does (discordDriverFor) and asks it for the roles.
type discordAccessRegistryDriver struct {
	registry *Registry
}

func (d discordAccessRegistryDriver) ListRoles(ctx context.Context, guildID string) ([]DiscordAccessRole, error) {
	r := d.registry
	if r == nil || r.DiscordCall == nil || (r.DiscordReady != nil && !r.DiscordReady()) {
		return nil, &ingress.DiscordAPIError{Op: "listRoles", Code: "unavailable"}
	}
	for _, conn := range r.Overview(PlatformDiscord) {
		if conn.WorkspaceID == guildID {
			return r.discordDriverFor(&conn).ListRoles(ctx, guildID)
		}
	}
	return nil, &ingress.DiscordAPIError{Op: "listRoles", Code: "unknown_guild"}
}

// ListRoles lists one guild's roles through the relay (Bun
// DiscordAdapter.roles(): {op: "listRoles", guildId} decoded by
// decodeDiscordRoles — at most 250 roles, snowflake ids, string
// names). Rate-limit retries ride the driver's call path. It lives
// here, not in discord_driver.go, so the access lane adds the seam
// without touching the driver file. A guildID different from the
// driver's own guild is an unknown_guild refusal; an empty guildID
// means the driver's guild.
func (d *DiscordDriver) ListRoles(ctx context.Context, guildID string) ([]DiscordAccessRole, error) {
	if d == nil {
		return nil, &ingress.DiscordAPIError{Op: "listRoles", Code: "unavailable"}
	}
	if guildID == "" {
		guildID = d.guildID
	}
	if guildID != d.guildID {
		return nil, &ingress.DiscordAPIError{Op: "listRoles", Code: "unknown_guild"}
	}
	res, err := d.call(ctx, map[string]any{
		"op":      "listRoles",
		"guildId": guildID,
	})
	if err != nil {
		return nil, err
	}
	return decodeDiscordAccessRoles(res)
}

// decodeDiscordAccessRoles decodes one listRoles answer
// ({roles: [{id, name}]}, Bun decodeDiscordRoles): at most 250
// entries, each with a snowflake id and a string name. Names are
// returned unclipped; the service clips them to the wire limit the
// way Bun's roleName does after the adapter call.
func decodeDiscordAccessRoles(res json.RawMessage) ([]DiscordAccessRole, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, err
	}
	encoded, ok := raw["roles"]
	if !ok || string(encoded) == "null" {
		return nil, errors.New("discord: listRoles answer is not a role list")
	}
	var items []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(encoded, &items); err != nil {
		return nil, err
	}
	if len(items) > discordAccessMaxRoles {
		return nil, errors.New("discord: listRoles answer is not a role list")
	}
	out := make([]DiscordAccessRole, 0, len(items))
	for _, r := range items {
		if !discordAccessRoleIDPattern.MatchString(r.ID) {
			return nil, errors.New("discord: listRoles answer carries an invalid role id")
		}
		out = append(out, DiscordAccessRole{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// requireGuild enforces Bun #requireConnection: a nil service or a
// workspace the connected check does not know answers the honest
// not-connected 400.
func (s *DiscordAccessService) requireGuild(workspaceID string) error {
	if s == nil || s.connected == nil || !s.connected(workspaceID) {
		return errUnsupported(discordAccessNotConnectedText)
	}
	return nil
}

// Access returns the guild's stored allow-list (Bun
// MessagingService.discordAccess): empty means everyone may use
// OpenBot in the guild.
func (s *DiscordAccessService) Access(workspaceID string) ([]DiscordAccessRole, error) {
	if err := s.requireGuild(workspaceID); err != nil {
		return nil, err
	}
	if s.store == nil {
		return nil, errUnsupported(discordAccessUnsupportedText)
	}
	return s.store.list(workspaceID), nil
}

// AuthorAllowed reports whether an inbound Discord author may use
// OpenBot in the guild (Bun #authorAllowed): an empty allow-list
// allows everyone, otherwise any shared role id allows. This is the
// seam the coordinator/transport consumes; the transport does not
// enforce it yet (see the lane report), so storing overrides here
// does not by itself change ingress behavior.
func (s *DiscordAccessService) AuthorAllowed(workspaceID string, authorRoleIDs []string) bool {
	if s == nil || s.store == nil {
		return true
	}
	allowed := s.store.list(workspaceID)
	if len(allowed) == 0 {
		return true
	}
	have := make(map[string]bool, len(authorRoleIDs))
	for _, id := range authorRoleIDs {
		have[id] = true
	}
	for _, role := range allowed {
		if have[role.ID] {
			return true
		}
	}
	return false
}

// Roles lists the guild's live Discord roles (Bun
// MessagingService.listDiscordRoles): the connected check first,
// then the injected driver; names are clipped to 100 UTF-16 units.
// A Discord invalid_request refusal keeps its own honest text;
// every other driver failure (no driver, relay not ready, unknown
// guild, malformed answer, invalid or over-limit entries) answers
// relay-unavailable — never a generic 500.
func (s *DiscordAccessService) Roles(ctx context.Context, workspaceID string) ([]DiscordAccessRole, error) {
	if err := s.requireGuild(workspaceID); err != nil {
		return nil, err
	}
	if s.driver == nil {
		return nil, errUnsupported(discordAccessRelayUnavailableText)
	}
	roles, err := s.driver.ListRoles(ctx, workspaceID)
	if err != nil {
		var apiErr *ingress.DiscordAPIError
		if errors.As(err, &apiErr) && apiErr.Code == "invalid_request" {
			return nil, errUnsupported(discordAccessRolesUnsupportedText)
		}
		return nil, errUnsupported(discordAccessRelayUnavailableText)
	}
	if len(roles) > discordAccessMaxRoles {
		return nil, errUnsupported(discordAccessRelayUnavailableText)
	}
	out := make([]DiscordAccessRole, 0, len(roles))
	for _, r := range roles {
		if !discordAccessRoleIDPattern.MatchString(r.ID) {
			return nil, errUnsupported(discordAccessRelayUnavailableText)
		}
		out = append(out, DiscordAccessRole{ID: r.ID, Name: truncateUTF16(r.Name, discordAccessRoleNameLimit)})
	}
	return out, nil
}

// Update replaces the guild's allow-list (Bun
// MessagingService.setDiscordAccess over parseDiscordAllowedRoles):
// the roles are validated (at most 50, snowflake ids, names at most
// 100 UTF-16 units, no duplicated ids) and any violation is the
// honest 400 "allowedRoles is invalid." The stored list is
// returned in Bun order.
func (s *DiscordAccessService) Update(workspaceID string, roles []DiscordAccessRole) ([]DiscordAccessRole, error) {
	if err := s.requireGuild(workspaceID); err != nil {
		return nil, err
	}
	if s.store == nil {
		return nil, errUnsupported(discordAccessUnsupportedText)
	}
	if err := discordAccessValidateAllowedRoles(roles); err != nil {
		return nil, err
	}
	stored, err := s.store.replace(workspaceID, roles)
	if err != nil {
		return nil, errHost("discord access update failed: " + err.Error())
	}
	return stored, nil
}

// discordAccessValidateAllowedRoles is parseDiscordAllowedRoles'
// checks (ipc-messaging.ts:251-255) as an error.
func discordAccessValidateAllowedRoles(roles []DiscordAccessRole) error {
	if len(roles) > discordAccessMaxAllowedRoles {
		return errInvalid("allowedRoles is invalid.")
	}
	seen := make(map[string]bool, len(roles))
	for _, r := range roles {
		if !discordAccessRoleIDPattern.MatchString(r.ID) || utf16Len(r.Name) > discordAccessRoleNameLimit {
			return errInvalid("allowedRoles is invalid.")
		}
		if seen[r.ID] {
			return errInvalid("allowedRoles is invalid.")
		}
		seen[r.ID] = true
	}
	return nil
}

// discordAccessWorkspaceID reads the required workspaceId field
// (Bun stringField(..., false, 128): present string, non-blank,
// at most 128 UTF-16 units).
func discordAccessWorkspaceID(raw map[string]json.RawMessage) (string, error) {
	workspaceID, err := stringField(raw, "workspaceId", discordAccessWorkspaceLimit)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(workspaceID) == "" {
		return "", errInvalid("request body must carry workspaceId")
	}
	return workspaceID, nil
}

// discordAccessParseAllowedRoles decodes the update route's
// allowedRoles array with the same checks as the service layer
// (Bun parseDiscordAllowedRoles): a JSON array of at most 50
// {id, name} objects, snowflake ids, names at most 100 UTF-16
// units, no duplicated ids.
func discordAccessParseAllowedRoles(encoded json.RawMessage) ([]DiscordAccessRole, error) {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil || items == nil {
		return nil, errInvalid("allowedRoles is invalid.")
	}
	roles := make([]DiscordAccessRole, 0, len(items))
	for _, item := range items {
		id, err := stringField(item, "id", 24)
		if err != nil {
			return nil, errInvalid("allowedRoles is invalid.")
		}
		name, err := stringField(item, "name", discordAccessRoleNameLimit)
		if err != nil {
			return nil, errInvalid("allowedRoles is invalid.")
		}
		roles = append(roles, DiscordAccessRole{ID: id, Name: name})
	}
	if err := discordAccessValidateAllowedRoles(roles); err != nil {
		return nil, err
	}
	return roles, nil
}

// WithDiscordAccess returns the three discord-access-v1 routes for
// svc (nil svc answers the honest unsupported 400 on every route,
// mirroring Bun's no-connectors branch). The coordinator appends
// them in connectors.Routes (routes.go) and announces the
// capability only in the same batch that wires a real service —
// see docs/lanes/discord_access.md for the exact lines.
func WithDiscordAccess(svc *DiscordAccessService) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/discord/access", Capability: CapabilityDiscordAccess, Handler: discordAccessAccessHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/discord/roles", Capability: CapabilityDiscordAccess, Handler: discordAccessRolesHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/discord/access/update", Capability: CapabilityDiscordAccess, Handler: discordAccessUpdateHandler(svc), Admin: true},
	}
}

func discordAccessAccessHandler(svc *DiscordAccessService) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported(discordAccessUnsupportedText)
		}
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := discordAccessWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		roles, err := svc.Access(workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		if roles == nil {
			roles = []DiscordAccessRole{}
		}
		return ok(map[string]any{"allowedRoles": roles})
	}
}

func discordAccessRolesHandler(svc *DiscordAccessService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported(discordAccessUnsupportedText)
		}
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := discordAccessWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		roles, err := svc.Roles(ctx, workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		if roles == nil {
			roles = []DiscordAccessRole{}
		}
		return ok(map[string]any{"roles": roles})
	}
}

func discordAccessUpdateHandler(svc *DiscordAccessService) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported(discordAccessUnsupportedText)
		}
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := discordAccessWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		encoded, present := raw["allowedRoles"]
		if !present {
			return teamapi.Result{}, errInvalid("allowedRoles is invalid.")
		}
		roles, err := discordAccessParseAllowedRoles(encoded)
		if err != nil {
			return teamapi.Result{}, err
		}
		stored, err := svc.Update(workspaceID, roles)
		if err != nil {
			return teamapi.Result{}, err
		}
		if stored == nil {
			stored = []DiscordAccessRole{}
		}
		return ok(map[string]any{"allowedRoles": stored})
	}
}
