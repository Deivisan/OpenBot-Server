// Daemon attach helper for the IMAP-backed email
// capabilities (lane email_attach): builds the real
// Dial/SMTP/Access/FolderCache seams over the wire
// producers (lane email_wire) and hands
// WithEmailIMAPCapabilities (lane email_imap) a gated
// EmailIMAPDeps, so the daemon wiring is a one-liner
// instead of a hand-assembled deps literal that can
// drift:
//
//	emailWiring := teamapi.NewEmailIMAPWiring(emailStore, teamapi.EmailIMAPWiringOptions{
//		MultiAccount:   true,
//		DomainRules:    true,
//		OnEmailChanged: d.emitEmailChanged,
//	})
//	if announced := emailWiring.Attach(d.router); len(announced) > 0 {
//		d.logf("daemon: email imap capabilities announced: %v", announced)
//	}
//
// Pinned contracts (fork @ 5221b9a222):
// team-protocol/email-v1.ts (the five side strings and
// the email-sync-changed event) and ipc-email.ts.
// Producers: email_wire_imap.go / email_wire_smtp.go /
// email_wire_access.go behind the email_imap seams.
//
// Honest opt-ins — this helper never fabricates a
// producer. Flags gate which seams reach Deps, mirroring
// the per-capability conditions WithEmailIMAPCapabilities
// itself enforces:
//
//   - MultiAccount: the capability is linked only when
//     the flag is set AND the Dial and SMTP seams are
//     real (wire-built by default, or explicitly
//     supplied). SMTP reaches Deps only under this flag.
//   - DomainRules: only when the flag is set AND Dial
//     and Access are real. Access reaches Deps only
//     under DomainRules/Suggest/Files.
//   - Suggest: only when the flag is set AND Dial,
//     Access and a Model are all supplied. This helper
//     never builds a model; without one it stays off.
//   - Files: only when the flag is set AND Dial, Access
//     and the FilesBridgeWired certification are all
//     present. This helper never registers the bridge
//     binary REF; the coordinator flips the certification
//     only after registering it (see the lane report).
//
// Shared-seam note: Suggest and Files both put the real
// Dial+Access into Deps, and domain-rules downstream is
// exactly Dial+Access — so linking either also links
// email-domain-rules-v1. That announcement is truthful
// (the same real seams are its producer), not a leak:
// there is no honest way to run suggest/files over IMAP
// without the domain-rule producer also being live.
//   - Sync: only when the flag is set AND a tracker and
//     the OnSyncChanged emitter are both supplied. The
//     tracker is a store, not a producer: live progress
//     still requires the coordinator's watcher/IDLE to
//     call SetProgress, so Sync stays off until then.
//   - FolderCache: built over the real dialer/resolver
//     by default (override with FolderCache, opt out
//     with DisableFolderCache). It feeds the overview's
//     folder list only — by itself it announces nothing
//     (email-sync-v1 still requires the Sync trio).
//
// Security posture: the default Access seam is
// EmailWireAccessResolver, which returns the stored
// secret as the in-memory password — the current Go
// store posture documented in crm_email_store.go (no
// host cipher seam yet). Enabling DomainRules/Suggest/
// Files accepts that posture; when a cipher lands, swap
// it via the Access override and nothing else changes.
// Passwords live only in EmailIMAPAccess (json:"-") and
// never enter errors or logs from this helper.
//
// The zero value is safe: Attach on EmailIMAPWiring{}
// announces nothing. A nil store yields a zero Deps
// (WithEmailIMAPCapabilities is a no-op without a
// store). Interface overrides that are typed nils are
// treated as absent (and the real wire producer is
// built instead), so a careless (*T)(nil) cannot sneak
// a nil seam past the gates.
package teamapi

import (
	"context"
	"reflect"
	"time"
)

