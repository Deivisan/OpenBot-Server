package turns

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for ContextSessionWiring (context_final_wiring.go):
// the acquire -> compact -> reset -> release flow over a fake
// LiveSession (no agent process, no network, no real userData),
// typed-nil safety at every seam the coordinator touches, the deps
// helpers, slot exclusivity/fallback, and the announce gates with a
// proven-live session.

type contextFinalFakeSession struct {
	mu        sync.Mutex
	seq       int
	id        string
	resets    int
	ensures   int
	shutdowns int
}

func (f *contextFinalFakeSession) SessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id
}

func (f *contextFinalFakeSession) EnsureSession(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	if f.id == "" {
		f.seq++
		f.id = fmt.Sprintf("live-%d", f.seq)
	}
	return f.id, nil
}

func (f *contextFinalFakeSession) ResetSession() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets++
	f.id = ""
}

func (f *contextFinalFakeSession) Shutdown() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdowns++
}

func (f *contextFinalFakeSession) counts() (resets, ensures int, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resets, f.ensures, f.id
}

// contextFinalFakeOps is a preset ConvExtContextOps used to prove
// the Apply helpers REPLACE whatever the coordinator had before
// (one wiring, one ops instance).
type contextFinalFakeOps struct{}

func (contextFinalFakeOps) CompactAgentContext(_ context.Context, _, _ string) error {
	return nil
}

func (contextFinalFakeOps) CompactTaskContext(_ context.Context, _, _, _ string) error {
	return nil
}

func (contextFinalFakeOps) ClearAgentContext(_ context.Context, _, _ string) error { return nil }

func (contextFinalFakeOps) CompactChannelContext(_ context.Context, _, _, _ string) error {
	return nil
}

func contextFinalWiring(fake *contextFinalFakeSession) *ContextSessionWiring {
	return NewContextSessionWiring(ContextSessionWiringOptions{
		Factory:        func() acp.LiveSession { return fake },
		Cwd:            "/work",
		AcquireTimeout: 5 * time.Second,
	})
}

func TestContextFinalFlowAcquireCompactResetRelease(t *testing.T) {
	ctx := context.Background()
	fake := &contextFinalFakeSession{}
	w := contextFinalWiring(fake)
	defer w.CloseAll()

	if !w.Ready() {
		t.Fatal("wiring over a fake factory must be ready")
	}
	if w.Registry() == nil || w.Ops() == nil || w.Ops().Ready() != true {
		t.Fatal("ready wiring must expose registry and ready ops")
	}
	ops := w.Ops()
	if ops == nil {
		t.Fatal("Ops() is nil on a ready wiring")
	}

	// No turn has run yet: compact is the honest Bun 409 (no live
	// session, nothing fabricated), clear is a no-op success.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); !errors.Is(err, teamapi.ErrConvExtCompactUnavail) {
		t.Fatalf("compact before any turn err %v, want ErrConvExtCompactUnavail", err)
	}
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear before any turn err %v, want nil", err)
	}

	// A turn acquires the live session (test-double factory: the
	// session is held but carries no *acp.Client, so AcquireTurn
	// hands out the held turn and Client stays nil by contract).
	turn, err := w.AcquireTurn(ctx, "a1", "th1", nil)
	if err != nil {
		t.Fatalf("acquire turn: %v", err)
	}
	if !turn.RegistryBacked() {
		t.Fatal("turn without fallback over a live fake must be registry-backed")
	}
	if got := turn.SessionID(); got != "live-1" {
		t.Fatalf("turn session %q, want live-1", got)
	}
	if got := turn.Generation(); got != 1 {
		t.Fatalf("turn generation %d, want 1", got)
	}
	turn.Release()
	turn.Release() // idempotent

	// Compact in all three conv forms rotates the live session the
	// released turn left behind (generation 1 -> 4).
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact agent: %v", err)
	}
	if err := ops.CompactTaskContext(ctx, "a1", "task1", "th1"); err != nil {
		t.Fatalf("compact task: %v", err)
	}
	if err := ops.CompactChannelContext(ctx, "c1", "a1", "th1"); err != nil {
		t.Fatalf("compact channel: %v", err)
	}
	resets, ensures, id := fake.counts()
	if resets != 3 || ensures != 4 || id != "live-4" {
		t.Fatalf("after 3 compacts resets=%d ensures=%d id=%q, want 3/4/live-4", resets, ensures, id)
	}
	if sid, gen, live := w.Registry().Lookup("a1", "th1"); !live || sid != "live-4" || gen != 4 {
		t.Fatalf("lookup after compacts = %q/%d/%v, want live-4/4/true", sid, gen, live)
	}

	// Reset drops lazily: no new session is established until the
	// next prompt/compact, and the entry stays live-but-empty.
	if err := ops.ClearAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("clear live session: %v", err)
	}
	resets, ensures, id = fake.counts()
	if resets != 4 || ensures != 4 || id != "" {
		t.Fatalf("after clear resets=%d ensures=%d id=%q, want 4/4/\"\" (lazy drop)", resets, ensures, id)
	}
	turn2, err := w.AcquireTurn(ctx, "a1", "th1", nil)
	if err != nil {
		t.Fatalf("re-acquire after clear: %v", err)
	}
	if got := turn2.SessionID(); got != "" {
		t.Fatalf("session after clear %q, want \"\" until next ensure", got)
	}
	if got := turn2.Generation(); got != 5 {
		t.Fatalf("generation after clear %d, want 5", got)
	}
	turn2.Release()

	// Compact re-establishes eagerly on the same long-lived session.
	if err := ops.CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact after clear: %v", err)
	}
	resets, ensures, id = fake.counts()
	if resets != 5 || ensures != 5 || id != "live-5" {
		t.Fatalf("after re-compact resets=%d ensures=%d id=%q, want 5/5/live-5", resets, ensures, id)
	}

	// CloseAll retires the entry; later acquires answer closed.
	if removed := w.CloseAll(); removed != 1 {
		t.Fatalf("CloseAll removed %d, want 1", removed)
	}
	if _, err := w.AcquireTurn(ctx, "a1", "th1", nil); !errors.Is(err, acp.ErrContextSessionClosed) {
		t.Fatalf("acquire after CloseAll err %v, want ErrContextSessionClosed", err)
	}
}

