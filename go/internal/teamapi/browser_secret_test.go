package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Hermetic tests for the browser-secret pending registry: no
// browser, no network, vaults only under t.TempDir(), passwords are
// fake sentinels that must never survive into a resolution, event,
// snapshot or error text.

const browserSecretTestPassword = "browser-secret-test-pw"

type browserSecretFakePrepared struct {
	mu         sync.Mutex
	outcome    string
	err        error
	block      chan struct{}
	entered    chan struct{}
	submits    int
	cancels    int
	lastSecret string
	lastFill   bool
	submitDone bool
}

func newBrowserSecretFakePrepared(outcome string) *browserSecretFakePrepared {
	return &browserSecretFakePrepared{outcome: outcome, entered: make(chan struct{}, 1)}
}

func (f *browserSecretFakePrepared) Submit(_ context.Context, secret string, vaultFill bool) (string, error) {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits++
	f.lastSecret = secret
	f.lastFill = vaultFill
	f.submitDone = true
	outcome := f.outcome
	if outcome == "" {
		outcome = BrowserSecretSubmitOutcomeSubmitted
	}
	return outcome, f.err
}

func (f *browserSecretFakePrepared) Cancel() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
}

func (f *browserSecretFakePrepared) stats() (submits, cancels int, secret string, fill, done bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submits, f.cancels, f.lastSecret, f.lastFill, f.submitDone
}

type browserSecretFakeSaver struct {
	mu    sync.Mutex
	calls int
	err   error
	last  BrowserSecretTypedLoginSave
}

func (f *browserSecretFakeSaver) SaveTypedLogin(_ context.Context, in BrowserSecretTypedLoginSave) (BrowserSecretVaultSaveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = in
	if f.err != nil {
		return BrowserSecretVaultSaveResult{}, f.err
	}
	return BrowserSecretVaultSaveResult{ID: "login-1", Name: "example.com", Created: true, Changed: true}, nil
}

func (f *browserSecretFakeSaver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type browserSecretClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *browserSecretClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *browserSecretClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type browserSecretCapture struct {
	mu        sync.Mutex
	resolved  []BrowserSecretResolution
	takeovers []BrowserSecretTakeoverEvent
}

func (c *browserSecretCapture) onResolved(r BrowserSecretResolution) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resolved = append(c.resolved, r)
}

func (c *browserSecretCapture) onTakeover(e BrowserSecretTakeoverEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.takeovers = append(c.takeovers, e)
}

func browserSecretInput(requestID, method string, prepared BrowserSecretPrepared) BrowserSecretPendingInput {
	return BrowserSecretPendingInput{
		RequestID: json.RawMessage(requestID),
		AgentID:   "a1",
		ThreadID:  "t1",
		TurnID:    "turn-1",
		TabID:     "tab-1",
		Secret:    BrowserSecretWire{Method: method, Origin: "https://example.com", Digits: 6},
		Username:  "ada",
		Prepared:  prepared,
	}
}

func browserSecretMustRegister(t *testing.T, reg *BrowserSecretRegistry, in BrowserSecretPendingInput) *BrowserSecretHandle {
	t.Helper()
	handle, err := reg.Register(in)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if handle == nil || handle.Done() == nil {
		t.Fatal("Register returned a nil handle")
	}
	return handle
}

func browserSecretResolution(t *testing.T, handle *BrowserSecretHandle) BrowserSecretResolution {
	t.Helper()
	select {
	case resolution := <-handle.Done():
		return resolution
	default:
		t.Fatal("no resolution delivered")
		return BrowserSecretResolution{}
	}
}

func browserSecretNoResolution(t *testing.T, handle *BrowserSecretHandle) {
	t.Helper()
	select {
	case resolution := <-handle.Done():
		t.Fatalf("unexpected resolution %+v", resolution)
	default:
	}
}

func browserSecretAssertNoSecret(t *testing.T, what string, value any) {
	t.Helper()
	rendered := fmt.Sprintf("%#v", value)
	if strings.Contains(rendered, browserSecretTestPassword) || strings.Contains(rendered, "boom") {
		t.Errorf("%s leaks secret or submit error text: %s", what, rendered)
	}
}