// EmailIMAPWiringOptions is the input to
// NewEmailIMAPWiring. Every seam left nil is built from
// the real wire producers over the store; every flag
// left false withholds its producer from the deps.
type EmailIMAPWiringOptions struct {
	// Wire configures the default wire dialer/verifier
	// (zero = Bun defaults: 20s connect, 60s operation).
	// Ignored for seams supplied explicitly.
	Wire EmailWireOptions
	// Dial overrides the IMAP dialer (tests, or a future
	// pooled dialer). Nil = NewEmailWireIMAPDialer(Wire).
	Dial EmailIMAPDialer
	// SMTP overrides the SMTP verifier. Nil =
	// NewEmailWireSMTPVerifier(Wire).
	SMTP EmailSMTPVerifier
	// Access overrides the account-secret resolver.
	// Nil = EmailWireAccessResolver over the store
	// (see the file header for the posture caveat).
	Access EmailIMAPAccessResolver
	// FolderCache overrides the overview folder cache.
	// Nil = a real EmailWireFolderCache over Dial/Access
	// (unless DisableFolderCache).
	FolderCache EmailIMAPFolderCache
	// DisableFolderCache withholds the folder cache from
	// the deps even when Dial/Access are real.
	DisableFolderCache bool

	// MultiAccount links email-multi-account-v1 (needs
	// Dial+SMTP in the deps).
	MultiAccount bool
	// DomainRules links email-domain-rules-v1 (needs
	// Dial+Access in the deps).
	DomainRules bool
	// Suggest links email-suggest-v1 (needs Dial+Access
	// and Model). Off unless Model is supplied.
	Suggest bool
	// Model is the one-shot suggestion model seam. This
	// helper never constructs one.
	Model EmailIMAPSuggestModel
	// Files links email-files-v1 (needs Dial+Access and
	// FilesBridgeWired). Off unless the coordinator has
	// registered the bridge binary REF.
	Files bool
	// FilesBridgeWired certifies the coordinator
	// registered the attachment REF (see
	// ResolveEmailIMAPAttachment). Forwarded only when
	// Files also links.
	FilesBridgeWired bool
	// Sync links email-sync-v1 (needs SyncTracker and
	// OnSyncChanged). Off until a watcher feeds the
	// tracker and the daemon emitter is wired.
	Sync bool
	// SyncTracker is the progress store the watcher
	// feeds via SetProgress. Retained on the wiring
	// even while Sync is off, for the future watcher.
	SyncTracker *EmailIMAPSyncTracker
	// OnSyncChanged forwards tracker-deduped
	// email-sync-changed events (the daemon emitter).
	OnSyncChanged func(EmailIMAPSyncEvent)
	// OnEmailChanged fires after verified account/dRule
	// writes (the daemon emits `email-changed`).
	OnEmailChanged func()
	// Now supplies suggest-prompt timestamps (nil =
	// time.Now in the handlers; tests pin it).
	Now func() time.Time
}

// EmailIMAPWiring is the hoisted attach input for
// WithEmailIMAPCapabilities: the gated Deps plus the
// retained references the coordinator needs after the
// attach (the concrete folder cache for RefreshFolders,
// the sync tracker for watcher progress). Build it with
// NewEmailIMAPWiring; pass Deps (or Attach) to the router.
type EmailIMAPWiring struct {
	// Store is the hoisted email store (also Deps.Email).
	Store *EmailStore
	// Deps is the gated attach input: a seam is present
	// here only when its opt-in flag linked (see the
	// file header), so Attach can never announce a
	// capability whose producer this helper withheld.
	Deps EmailIMAPDeps
	// FolderCache is the concrete wire cache when the
	// default was built; nil when a custom FolderCache
	// override was supplied (its owner refreshes it) or
	// the cache was disabled/unavailable.
	FolderCache *EmailWireFolderCache
	// SyncTracker is the supplied tracker, retained so
	// the watcher can SetProgress and
	// NotifyEmailSyncChanged can dedupe+emit. Nil when
	// none was supplied.
	SyncTracker *EmailIMAPSyncTracker
}

// emailAttachNonNil reports whether an interface value
// is present and not a typed nil (reflect on typed-nil
// interfaces is the classic sneak-past-the-gate bug).
func emailAttachNonNil(v any) bool {
	if v == nil {
		return false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface,
		reflect.Map, reflect.Pointer, reflect.Slice,
		reflect.UnsafePointer:
		return !rv.IsNil()
	default:
		return true
	}
}

