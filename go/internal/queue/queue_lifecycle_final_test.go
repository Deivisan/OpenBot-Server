package queue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Hermetic fakes for the final wiring: memory-only runtime, func
// sources, no stores, no network.

type queueLifecycleFinalProvider struct {
	mu    sync.Mutex
	state ProviderLifecycleState
	err   error
}

func (f *queueLifecycleFinalProvider) set(state ProviderLifecycleState, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
	f.err = err
}

func (f *queueLifecycleFinalProvider) source() ProviderLifecycleSource {
	return ProviderLifecycleSourceFunc(func(_ context.Context, agentID string) (ProviderLifecycleState, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if agentID == "boom" && f.err == nil {
			return ProviderLifecycleState{}, fmt.Errorf("provider down: %w", ErrLifecycleNotFound)
		}
		return f.state, f.err
	})
}

type queueLifecycleFinalEmitter struct {
	mu    sync.Mutex
	calls []queueLifecycleFinalEmitCall
}

type queueLifecycleFinalEmitCall struct {
	agentID string
	snap    Snapshot
}

func (e *queueLifecycleFinalEmitter) emit(agentID string, snap Snapshot) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, queueLifecycleFinalEmitCall{agentID: agentID, snap: snap})
}

func (e *queueLifecycleFinalEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func (e *queueLifecycleFinalEmitter) last() (string, Snapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.calls) == 0 {
		return "", Snapshot{}, false
	}
	call := e.calls[len(e.calls)-1]
	return call.agentID, call.snap, true
}

type queueLifecycleFinalWelcome struct {
	mu         sync.Mutex
	pending    map[string]bool
	deliveries int
	skips      int
	err        error
}

func (f *queueLifecycleFinalWelcome) IsWelcomePending(agentID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pending[agentID]
}

func (f *queueLifecycleFinalWelcome) DeliverWelcome(_ context.Context, agentID, text string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliveries++
	if f.err != nil {
		return "", false, f.err
	}
	if f.pending == nil {
		f.pending = map[string]bool{}
	}
	f.pending[agentID] = true
	return "turn-final", false, nil
}

func (f *queueLifecycleFinalWelcome) SkipWelcome(agentID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skips++
	if !f.pending[agentID] {
		return false
	}
	delete(f.pending, agentID)
	return true
}

func queueLifecycleFinalHold(t *testing.T, f *LifecycleFinal, agentID string) (map[string]any, bool) {
	t.Helper()
	snap := f.Snapshot(context.Background(), agentID)
	hold, ok := snap.Hold.(map[string]any)
	if !ok {
		return nil, false
	}
	return hold, true
}

func TestQueueLifecycleFinalRefreshEmitsAndApplies(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	prov := &queueLifecycleFinalProvider{}
	emit := &queueLifecycleFinalEmitter{}
	f := NewLifecycleFinal(LifecycleFinalDeps{
		Runtime:   rt,
		Providers: prov.source(),
		Emit:      emit.emit,
	})

	// Restart signal: hold stored, projected, emitter fired once
	// with the ext-hold snapshot.
	prov.set(ProviderLifecycleState{Provider: "opencode", AwaitsEndpointReload: true}, nil)
	changed, err := f.Refresh(ctx, "a1")
	if err != nil || !changed {
		t.Fatalf("Refresh restart = %v, %v, want true, nil", changed, err)
	}
	if hold, ok := queueLifecycleFinalHold(t, f, "a1"); !ok || hold["reason"] != HoldProviderRestart || hold["provider"] != "opencode" {
		t.Fatalf("hold after restart = %v, %v", hold, ok)
	}
	if emit.count() != 1 {
		t.Fatalf("emit count = %d, want 1", emit.count())
	}
	if agentID, snap, ok := emit.last(); !ok || agentID != "a1" {
		t.Fatalf("last emit agent = %q, %v", agentID, ok)
	} else if hold, isMap := snap.Hold.(map[string]any); !isMap || hold["reason"] != HoldProviderRestart {
		t.Fatalf("last emit hold = %+v, want provider-restart", snap.Hold)
	}

	// Same state again: no change, no second emit.
	changed, err = f.Refresh(ctx, "a1")
	if err != nil || changed || emit.count() != 1 {
		t.Fatalf("re-Refresh = %v, %v, emits %d, want false, nil, 1", changed, err, emit.count())
	}

	// Restart -> sign-in recompute replaces (Bun precedence flip).
	prov.set(ProviderLifecycleState{Provider: "claude", SignInRequired: true}, nil)
	if changed, err = f.Refresh(ctx, "a1"); err != nil || !changed {
		t.Fatalf("Refresh sign-in = %v, %v, want true, nil", changed, err)
	}
	if hold, ok := queueLifecycleFinalHold(t, f, "a1"); !ok || hold["reason"] != HoldSignIn {
		t.Fatalf("hold after sign-in = %v, %v", hold, ok)
	}

	// Recovered provider: hold cleared, emit fires.
	prov.set(ProviderLifecycleState{Provider: "claude"}, nil)
	if changed, err = f.Refresh(ctx, "a1"); err != nil || !changed {
		t.Fatalf("Refresh recovered = %v, %v, want true, nil", changed, err)
	}
	if _, ok := queueLifecycleFinalHold(t, f, "a1"); ok {
		t.Fatal("hold survived recovery")
	}
	if emit.count() != 3 {
		t.Fatalf("emit count = %d, want 3 (restart, sign-in, recover)", emit.count())
	}

	// Source error: preserved, state untouched.
	f.Restart(ctx, "a1", "opencode")
	prov.set(ProviderLifecycleState{Provider: "opencode"}, fmt.Errorf("drain down: %w", ErrLifecycleNotFound))
	if changed, err = f.Refresh(ctx, "a1"); changed || !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("Refresh with source error = %v, %v, want false, ErrLifecycleNotFound", changed, err)
	}
	if hold, ok := queueLifecycleFinalHold(t, f, "a1"); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("stored hold changed on source error: %v, %v", hold, ok)
	}

	// Empty agent: invalid.
	if _, err := f.Refresh(ctx, ""); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("Refresh empty agent err = %v, want ErrLifecycleInvalid", err)
	}
}