func browserSecretRouter(t *testing.T, reg *BrowserSecretRegistry) (*Router, []string) {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	var announced []string
	if reg != nil {
		announced = router.WithBrowserSecretVaultRegistry(reg)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	return router, announced
}

func TestBrowserSecretRegistryRespondAndSaveVaultRoundTrip(t *testing.T) {
	v, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	clock := &browserSecretClock{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	capture := &browserSecretCapture{}
	reg := NewBrowserSecretRegistryWithVault(v, BrowserSecretRegistryOptions{
		Now:        clock.Now,
		OnResolved: capture.onResolved,
	})
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	handle := browserSecretMustRegister(t, reg, browserSecretInput(`"req-1"`, "password", prepared))

	router, announced := browserSecretRouter(t, reg)
	if !browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want browser-secret-vault-v1 with registry+vault", announced)
	}
	if !browserTailContains(router.Capabilities(), BrowserSecretVaultCapability) {
		t.Fatalf("capabilities = %v, want browser-secret-vault-v1 announced", router.Capabilities())
	}

	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	if result.Status != 200 {
		t.Fatalf("status %d (body %s), want 200 {}", result.Status, browserEmptyBodyText(t, result))
	}
	if body := browserEmptyBodyText(t, result); body != `{}` {
		t.Errorf("body = %s, want exactly {}", body)
	}

	submits, cancels, secret, fill, _ := prepared.stats()
	if submits != 1 || secret != browserSecretTestPassword || fill {
		t.Errorf("prepared submits=%d secret!=sentinel fill=%v, want 1 submit of typed secret, no fill", submits, fill)
	}
	if cancels != 1 {
		t.Errorf("prepared cancels = %d, want exactly 1 on resolve", cancels)
	}

	resolution := browserSecretResolution(t, handle)
	if resolution.Decision != BrowserSecretResolutionComplete || resolution.Outcome != BrowserSecretOutcomeSubmitted {
		t.Errorf("resolution = %+v, want complete/submitted", resolution)
	}
	if !strings.Contains(resolution.VaultNote, "saved this password in the Vault as login") {
		t.Errorf("VaultNote = %q, want saved-login note", resolution.VaultNote)
	}
	browserSecretAssertNoSecret(t, "resolution", resolution)
	if reg.Len() != 0 || len(reg.Snapshot()) != 0 {
		t.Errorf("registry not drained after submit: len=%d snapshot=%v", reg.Len(), reg.Snapshot())
	}

	// The vault core holds the typed login, sealed, for agent a1's
	// username ada at the example.com origin.
	found := false
	for _, item := range v.State().Items {
		if item.Kind == vault.KindLogin && item.Username == "ada" {
			stored, err := v.Reveal(item.ID, vault.FieldPassword)
			if err != nil {
				t.Fatalf("Reveal: %v", err)
			}
			if stored != browserSecretTestPassword {
				t.Errorf("stored password mismatch")
			}
			found = true
		}
	}
	if !found {
		t.Errorf("vault has no login for ada; items = %+v", v.State().Items)
	}

	// A second answer for the consumed request is the 409 inactive.
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
	if submits, _, _, _, _ := prepared.stats(); submits != 1 {
		t.Errorf("prepared submits after inactive replay = %d, want 1", submits)
	}
	if err := reg.Respond(context.Background(), BrowserSecretResponse{
		RequestID: json.RawMessage(`"req-1"`), AgentID: "a1",
		Decision: BrowserSecretDecisionSubmit, Secret: browserSecretTestPassword, SaveToVault: true,
	}); !errors.Is(err, ErrBrowserTailSecretInactive) {
		t.Errorf("replay Respond err = %v, want ErrBrowserTailSecretInactive", err)
	}
}

func TestBrowserSecretRegistryAttachOnlyWithVaultBackedRegistry(t *testing.T) {
	cases := []struct {
		name string
		reg  *BrowserSecretRegistry
	}{
		{"nil registry", nil},
		{"no saver", NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})},
		{"nil vault", NewBrowserSecretRegistryWithVault(nil, BrowserSecretRegistryOptions{})},
		{"typed nil saver", NewBrowserSecretRegistry(BrowserSecretRegistryOptions{
			VaultSaver: (*browserSecretVaultSaverAdapter)(nil),
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router, announced := browserSecretRouter(t, tc.reg)
			if browserTailContains(announced, BrowserSecretVaultCapability) {
				t.Fatalf("announced = %v, want no announcement", announced)
			}
			if browserTailContains(router.Capabilities(), BrowserSecretVaultCapability) {
				t.Errorf("capabilities announce browser-secret-vault-v1 without vault-backed registry: %v", router.Capabilities())
			}
			peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
			result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
				json.RawMessage(`{"requestId":"r","agentId":"a1","secret":"x"}`))
			browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
		})
	}

	// Positive control: a live registry with a saver announces even
	// before any hold exists (Bun gates on the vault option, not on
	// a pending entry).
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
	router, announced := browserSecretRouter(t, reg)
	if !browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want browser-secret-vault-v1", announced)
	}
	if !browserTailContains(router.Capabilities(), BrowserSecretVaultCapability) {
		t.Errorf("capabilities = %v, want browser-secret-vault-v1", router.Capabilities())
	}
	// Typed-nil registry must not panic the gate.
	var nilReg *BrowserSecretRegistry
	if got := router.WithBrowserSecretVaultRegistry(nilReg); got != nil {
		t.Errorf("typed-nil attach = %v, want nil", got)
	}
}

