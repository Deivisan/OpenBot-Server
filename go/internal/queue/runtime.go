package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"sync"
	"time"
)

// Route limits from the app contracts
// (`packages/contracts/src/team-protocol/agent-thread-queue-v1.ts`,
// `agent-active-queues-v1.ts`).
const (
	// ThreadQueueLimit caps threads and deliveries in a thread-queue
	// list (AGENT_THREAD_QUEUE_LIMIT).
	ThreadQueueLimit = 100
	// ActiveQueuesLimit caps queues and agentIds in an active-queues
	// list (AGENT_ACTIVE_QUEUES_LIMIT).
	ActiveQueuesLimit = 1000
	// ActiveDeliveriesLimit caps deliveries per queue in an
	// active-queues list (AGENT_ACTIVE_QUEUE_DELIVERY_LIMIT); longer
	// queues are named in `omitted` instead.
	ActiveDeliveriesLimit = 200
	// AttachmentsLimit caps attachments per delivery in an
	// active-queues list (`attachments: list(attachment, 10)`).
	AttachmentsLimit = 10
)

// ErrDeliveryNotFound marks an unknown delivery id. Handlers map it to
// 404 `not_found`.
var ErrDeliveryNotFound = errors.New("queue: delivery not found")

// agentQueue is one agent's in-memory queue.
type agentQueue struct {
	entries []Entry
	// workerRunning is true while a worker owns the drain slot.
	workerRunning bool
	// workerEpoch is bumped every time a worker claims the slot. A
	// worker records the epoch it claimed and hands it back when it
	// dies; the reclaim path only touches the slot when the epoch still
	// matches, so a dead worker can never clear the slot of the live
	// worker that replaced it.
	workerEpoch uint64
	// hydrated is true once the persisted deliveries of this agent were
	// read in this process. It is set before the read so a broken
	// mirror is not retried on every queue operation.
	hydrated bool
}

// staleNote is a dead worker's pending cleanup: which agent, which epoch
// it owned, and the delivery it had marked running. It is recorded when
// a worker exits without releasing the slot (its deferred cleanup) and
// applied by the next claim — lazy reclaim instead of spawning a
// runtime from inside a destructor.
type staleNote struct {
	agentID    string
	epoch      uint64
	deliveryID string // "" when no delivery was running
}

// Runtime is the per-agent message queue: in-memory state keyed by agent
// id, mirrored to disk when a Mirror is set. All methods are safe for
// concurrent use; one mutex guards the whole map, like the Rust host's
// single Mutex<HashMap>. Mirror I/O happens under that lock (the mirror
// is local SQLite, fast), so a queue operation is one critical section
// and cannot race a live worker of the same agent.
type Runtime struct {
	mu     sync.Mutex
	queues map[string]*agentQueue
	stale  []staleNote
	mirror *Mirror
	holds  map[string]map[string]any
	// hooksByAgent keeps the last drain hooks per agent, so an edit
	// hold that expires with no other queue event can still wake the
	// line (wakeAfterEditHold, Bun parity). Hooks are long-lived
	// daemon closures; retaining them is safe.
	hooksByAgent map[string]Hooks
	// finishedEdits records finished queue/edit sessions per delivery
	// (Bun finishedEditOutcomes): a retried save/cancel with the same
	// editId answers from the record instead of 409. The record is
	// mirrored to disk with the delivery it belongs to, so a retry
	// survives a host restart (Bun parity: the outcome lives on the
	// persisted delivery record); hydration restores it, and the
	// delivery leaving the line prunes it.
	finishedEdits map[string]finishedEdit
	// retainedDrafts claims attachment drafts for an open edit session
	// (Bun draft.ownerEditId): draft id -> edit id. A save from
	// another session with a claimed draft is refused.
	retainedDrafts map[string]string
}

// finishedEdit is one finished queue/edit outcome (Bun
// StoredFinishedEdit): the action that closed the session, plus the
// save hash for a save, so a retried save with different content is
// told apart from an idempotent retry.
type finishedEdit struct {
	action   string // "save" or "cancel"
	saveHash string // SaveHash of the saved content; "" for cancel
}

// finishedEditKey identifies one edit session outcome.
func finishedEditKey(agentID, deliveryID, editID string) string {
	return agentID + "\x00" + deliveryID + "\x00" + editID
}

// NewRuntime builds a runtime. A nil mirror means memory only (no
// durable mirror); the queue never breaks a turn because of the disk.
func NewRuntime(mirror *Mirror) *Runtime {
	return &Runtime{
		queues:         make(map[string]*agentQueue),
		mirror:         mirror,
		holds:          make(map[string]map[string]any),
		hooksByAgent:   make(map[string]Hooks),
		finishedEdits:  make(map[string]finishedEdit),
		retainedDrafts: make(map[string]string),
	}
}

