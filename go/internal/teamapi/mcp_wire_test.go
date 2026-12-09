package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- MCP wire (lane mcp_wire) -------------------------------------------
//
// Hermetic derivation/announcement tests for the coordinator mount:
// scratch userData under t.TempDir(), fake launcher/OAuth seams, the
// obk1 cipher derived inside the scratch dir only. The one
// secret-shaped value below is a synthetic marker asserted ABSENT
// from every response and from the plaintext of the store file.

type fakeMCPWireLauncher struct{ calls int }

func (f *fakeMCPWireLauncher) TestMCPProducersServer(_ context.Context, _ MCPTailServerConfig) (MCPTailTestResult, error) {
	f.calls++
	return MCPTailTestResult{ToolCount: 5}, nil
}

type fakeMCPWireOAuth struct{ started int }

func (f *fakeMCPWireOAuth) StartMCPProducersSignIn(_ context.Context, _ MCPTailServerConfig) error {
	f.started++
	return nil
}

func (f *fakeMCPWireOAuth) MCPProducersSignInStatus(_ context.Context, _ string) (MCPTailSignInStatus, error) {
	text := "flow incomplete"
	return MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 0, Error: &text}}, nil
}

func (f *fakeMCPWireOAuth) CancelMCPProducersSignIn(_ context.Context, _ string) error {
	return nil
}

func (f *fakeMCPWireOAuth) SignOutMCPProducersServer(_ context.Context, _ MCPTailServerConfig) error {
	return nil
}

func (f *fakeMCPWireOAuth) MCPProducersSignedIn(_ context.Context, _ MCPTailServerConfig) (bool, error) {
	return false, nil
}

func (f *fakeMCPWireOAuth) MCPProducersSignInRedirectURL(_ MCPTailServerConfig) *string {
	url := "http://127.0.0.1:9/mcp-callback"
	return &url
}

func mcpWireConfigBody(t *testing.T, id, name, transport, command, url string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"config": map[string]any{
			"id": id, "name": name, "transport": transport, "enabled": true,
			"command": command, "args": []string{}, "env": []any{},
			"envPassthrough": []string{}, "workingDirectory": "",
			"url": url, "headers": []any{},
		},
	})
	if err != nil {
		t.Fatalf("marshal config body: %v", err)
	}
	return string(body)
}

func mcpWireListIDs(t *testing.T, res Result) []string {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal list body: %v", err)
	}
	var configs []MCPTailServerConfig
	if err := json.Unmarshal(raw, &configs); err != nil {
		t.Fatalf("list body is not a config array: %v (%s)", err, raw)
	}
	ids := make([]string, 0, len(configs))
	for _, c := range configs {
		ids = append(ids, c.ID)
	}
	return ids
}

func mcpWireLoadStore(t *testing.T, dir string) *MCPProducersStore {
	t.Helper()
	st, err := LoadMCPWireStore(dir, nil)
	if err != nil {
		t.Fatalf("LoadMCPWireStore(%s): %v", dir, err)
	}
	return st
}

