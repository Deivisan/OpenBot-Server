// Hermetic tests for the email sync watcher (lane
// email_sync): fake dialer/session/access, a pinned
// clock, zero network. Reuses the email_imap lane's
// fakes (fakeEmailIMAPAccessResolver, emailIMAPFreshRouter,
// crmEmail* helpers) from the same test package.
package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fakes ---

type emailSyncFakeSession struct {
	mu         sync.Mutex
	folders    []EmailFolder
	fail       *EmailIMAPError
	blockOnCtx bool
	entered    chan struct{}
	listCalls  int
	closeCalls int
}

func (s *emailSyncFakeSession) ListFolders(ctx context.Context) ([]EmailFolder, string, *EmailIMAPError) {
	s.mu.Lock()
	s.listCalls++
	block := s.blockOnCtx
	entered := s.entered
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block {
		<-ctx.Done()
		return nil, "", emailIMAPFail(EmailIMAPErrTimeout)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, "", s.fail
	}
	out := make([]EmailFolder, len(s.folders))
	copy(out, s.folders)
	return out, "/", nil
}

func (s *emailSyncFakeSession) FetchThread(ctx context.Context, refs []EmailMessageRef) ([]EmailIMAPThreadMessage, *EmailIMAPError) {
	return nil, emailIMAPFail(EmailIMAPErrServer)
}

func (s *emailSyncFakeSession) DownloadPart(ctx context.Context, ref EmailMessageRef, part string) (EmailIMAPPart, *EmailIMAPError) {
	return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrServer)
}

func (s *emailSyncFakeSession) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.mu.Unlock()
	return nil
}

func (s *emailSyncFakeSession) setFolders(folders []EmailFolder) {
	s.mu.Lock()
	s.folders = folders
	s.mu.Unlock()
}

func (s *emailSyncFakeSession) calls() (list, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCalls, s.closeCalls
}

type emailSyncFakeDialer struct {
	mu      sync.Mutex
	session *emailSyncFakeSession
	fail    *EmailIMAPError
	calls   int
}

func (d *emailSyncFakeDialer) DialIMAP(ctx context.Context, access EmailIMAPAccess) (EmailIMAPSession, bool, *EmailIMAPError) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.fail != nil {
		return nil, false, d.fail
	}
	if d.session == nil {
		return nil, false, emailIMAPFail(EmailIMAPErrServer)
	}
	return d.session, false, nil
}

func (d *emailSyncFakeDialer) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *emailSyncFakeDialer) setFail(fail *EmailIMAPError) {
	d.mu.Lock()
	d.fail = fail
	d.mu.Unlock()
}

type emailSyncFakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *emailSyncFakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *emailSyncFakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type emailSyncEventLog struct {
	mu     sync.Mutex
	events []EmailIMAPSyncEvent
}

func (l *emailSyncEventLog) emit(event EmailIMAPSyncEvent) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *emailSyncEventLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func (l *emailSyncEventLog) at(i int) EmailIMAPSyncEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events[i]
}

type emailSyncStateLog struct {
	mu    sync.Mutex
	codes []string
}

func (l *emailSyncStateLog) record(accountID string, code string) {
	l.mu.Lock()
	l.codes = append(l.codes, code)
	l.mu.Unlock()
}

func (l *emailSyncStateLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.codes))
	copy(out, l.codes)
	return out
}

func emailSyncTestFolders(inboxTotal, inboxUnread int64) []EmailFolder {
	role := "inbox"
	return []EmailFolder{
		{AccountID: "acct-1", Path: "INBOX", Name: "INBOX", Role: &role, Selectable: true, Total: inboxTotal, Unread: inboxUnread},
		{AccountID: "acct-1", Path: "Sent", Name: "Sent", Selectable: true, Total: 3},
		// Non-selectable: in the snapshot marks, out of the progress sum.
		{AccountID: "acct-1", Path: "Archive", Name: "Archive", Selectable: false, Total: 100},
	}
}

