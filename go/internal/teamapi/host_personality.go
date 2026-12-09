// Host personality preference (host-personality-v1,
// team-protocol/host-personality-v1.ts; Bun producer
// server-personality-preference-store.ts, route
// team-api/route-host-personality.ts):
//
//   - POST /v1/host/personality {} -> {responseStyle} — any member
//     (Bun: the settings route never calls requireAdmin).
//   - POST /v1/admin/host/personality/update {responseStyle} ->
//     {responseStyle} — admin only (Bun requireAdmin; here the
//     Route.Admin flag).
//
// Wire contract: responseStyle is oneOf("natural", "classic")
// (host-personality-v1.ts responseStyle, admin-wire.ts oneOf — no
// separate string(n) bound; enum membership is the bound, and the
// decoder below also applies the explicit UTF-16 gate every Go lane
// uses: at most HostPersonalityStyleMaxUTF16 units, the length of
// the longest accepted value). The one invalid-value text is Bun's
// error.host.personalityInvalid ("This response style is not
// known."). Unknown keys are rejected by decodeExactBody (the Go
// exact-body precedent for admin-wire fields codecs).
//
// Persistence is the Bun preference file
// openbot-server-personality-v1.json {version:1, responseStyle} in
// userData (application-services.ts
// SERVER_PERSONALITY_PREFERENCE_FILE). Load is whole-or-default,
// like the Bun store load(): a missing, corrupt, wrong-version or
// invalid-style file reads as the default "natural"
// (DEFAULT_RESPONSE_STYLE, ipc-host-personality.ts); "classic" is
// LEGACY_RESPONSE_STYLE there. The store is stateless (Path only):
// Load reads the file on demand and Set writes it atomically, so
// two instances over one path (the router's and the turns
// consumer's) always agree.
//
// Announce policy (announce only with route + consumer): the
// routes serve the preference with either a Dir-derived store or a
// shared Store, but host-personality-v1 is announced ONLY when
// Deps.Store is set — the daemon hands that same instance to the
// turns consumer (turns.Driver.AttachPersonality, see
// internal/turns/personality.go), which is what makes the setting
// live in prompts. With only Dir the preference round-trips
// honestly and the capability stays unannounced, so the app never
// shows a personality switch whose stored value nothing consumes
// (the deferral reason in host_resources.go). No session-unload
// hook is needed on change: Bun fires
// service.responseStyleChanged() to unload agent threads, but the
// Go driver builds a fresh ACP client (and session) per turn, so
// the next turn reads the new style by construction.
package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability name and routes (host-personality-v1.ts).
const (
	HostPersonalityCapability = "host-personality-v1"

	HostPersonalitySettingsRoute = "/v1/host/personality"
	HostPersonalityUpdateRoute   = "/v1/admin/host/personality/update"
)

// HostPersonalityPreferenceFile is the Bun preference file
// (application-services.ts SERVER_PERSONALITY_PREFERENCE_FILE).
const HostPersonalityPreferenceFile = "openbot-server-personality-v1.json"

// ResponseStyle values (ipc-host-personality.ts RESPONSE_STYLES).
// DefaultResponseStyle is the Bun DEFAULT_RESPONSE_STYLE.
const (
	ResponseStyleNatural = "natural"
	ResponseStyleClassic = "classic"

	DefaultResponseStyle = ResponseStyleNatural
)

// HostPersonalityStyleMaxUTF16 is the explicit UTF-16 gate for the
// responseStyle value: the length, in UTF-16 units (JS .length),
// of the longest accepted value ("natural" and "classic" are both
// 7). The oneOf codec has no separate string(n) bound — any value
// past this length fails enum membership anyway — but the bound is
// checked in UTF-16 units first, like every other wire string in
// this host.
const HostPersonalityStyleMaxUTF16 = 7

// personalityInvalidMessage is Bun's error.host.personalityInvalid
// (en/host.ts), the one text every invalid style answers.
const personalityInvalidMessage = "This response style is not known."

// HostPersonality is the personality preference snapshot
// ({responseStyle: natural|classic}).
type HostPersonality struct {
	ResponseStyle string
}

// IsValidResponseStyle reports whether style is an accepted
// response style (Bun isResponseStyle).
func IsValidResponseStyle(style string) bool {
	return style == ResponseStyleNatural || style == ResponseStyleClassic
}

// Valid reports whether the snapshot carries an accepted style.
func (p HostPersonality) Valid() bool {
	return IsValidResponseStyle(p.ResponseStyle)
}

// DefaultHostPersonality is the Bun default snapshot.
func DefaultHostPersonality() HostPersonality {
	return HostPersonality{ResponseStyle: DefaultResponseStyle}
}

// HostPersonalityStore is the personality preference file
// (openbot-server-personality-v1.json,
// server-personality-preference-store.ts). Load reads on demand: a
// missing, corrupt, wrong-version or invalid-style file reads as
// the default, whole.
type HostPersonalityStore struct {
	Path string
}

