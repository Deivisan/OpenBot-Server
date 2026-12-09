package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Fakes for the injectable lifecycle sources. Hermetic: memory-only
// runtime, no network, no stores.

type lifecycleProviderFake struct {
	mu        sync.Mutex
	state     ProviderLifecycleState
	err       error
	calls     int
	lastAgent string
}

func (f *lifecycleProviderFake) ProviderLifecycle(_ context.Context, agentID string) (ProviderLifecycleState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastAgent = agentID
	return f.state, f.err
}

func (f *lifecycleProviderFake) set(state ProviderLifecycleState, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
	f.err = err
}

func (f *lifecycleProviderFake) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type lifecycleWelcomePendingFake map[string]bool

func (f lifecycleWelcomePendingFake) IsWelcomePending(agentID string) bool {
	return f[agentID]
}

type lifecycleWelcomeDeliveryFake struct {
	mu         sync.Mutex
	turnID     string
	queued     bool
	err        error
	calls      int
	lastAgent  string
	lastText   string
	skipResult bool
	skipCalls  int
}

func (f *lifecycleWelcomeDeliveryFake) DeliverWelcome(_ context.Context, agentID, text string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastAgent = agentID
	f.lastText = text
	return f.turnID, f.queued, f.err
}

func (f *lifecycleWelcomeDeliveryFake) SkipWelcome(agentID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skipCalls++
	return f.skipResult
}

type lifecycleMemberLeaveFake struct {
	mu      sync.Mutex
	err     error
	members []string
}

func (f *lifecycleMemberLeaveFake) LeaveTeam(_ context.Context, memberID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members = append(f.members, memberID)
	return f.err
}

func (f *lifecycleMemberLeaveFake) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.members)
}

type lifecycleHookRecorder struct {
	count atomic.Int64
	last  atomic.Value // string agent id
}

func (h *lifecycleHookRecorder) hook() LifecycleChangedHook {
	return func(_ context.Context, agentID string) {
		h.count.Add(1)
		h.last.Store(agentID)
	}
}

func lifecycleWelcomeEntry(id, status, body string) Entry {
	e := testEntry(id)
	e.Status = status
	e.Body = json.RawMessage(body)
	return e
}

func TestLifecycleHoldForPrecedence(t *testing.T) {
	tests := []struct {
		name       string
		state      ProviderLifecycleState
		wantOK     bool
		wantReason string
	}{
		{"replacing cli", ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}, true, HoldProviderRestart},
		{"endpoint reload", ProviderLifecycleState{Provider: "opencode", AwaitsEndpointReload: true}, true, HoldProviderRestart},
		{"stopped turn blocks", ProviderLifecycleState{Provider: "opencode", StoppedTurnBlocks: true}, true, HoldProviderRestart},
		{"restart wins over sign-in", ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true, SignInRequired: true}, true, HoldProviderRestart},
		{"sign-in only", ProviderLifecycleState{Provider: "claude", SignInRequired: true}, true, HoldSignIn},
		{"no signals", ProviderLifecycleState{Provider: "opencode"}, false, ""},
		{"invalid provider with restart", ProviderLifecycleState{Provider: "OpenCode", ReplacingCLI: true}, false, ""},
		{"empty provider with sign-in", ProviderLifecycleState{Provider: "", SignInRequired: true}, false, ""},
		{"one char provider", ProviderLifecycleState{Provider: "a", SignInRequired: true}, true, HoldSignIn},
		{"64 char provider", ProviderLifecycleState{Provider: strings.Repeat("a", 64), SignInRequired: true}, true, HoldSignIn},
		{"65 char provider", ProviderLifecycleState{Provider: strings.Repeat("a", 65), SignInRequired: true}, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hold, ok := LifecycleHoldFor(tt.state)
			if ok != tt.wantOK {
				t.Fatalf("LifecycleHoldFor(%+v) ok = %v, want %v", tt.state, ok, tt.wantOK)
			}
			if !tt.wantOK {
				if hold != nil {
					t.Fatalf("hold = %v, want nil", hold)
				}
				return
			}
			if hold["reason"] != tt.wantReason || hold["provider"] != tt.state.Provider {
				t.Fatalf("hold = %v, want reason %q provider %q", hold, tt.wantReason, tt.state.Provider)
			}
		})
	}
}

