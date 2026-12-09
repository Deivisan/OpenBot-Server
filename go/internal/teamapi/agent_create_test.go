package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Lane agent_create hermetic tests: real SQLite in t.TempDir via
// the shared sqlStoreFixture schema, fake welcome driver and fake
// initial-message sender. Zero network, zero real userData.

type fakeAgentCreateWelcome struct {
	calls []struct{ AgentID, Text string }
	err   error
}

func (f *fakeAgentCreateWelcome) DeliverWelcome(ctx context.Context, agentID, text string) (string, bool, error) {
	f.calls = append(f.calls, struct{ AgentID, Text string }{agentID, text})
	if f.err != nil {
		return "", false, f.err
	}
	return "turn-welcome-1", false, nil
}

func (f *fakeAgentCreateWelcome) SkipWelcome(agentID string) bool { return false }

const agentCreateTestOperationID = "123e4567-e89b-42d3-a456-426614174000"

func agentCreateBody(overrides map[string]any) json.RawMessage {
	body := map[string]any{
		"name":           "  Ada  ",
		"description":    "  writes tests ",
		"avatarSeed":     "ada-1",
		"avatarHue":      nil,
		"initialMessage": "  hello Ada ",
	}
	for k, v := range overrides {
		if v == nil {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	return raw
}

func agentCreatePeer(caps ...string) PeerContext {
	return PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: caps}
}

func agentCreateDecodeBody(t *testing.T, res Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode result body %s: %v", raw, err)
	}
	return decoded
}

func TestAgentCreateWelcomeFlow(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	welcome := &fakeAgentCreateWelcome{}
	var created []string
	router := NewRouter(store, "test")
	announced := router.WithAgentCreateCapabilities(AgentCreateDeps{
		Store:      store,
		Welcome:    welcome,
		AgentsRoot: t.TempDir(),
		OnCreated:  func(ctx context.Context, agentID string) { created = append(created, agentID) },
	})
	for _, want := range []string{AgentCreateModelCapability, AgentExtCreateOperationCapability, AgentWelcomeCapability, QueueWelcomeCapability} {
		found := false
		for _, name := range announced {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("WithAgentCreateCapabilities announced %v, want %s included", announced, want)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after announce: %v", err)
	}

	body := agentCreateBody(map[string]any{
		"provider":        "opencode",
		"model":           "opencode/big-pickle",
		"reasoningEffort": "medium",
		"operationId":     agentCreateTestOperationID,
	})
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), body)
	if res.Status != httpStatusCreated {
		t.Fatalf("POST /v1/agents status = %d, want 201 (body %v)", res.Status, res.Body)
	}
	summary := agentCreateDecodeBody(t, res)
	id, _ := summary["id"].(string)
	if !strings.HasPrefix(id, "agent-") {
		t.Fatalf("summary id = %q, want agent-<uuid>", id)
	}
	if summary["name"] != "Ada" || summary["description"] != "writes tests" {
		t.Fatalf("summary name/description not trimmed: %v / %v", summary["name"], summary["description"])
	}
	if summary["provider"] != "opencode" || summary["model"] != "opencode/big-pickle" || summary["reasoningEffort"] != "medium" {
		t.Fatalf("summary model triple wrong: %v", summary)
	}
	if summary["threadId"] != "openbot-thread-"+id {
		t.Fatalf("summary threadId = %v, want stable thread id", summary["threadId"])
	}
	if summary["preview"] != "No messages yet" || summary["avatarHue"] != nil || summary["avatarSeed"] != "ada-1" {
		t.Fatalf("summary preview/avatar wrong: %v", summary)
	}
	if summary["access"] != "full" || summary["notifications"] != true || summary["title"] != "" {
		t.Fatalf("summary defaults wrong: %v", summary)
	}
	// Welcome delivered once with the trimmed initial message.
	if len(welcome.calls) != 1 || welcome.calls[0].AgentID != id || welcome.calls[0].Text != "hello Ada" {
		t.Fatalf("welcome calls = %+v, want one trimmed delivery for %s", welcome.calls, id)
	}
	if len(created) != 1 || created[0] != id {
		t.Fatalf("OnCreated calls = %v, want [%s]", created, id)
	}
	// Persisted: roster read + newest-first ordering.
	raw, found, err := store.Agent(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("store.Agent(%s): found=%v err=%v", id, found, err)
	}
	if !strings.Contains(string(raw), `"model":"opencode/big-pickle"`) {
		t.Fatalf("persisted agent_json = %s", raw)
	}
	agents, err := store.ListAgents(context.Background())
	if err != nil || len(agents) != 2 {
		t.Fatalf("ListAgents: %v len=%d, want 2", err, len(agents))
	}
	var first map[string]any
	_ = json.Unmarshal(agents[0], &first)
	if first["id"] != id {
		t.Fatalf("newest agent must sort first (Bun unshift): first id = %v", first["id"])
	}
	// The read route serves the created agent.
	res = router.Dispatch(context.Background(), "GET", "/v1/agents/"+id, nil)
	if res.Status != 200 {
		t.Fatalf("GET created agent status = %d, want 200", res.Status)
	}
}

