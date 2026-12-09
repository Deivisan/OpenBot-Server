package teamapi

// Lane agent_marketplace hermetic tests: real SQLite in t.TempDir
// via the shared sqlStoreFixture schema, a real ChannelStore over
// the same DB, fake remote marketplace funcs. Zero network, zero
// real userData, zero secrets (the .env fixture holds a dummy var
// name only, and asserts it is never imported).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// agentMarketplaceFixture builds deps over a real temp SQLite store
// (projection_agents seeded with a1 by sqlStoreFixture) plus a real
// ChannelStore whose member predicate reads the same roster.
func agentMarketplaceFixture(t *testing.T) (AgentMarketplaceDeps, *SQLStore, *store.DB, *ChannelStore) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	channels := NewChannelStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := sqlStore.Agent(ctx, id)
		return found, err
	})
	root := t.TempDir()
	deps := AgentMarketplaceDeps{
		Store:           sqlStore,
		TailStore:       sqlStore,
		Channels:        channels,
		AgentsRoot:      filepath.Join(root, "agents"),
		HermesLinksPath: filepath.Join(root, "openbot-hermes-imports-v1.json"),
		ImportSpoolDir:  filepath.Join(root, "spool"),
	}
	return deps, sqlStore, db, channels
}

func agentMarketplaceAgentName(t *testing.T, store AgentCreateStore, agentID string) string {
	t.Helper()
	raw, found, err := store.Agent(context.Background(), agentID)
	if err != nil || !found {
		t.Fatalf("agent %s not found (found=%v err=%v)", agentID, found, err)
	}
	var parsed struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal agent %s: %v", agentID, err)
	}
	return parsed.Name
}

// --- direct creator: agents, channels, shape gates, rollback ------

