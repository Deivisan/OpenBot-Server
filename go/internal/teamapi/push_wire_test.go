package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// --- fakes ---------------------------------------------------------------

type pushWireNotifierCall struct {
	producer *push.WorkflowPushProducer
	notice   push.WorkflowFinishedNotice
}

type fakePushWireNotifier struct {
	mu    sync.Mutex
	calls []pushWireNotifierCall
}

func (f *fakePushWireNotifier) NotifyWorkflowFinished(_ context.Context, producer *push.WorkflowPushProducer, n push.WorkflowFinishedNotice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, pushWireNotifierCall{producer: producer, notice: n})
}

func (f *fakePushWireNotifier) recorded() []pushWireNotifierCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushWireNotifierCall(nil), f.calls...)
}

type pushWireRecordingEmitter struct {
	mu      sync.Mutex
	notices []push.WorkflowFinishedNotice
}

func (e *pushWireRecordingEmitter) EmitWorkflowFinished(_ context.Context, n push.WorkflowFinishedNotice) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notices = append(e.notices, n)
}

type pushWireRecordingSender struct {
	mu    sync.Mutex
	calls []push.RelayRequest
}

func (s *pushWireRecordingSender) Send(_ context.Context, _ string, req push.RelayRequest) (push.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, req)
	return push.SendSent, nil
}

func (s *pushWireRecordingSender) recorded() []push.RelayRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]push.RelayRequest(nil), s.calls...)
}

func pushWireProducer(needs *[]push.WorkflowPushNeed) *push.WorkflowPushProducer {
	return &push.WorkflowPushProducer{
		Detail: func(workflowID string) (string, bool) {
			if workflowID == "wf-1" {
				return "Detail Title", true
			}
			return "", false
		},
		Allows: func(_ string, _ int, _ map[string]bool, need push.WorkflowPushNeed) bool {
			if needs != nil {
				*needs = append(*needs, need)
			}
			return true
		},
	}
}

func pushWireStep(kind, status string) StoredWorkflowStep {
	return StoredWorkflowStep{
		WorkflowStep: WorkflowStep{ID: "step-1", WorkflowID: "wf-1", Status: status},
		Kind:         kind,
		Input:        "step input",
	}
}

// --- mapping -------------------------------------------------------------

func TestPushWireNoticeFromStepMapping(t *testing.T) {
	plain := func(s string) string { return strings.TrimSpace(s) }
	tests := []struct {
		name     string
		step     StoredWorkflowStep
		end      WorkflowStepEnd
		wantOK   bool
		wantKind string
		wantText string
		wantBody string
	}{
		{
			name:   "output done notifies with end output",
			step:   pushWireStep("output", "running"),
			end:    WorkflowStepEnd{Status: "done", Output: strPtr("  all done  ")},
			wantOK: true, wantKind: "output", wantText: "all done", wantBody: "fallback output",
		},
		{
			name:   "output done falls back to step input",
			step:   pushWireStep("output", "running"),
			end:    WorkflowStepEnd{Status: "done"},
			wantOK: true, wantKind: "output", wantText: "step input", wantBody: "fallback output",
		},
		{
			name:   "approval parked notifies with question",
			step:   pushWireStep("approval", "running"),
			end:    WorkflowStepEnd{Status: "approval", Output: strPtr("Approve?")},
			wantOK: true, wantKind: "approval", wantText: "Approve?", wantBody: "fallback approval",
		},
		{
			name:   "approval settle stays silent (already notified at park)",
			step:   pushWireStep("approval", "approval"),
			end:    WorkflowStepEnd{Status: "done", Output: strPtr("step input")},
			wantOK: false,
		},
		{
			name:   "output failed stays silent",
			step:   pushWireStep("output", "running"),
			end:    WorkflowStepEnd{Status: "failed", Output: strPtr("boom")},
			wantOK: false,
		},
		{
			name:   "output stopped stays silent",
			step:   pushWireStep("output", "running"),
			end:    WorkflowStepEnd{Status: "stopped"},
			wantOK: false,
		},
		{
			name:   "prompt done stays silent",
			step:   pushWireStep("prompt", "running"),
			end:    WorkflowStepEnd{Status: "done", Output: strPtr("x")},
			wantOK: false,
		},
		{
			name:   "missing workflow id stays silent",
			step:   StoredWorkflowStep{WorkflowStep: WorkflowStep{ID: "s"}, Kind: "output"},
			end:    WorkflowStepEnd{Status: "done", Output: strPtr("x")},
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notice, ok := PushWireNoticeFromStep(tt.step, tt.end, "My Workflow", plain, "fallback output", "fallback approval")
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (notice %+v)", ok, tt.wantOK, notice)
			}
			if !ok {
				return
			}
			if notice.Kind != tt.wantKind || notice.WorkflowID != "wf-1" || notice.WorkflowTitle != "My Workflow" {
				t.Fatalf("notice identity = %+v, want kind=%s wf-1/My Workflow", notice, tt.wantKind)
			}
			if notice.Text != tt.wantText {
				t.Fatalf("notice text = %q, want %q", notice.Text, tt.wantText)
			}
			if notice.FallbackBody != tt.wantBody {
				t.Fatalf("notice fallback = %q, want %q", notice.FallbackBody, tt.wantBody)
			}
		})
	}
}

