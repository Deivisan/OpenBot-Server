package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// UI block answer consumers (lane uiblock_b): the answer side of
// the ui-block-auto-answer-v1 and ui-block-preview-edit-v1 facets —
// the Bun AttentionRegistry half that runs after a card is shown
// (src/backend/agent/attention-registry.ts, fork pin 5221b9a;
// contracts ui-block-auto-answer-v1.ts / ui-block-preview-edit-v1.ts
// in packages/contracts/src/team-protocol/, semantics in
// packages/contracts/src/ui-blocks.ts):
//
//   - Auto-answer (#answerAutomatically, attention-registry.ts
//     :2639): surfaceUiBlock arms a timer for planStartAfterMs on
//     an acknowledge_request card; on expiry the host answers the
//     blocked tool call itself, as AUTOMATIC_RESPONDER
//     {privileged:true, automatic:true} (:237), with the answers
//     uiBlockAnswersFromResponse derives from {actionId}. The
//     persisted state then carries autoAnswer.done=true. The
//     producer side (arming the `at` timestamp on the block) is
//     turns/uiblocks.go (acknowledgeRequest); this consumer owns
//     the timer and the claim.
//   - Preview-edit (uiConfirmPreviewEdit, ui-blocks.ts:915 +
//     uiConfirmPreviewEditable :907): a confirm card with a
//     preview and an `edit_preview` action lets the user rewrite
//     the draft before sending. The edited text rides the answer
//     map under `_preview`; the host splits it off, validates it
//     (editable spec, exactly one non-blank value within
//     UiBlockPreviewLimit UTF-16 units), and — when it differs
//     from the card's preview — rewrites spec.preview on the
//     persisted block, recomputes the fallback questions and
//     hands `preview` to the blocked tool call result
//     (#resolvePersistedPrompt :3373). An edit equal to the
//     current preview is discarded; an invalid edit throws
//     uiBlockAnswerInvalid and leaves the pending prompt live
//     (respondToPrompt :1102); a skip carries no preview even
//     when an edit was staged (:1111).
//
// This lane is deliberately only the consumer: it registers every
// block the producer surfaces (UiBlockSurfaced, the seam in
// uiblocks.go), claims it exactly once — the first responder
// wins, a second peer (or a raced auto-answer) gets an honest
// conflict — validates the answer against the card spec
// (teamapi.ValidateUiBlockResponse + the preview split), delivers
// it through the injected transport seam, and freezes the
// answered/expired state through the injected store
// (UpdateMessageUiBlock: the Bun #resolvePersistedPrompt write).
//
// Honest boundaries, by design:
//
//   - The transport is a seam, not the ACP/MCP hold itself. The
//     coordinator adapts it to whichever hold owns the blocked
//     tool call (today: Driver.RespondToPrompt for ACP question
//     holds; the MCP bridge tool hold once the bridge offers the
//     ui tools — see the coordinator lines in
//     docs/lanes/uiblock_b.md). A transport error releases the
//     claim so the answer can be retried; a store error after a
//     successful delivery leaves the entry resolved (the agent
//     already has its answer — Bun logs prompt_persistence_failed
//     and does not roll back) and surfaces as the returned error
//     with Persisted=false on the result.
//   - Blocks carrying the vault/health/location/apiKey facets are
//     refused with ErrUiBlockBUnsupportedFacet and left pending:
//     saving vault items, running confirmed actions and
//     fulfilling health/location requests are their own lanes
//     (Bun #saveVaultAnswer/#saveApiKeyAnswer/#runConfirmedAction
//     in respondToPrompt are not ported here). Neither facet of
//     this lane ever produces those blocks (auto-answer is the
//     acknowledge confirm; preview-edit needs a confirm preview),
//     so refusing cannot strand a card this consumer owns.
//   - The card text rewrite on a preview edit recomputes the
//     fallback questions (teamapi.UiBlockQuestionPromptText, the
//     unresolved form). The resolved-answer text
//     (prompts.ts questionPromptText with a resolution) is not
//     ported in teamapi yet; when no edit applies the stored text
//     is kept untouched (nil), exactly like the channels2
//     read-modify-write precedent.
//   - An `edit_preview` action is never a final answer here: it
//     opens the editor in the client (UiConfirmBlock). An answer
//     naming it is invalid, not answered.
//   - Privileged actions (danger style, confirm-gated, or the
//     primary action of a danger confirm — teamapi
//     UiBlockActionIsPrivileged) refuse unprivileged manual
//     answers (Bun uiBlockAnswer), leaving the card pending for a
//     privileged responder. Automatic answers are privileged by
//     definition (Bun AUTOMATIC_RESPONDER).
//
// State lives in memory (one entry per surfaced request, plus a
// tombstone per resolved request so a late second answer reports
// claimed instead of unknown — bounded by Forget/Close).
// Persistence of the frozen block is the injected store's job
// (*teamapi.SQLStore satisfies UiBlockAnswerStore); a nil store
// means the caller opted out of freezing and the git-visible
// state is only the in-memory entry.
//
// Neither facet is announced by this lane: ui-block-auto-answer-v1
// and ui-block-preview-edit-v1 flip only when the coordinator
// wires the transport to a real hold (see the lane report). The
// read-side projection of the auto-answer facet already exists
// (teamapi.AddUiBlockAutoAnswers); only the claim + timer were
// missing.

