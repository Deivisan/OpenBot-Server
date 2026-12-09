package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Browser-secret pending registry: the producer behind
// browser-secret-vault-v1 (POST /v1/browser-secrets/respond-and-save)
// that browser_tail_caps.go deliberately left as an injectable seam.
//
// Bun shape (fork pin, src/backend/agent/attention-registry.ts):
// pending browser takeovers live in #takeovers keyed by requestId.
// A submit_secret hold additionally carries a PreparedBrowserSecret
// (browser-host.ts: submit(secret, vaultFill, code?) ->
// "submitted"|"takeover", cancel()). respondToBrowserSecret:
//
//   - no hold, no prepared secret, or agent mismatch -> inactive
//     (the route's inactiveAsConflict 409);
//   - already submitting -> authSubmitting error;
//   - cancel -> secret.cancel(), resolve the hold "cancel";
//   - takeover -> secret.cancel(), clear secret/vaultLogin/vaultSkip,
//     beginTakeover, re-emit browser-takeover-requested (the hold
//     stays pending as a plain takeover);
//   - submit -> submitting=true; secret.submit(...); a submit error
//     degrades to outcome "takeover" (secureInputFailed noted), never
//     to a route error carrying the failure text. On "submitted":
//     a vault-filled login notes the fill, else saveToVault on a
//     password-method submit saves the typed password
//     (#saveTypedPassword: vault.saveLogin(origin, username,
//     password); a save failure only changes the agent-visible note,
//     the hold still resolves "complete"). A non-submitted outcome
//     with a vault login on a routine turn resolves with an error
//     and cancels; any other non-submitted outcome converts the
//     hold to a plain takeover (secret metadata gains
//     requiresReload, vaultNotSaved when a password save was asked).
//
// The vault route (route-agents.ts) forces decision="submit" and
// saveToVault=true before this registry sees the input, and gates
// handoff-claim then vault-claim first — that ordering lives in
// browserTailSecretVaultHandler (browser_tail_caps.go); this file is
// the producer behind the seam plus the plain Respond used by both
// routes' semantics. The plain /respond route handler still belongs
// to browser_empty.go in this lane (see the coordinator lines in
// docs/lanes/browser_secret.md).
//
// Secret handling: a typed secret is never stored on an entry, a
// resolution, an event or a snapshot. It exists only as the Respond
// call's parameter, is passed to Prepared.Submit and to the vault
// saver, and is out of scope afterwards (Go strings are immutable,
// so no memory zeroing is promised). Every terminal transition
// cancels and drops the Prepared handle exactly once. Errors
// returned here never embed the secret; a Prepared implementation
// must likewise keep secret-derived text out of its submit error
// (its text is discarded here, mirroring Bun's secureInputFailure
// reduction to a fixed flag).
//
// Expiry mirrors Bun's releaseAt = now + USER_ANSWER_LIMIT_MS
// (10 minutes) as the default TTL, but there is no background
// goroutine: expiry is lazy (checked on Claim/Respond/Register) and
// sweepable via ExpireDue. One documented deviation: Bun can
// release-expire to a late-answer target; this registry has no
// late-answer producer yet, so expiry resolves "cancel" with
// outcome "expired".
//
// Activation: a real browser-lane producer calls Register with a
// PreparedBrowserSecret adapter when prepareSecret succeeds, the
// daemon constructs the registry with a vault saver
// (browser_secret_attach.go) and attaches it. Until then no entry
// can exist and the capability stays unannounced, exactly as the
// honest-empty surface left it.

const (
	// BrowserSecretDecisionSubmit, BrowserSecretDecisionCancel and
	// BrowserSecretDecisionTakeover are the respond decisions
	// (ipc-browser-secret.ts RespondToBrowserSecretInput).
	BrowserSecretDecisionSubmit   = "submit"
	BrowserSecretDecisionCancel   = "cancel"
	BrowserSecretDecisionTakeover = "takeover"

	// BrowserSecretOutcome* label how a Resolution was reached.
	BrowserSecretOutcomeSubmitted       = "submitted"
	BrowserSecretOutcomeCompleted       = "completed"
	BrowserSecretOutcomeCancelled       = "cancelled"
	BrowserSecretOutcomeExpired         = "expired"
	BrowserSecretOutcomeVaultFillFailed = "vault-fill-failed"

	// BrowserSecretResolutionComplete / Cancel are the
	// #resolveBrowserTakeover decisions.
	BrowserSecretResolutionComplete = "complete"
	BrowserSecretResolutionCancel   = "cancel"
)

// BrowserSecretDefaultTTL mirrors USER_ANSWER_LIMIT_MS in Bun's
// attention-registry (10 minutes from registration to release).
const BrowserSecretDefaultTTL = 10 * time.Minute

