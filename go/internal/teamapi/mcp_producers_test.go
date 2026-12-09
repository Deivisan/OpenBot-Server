package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- MCP producers (lane mcp_producers) --------------------------------
//
// Hermetic: TempDir stores, a temp obk1 cipher, fake launcher and
// fake OAuth seams. The one secret-shaped value is a synthetic
// marker asserted ABSENT from disk plaintext and every response.

type fakeMCPProducersLauncher struct {
	calls  []MCPTailServerConfig
	result MCPTailTestResult
}

func (f *fakeMCPProducersLauncher) TestMCPProducersServer(_ context.Context, config MCPTailServerConfig) (MCPTailTestResult, error) {
	f.calls = append(f.calls, config)
	return f.result, nil
}

type fakeMCPProducersOAuth struct {
	signedIn  map[string]bool
	started   []MCPTailServerConfig
	cancelled []string
	signedOut []string
	status    MCPTailSignInStatus
}

func (f *fakeMCPProducersOAuth) StartMCPProducersSignIn(_ context.Context, config MCPTailServerConfig) error {
	f.started = append(f.started, config)
	return nil
}

func (f *fakeMCPProducersOAuth) MCPProducersSignInStatus(_ context.Context, _ string) (MCPTailSignInStatus, error) {
	return f.status, nil
}

func (f *fakeMCPProducersOAuth) CancelMCPProducersSignIn(_ context.Context, url string) error {
	f.cancelled = append(f.cancelled, url)
	return nil
}

func (f *fakeMCPProducersOAuth) SignOutMCPProducersServer(_ context.Context, config MCPTailServerConfig) error {
	f.signedOut = append(f.signedOut, config.ID)
	f.signedIn[config.ID] = false
	return nil
}

func (f *fakeMCPProducersOAuth) MCPProducersSignedIn(_ context.Context, config MCPTailServerConfig) (bool, error) {
	return f.signedIn[config.ID], nil
}

func (f *fakeMCPProducersOAuth) MCPProducersSignInRedirectURL(config MCPTailServerConfig) *string {
	if config.Transport != "http" {
		return nil
	}
	redirect := "http://127.0.0.1:9/callback"
	return &redirect
}

func mcpProducersTestStore(t *testing.T, withCipher bool) (*MCPProducersStore, string) {
	t.Helper()
	dir := t.TempDir()
	var cipher *store.Cipher
	if withCipher {
		var err error
		cipher, err = store.EnsureCipher(filepath.Join(dir, "test.key"))
		if err != nil {
			t.Fatalf("test cipher: %v", err)
		}
	}
	s, err := LoadMCPProducersStore(dir, cipher)
	if err != nil {
		t.Fatalf("load producers store: %v", err)
	}
	return s, dir
}

func mcpProducersStdio(name string) MCPTailServerConfig {
	return MCPTailServerConfig{
		Name: name, Transport: "stdio", Enabled: true, Command: "srv-bin",
		Args: []string{"--flag"}, Env: []MCPTailKeyValue{{Key: "TOKEN", Value: "env-secret-value"}},
	}
}

func mcpProducersHTTP(name, rawURL string) MCPTailServerConfig {
	return MCPTailServerConfig{
		Name: name, Transport: "http", Enabled: true, URL: rawURL,
		Headers: []MCPTailKeyValue{{Key: "Authorization", Value: "Bearer header-secret-value"}},
	}
}

func mcpProducersFind(t *testing.T, rows []MCPTailServerConfig, name string) MCPTailServerConfig {
	t.Helper()
	for _, row := range rows {
		if row.Name == name {
			return row
		}
	}
	t.Fatalf("server %q not in %+v", name, rows)
	return MCPTailServerConfig{}
}

var mcpProducersLocalCaller = MCPTailCaller{}
var mcpProducersMemberCaller = MCPTailCaller{MemberID: "member-1", Role: "member"}

