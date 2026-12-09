// IMAP sync watcher/poller: the real producer behind
// email-sync-v1 (lane email_sync).
//
// Until this lane, email-sync-v1 had the status store
// (EmailIMAPSyncTracker, lane email_imap) and the wire
// dialer (lane email_wire) but no producer feeding the
// tracker: the overview's sync field was always the
// zero shape and the email-sync-changed event never
// fired. This file is that producer.
//
// Bun producers (fork @ 5221b9a222): email-watcher.ts
// keeps one IDLE connection per account (exists/expunge/
// flags wake it, a 2min NOOP poll is the fallback,
// reconnect backoff 30s→5min), and on mail arrival it
// kicks email-sync.ts, whose first sync pass reports
// per-page progress {loaded,total} while later passes
// stay silent unless something changed. Failures cool
// the account down in email-throttle.ts; syncStatus()
// (email-service.ts) merges progress + throttle.until
// into EmailSyncStatus {accountId,loaded,total,retryAt}
// and syncChanged() suppresses unchanged JSON.
//
// What the Go seams allow — and what this watcher does:
// EmailIMAPSession exposes ListFolders/FetchThread/
// DownloadPart/Close but no IDLE, NOOP or SEARCH, and
// the wire dialer (email_wire_imap.go) is one short
// connection per DialIMAP. So the watcher is a POLLER:
// each cycle resolves access, dials, lists folders
// (LIST + per-folder STATUS on the wire) and closes.
// Honest divergences from the Bun host, all documented
// in docs/lanes/email_sync.md:
//
//   - No IDLE push: new mail is detected at the next
//     poll (default 2min, the Bun watcher's POLL_MS
//     fallback), not instantly.
//   - loaded/total counts messages accounted by folder
//     STATUS (sum of Total over selectable folders) at
//     the last successful poll, not pages loaded by a
//     list-page sync engine (the Go host has no page
//     producer yet; /v1/email/list stays a deferral).
//     The wire shape is identical and the numbers move
//     when mail arrives or leaves.
//   - Sender rules (applyRules/MOVE in email-watcher.ts)
//     are not run: no SEARCH/FETCH-envelope/MOVE on the
//     session seam. Domain-rule moves stay with the
//     apply handler that already validates folders.
//   - Throttle hits carry no server hint (error codes
//     only), so the cooldown wait is the account's own
//     doubling step (60s→15min, email-throttle.ts).
//
// Cycle semantics: a successful poll stores a folder
// snapshot (path → total/unread); when the snapshot
// changes (or on the first success) the watcher writes
// the folders through FolderSink (the overview cache),
// fires OnMail (the kick analogue) and refreshes
// loaded/total. A failed poll hits the throttle, keeps
// the last loaded/total, stamps retryAt, backs the
// account off (30s→5min, max with the remaining
// cooldown) and reports onState(code). Parent-context
// cancellation aborts the cycle without recording a
// failure — shutdown is not an account error. Every
// status-affecting step ends in notify(), which the
// tracker dedupes by JSON exactly like syncChanged().
//
// Security invariants: the password lives only inside
// EmailIMAPAccess (json:"-"); failures surface as
// EmailIMAPError codes only, and the optional Logf
// receives the account id and code — never host,
// username or server text.
package teamapi

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"
)

// Poll/backoff defaults from email-watcher.ts
// (POLL_MS=2min, FIRST_BACKOFF_MS=30s,
// LAST_BACKOFF_MS=5min) and email-imap.ts
// (OPERATION_TIMEOUT_MS=60s per cycle).
const (
	emailSyncDefaultPollInterval = 2 * time.Minute
	emailSyncDefaultOpTimeout    = 60 * time.Second
	emailSyncDefaultFirstBackoff = 30 * time.Second
	emailSyncDefaultLastBackoff  = 5 * time.Minute
)