func TestLifecycleApplyProviderLifecycleTransitions(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rec := &lifecycleHookRecorder{}
	src := &lifecycleProviderFake{}
	l := NewLifecycle(LifecycleDeps{Runtime: rt, Providers: src, OnQueueChanged: rec.hook()})

	// Restart signal: hold stored, projected, hook fired once.
	src.set(ProviderLifecycleState{Provider: "opencode", AwaitsEndpointReload: true}, nil)
	changed, err := l.ApplyProviderLifecycle(ctx, "a1")
	if err != nil || !changed {
		t.Fatalf("apply restart = %v, %v, want true, nil", changed, err)
	}
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); !ok || hold["reason"] != HoldProviderRestart || hold["provider"] != "opencode" {
		t.Fatalf("hold after restart = %v, %v", hold, ok)
	}
	if rec.count.Load() != 1 {
		t.Fatalf("hook count = %d, want 1", rec.count.Load())
	}

	// Same state again: no change, no second event.
	changed, err = l.ApplyProviderLifecycle(ctx, "a1")
	if err != nil || changed || rec.count.Load() != 1 {
		t.Fatalf("re-apply = %v, %v, hook %d, want false, nil, 1", changed, err, rec.count.Load())
	}

	// Restart -> sign-in transition must replace (SetSignInHold
	// alone would no-op under a stored restart hold).
	src.set(ProviderLifecycleState{Provider: "claude", SignInRequired: true}, nil)
	changed, err = l.ApplyProviderLifecycle(ctx, "a1")
	if err != nil || !changed {
		t.Fatalf("apply sign-in = %v, %v, want true, nil", changed, err)
	}
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); !ok || hold["reason"] != HoldSignIn || hold["provider"] != "claude" {
		t.Fatalf("hold after sign-in transition = %v, %v", hold, ok)
	}

	// Recovered: hold cleared.
	src.set(ProviderLifecycleState{Provider: "claude"}, nil)
	changed, err = l.ApplyProviderLifecycle(ctx, "a1")
	if err != nil || !changed {
		t.Fatalf("apply recovered = %v, %v, want true, nil", changed, err)
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("hold survived recovery")
	}
	hookAfterRecovery := rec.count.Load()

	// Invalid provider state: nothing stored, nothing changed.
	src.set(ProviderLifecycleState{Provider: "Bad Provider", ReplacingCLI: true}, nil)
	changed, err = l.ApplyProviderLifecycle(ctx, "a1")
	if err != nil || changed {
		t.Fatalf("apply invalid provider = %v, %v, want false, nil", changed, err)
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("invalid-provider hold was stored")
	}

	// Source error: preserved for errors.Is, state untouched.
	l.ProviderRestarting(ctx, "a1", "opencode")
	src.set(ProviderLifecycleState{Provider: "opencode"}, fmt.Errorf("drain down: %w", ErrLifecycleNotFound))
	changed, err = l.ApplyProviderLifecycle(ctx, "a1")
	if changed || !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("apply with source error = %v, %v, want false, ErrLifecycleNotFound", changed, err)
	}
	if hold, ok := rt.CurrentHold("a1"); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("stored hold changed on source error: %v, %v", hold, ok)
	}

	// Empty agent: invalid, source not called.
	callsBefore := src.callCount()
	if _, err := l.ApplyProviderLifecycle(ctx, ""); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("empty agent err = %v, want ErrLifecycleInvalid", err)
	}
	if src.callCount() != callsBefore {
		t.Fatal("source called for empty agent")
	}

	// Nil ctx never panics and still applies.
	src.set(ProviderLifecycleState{Provider: "opencode"}, nil)
	if changed, err := l.ApplyProviderLifecycle(nil, "a1"); err != nil || !changed {
		// false is also acceptable if the hold was already the
		// target; here the state has no signals, so clearing the
		// stored restart must report true.
		t.Fatalf("nil-ctx apply = %v, %v, want true, nil", changed, err)
	}
	_ = hookAfterRecovery
}

