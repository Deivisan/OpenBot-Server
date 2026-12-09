// Host-admin core slice (inventory §6 admin/host, lane L3): the
// settings surfaces with a complete producer in this host.
//
// In scope here (exact inventory module names):
//   - host-admin-v1: POST /v1/admin/host/identity (route-host-admin.ts)
//   - host-timezone-v1: settings + update (route-host-timezone.ts)
//   - host-turn-limits-v1: settings + update (route-host-turn-limits.ts)
//   - host-turn-limits-events-v1: the host-turn-limits-changed event,
//     no HTTP routes (host-turn-limits-events-v1.ts)
//   - host-agent-limit-v1: settings + update (route-host-agent-limit.ts)
//
// Wire shapes follow the pinned contracts (team-protocol/host-*.ts +
// admin-wire.ts sparse fields: unknown keys are rejected here by
// decodeAdminBody/decodeExactBody, the Go exact-body precedent) and
// the Bun producers:
//
//   - timezone: stored zone or null, plus systemTimezone. Update
//     validates with time.LoadLocation (the Go spelling of Bun
//     validTimezone/Intl; see IsValidHostTimezone) and persists
//     openbot-server-timezone-v1.json {version:1, timezone} in
//     userData — the Bun ServerTimezonePreferenceStore file.
//   - turn-limits: {turnLimit: 1..128|"unlimited"|null,
//     automaticTurnLimit: 1..1024|null, agentTaskLimit: 1..64|null,
//     defaultAgentTaskLimit: 4}. Update takes {turnLimit,
//     agentTaskLimit}; automaticTurnLimit is a producer seam (Bun:
//     hostMemory.turnLimit(); nil serves null). Persists
//     openbot-host-turn-limits-v1.json. A successful update fires
//     OnHostTurnLimitsChanged (Bun: the store onChange ->
//     service.turnLimitsChanged() broadcast of
//     {type:"host-turn-limits-changed"}).
//   - agent-limit: {limit: 1..500|null, defaultLimit: 100,
//     agentCount}. Persists openbot-host-agent-limit-v1.json.
//     agentCount is the roster length Store.ListAgents serves (the
//     SQL adapter caps that list at 500; no other count producer
//     exists here, and 0 when no Store is wired).
//   - identity: {serverName?, logo?} -> {}. Parse-level validation
//     mirrors Bun parseHostIdentity (serverName string(32), trimmed
//     at least 6 UTF-16 units; logo png/jpeg/webp, base64 at most
//     699052 UTF-16 units, decoded at most 512 KiB with a matching
//     image signature — avatar-images.ts). Persistence is a seam
//     (HostIdentityUpdater): the Bun producer writes the team store
//     (openbot-team-server-v2.json) plus a logo file, and re-runs
//     validateServerName (length + slug rule) there — failures the
//     Bun route answers 409. This host's account package only reads
//     that file, so no honest writer exists in teamapi; wiring one
//     is a coordinator line (see HostAdminDeps).
//
// Admin gating mirrors Bun requireAdmin on every route here (the
// Route.Admin flag: a remote non-admin peer gets 403
// admin_required from the dispatcher; the local socket is never
// gated).
//
// Announce policy (announce only with producer + test):
//   - host-timezone-v1, host-turn-limits-v1, host-agent-limit-v1:
//     announced when WithHostAdmin attaches (the preference stores
//     above are the complete producers).
//   - host-admin-v1: announced ONLY when a HostIdentityUpdater is
//     wired. Without one the route still validates (400 on invalid
//     input) and then answers an honest 400 unsupported, like the
//     agent-usage-limit switch seam.
//   - host-turn-limits-events-v1: announced ONLY when
//     OnHostTurnLimitsChanged is wired (the daemon emitter that
//     broadcasts host-turn-limits-changed is a coordinator line,
//     like emitMemoriesChanged). The hook fires after every
//     successful turn-limits update, changed or not (Bun parity).
//
// Deferred from §6 (24 modules; reason per module):
//   - background-processes-v1: needs a process supervisor producer;
//     stop is destructive — owner decision.
//   - computer-activity-v1: client-activity producer (desktop/app
//     side) does not exist on the headless host.
//   - focus-use-v1: client-focus producer does not exist here.
//   - host-appearance-v1: appearance state lives in the team store
//     behind the same identity seam as host-admin-v1; lands with
//     the identity updater.
//   - host-key-rotation-v1: rotates the host identity key —
//     destructive/security-critical; owner decision + account key
//     plumbing.
//   - host-member-update-v1: member release/update channel; no
//     update mechanism exists (owner decision with host-update-v1).
//   - host-personality-v1: personality preference plus its consumer
//     in the prompt pipeline; the consumer is outside this slice.
//   - host-release-v1: release check needs an update service; no
//     producer (owner decision with host-update-v1).
//   - host-restart-v1: restarts the host process — destructive;
//     supervisor contract is an owner decision.
//   - host-signal-home-v1: Signal home follow/list needs remote
//     account plumbing beyond this slice.
//   - host-update-early-access-v1: rides on the host-update-v1
//     mechanism; deferred with it.
//   - host-update-v1: self-update (download/verify/apply) is
//     destructive and needs artifact/signing decisions — owner.
//   - hosted-sites-v1: hosted-sites deploy/serve producer absent.
//   - local-servers-v1: local-server registry/supervision producer
//     absent; create/delete needs a process decision.
//   - machine-resources-v1: metrics sampling producer and alert
//     consumer absent.
//   - owner-transfer-v1: ownership transfer is security-critical;
//     owner decision + account plumbing.
//   - server-audit-v1: audit-event producer absent (needs an
//     event-sourcing decision).
//   - server-recap-v1: recap generation producer (summarizer)
//     absent.
//   - server-safe-mode-v1: safe-mode boot state machine is an
//     owner/boot decision.
//   - host-voice-model-v1 (task list; inventory voice area):
//     STT/voice-model producer lives in the voice lane.
package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
)