func TestBrowserSecretRegistryAttachBeforeBrowserTailStore(t *testing.T) {
	// Coordinator order: helper first (secret seam installs), then
	// the daemon's tail call with the remote-chat store. Both
	// surfaces must survive the second call.
	saver := &browserSecretFakeSaver{}
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: saver})
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	handle := browserSecretMustRegister(t, reg, browserSecretInput(`"req-1"`, "password", prepared))

	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	first := router.WithBrowserSecretVaultRegistry(reg)
	second := router.WithBrowserTailCapabilities(BrowserTailOptions{
		RemoteChatContent: NewBrowserTailRemoteChatContentStore(""),
	})
	if !browserTailContains(first, BrowserSecretVaultCapability) {
		t.Fatalf("first attach = %v, want browser-secret-vault-v1", first)
	}
	if !browserTailContains(second, RemoteChatContentCapability) {
		t.Fatalf("second attach = %v, want remote-chat-content-v1", second)
	}
	for _, capability := range []string{BrowserSecretVaultCapability, RemoteChatContentCapability} {
		if !browserTailContains(router.Capabilities(), capability) {
			t.Errorf("capabilities = %v, want %s announced", router.Capabilities(), capability)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	if result.Status != 200 {
		t.Fatalf("secret route after tail attach: status %d (body %s), want 200", result.Status, browserEmptyBodyText(t, result))
	}
	if r := browserSecretResolution(t, handle); r.Outcome != BrowserSecretOutcomeSubmitted {
		t.Errorf("resolution = %+v, want submitted", r)
	}
	result = router.Dispatch(context.Background(), "POST", "/v1/host/remote-chat-content", nil)
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)
}