// MirrorAgentIDs lists every agent with mirrored deliveries (the
// daemon restarts the drain for each of them at boot). A nil mirror or
// a mirror failure reads as empty: the boot drain is best-effort, and
// the next queue access hydrates the agent anyway.
func (rt *Runtime) MirrorAgentIDs(ctx context.Context) []string {
	if rt.mirror == nil {
		return nil
	}
	ids, err := rt.mirror.AgentIDs(ctx)
	if err != nil {
		rt.mirrorFailed("agent ids", "", err)
		return nil
	}
	return ids
}

// mirrorFailed logs a mirror failure. Memory stays authoritative: the
// operation already happened in memory, the row is only for hydration.
func (rt *Runtime) mirrorFailed(op, agentID string, err error) {
	log.Printf("queue: mirror %s failed for agent %s: %v; memory stays authoritative", op, agentID, err)
}

// hydrateLocked returns the agent's queue, reading the persisted
// deliveries the first time this process touches it. Rows found on disk
// go in front, in stored order, and anything already queued in memory
// follows. A failed read is logged once and leaves memory authoritative.
// Callers must hold rt.mu.
func (rt *Runtime) hydrateLocked(ctx context.Context, agentID string) *agentQueue {
	q := rt.queues[agentID]
	if q == nil {
		q = &agentQueue{}
		rt.queues[agentID] = q
	}
	if q.hydrated {
		return q
	}
	q.hydrated = true
	if rt.mirror == nil {
		return q
	}
	loaded, err := rt.mirror.Load(ctx, agentID)
	if err != nil {
		log.Printf("queue: hydration failed for agent %s: %v; keeping memory only", agentID, err)
		return q
	}
	fresh := make([]Entry, 0, len(loaded))
	for _, entry := range loaded {
		if findIndex(q.entries, entry.ID) >= 0 {
			continue
		}
		fresh = append(fresh, entry)
	}
	if len(fresh) > 0 {
		q.entries = append(fresh, q.entries...)
	}
	// Finished outcomes ride the delivery they belong to (Bun
	// parity): restore only the outcomes of deliveries still in the
	// line, so a stale row for a delivery that left while the host
	// was down never answers a retry.
	if rt.mirror != nil {
		outcomes, err := rt.mirror.LoadFinishedEdits(ctx, agentID)
		if err != nil {
			log.Printf("queue: finished edits hydration failed for agent %s: %v; keeping memory only", agentID, err)
			return q
		}
		present := make(map[string]bool, len(q.entries))
		for _, entry := range q.entries {
			present[entry.ID] = true
		}
		for _, outcome := range outcomes {
			if !present[outcome.DeliveryID] {
				continue
			}
			rt.finishedEdits[finishedEditKey(agentID, outcome.DeliveryID, outcome.EditID)] = finishedEdit{action: outcome.Action, saveHash: outcome.SaveHash}
		}
	}
	return q
}

// findIndex returns the index of a delivery in entries, or -1.
func findIndex(entries []Entry, deliveryID string) int {
	for i := range entries {
		if entries[i].ID == deliveryID {
			return i
		}
	}
	return -1
}

// Enqueue appends an entry and returns its 1-based position in the line
// (the raw entry count, including a running head — mirrors the Rust
// enqueue). A mirror failure is logged and the entry stays in memory
// only.
func (rt *Runtime) Enqueue(ctx context.Context, agentID string, entry Entry) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	if entry.Status == "" {
		entry.Status = StatusQueued
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339Millis()
	}
	if entry.Attachments == nil {
		entry.Attachments = []json.RawMessage{}
	}
	if entry.AttachmentDraftIDs == nil {
		entry.AttachmentDraftIDs = []string{}
	}
	q.entries = append(q.entries, entry)
	position := len(q.entries)
	if rt.mirror != nil {
		if err := rt.mirror.Insert(ctx, agentID, entry); err != nil {
			rt.mirrorFailed("insert", agentID, err)
		}
	}
	return position
}

// Get looks up one delivery by id in an agent's queue. It is used by
// the agent-queue-task-v1 route to turn a queued message into a task
// (unknown ids are a 404).
func (rt *Runtime) Get(ctx context.Context, agentID, deliveryID string) (Entry, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 {
		return Entry{}, false
	}
	return q.entries[i], true
}

// Snapshot returns the current snapshot for one agent (an empty
// deliveries list for an unknown agent).
func (rt *Runtime) Snapshot(ctx context.Context, agentID string) Snapshot {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	return snapshotValue(agentID, q.entries)
}

// SnapshotWithHold returns the snapshot with the agent's provider
// restart hold applied (the shape the worker emits on queue-changed).
func (rt *Runtime) SnapshotWithHold(ctx context.Context, agentID string) Snapshot {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	snap := snapshotValue(agentID, q.entries)
	rt.applyHoldLocked(&snap, agentID)
	return snap
}

