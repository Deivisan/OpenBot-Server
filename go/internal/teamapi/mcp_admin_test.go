package teamapi

import (
	"context"
	"encoding/json"
	"testing"
)

// --- MCP admin (§6 mcp, 4 modules + mcp-v1 base) ------------------------------

type gatedMCPRouteCase struct {
	method string
	path   string
}

var gatedMCPRoutes = []gatedMCPRouteCase{
	// mcp-v1 base routes (MCP_SERVERS_CAPABILITY)
	{"GET", "/v1/mcp-servers"},
	{"POST", "/v1/mcp-servers/save"},
	{"POST", "/v1/mcp-servers/delete"},
	{"POST", "/v1/mcp-servers/toggle"},
	{"POST", "/v1/mcp-servers/test"},
	// mcp-access-v1
	{"POST", "/v1/mcp-access"},
	{"POST", "/v1/mcp-access/set"},
	// mcp-sign-in-v1
	{"POST", "/v1/admin/mcp-servers/sign-in/start"},
	{"POST", "/v1/admin/mcp-servers/sign-in/status"},
	{"POST", "/v1/admin/mcp-servers/sign-in/cancel"},
	{"POST", "/v1/admin/mcp-servers/sign-out"},
	{"POST", "/v1/admin/mcp-servers/sign-ins"},
	// mcp-sign-in-app-v1
	{"POST", "/v1/admin/mcp-servers/sign-in-app"},
	{"POST", "/v1/admin/mcp-servers/sign-in-app/save"},
	{"POST", "/v1/admin/mcp-servers/sign-in-app/remove"},
}

func TestMCPAdminGatedRoutesRefuseWithBunText(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	if len(gatedMCPRoutes) != 15 {
		t.Fatalf("gated MCP route table = %d routes, want 15", len(gatedMCPRoutes))
	}
	for _, tc := range gatedMCPRoutes {
		res := dispatchJSON(t, router, tc.method, tc.path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s %s status = %d, want 400 (%v)", tc.method, tc.path, res.Status, res.Body)
			continue
		}
		code, message := gatedError(t, res)
		if code != "unsupported" {
			t.Errorf("%s %s error code = %q, want unsupported", tc.method, tc.path, code)
		}
		if message != wantMCPUnsupportedText {
			t.Errorf("%s %s message = %q, want %q", tc.method, tc.path, message, wantMCPUnsupportedText)
		}
	}
}

func TestMCPAdminRefusalIsPeerIndependent(t *testing.T) {
	// Bun's mcpUnsupported gate precedes requireMcpAccess: member,
	// admin and local all receive the same named 400.
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	ctx := context.Background()
	for _, tc := range []gatedMCPRouteCase{
		{"GET", "/v1/mcp-servers"},
		{"POST", "/v1/mcp-servers/save"},
		{"POST", "/v1/mcp-access/set"},
		{"POST", "/v1/admin/mcp-servers/sign-in/start"},
		{"POST", "/v1/admin/mcp-servers/sign-in-app/save"},
	} {
		for name, peer := range map[string]PeerContext{
			"member": memberPeer("member"),
			"admin":  memberPeer("admin"),
		} {
			res := router.DispatchPeer(ctx, tc.method, tc.path, peer, json.RawMessage(`{}`))
			if res.Status != 400 {
				t.Errorf("%s %s as %s status = %d, want 400 named (%v)", tc.method, tc.path, name, res.Status, res.Body)
				continue
			}
			if _, message := gatedError(t, res); message != wantMCPUnsupportedText {
				t.Errorf("%s %s as %s message = %q, want %q", tc.method, tc.path, name, message, wantMCPUnsupportedText)
			}
		}
	}
}

func TestMCPAdminUnattachedIs404(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, tc := range []gatedMCPRouteCase{
		{"GET", "/v1/mcp-servers"},
		{"POST", "/v1/mcp-access"},
		{"POST", "/v1/admin/mcp-servers/sign-ins"},
		{"POST", "/v1/admin/mcp-servers/sign-in-app"},
	} {
		if res := dispatchJSON(t, router, tc.method, tc.path, `{}`); res.Status != 404 {
			t.Errorf("unattached %s %s status = %d, want 404", tc.method, tc.path, res.Status)
		}
	}
	if hostCapabilityAnnounced(router, MCPManyServersCapability) {
		t.Fatal("mcp-many-servers-v1 announced without WithMCPAdmin")
	}
}

func TestMCPAdminAnnounceParity(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMCPAdmin(MCPAdminDeps{})
	if len(announced) != 1 || announced[0] != MCPManyServersCapability {
		t.Fatalf("announced = %v, want exactly [%s]", announced, MCPManyServersCapability)
	}
	if !hostCapabilityAnnounced(router, MCPManyServersCapability) {
		t.Fatal("mcp-many-servers-v1 absent from Capabilities() after WithMCPAdmin")
	}
	for _, name := range []string{
		MCPServersCapability, MCPAccountsCapability, MCPMemberAccessCapability,
		MCPSignInCapability, MCPSignInAppCapability, MCPAccessCapability,
	} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced; Bun headless gates it off", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithMCPAdmin: %v", err)
	}
}

func TestMCPAdminWrongMethodIs405(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	if res := dispatchJSON(t, router, "POST", "/v1/mcp-servers", `{}`); res.Status != 405 {
		t.Fatalf("POST /v1/mcp-servers status = %d, want 405 (%v)", res.Status, res.Body)
	}
	if res := dispatchJSON(t, router, "GET", "/v1/mcp-access", `{}`); res.Status != 405 {
		t.Fatalf("GET /v1/mcp-access status = %d, want 405 (%v)", res.Status, res.Body)
	}
}