func TestAgentMarketplaceCreatorCreatesAgentAndChannel(t *testing.T) {
	deps, sqlStore, _, channels := agentMarketplaceFixture(t)
	creator := NewAgentMarketplaceCreator(deps)

	created, err := creator.CreateAgent(extras.AgentImportPreviewAgent{
		Key: "helper", Name: "Helper", Title: "Helps", Description: "first helper",
	})
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if !strings.HasPrefix(created.AgentID, "agent-") || created.Name != "Helper" {
		t.Fatalf("created = %+v, want agent-<uuid>/Helper", created)
	}
	if name := agentMarketplaceAgentName(t, sqlStore, created.AgentID); name != "Helper" {
		t.Fatalf("stored name = %q, want Helper", name)
	}
	if info, err := os.Stat(filepath.Join(deps.AgentsRoot, created.AgentID)); err != nil || !info.IsDir() {
		t.Fatalf("workspace missing: info=%v err=%v", info, err)
	}

	// Channel resolves member + lead keys through the same-apply map;
	// the unknown key is dropped like the Bun flatMap.
	lead := "helper"
	channel, err := creator.CreateChannel(extras.AgentImportPreviewChannel{
		Key: "team", Name: "Team", Title: "The team",
		MemberKeys: []string{"helper", "ghost"}, LeadKey: &lead,
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	saved, found, err := channels.Get(context.Background(), channel.AgentID)
	if err != nil || !found {
		t.Fatalf("channel not stored: found=%v err=%v", found, err)
	}
	if len(saved.Members) != 1 || saved.Members[0].AgentID != created.AgentID {
		t.Fatalf("channel members = %+v, want [%s]", saved.Members, created.AgentID)
	}
	if saved.LeadAgentID == nil || *saved.LeadAgentID != created.AgentID {
		t.Fatalf("channel lead = %v, want %s", saved.LeadAgentID, created.AgentID)
	}

	// Shape gates: bad key, blank name, memberless channel.
	if _, err := creator.CreateAgent(extras.AgentImportPreviewAgent{Key: "Bad Key", Name: "X"}); err == nil {
		t.Fatal("CreateAgent with invalid key succeeded, want error")
	}
	if _, err := creator.CreateAgent(extras.AgentImportPreviewAgent{Key: "ok-key", Name: "  "}); err == nil {
		t.Fatal("CreateAgent with blank name succeeded, want error")
	}
	if _, err := creator.CreateChannel(extras.AgentImportPreviewChannel{
		Key: "lonely", Name: "Lonely", MemberKeys: []string{"ghost"},
	}); err == nil {
		t.Fatal("CreateChannel with no imported members succeeded, want error")
	}
}

// agentMarketplaceFailingStore fails every insert, to prove the
// workspace mkdir is rolled back (the Bun deleteAgent-on-failure
// shape, on the only side effect that exists before the insert).
type agentMarketplaceFailingStore struct{ deletes []string }

func (f *agentMarketplaceFailingStore) InsertCreatedAgent(_ context.Context, _ AgentCreateRecord) error {
	return errors.New("insert refused")
}

func (f *agentMarketplaceFailingStore) DeleteCreatedAgent(_ context.Context, agentID, _ string) error {
	f.deletes = append(f.deletes, agentID)
	return nil
}

func (f *agentMarketplaceFailingStore) Agent(_ context.Context, _ string) (json.RawMessage, bool, error) {
	return nil, false, nil
}

func TestAgentMarketplaceCreatorRollsBackWorkspaceOnInsertFailure(t *testing.T) {
	failing := &agentMarketplaceFailingStore{}
	root := t.TempDir()
	creator := NewAgentMarketplaceCreator(AgentMarketplaceDeps{
		Store:      failing,
		AgentsRoot: filepath.Join(root, "agents"),
	})
	if _, err := creator.CreateAgent(extras.AgentImportPreviewAgent{Key: "helper", Name: "Helper"}); err == nil {
		t.Fatal("CreateAgent succeeded against a failing store, want error")
	}
	entries, err := os.ReadDir(filepath.Join(root, "agents"))
	if err != nil {
		t.Fatalf("read agents root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("workspace left behind after failed insert: %v", entries)
	}
}

// --- wiring + announce matrix (no remote funcs) --------------------

func TestAgentMarketplaceWiringAnnouncesImportAndHermesOnly(t *testing.T) {
	deps, sqlStore, _, channels := agentMarketplaceFixture(t)
	svc, _ := extras.LoadService(t.TempDir())
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	wiring := NewAgentMarketplaceWiring(deps)
	// Gated adapters stay unbuilt without remote funcs.
	if wiring.Publisher() != nil || wiring.Installer() != nil || wiring.MarketplaceUpdater() != nil {
		t.Fatal("remote-gated producers built without remote funcs")
	}
	announced := wiring.Attach(router, svc)
	for _, want := range []string{"agent-import-v1", AgentTailImportV2Capability, AgentTailHermesCapability} {
		if !strings.Contains(strings.Join(announced, ","), want) {
			t.Fatalf("Attach announced %v, want %s included", announced, want)
		}
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced with a real local producer", want)
		}
	}
	for _, gated := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if capabilityAnnounced(router, gated) {
			t.Fatalf("%s announced without a remote marketplace producer", gated)
		}
	}
	if svc.Creator == nil || svc.HermesCreator == nil {
		t.Fatalf("svc producers not injected: creator=%v hermes=%v", svc.Creator != nil, svc.HermesCreator != nil)
	}
	if svc.Gate.Open() {
		t.Fatal("install Gate opened without remote installer funcs")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// End to end: stage a v1 zip, apply it (agent + channel), and
	// verify both rows landed in the real stores.
	archive := agentTailZip(t, `{"format":"openbot-agent-import","version":1,`+
		`"source":{"app":"openbot","exportedAt":"2026-01-01T00:00:00Z"},`+
		`"agents":[{"key":"helper","name":"Helper","title":"Helps","description":"d","avatar":null,"skills":[],"files":null,"routines":[],"memories":[]}],`+
		`"channels":[{"key":"team-chan","name":"Team","title":"T","instructions":"be kind","members":["helper"],"lead":"helper","routines":[],"memories":[]}]}`)
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agent-import/stage", member, json.RawMessage(archive))
	if res.Status != 200 {
		t.Fatalf("stage = %d (%v), want 200", res.Status, res.Body)
	}
	preview, ok := res.Body.(extras.AgentImportPreview)
	if !ok || preview.Token == "" || len(preview.Agents) != 1 {
		t.Fatalf("stage preview = %+v", res.Body)
	}
	applyBody, _ := json.Marshal(map[string]any{
		"token": preview.Token, "keys": []string{"helper"},
		"channelKeys": []string{"team-chan"}, "timezone": "UTC",
	})
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-import/apply", member, applyBody)
	if res.Status != 200 {
		t.Fatalf("apply = %d %s, want 200", res.Status, agentExtBodyJSON(t, res))
	}
	var applied extras.AgentImportResult
	raw, _ := json.Marshal(res.Body)
	if err := json.Unmarshal(raw, &applied); err != nil {
		t.Fatalf("unmarshal apply result: %v", err)
	}
	if len(applied.Agents) != 1 || len(applied.Channels) != 1 || len(applied.Skipped) != 0 || len(applied.SkippedChannels) != 0 {
		t.Fatalf("applied = %+v, want 1 agent + 1 channel, no skips", applied)
	}
	if name := agentMarketplaceAgentName(t, sqlStore, applied.Agents[0].AgentID); name != "Helper" {
		t.Fatalf("imported agent name = %q, want Helper", name)
	}
	if _, found, err := channels.Get(context.Background(), applied.Channels[0].AgentID); err != nil || !found {
		t.Fatalf("imported channel missing: found=%v err=%v", found, err)
	}
	// The staged token is consumed by a successful apply.
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-import/apply", member, applyBody)
	if res.Status != 400 {
		t.Fatalf("re-apply = %d, want 400 unknown token", res.Status)
	}
}

// --- Hermes: SOUL description, links file, no duplicates, no secrets

func TestAgentMarketplaceHermesImportEndToEnd(t *testing.T) {
	deps, sqlStore, _, _ := agentMarketplaceFixture(t)
	home := t.TempDir()
	profileDir := filepath.Join(home, "profiles", "scribe")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(profileDir, "SOUL.md"), "You are Scribe, a careful note-taker.")
	mustWrite(filepath.Join(profileDir, ".env"), "DUMMY_TOKEN=fixture-value\n")

	svc, _ := extras.LoadService(t.TempDir())
	svc.HermesHomeDir = home
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	announced := NewAgentMarketplaceWiring(deps).Attach(router, svc)
	if !capabilityAnnounced(router, AgentTailHermesCapability) {
		t.Fatalf("hermes-import-v1 not announced: %v", announced)
	}

	applyOnce := func() (extras.AgentImportResult, int) {
		t.Helper()
		res := dispatchJSON(t, router, "POST", "/v1/hermes-import/read", `{}`)
		if res.Status != 200 {
			t.Fatalf("hermes read = %d (%v), want 200", res.Status, res.Body)
		}
		var preview extras.HermesImportPreview
		raw, _ := json.Marshal(res.Body)
		if err := json.Unmarshal(raw, &preview); err != nil || len(preview.Profiles) != 1 {
			t.Fatalf("hermes preview = %+v err=%v", preview, err)
		}
		token := preview.Token
		body, _ := json.Marshal(map[string]any{
			"token":    token,
			"profiles": []map[string]any{{"key": "scribe", "allow": []string{"instructions", "secrets"}}},
		})
		res = dispatchJSON(t, router, "POST", "/v1/hermes-import/apply", string(body))
		if res.Status != 200 {
			t.Fatalf("hermes apply = %d %s, want 200", res.Status, agentExtBodyJSON(t, res))
		}
		var applied extras.AgentImportResult
		raw, _ = json.Marshal(res.Body)
		if err := json.Unmarshal(raw, &applied); err != nil {
			t.Fatalf("unmarshal hermes result: %v", err)
		}
		return applied, res.Status
	}

	first, _ := applyOnce()
	if len(first.Agents) != 1 || len(first.Skipped) != 0 {
		t.Fatalf("first apply = %+v, want 1 agent, no skips", first)
	}
	agentID := first.Agents[0].AgentID
	rawAgent, found, err := sqlStore.Agent(context.Background(), agentID)
	if err != nil || !found {
		t.Fatalf("hermes agent missing: found=%v err=%v", found, err)
	}
	var parsed struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(rawAgent, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Description != "You are Scribe, a careful note-taker." {
		t.Fatalf("description = %q, want SOUL.md contents", parsed.Description)
	}
	// The allowed-but-approve-only secrets item never lands anywhere.
	if strings.Contains(string(rawAgent), "DUMMY_TOKEN") || strings.Contains(string(rawAgent), "fixture-value") {
		t.Fatal("hermes secrets leaked into the agent record")
	}

	// Links file in the Bun shape, keyed by the cleaned profile dir.
	linkBytes, err := os.ReadFile(deps.HermesLinksPath)
	if err != nil {
		t.Fatalf("links file: %v", err)
	}
	var links struct {
		Version int               `json:"version"`
		Links   map[string]string `json:"links"`
	}
	if err := json.Unmarshal(linkBytes, &links); err != nil {
		t.Fatalf("links parse: %v", err)
	}
	if links.Version != 1 || links.Links[filepath.Clean(profileDir)] != agentID {
		t.Fatalf("links = %+v, want version 1 -> %s", links, agentID)
	}

	// Re-import returns the linked agent instead of duplicating.
	second, _ := applyOnce()
	if len(second.Agents) != 1 || second.Agents[0].AgentID != agentID {
		t.Fatalf("second apply = %+v, want same agent %s", second, agentID)
	}
	agents, err := sqlStore.ListAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 2 { // a1 seed + the one imported agent
		t.Fatalf("roster = %d agents, want 2 (seed + imported)", len(agents))
	}
}

func TestAgentMarketplaceHermesPersonaInstructions(t *testing.T) {
	short := "short persona"
	if desc, long := agentMarketplacePersonaInstructions(short); long || desc != short {
		t.Fatalf("short: desc=%q long=%v, want verbatim/false", desc, long)
	}
	longSoul := strings.Repeat("A paragraph about careful work. ", 120) + "\n\nFinal guidance stays at the end."
	desc, long := agentMarketplacePersonaInstructions(longSoul)
	if !long {
		t.Fatal("long SOUL not flagged long")
	}
	if utf16Len(desc) > agentCreateDescriptionMaxUTF16 {
		t.Fatalf("truncated description utf16 = %d, want <= %d", utf16Len(desc), agentCreateDescriptionMaxUTF16)
	}
	if !strings.HasSuffix(desc, agentMarketplaceHermesSoulPointer) {
		t.Fatalf("truncated description missing pointer suffix: %q", desc[len(desc)-60:])
	}
	// The full SOUL is copied into the workspace on a long import.
	deps, sqlStore, _, _ := agentMarketplaceFixture(t)
	profileDir := filepath.Join(t.TempDir(), "profiles", "sage")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "SOUL.md"), []byte(longSoul), 0o600); err != nil {
		t.Fatal(err)
	}
	creator := NewAgentMarketplaceHermesCreator(deps)
	profile := extras.HermesImportProfile{
		Key: "sage", Name: "Sage", Path: profileDir,
		Items: []extras.HermesImportItem{{ID: "instructions", Kind: "instructions", Status: "ready", Names: []string{"SOUL.md"}, Count: 1}},
	}
	created, err := creator.CreateHermesAgent(profile, []string{"instructions"})
	if err != nil {
		t.Fatalf("CreateHermesAgent long: %v", err)
	}
	copied, err := os.ReadFile(filepath.Join(deps.AgentsRoot, created.AgentID, agentMarketplaceHermesSoulCopyRel))
	if err != nil {
		t.Fatalf("SOUL copy: %v", err)
	}
	if string(copied) != longSoul {
		t.Fatalf("SOUL copy = %d bytes, want the full %d", len(copied), len(longSoul))
	}
	_ = sqlStore
}

