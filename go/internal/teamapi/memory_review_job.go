package teamapi

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrMemoryReviewJobStarted is returned by Start on an already
// running job.
var ErrMemoryReviewJobStarted = errors.New("teamapi: memory review job already started")

// MemoryReviewRunner is the narrow seam between this job and the
// turn driver: one background review turn for one agent, prompt in,
// raw reply out. The daemon adapts turns.RunOnceAgent (Quiet) to it
// (see MemoryReviewRunnerFunc); this package never imports the
// driver. Implementations must honour ctx: Stop cancels it so an
// in-flight review unwinds instead of blocking shutdown.
type MemoryReviewRunner interface {
	RunMemoryReviewTurn(ctx context.Context, agentID, prompt string) (string, error)
}

// MemoryReviewRunnerFunc adapts a plain function to
// MemoryReviewRunner (the http.HandlerFunc precedent), so the
// daemon wiring is a one-liner over the turns driver.
type MemoryReviewRunnerFunc func(ctx context.Context, agentID, prompt string) (string, error)

func (f MemoryReviewRunnerFunc) RunMemoryReviewTurn(ctx context.Context, agentID, prompt string) (string, error) {
	return f(ctx, agentID, prompt)
}

// MemoryReviewTicker is the loop's ticker seam; tests inject a
// manual ticker instead of waiting on real time.
type MemoryReviewTicker interface {
	Chan() <-chan time.Time
	Stop()
}

type memoryReviewRealTicker struct{ ticker *time.Ticker }

func (t *memoryReviewRealTicker) Chan() <-chan time.Time { return t.ticker.C }
func (t *memoryReviewRealTicker) Stop()                  { t.ticker.Stop() }

// MemoryReviewIntervalStore builds the review-interval preference
// store for a userData directory (the Bun file name), for wiring
// sites that need the persisted interval outside WithAgentMemories.
func MemoryReviewIntervalStore(dir string) *MemoryReviewStore {
	return &MemoryReviewStore{Path: filepath.Join(dir, memoryReviewPreferenceFile)}
}

// MemoryLimitStoreInDir builds the agent-memory-limit preference
// store for a userData directory, for wiring sites that need the
// persisted limit outside WithAgentMemories.
func MemoryLimitStoreInDir(dir string) *MemoryLimitStore {
	return &MemoryLimitStore{Path: filepath.Join(dir, agentMemoryLimitPreferenceFile)}
}

// MemoryReviewJobDeps wires a MemoryReviewJob. Runner and Memories
// are required for any pass to run (and for the capability attach);
// everything else degrades honestly: a nil Store gives the prompt an
// empty chat, a nil Interval/ReviewStore reads the default interval,
// a nil Limit reads the default agent memory limit, a nil
// OnMemoriesChanged notifies nobody, and a nil Logf discards
// diagnostics.
type MemoryReviewJobDeps struct {
	// Runner runs the review turn (required).
	Runner MemoryReviewRunner
	// Memories is the agent-memory store (*SQLStore in production).
	Memories AgentMemoryStoreIface
	// Store feeds the chat excerpt: RequireAgent resolves the
	// agent's current thread and ListMessages pages it newest
	// first. Nil means an empty excerpt (passes still run, on the
	// memories alone).
	Store Store
	// ReviewStore is the persisted interval preference; Load is
	// read on every tick, so a settings update applies live.
	ReviewStore *MemoryReviewStore
	// Interval overrides ReviewStore when set (tests, custom
	// wiring). Zero choices still mean off.
	Interval func() int
	// Limit is the agent memory limit adds are checked against;
	// nil means DefaultAgentMemoryLimit.
	Limit func() int
	// OnMemoriesChanged fires once per agent per pass that changed
	// memories (the same hook the routes fire; the coordinator
	// wires the memories-changed broadcast).
	OnMemoriesChanged func(agentID string)
	// OnMemoryChanges fires once per pass that produced stamped
	// memory changes (the Bun memoryChangesMessage for the review
	// turn): threadID is the agent's current thread, turnID a
	// synthetic review turn id ("memory-review-<uuid>", the Bun
	// REVIEW_TURN_PREFIX shape). The coordinator wires it to
	// (*SQLStore).WriteMemoryChangesMessage (with its own error
	// log); nil stamps nothing and the pass still applies.
	OnMemoryChanges func(ctx context.Context, threadID, turnID string, changes []RoutExtConversationMemoryChange)
	// Logf receives pass failures (runner, parse, per-operation
	// store errors). Failures are logged, never fatal to the loop.
	Logf func(format string, args ...any)
	// TickInterval is the loop cadence (default
	// DefaultMemoryReviewTickInterval).
	TickInterval time.Duration
	// IdleAfter and IdleTurns are the Bun idle rule (defaults
	// DefaultMemoryReviewIdleAfter / DefaultMemoryReviewIdleTurns).
	IdleAfter time.Duration
	IdleTurns int
	// Now is the clock seam (default time.Now).
	Now func() time.Time
	// NewTicker is the ticker seam (default wraps time.NewTicker).
	NewTicker func(time.Duration) MemoryReviewTicker
}

