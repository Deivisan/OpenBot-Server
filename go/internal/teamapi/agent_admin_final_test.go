package teamapi

// Lane agent_admin_final hermetic tests: real SQLite in
// t.TempDir via the shared sqlStoreFixture schema, fake turn
// starter and fake profile model. Zero network, zero real
// userData, zero secrets.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

type agentAdminFinalStarter struct {
	calls []struct{ AgentID, ThreadID, Text string }
	err   error
}

func (s *agentAdminFinalStarter) start(_ context.Context, agentID, threadID, text string) error {
	s.calls = append(s.calls, struct{ AgentID, ThreadID, Text string }{agentID, threadID, text})
	return s.err
}

func agentAdminFinalAgentJSON(t *testing.T, store *SQLStore, agentID string) map[string]any {
	t.Helper()
	raw, found, err := store.Agent(context.Background(), agentID)
	if err != nil || !found {
		t.Fatalf("agent %s missing: found=%v err=%v", agentID, found, err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal agent %s: %v", agentID, err)
	}
	return parsed
}

func agentAdminFinalDraftJSON() string {
	return `{"name":"  Helper  ","title":"Assistant","description":" Helps a lot ","avatarSeed":"helper-1","avatarHue":100,"sectionId":null}`
}

// --- no producers: nothing announced, routes honest 400 --------------

func TestAgentAdminFinalNoProducersAnnounceNothing(t *testing.T) {
	router := NewRouter(nil, "test")
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced %v with no producers, want none", announced)
	}
	for _, name := range []string{TurnRetryCapability, AgentUsageLimitCapability, AgentDuplicationCapability, AgentProfileGenerationCapability, "agent-publish-v1"} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/retry-turn", member,
		json.RawMessage(`{"turnId":"t1"}`))
	if res.Status != 400 {
		t.Fatalf("retry without driver = %d (%v), want honest 400", res.Status, res.Body)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-usage-limit/switch", member,
		json.RawMessage(`{"agentId":"a1","provider":"opencode","model":"opencode/x","reasoningEffort":"high"}`))
	if res.Status != 400 {
		t.Fatalf("switch without switcher = %d (%v), want honest 400", res.Status, res.Body)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member,
		json.RawMessage(`{"prompt":"make a bot"}`))
	if res.Status != 400 {
		t.Fatalf("generate without model = %d (%v), want honest 400", res.Status, res.Body)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/duplicate", member,
		json.RawMessage(`{"operationId":"op-1"}`))
	if res.Status != 400 {
		t.Fatalf("duplicate without duplicator = %d (%v), want honest 400", res.Status, res.Body)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- usage-limit switcher: real write to agent_json + model column ---

func TestAgentAdminFinalUsageLimitSwitchReal(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{Store: sqlStore})
	if !strings.Contains(strings.Join(announced, ","), AgentUsageLimitCapability) {
		t.Fatalf("usage-limit not announced with store-backed switcher: %v", announced)
	}
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agent-usage-limit/list", member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("list = %d (%v), want 200", res.Status, res.Body)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-usage-limit/switch", member,
		json.RawMessage(`{"agentId":"a1","provider":"opencode","model":"opencode/zeta","reasoningEffort":"high"}`))
	if res.Status != 200 {
		t.Fatalf("switch = %d (%v), want 200", res.Status, res.Body)
	}
	agent := agentAdminFinalAgentJSON(t, sqlStore, "a1")
	if agent["model"] != "opencode/zeta" || agent["provider"] != "opencode" || agent["reasoningEffort"] != "high" {
		t.Fatalf("agent_json after switch = %v", agent)
	}
	if model, err := sqlStore.AgentModel(context.Background(), "a1"); err != nil || model != "opencode/zeta" {
		t.Fatalf("model column = %q err=%v, want opencode/zeta", model, err)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-usage-limit/switch", member,
		json.RawMessage(`{"agentId":"ghost","provider":"opencode","model":"opencode/zeta","reasoningEffort":"high"}`))
	if res.Status != 404 {
		t.Fatalf("switch ghost = %d (%v), want 404", res.Status, res.Body)
	}
}

// --- retry driver: failed-turn lookup + model override + re-run ------

