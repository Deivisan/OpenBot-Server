package teamapi

// Lane marketplace_account hermetic tests: fake CentralAuth
// (httptest loopback, from marketplace_remote_test.go), the shared
// SQLite fixture, a fake token source with a canned bearer asserted
// to never appear in route bodies. Zero external network, zero real
// userData, zero real tokens.

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// marketplaceAccountRichAgentRow rewrites fixture agent a1's
// agent_json with the profile fields a publish snapshot needs
// (the seed row carries only id/name/threadId).
func marketplaceAccountRichAgentRow(t *testing.T, sqlStore *SQLStore) {
	t.Helper()
	raw := `{"id":"a1","name":"Helper Bot","title":"Helper","description":"Does things.","avatarSeed":"helper-seed","avatarHue":30,"threadId":"th1"}`
	if _, err := sqlStore.db.Exec(context.Background(),
		`UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'`, raw); err != nil {
		t.Fatalf("seed rich agent row: %v", err)
	}
}

// --- deps assembly gates ----------------------------------------------

func TestMarketplaceAccountDepsGates(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, sqlStore, db, _ := agentMarketplaceFixture(t)
	routinesStore := routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := sqlStore.Agent(ctx, id)
		return found, err
	})
	source := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	var typedNilAccount *marketplaceRemoteFakeTokens

	cases := []struct {
		name        string
		in          MarketplaceAccountDepsInput
		wantOK      bool
		wantAcctNil bool
	}{
		{"nil account", MarketplaceAccountDepsInput{Local: local, Routines: routinesStore}, false, true},
		{"typed nil account", MarketplaceAccountDepsInput{
			Account: typedNilAccount, Local: local, Routines: routinesStore,
		}, false, true},
		{"signed out", MarketplaceAccountDepsInput{
			Account: marketplaceRemoteFakeTokens{token: "", state: "signed_out", apiURL: server.URL},
			Local:   local, Routines: routinesStore,
		}, false, false},
		{"signed in without store", MarketplaceAccountDepsInput{
			Account: marketplaceRemoteSignedIn(server.URL), AgentSource: source,
		}, false, false},
		{"signed in with invalid base URL", MarketplaceAccountDepsInput{
			Account: marketplaceRemoteSignedIn(server.URL), BaseURL: "://bad url",
			Local: local, Routines: routinesStore,
		}, false, false},
		{"signed in with store routines and derived source", MarketplaceAccountDepsInput{
			Account:    marketplaceRemoteSignedIn(server.URL),
			HTTPClient: server.Client(),
			Local:      local, Routines: routinesStore,
			Skills: (*marketplaceRemoteFakeSkills)(nil),
			Avatar: (*marketplaceRemoteFakeAvatar)(nil),
		}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remote, ok := NewMarketplaceAccountDeps(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if (remote.Account == nil) != tc.wantAcctNil {
				t.Fatalf("Account nil = %v, want nil=%v", remote.Account == nil, tc.wantAcctNil)
			}
			if !tc.wantOK {
				if _, bound := remote.RemoteFuncs(); bound {
					t.Fatal("unbound deps unexpectedly bind remote funcs")
				}
				return
			}
			if remote.Routines != routinesStore {
				t.Fatal("routines store not passed through to MarketplaceRemoteDeps")
			}
			if remote.AgentSource == nil {
				t.Fatal("derived AgentSource is nil with a store present")
			}
			if remote.Skills != nil || remote.Avatar != nil {
				t.Fatal("typed-nil skill/avatar seams were not normalized to nil")
			}
			var localDeps AgentMarketplaceDeps
			if !remote.MergeRemoteFuncs(&localDeps) {
				t.Fatal("MergeRemoteFuncs = false for bound deps")
			}
			if localDeps.RemotePublish == nil || localDeps.RemoteUnpublish == nil ||
				localDeps.RemoteInstallTemplate == nil || localDeps.RemoteInstallMarketplace == nil ||
				localDeps.RemoteUpdateMarketplace == nil {
				t.Fatal("merged deps missing one of the five remote funcs")
			}
		})
	}
}

// --- derived AgentSource -------------------------------------------------

func TestMarketplaceAccountAgentSourceDerivedFromStore(t *testing.T) {
	_, sqlStore, _, _ := agentMarketplaceFixture(t)
	marketplaceAccountRichAgentRow(t, sqlStore)

	source := NewMarketplaceAccountAgentSource(sqlStore)
	if source == nil {
		t.Fatal("derived source is nil for a real store")
	}
	agent, found := source("a1")
	if !found {
		t.Fatal("derived source did not find fixture agent a1")
	}
	if agent.ID != "a1" || agent.Name != "Helper Bot" || agent.Title != "Helper" ||
		agent.Description != "Does things." || agent.AvatarSeed != "helper-seed" {
		t.Fatalf("derived agent = %+v", agent)
	}
	if agent.AvatarHue == nil || *agent.AvatarHue != 30 {
		t.Fatalf("derived avatarHue = %v, want 30", agent.AvatarHue)
	}
	if _, found := source("ghost"); found {
		t.Fatal("derived source found a missing agent")
	}
	if NewMarketplaceAccountAgentSource(nil) != nil {
		t.Fatal("derived source for nil store is not nil")
	}
	var nilStore *SQLStore
	if NewMarketplaceAccountAgentSource(nilStore) != nil {
		t.Fatal("derived source for typed-nil store is not nil")
	}
}

