package teamapi

import (
	"context"
	"strings"
	"testing"
)

// Hermetic tests for the startup manifest gate
// (manifest_startup_validate.go). Routers are synthetic literals built in
// this file: no store, no network, no real userData. Cases mandated by
// the lane brief: announced-ok, announced-without-handler, duplicate
// route, unknown ref, and unannounced gated defs (which must pass).

func manifestStartupHandler() Handler {
	return func(_ context.Context, _ Request) (Result, error) {
		return Result{Status: 200, Body: map[string]any{}}, nil
	}
}

func manifestStartupRouter(routes []Route, defs []CapabilityDef) *Router {
	return &Router{version: "test", routes: routes, defs: defs}
}

func manifestStartupWantErr(t *testing.T, err error, substrings ...string) string {
	t.Helper()
	if err == nil {
		t.Fatalf("StartupValidation: got nil, want error containing %q", substrings)
	}
	for _, want := range substrings {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("StartupValidation error %q, want substring %q", err.Error(), want)
		}
	}
	return err.Error()
}

func TestManifestStartupValidationAnnouncedOK(t *testing.T) {
	t.Parallel()
	handler := manifestStartupHandler()
	tests := []struct {
		name   string
		router *Router
	}{
		{
			name: "announced with served handler",
			router: manifestStartupRouter(
				[]Route{{Method: "GET", Pattern: "/v1/things", Capability: "things-v1", Handler: handler}},
				[]CapabilityDef{{
					Name: "things-v1", Announced: true,
					Routes: []RouteRef{{Method: "GET", Path: "/v1/things"}},
				}},
			),
		},
		{
			name: "announced zero-route marker",
			router: manifestStartupRouter(nil, []CapabilityDef{{
				Name: "marker-v1", Announced: true,
			}}),
		},
		{
			// lookupLocked parity with Validate: a {param} pattern
			// serves a ref carrying a concrete id segment.
			name: "param pattern serves concrete ref",
			router: manifestStartupRouter(
				[]Route{{Method: "GET", Pattern: "/v1/agents/{id}", Handler: handler}},
				[]CapabilityDef{{
					Name: "agent-v1", Announced: true,
					Routes: []RouteRef{{Method: "GET", Path: "/v1/agents/a1"}},
				}},
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := StartupValidation(tt.router); err != nil {
				t.Fatalf("StartupValidation: %v, want nil", err)
			}
			if err := tt.router.ValidateAnnounced(); err != nil {
				t.Fatalf("ValidateAnnounced: %v, want nil", err)
			}
			if err := tt.router.Validate(); err != nil {
				t.Fatalf("Validate (parity): %v, want nil", err)
			}
		})
	}
}

func TestManifestStartupValidationAnnouncedWithoutHandler(t *testing.T) {
	t.Parallel()
	router := manifestStartupRouter(
		[]Route{
			{Method: "GET", Pattern: "/v1/things", Capability: "things-v1", Handler: manifestStartupHandler()},
			{Method: "POST", Pattern: "/v1/things", Capability: "things-v1", Handler: nil},
		},
		[]CapabilityDef{{
			Name: "things-v1", Announced: true,
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/things"},
				{Method: "POST", Path: "/v1/things"},
			},
		}},
	)

	manifestStartupWantErr(t, StartupValidation(router),
		`"things-v1"`, "POST /v1/things", "has no handler")

	// Read-only: the broken def stays announced in the table and
	// Capabilities keeps filtering it out exactly as before.
	if !router.defs[0].Announced {
		t.Fatal("StartupValidation flipped Announced; it must be read-only")
	}
	for _, cap := range router.Capabilities() {
		if cap == "things-v1" {
			t.Fatal("Capabilities announced things-v1 despite the missing handler")
		}
	}
}

func TestManifestStartupValidationUnknownRef(t *testing.T) {
	t.Parallel()
	router := manifestStartupRouter(
		[]Route{{Method: "GET", Pattern: "/v1/things", Handler: manifestStartupHandler()}},
		[]CapabilityDef{{
			Name: "things-v1", Announced: true,
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/things"},
				{Method: "DELETE", Path: "/v1/things/{id}"},
			},
		}},
	)

	manifestStartupWantErr(t, StartupValidation(router),
		`"things-v1"`, "DELETE /v1/things/{id}", "is unknown")
}

