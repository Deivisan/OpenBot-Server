// Host signal home (host-signal-home-v1,
// team-protocol/host-signal-home-v1.ts; Bun producers
// host-signal-home.ts + team-api/route-host-signal-home.ts):
//
//   - POST /v1/admin/host/signal-home {} ->
//     {preferred, current, homes:[{id, latencyMs}]} — any member
//     (Bun: the settings route never calls requireAdmin).
//   - POST /v1/admin/host/signal-home/update {home} ->
//     the new snapshot — admin only (Route.Admin).
//
// Wire contract (ipc-host-signal-home.ts): a home id matches
// ^[a-z0-9-]{1,32}$; preferred/current are homeId|null; homes holds
// at most SIGNAL_HOME_LIST_LIMIT (32) entries {id, latencyMs} with
// latencyMs a count (safe integer >= 0) or null (unmeasured or the
// health probe failed). Unknown keys are rejected by
// decodeExactBody (the Go exact-body precedent for admin-wire
// fields codecs), and every malformed choice answers the one Bun
// parse/unknown text (error.host.signalHomeUnknown).
//
// What the snapshot means in Bun (host-signal-home.ts):
//   - homes: the account service list (CentralAuth
//     listRemoteSignalHomes: POST /v2/remote/hosts/{hostId}/
//     signal-homes {machineToken} -> [{id, url}]), each url probed
//     at {origin}/health/ready (one warm-up + 3 samples, median,
//     60s reuse cache; failure serves null, never the url).
//   - preferred: the stored choice in openbot-signal-home-v1.json
//     ({version:1, home}) in userData.
//   - current: the home id the live Signal socket is on (nil when
//     offline). Setting a choice validates it against the listed
//     homes (unknown -> 400), persists the preference and follows
//     it (followSignalHome re-tickets onto the preferred home).
//
// No complete producer exists in this host today, so this slice is
// routes-over-seams only (the personality/identity precedent):
//   - internal/account: Client.IssueTicket returns
//     (signalURL, ticket) only. There is no list-homes call
//     (POST .../signal-homes) and no preferredSignalHome ticket
//     field (Bun RemoteHostTicketHome.preferredSignalHome), so no
//     Go code can enumerate the homes or ask the service for the
//     preferred one.
//   - internal/remote: Glue.Status surfaces Phase + SignalURL.
//     A signal URL is not a home id (it fails the id codec and
//     must never be surfaced as one) and the glue has no
//     current-home-id and no follow/re-ticket setter.
//   - latency probing and the preference file likewise have no
//     owner here; HostSignalHomePreferenceFile below names the
//     Bun file for the future producer adapter.
//
// Announce policy (announce only with producer + test):
// host-signal-home-v1 is announced ONLY when both a Reader and a
// Setter are wired (the capability owns both routes; announcing a
// read-only surface would advertise a selector whose update always
// fails, and the inverse likewise). With only a Reader the read
// serves and update answers honest 400 unsupported; with neither,
// both routes answer honest 400 unsupported, unannounced — the
// documented deferral until account/remote grow list + preferred
// ticket + follow (coordinator lines in the lane report). Update
// is therefore read-only-deferred: no fake preference write and no
// pretend follow happens without a real Setter whose adapter owns
// validation, persistence and the re-ticket.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// Capability name and routes (host-signal-home-v1.ts).
const (
	HostSignalHomeCapability = "host-signal-home-v1"

	HostSignalHomeSettingsRoute = "/v1/admin/host/signal-home"
	HostSignalHomeUpdateRoute   = "/v1/admin/host/signal-home/update"
)

// HostSignalHomeListLimit is SIGNAL_HOME_LIST_LIMIT
// (ipc-host-signal-home.ts): the most homes a snapshot may carry.
const HostSignalHomeListLimit = 32

// HostSignalHomePreferenceFile is the Bun preference file
// (host-signal-home.ts SIGNAL_HOME_PREFERENCE_FILE): {version:1,
// home} in userData. The future producer adapter persists the
// choice there (e.g. store.WriteJSONAtomic, like
// host_admin_preferences.go); this slice never writes it.
const HostSignalHomePreferenceFile = "openbot-signal-home-v1.json"

// hostSignalHomeIDMax is the {1,32} bound of the home id pattern
// (ipc-host-signal-home.ts SIGNAL_HOME_ID_PATTERN).
const hostSignalHomeIDMax = 32

// Bun error texts (error.host.signalHomeUnknown and
// error.team.hostSignalHomeUnsupported, en).
const (
	hostSignalHomeUnknownMessage     = "This Signal server is not available."
	hostSignalHomeUnsupportedMessage = "The Signal server choice is not supported by this connection."
)