// EmailSyncWatcherOptions tunes the poller. Zero fields
// fall back to the Bun defaults above.
type EmailSyncWatcherOptions struct {
	// PollInterval is the tick between full polls
	// (default 2min). Kick and PollOnce bypass it.
	PollInterval time.Duration
	// OpTimeout bounds one account cycle (resolve +
	// dial + list) via context (default 60s).
	OpTimeout time.Duration
	// FirstBackoff/LastBackoff bound the reconnect
	// backoff after consecutive failures
	// (defaults 30s / 5min).
	FirstBackoff time.Duration
	LastBackoff  time.Duration
	// Now supplies the clock (nil = time.Now; tests
	// pin it). The throttle shares it.
	Now func() time.Time
}

func (o EmailSyncWatcherOptions) pollInterval() time.Duration {
	if o.PollInterval > 0 {
		return o.PollInterval
	}
	return emailSyncDefaultPollInterval
}

func (o EmailSyncWatcherOptions) opTimeout() time.Duration {
	if o.OpTimeout > 0 {
		return o.OpTimeout
	}
	return emailSyncDefaultOpTimeout
}

func (o EmailSyncWatcherOptions) firstBackoff() time.Duration {
	if o.FirstBackoff > 0 {
		return o.FirstBackoff
	}
	return emailSyncDefaultFirstBackoff
}

func (o EmailSyncWatcherOptions) lastBackoff() time.Duration {
	last := o.LastBackoff
	if last <= 0 {
		last = emailSyncDefaultLastBackoff
	}
	if last < o.firstBackoff() {
		last = o.firstBackoff()
	}
	return last
}