// Capability names (the pinned *-v1 contracts).
const (
	HostAdminCapability            = "host-admin-v1"
	HostTimezoneCapability         = "host-timezone-v1"
	HostTurnLimitsCapability       = "host-turn-limits-v1"
	HostTurnLimitsEventsCapability = "host-turn-limits-events-v1"
	HostAgentLimitCapability       = "host-agent-limit-v1"
)

// Preference file names (application-services.ts).
const (
	hostTimezonePreferenceFile   = "openbot-server-timezone-v1.json"
	hostTurnLimitsPreferenceFile = "openbot-host-turn-limits-v1.json"
	hostAgentLimitPreferenceFile = "openbot-host-agent-limit-v1.json"
)

// Host identity wire bounds (host-admin-v1.ts, INPUT_LIMITS,
// avatar-images.ts).
const (
	// HostIdentityServerNameMaxUTF16 is INPUT_LIMITS.serverName (32),
	// counted in UTF-16 units over the untrimmed value.
	HostIdentityServerNameMaxUTF16 = 32
	// HostIdentityServerNameMinUTF16 is INPUT_LIMITS.serverNameMin (6),
	// counted over the trimmed value.
	HostIdentityServerNameMinUTF16 = 6
	// HostIdentityLogoBase64MaxUTF16 is the codec's logo data bound
	// (string(699052)), counted in UTF-16 units.
	HostIdentityLogoBase64MaxUTF16 = 699_052
	// HostIdentityLogoMaxBytes is AVATAR_IMAGE_LIMITS.storedBytes.
	HostIdentityLogoMaxBytes = 512 * 1024
)

// HostIdentityLogoUpdate is one validated logo change: Clear removes
// the logo (wire null); otherwise MimeType/Data carry the decoded
// image (a png/jpeg/webp signature was already verified).
type HostIdentityLogoUpdate struct {
	Clear    bool
	MimeType string
	Data     []byte
}

// HostIdentityUpdate is one validated identity change. ServerName is
// nil when the body omitted it (the value is the trimmed name — Bun
// parseHostIdentity returns it untrimmed and TeamStore stores it
// trimmed). Logo is nil when the body omitted it.
type HostIdentityUpdate struct {
	ServerName *string
	Logo       *HostIdentityLogoUpdate
}

// HostIdentityUpdater is the identity persistence seam (Bun
// TeamApiHostIdentity.updateIdentity). The implementation owns the
// Bun TeamStore semantics the route cannot: re-validating the name
// (validateServerName, including the slug rule), writing the team
// store and logo file, and refusing when no identity is configured.
// Any error is answered 409 with its message (Bun route-host-admin).
type HostIdentityUpdater interface {
	UpdateHostIdentity(ctx context.Context, update HostIdentityUpdate) error
}

