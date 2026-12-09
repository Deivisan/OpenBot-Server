// Host appearance (host-appearance-v1,
// team-protocol/host-appearance-v1.ts; Bun producer
// route-host-appearance.ts -> TeamStore.updateIdentity({appearance})):
//
//   - POST /v1/admin/host/appearance {appearance: {shape, color} |
//     null} -> {} — admin only (Bun requireAdmin; here the
//     Route.Admin flag).
//
// Wire contract: appearance is nullable; a value is exactly
// {shape, color} where shape is one of SERVER_APPEARANCE_SHAPES
// (squircle, cercle, galet, capsule, carre, losange, triangle,
// pentagone, hexagone, nuage) and color is null or a lowercase
// #rrggbb hex string (COLOR_PATTERN /^#[0-9a-f]{6}$/ — uppercase
// hex is rejected, Bun parity). Null clears the stored appearance.
// Every invalid value answers the one Bun route text (400 "Invalid
// server appearance."); unknown keys are rejected by
// decodeExactBody (the Go exact-body precedent — the nested logo
// object in host-admin-v1 takes the same stance).
//
// Persistence is NOT a preference file: Bun stores the appearance
// in the active host record of the team store (serverAppearance),
// behind the same updateIdentity seam as host-admin-v1 — the
// deferral note in host_admin.go says so, and the account identity
// writer (internal/account IdentityWriter) is that seam. This file
// owns only the route, the wire validation, and the announce
// policy: host-appearance-v1 is announced ONLY when a
// HostAppearanceUpdater is wired; without one the route still
// validates (400 on invalid input) and then answers an honest 400
// unsupported, like the host-admin identity route. An updater
// error answers 409 with its message (Bun route-host-appearance).
//
// On a successful update OnHostAppearanceChanged fires (Bun parity:
// HostService.updateIdentity refreshes/broadcasts the appearance);
// the daemon subscribes it to the host-appearance event
// {type:"host-appearance", serverId, appearance} — a coordinator
// line, like emitHostTurnLimitsChanged. The hook is optional and
// does not gate the announcement (the updater is the producer).
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Capability name and route (host-appearance-v1.ts).
const (
	HostAppearanceCapability = "host-appearance-v1"

	HostAppearanceRoute = "/v1/admin/host/appearance"
)

// ServerAppearanceShapes are SERVER_APPEARANCE_SHAPES
// (host-appearance-v1.ts), in contract order.
var ServerAppearanceShapes = []string{
	"squircle",
	"cercle",
	"galet",
	"capsule",
	"carre",
	"losange",
	"triangle",
	"pentagone",
	"hexagone",
	"nuage",
}

// IsServerAppearanceShape reports whether shape is an accepted
// appearance shape (Bun isServerAppearanceShape).
func IsServerAppearanceShape(shape string) bool {
	for _, known := range ServerAppearanceShapes {
		if shape == known {
			return true
		}
	}
	return false
}