func TestMCPProducersStoreRoundTripNormalizationValidation(t *testing.T) {
	s, dir := mcpProducersTestStore(t, false)
	servers := NewMCPProducersServersProducer(s, nil, nil)
	ctx := context.Background()

	// Save assigns an id; http normalization drops stdio fields.
	messy := mcpProducersHTTP(" Demo ", " https://example.invalid/mcp ")
	messy.Command = "should-drop"
	messy.Args = []string{"drop"}
	messy.Env = []MCPTailKeyValue{{Key: "K", Value: "drop"}}
	rows, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, messy)
	if err != nil {
		t.Fatalf("save http: %v", err)
	}
	saved := mcpProducersFind(t, rows, "Demo")
	if !strings.HasPrefix(saved.ID, "mcp-") || saved.Command != "" || len(saved.Args) != 0 || len(saved.Env) != 0 {
		t.Fatalf("normalized http row = %+v", saved)
	}

	// stdio normalization drops blank args and keeps env pairs
	// with trimmed keys only.
	stdio := mcpProducersStdio("Tool")
	stdio.Args = []string{" ", "--flag"}
	stdio.Env = []MCPTailKeyValue{{Key: " ", Value: "drop"}, {Key: " TOKEN ", Value: "v"}}
	rows, err = servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, stdio)
	if err != nil {
		t.Fatalf("save stdio: %v", err)
	}
	savedStdio := mcpProducersFind(t, rows, "Tool")
	if len(savedStdio.Args) != 1 || len(savedStdio.Env) != 1 || savedStdio.Env[0].Key != "TOKEN" {
		t.Fatalf("normalized stdio row = %+v", savedStdio)
	}

	// Persistence: a fresh load sees both rows.
	reloaded, err := LoadMCPProducersStore(dir, nil)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	rows2, err := NewMCPProducersServersProducer(reloaded, nil, nil).ListMCPTailServers(ctx, mcpProducersLocalCaller)
	if err != nil || len(rows2) != 2 {
		t.Fatalf("reloaded rows = %d, err %v", len(rows2), err)
	}

	// Semantic validation (Bun mcpConfigErrors texts).
	cases := []struct {
		name string
		cfg  MCPTailServerConfig
		want string
	}{
		{"stdio needs command", MCPTailServerConfig{Name: "X", Transport: "stdio"}, "Enter the command that launches this server."},
		{"http needs url", MCPTailServerConfig{Name: "X", Transport: "http"}, "Enter an http or https address."},
		{"blank name", MCPTailServerConfig{Name: " ", Transport: "stdio", Command: "c"}, "Enter a name for this MCP server."},
		{"reserved name", MCPTailServerConfig{Name: "openbot", Transport: "stdio", Command: "c"}, "OpenBot already uses the name openbot."},
		{"bad header name", func() MCPTailServerConfig {
			c := mcpProducersHTTP("X", "https://example.invalid/mcp")
			c.Headers = []MCPTailKeyValue{{Key: "Bad Header", Value: "v"}}
			return c
		}(), "Header names cannot contain"},
		{"name taken", mcpProducersHTTP("Demo", "https://example.invalid/other"), "already exists"},
	}
	for _, tc := range cases {
		_, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, tc.cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want containing %q", tc.name, err, tc.want)
		}
	}

	// Unknown non-empty id on save / toggle: the gone error.
	ghost := mcpProducersStdio("Ghost")
	ghost.ID = "mcp-ghost"
	if _, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, ghost); err == nil ||
		!strings.Contains(err.Error(), mcpProducersGoneText) {
		t.Errorf("save ghost err = %v, want gone text", err)
	}
	if _, err := servers.SetMCPTailServerEnabled(ctx, mcpProducersLocalCaller, "mcp-ghost", true); err == nil ||
		!strings.Contains(err.Error(), mcpProducersGoneText) {
		t.Errorf("toggle ghost err = %v, want gone text", err)
	}
	// Remove of an unknown id is idempotent for an admin caller.
	rows3, err := servers.RemoveMCPTailServer(ctx, mcpProducersLocalCaller, "mcp-ghost")
	if err != nil || len(rows3) != 2 {
		t.Errorf("remove ghost: rows=%d err=%v", len(rows3), err)
	}
}