func emailSyncTestWatcher(dialer *emailSyncFakeDialer, clock *emailSyncFakeClock, log *emailSyncEventLog, extra func(*EmailSyncWatcherDeps)) *EmailSyncWatcher {
	deps := EmailSyncWatcherDeps{
		Dial:   dialer,
		Access: fakeEmailIMAPAccessResolver{passwords: map[string]string{"acct-1": "pw-test"}},
		Accounts: func() []string {
			return []string{"acct-1"}
		},
		OnSyncChanged: log.emit,
		Options: EmailSyncWatcherOptions{
			Now:          clock.now,
			PollInterval: time.Hour, // tests drive cycles explicitly
			OpTimeout:    time.Second,
		},
	}
	if extra != nil {
		extra(&deps)
	}
	return NewEmailSyncWatcher(deps)
}

func emailSyncWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func emailSyncRetryString(t *testing.T, tracker *EmailIMAPSyncTracker, accountID string) string {
	t.Helper()
	statuses := tracker.Statuses([]string{accountID})
	if len(statuses) != 1 || statuses[0].RetryAt == nil {
		t.Fatalf("statuses: %+v, want one entry with retryAt", statuses)
	}
	return *statuses[0].RetryAt
}

func emailSyncISO(when time.Time) string {
	return when.UTC().Format("2006-01-02T15:04:05.000Z")
}

// --- throttle (email-throttle.ts mirror) ---

func TestEmailSyncThrottle(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	changes := 0
	throttle := NewEmailSyncThrottle(0, 0, clock.now, func() { changes++ })

	until := throttle.Hit("acct-1", 0)
	if until == nil || !until.Equal(clock.t.Add(time.Minute)) {
		t.Fatalf("first hit: %v, want +60s (Bun FIRST_COOLDOWN)", until)
	}
	if again := throttle.Hit("acct-1", 0); again == nil || !again.Equal(*until) {
		t.Fatalf("hit while cooling must be a no-op: %v vs %v", again, until)
	}
	if changes != 1 {
		t.Fatalf("changed fired %d times, want 1 (no-op hit stays silent)", changes)
	}
	if !throttle.Cooling("acct-1") || throttle.Remaining("acct-1") != time.Minute {
		t.Fatalf("cooling/remaining wrong")
	}
	clock.advance(30 * time.Second)
	if throttle.Remaining("acct-1") != 30*time.Second {
		t.Fatalf("remaining after 30s: %v, want 30s", throttle.Remaining("acct-1"))
	}
	throttle.Passed("acct-1")
	if !throttle.Cooling("acct-1") {
		t.Fatalf("Passed must keep an active cooldown")
	}
	clock.advance(31 * time.Second)
	if throttle.Cooling("acct-1") || throttle.Until("acct-1") != nil || throttle.Remaining("acct-1") != 0 {
		t.Fatalf("expired cooldown must read as not cooling")
	}
	// Expired: next step doubles (Bun next = wait*2).
	until2 := throttle.Hit("acct-1", 0)
	if until2 == nil || !until2.Equal(clock.t.Add(2*time.Minute)) {
		t.Fatalf("second hit: %v, want +120s doubling", until2)
	}
	clock.advance(121 * time.Second)
	throttle.Passed("acct-1")
	if throttle.Cooling("acct-1") {
		t.Fatalf("Passed must clear an expired cooldown")
	}
	until3 := throttle.Hit("acct-1", 0)
	if until3 == nil || !until3.Equal(clock.t.Add(time.Minute)) {
		t.Fatalf("hit after Passed: %v, want fresh +60s", until3)
	}
	// Hint clamps to the 15min cap; a tiny hint keeps the step.
	if capped := throttle.Hit("acct-2", 20*time.Minute); capped == nil || !capped.Equal(clock.t.Add(15*time.Minute)) {
		t.Fatalf("hint cap: %v, want +15min", capped)
	}
	if tiny := throttle.Hit("acct-3", time.Millisecond); tiny == nil || !tiny.Equal(clock.t.Add(time.Minute)) {
		t.Fatalf("tiny hint: %v, want +60s step", tiny)
	}
	throttle.Forget("acct-1")
	if throttle.Cooling("acct-1") {
		t.Fatalf("Forget must drop the cooldown")
	}
	if until := throttle.Hit("", 0); until != nil {
		t.Fatalf("empty account hit: %v, want nil", until)
	}
}

// --- watcher cycles ---