// HostAdminDeps is everything the host-admin routes need. Dir is
// userData (the preference files live there under their Bun names);
// with an empty Dir the attach is a no-op. Store, when set, feeds
// the agent-limit agentCount. SystemTimezone and
// AutomaticTurnLimit are producer seams (nil = the defaults in
// host_admin_preferences.go). OnHostTurnLimitsChanged, when set,
// fires after a successful turn-limits update (the coordinator
// wires it to the bridge host-turn-limits-changed broadcast) and
// enables the events capability. Identity, when set, is the
// identity persistence producer and enables host-admin-v1.
type HostAdminDeps struct {
	Dir                     string
	Store                   Store
	SystemTimezone          func() string
	AutomaticTurnLimit      func() *int
	OnHostTurnLimitsChanged func()
	Identity                HostIdentityUpdater
}

// WithHostAdmin appends the host-admin routes (the WithAgentMemories
// pattern: append routes, ensure each manifest entry idempotently,
// announce only with a complete producer — see the file header).
// Call it once at startup; with no Dir it is a no-op. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithHostAdmin(deps HostAdminDeps) []string {
	if deps.Dir == "" {
		return nil
	}
	svc := &hostAdminService{
		deps: deps,
		timezone: &HostTimezoneStore{
			Path:           filepath.Join(deps.Dir, hostTimezonePreferenceFile),
			SystemTimezone: deps.SystemTimezone,
		},
		turnLimits: &HostTurnLimitsStore{
			Path:               filepath.Join(deps.Dir, hostTurnLimitsPreferenceFile),
			AutomaticTurnLimit: deps.AutomaticTurnLimit,
		},
		agentLimit: &HostAgentLimitStore{
			Path: filepath.Join(deps.Dir, hostAgentLimitPreferenceFile),
		},
	}
	identityRoutes := []Route{
		{Method: "POST", Pattern: "/v1/admin/host/identity", Capability: HostAdminCapability, Handler: svc.identityUpdate, Admin: true},
	}
	timezoneRoutes := []Route{
		{Method: "POST", Pattern: "/v1/admin/host/timezone", Capability: HostTimezoneCapability, Handler: svc.timezoneGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/timezone/update", Capability: HostTimezoneCapability, Handler: svc.timezoneUpdate, Admin: true},
	}
	turnLimitsRoutes := []Route{
		{Method: "POST", Pattern: "/v1/admin/host/turn-limits", Capability: HostTurnLimitsCapability, Handler: svc.turnLimitsGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/turn-limits/update", Capability: HostTurnLimitsCapability, Handler: svc.turnLimitsUpdate, Admin: true},
	}
	agentLimitRoutes := []Route{
		{Method: "POST", Pattern: "/v1/admin/host/agent-limit", Capability: HostAgentLimitCapability, Handler: svc.agentLimitGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/agent-limit/update", Capability: HostAgentLimitCapability, Handler: svc.agentLimitUpdate, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, identityRoutes...)
	r.routes = append(r.routes, timezoneRoutes...)
	r.routes = append(r.routes, turnLimitsRoutes...)
	r.routes = append(r.routes, agentLimitRoutes...)
	r.ensureCapabilityDefLocked(HostAdminCapability, routeRefsOf(identityRoutes))
	r.ensureCapabilityDefLocked(HostTimezoneCapability, routeRefsOf(timezoneRoutes))
	r.ensureCapabilityDefLocked(HostTurnLimitsCapability, routeRefsOf(turnLimitsRoutes))
	r.ensureCapabilityDefLocked(HostAgentLimitCapability, routeRefsOf(agentLimitRoutes))
	r.ensureCapabilityDefLocked(HostTurnLimitsEventsCapability, nil)
	attached := []string{}
	if deps.Identity != nil {
		r.setAnnouncedLocked(HostAdminCapability)
		attached = append(attached, HostAdminCapability)
	}
	r.setAnnouncedLocked(HostTimezoneCapability)
	attached = append(attached, HostTimezoneCapability)
	r.setAnnouncedLocked(HostTurnLimitsCapability)
	attached = append(attached, HostTurnLimitsCapability)
	r.setAnnouncedLocked(HostAgentLimitCapability)
	attached = append(attached, HostAgentLimitCapability)
	if deps.OnHostTurnLimitsChanged != nil {
		r.setAnnouncedLocked(HostTurnLimitsEventsCapability)
		attached = append(attached, HostTurnLimitsEventsCapability)
	}
	return attached
}

type hostAdminService struct {
	deps       HostAdminDeps
	timezone   *HostTimezoneStore
	turnLimits *HostTurnLimitsStore
	agentLimit *HostAgentLimitStore
}

// agentCount is the agent-limit snapshot count: the roster length,
// or 0 with no store wired.
func (s *hostAdminService) agentCount(ctx context.Context) (int, error) {
	if s.deps.Store == nil {
		return 0, nil
	}
	agents, err := s.deps.Store.ListAgents(ctx)
	if err != nil {
		return 0, err
	}
	return len(agents), nil
}

// --- host-timezone-v1 ---------------------------------------------------------

// timezoneGet serves POST /v1/admin/host/timezone ->
// {timezone, systemTimezone}.
func (s *hostAdminService) timezoneGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.timezone.Snapshot()}, nil
}

// timezoneUpdate serves POST /v1/admin/host/timezone/update
// {timezone} -> the new snapshot. Null clears the override; a string
// must load as a zone (Bun parseServerTimezone).
func (s *hostAdminService) timezoneUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "timezone")
	if err != nil {
		return Result{}, err
	}
	timezone, err := decodeHostAdminTimezoneValue(raw["timezone"])
	if err != nil {
		return Result{}, err
	}
	if _, err := s.timezone.Set(timezone); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.timezone.Snapshot()}, nil
}