func TestAgentAdminFinalRetryFailedTurn(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	// Failed turn: user prompt persisted, no completed assistant.
	if err := sqlStore.InsertMessage(ctx, "th1", "m-failed", "turn-failed", "user", "completed", "", "please retry me"); err != nil {
		t.Fatalf("insert failed user msg: %v", err)
	}
	// Completed turn: user + completed assistant.
	if err := sqlStore.InsertMessage(ctx, "th1", "m-done", "turn-done", "user", "completed", "", "already answered"); err != nil {
		t.Fatalf("insert done user msg: %v", err)
	}
	if err := sqlStore.InsertMessage(ctx, "th1", "m-done-a", "turn-done", "assistant", "completed", "", "the answer"); err != nil {
		t.Fatalf("insert done assistant msg: %v", err)
	}
	starter := &agentAdminFinalStarter{}
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, RetryStartTurn: starter.start,
	})
	if !strings.Contains(strings.Join(announced, ","), TurnRetryCapability) {
		t.Fatalf("retry not announced with driver: %v", announced)
	}
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(ctx, "POST", "/v1/agents/a1/retry-turn", member, json.RawMessage(`{"turnId":"turn-failed"}`))
	if res.Status != 204 {
		t.Fatalf("retry failed turn = %d (%v), want 204", res.Status, res.Body)
	}
	if len(starter.calls) != 1 || starter.calls[0].AgentID != "a1" || starter.calls[0].ThreadID != "th1" || starter.calls[0].Text != "please retry me" {
		t.Fatalf("starter calls = %+v", starter.calls)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/a1/retry-turn", member, json.RawMessage(`{"turnId":"turn-done"}`))
	if res.Status != 409 {
		t.Fatalf("retry completed turn = %d (%v), want honest 409", res.Status, res.Body)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/a1/retry-turn", member, json.RawMessage(`{"turnId":"turn-ghost"}`))
	if res.Status != 409 {
		t.Fatalf("retry unknown turn = %d (%v), want honest 409", res.Status, res.Body)
	}
	if len(starter.calls) != 1 {
		t.Fatalf("starter called for refused retries: %+v", starter.calls)
	}
	// Model form applies the override (effort preserved) and re-runs.
	if err := sqlStore.AgentAdminFinalSetModel(ctx, "a1", "opencode", "opencode/x", "high", nil); err != nil {
		t.Fatalf("seed set model: %v", err)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/a1/retry-turn/model", member,
		json.RawMessage(`{"turnId":"turn-failed","model":{"provider":"opencode","model":"opencode/y"}}`))
	if res.Status != 204 {
		t.Fatalf("retry/model = %d (%v), want 204", res.Status, res.Body)
	}
	agent := agentAdminFinalAgentJSON(t, sqlStore, "a1")
	if agent["model"] != "opencode/y" {
		t.Fatalf("model after retry/model = %v, want opencode/y", agent["model"])
	}
	if agent["reasoningEffort"] != "high" {
		t.Fatalf("effort after retry/model = %v, want preserved high", agent["reasoningEffort"])
	}
	if len(starter.calls) != 2 {
		t.Fatalf("starter calls after retry/model = %+v, want 2", starter.calls)
	}
}

// --- duplication: workspace copy + uniquified name + dedupe ----------

func TestAgentAdminFinalDuplicateWorkspaceCopy(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	srcWS := filepath.Join(agentsRoot, "src1")
	if err := os.MkdirAll(filepath.Join(srcWS, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "notes", "hello.txt"), []byte("hello duplicate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sqlStore.InsertCreatedAgent(ctx, AgentCreateRecord{
		ID: "src1", Name: "Rodin", Description: "sculptor",
		Provider: "opencode", Model: "opencode/x", ReasoningEffort: "low",
		AvatarSeed: "rodin-1", ThreadID: "openbot-thread-src1",
		WorkspacePath: srcWS, UpdatedAt: "2026-12-08T00:00:00Z",
	}); err != nil {
		t.Fatalf("insert source: %v", err)
	}
	svc, errs := extras.LoadService(t.TempDir())
	if len(errs) > 0 {
		t.Fatalf("LoadService: %v", errs)
	}
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, Extras: svc, AgentsRoot: agentsRoot,
	})
	if !strings.Contains(strings.Join(announced, ","), AgentDuplicationCapability) {
		t.Fatalf("duplication not announced with duplicator: %v", announced)
	}
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(ctx, "POST", "/v1/agents/src1/duplicate", member, json.RawMessage(`{"operationId":"op-dup-1"}`))
	if res.Status != 201 {
		t.Fatalf("duplicate = %d (%s), want 201", res.Status, agentExtBodyJSON(t, res))
	}
	var dupOut struct {
		Agent struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"agent"`
	}
	rawBody, _ := json.Marshal(res.Body)
	if err := json.Unmarshal(rawBody, &dupOut); err != nil {
		t.Fatalf("unmarshal duplicate result: %v", err)
	}
	// Roster holds a1 "Rodin" and src1 "Rodin": uniquified to copy.
	if dupOut.Agent.Name != "Rodin copy" {
		t.Fatalf("duplicate name = %q, want %q", dupOut.Agent.Name, "Rodin copy")
	}
	destWS := filepath.Join(agentsRoot, dupOut.Agent.ID)
	content, err := os.ReadFile(filepath.Join(destWS, "notes", "hello.txt"))
	if err != nil || string(content) != "hello duplicate" {
		t.Fatalf("copied workspace file = %q err=%v", content, err)
	}
	// The assign is the creation lane's unassigned placement: the
	// layout snapshot carries no assignment entry for a fresh
	// agent (the roster read paths surface it), so the layout
	// stays the empty snapshot rather than listing the new id.
	layoutJSON, _ := json.Marshal(svc.Layout.Layout())
	if strings.Contains(string(layoutJSON), dupOut.Agent.ID) {
		t.Fatalf("unassigned duplicate unexpectedly assigned in layout: %s", layoutJSON)
	}
	// Same operationId replays the same duplicate (no second copy).
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/src1/duplicate", member, json.RawMessage(`{"operationId":"op-dup-1"}`))
	if res.Status != 201 {
		t.Fatalf("duplicate replay = %d, want 201", res.Status)
	}
	rawBody, _ = json.Marshal(res.Body)
	var replay struct {
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rawBody, &replay); err != nil || replay.Agent.ID != dupOut.Agent.ID {
		t.Fatalf("replay agent = %+v err=%v, want same %s", replay, err, dupOut.Agent.ID)
	}
	// A fresh operation uniquifies further.
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/src1/duplicate", member, json.RawMessage(`{"operationId":"op-dup-2"}`))
	if res.Status != 201 {
		t.Fatalf("second duplicate = %d, want 201", res.Status)
	}
	rawBody, _ = json.Marshal(res.Body)
	var second struct {
		Agent struct {
			Name string `json:"name"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rawBody, &second); err != nil || second.Agent.Name != "Rodin copy 2" {
		t.Fatalf("second duplicate name = %q err=%v, want Rodin copy 2", second.Agent.Name, err)
	}
	// Missing source workspace: honest duplication failure.
	if err := sqlStore.InsertCreatedAgent(ctx, AgentCreateRecord{
		ID: "src2", Name: "Ghost", Description: "d",
		Provider: "opencode", Model: "opencode/x", ReasoningEffort: "low",
		AvatarSeed: "ghost-1", ThreadID: "openbot-thread-src2",
		WorkspacePath: filepath.Join(agentsRoot, "does-not-exist"), UpdatedAt: "2026-12-08T00:00:00Z",
	}); err != nil {
		t.Fatalf("insert ghost source: %v", err)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/src2/duplicate", member, json.RawMessage(`{"operationId":"op-dup-3"}`))
	if res.Status != 409 {
		t.Fatalf("duplicate without workspace = %d (%s), want 409", res.Status, agentExtBodyJSON(t, res))
	}
}

