package teamapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fakes ----------------------------------------------------------------------

// fakeMemoryReviewRunner records review turns and answers canned
// replies (per agent overrides, per-agent errors, or a block on
// ctx for the shutdown test).
type fakeMemoryReviewRunner struct {
	mu           sync.Mutex
	calls        []string
	prompts      map[string]string
	reply        string
	replyByAgent map[string]string
	errByAgent   map[string]error
	blockOnCtx   bool
	entered      chan struct{}
}

func newFakeMemoryReviewRunner(reply string) *fakeMemoryReviewRunner {
	return &fakeMemoryReviewRunner{prompts: make(map[string]string), reply: reply}
}

func (f *fakeMemoryReviewRunner) RunMemoryReviewTurn(ctx context.Context, agentID, prompt string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, agentID)
	f.prompts[agentID] = prompt
	entered := f.entered
	block := f.blockOnCtx
	reply := f.reply
	if byAgent, ok := f.replyByAgent[agentID]; ok {
		reply = byAgent
	}
	err := f.errByAgent[agentID]
	f.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if err != nil {
		return "", err
	}
	return reply, nil
}

func (f *fakeMemoryReviewRunner) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeMemoryReviewRunner) promptFor(agentID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prompts[agentID]
}

// manualMemoryReviewTicker is the fake ticker: the test fires ticks
// by hand.
type manualMemoryReviewTicker struct {
	ch      chan time.Time
	mu      sync.Mutex
	stopped bool
}

func newManualMemoryReviewTicker() *manualMemoryReviewTicker {
	return &manualMemoryReviewTicker{ch: make(chan time.Time, 16)}
}

func (t *manualMemoryReviewTicker) Chan() <-chan time.Time { return t.ch }
func (t *manualMemoryReviewTicker) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
}
func (t *manualMemoryReviewTicker) tick() { t.ch <- time.Now() }
func (t *manualMemoryReviewTicker) isStopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

// fakeMemoryReviewClock is the fake clock for the idle rule.
type fakeMemoryReviewClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeMemoryReviewClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeMemoryReviewClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// memoryReviewFakeStore overrides only the two Store reads the
// excerpt loader uses.
type memoryReviewFakeStore struct {
	Store
	threadID string
	rows     []MessageRow // newest first, the ListMessages contract
}

func (s *memoryReviewFakeStore) RequireAgent(_ context.Context, _ string) (string, error) {
	return s.threadID, nil
}

func (s *memoryReviewFakeStore) ListMessages(_ context.Context, _ string, _ *OrderKey, _ int) ([]MessageRow, error) {
	return s.rows, nil
}

func memoryReviewWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func seedAutomaticMemory(t *testing.T, store *SQLStore, agentID, text string) AgentMemory {
	t.Helper()
	memory, err := store.saveAgentMemory(context.Background(), agentID, agentMemorySave{
		Text: text, Origin: "automatic", Uncapped: true,
	})
	if err != nil {
		t.Fatalf("seed automatic memory %q: %v", text, err)
	}
	return memory
}

func memoryReviewTexts(t *testing.T, store *SQLStore, agentID string) map[string]AgentMemory {
	t.Helper()
	listed, err := store.ListAgentMemories(context.Background(), agentID)
	if err != nil {
		t.Fatalf("list memories: %v", err)
	}
	byText := make(map[string]AgentMemory, len(listed))
	for _, memory := range listed {
		byText[memory.Text] = memory
	}
	return byText
}

func memoryReviewContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// --- scheduler behaviour -------------------------------------------------------

func TestMemoryReviewIntervalZeroNeverRuns(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	runner := newFakeMemoryReviewRunner(`{"operations":[{"type":"add","text":"Should never land","inclusion":"searchable"}]}`)
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   runner,
		Memories: sqlStore,
		Interval: func() int { return 0 },
	})
	if job.Enabled() {
		t.Fatal("interval 0 must read as disabled")
	}
	for i := 0; i < 50; i++ {
		job.NoteTurnEnded("a1", true, false)
	}
	job.Tick(context.Background())
	if runner.total() != 0 {
		t.Fatalf("runner calls = %d, want 0 with interval 0", runner.total())
	}
	if got := memoryReviewTexts(t, sqlStore, "a1"); got["Should never land"].ID != "" {
		t.Fatalf("interval 0 applied a memory: %+v", got["Should never land"])
	}
}

