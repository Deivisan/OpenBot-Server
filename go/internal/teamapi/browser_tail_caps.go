package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
)

// browser_tail: the three browser/remote tails the honest-empty
// surface (browser_empty.go) deliberately left unannounced —
//
//   - browser-secret-vault-v1 (inventory §6 browser, PARTIAL there):
//     POST /v1/browser-secrets/respond-and-save. The route and its
//     always-inactive honest answer already ship in browser_empty.go;
//     what was missing is the producer behind it: a pending
//     browser-secret request whose submit saves the typed password
//     to the vault (Bun attention-registry.ts respondToBrowserSecret
//     with saveToVault, #saveTypedPassword on a password-method
//     submit). No pending-secret registry exists in the Go host yet
//     (the browser host refuses beginTakeover/prepareSecret), so
//     this lane ships the injectable seam and the real handler over
//     it; with no seam injected the browser_empty handler stands
//     and the capability stays unannounced, exactly as today.
//
//   - browser-vault-skip-v1 (inventory §6 browser, MISSING there):
//     no HTTP routes; the marker is the vaultSkip field projection
//     that already ships in vault_skip_browsing.go
//     (RestoreBrowserVaultSkip / WireBrowserTakeoverRequest). Its
//     producer — pending browser-takeover holds carrying tabId +
//     secret + vaultSkip (Bun attention-registry #fillFromVault) —
//     does not exist in Go yet, so the capability stays UNANNOUNCED
//     unless the coordinator injects a producer that reports itself
//     live (BrowserTailVaultSkipProducer). Election day for this
//     marker is the activation note in vault_skip_browsing.go;
//     this attach is the one switch that flips it.
//
//   - remote-chat-content-v1 (inventory §remote-screen, MISSING
//     there): POST /v1/host/remote-chat-content (read) and POST
//     /v1/admin/host/remote-chat-content/update (admin), both
//     answering {enabled}. The Bun headless host passes no
//     preference store, so its routes answer the unsupported text
//     and the capability is gated off; here the routes are always
//     registered with that same honest 400 while no store is
//     injected, and the capability is announced only when a real
//     store (browser_tail_store.go) is attached. The
//     {type:"remote-chat-content"} event on change is the daemon's
//     to emit (BrowserTailRemoteChatContentEvent + the store's
//     OnChange); see the coordinator lines in the lane report.
//
// Bun announcement gates mirrored (team-api-server.ts
// #servedCapabilities): browser-secret-vault-v1 iff the vault
// option is present — here, iff the secret seam is present (the
// seam IS the vault-backed producer; a vault with no pending-secret
// registry behind it can never answer this route submit);
// remote-chat-content-v1 iff the preference store is present;
// browser-vault-skip-v1 by fallthrough in Bun, producer-gated here
// (see vault_skip_browsing.go for why the Go host cannot follow the
// fallthrough yet).
//
// Handler order mirrors route-remote-chat-content.ts and
// route-agents.ts: the capability-claim gate first (the fixed
// unsupported text), then the body. One Go-frame deviation, the
// dispatcher's precedent: the update route carries Admin=true, so
// a remote non-admin peer gets the dispatcher's 403 admin_required
// before the handler's claim/body checks (Bun checks the claim and
// body first, then requireAdmin). The secret route keeps
// browser_empty's noted deviation: no agent-existence 404 — an
// unknown or mismatched agent is simply an inactive request, which
// is what the Bun attention registry answers for a requestId/agent
// pair it does not hold.

// Wire paths (pinned contracts).
const (
	browserTailSecretVaultRoute = "/v1/browser-secrets/respond-and-save"
	browserTailRemoteChatRead   = "/v1/host/remote-chat-content"
	browserTailRemoteChatUpdate = "/v1/admin/host/remote-chat-content/update"
)

// ErrBrowserTailSecretInactive is the seam's inactive answer: no
// pending browser-secret request matches (requestId, agentId), or
// it was already answered. The handler maps it to Bun's
// inactiveAsConflict (409, browserEmptyAuthInactiveText). A seam
// must return it (wrapped is fine) instead of a generic error for
// that case; every other seam failure answers a masked 500 and the
// secret never appears in the error text.
var ErrBrowserTailSecretInactive = errors.New(browserEmptyAuthInactiveText)

// BrowserTailSecretSave is one validated respond-and-save call:
// the request identifier exactly as it arrived (string or number,
// per isRequestId), the owning agent, the typed secret (never
// logged or returned), and the authenticated peer (the member-save
// gate reads it — see SaveVaultTypedLoginForMember).
type BrowserTailSecretSave struct {
	RequestID json.RawMessage
	AgentID   string
	Secret    string
	Peer      PeerContext
}