// --- gated remote adapters: validation + delegation -----------------

func TestAgentMarketplaceGatedAdaptersValidateAndDelegate(t *testing.T) {
	// Publisher without funcs: honest unsupported after shape checks.
	publisher := NewAgentMarketplacePublisher(AgentMarketplaceDeps{})
	if _, err := publisher.Publish("a1", ""); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("publish without func = %v, want honest unsupported", err)
	}
	if _, err := publisher.Publish("", ""); err == nil || !strings.Contains(err.Error(), "invalid agent id") {
		t.Fatalf("publish blank id = %v, want invalid", err)
	}
	// "hello" is valid base64 but not a PNG card.
	if _, err := publisher.Publish("a1", "aGVsbG8="); err == nil || !strings.Contains(err.Error(), "invalid template card") {
		t.Fatalf("publish non-PNG card = %v, want invalid card", err)
	}
	if err := publisher.Unpublish("a1"); err == nil {
		t.Fatal("unpublish without func succeeded, want honest unsupported")
	}

	// Publisher with funcs: delegation, failure mapping, contract check.
	var gotCard string
	remote := NewAgentMarketplacePublisher(AgentMarketplaceDeps{
		RemotePublish: func(agentID, card string) (extras.TemplatePublication, error) {
			gotCard = card
			return extras.TemplatePublication{TemplateID: "tpl-9", ShareURL: "https://example.invalid/tpl-9", PublishedAt: "2026-12-09T00:00:00Z"}, nil
		},
		RemoteUnpublish: func(string) error { return errors.New("remote boom") },
	})
	pngCard := "iVBORw0KGgo=" // base64 of the 8-byte PNG signature
	pub, err := remote.Publish("a1", pngCard)
	if err != nil || pub.TemplateID != "tpl-9" || gotCard != pngCard {
		t.Fatalf("publish = %+v err=%v card=%q", pub, err, gotCard)
	}
	if err := remote.Unpublish("a1"); err == nil || !strings.Contains(err.Error(), "remote boom") {
		t.Fatalf("unpublish failure = %v, want mapped remote failure", err)
	}
	badRemote := NewAgentMarketplacePublisher(AgentMarketplaceDeps{
		RemotePublish: func(string, string) (extras.TemplatePublication, error) {
			return extras.TemplatePublication{}, nil // empty: invalid publication
		},
	})
	if _, err := badRemote.Publish("a1", ""); err == nil || !strings.Contains(err.Error(), "invalid publication") {
		t.Fatalf("publish invalid remote answer = %v, want contract rejection", err)
	}

	// Installer without funcs / with bad shape.
	installer := NewAgentMarketplaceInstaller(AgentMarketplaceDeps{})
	if _, err := installer.InstallTemplate(extras.InstallTemplateInput{TemplateID: "t1", Timezone: "UTC"}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("install-template without func = %v, want honest unsupported", err)
	}
	if _, err := installer.InstallMarketplace(extras.InstallMarketplaceInput{ListingID: "l1", Timezone: "Bad Zone", ReceiptID: "r1"}); err == nil || !strings.Contains(err.Error(), "timezone") {
		t.Fatalf("install-marketplace bad timezone = %v, want invalid timezone", err)
	}
	remoteInstaller := NewAgentMarketplaceInstaller(AgentMarketplaceDeps{
		RemoteInstallTemplate: func(extras.InstallTemplateInput) (extras.InstalledAgent, error) {
			return extras.InstalledAgent{AgentID: "agent-x", Name: "X"}, nil
		},
		RemoteInstallMarketplace: func(extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
			return extras.InstalledAgent{AgentID: "", Name: ""}, nil
		},
	})
	if installed, err := remoteInstaller.InstallTemplate(extras.InstallTemplateInput{TemplateID: "t1", Timezone: "UTC"}); err != nil || installed.AgentID != "agent-x" {
		t.Fatalf("install-template = %+v err=%v", installed, err)
	}
	if _, err := remoteInstaller.InstallMarketplace(extras.InstallMarketplaceInput{ListingID: "l1", Timezone: "UTC", ReceiptID: "r1"}); err == nil || !strings.Contains(err.Error(), "invalid agent") {
		t.Fatalf("install-marketplace invalid answer = %v, want contract rejection", err)
	}

	// Updater adapter: gates, delegation, failure mapping.
	updater := NewAgentMarketplaceUpdaterAdapter(AgentMarketplaceDeps{})
	if _, err := updater.UpdateMarketplaceAgent(context.Background(), AgentMarketplaceUpdateRequest{AgentID: "a1", ListingID: "l1", Timezone: "UTC"}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("update without func = %v, want honest unsupported", err)
	}
	remoteUpdater := NewAgentMarketplaceUpdaterAdapter(AgentMarketplaceDeps{
		RemoteUpdateMarketplace: func(_ context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
			if req.ListingID == "bad" {
				return "", errors.New("listing gone")
			}
			return "Renamed", nil
		},
	})
	if name, err := remoteUpdater.UpdateMarketplaceAgent(context.Background(), AgentMarketplaceUpdateRequest{AgentID: "a1", ListingID: "l1", Timezone: "UTC"}); err != nil || name != "Renamed" {
		t.Fatalf("update = %q err=%v", name, err)
	}
	if _, err := remoteUpdater.UpdateMarketplaceAgent(context.Background(), AgentMarketplaceUpdateRequest{AgentID: "a1", ListingID: "bad", Timezone: "UTC"}); err == nil || !strings.Contains(err.Error(), "listing gone") {
		t.Fatalf("update failure = %v, want mapped failure", err)
	}
	if _, err := remoteUpdater.UpdateMarketplaceAgent(context.Background(), AgentMarketplaceUpdateRequest{AgentID: "a1", ListingID: "", Timezone: "UTC"}); err == nil {
		t.Fatal("update with blank listing succeeded, want invalid")
	}
}