func TestEmailSyncWatcherPollCycleAndDedupe(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(10, 2)}
	dialer := &emailSyncFakeDialer{session: session}
	log := &emailSyncEventLog{}
	states := &emailSyncStateLog{}
	cache := &EmailWireFolderCache{}
	mailCalls := 0
	mailMu := &sync.Mutex{}
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.Tracker = NewEmailIMAPSyncTracker()
		deps.FolderSink = cache
		deps.OnState = states.record
		deps.OnMail = func(string) {
			mailMu.Lock()
			mailCalls++
			mailMu.Unlock()
		}
	})
	tracker := watcher.Tracker()
	ctx := context.Background()

	polled, fail := watcher.PollOnce(ctx, "acct-1")
	if !polled || fail != nil {
		t.Fatalf("poll 1: polled=%v fail=%v, want true/nil", polled, fail)
	}
	if dialer.callCount() != 1 {
		t.Fatalf("dial calls=%d, want 1", dialer.callCount())
	}
	if _, closes := session.calls(); closes != 1 {
		t.Fatalf("session closes=%d, want 1", closes)
	}
	progress, ok := tracker.IMAPSyncProgress("acct-1")
	if !ok || progress.Loaded != 13 || progress.Total != 13 || progress.RetryAt != nil {
		t.Fatalf("progress: %+v ok=%v, want 13/13 no retry (non-selectable excluded)", progress, ok)
	}
	if log.count() != 1 {
		t.Fatalf("events=%d, want 1", log.count())
	}
	event := log.at(0)
	if event.Type != "email-sync-changed" || len(event.Accounts) != 1 {
		t.Fatalf("event: %+v", event)
	}
	acct := event.Accounts[0]
	if acct.AccountID != "acct-1" || acct.Loaded != 13 || acct.Total != 13 || acct.RetryAt != nil {
		t.Fatalf("event account: %+v", acct)
	}
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	for _, want := range []string{`"type":"email-sync-changed"`, `"accountId":"acct-1"`, `"loaded":13`, `"total":13`, `"retryAt":null`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("event json %s missing %s", raw, want)
		}
	}
	if cached, ok := cache.IMAPFolders("acct-1"); !ok || len(cached) != 3 {
		t.Fatalf("folder cache: ok=%v len=%d, want the polled list", ok, len(cached))
	}

	// Unchanged snapshot: no new event, no OnMail (Bun dedupe).
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail != nil {
		t.Fatalf("poll 2: polled=%v fail=%v", polled, fail)
	}
	if log.count() != 1 {
		t.Fatalf("events after unchanged poll=%d, want 1 (deduped)", log.count())
	}
	mailMu.Lock()
	if mailCalls != 1 {
		t.Fatalf("OnMail calls=%d, want 1 (first snapshot only)", mailCalls)
	}
	mailMu.Unlock()

	// New mail: totals move -> event + OnMail + cache refresh.
	session.setFolders(emailSyncTestFolders(11, 3))
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail != nil {
		t.Fatalf("poll 3: polled=%v fail=%v", polled, fail)
	}
	if log.count() != 2 || log.at(1).Accounts[0].Total != 14 {
		t.Fatalf("events after growth=%d, want 2 with total 14", log.count())
	}
	mailMu.Lock()
	if mailCalls != 2 {
		t.Fatalf("OnMail calls=%d, want 2", mailCalls)
	}
	mailMu.Unlock()
	if cached, _ := cache.IMAPFolders("acct-1"); len(cached) == 0 || cached[0].Total != 11 {
		t.Fatalf("cache after growth: %+v", cached)
	}
	if got := states.snapshot(); len(got) != 3 || got[0] != "" || got[2] != "" {
		t.Fatalf("onState codes: %v, want empty (ok) per successful poll", got)
	}
}