func TestQueueLifecycleFinalRefreshWithoutQueuedStoresSilently(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	prov := &queueLifecycleFinalProvider{state: ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}}
	emit := &queueLifecycleFinalEmitter{}
	f := NewLifecycleFinal(LifecycleFinalDeps{Runtime: rt, Providers: prov.source(), Emit: emit.emit})

	changed, err := f.Refresh(ctx, "a2")
	if err != nil || !changed {
		t.Fatalf("Refresh = %v, %v, want true, nil", changed, err)
	}
	if _, ok := rt.CurrentHold("a2"); !ok {
		t.Fatal("hold not stored without queued delivery")
	}
	if emit.count() != 0 {
		t.Fatalf("emitter fired without queued delivery: %d", emit.count())
	}
	if _, ok := queueLifecycleFinalHold(t, f, "a2"); ok {
		t.Fatal("hold projected without queued delivery")
	}
}

func TestQueueLifecycleFinalDirectTransitions(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	emit := &queueLifecycleFinalEmitter{}
	f := NewLifecycleFinal(LifecycleFinalDeps{Runtime: rt, Emit: emit.emit})

	if f.Restart(ctx, "a1", "Bad Provider") || f.Restart(ctx, "", "opencode") {
		t.Fatal("invalid Restart reported a change")
	}
	if !f.Restart(ctx, "a1", "opencode") {
		t.Fatal("Restart did not store a hold")
	}
	if f.SignInRequired(ctx, "a1", "claude") {
		t.Fatal("sign-in displaced a restart hold")
	}
	if f.CancelSignIn(ctx, "a1") {
		t.Fatal("CancelSignIn cleared a restart hold")
	}
	if !f.Recover(ctx, "a1") || f.Recover(ctx, "a1") {
		t.Fatal("Recover reporting wrong")
	}
	if !f.SignInRequired(ctx, "a1", "claude") {
		t.Fatal("sign-in transition not stored")
	}
	if hold, ok := queueLifecycleFinalHold(t, f, "a1"); !ok || hold["reason"] != HoldSignIn {
		t.Fatalf("hold = %v, %v, want sign-in", hold, ok)
	}
	if !f.CancelSignIn(ctx, "a1") || f.CancelSignIn(ctx, "a1") {
		t.Fatal("CancelSignIn reporting wrong")
	}
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("sign-in hold survived cancel")
	}
	if emit.count() == 0 {
		t.Fatal("emitter never fired across direct transitions")
	}
}

func TestQueueLifecycleFinalRefreshAllDedupesAndContinues(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	for _, id := range []string{"a1", "a2"} {
		rt.Enqueue(ctx, id, testEntry("d1"))
	}
	prov := &queueLifecycleFinalProvider{state: ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}}
	var errAgents []string
	f := NewLifecycleFinal(LifecycleFinalDeps{
		Runtime:   rt,
		Providers: prov.source(),
		OnError: func(agentID string, err error) {
			errAgents = append(errAgents, agentID)
		},
	})
	changed, err := f.RefreshAll(ctx, []string{"a1", "a1", "boom", "a2", ""})
	if err == nil {
		t.Fatal("RefreshAll err = nil, want first failure (boom)")
	}
	if !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("RefreshAll err = %v, want ErrLifecycleNotFound from boom", err)
	}
	if changed != 2 {
		t.Fatalf("changed = %d, want 2 (a1 deduped, a2)", changed)
	}
	if len(errAgents) != 2 || errAgents[0] != "boom" || errAgents[1] != "" {
		t.Fatalf("OnError agents = %v, want [boom empty]", errAgents)
	}
}

