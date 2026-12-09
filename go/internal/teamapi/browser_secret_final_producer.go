package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Browser-secret producer (final lane): why browser-secret-vault-v1
// stayed MISSING in the dump, and the producer seam that closes it.
//
// Diagnosis (daemon.go at this writing):
//
//  1. Ordering bug. The browser-tail wiring reads `if d.vault != nil`
//     (daemon.go ~line 828) to decide whether to inject the
//     SecretVault seam, but `d.vault` is only constructed ~165 lines
//     later (`vault.New(userData)`, ~line 993). At the gate the field
//     is therefore always nil: SecretVault is never injected,
//     WithBrowserTailCapabilities announces only
//     remote-chat-content-v1, the browser-secret-vault-v1 def stays
//     declared-unannounced and the honest-empty 409 handler stands.
//     --dump-capabilities is daemon.New(...).Router().Capabilities(),
//     so the capability is MISSING by construction even though
//     browser_secret_registry.go (the seam producer) is correct.
//     Moving the vault construction before the tail wiring (or
//     attaching after it — see Router.WithBrowserSecretVaultFinal)
//     removes this failure mode; those are coordinator lines in
//     docs/lanes/browser_secret_final.md.
//
//  2. No entry producer. Nothing in the Go host called
//     BrowserSecretRegistry.Register: there is no browser host here.
//     In Bun the entry is born in the attention registry when a
//     submit_secret tool call arrives: a fresh requestId is minted,
//     BrowserHost.prepareSecret prepares the secret fields on the
//     real tab (Electron/Chromium) and returns a
//     PreparedBrowserSecret, and the hold is registered and emitted
//     as browser-takeover-requested (attention-registry.ts;
//     browser-host.ts prepareSecret). The headless Bun host refuses
//     prepareSecret outright (HeadlessBrowserHost), so no entry can
//     exist there either — yet Bun still announces
//     browser-secret-vault-v1 whenever the vault option is present
//     (team-api-server.ts #servedCapabilities).
//
// This file closes (2) as an injectable seam, honestly:
//
//   - BrowserSecretFinalProducer is the prepareSecret seam. A real
//     Electron/Chromium browser host implements it (Available true,
//     PrepareSecret prepares the tab fields and returns the metadata
//     plus a BrowserSecretPrepared). Until such a host exists in Go
//     the only in-tree implementation is
//     BrowserSecretFinalHeadlessProducer, which refuses exactly like
//     Bun's HeadlessBrowserHost — and refuses to announce.
//   - BrowserSecretFinalProducerBridge is the tool-call side of the
//     flow: OnSubmitSecretToolCall runs prepareSecret and registers
//     the pending hold in the BrowserSecretRegistry. It is the one
//     caller of Register a future Go browser host needs.
//   - Router.WithBrowserSecretVaultFinal is the idempotent attach.
//     It announces browser-secret-vault-v1 ONLY when all three are
//     live: a registry, a real vault saver behind it, and a producer
//     that reports Available. With the headless producer (or none)
//     it announces nothing and the honest-empty 409 surface stands —
//     the capability must not be announced on a promise.
//
// Secret hygiene: the typed secret value never enters this file. It
// arrives later through BrowserSecretRegistry.Respond. Producer
// PrepareSecret errors are discarded behind a fixed sentinel text
// (a careless producer could derive error text from field/target
// data); the bridge likewise never logs call Arguments. Register's
// own validation errors carry fixed texts only.

// ErrBrowserSecretFinalProducerUnavailable mirrors Bun's
// secureAuthUnavailable refusal (submit_secret with no browser host
// behind it, or a producer that cannot prepare secrets).
var ErrBrowserSecretFinalProducerUnavailable = errors.New("Secure authentication is unavailable.")

// ErrBrowserSecretFinalPrepareFailed is the fixed answer when a
// live producer fails to prepare a secret. The producer's error
// text is deliberately dropped (see the header).
var ErrBrowserSecretFinalPrepareFailed = errors.New("Secure authentication could not be prepared.")

// BrowserSecretFinalToolCall is one submit_secret tool call as the
// future Go browser host receives it (Bun DynamicToolCallParams for
// the submit_secret tool). Arguments is the opaque tool argument
// blob the producer parses itself (Bun parseBrowserToolCall parses
// tabId/method/targets/loginId there); this package never interprets
// field targets. RequestID may be empty: the bridge mints a UUID,
// mirroring Bun (randomUUID() for submit_secret holds). Username is
// the submit_secret username/login argument the vault typed-save
// stores under; VaultLoginID marks a vault-fill call.
type BrowserSecretFinalToolCall struct {
	RequestID    json.RawMessage
	AgentID      string
	ThreadID     string
	TurnID       string
	TabID        string
	Username     string
	VaultLoginID string
	Reason       string
	VaultSkip    string
	Arguments    json.RawMessage
}