// --- profile generation: model seam, busy gate, strict decode --------

func TestAgentAdminFinalProfileGenerate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	model := func(_ context.Context, _, _ string) (string, error) {
		return "here you go:\n```json\n" + agentAdminFinalDraftJSON() + "\n```", nil
	}
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, ProfileModel: model, AgentsRoot: t.TempDir(),
	})
	if !strings.Contains(strings.Join(announced, ","), AgentProfileGenerationCapability) {
		t.Fatalf("profile-generation not announced with model+saver: %v", announced)
	}
	member := PeerContext{MemberID: "m1"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member,
		json.RawMessage(`{"prompt":"  make a helper bot  "}`))
	if res.Status != 200 {
		t.Fatalf("generate = %d (%s), want 200", res.Status, agentExtBodyJSON(t, res))
	}
	draft, ok := res.Body.(AgentAdminFinalProfileDraft)
	if !ok {
		t.Fatalf("generate body type %T, want draft", res.Body)
	}
	if draft.Name != "Helper" || draft.Description != "Helps a lot" || draft.AvatarHue == nil || *draft.AvatarHue != 100 {
		t.Fatalf("decoded draft = %+v (hue %v), want trimmed Helper/100", draft, draft.AvatarHue)
	}
	// Unknown agentId gates 404 before the model runs.
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member,
		json.RawMessage(`{"prompt":"x","agentId":"ghost"}`))
	if res.Status != 404 {
		t.Fatalf("generate ghost agent = %d (%v), want 404", res.Status, res.Body)
	}
	// Blank prompt is the Bun 400.
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member,
		json.RawMessage(`{"prompt":"   "}`))
	if res.Status != 400 {
		t.Fatalf("generate blank prompt = %d (%v), want 400", res.Status, res.Body)
	}
}

