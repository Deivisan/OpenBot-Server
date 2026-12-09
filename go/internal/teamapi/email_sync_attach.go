// Router attach for the email sync watcher (lane
// email_sync): builds the poller and delegates to
// WithEmailIMAPCapabilities with the tracker's Sync
// source and the daemon's email-sync-changed emitter,
// so email-sync-v1 is announced exactly when the full
// producer chain is linked — real dialer + access
// resolver + tracker fed by the watcher + emitter +
// overview handler installed (the conditions already
// enforced inside WithEmailIMAPCapabilities).
//
// Call this ONCE at startup INSTEAD of the plain
// WithEmailIMAPCapabilities block the email_wire lane
// left for the coordinator: this attach passes SMTP /
// Model / FilesBridgeWired / OnEmailChanged through, so
// one call wires multi-account and domain-rules (with
// their seams) plus sync. Calling both attaches would
// double-wrap the overview/add-account/apply handlers
// (delegation stays correct, but it is not idempotent).
// When any required seam is nil (Email, Dial, Access or
// OnSyncChanged) nothing is installed, nothing is
// announced and the returned watcher is nil — the
// pre-existing deferrals keep answering.
//
// The watcher is NOT started here: the coordinator owns
// the lifecycle (go watcher.Run(d.ctx) after the remote
// glue exists, so the emitter can reach peers; the
// daemon context stops it). Announced names are returned
// for the daemon log, like the other With* attaches.
package teamapi

import "time"

// EmailSyncDeps is the attach surface for
// WithEmailIMAPCapabilities' sync producer. Fields
// mirror EmailIMAPDeps where they overlap; the watcher
// is built from Dial/Access/Accounts/Enabled plus the
// tracker/sink/throttle and the On* hooks.
type EmailSyncDeps struct {
	// Email is the local email store (settings gate,
	// accounts, preferences, account-id source).
	// Required.
	Email *EmailStore
	// Dial opens IMAP sessions (also used by the
	// multi-account/domain-rules handlers when SMTP
	// is supplied). Required.
	Dial EmailIMAPDialer
	// SMTP verifies accounts during add-account
	// (optional; enables email-multi-account-v1 with
	// Dial via the inner attach).
	SMTP EmailSMTPVerifier
	// Model generates reply suggestions (optional;
	// enables email-suggest-v1 with Dial+Access).
	Model EmailIMAPSuggestModel
	// Access opens stored secrets. Required.
	Access EmailIMAPAccessResolver
	// Accounts overrides the poll set (nil =
	// EmailSyncAccountIDs(Email): accounts with a
	// secret, store order).
	Accounts func() []string
	// Enabled overrides the settings gate (nil =
	// Email preferences Enabled, re-read each poll).
	Enabled func() bool
	// Tracker receives progress (nil = new; the
	// returned watcher's Tracker() is the one to log
	// or inspect).
	Tracker *EmailIMAPSyncTracker
	// Folders answers cached folder lists for the
	// overview. When it also implements
	// EmailSyncFolderSink (EmailWireFolderCache does)
	// the watcher writes polled lists through it; see
	// FolderSink to supply the writer separately.
	Folders EmailIMAPFolderCache
	// FolderSink receives changed folder lists from
	// the watcher (nil = Folders when it is a sink).
	FolderSink EmailSyncFolderSink
	// Throttle is the cooldown store (nil = new with
	// Bun bounds).
	Throttle *EmailSyncThrottle
	// OnSyncChanged receives email-sync-changed
	// events (required — without the emitter the
	// capability stays unannounced). The daemon
	// wires d.emitEmailSyncChanged here.
	OnSyncChanged func(EmailIMAPSyncEvent)
	// OnEmailChanged fires after verified account
	// writes (inner attach) and, when OnMailChanged
	// is nil, after watcher-detected mail changes
	// (the Bun onChanged analogue for folder totals).
	OnEmailChanged func()
	// OnMailChanged fires per account when the
	// watcher's folder snapshot changes (Bun
	// onMail → sync.kick). Overrides the OnEmailChanged
	// fallback above.
	OnMailChanged func(accountID string)
	// FilesBridgeWired attests the coordinator
	// registered the attachment bridge REF (gates
	// email-files-v1 in the inner attach).
	FilesBridgeWired bool
	// WatcherOptions tunes the poller (intervals,
	// timeouts, clock).
	WatcherOptions EmailSyncWatcherOptions
	// Now supplies timestamps for the inner attach
	// (suggest prompts; nil = time.Now).
	Now func() time.Time
}

// WithEmailSyncCapabilities builds the watcher and
// installs the IMAP-backed handlers through
// WithEmailIMAPCapabilities, announcing email-sync-v1
// only when the producer chain is complete (see the
// file header). It returns the watcher (nil when the
// required seams are missing — then nothing was
// installed) and the announced capability names for
// the daemon log. Start the watcher with
// `go watcher.Run(ctx)`; stop is ctx cancellation.
func (r *Router) WithEmailSyncCapabilities(deps EmailSyncDeps) (*EmailSyncWatcher, []string) {
	if r == nil || deps.Email == nil || deps.Dial == nil || deps.Access == nil || deps.OnSyncChanged == nil {
		return nil, nil
	}
	tracker := deps.Tracker
	if tracker == nil {
		tracker = NewEmailIMAPSyncTracker()
	}
	sink := deps.FolderSink
	if sink == nil {
		if candidate, ok := deps.Folders.(EmailSyncFolderSink); ok {
			sink = candidate
		}
	}
	onMail := deps.OnMailChanged
	if onMail == nil && deps.OnEmailChanged != nil {
		onMail = func(string) { deps.OnEmailChanged() }
	}
	accounts := deps.Accounts
	if accounts == nil {
		accounts = EmailSyncAccountIDs(deps.Email)
	}
	enabled := deps.Enabled
	if enabled == nil {
		store := deps.Email
		enabled = func() bool { return store.Preferences().Enabled }
	}
	watcher := NewEmailSyncWatcher(EmailSyncWatcherDeps{
		Dial:          deps.Dial,
		Access:        deps.Access,
		Accounts:      accounts,
		Enabled:       enabled,
		Tracker:       tracker,
		FolderSink:    sink,
		Throttle:      deps.Throttle,
		OnSyncChanged: deps.OnSyncChanged,
		OnMail:        onMail,
		Options:       deps.WatcherOptions,
	})
	announced := r.WithEmailIMAPCapabilities(EmailIMAPDeps{
		Email:            deps.Email,
		Dial:             deps.Dial,
		SMTP:             deps.SMTP,
		Model:            deps.Model,
		Access:           deps.Access,
		Sync:             tracker,
		Folders:          deps.Folders,
		OnEmailChanged:   deps.OnEmailChanged,
		OnSyncChanged:    deps.OnSyncChanged,
		FilesBridgeWired: deps.FilesBridgeWired,
		Now:              deps.Now,
	})
	return watcher, announced
}