func TestManifestStartupValidationDuplicateRoute(t *testing.T) {
	t.Parallel()
	handler := manifestStartupHandler()
	router := manifestStartupRouter(
		[]Route{
			{Method: "GET", Pattern: "/v1/things", Capability: "things-v1", Handler: handler},
			{Method: "GET", Pattern: "/v1/things", Capability: "things-v1", Handler: handler},
			// Same pattern under another method is not a duplicate.
			{Method: "POST", Pattern: "/v1/things", Capability: "things-v1", Handler: handler},
		},
		[]CapabilityDef{{
			Name: "things-v1", Announced: true,
			Routes: []RouteRef{
				{Method: "GET", Path: "/v1/things"},
				{Method: "POST", Path: "/v1/things"},
			},
		}},
	)

	got := manifestStartupWantErr(t, StartupValidation(router),
		"duplicate route GET /v1/things")
	if strings.Contains(got, "POST /v1/things") && strings.Contains(got, "duplicate") {
		if strings.Count(got, "duplicate route") != 1 {
			t.Fatalf("error %q, want exactly one duplicate-route line", got)
		}
	}
}

func TestManifestStartupValidationUnannouncedGatedPasses(t *testing.T) {
	t.Parallel()
	// Gated defs (Announced=false) routinely carry pin route sets with
	// no route in the table and routes with no handler yet. That is the
	// honest deferred state (baseline_caps_ext.go) and must not fail
	// startup — with or without a healthy announced neighbour.
	handler := manifestStartupHandler()
	tests := []struct {
		name   string
		router *Router
	}{
		{
			name: "gated with unknown and handler-less refs",
			router: manifestStartupRouter(
				[]Route{{Method: "POST", Pattern: "/v1/future", Handler: nil}},
				[]CapabilityDef{
					{Name: "gated-v1", Announced: false, Routes: []RouteRef{
						{Method: "GET", Path: "/v1/not-registered"},
						{Method: "POST", Path: "/v1/future"},
					}},
					{Name: "never-served-v1", Announced: false},
				},
			),
		},
		{
			name: "gated beside announced ok",
			router: manifestStartupRouter(
				[]Route{{Method: "GET", Pattern: "/v1/things", Handler: handler}},
				[]CapabilityDef{
					{Name: "gated-v1", Announced: false, Routes: []RouteRef{
						{Method: "GET", Path: "/v1/not-registered"},
					}},
					{Name: "things-v1", Announced: true, Routes: []RouteRef{
						{Method: "GET", Path: "/v1/things"},
					}},
				},
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := StartupValidation(tt.router); err != nil {
				t.Fatalf("StartupValidation: %v, want nil for gated defs", err)
			}
		})
	}
}

func TestManifestStartupValidationReportsAllProblems(t *testing.T) {
	t.Parallel()
	// Unlike Validate (first offender only), the startup gate joins
	// every problem so one boot log names the whole broken manifest.
	handler := manifestStartupHandler()
	router := manifestStartupRouter(
		[]Route{
			{Method: "GET", Pattern: "/v1/dup", Handler: handler},
			{Method: "GET", Pattern: "/v1/dup", Handler: handler},
			{Method: "POST", Pattern: "/v1/bare", Handler: nil},
		},
		[]CapabilityDef{
			{Name: "bare-v1", Announced: true, Routes: []RouteRef{
				{Method: "POST", Path: "/v1/bare"},
			}},
			{Name: "ghost-v1", Announced: true, Routes: []RouteRef{
				{Method: "GET", Path: "/v1/ghost"},
			}},
		},
	)

	manifestStartupWantErr(t, router.ValidateAnnounced(),
		"duplicate route GET /v1/dup",
		`"bare-v1"`, "POST /v1/bare", "has no handler",
		`"ghost-v1"`, "GET /v1/ghost", "is unknown")
}

func TestManifestStartupValidationNilRouter(t *testing.T) {
	t.Parallel()
	if err := StartupValidation(nil); err == nil {
		t.Fatal("StartupValidation(nil): got nil, want an error")
	}
	var router *Router
	if err := router.ValidateAnnounced(); err == nil {
		t.Fatal("(*Router)(nil).ValidateAnnounced: got nil, want an error")
	}
}

func TestManifestStartupValidationRealRouter(t *testing.T) {
	t.Parallel()
	// The core table + static manifest must pass the startup gate
	// unchanged (no announcement behaviour is altered by this lane).
	router := NewRouter(newFakeStore(), "test")
	if err := StartupValidation(router); err != nil {
		t.Fatalf("StartupValidation on the real router: %v", err)
	}
}