// Derivation mirror vs. real announcement: for every completeness
// level, MCPWireDerivedCapabilities(BuildMCPWireTailDeps(...)) must
// equal what a fresh router's WithMCPTailCapabilities actually
// announces — drift between the mirror and the Bun pair gates fails
// here, not in production.
func TestMCPWireDerivationMatchesAnnouncement(t *testing.T) {
	loaded := mcpWireLoadStore(t, t.TempDir())
	launcher := &fakeMCPWireLauncher{}
	oauth := &fakeMCPWireOAuth{}

	cases := []struct {
		name  string
		build func() MCPTailDeps
	}{
		{"nil store derives nothing", func() MCPTailDeps {
			return BuildMCPWireTailDeps(nil, launcher, oauth, nil)
		}},
		{"store only: servers+access", func() MCPTailDeps {
			return BuildMCPWireTailDeps(loaded, nil, nil, nil)
		}},
		{"store+launcher: still no sign-in", func() MCPTailDeps {
			return BuildMCPWireTailDeps(loaded, launcher, nil, nil)
		}},
		{"store+oauth: all four groups", func() MCPTailDeps {
			return BuildMCPWireTailDeps(loaded, launcher, oauth, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tail := tc.build()
			router := NewRouter(newFakeStore(), "test")
			announced := router.WithMCPTailCapabilities(tail)
			mcpTailAnnouncedSetMatch(t, announced, MCPWireDerivedCapabilities(tail)...)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}

	// Typed-nil guard: a nil store must derive untyped-nil interface
	// fields, so the tail pair gates read "unwired", never "wired nil".
	tail := BuildMCPWireTailDeps(nil, launcher, oauth, nil)
	if tail.Servers != nil || tail.Access != nil || tail.SignIns != nil {
		t.Fatalf("nil store derived non-nil producers: %+v", tail)
	}
	// A store without OAuth derives a nil SignIns (sign-in gated),
	// and the derivation must say so.
	tail = BuildMCPWireTailDeps(loaded, nil, nil, nil)
	if tail.Servers == nil || tail.Access == nil || tail.SignIns != nil {
		t.Fatalf("store-only derivation = %+v, want servers+access wired, sign-ins nil", tail)
	}
}

func TestMCPWireRolesFuncMountsAccessStore(t *testing.T) {
	dir := t.TempDir()
	access := &AgentAccessStore{Path: filepath.Join(dir, AgentAccessFileName)}
	err := access.Save(AgentAccessState{
		Revision: 1,
		Everyone: map[string]string{},
		Roles: []AgentAccessRole{{
			ID: "role-1", Name: "Ops",
			Agents:    map[string]string{"agent-1": "manage"},
			MemberIDs: []string{"member-1"},
		}},
	})
	if err != nil {
		t.Fatalf("save agent access fixture: %v", err)
	}
	roles := MCPWireRolesFunc(dir)
	if roles == nil {
		t.Fatal("MCPWireRolesFunc(dir) returned nil func")
	}
	got := roles()
	if len(got) != 1 || got[0].ID != "role-1" || got[0].Agents["agent-1"] != "manage" {
		t.Fatalf("roles = %+v, want the saved role-1", got)
	}
	if MCPWireRolesFunc("") != nil {
		t.Fatal("MCPWireRolesFunc(\"\") must be nil (no custom roles)")
	}
	if got := MCPWireRolesFunc(t.TempDir())(); len(got) != 0 {
		t.Fatalf("fresh dir roles = %+v, want none", got)
	}
}

// The headline mount: WithMCPAdmin first (the daemon's order), then
// WithMCPWire from a bare userData dir — store and cipher derived
// inside the wire, servers+access announced, sign-in gated (no
// OAuth), persistence real across a reload.
func TestMCPWireAttachFromUserDataAnnouncesServersAccessNotSignIn(t *testing.T) {
	dir := t.TempDir()
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced, err := router.WithMCPWire(MCPWireDeps{UserData: dir})
	if err != nil {
		t.Fatalf("WithMCPWire: %v", err)
	}
	mcpTailAnnouncedSetMatch(t, announced, MCPServersCapability, MCPAccessCapability)
	for _, name := range []string{MCPSignInCapability, MCPSignInAppCapability, MCPAccountsCapability, MCPMemberAccessCapability} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced without OAuth seam", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	if res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`); res.Status != 200 {
		t.Fatalf("list empty store status = %d (%v)", res.Status, res.Body)
	}

	// Save persists (0600) and survives a store reload.
	body := mcpWireConfigBody(t, "", "WireDemo", "stdio", "true", "")
	res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", body)
	if res.Status != 200 {
		t.Fatalf("save status = %d (%v)", res.Status, res.Body)
	}
	if ids := mcpWireListIDs(t, res); len(ids) != 1 || ids[0] == "" {
		t.Fatalf("saved ids = %v, want one minted id", ids)
	}
	path := filepath.Join(dir, MCPProducersFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat store file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("store file mode = %04o, want 0600", perm)
	}
	reloaded := mcpWireLoadStore(t, dir)
	rows, err := NewMCPProducersServersProducer(reloaded, nil, nil).
		ListMCPTailServers(context.Background(), MCPTailCaller{})
	if err != nil || len(rows) != 1 || rows[0].Name != "WireDemo" {
		t.Fatalf("reloaded rows = %+v (%v), want the saved WireDemo", rows, err)
	}

	// No launcher: the test route degrades honestly per call.
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/test", mcpTailValidConfigBody)
	if res.Status != 200 {
		t.Fatalf("test (no launcher) status = %d (%v)", res.Status, res.Body)
	}
	if got := mcpTailJSON(t, res); got["toolCount"] != float64(0) ||
		got["error"] != "MCP server testing is not available on this host." {
		t.Fatalf("test (no launcher) body = %v, want honest-error result", got)
	}

	// Sign-in routes stay gated without the OAuth seam.
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-ins", `{}`)
	if res.Status != 400 {
		t.Fatalf("sign-ins without OAuth status = %d, want gated 400", res.Status)
	}
	if _, message := gatedError(t, res); message != wantMCPUnsupportedText {
		t.Fatalf("sign-ins gated message = %q, want Bun mcpUnsupported text", message)
	}
}

func TestMCPWireAttachWithOAuthAnnouncesAllAndSealsSecret(t *testing.T) {
	dir := t.TempDir()
	oauth := &fakeMCPWireOAuth{}
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced, err := router.WithMCPWire(MCPWireDeps{
		UserData: dir, OAuth: oauth, Launcher: &fakeMCPWireLauncher{},
	})
	if err != nil {
		t.Fatalf("WithMCPWire: %v", err)
	}
	mcpTailAnnouncedSetMatch(t, announced,
		MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// An http row is required for the sign-in app.
	body := mcpWireConfigBody(t, "", "WireHTTP", "http", "", "https://example.invalid/mcp")
	res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", body)
	if res.Status != 200 {
		t.Fatalf("save http status = %d (%v)", res.Status, res.Body)
	}
	ids := mcpWireListIDs(t, res)
	if len(ids) != 1 {
		t.Fatalf("saved ids = %v", ids)
	}

	const marker = "wire-secret-marker-123"
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app/save",
		fmt.Sprintf(`{"mcpServerId":%q,"clientId":"cid-wire","clientSecret":%q,"scope":"read"}`, ids[0], marker))
	if res.Status != 200 {
		t.Fatalf("sign-in-app save status = %d (%v)", res.Status, res.Body)
	}
	if raw := mcpTailJSONRaw(t, res); strings.Contains(raw, marker) || strings.Contains(raw, "clientSecret") {
		t.Fatalf("sign-in-app save response leaked secret: %s", raw)
	}
	if body := mcpTailJSON(t, res); body["app"] == nil {
		t.Fatalf("sign-in-app save body = %v, want app projection", body)
	}

	// The secret is sealed on disk: no plaintext anywhere in the
	// file, and the stored envelope opens back to the marker under
	// the userData cipher the wire derived.
	rawFile, err := os.ReadFile(filepath.Join(dir, MCPProducersFileName))
	if err != nil {
		t.Fatalf("read store file: %v", err)
	}
	if strings.Contains(string(rawFile), marker) {
		t.Fatal("store file contains the client secret in plaintext")
	}
	var f mcpProducersFile
	if err := json.Unmarshal(rawFile, &f); err != nil {
		t.Fatalf("decode store file: %v", err)
	}
	if len(f.SignInApps) != 1 {
		t.Fatalf("signInApps = %d records, want 1", len(f.SignInApps))
	}
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher(scratch dir): %v", err)
	}
	for _, record := range f.SignInApps {
		opened, err := cipher.Open(record.SecretSealed)
		if err != nil || opened != marker {
			t.Fatalf("sealed secret opens to %q (%v), want the saved marker", opened, err)
		}
	}

	// The injected launcher serves the test route now.
	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/test", mcpTailValidConfigBody)
	if res.Status != 200 || mcpTailJSON(t, res)["toolCount"] != float64(5) {
		t.Fatalf("test (fake launcher) status = %d body = %v, want toolCount 5", res.Status, res.Body)
	}
}

// A pre-loaded store with NO cipher keeps its honest refusal: wiring
// a fake OAuth must not turn secret-bearing saves into plaintext.
func TestMCPWireCipherlessStoreRefusesSecretButServesRest(t *testing.T) {
	dir := t.TempDir()
	preloaded := mcpWireLoadStore(t, dir) // nil cipher on purpose
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced, err := router.WithMCPWire(MCPWireDeps{Store: preloaded, OAuth: &fakeMCPWireOAuth{}})
	if err != nil {
		t.Fatalf("WithMCPWire(preloaded): %v", err)
	}
	mcpTailAnnouncedSetMatch(t, announced,
		MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability)

	body := mcpWireConfigBody(t, "", "WireHTTP", "http", "", "https://example.invalid/mcp")
	res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", body)
	if res.Status != 200 {
		t.Fatalf("save http status = %d (%v)", res.Status, res.Body)
	}
	id := mcpWireListIDs(t, res)[0]

	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app/save",
		fmt.Sprintf(`{"mcpServerId":%q,"clientId":"cid","clientSecret":"wire-secret-marker-123","scope":""}`, id))
	if res.Status != 400 {
		t.Fatalf("secret save without cipher status = %d (%v), want honest 400 refusal", res.Status, res.Body)
	}
	// Secret-free save still works (clientId+scope only).
	res = dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-in-app/save",
		fmt.Sprintf(`{"mcpServerId":%q,"clientId":"cid","clientSecret":null,"scope":""}`, id))
	if res.Status != 200 {
		t.Fatalf("secret-free save status = %d (%v)", res.Status, res.Body)
	}
	if app := mcpTailJSON(t, res)["app"].(map[string]any); app["secretSaved"] != false {
		t.Fatalf("secret-free save app = %v, want secretSaved=false", app)
	}
}