// ErrBrowserSecretSubmitting mirrors error.backend.authSubmitting:
// a second respond arrived while a submit is in flight. It is not
// the inactive error — the existing seam handler answers it as a
// masked 500, like Bun's non-inactive throw.
var ErrBrowserSecretSubmitting = errors.New("Authentication submission is already in progress.")

// browserSecretTypedPasswordNotSaved mirrors
// TYPED_PASSWORD_NOT_SAVED (attention-registry.ts), the vault note
// on a manual completion after a typed password was not saved.
const browserSecretTypedPasswordNotSaved = "The password was not saved in the Vault: the secure input did not complete. Tell the user in one short sentence that the password was not saved."

// BrowserSecretPrepared is the Go spelling of PreparedBrowserSecret
// (browser-host.ts) for the remote routes: vaultCode never rides
// the remote respond routes, so Submit takes the typed secret and
// whether the entry is a vault fill. It returns "submitted" or
// "takeover" (BrowserSecretOutcomeSubmitted /
// BrowserSecretOutcomeTakeover below via the outcome constants);
// any error degrades to "takeover" in the registry. Cancel must be
// idempotent and must not call back into the registry.
type BrowserSecretPrepared interface {
	Submit(ctx context.Context, secret string, vaultFill bool) (string, error)
	Cancel()
}

// BrowserSecretSubmitOutcomeSubmitted / BrowserSecretSubmitOutcomeTakeover
// are the Prepared.Submit outcome strings (browser-host.ts).
const (
	BrowserSecretSubmitOutcomeSubmitted = "submitted"
	BrowserSecretSubmitOutcomeTakeover  = "takeover"
)

// BrowserSecretTypedLoginSave is one typed-password save handed to
// the vault saver after a submitted password-method secret. The
// password is a secret: it is sealed by the vault core and never
// logged, returned, or retained by the registry.
type BrowserSecretTypedLoginSave struct {
	AgentID  string
	Peer     PeerContext
	Origin   string
	Username string
	Password string
}

// BrowserSecretVaultSaveResult is the saver's non-secret answer
// (the VaultMemberSaveResult subset the agent note needs).
type BrowserSecretVaultSaveResult struct {
	ID      string
	Name    string
	Created bool
	Changed bool
}

// BrowserSecretVaultSaver saves one typed login. A non-nil error
// never fails the respond: the registry answers the Bun
// not-saved note and still resolves the hold complete.
type BrowserSecretVaultSaver interface {
	SaveTypedLogin(ctx context.Context, in BrowserSecretTypedLoginSave) (BrowserSecretVaultSaveResult, error)
}

// BrowserSecretPendingInput is one Register call: the takeover
// request fields (ipc-approvals.ts BrowserTakeoverRequest) plus the
// secret preparation. Secret is the validated metadata that rides
// the projection; the typed secret value itself only ever arrives
// later through Respond. Username is the submit_secret username
// argument the typed save stores under (Bun #saveTypedPassword
// falls back to "" when neither the call nor a chosen login names
// one). VaultLoginID marks a vault-filled entry: its submit is a
// vault fill, never a typed save. ExpiresAt zero means
// now+BrowserSecretDefaultTTL (or Options.DefaultTTL).
type BrowserSecretPendingInput struct {
	RequestID    json.RawMessage
	AgentID      string
	ThreadID     string
	TurnID       string
	TabID        string
	Secret       BrowserSecretWire
	Reason       string
	VaultSkip    string
	VaultLoginID string
	Username     string
	Prepared     BrowserSecretPrepared
	ExpiresAt    time.Time
}

// BrowserSecretResolution is the terminal answer delivered to the
// registering producer (the Bun pending.resolve result, minus the
// tool-result rendering). It never carries a secret.
type BrowserSecretResolution struct {
	RequestID         json.RawMessage
	AgentID           string
	ThreadID          string
	TurnID            string
	TabID             string
	Decision          string // complete | cancel
	Outcome           string // BrowserSecretOutcome*
	VaultNote         string
	ErrorNote         string
	VaultNotSaved     bool
	SecureInputFailed bool
	PersonCancelled   bool
	PageReloaded      bool
}

// BrowserSecretTakeoverEvent is emitted when a secret hold converts
// to a plain takeover (explicit takeover decision or a
// non-submitted submit): the coordinator emits the
// browser-takeover-requested event from it. Secret is the metadata
// copy that remains on the hold, or nil when it was cleared.
type BrowserSecretTakeoverEvent struct {
	RequestID    json.RawMessage
	AgentID      string
	ThreadID     string
	TurnID       string
	TabID        string
	Reason       string
	Secret       *BrowserSecretWire
	PageReloaded bool
}

