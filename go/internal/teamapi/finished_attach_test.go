package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- fakes (prefixo próprio: não depende de push_wire_test.go) -------------

type finishedAttachNoticeCall struct {
	producer *push.WorkflowPushProducer
	notice   push.WorkflowFinishedNotice
}

type finishedAttachNotifier struct {
	mu    sync.Mutex
	calls []finishedAttachNoticeCall
}

func (f *finishedAttachNotifier) NotifyWorkflowFinished(_ context.Context, producer *push.WorkflowPushProducer, n push.WorkflowFinishedNotice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, finishedAttachNoticeCall{producer: producer, notice: n})
}

func (f *finishedAttachNotifier) recorded() []finishedAttachNoticeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]finishedAttachNoticeCall(nil), f.calls...)
}

type finishedAttachEmitter struct {
	mu      sync.Mutex
	notices []push.WorkflowFinishedNotice
}

func (e *finishedAttachEmitter) EmitWorkflowFinished(_ context.Context, n push.WorkflowFinishedNotice) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notices = append(e.notices, n)
}

type finishedAttachSender struct {
	mu    sync.Mutex
	calls []push.RelayRequest
}

func (s *finishedAttachSender) Send(_ context.Context, _ string, req push.RelayRequest) (push.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, req)
	return push.SendSent, nil
}

func (s *finishedAttachSender) recorded() []push.RelayRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]push.RelayRequest(nil), s.calls...)
}

// --- fixtures ---------------------------------------------------------------

func finishedAttachStrPtr(s string) *string { return &s }

func finishedAttachProducer() *push.WorkflowPushProducer {
	return &push.WorkflowPushProducer{
		Detail: func(workflowID string) (string, bool) {
			if workflowID == "wf-1" {
				return "Detail Title", true
			}
			return "", false
		},
		Allows: func(string, int, map[string]bool, push.WorkflowPushNeed) bool { return true },
	}
}

func finishedAttachIncompleteProducer() *push.WorkflowPushProducer {
	return &push.WorkflowPushProducer{
		Detail: func(string) (string, bool) { return "T", true },
		// Allows nil: incomplete by the builder's rules.
	}
}

func finishedAttachStep(workflowID, kind string) StoredWorkflowStep {
	return StoredWorkflowStep{
		WorkflowStep: WorkflowStep{ID: "step-1", WorkflowID: workflowID, Status: "running"},
		Kind:         kind,
		Input:        "step input",
	}
}

func finishedAttachOpenDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// finishedAttachCreateWorkflow inserts one workflow whose graph
// names agent-1 (so the hidden gate can see it) and returns its id.
func finishedAttachCreateWorkflow(t *testing.T, ws *WorkflowStore) string {
	t.Helper()
	graph := &WorkflowGraph{
		Nodes: []WorkflowNode{
			{ID: "t1", Kind: "trigger", Fields: map[string]any{"trigger": "manual"}},
			{ID: "a1n", Kind: "agent", Fields: map[string]any{"agentId": "agent-1"}},
			{ID: "o1", Kind: "output", Fields: map[string]any{"message": "done"}},
		},
		Edges: []WorkflowEdge{
			{ID: "e1", From: "a1n", To: "o1", Type: "text"},
		},
		Strokes: []WorkflowStroke{},
	}
	detail, err := ws.Create(context.Background(), "My Workflow", graph, false)
	if err != nil {
		t.Fatalf("WorkflowStore.Create: %v", err)
	}
	return detail.Summary.ID
}