// --- remote funcs wired: publish/install/update announce + serve ----

func TestAgentMarketplaceWiringWithRemoteFuncsAnnouncesAndServes(t *testing.T) {
	deps, sqlStore, _, _ := agentMarketplaceFixture(t)
	deps.RemotePublish = func(agentID, _ string) (extras.TemplatePublication, error) {
		return extras.TemplatePublication{TemplateID: "tpl-1", ShareURL: "https://example.invalid/tpl-1", PublishedAt: "2026-12-09T00:00:00Z"}, nil
	}
	deps.RemoteUnpublish = func(string) error { return nil }
	deps.RemoteInstallTemplate = func(extras.InstallTemplateInput) (extras.InstalledAgent, error) {
		return extras.InstalledAgent{AgentID: "agent-tpl", Name: "Templatey"}, nil
	}
	deps.RemoteInstallMarketplace = func(extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
		return extras.InstalledAgent{AgentID: "agent-mkt", Name: "Markety"}, nil
	}
	deps.RemoteUpdateMarketplace = func(_ context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
		return "Updated " + req.AgentID, nil
	}
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	announced := NewAgentMarketplaceWiring(deps).Attach(router, svc)
	for _, want := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced with remote funcs + gate: %v", want, announced)
		}
	}
	if !svc.Gate.Open() {
		t.Fatal("Gate closed with a complete remote installer")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", `{"agentId":"a1"}`); res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "tpl-1") {
		t.Fatalf("template-publish = %d %s, want 200 tpl-1", res.Status, agentExtBodyJSON(t, res))
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/install-template", `{"templateId":"t1","timezone":"UTC","expectedUpdatedAt":""}`); res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "agent-tpl") {
		t.Fatalf("install-template = %d %s, want 200 agent-tpl", res.Status, agentExtBodyJSON(t, res))
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/update-marketplace", `{"agentId":"a1","listingId":"l1","timezone":"UTC"}`); res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "Updated a1") {
		t.Fatalf("update-marketplace = %d %s, want 200 Updated a1", res.Status, agentExtBodyJSON(t, res))
	}
}