// --- hook with fake notifier ----------------------------------------------

func TestPushWireHookWithFakeNotifier(t *testing.T) {
	notifier := &fakePushWireNotifier{}
	emitter := &pushWireRecordingEmitter{}
	producer := pushWireProducer(nil)
	hook := NewPushWireWorkflowHook(PushWireWorkflowDeps{
		Notifier:         notifier,
		Producer:         producer,
		FallbackOutput:   "fallback output",
		FallbackApproval: "fallback approval",
		Emitter:          emitter,
	})
	if !hook.Ready() {
		t.Fatal("hook not ready with complete deps")
	}

	hook(context.Background(), pushWireStep("output", "running"),
		WorkflowStepEnd{Status: "done", Output: strPtr("All done")})
	// Non-notifying ends must not reach the notifier or emitter.
	hook(context.Background(), pushWireStep("output", "running"),
		WorkflowStepEnd{Status: "failed", Error: strPtr("boom")})
	hook(context.Background(), pushWireStep("approval", "approval"),
		WorkflowStepEnd{Status: "done", Output: strPtr("step input")})
	hook(context.Background(), pushWireStep("approval", "running"),
		WorkflowStepEnd{Status: "approval", Output: strPtr("Approve?")})

	calls := notifier.recorded()
	if len(calls) != 2 {
		t.Fatalf("notifier calls = %d, want 2 (output done + approval parked)", len(calls))
	}
	if calls[0].producer != producer {
		t.Fatal("hook did not pass the configured producer through")
	}
	if calls[0].notice.Kind != "output" || calls[0].notice.Text != "All done" || calls[0].notice.FallbackBody != "fallback output" {
		t.Fatalf("first notice = %+v, want output/All done/fallback output", calls[0].notice)
	}
	if calls[1].notice.Kind != "approval" || calls[1].notice.Text != "Approve?" || calls[1].notice.FallbackBody != "fallback approval" {
		t.Fatalf("second notice = %+v, want approval/Approve?/fallback approval", calls[1].notice)
	}
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	if len(emitter.notices) != 2 || emitter.notices[0].Kind != "output" || emitter.notices[1].Kind != "approval" {
		t.Fatalf("emitted = %+v, want output then approval", emitter.notices)
	}
}

func TestPushWireHookIncompleteDepsReturnNil(t *testing.T) {
	notifier := &fakePushWireNotifier{}
	cases := []struct {
		name string
		deps PushWireWorkflowDeps
	}{
		{"nil notifier", PushWireWorkflowDeps{Producer: pushWireProducer(nil)}},
		{"notifier without producer or store", PushWireWorkflowDeps{Notifier: notifier}},
		{"producer without allows", PushWireWorkflowDeps{Notifier: notifier, Producer: &push.WorkflowPushProducer{
			Detail: func(string) (string, bool) { return "T", true },
		}}},
		{"producer without detail", PushWireWorkflowDeps{Notifier: notifier, Producer: &push.WorkflowPushProducer{
			Allows: func(string, int, map[string]bool, push.WorkflowPushNeed) bool { return true },
		}}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if hook := NewPushWireWorkflowHook(tt.deps); hook != nil {
				t.Fatal("hook = non-nil, want nil (incomplete wiring must stay unannounced)")
			}
		})
	}
	var nilHook WorkflowFinishedHook
	if nilHook.Ready() {
		t.Fatal("nil hook reports Ready")
	}
}