func TestLifecycleApplyWithoutQueuedDeliveryStoresSilently(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rec := &lifecycleHookRecorder{}
	src := &lifecycleProviderFake{state: ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}}
	l := NewLifecycle(LifecycleDeps{Runtime: rt, Providers: src, OnQueueChanged: rec.hook()})

	changed, err := l.ApplyProviderLifecycle(ctx, "a2")
	if err != nil || !changed {
		t.Fatalf("apply = %v, %v, want true, nil", changed, err)
	}
	if _, ok := rt.CurrentHold("a2"); !ok {
		t.Fatal("hold not stored without queued delivery")
	}
	if rec.count.Load() != 0 {
		t.Fatalf("hook fired without queued delivery: %d", rec.count.Load())
	}
	// The snapshot projection itself gates on queued (existing
	// withHold parity), so the hold stays invisible until then.
	if hold, ok := snapshotExtHoldMap(t, rt, "a2"); ok {
		t.Fatalf("hold projected without queued delivery: %v", hold)
	}
	rt.Enqueue(ctx, "a2", testEntry("d1"))
	if hold, ok := snapshotExtHoldMap(t, rt, "a2"); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("hold after enqueue = %v, %v", hold, ok)
	}
}

func TestLifecycleUnavailableWithoutSources(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))

	// Runtime but no Providers source.
	l := NewLifecycle(LifecycleDeps{Runtime: rt})
	if changed, err := l.ApplyProviderLifecycle(ctx, "a1"); changed || !errors.Is(err, ErrLifecycleUnavailable) {
		t.Fatalf("apply without source = %v, %v, want false, ErrLifecycleUnavailable", changed, err)
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("hold stored without a provider source")
	}

	// Source but no Runtime.
	src := &lifecycleProviderFake{state: ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}}
	l2 := NewLifecycle(LifecycleDeps{Providers: src})
	if changed, err := l2.ApplyProviderLifecycle(ctx, "a1"); changed || !errors.Is(err, ErrLifecycleUnavailable) {
		t.Fatalf("apply without runtime = %v, %v, want false, ErrLifecycleUnavailable", changed, err)
	}
	if src.callCount() != 0 {
		t.Fatal("provider source called without a runtime")
	}
}

func TestLifecycleDirectTransitions(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	l := NewLifecycle(LifecycleDeps{Runtime: rt})

	if l.ProviderRestarting(ctx, "a1", "Bad") || l.ProviderRestarting(ctx, "", "opencode") {
		t.Fatal("invalid restart transition reported a change")
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("invalid restart transition stored a hold")
	}
	if !l.ProviderRestarting(ctx, "a1", "opencode") {
		t.Fatal("valid restart transition not reported")
	}
	if l.ProviderRestarting(ctx, "a1", "opencode") {
		t.Fatal("repeated restart transition reported a change")
	}
	// Precedence: sign-in cannot displace a stored restart.
	if l.ProviderSignInRequired(ctx, "a1", "claude") {
		t.Fatal("sign-in displaced a restart hold")
	}
	if l.SignInCompleted(ctx, "a1") {
		t.Fatal("SignInCompleted cleared a restart hold")
	}
	if hold, ok := rt.CurrentHold("a1"); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("stored hold = %v, %v, want restart", hold, ok)
	}
	if !l.ProviderRecovered(ctx, "a1") || l.ProviderRecovered(ctx, "a1") {
		t.Fatal("recovery transition reporting wrong")
	}
	if !l.ProviderSignInRequired(ctx, "a1", "claude") {
		t.Fatal("sign-in transition not reported")
	}
	if !l.SignInCompleted(ctx, "a1") || l.SignInCompleted(ctx, "a1") {
		t.Fatal("sign-in completion reporting wrong")
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("hold survived sign-in completion")
	}
}