func TestContextFinalWiringNilAndTypedNil(t *testing.T) {
	ctx := context.Background()

	// Nil wiring: every seam answers the feature-off state. The
	// interface assertions are the typed-nil trap guards: a typed
	// nil stored in ConvExtContextOps would announce capabilities
	// with no producer, so ContextOps() must be a true nil.
	var w *ContextSessionWiring
	if w.Ready() {
		t.Fatal("nil wiring Ready() = true")
	}
	if w.Registry() != nil || w.Ops() != nil {
		t.Fatal("nil wiring must expose nil registry/ops")
	}
	if ops := w.ContextOps(); ops != nil {
		t.Fatalf("nil wiring ContextOps() = %#v, want nil interface", ops)
	}
	if deps := w.Deps(); deps.Sessions != nil || deps.ContextOps != nil {
		t.Fatalf("nil wiring Deps() = %+v, want zero", deps)
	}
	if removed := w.CloseAll(); removed != 0 {
		t.Fatalf("nil wiring CloseAll() = %d, want 0", removed)
	}
	// Apply on a nil wiring REPLACES a preset ops with nil (one
	// producer rule: no stale ops survives a rewire to feature-off).
	conv := w.ApplyToConvExtDeps(teamapi.ConvExtDeps{ContextOps: contextFinalFakeOps{}})
	if conv.ContextOps != nil {
		t.Fatalf("nil wiring ApplyToConvExtDeps left ContextOps %#v, want nil", conv.ContextOps)
	}
	hist := w.ApplyToChatHistoryDeps(teamapi.ChatHistoryDeps{ContextOps: contextFinalFakeOps{}})
	if hist.ContextOps != nil {
		t.Fatalf("nil wiring ApplyToChatHistoryDeps left ContextOps %#v, want nil", hist.ContextOps)
	}
	if got := NewContextSessionWiringFromRegistry(nil); got != nil {
		t.Fatalf("NewContextSessionWiringFromRegistry(nil) = %v, want nil", got)
	}
	// Nil wiring acquire: no fallback -> sentinel error, no turn;
	// with fallback -> ephemeral turn plus the sentinel for logging.
	if turn, err := w.AcquireTurn(ctx, "a1", "th1", nil); turn != nil || !errors.Is(err, ErrContextSessionWiringUnavailable) {
		t.Fatalf("nil wiring acquire (no fallback) = %v/%v, want nil + wiring unavailable", turn, err)
	}
	turn, err := w.AcquireTurn(ctx, "a1", "th1", func() *acp.Client { return acp.NewFromEnv("test") })
	if !errors.Is(err, ErrContextSessionWiringUnavailable) {
		t.Fatalf("nil wiring acquire err %v, want wiring unavailable", err)
	}
	if turn == nil || turn.RegistryBacked() || turn.Client == nil {
		t.Fatalf("nil wiring fallback turn = %+v, want ephemeral with client", turn)
	}
	turn.Release()
	turn.Release()

	// A typed-nil prebuilt registry (concrete nil pointer) falls
	// through to the factory chain instead of building a dead wiring.
	var nilReg *acp.ContextSessionRegistry
	w2 := NewContextSessionWiring(ContextSessionWiringOptions{
		Registry: nilReg,
		Factory:  func() acp.LiveSession { return &contextFinalFakeSession{} },
	})
	defer w2.CloseAll()
	if !w2.Ready() {
		t.Fatal("wiring with typed-nil registry + factory must be ready (factory path)")
	}

	// A ClientFactory returning a typed-nil *acp.Client: the
	// registry rejects it as unavailable — no panic, no phantom
	// session — and AcquireTurn falls back ephemerally when asked.
	w3 := NewContextSessionWiring(ContextSessionWiringOptions{
		ClientFactory: func() *acp.Client {
			var c *acp.Client
			return c
		},
	})
	defer w3.CloseAll()
	if turn, err := w3.AcquireTurn(ctx, "a1", "th1", nil); turn != nil || !errors.Is(err, acp.ErrContextSessionUnavailable) {
		t.Fatalf("typed-nil client factory acquire = %v/%v, want nil + unavailable", turn, err)
	}
	fb, err := w3.AcquireTurn(ctx, "a1", "th1", func() *acp.Client { return acp.NewFromEnv("test") })
	if !errors.Is(err, acp.ErrContextSessionUnavailable) {
		t.Fatalf("typed-nil factory fallback err %v, want unavailable", err)
	}
	if fb == nil || fb.Client == nil || fb.RegistryBacked() {
		t.Fatalf("typed-nil factory fallback turn = %+v, want ephemeral", fb)
	}
	fb.Release()
	// A fallback that itself returns nil cannot run a turn: nil
	// turn plus the acquire error (never a nil-client turn).
	if turn, err := w3.AcquireTurn(ctx, "a1", "th1", func() *acp.Client { return nil }); turn != nil || err == nil {
		t.Fatalf("nil fallback acquire = %v/%v, want nil turn + error", turn, err)
	}
}