// --- hook -> real push.Service ---------------------------------------------

const pushWireNowMS = int64(1_700_000_000_000)

func pushWireService(t *testing.T, sender *pushWireRecordingSender) *push.Service {
	t.Helper()
	store := push.NewFileStore(filepath.Join(t.TempDir(), push.PushFileName))
	if err := store.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	svc, err := push.New(push.Options{
		Store:  store,
		Send:   sender,
		HostID: func() string { return "host-1" },
		Now:    func() int64 { return pushWireNowMS },
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc
}

func pushWireRegisterAndroid(t *testing.T, svc *push.Service, secret string, mutedUntil *int64, capabilities map[string]bool) {
	t.Helper()
	raw, _ := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: strings.Repeat("w", 40), Secret: secret,
		Locale: "en", Away: false, Level: push.LevelAll, MutedUntil: mutedUntil,
		Preview: true, Sound: push.SoundDefault,
	})
	err := svc.Register("sess-wf", push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: capabilities},
		push.StoredRegistration{SessionID: "sess-wf", MemberID: "member-1", Protocol: 10, Platform: "android", Value: raw})
	if err != nil {
		t.Fatalf("Register android: %v", err)
	}
}

func pushWireRegisterTokenlessIOS(t *testing.T, svc *push.Service, secret string) {
	t.Helper()
	raw, _ := json.Marshal(push.Registration{
		ServerID: "host-1", Token: nil, Environment: "production", Secret: secret,
		Locale: "en", Away: false, Level: push.LevelAll, Preview: true, Sound: push.SoundDefault,
	})
	err := svc.Register("sess-ios", push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{
		PushNotificationWorkflowsCapability: true,
	}}, push.StoredRegistration{SessionID: "sess-ios", MemberID: "member-1", Protocol: 10, Value: raw})
	if err != nil {
		t.Fatalf("Register iOS: %v", err)
	}
}

func TestPushWireHookDeliversThroughPushService(t *testing.T) {
	tests := []struct {
		name      string
		register  func(t *testing.T, svc *push.Service, secret string)
		wantSends int
		wantNeed  push.WorkflowPushNeed
	}{
		{
			name: "terminal output delivers sealed workflow notice",
			register: func(t *testing.T, svc *push.Service, secret string) {
				pushWireRegisterAndroid(t, svc, secret, nil, map[string]bool{PushNotificationWorkflowsCapability: true})
			},
			wantSends: 1, wantNeed: push.WorkflowPushNeedView,
		},
		{
			name: "iOS without token receives nothing",
			register: func(t *testing.T, svc *push.Service, secret string) {
				pushWireRegisterTokenlessIOS(t, svc, secret)
			},
			wantSends: 0,
		},
		{
			name: "muted registration receives nothing",
			register: func(t *testing.T, svc *push.Service, secret string) {
				mutedUntil := pushWireNowMS/1000 + 3600 // seconds, in the future
				pushWireRegisterAndroid(t, svc, secret, &mutedUntil, map[string]bool{PushNotificationWorkflowsCapability: true})
			},
			wantSends: 0,
		},
		{
			name: "registration without workflows capability receives nothing",
			register: func(t *testing.T, svc *push.Service, secret string) {
				pushWireRegisterAndroid(t, svc, secret, nil, map[string]bool{"push-notifications-android-v1": true})
			},
			wantSends: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &pushWireRecordingSender{}
			svc := pushWireService(t, sender)
			secret := testSecret(t)
			tt.register(t, svc, secret)

			var needs []push.WorkflowPushNeed
			hook := NewPushWireWorkflowHook(PushWireWorkflowDeps{
				Notifier:         svc,
				Producer:         pushWireProducer(&needs),
				FallbackOutput:   "Workflow finished",
				FallbackApproval: "Approval needed",
			})
			if hook == nil {
				t.Fatal("hook nil with complete deps")
			}
			hook(context.Background(), pushWireStep("output", "running"),
				WorkflowStepEnd{Status: "done", Output: strPtr("All done")})
			svc.Wait()

			calls := sender.recorded()
			if len(calls) != tt.wantSends {
				t.Fatalf("sends = %d, want %d", len(calls), tt.wantSends)
			}
			if tt.wantSends == 0 {
				return
			}
			if len(needs) != 1 || needs[0] != tt.wantNeed {
				t.Fatalf("Allows needs = %v, want [%s]", needs, tt.wantNeed)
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
		})
	}
}