func TestLifecycleEntryIsWelcome(t *testing.T) {
	const marker = `{"text":"hi","welcome":true}`
	tests := []struct {
		name  string
		entry Entry
		want  bool
	}{
		{"queued marker", lifecycleWelcomeEntry("d1", StatusQueued, marker), true},
		{"running marker", lifecycleWelcomeEntry("d1", StatusRunning, marker), true},
		{"starting marker", lifecycleWelcomeEntry("d1", "starting", marker), true},
		{"queued no marker", lifecycleWelcomeEntry("d1", StatusQueued, `{"text":"hi"}`), false},
		{"queued false marker", lifecycleWelcomeEntry("d1", StatusQueued, `{"welcome":false}`), false},
		{"queued string marker", lifecycleWelcomeEntry("d1", StatusQueued, `{"welcome":"yes"}`), false},
		{"queued invalid body", lifecycleWelcomeEntry("d1", StatusQueued, `{nope`), false},
		{"queued empty body", lifecycleWelcomeEntry("d1", StatusQueued, ``), false},
		{"completed marker", lifecycleWelcomeEntry("d1", "completed", marker), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EntryIsWelcome(tt.entry); got != tt.want {
				t.Fatalf("EntryIsWelcome(%s/%s) = %v, want %v", tt.entry.Status, tt.entry.Body, got, tt.want)
			}
		})
	}
	if WelcomePendingInEntries(nil) {
		t.Fatal("nil entries pend a welcome")
	}
	mixed := []Entry{
		lifecycleWelcomeEntry("d1", StatusQueued, `{"text":"hi"}`),
		lifecycleWelcomeEntry("d2", StatusRunning, marker),
	}
	if !WelcomePendingInEntries(mixed) {
		t.Fatal("mixed entries do not pend a welcome")
	}
}

func TestLifecycleWelcomePendingResolution(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", lifecycleWelcomeEntry("d1", StatusQueued, `{"text":"hi","welcome":true}`))

	// Queue-derived scan (no pending source wired).
	l := NewLifecycle(LifecycleDeps{Runtime: rt})
	if !l.WelcomePending(ctx, "a1") {
		t.Fatal("queue-derived welcome not pending")
	}
	if l.WelcomePending(ctx, "a2") || l.WelcomePending(ctx, "") {
		t.Fatal("welcome pending for wrong agent")
	}
	if rt.Cancel(ctx, "a1", "d1") && rt.LifecycleWelcomePending(ctx, "a1") {
		t.Fatal("welcome still pending after cancel")
	}

	// A wired pending source is authoritative in both directions.
	rt.Enqueue(ctx, "a2", lifecycleWelcomeEntry("d2", StatusQueued, `{"welcome":true}`))
	l2 := NewLifecycle(LifecycleDeps{
		Runtime:        rt,
		WelcomePending: lifecycleWelcomePendingFake{"a1": true, "a2": false},
	})
	if !l2.WelcomePending(ctx, "a1") {
		t.Fatal("source-pending welcome not reported")
	}
	if l2.WelcomePending(ctx, "a2") {
		t.Fatal("queue-derived welcome overrode a false source")
	}

	// Nil runtime reads false, never panics.
	var nilRT *Runtime
	if nilRT.LifecycleWelcomePending(ctx, "a1") {
		t.Fatal("nil runtime pends a welcome")
	}
}

func TestLifecycleDeliverAndSkipWelcome(t *testing.T) {
	ctx := context.Background()
	delivery := &lifecycleWelcomeDeliveryFake{turnID: "turn-9", skipResult: true}
	l := NewLifecycle(LifecycleDeps{WelcomeDelivery: delivery})

	turnID, queued, err := l.DeliverWelcome(ctx, "a1", " hi ")
	if err != nil || turnID != "turn-9" || queued {
		t.Fatalf("DeliverWelcome = %q, %v, %v, want turn-9, false, nil", turnID, queued, err)
	}
	if delivery.lastText != " hi " {
		t.Fatalf("text mutated in transit: %q", delivery.lastText)
	}

	// Guards run before the source.
	callsBefore := delivery.calls
	if _, _, err := l.DeliverWelcome(ctx, "", "hi"); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("empty agent err = %v, want ErrLifecycleInvalid", err)
	}
	if _, _, err := l.DeliverWelcome(ctx, "a1", "   "); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("blank text err = %v, want ErrLifecycleInvalid", err)
	}
	if delivery.calls != callsBefore {
		t.Fatal("delivery source called for invalid input")
	}

	// Source errors are preserved.
	delivery.err = ErrLifecycleNotFound
	if _, _, err := l.DeliverWelcome(ctx, "ghost", "hi"); !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("source err = %v, want preserved ErrLifecycleNotFound", err)
	}
	delivery.err = nil

	if !l.SkipWelcome("a1") || delivery.skipCalls != 1 {
		t.Fatal("SkipWelcome did not delegate")
	}
	if l.SkipWelcome("") || delivery.skipCalls != 1 {
		t.Fatal("SkipWelcome called source for empty agent")
	}

	// No producer: honest unavailable / false.
	bare := NewLifecycle(LifecycleDeps{})
	if _, _, err := bare.DeliverWelcome(ctx, "a1", "hi"); !errors.Is(err, ErrLifecycleUnavailable) {
		t.Fatalf("bare DeliverWelcome err = %v, want ErrLifecycleUnavailable", err)
	}
	if bare.SkipWelcome("a1") {
		t.Fatal("bare SkipWelcome reported a skip")
	}
}

