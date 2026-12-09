package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Hermetic tests for the browser-secret final producer seam: no
// browser, no network, vaults only under t.TempDir(), fakes for the
// producer/prepared handles, secret values are fake sentinels that
// must never survive into errors, snapshots or resolutions.

type browserSecretFinalFakeProducer struct {
	mu          sync.Mutex
	available   bool
	prepared    *browserSecretFakePrepared
	secret      BrowserSecretWire
	username    string
	err         error
	nilPrepared bool
	calls       int
	lastCall    BrowserSecretFinalToolCall
}

func (f *browserSecretFinalFakeProducer) Available() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available
}

func (f *browserSecretFinalFakeProducer) PrepareSecret(_ context.Context, call BrowserSecretFinalToolCall) (BrowserSecretFinalPreparedSecret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastCall = call
	if f.err != nil {
		return BrowserSecretFinalPreparedSecret{}, f.err
	}
	secret := f.secret
	if secret.Method == "" {
		secret = BrowserSecretWire{Method: "password", Origin: "https://example.com", Digits: 6}
	}
	var prepared BrowserSecretPrepared
	if f.prepared != nil && !f.nilPrepared {
		prepared = f.prepared
	}
	return BrowserSecretFinalPreparedSecret{
		Secret:   secret,
		Username: f.username,
		Prepared: prepared,
	}, nil
}

func (f *browserSecretFinalFakeProducer) stats() (int, BrowserSecretFinalToolCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.lastCall
}

func browserSecretFinalToolCall(requestID string) BrowserSecretFinalToolCall {
	return BrowserSecretFinalToolCall{
		RequestID: json.RawMessage(requestID),
		AgentID:   "a1",
		ThreadID:  "t1",
		TurnID:    "turn-1",
		TabID:     "tab-1",
		Username:  "ada",
		Arguments: json.RawMessage(`{"tabId":"tab-1","method":"password"}`),
	}
}

func browserSecretFinalCountCapability(caps []string, want string) int {
	n := 0
	for _, name := range caps {
		if name == want {
			n++
		}
	}
	return n
}

// Diagnosis reproduction: the daemon wired the tail capabilities
// BEFORE vault.New assigned d.vault, so SecretVault stayed nil and
// the dump never announced browser-secret-vault-v1. This test plays
// that exact order, watches the capability stay missing, then plays
// the fix (attach after the vault exists) and watches it appear.
func TestBrowserSecretFinalDaemonOrderReproduction(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()

	// Daemon order today (daemon.go ~828 before ~993): the tail call
	// runs while d.vault is still nil, so no SecretVault seam exists.
	announced := router.WithBrowserTailCapabilities(BrowserTailOptions{
		RemoteChatContent: NewBrowserTailRemoteChatContentStore(""),
	})
	if browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want no browser-secret-vault-v1 before the vault exists", announced)
	}
	if got := browserSecretFinalCountCapability(router.Capabilities(), BrowserSecretVaultCapability); got != 0 {
		t.Fatalf("capabilities contain browser-secret-vault-v1 x%d before the vault exists, want 0 (the dump MISSING)", got)
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)

	// The fix shape: vault exists now, producer live, final attach.
	v, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	producer := &browserSecretFinalFakeProducer{
		available: true,
		prepared:  newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted),
	}
	bridge := NewBrowserSecretFinalBridgeWithVault(v, producer, BrowserSecretRegistryOptions{})
	announced = router.WithBrowserSecretVaultFinal(bridge)
	if !browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced after final attach = %v, want browser-secret-vault-v1", announced)
	}
	if got := browserSecretFinalCountCapability(router.Capabilities(), BrowserSecretVaultCapability); got != 1 {
		t.Fatalf("capabilities contain browser-secret-vault-v1 x%d after final attach, want exactly 1", got)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestBrowserSecretFinalProducerRegistersAndSavesRoundTrip(t *testing.T) {
	t.Parallel()
	v, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	prepared := newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)
	producer := &browserSecretFinalFakeProducer{available: true, prepared: prepared}
	bridge := NewBrowserSecretFinalBridgeWithVault(v, producer, BrowserSecretRegistryOptions{})
	if !bridge.Available() || !bridge.HasVaultSaver() {
		t.Fatalf("bridge Available=%v HasVaultSaver=%v, want true/true", bridge.Available(), bridge.HasVaultSaver())
	}

	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	if announced := router.WithBrowserSecretVaultFinal(bridge); !browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want browser-secret-vault-v1", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	// The submit_secret tool call produces the pending entry.
	handle, err := bridge.OnSubmitSecretToolCall(context.Background(), browserSecretFinalToolCall(`"req-final-1"`))
	if err != nil {
		t.Fatalf("OnSubmitSecretToolCall: %v", err)
	}
	if handle == nil || handle.Done() == nil {
		t.Fatal("OnSubmitSecretToolCall returned a nil handle")
	}
	if calls, last := producer.stats(); calls != 1 || string(last.RequestID) != `"req-final-1"` || last.TabID != "tab-1" {
		t.Errorf("producer calls=%d last=%+v, want 1 call with req-final-1/tab-1", calls, last)
	}
	reg := bridge.Registry()
	if reg.Len() != 1 {
		t.Fatalf("registry len = %d, want 1 pending entry", reg.Len())
	}
	snapshot := bridge.Snapshot()
	if len(snapshot) != 1 || snapshot[0].Secret == nil || snapshot[0].Secret.Method != "password" ||
		snapshot[0].Secret.Origin != "https://example.com" || snapshot[0].AgentID != "a1" {
		t.Fatalf("snapshot = %+v, want one password hold for a1", snapshot)
	}
	browserSecretAssertNoSecret(t, "snapshot", snapshot)

	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-final-1","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	if result.Status != 200 {
		t.Fatalf("status %d (body %s), want 200 {}", result.Status, browserEmptyBodyText(t, result))
	}
	if body := browserEmptyBodyText(t, result); body != `{}` {
		t.Errorf("body = %s, want exactly {}", body)
	}
	submits, cancels, secret, fill, _ := prepared.stats()
	if submits != 1 || secret != browserSecretTestPassword || fill {
		t.Errorf("prepared submits=%d secret!=sentinel fill=%v, want 1 typed submit", submits, fill)
	}
	if cancels != 1 {
		t.Errorf("prepared cancels = %d, want exactly 1 on resolve", cancels)
	}
	resolution := browserSecretResolution(t, handle)
	if resolution.Decision != BrowserSecretResolutionComplete || resolution.Outcome != BrowserSecretOutcomeSubmitted {
		t.Errorf("resolution = %+v, want complete/submitted", resolution)
	}
	browserSecretAssertNoSecret(t, "resolution", resolution)
	if reg.Len() != 0 {
		t.Errorf("registry len = %d after submit, want 0", reg.Len())
	}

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
}