// httpStatusCreated mirrors net/http.StatusCreated without importing
// net/http in every helper spot.
const httpStatusCreated = 201

func TestAgentCreateDecodeErrors(t *testing.T) {
	tests := []struct {
		name string
		body json.RawMessage
	}{
		{"not json", json.RawMessage("{")},
		{"missing avatarHue", agentCreateBody(map[string]any{"avatarHue": nil})},
		{"bad avatarSeed", agentCreateBody(map[string]any{"avatarSeed": "Ada_1"})},
		{"avatarHue not a hue", agentCreateBody(map[string]any{"avatarHue": 42})},
		{"blank name", agentCreateBody(map[string]any{"name": "   "})},
		{"long description", agentCreateBody(map[string]any{"description": strings.Repeat("x", 2001)})},
		{"blank initial", agentCreateBody(map[string]any{"initialMessage": " "})},
		{"bad provider", agentCreateBody(map[string]any{"provider": "nope"})},
		{"null provider", json.RawMessage(`{"name":"A","description":"","avatarSeed":"a1","avatarHue":null,"initialMessage":"hi","provider":null}`)},
		{"bad model", agentCreateBody(map[string]any{"model": "has space"})},
		{"bad effort", agentCreateBody(map[string]any{"reasoningEffort": "turbo"})},
		{"bad operationId", agentCreateBody(map[string]any{"operationId": "not-a-uuid"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := sqlStoreFixture(t)
			router := NewRouter(store, "test")
			router.WithAgentCreateCapabilities(AgentCreateDeps{Store: store, Welcome: &fakeAgentCreateWelcome{}})
			res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), tt.body)
			if res.Status != 400 {
				t.Fatalf("status = %d, want 400 (body %v)", res.Status, res.Body)
			}
			agents, err := store.ListAgents(context.Background())
			if err != nil || len(agents) != 1 {
				t.Fatalf("ListAgents after refused create: len=%d err=%v, want the fixture agent only", len(agents), err)
			}
		})
	}
}

func TestAgentCreateOperationDedupe(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	welcome := &fakeAgentCreateWelcome{}
	router := NewRouter(store, "test")
	router.WithAgentCreateCapabilities(AgentCreateDeps{Store: store, Welcome: welcome})
	body := agentCreateBody(map[string]any{"operationId": agentCreateTestOperationID})

	first := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), body)
	if first.Status != 201 {
		t.Fatalf("first create status = %d", first.Status)
	}
	firstID, _ := agentCreateDecodeBody(t, first)["id"].(string)

	second := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), body)
	if second.Status != 201 {
		t.Fatalf("replay create status = %d", second.Status)
	}
	if got, _ := agentCreateDecodeBody(t, second)["id"].(string); got != firstID {
		t.Fatalf("replay id = %q, want committed %q", got, firstID)
	}
	if len(welcome.calls) != 1 {
		t.Fatalf("welcome calls = %d, want 1 (replay must not re-deliver)", len(welcome.calls))
	}
	agents, err := store.ListAgents(context.Background())
	if err != nil || len(agents) != 2 {
		t.Fatalf("ListAgents: len=%d err=%v, want fixture + one created", len(agents), err)
	}

	// The dedupe key is sender-scoped (Bun agentCreateKey): another
	// member with the same operationId owns a fresh creation.
	other := agentCreatePeer(AgentWelcomeCapability)
	other.MemberID = "m2"
	third := router.DispatchPeer(context.Background(), "POST", "/v1/agents", other, body)
	if third.Status != 201 {
		t.Fatalf("other-member create status = %d", third.Status)
	}
	if got, _ := agentCreateDecodeBody(t, third)["id"].(string); got == firstID {
		t.Fatalf("other member replayed %q, want a fresh agent", got)
	}
}

// blockingAgentCreateStore delays the insert so a concurrent
// duplicate provably waits on the operation owner.
type blockingAgentCreateStore struct {
	AgentCreateStore
	entered chan struct{}
	release chan struct{}
	once    chan struct{}
}

func (b *blockingAgentCreateStore) InsertCreatedAgent(ctx context.Context, rec AgentCreateRecord) error {
	select {
	case <-b.once:
	default:
		close(b.once)
		close(b.entered)
	}
	<-b.release
	return b.AgentCreateStore.InsertCreatedAgent(ctx, rec)
}

