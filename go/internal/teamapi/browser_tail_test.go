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
)

// Hermetic tests for the browser_tail lane: the secret-vault seam
// over POST /v1/browser-secrets/respond-and-save, the vault-skip
// announcement gate, and the remote-chat-content read/update routes
// over the preference store. Shapes and texts are the Bun ones
// (route-agents.ts, route-remote-chat-content.ts, error/team.ts).

type browserTailFakeSeam struct {
	err   error
	calls []BrowserTailSecretSave
}

func (f *browserTailFakeSeam) RespondAndSaveBrowserSecret(_ context.Context, in BrowserTailSecretSave) error {
	f.calls = append(f.calls, in)
	return f.err
}

type browserTailFakeProducer struct{ on bool }

func (p *browserTailFakeProducer) HasBrowserVaultSkipProducer() bool { return p.on }

func browserTailRouter(t *testing.T, opts BrowserTailOptions) (*Router, []string) {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserEmpty()
	announced := router.WithBrowserTailCapabilities(opts)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v after WithBrowserTailCapabilities", err)
	}
	return router, announced
}

func browserTailContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestBrowserTailRemoteChatContentReadUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "openbot-remote-chat-content-v1.json")
	router, announced := browserTailRouter(t, BrowserTailOptions{
		RemoteChatContent: NewBrowserTailRemoteChatContentStore(path),
	})
	if len(announced) != 1 || announced[0] != RemoteChatContentCapability {
		t.Fatalf("announced = %v, want [%s] only", announced, RemoteChatContentCapability)
	}
	if !browserTailContains(router.Capabilities(), RemoteChatContentCapability) {
		t.Fatalf("capabilities = %v, want remote-chat-content-v1 announced", router.Capabilities())
	}

	// Default is enabled=true (DEFAULT_REMOTE_CHAT_CONTENT_PREFERENCE),
	// exact snapshot shape, with and without a body.
	result := router.Dispatch(context.Background(), "POST", "/v1/host/remote-chat-content", json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)
	if body := browserEmptyBodyText(t, result); body != `{"enabled":true}` {
		t.Errorf("read body = %s, want exactly %s", body, `{"enabled":true}`)
	}
	result = router.Dispatch(context.Background(), "POST", "/v1/host/remote-chat-content", nil)
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)

	claim := browserEmptyPeer(RemoteChatContentCapability)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/host/remote-chat-content", claim, json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)

	// No claim: the fixed unsupported text (read and update alike).
	result = router.DispatchPeer(context.Background(), "POST", "/v1/host/remote-chat-content", browserEmptyPeer(), json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 400, browserTailRemoteChatUnsupportedText)
	ownerNoClaim := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleOwner, Capabilities: []string{}}
	result = router.DispatchPeer(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", ownerNoClaim, json.RawMessage(`{"enabled":false}`))
	browserEmptyExpect(t, result, 400, browserTailRemoteChatUnsupportedText)

	// Update flips and persists; the read observes it.
	result = router.Dispatch(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", json.RawMessage(`{"enabled":false}`))
	browserEmptyExpect(t, result, 200, `{"enabled":false}`)
	if body := browserEmptyBodyText(t, result); body != `{"enabled":false}` {
		t.Errorf("update body = %s, want exactly %s", body, `{"enabled":false}`)
	}
	result = router.DispatchPeer(context.Background(), "POST", "/v1/host/remote-chat-content", claim, json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 200, `{"enabled":false}`)
	if got := NewBrowserTailRemoteChatContentStore(path).Get(); got {
		t.Error("fresh store over same path Get() = true, want false (persisted)")
	}

	// enabled must be a boolean (Bun: typeof body.enabled !== "boolean").
	for _, body := range []string{`{}`, `{"enabled":"false"}`, `{"enabled":0}`, `{"enabled":null}`} {
		result = router.Dispatch(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", json.RawMessage(body))
		browserEmptyExpect(t, result, 400, browserTailRemoteChatRequiredText)
	}

	// A remote plain member is refused by the admin gate; the owner
	// passes (Bun requireAdmin on the update route only).
	memberPeer := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember, Capabilities: []string{RemoteChatContentCapability}}
	result = router.DispatchPeer(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", memberPeer, json.RawMessage(`{"enabled":true}`))
	browserEmptyExpect(t, result, 403, "admin_required")
	ownerPeer := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleOwner, Capabilities: []string{RemoteChatContentCapability}}
	result = router.DispatchPeer(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", ownerPeer, json.RawMessage(`{"enabled":true}`))
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)
}

func TestBrowserTailRemoteChatContentNoStoreHonest400(t *testing.T) {
	// Bun headless parity: no preference store -> every caller gets
	// the unsupported text and the capability stays unannounced.
	router, announced := browserTailRouter(t, BrowserTailOptions{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	if browserTailContains(router.Capabilities(), RemoteChatContentCapability) {
		t.Errorf("capabilities announce remote-chat-content-v1 without a store: %v", router.Capabilities())
	}
	claim := browserEmptyPeer(RemoteChatContentCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/host/remote-chat-content", claim, json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 400, browserTailRemoteChatUnsupportedText)
	// The update route carries Admin=true, so the no-store 400 is
	// observed on the local socket (a remote non-admin peer gets
	// the dispatcher's 403 first — the documented Go-frame order).
	result = router.Dispatch(context.Background(), "POST", "/v1/admin/host/remote-chat-content/update", json.RawMessage(`{"enabled":false}`))
	browserEmptyExpect(t, result, 400, browserTailRemoteChatUnsupportedText)
}

func TestBrowserTailSecretVaultSeam(t *testing.T) {
	seam := &browserTailFakeSeam{}
	router, announced := browserTailRouter(t, BrowserTailOptions{SecretVault: seam})
	if !browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want browser-secret-vault-v1 with a seam", announced)
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)

	// Success: Bun answers json(200, {}); the wire decision is
	// forced to submit by the route, so no decision key is needed.
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"hunter2"}`))
	if result.Status != 200 {
		t.Fatalf("status %d (body %s), want 200", result.Status, browserEmptyBodyText(t, result))
	}
	if body := browserEmptyBodyText(t, result); body != `{}` {
		t.Errorf("success body = %s, want exactly {}", body)
	}
	if len(seam.calls) != 1 {
		t.Fatalf("seam calls = %d, want 1", len(seam.calls))
	}
	call := seam.calls[0]
	if call.AgentID != "a1" || call.Secret != "hunter2" || string(call.RequestID) != `"req-1"` {
		t.Errorf("seam received %+v, want requestId req-1, agent a1, secret hunter2", call)
	}
	if call.Peer.MemberID != "m1" {
		t.Errorf("seam peer = %+v, want member m1", call.Peer)
	}

	// Numeric request ids ride through (isRequestId).
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":7,"agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 200, `{}`)

	// Inactive (no pending request for the pair): Bun's 409 text.
	seam.err = ErrBrowserTailSecretInactive
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"nope","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
	seam.err = fmt.Errorf("wrapped: %w", ErrBrowserTailSecretInactive)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"nope","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)

	// Any other seam failure is a masked 500: neither the seam's
	// text nor the secret may leak into the answer.
	seam.err = fmt.Errorf("boom while saving hunter2")
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 500, "internal error")
	if body := browserEmptyBodyText(t, result); strings.Contains(body, "hunter2") || strings.Contains(body, "boom") {
		t.Errorf("500 body leaks seam detail: %s", body)
	}
	seam.err = nil

	// Claim gates run before the seam (Bun order: handoff, vault).
	calls := len(seam.calls)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save",
		browserEmptyPeer(BrowserSecretHandoffCapability), json.RawMessage(`{"requestId":"r","agentId":"a1","secret":"x"}`))
	browserEmptyExpect(t, result, 400, browserEmptyVaultUnsupportedText)
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save",
		browserEmptyPeer(BrowserSecretVaultCapability), json.RawMessage(`{"requestId":"r","agentId":"a1","secret":"x"}`))
	browserEmptyExpect(t, result, 400, browserEmptySecureAuthUnsupportedText)
	if len(seam.calls) != calls {
		t.Errorf("seam called %d times behind failed gates, want unchanged %d", len(seam.calls), calls)
	}

	// Malformed answers are rejected before the seam.
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"r","agentId":"a1"}`))
	browserEmptyExpect(t, result, 400, "Invalid secure authentication response.")
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"r","agentId":"a1","secret":""}`))
	browserEmptyExpect(t, result, 400, "Invalid secure authentication response.")
	if len(seam.calls) != calls {
		t.Errorf("seam called on malformed body: %d calls, want %d", len(seam.calls), calls)
	}
}

func TestBrowserTailSecretVaultNoSeamStaysInactiveUnannounced(t *testing.T) {
	// No seam: the browser_empty honest handler stands (409
	// inactive, no pending request can exist) and the capability
	// is not announced — the pre-lane behaviour, preserved.
	router, announced := browserTailRouter(t, BrowserTailOptions{})
	if browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want no browser-secret-vault-v1 without a seam", announced)
	}
	if browserTailContains(router.Capabilities(), BrowserSecretVaultCapability) {
		t.Errorf("capabilities announce browser-secret-vault-v1 without a seam: %v", router.Capabilities())
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
}

func TestBrowserTailTypedNilSeamNotAnnounced(t *testing.T) {
	// A typed-nil seam must not announce (and must not be called).
	var nilSeam *browserTailFakeSeam
	router, announced := browserTailRouter(t, BrowserTailOptions{SecretVault: nilSeam})
	if browserTailContains(announced, BrowserSecretVaultCapability) {
		t.Fatalf("announced = %v, want none for a typed-nil seam", announced)
	}
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"req-1","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 409, browserEmptyAuthInactiveText)
}

func TestBrowserTailVaultSkipGate(t *testing.T) {
	// Producer reports live: the marker announces (no routes, so
	// Validate still passes by construction).
	router, announced := browserTailRouter(t, BrowserTailOptions{
		VaultSkipProducer: &browserTailFakeProducer{on: true},
	})
	if !browserTailContains(announced, BrowserVaultSkipCapability) {
		t.Fatalf("announced = %v, want browser-vault-skip-v1 with a live producer", announced)
	}
	if !browserTailContains(router.Capabilities(), BrowserVaultSkipCapability) {
		t.Errorf("capabilities = %v, want browser-vault-skip-v1 announced", router.Capabilities())
	}

	// Producer present but not live, absent, or typed-nil: the
	// marker stays declared-but-unannounced.
	for name, opts := range map[string]BrowserTailOptions{
		"producer off":    {VaultSkipProducer: &browserTailFakeProducer{on: false}},
		"producer nil":    {},
		"typed nil":       {VaultSkipProducer: (*browserTailFakeProducer)(nil)},
		"store typed nil": {RemoteChatContent: (*BrowserTailRemoteChatContentStoreImpl)(nil)},
	} {
		_, announced := browserTailRouter(t, opts)
		if browserTailContains(announced, BrowserVaultSkipCapability) || browserTailContains(announced, RemoteChatContentCapability) {
			t.Errorf("%s: announced = %v, want neither gated capability", name, announced)
		}
	}

	// A typed-nil store must behave as no store (honest 400), not panic.
	router2, _ := browserTailRouter(t, BrowserTailOptions{
		RemoteChatContent: (*BrowserTailRemoteChatContentStoreImpl)(nil),
	})
	result := router2.Dispatch(context.Background(), "POST", "/v1/host/remote-chat-content", json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 400, browserTailRemoteChatUnsupportedText)
}

func TestBrowserTailRemoteChatContentStoreFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remote-chat.json")

	store := NewBrowserTailRemoteChatContentStore(path)
	if !store.Get() {
		t.Error("missing file: Get() = false, want default true")
	}
	// Zero value is usable (memory-only, default true).
	var zero BrowserTailRemoteChatContentStoreImpl
	if !zero.Get() {
		t.Error("zero store: Get() = false, want default true")
	}

	stored, err := store.Set(false)
	if err != nil || stored {
		t.Fatalf("Set(false) = %v, %v; want false, nil", stored, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file browserTailRemoteChatContentFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Version != 1 || file.Enabled {
		t.Errorf("file = %+v, want {version:1 enabled:false} (Bun shape)", file)
	}
	if NewBrowserTailRemoteChatContentStore(path).Get() {
		t.Error("reloaded store Get() = true, want false")
	}

	// Corrupt file reads as the default and the next Set replaces it.
	if err := os.WriteFile(path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !NewBrowserTailRemoteChatContentStore(path).Get() {
		t.Error("corrupt file: Get() = false, want default true")
	}

	// Listeners fire only on an actual flip; unsubscribe stops them.
	memory := NewBrowserTailRemoteChatContentStore("")
	var seen []bool
	unsubscribe := memory.OnChange(func(enabled bool) { seen = append(seen, enabled) })
	if _, err := memory.Set(true); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 {
		t.Errorf("no-flip Set fired listeners: %v", seen)
	}
	if _, err := memory.Set(false); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] {
		t.Errorf("flip Set listeners = %v, want [false]", seen)
	}
	unsubscribe()
	unsubscribe() // idempotent
	if _, err := memory.Set(true); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 {
		t.Errorf("after unsubscribe listeners = %v, want unchanged [false]", seen)
	}
}

func TestBrowserTailRemoteChatContentEvent(t *testing.T) {
	event, err := BrowserTailRemoteChatContentEvent("server-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if event["type"] != "remote-chat-content" || event["serverId"] != "server-1" || event["enabled"] != false {
		t.Errorf("event = %v, want {type:remote-chat-content serverId:server-1 enabled:false}", event)
	}
	if _, err := BrowserTailRemoteChatContentEvent("", true); !errors.Is(err, ErrInvalidRemoteChatContentEvent) {
		t.Errorf("blank serverId err = %v, want ErrInvalidRemoteChatContentEvent", err)
	}
	if _, err := BrowserTailRemoteChatContentEvent(strings.Repeat("x", 129), true); !errors.Is(err, ErrInvalidRemoteChatContentEvent) {
		t.Errorf("129-unit serverId err = %v, want invalid", err)
	}
	if _, err := BrowserTailRemoteChatContentEvent(strings.Repeat("x", 128), true); err != nil {
		t.Errorf("128-unit serverId err = %v, want nil", err)
	}
}

func TestBrowserTailAttachIdempotent(t *testing.T) {
	seam := &browserTailFakeSeam{}
	opts := BrowserTailOptions{
		SecretVault:       seam,
		VaultSkipProducer: &browserTailFakeProducer{on: true},
		RemoteChatContent: NewBrowserTailRemoteChatContentStore(""),
	}
	router, first := browserTailRouter(t, opts)
	second := router.WithBrowserTailCapabilities(opts)
	if len(second) != len(first) {
		t.Fatalf("announced %v then %v, want the same list", first, second)
	}
	want := []string{BrowserSecretVaultCapability, BrowserVaultSkipCapability, RemoteChatContentCapability}
	for _, capability := range want {
		if !browserTailContains(second, capability) {
			t.Errorf("announced = %v, want %q included", second, capability)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v after double attach, want nil", err)
	}
	// The surface still works after the second attach (one handler,
	// not a duplicated route shadowing it).
	peer := browserEmptyPeer(BrowserSecretHandoffCapability, BrowserSecretVaultCapability)
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser-secrets/respond-and-save", peer,
		json.RawMessage(`{"requestId":"r1","agentId":"a1","secret":"hunter2"}`))
	browserEmptyExpect(t, result, 200, `{}`)
	if len(seam.calls) != 1 {
		t.Errorf("seam calls = %d, want exactly 1 after double attach", len(seam.calls))
	}
	result = router.Dispatch(context.Background(), "POST", "/v1/host/remote-chat-content", json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 200, `{"enabled":true}`)
}