func TestBrowserSecretFinalAttachGates(t *testing.T) {
	t.Parallel()
	avail := func() *browserSecretFinalFakeProducer {
		return &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared("")}
	}
	saverReg := func() *BrowserSecretRegistry {
		return NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
	}
	var nilProducer *browserSecretFinalFakeProducer
	cases := []struct {
		name   string
		bridge *BrowserSecretFinalProducerBridge
	}{
		{"nil bridge", nil},
		{"nil registry", NewBrowserSecretFinalProducerBridge(nil, avail())},
		{"registry without saver", NewBrowserSecretFinalProducerBridge(NewBrowserSecretRegistry(BrowserSecretRegistryOptions{}), avail())},
		{"nil vault", NewBrowserSecretFinalBridgeWithVault(nil, avail(), BrowserSecretRegistryOptions{})},
		{"nil producer", NewBrowserSecretFinalProducerBridge(saverReg(), nil)},
		{"typed nil producer", NewBrowserSecretFinalProducerBridge(saverReg(), nilProducer)},
		{"producer unavailable", NewBrowserSecretFinalProducerBridge(saverReg(), &browserSecretFinalFakeProducer{available: false, prepared: newBrowserSecretFakePrepared("")})},
		{"headless producer", NewBrowserSecretFinalProducerBridge(saverReg(), BrowserSecretFinalHeadlessProducer{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router := NewRouter(newFakeStore(), "test")
			router.WithBrowserEmpty()
			if announced := router.WithBrowserSecretVaultFinal(tc.bridge); len(announced) != 0 {
				t.Fatalf("announced = %v, want none without registry+vault+producer", announced)
			}
			if got := browserSecretFinalCountCapability(router.Capabilities(), BrowserSecretVaultCapability); got != 0 {
				t.Errorf("capabilities contain browser-secret-vault-v1 x%d, want 0", got)
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
			result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
				json.RawMessage(`{"requestId":"r","agentId":"a1","secret":"x"}`))
			browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
		})
	}
}

func TestBrowserSecretFinalProducerToolCallRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("headless producer refuses and registers nothing", func(t *testing.T) {
		t.Parallel()
		headless := BrowserSecretFinalHeadlessProducer{}
		if headless.Available() {
			t.Fatal("headless producer Available() = true, want false")
		}
		if _, err := headless.PrepareSecret(ctx, browserSecretFinalToolCall(`"r1"`)); !errors.Is(err, ErrBrowserSecretFinalProducerUnavailable) {
			t.Fatalf("headless PrepareSecret err = %v, want producer unavailable", err)
		}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
		bridge := NewBrowserSecretFinalProducerBridge(reg, headless)
		if _, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r1"`)); !errors.Is(err, ErrBrowserSecretFinalProducerUnavailable) {
			t.Fatalf("OnSubmitSecretToolCall err = %v, want producer unavailable", err)
		}
		if reg.Len() != 0 {
			t.Errorf("len = %d, want 0 (no entry from a refusing producer)", reg.Len())
		}
	})

	t.Run("producer error text never leaks", func(t *testing.T) {
		t.Parallel()
		producer := &browserSecretFinalFakeProducer{
			available: true,
			prepared:  newBrowserSecretFakePrepared(""),
			err:       fmt.Errorf("boom %s", browserSecretTestPassword),
		}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
		bridge := NewBrowserSecretFinalProducerBridge(reg, producer)
		_, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r1"`))
		if !errors.Is(err, ErrBrowserSecretFinalPrepareFailed) {
			t.Fatalf("err = %v, want prepare-failed sentinel", err)
		}
		if strings.Contains(err.Error(), browserSecretTestPassword) || strings.Contains(err.Error(), "boom") {
			t.Errorf("err leaks producer text: %q", err.Error())
		}
		if reg.Len() != 0 {
			t.Errorf("len = %d, want 0", reg.Len())
		}
	})

	t.Run("nil prepared and invalid wire register nothing", func(t *testing.T) {
		t.Parallel()
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})

		nilPrepared := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared(""), nilPrepared: true}
		bridge := NewBrowserSecretFinalProducerBridge(reg, nilPrepared)
		if _, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r1"`)); !errors.Is(err, ErrBrowserSecretFinalProducerUnavailable) {
			t.Errorf("nil prepared err = %v, want producer unavailable", err)
		}

		httpWire := &browserSecretFinalFakeProducer{
			available: true,
			prepared:  newBrowserSecretFakePrepared(""),
			secret:    BrowserSecretWire{Method: "password", Origin: "http://example.com", Digits: 6},
		}
		bridge = NewBrowserSecretFinalProducerBridge(reg, httpWire)
		if _, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r2"`)); err == nil {
			t.Error("http origin err = nil, want Register refusal")
		}
		if reg.Len() != 0 {
			t.Errorf("len = %d, want 0", reg.Len())
		}
	})

	t.Run("cancelled context never reaches the producer", func(t *testing.T) {
		t.Parallel()
		producer := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared("")}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
		bridge := NewBrowserSecretFinalProducerBridge(reg, producer)
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := bridge.OnSubmitSecretToolCall(cancelled, browserSecretFinalToolCall(`"r1"`)); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls, _ := producer.stats(); calls != 0 {
			t.Errorf("producer calls = %d, want 0", calls)
		}
		if reg.Len() != 0 {
			t.Errorf("len = %d, want 0", reg.Len())
		}
	})

	t.Run("duplicate requestId refused, first hold survives", func(t *testing.T) {
		t.Parallel()
		producer := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared("")}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
		bridge := NewBrowserSecretFinalProducerBridge(reg, producer)
		handle, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"dup"`))
		if err != nil {
			t.Fatalf("first OnSubmitSecretToolCall: %v", err)
		}
		if _, err := bridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"dup"`)); err == nil {
			t.Fatal("duplicate err = nil, want refusal")
		}
		if reg.Len() != 1 {
			t.Fatalf("len = %d, want the first hold intact", reg.Len())
		}
		if err := reg.Respond(ctx, BrowserSecretResponse{
			RequestID: json.RawMessage(`"dup"`), AgentID: "a1", Decision: BrowserSecretDecisionCancel,
		}); err != nil {
			t.Fatalf("Respond cancel: %v", err)
		}
		if resolution := browserSecretResolution(t, handle); resolution.Outcome != BrowserSecretOutcomeCancelled {
			t.Errorf("resolution = %+v, want cancelled", resolution)
		}
	})

	t.Run("missing requestId is minted", func(t *testing.T) {
		t.Parallel()
		producer := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared("")}
		reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
		bridge := NewBrowserSecretFinalProducerBridge(reg, producer)
		call := browserSecretFinalToolCall("")
		call.RequestID = nil
		handle, err := bridge.OnSubmitSecretToolCall(ctx, call)
		if err != nil {
			t.Fatalf("OnSubmitSecretToolCall: %v", err)
		}
		browserSecretNoResolution(t, handle)
		snapshot := bridge.Snapshot()
		if len(snapshot) != 1 {
			t.Fatalf("snapshot = %+v, want one hold", snapshot)
		}
		var minted string
		if err := json.Unmarshal(snapshot[0].RequestID, &minted); err != nil {
			t.Fatalf("minted requestId %q unmarshal: %v", snapshot[0].RequestID, err)
		}
		if len(minted) != 36 || strings.Count(minted, "-") != 4 {
			t.Errorf("minted requestId = %q, want a UUID shape", minted)
		}
		claim, err := reg.Claim(snapshot[0].RequestID, "a1")
		if err != nil {
			t.Fatalf("Claim minted id: %v", err)
		}
		claim.Release()
	})
}