// BrowserSecretHandle is Register's delivery handle for the
// terminal resolution. Done is buffered (capacity 1) and receives
// exactly one resolution if the hold resolves; a hold converted to
// a plain takeover delivers nothing until it later resolves,
// expires, or is resolved via ResolveTakeover.
type BrowserSecretHandle struct {
	done chan BrowserSecretResolution
}

// Done returns the resolution channel.
func (h *BrowserSecretHandle) Done() <-chan BrowserSecretResolution {
	if h == nil {
		return nil
	}
	return h.done
}

// BrowserSecretClaim is Claim's single-flight token: while a claim
// is held the entry is submitting and any Respond/Claim answers
// ErrBrowserSecretSubmitting. Release clears the flag exactly once
// (idempotent, and a no-op once the entry is gone). The claim
// carries only non-secret snapshot fields.
type BrowserSecretClaim struct {
	RequestID    json.RawMessage
	AgentID      string
	ThreadID     string
	TurnID       string
	TabID        string
	Secret       BrowserSecretWire
	VaultLoginID string

	reg      *BrowserSecretRegistry
	key      string
	entry    *browserSecretEntry
	released bool
}

// Release ends the claim (Bun's ensuring submitting=false).
func (c *BrowserSecretClaim) Release() {
	if c == nil || c.reg == nil {
		return
	}
	c.reg.mu.Lock()
	defer c.reg.mu.Unlock()
	if c.released {
		return
	}
	c.released = true
	if current, ok := c.reg.entries[c.key]; ok && current == c.entry {
		current.submitting = false
	}
}

// BrowserSecretResponse is one Respond call (the parsed
// RespondToBrowserSecretInput plus the transport facts the vault
// save needs). Secret is submit-only and is never retained.
type BrowserSecretResponse struct {
	RequestID   json.RawMessage
	AgentID     string
	Decision    string
	Secret      string
	SaveToVault bool
	Peer        PeerContext
}

// BrowserSecretRegistryOptions builds a BrowserSecretRegistry.
// Every field is optional. RunsTurn mirrors Bun's
// routines.runsTurn(turnId) evaluated at respond time. The hooks
// must not call back into the registry (they fire outside its lock,
// but re-entering from a hook that waits on a later Respond would
// deadlock the single-flight submitter).
type BrowserSecretRegistryOptions struct {
	Now           func() time.Time
	DefaultTTL    time.Duration
	VaultSaver    BrowserSecretVaultSaver
	RunsTurn      func(turnID string) bool
	BeginTakeover func(ctx context.Context, tabID string) (bool, error)
	OnTakeover    func(BrowserSecretTakeoverEvent)
	OnResolved    func(BrowserSecretResolution)
}

type browserSecretEntry struct {
	key          string
	requestID    json.RawMessage
	agentID      string
	threadID     string
	turnID       string
	tabID        string
	secret       BrowserSecretWire
	hasSecret    bool
	reason       string
	vaultSkip    string
	vaultLoginID string
	username     string
	prepared     BrowserSecretPrepared
	expiresAt    time.Time
	handle       *BrowserSecretHandle

	submitting        bool
	vaultNotSaved     bool
	secureInputFailed bool
	personCancelled   bool
	pageReloaded      bool
	resolved          bool
}

// BrowserSecretRegistry is the in-memory pending-secret registry.
// The zero value is usable (no vault saver: typed saves answer the
// Bun no-vault note); NewBrowserSecretRegistry is preferred. It is
// safe for concurrent use. A nil registry answers inactive/false
// everywhere instead of panicking.
type BrowserSecretRegistry struct {
	opts    BrowserSecretRegistryOptions
	mu      sync.Mutex
	entries map[string]*browserSecretEntry
}

var _ BrowserTailSecretVaultSeam = (*BrowserSecretRegistry)(nil)

// NewBrowserSecretRegistry builds an empty registry.
func NewBrowserSecretRegistry(opts BrowserSecretRegistryOptions) *BrowserSecretRegistry {
	reg := &BrowserSecretRegistry{opts: opts, entries: map[string]*browserSecretEntry{}}
	return reg
}

func (r *BrowserSecretRegistry) now() time.Time {
	if r != nil && r.opts.Now != nil {
		return r.opts.Now()
	}
	return time.Now()
}

func (r *BrowserSecretRegistry) ttl() time.Duration {
	if r != nil && r.opts.DefaultTTL > 0 {
		return r.opts.DefaultTTL
	}
	return BrowserSecretDefaultTTL
}

