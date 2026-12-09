package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// Lane agent_create_attach hermetic tests: derivation of every
// AgentCreateDeps field from the injectable wiring deps, typed-nil
// guards, zero-value safety, and the attach order (after
// agent_tail) end to end over the SQLStore fixture. Zero network,
// TempDir only. Reuses agent_create_test.go helpers (fake welcome,
// body/peer builders, sqlStoreFixture).

// --- fakes -------------------------------------------------------

type agentCreateAttachFakeSender struct {
	calls []struct {
		AgentID, ThreadID, Text string
		Timeout                 time.Duration
	}
	err error
}

func (f *agentCreateAttachFakeSender) SendMessageToThread(_ context.Context, agentID, threadID, text string, timeout time.Duration) (string, string, string, error) {
	f.calls = append(f.calls, struct {
		AgentID, ThreadID, Text string
		Timeout                 time.Duration
	}{agentID, threadID, text, timeout})
	if f.err != nil {
		return "", "", "", f.err
	}
	return "turn-1", "completed", "ok", nil
}

type agentCreateAttachFakeResolver struct {
	threadID string
	err      error
	calls    []string
}

func (f *agentCreateAttachFakeResolver) RequireAgent(_ context.Context, agentID string) (string, error) {
	f.calls = append(f.calls, agentID)
	if f.err != nil {
		return "", f.err
	}
	return f.threadID, nil
}

// agentCreateAttachFakeStore implements AgentCreateStore AND
// RequireAgent (the resolver-fallback shape of *SQLStore).
type agentCreateAttachFakeStore struct {
	agentCreateAttachFakeResolver
	inserted []AgentCreateRecord
}

func (f *agentCreateAttachFakeStore) InsertCreatedAgent(_ context.Context, rec AgentCreateRecord) error {
	f.inserted = append(f.inserted, rec)
	return nil
}

func (f *agentCreateAttachFakeStore) DeleteCreatedAgent(_ context.Context, _, _ string) error {
	return nil
}

func (f *agentCreateAttachFakeStore) Agent(_ context.Context, _ string) (json.RawMessage, bool, error) {
	return json.RawMessage(`{"id":"a1"}`), true, nil
}

// agentCreateAttachFakeStoreNoResolver implements AgentCreateStore
// only (no RequireAgent), for the no-resolver derivation case.
type agentCreateAttachFakeStoreNoResolver struct{}

func (agentCreateAttachFakeStoreNoResolver) InsertCreatedAgent(_ context.Context, _ AgentCreateRecord) error {
	return nil
}

func (agentCreateAttachFakeStoreNoResolver) DeleteCreatedAgent(_ context.Context, _, _ string) error {
	return nil
}

func (agentCreateAttachFakeStoreNoResolver) Agent(_ context.Context, _ string) (json.RawMessage, bool, error) {
	return json.RawMessage(`{"id":"a1"}`), true, nil
}

// --- SendInitial derivation --------------------------------------