type hostPersonalityFile struct {
	Version       int    `json:"version"`
	ResponseStyle string `json:"responseStyle"`
}

// Load returns the stored personality, or the default when the
// file is unusable in any part.
func (s *HostPersonalityStore) Load() HostPersonality {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return DefaultHostPersonality()
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return DefaultHostPersonality()
	}
	style, err := decodeRawString(raw, "responseStyle")
	if err != nil || utf16Len(style) > HostPersonalityStyleMaxUTF16 || !IsValidResponseStyle(style) {
		return DefaultHostPersonality()
	}
	return HostPersonality{ResponseStyle: style}
}

// ResponseStyle returns the effective style. It is the seam the
// turns consumer reads (turns.PersonalityProvider).
func (s *HostPersonalityStore) ResponseStyle() string {
	return s.Load().ResponseStyle
}

// Set persists a validated personality and returns it. An invalid
// style is the one Bun personality error (400).
func (s *HostPersonalityStore) Set(personality HostPersonality) (HostPersonality, error) {
	if utf16Len(personality.ResponseStyle) > HostPersonalityStyleMaxUTF16 || !personality.Valid() {
		return HostPersonality{}, errInvalid(personalityInvalidMessage)
	}
	if err := store.WriteJSONAtomic(s.Path, hostPersonalityFile{
		Version:       1,
		ResponseStyle: personality.ResponseStyle,
	}, 0o644); err != nil {
		return HostPersonality{}, err
	}
	return personality, nil
}

// Snapshot is the wire answer {responseStyle}.
func (s *HostPersonalityStore) Snapshot() map[string]any {
	return map[string]any{"responseStyle": s.Load().ResponseStyle}
}

// HostPersonalityDeps is everything the personality routes need.
// Store, when set, is the shared preference store the daemon also
// hands to the turns consumer (turns.Driver.AttachPersonality) and
// enables the host-personality-v1 announcement (see the announce
// policy in the file header). With only Dir, a store over
// Dir/openbot-server-personality-v1.json serves the routes
// unannounced. With neither, the attach is a no-op.
type HostPersonalityDeps struct {
	Dir   string
	Store *HostPersonalityStore
}

// WithHostPersonality appends the personality routes and announces
// host-personality-v1 only when a shared Store is wired (route +
// consumer both exist). Call it once at startup. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithHostPersonality(deps HostPersonalityDeps) []string {
	store := deps.Store
	if store == nil {
		if deps.Dir == "" {
			return nil
		}
		store = &HostPersonalityStore{
			Path: filepath.Join(deps.Dir, HostPersonalityPreferenceFile),
		}
	}
	svc := &hostPersonalityService{store: store}
	routes := []Route{
		{Method: "POST", Pattern: HostPersonalitySettingsRoute, Capability: HostPersonalityCapability, Handler: svc.get},
		{Method: "POST", Pattern: HostPersonalityUpdateRoute, Capability: HostPersonalityCapability, Handler: svc.update, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(HostPersonalityCapability, routeRefsOf(routes))
	if deps.Store != nil {
		r.setAnnouncedLocked(HostPersonalityCapability)
		return []string{HostPersonalityCapability}
	}
	return nil
}

type hostPersonalityService struct {
	store *HostPersonalityStore
}

// get serves POST /v1/host/personality {} -> {responseStyle}. Any
// member may read (Bun: no requireAdmin on the settings route).
func (s *hostPersonalityService) get(_ context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.store.Snapshot()}, nil
}

// update serves POST /v1/admin/host/personality/update
// {responseStyle} -> {responseStyle}. Admin gating is the route's
// Admin flag (403 admin_required for a remote non-admin peer).
func (s *hostPersonalityService) update(_ context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "responseStyle")
	if err != nil {
		return Result{}, err
	}
	personality, err := decodeHostPersonality(raw)
	if err != nil {
		return Result{}, err
	}
	saved, err := s.store.Set(personality)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"responseStyle": saved.ResponseStyle}}, nil
}

// decodeHostPersonality decodes the update body's responseStyle
// field: a string of at most HostPersonalityStyleMaxUTF16 UTF-16
// units naming an accepted style. Anything else (missing is
// caught by decodeExactBody; here: null, non-string, over-long or
// unknown value) is the one Bun personality error (400).
func decodeHostPersonality(raw map[string]json.RawMessage) (HostPersonality, error) {
	style, err := decodeRawString(raw, "responseStyle")
	if err != nil || utf16Len(style) > HostPersonalityStyleMaxUTF16 || !IsValidResponseStyle(style) {
		return HostPersonality{}, errInvalid(personalityInvalidMessage)
	}
	return HostPersonality{ResponseStyle: style}, nil
}