func finishedAttachService(t *testing.T, sender *finishedAttachSender) *push.Service {
	t.Helper()
	fileStore := push.NewFileStore(filepath.Join(t.TempDir(), push.PushFileName))
	if err := fileStore.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	svc, err := push.New(push.Options{
		Store:  fileStore,
		Send:   sender,
		HostID: func() string { return "host-1" },
		Now:    func() int64 { return 1_700_000_000_000 },
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc
}

func finishedAttachRouter(t *testing.T) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.AddRoutes([]Route{
		{Method: "POST", Pattern: "/v1/live-activity/registration", Capability: LiveActivityPushCapabilityIOS},
		{Method: "POST", Pattern: "/v1/live-activity/registration/remove", Capability: LiveActivityPushCapabilityIOS},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: LiveActivityPushCapabilityAndroid},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration/remove", Capability: LiveActivityPushCapabilityAndroid},
	})
	router.defs = append(router.defs,
		CapabilityDef{Name: LiveActivityPushCapabilityIOS, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/live-activity/registration"},
			{Method: "POST", Path: "/v1/live-activity/registration/remove"},
		}},
		CapabilityDef{Name: LiveActivityPushCapabilityAndroid, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/live-activity/android-registration"},
			{Method: "POST", Path: "/v1/live-activity/android-registration/remove"},
		}},
		CapabilityDef{Name: PushNotificationWorkflowsCapability},
	)
	return router
}

func finishedAttachLiveStore(t *testing.T) *push.LiveActivityStore {
	t.Helper()
	liveStore, err := NewPushWireLiveActivityStore(filepath.Join(t.TempDir(), push.LiveActivityFileName))
	if err != nil {
		t.Fatalf("NewPushWireLiveActivityStore: %v", err)
	}
	return liveStore
}

// --- derivation -------------------------------------------------------------

