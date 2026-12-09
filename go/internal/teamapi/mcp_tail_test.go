package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// --- MCP tail (§6 mcp + §9 mcp-v1 base, lane mcp_tail) --------------------
//
// All producers are in-test fakes: no store, no network, no secrets
// (the one secret-shaped value below is a synthetic marker asserted
// ABSENT from every response).

type fakeMCPTailProducers struct {
	servers []MCPTailServerConfig
	signIns []MCPTailSignInState
	app     MCPTailSignInAppState

	stale bool

	savedConfig *MCPTailServerConfig
	removedID   string
	toggledID   string
	toggledOn   bool
	startedCfg  *MCPTailServerConfig
	statusURL   string
	cancelled   string
	signedOutID string
	accessSet   *MCPTailSetAccess
	savedApp    *MCPTailSaveSignInApp
	removedApp  string
}

func newFakeMCPTailProducers() *fakeMCPTailProducers {
	redirect := "http://127.0.0.1:9/callback"
	return &fakeMCPTailProducers{
		servers: []MCPTailServerConfig{{
			ID: "srv-1", Name: "Demo", Transport: "http", Enabled: true,
			URL: "https://example.invalid/mcp",
			// nil slices on purpose: the handler must normalize to [].
		}},
		signIns: []MCPTailSignInState{{MCPServerID: "srv-1", SignedIn: true}},
		app: MCPTailSignInAppState{
			RedirectURL: &redirect,
			App:         &MCPTailSignInApp{ClientID: "cid", SecretSaved: true, Scope: "read"},
		},
	}
}

func (f *fakeMCPTailProducers) ListMCPTailServers(_ context.Context, _ MCPTailCaller) ([]MCPTailServerConfig, error) {
	return f.servers, nil
}

func (f *fakeMCPTailProducers) SaveMCPTailServer(_ context.Context, _ MCPTailCaller, config MCPTailServerConfig) ([]MCPTailServerConfig, error) {
	f.savedConfig = &config
	return f.servers, nil
}

func (f *fakeMCPTailProducers) RemoveMCPTailServer(_ context.Context, _ MCPTailCaller, id string) ([]MCPTailServerConfig, error) {
	f.removedID = id
	return f.servers, nil
}

func (f *fakeMCPTailProducers) SetMCPTailServerEnabled(_ context.Context, _ MCPTailCaller, id string, enabled bool) ([]MCPTailServerConfig, error) {
	f.toggledID, f.toggledOn = id, enabled
	return f.servers, nil
}

func (f *fakeMCPTailProducers) TestMCPTailServer(_ context.Context, _ MCPTailCaller, _ MCPTailServerConfig) (MCPTailTestResult, error) {
	return MCPTailTestResult{ToolCount: 3}, nil
}

func (f *fakeMCPTailProducers) MCPTailAccessSnapshot(_ context.Context, _ MCPTailCaller, _ []string) (MCPTailAccessSnapshot, error) {
	agents := []string{"agent-1"}
	return MCPTailAccessSnapshot{
		Revision: 7,
		Mine:     map[string]string{"srv-1": "manage"},
		Servers:  map[string]MCPTailServerAccess{"srv-1": {Agents: &agents, Everyone: "use", Roles: map[string]string{"role-1": "manage"}}},
	}, nil
}

func (f *fakeMCPTailProducers) SetMCPTailAccess(_ context.Context, _ MCPTailCaller, change MCPTailSetAccess) (MCPTailAccessSnapshot, error) {
	if f.stale {
		return MCPTailAccessSnapshot{}, ErrMCPTailAccessStale
	}
	f.accessSet = &change
	return f.MCPTailAccessSnapshot(context.Background(), MCPTailCaller{}, nil)
}

func (f *fakeMCPTailProducers) StartMCPTailSignIn(_ context.Context, _ MCPTailCaller, config MCPTailServerConfig) error {
	f.startedCfg = &config
	return nil
}

func (f *fakeMCPTailProducers) MCPTailSignInStatus(_ context.Context, _ MCPTailCaller, url string) (MCPTailSignInStatus, error) {
	f.statusURL = url
	errText := "boom"
	return MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 1, Error: &errText}}, nil
}