func TestBrowserSecretRegistryRouteGatesForcedSubmitAndInactive(t *testing.T) {
	saver := &browserSecretFakeSaver{}
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: saver})
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	browserSecretMustRegister(t, reg, browserSecretInput(`"req-1"`, "password", prepared))
	router, _ := browserSecretRouter(t, reg)
	ctx := context.Background()
	body := json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"` + browserSecretTestPassword + `"}`)

	// Handoff claim first, then vault claim (Bun order).
	result := router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save",
		browserEmptyPeer(BrowserSecretVaultCapability), body)
	browserEmptyExpect(t, result, 400, browserEmptySecureAuthUnsupportedText)
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save",
		browserEmptyPeer(BrowserSecretHandoffCapability), body)
	browserEmptyExpect(t, result, 400, browserEmptyVaultUnsupportedText)
	if submits, _, _, _, _ := prepared.stats(); submits != 0 {
		t.Fatalf("prepared submits behind failed gates = %d, want 0", submits)
	}

	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	// Wrong agent: 409, hold untouched.
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a2","secret":"`+browserSecretTestPassword+`"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
	// Unknown request: 409.
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"nope","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
	// Forced submit: a wire "cancel" decision with no secret is a
	// malformed submit, not a cancellation — Bun overwrites the
	// decision before parsing.
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","decision":"cancel"}`))
	browserEmptyExpect(t, result, 400, "Invalid secure authentication response.")
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1"}`))
	browserEmptyExpect(t, result, 400, "Invalid secure authentication response.")
	if submits, _, _, _, _ := prepared.stats(); submits != 0 {
		t.Fatalf("prepared submits after malformed bodies = %d, want 0", submits)
	}
	if reg.Len() != 1 {
		t.Fatalf("hold consumed by rejected answers: len=%d, want 1", reg.Len())
	}

	// A wire "takeover" decision is likewise forced to submit.
	result = router.DispatchPeer(ctx, "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","decision":"takeover","secret":"`+browserSecretTestPassword+`"}`))
	if result.Status != 200 {
		t.Fatalf("forced submit status %d (body %s), want 200", result.Status, browserEmptyBodyText(t, result))
	}
	if saver.callCount() != 1 {
		t.Errorf("saver calls = %d, want 1 (forced submit saved)", saver.callCount())
	}
	if reg.Len() != 0 {
		t.Errorf("hold still pending after submitted forced submit: len=%d", reg.Len())
	}
}

func TestBrowserSecretRegistryCancelAndTakeoverFlows(t *testing.T) {
	ctx := context.Background()

	t.Run("cancel resolves and cancels prepared once", func(t *testing.T) {
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
		prepared := newBrowserSecretFakePrepared("")
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		if err := reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Decision: BrowserSecretDecisionCancel,
		}); err != nil {
			t.Fatalf("Respond cancel: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Decision != BrowserSecretResolutionCancel || resolution.Outcome != BrowserSecretOutcomeCancelled || !resolution.PersonCancelled {
			t.Errorf("resolution = %+v, want cancel/cancelled/personCancelled", resolution)
		}
		submits, cancels, _, _, _ := prepared.stats()
		if submits != 0 || cancels != 1 {
			t.Errorf("prepared submits=%d cancels=%d, want 0/1", submits, cancels)
		}
		if reg.Len() != 0 {
			t.Errorf("len = %d, want 0", reg.Len())
		}
	})

	t.Run("takeover decision converts and keeps the hold", func(t *testing.T) {
		capture := &browserSecretCapture{}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{OnTakeover: capture.onTakeover})
		prepared := newBrowserSecretFakePrepared("")
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r2"`, "password", prepared))
		if err := reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"r2"`), AgentID: "a1", Decision: BrowserSecretDecisionTakeover,
		}); err != nil {
			t.Fatalf("Respond takeover: %v", err)
		}
		browserSecretNoResolution(t, handle)
		if reg.Len() != 1 {
			t.Fatalf("len = %d, want converted hold still pending", reg.Len())
		}
		wires := reg.Snapshot()
		if len(wires) != 1 || wires[0].Secret != nil || wires[0].VaultSkip != "" {
			t.Errorf("snapshot after takeover = %+v, want one hold with secret cleared", wires)
		}
		if len(capture.takeovers) != 1 || capture.takeovers[0].Secret != nil {
			t.Errorf("takeover events = %+v, want one secret-less event", capture.takeovers)
		}
		// Secret answers are now inactive; manual completion resolves.
		if err := reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"r2"`), AgentID: "a1",
			Decision: BrowserSecretDecisionSubmit, Secret: browserSecretTestPassword,
		}); !errors.Is(err, ErrBrowserTailSecretInactive) {
			t.Errorf("submit after conversion err = %v, want inactive", err)
		}
		if err := reg.ResolveTakeover(json.RawMessage(`"r2"`), "a1", BrowserSecretResolutionComplete); err != nil {
			t.Fatalf("ResolveTakeover: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Decision != BrowserSecretResolutionComplete || resolution.Outcome != BrowserSecretOutcomeCompleted || resolution.VaultNotSaved {
			t.Errorf("resolution = %+v, want complete/completed, not vaultNotSaved", resolution)
		}
		if _, cancels, _, _, _ := prepared.stats(); cancels != 1 {
			t.Errorf("prepared cancels = %d, want exactly 1 across conversion+resolve", cancels)
		}
	})
}