func TestMemoryReviewFiresOnTickAfterIntervalTurns(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	seedAutomaticMemory(t, sqlStore, "a1", "The user likes green tea")
	runner := newFakeMemoryReviewRunner(`{"language":"en","operations":[]}`)
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   runner,
		Memories: sqlStore,
		Interval: func() int { return 2 },
	})

	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)
	if runner.total() != 0 {
		t.Fatalf("calls after 1/2 turns = %d, want 0", runner.total())
	}

	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)
	if runner.total() != 1 {
		t.Fatalf("calls at the interval = %d, want 1", runner.total())
	}
	prompt := runner.promptFor("a1")
	if !strings.Contains(prompt, "The user likes green tea") {
		t.Fatalf("prompt does not carry the base memory:\n%s", prompt)
	}
	if !strings.Contains(prompt, `"language"`) || !strings.Contains(prompt, "<chat>") {
		t.Fatalf("prompt missing the answer shape or chat block:\n%s", prompt)
	}
	if pending := job.PendingTurns("a1"); pending != 0 {
		t.Fatalf("pending after the pass = %d, want 0 (consumed)", pending)
	}

	job.Tick(ctx)
	if runner.total() != 1 {
		t.Fatalf("calls after a second tick = %d, want still 1 (no fresh turns)", runner.total())
	}
}

func TestMemoryReviewMemoryCommittedResetsPending(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	runner := newFakeMemoryReviewRunner(`{"operations":[]}`)
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   runner,
		Memories: sqlStore,
		Interval: func() int { return 2 },
	})
	for i := 0; i < 3; i++ {
		job.NoteTurnEnded("a1", true, true)
	}
	// counts=false turns never advance the counter either.
	job.NoteTurnEnded("a1", false, false)
	if pending := job.PendingTurns("a1"); pending != 0 {
		t.Fatalf("pending = %d, want 0 after committed resets", pending)
	}
	job.Tick(context.Background())
	if runner.total() != 0 {
		t.Fatalf("calls = %d, want 0", runner.total())
	}
	job.NoteTurnEnded("a1", true, false)
	job.NoteTurnEnded("a1", true, false)
	job.Tick(context.Background())
	if runner.total() != 1 {
		t.Fatalf("calls after 2 fresh turns = %d, want 1", runner.total())
	}
}

func TestMemoryReviewIdleDue(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	clock := &fakeMemoryReviewClock{now: time.Unix(1_700_000_000, 0).UTC()}
	runner := newFakeMemoryReviewRunner(`{"operations":[]}`)
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:    runner,
		Memories:  sqlStore,
		Interval:  func() int { return 20 },
		IdleAfter: 15 * time.Minute,
		IdleTurns: 3,
		Now:       clock.Now,
	})
	for i := 0; i < 3; i++ {
		job.NoteTurnEnded("a1", true, false)
	}
	job.Tick(context.Background())
	if runner.total() != 0 {
		t.Fatalf("calls before idle = %d, want 0", runner.total())
	}
	clock.Advance(14 * time.Minute)
	job.Tick(context.Background())
	if runner.total() != 0 {
		t.Fatalf("calls at 14m idle = %d, want 0", runner.total())
	}
	clock.Advance(2 * time.Minute)
	job.Tick(context.Background())
	if runner.total() != 1 {
		t.Fatalf("calls past the idle window = %d, want 1 (idle rule, below the interval)", runner.total())
	}
}

func TestMemoryReviewLoopFiresOnFakeTickerAndStopsClean(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	runner := newFakeMemoryReviewRunner(`{"operations":[]}`)
	ticker := newManualMemoryReviewTicker()
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:    runner,
		Memories:  sqlStore,
		Interval:  func() int { return 1 },
		NewTicker: func(time.Duration) MemoryReviewTicker { return ticker },
	})
	if err := job.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := job.Start(context.Background()); !errors.Is(err, ErrMemoryReviewJobStarted) {
		t.Fatalf("second Start err = %v, want ErrMemoryReviewJobStarted", err)
	}
	job.NoteTurnEnded("a1", true, false)
	ticker.tick()
	memoryReviewWaitFor(t, "review on tick", func() bool { return runner.total() == 1 })

	job.Stop()
	job.Stop() // idempotent
	if !ticker.isStopped() {
		t.Fatal("loop did not stop the ticker")
	}
	job.NoteTurnEnded("a1", true, false)
	ticker.tick()
	time.Sleep(30 * time.Millisecond)
	if runner.total() != 1 {
		t.Fatalf("calls after Stop = %d, want still 1 (loop exited)", runner.total())
	}
}

