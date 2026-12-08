package extrascheck

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

func TestCheckCapabilitiesManifest(t *testing.T) {
	// Only the four local-file surfaces are announced: dashboard,
	// sidebar pins, sidebar folders and library folders. The remote
	// surfaces (publish, install, import, hermes) are declared but
	// not announced — their producers are not wired yet.
	announced := map[string]bool{}
	for _, cap := range extras.Capabilities() {
		if cap.Announced {
			announced[cap.Name] = true
		}
		if len(cap.Routes) == 0 {
			t.Errorf("capability %q has no routes", cap.Name)
		}
	}
	for _, name := range []string{"dashboard-v1", "sidebar-pins-v1", "sidebar-folders-v1", "library-folders-v1"} {
		if !announced[name] {
			t.Errorf("capability %q is not announced, want announced", name)
		}
	}
	for _, name := range []string{"agent-publish-v1", "agent-install-v1", "agent-import-v1", "hermes-import-v1"} {
		if announced[name] {
			t.Errorf("capability %q is announced, want unannounced (no producer)", name)
		}
	}
}

func TestCheckValidateGuard(t *testing.T) {
	svc := newTestService(t)

	// The full service route table passes the guard: every announced
	// capability has a handler for each of its routes.
	if err := extras.Validate(svc.Routes()); err != nil {
		t.Errorf("Validate(service routes) = %v, want nil", err)
	}

	// Dropping one announced handler fails the guard.
	routes := svc.Routes()
	dropped := make([]extras.Route, 0, len(routes))
	for _, r := range routes {
		if r.Path == "/v1/dashboard" {
			continue
		}
		dropped = append(dropped, r)
	}
	if err := extras.Validate(dropped); err == nil {
		t.Errorf("Validate without the dashboard handler = nil, want an error naming dashboard-v1")
	}

	// Unannounced routes without a handler pass: they are declared,
	// not announced. Validate checks the full manifest, so the
	// unannounced routes ride along with the full service table
	// (whose announced routes all have handlers).
	unannounced := []extras.Route{
		{Method: "POST", Path: "/v1/agent-import/stage", Capability: "agent-import-v1"},
		{Method: "POST", Path: "/v1/hermes-import/read", Capability: "hermes-import-v1"},
	}
	if err := extras.Validate(append(svc.Routes(), unannounced...)); err != nil {
		t.Errorf("Validate(service + unannounced, no handlers) = %v, want nil", err)
	}

	// Every manifest route appears in the service route table.
	byKey := map[string]bool{}
	for _, r := range routes {
		byKey[r.Method+" "+r.Path] = true
	}
	for _, cap := range extras.Capabilities() {
		for _, ref := range cap.Routes {
			if !byKey[ref.Method+" "+ref.Path] {
				t.Errorf("manifest route %s %s (%s) is missing from the service table", ref.Method, ref.Path, cap.Name)
			}
		}
	}
}

func TestCheckDispatchRouting(t *testing.T) {
	svc := newTestService(t)

	// Unknown path: honest 404, never a 500.
	checkError(t, dispatchJSON(t, svc, "GET", "/v1/no-such-route", nil), "not_found", 404)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/no-such-route", nil), "not_found", 404)

	// Known path, wrong method: honest 405.
	checkError(t, dispatchJSON(t, svc, "DELETE", "/v1/dashboard", nil), "method_not_allowed", 405)
	checkError(t, dispatchJSON(t, svc, "GET", "/v1/dashboard/actions", nil), "method_not_allowed", 405)

	// Invalid JSON body: honest 400.
	res := svc.Dispatch(ctx(), "POST", "/v1/dashboard/actions", []byte("{not json"))
	checkError(t, res, "invalid_request", 400)

	// An unknown dashboard action type: honest 400, never a 500.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/dashboard/actions",
		extras.DashboardAction{Type: "explode", CardID: "c"}), "invalid_request", 400)

	// Install routes with the gate closed: honest 400 unsupported.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/install-template",
		map[string]any{"templateId": "tpl-1", "timezone": "America/Bahia"}), "unsupported", 400)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/install-marketplace",
		map[string]any{"listingId": "l1", "timezone": "America/Bahia", "receiptId": "r1"}), "unsupported", 400)

	// With the gate open and a fake installer, the install proceeds.
	svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
	svc.Installer = &fakeInstaller{}
	installed := asBody[extras.InstalledAgent](t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/install-template",
		map[string]any{"templateId": "tpl-1", "timezone": "America/Bahia"}))
	if installed.AgentID != "agent-new" {
		t.Errorf("install = %+v, want agent-new", installed)
	}
}