// ActiveAgents returns the ids of agents whose queue currently holds
// deliveries, in sorted order. Only agents already touched in this
// process are listed: a queue that lives only on disk is not hydrated
// by this call (mirrors the Rust active_agents, which reads the
// in-memory map only).
func (rt *Runtime) ActiveAgents() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	ids := make([]string, 0, len(rt.queues))
	for agentID, q := range rt.queues {
		if len(q.entries) > 0 {
			ids = append(ids, agentID)
		}
	}
	sort.Strings(ids)
	return ids
}

// IsBusy is true while a worker is draining or any entry is waiting for
// the agent.
func (rt *Runtime) IsBusy(ctx context.Context, agentID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	return q.workerRunning || len(q.entries) > 0
}

// heldByEdit reports whether an open queue/edit session still holds
// the entry: the Bun hold (QUEUE_EDIT_HOLD_MS) expires 10 minutes
// after begin, and an expired hold no longer blocks the line — the
// session id stays set so a late save still validates, but the worker
// may start the entry again.
func heldByEdit(e *Entry) bool {
	return e.Editing && time.Since(e.EditStartedAt) < QueueEditHold
}

// runnableHead returns the head entry when it can run now: queued and
// not held by an edit session (strict FIFO — an entry being edited
// blocks the line). Callers must hold rt.mu.
func (rt *Runtime) runnableHead(q *agentQueue) *Entry {
	if len(q.entries) == 0 {
		return nil
	}
	head := &q.entries[0]
	if head.Status == StatusQueued && !heldByEdit(head) {
		return head
	}
	return nil
}

// ClaimWorker claims the worker slot for an agent with runnable work.
// It returns the epoch the caller now owns, or false when a worker is
// already running or nothing can run yet; the caller spawns the drain
// loop only on true. It also applies cleanup left behind by workers
// that died without releasing the slot.
func (rt *Runtime) ClaimWorker(ctx context.Context, agentID string) (uint64, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.reclaimStaleLocked()
	q := rt.hydrateLocked(ctx, agentID)
	if q.workerRunning || rt.runnableHead(q) == nil {
		return 0, false
	}
	q.workerRunning = true
	q.workerEpoch++
	return q.workerEpoch, true
}

// ReleaseWorker releases the worker slot after the drain loop found no
// runnable head. It returns true when work appeared meanwhile and the
// loop should continue (the slot stays claimed), so an enqueue racing
// loop exit is never lost.
func (rt *Runtime) ReleaseWorker(ctx context.Context, agentID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.queues[agentID]
	if q == nil {
		return false
	}
	if rt.runnableHead(q) != nil {
		return true
	}
	q.workerRunning = false
	return false
}

// PeekHead clones the runnable head without marking it. The worker
// marks it running only once the turn lock is actually acquired, so the
// snapshot never claims `running` for a turn still waiting behind
// another one.
func (rt *Runtime) PeekHead(ctx context.Context, agentID string) (Entry, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	head := rt.runnableHead(q)
	if head == nil {
		return Entry{}, false
	}
	return *head, true
}

// MarkRunning marks a queued entry running (after the turn lock was
// taken). An entry held by an open queue/edit session is refused: the
// app owns it until the session ends, and flipping it to `running`
// would make edit_save answer 404 for an edit the user already made.
func (rt *Runtime) MarkRunning(ctx context.Context, agentID, deliveryID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.queues[agentID]
	if q == nil {
		return false
	}
	i := findIndex(q.entries, deliveryID)
	if i < 0 {
		return false
	}
	e := &q.entries[i]
	if e.Status != StatusQueued || heldByEdit(e) {
		return false
	}
	e.Status = StatusRunning
	return true
}

// Finish removes a finished entry (idempotent: cancel may have beaten
// it). The mirrored row goes with it, so a restart does not run the
// turn again. The mirrored finished outcomes go too, even when this
// runtime never hydrated the entry: Finish does not hydrate (the
// worker already holds the line), so the in-memory prune above may
// not have run — the mirror delete is the backstop against orphaned
// outcome rows.
func (rt *Runtime) Finish(ctx context.Context, agentID, deliveryID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if q := rt.queues[agentID]; q != nil {
		if i := findIndex(q.entries, deliveryID); i >= 0 {
			rt.dropEditStateLocked(ctx, agentID, deliveryID, q.entries[i].EditID)
		}
		q.entries = removeEntry(q.entries, deliveryID)
	}
	if rt.mirror != nil {
		if err := rt.mirror.Delete(ctx, agentID, deliveryID); err != nil {
			rt.mirrorFailed("delete", agentID, err)
		}
		if err := rt.mirror.DeleteFinishedEdits(ctx, agentID, deliveryID); err != nil {
			rt.mirrorFailed("delete finished edits", agentID, err)
		}
	}
}