func TestContextFinalWiringDepsHelpers(t *testing.T) {
	fake := &contextFinalFakeSession{}
	w := contextFinalWiring(fake)
	defer w.CloseAll()

	changed := func(string, int64) {}
	base := teamapi.ConvExtDeps{
		ContextOps:       contextFinalFakeOps{},
		OnChannelChanged: changed,
	}
	got := w.ApplyToConvExtDeps(base)
	adapter, ok := got.ContextOps.(*teamapi.PromptsExtContextOps)
	if !ok || adapter != w.Ops() {
		t.Fatalf("ApplyToConvExtDeps ops = %#v, want the wiring ops instance", got.ContextOps)
	}
	if got.OnChannelChanged == nil {
		t.Fatal("ApplyToConvExtDeps dropped unrelated deps fields")
	}
	hist := w.ApplyToChatHistoryDeps(teamapi.ChatHistoryDeps{ContextOps: contextFinalFakeOps{}})
	histAdapter, ok := hist.ContextOps.(*teamapi.PromptsExtContextOps)
	if !ok || histAdapter != w.Ops() {
		t.Fatalf("ApplyToChatHistoryDeps ops = %#v, want the same wiring instance", hist.ContextOps)
	}
	deps := w.Deps()
	if deps.Sessions != w.Registry() {
		t.Fatal("Deps().Sessions must be the wiring registry")
	}
	if ops, ok := deps.ContextOps.(*teamapi.PromptsExtContextOps); !ok || ops != w.Ops() {
		t.Fatalf("Deps().ContextOps = %#v, want the wiring ops instance", deps.ContextOps)
	}
}