func TestLifecycleMemberLeave(t *testing.T) {
	ctx := context.Background()
	leave := &lifecycleMemberLeaveFake{}
	l := NewLifecycle(LifecycleDeps{MemberLeave: leave})

	if err := l.LeaveTeam(ctx, "m1"); err != nil {
		t.Fatalf("LeaveTeam: %v", err)
	}
	if leave.calls() != 1 || leave.members[0] != "m1" {
		t.Fatalf("source calls = %d %v, want [m1]", leave.calls(), leave.members)
	}
	if err := l.LeaveTeam(nil, ""); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("empty member err = %v, want ErrLifecycleInvalid", err)
	}
	if leave.calls() != 1 {
		t.Fatal("source called for empty member")
	}
	leave.err = ErrLifecycleNotFound
	if err := l.LeaveTeam(ctx, "ghost"); !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("source err = %v, want preserved ErrLifecycleNotFound", err)
	}

	// No store behind it: honest unavailable, checked after invalid.
	bare := NewLifecycle(LifecycleDeps{})
	if err := bare.LeaveTeam(ctx, ""); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("bare empty member err = %v, want ErrLifecycleInvalid", err)
	}
	if err := bare.LeaveTeam(ctx, "m1"); !errors.Is(err, ErrLifecycleUnavailable) {
		t.Fatalf("bare LeaveTeam err = %v, want ErrLifecycleUnavailable", err)
	}
}

func TestLifecycleAnnounceableGuards(t *testing.T) {
	eq := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	bare := NewLifecycle(LifecycleDeps{})
	if got := bare.AnnounceableCapabilities(); got != nil {
		t.Fatalf("bare AnnounceableCapabilities = %v, want nil", got)
	}
	if bare.HoldCapabilities() != nil || bare.WelcomeCapabilities() != nil || bare.MemberLeaveAnnounceable() {
		t.Fatal("bare guards report a producer")
	}

	providersOnly := NewLifecycle(LifecycleDeps{Providers: &lifecycleProviderFake{}})
	if got := providersOnly.AnnounceableCapabilities(); !eq(got, []string{LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability}) {
		t.Fatalf("providers-only announceable = %v", got)
	}

	// A pending probe alone never activates the welcome pair: no
	// creation caller can deliver a welcome through it.
	pendingOnly := NewLifecycle(LifecycleDeps{WelcomePending: lifecycleWelcomePendingFake{"a1": true}})
	if got := pendingOnly.WelcomeCapabilities(); got != nil {
		t.Fatalf("pending-only WelcomeCapabilities = %v, want nil", got)
	}

	deliveryOnly := NewLifecycle(LifecycleDeps{WelcomeDelivery: &lifecycleWelcomeDeliveryFake{}})
	if got := deliveryOnly.AnnounceableCapabilities(); !eq(got, []string{LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability}) {
		t.Fatalf("delivery-only announceable = %v", got)
	}

	memberOnly := NewLifecycle(LifecycleDeps{MemberLeave: &lifecycleMemberLeaveFake{}})
	if got := memberOnly.AnnounceableCapabilities(); !eq(got, []string{LifecycleMemberLeaveCapability}) {
		t.Fatalf("member-only announceable = %v", got)
	}

	all := NewLifecycle(LifecycleDeps{
		Providers:       &lifecycleProviderFake{},
		WelcomeDelivery: &lifecycleWelcomeDeliveryFake{},
		MemberLeave:     &lifecycleMemberLeaveFake{},
	})
	wantAll := []string{
		LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability,
		LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability,
		LifecycleMemberLeaveCapability,
	}
	got := all.AnnounceableCapabilities()
	if !eq(got, wantAll) {
		t.Fatalf("all announceable = %v, want %v", got, wantAll)
	}
	// Fresh slice per call: mutating a result must not poison the
	// next one.
	got[0] = "mutated"
	if again := all.AnnounceableCapabilities(); again[0] != LifecycleQueueHoldCapability {
		t.Fatalf("announceable slice shared across calls: %v", again)
	}
}