func TestAgentCreateConcurrentDuplicateWaits(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	welcome := &fakeAgentCreateWelcome{}
	blocking := &blockingAgentCreateStore{
		AgentCreateStore: store,
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
		once:             make(chan struct{}),
	}
	router := NewRouter(store, "test")
	router.WithAgentCreateCapabilities(AgentCreateDeps{Store: blocking, Welcome: welcome})
	body := agentCreateBody(map[string]any{"operationId": agentCreateTestOperationID})

	done := make(chan Result, 1)
	go func() {
		done <- router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), body)
	}()
	<-blocking.entered // owner is inside the insert

	secondDone := make(chan Result, 1)
	go func() {
		secondDone <- router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), body)
	}()
	// Give the duplicate a moment to reach Wait, then release.
	time.Sleep(50 * time.Millisecond)
	close(blocking.release)

	first := <-done
	second := <-secondDone
	if first.Status != 201 || second.Status != 201 {
		t.Fatalf("statuses = %d/%d, want 201/201", first.Status, second.Status)
	}
	firstID, _ := agentCreateDecodeBody(t, first)["id"].(string)
	secondID, _ := agentCreateDecodeBody(t, second)["id"].(string)
	if firstID == "" || firstID != secondID {
		t.Fatalf("concurrent ids = %q/%q, want the same created agent", firstID, secondID)
	}
	if len(welcome.calls) != 1 {
		t.Fatalf("welcome calls = %d, want 1", len(welcome.calls))
	}
}

func TestAgentCreateWithoutWelcomeClaimUsesSendInitial(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	welcome := &fakeAgentCreateWelcome{}
	var sent []string
	router := NewRouter(store, "test")
	router.WithAgentCreateCapabilities(AgentCreateDeps{
		Store:   store,
		Welcome: welcome,
		SendInitial: func(ctx context.Context, agentID, text string) error {
			sent = append(sent, agentID+"|"+text)
			return nil
		},
	})
	// Empty (non-nil) claims list: the peer did NOT claim
	// agent-welcome-v1, so the initial message rides the normal
	// sender, never the welcome driver.
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: []string{}}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", peer, agentCreateBody(nil))
	if res.Status != 201 {
		t.Fatalf("status = %d, want 201", res.Status)
	}
	id, _ := agentCreateDecodeBody(t, res)["id"].(string)
	if len(welcome.calls) != 0 {
		t.Fatalf("welcome calls = %d, want 0 without the claim", len(welcome.calls))
	}
	if len(sent) != 1 || sent[0] != id+"|hello Ada" {
		t.Fatalf("SendInitial calls = %v, want the trimmed initial message for %s", sent, id)
	}
}

func TestAgentCreateNotAnnouncedWithoutWelcome(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	router := NewRouter(store, "test")
	announced := router.WithAgentCreateCapabilities(AgentCreateDeps{Store: store})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a welcome driver", announced)
	}
	for _, name := range router.Capabilities() {
		if name == AgentWelcomeCapability || name == QueueWelcomeCapability || name == AgentCreateModelCapability || name == AgentExtCreateOperationCapability {
			t.Fatalf("capability %s announced without the full producer chain", name)
		}
	}
	// The route still serves creation honestly (create-only: no
	// sender wired, the initial message is undelivered).
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 201 {
		t.Fatalf("status = %d, want 201 (route serves, capabilities stay off)", res.Status)
	}
}

func TestAgentCreateWithoutStoreHonest400(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	router := NewRouter(store, "test")
	announced := router.WithAgentCreateCapabilities(AgentCreateDeps{Welcome: &fakeAgentCreateWelcome{}})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a store", announced)
	}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 400 {
		t.Fatalf("status = %d, want the honest 400 unsupported", res.Status)
	}
}