// memoryReviewAgentState is the per-agent counter the Bun host keeps
// per conversation: turns since the last review, last turn time
// (the idle rule) and the chat cursor (in-memory only in this host:
// a restart re-reads the newest window, bounded by the counters
// also resetting).
type memoryReviewAgentState struct {
	pending    int
	lastTurnAt time.Time
	cursor     string
}

// MemoryReviewJob is the memory-review producer: a scheduler loop
// that fires a review pass for an agent when its pending turn count
// reaches the persisted interval (0 = off), or when the Bun idle
// rule trips (>= IdleTurns pending turns and no new turn for
// IdleAfter). A pass builds the prompt (BuildMemoryReviewPrompt)
// over the current memories and the chat excerpt since the agent's
// cursor, runs it through the Runner seam, and applies the answered
// operations (forget, then update, then add — Bun's order) through
// the existing memories store, with Bun's guards: user-controlled
// and manual memories are never changed or forgotten, a memory
// changed since the snapshot was taken is left alone, and an add
// whose text a surviving memory already says is dropped (dedup;
// the store's own duplicate handling merges the rest).
//
// Concurrency: NoteTurnEnded only touches the counter map (never
// held across a review turn); Tick passes are serialised by runMu
// with TryLock, so a tick that finds a review in flight is skipped
// and its agents stay due for the next tick. Contexts: Start
// derives the loop context from the caller's (the daemon lifetime);
// every review runs under it, never under a route context.
type MemoryReviewJob struct {
	deps MemoryReviewJobDeps

	tickInterval time.Duration
	idleAfter    time.Duration
	idleTurns    int

	mu     sync.Mutex
	states map[string]*memoryReviewAgentState

	runMu sync.Mutex

	lifecycleMu sync.Mutex
	started     bool
	cancel      context.CancelFunc
	done        chan struct{}
}

// NewMemoryReviewJob builds a job from its deps. It never fails: an
// inert job (no Runner or no Memories) simply never runs a pass and
// WithMemoryReviewJob refuses to announce for it.
func NewMemoryReviewJob(deps MemoryReviewJobDeps) *MemoryReviewJob {
	tickInterval := deps.TickInterval
	if tickInterval <= 0 {
		tickInterval = DefaultMemoryReviewTickInterval
	}
	idleAfter := deps.IdleAfter
	if idleAfter <= 0 {
		idleAfter = DefaultMemoryReviewIdleAfter
	}
	idleTurns := deps.IdleTurns
	if idleTurns <= 0 {
		idleTurns = DefaultMemoryReviewIdleTurns
	}
	return &MemoryReviewJob{
		deps:         deps,
		tickInterval: tickInterval,
		idleAfter:    idleAfter,
		idleTurns:    idleTurns,
		states:       make(map[string]*memoryReviewAgentState),
	}
}