func TestAgentCreateAttachSendInitialDerivation(t *testing.T) {
	ctx := context.Background()

	t.Run("derived resolves thread then sends with zero timeout", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		resolver := &agentCreateAttachFakeResolver{threadID: "th-9"}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Sender: sender, ThreadResolver: resolver}).AgentCreateDeps()
		if deps.SendInitial == nil {
			t.Fatal("SendInitial = nil, want the derived closure")
		}
		if err := deps.SendInitial(ctx, "agent-1", "hello"); err != nil {
			t.Fatalf("derived SendInitial: %v", err)
		}
		if len(resolver.calls) != 1 || resolver.calls[0] != "agent-1" {
			t.Fatalf("resolver calls = %v, want [agent-1]", resolver.calls)
		}
		if len(sender.calls) != 1 || sender.calls[0].AgentID != "agent-1" || sender.calls[0].ThreadID != "th-9" || sender.calls[0].Text != "hello" || sender.calls[0].Timeout != 0 {
			t.Fatalf("sender calls = %+v, want agent-1/th-9/hello/0", sender.calls)
		}
	})

	t.Run("empty thread falls back to the agent id", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		resolver := &agentCreateAttachFakeResolver{threadID: ""}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Sender: sender, ThreadResolver: resolver}).AgentCreateDeps()
		if err := deps.SendInitial(ctx, "agent-2", "hi"); err != nil {
			t.Fatalf("derived SendInitial: %v", err)
		}
		if len(sender.calls) != 1 || sender.calls[0].ThreadID != "agent-2" {
			t.Fatalf("sender calls = %+v, want thread falling back to agent-2", sender.calls)
		}
	})

	t.Run("resolver error propagates and sender is not called", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		resolver := &agentCreateAttachFakeResolver{err: errors.New("boom")}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Sender: sender, ThreadResolver: resolver}).AgentCreateDeps()
		if err := deps.SendInitial(ctx, "agent-1", "hi"); err == nil {
			t.Fatal("derived SendInitial err = nil, want the resolver error")
		}
		if len(sender.calls) != 0 {
			t.Fatalf("sender calls = %+v, want none on resolver error", sender.calls)
		}
	})

	t.Run("sender error propagates", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{err: errors.New("send boom")}
		resolver := &agentCreateAttachFakeResolver{threadID: "th-1"}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Sender: sender, ThreadResolver: resolver}).AgentCreateDeps()
		if err := deps.SendInitial(ctx, "agent-1", "hi"); err == nil {
			t.Fatal("derived SendInitial err = nil, want the sender error")
		}
	})

	t.Run("explicit SendInitial wins over the derivation", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		var got []string
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			Sender:         sender,
			ThreadResolver: &agentCreateAttachFakeResolver{threadID: "th-1"},
			SendInitial: func(_ context.Context, agentID, text string) error {
				got = append(got, agentID+"|"+text)
				return nil
			},
		}).AgentCreateDeps()
		if err := deps.SendInitial(ctx, "agent-1", "hi"); err != nil {
			t.Fatalf("explicit SendInitial: %v", err)
		}
		if len(got) != 1 || len(sender.calls) != 0 {
			t.Fatalf("explicit calls = %v, sender calls = %+v, want explicit only", got, sender.calls)
		}
	})

	t.Run("store implementing RequireAgent is the fallback resolver", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		store := &agentCreateAttachFakeStore{}
		store.threadID = "th-store"
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Store: store, Sender: sender}).AgentCreateDeps()
		if deps.SendInitial == nil {
			t.Fatal("SendInitial = nil, want derivation via the store resolver")
		}
		if err := deps.SendInitial(ctx, "agent-7", "hi"); err != nil {
			t.Fatalf("derived SendInitial: %v", err)
		}
		if len(sender.calls) != 1 || sender.calls[0].ThreadID != "th-store" {
			t.Fatalf("sender calls = %+v, want thread from the store resolver", sender.calls)
		}
	})

	t.Run("explicit resolver wins over the store fallback", func(t *testing.T) {
		sender := &agentCreateAttachFakeSender{}
		store := &agentCreateAttachFakeStore{}
		store.threadID = "th-store"
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			Store: store, Sender: sender,
			ThreadResolver: &agentCreateAttachFakeResolver{threadID: "th-explicit"},
		}).AgentCreateDeps()
		if err := deps.SendInitial(ctx, "agent-7", "hi"); err != nil {
			t.Fatalf("derived SendInitial: %v", err)
		}
		if len(sender.calls) != 1 || sender.calls[0].ThreadID != "th-explicit" {
			t.Fatalf("sender calls = %+v, want the explicit resolver thread", sender.calls)
		}
	})

	t.Run("no sender or no resolver means no SendInitial", func(t *testing.T) {
		noSender := NewAgentCreateWiring(AgentCreateAttachDeps{
			ThreadResolver: &agentCreateAttachFakeResolver{threadID: "th-1"},
		}).AgentCreateDeps()
		if noSender.SendInitial != nil {
			t.Fatal("SendInitial derived without a sender, want nil (create-only gap)")
		}
		noResolver := NewAgentCreateWiring(AgentCreateAttachDeps{
			Store:  agentCreateAttachFakeStoreNoResolver{},
			Sender: &agentCreateAttachFakeSender{},
		}).AgentCreateDeps()
		if noResolver.SendInitial != nil {
			t.Fatal("SendInitial derived without any resolver, want nil")
		}
	})
}