func TestFinishedAttachDerivation(t *testing.T) {
	db := finishedAttachOpenDB(t)
	ws := NewWorkflowStore(db)
	wfID := finishedAttachCreateWorkflow(t, ws)
	fake := &finishedAttachNotifier{}
	sender := &finishedAttachSender{}
	svc := finishedAttachService(t, sender)

	t.Run("explicit notifier wins over push service", func(t *testing.T) {
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: fake, PushService: svc, Store: ws,
		})
		if got := wiring.PushWireWorkflowDeps().Notifier; got != PushWireNotifier(fake) {
			t.Fatalf("notifier = %v, want the explicit fake", got)
		}
	})

	t.Run("push service is the notifier fallback", func(t *testing.T) {
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			PushService: svc, Store: ws,
		})
		if got := wiring.PushWireWorkflowDeps().Notifier; got != PushWireNotifier(svc) {
			t.Fatalf("notifier = %v, want the push service", got)
		}
	})

	t.Run("typed-nil notifier falls through to push service", func(t *testing.T) {
		var typedNil *push.Service
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: typedNil, PushService: svc, Store: ws,
		})
		if got := wiring.PushWireWorkflowDeps().Notifier; got != PushWireNotifier(svc) {
			t.Fatalf("notifier = %v, want push service fallback (typed nil dropped)", got)
		}
	})

	t.Run("explicit store wins over DB derivation", func(t *testing.T) {
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: fake, Store: ws, DB: finishedAttachOpenDB(t),
		})
		if got := wiring.PushWireWorkflowDeps().Store; got != ws {
			t.Fatalf("store = %v, want the explicit store", got)
		}
	})

	t.Run("store derives from DB and reads the workflow", func(t *testing.T) {
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: fake, DB: db,
		})
		derived := wiring.PushWireWorkflowDeps().Store
		if derived == nil {
			t.Fatal("derived store nil, want NewWorkflowStore(DB)")
		}
		detail, found, err := derived.Detail(context.Background(), wfID)
		if err != nil || !found || detail.Summary.Title != "My Workflow" {
			t.Fatalf("derived Detail = (%+v, %v, %v), want My Workflow", detail, found, err)
		}
		if !wiring.Ready() {
			t.Fatal("wiring with DB-derived store not ready")
		}
	})

	t.Run("fallbacks default and explicit wins", func(t *testing.T) {
		def := NewWorkflowFinishedWiring(FinishedAttachDeps{}).PushWireWorkflowDeps()
		if def.FallbackOutput != FinishedAttachFallbackOutput || def.FallbackApproval != FinishedAttachFallbackApproval {
			t.Fatalf("default fallbacks = %q/%q, want the FinishedAttachFallback* consts",
				def.FallbackOutput, def.FallbackApproval)
		}
		exp := NewWorkflowFinishedWiring(FinishedAttachDeps{
			FallbackOutput: "custom out", FallbackApproval: "custom approval",
		}).PushWireWorkflowDeps()
		if exp.FallbackOutput != "custom out" || exp.FallbackApproval != "custom approval" {
			t.Fatalf("explicit fallbacks = %q/%q, want custom values", exp.FallbackOutput, exp.FallbackApproval)
		}
	})

	t.Run("hidden set derives live from the router", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		hiddenStore := &fakeHiddenStore{hidden: map[string]hidden.Entry{
			"agent-1": {AgentID: "agent-1", HiddenAt: "2026-12-09T00:00:00Z"},
		}}
		router.WithHiddenAgents(hiddenStore)
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{Router: router})
		set := wiring.PushWireWorkflowDeps().HiddenSet
		if set == nil {
			t.Fatal("derived hidden set func nil, want Router.HiddenSetSnapshot")
		}
		if !set()["agent-1"] {
			t.Fatalf("derived hidden set = %v, want agent-1 hidden", set())
		}
		// Live read: unhiding after construction is visible.
		if _, err := hiddenStore.Set("agent-1", false); err != nil {
			t.Fatalf("unhide: %v", err)
		}
		if set()["agent-1"] {
			t.Fatal("derived hidden set is a stale snapshot, want live read")
		}
	})

	t.Run("explicit hidden set wins over router", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
			"agent-1": {AgentID: "agent-1", HiddenAt: "2026-12-09T00:00:00Z"},
		}})
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Router:    router,
			HiddenSet: func() map[string]bool { return map[string]bool{} },
		})
		if got := wiring.PushWireWorkflowDeps().HiddenSet(); len(got) != 0 {
			t.Fatalf("hidden set = %v, want the explicit empty set", got)
		}
	})

	t.Run("typed-nil emitter is dropped", func(t *testing.T) {
		var typedNil *finishedAttachEmitter
		wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{Emitter: typedNil})
		if got := wiring.PushWireWorkflowDeps().Emitter; got != nil {
			t.Fatalf("emitter = %v, want nil (typed nil dropped)", got)
		}
		emitter := &finishedAttachEmitter{}
		wiring = NewWorkflowFinishedWiring(FinishedAttachDeps{Emitter: emitter})
		if got := wiring.PushWireWorkflowDeps().Emitter; got != WorkflowFinishedEmitter(emitter) {
			t.Fatalf("emitter = %v, want the explicit emitter", got)
		}
	})

	t.Run("producer plain and logf pass through", func(t *testing.T) {
		producer := finishedAttachProducer()
		plain := func(s string) string { return strings.ToUpper(s) }
		logf := func(string, ...any) {}
		deps := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Producer: producer, Plain: plain, Logf: logf,
		}).PushWireWorkflowDeps()
		if deps.Producer != producer {
			t.Fatal("producer not passed through")
		}
		if deps.Plain == nil || deps.Plain("x") != "X" {
			t.Fatal("plain not passed through")
		}
		if deps.Logf == nil {
			t.Fatal("logf not passed through")
		}
	})
}

// --- gates (nil / incomplete) -----------------------------------------------