// decodeHostAdminTimezoneValue decodes the update body's timezone
// field: null clears, otherwise a string of at most 128 UTF-16 units
// naming a loadable zone. Anything else is a 400.
func decodeHostAdminTimezoneValue(encoded json.RawMessage) (*string, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	value, err := decodeRawString(map[string]json.RawMessage{"timezone": encoded}, "timezone")
	if err != nil {
		return nil, errInvalid("Invalid server timezone.")
	}
	if !IsValidHostTimezone(value) {
		return nil, errInvalid("Invalid server timezone.")
	}
	return &value, nil
}

// --- host-turn-limits-v1 ------------------------------------------------------

// turnLimitsGet serves POST /v1/admin/host/turn-limits -> the
// snapshot.
func (s *hostAdminService) turnLimitsGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.turnLimits.Snapshot()}, nil
}

// turnLimitsUpdate serves POST /v1/admin/host/turn-limits/update
// {turnLimit, agentTaskLimit} -> the new snapshot. Both keys are
// required (nullable: null clears). A successful write fires the
// changed hook (host-turn-limits-changed).
func (s *hostAdminService) turnLimitsUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "turnLimit", "agentTaskLimit")
	if err != nil {
		return Result{}, err
	}
	turnLimit, err := decodeHostAdminTurnLimit(raw["turnLimit"])
	if err != nil {
		return Result{}, err
	}
	agentTaskLimit, err := decodeHostAdminBoundedInt(raw["agentTaskLimit"], 1, HostAgentTaskLimitMax, "Invalid turn limit.")
	if err != nil {
		return Result{}, err
	}
	if err := s.turnLimits.Set(turnLimit, agentTaskLimit); err != nil {
		return Result{}, err
	}
	if s.deps.OnHostTurnLimitsChanged != nil {
		s.deps.OnHostTurnLimitsChanged()
	}
	return Result{Status: http.StatusOK, Body: s.turnLimits.Snapshot()}, nil
}

// decodeHostAdminTurnLimit decodes the update body's turnLimit
// field: null clears, "unlimited" or an integer in 1..128 sets.
func decodeHostAdminTurnLimit(encoded json.RawMessage) (*HostTurnLimit, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var limit HostTurnLimit
	if err := json.Unmarshal(encoded, &limit); err != nil {
		return nil, errInvalid("Invalid turn limit.")
	}
	return &limit, nil
}

// --- host-agent-limit-v1 ------------------------------------------------------

// agentLimitGet serves POST /v1/admin/host/agent-limit ->
// {limit, defaultLimit, agentCount}.
func (s *hostAdminService) agentLimitGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	count, err := s.agentCount(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.agentLimit.Snapshot(count)}, nil
}

// agentLimitUpdate serves POST /v1/admin/host/agent-limit/update
// {limit} -> the new snapshot. Null clears (the default applies); a
// value outside 1..500 is a 400.
func (s *hostAdminService) agentLimitUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "limit")
	if err != nil {
		return Result{}, err
	}
	limit, err := decodeHostAdminBoundedInt(raw["limit"], 1, HostAgentLimitMax, "Invalid agent limit.")
	if err != nil {
		return Result{}, err
	}
	if _, err := s.agentLimit.Set(limit); err != nil {
		return Result{}, err
	}
	count, err := s.agentCount(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.agentLimit.Snapshot(count)}, nil
}

// --- host-admin-v1 ------------------------------------------------------------