func TestQueueLifecycleFinalAnnounceableGuards(t *testing.T) {
	welcome := &queueLifecycleFinalWelcome{pending: map[string]bool{}}
	prov := ProviderLifecycleSourceFunc(func(context.Context, string) (ProviderLifecycleState, error) {
		return ProviderLifecycleState{Provider: "opencode"}, nil
	})
	member := MemberLeaveSourceFunc(func(context.Context, string) error { return nil })

	eq := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	tests := []struct {
		name string
		deps LifecycleFinalDeps
		want []string
	}{
		{"bare", LifecycleFinalDeps{}, nil},
		{"runtime only", LifecycleFinalDeps{Runtime: NewRuntime(nil)}, nil},
		{"providers only", LifecycleFinalDeps{Providers: prov},
			[]string{LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability}},
		{"delivery without creation", LifecycleFinalDeps{WelcomeDelivery: welcome}, nil},
		{"delivery with creation", LifecycleFinalDeps{WelcomeDelivery: welcome, CreationWired: true},
			[]string{LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability}},
		{"pending with creation but no delivery", LifecycleFinalDeps{WelcomePending: welcome, CreationWired: true}, nil},
		{"member only", LifecycleFinalDeps{MemberLeave: member},
			[]string{LifecycleMemberLeaveCapability}},
		{"all producers", LifecycleFinalDeps{Providers: prov, WelcomeDelivery: welcome, CreationWired: true, MemberLeave: member},
			[]string{LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability, LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability, LifecycleMemberLeaveCapability}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewLifecycleFinal(tt.deps)
			if got := f.AnnounceableCapabilities(); !eq(got, tt.want) {
				t.Fatalf("AnnounceableCapabilities = %v, want %v", got, tt.want)
			}
			if tt.want == nil && f.AnnounceableCapabilities() != nil {
				t.Fatal("empty guards must answer nil, not an empty slice")
			}
		})
	}

	// Fresh slice per call: mutating a returned slice must not
	// poison the next answer.
	all := NewLifecycleFinal(LifecycleFinalDeps{Providers: prov, WelcomeDelivery: welcome, CreationWired: true, MemberLeave: member})
	first := all.AnnounceableCapabilities()
	first[0] = "mutated"
	if again := all.AnnounceableCapabilities(); again[0] != LifecycleQueueHoldCapability {
		t.Fatalf("second call poisoned by caller mutation: %v", again)
	}
}

func TestQueueLifecycleFinalWelcomeAndMemberDelegation(t *testing.T) {
	ctx := context.Background()
	welcome := &queueLifecycleFinalWelcome{pending: map[string]bool{}}
	var left []string
	memberErr := error(nil)
	f := NewLifecycleFinal(LifecycleFinalDeps{
		WelcomePending:  welcome,
		WelcomeDelivery: welcome,
		MemberLeave: MemberLeaveSourceFunc(func(_ context.Context, memberID string) error {
			left = append(left, memberID)
			return memberErr
		}),
	})

	if f.WelcomePending(ctx, "a1") {
		t.Fatal("welcome pending before delivery")
	}
	turnID, queued, err := f.DeliverWelcome(ctx, "a1", "hello")
	if err != nil || turnID != "turn-final" || queued {
		t.Fatalf("DeliverWelcome = %q, %v, %v", turnID, queued, err)
	}
	if !f.WelcomePending(ctx, "a1") {
		t.Fatal("welcome not pending after delivery")
	}
	if !f.SkipWelcome("a1") || f.SkipWelcome("a1") {
		t.Fatal("SkipWelcome reporting wrong")
	}
	// Blank text is invalid before the source is consulted.
	before := welcome.deliveries
	if _, _, err := f.DeliverWelcome(ctx, "a1", "  "); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("blank welcome err = %v, want ErrLifecycleInvalid", err)
	}
	if welcome.deliveries != before {
		t.Fatal("source called for blank welcome")
	}

	if err := f.LeaveTeam(ctx, "m1"); err != nil {
		t.Fatalf("LeaveTeam: %v", err)
	}
	if len(left) != 1 || left[0] != "m1" {
		t.Fatalf("member source calls = %v, want [m1]", left)
	}
	memberErr = fmt.Errorf("gone: %w", ErrLifecycleNotFound)
	if err := f.LeaveTeam(ctx, "ghost"); !errors.Is(err, ErrLifecycleNotFound) {
		t.Fatalf("LeaveTeam ghost err = %v, want ErrLifecycleNotFound preserved", err)
	}
	if err := f.LeaveTeam(ctx, ""); !errors.Is(err, ErrLifecycleInvalid) {
		t.Fatalf("LeaveTeam empty err = %v, want ErrLifecycleInvalid", err)
	}
}