// BrowserSecretFinalPreparedSecret is prepareSecret's answer: the
// validated secret metadata (method/origin/digits — no secret
// value), the username/login the typed save will use (zero falls
// back to the tool call's), and the live Prepared handle the
// registry submits/cancels.
type BrowserSecretFinalPreparedSecret struct {
	Secret       BrowserSecretWire
	Username     string
	VaultLoginID string
	Prepared     BrowserSecretPrepared
}

// BrowserSecretFinalProducer is the prepareSecret seam: the one
// surface a real browser host must provide for pending-secret
// entries to exist. Available reports whether a browser host can
// actually prepare secrets right now (real tabs); the headless
// honest-empty host reports false. PrepareSecret must not return
// secret-derived error text — the bridge discards it regardless.
type BrowserSecretFinalProducer interface {
	Available() bool
	PrepareSecret(ctx context.Context, call BrowserSecretFinalToolCall) (BrowserSecretFinalPreparedSecret, error)
}

// BrowserSecretFinalHeadlessProducer is the in-tree producer today:
// the Go spelling of Bun's HeadlessBrowserHost.prepareSecret
// refusal. It has no tabs and no display, so it never reports
// Available and never prepares a secret. Injecting it must NOT
// announce browser-secret-vault-v1 (see WithBrowserSecretVaultFinal).
type BrowserSecretFinalHeadlessProducer struct{}

var _ BrowserSecretFinalProducer = BrowserSecretFinalHeadlessProducer{}

// Available reports false: a headless host has no browser to prepare
// a secret on.
func (BrowserSecretFinalHeadlessProducer) Available() bool { return false }

// PrepareSecret always refuses with the unavailable sentinel, like
// HeadlessBrowserHost.prepareSecret ("browser tools are not
// available on the headless host (prepareSecret)") reduced to the
// secure-auth text the registry route family uses.
func (BrowserSecretFinalHeadlessProducer) PrepareSecret(context.Context, BrowserSecretFinalToolCall) (BrowserSecretFinalPreparedSecret, error) {
	return BrowserSecretFinalPreparedSecret{}, ErrBrowserSecretFinalProducerUnavailable
}

// BrowserSecretFinalProducerBridge binds a pending-secret registry
// to a producer: the submit_secret tool-call flow calls
// OnSubmitSecretToolCall, which prepares and registers the hold.
// The returned handle resolves when the user answers (the future
// tool-call side awaits it exactly like Bun's pending.resolve).
// Safe for concurrent use (the registry serializes); a nil bridge
// or a bridge over a nil registry/producer answers unavailable
// instead of panicking.
type BrowserSecretFinalProducerBridge struct {
	reg      *BrowserSecretRegistry
	producer BrowserSecretFinalProducer
}

// NewBrowserSecretFinalProducerBridge builds the bridge. Either
// argument may be nil (the headless shape); the bridge then refuses
// every call and never announces.
func NewBrowserSecretFinalProducerBridge(reg *BrowserSecretRegistry, producer BrowserSecretFinalProducer) *BrowserSecretFinalProducerBridge {
	return &BrowserSecretFinalProducerBridge{reg: reg, producer: producer}
}

// NewBrowserSecretFinalBridgeWithVault builds the registry over v
// (see NewBrowserSecretRegistryWithVault) and binds it to producer
// in one call — the daemon's construction shape once a real browser
// host producer exists. A nil v leaves the registry saver-less, so
// the attach gate stays closed.
func NewBrowserSecretFinalBridgeWithVault(v *vault.Vault, producer BrowserSecretFinalProducer, opts BrowserSecretRegistryOptions) *BrowserSecretFinalProducerBridge {
	return NewBrowserSecretFinalProducerBridge(NewBrowserSecretRegistryWithVault(v, opts), producer)
}

// Registry returns the bound registry (nil on a nil bridge).
func (b *BrowserSecretFinalProducerBridge) Registry() *BrowserSecretRegistry {
	if b == nil {
		return nil
	}
	return b.reg
}

// Available reports whether tool calls can produce entries right
// now: a registry is bound and a live (non-nil, non-typed-nil)
// producer that reports Available. The vault-saver half of the
// announcement gate lives in HasVaultSaver.
func (b *BrowserSecretFinalProducerBridge) Available() bool {
	if b == nil || b.reg == nil {
		return false
	}
	if !browserTailPresent(b.producer) {
		return false
	}
	return b.producer.Available()
}