func TestFinishedAttachGates(t *testing.T) {
	db := finishedAttachOpenDB(t)
	ws := NewWorkflowStore(db)
	fake := &finishedAttachNotifier{}
	var typedNilSvc *push.Service

	cases := []struct {
		name  string
		deps  FinishedAttachDeps
		ready bool
	}{
		{"zero value", FinishedAttachDeps{}, false},
		{"notifier only, no producer or store", FinishedAttachDeps{Notifier: fake}, false},
		{"store only, no notifier", FinishedAttachDeps{Store: ws}, false},
		{"typed-nil push service only", FinishedAttachDeps{PushService: typedNilSvc, Store: ws}, false},
		{"typed-nil notifier only", FinishedAttachDeps{Notifier: typedNilSvc, Store: ws}, false},
		{"incomplete producer without store", FinishedAttachDeps{Notifier: fake, Producer: finishedAttachIncompleteProducer()}, false},
		{"incomplete producer wins over store", FinishedAttachDeps{Notifier: fake, Producer: finishedAttachIncompleteProducer(), Store: ws}, false},
		{"complete producer without store", FinishedAttachDeps{Notifier: fake, Producer: finishedAttachProducer()}, true},
		{"notifier plus store", FinishedAttachDeps{Notifier: fake, Store: ws}, true},
		{"notifier plus DB-derived store", FinishedAttachDeps{Notifier: fake, DB: db}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			wiring := NewWorkflowFinishedWiring(tt.deps)
			// Compile-time shape check: the value is exactly the
			// WorkflowFinishedHook WorkflowRunsDeps will carry.
			var hook WorkflowFinishedHook = wiring.OnWorkflowFinished()
			if wiring.Ready() != tt.ready {
				t.Fatalf("Ready = %v, want %v", wiring.Ready(), tt.ready)
			}
			if (hook != nil) != tt.ready {
				t.Fatalf("OnWorkflowFinished nil = %v, want ready=%v", hook == nil, tt.ready)
			}
			if hook.Ready() != tt.ready {
				t.Fatalf("hook.Ready = %v, want %v", hook.Ready(), tt.ready)
			}
		})
	}

	// The zero value built without the constructor is equally safe.
	var bare WorkflowFinishedWiring
	if bare.OnWorkflowFinished() != nil || bare.Ready() {
		t.Fatal("bare zero-value wiring built a hook")
	}
}

// --- hook behavior through the wiring ---------------------------------------

func TestFinishedAttachHookDelivers(t *testing.T) {
	fake := &finishedAttachNotifier{}
	emitter := &finishedAttachEmitter{}
	producer := finishedAttachProducer()
	wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
		Notifier: fake, Producer: producer, Emitter: emitter,
		FallbackOutput: "fallback output", FallbackApproval: "fallback approval",
	})
	hook := wiring.OnWorkflowFinished()
	if hook == nil {
		t.Fatal("hook nil with complete deps")
	}
	ctx := context.Background()
	hook(ctx, finishedAttachStep("wf-1", "output"), WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("All done")})
	hook(ctx, finishedAttachStep("wf-1", "output"), WorkflowStepEnd{Status: "failed", Error: finishedAttachStrPtr("boom")})
	hook(ctx, finishedAttachStep("wf-1", "approval"), WorkflowStepEnd{Status: "approval", Output: finishedAttachStrPtr("Approve?")})
	hook(ctx, finishedAttachStep("wf-1", "approval"), WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("input")})

	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("notifier calls = %d, want 2 (output done + approval parked only)", len(calls))
	}
	if calls[0].producer != producer {
		t.Fatal("hook did not pass the configured producer through")
	}
	if calls[0].notice.Kind != "output" || calls[0].notice.Text != "All done" ||
		calls[0].notice.FallbackBody != "fallback output" || calls[0].notice.WorkflowTitle != "Detail Title" {
		t.Fatalf("output notice = %+v, want output/All done/fallback/output title from producer Detail", calls[0].notice)
	}
	if calls[1].notice.Kind != "approval" || calls[1].notice.Text != "Approve?" || calls[1].notice.FallbackBody != "fallback approval" {
		t.Fatalf("approval notice = %+v, want approval/Approve?/fallback approval", calls[1].notice)
	}
	emitter.mu.Lock()
	emitted := len(emitter.notices)
	emitter.mu.Unlock()
	if emitted != 2 {
		t.Fatalf("emitted notices = %d, want 2", emitted)
	}

	// A nil context is replaced, not panicked on.
	hook(nil, finishedAttachStep("wf-1", "output"), WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("again")})
	if len(fake.recorded()) != 3 {
		t.Fatalf("notifier calls after nil-ctx hook = %d, want 3", len(fake.recorded()))
	}
}

