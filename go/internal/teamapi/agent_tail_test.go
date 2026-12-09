package teamapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// --- helpers ---------------------------------------------------------------

// agentTailAllLaneCapabilities lists the seventeen capabilities of
// this lane (agent-welcome-v1 also flips its queue-welcome-v1 side
// projection through WithAgentWelcome, asserted separately).
var agentTailAllLaneCapabilities = []string{
	"agent-import-v1", AgentTailImportV2Capability, "agent-install-v1",
	"agent-publish-v1", AgentUpdateCapability, TurnRetryCapability,
	AgentTailHermesCapability, AgentUsageLimitCapability,
	AgentAnalyticsCapability, AgentDuplicationCapability,
	AgentCreateModelCapability, AgentExtCreateOperationCapability,
	AgentActivityCapability, AgentExtBackgroundWorkCapability,
	AgentExtPlanStepsCapability, AgentExtErrorLinkCapability,
	AgentWelcomeCapability,
}

func agentTailZip(t *testing.T, manifest string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("openbot-import.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type agentTailFakeDuplicator struct {
	calls []struct{ agentID, operationID string }
	err   error
}

func (f *agentTailFakeDuplicator) DuplicateAgent(_ context.Context, agentID, operationID string) (AgentTailDuplicateResult, error) {
	f.calls = append(f.calls, struct{ agentID, operationID string }{agentID, operationID})
	if f.err != nil {
		return AgentTailDuplicateResult{}, f.err
	}
	return AgentTailDuplicateResult{
		Agent:  map[string]any{"id": "a1-copy", "name": "Helper (copy)"},
		Layout: map[string]any{"sections": []any{}},
	}, nil
}

type agentTailFakeCreateProducer struct{}

func (agentTailFakeCreateProducer) CreateAgent(_ context.Context, _ AgentTailCreateAgentInput) (string, error) {
	return "created-1", nil
}

type agentTailFakeInstaller struct{}

func (agentTailFakeInstaller) InstallTemplate(in extras.InstallTemplateInput) (extras.InstalledAgent, error) {
	return extras.InstalledAgent{AgentID: "tpl-agent", Name: "Templatey"}, nil
}

func (agentTailFakeInstaller) InstallMarketplace(in extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
	return extras.InstalledAgent{AgentID: "mkt-agent", Name: "Markety"}, nil
}

type agentTailFakeHermesCreator struct{}

func (agentTailFakeHermesCreator) CreateHermesAgent(profile extras.HermesImportProfile, _ []string) (extras.InstalledAgent, error) {
	return extras.InstalledAgent{AgentID: "hermes-" + profile.Key, Name: profile.Name}, nil
}

type agentTailFakeMarketplaceUpdater struct{}

func (agentTailFakeMarketplaceUpdater) UpdateMarketplaceAgent(_ context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
	return "Renamed " + req.AgentID, nil
}

// --- announce matrix without producers -------------------------------------

func TestAgentTailAnnounceMatrixWithoutProducers(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(fake, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	announced := router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, Extras: svc})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range agentTailAllLaneCapabilities {
		def := agentExtDef(t, router, name)
		if def.Announced {
			t.Fatalf("%s announced without a producer", name)
		}
		if capabilityAnnounced(router, name) {
			t.Fatalf("Capabilities lists %s without a producer", name)
		}
	}

	// The v2 spool routes exist and serve their real staging half
	// (open/chunk) even while unannounced — the producer chain is
	// incomplete only at apply (extras.Creator), exactly like the
	// v1 stage route.
	peer := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(context.Background(), "POST", AgentTailImportV2OpenRoute, peer, json.RawMessage(`{"size":10}`))
	if res.Status != 200 {
		t.Fatalf("v2 open = %d (%v), want 200 from the spool producer", res.Status, res.Body)
	}
	// Duplicate without a producer: honest 400, never a fabricated copy.
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/duplicate", `{"operationId":"3f8a1d2e-9b4c-4e5f-8a6b-1c2d3e4f5a6b"}`)
	if res.Status != 400 {
		t.Fatalf("duplicate without producer = %d, want honest 400", res.Status)
	}
}

// --- agent-import-v2 end to end ---------------------------------------------