func TestPushWireHookApprovalParkedAsksChat(t *testing.T) {
	sender := &pushWireRecordingSender{}
	svc := pushWireService(t, sender)
	pushWireRegisterAndroid(t, svc, testSecret(t), nil, map[string]bool{PushNotificationWorkflowsCapability: true})

	var needs []push.WorkflowPushNeed
	hook := NewPushWireWorkflowHook(PushWireWorkflowDeps{
		Notifier:         svc,
		Producer:         pushWireProducer(&needs),
		FallbackApproval: "Approval needed",
	})
	hook(context.Background(), pushWireStep("approval", "running"),
		WorkflowStepEnd{Status: "approval", Output: strPtr("Approve?")})
	svc.Wait()
	if len(sender.recorded()) != 1 {
		t.Fatalf("sends = %d, want 1 approval notice", len(sender.recorded()))
	}
	if len(needs) != 1 || needs[0] != push.WorkflowPushNeedChat {
		t.Fatalf("Allows needs = %v, want [chat]", needs)
	}
}

// --- attach ----------------------------------------------------------------

func pushWireRouter(t *testing.T, deps PushWireAttachDeps) (*Router, PushWireAttachResult) {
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
	result := router.WithPushWire(deps)
	return router, result
}

func pushWireStore(t *testing.T) *push.LiveActivityStore {
	t.Helper()
	store, err := NewPushWireLiveActivityStore(filepath.Join(t.TempDir(), push.LiveActivityFileName))
	if err != nil {
		t.Fatalf("NewPushWireLiveActivityStore: %v", err)
	}
	return store
}

func TestPushWireAttachMatrix(t *testing.T) {
	// No store: attach is a no-op and routes refuse.
	router, result := pushWireRouter(t, PushWireAttachDeps{})
	if result.Attached || result.AnnouncedWorkflows || result.LiveActivityAnnounced {
		t.Fatalf("nil-store result = %+v, want all false", result)
	}
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration", liveActivityPeer(), androidLiveActivityBody(testSecret(t)))
	if res.Status == 200 {
		t.Fatal("nil-store attach served the route, want honest refusal")
	}

	// Store without hook: routes serve, nothing announces.
	router, result = pushWireRouter(t, PushWireAttachDeps{Store: pushWireStore(t)})
	if !result.Attached || result.AnnouncedWorkflows || result.LiveActivityAnnounced {
		t.Fatalf("store-only result = %+v, want attached, workflows+live off", result)
	}
	if announced(router, PushNotificationWorkflowsCapability) || announced(router, LiveActivityPushCapabilityIOS) || announced(router, LiveActivityPushCapabilityAndroid) {
		t.Fatal("capability announced without its producer")
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration", liveActivityPeer(), androidLiveActivityBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register with store attached status = %d, want 200", res.Status)
	}

	// Store with a real hook: workflows announces, live caps stay off.
	hook := NewPushWireWorkflowHook(PushWireWorkflowDeps{
		Notifier: &fakePushWireNotifier{},
		Producer: pushWireProducer(nil),
	})
	router, result = pushWireRouter(t, PushWireAttachDeps{Store: pushWireStore(t), WorkflowHook: hook})
	if !result.Attached || !result.AnnouncedWorkflows || result.LiveActivityAnnounced {
		t.Fatalf("store+hook result = %+v, want attached + workflows announced, live off", result)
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
}

func TestPushWireLiveActivityStoreLoadsEmpty(t *testing.T) {
	store := pushWireStore(t)
	if got := store.List(); len(got) != 0 {
		t.Fatalf("fresh store list = %d entries, want 0", len(got))
	}
}