// HasVaultSaver reports whether typed-password saves have a real
// vault behind them — the attach gate for announcing
// browser-secret-vault-v1 (Bun announces it only with the vault
// option present).
func (r *BrowserSecretRegistry) HasVaultSaver() bool {
	if r == nil || r.opts.VaultSaver == nil {
		return false
	}
	return browserTailPresent(r.opts.VaultSaver)
}

// Len reports the number of live entries (secret holds plus
// converted plain takeovers), expiring due entries first.
func (r *BrowserSecretRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	actions := r.expireDueLocked()
	n := len(r.entries)
	r.mu.Unlock()
	r.fireActions(actions)
	return n
}

// Register adds one pending secret hold and returns its resolution
// handle. Validation mirrors the wire contracts: requestId via
// decodePendingRequestID, identifiers at most 128 UTF-16 units,
// secret metadata via validBrowserSecretWire (https origin,
// digits 4..12), reason/vaultSkip in their enums, and a non-nil
// Prepared (Bun refuses submit_secret outright when the browser
// host has no prepareSecret). A live duplicate requestId is
// refused; an expired one is expired first. No secret value is
// accepted here — the metadata only.
func (r *BrowserSecretRegistry) Register(in BrowserSecretPendingInput) (*BrowserSecretHandle, error) {
	if r == nil {
		return nil, errInvalid("browser secret registry is unavailable")
	}
	requestID, err := decodePendingRequestID(in.RequestID)
	if err != nil {
		return nil, errInvalid("browser secret request is invalid")
	}
	// Clone the metadata so a caller's later mutation cannot rewrite a hold.
	secret := in.Secret
	for _, id := range []string{in.AgentID, in.ThreadID, in.TurnID, in.TabID} {
		if !isBrowserVaultSkipIdentifier(id) {
			return nil, errInvalid("browser secret request is invalid")
		}
	}
	if !validBrowserSecretWire(&secret) {
		return nil, ErrInvalidBrowserSecretMetadata
	}
	if in.Reason != "" && in.Reason != browserTakeoverReasonSignIn {
		return nil, ErrInvalidBrowserTakeoverReason
	}
	if in.VaultSkip != "" && !IsBrowserVaultSkipReason(in.VaultSkip) {
		return nil, ErrInvalidBrowserVaultSkipReason
	}
	if !browserTailPresent(in.Prepared) {
		return nil, errInvalid("Secure authentication is unavailable.")
	}
	expiresAt := in.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = r.now().Add(r.ttl())
	}
	entry := &browserSecretEntry{
		key:          pendingInputKey(requestID),
		requestID:    append(json.RawMessage(nil), requestID...),
		agentID:      in.AgentID,
		threadID:     in.ThreadID,
		turnID:       in.TurnID,
		tabID:        in.TabID,
		secret:       secret,
		hasSecret:    true,
		reason:       in.Reason,
		vaultSkip:    in.VaultSkip,
		vaultLoginID: in.VaultLoginID,
		username:     in.Username,
		prepared:     in.Prepared,
		expiresAt:    expiresAt,
		handle:       &BrowserSecretHandle{done: make(chan BrowserSecretResolution, 1)},
	}
	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[string]*browserSecretEntry{}
	}
	var stale *browserSecretActions
	if existing, ok := r.entries[entry.key]; ok {
		if existing.expired(r.now()) {
			stale = new(browserSecretActions)
			r.expireLocked(existing, stale)
		} else {
			r.mu.Unlock()
			return nil, errInvalid("browser secret request is already pending")
		}
	}
	r.entries[entry.key] = entry
	r.mu.Unlock()
	if stale != nil {
		r.fireActions(*stale)
	}
	return entry.handle, nil
}

// Claim marks the matching secret hold submitting and returns its
// token. Unknown, secret-less (converted), wrong-agent, or expired
// holds answer ErrBrowserTailSecretInactive (wrapped); an
// in-flight submit answers ErrBrowserSecretSubmitting.
func (r *BrowserSecretRegistry) Claim(requestID json.RawMessage, agentID string) (*BrowserSecretClaim, error) {
	if r == nil {
		return nil, browserSecretInactive()
	}
	key := pendingInputKey(requestID)
	r.mu.Lock()
	entry, ok := r.entries[key]
	if !ok || entry.agentID != agentID || entry.prepared == nil {
		r.mu.Unlock()
		return nil, browserSecretInactive()
	}
	if entry.expired(r.now()) {
		actions := new(browserSecretActions)
		r.expireLocked(entry, actions)
		r.mu.Unlock()
		r.fireActions(*actions)
		return nil, browserSecretInactive()
	}
	if entry.submitting {
		r.mu.Unlock()
		return nil, ErrBrowserSecretSubmitting
	}
	entry.submitting = true
	claim := &BrowserSecretClaim{
		RequestID:    append(json.RawMessage(nil), entry.requestID...),
		AgentID:      entry.agentID,
		ThreadID:     entry.threadID,
		TurnID:       entry.turnID,
		TabID:        entry.tabID,
		Secret:       entry.secret,
		VaultLoginID: entry.vaultLoginID,
		reg:          r,
		key:          key,
		entry:        entry,
	}
	r.mu.Unlock()
	return claim, nil
}