func (f *fakeMCPTailProducers) CancelMCPTailSignIn(_ context.Context, _ MCPTailCaller, url string) error {
	f.cancelled = url
	return nil
}

func (f *fakeMCPTailProducers) SignOutMCPTailServer(_ context.Context, _ MCPTailCaller, id string) ([]MCPTailSignInState, error) {
	f.signedOutID = id
	return f.signIns, nil
}

func (f *fakeMCPTailProducers) ListMCPTailSignIns(_ context.Context, _ MCPTailCaller) ([]MCPTailSignInState, error) {
	return f.signIns, nil
}

func (f *fakeMCPTailProducers) MCPTailSignInApp(_ context.Context, _ MCPTailCaller, _ string) (MCPTailSignInAppState, error) {
	return f.app, nil
}

func (f *fakeMCPTailProducers) SaveMCPTailSignInApp(_ context.Context, _ MCPTailCaller, in MCPTailSaveSignInApp) (MCPTailSignInAppState, error) {
	f.savedApp = &in
	return f.app, nil
}

func (f *fakeMCPTailProducers) RemoveMCPTailSignInApp(_ context.Context, _ MCPTailCaller, id string) (MCPTailSignInAppState, error) {
	f.removedApp = id
	return MCPTailSignInAppState{}, nil
}

const mcpTailValidConfigBody = `{"config":{"id":"srv-1","name":"Demo","transport":"http","enabled":true,` +
	`"command":"","args":["--flag"],"env":[{"key":"K","value":"V"}],"envPassthrough":[],` +
	`"workingDirectory":"","url":"https://example.invalid/mcp","headers":[]}}`

func mcpTailJSON(t *testing.T, res Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("result body is not a JSON object: %v (%s)", err, raw)
	}
	return decoded
}

func mcpTailJSONRaw(t *testing.T, res Result) string {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v", err)
	}
	return string(raw)
}

func mcpTailAnnouncedSetMatch(t *testing.T, got []string, want ...string) {
	t.Helper()
	gotSorted := append([]string(nil), got...)
	sort.Strings(gotSorted)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if fmt.Sprint(gotSorted) != fmt.Sprint(wantSorted) {
		t.Fatalf("announced = %v, want %v", got, want)
	}
}

func TestMCPTailEmptyDepsStayGatedAfterMCPAdmin(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced := router.WithMCPTailCapabilities(MCPTailDeps{})
	if len(announced) != 0 {
		t.Fatalf("tail(empty) after WithMCPAdmin announced %v, want none new (many-servers already announced)", announced)
	}
	for _, tc := range gatedMCPRoutes {
		res := dispatchJSON(t, router, tc.method, tc.path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s %s status = %d, want 400 (%v)", tc.method, tc.path, res.Status, res.Body)
			continue
		}
		code, message := gatedError(t, res)
		if code != "unsupported" || message != wantMCPUnsupportedText {
			t.Errorf("%s %s = %q/%q, want unsupported + Bun mcpUnsupported text", tc.method, tc.path, code, message)
		}
	}
	for _, name := range []string{
		MCPServersCapability, MCPAccessCapability, MCPSignInCapability,
		MCPSignInAppCapability, MCPAccountsCapability, MCPMemberAccessCapability,
	} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced with empty deps; Bun headless gates it off", name)
		}
	}
	if !hostCapabilityAnnounced(router, MCPManyServersCapability) {
		t.Fatal("mcp-many-servers-v1 must stay announced (Bun fallthrough)")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after both attaches: %v", err)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/mcp-servers", `{}`); res.Status != 405 {
		t.Fatalf("POST /v1/mcp-servers status = %d, want 405", res.Status)
	}
}