// --- AgentsRoot / OnCreated derivation ---------------------------

func TestAgentCreateAttachAgentsRootDerivation(t *testing.T) {
	tests := []struct {
		name string
		deps AgentCreateAttachDeps
		want string
	}{
		{"explicit root wins", AgentCreateAttachDeps{AgentsRoot: "/x/y", UserData: "/u"}, "/x/y"},
		{"userData derivation", AgentCreateAttachDeps{UserData: "/u"}, filepath.Join("/u", "agents")},
		{"empty", AgentCreateAttachDeps{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewAgentCreateWiring(tt.deps).AgentCreateDeps().AgentsRoot
			if got != tt.want {
				t.Fatalf("AgentsRoot = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAgentCreateAttachOnCreatedDerivation(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit OnCreated wins", func(t *testing.T) {
		var explicit, changed int
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			OnCreated:       func(context.Context, string) { explicit++ },
			OnAgentsChanged: func() { changed++ },
			Extras:          &extras.Service{OnAgentsChanged: func() { changed++ }},
		}).AgentCreateDeps()
		if deps.OnCreated == nil {
			t.Fatal("OnCreated = nil, want the explicit hook")
		}
		deps.OnCreated(ctx, "agent-1")
		if explicit != 1 || changed != 0 {
			t.Fatalf("explicit=%d changed=%d, want 1/0", explicit, changed)
		}
	})

	t.Run("OnAgentsChanged wraps into OnCreated", func(t *testing.T) {
		var changed int
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			OnAgentsChanged: func() { changed++ },
		}).AgentCreateDeps()
		if deps.OnCreated == nil {
			t.Fatal("OnCreated = nil, want the wrapped emitter")
		}
		deps.OnCreated(ctx, "agent-1")
		if changed != 1 {
			t.Fatalf("changed = %d, want 1", changed)
		}
	})

	t.Run("extras OnAgentsChanged is the fallback", func(t *testing.T) {
		var changed int
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			Extras: &extras.Service{OnAgentsChanged: func() { changed++ }},
		}).AgentCreateDeps()
		if deps.OnCreated == nil {
			t.Fatal("OnCreated = nil, want the extras fallback")
		}
		deps.OnCreated(ctx, "agent-1")
		if changed != 1 {
			t.Fatalf("changed = %d, want 1", changed)
		}
	})

	t.Run("none wired means nil hook", func(t *testing.T) {
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{}).AgentCreateDeps()
		if deps.OnCreated != nil {
			t.Fatal("OnCreated derived from nothing, want nil")
		}
	})
}

// --- OnLayoutAssign derivation -----------------------------------