func TestBrowserSecretFinalAttachIdempotentAndTailOrder(t *testing.T) {
	t.Parallel()
	reg := NewBrowserSecretRegistry(BrowserSecretRegistryOptions{VaultSaver: &browserSecretFakeSaver{}})
	producer := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared(BrowserSecretSubmitOutcomeSubmitted)}
	bridge := NewBrowserSecretFinalProducerBridge(reg, producer)

	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	first := router.WithBrowserSecretVaultFinal(bridge)
	second := router.WithBrowserSecretVaultFinal(bridge)
	for i, announced := range [][]string{first, second} {
		if !browserTailContains(announced, BrowserSecretVaultCapability) {
			t.Fatalf("attach %d announced = %v, want browser-secret-vault-v1", i+1, announced)
		}
	}
	if got := browserSecretFinalCountCapability(router.Capabilities(), BrowserSecretVaultCapability); got != 1 {
		t.Fatalf("capabilities contain browser-secret-vault-v1 x%d after double attach, want exactly 1", got)
	}

	// A later tail call carrying only the remote-chat store (the
	// daemon's current shape) must not clobber the secret handler.
	announced := router.WithBrowserTailCapabilities(BrowserTailOptions{
		RemoteChatContent: NewBrowserTailRemoteChatContentStore(""),
	})
	if !browserTailContains(announced, RemoteChatContentCapability) {
		t.Fatalf("tail attach = %v, want remote-chat-content-v1", announced)
	}
	if got := browserSecretFinalCountCapability(router.Capabilities(), BrowserSecretVaultCapability); got != 1 {
		t.Fatalf("capabilities contain browser-secret-vault-v1 x%d after tail call, want exactly 1", got)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	handle, err := bridge.OnSubmitSecretToolCall(context.Background(), browserSecretFinalToolCall(`"req-idem"`))
	if err != nil {
		t.Fatalf("OnSubmitSecretToolCall: %v", err)
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-idem","agentId":"a1","secret":"`+browserSecretTestPassword+`"}`))
	if result.Status != 200 {
		t.Fatalf("secret route after tail attach: status %d (body %s), want 200", result.Status, browserEmptyBodyText(t, result))
	}
	if resolution := browserSecretResolution(t, handle); resolution.Outcome != BrowserSecretOutcomeSubmitted {
		t.Errorf("resolution = %+v, want submitted", resolution)
	}
}

func TestBrowserSecretFinalNilSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var nilBridge *BrowserSecretFinalProducerBridge
	if nilBridge.Available() || nilBridge.HasVaultSaver() || nilBridge.Registry() != nil || nilBridge.Snapshot() != nil {
		t.Error("nil bridge must be inert")
	}
	if _, err := nilBridge.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r"`)); !errors.Is(err, ErrBrowserSecretFinalProducerUnavailable) {
		t.Errorf("nil bridge err = %v, want producer unavailable", err)
	}

	producer := &browserSecretFinalFakeProducer{available: true, prepared: newBrowserSecretFakePrepared("")}
	var nilRouter *Router
	bridge := NewBrowserSecretFinalProducerBridge(NewBrowserSecretRegistry(BrowserSecretRegistryOptions{}), producer)
	if got := nilRouter.WithBrowserSecretVaultFinal(bridge); got != nil {
		t.Errorf("nil router attach = %v, want nil", got)
	}

	noVault := NewBrowserSecretFinalBridgeWithVault(nil, producer, BrowserSecretRegistryOptions{})
	if noVault.HasVaultSaver() {
		t.Error("nil-vault bridge HasVaultSaver() = true, want false")
	}
	if !noVault.Available() {
		t.Error("nil-vault bridge Available() = false, want true (producer live; the saver gate is separate)")
	}
	if _, err := noVault.OnSubmitSecretToolCall(ctx, browserSecretFinalToolCall(`"r9"`)); err != nil {
		t.Errorf("saver-less bridge OnSubmitSecretToolCall: %v, want entry registered (attach gate is separate)", err)
	}
}