func TestQueueLifecycleFinalZeroAndNilSafety(t *testing.T) {
	ctx := context.Background()
	var nilFinal *LifecycleFinal
	zero := &LifecycleFinal{}

	for name, f := range map[string]*LifecycleFinal{"nil": nilFinal, "zero": zero} {
		if _, err := f.Refresh(ctx, "a1"); !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s Refresh err = %v, want ErrLifecycleUnavailable", name, err)
		}
		if _, err := f.Refresh(ctx, ""); !errors.Is(err, ErrLifecycleInvalid) {
			t.Fatalf("%s Refresh empty err = %v, want ErrLifecycleInvalid", name, err)
		}
		if f.Restart(ctx, "a1", "opencode") || f.Recover(ctx, "a1") || f.CancelSignIn(ctx, "a1") || f.SkipWelcome("a1") || f.WelcomePending(ctx, "a1") {
			t.Fatalf("%s reported a change without producers", name)
		}
		if _, _, err := f.DeliverWelcome(ctx, "a1", "hi"); !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s DeliverWelcome err = %v, want ErrLifecycleUnavailable", name, err)
		}
		if err := f.LeaveTeam(ctx, "m1"); !errors.Is(err, ErrLifecycleUnavailable) {
			t.Fatalf("%s LeaveTeam err = %v, want ErrLifecycleUnavailable", name, err)
		}
		if got := f.AnnounceableCapabilities(); got != nil {
			t.Fatalf("%s AnnounceableCapabilities = %v, want nil", name, got)
		}
		if snap := f.Snapshot(ctx, "a1"); snap.AgentID != "a1" || len(snap.Deliveries) != 0 {
			t.Fatalf("%s Snapshot = %+v, want empty a1", name, snap)
		}
		f.Stop() // must not panic
	}
	if nilFinal.Lifecycle() != nil {
		t.Fatal("nil Lifecycle() must answer nil")
	}
	if zero.Lifecycle() == nil {
		t.Fatal("zero Lifecycle() must answer a usable empty driver")
	}
	// Bare mounted final (no sources): Run refuses immediately.
	bare := NewLifecycleFinal(LifecycleFinalDeps{Runtime: NewRuntime(nil)})
	if err := bare.Run(ctx, func() []string { return []string{"a1"} }); !errors.Is(err, ErrLifecycleUnavailable) {
		t.Fatalf("bare Run err = %v, want ErrLifecycleUnavailable", err)
	}
}

func TestQueueLifecycleFinalRunStartStop(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	prov := &queueLifecycleFinalProvider{}
	emit := &queueLifecycleFinalEmitter{}
	f := NewLifecycleFinal(LifecycleFinalDeps{
		Runtime:         rt,
		Providers:       prov.source(),
		Emit:            emit.emit,
		RefreshInterval: 5 * time.Millisecond,
	})
	prov.set(ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}, nil)

	done := f.Start(ctx, func() []string { return []string{"a1"} })
	// Second Start is idempotent (same done channel, no new goroutine).
	if again := f.Start(ctx, func() []string { return nil }); again != done {
		t.Fatal("second Start returned a different done channel")
	}

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	waitFor("restart hold from polling", func() bool {
		_, ok := rt.CurrentHold("a1")
		return ok
	})
	if emit.count() == 0 {
		t.Fatal("polling never emitted the hold change")
	}

	prov.set(ProviderLifecycleState{Provider: "opencode"}, nil)
	waitFor("hold cleared by polling", func() bool {
		_, ok := rt.CurrentHold("a1")
		return !ok
	})

	f.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runner goroutine did not exit after Stop")
	}
	f.Stop() // idempotent

	// Run with a cancellable ctx returns ctx.Err() promptly.
	prov.set(ProviderLifecycleState{Provider: "opencode", ReplacingCLI: true}, nil)
	runCtx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- f.Run(runCtx, func() []string { return []string{"a1"} }) }()
	cancel()
	select {
	case err := <-runErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on ctx cancel")
	}
}