// Sentinel errors of the answer consumer. They wrap as plain
// errors (errors.Is); the coordinator's route layer maps them to
// the Bun shapes (promptInactive / uiBlockAnswerInvalid /
// forbidden) at the seam it owns.
var (
	// ErrUiBlockBNotPending names no registered card: unknown
	// request id, or a card that was forgotten.
	ErrUiBlockBNotPending = errors.New("turns: ui-block answer: no pending card for request")
	// ErrUiBlockBClaimed is the single-consumption conflict: the
	// card is claimed in flight by a responder, or already
	// resolved (answered, skipped or expired). Bun answers a
	// second respond with promptInactive; the first responder
	// (user peer or the auto-answer timer) always wins.
	ErrUiBlockBClaimed = errors.New("turns: ui-block answer: card already claimed or resolved")
	// ErrUiBlockBInvalidAnswer is a contract violation in the
	// answer itself (unknown question, unknown option label,
	// invalid preview edit, response the spec rejects). The card
	// stays pending — Bun throws uiBlockAnswerInvalid before
	// consuming the prompt.
	ErrUiBlockBInvalidAnswer = errors.New("turns: ui-block answer: invalid answer")
	// ErrUiBlockBForbidden is an unprivileged manual answer to a
	// privileged action (Bun uiBlockActionNotAllowed). The card
	// stays pending.
	ErrUiBlockBForbidden = errors.New("turns: ui-block answer: action not allowed for this responder")
	// ErrUiBlockBNoAutoAnswer fires when the auto-answer timer (or
	// a direct AutoAnswer call) names a card with no pending
	// autoAnswer scheduled.
	ErrUiBlockBNoAutoAnswer = errors.New("turns: ui-block answer: card has no pending auto-answer")
	// ErrUiBlockBUnsupportedFacet refuses vault/health/location/
	// apiKey blocks: their answer side effects belong to other
	// lanes and this consumer never half-answers them.
	ErrUiBlockBUnsupportedFacet = errors.New("turns: ui-block answer: facet answered by another lane")
	// ErrUiBlockBClosed is any use after Close.
	ErrUiBlockBClosed = errors.New("turns: ui-block answer: consumer closed")
)

// UiBlockAnswerTransport is the delivery seam to the blocked tool
// call's hold. The coordinator adapts it to the real hold (ACP
// RespondToPrompt today, the MCP bridge hold tomorrow): answers
// is the validated answer map with the `_preview` key already
// split off; preview, when non-nil, is the user-edited preview
// that differs from the card's (the Bun result's preview field).
// A nil preview means no edit applied (unchanged or discarded).
// An empty answers map is a skip.
type UiBlockAnswerTransport interface {
	Answer(ctx context.Context, requestID string, answers map[string][]string, preview *string) error
}

// UiBlockExpireTransport is the optional expiry seam: when the
// transport implements it, Expire delivers through it; otherwise
// expiry only freezes the persisted state (the ACP hold is then
// released by the turn-end CancelAllPending path, and the
// coordinator's MCP hold must release on its own turn end).
type UiBlockExpireTransport interface {
	Expire(ctx context.Context, requestID string) error
}

// UiBlockAnswerStore is the freeze seam: *teamapi.SQLStore
// satisfies it (UpdateMessageUiBlock, the #resolvePersistedPrompt
// write). A nil block text keeps the stored card text.
type UiBlockAnswerStore interface {
	UpdateMessageUiBlock(ctx context.Context, threadID, messageID string, block *teamapi.ConversationUiBlock, text *string) error
}

// UiBlockBTimer is the stoppable handle AfterFunc returns.
type UiBlockBTimer interface {
	Stop() bool
}

type uiblockBAfterFuncTimer struct{ t *time.Timer }

func (u uiblockBAfterFuncTimer) Stop() bool { return u.t.Stop() }

// UiBlockAnswerConsumerOptions builds a UiBlockAnswerConsumer.
// Transport is the delivery seam (nil drops deliveries — the
// claim still resolves the entry and freezes state; the caller
// opted out of answering the agent and must say so honestly).
// Now and AfterFunc are the test seams for the clock and the
// auto-answer timer; Logf receives timer-fire failures (a lost
// auto-answer must never fail a turn goroutine silently).
type UiBlockAnswerConsumerOptions struct {
	Transport UiBlockAnswerTransport
	Store     UiBlockAnswerStore
	Now       func() time.Time
	AfterFunc func(d time.Duration, f func()) UiBlockBTimer
	Logf      func(format string, args ...any)
}

// UiBlockBAnswerRequest is one manual answer: the card's request
// id (the producer's ToolCallID), the responding peer (claim
// identity + respondedBy stamp; empty = local responder), the
// privilege flag the coordinator derives from the peer session,
// and the answer map exactly as the prompts/respond route
// delivers it (labels, plus `_preview` when the user edited).
type UiBlockBAnswerRequest struct {
	RequestID  string
	PeerID     string
	PeerName   string
	Privileged bool
	Answers    map[string][]string
}