// IsValidHostSignalHomeID reports whether id is a Signal home id
// (Bun isSignalHomeId): 1..32 chars of [a-z0-9-]. Byte-wise is
// exact here: every admitted byte is ASCII, so any multibyte
// rune fails a byte check.
func IsValidHostSignalHomeID(id string) bool {
	if len(id) == 0 || len(id) > hostSignalHomeIDMax {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' {
			continue
		}
		return false
	}
	return true
}

// HostSignalHome is one listed Signal server ({id, latencyMs}).
// It deliberately has no URL field: home URLs (and the machine
// token that lists them) stay inside the producer and never
// reach the wire.
type HostSignalHome struct {
	ID        string
	LatencyMs *int
}

// HostSignalHomeSettings is the settings snapshot
// ({preferred, current, homes}).
type HostSignalHomeSettings struct {
	Preferred *string
	Current   *string
	Homes     []HostSignalHome
}

// ErrHostSignalHomeUnknown is returned (possibly wrapped) by a
// HostSignalHomeSetter when the named home is not among the
// listed homes (Bun SignalHomeUnknownError). The update handler
// maps it to the Bun 400 unknown text.
var ErrHostSignalHomeUnknown = errors.New("host signal home unknown")

// HostSignalHomeReader is the read seam (Bun
// HostSignalHomeService.snapshot over listHomes + currentHome +
// the preference). A producer adapter must supply account-listed
// homes with probed latencies (only account-provided, validated
// wss / ws-loopback URLs may be probed at /health/ready, and the
// URLs themselves are never returned here), the home id the live
// Signal socket is on (nil when offline or automatic), and the
// stored preferred choice. Errors must not embed the machine
// token, a ticket, or a home URL: non-*Error errors are answered
// with a generic 500 by the dispatcher.
type HostSignalHomeReader interface {
	SignalHomeSnapshot(ctx context.Context) (HostSignalHomeSettings, error)
}

// HostSignalHomeSetter is the write seam (Bun
// HostSignalHomeService.set): validate the choice against the
// listed homes (ErrHostSignalHomeUnknown when absent), persist
// it, follow it (move/re-ticket the Signal socket onto the
// preferred home), and return the fresh snapshot. home nil
// clears the preference (automatic). Same error hygiene as the
// Reader.
type HostSignalHomeSetter interface {
	SetHostSignalHome(ctx context.Context, home *string) (HostSignalHomeSettings, error)
}

// HostSignalHomeDeps is everything the signal-home routes need:
// the snapshot producer (split read/write so a read-only surface
// can serve honestly before the setter exists). The capability is
// announced only when both are wired.
type HostSignalHomeDeps struct {
	Reader HostSignalHomeReader
	Setter HostSignalHomeSetter
}

// WithHostSignalHome appends the signal-home routes and announces
// host-signal-home-v1 only when Reader and Setter are both wired
// (complete producer; see the announce policy in the file
// header). Call it once at startup. It returns the capability
// names it announced, for the daemon to log.
func (r *Router) WithHostSignalHome(deps HostSignalHomeDeps) []string {
	svc := &hostSignalHomeService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: HostSignalHomeSettingsRoute, Capability: HostSignalHomeCapability, Handler: svc.get},
		{Method: "POST", Pattern: HostSignalHomeUpdateRoute, Capability: HostSignalHomeCapability, Handler: svc.update, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(HostSignalHomeCapability, routeRefsOf(routes))
	if deps.Reader != nil && deps.Setter != nil {
		r.setAnnouncedLocked(HostSignalHomeCapability)
		return []string{HostSignalHomeCapability}
	}
	return nil
}

type hostSignalHomeService struct {
	deps HostSignalHomeDeps
}

// get serves POST /v1/admin/host/signal-home {} -> the snapshot.
// Any member may read (Bun: no requireAdmin on the settings
// route). Without a Reader it answers honest 400 unsupported.
func (s *hostSignalHomeService) get(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.Reader == nil {
		return Result{}, errUnsupported(hostSignalHomeUnsupportedMessage)
	}
	snapshot, err := s.deps.Reader.SignalHomeSnapshot(ctx)
	if err != nil {
		return Result{}, hostSignalHomeProducerError(err, false)
	}
	return Result{Status: http.StatusOK, Body: hostSignalHomeWireBody(snapshot)}, nil
}