func TestMCPTailAloneRegistersGatedRoutes(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMCPTailCapabilities(MCPTailDeps{})
	mcpTailAnnouncedSetMatch(t, announced, MCPManyServersCapability)
	for _, tc := range gatedMCPRoutes {
		res := dispatchJSON(t, router, tc.method, tc.path, `{}`)
		if res.Status != 400 {
			t.Errorf("tail-only %s %s status = %d, want gated 400", tc.method, tc.path, res.Status)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate tail-only: %v", err)
	}

	// Without any MCP attach the routes stay unregistered (404), and
	// the tail attach is what registers them above.
	bare := NewRouter(newFakeStore(), "test")
	if res := dispatchJSON(t, bare, "POST", "/v1/mcp-access", `{}`); res.Status != 404 {
		t.Fatalf("unattached /v1/mcp-access status = %d, want 404", res.Status)
	}
}

func TestMCPTailGatedRefusalIsPeerIndependent(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	router.WithMCPTailCapabilities(MCPTailDeps{})
	ctx := context.Background()
	for _, tc := range []gatedMCPRouteCase{
		{"GET", "/v1/mcp-servers"},
		{"POST", "/v1/mcp-access/set"},
		{"POST", "/v1/admin/mcp-servers/sign-in/start"},
		{"POST", "/v1/admin/mcp-servers/sign-in-app/save"},
	} {
		// Local socket (Dispatch) plus remote member and admin peers
		// all read the same named 400: the Bun gate precedes
		// requireMcpAccess/requireAdmin, and the gated set route
		// carries no Admin flag.
		if res := dispatchJSON(t, router, tc.method, tc.path, `{}`); res.Status != 400 {
			t.Errorf("local %s %s status = %d, want 400", tc.method, tc.path, res.Status)
		}
		for name, peer := range map[string]PeerContext{
			"member": memberPeer("member"),
			"admin":  memberPeer("admin"),
		} {
			res := router.DispatchPeer(ctx, tc.method, tc.path, peer, json.RawMessage(`{}`))
			if res.Status != 400 {
				t.Errorf("%s as %s status = %d, want 400 named (%v)", tc.path, name, res.Status, res.Body)
				continue
			}
			if _, message := gatedError(t, res); message != wantMCPUnsupportedText {
				t.Errorf("%s as %s message = %q, want Bun text", tc.path, name, message)
			}
		}
	}
}

func TestMCPTailWiredProducersAnnounceAndServe(t *testing.T) {
	fake := newFakeMCPTailProducers()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMCPTailCapabilities(MCPTailDeps{Servers: fake, Access: fake, SignIns: fake})
	mcpTailAnnouncedSetMatch(t, announced,
		MCPServersCapability, MCPAccessCapability, MCPSignInCapability,
		MCPSignInAppCapability, MCPManyServersCapability)
	if hostCapabilityAnnounced(router, MCPAccountsCapability) {
		t.Error("mcp-accounts-v1 announced; this lane ships no route+test for the fragment projection")
	}
	if hostCapabilityAnnounced(router, MCPMemberAccessCapability) {
		t.Error("mcp-member-access-v1 announced; no owners/masking producer exists")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate wired: %v", err)
	}

	// Base list: nil slices from the producer normalize to [].
	res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`)
	if res.Status != 200 {
		t.Fatalf("GET list status = %d (%v)", res.Status, res.Body)
	}
	if raw := mcpTailJSONRaw(t, res); !strings.Contains(raw, `"args":[]`) || !strings.Contains(raw, `"env":[]`) {
		t.Fatalf("list did not normalize nil slices to []: %s", raw)
	}

	// Save reaches the producer with the decoded config.
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", mcpTailValidConfigBody)
	if res.Status != 200 {
		t.Fatalf("POST save status = %d (%v)", res.Status, res.Body)
	}
	if fake.savedConfig == nil || fake.savedConfig.ID != "srv-1" || len(fake.savedConfig.Args) != 1 ||
		len(fake.savedConfig.Env) != 1 || fake.savedConfig.Env[0].Key != "K" {
		t.Fatalf("producer save config = %+v", fake.savedConfig)
	}

	// Toggle + remove + test.
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/toggle", `{"mcpServerId":"srv-1","enabled":false}`)
	if res.Status != 200 || fake.toggledID != "srv-1" || fake.toggledOn {
		t.Fatalf("toggle status=%d id=%q on=%v", res.Status, fake.toggledID, fake.toggledOn)
	}
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/delete", `{"mcpServerId":"srv-1"}`)
	if res.Status != 200 || fake.removedID != "srv-1" {
		t.Fatalf("delete status=%d id=%q", res.Status, fake.removedID)
	}
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/test", mcpTailValidConfigBody)
	if res.Status != 200 {
		t.Fatalf("test status = %d (%v)", res.Status, res.Body)
	}
	if body := mcpTailJSON(t, res); body["toolCount"] != float64(3) || body["error"] != nil {
		t.Fatalf("test body = %v, want {toolCount:3,error:null}", body)
	}

	// Access read snapshot shape.
	res = dispatchJSON(t, router, "POST", "/v1/mcp-access", `{}`)
	if res.Status != 200 {
		t.Fatalf("access read status = %d (%v)", res.Status, res.Body)
	}
	body := mcpTailJSON(t, res)
	servers, _ := body["servers"].(map[string]any)
	entry, _ := servers["srv-1"].(map[string]any)
	if body["revision"] != float64(7) || entry["everyone"] != "use" {
		t.Fatalf("access snapshot = %v", body)
	}

	// Access set: admin peer passes the Admin gate, member gets 403.
	setBody := `{"revision":7,"mcpServerId":"srv-1","access":{"agents":null,"everyone":"manage","roles":{}}}`
	ctx := context.Background()
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access/set", memberPeer("admin"), json.RawMessage(setBody))
	if res.Status != 200 {
		t.Fatalf("access set as admin status = %d (%v)", res.Status, res.Body)
	}
	if fake.accessSet == nil || fake.accessSet.Revision != 7 || fake.accessSet.Access.Everyone != "manage" ||
		fake.accessSet.Access.Agents != nil {
		t.Fatalf("producer access set = %+v", fake.accessSet)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access/set", memberPeer("member"), json.RawMessage(setBody))
	if res.Status != 403 {
		t.Fatalf("access set as member status = %d, want 403 admin gate", res.Status)
	}

	// Stale revision → the named Bun 409; unknown server → 400 change.
	fake.stale = true
	res = dispatchJSON(t, router, "POST", "/v1/mcp-access/set", setBody)
	if res.Status != 409 {
		t.Fatalf("stale access set status = %d, want 409 (%v)", res.Status, res.Body)
	}
	if _, message := gatedError(t, res); message != mcpTailAccessStaleText {
		t.Fatalf("stale message = %q, want Bun mcpAccessStale text", message)
	}
	fake.stale = false
	res = dispatchJSON(t, router, "POST", "/v1/mcp-access/set",
		`{"revision":7,"mcpServerId":"ghost","access":{"agents":null,"everyone":"use","roles":{}}}`)
	if res.Status != 400 {
		t.Fatalf("unknown-server access set status = %d, want 400", res.Status)
	}
	if _, message := gatedError(t, res); message != mcpTailAccessChangeInvalidText {
		t.Fatalf("unknown-server message = %q, want Bun invalid-change text", message)
	}

	// Sign-in flow.
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in/start", mcpTailValidConfigBody)
	if res.Status != 200 || fake.startedCfg == nil {
		t.Fatalf("sign-in start status=%d started=%v", res.Status, fake.startedCfg != nil)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in/status", `{"url":"https://example.invalid/mcp"}`)
	if res.Status != 200 || fake.statusURL == "" {
		t.Fatalf("sign-in status status=%d url=%q", res.Status, fake.statusURL)
	}
	if body := mcpTailJSON(t, res); body["tabId"] != nil {
		t.Fatalf("sign-in status tabId = %v, want null", body["tabId"])
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in/cancel", `{"url":"https://example.invalid/mcp"}`)
	if res.Status != 200 || fake.cancelled == "" {
		t.Fatalf("sign-in cancel status=%d url=%q", res.Status, fake.cancelled)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-out", `{"mcpServerId":"srv-1"}`)
	if res.Status != 200 || fake.signedOutID != "srv-1" {
		t.Fatalf("sign-out status=%d id=%q", res.Status, fake.signedOutID)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-ins", `{}`)
	if res.Status != 200 {
		t.Fatalf("sign-ins list status = %d (%v)", res.Status, res.Body)
	}
	if raw := mcpTailJSONRaw(t, res); !strings.Contains(raw, `"signedIn":true`) {
		t.Fatalf("sign-ins list = %s", raw)
	}

	// Sign-in-app trio; the saved secret never comes back.
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app", `{"mcpServerId":"srv-1"}`)
	if res.Status != 200 {
		t.Fatalf("sign-in-app get status = %d (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app/save",
		`{"mcpServerId":"srv-1","clientId":"cid","clientSecret":"s3cr3t-marker-value","scope":"read"}`)
	if res.Status != 200 {
		t.Fatalf("sign-in-app save status = %d (%v)", res.Status, res.Body)
	}
	if fake.savedApp == nil || fake.savedApp.ClientSecret == nil || *fake.savedApp.ClientSecret != "s3cr3t-marker-value" {
		t.Fatalf("producer save-app = %+v", fake.savedApp)
	}
	if raw := mcpTailJSONRaw(t, res); strings.Contains(raw, "s3cr3t-marker-value") || strings.Contains(raw, "clientSecret") {
		t.Fatalf("sign-in-app save response leaked the secret shape/value: %s", raw)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app/remove", `{"mcpServerId":"srv-1"}`)
	if res.Status != 200 || fake.removedApp != "srv-1" {
		t.Fatalf("sign-in-app remove status=%d id=%q", res.Status, fake.removedApp)
	}
}

func TestMCPTailShapeValidation(t *testing.T) {
	fake := newFakeMCPTailProducers()
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPTailCapabilities(MCPTailDeps{Servers: fake, Access: fake, SignIns: fake})

	cases := []struct {
		name string
		path string
		body string
	}{
		{"bad transport", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"n","transport":"grpc","enabled":true,"command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"name too long", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"` + strings.Repeat("n", 81) + `","transport":"stdio","enabled":true,"command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"extra config key", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"n","transport":"stdio","enabled":true,"command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[],"extra":1}}`},
		{"missing enabled", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"n","transport":"stdio","command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"enabled not bool", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"n","transport":"stdio","enabled":"yes","command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"env pair extra key", "/v1/mcp-servers/save",
			`{"config":{"id":"x","name":"n","transport":"stdio","enabled":true,"command":"","args":[],"env":[{"key":"k","value":"v","x":1}],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"args not list", "/v1/mcp-servers/test",
			`{"config":{"id":"x","name":"n","transport":"stdio","enabled":true,"command":"","args":"--x","env":[],"envPassthrough":[],"workingDirectory":"","url":"","headers":[]}}`},
		{"toggle missing enabled", "/v1/mcp-servers/toggle", `{"mcpServerId":"srv-1"}`},
		{"remove empty id", "/v1/mcp-servers/delete", `{"mcpServerId":""}`},
		{"remove null id", "/v1/mcp-servers/delete", `{"mcpServerId":null}`},
		{"access bad level", "/v1/mcp-access/set",
			`{"revision":1,"mcpServerId":"srv-1","access":{"agents":null,"everyone":"owner","roles":{}}}`},
		{"access negative revision", "/v1/mcp-access/set",
			`{"revision":-1,"mcpServerId":"srv-1","access":{"agents":null,"everyone":"use","roles":{}}}`},
		{"sign-in url too long", "/v1/admin/mcp-servers/sign-in/status",
			`{"url":"` + strings.Repeat("u", 2049) + `"}`},
		{"sign-in-app secret not string", "/v1/admin/mcp-servers/sign-in-app/save",
			`{"mcpServerId":"srv-1","clientId":"c","clientSecret":42,"scope":"s"}`},
		{"sign-in-app missing scope", "/v1/admin/mcp-servers/sign-in-app/save",
			`{"mcpServerId":"srv-1","clientId":"c","clientSecret":null}`},
	}
	for _, tc := range cases {
		res := dispatchJSON(t, router, "POST", tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400 (%v)", tc.name, res.Status, res.Body)
		}
	}
	if fake.savedConfig != nil {
		t.Error("producer received a config from an invalid save body")
	}
}

func TestMCPTailPeerCapabilityGate(t *testing.T) {
	fake := newFakeMCPTailProducers()
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPTailCapabilities(MCPTailDeps{Servers: fake, Access: fake, SignIns: fake})
	ctx := context.Background()

	noClaims := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: "admin", Capabilities: []string{}}
	res := router.DispatchPeer(ctx, "GET", "/v1/mcp-servers", noClaims, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("list without claims status = %d, want Bun peer-claim 400", res.Status)
	}
	if _, message := gatedError(t, res); message != wantMCPUnsupportedText {
		t.Fatalf("list without claims message = %q", message)
	}

	serversOnly := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: "admin",
		Capabilities: []string{MCPServersCapability}}
	res = router.DispatchPeer(ctx, "GET", "/v1/mcp-servers", serversOnly, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("list with servers claim status = %d (%v)", res.Status, res.Body)
	}
	// Access read needs BOTH claims (route-mcp-access.ts:22).
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access", serversOnly, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("access read with only servers claim status = %d, want 400", res.Status)
	}
	accessPeer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: "admin",
		Capabilities: []string{MCPServersCapability, MCPAccessCapability}}
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access", accessPeer, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("access read with both claims status = %d (%v)", res.Status, res.Body)
	}
}

func TestMCPTailListLimit(t *testing.T) {
	fake := newFakeMCPTailProducers()
	many := make([]MCPTailServerConfig, 33)
	for i := range many {
		many[i] = MCPTailServerConfig{ID: fmt.Sprintf("srv-%d", i), Name: "n", Transport: "http", URL: "https://example.invalid/mcp"}
	}
	fake.servers = many
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPTailCapabilities(MCPTailDeps{Servers: fake})

	// Local dispatch carries no claim list: frozen 32 applies.
	res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`)
	if res.Status != 409 {
		t.Fatalf("33 servers without many-claim status = %d, want 409", res.Status)
	}
	if _, message := gatedError(t, res); !strings.Contains(message, "more than 32 MCP servers") {
		t.Fatalf("409 message = %q, want frozen-limit text", message)
	}

	// With the many-servers claim the same list serves.
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: "admin",
		Capabilities: []string{MCPServersCapability, MCPManyServersCapability}}
	res = router.DispatchPeer(context.Background(), "GET", "/v1/mcp-servers", peer, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("33 servers with many-claim status = %d (%v)", res.Status, res.Body)
	}

	// Past even the raised cap: 409 at 100.
	fake.servers = make([]MCPTailServerConfig, 101)
	for i := range fake.servers {
		fake.servers[i] = MCPTailServerConfig{ID: fmt.Sprintf("srv-%d", i)}
	}
	res = router.DispatchPeer(context.Background(), "GET", "/v1/mcp-servers", peer, json.RawMessage(`{}`))
	if res.Status != 409 {
		t.Fatalf("101 servers with many-claim status = %d, want 409", res.Status)
	}
	if _, message := gatedError(t, res); !strings.Contains(message, "more than 100 MCP servers") {
		t.Fatalf("409 message = %q, want raised-limit text", message)
	}
}