// Respond applies one browser-secret response to its hold,
// mirroring respondToBrowserSecret (see the file header). The
// inactive case wraps ErrBrowserTailSecretInactive so the seam
// handler maps it to the 409 text.
func (r *BrowserSecretRegistry) Respond(ctx context.Context, resp BrowserSecretResponse) error {
	if r == nil {
		return browserSecretInactive()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch resp.Decision {
	case BrowserSecretDecisionSubmit:
		if resp.Secret == "" || utf16Len(resp.Secret) > browserEmptySecretLimit {
			return errInvalid("Invalid secure authentication response.")
		}
	case BrowserSecretDecisionCancel, BrowserSecretDecisionTakeover:
	default:
		return errInvalid("Invalid secure authentication response.")
	}
	key := pendingInputKey(resp.RequestID)

	r.mu.Lock()
	entry, ok := r.entries[key]
	if !ok || entry.agentID != resp.AgentID || entry.prepared == nil {
		r.mu.Unlock()
		return browserSecretInactive()
	}
	if entry.expired(r.now()) {
		actions := new(browserSecretActions)
		r.expireLocked(entry, actions)
		r.mu.Unlock()
		r.fireActions(*actions)
		return browserSecretInactive()
	}
	if entry.submitting {
		r.mu.Unlock()
		return ErrBrowserSecretSubmitting
	}

	switch resp.Decision {
	case BrowserSecretDecisionCancel:
		entry.personCancelled = true
		actions := new(browserSecretActions)
		r.resolveLocked(entry, BrowserSecretResolutionCancel, BrowserSecretOutcomeCancelled, "", "", actions)
		r.mu.Unlock()
		r.fireActions(*actions)
		return nil

	case BrowserSecretDecisionTakeover:
		actions := new(browserSecretActions)
		r.convertToTakeoverLocked(entry, false, resp.SaveToVault, actions)
		tabID := entry.tabID
		r.mu.Unlock()
		return r.finishTakeoverConversion(ctx, entry, tabID, actions)

	default: // submit
		entry.submitting = true
		prepared := entry.prepared
		vaultFill := entry.vaultLoginID != ""
		agentID, turnID, tabID := entry.agentID, entry.turnID, entry.tabID
		method, origin, username := entry.secret.Method, entry.secret.Origin, entry.username
		vaultLoginID := entry.vaultLoginID
		r.mu.Unlock()

		outcome, submitErr := prepared.Submit(ctx, resp.Secret, vaultFill)

		r.mu.Lock()
		current, ok := r.entries[key]
		if !ok || current != entry {
			// The hold resolved or was replaced while the submit
			// was in flight: Bun returns silently (the route has
			// already answered its success shape).
			r.mu.Unlock()
			return nil
		}
		entry.submitting = false
		if submitErr != nil {
			// Bun reduces the failure to a flag; the error text
			// (which a careless producer could derive from the
			// secret) is dropped here.
			entry.secureInputFailed = true
			outcome = BrowserSecretSubmitOutcomeTakeover
		}
		if outcome != BrowserSecretSubmitOutcomeSubmitted && outcome != BrowserSecretSubmitOutcomeTakeover {
			entry.secureInputFailed = true
			outcome = BrowserSecretSubmitOutcomeTakeover
		}

		if outcome == BrowserSecretSubmitOutcomeSubmitted {
			var vaultNote string
			switch {
			case vaultLoginID != "":
				vaultNote = fmt.Sprintf("OpenBot filled saved login %s; the user did not type it.", vaultLoginID)
			case resp.SaveToVault && method == "password":
				r.mu.Unlock()
				vaultNote = r.saveTypedPassword(ctx, resp.Peer, agentID, origin, username, resp.Secret)
				r.mu.Lock()
				current, ok = r.entries[key]
				if !ok || current != entry {
					r.mu.Unlock()
					return nil
				}
			}
			actions := new(browserSecretActions)
			r.resolveLocked(entry, BrowserSecretResolutionComplete, BrowserSecretOutcomeSubmitted, vaultNote, "", actions)
			r.mu.Unlock()
			r.fireActions(*actions)
			return nil
		}

		// Non-submitted outcome.
		if vaultLoginID != "" && r.runsTurn(turnID) {
			// Bun resolves the tool call with an error and
			// cancels the hold; the route still succeeds.
			actions := new(browserSecretActions)
			r.resolveLocked(entry, BrowserSecretResolutionCancel, BrowserSecretOutcomeVaultFillFailed, "",
				fmt.Sprintf("OpenBot could not finish filling saved login %s.", vaultLoginID), actions)
			r.mu.Unlock()
			r.fireActions(*actions)
			return nil
		}
		actions := new(browserSecretActions)
		r.convertToTakeoverLocked(entry, true, resp.SaveToVault, actions)
		r.mu.Unlock()
		return r.finishTakeoverConversion(ctx, entry, tabID, actions)
	}
}

// RespondAndSaveBrowserSecret is the BrowserTailSecretVaultSeam:
// the vault route's forced submit with saveToVault. The handler
// (browser_tail_caps.go) has already applied the handoff->vault
// claim gates and the forced-submit validation.
func (r *BrowserSecretRegistry) RespondAndSaveBrowserSecret(ctx context.Context, in BrowserTailSecretSave) error {
	return r.Respond(ctx, BrowserSecretResponse{
		RequestID:   in.RequestID,
		AgentID:     in.AgentID,
		Decision:    BrowserSecretDecisionSubmit,
		Secret:      in.Secret,
		SaveToVault: true,
		Peer:        in.Peer,
	})
}

// ResolveTakeover resolves a hold that is pending as a plain
// takeover (including a just-converted secret hold) with decision
// "complete" or "cancel" — the Bun respondToBrowserTakeover
// counterpart the manual-completion route will call. A secret hold
// resolved this way has its Prepared cancelled exactly once.
func (r *BrowserSecretRegistry) ResolveTakeover(requestID json.RawMessage, agentID, decision string) error {
	if r == nil {
		return browserSecretInactive()
	}
	if decision != BrowserSecretResolutionComplete && decision != BrowserSecretResolutionCancel {
		return errInvalid("Invalid browser takeover decision.")
	}
	key := pendingInputKey(requestID)
	r.mu.Lock()
	entry, ok := r.entries[key]
	if !ok || entry.agentID != agentID {
		r.mu.Unlock()
		return browserSecretInactive()
	}
	if entry.expired(r.now()) {
		actions := new(browserSecretActions)
		r.expireLocked(entry, actions)
		r.mu.Unlock()
		r.fireActions(*actions)
		return browserSecretInactive()
	}
	if entry.submitting {
		r.mu.Unlock()
		return ErrBrowserSecretSubmitting
	}
	if decision == BrowserSecretResolutionCancel {
		entry.personCancelled = true
	}
	outcome := BrowserSecretOutcomeCompleted
	if decision == BrowserSecretResolutionCancel {
		outcome = BrowserSecretOutcomeCancelled
	}
	vaultNote := ""
	if entry.vaultNotSaved {
		// Bun's #resolveBrowserTakeover substitutes the
		// typed-not-saved note for any decision when the flag is set.
		vaultNote = browserSecretTypedPasswordNotSaved
	}
	actions := new(browserSecretActions)
	r.resolveLocked(entry, decision, outcome, vaultNote, "", actions)
	r.mu.Unlock()
	r.fireActions(*actions)
	return nil
}

// Expire removes and resolves (cancel/expired) the matching hold
// if present and agent-matching, reporting whether it did. It is
// the explicit form of the lazy expiry; an already-expired hold
// still expires through it exactly once.
func (r *BrowserSecretRegistry) Expire(requestID json.RawMessage, agentID string) bool {
	if r == nil {
		return false
	}
	key := pendingInputKey(requestID)
	r.mu.Lock()
	entry, ok := r.entries[key]
	if !ok || entry.agentID != agentID {
		r.mu.Unlock()
		return false
	}
	actions := new(browserSecretActions)
	r.expireLocked(entry, actions)
	r.mu.Unlock()
	r.fireActions(*actions)
	return true
}

// ExpireDue sweeps every hold past its deadline and reports how
// many expired.
func (r *BrowserSecretRegistry) ExpireDue() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	actions := r.expireDueLocked()
	n := len(actions.resolutions)
	r.mu.Unlock()
	r.fireActions(actions)
	return n
}