// Attach gated on every mount failure: no source, and a corrupt
// store file. The error surfaces AND the routes stay in the gated
// state (nothing new announced past WithMCPAdmin's fallthrough).
func TestMCPWireAttachGatedOnMountFailure(t *testing.T) {
	t.Run("no store source", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		router.WithMCPAdmin(MCPAdminDeps{})
		announced, err := router.WithMCPWire(MCPWireDeps{})
		if err == nil {
			t.Fatal("WithMCPWire(empty) err = nil, want mount error")
		}
		if len(announced) != 0 {
			t.Fatalf("announced = %v, want none new past WithMCPAdmin", announced)
		}
		res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`)
		if res.Status != 400 {
			t.Fatalf("gated list status = %d, want 400", res.Status)
		}
		if _, message := gatedError(t, res); message != wantMCPUnsupportedText {
			t.Fatalf("gated message = %q, want Bun mcpUnsupported text", message)
		}
		if hostCapabilityAnnounced(router, MCPServersCapability) {
			t.Fatal("mcp-servers-v1 announced without a store")
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("corrupt store file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, MCPProducersFileName), []byte("{not json"), 0o600); err != nil {
			t.Fatalf("seed corrupt store: %v", err)
		}
		router := NewRouter(newFakeStore(), "test")
		router.WithMCPAdmin(MCPAdminDeps{})
		announced, err := router.WithMCPWire(MCPWireDeps{UserData: dir})
		if err == nil {
			t.Fatal("WithMCPWire(corrupt dir) err = nil, want load error")
		}
		if len(announced) != 0 {
			t.Fatalf("announced = %v, want none new", announced)
		}
		if res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`); res.Status != 400 {
			t.Fatalf("gated list status = %d, want 400 (not a half-wired store)", res.Status)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
}

// Roles pass through to the producers (invoked on list), and a
// second WithMCPWire call announces nothing new without duplicating
// routes.
func TestMCPWireRolesPassThroughAndIdempotentAttach(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	roles := func() []AgentAccessRole {
		calls++
		return []AgentAccessRole{{ID: "role-1", Name: "Ops", MemberIDs: []string{"member-1"}}}
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	deps := MCPWireDeps{UserData: dir, Roles: roles}
	if _, err := router.WithMCPWire(deps); err != nil {
		t.Fatalf("first WithMCPWire: %v", err)
	}
	if res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`); res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	if calls == 0 {
		t.Fatal("roles func never invoked by the wired producer")
	}
	announced, err := router.WithMCPWire(deps)
	if err != nil {
		t.Fatalf("second WithMCPWire: %v", err)
	}
	if len(announced) != 0 {
		t.Fatalf("second attach announced %v, want none new", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after double attach: %v", err)
	}
}