func TestAgentTailImportV2EndToEnd(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	svc.Creator = agentExtFakeCreator{}
	fake := newFakeStore()
	router := NewRouter(fake, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	announced := router.WithAgentTailCapabilities(AgentTailDeps{
		Store: fake, Extras: svc, ImportSpoolDir: t.TempDir(),
	})
	if !capabilityAnnounced(router, AgentTailImportV2Capability) {
		t.Fatalf("agent-import-v2 not announced with spool+staged+creator: %v", announced)
	}
	if !capabilityAnnounced(router, "agent-import-v1") {
		t.Fatalf("agent-import-v1 not announced with creator: %v", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	archive := agentTailZip(t, `{"format":"openbot-agent-import","version":1,`+
		`"source":{"app":"openbot","exportedAt":"2026-01-01T00:00:00Z"},`+
		`"agents":[{"key":"helper","name":"Helper","title":"Helps","description":"d","avatar":null,"skills":["s1"],"files":"agents/helper/files","routines":[],"memories":["m1"]}],"channels":[]}`)
	member := PeerContext{MemberID: "m1"}
	ctx := context.Background()

	// Open validation: size 0 and a non-integer size are 400s.
	res := router.DispatchPeer(ctx, "POST", AgentTailImportV2OpenRoute, member, json.RawMessage(`{"size":0}`))
	if res.Status != 400 {
		t.Fatalf("open size 0 = %d, want 400", res.Status)
	}
	res = router.DispatchPeer(ctx, "POST", AgentTailImportV2OpenRoute, member, json.RawMessage(`{"size":"big"}`))
	if res.Status != 400 {
		t.Fatalf("open size string = %d, want 400", res.Status)
	}
	// A peer that did not claim agent-import-v2 is gated (the local
	// socket with a nil claim list is not; see browserEmptyCapGate).
	stranger := PeerContext{MemberID: "m1", Capabilities: []string{}}
	res = router.DispatchPeer(ctx, "POST", AgentTailImportV2OpenRoute, stranger, json.RawMessage(fmt.Sprintf(`{"size":%d}`, len(archive))))
	if res.Status != 400 {
		t.Fatalf("open without claim = %d, want 400", res.Status)
	}

	res = router.DispatchPeer(ctx, "POST", AgentTailImportV2OpenRoute, member, json.RawMessage(fmt.Sprintf(`{"size":%d}`, len(archive))))
	if res.Status != 200 {
		t.Fatalf("open = %d (%v), want 200", res.Status, res.Body)
	}
	uploadID, ok := res.Body.(map[string]any)["uploadId"].(string)
	if !ok || uploadID == "" {
		t.Fatalf("open body = %v, want uploadId", res.Body)
	}

	chunk := func(m PeerContext, offset int, body []byte) Result {
		q := url.Values{"upload": {uploadID}, "offset": {fmt.Sprint(offset)}}
		return router.DispatchQuery(ctx, "POST", AgentTailImportV2ChunkRoute, m, q, json.RawMessage(body))
	}
	// Wrong offset (409), empty part (409), bad offset text (400),
	// oversized part (413).
	if res := chunk(member, 1, archive[:4]); res.Status != 409 {
		t.Fatalf("chunk wrong offset = %d, want 409", res.Status)
	}
	if res := chunk(member, 0, nil); res.Status != 409 {
		t.Fatalf("chunk empty = %d, want 409", res.Status)
	}
	badOffset := url.Values{"upload": {uploadID}, "offset": {"x"}}
	if res := router.DispatchQuery(ctx, "POST", AgentTailImportV2ChunkRoute, member, badOffset, json.RawMessage(archive[:4])); res.Status != 400 {
		t.Fatalf("chunk bad offset = %d, want 400", res.Status)
	}
	if res := chunk(member, 0, make([]byte, agentTailImportV2ChunkBytes+1)); res.Status != 413 {
		t.Fatalf("chunk oversized = %d, want 413", res.Status)
	}

	half := len(archive) / 2
	res = chunk(member, 0, archive[:half])
	if res.Status != 200 {
		t.Fatalf("chunk 1 = %d (%v), want 200", res.Status, res.Body)
	}
	if got := res.Body.(map[string]any)["received"]; got != int64(half) {
		t.Fatalf("chunk 1 received = %v, want %d", got, half)
	}
	stage := func(m PeerContext) Result {
		body, _ := json.Marshal(map[string]any{"uploadId": uploadID})
		return router.DispatchPeer(ctx, "POST", AgentTailImportV2StageRoute, m, body)
	}
	// Incomplete upload cannot stage; another owner cannot either.
	if res := stage(member); res.Status != 400 {
		t.Fatalf("stage incomplete = %d, want 400", res.Status)
	}
	if res := chunk(PeerContext{MemberID: "other"}, half, archive[half:]); res.Status != 409 {
		t.Fatalf("chunk foreign owner = %d, want 409", res.Status)
	}
	if res := chunk(member, half, archive[half:]); res.Status != 200 {
		t.Fatalf("chunk 2 = %d (%v), want 200", res.Status, res.Body)
	}
	res = stage(member)
	if res.Status != 200 {
		t.Fatalf("stage = %d (%v), want 200", res.Status, res.Body)
	}
	preview, ok := res.Body.(extras.AgentImportPreview)
	if !ok || len(preview.Agents) != 1 || preview.Agents[0].Key != "helper" || preview.Token == "" {
		t.Fatalf("stage preview = %+v, want one helper agent with a token", res.Body)
	}
	// The staged token consumed through the v1 apply route (extras
	// producer + fake creator): the end of the chain the v2
	// announcement gates on.
	applyBody, _ := json.Marshal(map[string]any{
		"token": preview.Token, "keys": []string{"helper"},
		"channelKeys": []string{}, "timezone": "UTC",
	})
	res = router.DispatchPeer(ctx, "POST", "/v1/agent-import/apply", member, applyBody)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "new-helper") {
		t.Fatalf("v1 apply of the v2-staged token = %d %s, want 200 with the created agent", res.Status, agentExtBodyJSON(t, res))
	}
	// The upload is consumed by staging.
	if res := stage(member); res.Status != 400 {
		t.Fatalf("stage after consume = %d, want 400", res.Status)
	}
}

// --- agent-duplication -------------------------------------------------------

func TestAgentTailDuplicateGateAndErrors(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(fake, "test")
	dup := &agentTailFakeDuplicator{}
	announced := router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, DuplicateAgent: dup})
	if !capabilityAnnounced(router, AgentDuplicationCapability) {
		t.Fatalf("agent-duplication not announced with a producer: %v", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	const opID = "3f8a1d2e-9b4c-4e5f-8a6b-1c2d3e4f5a6b"
	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/duplicate", `{"operationId":"`+opID+`"}`)
	if res.Status != 201 {
		t.Fatalf("duplicate = %d (%v), want 201", res.Status, res.Body)
	}
	body := agentExtBodyJSON(t, res)
	if !strings.Contains(body, "a1-copy") || !strings.Contains(body, `"layout"`) {
		t.Fatalf("duplicate body = %s, want agent+layout", body)
	}
	if len(dup.calls) != 1 || dup.calls[0].agentID != "a1" || dup.calls[0].operationID != opID {
		t.Fatalf("producer calls = %+v", dup.calls)
	}
	// Shape gates.
	for _, bad := range []string{`{}`, `{"operationId":"  "}`, `{"operationId":7}`, `{"operationId":"` + strings.Repeat("x", 200) + `"}`} {
		if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/duplicate", bad); res.Status != 400 {
			t.Errorf("duplicate bad body %q = %d, want 400", bad, res.Status)
		}
	}
	// Unknown agent: 404 before the producer runs.
	dup.calls = nil
	res = dispatchJSON(t, router, "POST", "/v1/agents/ghost/duplicate", `{"operationId":"`+opID+`"}`)
	if res.Status != 404 || len(dup.calls) != 0 {
		t.Fatalf("duplicate ghost = %d calls=%v, want 404 without producer call", res.Status, dup.calls)
	}
	// Producer refusal: 409; unexpected error: 500.
	dup.err = ErrAgentTailDuplicationFailed
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/duplicate", `{"operationId":"`+opID+`"}`); res.Status != 409 {
		t.Fatalf("duplicate refused = %d, want 409", res.Status)
	}
	dup.err = errors.New("boom")
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/duplicate", `{"operationId":"`+opID+`"}`); res.Status != 500 {
		t.Fatalf("duplicate producer error = %d, want 500", res.Status)
	}
}