func TestEmailSyncWatcherFailureRetryAndCooldown(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &emailSyncFakeClock{t: t0}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(5, 0)}
	dialer := &emailSyncFakeDialer{session: session, fail: emailIMAPFail(EmailIMAPErrNetwork)}
	log := &emailSyncEventLog{}
	states := &emailSyncStateLog{}
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.OnState = states.record
	})
	tracker := watcher.Tracker()
	ctx := context.Background()

	// Failure 1: cooldown 60s -> retryAt t0+60s, event fires.
	polled, fail := watcher.PollOnce(ctx, "acct-1")
	if !polled || fail == nil || fail.Code != EmailIMAPErrNetwork {
		t.Fatalf("poll fail1: polled=%v fail=%v", polled, fail)
	}
	if got := emailSyncRetryString(t, tracker, "acct-1"); got != emailSyncISO(t0.Add(time.Minute)) {
		t.Fatalf("retryAt=%s, want %s", got, emailSyncISO(t0.Add(time.Minute)))
	}
	if log.count() != 1 {
		t.Fatalf("events=%d, want 1 (retryAt appeared)", log.count())
	}

	// Cooling: no dial, no new event, (false, nil).
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if polled || fail != nil {
		t.Fatalf("cooling poll: polled=%v fail=%v, want false/nil", polled, fail)
	}
	if dialer.callCount() != 1 {
		t.Fatalf("dial calls=%d, want 1 (cooldown skips the dial)", dialer.callCount())
	}
	if log.count() != 1 {
		t.Fatalf("events=%d, want 1 (same retryAt deduped)", log.count())
	}

	// Cooldown expired, still failing: step doubles to 120s.
	clock.advance(61 * time.Second)
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail == nil {
		t.Fatalf("poll fail2: polled=%v fail=%v", polled, fail)
	}
	wantRetry := t0.Add(61*time.Second + 120*time.Second)
	if got := emailSyncRetryString(t, tracker, "acct-1"); got != emailSyncISO(wantRetry) {
		t.Fatalf("retryAt=%s, want %s (doubled step)", got, emailSyncISO(wantRetry))
	}
	if dialer.callCount() != 2 {
		t.Fatalf("dial calls=%d, want 2", dialer.callCount())
	}

	// Recovery: retryAt clears, progress lands (sum 5+3).
	clock.advance(121 * time.Second)
	dialer.setFail(nil)
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail != nil {
		t.Fatalf("poll recovery: polled=%v fail=%v", polled, fail)
	}
	progress, _ := tracker.IMAPSyncProgress("acct-1")
	if progress.Loaded != 8 || progress.Total != 8 || progress.RetryAt != nil {
		t.Fatalf("progress after recovery: %+v", progress)
	}

	// Failure after a Passed-clear starts the step over (60s),
	// and keeps the last loaded/total next to the new retryAt.
	dialer.setFail(emailIMAPFail(EmailIMAPErrAuth))
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail == nil || fail.Code != EmailIMAPErrAuth {
		t.Fatalf("poll fail3: polled=%v fail=%v", polled, fail)
	}
	now := t0.Add(61*time.Second + 121*time.Second)
	if got := emailSyncRetryString(t, tracker, "acct-1"); got != emailSyncISO(now.Add(time.Minute)) {
		t.Fatalf("retryAt=%s, want %s (fresh step after Passed)", got, emailSyncISO(now.Add(time.Minute)))
	}
	progress, _ = tracker.IMAPSyncProgress("acct-1")
	if progress.Loaded != 8 || progress.Total != 8 {
		t.Fatalf("progress must survive a failure: %+v", progress)
	}
	wantStates := []string{EmailIMAPErrNetwork, EmailIMAPErrNetwork, "", EmailIMAPErrAuth}
	gotStates := states.snapshot()
	if len(gotStates) != len(wantStates) {
		t.Fatalf("onState: %v, want %v", gotStates, wantStates)
	}
	for i := range wantStates {
		if gotStates[i] != wantStates[i] {
			t.Fatalf("onState: %v, want %v", gotStates, wantStates)
		}
	}
	// ListFolders-level failure (dial ok) takes the same path.
	clock.advance(61 * time.Second)
	dialer.setFail(nil)
	session.fail = emailIMAPFail(EmailIMAPErrServer)
	_, closesBefore := session.calls()
	polled, fail = watcher.PollOnce(ctx, "acct-1")
	if !polled || fail == nil || fail.Code != EmailIMAPErrServer {
		t.Fatalf("poll list-fail: polled=%v fail=%v", polled, fail)
	}
	if _, closes := session.calls(); closes != closesBefore+1 {
		t.Fatalf("session closes=%d, want %d (closed on list failure)", closes, closesBefore+1)
	}
}