func TestMCPProducersMaskingOwnersAndLevels(t *testing.T) {
	s, _ := mcpProducersTestStore(t, false)
	ctx := context.Background()
	roles := func() []AgentAccessRole {
		return []AgentAccessRole{{ID: "role-1", Name: "Ops", MemberIDs: []string{"member-2"}}}
	}
	servers := NewMCPProducersServersProducer(s, nil, roles)
	access := NewMCPProducersAccessProducer(s, roles)

	// Admin (local) creates the row with secrets.
	rows, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersHTTP("Shared", "https://example.invalid/mcp"))
	if err != nil {
		t.Fatalf("admin save: %v", err)
	}
	shared := mcpProducersFind(t, rows, "Shared")

	// Member with default access (everyone=use) sees it masked.
	rows, err = servers.ListMCPTailServers(ctx, mcpProducersMemberCaller)
	if err != nil {
		t.Fatalf("member list: %v", err)
	}
	masked := mcpProducersFind(t, rows, "Shared")
	if masked.Headers[0].Value != mcpProducersMaskedSecret {
		t.Fatalf("member header = %q, want masked", masked.Headers[0].Value)
	}
	// Member cannot toggle a row it does not manage.
	if _, err := servers.SetMCPTailServerEnabled(ctx, mcpProducersMemberCaller, shared.ID, false); !errors.Is(err, ErrMCPProducersNotYours) {
		t.Fatalf("member toggle err = %v, want not-yours 403", err)
	}

	// A member-created row records the owner: the creator manages
	// it (unmasked) while another member stays at everyone=use.
	own := mcpProducersHTTP("Mine", "https://mine.example.invalid/mcp")
	rows, err = servers.SaveMCPTailServer(ctx, mcpProducersMemberCaller, own)
	if err != nil {
		t.Fatalf("member save: %v", err)
	}
	mine := mcpProducersFind(t, rows, "Mine")
	if mine.Headers[0].Value != "Bearer header-secret-value" {
		t.Fatalf("owner header = %q, want stored secret", mine.Headers[0].Value)
	}
	if _, err := servers.SetMCPTailServerEnabled(ctx, mcpProducersMemberCaller, mine.ID, false); err != nil {
		t.Fatalf("owner toggle: %v", err)
	}

	// Masked-secret restore on save: the owner sends the masked
	// value back with a rename; the stored secret survives.
	rows, err = servers.ListMCPTailServers(ctx, MCPTailCaller{MemberID: "member-2", Role: "member"})
	if err != nil {
		t.Fatalf("member-2 list: %v", err)
	}
	maskedMine := mcpProducersFind(t, rows, "Mine")
	if maskedMine.Headers[0].Value == "Bearer header-secret-value" {
		t.Fatal("member-2 must see Mine masked")
	}
	// member-2 cannot save over it (not manage) — 403 before restore.
	if _, err := servers.SaveMCPTailServer(ctx, MCPTailCaller{MemberID: "member-2", Role: "member"}, maskedMine); !errors.Is(err, ErrMCPProducersNotYours) {
		t.Fatalf("member-2 save err = %v, want not-yours", err)
	}
	renamed := mine
	renamed.Name = "Mine Renamed"
	renamed.Headers[0].Value = mcpProducersMaskedSecret
	rows, err = servers.SaveMCPTailServer(ctx, mcpProducersMemberCaller, renamed)
	if err != nil {
		t.Fatalf("owner rename save: %v", err)
	}
	restored := mcpProducersFind(t, rows, "Mine Renamed")
	if restored.Headers[0].Value != "Bearer header-secret-value" {
		t.Fatalf("restored header = %q, want original secret", restored.Headers[0].Value)
	}

	// Access entry: everyone=none + role-1=manage hides the row
	// from member-1 (not owner of Shared, not in role-1) but not
	// from member-2 (role-1).
	snap, err := access.MCPTailAccessSnapshot(ctx, mcpProducersLocalCaller, []string{shared.ID})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	agents := []string{"agent-1"}
	if _, err := access.SetMCPTailAccess(ctx, mcpProducersLocalCaller, MCPTailSetAccess{
		Revision: snap.Revision, MCPServerID: shared.ID,
		Access: MCPTailServerAccess{Agents: &agents, Everyone: mcpTailLevelNone, Roles: map[string]string{"role-1": mcpTailLevelManage}},
	}); err != nil {
		t.Fatalf("access set: %v", err)
	}
	rows, _ = servers.ListMCPTailServers(ctx, mcpProducersMemberCaller)
	for _, row := range rows {
		if row.ID == shared.ID {
			t.Error("Shared must be hidden from member-1 at everyone=none")
		}
	}
	rows, _ = servers.ListMCPTailServers(ctx, MCPTailCaller{MemberID: "member-2", Role: "member"})
	roleRow := mcpProducersFind(t, rows, "Shared")
	if roleRow.Headers[0].Value != "Bearer header-secret-value" {
		t.Fatalf("role manage header = %q, want unmasked", roleRow.Headers[0].Value)
	}
}