// --- no store: everything stays gated/unannounced -------------------

func TestAgentMarketplaceWiringWithoutStoreStaysGated(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	router := NewRouter(newFakeStore(), "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	announced := NewAgentMarketplaceWiring(AgentMarketplaceDeps{}).Attach(router, svc)
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a store or remote funcs", announced)
	}
	for _, name := range []string{"agent-import-v1", AgentTailImportV2Capability, "agent-publish-v1", "agent-install-v1", AgentUpdateCapability, AgentTailHermesCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without any producer", name)
		}
	}
	if svc.Creator != nil || svc.HermesCreator != nil || svc.Gate.Open() {
		t.Fatal("producers/Gate wired without a store")
	}
	// Stage still works (real extras producer); apply is the honest
	// unsupported because there is no creator to apply with.
	archive := agentTailZip(t, `{"format":"openbot-agent-import","version":1,"source":{"app":"openbot"},`+
		`"agents":[{"key":"helper","name":"Helper","title":"","description":"d","avatar":null,"skills":[],"files":null,"routines":[],"memories":[]}],"channels":[]}`)
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agent-import/stage", PeerContext{MemberID: "m1"}, json.RawMessage(archive))
	if res.Status != 200 {
		t.Fatalf("stage = %d (%v), want 200", res.Status, res.Body)
	}
	preview := res.Body.(extras.AgentImportPreview)
	res = dispatchJSON(t, router, "POST", "/v1/agent-import/apply",
		`{"token":"`+preview.Token+`","keys":["helper"],"channelKeys":[],"timezone":"UTC"}`)
	if res.Status != 400 {
		t.Fatalf("apply without creator = %d, want honest 400", res.Status)
	}
}
