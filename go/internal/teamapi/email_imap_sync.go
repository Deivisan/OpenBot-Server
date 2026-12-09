// Sync status + the email-sync-changed event (lane
// email_imap, capability email-sync-v1).
//
// Pinned contracts (fork @ 5221b9a222):
// packages/contracts/src/ipc-email.ts EmailSyncStatus
// {accountId, loaded, total, retryAt} and
// team-protocol/email-v1.ts EmailSyncEvent
// {type:"email-sync-changed", accounts} guarded by
// isEmailSyncStatusList (at most EMAIL_LIMITS.accounts
// entries). Bun producer: email-service.ts syncStatus()
// (progress per account + throttle retryAt) and
// syncChanged(), which suppresses re-sends whose JSON
// encoding is unchanged, plus email-sync.ts/email-watcher.ts
// driving progress from IMAP syncs and IDLE wakeups.
//
// This file is the status store + event builder behind
// those seams. The tracker holds per-account progress;
// the coordinator's watcher (or a real IMAP sync producer)
// calls SetProgress as pages land, NotifySyncChanged after
// progress/throttle changes, and serves Statuses to the
// overview handler. email-sync-v1 is announced only when a
// progress source AND the event emitter are both wired
// (email_imap_handlers.go); the zero-only sync shape the
// pre-existing overview emitted is not a producer.
package teamapi

import (
	"encoding/json"
	"sync"
	"time"
)

// EmailIMAPSyncChangedType is the event type string
// (email-v1.ts EmailSyncEvent).
const EmailIMAPSyncChangedType = "email-sync-changed"

// EmailIMAPSyncStatus is ipc-email EmailSyncStatus. It
// aliases the wire struct the overview already marshals
// (crm_email_routes.go emailSyncStatus) so both surfaces
// emit byte-identical shapes.
type EmailIMAPSyncStatus = emailSyncStatus

// EmailIMAPSyncEvent is team-protocol EmailSyncEvent:
// {type:"email-sync-changed", accounts:[...]}.
type EmailIMAPSyncEvent struct {
	Type     string                `json:"type"`
	Accounts []EmailIMAPSyncStatus `json:"accounts"`
}

// EmailIMAPSyncProgress is one account's sync progress as
// the watcher reports it (email-sync.ts progress + the
// throttle's retry instant). RetryAt nil means no cooldown.
type EmailIMAPSyncProgress struct {
	Loaded  int64
	Total   int64
	RetryAt *time.Time
}

// EmailIMAPSyncSource answers live per-account progress
// for the overview's sync field. The tracker below
// implements it; a coordinator sync engine may too.
type EmailIMAPSyncSource interface {
	IMAPSyncProgress(accountID string) (progress EmailIMAPSyncProgress, ok bool)
}

// EmailIMAPSyncTracker is the in-memory progress store
// behind syncStatus()/syncChanged(). Safe for concurrent
// use: watcher goroutines publish progress while request
// handlers read statuses.
type EmailIMAPSyncTracker struct {
	mu       sync.Mutex
	progress map[string]EmailIMAPSyncProgress
	lastSent string
}

// NewEmailIMAPSyncTracker builds an empty tracker.
func NewEmailIMAPSyncTracker() *EmailIMAPSyncTracker {
	return &EmailIMAPSyncTracker{progress: make(map[string]EmailIMAPSyncProgress)}
}

// SetProgress records one account's progress (a watcher
// page landing, or a throttle cooldown starting/clearing
// with RetryAt). Negative counts clamp to 0, mirroring the
// non-negative guarded wire shape.
func (t *EmailIMAPSyncTracker) SetProgress(accountID string, progress EmailIMAPSyncProgress) {
	if t == nil || accountID == "" {
		return
	}
	if progress.Loaded < 0 {
		progress.Loaded = 0
	}
	if progress.Total < 0 {
		progress.Total = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.progress == nil {
		t.progress = make(map[string]EmailIMAPSyncProgress)
	}
	t.progress[accountID] = progress
}

// IMAPSyncProgress implements EmailIMAPSyncSource.
func (t *EmailIMAPSyncTracker) IMAPSyncProgress(accountID string) (EmailIMAPSyncProgress, bool) {
	if t == nil {
		return EmailIMAPSyncProgress{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	progress, ok := t.progress[accountID]
	return progress, ok
}

// Statuses builds the wire statuses for accountIDs in the
// given order (Bun maps accounts.list() order), with a
// zero progress for accounts the watcher has not reported
// yet. The result is never nil: the overview carries an
// array even with no accounts.
func (t *EmailIMAPSyncTracker) Statuses(accountIDs []string) []EmailIMAPSyncStatus {
	statuses := make([]EmailIMAPSyncStatus, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		statuses = append(statuses, emailIMAPSyncStatusFor(t, accountID))
	}
	return statuses
}

// NotifySyncChanged emits the email-sync-changed event for
// accountIDs unless its JSON encoding matches the last one
// sent (Bun syncChanged dedupe). It reports whether an
// event was emitted. emit must not block on the tracker;
// the daemon emitter only forwards to the remote glue.
func (t *EmailIMAPSyncTracker) NotifySyncChanged(accountIDs []string, emit func(EmailIMAPSyncEvent)) bool {
	if t == nil || emit == nil {
		return false
	}
	event, ok := EmailIMAPSyncEventFor(t.Statuses(accountIDs))
	if !ok {
		return false
	}
	raw, err := json.Marshal(event.Accounts)
	if err != nil {
		return false
	}
	t.mu.Lock()
	if string(raw) == t.lastSent {
		t.mu.Unlock()
		return false
	}
	t.lastSent = string(raw)
	t.mu.Unlock()
	emit(event)
	return true
}

// EmailIMAPSyncEventFor validates statuses against the
// event guard (isEmailSyncStatusList: at most
// EMAIL_LIMITS.accounts entries) and wraps them in the
// email-sync-changed event. Over-limit input is refused
// whole, like the client decoder.
func EmailIMAPSyncEventFor(statuses []EmailIMAPSyncStatus) (EmailIMAPSyncEvent, bool) {
	if len(statuses) > emailLimitAccounts {
		return EmailIMAPSyncEvent{}, false
	}
	accounts := statuses
	if accounts == nil {
		accounts = []EmailIMAPSyncStatus{}
	}
	return EmailIMAPSyncEvent{Type: EmailIMAPSyncChangedType, Accounts: accounts}, true
}

// emailIMAPSyncStatusFor resolves one account's wire status
// from a progress source (nil source or unknown account =
// the pre-sync zero shape the overview always carried).
func emailIMAPSyncStatusFor(source EmailIMAPSyncSource, accountID string) EmailIMAPSyncStatus {
	status := EmailIMAPSyncStatus{AccountID: accountID, Loaded: 0, Total: 0, RetryAt: nil}
	if source == nil {
		return status
	}
	progress, ok := source.IMAPSyncProgress(accountID)
	if !ok {
		return status
	}
	status.Loaded = progress.Loaded
	status.Total = progress.Total
	if progress.RetryAt != nil {
		retryAt := progress.RetryAt.UTC().Format("2006-01-02T15:04:05.000Z")
		status.RetryAt = &retryAt
	}
	return status
}