// Snapshot returns defensive copies of every live hold as takeover
// request wires (secret metadata included while the hold still
// carries it, requiresReload after a failed submit), sorted by
// request key for determinism. Expired holds are expired first.
func (r *BrowserSecretRegistry) Snapshot() []BrowserTakeoverRequestWire {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	actions := r.expireDueLocked()
	out := make([]BrowserTakeoverRequestWire, 0, len(r.entries))
	for _, entry := range r.entries {
		out = append(out, entry.wire())
	}
	r.mu.Unlock()
	r.fireActions(actions)
	sort.Slice(out, func(i, j int) bool {
		left, right := pendingInputKey(out[i].RequestID), pendingInputKey(out[j].RequestID)
		if left != right {
			return left < right
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out
}

func (e *browserSecretEntry) expired(now time.Time) bool {
	return !e.expiresAt.IsZero() && !now.Before(e.expiresAt)
}

func (e *browserSecretEntry) wire() BrowserTakeoverRequestWire {
	wire := BrowserTakeoverRequestWire{
		RequestID: append(json.RawMessage(nil), e.requestID...),
		AgentID:   e.agentID,
		ThreadID:  e.threadID,
		TurnID:    e.turnID,
		TabID:     e.tabID,
		Reason:    e.reason,
		VaultSkip: e.vaultSkip,
	}
	if e.hasSecret {
		secret := e.secret
		wire.Secret = &secret
	}
	return wire
}

func browserSecretInactive() error {
	return fmt.Errorf("%w", ErrBrowserTailSecretInactive)
}

// browserSecretActions collects side effects gathered under the
// lock so they fire after it drops (Prepared.Cancel, hooks,
// handle delivery). Callbacks must not re-enter the registry.
type browserSecretActions struct {
	cancelPrepared BrowserSecretPrepared
	cancels        []BrowserSecretPrepared
	resolution     *BrowserSecretResolution
	handle         *BrowserSecretHandle
	takeover       *BrowserSecretTakeoverEvent
	resolutions    []BrowserSecretResolution
}

func (r *BrowserSecretRegistry) fireActions(actions browserSecretActions) {
	for _, prepared := range actions.cancels {
		if prepared != nil {
			prepared.Cancel()
		}
	}
	if actions.cancelPrepared != nil {
		actions.cancelPrepared.Cancel()
	}
	if actions.takeover != nil && r.opts.OnTakeover != nil {
		r.opts.OnTakeover(*actions.takeover)
	}
	// resolutions holds every resolution gathered by a sweep (the
	// single-resolution fields are the fast path for one entry).
	for _, resolution := range actions.resolutions {
		if r.opts.OnResolved != nil {
			r.opts.OnResolved(resolution)
		}
	}
	if actions.resolution != nil {
		if actions.handle != nil {
			select {
			case actions.handle.done <- *actions.resolution:
			default:
			}
		}
		if r.opts.OnResolved != nil {
			r.opts.OnResolved(*actions.resolution)
		}
	}
}

// resolveLocked retires entry (map delete, flags, resolution
// capture). The caller fires actions. Exactly-once: a resolved
// entry is out of the map and resolveLocked refuses to re-fire.
func (r *BrowserSecretRegistry) resolveLocked(entry *browserSecretEntry, decision, outcome, vaultNote, errorNote string, actions *browserSecretActions) {
	if entry.resolved {
		return
	}
	entry.resolved = true
	delete(r.entries, entry.key)
	if entry.prepared != nil {
		actions.cancelPrepared = entry.prepared
		entry.prepared = nil
	}
	resolution := BrowserSecretResolution{
		RequestID:         append(json.RawMessage(nil), entry.requestID...),
		AgentID:           entry.agentID,
		ThreadID:          entry.threadID,
		TurnID:            entry.turnID,
		TabID:             entry.tabID,
		Decision:          decision,
		Outcome:           outcome,
		VaultNote:         vaultNote,
		ErrorNote:         errorNote,
		VaultNotSaved:     entry.vaultNotSaved,
		SecureInputFailed: entry.secureInputFailed,
		PersonCancelled:   entry.personCancelled,
		PageReloaded:      entry.pageReloaded,
	}
	actions.resolution = &resolution
	actions.handle = entry.handle
	entry.vaultLoginID = ""
}

// expireLocked resolves entry as expired (cancel). It shares
// resolveLocked so the Prepared cancel and handle delivery stay
// exactly-once; sweeps collect it through resolutions instead.
func (r *BrowserSecretRegistry) expireLocked(entry *browserSecretEntry, actions *browserSecretActions) {
	single := &browserSecretActions{}
	r.resolveLocked(entry, BrowserSecretResolutionCancel, BrowserSecretOutcomeExpired, "", "", single)
	if single.resolution == nil {
		return
	}
	if actions.cancelPrepared == nil {
		actions.cancelPrepared = single.cancelPrepared
	}
	if single.handle != nil {
		select {
		case single.handle.done <- *single.resolution:
		default:
		}
	}
	actions.resolutions = append(actions.resolutions, *single.resolution)
}

// expireDueLocked expires every due entry. The caller must hold
// r.mu, unlock, then fire the returned actions. Prepared cancels
// are collected (never invoked under the lock); handle delivery is
// a non-blocking buffered send and stays under the lock so the
// exactly-once resolution cannot race a second expiry.
func (r *BrowserSecretRegistry) expireDueLocked() browserSecretActions {
	actions := browserSecretActions{}
	now := r.now()
	for _, entry := range r.entries {
		if !entry.expired(now) {
			continue
		}
		single := &browserSecretActions{}
		r.resolveLocked(entry, BrowserSecretResolutionCancel, BrowserSecretOutcomeExpired, "", "", single)
		if single.resolution == nil {
			continue
		}
		if single.cancelPrepared != nil {
			actions.cancels = append(actions.cancels, single.cancelPrepared)
		}
		if single.handle != nil {
			select {
			case single.handle.done <- *single.resolution:
			default:
			}
		}
		actions.resolutions = append(actions.resolutions, *single.resolution)
	}
	return actions
}

// convertToTakeoverLocked applies Bun's post-secret-answer cleanup
// (attention-registry lines 1500-1509) and captures the takeover
// event. failedSubmit distinguishes a submit that came back
// "takeover" (requiresReload, vaultNotSaved possible) from an
// explicit takeover decision (secret metadata deleted).
func (r *BrowserSecretRegistry) convertToTakeoverLocked(entry *browserSecretEntry, failedSubmit, saveRequested bool, actions *browserSecretActions) {
	if entry.prepared != nil {
		actions.cancelPrepared = entry.prepared
		entry.prepared = nil
	}
	entry.vaultLoginID = ""
	entry.vaultSkip = ""
	entry.submitting = false
	if failedSubmit && saveRequested && entry.hasSecret && entry.secret.Method == "password" {
		entry.vaultNotSaved = true
	}
	if failedSubmit && entry.hasSecret {
		entry.secret.RequiresReload = true
	} else {
		entry.hasSecret = false
		entry.secret = BrowserSecretWire{}
	}
	var secretCopy *BrowserSecretWire
	if entry.hasSecret {
		secret := entry.secret
		secretCopy = &secret
	}
	event := BrowserSecretTakeoverEvent{
		RequestID:    append(json.RawMessage(nil), entry.requestID...),
		AgentID:      entry.agentID,
		ThreadID:     entry.threadID,
		TurnID:       entry.turnID,
		TabID:        entry.tabID,
		Reason:       entry.reason,
		Secret:       secretCopy,
		PageReloaded: entry.pageReloaded,
	}
	actions.takeover = &event
}

// finishTakeoverConversion runs the browser half of a conversion
// outside the lock: cancel the prepared secret, begin the takeover
// on the tab (Bun #beginTakeover; a hook error propagates like
// Bun's yield* failure, after the mutations above already landed),
// then fire the takeover event hook.
func (r *BrowserSecretRegistry) finishTakeoverConversion(ctx context.Context, entry *browserSecretEntry, tabID string, actions *browserSecretActions) error {
	if actions.cancelPrepared != nil {
		actions.cancelPrepared.Cancel()
		actions.cancelPrepared = nil
	}
	reloaded := false
	if r.opts.BeginTakeover != nil {
		var err error
		reloaded, err = r.opts.BeginTakeover(ctx, tabID)
		if err != nil {
			return fmt.Errorf("browser_secret: begin takeover: %w", err)
		}
	}
	if actions.takeover != nil {
		if reloaded {
			r.mu.Lock()
			if current, ok := r.entries[entry.key]; ok && current == entry {
				entry.pageReloaded = true
			}
			r.mu.Unlock()
			actions.takeover.PageReloaded = true
		}
		if r.opts.OnTakeover != nil {
			r.opts.OnTakeover(*actions.takeover)
		}
	}
	return nil
}

func (r *BrowserSecretRegistry) runsTurn(turnID string) bool {
	if r == nil || r.opts.RunsTurn == nil {
		return false
	}
	return r.opts.RunsTurn(turnID)
}

// saveTypedPassword mirrors #saveTypedPassword's outcome strings.
// Any saver failure degrades to the not-saved note (Bun warns and
// continues); the returned note never contains the password.
func (r *BrowserSecretRegistry) saveTypedPassword(ctx context.Context, peer PeerContext, agentID, origin, username, password string) string {
	saver := r.opts.VaultSaver
	if !browserTailPresent(saver) {
		return "The password was not saved: no Vault is available."
	}
	res, err := saver.SaveTypedLogin(ctx, BrowserSecretTypedLoginSave{
		AgentID:  agentID,
		Peer:     peer,
		Origin:   origin,
		Username: username,
		Password: password,
	})
	if err != nil {
		return "The password was not saved in the Vault."
	}
	return fmt.Sprintf("The user saved this password in the Vault as login %s (%s).", res.ID, res.Name)
}