// BrowserTailSecretVaultSeam is the producer behind
// browser-secret-vault-v1: submit the secret to the pending
// browser-secret request and, on a password-method submit, save
// the typed login to the vault (SaveVaultTypedLoginForMember /
// the vault core). It returns ErrBrowserTailSecretInactive when no
// pending request matches. No implementation exists in the Go host
// yet — the pending registry is the browser/attention lane's — so
// the coordinator injects one only when that producer lands, and
// the capability announces only then.
type BrowserTailSecretVaultSeam interface {
	RespondAndSaveBrowserSecret(ctx context.Context, in BrowserTailSecretSave) error
}

// BrowserTailVaultSkipProducer reports whether a live producer of
// pending browser-takeover requests carrying vaultSkip is wired
// (activation steps 1–2 in vault_skip_browsing.go). It is the gate
// for announcing browser-vault-skip-v1: a producer that merely
// projects (RestoreBrowserVaultSkip exists) is not enough — some
// hold must actually emit the field.
type BrowserTailVaultSkipProducer interface {
	HasBrowserVaultSkipProducer() bool
}

// BrowserTailOptions carries the three producers. Every field is
// optional; a nil (or typed-nil) field leaves its capability
// unannounced and its surface on the honest fallback (inactive
// secret answer, unsupported remote-chat text, declared-only
// vault-skip marker).
type BrowserTailOptions struct {
	SecretVault       BrowserTailSecretVaultSeam
	VaultSkipProducer BrowserTailVaultSkipProducer
	RemoteChatContent BrowserTailRemoteChatContentStore
}

// browserTailPresent reports whether an injected seam/store is
// really there, including the typed-nil case (a nil
// *T stored in the interface is not == nil and must not announce
// or panic on first use).
func browserTailPresent(v any) bool {
	if v == nil {
		return false
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !value.IsNil()
	default:
		return true
	}
}

// WithBrowserTailCapabilities attaches the browser_tail surfaces
// and announces each capability whose producer is really injected
// (see the header). Call it once at startup, AFTER WithBrowserEmpty
// (the secret-vault handler replaces the honest-empty one only
// when a seam is injected; the remote-chat routes are appended
// here). It returns the capability names it announced, for the
// daemon to log. Safe to call again with the same producers
// (idempotent); calling it later with a different producer swaps
// the handler/store, which startup wiring must not rely on.
func (r *Router) WithBrowserTailCapabilities(opts BrowserTailOptions) []string {
	announced := []string{}

	r.mu.Lock()
	defer r.mu.Unlock()

	// browser-secret-vault-v1: def ensured (unannounced) always;
	// the handler is replaced and the capability announced only
	// with a live seam.
	r.ensureCapabilityDefLocked(BrowserSecretVaultCapability, []RouteRef{
		{Method: "POST", Path: browserTailSecretVaultRoute},
	})
	if seam := opts.SecretVault; browserTailPresent(seam) {
		handler := browserTailSecretVaultHandler(seam)
		found := false
		for i := range r.routes {
			if r.routes[i].Method == "POST" && r.routes[i].Pattern == browserTailSecretVaultRoute {
				r.routes[i].Capability = BrowserSecretVaultCapability
				r.routes[i].Handler = handler
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, Route{
				Method:     "POST",
				Pattern:    browserTailSecretVaultRoute,
				Capability: BrowserSecretVaultCapability,
				Handler:    handler,
			})
		}
		r.setAnnouncedLocked(BrowserSecretVaultCapability)
		announced = append(announced, BrowserSecretVaultCapability)
	}

	// browser-vault-skip-v1: marker only (no routes). Def ensured
	// unannounced; announced only when the producer reports live.
	r.ensureCapabilityDefLocked(BrowserVaultSkipCapability, nil)
	if producer := opts.VaultSkipProducer; browserTailPresent(producer) && producer.HasBrowserVaultSkipProducer() {
		r.setAnnouncedLocked(BrowserVaultSkipCapability)
		announced = append(announced, BrowserVaultSkipCapability)
	}

	// remote-chat-content-v1: routes always registered (honest 400
	// without a store, Bun parity); announced only with a store.
	store := opts.RemoteChatContent
	if !browserTailPresent(store) {
		store = nil
	}
	remoteRefs := []RouteRef{
		{Method: "POST", Path: browserTailRemoteChatRead},
		{Method: "POST", Path: browserTailRemoteChatUpdate},
	}
	r.ensureCapabilityDefLocked(RemoteChatContentCapability, remoteRefs)
	for _, route := range []Route{
		{Method: "POST", Pattern: browserTailRemoteChatRead, Capability: RemoteChatContentCapability, Handler: browserTailRemoteChatReadHandler(store)},
		{Method: "POST", Pattern: browserTailRemoteChatUpdate, Capability: RemoteChatContentCapability, Admin: true, Handler: browserTailRemoteChatUpdateHandler(store)},
	} {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Capability = route.Capability
				r.routes[i].Admin = route.Admin
				r.routes[i].Handler = route.Handler
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}
	if store != nil {
		r.setAnnouncedLocked(RemoteChatContentCapability)
		announced = append(announced, RemoteChatContentCapability)
	}

	return announced
}