// --- agent-create-model decoder + create gate --------------------------------

func TestAgentTailCreateModelDecoder(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
		check   func(t *testing.T, m AgentTailCreateModel)
	}{
		{
			name: "full triple",
			body: `{"provider":"opencode","model":"gpt-5","reasoningEffort":"high"}`,
			check: func(t *testing.T, m AgentTailCreateModel) {
				if m.Provider == nil || *m.Provider != "opencode" || m.Model == nil || *m.Model != "gpt-5" ||
					m.ReasoningEffort == nil || *m.ReasoningEffort != "high" {
					t.Fatalf("decoded = %+v", m)
				}
			},
		},
		{name: "empty object", body: `{}`, check: func(t *testing.T, m AgentTailCreateModel) {
			if m.Provider != nil || m.Model != nil || m.ReasoningEffort != nil {
				t.Fatalf("decoded = %+v, want all absent", m)
			}
		}},
		{name: "bad provider", body: `{"provider":"bogus"}`, wantErr: "Invalid agent provider."},
		{name: "null provider", body: `{"provider":null}`, wantErr: "Invalid agent provider."},
		{name: "bad model", body: `{"model":"-leading-dash"}`, wantErr: "Invalid agent model."},
		{name: "empty effort", body: `{"reasoningEffort":""}`, wantErr: "Invalid reasoning effort."},
		{name: "long effort", body: `{"reasoningEffort":"` + strings.Repeat("e", 33) + `"}`, wantErr: "Invalid reasoning effort."},
		{name: "non-object", body: `[1,2]`, wantErr: "Invalid agent creation request."},
		{name: "empty body", body: ``, wantErr: "Invalid agent creation request."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := AgentTailDecodeCreateModel(json.RawMessage(tt.body))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			tt.check(t, m)
		})
	}
}