func TestMCPProducersAccessRevisionAndPrune(t *testing.T) {
	s, dir := mcpProducersTestStore(t, false)
	ctx := context.Background()
	servers := NewMCPProducersServersProducer(s, nil, nil)
	access := NewMCPProducersAccessProducer(s, nil)

	rows, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersStdio("One"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	one := rows[0]

	snap, err := access.MCPTailAccessSnapshot(ctx, mcpProducersLocalCaller, []string{one.ID})
	if err != nil || snap.Revision != 0 {
		t.Fatalf("snapshot revision=%d err=%v", snap.Revision, err)
	}
	if entry, ok := snap.Servers[one.ID]; !ok || entry.Everyone != mcpTailLevelUse || entry.Agents != nil {
		t.Fatalf("default entry = %+v ok=%v", entry, ok)
	}

	// Stale revision refused; fresh revision bumps and dedupes.
	if _, err := access.SetMCPTailAccess(ctx, mcpProducersLocalCaller, MCPTailSetAccess{
		Revision: 9, MCPServerID: one.ID,
		Access: MCPTailServerAccess{Everyone: mcpTailLevelUse, Roles: map[string]string{}},
	}); !errors.Is(err, ErrMCPTailAccessStale) {
		t.Fatalf("stale set err = %v, want ErrMCPTailAccessStale", err)
	}
	dupes := []string{"a1", "a1", "a2"}
	snap, err = access.SetMCPTailAccess(ctx, mcpProducersLocalCaller, MCPTailSetAccess{
		Revision: snap.Revision, MCPServerID: one.ID,
		Access: MCPTailServerAccess{Agents: &dupes, Everyone: mcpTailLevelNone, Roles: map[string]string{}},
	})
	if err != nil || snap.Revision != 1 {
		t.Fatalf("set revision=%d err=%v", snap.Revision, err)
	}
	if got := snap.Servers[one.ID]; got.Agents == nil || len(*got.Agents) != 2 {
		t.Fatalf("deduped agents = %+v", got.Agents)
	}

	// Member snapshot carries mine only, no servers entries.
	memberSnap, err := access.MCPTailAccessSnapshot(ctx, MCPTailCaller{MemberID: "m9", Role: "member"}, []string{one.ID})
	if err != nil {
		t.Fatalf("member snapshot: %v", err)
	}
	if len(memberSnap.Servers) != 0 {
		t.Fatalf("member snapshot servers = %v, want empty", memberSnap.Servers)
	}
	if _, visible := memberSnap.Mine[one.ID]; visible {
		t.Fatalf("mine must exclude everyone=none row: %v", memberSnap.Mine)
	}

	// Removing the server + a later set prunes its access entry.
	if _, err := servers.RemoveMCPTailServer(ctx, mcpProducersLocalCaller, one.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rows, err = servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersStdio("Two"))
	if err != nil {
		t.Fatalf("save two: %v", err)
	}
	two := rows[0]
	if _, err := access.SetMCPTailAccess(ctx, mcpProducersLocalCaller, MCPTailSetAccess{
		Revision: 1, MCPServerID: two.ID,
		Access: MCPTailServerAccess{Everyone: mcpTailLevelUse, Roles: map[string]string{}},
	}); err != nil {
		t.Fatalf("set two: %v", err)
	}
	reloaded, err := LoadMCPProducersStore(dir, nil)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, ok := reloaded.file.Access[one.ID]; ok {
		t.Fatal("access entry of removed server must be pruned")
	}
	if _, ok := reloaded.file.Access[two.ID]; !ok {
		t.Fatal("access entry of live server missing after reload")
	}
}

func TestMCPProducersSignInFlowAndApps(t *testing.T) {
	s, dir := mcpProducersTestStore(t, true)
	ctx := context.Background()
	oauth := &fakeMCPProducersOAuth{signedIn: map[string]bool{}}
	servers := NewMCPProducersServersProducer(s, nil, nil)
	signIns := NewMCPProducersSignInsProducer(s, oauth, nil)

	rows, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersHTTP("Cloud", "https://cloud.example.invalid/mcp#account-team-1"))
	if err != nil {
		t.Fatalf("save http: %v", err)
	}
	cloud := rows[0]
	if _, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersStdio("Local")); err != nil {
		t.Fatalf("save stdio: %v", err)
	}

	// List covers http rows only.
	states, err := signIns.ListMCPTailSignIns(ctx, mcpProducersLocalCaller)
	if err != nil || len(states) != 1 || states[0].MCPServerID != cloud.ID || states[0].SignedIn {
		t.Fatalf("initial sign-ins = %+v err=%v", states, err)
	}

	// Start delegates; a successful status persists the flag.
	if err := signIns.StartMCPTailSignIn(ctx, mcpProducersLocalCaller, cloud); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(oauth.started) != 1 {
		t.Fatalf("oauth starts = %d", len(oauth.started))
	}
	oauth.status = MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 2}}
	if _, err := signIns.MCPTailSignInStatus(ctx, mcpProducersLocalCaller, cloud.URL); err != nil {
		t.Fatalf("status: %v", err)
	}
	states, _ = signIns.ListMCPTailSignIns(ctx, mcpProducersLocalCaller)
	if !states[0].SignedIn {
		t.Fatal("signedIn flag must persist after successful status")
	}
	// The flag survives a reload even with a fresh OAuth fake.
	reloaded, err := LoadMCPProducersStore(dir, nil)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	fresh := NewMCPProducersSignInsProducer(reloaded, &fakeMCPProducersOAuth{signedIn: map[string]bool{}}, nil)
	states, err = fresh.ListMCPTailSignIns(ctx, mcpProducersLocalCaller)
	if err != nil || !states[0].SignedIn {
		t.Fatalf("reloaded sign-ins = %+v err=%v", states, err)
	}

	// Cancel delegates; sign-out clears through the seam.
	if err := signIns.CancelMCPTailSignIn(ctx, mcpProducersLocalCaller, cloud.URL); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(oauth.cancelled) != 1 {
		t.Fatalf("oauth cancels = %d", len(oauth.cancelled))
	}
	states, err = signIns.SignOutMCPTailServer(ctx, mcpProducersLocalCaller, cloud.ID)
	if err != nil || len(oauth.signedOut) != 1 || states[0].SignedIn {
		t.Fatalf("sign-out states=%+v oauth=%v err=%v", states, oauth.signedOut, err)
	}

	// Sign-in app: trimmed clientId/scope, secret sealed, never
	// plaintext on disk.
	marker := "s3cr3t-marker-value"
	state, err := signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: cloud.ID, ClientID: " cid ", ClientSecret: &marker, Scope: " read ",
	})
	if err != nil {
		t.Fatalf("save app: %v", err)
	}
	if state.App == nil || state.App.ClientID != "cid" || state.App.Scope != "read" || !state.App.SecretSaved {
		t.Fatalf("app state = %+v", state.App)
	}
	if state.RedirectURL == nil || *state.RedirectURL != "http://127.0.0.1:9/callback" {
		t.Fatalf("redirect = %v", state.RedirectURL)
	}
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatalf("read store file: %v", err)
	}
	if strings.Contains(string(raw), marker) {
		t.Fatal("sign-in app secret must never be plaintext on disk")
	}
	var f mcpProducersFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse store file: %v", err)
	}
	key := mcpProducersSignInKey(cloud.URL)
	if !strings.HasSuffix(key, "#account-team-1") {
		t.Fatalf("sign-in key = %q, want account fragment kept", key)
	}
	if record := f.SignInApps[key]; record.SecretSealed == "" {
		t.Fatalf("app record = %+v, want sealed secret", record)
	}

	// Nil secret keeps the saved one; empty secret clears it.
	state, err = signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: cloud.ID, ClientID: "cid", ClientSecret: nil, Scope: "read write",
	})
	if err != nil || state.App == nil || !state.App.SecretSaved || state.App.Scope != "read write" {
		t.Fatalf("nil-secret save state=%+v err=%v", state.App, err)
	}
	empty := ""
	state, err = signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: cloud.ID, ClientID: "cid", ClientSecret: &empty, Scope: "read",
	})
	if err != nil || state.App == nil || state.App.SecretSaved {
		t.Fatalf("empty-secret save state=%+v err=%v", state.App, err)
	}

	// App errors: stdio row and blank client id.
	rows, _ = servers.ListMCPTailServers(ctx, mcpProducersLocalCaller)
	local := mcpProducersFind(t, rows, "Local")
	if _, err := signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: local.ID, ClientID: "cid",
	}); err == nil || !strings.Contains(err.Error(), mcpProducersAppNoServerText) {
		t.Fatalf("stdio app save err = %v, want no-server text", err)
	}
	if _, err := signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: cloud.ID, ClientID: "  ",
	}); err == nil || !strings.Contains(err.Error(), mcpProducersAppClientIDText) {
		t.Fatalf("blank client id err = %v, want client-id text", err)
	}

	// Remove drops the app.
	state, err = signIns.RemoveMCPTailSignInApp(ctx, mcpProducersLocalCaller, cloud.ID)
	if err != nil || state.App != nil {
		t.Fatalf("remove app state=%+v err=%v", state, err)
	}
}