// UiBlockBAnswerResult is one resolved card. Status is answered,
// closed (skip) or expired. Preview is the applied edit (nil when
// unchanged, discarded, or skipped). Persisted reports whether
// the frozen block reached the store (false with a nil store, or
// when the store write failed after delivery — then Err is
// non-nil and the entry is still resolved).
type UiBlockBAnswerResult struct {
	RequestID string
	MessageID string
	BlockID   string
	Status    string
	Automatic bool
	Preview   *string
	Answers   map[string][]string
	Persisted bool
}

// uiblockBEntry is one registered card.
type uiblockBEntry struct {
	surfaced  UiBlockSurfaced
	messageID string
	claimed   bool
	claimedBy string
	resolved  bool
	timer     UiBlockBTimer
}

// UiBlockAnswerConsumer registers surfaced blocks and resolves
// them exactly once (manual answer, auto-answer timer, or
// expiry). Safe for concurrent use.
type UiBlockAnswerConsumer struct {
	transport UiBlockAnswerTransport
	store     UiBlockAnswerStore
	now       func() time.Time
	afterFunc func(time.Duration, func()) UiBlockBTimer
	logf      func(format string, args ...any)

	mu      sync.Mutex
	pending map[string]*uiblockBEntry
	closed  bool
}

// NewUiBlockAnswerConsumer builds the consumer.
func NewUiBlockAnswerConsumer(opts UiBlockAnswerConsumerOptions) *UiBlockAnswerConsumer {
	c := &UiBlockAnswerConsumer{
		transport: opts.Transport,
		store:     opts.Store,
		now:       opts.Now,
		afterFunc: opts.AfterFunc,
		logf:      opts.Logf,
		pending:   map[string]*uiblockBEntry{},
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.afterFunc == nil {
		c.afterFunc = func(d time.Duration, f func()) UiBlockBTimer {
			return uiblockBAfterFuncTimer{t: time.AfterFunc(d, f)}
		}
	}
	return c
}

func (c *UiBlockAnswerConsumer) log(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
	}
}

// ChainUiBlockSinks composes sinks in order (the coordinator
// chains the persistent sink and this consumer's Observe).
func ChainUiBlockSinks(sinks ...UiBlockSink) UiBlockSink {
	return func(s UiBlockSurfaced) {
		for _, sink := range sinks {
			if sink != nil {
				sink(s)
			}
		}
	}
}

// Sink returns the UiBlockSink form of Observe, for chaining
// beside the persistent sink at producer construction.
func (c *UiBlockAnswerConsumer) Sink() UiBlockSink {
	return func(s UiBlockSurfaced) {
		if c != nil {
			c.Observe(s)
		}
	}
}

// Observe registers one surfaced block as pending and, when the
// block carries a scheduled autoAnswer, arms its timer. It is
// idempotent: a duplicate surfacing of the same request (producer
// retry — uiblocks_ext's existing-message check) or a request
// that already resolved never re-registers or re-arms. Blocks
// that arrive already resolved (answered/closed/expired) are not
// registered. A nil consumer or closed consumer drops the block.
func (c *UiBlockAnswerConsumer) Observe(s UiBlockSurfaced) {
	if c == nil {
		return
	}
	requestID := s.ToolCallID
	if requestID == "" {
		requestID = s.Block.BlockID
	}
	if requestID == "" || s.Block.State.Status != teamapi.UiBlockStatusPending {
		return
	}
	messageID := teamapi.QuestionPromptMessageID(s.TurnID, requestID)
	// Keep the block-id fallback message id consistent with the
	// persist sink only when ToolCallID is empty (its
	// QuestionPromptMessageID(s.TurnID, requestID) uses the same
	// fallback); a producer surfacing with a tool-call id uses
	// that id everywhere.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if _, exists := c.pending[requestID]; exists {
		return
	}
	entry := &uiblockBEntry{surfaced: s, messageID: messageID}
	c.pending[requestID] = entry
	c.armAutoLocked(entry, requestID)
}