// NewEmailIMAPWiring builds the gated deps over the real
// wire producers (or the supplied overrides). A nil
// store yields a zero Deps: nothing can link, because
// every producer needs the store for its gate/accounts.
func NewEmailIMAPWiring(store *EmailStore, opts EmailIMAPWiringOptions) EmailIMAPWiring {
	wiring := EmailIMAPWiring{Store: store, SyncTracker: opts.SyncTracker}
	if store == nil {
		return wiring
	}

	// Base seams: explicit override, else the real wire
	// producer. Typed-nil overrides count as absent.
	dial := opts.Dial
	if !emailAttachNonNil(dial) {
		dial = NewEmailWireIMAPDialer(opts.Wire)
	}
	smtp := opts.SMTP
	if !emailAttachNonNil(smtp) {
		smtp = NewEmailWireSMTPVerifier(opts.Wire)
	}
	access := opts.Access
	if !emailAttachNonNil(access) {
		access = EmailWireAccessResolver{Store: store}
	}

	// Folder cache (feeds the overview only; announces
	// nothing by itself).
	var folders EmailIMAPFolderCache
	switch {
	case opts.DisableFolderCache:
		// Withheld on purpose.
	case emailAttachNonNil(opts.FolderCache):
		folders = opts.FolderCache
	case emailAttachNonNil(dial) && emailAttachNonNil(access):
		wiring.FolderCache = &EmailWireFolderCache{Dial: dial, Access: access}
		folders = wiring.FolderCache
	}

	// Per-capability links, mirroring the gates in
	// WithEmailIMAPCapabilities exactly.
	multiLinked := opts.MultiAccount && emailAttachNonNil(dial) && emailAttachNonNil(smtp)
	domainLinked := opts.DomainRules && emailAttachNonNil(dial) && emailAttachNonNil(access)
	suggestLinked := opts.Suggest && emailAttachNonNil(dial) &&
		emailAttachNonNil(access) && emailAttachNonNil(opts.Model)
	filesLinked := opts.Files && emailAttachNonNil(dial) &&
		emailAttachNonNil(access) && opts.FilesBridgeWired
	syncLinked := opts.Sync && opts.SyncTracker != nil && opts.OnSyncChanged != nil

	deps := EmailIMAPDeps{
		Email:          store,
		Folders:        folders,
		OnEmailChanged: opts.OnEmailChanged,
		Now:            opts.Now,
	}
	if multiLinked || domainLinked || suggestLinked || filesLinked {
		deps.Dial = dial
	}
	if multiLinked {
		deps.SMTP = smtp
	}
	if domainLinked || suggestLinked || filesLinked {
		deps.Access = access
	}
	if suggestLinked {
		deps.Model = opts.Model
	}
	if filesLinked {
		deps.FilesBridgeWired = true
	}
	if syncLinked {
		deps.Sync = opts.SyncTracker
		deps.OnSyncChanged = opts.OnSyncChanged
	}
	wiring.Deps = deps
	return wiring
}

// Attach runs the IMAP capability attach with the gated
// deps and returns what it announced, for the daemon
// log. A nil router attaches nothing.
func (w EmailIMAPWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	return r.WithEmailIMAPCapabilities(w.Deps)
}

// RefreshFolders dials the account once through the
// concrete wire cache and replaces its folder entry for
// the overview. It is the hook the coordinator's watcher
// calls after (re)connects. Without the concrete cache
// (custom override, disabled, or no store) it fails
// closed with the "server" code and never dials.
func (w EmailIMAPWiring) RefreshFolders(ctx context.Context, accountID string) *EmailIMAPError {
	if w.FolderCache == nil {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return w.FolderCache.RefreshFolders(ctx, accountID)
}

// NotifyEmailSyncChanged forwards the tracker's
// deduped email-sync-changed event for accountIDs to
// the OnSyncChanged wired into Deps, reporting whether
// an event was emitted. It is false while Sync is not
// linked (no emitter in Deps) — the watcher calls this
// after each SetProgress once the trio is complete.
func (w EmailIMAPWiring) NotifyEmailSyncChanged(accountIDs []string) bool {
	return w.Deps.NotifyEmailIMAPSyncChanged(w.SyncTracker, accountIDs)
}

// EmailIMAPSyncChangedWireMap renders a validated
// email-sync-changed event as the map the daemon's
// remote emitter broadcasts
// (`{"type":"email-sync-changed","accounts":[...]}`).
// The type string and the accounts guard
// (isEmailSyncStatusList: at most EMAIL_LIMITS.accounts
// entries, nil rendered as []) are re-checked here, so
// an over-limit or mistyped event fails closed instead
// of reaching a peer.
func EmailIMAPSyncChangedWireMap(event EmailIMAPSyncEvent) (map[string]any, bool) {
	if event.Type != EmailIMAPSyncChangedType {
		return nil, false
	}
	validated, ok := EmailIMAPSyncEventFor(event.Accounts)
	if !ok {
		return nil, false
	}
	return map[string]any{"type": validated.Type, "accounts": validated.Accounts}, true
}
