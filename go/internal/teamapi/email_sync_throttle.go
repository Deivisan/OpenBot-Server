// Per-account failure cooldown for the email sync
// watcher (lane email_sync, capability email-sync-v1).
//
// Mirror of the Bun host's email-throttle.ts
// (EmailThrottle, fork @ 5221b9a222): the first cooldown
// is 60s and doubles up to 15min; a Hit while already
// cooling is a no-op (Bun `hit` returns early); Passed
// clears an expired cooldown (the pool's success tap);
// Forget drops the account entirely (account removal).
// The cooldown's end instant is what syncStatus reports
// as retryAt (email-service.ts throttle.until).
//
// In the Bun host the same throttle also pauses pooled
// request sessions (ImapPool growth while cooling) and
// gets hits from throttled server replies (hint ms from
// the IMAP logger). The Go seams carry only error codes,
// so this throttle receives hint=0 (wait = the account's
// current step) and only the watcher consults it; request
// handlers do not check Cooling yet — a documented
// divergence, see docs/lanes/email_sync.md. The changed
// callback (Bun: syncChanged) fires outside the lock so
// it may safely notify through the tracker.
package teamapi

import (
	"sync"
	"time"
)

// Cooldown bounds from email-throttle.ts
// (FIRST_COOLDOWN_MS / LAST_COOLDOWN_MS).
const (
	emailSyncDefaultFirstCooldown = 60 * time.Second
	emailSyncDefaultLastCooldown  = 15 * time.Minute
)

type emailSyncCooldown struct {
	until time.Time
	next  time.Duration
}

// EmailSyncThrottle is the per-account cooldown store
// behind the watcher's retryAt. Safe for concurrent use.
type EmailSyncThrottle struct {
	mu       sync.Mutex
	accounts map[string]emailSyncCooldown
	first    time.Duration
	last     time.Duration
	now      func() time.Time
	changed  func()
}

// NewEmailSyncThrottle builds a throttle. Zero or
// inverted bounds fall back to the Bun defaults; a nil
// now is time.Now; changed (may be nil) fires after Hit,
// Passed-clears and Forget-removes, outside the lock.
func NewEmailSyncThrottle(first, last time.Duration, now func() time.Time, changed func()) *EmailSyncThrottle {
	if first <= 0 {
		first = emailSyncDefaultFirstCooldown
	}
	if last < first {
		last = emailSyncDefaultLastCooldown
		if last < first {
			last = first
		}
	}
	if now == nil {
		now = time.Now
	}
	return &EmailSyncThrottle{
		accounts: make(map[string]emailSyncCooldown),
		first:    first,
		last:     last,
		now:      now,
		changed:  changed,
	}
}

func (t *EmailSyncThrottle) fireChanged() {
	if t != nil && t.changed != nil {
		t.changed()
	}
}

// Hit starts (or extends, once expired) the account's
// cooldown like Bun hit(): while cooling it is a no-op
// and returns the existing instant; otherwise the wait
// is clamp(max(currentStep, hint), first, last) and the
// next step doubles. It returns the cooldown end.
func (t *EmailSyncThrottle) Hit(accountID string, hint time.Duration) *time.Time {
	if t == nil || accountID == "" {
		return nil
	}
	t.mu.Lock()
	if t.accounts == nil {
		t.accounts = make(map[string]emailSyncCooldown)
	}
	now := t.now()
	current, ok := t.accounts[accountID]
	if ok && current.until.After(now) {
		until := current.until
		t.mu.Unlock()
		return &until
	}
	step := t.first
	if ok {
		step = current.next
	}
	wait := step
	if hint > wait {
		wait = hint
	}
	if wait > t.last {
		wait = t.last
	}
	if wait <= 0 {
		wait = t.first
	}
	until := now.Add(wait)
	t.accounts[accountID] = emailSyncCooldown{until: until, next: minDuration(wait*2, t.last)}
	t.mu.Unlock()
	t.fireChanged()
	return &until
}

// Remaining is how long the account still cools (0 when
// not cooling), Bun remaining().
func (t *EmailSyncThrottle) Remaining(accountID string) time.Duration {
	if t == nil || accountID == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	current, ok := t.accounts[accountID]
	if !ok {
		return 0
	}
	if left := current.until.Sub(t.now()); left > 0 {
		return left
	}
	return 0
}

// Cooling reports whether the account is in cooldown.
func (t *EmailSyncThrottle) Cooling(accountID string) bool {
	return t.Remaining(accountID) > 0
}

// Until returns the cooldown end instant while cooling,
// nil otherwise (Bun until(): null unless cooling).
func (t *EmailSyncThrottle) Until(accountID string) *time.Time {
	if t == nil || accountID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	current, ok := t.accounts[accountID]
	if !ok || !current.until.After(t.now()) {
		return nil
	}
	until := current.until
	return &until
}

// Passed clears the account's cooldown once it has
// expired (Bun passed(), called after a successful op).
// A still-active cooldown is kept.
func (t *EmailSyncThrottle) Passed(accountID string) {
	if t == nil || accountID == "" {
		return
	}
	t.mu.Lock()
	current, ok := t.accounts[accountID]
	if !ok || current.until.After(t.now()) {
		t.mu.Unlock()
		return
	}
	delete(t.accounts, accountID)
	t.mu.Unlock()
	t.fireChanged()
}

// Forget drops the account's cooldown (account removed).
func (t *EmailSyncThrottle) Forget(accountID string) {
	if t == nil || accountID == "" {
		return
	}
	t.mu.Lock()
	_, ok := t.accounts[accountID]
	if ok {
		delete(t.accounts, accountID)
	}
	t.mu.Unlock()
	if ok {
		t.fireChanged()
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