func TestAgentCreateAttachLayoutDerivation(t *testing.T) {
	newLayout := func(t *testing.T) *extras.LayoutStore {
		t.Helper()
		layout, err := extras.LoadLayout(t.TempDir())
		if err != nil {
			t.Fatalf("LoadLayout: %v", err)
		}
		return layout
	}

	t.Run("explicit hook wins", func(t *testing.T) {
		var got []string
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			OnLayoutAssign: func(agentID string) error { got = append(got, agentID); return nil },
		}).AgentCreateDeps()
		if deps.OnLayoutAssign == nil {
			t.Fatal("OnLayoutAssign = nil, want the explicit hook")
		}
		if err := deps.OnLayoutAssign("agent-1"); err != nil || len(got) != 1 {
			t.Fatalf("explicit hook: err=%v calls=%v", err, got)
		}
	})

	t.Run("derived over extras unassigns a known agent to the initial placement", func(t *testing.T) {
		// The extras assign with an empty section is the
		// unassigned placement (AgentCreateLayoutAssigner): the
		// fresh agent lands in `unassigned` and surfaces through
		// roster normalization on the read paths, it is not
		// persisted in AgentAssignments. Seed a stale assignment
		// to prove the hook really runs the mutate.
		layout := newLayout(t)
		svc := &extras.Service{
			Layout:        layout,
			AgentExists:   func(id string) bool { return id == "agent-x" },
			KnownAgentIDs: []string{"agent-x"},
		}
		if _, err := layout.Mutate(extras.SidebarLayoutAction{Type: "create", Name: "Work", AgentID: "agent-x"}, svc.AgentExists, svc.KnownAgentIDs); err != nil {
			t.Fatalf("seed assignment: %v", err)
		}
		if _, assigned := layout.Layout().AgentAssignments["agent-x"]; !assigned {
			t.Fatal("seed assignment missing, cannot prove the hook cleared it")
		}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{Extras: svc}).AgentCreateDeps()
		if deps.OnLayoutAssign == nil {
			t.Fatal("OnLayoutAssign = nil, want the extras derivation")
		}
		if err := deps.OnLayoutAssign("agent-x"); err != nil {
			t.Fatalf("derived assign for a known agent: %v", err)
		}
		if section, assigned := layout.Layout().AgentAssignments["agent-x"]; assigned {
			t.Fatalf("agent-x still assigned to %q after the hook, want unassigned placement", section)
		}
		if err := deps.OnLayoutAssign("ghost"); err == nil {
			t.Fatal("derived assign for an unknown agent = nil error, want refusal")
		}
	})

	t.Run("explicit exists wins over extras", func(t *testing.T) {
		layout := newLayout(t)
		svc := &extras.Service{
			Layout:      layout,
			AgentExists: func(string) bool { return false },
		}
		deps := NewAgentCreateWiring(AgentCreateAttachDeps{
			Extras:      svc,
			AgentExists: func(id string) bool { return id == "agent-y" },
			KnownAgentIDs: func() []string {
				return []string{"agent-y"}
			},
		}).AgentCreateDeps()
		if deps.OnLayoutAssign == nil {
			t.Fatal("OnLayoutAssign = nil, want derivation with the explicit predicate")
		}
		if err := deps.OnLayoutAssign("agent-y"); err != nil {
			t.Fatalf("assign with explicit exists: %v", err)
		}
	})

	t.Run("no layout or no exists predicate means nil hook", func(t *testing.T) {
		noLayout := NewAgentCreateWiring(AgentCreateAttachDeps{
			Extras: &extras.Service{AgentExists: func(string) bool { return true }},
		}).AgentCreateDeps()
		if noLayout.OnLayoutAssign != nil {
			t.Fatal("OnLayoutAssign derived without a layout store, want nil")
		}
		noExists := NewAgentCreateWiring(AgentCreateAttachDeps{Extras: &extras.Service{Layout: newLayout(t)}}).AgentCreateDeps()
		if noExists.OnLayoutAssign != nil {
			t.Fatal("OnLayoutAssign derived without an exists predicate, want nil")
		}
	})
}

// --- Typed nils, passthrough, zero value -------------------------