// armAutoLocked arms the auto-answer timer for entry when its
// block carries a not-yet-done autoAnswer. Caller holds c.mu.
func (c *UiBlockAnswerConsumer) armAutoLocked(entry *uiblockBEntry, requestID string) {
	auto := entry.surfaced.Block.State.AutoAnswer
	if auto == nil || (auto.Done != nil && *auto.Done) {
		return
	}
	at, ok := uiBlockParseTime(auto.At)
	if !ok {
		c.log("turns: ui-block auto-answer unparseable at=%q request=%s", auto.At, requestID)
		return
	}
	delay := at.Sub(c.now())
	if delay < 0 {
		delay = 0
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	entry.timer = c.afterFunc(delay, func() {
		// The timer callback has no request context: the answer
		// must outlive the surfacing call (the producer sink
		// precedent). Failures are logged, never propagated.
		if _, err := c.AutoAnswer(context.Background(), requestID); err != nil {
			c.log("turns: ui-block auto-answer request=%s: %v", requestID, err)
		}
	})
}

// Pending returns a snapshot copy of the registered block for
// requestID (pending or claimed), and whether it exists.
func (c *UiBlockAnswerConsumer) Pending(requestID string) (UiBlockSurfaced, bool) {
	if c == nil {
		return UiBlockSurfaced{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.pending[requestID]
	if !ok || entry.resolved {
		return UiBlockSurfaced{}, false
	}
	return entry.surfaced, true
}

// Forget drops a resolved tombstone (or a pending entry, whose
// timer stops). The coordinator calls it when the turn's
// bookkeeping no longer needs the claim answer; forgetting a
// pending card abandons it (its hold is the transport's
// turn-end business).
func (c *UiBlockAnswerConsumer) Forget(requestID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.pending[requestID]; ok {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(c.pending, requestID)
	}
}

// Close stops every timer and refuses new registrations and
// answers. In-flight claims are left to their callers (their
// contexts still govern); the coordinator calls Close at driver
// shutdown after expiring or abandoning what it owns.
func (c *UiBlockAnswerConsumer) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, entry := range c.pending {
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
	}
}

// snapshot returns the immutable view every resolve path works
// from. State checks that reject without touching the entry are
// decided here (unknown, resolved, claimed, closed); the atomic
// claim happens later in claim().
func (c *UiBlockAnswerConsumer) snapshot(requestID string) (*uiblockBEntry, error) {
	if c == nil {
		return nil, ErrUiBlockBClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrUiBlockBClosed
	}
	entry, ok := c.pending[requestID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUiBlockBNotPending, requestID)
	}
	if entry.resolved || entry.claimed {
		return nil, fmt.Errorf("%w: %s", ErrUiBlockBClaimed, requestID)
	}
	return entry, nil
}

// claim atomically marks entry claimed by peerID. The boolean
// reports whether this caller won; a lost claim (raced responder
// or timer) means the entry moved on and the caller must stop
// without touching transport or store.
func (c *UiBlockAnswerConsumer) claim(entry *uiblockBEntry, peerID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || entry.resolved || entry.claimed {
		return false
	}
	entry.claimed = true
	entry.claimedBy = peerID
	return true
}

// release undoes a claim whose delivery failed before anything
// reached the agent, re-arming the auto-answer timer when the
// card still carries one (a failed manual attempt must not eat
// the scheduled automatic answer, and vice versa).
func (c *UiBlockAnswerConsumer) release(entry *uiblockBEntry, requestID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.resolved {
		return
	}
	entry.claimed = false
	entry.claimedBy = ""
	if !c.closed {
		c.armAutoLocked(entry, requestID)
	}
}

// finish stops the timer and tombstones the entry.
func (c *UiBlockAnswerConsumer) finish(entry *uiblockBEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.resolved = true
	entry.claimed = false
}

// unsupportedFacet reports the still-unanswered facet markers.
func unsupportedFacet(block *teamapi.ConversationUiBlock) bool {
	return block.Vault != nil || block.Health != nil || block.Location || block.APIKey
}

// cloneBlock copies block for mutation of spec preview / state.
// Only the confirm variant is ever mutated (preview edit); the
// copy is deep enough that the registered snapshot never changes
// under a concurrent validator.
func cloneBlock(block teamapi.ConversationUiBlock) teamapi.ConversationUiBlock {
	out := block
	if block.Spec.Confirm != nil {
		confirm := *block.Spec.Confirm
		if block.Spec.Confirm.Preview != nil {
			preview := *block.Spec.Confirm.Preview
			confirm.Preview = &preview
		}
		confirm.Actions = append([]teamapi.UiAction(nil), block.Spec.Confirm.Actions...)
		confirm.Fields = append([]teamapi.UiConfirmField(nil), block.Spec.Confirm.Fields...)
		out.Spec.Confirm = &confirm
	}
	if block.State.AutoAnswer != nil {
		auto := *block.State.AutoAnswer
		if block.State.AutoAnswer.Done != nil {
			done := *block.State.AutoAnswer.Done
			auto.Done = &done
		}
		out.State.AutoAnswer = &auto
	}
	return out
}

// Answer resolves one pending card from a manual (peer) answer.
// Validation order mirrors Bun respondToPrompt: preview split
// first (invalid edit rejects even a skip), then the response
// built from the remaining answers and validated against the
// spec, then the privilege gate on the chosen action. Any of
// those failures leaves the card pending and transport/store
// untouched. An empty answer map (after the split) is a skip:
// status closed, preview discarded.
func (c *UiBlockAnswerConsumer) Answer(ctx context.Context, req UiBlockBAnswerRequest) (UiBlockBAnswerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry, err := c.snapshot(req.RequestID)
	if err != nil {
		return UiBlockBAnswerResult{}, err
	}
	surfaced := entry.surfaced
	if unsupportedFacet(&surfaced.Block) {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBUnsupportedFacet, req.RequestID)
	}
	spec := surfaced.Block.Spec
	answers := req.Answers
	if answers == nil {
		answers = map[string][]string{}
	}
	rest, editedPreview, ok := teamapi.UiConfirmPreviewEdit(&spec, answers)
	if !ok {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBInvalidAnswer, req.RequestID)
	}
	if len(rest) == 0 {
		// Skip (Bun: no uiBlockResponse → status closed, and the
		// staged edit preview is dropped with it).
		final := cloneBlock(surfaced.Block)
		final.State = teamapi.UiBlockState{Status: teamapi.UiBlockStatusClosed}
		c.stampResponder(&final.State, req)
		return c.deliver(ctx, entry, uiblockBDelivery{
			status:    teamapi.UiBlockStatusClosed,
			answers:   rest,
			block:     final,
			automatic: false,
		})
	}
	response, verr := uiblockBResponseFromAnswers(&spec, rest)
	if verr != nil {
		return UiBlockBAnswerResult{}, verr
	}
	if response.ActionID == teamapi.UiConfirmEditActionID {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s: edit_preview opens the editor, it is not an answer", ErrUiBlockBInvalidAnswer, req.RequestID)
	}
	if !req.Privileged && teamapi.UiBlockActionIsPrivileged(&spec, response.ActionID) {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: action %s", ErrUiBlockBForbidden, response.ActionID)
	}
	final := cloneBlock(surfaced.Block)
	text := c.applyPreview(&final, editedPreview)
	state := teamapi.UiBlockState{Status: teamapi.UiBlockStatusAnswered, Response: response}
	if outcome := uiblockBOutcomeText(&spec, response); outcome != "" {
		state.Outcome = &outcome
	}
	c.stampResponder(&state, req)
	final.State = state
	return c.deliver(ctx, entry, uiblockBDelivery{
		status:    teamapi.UiBlockStatusAnswered,
		answers:   rest,
		preview:   editedPreview,
		block:     final,
		text:      text,
		automatic: false,
		peerID:    req.PeerID,
	})
}