// Cancel cancels one queued (not running) entry.
func (rt *Runtime) Cancel(ctx context.Context, agentID, deliveryID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	before := len(q.entries)
	kept := q.entries[:0]
	for _, e := range q.entries {
		if !(e.ID == deliveryID && e.Status == StatusQueued) {
			kept = append(kept, e)
		} else {
			rt.dropEditStateLocked(ctx, agentID, deliveryID, e.EditID)
		}
	}
	q.entries = kept
	removed := len(q.entries) != before
	if removed && rt.mirror != nil {
		if err := rt.mirror.Delete(ctx, agentID, deliveryID); err != nil {
			rt.mirrorFailed("delete", agentID, err)
		}
	}
	return removed
}

// CancelByThread cancels every queued (not running) entry of one
// thread — the Go half of Bun #stopTask, which cancels the task's
// queuedTaskMessages via cancelQueuedMessage. A running entry stays
// put: the caller interrupts the turn separately, like Bun does. An
// empty thread id cancels nothing (entries recorded before the
// entry→task link carry "" and belong to no task). Returns how many
// entries were removed, so the caller knows whether the snapshot
// changed.
func (rt *Runtime) CancelByThread(ctx context.Context, agentID, threadID string) int {
	if threadID == "" {
		return 0
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	before := len(q.entries)
	kept := q.entries[:0]
	removed := make([]string, 0)
	for _, e := range q.entries {
		if e.ThreadID == threadID && e.Status == StatusQueued {
			rt.dropEditStateLocked(ctx, agentID, e.ID, e.EditID)
			removed = append(removed, e.ID)
		} else {
			kept = append(kept, e)
		}
	}
	q.entries = kept
	if len(removed) > 0 && rt.mirror != nil {
		for _, id := range removed {
			if err := rt.mirror.Delete(ctx, agentID, id); err != nil {
				rt.mirrorFailed("delete", agentID, err)
			}
		}
	}
	return before - len(q.entries)
}

// Steer moves one queued entry to the front of the queued line (right
// after any running head), which is what the app's steer action asks
// for.
func (rt *Runtime) Steer(ctx context.Context, agentID, deliveryID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := -1
	for j := range q.entries {
		if q.entries[j].ID == deliveryID && q.entries[j].Status == StatusQueued {
			i = j
			break
		}
	}
	if i < 0 {
		return false
	}
	entry := q.entries[i]
	q.entries = append(q.entries[:i], q.entries[i+1:]...)
	insertAt := len(q.entries)
	for j := range q.entries {
		if q.entries[j].Status == StatusQueued {
			insertAt = j
			break
		}
	}
	q.entries = append(q.entries, Entry{})
	copy(q.entries[insertAt+1:], q.entries[insertAt:])
	q.entries[insertAt] = entry
	if rt.mirror != nil {
		if err := rt.mirror.SavePositions(ctx, agentID, q.entries); err != nil {
			rt.mirrorFailed("positions", agentID, err)
		}
	}
	return true
}

// Reorder reorders the queued entries: ids named in deliveryIDs come
// first in that order, the rest keep their relative order. A running
// head stays.
func (rt *Runtime) Reorder(ctx context.Context, agentID string, deliveryIDs []string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	var running, queued []Entry
	for _, e := range q.entries {
		if e.Status == StatusRunning {
			running = append(running, e)
		} else {
			queued = append(queued, e)
		}
	}
	ordered := make([]Entry, 0, len(q.entries))
	for _, id := range deliveryIDs {
		for j, e := range queued {
			if e.ID == id {
				ordered = append(ordered, e)
				queued = append(queued[:j], queued[j+1:]...)
				break
			}
		}
	}
	ordered = append(ordered, queued...)
	q.entries = append(append([]Entry{}, running...), ordered...)
	if rt.mirror != nil {
		if err := rt.mirror.SavePositions(ctx, agentID, q.entries); err != nil {
			rt.mirrorFailed("positions", agentID, err)
		}
	}
}

// UpdateSpec describes a queue/update (or edit-save) change: a new text,
// an attachment filter, and newly resolved drafts.
type UpdateSpec struct {
	Text              *string
	KeepAttachmentIDs *[]string
	NewSummaries      []json.RawMessage
	NewDraftIDs       []string
}

// Update applies a text/attachment update to one queued entry and
// mirrors it into the stored request body the worker will replay.
// KeepAttachmentIDs filters the entry's current attachments (draft ids
// and summaries); newly resolved drafts are appended. It returns false
// when the entry is unknown or no longer queued.
func (rt *Runtime) Update(ctx context.Context, agentID, deliveryID string, spec UpdateSpec) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 || q.entries[i].Status != StatusQueued {
		return false
	}
	applyUpdate(&q.entries[i], spec)
	if rt.mirror != nil {
		if err := rt.mirror.Update(ctx, agentID, q.entries[i]); err != nil {
			rt.mirrorFailed("update", agentID, err)
		}
	}
	return true
}