func TestAgentTailCreateGateNeedsRouteAndProducer(t *testing.T) {
	fake := newFakeStore()
	router := NewRouter(fake, "test")
	// Producer but no creation route: both create capabilities stay
	// unannounced (announcing would fail Validate and mislead).
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, CreateProducer: agentTailFakeCreateProducer{}})
	for _, name := range []string{AgentCreateModelCapability, AgentExtCreateOperationCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without a create route", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The creation lane lands its route; the same attach (idempotent
	// re-call, as the coordinator would wire it) then announces both.
	router.AddRoutes([]Route{{
		Method: "POST", Pattern: AgentTailCreateRoute, Capability: AgentCreateModelCapability,
		Handler: func(_ context.Context, _ Request) (Result, error) { return Result{Status: 201}, nil },
	}})
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, CreateProducer: agentTailFakeCreateProducer{}})
	for _, name := range []string{AgentCreateModelCapability, AgentExtCreateOperationCapability} {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s not announced with producer + route", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- extras producer gates (publish/install/hermes) ---------------------------

func TestAgentTailExtrasProducerGates(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	fake := newFakeStore()
	router := NewRouter(fake, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	deps := AgentTailDeps{
		Store: fake, Extras: svc,
		Publisher: agentExtFakePublisher{}, HermesCreator: agentTailFakeHermesCreator{},
		Installer: agentTailFakeInstaller{},
	}
	router.WithAgentTailCapabilities(deps)
	if !capabilityAnnounced(router, "agent-publish-v1") {
		t.Fatal("agent-publish-v1 not announced with publisher+source")
	}
	if !capabilityAnnounced(router, AgentTailHermesCapability) {
		t.Fatal("hermes-import-v1 not announced with a creator")
	}
	if capabilityAnnounced(router, "agent-install-v1") {
		t.Fatal("agent-install-v1 announced with the marketplace gate closed")
	}
	// Opening the Bun gate (both services) plus the installer
	// announces install; the producer injection is idempotent.
	svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
	router.WithAgentTailCapabilities(deps)
	if !capabilityAnnounced(router, "agent-install-v1") {
		t.Fatal("agent-install-v1 not announced with gate open + installer")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/install-marketplace",
		`{"listingId":"l1","timezone":"UTC","receiptId":"3f8a1d2e-9b4c-4e5f-8a6b-1c2d3e4f5a6b"}`)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "mkt-agent") {
		t.Fatalf("install-marketplace = %d %s, want 200 with the installed agent", res.Status, agentExtBodyJSON(t, res))
	}
}

// --- handler upgrades (retry / update / usage-limit) ---------------------------

func TestAgentTailRetryUpgrade(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(fake, "test")
	router.WithTurnRetry(fake, nil)
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn", `{"turnId":"t1"}`); res.Status != 400 {
		t.Fatalf("pre-upgrade retry = %d, want honest 400", res.Status)
	}
	driver := &agentExtFakeRetryDriver{}
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, Retry: driver})
	if !capabilityAnnounced(router, TurnRetryCapability) {
		t.Fatal("agent-turn-retry-v1 not announced after upgrade")
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/retry-turn", `{"turnId":"t1"}`); res.Status != 204 {
		t.Fatalf("retry after upgrade = %d, want 204", res.Status)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentTailUpdateUpgrade(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(fake, "test")
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, MarketplaceUpdater: agentTailFakeMarketplaceUpdater{}})
	if !capabilityAnnounced(router, AgentUpdateCapability) {
		t.Fatal("agent-update-v1 not announced with an updater")
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/update-marketplace",
		`{"agentId":"a1","listingId":"l1","timezone":"UTC"}`)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "Renamed a1") {
		t.Fatalf("update-marketplace = %d %s, want 200 with the new name", res.Status, agentExtBodyJSON(t, res))
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentTailUsageLimitUpgrade(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	// Production order: routes on seams only (honest empty / 400),
	// then this attach swaps in the switcher.
	router.WithAgentUsageLimit(AgentUsageLimitDeps{Store: sqlStore})
	if capabilityAnnounced(router, AgentUsageLimitCapability) {
		t.Fatal("agent-usage-limit-v1 announced without a switcher")
	}
	switcher := &fakeUsageSwitcher{}
	router.WithAgentTailCapabilities(AgentTailDeps{
		Store: sqlStore, UsageSwitcher: switcher,
		UsageSnapshot: func(context.Context) (AgentUsageLimitSnapshot, error) {
			return AgentUsageLimitSnapshot{}, nil
		},
	})
	if !capabilityAnnounced(router, AgentUsageLimitCapability) {
		t.Fatal("agent-usage-limit-v1 not announced with a switcher")
	}
	res := dispatchJSON(t, router, "POST", "/v1/agent-usage-limit/switch",
		`{"agentId":"a1","provider":"opencode","model":"m1","reasoningEffort":"high"}`)
	if res.Status != 200 {
		t.Fatalf("switch = %d (%v), want 200", res.Status, res.Body)
	}
	if len(switcher.calls) != 1 {
		t.Fatalf("switcher calls = %d, want 1", len(switcher.calls))
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- event-only seams -----------------------------------------------------------

func TestAgentTailEventOnlySeams(t *testing.T) {
	fake := newFakeStore()
	router := NewRouter(fake, "test")
	router.WithAgentTailCapabilities(AgentTailDeps{
		Store:                  fake,
		TurnProgressEmitter:    func(AnalyticsExtTurnProgressEvent) {},
		RuntimeSnapshotEmitter: func() {},
		ErrorLinkSource:        func() (string, bool) { return "", false },
	})
	for _, name := range []string{
		AgentActivityCapability, AgentExtBackgroundWorkCapability,
		AgentExtPlanStepsCapability, AgentExtErrorLinkCapability,
	} {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s not announced with its emitter wired", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The pure projections these capabilities gate still behave
	// (already covered by agent_ext_test; spot-check the seam type).
	ev := AnalyticsExtNewTurnProgress("a1", "th1", "t1", "working", true, nil, "", nil)
	if ev.Type != "turn-progress" || ev.Running == nil || !*ev.Running {
		t.Fatalf("turn-progress event = %+v", ev)
	}
}

func TestAgentTailWelcomeGate(t *testing.T) {
	fake := newFakeStore()
	router := NewRouter(fake, "test")
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake})
	if capabilityAnnounced(router, AgentWelcomeCapability) {
		t.Fatal("agent-welcome-v1 announced without a driver")
	}
	src := &welcomeNamingFakeSource{}
	router.WithAgentTailCapabilities(AgentTailDeps{Store: fake, WelcomeDriver: src})
	if !capabilityAnnounced(router, AgentWelcomeCapability) {
		t.Fatal("agent-welcome-v1 not announced with a welcome driver")
	}
	if !capabilityAnnounced(router, QueueWelcomeCapability) {
		t.Fatal("queue-welcome-v1 side projection not announced with the driver")
	}
}

// --- agent-analytics gate ---------------------------------------------------------

func TestAgentTailAnalyticsGate(t *testing.T) {
	// Schema present (v15 fixture): WithAnalyticsExt announces, and
	// this attach re-decides the same ruling.
	sqlStore, db := analyticsExtFixture(t)
	analyticsExtSeedRows(t, db)
	router := NewRouter(sqlStore, "test")
	router.WithAnalyticsExt(sqlStore)
	router.WithAgentTailCapabilities(AgentTailDeps{Store: sqlStore})
	if !capabilityAnnounced(router, AgentAnalyticsCapability) {
		t.Fatal("agent-analytics not announced with route + schema + producer")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentTailAnalyticsGateWithoutSchema(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithAnalyticsExt(sqlStore)
	router.WithAgentTailCapabilities(AgentTailDeps{Store: sqlStore})
	if capabilityAnnounced(router, AgentAnalyticsCapability) {
		t.Fatal("agent-analytics announced without the v15 schema")
	}
}