func TestFinishedAttachHiddenSuppresses(t *testing.T) {
	db := finishedAttachOpenDB(t)
	ws := NewWorkflowStore(db)
	wfID := finishedAttachCreateWorkflow(t, ws)
	fake := &finishedAttachNotifier{}

	router := NewRouter(newFakeStore(), "test")
	hiddenStore := &fakeHiddenStore{hidden: map[string]hidden.Entry{
		"agent-1": {AgentID: "agent-1", HiddenAt: "2026-12-09T00:00:00Z"},
	}}
	router.WithHiddenAgents(hiddenStore)

	wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
		Notifier: fake, Store: ws, Router: router,
	})
	hook := wiring.OnWorkflowFinished()
	if hook == nil {
		t.Fatal("hook nil with notifier+store")
	}
	hook(context.Background(), finishedAttachStep(wfID, "output"),
		WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("done text")})
	if len(fake.recorded()) != 0 {
		t.Fatal("hidden workflow notified, want suppression via router-derived HiddenSet")
	}

	// Unhide: the live snapshot re-read delivers, titled from the store.
	if _, err := hiddenStore.Set("agent-1", false); err != nil {
		t.Fatalf("unhide: %v", err)
	}
	hook(context.Background(), finishedAttachStep(wfID, "output"),
		WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("done text")})
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("notifier calls after unhide = %d, want 1", len(calls))
	}
	if calls[0].notice.WorkflowTitle != "My Workflow" {
		t.Fatalf("notice title = %q, want store title My Workflow", calls[0].notice.WorkflowTitle)
	}

	// An explicit empty HiddenSet wins over the still-hidden router set.
	hiddenStore.hidden["agent-1"] = hidden.Entry{AgentID: "agent-1", HiddenAt: "2026-12-09T00:00:00Z"}
	explicit := NewWorkflowFinishedWiring(FinishedAttachDeps{
		Notifier: fake, Store: ws, Router: router,
		HiddenSet: func() map[string]bool { return map[string]bool{} },
	}).OnWorkflowFinished()
	explicit(context.Background(), finishedAttachStep(wfID, "output"),
		WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("again")})
	if len(fake.recorded()) != 2 {
		t.Fatalf("notifier calls with explicit empty HiddenSet = %d, want 2 (explicit wins)", len(fake.recorded()))
	}
}

// --- Attach announcement gate -----------------------------------------------