func TestBrowserSecretRegistrySubmitOutcomes(t *testing.T) {
	ctx := context.Background()

	t.Run("failed submit converts with requiresReload and vaultNotSaved", func(t *testing.T) {
		capture := &browserSecretCapture{}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{OnTakeover: capture.onTakeover})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeTakeover)
		prepared.err = fmt.Errorf("boom %s", browserSecretTestPassword)
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("RespondAndSave on failed submit: %v (route must still succeed)", err)
		}
		if reg.Len() != 1 {
			t.Fatalf("len = %d, want converted hold pending", reg.Len())
		}
		wires := reg.Snapshot()
		if len(wires) != 1 || wires[0].Secret == nil || !wires[0].Secret.RequiresReload {
			t.Fatalf("snapshot = %+v, want secret metadata with requiresReload", wires)
		}
		if len(capture.takeovers) != 1 || capture.takeovers[0].Secret == nil || !capture.takeovers[0].Secret.RequiresReload {
			t.Fatalf("takeover events = %+v, want requiresReload event", capture.takeovers)
		}
		browserSecretAssertNoSecret(t, "takeover event", capture.takeovers[0])
		if err := reg.ResolveTakeover(json.RawMessage(`"r1"`), "a1", BrowserSecretResolutionComplete); err != nil {
			t.Fatalf("ResolveTakeover: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if !resolution.VaultNotSaved || !resolution.SecureInputFailed {
			t.Errorf("resolution = %+v, want vaultNotSaved+secureInputFailed", resolution)
		}
		if resolution.VaultNote != browserSecretTypedPasswordNotSaved {
			t.Errorf("VaultNote = %q, want typed-not-saved text", resolution.VaultNote)
		}
		browserSecretAssertNoSecret(t, "resolution", resolution)
	})

	t.Run("vaultNotSaved note also rides a cancel resolution", func(t *testing.T) {
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeTakeover)
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("RespondAndSave: %v", err)
		}
		if err := reg.ResolveTakeover(json.RawMessage(`"r1"`), "a1", BrowserSecretResolutionCancel); err != nil {
			t.Fatalf("ResolveTakeover cancel: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Decision != BrowserSecretResolutionCancel || !resolution.VaultNotSaved ||
			resolution.VaultNote != browserSecretTypedPasswordNotSaved {
			t.Errorf("resolution = %+v, want cancel + vaultNotSaved note", resolution)
		}
	})

	t.Run("otp submit never saves to vault", func(t *testing.T) {
		saver := &browserSecretFakeSaver{}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: saver})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "otp", prepared))
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: "123456",
		}); err != nil {
			t.Fatalf("RespondAndSave: %v", err)
		}
		if saver.callCount() != 0 {
			t.Errorf("saver calls = %d, want 0 for otp method", saver.callCount())
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Outcome != BrowserSecretOutcomeSubmitted || resolution.VaultNote != "" {
			t.Errorf("resolution = %+v, want submitted with no vault note", resolution)
		}
	})

	t.Run("vault fill submit notes the fill and skips the saver", func(t *testing.T) {
		saver := &browserSecretFakeSaver{}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: saver})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
		in := browserSecretInput(`"r1"`, "password", prepared)
		in.VaultLoginID = "login-9"
		handle := browserSecretMustRegister(t, reg, in)
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("RespondAndSave: %v", err)
		}
		if _, _, _, fill, _ := prepared.stats(); !fill {
			t.Errorf("prepared vaultFill = false, want true for a vault-filled hold")
		}
		if saver.callCount() != 0 {
			t.Errorf("saver calls = %d, want 0 for vault fill", saver.callCount())
		}
		resolution := browserSecretResolution(t, handle)
		want := "OpenBot filled saved login login-9; the user did not type it."
		if resolution.VaultNote != want {
			t.Errorf("VaultNote = %q, want %q", resolution.VaultNote, want)
		}
	})

	t.Run("vault fill failure on a routine turn cancels with error note", func(t *testing.T) {
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{
			RunsTurn: func(turnID string) bool { return turnID == "turn-1" },
		})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeTakeover)
		in := browserSecretInput(`"r1"`, "password", prepared)
		in.VaultLoginID = "login-9"
		handle := browserSecretMustRegister(t, reg, in)
		if err := reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1",
			Decision: BrowserSecretDecisionSubmit, Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("Respond: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Decision != BrowserSecretResolutionCancel || resolution.Outcome != BrowserSecretOutcomeVaultFillFailed {
			t.Errorf("resolution = %+v, want cancel/vault-fill-failed", resolution)
		}
		if !strings.Contains(resolution.ErrorNote, "login-9") {
			t.Errorf("ErrorNote = %q, want login id named (no secret)", resolution.ErrorNote)
		}
		browserSecretAssertNoSecret(t, "resolution", resolution)
		if reg.Len() != 0 {
			t.Errorf("len = %d, want resolved", reg.Len())
		}
	})

	t.Run("saver failure still completes with not-saved note", func(t *testing.T) {
		saver := &browserSecretFakeSaver{err: fmt.Errorf("vault boom %s", browserSecretTestPassword)}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: saver})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("RespondAndSave: %v, want nil (Bun completes despite save failure)", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.Decision != BrowserSecretResolutionComplete || resolution.VaultNote != "The password was not saved in the Vault." {
			t.Errorf("resolution = %+v, want complete + not-saved note", resolution)
		}
		browserSecretAssertNoSecret(t, "resolution", resolution)
	})

	t.Run("no saver answers the no-vault note", func(t *testing.T) {
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
		prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
		handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		if err := reg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
		}); err != nil {
			t.Fatalf("RespondAndSave: %v", err)
		}
		resolution := browserSecretResolution(t, handle)
		if resolution.VaultNote != "The password was not saved: no Vault is available." {
			t.Errorf("VaultNote = %q, want no-vault note", resolution.VaultNote)
		}
	})

	t.Run("invalid decisions and secrets are rejected without consuming the hold", func(t *testing.T) {
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
		prepared := newBrowserSecretFakePrepared("")
		browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))
		for _, resp := range []BrowserSecretResponse{
			{RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Decision: "bogus"},
			{RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Decision: BrowserSecretDecisionSubmit, Secret: ""},
			{RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Decision: BrowserSecretDecisionSubmit, Secret: strings.Repeat("x", 4097)},
		} {
			err := reg.Respond(ctx, resp)
			var rpcErr *Error
			if !errors.As(err, &rpcErr) || rpcErr.Status != 400 {
				t.Errorf("Respond %+v err = %v, want 400 invalid", resp.Decision, err)
			}
		}
		if reg.Len() != 1 {
			t.Errorf("len = %d, want hold intact", reg.Len())
		}
		if submits, _, _, _, _ := prepared.stats(); submits != 0 {
			t.Errorf("submits = %d, want 0", submits)
		}
	})
}