func TestAgentAdminFinalProfileGenerateBusyAndInvalid(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	model := func(_ context.Context, _, _ string) (string, error) {
		entered <- struct{}{}
		<-release
		return agentAdminFinalDraftJSON(), nil
	}
	router := NewRouter(sqlStore, "test")
	router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, ProfileModel: model, AgentsRoot: t.TempDir(),
	})
	member := PeerContext{MemberID: "m1"}
	done := make(chan Result, 1)
	go func() {
		done <- router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member, json.RawMessage(`{"prompt":"one"}`))
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("model never entered")
	}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member, json.RawMessage(`{"prompt":"two"}`))
	if res.Status != 409 {
		t.Fatalf("concurrent generate = %d (%v), want busy 409", res.Status, res.Body)
	}
	close(release)
	select {
	case first := <-done:
		if first.Status != 200 {
			t.Fatalf("first generate = %d (%v), want 200", first.Status, first.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first generate never finished")
	}
	// A non-draft model reply is the strict-decode 400.
	badRouter := NewRouter(sqlStore, "test")
	badRouter.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, AgentsRoot: t.TempDir(),
		ProfileModel: func(_ context.Context, _, _ string) (string, error) { return "no json here", nil },
	})
	res = badRouter.DispatchPeer(context.Background(), "POST", "/v1/agents/profile/generate", member, json.RawMessage(`{"prompt":"x"}`))
	if res.Status != 400 {
		t.Fatalf("generate invalid reply = %d (%v), want 400", res.Status, res.Body)
	}
}

// --- profile save: create + initial message, dedupe, update ----------