func TestMCPProducersSignInAppWithoutCipherRefusesSecret(t *testing.T) {
	s, _ := mcpProducersTestStore(t, false)
	ctx := context.Background()
	oauth := &fakeMCPProducersOAuth{signedIn: map[string]bool{}}
	servers := NewMCPProducersServersProducer(s, nil, nil)
	signIns := NewMCPProducersSignInsProducer(s, oauth, nil)
	rows, err := servers.SaveMCPTailServer(ctx, mcpProducersLocalCaller, mcpProducersHTTP("Cloud", "https://cloud.example.invalid/mcp"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	secret := "must-not-persist-plaintext"
	if _, err := signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: rows[0].ID, ClientID: "cid", ClientSecret: &secret,
	}); err == nil || !strings.Contains(err.Error(), mcpProducersNoSecretText) {
		t.Fatalf("secret save without cipher err = %v, want no-secret text", err)
	}
	// A secret-less save still works.
	state, err := signIns.SaveMCPTailSignInApp(ctx, mcpProducersLocalCaller, MCPTailSaveSignInApp{
		MCPServerID: rows[0].ID, ClientID: "cid", Scope: "read",
	})
	if err != nil || state.App == nil || state.App.SecretSaved {
		t.Fatalf("secret-less save state=%+v err=%v", state.App, err)
	}
	// And nil OAuth builds no producer at all.
	if got := NewMCPProducersSignInsProducer(s, nil, nil); got != nil {
		t.Fatal("sign-ins producer must be nil without OAuth seam")
	}
}