func TestEmailSyncWatcherBackoffGateVsPollOnce(t *testing.T) {
	// Tiny cooldown but a 1h backoff: after the cooldown
	// expires the tick path (force=false) must still skip
	// until nextAt, while PollOnce bypasses nextAt.
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &emailSyncFakeClock{t: t0}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(1, 0)}
	dialer := &emailSyncFakeDialer{session: session, fail: emailIMAPFail(EmailIMAPErrNetwork)}
	log := &emailSyncEventLog{}
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.Throttle = NewEmailSyncThrottle(time.Millisecond, 2*time.Millisecond, clock.now, nil)
		deps.Options.FirstBackoff = time.Hour
		deps.Options.LastBackoff = time.Hour
	})
	ctx := context.Background()

	if polled, fail := watcher.PollOnce(ctx, "acct-1"); !polled || fail == nil {
		t.Fatalf("fail poll: polled=%v fail=%v", polled, fail)
	}
	clock.advance(10 * time.Millisecond) // cooldown over, backoff (1h) not

	if polled, fail := watcher.poll(ctx, "acct-1", false); polled || fail != nil {
		t.Fatalf("tick poll in backoff: polled=%v fail=%v, want false/nil", polled, fail)
	}
	if dialer.callCount() != 1 {
		t.Fatalf("dial calls=%d, want 1 (backoff gate)", dialer.callCount())
	}
	if polled, fail := watcher.PollOnce(ctx, "acct-1"); !polled || fail == nil {
		t.Fatalf("PollOnce must bypass nextAt: polled=%v fail=%v", polled, fail)
	}
	if dialer.callCount() != 2 {
		t.Fatalf("dial calls=%d, want 2", dialer.callCount())
	}
}

func TestEmailSyncWatcherDisabledGate(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(3, 0)}
	dialer := &emailSyncFakeDialer{session: session}
	log := &emailSyncEventLog{}
	enabled := false
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.Enabled = func() bool { return enabled }
	})
	tracker := watcher.Tracker()
	ctx := context.Background()

	if polled, fail := watcher.PollOnce(ctx, "acct-1"); polled || fail != nil || dialer.callCount() != 0 {
		t.Fatalf("disabled poll must not dial: polled=%v fail=%v calls=%d", polled, fail, dialer.callCount())
	}
	enabled = true
	if polled, fail := watcher.PollOnce(ctx, "acct-1"); !polled || fail != nil {
		t.Fatalf("enabled poll: polled=%v fail=%v", polled, fail)
	}
	if progress, _ := tracker.IMAPSyncProgress("acct-1"); progress.Total != 6 {
		t.Fatalf("progress: %+v, want total 6", progress)
	}
	// Disabling clears progress once (Bun sync.stop), then stays quiet.
	enabled = false
	watcher.pollAll(ctx)
	progress, _ := tracker.IMAPSyncProgress("acct-1")
	if progress.Loaded != 0 || progress.Total != 0 || progress.RetryAt != nil {
		t.Fatalf("progress after disable: %+v, want zeroed", progress)
	}
	if log.count() != 2 {
		t.Fatalf("events=%d, want 2 (clear emitted once)", log.count())
	}
	watcher.pollAll(ctx)
	if log.count() != 2 {
		t.Fatalf("events=%d, want 2 (second disabled tick stays silent)", log.count())
	}
}

func TestEmailSyncWatcherCancel(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{blockOnCtx: true, entered: make(chan struct{}, 1)}
	dialer := &emailSyncFakeDialer{session: session}
	log := &emailSyncEventLog{}
	watcher := emailSyncTestWatcher(dialer, clock, log, nil)
	tracker := watcher.Tracker()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var polled bool
	var fail *EmailIMAPError
	go func() {
		polled, fail = watcher.PollOnce(ctx, "acct-1")
		close(done)
	}()
	select {
	case <-session.entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("fake session never entered ListFolders")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("PollOnce did not return after cancel")
	}
	if polled || fail != nil {
		t.Fatalf("cancelled poll: polled=%v fail=%v, want false/nil", polled, fail)
	}
	if _, ok := tracker.IMAPSyncProgress("acct-1"); ok {
		t.Fatalf("cancelled poll must not record progress")
	}
	if log.count() != 0 {
		t.Fatalf("events=%d, want 0 (shutdown is not an account failure)", log.count())
	}
	if _, closes := session.calls(); closes != 1 {
		t.Fatalf("session closes=%d, want 1 (cycle still closes)", closes)
	}

	// Already-cancelled context: never dials.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	before := dialer.callCount()
	if polled, fail := watcher.PollOnce(ctx2, "acct-1"); polled || fail != nil {
		t.Fatalf("pre-cancelled poll: polled=%v fail=%v", polled, fail)
	}
	if dialer.callCount() != before {
		t.Fatalf("dial calls grew on a pre-cancelled ctx")
	}
}