func TestFinishedAttachAttachAnnounceGate(t *testing.T) {
	db := finishedAttachOpenDB(t)
	ws := NewWorkflowStore(db)
	fake := &finishedAttachNotifier{}
	ready := NewWorkflowFinishedWiring(FinishedAttachDeps{Notifier: fake, Store: ws})

	t.Run("ready hook announces workflows only", func(t *testing.T) {
		router := finishedAttachRouter(t)
		result := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: fake, Store: ws, LiveActivityStore: finishedAttachLiveStore(t),
		}).Attach(router)
		if !result.Attached || !result.AnnouncedWorkflows || result.LiveActivityAnnounced {
			t.Fatalf("result = %+v, want attached + workflows announced, live off", result)
		}
		if !announced(router, PushNotificationWorkflowsCapability) {
			t.Fatal("push-notification-workflows-v1 not announced with hook wired")
		}
		if announced(router, LiveActivityPushCapabilityIOS) || announced(router, LiveActivityPushCapabilityAndroid) {
			t.Fatal("live-activity announced without a native producer (must stay blocked)")
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate with workflows announced: %v", err)
		}
	})

	t.Run("live store also derives from path", func(t *testing.T) {
		router := finishedAttachRouter(t)
		path := filepath.Join(t.TempDir(), push.LiveActivityFileName)
		result := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: fake, Store: ws, LiveActivityPath: path,
		}).Attach(router)
		if !result.Attached || !result.AnnouncedWorkflows {
			t.Fatalf("result = %+v, want attached + announced via derived live store", result)
		}
	})

	t.Run("no live store: nothing attaches, nothing announces", func(t *testing.T) {
		router := finishedAttachRouter(t)
		result := ready.Attach(router)
		if result != (PushWireAttachResult{}) {
			t.Fatalf("result = %+v, want zero (announcement seam is store-gated)", result)
		}
		if announced(router, PushNotificationWorkflowsCapability) {
			t.Fatal("workflows announced without the attach seam running")
		}
	})

	t.Run("nil hook with live store attaches routes but announces nothing", func(t *testing.T) {
		router := finishedAttachRouter(t)
		result := NewWorkflowFinishedWiring(FinishedAttachDeps{
			LiveActivityStore: finishedAttachLiveStore(t),
		}).Attach(router)
		if !result.Attached || result.AnnouncedWorkflows || result.LiveActivityAnnounced {
			t.Fatalf("result = %+v, want attached, workflows+live off", result)
		}
		if announced(router, PushNotificationWorkflowsCapability) {
			t.Fatal("workflows announced with a nil hook")
		}
	})

	t.Run("typed-nil notifier never announces", func(t *testing.T) {
		var typedNil *push.Service
		router := finishedAttachRouter(t)
		result := NewWorkflowFinishedWiring(FinishedAttachDeps{
			Notifier: typedNil, Store: ws, LiveActivityStore: finishedAttachLiveStore(t),
		}).Attach(router)
		if result.AnnouncedWorkflows || announced(router, PushNotificationWorkflowsCapability) {
			t.Fatal("workflows announced from a typed-nil notifier")
		}
	})

	t.Run("nil router is a no-op", func(t *testing.T) {
		if result := ready.Attach(nil); result != (PushWireAttachResult{}) {
			t.Fatalf("nil-router result = %+v, want zero", result)
		}
	})
}

// --- end-to-end through the real push service --------------------------------

func TestFinishedAttachDeliversThroughPushService(t *testing.T) {
	sender := &finishedAttachSender{}
	svc := finishedAttachService(t, sender)
	secret := testSecret(t)
	raw, _ := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: strings.Repeat("w", 40), Secret: secret,
		Locale: "en", Away: false, Level: push.LevelAll, MutedUntil: nil,
		Preview: true, Sound: push.SoundDefault,
	})
	err := svc.Register("sess-wf", push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{
		PushNotificationWorkflowsCapability: true,
	}}, push.StoredRegistration{SessionID: "sess-wf", MemberID: "member-1", Protocol: 10, Platform: "android", Value: raw})
	if err != nil {
		t.Fatalf("Register android: %v", err)
	}

	wiring := NewWorkflowFinishedWiring(FinishedAttachDeps{
		PushService: svc, Producer: finishedAttachProducer(),
	})
	hook := wiring.OnWorkflowFinished()
	if hook == nil {
		t.Fatal("hook nil with push service + complete producer (PushService derivation)")
	}
	hook(context.Background(), finishedAttachStep("wf-1", "output"),
		WorkflowStepEnd{Status: "done", Output: finishedAttachStrPtr("All done")})
	svc.Wait()

	calls := sender.recorded()
	if len(calls) != 1 {
		t.Fatalf("sends = %d, want 1 sealed workflow notice", len(calls))
	}
	pushReq, ok := calls[0].Push.(push.AndroidRelayPush)
	if !ok {
		t.Fatalf("relay push type = %T, want AndroidRelayPush", calls[0].Push)
	}
	keys, err := push.DeriveKeysFromSecret(secret)
	if err != nil {
		t.Fatalf("DeriveKeysFromSecret: %v", err)
	}
	content, err := push.OpenSealed(pushReq.Sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed: %v", err)
	}
	if content.Kind != push.KindWorkflow || content.AgentID != "wf-1" || content.Body != "All done" {
		t.Fatalf("content = %+v, want kind=workflow agent=wf-1 body=All done", content)
	}
}