func TestMCPTailPartialWiringPairs(t *testing.T) {
	fake := newFakeMCPTailProducers()

	// Servers only: base group serves; access/sign-in groups stay
	// gated (Bun pair gates) and unannounced.
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMCPTailCapabilities(MCPTailDeps{Servers: fake})
	mcpTailAnnouncedSetMatch(t, announced, MCPServersCapability, MCPManyServersCapability)
	if res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`); res.Status != 200 {
		t.Fatalf("servers-only list status = %d, want 200", res.Status)
	}
	for _, path := range []string{
		"/v1/mcp-access",
		"/v1/admin/mcp-servers/sign-ins",
		"/v1/admin/mcp-servers/sign-in-app",
	} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 400 {
			t.Errorf("servers-only %s status = %d, want gated 400", path, res.Status)
		}
	}
	for _, name := range []string{MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced with servers only; Bun pair gate wants its second producer", name)
		}
	}

	// Sign-ins only (no servers): the Bun pair gate keeps every
	// group gated — a sign-in producer alone serves nothing.
	router2 := NewRouter(newFakeStore(), "test")
	announced2 := router2.WithMCPTailCapabilities(MCPTailDeps{SignIns: fake})
	mcpTailAnnouncedSetMatch(t, announced2, MCPManyServersCapability)
	if res := dispatchJSON(t, router2, "POST", "/v1/admin/mcp-servers/sign-ins", `{}`); res.Status != 400 {
		t.Fatalf("sign-ins-only list status = %d, want gated 400", res.Status)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate sign-ins-only: %v", err)
	}
}