func TestMemoryReviewStopCancelsInFlightReview(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	runner := newFakeMemoryReviewRunner("")
	runner.blockOnCtx = true
	runner.entered = make(chan struct{}, 1)
	ticker := newManualMemoryReviewTicker()
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:    runner,
		Memories:  sqlStore,
		Interval:  func() int { return 1 },
		NewTicker: func(time.Duration) MemoryReviewTicker { return ticker },
	})
	if err := job.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	job.NoteTurnEnded("a1", true, false)
	ticker.tick()
	select {
	case <-runner.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("review never entered the runner")
	}
	stopped := make(chan struct{})
	go func() {
		job.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return while a review was in flight (ctx not propagated?)")
	}
}

// --- apply / dedup mutations ---------------------------------------------------

func TestMemoryReviewAppliesDedupAndGuardedOps(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	existing := seedAutomaticMemory(t, sqlStore, "a1", "The user likes green tea")
	toMerge := seedAutomaticMemory(t, sqlStore, "a1", "The user dislikes green tea")
	toForget := seedAutomaticMemory(t, sqlStore, "a1", "The user lives in Lisbon")
	guarded := seedAutomaticMemory(t, sqlStore, "a1", "The user dog is Milo")
	manual, err := sqlStore.CreateAgentMemory(ctx, "a1", "The user wrote this manually", 256)
	if err != nil {
		t.Fatalf("seed manual: %v", err)
	}
	// Mark `guarded` user-controlled (any non-automatic inclusion
	// change does it in this store).
	selections, _, _, _, err := sqlStore.SelectionPage(ctx, "a1", nil, AgentMemoryPageSize)
	if err != nil {
		t.Fatalf("selection page: %v", err)
	}
	var revision int
	for _, selection := range selections {
		if selection.MemoryID == guarded.ID {
			revision = selection.Revision
		}
	}
	if err := sqlStore.SetAgentMemoryInclusions(ctx, "a1", []AgentMemorySelectionChange{{
		MemoryID: guarded.ID, Inclusion: "searchable", ExpectedRevision: revision,
	}}); err != nil {
		t.Fatalf("mark user-controlled: %v", err)
	}

	reply := `{
		"language":"en",
		"operations":[
			{"type":"forget","memoryId":"` + toForget.ID + `"},
			{"type":"update","memoryId":"` + toMerge.ID + `","text":"The user likes green tea"},
			{"type":"update","memoryId":"` + guarded.ID + `","text":"The user dog is Rex"},
			{"type":"update","memoryId":"` + manual.ID + `","text":"The user wrote this edited"},
			{"type":"add","text":"The user likes green tea","inclusion":"searchable"},
			{"type":"add","text":"The user prefers morning runs","inclusion":"essential"},
			{"type":"add","text":"The user prefers quiet mornings","inclusion":"searchable"}
		]}`
	runner := newFakeMemoryReviewRunner(reply)
	var changed []string
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:            runner,
		Memories:          sqlStore,
		Interval:          func() int { return 1 },
		Limit:             func() int { return 256 },
		OnMemoriesChanged: func(agentID string) { changed = append(changed, agentID) },
	})
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)
	if runner.total() != 1 {
		t.Fatalf("runner calls = %d, want 1", runner.total())
	}

	byText := memoryReviewTexts(t, sqlStore, "a1")
	// Dedup merge: the dislikes memory folded into the likes one.
	if got := byText["The user dislikes green tea"]; got.ID != "" {
		t.Fatalf("merged-away memory still present: %+v", got)
	}
	if got := byText["The user likes green tea"]; got.ID != existing.ID {
		t.Fatalf("likes memory = %+v, want the original %s", got, existing.ID)
	}
	// Forget applied.
	if got := byText["The user lives in Lisbon"]; got.ID != "" {
		t.Fatalf("forgotten memory still present: %+v", got)
	}
	// Guards: user-controlled and manual memories untouched.
	if got := byText["The user dog is Milo"]; got.ID != guarded.ID {
		t.Fatalf("user-controlled memory changed: %+v", got)
	}
	if got := byText["The user wrote this manually"]; got.ID != manual.ID {
		t.Fatalf("manual memory changed: %+v", got)
	}
	// Adds landed; the duplicate add did not create a second copy.
	if got := byText["The user prefers morning runs"]; got.ID == "" {
		t.Fatal("essential add missing")
	}
	if got := byText["The user prefers quiet mornings"]; got.ID == "" {
		t.Fatal("searchable add missing")
	}
	if len(byText) != 5 {
		t.Fatalf("memory count = %d, want 5 (likes, dog, manual, 2 adds): %+v", len(byText), byText)
	}
	// The essential add carries the essential inclusion.
	selections, _, _, _, err = sqlStore.SelectionPage(ctx, "a1", nil, AgentMemoryPageSize)
	if err != nil {
		t.Fatalf("selection page after pass: %v", err)
	}
	essentialID := byText["The user prefers morning runs"].ID
	foundEssential := false
	for _, selection := range selections {
		if selection.MemoryID == essentialID {
			foundEssential = selection.Inclusion == "essential"
		}
	}
	if !foundEssential {
		t.Fatal("essential add did not get the essential inclusion")
	}
	if len(changed) != 1 || changed[0] != "a1" {
		t.Fatalf("OnMemoriesChanged = %v, want exactly [a1]", changed)
	}
}