func TestAgentCreateAttachTypedNilsAndPassthrough(t *testing.T) {
	registry := NewAgentExtCreateOperationRegistry()
	defaults := AgentCreateDefaults{Provider: "opencode", Model: "custom/model-1", ReasoningEffort: "high"}
	deps := NewAgentCreateWiring(AgentCreateAttachDeps{
		Store:    (*SQLStore)(nil),
		Welcome:  (*fakeAgentCreateWelcome)(nil),
		Sender:   (*agentCreateAttachFakeSender)(nil),
		Defaults: defaults,
		Registry: registry,
	}).AgentCreateDeps()
	if deps.Store != nil {
		t.Fatalf("derived Store = %#v, want plain nil (typed nil dropped)", deps.Store)
	}
	if deps.Welcome != nil {
		t.Fatalf("derived Welcome = %#v, want plain nil (typed nil dropped)", deps.Welcome)
	}
	if deps.SendInitial != nil {
		t.Fatal("SendInitial derived from a typed-nil sender, want nil")
	}
	if deps.Defaults != defaults {
		t.Fatalf("Defaults = %+v, want passthrough %+v", deps.Defaults, defaults)
	}
	if deps.Registry != registry {
		t.Fatal("Registry not passed through by pointer")
	}
}

func TestAgentCreateAttachZeroValue(t *testing.T) {
	deps := NewAgentCreateWiring(AgentCreateAttachDeps{}).AgentCreateDeps()
	if deps.Store != nil || deps.Welcome != nil || deps.SendInitial != nil || deps.OnLayoutAssign != nil || deps.OnCreated != nil || deps.AgentsRoot != "" {
		t.Fatalf("zero wiring derived %+v, want all-empty deps", deps)
	}
	var w AgentCreateWiring // struct zero value, no constructor
	if got := w.AgentCreateDeps(); got.Store != nil || got.Welcome != nil {
		t.Fatalf("struct zero value derived %+v, want empty", got)
	}
	if announced := w.Attach(nil); announced != nil {
		t.Fatalf("Attach(nil router) = %v, want nil", announced)
	}

	// Zero wiring on a real router: route registered (honest
	// 400 without a store), nothing announced, no panic.
	store, _ := sqlStoreFixture(t)
	router := NewRouter(store, "test")
	announced := NewAgentCreateWiring(AgentCreateAttachDeps{}).Attach(router)
	if len(announced) != 0 {
		t.Fatalf("zero wiring announced %v, want none", announced)
	}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 400 {
		t.Fatalf("POST /v1/agents with zero wiring status = %d, want the honest 400", res.Status)
	}
}

// --- Attach integration (order after agent_tail) -----------------