func TestEmailSyncWatcherRunKickAndCancel(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(4, 1)}
	dialer := &emailSyncFakeDialer{session: session}
	log := &emailSyncEventLog{}
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.Options.PollInterval = time.Hour // only the initial poll + Kick dial
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watcher.Run(ctx)
		close(done)
	}()
	emailSyncWaitFor(t, "initial poll", func() bool { return dialer.callCount() >= 1 })
	if progress, _ := watcher.Tracker().IMAPSyncProgress("acct-1"); progress.Total != 7 {
		t.Fatalf("progress after initial poll: %+v, want total 7", progress)
	}
	watcher.Kick("acct-1")
	watcher.Kick("acct-1") // coalesced or second run; either way no deadlock
	emailSyncWaitFor(t, "kick poll", func() bool { return dialer.callCount() >= 2 })
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("Run did not exit on ctx cancel")
	}
	after := dialer.callCount()
	watcher.Kick("acct-1")
	time.Sleep(30 * time.Millisecond)
	if dialer.callCount() != after {
		t.Fatalf("dials after Run exit: %d -> %d", after, dialer.callCount())
	}

	// Run on an already-cancelled ctx: returns, never dials.
	dialer2 := &emailSyncFakeDialer{session: &emailSyncFakeSession{folders: emailSyncTestFolders(1, 0)}}
	watcher2 := emailSyncTestWatcher(dialer2, clock, &emailSyncEventLog{}, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	done2 := make(chan struct{})
	go func() {
		watcher2.Run(ctx2)
		close(done2)
	}()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatalf("Run on cancelled ctx did not return")
	}
	if dialer2.callCount() != 0 {
		t.Fatalf("cancelled Run dialed %d times, want 0", dialer2.callCount())
	}
}