// WithMemoryReviewJob announces memory-review-v1 when the job has a
// real producer behind it (a non-nil Runner and Memories store) —
// the repo invariant: announce only with route + producer + test.
// The settings routes come from WithAgentMemories, so call this
// after it. It reports whether it announced. Attaching does not
// start the loop; the daemon owns Start/Stop with its lifetime.
func (r *Router) WithMemoryReviewJob(job *MemoryReviewJob) bool {
	if job == nil || job.deps.Runner == nil || job.deps.Memories == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setAnnouncedLocked(MemoryReviewCapability)
	return true
}

func (j *MemoryReviewJob) log(format string, args ...any) {
	if j != nil && j.deps.Logf != nil {
		j.deps.Logf(format, args...)
	}
}

func (j *MemoryReviewJob) now() time.Time {
	if j.deps.Now != nil {
		return j.deps.Now()
	}
	return time.Now()
}

func (j *MemoryReviewJob) interval() int {
	if j.deps.Interval != nil {
		return j.deps.Interval()
	}
	if j.deps.ReviewStore != nil {
		return j.deps.ReviewStore.Load()
	}
	return DefaultMemoryReviewInterval
}

func (j *MemoryReviewJob) memoryLimit() int {
	if j.deps.Limit != nil {
		return j.deps.Limit()
	}
	return DefaultAgentMemoryLimit
}

// Enabled reports whether reviews are on (the persisted interval is
// not 0). It is the Bun `running()` read.
func (j *MemoryReviewJob) Enabled() bool {
	return j != nil && j.interval() > 0
}

// NoteTurnEnded records one finished turn for an agent (Bun
// turnEnded): counts turns advance the pending counter; a
// memory-committed turn resets it (the turn lane already committed
// memories, so there is nothing to review). It never runs a review
// inline — the loop's tick does — and it is safe from any goroutine.
func (j *MemoryReviewJob) NoteTurnEnded(agentID string, counts, memoryCommitted bool) {
	if j == nil || agentID == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	state := j.stateLocked(agentID)
	state.lastTurnAt = j.now()
	if counts && memoryCommitted {
		state.pending = 0
		return
	}
	if counts {
		state.pending++
	}
}

// PendingTurns returns the agent's unreviewed turn count (tests and
// diagnostics).
func (j *MemoryReviewJob) PendingTurns(agentID string) int {
	if j == nil {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if state, ok := j.states[agentID]; ok {
		return state.pending
	}
	return 0
}

// ForgetAgent drops an agent's counter state (the Bun cancel on
// agent removal).
func (j *MemoryReviewJob) ForgetAgent(agentID string) {
	if j == nil || agentID == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.states, agentID)
}

func (j *MemoryReviewJob) stateLocked(agentID string) *memoryReviewAgentState {
	state, ok := j.states[agentID]
	if !ok {
		state = &memoryReviewAgentState{}
		j.states[agentID] = state
	}
	return state
}

// Start launches the loop under a child of ctx (the daemon
// lifetime). Starting twice is ErrMemoryReviewJobStarted; an inert
// job (no Runner/Memories) starts nothing and answers nil. ctx must
// be non-nil.
func (j *MemoryReviewJob) Start(ctx context.Context) error {
	if j == nil {
		return errors.New("teamapi: memory review job is nil")
	}
	if ctx == nil {
		return errors.New("teamapi: memory review job needs a context")
	}
	j.lifecycleMu.Lock()
	defer j.lifecycleMu.Unlock()
	if j.started {
		return ErrMemoryReviewJobStarted
	}
	if j.deps.Runner == nil || j.deps.Memories == nil {
		return nil
	}
	child, cancel := context.WithCancel(ctx)
	j.cancel = cancel
	j.done = make(chan struct{})
	j.started = true
	done := j.done
	go func() {
		defer close(done)
		j.loop(child)
	}()
	return nil
}