func TestAgentCreateAttachAfterAgentTail(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	ctx := context.Background()
	userData := t.TempDir()
	sender := &agentCreateAttachFakeSender{}
	welcome := &fakeAgentCreateWelcome{}
	var agentsChanged int

	layout, err := extras.LoadLayout(t.TempDir())
	if err != nil {
		t.Fatalf("LoadLayout: %v", err)
	}
	var existsCalls []string
	svc := &extras.Service{
		Layout: layout,
		AgentExists: func(id string) bool {
			existsCalls = append(existsCalls, id)
			_, found, err := store.Agent(context.Background(), id)
			return err == nil && found
		},
		KnownAgentIDs: []string{"a1"},
	}

	router := NewRouter(store, "test")
	// agent_tail first, without the creation producer (the daemon
	// shape today): it must NOT announce the create pair, because
	// no POST /v1/agents handler exists at its attach time.
	tailAnnounced := router.WithAgentTailCapabilities(AgentTailDeps{Store: store, Extras: svc})
	for _, name := range tailAnnounced {
		if name == AgentCreateModelCapability || name == AgentExtCreateOperationCapability {
			t.Fatalf("agent_tail announced %s before the creation route existed", name)
		}
	}

	// The wiring attach runs after agent_tail and makes the final
	// ruling: all four capabilities, store+welcome wired.
	wiring := NewAgentCreateWiring(AgentCreateAttachDeps{
		Store:           store,
		Welcome:         welcome,
		Sender:          sender,
		Extras:          svc,
		KnownAgentIDs:   func() []string { return []string{"a1"} },
		OnAgentsChanged: func() { agentsChanged++ },
		UserData:        userData,
	})
	announced := wiring.Attach(router)
	want := []string{AgentCreateModelCapability, AgentExtCreateOperationCapability, AgentWelcomeCapability, QueueWelcomeCapability}
	if len(announced) != len(want) {
		t.Fatalf("wiring announced %v, want %v", announced, want)
	}
	for _, name := range want {
		found := false
		for _, got := range announced {
			found = found || got == name
		}
		if !found {
			t.Fatalf("wiring announced %v, want %s included", announced, name)
		}
	}

	// No welcome claim: the derived SendInitial resolves the fresh
	// agent's thread through the store fallback resolver and
	// sends the trimmed initial message.
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: []string{}}
	res := router.DispatchPeer(ctx, "POST", "/v1/agents", peer, agentCreateBody(nil))
	if res.Status != 201 {
		t.Fatalf("create (no welcome claim) status = %d, want 201 (body %v)", res.Status, res.Body)
	}
	id, _ := agentCreateDecodeBody(t, res)["id"].(string)
	if len(welcome.calls) != 0 {
		t.Fatalf("welcome calls = %+v, want none without the claim", welcome.calls)
	}
	if len(sender.calls) != 1 || sender.calls[0].AgentID != id || sender.calls[0].ThreadID != "openbot-thread-"+id || sender.calls[0].Text != "hello Ada" {
		t.Fatalf("sender calls = %+v, want one derived send to the fresh thread", sender.calls)
	}
	if agentsChanged != 1 {
		t.Fatalf("agents-changed calls = %d, want 1", agentsChanged)
	}
	// AgentsRoot derived as <userData>/agents: workspace created.
	ws := filepath.Join(userData, "agents", id)
	if info, err := os.Stat(ws); err != nil || !info.IsDir() {
		t.Fatalf("workspace %s missing after create (info=%v err=%v)", ws, info, err)
	}
	// Layout hook ran over extras: the derived assign consulted
	// the live exists predicate for the fresh agent (the assign
	// itself is the unassigned placement — see the unit test).
	consulted := false
	for _, calledID := range existsCalls {
		consulted = consulted || calledID == id
	}
	if !consulted {
		t.Fatalf("layout exists calls = %v, want one for the created agent %s", existsCalls, id)
	}

	// Welcome claim: the welcome driver delivers, the derived
	// sender stays idle.
	res = router.DispatchPeer(ctx, "POST", "/v1/agents", agentCreatePeer(AgentWelcomeCapability), agentCreateBody(nil))
	if res.Status != 201 {
		t.Fatalf("create (welcome claim) status = %d, want 201", res.Status)
	}
	if len(welcome.calls) != 1 {
		t.Fatalf("welcome calls = %+v, want one delivery", welcome.calls)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %+v, want still one (welcome path idle)", sender.calls)
	}
	if agentsChanged != 2 {
		t.Fatalf("agents-changed calls = %d, want 2", agentsChanged)
	}
}

func TestAgentCreateAttachWithoutWelcomeAnnouncesNothing(t *testing.T) {
	store, _ := sqlStoreFixture(t)
	router := NewRouter(store, "test")
	sender := &agentCreateAttachFakeSender{}
	wiring := NewAgentCreateWiring(AgentCreateAttachDeps{
		Store:    store,
		Sender:   sender,
		UserData: t.TempDir(),
	})
	announced := wiring.Attach(router)
	if len(announced) != 0 {
		t.Fatalf("wiring without welcome announced %v, want none", announced)
	}
	for _, name := range router.Capabilities() {
		if name == AgentWelcomeCapability || name == QueueWelcomeCapability || name == AgentCreateModelCapability || name == AgentExtCreateOperationCapability {
			t.Fatalf("capability %s announced without a welcome driver", name)
		}
	}
	// The route still creates through the derived SendInitial
	// (create-only honesty: capabilities stay off).
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: []string{}}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/agents", peer, agentCreateBody(nil))
	if res.Status != 201 {
		t.Fatalf("create without welcome status = %d, want 201 (route serves)", res.Status)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %+v, want the derived initial send", sender.calls)
	}
}