// HasVaultSaver reports whether the bound registry carries a real
// vault saver (typed-password saves can actually seal).
func (b *BrowserSecretFinalProducerBridge) HasVaultSaver() bool {
	if b == nil || b.reg == nil {
		return false
	}
	return b.reg.HasVaultSaver()
}

// OnSubmitSecretToolCall is the submit_secret entry point: mint a
// requestId when the caller did not, run the producer's
// PrepareSecret, and Register the pending hold. Refusals (no
// producer, producer unavailable, prepare failure, invalid
// metadata, duplicate live requestId) register nothing. The
// returned handle delivers exactly one resolution when the hold
// settles via Respond/ResolveTakeover/Expire.
func (b *BrowserSecretFinalProducerBridge) OnSubmitSecretToolCall(ctx context.Context, call BrowserSecretFinalToolCall) (*BrowserSecretHandle, error) {
	if b == nil || b.reg == nil || !browserTailPresent(b.producer) {
		return nil, fmt.Errorf("browser_secret_final: %w", ErrBrowserSecretFinalProducerUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !b.producer.Available() {
		return nil, fmt.Errorf("browser_secret_final: %w", ErrBrowserSecretFinalProducerUnavailable)
	}
	if len(call.RequestID) == 0 {
		requestID, err := browserSecretFinalNewRequestID()
		if err != nil {
			return nil, err
		}
		call.RequestID = requestID
	}
	prepared, err := b.producer.PrepareSecret(ctx, call)
	if err != nil {
		// Producer error text is dropped on purpose (see header).
		return nil, fmt.Errorf("browser_secret_final: %w", ErrBrowserSecretFinalPrepareFailed)
	}
	if !browserTailPresent(prepared.Prepared) {
		return nil, fmt.Errorf("browser_secret_final: %w", ErrBrowserSecretFinalProducerUnavailable)
	}
	username := prepared.Username
	if username == "" {
		username = call.Username
	}
	vaultLoginID := prepared.VaultLoginID
	if vaultLoginID == "" {
		vaultLoginID = call.VaultLoginID
	}
	handle, err := b.reg.Register(BrowserSecretPendingInput{
		RequestID:    call.RequestID,
		AgentID:      call.AgentID,
		ThreadID:     call.ThreadID,
		TurnID:       call.TurnID,
		TabID:        call.TabID,
		Secret:       prepared.Secret,
		Reason:       call.Reason,
		VaultSkip:    call.VaultSkip,
		VaultLoginID: vaultLoginID,
		Username:     username,
		Prepared:     prepared.Prepared,
	})
	if err != nil {
		return nil, err
	}
	return handle, nil
}

// Snapshot returns the registry's live takeover wires (nil-safe
// passthrough for the future snapshot/projection producer).
func (b *BrowserSecretFinalProducerBridge) Snapshot() []BrowserTakeoverRequestWire {
	if b == nil || b.reg == nil {
		return nil
	}
	return b.reg.Snapshot()
}

// WithBrowserSecretVaultFinal attaches bridge's registry as the
// browser-secret-vault-v1 producer and announces the capability —
// only when registry + vault saver + live producer are all present
// (see the header). Any missing piece (nil bridge, saver-less
// registry, absent/typed-nil producer, producer reporting
// unavailable — the headless shape today) leaves the capability
// unannounced and the honest-empty 409 handler standing, and
// returns nil. It never un-announces a previously announced
// capability; call it once at startup, after WithBrowserEmpty and
// after the vault exists. Idempotent: repeating the call (or a
// later WithBrowserTailCapabilities carrying only the remote-chat
// store) replaces the route handler in place — no duplicate
// routes, defs or capability entries.
func (r *Router) WithBrowserSecretVaultFinal(bridge *BrowserSecretFinalProducerBridge) []string {
	if r == nil || bridge == nil {
		return nil
	}
	reg := bridge.Registry()
	if reg == nil || !reg.HasVaultSaver() || !bridge.Available() {
		return nil
	}
	return r.WithBrowserSecretVaultRegistry(reg)
}

// browserSecretFinalNewRequestID mints a random UUID (the Bun
// submit_secret requestId = randomUUID()).
func browserSecretFinalNewRequestID() (json.RawMessage, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("browser_secret_final: %w", ErrBrowserSecretFinalPrepareFailed)
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	uuid := hex.EncodeToString(id[0:4]) + "-" +
		hex.EncodeToString(id[4:6]) + "-" +
		hex.EncodeToString(id[6:8]) + "-" +
		hex.EncodeToString(id[8:10]) + "-" +
		hex.EncodeToString(id[10:16])
	return json.Marshal(uuid)
}