// AutoAnswer resolves one pending card from its scheduled
// autoAnswer: the Bun #answerAutomatically path. The chosen
// action answers as the privileged automatic responder; the
// frozen state carries autoAnswer.done=true. A card without a
// pending autoAnswer answers ErrUiBlockBNoAutoAnswer.
func (c *UiBlockAnswerConsumer) AutoAnswer(ctx context.Context, requestID string) (UiBlockBAnswerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry, err := c.snapshot(requestID)
	if err != nil {
		return UiBlockBAnswerResult{}, err
	}
	surfaced := entry.surfaced
	if unsupportedFacet(&surfaced.Block) {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBUnsupportedFacet, requestID)
	}
	auto := surfaced.Block.State.AutoAnswer
	if auto == nil || (auto.Done != nil && *auto.Done) {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBNoAutoAnswer, requestID)
	}
	spec := surfaced.Block.Spec
	response := &teamapi.UiBlockResponse{ActionID: auto.ActionID}
	decoded, ok := uiblockBDecodeAny(response)
	if !ok {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBInvalidAnswer, requestID)
	}
	validated, ok := teamapi.ValidateUiBlockResponse(&spec, decoded)
	if !ok {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s: auto action %s not valid for spec", ErrUiBlockBInvalidAnswer, requestID, auto.ActionID)
	}
	answers, ok := uiblockBAnswersFromResponse(&spec, validated)
	if !ok {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBInvalidAnswer, requestID)
	}
	final := cloneBlock(surfaced.Block)
	state := teamapi.UiBlockState{Status: teamapi.UiBlockStatusAnswered, Response: validated}
	if outcome := uiblockBOutcomeText(&spec, validated); outcome != "" {
		state.Outcome = &outcome
	}
	done := true
	autoCopy := *auto
	autoCopy.Done = &done
	state.AutoAnswer = &autoCopy
	nowISO := uiBlockISO(c.now())
	state.RespondedAt = &nowISO
	final.State = state
	return c.deliver(ctx, entry, uiblockBDelivery{
		status:    teamapi.UiBlockStatusAnswered,
		answers:   answers,
		block:     final,
		automatic: true,
	})
}

// Expire resolves one pending card as expired (Bun #closePrompt
// with an expired resolution): the state freezes as
// {status:"expired"}, the timer stops, and the transport's
// optional Expire seam fires when implemented. Unknown or
// already-resolved requests answer the same honest errors as
// Answer.
func (c *UiBlockAnswerConsumer) Expire(ctx context.Context, requestID string) (UiBlockBAnswerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry, err := c.snapshot(requestID)
	if err != nil {
		return UiBlockBAnswerResult{}, err
	}
	final := cloneBlock(entry.surfaced.Block)
	final.State = teamapi.UiBlockState{Status: teamapi.UiBlockStatusExpired}
	return c.deliver(ctx, entry, uiblockBDelivery{
		status:    teamapi.UiBlockStatusExpired,
		answers:   map[string][]string{},
		block:     final,
		automatic: false,
		expire:    true,
	})
}

// ExpireAll expires every still-pending card (turn-end cleanup).
// Returns how many were resolved.
func (c *UiBlockAnswerConsumer) ExpireAll(ctx context.Context) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	ids := make([]string, 0, len(c.pending))
	for id, entry := range c.pending {
		if !entry.resolved && !entry.claimed {
			ids = append(ids, id)
		}
	}
	c.mu.Unlock()
	n := 0
	for _, id := range ids {
		if _, err := c.Expire(ctx, id); err == nil {
			n++
		} else {
			c.log("turns: ui-block expire-all request=%s: %v", id, err)
		}
	}
	return n
}

// stampResponder fills respondedBy/respondedAt on a manual
// answered or closed state, mirroring answeredUiBlockState: the
// automatic responder carries no sender (AutoAnswer stamps only
// respondedAt), and a manual answer carries no autoAnswer
// fragment either (the fresh state the caller built has none —
// the timer stops at claim).
func (c *UiBlockAnswerConsumer) stampResponder(state *teamapi.UiBlockState, req UiBlockBAnswerRequest) {
	if req.PeerID != "" {
		state.RespondedBy = &teamapi.ConversationUiBlockSender{ID: req.PeerID, Name: req.PeerName}
	}
	nowISO := uiBlockISO(c.now())
	state.RespondedAt = &nowISO
}