func TestMemoryReviewErrorsLoggedNotFatal(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	runner := newFakeMemoryReviewRunner(`{"operations":[{"type":"add","text":"Fact for agent two","inclusion":"searchable"}]}`)
	runner.errByAgent = map[string]error{"a1": errors.New("boom runner")}
	runner.replyByAgent = map[string]string{"a3": "{not json"}
	var logs []string
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   runner,
		Memories: sqlStore,
		Interval: func() int { return 1 },
		Limit:    func() int { return 256 },
		Logf:     func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	for _, agentID := range []string{"a1", "a2", "a3"} {
		job.NoteTurnEnded(agentID, true, false)
	}
	job.Tick(ctx) // must not panic or stop at a1's failure

	if runner.total() != 3 {
		t.Fatalf("runner calls = %d, want 3 (every due agent attempted)", runner.total())
	}
	if got := memoryReviewTexts(t, sqlStore, "a2"); got["Fact for agent two"].ID == "" {
		t.Fatal("a2's pass did not apply after a1 failed")
	}
	joined := strings.Join(logs, "\n")
	for _, want := range []string{"boom runner", "a1", "a3"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("logs missing %q:\n%s", want, joined)
		}
	}
	// Failures consumed their counters (Bun: cursor saved on
	// failure), so the next tick does not hammer the runner.
	job.Tick(ctx)
	if runner.total() != 3 {
		t.Fatalf("runner calls after second tick = %d, want still 3", runner.total())
	}
}

// --- excerpt gate + cursor ------------------------------------------------------

func TestMemoryReviewExcerptUserGateAndCursor(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	assistantRow := MessageRow{MessageID: "m2", TurnID: "t2", Author: "assistant", Status: "completed", CreatedAt: "2026-12-08T00:01:00Z", MessageJSON: `{"text":"only the assistant spoke"}`}
	userRow := MessageRow{MessageID: "m3", TurnID: "t3", Author: "user", Status: "completed", CreatedAt: "2026-12-08T00:02:00Z", MessageJSON: `{"text":"please remember the lake house"}`}
	chatStore := &memoryReviewFakeStore{threadID: "th1", rows: []MessageRow{assistantRow}}

	runner := newFakeMemoryReviewRunner(`{"operations":[]}`)
	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   runner,
		Memories: sqlStore,
		Store:    chatStore,
		Interval: func() int { return 1 },
	})

	// Assistant-only excerpt: no user message, the runner never runs.
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)
	if runner.total() != 0 {
		t.Fatalf("calls on assistant-only excerpt = %d, want 0", runner.total())
	}

	// A user message lands; the cursor sits at m2, so the excerpt is
	// just the new user message and the pass fires.
	chatStore.rows = []MessageRow{userRow, assistantRow}
	job.NoteTurnEnded("a1", true, false)
	job.Tick(ctx)
	if runner.total() != 1 {
		t.Fatalf("calls = %d, want 1", runner.total())
	}
	prompt := runner.promptFor("a1")
	if !strings.Contains(prompt, "please remember the lake house") {
		t.Fatalf("prompt missing the new user message:\n%s", prompt)
	}
	if strings.Contains(prompt, "only the assistant spoke") {
		t.Fatalf("prompt re-included the pre-cursor message:\n%s", prompt)
	}
}

