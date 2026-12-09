package teamapi

import (
	"context"
	"testing"
)

// TestWithConnectorsAnnounces checks the connector attach: before it
// the two capabilities are unannounced and their routes are absent;
// after it both are announced and Validate passes. The routes are
// built from the manifest defs so the test stays in sync with the
// contracts without importing the connectors package (which imports
// teamapi — the real wiring is covered by the daemon test).
func TestWithConnectorsAnnounces(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range []string{"connectors-v1", "whatsapp-connector-v1"} {
		if announced[cap] {
			t.Fatalf("capability %q announced before attach", cap)
		}
	}
	if res := router.Dispatch(context.Background(), "POST", "/v1/admin/connectors/github/status", nil); res.Status != 404 {
		t.Fatalf("github status before attach = %d, want 404", res.Status)
	}

	stub := func(ctx context.Context, req Request) (Result, error) {
		return Result{Status: 200, Body: map[string]any{}}, nil
	}
	var routes []Route
	for _, def := range router.defs {
		if def.Name != "connectors-v1" && def.Name != "whatsapp-connector-v1" {
			continue
		}
		for _, ref := range def.Routes {
			routes = append(routes, Route{Method: ref.Method, Pattern: ref.Path, Capability: def.Name, Handler: stub})
		}
	}
	if len(routes) != 25 {
		t.Fatalf("manifest connector routes = %d, want 25 (12 + 13)", len(routes))
	}
	router.WithConnectors(routes)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
	announced = map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range []string{"connectors-v1", "whatsapp-connector-v1"} {
		if !announced[cap] {
			t.Errorf("capability %q not announced after attach: %v", cap, router.Capabilities())
		}
	}
	if res := router.Dispatch(context.Background(), "POST", "/v1/admin/connectors/github/status", nil); res.Status != 200 {
		t.Fatalf("github status after attach = %d, want 200", res.Status)
	}

	// An empty attach is a no-op on a fresh router.
	fresh := NewRouter(newFakeStore(), "test")
	fresh.WithConnectors(nil)
	for _, cap := range fresh.Capabilities() {
		if cap == "connectors-v1" || cap == "whatsapp-connector-v1" {
			t.Fatalf("capability %q announced by an empty attach", cap)
		}
	}
}