type uiblockBDelivery struct {
	status    string
	answers   map[string][]string
	preview   *string
	block     teamapi.ConversationUiBlock
	text      *string
	automatic bool
	peerID    string
	expire    bool
}

// deliver claims the entry, delivers through the transport, then
// freezes through the store. Claim loss (a raced responder took
// it between validation and here) is ErrUiBlockBClaimed with
// nothing delivered. Transport failure releases the claim (the
// card stays answerable). Store failure after delivery resolves
// the entry anyway — the agent has its answer — and returns the
// result with Persisted=false plus the wrapped store error.
func (c *UiBlockAnswerConsumer) deliver(ctx context.Context, entry *uiblockBEntry, d uiblockBDelivery) (UiBlockBAnswerResult, error) {
	result := UiBlockBAnswerResult{
		RequestID: entry.surfaced.ToolCallID,
		MessageID: entry.messageID,
		BlockID:   entry.surfaced.Block.BlockID,
		Status:    d.status,
		Automatic: d.automatic,
		Answers:   copyAnswers(d.answers),
	}
	if result.RequestID == "" {
		result.RequestID = entry.surfaced.Block.BlockID
	}
	if d.preview != nil {
		preview := *d.preview
		result.Preview = &preview
	}
	// The frozen block must normalize before anything is
	// delivered: a block the contract layer rejects can never be
	// shown answered honestly (and the store would refuse it).
	if _, ok := teamapi.NormalizeConversationUiBlockValue(d.block); !ok {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: frozen block invalid", ErrUiBlockBInvalidAnswer)
	}
	if !c.claim(entry, d.peerID) {
		return UiBlockBAnswerResult{}, fmt.Errorf("%w: %s", ErrUiBlockBClaimed, result.RequestID)
	}
	if err := c.sendDelivery(ctx, result.RequestID, d); err != nil {
		c.release(entry, result.RequestID)
		return UiBlockBAnswerResult{}, err
	}
	c.finish(entry)
	if c.store == nil {
		return result, nil
	}
	block := d.block
	if err := c.store.UpdateMessageUiBlock(ctx, entry.surfaced.ThreadID, entry.messageID, &block, d.text); err != nil {
		c.log("turns: ui-block freeze request=%s message=%s: %v", result.RequestID, entry.messageID, err)
		return result, fmt.Errorf("turns: ui-block freeze: %w", err)
	}
	result.Persisted = true
	return result, nil
}

func (c *UiBlockAnswerConsumer) sendDelivery(ctx context.Context, requestID string, d uiblockBDelivery) error {
	preview := d.preview
	if d.expire {
		if exp, ok := c.transport.(UiBlockExpireTransport); ok && exp != nil {
			return exp.Expire(ctx, requestID)
		}
		if c.transport == nil {
			return nil
		}
		// No expire seam: deliver the empty (skip-shaped) answer
		// so ACP-side holds release instead of hanging. The
		// coordinator's MCP hold reads the same empty map as a
		// skip; the frozen block still says expired.
		return c.transport.Answer(ctx, requestID, map[string][]string{}, nil)
	}
	if c.transport == nil {
		c.log("turns: ui-block answer without transport request=%s status=%s", requestID, d.status)
		return nil
	}
	return c.transport.Answer(ctx, requestID, copyAnswers(d.answers), preview)
}

// applyPreview rewrites the confirm preview on final when an
// edited preview applies and returns the card text to persist
// (the recomputed fallback questions, unresolved form). It
// returns nil when no edit applies — the stored text is kept.
func (c *UiBlockAnswerConsumer) applyPreview(final *teamapi.ConversationUiBlock, edited *string) *string {
	if edited == nil || final.Spec.Confirm == nil {
		return nil
	}
	confirm := *final.Spec.Confirm
	preview := *edited
	confirm.Preview = &preview
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeConfirm, Confirm: &confirm}
	normalized, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok || normalized.Confirm == nil {
		return nil
	}
	final.Spec = *normalized
	questions := teamapi.UiBlockFallbackQuestions(normalized)
	if len(questions) == 0 {
		return nil
	}
	text := teamapi.UiBlockQuestionPromptText(questions)
	return &text
}