func TestContextFinalAcquireTurnExclusivityAndFallback(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var made []*contextFinalFakeSession
	w := NewContextSessionWiring(ContextSessionWiringOptions{
		Factory: func() acp.LiveSession {
			f := &contextFinalFakeSession{}
			mu.Lock()
			made = append(made, f)
			mu.Unlock()
			return f
		},
		AcquireTimeout: 5 * time.Second,
	})
	defer w.CloseAll()

	held, err := w.AcquireTurn(ctx, "a1", "th1", nil)
	if err != nil {
		t.Fatalf("acquire th1: %v", err)
	}
	// Same thread, cancelled ctx: the slot is held, so the acquire
	// answers the cancellation (turn-startable error, errors.Is
	// keeps it recognizable) and no turn without a fallback.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if turn, err := w.AcquireTurn(cancelled, "a1", "th1", nil); turn != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("contended acquire = %v/%v, want nil + context.Canceled", turn, err)
	}
	// With a fallback the same contention still runs the turn
	// ephemerally, carrying the cancellation for the log line.
	fb, err := w.AcquireTurn(cancelled, "a1", "th1", func() *acp.Client { return acp.NewFromEnv("test") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("contended fallback err %v, want context.Canceled", err)
	}
	if fb == nil || fb.Client == nil || fb.RegistryBacked() {
		t.Fatalf("contended fallback turn = %+v, want ephemeral", fb)
	}
	fb.Release()

	// A different thread is a different slot: acquirable while th1
	// is held.
	other, err := w.AcquireTurn(ctx, "a1", "th2", nil)
	if err != nil {
		t.Fatalf("acquire th2 while th1 held: %v", err)
	}
	other.Release()
	held.Release()

	// Invalid keys are errors, never fabricated sessions.
	if turn, err := w.AcquireTurn(ctx, "", "th1", nil); turn != nil || !errors.Is(err, acp.ErrContextSessionInvalidKey) {
		t.Fatalf("empty agent acquire = %v/%v, want nil + invalid key", turn, err)
	}
	// After release the slot is free again.
	again, err := w.AcquireTurn(ctx, "a1", "th1", nil)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	again.Release()
}

func TestContextFinalAnnounceGateWithLiveSession(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	sqlStore := teamapi.NewSQLStore(db)
	channels := teamapi.NewChannelStore(db, func(context.Context, string) (bool, error) { return false, nil })

	announced := func(router *teamapi.Router) map[string]bool {
		set := map[string]bool{}
		for _, name := range router.Capabilities() {
			set[name] = true
		}
		return set
	}

	fake := &contextFinalFakeSession{}
	w := contextFinalWiring(fake)
	defer w.CloseAll()

	// The gated moment: with the wiring ops + channels, WithConvExt
	// announces all three capabilities — but only the live-session
	// proof below makes that announcement true (compact before any
	// turn still answers the honest 409).
	router := teamapi.NewRouter(sqlStore, "test")
	router.WithConvExt(sqlStore, w.ApplyToConvExtDeps(teamapi.ConvExtDeps{Channels: channels}))
	set := announced(router)
	for _, name := range []string{
		teamapi.ConvExtContextCompactCapability,
		teamapi.ConvExtContextResetCapability,
		teamapi.ConvExtChatHistoryCapability,
	} {
		if !set[name] {
			t.Fatalf("%s not announced with wiring ops + channels", name)
		}
	}
	router.WithChatHistoryCapabilities(w.ApplyToChatHistoryDeps(teamapi.ChatHistoryDeps{
		Store:    sqlStore,
		Channels: channels,
	}))
	if set = announced(router); !set[teamapi.ConvExtChatHistoryCapability] {
		t.Fatal("chat-history-v1 lost after WithChatHistoryCapabilities with wiring ops")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Honest-off regression: no wiring ops -> nothing announced.
	router2 := teamapi.NewRouter(sqlStore, "test")
	var nilWiring *ContextSessionWiring
	router2.WithConvExt(sqlStore, nilWiring.ApplyToConvExtDeps(teamapi.ConvExtDeps{Channels: channels}))
	set2 := announced(router2)
	for _, name := range []string{
		teamapi.ConvExtContextCompactCapability,
		teamapi.ConvExtContextResetCapability,
		teamapi.ConvExtChatHistoryCapability,
	} {
		if set2[name] {
			t.Fatalf("%s announced without ops (typed-nil leak)", name)
		}
	}

	// Live-session proof: compact refuses before a turn runs on the
	// registry, then succeeds (rotation) once AcquireTurn+Release
	// left a live session behind.
	if err := w.Ops().CompactAgentContext(ctx, "a1", "th1"); !errors.Is(err, teamapi.ErrConvExtCompactUnavail) {
		t.Fatalf("compact before turn err %v, want unavailable", err)
	}
	turn, err := w.AcquireTurn(ctx, "a1", "th1", nil)
	if err != nil {
		t.Fatalf("acquire turn: %v", err)
	}
	turn.Release()
	if err := w.Ops().CompactAgentContext(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact with live session: %v", err)
	}
	if _, gen, live := w.Registry().Lookup("a1", "th1"); !live || gen != 2 {
		t.Fatalf("lookup after live compact gen=%d live=%v, want 2/true", gen, live)
	}
}