// update serves POST /v1/admin/host/signal-home/update {home} ->
// the new snapshot. Admin gating is the route's Admin flag (403
// admin_required for a remote non-admin peer). The choice is
// decoded first (Bun parseSignalHomeChoice: malformed answers
// the unknown text), then delegated to the Setter (no Setter ->
// honest 400 unsupported: update is deferred until a producer
// can validate, persist and follow the choice for real).
func (s *hostSignalHomeService) update(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "home")
	if err != nil {
		return Result{}, err
	}
	home, err := decodeHostSignalHomeChoice(raw["home"])
	if err != nil {
		return Result{}, err
	}
	if s.deps.Setter == nil {
		return Result{}, errUnsupported(hostSignalHomeUnsupportedMessage)
	}
	snapshot, err := s.deps.Setter.SetHostSignalHome(ctx, home)
	if err != nil {
		return Result{}, hostSignalHomeProducerError(err, true)
	}
	return Result{Status: http.StatusOK, Body: hostSignalHomeWireBody(snapshot)}, nil
}

// decodeHostSignalHomeChoice decodes the update body's home
// field: null clears (automatic), otherwise a valid home id.
// Every other value (non-string, malformed id) is the one Bun
// unknown text (400), matching the route's parse catch.
func decodeHostSignalHomeChoice(encoded json.RawMessage) (*string, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil || !IsValidHostSignalHomeID(id) {
		return nil, errInvalid(hostSignalHomeUnknownMessage)
	}
	return &id, nil
}

// hostSignalHomeProducerError maps a producer error: the
// unknown-home sentinel (setter only) becomes the Bun 400 text;
// a teamapi *Error passes through; anything else is returned
// bare so the dispatcher answers a generic 500 (producer errors
// may quote credentials-adjacent detail and must not leak).
func hostSignalHomeProducerError(err error, isSetter bool) error {
	if isSetter && errors.Is(err, ErrHostSignalHomeUnknown) {
		return errInvalid(hostSignalHomeUnknownMessage)
	}
	var rpcErr *Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return err
}

// hostSignalHomeWireBody renders a producer snapshot as the wire
// answer, sanitized at the boundary first: producer data crosses
// from the account service, so an invalid preferred/current id
// serves null, invalid or duplicate home ids drop, the list caps
// at HostSignalHomeListLimit in producer order, and a negative
// latency serves null (the count codec floor).
func hostSignalHomeWireBody(snapshot HostSignalHomeSettings) map[string]any {
	snapshot = sanitizeHostSignalHomeSettings(snapshot)
	homes := make([]map[string]any, 0, len(snapshot.Homes))
	for _, home := range snapshot.Homes {
		var latency any
		if home.LatencyMs != nil {
			latency = *home.LatencyMs
		}
		homes = append(homes, map[string]any{"id": home.ID, "latencyMs": latency})
	}
	return map[string]any{
		"preferred": hostSignalHomeWireID(snapshot.Preferred),
		"current":   hostSignalHomeWireID(snapshot.Current),
		"homes":     homes,
	}
}

// sanitizeHostSignalHomeSettings enforces the snapshot codec
// (ipc-host-signal-home.ts decodeHostSignalHomeSettings) on
// producer output. Homes always comes back non-nil so the wire
// renders [] instead of null.
func sanitizeHostSignalHomeSettings(snapshot HostSignalHomeSettings) HostSignalHomeSettings {
	out := HostSignalHomeSettings{
		Preferred: sanitizedHostSignalHomeID(snapshot.Preferred),
		Current:   sanitizedHostSignalHomeID(snapshot.Current),
		Homes:     make([]HostSignalHome, 0, len(snapshot.Homes)),
	}
	seen := make(map[string]bool, len(snapshot.Homes))
	for _, home := range snapshot.Homes {
		if len(out.Homes) >= HostSignalHomeListLimit {
			break
		}
		if !IsValidHostSignalHomeID(home.ID) || seen[home.ID] {
			continue
		}
		seen[home.ID] = true
		entry := HostSignalHome{ID: home.ID}
		if home.LatencyMs != nil && *home.LatencyMs >= 0 {
			latency := *home.LatencyMs
			entry.LatencyMs = &latency
		}
		out.Homes = append(out.Homes, entry)
	}
	return out
}

// sanitizedHostSignalHomeID copies a valid id pointer, or nil
// for a missing/invalid id (never an alias of producer state).
func sanitizedHostSignalHomeID(id *string) *string {
	if id == nil || !IsValidHostSignalHomeID(*id) {
		return nil
	}
	value := *id
	return &value
}

// hostSignalHomeWireID renders a sanitized nullable id for the
// wire (nil, or the string).
func hostSignalHomeWireID(id *string) any {
	if id == nil {
		return nil
	}
	return *id
}