// applyUpdate is the shared text/attachment application for Update and
// EditSave.
func applyUpdate(e *Entry, spec UpdateSpec) {
	if spec.Text != nil {
		e.Text = *spec.Text
		e.Body = setBodyText(e.Body, *spec.Text)
	}
	if spec.KeepAttachmentIDs != nil || len(spec.NewSummaries) > 0 {
		keep := []string{}
		if spec.KeepAttachmentIDs != nil {
			keep = *spec.KeepAttachmentIDs
		}
		summaries := filterSummaries(e.Attachments, keep)
		summaries = append(summaries, spec.NewSummaries...)
		drafts := filterStrings(e.AttachmentDraftIDs, keep)
		drafts = append(drafts, spec.NewDraftIDs...)
		e.Attachments = summaries
		e.AttachmentDraftIDs = drafts
		e.Body = setBodyDrafts(e.Body, drafts)
	}
}

// filterSummaries keeps the summaries whose id is in keep.
func filterSummaries(summaries []json.RawMessage, keep []string) []json.RawMessage {
	out := []json.RawMessage{}
	for _, s := range summaries {
		var obj map[string]any
		id := ""
		if json.Unmarshal(s, &obj) == nil {
			if v, ok := obj["id"].(string); ok {
				id = v
			}
		}
		for _, k := range keep {
			if k == id {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// filterStrings keeps the strings present in keep.
func filterStrings(in []string, keep []string) []string {
	out := []string{}
	for _, v := range in {
		for _, k := range keep {
			if k == v {
				out = append(out, v)
				break
			}
		}
	}
	return out
}

// setBodyText rewrites the text field of a replay body, keeping the
// other fields (notably a per-turn timeout).
func setBodyText(body json.RawMessage, text string) json.RawMessage {
	m := bodyMap(body)
	m["text"] = text
	raw, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return raw
}

// setBodyDrafts rewrites the attachmentDraftIds field of a replay body.
func setBodyDrafts(body json.RawMessage, drafts []string) json.RawMessage {
	m := bodyMap(body)
	m["attachmentDraftIds"] = drafts
	raw, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return raw
}

// bodyMap decodes a replay body into a map; an empty or invalid body
// reads as an empty map.
func bodyMap(body json.RawMessage) map[string]any {
	m := make(map[string]any)
	if len(body) > 0 {
		_ = json.Unmarshal(body, &m)
	}
	return m
}

// QueueEditHold is how long an open queue/edit session holds its
// delivery from starting (Bun QUEUE_EDIT_HOLD_MS, mailbox-store.ts):
// 10 minutes after begin the hold expires and the line resumes — the
// session id stays set so a late save still validates, and a wake is
// scheduled for hold + 1s (wakeAfterEditHold, Bun parity). The wake
// also clears the Editing flag of the expired entries and emits one
// queue-changed with the fresh snapshot (Go-side: the Bun only wakes
// the drain and leaves `editing` set until the delivery starts).
const QueueEditHold = 10 * time.Minute

// EditBegin marks an entry as being edited under editID (queue/edit
// begin). It returns false when the entry is unknown or no longer
// queued. A re-begin with the same edit id refreshes the hold (Bun
// parity); a begin under another id while a session is open is refused
// by the driver before this runs, so overwriting here is safe.
func (rt *Runtime) EditBegin(ctx context.Context, agentID, deliveryID, editID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 || q.entries[i].Status != StatusQueued {
		return false
	}
	q.entries[i].Editing = true
	q.entries[i].EditID = &editID
	q.entries[i].EditStartedAt = time.Now()
	// Wake the line when the hold expires, even if nothing else
	// touches this agent's queue meanwhile. time.AfterFunc does not
	// keep the process alive (like Bun's unref timer); firing after
	// the session ended is a no-op claim.
	time.AfterFunc(QueueEditHold+time.Second, func() { rt.wakeAfterEditHold(agentID) })
	return true
}

// wakeAfterEditHold resumes the drain for an agent whose edit hold
// expired. It runs with the last retained hooks; without any (the
// worker never ran for this agent) there is nothing to wake, but the
// stale flag is still cleared. Expiry clears the Editing flag of
// every entry whose hold lapsed — the session id stays set, so a late
// save/cancel still validates — and emits one queue-changed with the
// fresh snapshot when anything changed, so the app stops showing the
// delivery as "being edited" once the hold is over. A wake that fires
// after the session ended (save/cancel) or while a refreshed hold is
// still live changes nothing and emits nothing.
func (rt *Runtime) wakeAfterEditHold(agentID string) {
	ctx := context.Background()
	rt.mu.Lock()
	hooks, ok := rt.hooksByAgent[agentID]
	changed := rt.clearExpiredEditFlagsLocked(ctx, agentID)
	rt.mu.Unlock()
	if changed && ok && hooks.OnQueueChanged != nil {
		hooks.OnQueueChanged(ctx, agentID, rt.SnapshotWithHold(ctx, agentID))
	}
	if !ok {
		return
	}
	rt.EnsureWorker(ctx, agentID, hooks)
}

// clearExpiredEditFlagsLocked clears the Editing flag of entries
// whose edit hold expired. The session id and its start stay set, so
// a late save/cancel still validates against the edit id; only the
// flag — what the snapshot shows the app — goes away. Callers must
// hold rt.mu.
func (rt *Runtime) clearExpiredEditFlagsLocked(ctx context.Context, agentID string) bool {
	q := rt.hydrateLocked(ctx, agentID)
	changed := false
	for i := range q.entries {
		e := &q.entries[i]
		if e.Editing && !heldByEdit(e) {
			e.Editing = false
			changed = true
		}
	}
	return changed
}

// EditCancel clears the edit mark when editID matches (queue/edit
// cancel).
func (rt *Runtime) EditCancel(ctx context.Context, agentID, deliveryID, editID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 || q.entries[i].Status != StatusQueued {
		return false
	}
	e := &q.entries[i]
	if e.EditID == nil || *e.EditID != editID {
		return false
	}
	e.Editing = false
	e.EditID = nil
	e.EditStartedAt = time.Time{}
	rt.releaseRetainedLocked(editID)
	return true
}

// EditRetain claims attachment drafts for an open edit session
// (queue/edit retain-attachments). It returns false on unknown entry,
// a non-queued entry, or a stale editID. Unlike the Rust host — whose
// edit_retain swaps the entry's attachments for the retained set —
// this only records ownership (Bun retainQueueEditAttachments parity:
// the delivery's attachments are untouched by a retain). Swapping
// would drop the entry's original attachments, and the app's save
// then sends them back as keepAttachmentIds, which the save validates
// against the entry — a 400 for a flow the app performs on every
// submit. The driver resolves the drafts before calling this (unknown
// draft 404, tampered file 400 hash_mismatch).
func (rt *Runtime) EditRetain(ctx context.Context, agentID, deliveryID, editID string, draftIDs []string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 || q.entries[i].Status != StatusQueued {
		return false
	}
	e := &q.entries[i]
	if e.EditID == nil || *e.EditID != editID {
		return false
	}
	for _, id := range draftIDs {
		rt.retainedDrafts[id] = editID
	}
	return true
}

// RetainedBy reports which edit session claimed a draft, if any.
func (rt *Runtime) RetainedBy(draftID string) (string, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	editID, ok := rt.retainedDrafts[draftID]
	return editID, ok
}

// releaseRetainedLocked drops every draft claim of one edit session.
// Callers must hold rt.mu.
func (rt *Runtime) releaseRetainedLocked(editID string) {
	for id, owner := range rt.retainedDrafts {
		if owner == editID {
			delete(rt.retainedDrafts, id)
		}
	}
}

// EditSave applies text/attachments and closes the session (queue/edit
// save). It returns false on unknown entry or a stale editID.
func (rt *Runtime) EditSave(ctx context.Context, agentID, deliveryID, editID, text string, keepAttachmentIDs []string, newSummaries []json.RawMessage, newDraftIDs []string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 || q.entries[i].Status != StatusQueued {
		return false
	}
	e := &q.entries[i]
	if e.EditID == nil || *e.EditID != editID {
		return false
	}
	e.Editing = false
	e.EditID = nil
	e.EditStartedAt = time.Time{}
	rt.releaseRetainedLocked(editID)
	keep := keepAttachmentIDs
	applyUpdate(e, UpdateSpec{Text: &text, KeepAttachmentIDs: &keep, NewSummaries: newSummaries, NewDraftIDs: newDraftIDs})
	if rt.mirror != nil {
		if err := rt.mirror.Update(ctx, agentID, *e); err != nil {
			rt.mirrorFailed("update", agentID, err)
		}
	}
	return true
}

// SaveHash is the finished-save fingerprint (Bun queueSaveHash,
// mailbox-store.ts): sha256 hex of the JSON array [text,
// keepAttachmentIds, attachmentDraftIds]. A retried save with the
// same hash is an idempotent retry; a different hash is a conflicting
// save.
func SaveHash(text string, keep, drafts []string) string {
	if keep == nil {
		keep = []string{}
	}
	if drafts == nil {
		drafts = []string{}
	}
	raw, err := json.Marshal([]any{text, keep, drafts})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// FinishedEdit reads a finished queue/edit outcome for one session
// (Bun finishedEditOutcomes): the action that closed it ("save" or
// "cancel") and the save hash for a save. It hydrates first, so a
// retry after a restart reads the mirrored outcome even when the
// agent's queue was never touched since boot.
func (rt *Runtime) FinishedEdit(ctx context.Context, agentID, deliveryID, editID string) (action, saveHash string, ok bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.hydrateLocked(ctx, agentID)
	outcome, ok := rt.finishedEdits[finishedEditKey(agentID, deliveryID, editID)]
	if !ok {
		return "", "", false
	}
	return outcome.action, outcome.saveHash, true
}

// RecordFinishedEdit records a finished queue/edit outcome, so a
// retried request with the same edit id answers from the record. The
// driver calls it after a successful EditSave ("save", with the save
// hash) or EditCancel ("cancel"). The outcome is mirrored to disk
// with the delivery, best-effort: memory stays authoritative and a
// disk failure only loses the restart replay, never the answer.
func (rt *Runtime) RecordFinishedEdit(ctx context.Context, agentID, deliveryID, editID, action, saveHash string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.finishedEdits[finishedEditKey(agentID, deliveryID, editID)] = finishedEdit{action: action, saveHash: saveHash}
	if rt.mirror != nil {
		if err := rt.mirror.RecordFinishedEdit(ctx, agentID, deliveryID, editID, action, saveHash); err != nil {
			rt.mirrorFailed("record finished edit", agentID, err)
		}
	}
}

// dropEditStateLocked removes every edit-session trace of one
// delivery: its finished outcomes and the draft claims of its open
// session, if any. The mirrored outcomes go with the delivery, so a
// finished outcome never outlives the delivery it belongs to.
// Callers must hold rt.mu.
func (rt *Runtime) dropEditStateLocked(ctx context.Context, agentID, deliveryID string, editID *string) {
	prefix := agentID + "\x00" + deliveryID + "\x00"
	for key := range rt.finishedEdits {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			delete(rt.finishedEdits, key)
		}
	}
	if rt.mirror != nil {
		if err := rt.mirror.DeleteFinishedEdits(ctx, agentID, deliveryID); err != nil {
			rt.mirrorFailed("delete finished edits", agentID, err)
		}
	}
	if editID != nil {
		rt.releaseRetainedLocked(*editID)
	}
}

// TakeForPromotion removes a queued delivery so the caller can create
// a task from it (agent-queue-task-v1) without the queue worker picking
// the same delivery up and running the turn twice. It returns the entry
// and whether it was removed: a running entry is returned but left in
// place (the Rust host logs the failed cancel and creates the task
// anyway). An unknown delivery is ErrDeliveryNotFound; the caller maps
// it to 404.
func (rt *Runtime) TakeForPromotion(ctx context.Context, agentID, deliveryID string) (Entry, bool, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	i := findIndex(q.entries, deliveryID)
	if i < 0 {
		return Entry{}, false, ErrDeliveryNotFound
	}
	entry := q.entries[i]
	if entry.Status != StatusQueued {
		return entry, false, nil
	}
	rt.dropEditStateLocked(ctx, agentID, deliveryID, entry.EditID)
	q.entries = append(q.entries[:i], q.entries[i+1:]...)
	if rt.mirror != nil {
		if err := rt.mirror.Delete(ctx, agentID, deliveryID); err != nil {
			rt.mirrorFailed("delete", agentID, err)
		}
	}
	return entry, true, nil
}

// Restore re-enqueues an entry removed by TakeForPromotion when task
// creation failed. The entry goes to the end of the line (a fresh
// enqueue) and returns its new position.
func (rt *Runtime) Restore(ctx context.Context, agentID string, entry Entry) int {
	return rt.Enqueue(ctx, agentID, entry)
}

// NoteStaleWorker records that a worker died without releasing its
// slot. It is safe to call from a deferred cleanup: it only appends to
// a slice under the runtime mutex.
func (rt *Runtime) NoteStaleWorker(agentID string, epoch uint64, deliveryID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.stale = append(rt.stale, staleNote{agentID: agentID, epoch: epoch, deliveryID: deliveryID})
}

// reclaimStaleLocked applies every pending stale note for the queues
// currently held. Callers must hold rt.mu, so the reset is one critical
// section and cannot race a live worker of the same epoch.
func (rt *Runtime) reclaimStaleLocked() {
	if len(rt.stale) == 0 {
		return
	}
	pending := rt.stale
	rt.stale = nil
	for _, note := range pending {
		q := rt.queues[note.agentID]
		if q == nil {
			continue
		}
		// A newer worker already owns the slot: its cleanup is not ours.
		if q.workerEpoch != note.epoch {
			continue
		}
		if note.deliveryID != "" {
			if i := findIndex(q.entries, note.deliveryID); i >= 0 && q.entries[i].Status == StatusRunning {
				q.entries[i].Status = StatusQueued
			}
		}
		q.workerRunning = false
		// Invalidate the dead epoch so a duplicated note is a no-op.
		q.workerEpoch++
	}
}

// ForgetAgent drops one agent's in-memory queue, simulating a host
// restart. The disk mirror is left untouched, so the next queue access
// rehydrates it. Test helper only.
func (rt *Runtime) ForgetAgent(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delete(rt.queues, agentID)
	delete(rt.hooksByAgent, agentID)
	prefix := agentID + "\x00"
	for key := range rt.finishedEdits {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			delete(rt.finishedEdits, key)
		}
	}
	kept := rt.stale[:0]
	for _, note := range rt.stale {
		if note.agentID != agentID {
			kept = append(kept, note)
		}
	}
	rt.stale = kept
}

// removeEntry drops one delivery from a slice, in place.
func removeEntry(entries []Entry, deliveryID string) []Entry {
	out := entries[:0]
	for _, e := range entries {
		if e.ID != deliveryID {
			out = append(out, e)
		}
	}
	return out
}

// --- Route values -------------------------------------------------------

// ThreadQueue is one entry of the agent-thread-queue-v1 list response:
// one conversation thread per agent, with its deliveries.
type ThreadQueue struct {
	TaskID     string     `json:"taskId"`
	Deliveries []Delivery `json:"deliveries"`
}

// ThreadQueueList is the agent-thread-queue-v1 list response.
type ThreadQueueList struct {
	AgentID string        `json:"agentId"`
	Threads []ThreadQueue `json:"threads"`
}

// ActiveQueue is one entry of the agent-active-queues-v1 list response.
type ActiveQueue struct {
	AgentID    string     `json:"agentId"`
	Deliveries []Delivery `json:"deliveries"`
}

// ActiveQueuesList is the agent-active-queues-v1 list response.
type ActiveQueuesList struct {
	Queues  []ActiveQueue `json:"queues"`
	Omitted []string      `json:"omitted"`
}

// ListThreadQueue returns the agent-thread-queue-v1 list value. The host
// has one conversation thread per agent, so the agent's queue is the
// single thread entry; taskID is the agent's thread id when known (the
// caller resolves it from the team store) and falls back to the agent id.
func (rt *Runtime) ListThreadQueue(ctx context.Context, agentID, taskID string) ThreadQueueList {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	if taskID == "" {
		taskID = agentID
	}
	deliveries := snapshotValue(agentID, q.entries).Deliveries
	return ThreadQueueList{
		AgentID: agentID,
		Threads: []ThreadQueue{{TaskID: taskID, Deliveries: deliveries}},
	}
}

// ReorderThreadQueue reorders the agent's queued line and returns the
// empty object the route answers.
func (rt *Runtime) ReorderThreadQueue(ctx context.Context, agentID string, deliveryIDs []string) map[string]any {
	rt.Reorder(ctx, agentID, deliveryIDs)
	return map[string]any{}
}

// ListActiveQueues returns the agent-active-queues-v1 value. A nil
// agentIDs lists every agent currently holding deliveries; named agents
// with nothing waiting are left out. Queues over 200 deliveries are
// named in `omitted` so the client can re-read them one by one.
func (rt *Runtime) ListActiveQueues(ctx context.Context, agentIDs []string) ActiveQueuesList {
	if agentIDs == nil {
		agentIDs = rt.ActiveAgents()
	}
	out := ActiveQueuesList{Queues: []ActiveQueue{}, Omitted: []string{}}
	for _, agentID := range agentIDs {
		if len(out.Queues) >= ActiveQueuesLimit || len(out.Omitted) >= ActiveQueuesLimit {
			break
		}
		snap := rt.Snapshot(ctx, agentID)
		if len(snap.Deliveries) == 0 {
			continue
		}
		if len(snap.Deliveries) > ActiveDeliveriesLimit {
			out.Omitted = append(out.Omitted, agentID)
			continue
		}
		out.Queues = append(out.Queues, ActiveQueue{
			AgentID:    agentID,
			Deliveries: truncateAttachments(snap.Deliveries),
		})
	}
	return out
}

// truncateAttachments cuts each delivery's attachments to the codec's
// list bound.
func truncateAttachments(deliveries []Delivery) []Delivery {
	out := make([]Delivery, len(deliveries))
	for i, d := range deliveries {
		if len(d.Attachments) > AttachmentsLimit {
			d.Attachments = d.Attachments[:AttachmentsLimit]
		}
		out[i] = d
	}
	return out
}

// --- Holds --------------------------------------------------------------

// SetRestart records a provider-restart hold for the agent: the app
// announced a provider CLI restart and the snapshot carries the hold
// until the app cancels it.
func (rt *Runtime) SetRestart(agentID, provider string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.holds[agentID] = map[string]any{"reason": "provider-restart", "provider": provider}
}

// ClearHold drops the agent's hold (queue-hold cancel-restart).
func (rt *Runtime) ClearHold(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delete(rt.holds, agentID)
}

// CurrentHold returns the agent's stored hold value, if any.
func (rt *Runtime) CurrentHold(agentID string) (map[string]any, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	hold, ok := rt.holds[agentID]
	if !ok {
		return nil, false
	}
	out := make(map[string]any, len(hold))
	for k, v := range hold {
		out[k] = v
	}
	return out, true
}

// applyHoldLocked applies the agent's stored hold to a snapshot (or
// removes it when there is none / it does not project). Callers must
// hold rt.mu.
func (rt *Runtime) applyHoldLocked(snap *Snapshot, agentID string) {
	source, ok := rt.holds[agentID]
	if !ok {
		snap.Hold = nil
		return
	}
	if projected, ok := projectHold(source, false, false); ok {
		snap.Hold = projected
	} else {
		snap.Hold = nil
	}
}
