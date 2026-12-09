package teamapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Hermetic tests for the context-session port (context_session_port.go):
// sentinel translation over a fake registry, nil/typed-nil safety, and
// an end-to-end run over the REAL acp registry with a fake LiveSession
// (no agent process, no network, no real userData).

// contextSessionFakeRegistry is the in-memory ContextSessionRegistry.
type contextSessionFakeRegistry struct {
	mu           sync.Mutex
	compactErr   error
	resetErr     error
	compactCalls []string
	resetCalls   []string
}

func (f *contextSessionFakeRegistry) Compact(_ context.Context, agentID, threadID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compactCalls = append(f.compactCalls, agentID+"|"+threadID)
	return f.compactErr
}

func (f *contextSessionFakeRegistry) Reset(_ context.Context, agentID, threadID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetCalls = append(f.resetCalls, agentID+"|"+threadID)
	return f.resetErr
}

func TestContextSessionPortNilAndTypedNil(t *testing.T) {
	if port := NewContextSessionPort(nil); port != nil {
		t.Fatalf("NewContextSessionPort(nil) = %v, want nil", port)
	}
	var typedNil *acp.ContextSessionRegistry
	if port := NewContextSessionPort(typedNil); port != nil {
		t.Fatalf("NewContextSessionPort(typed nil) = %v, want nil (typed-nil trap)", port)
	}
	if ops := NewContextSessionOps(nil); ops != nil {
		t.Fatalf("NewContextSessionOps(nil) = %v, want nil", ops)
	}
	if ops := NewContextSessionOps(typedNil); ops != nil {
		t.Fatalf("NewContextSessionOps(typed nil) = %v, want nil", ops)
	}
	var nilPort *ContextSessionPort
	if nilPort.Ready() {
		t.Fatal("nil port Ready() = true, want false")
	}
	ctx := context.Background()
	if err := nilPort.CompactSession(ctx, "a1", "th1"); !errors.Is(err, ErrPromptsExtSessionUnavailable) {
		t.Fatalf("nil port compact err %v, want ErrPromptsExtSessionUnavailable", err)
	}
}

func TestContextSessionPortTranslation(t *testing.T) {
	ctx := context.Background()
	reg := &contextSessionFakeRegistry{}
	port := NewContextSessionPort(reg)
	if port == nil || !port.Ready() {
		t.Fatal("port over a fake registry must be ready")
	}

	// Registry unavailable (raw and wrapped) -> seam sentinel, so the
	// PromptsExtContextOps adapter answers the Bun 409, not a 500.
	reg.mu.Lock()
	reg.compactErr = acp.ErrContextSessionUnavailable
	reg.resetErr = fmt.Errorf("registry: %w", acp.ErrContextSessionUnavailable)
	reg.mu.Unlock()
	if err := port.CompactSession(ctx, "a1", "th1"); !errors.Is(err, ErrPromptsExtSessionUnavailable) {
		t.Fatalf("compact unavailable err %v, want ErrPromptsExtSessionUnavailable", err)
	}
	if err := port.ResetSession(ctx, "a1", "th1"); !errors.Is(err, ErrPromptsExtSessionUnavailable) {
		t.Fatalf("reset unavailable err %v, want ErrPromptsExtSessionUnavailable", err)
	}

	// Generic failures stay wrapped and errors.Is-visible (a cancelled
	// ctx must survive to the adapter/route).
	boom := errors.New("boom")
	reg.mu.Lock()
	reg.compactErr = boom
	reg.resetErr = context.Canceled
	reg.mu.Unlock()
	if err := port.CompactSession(ctx, "a1", "th1"); !errors.Is(err, boom) {
		t.Fatalf("compact generic err %v, want wrap of boom", err)
	}
	if err := port.ResetSession(ctx, "a1", "th1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("reset canceled err %v, want wrap of context.Canceled", err)
	}
}

// contextSessionPortFakeSession is a LiveSession fake for the real
// registry end-to-end test (teamapi side; the acp package has its own).
type contextSessionPortFakeSession struct {
	mu      sync.Mutex
	seq     int
	id      string
	resets  int
	ensures int
}

func (f *contextSessionPortFakeSession) SessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id
}

func (f *contextSessionPortFakeSession) EnsureSession(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	if f.id == "" {
		f.seq++
		f.id = fmt.Sprintf("live-%d", f.seq)
	}
	return f.id, nil
}

func (f *contextSessionPortFakeSession) ResetSession() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets++
	f.id = ""
}

func (f *contextSessionPortFakeSession) Shutdown() {}