func copyAnswers(answers map[string][]string) map[string][]string {
	if answers == nil {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(answers))
	for key, values := range answers {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func uiblockBDecodeAny(value any) (any, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

// uiblockBResponseFromAnswers builds the structured response an
// answer map carries (the inverse of Bun's
// uiBlockAnswersFromResponse) and validates it against the spec
// through the contract layer. Answers are labels (the wire
// prompt-answer shape); an answer naming an option id directly
// is accepted too. Unknown questions, unknown labels, or a
// response the spec rejects are invalid answers.
func uiblockBResponseFromAnswers(spec *teamapi.UiBlockSpec, answers map[string][]string) (*teamapi.UiBlockResponse, error) {
	questions := teamapi.UiBlockFallbackQuestions(spec)
	allowed := make(map[string]bool, len(questions))
	for _, q := range questions {
		allowed[q.ID] = true
	}
	for key := range answers {
		if !allowed[key] {
			return nil, fmt.Errorf("%w: unknown question %s", ErrUiBlockBInvalidAnswer, key)
		}
	}
	var response *teamapi.UiBlockResponse
	switch spec.Type {
	case teamapi.UiBlockTypeConfirm:
		labels := answers[teamapi.UiConfirmActionQuestionID]
		if len(labels) != 1 {
			return nil, fmt.Errorf("%w: action answer must name exactly one action", ErrUiBlockBInvalidAnswer)
		}
		actionID, ok := findActionID(spec, labels[0])
		if !ok {
			return nil, fmt.Errorf("%w: unknown action label %q", ErrUiBlockBInvalidAnswer, labels[0])
		}
		values := map[string]teamapi.UiBlockValue{}
		for _, field := range spec.Confirm.Fields {
			if field.Select == nil {
				continue
			}
			chosen, present := answers[*field.Select]
			if !present {
				continue
			}
			if len(chosen) != 1 {
				return nil, fmt.Errorf("%w: select %s must carry one value", ErrUiBlockBInvalidAnswer, *field.Select)
			}
			values[*field.Select] = chosen[0]
		}
		response = &teamapi.UiBlockResponse{ActionID: actionID, Values: values}
	case teamapi.UiBlockTypeQuickReplies:
		labels := answers[teamapi.UiQuickRepliesQuestionID]
		if len(labels) != 1 || spec.QuickReplies == nil {
			return nil, fmt.Errorf("%w: reply answer must name exactly one option", ErrUiBlockBInvalidAnswer)
		}
		id, ok := findOptionID(spec.QuickReplies.Options, labels[0])
		if !ok {
			return nil, fmt.Errorf("%w: unknown reply label %q", ErrUiBlockBInvalidAnswer, labels[0])
		}
		response = &teamapi.UiBlockResponse{ActionID: id}
	case teamapi.UiBlockTypeChoice:
		if spec.Choice == nil {
			return nil, fmt.Errorf("%w: choice spec missing", ErrUiBlockBInvalidAnswer)
		}
		multiple := spec.Choice.Multiple != nil && *spec.Choice.Multiple
		raw := answers[teamapi.UiChoiceQuestionID]
		var labels []string
		if multiple && len(raw) == 1 {
			// Bun's multi answers ride one "\n"-joined string.
			labels = strings.Split(raw[0], "\n")
		} else {
			labels = raw
		}
		if !multiple && len(labels) != 1 {
			return nil, fmt.Errorf("%w: choice answer must name exactly one option", ErrUiBlockBInvalidAnswer)
		}
		if multiple && len(labels) == 0 {
			return nil, fmt.Errorf("%w: choice answer must name at least one option", ErrUiBlockBInvalidAnswer)
		}
		ids := make([]string, 0, len(labels))
		for _, label := range labels {
			id, ok := findChoiceID(spec.Choice.Options, label)
			if !ok {
				return nil, fmt.Errorf("%w: unknown choice label %q", ErrUiBlockBInvalidAnswer, label)
			}
			ids = append(ids, id)
		}
		response = &teamapi.UiBlockResponse{
			ActionID: teamapi.UiBlockSubmitActionID,
			Values:   map[string]teamapi.UiBlockValue{teamapi.UiChoiceValuesKey: ids},
		}
	case teamapi.UiBlockTypeForm:
		if spec.Form == nil {
			return nil, fmt.Errorf("%w: form spec missing", ErrUiBlockBInvalidAnswer)
		}
		values := map[string]teamapi.UiBlockValue{}
		for _, field := range spec.Form.Fields {
			chosen, present := answers[field.ID]
			if !present {
				continue
			}
			if len(chosen) != 1 {
				return nil, fmt.Errorf("%w: field %s must carry one value", ErrUiBlockBInvalidAnswer, field.ID)
			}
			values[field.ID] = chosen[0]
		}
		response = &teamapi.UiBlockResponse{ActionID: teamapi.UiBlockSubmitActionID, Values: values}
	default:
		return nil, fmt.Errorf("%w: unknown spec type %s", ErrUiBlockBInvalidAnswer, spec.Type)
	}
	decoded, ok := uiblockBDecodeAny(response)
	if !ok {
		return nil, fmt.Errorf("%w: response encode failed", ErrUiBlockBInvalidAnswer)
	}
	validated, ok := teamapi.ValidateUiBlockResponse(spec, decoded)
	if !ok {
		return nil, fmt.Errorf("%w: response rejected by spec", ErrUiBlockBInvalidAnswer)
	}
	return validated, nil
}

func findActionID(spec *teamapi.UiBlockSpec, label string) (string, bool) {
	if spec.Confirm == nil {
		return "", false
	}
	for _, action := range spec.Confirm.Actions {
		if action.Label == label || action.ID == label {
			return action.ID, true
		}
	}
	return "", false
}

func findOptionID(options []teamapi.UiOption, label string) (string, bool) {
	for _, option := range options {
		if option.Label == label || option.ID == label {
			return option.ID, true
		}
	}
	return "", false
}

func findChoiceID(options []teamapi.UiChoiceOption, label string) (string, bool) {
	for _, option := range options {
		if option.Label == label || option.ID == label {
			return option.ID, true
		}
	}
	return "", false
}

// uiblockBAnswersFromResponse mirrors uiBlockAnswersFromResponse
// (ui-blocks.ts:937) for the shapes an automatic answer can
// carry. The text-action branch answers the first fallback
// question; confirm answers the action label plus its values.
func uiblockBAnswersFromResponse(spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse) (map[string][]string, bool) {
	if response.ActionID == teamapi.UiBlockTextActionID {
		questions := teamapi.UiBlockFallbackQuestions(spec)
		if len(questions) == 0 {
			return map[string][]string{}, true
		}
		text := ""
		if response.Text != nil {
			text = *response.Text
		}
		return map[string][]string{questions[0].ID: {text}}, true
	}
	switch spec.Type {
	case teamapi.UiBlockTypeConfirm:
		if spec.Confirm == nil {
			return nil, false
		}
		label := response.ActionID
		for _, action := range spec.Confirm.Actions {
			if action.ID == response.ActionID {
				label = action.Label
				break
			}
		}
		out := map[string][]string{teamapi.UiConfirmActionQuestionID: {label}}
		for key, value := range response.Values {
			out[key] = []string{fmt.Sprint(value)}
		}
		return out, true
	case teamapi.UiBlockTypeQuickReplies:
		if spec.QuickReplies == nil {
			return nil, false
		}
		label := response.ActionID
		for _, option := range spec.QuickReplies.Options {
			if option.ID == response.ActionID {
				label = option.Label
				break
			}
		}
		return map[string][]string{teamapi.UiQuickRepliesQuestionID: {label}}, true
	case teamapi.UiBlockTypeChoice:
		if spec.Choice == nil {
			return nil, false
		}
		multiple := spec.Choice.Multiple != nil && *spec.Choice.Multiple
		selected, _ := response.Values[teamapi.UiChoiceValuesKey].([]any)
		labels := make([]string, 0, len(selected))
		for _, raw := range selected {
			id, _ := raw.(string)
			label := id
			for _, option := range spec.Choice.Options {
				if option.ID == id {
					label = option.Label
					break
				}
			}
			labels = append(labels, label)
		}
		if multiple {
			return map[string][]string{teamapi.UiChoiceQuestionID: {strings.Join(labels, "\n")}}, true
		}
		return map[string][]string{teamapi.UiChoiceQuestionID: labels}, true
	case teamapi.UiBlockTypeForm:
		out := map[string][]string{}
		for key, value := range response.Values {
			out[key] = []string{fmt.Sprint(value)}
		}
		return out, true
	}
	return nil, false
}

// uiblockBOutcomeText mirrors uiBlockOutcomeText (ui-blocks.ts:
// 973), clipped to UiBlockOutcomeLimit UTF-16 units.
func uiblockBOutcomeText(spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse) string {
	if response.ActionID == teamapi.UiBlockTextActionID {
		text := ""
		if response.Text != nil {
			text = *response.Text
		}
		return uiBlockTruncateUTF16(text, teamapi.UiBlockOutcomeLimit)
	}
	var text string
	switch spec.Type {
	case teamapi.UiBlockTypeQuickReplies:
		text = response.ActionID
		if spec.QuickReplies != nil {
			for _, option := range spec.QuickReplies.Options {
				if option.ID == response.ActionID {
					text = option.Label
					break
				}
			}
		}
	case teamapi.UiBlockTypeChoice:
		text = response.ActionID
		if spec.Choice != nil {
			if selected, ok := response.Values[teamapi.UiChoiceValuesKey].([]any); ok {
				labels := make([]string, 0, len(selected))
				for _, raw := range selected {
					id, _ := raw.(string)
					label := id
					for _, option := range spec.Choice.Options {
						if option.ID == id {
							label = option.Label
							break
						}
					}
					labels = append(labels, label)
				}
				text = strings.Join(labels, ", ")
			}
		}
	case teamapi.UiBlockTypeForm:
		if spec.Form != nil {
			parts := []string{}
			for _, field := range spec.Form.Fields {
				if teamapi.IsSecretFormField(field) {
					continue
				}
				value, present := response.Values[field.ID]
				if !present {
					continue
				}
				textValue := fmt.Sprint(value)
				if textValue == "" {
					continue
				}
				label := field.ID
				if field.Label != nil && *field.Label != "" {
					label = *field.Label
				}
				parts = append(parts, label+": "+textValue)
			}
			text = strings.Join(parts, ", ")
		}
	case teamapi.UiBlockTypeConfirm:
		label := response.ActionID
		if spec.Confirm != nil {
			for _, action := range spec.Confirm.Actions {
				if action.ID == response.ActionID {
					label = action.Label
					break
				}
			}
		}
		keys := make([]string, 0, len(response.Values))
		for key := range response.Values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		details := make([]string, 0, len(keys))
		for _, key := range keys {
			details = append(details, fmt.Sprint(response.Values[key]))
		}
		if joined := strings.Join(details, ", "); joined != "" {
			text = label + " · " + joined
		} else {
			text = label
		}
	default:
		text = response.ActionID
	}
	return uiBlockTruncateUTF16(text, teamapi.UiBlockOutcomeLimit)
}
