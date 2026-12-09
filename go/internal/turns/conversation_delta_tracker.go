// conversation-delta-item-type-v1 streaming source tracker (lane
// conversation_delta): the producer half chat_final deferred.
//
// What the Bun host does (fork @5221b9a): turn-lifecycle creates the
// assistant message in the conversation snapshot on the first ACP delta
// (itemId = messageId, createdAt stamped then, itemType on the message),
// feeds agent/delta-buffer.ts, and #send emits conversation-delta with
// {agentId, publicThreadId, turnId, messageId, delta, createdAt,
// revision, itemType?} where revision comes from the database
// (reserveConversationRevision -> core.reserveSequence, or the revision
// returned by persistStreamingMessage). agent-tasks.ts translates the
// same event to agent-task-conversation-delta for task threads.
//
// What the Go driver exposes today: the chunk sink in runTurn
// (turns.go SetChunkSink) sees only {agentID, threadID, turnID, chunk}
// — the ACP client's handleSessionUpdate drops any messageId the agent
// sent. There is no ACP item id to reuse, and inventing one (or a
// revision counter starting at 1, or a createdAt copied from nowhere)
// would fabricate the identity the app reconciles deltas against: the
// mobile store drops any delta whose revision is <= the revision of
// the page it already holds (conversation-store.ts streamDeltas).
//
// The honest bases that DO exist in this host, and that this tracker is
// built exclusively on:
//
//   - messageId: the assistant row is persisted under
//     turnID+":assistant" (turns.go runTurn, both persist sites). The
//     derivation lives here in one place
//     (ConversationDeltaAssistantMessageID); the coordinator swaps the
//     two literals for the helper so source and row can never drift.
//   - itemType: turnsExtAssistantItemType(quiet, routine) — the same
//     stamp the persist sites write (final_answer, or
//     routine_quiet_answer for a quiet routine answer). Quiet turns
//     are never observed: the chunk sink already suppresses quiet
//     events, and the tracker refuses quiet sources itself.
//   - createdAt: stamped from the tracker clock when a source is first
//     observed (Bun newAssistantMessage parity: the streaming message
//     is born on its first delta). DIVERGENCE, documented: the Go
//     persisted row stamps createdAt at InsertMessage time (end of
//     turn), so a streamed placeholder's createdAt can differ from the
//     final row's by the turn duration. The client replaces the
//     placeholder on the next page; the delta value is a real
//     observation time, never copied from the future row.
//   - revision: allocated per emit by an injected
//     ConversationDeltaRevisionSource. The production implementation
//     is teamapi.SQLStore.ReserveConversationDeltaRevision
//     (conversation_delta_revision.go): UPDATE ... RETURNING on
//     projection_threads.last_event_sequence — the same sequence the
//     conversation snapshot serves as `revision`, bumped atomically in
//     the database (Bun reserveConversationRevision parity). The
//     tracker itself keeps no counter: with no source attached it is
//     not ready and drops every observation instead of minting numbers.
//
// Activation (coordinator lines in docs/lanes/conversation_delta.md):
// feed Observe/ObserveEvent from the runTurn chunk sink (preferred —
// it has the turn record) or from the daemon's turn-event Emit, attach
// the SQLStore as the revision source, and announce via
// Router.WithConversationDeltaSource only when Ready() holds. Until
// then nothing calls this tracker and the capability stays
// unannounced. The existing agent_message_chunk path is unchanged;
// conversation-delta is the contract event the app's conversation
// store consumes.
package turns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// conversationDeltaItemTypeMaxUTF16 is INPUT_LIMITS.identifier for the
// contract's isBoundedString check on itemType (the conv_ext delta
// transformers enforce the same bound).
const conversationDeltaItemTypeMaxUTF16 = 128