// Stop cancels the loop context and waits for the loop — including
// any in-flight review, whose runner sees the cancellation — to
// exit. It is idempotent and safe before Start.
func (j *MemoryReviewJob) Stop() {
	if j == nil {
		return
	}
	j.lifecycleMu.Lock()
	if !j.started {
		j.lifecycleMu.Unlock()
		return
	}
	cancel := j.cancel
	done := j.done
	j.started = false
	j.cancel = nil
	j.done = nil
	j.lifecycleMu.Unlock()
	cancel()
	<-done
}

// Loop runs ticks until ctx is done (the routines Scheduler Loop
// precedent). Start/Stop manage the same loop with lifecycle
// tracking; do not run both at once.
func (j *MemoryReviewJob) Loop(ctx context.Context) {
	if j == nil || ctx == nil {
		return
	}
	j.loop(ctx)
}

func (j *MemoryReviewJob) loop(ctx context.Context) {
	ticker := j.newTicker(j.tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
			j.Tick(ctx)
		}
	}
}

func (j *MemoryReviewJob) newTicker(interval time.Duration) MemoryReviewTicker {
	if j.deps.NewTicker != nil {
		return j.deps.NewTicker(interval)
	}
	return &memoryReviewRealTicker{ticker: time.NewTicker(interval)}
}

// Tick is one scheduler pass: every agent whose pending turns reach
// the persisted interval (or whose idle rule trips) gets one review
// pass, oldest agent first by id. A pass in flight skips the tick
// entirely (its agents stay due). Errors inside a pass are logged
// and never fail the tick.
func (j *MemoryReviewJob) Tick(ctx context.Context) {
	if j == nil || ctx == nil || j.deps.Runner == nil || j.deps.Memories == nil {
		return
	}
	if !j.runMu.TryLock() {
		return
	}
	defer j.runMu.Unlock()
	interval := j.interval()
	if interval <= 0 {
		return
	}
	now := j.now()
	j.mu.Lock()
	due := make([]string, 0)
	for agentID, state := range j.states {
		idleDue := state.pending >= j.idleTurns && !state.lastTurnAt.IsZero() && now.Sub(state.lastTurnAt) >= j.idleAfter
		if state.pending >= interval || idleDue {
			due = append(due, agentID)
		}
	}
	j.mu.Unlock()
	sort.Strings(due)
	for _, agentID := range due {
		if ctx.Err() != nil {
			return
		}
		j.reviewAgent(ctx, agentID)
	}
}

// reviewAgent runs one pass for one agent. The pending count is
// consumed and the chat cursor advanced up front (Bun moves both
// before the model call and saves the cursor even on failure), so
// a failed pass is logged and retried only by future turns, never
// by the next tick hammering a broken runner.
func (j *MemoryReviewJob) reviewAgent(ctx context.Context, agentID string) {
	j.mu.Lock()
	state := j.stateLocked(agentID)
	state.pending = 0
	cursor := state.cursor
	j.mu.Unlock()

	excerpt, windowLastID, threadID, ok := j.loadExcerpt(ctx, agentID, cursor)
	if !ok {
		return
	}
	if windowLastID != "" {
		j.mu.Lock()
		j.stateLocked(agentID).cursor = windowLastID
		j.mu.Unlock()
	}
	if j.deps.Store != nil && !hasUserMessage(excerpt) {
		return
	}
	// Builtin memory off for this agent (external app or disabled):
	// the review's memory half does not apply (Bun returns after
	// saving the cursor). An unknown agent row (found=false) reads
	// as active, like the store layer's lenient projections.
	if memoryFlag, source, found, err := j.deps.Memories.AgentMemoryFlags(ctx, agentID); err != nil {
		j.log("memory-review: agent %s memory flags: %v", agentID, err)
		return
	} else if found && AgentMemoryChoiceOf(memoryFlag, source) != AgentMemoryChoiceOpenBot {
		return
	}
	entries, err := j.reviewBase(ctx, agentID)
	if err != nil {
		j.log("memory-review: agent %s base: %v", agentID, err)
		return
	}
	limit := j.memoryLimit()
	reply, err := j.deps.Runner.RunMemoryReviewTurn(ctx, agentID, BuildMemoryReviewPrompt(entries, limit, excerpt))
	if err != nil {
		j.log("memory-review: review turn for agent %s failed: %v", agentID, err)
		return
	}
	operations, err := ParseMemoryReviewOperations(reply)
	if err != nil {
		j.log("memory-review: agent %s: %v", agentID, err)
		return
	}
	if len(operations) == 0 {
		return
	}
	changed, changes := j.applyReview(ctx, agentID, entries, operations, limit)
	// Stamp the pass (Bun appends memoryChangesMessage for the
	// synthetic review turn right after applyReview): the hook
	// persists the system row the snapshot projection rides on.
	// A pass with no recorded changes stamps nothing.
	if len(changes) > 0 && j.deps.OnMemoryChanges != nil {
		if threadID == "" {
			threadID = agentID
		}
		j.deps.OnMemoryChanges(ctx, threadID, "memory-review-"+newUUID(), changes)
	}
	if changed && j.deps.OnMemoriesChanged != nil {
		j.deps.OnMemoriesChanged(agentID)
	}
}