func (o EmailSyncWatcherOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// EmailSyncFolderSink receives a freshly polled folder
// list (Bun sync.putFolders / cachedFolders). The wire
// folder cache implements it via PutEmailSyncFolders
// below (same package, so no edit to email_wire_*.go).
type EmailSyncFolderSink interface {
	PutEmailSyncFolders(accountID string, folders []EmailFolder)
}

// PutEmailSyncFolders replaces the cached folder list
// for one account (watcher writes, overview reads).
// A copy is stored so the caller's slice may be reused.
func (c *EmailWireFolderCache) PutEmailSyncFolders(accountID string, folders []EmailFolder) {
	if c == nil || accountID == "" {
		return
	}
	out := make([]EmailFolder, len(folders))
	copy(out, folders)
	c.mu.Lock()
	if c.folders == nil {
		c.folders = make(map[string][]EmailFolder)
	}
	c.folders[accountID] = out
	c.mu.Unlock()
}

// Forget drops one account's recorded progress from the
// tracker (Bun sync.forget deleting its progress entry;
// Statuses then reports the zero shape). It reports
// whether an entry existed. The caller notifies.
func (t *EmailIMAPSyncTracker) Forget(accountID string) bool {
	if t == nil || accountID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.progress == nil {
		return false
	}
	if _, ok := t.progress[accountID]; !ok {
		return false
	}
	delete(t.progress, accountID)
	return true
}

// EmailSyncWatcherDeps is the injectable surface of the
// poller. Dial and Access are required for any poll to
// run; everything else degrades gracefully (no tracker
// => the watcher owns one, no emitter => statuses still
// land in the tracker for the overview, no Accounts =>
// only PollOnce/Kick-driven accounts are tracked).
type EmailSyncWatcherDeps struct {
	// Dial opens one IMAP session per cycle.
	Dial EmailIMAPDialer
	// Access opens a stored account's secret.
	Access EmailIMAPAccessResolver
	// Accounts lists the account IDs to poll each tick
	// (nil = the accounts the watcher has polled;
	// attach defaults it to the store's accounts with
	// a secret, Bun's password-non-null set).
	Accounts func() []string
	// Enabled gates every poll (nil = always; attach
	// defaults it to the email preferences flag, Bun's
	// restartWatcher stopped state).
	Enabled func() bool
	// Tracker receives progress/retryAt (nil = new).
	Tracker *EmailIMAPSyncTracker
	// FolderSink receives changed folder lists
	// (nil = overview folders stay as they were).
	FolderSink EmailSyncFolderSink
	// Throttle is the cooldown store (nil = new with
	// Bun bounds and a nil changed callback — the
	// watcher notifies itself after its own hits).
	Throttle *EmailSyncThrottle
	// OnSyncChanged receives deduped
	// email-sync-changed events.
	OnSyncChanged func(EmailIMAPSyncEvent)
	// OnMail fires when an account's folder snapshot
	// changes (Bun onMail → sync.kick). Nil = the
	// folder sink + status event are the only effects.
	OnMail func(accountID string)
	// OnState reports connection state transitions:
	// code "" on a successful poll, the EmailIMAPError
	// code on failure (Bun onState(accountId, err|null),
	// which the service turns into email-changed on
	// transitions).
	OnState func(accountID string, code string)
	// Logf receives code-only failure lines (nil =
	// silent).
	Logf func(format string, args ...any)
	// Options tunes intervals/timeouts/clock.
	Options EmailSyncWatcherOptions
}

type emailSyncFolderMark struct {
	total  int64
	unread int64
}

type emailSyncAccountState struct {
	marks       map[string]emailSyncFolderMark
	hasSnapshot bool
	loaded      int64
	total       int64
	backoff     time.Duration
	nextAt      time.Time
}

// EmailSyncWatcher polls IMAP accounts on a ticker and
// keeps an EmailIMAPSyncTracker (loaded/total/retryAt
// per account) plus the email-sync-changed event feed
// current. Run owns the loop goroutine; PollOnce and
// Kick are safe to call from any goroutine. The zero
// value is not usable — build via NewEmailSyncWatcher.
type EmailSyncWatcher struct {
	dial          EmailIMAPDialer
	access        EmailIMAPAccessResolver
	accounts      func() []string
	enabled       func() bool
	tracker       *EmailIMAPSyncTracker
	folderSink    EmailSyncFolderSink
	throttle      *EmailSyncThrottle
	onSyncChanged func(EmailIMAPSyncEvent)
	onMail        func(accountID string)
	onState       func(accountID string, code string)
	logf          func(format string, args ...any)
	options       EmailSyncWatcherOptions

	// pollMu serializes cycles (Run ticks, Kick and
	// PollOnce never dial the same account twice at
	// once, and the tracker writes stay ordered).
	pollMu sync.Mutex
	// mu guards states/sawEnabled only; never held
	// across IMAP I/O.
	mu         sync.Mutex
	states     map[string]*emailSyncAccountState
	sawEnabled bool
	kick       chan string
}

// NewEmailSyncWatcher builds a poller over deps. A nil
// Tracker/Throttle are created; missing Dial/Access make
// every poll a no-op (polled=false) rather than a panic.
func NewEmailSyncWatcher(deps EmailSyncWatcherDeps) *EmailSyncWatcher {
	tracker := deps.Tracker
	if tracker == nil {
		tracker = NewEmailIMAPSyncTracker()
	}
	throttle := deps.Throttle
	if throttle == nil {
		throttle = NewEmailSyncThrottle(0, 0, deps.Options.Now, nil)
	}
	return &EmailSyncWatcher{
		dial:          deps.Dial,
		access:        deps.Access,
		accounts:      deps.Accounts,
		enabled:       deps.Enabled,
		tracker:       tracker,
		folderSink:    deps.FolderSink,
		throttle:      throttle,
		onSyncChanged: deps.OnSyncChanged,
		onMail:        deps.OnMail,
		onState:       deps.OnState,
		logf:          deps.Logf,
		options:       deps.Options,
		states:        make(map[string]*emailSyncAccountState),
		kick:          make(chan string, 1),
	}
}

// Tracker returns the progress store the watcher feeds
// (the attach passes it to the overview's Sync source).
func (w *EmailSyncWatcher) Tracker() *EmailIMAPSyncTracker {
	if w == nil {
		return nil
	}
	return w.tracker
}

// Throttle returns the cooldown store (retryAt source;
// Cooling lets a future producer pause like Bun's pool).
func (w *EmailSyncWatcher) Throttle() *EmailSyncThrottle {
	if w == nil {
		return nil
	}
	return w.throttle
}

func (w *EmailSyncWatcher) valid() bool {
	return w != nil && w.dial != nil && w.access != nil && w.tracker != nil
}

func (w *EmailSyncWatcher) isEnabled() bool {
	return w.enabled == nil || w.enabled()
}

func (w *EmailSyncWatcher) now() time.Time {
	return w.options.now()
}

func (w *EmailSyncWatcher) log(format string, args ...any) {
	if w != nil && w.logf != nil {
		w.logf(format, args...)
	}
}

// accountIDs resolves the current poll set: the deps
// Accounts list deduped in order, or (no Accounts func)
// the accounts with watcher state, sorted.
func (w *EmailSyncWatcher) accountIDs() []string {
	if w == nil {
		return nil
	}
	if w.accounts != nil {
		seen := make(map[string]bool)
		ids := []string{}
		for _, id := range w.accounts() {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		return ids
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.states))
	for id := range w.states {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// notify emits the deduped email-sync-changed event for
// the current account set (tracker.NotifySyncChanged).
func (w *EmailSyncWatcher) notify() {
	if w == nil || w.tracker == nil || w.onSyncChanged == nil {
		return
	}
	w.tracker.NotifySyncChanged(w.accountIDs(), w.onSyncChanged)
}

func (w *EmailSyncWatcher) state(accountID string) *emailSyncAccountState {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.states == nil {
		w.states = make(map[string]*emailSyncAccountState)
	}
	st, ok := w.states[accountID]
	if !ok {
		st = &emailSyncAccountState{}
		w.states[accountID] = st
	}
	return st
}

// Run polls immediately, then on every PollInterval tick
// and on Kick, until ctx ends. It never returns an error:
// per-account failures are cooldowns/backoff, and ctx
// cancellation is the only exit (an in-flight cycle sees
// its context die and aborts silently; the wire dialer
// closes the connection via context.AfterFunc).
func (w *EmailSyncWatcher) Run(ctx context.Context) {
	if !w.valid() || ctx == nil {
		return
	}
	w.pollAll(ctx)
	timer := time.NewTimer(w.options.pollInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.pollAll(ctx)
			timer.Reset(w.options.pollInterval())
		case accountID := <-w.kick:
			_, _ = w.poll(ctx, accountID, true)
		}
	}
}

// Kick wakes the Run loop to poll one account now
// (Bun sync.kick on mail arrival / account changes).
// It coalesces: a pending kick is enough. Without a
// running loop the kick is dropped — call PollOnce for
// a synchronous cycle. A cooling account is not polled
// (Bun kick checks paused() the same way).
func (w *EmailSyncWatcher) Kick(accountID string) {
	if w == nil || accountID == "" {
		return
	}
	select {
	case w.kick <- accountID:
	default:
	}
}

// PollOnce runs one synchronous poll cycle for an
// account, bypassing the backoff gate (nextAt) but not
// the throttle cooldown or the enabled gate. It reports
// whether a cycle actually ran and, when it ran and
// failed, the EmailIMAPError code. Cooling/disabled/
// cancelled/invalid cycles report (false, nil). Cycles
// are serialized, and the On* callbacks fire inside the
// cycle: they must not call PollOnce/Kick synchronously
// (the daemon emitter only forwards, like the tracker's
// own contract).
func (w *EmailSyncWatcher) PollOnce(ctx context.Context, accountID string) (bool, *EmailIMAPError) {
	if ctx == nil {
		ctx = context.Background()
	}
	return w.poll(ctx, accountID, true)
}

// pollAll polls every configured account once (Run tick
// path: backoff gate applies). Accounts that vanished
// from the set are forgotten (state, throttle, tracker)
// with one notify, and disabling the feature clears all
// progress once (Bun sync.stop).
func (w *EmailSyncWatcher) pollAll(ctx context.Context) {
	ids := w.accountIDs()
	if !w.isEnabled() {
		w.mu.Lock()
		was := w.sawEnabled
		w.sawEnabled = false
		w.mu.Unlock()
		if was {
			for _, id := range ids {
				w.tracker.SetProgress(id, EmailIMAPSyncProgress{Loaded: 0, Total: 0, RetryAt: nil})
			}
			w.notify()
		}
		return
	}
	w.mu.Lock()
	w.sawEnabled = true
	w.mu.Unlock()

	if w.forgetRemoved(ids) {
		w.notify()
	}
	for _, id := range ids {
		_, _ = w.poll(ctx, id, false)
	}
}

// forgetRemoved drops state for accounts no longer in
// ids. It reports whether anything was forgotten.
func (w *EmailSyncWatcher) forgetRemoved(ids []string) bool {
	keep := make(map[string]bool, len(ids))
	for _, id := range ids {
		keep[id] = true
	}
	w.mu.Lock()
	removed := []string{}
	for id := range w.states {
		if !keep[id] {
			removed = append(removed, id)
			delete(w.states, id)
		}
	}
	w.mu.Unlock()
	for _, id := range removed {
		w.throttle.Forget(id)
		w.tracker.Forget(id)
	}
	return len(removed) > 0
}

// poll runs one cycle. force skips only the backoff
// gate (nextAt); cooldown and enabled always apply.
func (w *EmailSyncWatcher) poll(ctx context.Context, accountID string, force bool) (bool, *EmailIMAPError) {
	if !w.valid() || accountID == "" || ctx.Err() != nil {
		return false, nil
	}
	if !w.isEnabled() {
		return false, nil
	}
	w.mu.Lock()
	w.sawEnabled = true
	w.mu.Unlock()
	w.pollMu.Lock()
	defer w.pollMu.Unlock()

	now := w.now()
	if until := w.throttle.Until(accountID); until != nil {
		st := w.state(accountID)
		w.mu.Lock()
		loaded, total := st.loaded, st.total
		w.mu.Unlock()
		w.tracker.SetProgress(accountID, EmailIMAPSyncProgress{Loaded: loaded, Total: total, RetryAt: until})
		w.notify()
		return false, nil
	}
	if !force {
		st := w.state(accountID)
		w.mu.Lock()
		nextAt := st.nextAt
		w.mu.Unlock()
		if now.Before(nextAt) {
			return false, nil
		}
	}

	cycleCtx, cancel := context.WithTimeout(ctx, w.options.opTimeout())
	defer cancel()

	folders, fail := w.cycle(cycleCtx, accountID)
	if ctx.Err() != nil {
		// Parent cancellation (shutdown): abort without
		// recording a failure or touching the tracker.
		return false, nil
	}
	if fail != nil {
		return w.failCycle(accountID, fail)
	}
	w.succeedCycle(accountID, folders)
	return true, nil
}

// cycle is the IMAP work of one poll: resolve, dial,
// list, close. Recording (success or failure) is the
// caller's job, after the cancellation check.
func (w *EmailSyncWatcher) cycle(ctx context.Context, accountID string) ([]EmailFolder, *EmailIMAPError) {
	access, fail := w.access.ResolveIMAPAccess(ctx, accountID)
	if fail != nil {
		return nil, fail
	}
	session, _, fail := w.dial.DialIMAP(ctx, access)
	if fail != nil {
		return nil, fail
	}
	if session == nil {
		return nil, emailIMAPFail(EmailIMAPErrServer)
	}
	folders, _, fail := session.ListFolders(ctx)
	_ = session.Close()
	if fail != nil {
		return nil, fail
	}
	return folders, nil
}

// succeedCycle records a good poll: snapshot diff,
// folder sink, OnMail, progress refresh, state hook.
func (w *EmailSyncWatcher) succeedCycle(accountID string, folders []EmailFolder) {
	marks, sum := emailSyncSnapshot(folders)
	st := w.state(accountID)
	w.mu.Lock()
	changed := !st.hasSnapshot || !emailSyncMarksEqual(st.marks, marks)
	st.marks = marks
	st.hasSnapshot = true
	st.loaded = sum
	st.total = sum
	st.backoff = 0
	st.nextAt = time.Time{}
	w.mu.Unlock()

	w.throttle.Passed(accountID)
	w.tracker.SetProgress(accountID, EmailIMAPSyncProgress{Loaded: sum, Total: sum, RetryAt: nil})
	if changed && w.folderSink != nil {
		w.folderSink.PutEmailSyncFolders(accountID, folders)
	}
	w.notify()
	if changed && w.onMail != nil {
		w.onMail(accountID)
	}
	if w.onState != nil {
		w.onState(accountID, "")
	}
}

// failCycle records a failed poll: throttle hit (retryAt),
// backoff advance, state hook. Progress keeps the last
// successful loaded/total.
func (w *EmailSyncWatcher) failCycle(accountID string, fail *EmailIMAPError) (bool, *EmailIMAPError) {
	until := w.throttle.Hit(accountID, 0)
	st := w.state(accountID)
	w.mu.Lock()
	if st.backoff <= 0 {
		st.backoff = w.options.firstBackoff()
	}
	delay := st.backoff
	if remaining := w.throttle.Remaining(accountID); remaining > delay {
		delay = remaining
	}
	st.nextAt = w.now().Add(delay)
	st.backoff = minDuration(st.backoff*2, w.options.lastBackoff())
	loaded, total := st.loaded, st.total
	w.mu.Unlock()

	w.tracker.SetProgress(accountID, EmailIMAPSyncProgress{Loaded: loaded, Total: total, RetryAt: until})
	w.notify()
	if w.onState != nil {
		w.onState(accountID, fail.Code)
	}
	w.log("daemon: email sync poll failed account=%s code=%s", accountID, fail.Code)
	return true, fail
}

// emailSyncSnapshot reduces one folder list to the
// change-detection marks (every folder path) and the
// progress total (STATUS MESSAGES summed over selectable
// folders, saturating at math.MaxInt64, negatives 0).
func emailSyncSnapshot(folders []EmailFolder) (map[string]emailSyncFolderMark, int64) {
	marks := make(map[string]emailSyncFolderMark, len(folders))
	var sum int64
	for _, folder := range folders {
		if folder.Path == "" {
			continue
		}
		total := folder.Total
		if total < 0 {
			total = 0
		}
		unread := folder.Unread
		if unread < 0 {
			unread = 0
		}
		marks[folder.Path] = emailSyncFolderMark{total: total, unread: unread}
		if folder.Selectable {
			if total > math.MaxInt64-sum {
				sum = math.MaxInt64
			} else {
				sum += total
			}
		}
	}
	return marks, sum
}

func emailSyncMarksEqual(a, b map[string]emailSyncFolderMark) bool {
	if len(a) != len(b) {
		return false
	}
	for path, mark := range a {
		if other, ok := b[path]; !ok || other != mark {
			return false
		}
	}
	return true
}

// EmailSyncAccountIDs adapts the email store to the
// watcher's Accounts source: accounts carrying a secret
// (Bun accountIds(): password non-null entries), in
// store order. A nil store yields nil (no source).
func EmailSyncAccountIDs(store *EmailStore) func() []string {
	if store == nil {
		return nil
	}
	return func() []string {
		entries := store.Accounts()
		ids := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.Secret != "" && entry.Account.ID != "" {
				ids = append(ids, entry.Account.ID)
			}
		}
		return ids
	}
}