func TestAgentCreateWelcomeFailureRollsBack(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	root := t.TempDir()
	welcome := &fakeAgentCreateWelcome{err: errors.New("boom")}
	var created []string
	router := NewRouter(store, "test")
	router.WithAgentCreateCapabilities(AgentCreateDeps{
		Store:      store,
		Welcome:    welcome,
		AgentsRoot: root,
		OnCreated:  func(ctx context.Context, agentID string) { created = append(created, agentID) },
	})
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 500 {
		t.Fatalf("status = %d, want 500 on welcome failure (body %v)", res.Status, res.Body)
	}
	agents, err := store.ListAgents(context.Background())
	if err != nil || len(agents) != 1 {
		t.Fatalf("ListAgents after rollback: len=%d err=%v, want the fixture agent only", len(agents), err)
	}
	if len(created) != 1 {
		t.Fatalf("OnCreated (agents-changed) calls = %v, want one rollback broadcast", created)
	}
	entries, err := os.ReadDir(filepath.Join(root, created[0]))
	if err == nil && len(entries) > 0 {
		t.Fatalf("workspace dir not rolled back: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(root, created[0])); !os.IsNotExist(err) {
		t.Fatalf("workspace dir still exists after rollback (stat err=%v)", err)
	}
}

func TestAgentCreateModelDefaults(t *testing.T) {
	tests := []struct {
		name         string
		overrides    map[string]any
		defaults     AgentCreateDefaults
		wantProvider string
		wantModel    string
		wantEffort   string
	}{
		{
			name:         "descriptor default for lone provider",
			overrides:    map[string]any{"provider": "claude"},
			wantProvider: "claude",
			wantModel:    "claude-haiku-5-5",
			wantEffort:   "low",
		},
		{
			name:         "coordinator default model",
			overrides:    map[string]any{},
			defaults:     AgentCreateDefaults{Model: "custom/model-1"},
			wantProvider: "opencode",
			wantModel:    "custom/model-1",
			wantEffort:   "low",
		},
		{
			name:         "bare defaults",
			overrides:    map[string]any{},
			wantProvider: "opencode",
			wantModel:    "opencode/big-pickle",
			wantEffort:   "low",
		},
		{
			name:         "explicit triple wins",
			overrides:    map[string]any{"provider": "deepseek", "model": "deepseek-v4-flash", "reasoningEffort": "high"},
			defaults:     AgentCreateDefaults{Model: "custom/model-1", ReasoningEffort: "max"},
			wantProvider: "deepseek",
			wantModel:    "deepseek-v4-flash",
			wantEffort:   "high",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := sqlStoreFixture(t)
			router := NewRouter(store, "test")
			router.WithAgentCreateCapabilities(AgentCreateDeps{
				Store: store, Welcome: &fakeAgentCreateWelcome{}, Defaults: tt.defaults,
			})
			res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(tt.overrides))
			if res.Status != 201 {
				t.Fatalf("status = %d, want 201 (body %v)", res.Status, res.Body)
			}
			summary := agentCreateDecodeBody(t, res)
			if summary["provider"] != tt.wantProvider || summary["model"] != tt.wantModel || summary["reasoningEffort"] != tt.wantEffort {
				t.Fatalf("provider/model/effort = %v/%v/%v, want %s/%s/%s",
					summary["provider"], summary["model"], summary["reasoningEffort"], tt.wantProvider, tt.wantModel, tt.wantEffort)
			}
		})
	}
}

func TestAgentCreateLayoutHookAndProducerAdapter(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	welcome := &fakeAgentCreateWelcome{}
	var layoutAssigned []string
	svc := NewAgentCreateService(AgentCreateDeps{
		Store:          store,
		Welcome:        welcome,
		OnLayoutAssign: func(agentID string) error { layoutAssigned = append(layoutAssigned, agentID); return nil },
	})
	// The AgentTailCreateProducer seam (agent_tail/agent_events gates).
	var producer AgentTailCreateProducer = svc
	id, err := producer.CreateAgent(context.Background(), AgentTailCreateAgentInput{
		RawBody: agentCreateBody(map[string]any{"operationId": agentCreateTestOperationID}),
	})
	if err != nil || id == "" {
		t.Fatalf("producer CreateAgent: id=%q err=%v", id, err)
	}
	if len(layoutAssigned) != 1 || layoutAssigned[0] != id {
		t.Fatalf("layout hook calls = %v, want [%s]", layoutAssigned, id)
	}
	if len(welcome.calls) != 1 || welcome.calls[0].AgentID != id {
		t.Fatalf("welcome calls = %+v, want one delivery for %s", welcome.calls, id)
	}
}

func TestAgentCreateLimit(t *testing.T) {
	store, db := sqlStoreFixture(t)
	ctx := context.Background()
	// Fill the roster to the 500 cap (the fixture already holds a1).
	for i := 0; i < 499; i++ {
		id := fmt.Sprintf("filler-%d", i)
		if _, err := db.Exec(ctx,
			`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
			 VALUES (?, '', 'opencode/big-pickle', '2026-12-09T00:00:00Z', ?, ?)`,
			id, fmt.Sprintf(`{"id":%q}`, id), i+2); err != nil {
			t.Fatalf("seed filler %s: %v", id, err)
		}
	}
	router := NewRouter(store, "test")
	router.WithAgentCreateCapabilities(AgentCreateDeps{Store: store, Welcome: &fakeAgentCreateWelcome{}})
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 409 {
		t.Fatalf("status = %d, want 409 at the roster cap (body %v)", res.Status, res.Body)
	}
}
