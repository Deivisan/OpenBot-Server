package teamapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// --- helpers ---------------------------------------------------------------

// announceAuditRouter builds the daemon-shaped router for the audit:
// the extras routes (AddAdminRoutes) plus the agent-import-v2 spool
// routes (WithAgentTailCapabilities with no producers), over a temp
// extras service with an AgentSource wired (the daemon reality).
func announceAuditRouter(t *testing.T) (*Router, *extras.Service) {
	t.Helper()
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"Helper"}`)
	router := NewRouter(fake, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, Extras: svc})
	return router, svc
}

// announceAuditFullDeps returns a producer for every gated seam (the
// fakes are the ones the owner lanes' tests already exercise).
func announceAuditFullDeps(store Store, svc *extras.Service) AnnounceAuditDeps {
	home := &fakeSignalHomeProducer{homes: []HostSignalHome{{ID: "home-a"}}}
	return AnnounceAuditDeps{
		Store:  store,
		Extras: svc,

		Publisher:     agentExtFakePublisher{},
		Creator:       agentExtFakeCreator{},
		HermesCreator: agentTailFakeHermesCreator{},
		Installer:     agentTailFakeInstaller{},

		Retry:              &fakeRetryDriver{},
		MarketplaceUpdater: agentTailFakeMarketplaceUpdater{},
		UsageSnapshot: func(_ context.Context) (AgentUsageLimitSnapshot, error) {
			return AgentUsageLimitSnapshot{}, nil
		},
		UsageSwitcher: &fakeUsageSwitcher{},
		ModelInputs: func(_ context.Context) ([]AgentModelInputEntry, error) {
			return []AgentModelInputEntry{
				{Provider: "opencode", ID: "audit-model", Inputs: []string{"image"}},
			}, nil
		},
		UsageCredits: func(_ context.Context) ([]UsageCreditAccount, error) {
			return []UsageCreditAccount{
				{Provider: "opencode", AccountID: "a0123456789abcdef", Available: true},
			}, nil
		},

		HostIdentity:   &fakeHostIdentityUpdater{},
		HostAppearance: &fakeHostAppearanceUpdater{},

		SignalHomeReader: fakeSignalHomeReader{producer: home},
		SignalHomeSetter: fakeSignalHomeSetter{producer: home},
	}
}

func announceAuditContains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// --- no producers: nothing newly announced, defs declared -------------------

func TestAnnounceAuditNoProducersAnnouncesNothingNew(t *testing.T) {
	router, svc := announceAuditRouter(t)

	// sidebar-pins-v1 is already announced by AddAdminRoutes (the
	// real PinsStore producer); it is the ONLY audited capability
	// announced before the audit attach runs.
	if !capabilityAnnounced(router, AnnounceAuditSidebarPinsCapability) {
		t.Fatal("sidebar-pins-v1 not announced by AddAdminRoutes with a real PinsStore")
	}

	announced := router.WithAnnounceAuditCapabilities(AnnounceAuditDeps{Extras: svc})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Every audited def exists; only sidebar-pins is announced.
	for _, name := range AnnounceAuditCapabilityNames() {
		def := agentExtDef(t, router, name)
		if name == AnnounceAuditSidebarPinsCapability {
			if !def.Announced {
				t.Fatalf("%s def unannounced, want announced (real store)", name)
			}
			continue
		}
		if def.Announced || capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
}

// --- full producers: only the producer-backed set announces -----------------

func TestAnnounceAuditWithProducersAnnouncesServedSet(t *testing.T) {
	router, svc := announceAuditRouter(t)
	svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"Helper"}`)

	deps := announceAuditFullDeps(fake, svc)
	announced := router.WithAnnounceAuditCapabilities(deps)

	want := []string{
		AnnounceAuditImportV1Capability, AgentTailImportV2Capability,
		AnnounceAuditPublishCapability, AnnounceAuditInstallCapability,
		AgentUpdateCapability, TurnRetryCapability,
		AgentUsageLimitCapability, AgentTailHermesCapability,
		UsageCreditsCapability, HostAdminCapability,
		HostAppearanceCapability, HostSignalHomeCapability,
		AgentModelInputsCapability,
	}
	for _, name := range want {
		if !announceAuditContains(announced, name) {
			t.Fatalf("newly announced = %v, want %s", announced, name)
		}
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s missing from Capabilities()", name)
		}
	}
	// The deliberately gated pair never announces, even with every
	// other producer wired and their routes served.
	for _, name := range []string{FocusUseCapability, AgentMemorySourceCapability} {
		if announceAuditContains(announced, name) || capabilityAnnounced(router, name) {
			t.Fatalf("%s announced, want deliberately gated", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Spot-check that the rebound handlers really serve through the
	// supplied producers (not honest empties behind an announcement).
	res := dispatchJSON(t, router, "POST", "/v1/usage-credits/list", `{}`)
	if res.Status != http.StatusOK || !strings.Contains(agentExtBodyJSON(t, res), "a0123456789abcdef") {
		t.Fatalf("usage-credits/list = %d %s, want 200 with the fake account", res.Status, agentExtBodyJSON(t, res))
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-model-inputs/list", `{}`)
	if res.Status != http.StatusOK || !strings.Contains(agentExtBodyJSON(t, res), "audit-model") {
		t.Fatalf("agent-model-inputs/list = %d %s, want 200 with the fake catalog", res.Status, agentExtBodyJSON(t, res))
	}
	res = dispatchJSON(t, router, "POST", HostAppearanceRoute, `{"appearance":{"shape":"galet","color":null}}`)
	if res.Status != http.StatusOK {
		t.Fatalf("host appearance = %d (%v), want 200 via the fake updater", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/host/identity", `{"serverName":"Audit Server"}`)
	if res.Status != http.StatusOK {
		t.Fatalf("host identity = %d (%v), want 200 via the fake updater", res.Status, res.Body)
	}
}

// --- incomplete producers: the gates stay closed ----------------------------

func TestAnnounceAuditIncompleteProducersStayGated(t *testing.T) {
	t.Run("install needs installer and open gate", func(t *testing.T) {
		router, svc := announceAuditRouter(t)
		// Gate closed (daemon reality): installer alone is not enough.
		announced := router.WithAnnounceAuditCapabilities(AnnounceAuditDeps{
			Extras: svc, Installer: agentTailFakeInstaller{},
		})
		if announceAuditContains(announced, AnnounceAuditInstallCapability) ||
			capabilityAnnounced(router, AnnounceAuditInstallCapability) {
			t.Fatal("agent-install-v1 announced with the marketplace gate closed")
		}
		// Opening the gate completes the producer; a second pass
		// announces it (and only it, newly).
		svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
		announced = router.WithAnnounceAuditCapabilities(AnnounceAuditDeps{
			Extras: svc, Installer: agentTailFakeInstaller{},
		})
		if !announceAuditContains(announced, AnnounceAuditInstallCapability) {
			t.Fatalf("newly announced = %v, want agent-install-v1 after gate opens", announced)
		}
	})

	t.Run("publish needs publisher and agent source", func(t *testing.T) {
		svc, _ := extras.LoadService(t.TempDir())
		// No AgentSource: preview has no producer, so publish stays off
		// even with a publisher.
		fake := newFakeStore()
		router := NewRouter(fake, "test")
		router.AddAdminRoutes(AdminDeps{Extras: svc})
		announced := router.WithAnnounceAuditCapabilities(AnnounceAuditDeps{
			Extras: svc, Publisher: agentExtFakePublisher{},
		})
		if announceAuditContains(announced, AnnounceAuditPublishCapability) ||
			capabilityAnnounced(router, AnnounceAuditPublishCapability) {
			t.Fatal("agent-publish-v1 announced without an AgentSource")
		}
	})

	t.Run("signal home needs reader and setter", func(t *testing.T) {
		router, svc := announceAuditRouter(t)
		producer := &fakeSignalHomeProducer{homes: []HostSignalHome{{ID: "home-a"}}}
		announced := router.WithAnnounceAuditCapabilities(AnnounceAuditDeps{
			Extras:           svc,
			SignalHomeReader: fakeSignalHomeReader{producer: producer},
			// no setter
		})
		if announceAuditContains(announced, HostSignalHomeCapability) ||
			capabilityAnnounced(router, HostSignalHomeCapability) {
			t.Fatal("host-signal-home-v1 announced read-only")
		}
	})

	t.Run("gated pair stays off even with served routes", func(t *testing.T) {
		router, svc := announceAuditRouter(t)
		stub := func(_ context.Context, _ Request) (Result, error) {
			return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
		}
		router.AddRoutes([]Route{
			{Method: "POST", Pattern: FocusUseRoute, Capability: FocusUseCapability, Handler: stub},
			{Method: "POST", Pattern: "/v1/admin/agents/memory-source", Capability: AgentMemorySourceCapability, Handler: stub, Admin: true},
			{Method: "POST", Pattern: "/v1/admin/agents/memory-source/update", Capability: AgentMemorySourceCapability, Handler: stub, Admin: true},
		})
		announced := router.WithAnnounceAuditCapabilities(announceAuditFullDeps(newFakeStore(), svc))
		for _, name := range []string{FocusUseCapability, AgentMemorySourceCapability} {
			if announceAuditContains(announced, name) || capabilityAnnounced(router, name) {
				t.Fatalf("%s announced with served routes, want deliberately gated", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
}

// --- route missing: producer alone never announces extras caps -------------

func TestAnnounceAuditMissingRoutesStayOffAndIdempotent(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"Helper"}`)
	// No AddAdminRoutes / WithAgentTailCapabilities: the extras and
	// v2 routes do not exist, so their producers cannot announce.
	router := NewRouter(fake, "test")

	deps := announceAuditFullDeps(fake, svc)
	announced := router.WithAnnounceAuditCapabilities(deps)
	for _, name := range []string{
		AnnounceAuditImportV1Capability, AgentTailImportV2Capability,
		AnnounceAuditPublishCapability, AnnounceAuditInstallCapability,
		AgentTailHermesCapability, AnnounceAuditSidebarPinsCapability,
	} {
		if announceAuditContains(announced, name) || capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without its routes served", name)
		}
	}
	// The seam-bound capabilities announce: this attach registers
	// their handlers bound to the supplied producers.
	for _, name := range []string{AgentUpdateCapability, UsageCreditsCapability, HostAdminCapability} {
		if !announceAuditContains(announced, name) {
			t.Fatalf("newly announced = %v, want %s (seam-bound, routes registered here)", announced, name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Idempotency: a second call flips nothing and duplicates no
	// defs or routes.
	defsBefore, routesBefore := len(router.defs), len(router.routes)
	second := router.WithAnnounceAuditCapabilities(deps)
	if len(second) != 0 {
		t.Fatalf("second call announced = %v, want none (idempotent)", second)
	}
	if len(router.defs) != defsBefore || len(router.routes) != routesBefore {
		t.Fatalf("second call mutated table: defs %d->%d routes %d->%d",
			defsBefore, len(router.defs), routesBefore, len(router.routes))
	}
	seen := map[string]int{}
	for _, def := range router.defs {
		seen[def.Name]++
	}
	for _, name := range AnnounceAuditCapabilityNames() {
		if seen[name] != 1 {
			t.Fatalf("def %s appears %d times, want exactly 1", name, seen[name])
		}
	}
}