// browserTailSecretVaultHandler is the real respond-and-save over
// the seam: claim gates (handoff, then vault — Bun's order), the
// forced-submit validation (the wire decision is overwritten by
// Bun before parsing), then the seam. Success answers Bun's
// json(200, {}); inactive answers the 409 text; any other seam
// failure is a masked 500 (the secret is never echoed into it).
func browserTailSecretVaultHandler(seam BrowserTailSecretVaultSeam) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, BrowserSecretHandoffCapability, browserEmptySecureAuthUnsupportedText); err != nil {
			return Result{}, err
		}
		if err := browserEmptyCapGate(req, BrowserSecretVaultCapability, browserEmptyVaultUnsupportedText); err != nil {
			return Result{}, err
		}
		raw, err := browserEmptyObject(req.Body)
		if err != nil {
			return Result{}, err
		}
		if !browserEmptyValidSecretResponse(raw, true) {
			return Result{}, errInvalid("Invalid secure authentication response.")
		}
		var agentID, secret string
		if err := json.Unmarshal(raw["agentId"], &agentID); err != nil {
			return Result{}, errInvalid("Invalid secure authentication response.")
		}
		if err := json.Unmarshal(raw["secret"], &secret); err != nil {
			return Result{}, errInvalid("Invalid secure authentication response.")
		}
		requestID := append(json.RawMessage(nil), raw["requestId"]...)
		err = seam.RespondAndSaveBrowserSecret(ctx, BrowserTailSecretSave{
			RequestID: requestID,
			AgentID:   agentID,
			Secret:    secret,
			Peer:      req.Peer,
		})
		if err != nil {
			if errors.Is(err, ErrBrowserTailSecretInactive) {
				return Result{}, browserEmptyInactive()
			}
			return Result{}, fmt.Errorf("browser_tail: respond-and-save: %w", err)
		}
		return Result{Status: 200, Body: json.RawMessage(`{}`)}, nil
	}
}

// browserTailRemoteChatReadHandler serves POST
// /v1/host/remote-chat-content: the {enabled} snapshot. Bun gates
// on store + claim before reading the body; there is no admin
// requirement on the read.
func browserTailRemoteChatReadHandler(store BrowserTailRemoteChatContentStore) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if store == nil {
			return Result{}, errUnsupported(browserTailRemoteChatUnsupportedText)
		}
		if err := browserEmptyCapGate(req, RemoteChatContentCapability, browserTailRemoteChatUnsupportedText); err != nil {
			return Result{}, err
		}
		if _, err := browserEmptyObject(req.Body); err != nil {
			return Result{}, err
		}
		return Result{Status: 200, Body: browserTailRemoteChatSnapshot(store.Get())}, nil
	}
}

// browserTailRemoteChatUpdateHandler serves POST
// /v1/admin/host/remote-chat-content/update: Admin is enforced by
// the dispatcher (Route.Admin); the handler gates store + claim,
// then requires a boolean enabled, persists, and answers the new
// snapshot.
func browserTailRemoteChatUpdateHandler(store BrowserTailRemoteChatContentStore) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if store == nil {
			return Result{}, errUnsupported(browserTailRemoteChatUnsupportedText)
		}
		if err := browserEmptyCapGate(req, RemoteChatContentCapability, browserTailRemoteChatUnsupportedText); err != nil {
			return Result{}, err
		}
		raw, err := browserEmptyObject(req.Body)
		if err != nil {
			return Result{}, err
		}
		encoded, ok := raw["enabled"]
		if !ok {
			return Result{}, errInvalid(browserTailRemoteChatRequiredText)
		}
		enabled, isBool := browserEmptyBoolValue(encoded)
		if !isBool {
			return Result{}, errInvalid(browserTailRemoteChatRequiredText)
		}
		stored, err := store.Set(enabled)
		if err != nil {
			return Result{}, fmt.Errorf("browser_tail: remote-chat-content update: %w", err)
		}
		return Result{Status: 200, Body: browserTailRemoteChatSnapshot(stored)}, nil
	}
}

func browserTailRemoteChatSnapshot(enabled bool) json.RawMessage {
	if enabled {
		return json.RawMessage(`{"enabled":true}`)
	}
	return json.RawMessage(`{"enabled":false}`)
}