func TestAgentAdminFinalProfileSave(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	root := t.TempDir()
	svc, errs := extras.LoadService(t.TempDir())
	if len(errs) > 0 {
		t.Fatalf("LoadService: %v", errs)
	}
	starter := &agentAdminFinalStarter{}
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	model := func(_ context.Context, _, _ string) (string, error) {
		return agentAdminFinalDraftJSON(), nil
	}
	router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Store: sqlStore, Extras: svc, AgentsRoot: filepath.Join(root, "agents"),
		ProfileModel: model, RetryStartTurn: starter.start,
	})
	member := PeerContext{MemberID: "m1"}
	draft := `"draft":{"name":"Helper","title":"Assistant","description":"Helps a lot","avatarSeed":"helper-1","avatarHue":100,"sectionId":null}`
	createBody := json.RawMessage(`{"operationId":"11111111-1111-4111-8111-111111111111",` + draft + `,"initialMessage":"hi there"}`)
	res := router.DispatchPeer(ctx, "POST", "/v1/agents/profile/save", member, createBody)
	if res.Status != 201 {
		t.Fatalf("save create = %d (%s), want 201", res.Status, agentExtBodyJSON(t, res))
	}
	var saved struct {
		Agent struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Title string `json:"title"`
		} `json:"agent"`
	}
	rawBody, _ := json.Marshal(res.Body)
	if err := json.Unmarshal(rawBody, &saved); err != nil || saved.Agent.ID == "" || saved.Agent.Name != "Helper" {
		t.Fatalf("saved agent = %+v err=%v", saved, err)
	}
	if len(starter.calls) != 1 || starter.calls[0].Text != "hi there" || starter.calls[0].AgentID != saved.Agent.ID {
		t.Fatalf("initial delivery = %+v, want one hi-there to %s", starter.calls, saved.Agent.ID)
	}
	// Replay of the same operationId returns the same agent, no
	// second delivery.
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/profile/save", member, createBody)
	if res.Status != 200 {
		t.Fatalf("save replay = %d, want 200", res.Status)
	}
	rawBody, _ = json.Marshal(res.Body)
	var replayed struct {
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rawBody, &replayed); err != nil || replayed.Agent.ID != saved.Agent.ID {
		t.Fatalf("replay = %+v err=%v, want %s", replayed, err, saved.Agent.ID)
	}
	if len(starter.calls) != 1 {
		t.Fatalf("starter calls after replay = %+v, want still 1", starter.calls)
	}
	// Update path with agentId.
	updateBody := json.RawMessage(`{"operationId":"22222222-2222-4222-8222-222222222222","agentId":"` + saved.Agent.ID + `",` +
		`"draft":{"name":"Renamed","title":"T","description":"New desc","avatarSeed":"helper-2","avatarHue":null,"sectionId":null}}`)
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/profile/save", member, updateBody)
	if res.Status != 200 {
		t.Fatalf("save update = %d (%s), want 200", res.Status, agentExtBodyJSON(t, res))
	}
	agent := agentAdminFinalAgentJSON(t, sqlStore, saved.Agent.ID)
	if agent["name"] != "Renamed" || agent["description"] != "New desc" || agent["avatarSeed"] != "helper-2" {
		t.Fatalf("updated agent = %v", agent)
	}
	// Create without an initial message is the Bun 400; a
	// non-uuid operationId is too.
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/profile/save", member,
		json.RawMessage(`{"operationId":"33333333-3333-4333-8333-333333333333",`+draft+`}`))
	if res.Status != 400 {
		t.Fatalf("save without initial message = %d (%v), want 400", res.Status, res.Body)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/agents/profile/save", member,
		json.RawMessage(`{"operationId":"not-a-uuid",`+draft+`,"initialMessage":"hi"}`))
	if res.Status != 400 {
		t.Fatalf("save bad operationId = %d (%v), want 400", res.Status, res.Body)
	}
}

// --- publish: gated without remote funcs, announced+served with ------

func TestAgentAdminFinalPublishGate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	svc, errs := extras.LoadService(t.TempDir())
	if len(errs) > 0 {
		t.Fatalf("LoadService: %v", errs)
	}
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Rodin"}, true
	}
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	announced := router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{Extras: svc})
	if strings.Contains(strings.Join(announced, ","), "agent-publish-v1") || capabilityAnnounced(router, "agent-publish-v1") {
		t.Fatalf("publish announced without remote funcs: %v", announced)
	}
	pub := func(agentID, _ string) (extras.TemplatePublication, error) {
		return extras.TemplatePublication{
			TemplateID: "tpl-1", ShareURL: "https://example.invalid/tpl-1",
			PublishedAt: "2026-01-01T00:00:00Z",
		}, nil
	}
	unpub := func(string) error { return nil }
	announced = router.WithAgentAdminFinalCapabilities(AgentAdminFinalDeps{
		Extras: svc, RemotePublish: pub, RemoteUnpublish: unpub,
	})
	if !strings.Contains(strings.Join(announced, ","), "agent-publish-v1") {
		t.Fatalf("publish not announced with remote funcs: %v", announced)
	}
	member := PeerContext{MemberID: "m1", Role: "admin"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/admin/agents/template-publish", member,
		json.RawMessage(`{"agentId":"a1","card":null}`))
	if res.Status != 200 {
		t.Fatalf("template-publish = %d (%s), want 200", res.Status, agentExtBodyJSON(t, res))
	}
	publication, ok := res.Body.(extras.TemplatePublication)
	if !ok || publication.TemplateID != "tpl-1" {
		t.Fatalf("publication = %+v, want tpl-1", res.Body)
	}
}