// Conversation-delta tracker errors. IncompleteSource wraps the field
// the caller failed to supply; the tracker never substitutes a value.
var (
	// ErrConversationDeltaNotReady: no sink and/or no revision source.
	ErrConversationDeltaNotReady = errors.New("turns: conversation delta tracker not ready")
	// ErrConversationDeltaIncompleteSource: a required source field is
	// missing or itemType exceeds the contract bound.
	ErrConversationDeltaIncompleteSource = errors.New("turns: conversation delta source incomplete")
)

// ConversationDeltaSource is one streaming assistant message, complete
// enough to build a delta event. CreatedAt may be empty on the first
// observation (the tracker stamps its clock then, once); every other
// field the builders require must be present. TaskID is optional: set
// it only from a strict thread->task resolution (no fallback to the
// thread id — that would invent a task for the main thread).
type ConversationDeltaSource struct {
	AgentID   string
	ThreadID  string
	TurnID    string
	MessageID string
	CreatedAt string
	ItemType  string
	TaskID    string
}

// ConversationDeltaRevisionSource allocates the next conversation
// revision for a thread. Implementations must return values from the
// same persistent sequence the conversation snapshot revision is read
// from (projection_threads.last_event_sequence in this host), strictly
// increasing across calls and restarts.
type ConversationDeltaRevisionSource interface {
	ReserveConversationDeltaRevision(ctx context.Context, threadID string) (int64, error)
}

// ConversationDeltaTaskResolver strictly resolves a thread to its task
// registry id (found=false for a non-task thread). The daemon wires
// teamapi.SQLStore.TurnsExtTaskIDForThread through this shape.
type ConversationDeltaTaskResolver func(ctx context.Context, threadID string) (string, bool, error)

// ConversationDeltaAssistantMessageID is the one place the streamed
// assistant message id is derived: turnID+":assistant", the id
// runTurn persists the assistant row under (both persist sites). The
// coordinator replaces those literals with this helper.
func ConversationDeltaAssistantMessageID(turnID string) string {
	return turnID + ":assistant"
}

// conversationDeltaKey mirrors the Bun delta-buffer map key
// (externalThreadId:turnId:messageId), minus the external id this
// host does not have.
func conversationDeltaKey(source ConversationDeltaSource) string {
	return source.ThreadID + "\x00" + source.TurnID + "\x00" + source.MessageID
}

// ConversationDeltaTracker turns driver chunks into conversation-delta
// (and, for task threads, agent-task-conversation-delta) emissions
// through a teamapi.ChatFinalDeltaEmitter sink — the remote Glue in
// production, a recording fake in tests. The zero value is not ready.
//
// Observe calls for one source must be serialized by the caller (the
// ACP chunk sink is: handleSessionUpdate runs on the client read
// loop). Different turns may observe concurrently; the tracker guards
// its maps and the per-thread monotonic check.
type ConversationDeltaTracker struct {
	sink      teamapi.ChatFinalDeltaEmitter
	revisions ConversationDeltaRevisionSource
	clock     func() time.Time

	mu           sync.Mutex
	resolver     ConversationDeltaTaskResolver
	active       map[string]ConversationDeltaSource
	lastByThread map[string]int64
}

// NewConversationDeltaTracker builds a tracker over sink (fan-out) and
// revisions (database sequence). Either may be nil, in which case the
// tracker reports not ready and drops observations with
// ErrConversationDeltaNotReady — silence over fabricated revisions.
func NewConversationDeltaTracker(sink teamapi.ChatFinalDeltaEmitter, revisions ConversationDeltaRevisionSource) *ConversationDeltaTracker {
	return &ConversationDeltaTracker{
		sink:         sink,
		revisions:    revisions,
		clock:        func() time.Time { return time.Now().UTC() },
		active:       make(map[string]ConversationDeltaSource),
		lastByThread: make(map[string]int64),
	}
}

// SetClock overrides the observation clock (tests). A nil clock keeps
// the default.
func (t *ConversationDeltaTracker) SetClock(clock func() time.Time) {
	if t == nil || clock == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clock = clock
}