func hasUserMessage(excerpt []ConversationMessage) bool {
	for _, message := range excerpt {
		if message.Author == "user" {
			return true
		}
	}
	return false
}

// loadExcerpt returns the oldest-first visible messages after the
// agent's cursor, from the newest MemoryReviewMessages window on
// its current thread, plus the window's last message id (the new
// cursor) and the resolved thread id (the memory-changes stamp
// target; "" when there is no Store). ok is false when the excerpt
// could not be read (logged); the cursor is then not advanced. A
// nil Store yields an empty excerpt and ok.
func (j *MemoryReviewJob) loadExcerpt(ctx context.Context, agentID, cursor string) ([]ConversationMessage, string, string, bool) {
	if j.deps.Store == nil {
		return nil, "", "", true
	}
	threadID, err := j.deps.Store.RequireAgent(ctx, agentID)
	if err != nil {
		j.log("memory-review: agent %s thread: %v", agentID, err)
		return nil, "", "", false
	}
	if threadID == "" {
		threadID = agentID
	}
	rows, err := j.deps.Store.ListMessages(ctx, threadID, nil, MemoryReviewMessages)
	if err != nil {
		j.log("memory-review: agent %s chat: %v", agentID, err)
		return nil, "", "", false
	}
	// ListMessages is newest first; project, remember the newest id
	// as the window end, then flip to oldest first.
	messages := make([]ConversationMessage, 0, len(rows))
	for _, row := range rows {
		if message := projectMessageRow(row); message != nil {
			messages = append(messages, *message)
		}
	}
	windowLastID := ""
	if len(messages) > 0 {
		windowLastID = messages[0].ID
	}
	for i, k := 0, len(messages)-1; i < k; i, k = i+1, k-1 {
		messages[i], messages[k] = messages[k], messages[i]
	}
	if cursor != "" {
		for i, message := range messages {
			if message.ID == cursor {
				return messages[i+1:], windowLastID, threadID, true
			}
		}
	}
	return messages, windowLastID, threadID, true
}