func TestLifecycleChangedEventAndSnapshot(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	l := NewLifecycle(LifecycleDeps{Runtime: rt})
	l.ProviderRestarting(ctx, "a1", "opencode")

	ev, ok := l.ChangedEventFor(ctx, "a1")
	if !ok || ev.Type != EventQueueChanged || ev.Snapshot.AgentID != "a1" {
		t.Fatalf("event = %+v, %v", ev, ok)
	}
	if hold, ok := ev.Snapshot.Hold.(map[string]any); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("event snapshot hold = %v", ev.Snapshot.Hold)
	}
	if _, ok := l.ChangedEventFor(ctx, ""); ok {
		t.Fatal("event built for empty agent")
	}

	bare := NewLifecycle(LifecycleDeps{})
	if _, ok := bare.ChangedEventFor(ctx, "a1"); ok {
		t.Fatal("event built without a runtime")
	}
	snap := bare.LifecycleSnapshot(ctx, "a9")
	if snap.AgentID != "a9" || snap.BotID != "a9" || snap.Deliveries == nil || len(snap.Deliveries) != 0 || snap.Hold != nil {
		t.Fatalf("bare snapshot = %+v, want empty a9 snapshot", snap)
	}
}

func TestLifecycleZeroAndNilSafety(t *testing.T) {
	ctx := context.Background()
	var zero Lifecycle
	var nilLifecycle *Lifecycle
	for name, l := range map[string]*Lifecycle{"zero": &zero, "nil": nilLifecycle} {
		if changed, err := l.ApplyProviderLifecycle(ctx, "a1"); changed || !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s ApplyProviderLifecycle = %v, %v", name, changed, err)
		}
		if l.ProviderRestarting(ctx, "a1", "opencode") || l.ProviderRecovered(ctx, "a1") || l.SignInCompleted(ctx, "a1") {
			t.Fatalf("%s direct transition reported a change", name)
		}
		if l.WelcomePending(ctx, "a1") || l.SkipWelcome("a1") {
			t.Fatalf("%s welcome reported pending/skipped", name)
		}
		if _, _, err := l.DeliverWelcome(ctx, "a1", "hi"); !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s DeliverWelcome err = %v", name, err)
		}
		if err := l.LeaveTeam(ctx, "m1"); !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s LeaveTeam err = %v", name, err)
		}
		if got := l.AnnounceableCapabilities(); got != nil {
			t.Fatalf("%s AnnounceableCapabilities = %v, want nil", name, got)
		}
		if _, ok := l.ChangedEventFor(ctx, "a1"); ok {
			t.Fatalf("%s ChangedEventFor ok", name)
		}
		snap := l.LifecycleSnapshot(ctx, "a1")
		if len(snap.Deliveries) != 0 || snap.Hold != nil {
			t.Fatalf("%s LifecycleSnapshot = %+v", name, snap)
		}
	}
}

func TestLifecycleConcurrentUse(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", lifecycleWelcomeEntry("d1", StatusQueued, `{"welcome":true}`))
	src := &lifecycleProviderFake{state: ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}}
	rec := &lifecycleHookRecorder{}
	l := NewLifecycle(LifecycleDeps{
		Runtime:         rt,
		Providers:       src,
		WelcomePending:  lifecycleWelcomePendingFake{"a1": true},
		WelcomeDelivery: &lifecycleWelcomeDeliveryFake{turnID: "t"},
		MemberLeave:     &lifecycleMemberLeaveFake{},
		OnQueueChanged:  rec.hook(),
	})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				switch n % 4 {
				case 0:
					_, _ = l.ApplyProviderLifecycle(ctx, "a1")
				case 1:
					l.ProviderSignInRequired(ctx, "a1", "opencode")
					_ = l.WelcomePending(ctx, "a1")
				case 2:
					_, _ = l.ChangedEventFor(ctx, "a1")
				default:
					_ = l.AnnounceableCapabilities()
				}
			}
		}(i)
	}
	wg.Wait()
	l.ProviderRecovered(ctx, "a1")
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("hold survived final recovery")
	}
}