func TestContextSessionPortRealRegistryEndToEnd(t *testing.T) {
	ctx := context.Background()
	fake := &contextSessionPortFakeSession{}
	reg := acp.NewContextSessionRegistry(acp.ContextSessionRegistryOptions{
		Factory:        func() acp.LiveSession { return fake },
		Cwd:            "/work",
		AcquireTimeout: 5 * time.Second,
	})
	ops := NewContextSessionOps(reg)
	if ops == nil || !ops.Ready() {
		t.Fatal("ops over the real registry must be ready")
	}
	defer reg.CloseAll()

	// No live turn session yet: compact is the Bun 409 refusal via
	// the adapter (registry unavailable -> seam sentinel -> adapter),
	// clear is a no-op success. Nothing was fabricated.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != ErrConvExtCompactUnavail {
		t.Fatalf("compact without live session err %v, want ErrConvExtCompactUnavail", err)
	}
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear without live session err %v, want nil", err)
	}

	// A turn ran on the registry session (the coordinator adoption
	// path): acquire, use, release — the session stays live.
	handle, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("registry acquire: %v", err)
	}
	if got := handle.SessionID(); got != "live-1" {
		t.Fatalf("live session %q, want live-1", got)
	}
	handle.Release()

	// Compact (all three conv forms) rotates the live session.
	for name, call := range map[string]func() error{
		"agent":   func() error { return ops.CompactAgentContext(ctx, "a1", "th1") },
		"task":    func() error { return ops.CompactTaskContext(ctx, "a1", "task1", "th1") },
		"channel": func() error { return ops.CompactChannelContext(ctx, "c1", "a1", "th1") },
	} {
		if err := call(); err != nil {
			t.Fatalf("compact %s over live session: %v", name, err)
		}
	}
	fake.mu.Lock()
	resets, ensures, id := fake.resets, fake.ensures, fake.id
	fake.mu.Unlock()
	if resets != 3 || ensures != 4 || id != "live-4" {
		t.Fatalf("after 3 compacts resets=%d ensures=%d id=%q, want 3/4/live-4", resets, ensures, id)
	}

	// Clear drops lazily; the next compact re-establishes eagerly.
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear live session: %v", err)
	}
	fake.mu.Lock()
	resets, ensures, id = fake.resets, fake.ensures, fake.id
	fake.mu.Unlock()
	if resets != 4 || ensures != 4 || id != "" {
		t.Fatalf("after clear resets=%d ensures=%d id=%q, want 4/4/\"\" (lazy drop)", resets, ensures, id)
	}
}

func TestContextSessionPortAnnounceGate(t *testing.T) {
	announcedSet := func(router *Router) map[string]bool {
		set := map[string]bool{}
		for _, name := range router.Capabilities() {
			set[name] = true
		}
		return set
	}

	// With the real-registry ops, WithConvExt announces compact/reset
	// (the conv_ext gate: non-nil ContextOps). Chat-history stays off
	// without channels in this fixture — its gate also needs the
	// channel store, which the daemon already passes.
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	reg := acp.NewContextSessionRegistry(acp.ContextSessionRegistryOptions{
		Factory: func() acp.LiveSession { return &contextSessionPortFakeSession{} },
	})
	defer reg.CloseAll()
	ops := NewContextSessionOps(reg)
	if ops == nil {
		t.Fatal("ops over the real registry must be non-nil")
	}
	router.WithConvExt(sqlStore, ConvExtDeps{ContextOps: ops})
	set := announcedSet(router)
	for _, name := range []string{ConvExtContextCompactCapability, ConvExtContextResetCapability} {
		if !set[name] {
			t.Fatalf("%s not announced with the registry ops wired", name)
		}
	}
	if set[ConvExtChatHistoryCapability] {
		t.Fatal("chat-history-v1 announced without channels; its gate must also need the channel store")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// And the nil path stays honest: no registry -> no ops -> the
	// nil-checked local keeps compact/reset unannounced.
	sqlStore2, _ := sqlStoreFixture(t)
	router2 := NewRouter(sqlStore2, "test")
	if got := NewContextSessionOps(nil); got != nil {
		t.Fatalf("NewContextSessionOps(nil) = %v, want nil", got)
	}
	router2.WithConvExt(sqlStore2, ConvExtDeps{})
	set2 := announcedSet(router2)
	if set2[ConvExtContextCompactCapability] || set2[ConvExtContextResetCapability] {
		t.Fatal("compact/reset announced without ops")
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate (nil ops): %v", err)
	}
}