// reviewBase snapshots the agent's memories with their selections
// (Bun reviewBase): list order (newest first), selection defaults
// searchable / not user-controlled when a row is missing.
func (j *MemoryReviewJob) reviewBase(ctx context.Context, agentID string) ([]MemoryReviewBaseEntry, error) {
	memories, err := j.deps.Memories.ListAgentMemories(ctx, agentID)
	if err != nil {
		return nil, err
	}
	selections, err := j.loadSelections(ctx, agentID)
	if err != nil {
		return nil, err
	}
	entries := make([]MemoryReviewBaseEntry, 0, len(memories))
	for _, memory := range memories {
		entry := MemoryReviewBaseEntry{Memory: memory, Inclusion: "searchable"}
		if selection, ok := selections[memory.ID]; ok {
			entry.Inclusion = selection.Inclusion
			entry.UserControlled = selection.UserControlled
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// loadSelections pages the whole selection table for an agent into
// a by-id map.
func (j *MemoryReviewJob) loadSelections(ctx context.Context, agentID string) (map[string]AgentMemorySelection, error) {
	byID := make(map[string]AgentMemorySelection)
	var after *string
	for {
		page, _, _, hasMore, err := j.deps.Memories.SelectionPage(ctx, agentID, after, AgentMemoryPageSize)
		if err != nil {
			return nil, err
		}
		for _, selection := range page {
			byID[selection.MemoryID] = selection
		}
		if !hasMore || len(page) == 0 {
			return byID, nil
		}
		last := page[len(page)-1].MemoryID
		after = &last
	}
}

// applyReview applies answered operations in Bun's order (forget,
// update, add) through the existing store methods and reports
// whether any memory actually changed plus the stamp changes the
// pass produced (the Bun applyReview return, collected per op):
// a deleted memory records forgotten (previous text), a rewritten
// one updated (new text + previousText), a created one saved. Ops
// the guard refuses record nothing (Bun's applyReview returns
// before staging those, so they never reach finishTurn), a merge
// onto another memory's text records nothing (Bun's committed
// changes for a vanished previous id are empty), and a duplicate
// add records nothing. The one refused shape that records is a
// store error after the guard passed — this host's analogue of
// Bun's refused commit — recorded as notChanged with the previous
// text (an add has no durable id to stamp, so its errors only
// log). Guards mirror applyReview:
// the target must exist in the base snapshot unchanged since (same
// updatedAt), not be user-controlled, and not be manual-origin; an
// add whose text a surviving memory already says is dropped before
// it reaches the store. Per-operation store errors are logged and
// skipped, never fatal to the pass.
//
// Store-surface notes (this host): Create/UpdateAgentMemory save
// with origin "manual", so a reviewed memory becomes manual after
// its first update (future reviews then leave it alone — the Bun
// automatic save keeps origin/platform source turn, a known
// divergence until the store grows an automatic save), and an
// essential add's inclusion goes through SetAgentMemoryInclusions,
// which marks the selection user-controlled here (Bun's staged
// selection is automatic). Operation sites cannot persist through
// these methods and are dropped, the text is kept.
func (j *MemoryReviewJob) applyReview(ctx context.Context, agentID string, base []MemoryReviewBaseEntry, operations []MemoryReviewOperation, limit int) (bool, []RoutExtConversationMemoryChange) {
	baseByID := make(map[string]MemoryReviewBaseEntry, len(base))
	for _, entry := range base {
		baseByID[entry.Memory.ID] = entry
	}
	current, err := j.deps.Memories.ListAgentMemories(ctx, agentID)
	if err != nil {
		j.log("memory-review: agent %s apply read: %v", agentID, err)
		return false, nil
	}
	currentByID := make(map[string]AgentMemory, len(current))
	for _, memory := range current {
		currentByID[memory.ID] = memory
	}
	targeted := make(map[string]bool)
	for _, op := range operations {
		if op.Type == "update" || op.Type == "forget" {
			targeted[op.MemoryID] = true
		}
	}
	// Texts a surviving memory already says: an add repeating one
	// is a duplicate, dropped here (Bun's `saved` set).
	saved := make(map[string]bool)
	for _, memory := range current {
		if !targeted[memory.ID] {
			saved[strings.TrimSpace(memory.Text)] = true
		}
	}
	guarded := func(memoryID string) bool {
		entry, ok := baseByID[memoryID]
		if !ok || entry.UserControlled || entry.Memory.Origin == "manual" {
			return false
		}
		live, ok := currentByID[memoryID]
		return ok && live.UpdatedAt == entry.Memory.UpdatedAt
	}

	changed := false
	collector := &FeedbackFinalMemoryChangesCollector{}
	for _, pass := range []string{"forget", "update", "add"} {
		for _, op := range operations {
			if op.Type != pass {
				continue
			}
			switch op.Type {
			case "forget":
				if !guarded(op.MemoryID) {
					continue
				}
				previousText := currentByID[op.MemoryID].Text
				deleted, err := j.deps.Memories.DeleteAgentMemory(ctx, agentID, op.MemoryID)
				if err != nil {
					j.log("memory-review: agent %s forget %s: %v", agentID, op.MemoryID, err)
					collector.Record(RoutExtConversationMemoryChange{
						MemoryID: op.MemoryID, Action: "notChanged", Text: previousText,
					})
					continue
				}
				if deleted {
					changed = true
					collector.Record(RoutExtConversationMemoryChange{
						MemoryID: op.MemoryID, Action: "forgotten", Text: previousText,
					})
					delete(currentByID, op.MemoryID)
				}
			case "update":
				if !guarded(op.MemoryID) {
					continue
				}
				previousText := currentByID[op.MemoryID].Text
				savedMemory, err := j.deps.Memories.UpdateAgentMemory(ctx, agentID, op.MemoryID, op.Text)
				if err != nil {
					j.log("memory-review: agent %s update %s: %v", agentID, op.MemoryID, err)
					notChangedText := previousText
					if notChangedText == "" {
						notChangedText = op.Text
					}
					collector.Record(RoutExtConversationMemoryChange{
						MemoryID: op.MemoryID, Action: "notChanged", Text: notChangedText,
					})
					continue
				}
				// An update onto another memory's text merges into
				// it (the store deletes this id) — still a change,
				// but Bun records no stamp entry for it (the
				// previous id is gone at commit time).
				changed = true
				if savedMemory.ID == op.MemoryID && savedMemory.Text != previousText {
					previous := previousText
					collector.Record(RoutExtConversationMemoryChange{
						MemoryID: savedMemory.ID, Action: "updated",
						Text: savedMemory.Text, PreviousText: &previous,
					})
				}
				delete(currentByID, op.MemoryID)
				currentByID[savedMemory.ID] = savedMemory
			case "add":
				if saved[op.Text] {
					continue
				}
				_, preexisting := currentByID[findMemoryByText(currentByID, op.Text)]
				created, err := j.deps.Memories.CreateAgentMemory(ctx, agentID, op.Text, limit)
				if err != nil {
					j.log("memory-review: agent %s add %q: %v", agentID, op.Text, err)
					continue
				}
				if !preexisting {
					changed = true
					collector.Record(RoutExtConversationMemoryChange{
						MemoryID: created.ID, Action: "saved", Text: created.Text,
					})
				}
				currentByID[created.ID] = created
				saved[op.Text] = true
				if op.Inclusion == "essential" && j.setEssential(ctx, agentID, created.ID) {
					changed = true
				}
			}
		}
	}
	return changed, collector.Changes()
}

func findMemoryByText(byID map[string]AgentMemory, text string) string {
	for id, memory := range byID {
		if strings.TrimSpace(memory.Text) == text {
			return id
		}
	}
	return ""
}

// setEssential marks one memory essential at its current selection
// revision. It reports false (logged) on a conflict or budget
// failure: the memory stays searchable, the pass continues.
func (j *MemoryReviewJob) setEssential(ctx context.Context, agentID, memoryID string) bool {
	selections, err := j.loadSelections(ctx, agentID)
	if err != nil {
		j.log("memory-review: agent %s selection read: %v", agentID, err)
		return false
	}
	selection, ok := selections[memoryID]
	if !ok {
		return false
	}
	if err := j.deps.Memories.SetAgentMemoryInclusions(ctx, agentID, []AgentMemorySelectionChange{{
		MemoryID:         memoryID,
		Inclusion:        "essential",
		ExpectedRevision: selection.Revision,
	}}); err != nil {
		j.log("memory-review: agent %s set essential %s: %v", agentID, memoryID, err)
		return false
	}
	return true
}