// SetTaskResolver attaches the strict thread->task resolution used for
// the agent-task twin. Nil detaches (no twins; the plain
// conversation-delta still emits).
func (t *ConversationDeltaTracker) SetTaskResolver(resolver ConversationDeltaTaskResolver) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resolver = resolver
}

// Ready reports whether observations can be emitted honestly: a sink
// that reports ready (a live bridge) AND a revision source. It is the
// second half of the announce gate (teamapi.WithConversationDeltaSource).
func (t *ConversationDeltaTracker) Ready() bool {
	if t == nil {
		return false
	}
	return t.sink != nil && t.sink.Ready() && t.revisions != nil
}

// SourceForEvent derives the delta source from one driver event. Only
// a non-empty, non-quiet agent_message_chunk with all three ids yields
// a source; itemType is turnsExtAssistantItemType of the event flags
// (final_answer for every chunk the driver actually streams — quiet
// chunks never leave runTurn). CreatedAt is left empty for Observe to
// stamp on first sight.
func ConversationDeltaSourceForEvent(ev Event) (ConversationDeltaSource, bool) {
	if ev.Type != "agent_message_chunk" || ev.Quiet || ev.Text == "" {
		return ConversationDeltaSource{}, false
	}
	if ev.AgentID == "" || ev.ThreadID == "" || ev.TurnID == "" {
		return ConversationDeltaSource{}, false
	}
	return ConversationDeltaSource{
		AgentID:   ev.AgentID,
		ThreadID:  ev.ThreadID,
		TurnID:    ev.TurnID,
		MessageID: ConversationDeltaAssistantMessageID(ev.TurnID),
		ItemType:  turnsExtAssistantItemType(ev.Quiet, ev.Routine),
	}, true
}

// ObserveEvent feeds one driver event to the tracker: chunk events
// emit one delta each; a turn-completed event forgets the turn's
// sources; everything else is a no-op. Resolver errors surface (the
// chunk is dropped, the agent_message_chunk path is unaffected — the
// caller decides whether to log).
func (t *ConversationDeltaTracker) ObserveEvent(ctx context.Context, ev Event) error {
	if t == nil {
		return ErrConversationDeltaNotReady
	}
	if ev.Type == "turn-completed" {
		t.ForgetTurn(ev.ThreadID, ev.TurnID)
		return nil
	}
	source, ok := ConversationDeltaSourceForEvent(ev)
	if !ok {
		return nil
	}
	if source.TaskID == "" {
		if taskID, found, err := t.resolveTask(ctx, source); err != nil {
			return err
		} else if found {
			source.TaskID = taskID
		}
	}
	return t.Observe(ctx, source, ev.Text)
}

// resolveTask consults the attached resolver unless the source is
// already tracked (the first observation wins, Bun buffer parity —
// resolving per chunk would be a database hit per token).
func (t *ConversationDeltaTracker) resolveTask(ctx context.Context, source ConversationDeltaSource) (string, bool, error) {
	t.mu.Lock()
	resolver := t.resolver
	_, tracked := t.active[conversationDeltaKey(source)]
	t.mu.Unlock()
	if resolver == nil || tracked {
		return "", false, nil
	}
	return resolver(ctx, source.ThreadID)
}