func TestBrowserSecretRegistryClaimSingleFlight(t *testing.T) {
	ctx := context.Background()
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	prepared.block = make(chan struct{})
	handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))

	done := make(chan error, 1)
	go func() {
		done <- reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"r1"`), AgentID: "a1",
			Decision: BrowserSecretDecisionSubmit, Secret: browserSecretTestPassword, SaveToVault: true,
		})
	}()
	<-prepared.entered

	if _, err := reg.Claim(json.RawMessage(`"r1"`), "a1"); !errors.Is(err, ErrBrowserSecretSubmitting) {
		t.Errorf("Claim during submit err = %v, want ErrBrowserSecretSubmitting", err)
	}
	if err := reg.Respond(ctx, BrowserSecretResponse{
		RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Decision: BrowserSecretDecisionCancel,
	}); !errors.Is(err, ErrBrowserSecretSubmitting) {
		t.Errorf("Respond during submit err = %v, want ErrBrowserSecretSubmitting", err)
	}
	close(prepared.block)
	if err := <-done; err != nil {
		t.Fatalf("in-flight Respond: %v", err)
	}
	resolution := browserSecretResolution(t, handle)
	if resolution.Outcome != BrowserSecretOutcomeSubmitted {
		t.Errorf("resolution = %+v, want submitted", resolution)
	}
	if _, err := reg.Claim(json.RawMessage(`"r1"`), "a1"); !errors.Is(err, ErrBrowserTailSecretInactive) {
		t.Errorf("Claim after resolve err = %v, want inactive", err)
	}

	// Happy-path claim/release is idempotent and re-claimable.
	reg2 := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
	prepared2 := newBrowserSecretFakePrepared("")
	browserSecretMustRegister(t, reg2, browserSecretInput(`"r2"`, "password", prepared2))
	claim, err := reg2.Claim(json.RawMessage(`"r2"`), "a1")
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claim.AgentID != "a1" || claim.TabID != "tab-1" || claim.Secret.Method != "password" {
		t.Errorf("claim snapshot = %+v, want a1/tab-1/password metadata", claim)
	}
	browserSecretAssertNoSecret(t, "claim", claim)
	if _, err := reg2.Claim(json.RawMessage(`"r2"`), "a1"); !errors.Is(err, ErrBrowserSecretSubmitting) {
		t.Errorf("second Claim err = %v, want submitting", err)
	}
	claim.Release()
	claim.Release()
	claim2, err := reg2.Claim(json.RawMessage(`"r2"`), "a1")
	if err != nil {
		t.Fatalf("re-Claim after Release: %v", err)
	}
	claim2.Release()
	if err := reg2.Respond(ctx, BrowserSecretResponse{
		RequestID: json.RawMessage(`"r2"`), AgentID: "a1", Decision: BrowserSecretDecisionCancel,
	}); err != nil {
		t.Fatalf("Respond after claim cycles: %v", err)
	}
}

func TestBrowserSecretRegistryExpire(t *testing.T) {
	ctx := context.Background()
	clock := &browserSecretClock{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{Now: clock.Now})
	prepared := newBrowserSecretFakePrepared("")
	handle := browserSecretMustRegister(t, reg, browserSecretInput(`"r1"`, "password", prepared))

	// Explicit expire before the deadline, wrong agent first.
	if reg.Expire(json.RawMessage(`"r1"`), "a2") {
		t.Fatal("Expire with wrong agent = true, want false")
	}
	if reg.Len() != 1 {
		t.Fatalf("len after wrong-agent expire = %d, want 1", reg.Len())
	}

	clock.Advance(BrowserSecretDefaultTTL + time.Second)
	if err := reg.Respond(ctx, BrowserSecretResponse{
		RequestID: json.RawMessage(`"r1"`), AgentID: "a1",
		Decision: BrowserSecretDecisionSubmit, Secret: browserSecretTestPassword,
	}); !errors.Is(err, ErrBrowserTailSecretInactive) {
		t.Errorf("Respond after deadline err = %v, want inactive (lazy expiry)", err)
	}
	resolution := browserSecretResolution(t, handle)
	if resolution.Outcome != BrowserSecretOutcomeExpired || resolution.Decision != BrowserSecretResolutionCancel {
		t.Errorf("resolution = %+v, want expired/cancel", resolution)
	}
	if _, cancels, _, _, _ := prepared.stats(); cancels != 1 {
		t.Errorf("prepared cancels = %d, want 1 on expiry", cancels)
	}
	if reg.Expire(json.RawMessage(`"r1"`), "a1") {
		t.Error("second Expire = true, want false")
	}

	// Sweep: two holds past deadline expire exactly once each.
	p2 := newBrowserSecretFakePrepared("")
	p3 := newBrowserSecretFakePrepared("")
	h2 := browserSecretMustRegister(t, reg, browserSecretInput(`"r2"`, "password", p2))
	h3 := browserSecretMustRegister(t, reg, browserSecretInput(`"r3"`, "password", p3))
	clock.Advance(BrowserSecretDefaultTTL + time.Second)
	if n := reg.ExpireDue(); n != 2 {
		t.Fatalf("ExpireDue = %d, want 2", n)
	}
	for _, h := range []*BrowserSecretHandle{h2, h3} {
		if r := browserSecretResolution(t, h); r.Outcome != BrowserSecretOutcomeExpired {
			t.Errorf("swept resolution = %+v, want expired", r)
		}
	}
	if n := reg.ExpireDue(); n != 0 {
		t.Errorf("second ExpireDue = %d, want 0", n)
	}
	if _, c2, _, _, _ := p2.stats(); c2 != 1 {
		t.Errorf("p2 cancels = %d, want 1", c2)
	}
	if _, c3, _, _, _ := p3.stats(); c3 != 1 {
		t.Errorf("p3 cancels = %d, want 1", c3)
	}

	// Explicit expire before deadline resolves expired too.
	p4 := newBrowserSecretFakePrepared("")
	h4 := browserSecretMustRegister(t, reg, browserSecretInput(`"r4"`, "password", p4))
	if !reg.Expire(json.RawMessage(`"r4"`), "a1") {
		t.Fatal("Expire before deadline = false, want true")
	}
	if r := browserSecretResolution(t, h4); r.Outcome != BrowserSecretOutcomeExpired {
		t.Errorf("resolution = %+v, want expired", r)
	}

	// Duplicate live registration refused; after the deadline the
	// same id registers again (lazy expiry inside Register).
	p5 := newBrowserSecretFakePrepared("")
	h5 := browserSecretMustRegister(t, reg, browserSecretInput(`"r5"`, "password", p5))
	if _, err := reg.Register(browserSecretInput(`"r5"`, "password", newBrowserSecretFakePrepared(""))); err == nil {
		t.Error("duplicate Register err = nil, want refusal")
	}
	clock.Advance(BrowserSecretDefaultTTL + time.Second)
	p6 := newBrowserSecretFakePrepared("")
	browserSecretMustRegister(t, reg, browserSecretInput(`"r5"`, "password", p6))
	if r := browserSecretResolution(t, h5); r.Outcome != BrowserSecretOutcomeExpired {
		t.Errorf("replaced hold resolution = %+v, want expired", r)
	}
	if reg.Len() != 1 {
		t.Errorf("len = %d, want exactly the replacement hold", reg.Len())
	}
}

func TestBrowserSecretRegistryRegisterValidation(t *testing.T) {
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{})
	valid := func() BrowserSecretPendingInput {
		return browserSecretInput(`"ok"`, "password", newBrowserSecretFakePrepared(""))
	}
	cases := []struct {
		name   string
		mutate func(in *BrowserSecretPendingInput)
	}{
		{"empty requestId", func(in *BrowserSecretPendingInput) { in.RequestID = nil }},
		{"blank requestId", func(in *BrowserSecretPendingInput) { in.RequestID = json.RawMessage(`""`) }},
		{"bool requestId", func(in *BrowserSecretPendingInput) { in.RequestID = json.RawMessage(`true`) }},
		{"overlong requestId", func(in *BrowserSecretPendingInput) {
			in.RequestID = json.RawMessage(`"` + strings.Repeat("x", 129) + `"`)
		}},
		{"blank agent", func(in *BrowserSecretPendingInput) { in.AgentID = "" }},
		{"overlong tab", func(in *BrowserSecretPendingInput) { in.TabID = strings.Repeat("x", 129) }},
		{"bad method", func(in *BrowserSecretPendingInput) { in.Secret.Method = "pin" }},
		{"digits too small", func(in *BrowserSecretPendingInput) { in.Secret.Digits = 3 }},
		{"http origin", func(in *BrowserSecretPendingInput) { in.Secret.Origin = "http://example.com" }},
		{"origin with path", func(in *BrowserSecretPendingInput) { in.Secret.Origin = "https://example.com/login" }},
		{"bad reason", func(in *BrowserSecretPendingInput) { in.Reason = "nope" }},
		{"bad vaultSkip", func(in *BrowserSecretPendingInput) { in.VaultSkip = "nope" }},
		{"nil prepared", func(in *BrowserSecretPendingInput) { in.Prepared = nil }},
		{"typed nil prepared", func(in *BrowserSecretPendingInput) {
			in.Prepared = (*browserSecretFakePrepared)(nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := valid()
			tc.mutate(&in)
			if _, err := reg.Register(in); err == nil {
				t.Errorf("Register err = nil, want refusal")
			}
		})
	}
	if reg.Len() != 0 {
		t.Fatalf("len = %d after invalid registrations, want 0", reg.Len())
	}

	// Numeric ids register and normalise: 7 and 7.0 are one hold.
	handle := browserSecretMustRegister(t, reg, browserSecretInput(`7`, "password", newBrowserSecretFakePrepared("")))
	claim, err := reg.Claim(json.RawMessage(`7.0`), "a1")
	if err != nil {
		t.Fatalf("Claim(7.0) for numeric id 7: %v", err)
	}
	claim.Release()
	if err := reg.Respond(context.Background(), BrowserSecretResponse{
		RequestID: json.RawMessage(`7`), AgentID: "a1", Decision: BrowserSecretDecisionCancel,
	}); err != nil {
		t.Fatalf("Respond numeric: %v", err)
	}
	if r := browserSecretResolution(t, handle); r.Outcome != BrowserSecretOutcomeCancelled {
		t.Errorf("resolution = %+v, want cancelled", r)
	}
}

func TestBrowserSecretRegistryNilAndZeroSafety(t *testing.T) {
	var nilReg *BrowserSecretRegistry
	ctx := context.Background()
	if err := nilReg.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
		RequestID: json.RawMessage(`"r"`), AgentID: "a1", Secret: "x",
	}); !errors.Is(err, ErrBrowserTailSecretInactive) {
		t.Errorf("nil RespondAndSave err = %v, want inactive", err)
	}
	if _, err := nilReg.Claim(json.RawMessage(`"r"`), "a1"); !errors.Is(err, ErrBrowserTailSecretInactive) {
		t.Errorf("nil Claim err = %v, want inactive", err)
	}
	if nilReg.Expire(json.RawMessage(`"r"`), "a1") || nilReg.ExpireDue() != 0 || nilReg.Len() != 0 || nilReg.Snapshot() != nil {
		t.Error("nil registry Expire/ExpireDue/Len/Snapshot must be inert")
	}
	if _, err := nilReg.Register(browserSecretInput(`"r"`, "password", newBrowserSecretFakePrepared(""))); err == nil {
		t.Error("nil Register err = nil, want refusal")
	}

	// Zero value: usable without a constructor; saver-less note.
	var zero BrowserSecretRegistry
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	handle := browserSecretMustRegister(t, &zero, browserSecretInput(`"r1"`, "password", prepared))
	if err := zero.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
		RequestID: json.RawMessage(`"r1"`), AgentID: "a1", Secret: browserSecretTestPassword,
	}); err != nil {
		t.Fatalf("zero RespondAndSave: %v", err)
	}
	if r := browserSecretResolution(t, handle); r.VaultNote != "The password was not saved: no Vault is available." {
		t.Errorf("zero-value resolution = %+v, want no-vault note", r)
	}
	// Nil claim release is a no-op.
	var nilClaim *BrowserSecretClaim
	nilClaim.Release()
}