// IsServerAppearanceColor reports whether color is a #rrggbb
// lowercase hex color (Bun isServerAppearanceColor: isString +
// /^#[0-9a-f]{6}$/).
func IsServerAppearanceColor(color string) bool {
	if len(color) != 7 || color[0] != '#' {
		return false
	}
	for i := 1; i < len(color); i++ {
		c := color[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// ServerAppearance is the host-appearance wire value
// ({shape, color}: color null = no accent color). The zero value
// is not valid; use Valid before persisting.
type ServerAppearance struct {
	Shape string
	Color *string
}

// Valid reports whether the value is an accepted appearance (Bun
// serverAppearanceOrNull shape+color checks).
func (a *ServerAppearance) Valid() bool {
	if a == nil {
		return false
	}
	if !IsServerAppearanceShape(a.Shape) {
		return false
	}
	return a.Color == nil || IsServerAppearanceColor(*a.Color)
}

// MarshalJSON renders {shape, color} with color null when unset —
// the team-store serverAppearance shape (Bun StoredTeam).
func (a ServerAppearance) MarshalJSON() ([]byte, error) {
	var color any
	if a.Color != nil {
		color = *a.Color
	}
	return json.Marshal(struct {
		Shape string `json:"shape"`
		Color any    `json:"color"`
	}{Shape: a.Shape, Color: color})
}

// UnmarshalJSON accepts exactly the wire shape and rejects any
// invalid value (unknown shape, malformed color, wrong types), so
// a corrupt stored appearance decodes as an error and readers can
// drop it (Bun serverAppearanceOrNull -> null).
func (a *ServerAppearance) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("invalid server appearance")
	}
	if _, ok := keys["shape"]; !ok {
		return fmt.Errorf("invalid server appearance")
	}
	if _, ok := keys["color"]; !ok {
		return fmt.Errorf("invalid server appearance")
	}
	var raw struct {
		Shape *string `json:"shape"`
		Color *string `json:"color"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid server appearance")
	}
	if raw.Shape == nil {
		return fmt.Errorf("invalid server appearance")
	}
	out := ServerAppearance{Shape: *raw.Shape, Color: raw.Color}
	if !out.Valid() {
		return fmt.Errorf("invalid server appearance")
	}
	*a = out
	return nil
}

// appearanceInvalidMessage is the Bun route text for every invalid
// appearance value (route-host-appearance.ts parsedAppearance).
const appearanceInvalidMessage = "Invalid server appearance."

// HostAppearanceUpdater is the appearance persistence seam (Bun
// TeamApiHostIdentity.updateIdentity({appearance})). A nil
// appearance clears the stored one. The implementation owns the
// team-store write (account.IdentityWriter.UpdateHostAppearance);
// any error is answered 409 with its message.
type HostAppearanceUpdater interface {
	UpdateHostAppearance(ctx context.Context, appearance *ServerAppearance) error
}

// HostAppearanceDeps is everything the appearance route needs.
// Updater is the persistence producer and enables the
// host-appearance-v1 announcement. OnHostAppearanceChanged, when
// set, fires after a successful update with the stored value (nil
// on clear) so the daemon can broadcast the host-appearance event.
type HostAppearanceDeps struct {
	Updater                 HostAppearanceUpdater
	OnHostAppearanceChanged func(appearance *ServerAppearance)
}

// WithHostAppearance appends the appearance route and announces
// host-appearance-v1 ONLY when an updater is wired (announce only
// with a complete producer — see the file header). Call it once at
// startup. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithHostAppearance(deps HostAppearanceDeps) []string {
	svc := &hostAppearanceService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: HostAppearanceRoute, Capability: HostAppearanceCapability, Handler: svc.update, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(HostAppearanceCapability, routeRefsOf(routes))
	if deps.Updater == nil {
		return nil
	}
	r.setAnnouncedLocked(HostAppearanceCapability)
	return []string{HostAppearanceCapability}
}

type hostAppearanceService struct {
	deps HostAppearanceDeps
}

// update serves POST /v1/admin/host/appearance
// {appearance: {shape,color}|null} -> {}. Validation mirrors the
// Bun route parse (400); without an updater the validated change
// answers an honest 400 unsupported; an updater error answers 409
// with its message.
func (s *hostAppearanceService) update(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "appearance")
	if err != nil {
		return Result{}, err
	}
	appearance, err := decodeHostAppearanceValue(raw["appearance"])
	if err != nil {
		return Result{}, err
	}
	if s.deps.Updater == nil {
		return Result{}, errUnsupported("host appearance updates are not available on this host")
	}
	if err := s.deps.Updater.UpdateHostAppearance(ctx, appearance); err != nil {
		var rpcErr *Error
		if errors.As(err, &rpcErr) {
			return Result{}, rpcErr
		}
		return Result{}, &Error{Code: "conflict", Message: err.Error(), Status: http.StatusConflict}
	}
	if s.deps.OnHostAppearanceChanged != nil {
		s.deps.OnHostAppearanceChanged(cloneHostAppearance(appearance))
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// decodeHostAppearanceValue decodes the appearance field: null
// clears; otherwise exactly {shape, color} with an accepted shape
// and a null-or-#rrggbb color. Anything else is the one Bun
// appearance error (400).
func decodeHostAppearanceValue(encoded json.RawMessage) (*ServerAppearance, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	inner, err := decodeExactBody(encoded, "shape", "color")
	if err != nil {
		return nil, errInvalid(appearanceInvalidMessage)
	}
	shape, err := decodeRawString(inner, "shape")
	if err != nil || !IsServerAppearanceShape(shape) {
		return nil, errInvalid(appearanceInvalidMessage)
	}
	var color *string
	if string(inner["color"]) != "null" {
		value, err := decodeRawString(inner, "color")
		if err != nil || !IsServerAppearanceColor(value) {
			return nil, errInvalid(appearanceInvalidMessage)
		}
		color = &value
	}
	return &ServerAppearance{Shape: shape, Color: color}, nil
}

func cloneHostAppearance(a *ServerAppearance) *ServerAppearance {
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