// --- parse ----------------------------------------------------------------------

func TestParseMemoryReviewOperations(t *testing.T) {
	ops, err := ParseMemoryReviewOperations(`prose before {"language":"en","operations":[{"type":"add","text":"  Fact one  ","inclusion":"essential"},{"type":"forget","memoryId":"m1"}]} prose after`)
	if err != nil {
		t.Fatalf("parse wrapped reply: %v", err)
	}
	if len(ops) != 2 || ops[0].Text != "Fact one" || ops[0].Inclusion != "essential" || ops[1].Type != "forget" {
		t.Fatalf("ops = %+v, want trimmed add + forget", ops)
	}

	ops, err = ParseMemoryReviewOperations(`{"operations":[]}`)
	if err != nil || len(ops) != 0 {
		t.Fatalf("empty parse = %+v, %v", ops, err)
	}

	// add with no inclusion defaults to searchable.
	ops, err = ParseMemoryReviewOperations(`{"operations":[{"type":"add","text":"Fact"}]}`)
	if err != nil || len(ops) != 1 || ops[0].Inclusion != "searchable" {
		t.Fatalf("default inclusion = %+v, %v", ops, err)
	}

	if _, err := ParseMemoryReviewOperations(`no json here`); err == nil {
		t.Fatal("reply without a JSON object must fail")
	}
	if _, err := ParseMemoryReviewOperations(`{"operations":[{"type":"delete","memoryId":"m1"}]}`); err == nil {
		t.Fatal("unknown operation type must fail")
	}
	if _, err := ParseMemoryReviewOperations(`{"operations":[{"type":"add","text":"` + strings.Repeat("x", AgentMemoryTextMax+1) + `"}]}`); err == nil {
		t.Fatal("over-long add text must fail")
	}
	var many strings.Builder
	many.WriteString(`{"operations":[`)
	for i := 0; i < MemoryReviewOperationLimit+1; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`{"type":"forget","memoryId":"m1"}`)
	}
	many.WriteString(`]}`)
	if _, err := ParseMemoryReviewOperations(many.String()); err == nil {
		t.Fatal("over-limit operations must fail")
	}
}

// --- attach ---------------------------------------------------------------------

func TestMemoryReviewAttachGatesOnRunner(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	attached := router.WithAgentMemories(AgentMemoriesDeps{
		Store: sqlStore, Memories: sqlStore, Dir: t.TempDir(),
	})
	if memoryReviewContains(attached, MemoryReviewCapability) {
		t.Fatalf("WithAgentMemories announced %s without a review producer: %v", MemoryReviewCapability, attached)
	}

	inert := NewMemoryReviewJob(MemoryReviewJobDeps{Memories: sqlStore})
	if router.WithMemoryReviewJob(inert) {
		t.Fatal("attach with a nil runner must refuse")
	}
	if router.WithMemoryReviewJob(nil) {
		t.Fatal("attach with a nil job must refuse")
	}
	if memoryReviewContains(router.Capabilities(), MemoryReviewCapability) {
		t.Fatal("capability listed before a real attach")
	}

	job := NewMemoryReviewJob(MemoryReviewJobDeps{
		Runner:   newFakeMemoryReviewRunner(`{"operations":[]}`),
		Memories: sqlStore,
		Interval: func() int { return 20 },
	})
	if !router.WithMemoryReviewJob(job) {
		t.Fatal("attach with a runner must announce")
	}
	if !memoryReviewContains(router.Capabilities(), MemoryReviewCapability) {
		t.Fatalf("capabilities missing %s: %v", MemoryReviewCapability, router.Capabilities())
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
}