func TestEmailSyncWatcherRunTickPolls(t *testing.T) {
	// Real short ticker (clock stays fake-pinned for the
	// throttle/backoff math, which never engages on success).
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(2, 0)}
	dialer := &emailSyncFakeDialer{session: session}
	watcher := emailSyncTestWatcher(dialer, clock, &emailSyncEventLog{}, func(deps *EmailSyncWatcherDeps) {
		deps.Options.PollInterval = 5 * time.Millisecond
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.Run(ctx)
	emailSyncWaitFor(t, "repeated tick polls", func() bool { return dialer.callCount() >= 3 })
}

func TestEmailSyncWatcherResolveFailure(t *testing.T) {
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	dialer := &emailSyncFakeDialer{session: &emailSyncFakeSession{}}
	log := &emailSyncEventLog{}
	watcher := emailSyncTestWatcher(dialer, clock, log, func(deps *EmailSyncWatcherDeps) {
		deps.Access = fakeEmailIMAPAccessResolver{} // no passwords: missing
	})
	polled, fail := watcher.PollOnce(context.Background(), "acct-1")
	if !polled || fail == nil || fail.Code != EmailIMAPErrMissing {
		t.Fatalf("resolve-fail poll: polled=%v fail=%v, want missing", polled, fail)
	}
	if dialer.callCount() != 0 {
		t.Fatalf("dialer called %d times after resolve failure, want 0", dialer.callCount())
	}
	if tracker := watcher.Tracker(); tracker.Statuses([]string{"acct-1"})[0].RetryAt == nil {
		t.Fatalf("resolve failure must stamp retryAt")
	}
	// Zero-deps watcher: never polls, never panics.
	empty := NewEmailSyncWatcher(EmailSyncWatcherDeps{})
	if polled, fail := empty.PollOnce(context.Background(), "acct-1"); polled || fail != nil {
		t.Fatalf("zero-deps poll: polled=%v fail=%v, want false/nil", polled, fail)
	}
	empty.Kick("acct-1")
	empty.Run(context.Background()) // invalid deps: returns at once
}

func TestEmailSyncTrackerForget(t *testing.T) {
	tracker := NewEmailIMAPSyncTracker()
	tracker.SetProgress("acct-1", EmailIMAPSyncProgress{Loaded: 3, Total: 3})
	tracker.SetProgress("acct-2", EmailIMAPSyncProgress{Loaded: 1, Total: 2})
	if !tracker.Forget("acct-1") {
		t.Fatalf("Forget(acct-1) = false, want true")
	}
	statuses := tracker.Statuses([]string{"acct-1", "acct-2"})
	if statuses[0].Loaded != 0 || statuses[0].Total != 0 {
		t.Fatalf("forgotten account must read zero: %+v", statuses[0])
	}
	if statuses[1].Loaded != 1 || statuses[1].Total != 2 {
		t.Fatalf("kept account changed: %+v", statuses[1])
	}
	if tracker.Forget("acct-1") || tracker.Forget("") {
		t.Fatalf("second/empty Forget must be false")
	}
	var nilTracker *EmailIMAPSyncTracker
	if nilTracker.Forget("acct-1") {
		t.Fatalf("nil tracker Forget must be false")
	}
}

// --- attach ---

func TestEmailSyncAttachAnnouncesOnlyWithWatcher(t *testing.T) {
	ctx := context.Background()

	// Missing emitter: nothing installed, nothing announced.
	router, store, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)
	watcher, announced := router.WithEmailSyncCapabilities(EmailSyncDeps{
		Email:  store,
		Dial:   &emailSyncFakeDialer{session: &emailSyncFakeSession{}},
		Access: fakeEmailIMAPAccessResolver{passwords: map[string]string{"acct-1": "pw"}},
	})
	if watcher != nil || len(announced) != 0 {
		t.Fatalf("no-emitter attach: watcher=%v announced=%v, want nil/nil", watcher != nil, announced)
	}

	// Missing dialer: same.
	router, store, _ = emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)
	watcher, announced = router.WithEmailSyncCapabilities(EmailSyncDeps{
		Email:         store,
		Access:        fakeEmailIMAPAccessResolver{passwords: map[string]string{"acct-1": "pw"}},
		OnSyncChanged: func(EmailIMAPSyncEvent) {},
	})
	if watcher != nil || len(announced) != 0 {
		t.Fatalf("no-dialer attach: watcher=%v announced=%v, want nil/nil", watcher != nil, announced)
	}

	// Full chain: watcher runs, sync announces, overview reflects it.
	router, store, _ = emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)
	clock := &emailSyncFakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	session := &emailSyncFakeSession{folders: emailSyncTestFolders(7, 1)}
	dialer := &emailSyncFakeDialer{session: session}
	cache := &EmailWireFolderCache{}
	log := &emailSyncEventLog{}
	emailChanged := 0
	watcher, announced = router.WithEmailSyncCapabilities(EmailSyncDeps{
		Email:          store,
		Dial:           dialer,
		Access:         fakeEmailIMAPAccessResolver{passwords: map[string]string{"acct-1": "pw"}},
		Folders:        cache,
		OnSyncChanged:  log.emit,
		OnEmailChanged: func() { emailChanged++ },
		WatcherOptions: EmailSyncWatcherOptions{Now: clock.now, OpTimeout: time.Second},
	})
	if watcher == nil {
		t.Fatalf("full attach: watcher nil, announced=%v", announced)
	}
	if !emailIMAPContainsString(announced, EmailSyncCapability) {
		t.Fatalf("announced=%v, want email-sync-v1", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	polled, fail := watcher.PollOnce(ctx, "acct-1")
	if !polled || fail != nil {
		t.Fatalf("attach poll: polled=%v fail=%v", polled, fail)
	}
	if log.count() != 1 || log.at(0).Accounts[0].Total != 10 { // 7 inbox + 3 sent
		t.Fatalf("events=%d, want 1 with total 10", log.count())
	}
	if emailChanged < 1 {
		t.Fatalf("OnEmailChanged (mail fallback) = %d, want >=1 after first snapshot", emailChanged)
	}
	status, body := crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview", status, body)
	syncList, _ := body["sync"].([]any)
	if len(syncList) != 1 {
		t.Fatalf("overview sync: %v, want 1 entry", body["sync"])
	}
	first, _ := syncList[0].(map[string]any)
	if first["loaded"] != float64(10) || first["total"] != float64(10) || first["retryAt"] != nil {
		t.Fatalf("overview sync[0]: %v", first)
	}
	folders, _ := body["folders"].([]any)
	if len(folders) != 3 {
		t.Fatalf("overview folders=%d, want the watcher-fed cache (3)", len(folders))
	}
}