// --- wiring attach ---------------------------------------------------------

func TestMarketplaceAccountWiringAttachSignedIn(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, sqlStore, db, _ := agentMarketplaceFixture(t)
	marketplaceAccountRichAgentRow(t, sqlStore)
	routinesStore := routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := sqlStore.Agent(ctx, id)
		return found, err
	})

	svc, _ := extras.LoadService(t.TempDir())
	// The daemon always sets svc.AgentSource (admin.go); the
	// agent-publish-v1 announcement gate requires it next to the
	// Publisher. Mirror that with the derived source.
	svc.AgentSource = NewMarketplaceAccountAgentSource(sqlStore)
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	wiring := NewMarketplaceAccountWiring(MarketplaceAccountDepsInput{
		Account:    marketplaceRemoteSignedIn(server.URL),
		HTTPClient: server.Client(),
		Local:      local,
		Routines:   routinesStore,
	})
	if !wiring.RemoteOK {
		t.Fatal("signed-in wiring did not bind remote funcs")
	}
	if wiring.Remote.Routines != routinesStore {
		t.Fatal("wiring lost the routines store")
	}
	announced := wiring.Attach(router, svc)
	for _, want := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced with signed-in account: %v", want, announced)
		}
	}
	if !svc.Gate.Open() {
		t.Fatal("Gate closed with complete remote installer")
	}

	// Publish end-to-end off the derived source (no explicit
	// AgentSource was supplied): the snapshot carries the seeded
	// row's description/seed, and the fake sees the canned bearer.
	deps := wiring.LocalDeps()
	card := base64.StdEncoding.EncodeToString(marketplaceRemoteCardPNG())
	publication, err := deps.RemotePublish("a1", card)
	if err != nil {
		t.Fatalf("publish through derived source: %v", err)
	}
	if publication.TemplateID != marketplaceRemoteTestTemplateID {
		t.Fatalf("templateId = %q, want %q", publication.TemplateID, marketplaceRemoteTestTemplateID)
	}
	fake.mu.Lock()
	snapshot := fake.publishSnapshot
	authHeaders := append([]string{}, fake.authHeaders...)
	fake.mu.Unlock()
	if !strings.Contains(snapshot, "Does things.") || !strings.Contains(snapshot, "helper-seed") {
		t.Fatalf("publish snapshot missing derived fields: %q", snapshot)
	}
	for _, h := range authHeaders {
		if h != "Bearer "+marketplaceRemoteTestToken {
			t.Fatalf("marketplace auth header = %q, want the canned bearer", h)
		}
	}

	// Update route end-to-end; the listing routine lands in the
	// real routines store (rotinas wiring), and the bearer never
	// reaches a response body.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/update-marketplace", `{"agentId":"a1","listingId":"listing-1","timezone":"UTC"}`)
	body := agentExtBodyJSON(t, res)
	if res.Status != 200 || !strings.Contains(body, "Renamed Helper") {
		t.Fatalf("update route = %d %s", res.Status, body)
	}
	if strings.Contains(body, marketplaceRemoteTestToken) {
		t.Fatalf("route body leaks the bearer: %s", body)
	}
	listed, err := routinesStore.ListRoutines(context.Background(), "a1")
	if err != nil {
		t.Fatalf("ListRoutines: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != "Daily" {
		t.Fatalf("routines after update = %+v, want the listing routine", listed)
	}
}

func TestMarketplaceAccountWiringAttachSignedOutStaysGated(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, sqlStore, _, _ := agentMarketplaceFixture(t)

	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = NewMarketplaceAccountAgentSource(sqlStore)
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	wiring := NewMarketplaceAccountWiring(MarketplaceAccountDepsInput{
		Account:    marketplaceRemoteFakeTokens{token: "", state: "signed_out", apiURL: server.URL},
		HTTPClient: server.Client(),
		Local:      local,
	})
	if wiring.RemoteOK {
		t.Fatal("signed-out wiring bound remote funcs")
	}
	deps := wiring.LocalDeps()
	if deps.RemotePublish != nil || deps.RemoteInstallTemplate != nil || deps.RemoteUpdateMarketplace != nil {
		t.Fatal("signed-out LocalDeps carries remote funcs")
	}
	wiring.Attach(router, svc)
	for _, name := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced while signed out", name)
		}
	}
	if svc.Gate.Open() {
		t.Fatal("Gate open while signed out")
	}
	if requests, _, _ := fake.counts(); requests != 0 {
		t.Fatalf("signed-out attach sent %d requests, want none", requests)
	}
}