// Observe validates source, reserves the next database revision for
// its thread, and emits chunk as one conversation-delta (plus the
// agent-task twin when source.TaskID is set). The first observation
// of a key fixes agent/thread/turn/message/createdAt; a later
// non-empty itemType updates the tracked one (Bun buffer parity). Any
// failure — incomplete source, unready tracker, revision error,
// non-monotonic revision, sink error — drops the chunk with an error;
// nothing is emitted partially and no value is invented.
func (t *ConversationDeltaTracker) Observe(ctx context.Context, source ConversationDeltaSource, chunk string) error {
	if chunk == "" {
		return nil
	}
	if t == nil || t.sink == nil || t.revisions == nil || !t.sink.Ready() {
		return ErrConversationDeltaNotReady
	}
	if err := validateConversationDeltaSource(source); err != nil {
		return err
	}

	t.mu.Lock()
	key := conversationDeltaKey(source)
	tracked, seen := t.active[key]
	if !seen {
		if source.CreatedAt == "" {
			source.CreatedAt = t.clock().UTC().Format("2006-01-02T15:04:05.000Z")
		}
		tracked = source
		t.active[key] = tracked
	} else if source.ItemType != "" {
		tracked.ItemType = source.ItemType
		t.active[key] = tracked
	}
	t.mu.Unlock()

	revision, err := t.revisions.ReserveConversationDeltaRevision(ctx, tracked.ThreadID)
	if err != nil {
		return fmt.Errorf("turns: conversation delta revision for thread %s: %w", tracked.ThreadID, err)
	}

	t.mu.Lock()
	if revision <= t.lastByThread[tracked.ThreadID] {
		last := t.lastByThread[tracked.ThreadID]
		t.mu.Unlock()
		return fmt.Errorf("turns: conversation delta revision %d for thread %s not ahead of last emitted %d", revision, tracked.ThreadID, last)
	}
	t.lastByThread[tracked.ThreadID] = revision
	t.mu.Unlock()

	record := conversationDeltaSourceMap(tracked)
	if err := t.sink.EmitConversationDelta(record, chunk, revision); err != nil {
		return err
	}
	if tracked.TaskID != "" {
		if err := t.sink.EmitAgentTaskConversationDelta(record, chunk, revision, tracked.TaskID); err != nil {
			return err
		}
	}
	return nil
}

// ForgetTurn drops every tracked source for one turn (called on
// turn-completed). The per-thread high-water mark is kept: revisions
// must stay monotonic for the host's lifetime, and the next turn's
// first reserve comes from the database anyway.
func (t *ConversationDeltaTracker) ForgetTurn(threadID, turnID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	prefix := threadID + "\x00" + turnID + "\x00"
	for key := range t.active {
		if strings.HasPrefix(key, prefix) {
			delete(t.active, key)
		}
	}
}

// ActiveSources reports how many streaming sources are tracked
// (diagnostics/tests; bounded by in-flight turns when ForgetTurn is
// wired on turn-completed).
func (t *ConversationDeltaTracker) ActiveSources() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active)
}

// validateConversationDeltaSource enforces the builders' required
// fields plus the contract itemType bound. CreatedAt is the one field
// Observe may stamp, so it is not required here.
func validateConversationDeltaSource(source ConversationDeltaSource) error {
	for field, value := range map[string]string{
		"agentId":   source.AgentID,
		"threadId":  source.ThreadID,
		"turnId":    source.TurnID,
		"messageId": source.MessageID,
	} {
		if value == "" {
			return fmt.Errorf("%w: missing %s", ErrConversationDeltaIncompleteSource, field)
		}
	}
	if source.ItemType != "" && len(utf16.Encode([]rune(source.ItemType))) > conversationDeltaItemTypeMaxUTF16 {
		return fmt.Errorf("%w: itemType exceeds %d UTF-16 units", ErrConversationDeltaIncompleteSource, conversationDeltaItemTypeMaxUTF16)
	}
	return nil
}

// conversationDeltaSourceMap renders the tracked source in the record
// shape the teamapi delta builders consume.
func conversationDeltaSourceMap(source ConversationDeltaSource) map[string]any {
	record := map[string]any{
		"agentId":   source.AgentID,
		"threadId":  source.ThreadID,
		"turnId":    source.TurnID,
		"messageId": source.MessageID,
		"createdAt": source.CreatedAt,
	}
	if source.ItemType != "" {
		record["itemType"] = source.ItemType
	}
	return record
}