const mcpProducersHTTPConfigBody = `{"config":{"id":"","name":"Cloud","transport":"http","enabled":true,` +
	`"command":"","args":[],"env":[],"envPassthrough":[],"workingDirectory":"",` +
	`"url":"https://cloud.example.invalid/mcp","headers":[{"key":"Authorization","value":"Bearer header-secret-value"}]}}`

func TestMCPProducersAttachAnnounceMatrix(t *testing.T) {
	ctx := context.Background()

	// No store: gated identical to the empty tail attach.
	router := NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	if announced := router.WithMCPProducers(MCPProducersDeps{}); len(announced) != 0 {
		t.Fatalf("empty deps announced %v, want none new", announced)
	}
	if res := dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`); res.Status != 400 {
		t.Fatalf("empty deps list status = %d, want gated 400", res.Status)
	}

	// Store only: servers+access announce and serve; sign-in
	// stays gated; test answers the honest no-launcher result.
	s, _ := mcpProducersTestStore(t, true)
	router = NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced := router.WithMCPProducers(MCPProducersDeps{Store: s})
	mcpTailAnnouncedSetMatch(t, announced, MCPServersCapability, MCPAccessCapability)
	if res := dispatchJSON(t, router, "POST", "/v1/admin/mcp-servers/sign-ins", `{}`); res.Status != 400 {
		t.Fatalf("store-only sign-ins status = %d, want gated 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", mcpProducersHTTPConfigBody); res.Status != 200 {
		t.Fatalf("store-only save status = %d (%v)", res.Status, res.Body)
	}
	res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/test", mcpProducersHTTPConfigBody)
	if res.Status != 200 {
		t.Fatalf("store-only test status = %d (%v)", res.Status, res.Body)
	}
	if body := mcpTailJSON(t, res); body["toolCount"] != float64(0) || body["error"] != mcpProducersNoTestText {
		t.Fatalf("store-only test body = %v, want honest no-launcher error", body)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate store-only: %v", err)
	}

	// Full wiring with fakes: every pair gate satisfied.
	launcher := &fakeMCPProducersLauncher{result: MCPTailTestResult{ToolCount: 4}}
	oauth := &fakeMCPProducersOAuth{signedIn: map[string]bool{}}
	s2, _ := mcpProducersTestStore(t, true)
	router = NewRouter(newFakeStore(), "test")
	router.WithMCPAdmin(MCPAdminDeps{})
	announced = router.WithMCPProducers(MCPProducersDeps{Store: s2, Launcher: launcher, OAuth: oauth})
	mcpTailAnnouncedSetMatch(t, announced,
		MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability)
	for _, name := range []string{MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability, MCPManyServersCapability} {
		if !hostCapabilityAnnounced(router, name) {
			t.Errorf("%s not announced with full producers", name)
		}
	}
	for _, name := range []string{MCPAccountsCapability, MCPMemberAccessCapability} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s must stay unannounced (no route+test for the side projections)", name)
		}
	}

	// HTTP round trip: save -> test via launcher -> access set
	// as admin peer -> sign-in-app save without secret leakage.
	if res := dispatchJSON(t, router, "POST", "/v1/mcp-servers/save", mcpProducersHTTPConfigBody); res.Status != 200 {
		t.Fatalf("save status = %d (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "GET", "/v1/mcp-servers", `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	var saved []MCPTailServerConfig
	if raw, err := json.Marshal(res.Body); err != nil || json.Unmarshal(raw, &saved) != nil || len(saved) != 1 {
		t.Fatalf("saved list = %v err=%v", res.Body, err)
	}
	serverID := saved[0].ID

	res = dispatchJSON(t, router, "POST", "/v1/mcp-servers/test", mcpProducersHTTPConfigBody)
	if body := mcpTailJSON(t, res); body["toolCount"] != float64(4) || body["error"] != nil {
		t.Fatalf("launcher test body = %v, want {4,null}", body)
	}
	if len(launcher.calls) != 1 || launcher.calls[0].URL != "https://cloud.example.invalid/mcp" {
		t.Fatalf("launcher calls = %+v", launcher.calls)
	}

	adminPeer := PeerContext{SessionID: "s1", MemberID: "admin-1", Protocol: 10, Role: "admin",
		Capabilities: []string{MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability}}
	setAccess := `{"revision":0,"mcpServerId":"` + serverID + `","access":{"agents":null,"everyone":"none","roles":{}}}`
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access/set", adminPeer, json.RawMessage(setAccess))
	if res.Status != 200 {
		t.Fatalf("access set status = %d (%v)", res.Status, res.Body)
	}
	if body := mcpTailJSON(t, res); body["revision"] != float64(1) {
		t.Fatalf("access set body = %v, want revision 1", body)
	}

	// Stale revision over HTTP: the named Bun 409.
	res = router.DispatchPeer(ctx, "POST", "/v1/mcp-access/set", adminPeer, json.RawMessage(setAccess))
	if res.Status != 409 {
		t.Fatalf("stale access set status = %d, want 409", res.Status)
	}

	// Member peer (claims present) sees the row hidden now.
	member := PeerContext{SessionID: "s1", MemberID: "member-9", Protocol: 10, Role: "member",
		Capabilities: []string{MCPServersCapability}}
	res = router.DispatchPeer(ctx, "GET", "/v1/mcp-servers", member, json.RawMessage(`{}`))
	if res.Status != 200 || mcpTailJSONRaw(t, res) != "[]" {
		t.Fatalf("member list = %d %s, want empty visible list", res.Status, mcpTailJSONRaw(t, res))
	}

	// Sign-in app over HTTP: secret saved sealed, never echoed.
	appSave := `{"mcpServerId":"` + serverID + `","clientId":"cid","clientSecret":"s3cr3t-marker-value","scope":"read"}`
	res = router.DispatchPeer(ctx, "POST", "/v1/admin/mcp-servers/sign-in-app/save", adminPeer, json.RawMessage(appSave))
	if res.Status != 200 {
		t.Fatalf("app save status = %d (%v)", res.Status, res.Body)
	}
	raw := mcpTailJSONRaw(t, res)
	if strings.Contains(raw, "s3cr3t-marker-value") || strings.Contains(raw, "clientSecret") || !strings.Contains(raw, `"secretSaved":true`) {
		t.Fatalf("app save response leaked or malformed: %s", raw)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate full: %v", err)
	}
}

func TestMCPProducersCorruptStoreStaysGated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, MCPProducersFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPProducersStore(dir, nil); err == nil {
		t.Fatal("corrupt store file must fail the load")
	}
	// Foreign version is also a load error, never a silent reset.
	if err := os.WriteFile(path, []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPProducersStore(dir, nil); err == nil {
		t.Fatal("foreign store version must fail the load")
	}
	if _, err := LoadMCPProducersStore("", nil); err == nil {
		t.Fatal("empty dir must fail the load")
	}
}