// identityUpdate serves POST /v1/admin/host/identity
// {serverName?, logo?} -> {}. Validation mirrors the Bun route parse
// (400); without an updater the validated change answers an honest
// 400 unsupported; an updater error answers 409 with its message.
func (s *hostAdminService) identityUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeAdminBody(req.Body, nil, []string{"serverName", "logo"})
	if err != nil {
		return Result{}, err
	}
	_, hasName := raw["serverName"]
	_, hasLogo := raw["logo"]
	if !hasName && !hasLogo {
		return Result{}, errInvalid("A host identity change is required.")
	}
	update := HostIdentityUpdate{}
	if hasName {
		name, err := decodeHostAdminServerName(raw["serverName"])
		if err != nil {
			return Result{}, err
		}
		update.ServerName = &name
	}
	if hasLogo {
		logo, err := decodeHostAdminLogo(raw["logo"])
		if err != nil {
			return Result{}, err
		}
		update.Logo = logo
	}
	if s.deps.Identity == nil {
		return Result{}, errUnsupported("host identity updates are not available on this host")
	}
	if err := s.deps.Identity.UpdateHostIdentity(ctx, update); err != nil {
		var rpcErr *Error
		if errors.As(err, &rpcErr) {
			return Result{}, rpcErr
		}
		return Result{}, &Error{Code: "conflict", Message: err.Error(), Status: http.StatusConflict}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// decodeHostAdminServerName decodes the optional serverName field
// (Bun requireString + the trimmed-minimum parse check): a string,
// non-blank, at most 32 UTF-16 units untrimmed, at least 6 trimmed.
// The trimmed value is what the updater stores.
func decodeHostAdminServerName(encoded json.RawMessage) (string, error) {
	if string(encoded) == "null" {
		return "", errInvalid("serverName must be a string")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", errInvalid("serverName must be a string")
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errInvalid("serverName is required.")
	}
	if utf16Len(value) > HostIdentityServerNameMaxUTF16 {
		return "", errInvalid("serverName is too long.")
	}
	if utf16Len(trimmed) < HostIdentityServerNameMinUTF16 {
		return "", errInvalid("Server name must contain at least 6 characters.")
	}
	return trimmed, nil
}

// decodeHostAdminLogo decodes the optional logo field: null clears;
// otherwise exactly {mimeType, data} with a png/jpeg/webp mime type,
// base64 data of at most 699052 UTF-16 units decoding to at most
// 512 KiB whose signature matches the mime type (Bun
// parseAvatarImage + avatar-images.ts). Every failure is the one
// Bun logo error (400).
func decodeHostAdminLogo(encoded json.RawMessage) (*HostIdentityLogoUpdate, error) {
	invalid := func() (*HostIdentityLogoUpdate, error) {
		return nil, errInvalid("Invalid server logo.")
	}
	if string(encoded) == "null" {
		return &HostIdentityLogoUpdate{Clear: true}, nil
	}
	inner, err := decodeExactBody(encoded, "mimeType", "data")
	if err != nil {
		return invalid()
	}
	mimeType, err := decodeRawString(inner, "mimeType")
	if err != nil {
		return invalid()
	}
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return invalid()
	}
	data, err := decodeRawString(inner, "data")
	if err != nil {
		return invalid()
	}
	if utf16Len(data) > HostIdentityLogoBase64MaxUTF16 {
		return invalid()
	}
	bytes, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		bytes, err = base64.RawStdEncoding.DecodeString(data)
		if err != nil {
			return invalid()
		}
	}
	if len(bytes) == 0 || len(bytes) > HostIdentityLogoMaxBytes {
		return invalid()
	}
	if !hostAdminLogoSignatureOK(mimeType, bytes) {
		return invalid()
	}
	return &HostIdentityLogoUpdate{MimeType: mimeType, Data: bytes}, nil
}

// hostAdminLogoSignatureOK reports whether bytes start with the
// signature of mimeType (avatar-images.ts hasImageSignature).
func hostAdminLogoSignatureOK(mimeType string, bytes []byte) bool {
	has := func(prefix []byte) bool {
		if len(bytes) < len(prefix) {
			return false
		}
		for i, b := range prefix {
			if bytes[i] != b {
				return false
			}
		}
		return true
	}
	switch mimeType {
	case "image/png":
		return has([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	case "image/jpeg":
		return has([]byte{0xFF, 0xD8, 0xFF})
	case "image/webp":
		return len(bytes) >= 12 && has([]byte{'R', 'I', 'F', 'F'}) &&
			bytes[8] == 'W' && bytes[9] == 'E' && bytes[10] == 'B' && bytes[11] == 'P'
	default:
		return false
	}
}
