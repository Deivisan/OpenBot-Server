package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// UI block facet answer consumers (lane uiblock_a): the answer/state
// half of ui-block-vault-v1, ui-block-health-v1 and
// ui-block-location-v1 — the three sibling facets uiblocks2 left
// unannounced because "their answers go nowhere".
//
// What already exists and is reused unchanged:
//   - Derivation: UiBlockProducer (uiblocks.go) turns request_location
//     / read_health / write_health / request_vault_item tool calls
//     into pending blocks carrying Location=true, Health or
//     Vault{Kind}; it never answers the tool call.
//   - Persistence/projection: the persistent sink
//     (uiblocks_ext.go) writes the question_prompt row, and
//     teamapi.WithUiBlocksExt projects each facet onto the wire
//     only for a peer that claimed the matching capability
//     (ui-block-vault-v1.ts / ui-block-health-v1.ts /
//     ui-block-location-v1.ts collect/apply, depth 12 — ported in
//     teamapi/uiblocks_projection.go). Claim gating stays there:
//     the Bun producer surfaces the block regardless of claim and
//     claim only decides what rides the wire, so this consumer
//     records pendings for every surfaced facet block too.
//
// What this file adds is the Bun AttentionRegistry.respondToPrompt
// facet slice (attention-registry.ts:1087, pin 5221b9a222):
//
//	vault      #saveVaultAnswer: enteredVaultItem(values) ->
//	           addEntered -> vaultPromptResult saved/skipped;
//	           the resolved state freezes WITHOUT the response
//	           when nothing was saved (frozenResponse = null).
//	location   locationPromptResult (prompts.ts:711): a decodable
//	           SharedLocation answer -> shared + coordinates; any
//	           other non-empty text -> shared + place; empty ->
//	           declined. All three carry the LOCATION_USE next.
//	health     healthPromptResult (prompts.ts:903): read ->
//	           decodeHealthReadAnswer + healthReadData shaping
//	           (shared data/noData, or shared raw text when the
//	           answer does not decode); write ->
//	           decodeHealthWriteAnswer (saved/notSaved); empty ->
//	           declined. The decoders are ports of health.ts.
//
// plus the pending lifecycle around them: registration from the
// producer sink, the detach timer (Bun #scheduleDetach — vault
// blocks always detach; health/location only when the provider
// stops waiting, which this host cannot observe yet, so it is the
// DetachHealthLocation option), late answers after detach
// (vaultLateAnswerText / lateAnswerText), expiry
// (#expirePrompt -> uiBlockPromptResult{status:"expired"}, and
// #expireDetachedInChat when a new card surfaces in the same chat),
// and the preview-edit split (UiConfirmPreviewEdit) applied before
// any facet dispatch, exactly where uiConfirmPreviewEdit sits in
// respondToPrompt — for these form facets it is a validation no-op,
// but a stray _preview answer on a non-editable spec is invalid,
// as in Bun.
//
// Delivery seams (all injectable, coordinator wires the real ones):
//   - UiBlockAResponder receives the tool result for the blocked
//     tool call (the ACP/MCP sink owns the actual client.respond;
//     until the MCP bridge offers the ui tools and holds their
//     calls — uiblocks2 activation condition — the responder is
//     the only place this consumer can hand the answer to).
//   - UiBlockAResolvedSink receives every resolved/expired block
//     (answered/closed/expired state, vault.saved, edited preview)
//     for the coordinator to persist through
//     teamapi.SQLStore.UpdateMessageUiBlock — the store half of
//     Bun #resolvePersistedPrompt. The resolved text rewrite
//     (questionPromptText with a resolution) is the pending-answer
//     lane's; secrets never reach it from here because the block
//     is re-normalized (stored read) before the sink sees it.
//
// State lives in memory only (UiBlockAFacetConsumer): a restart
// loses the pendings, which matches the Bun behaviour of expiring
// prompts on client clear (#expirePrompt on clearPrompts) —
// recovered-at-start prompts are a Bun nicety this seam does not
// reproduce; the coordinator may rebuild pendings from stored
// question_prompt rows if that is ever needed.

// Facet capability names this consumer serves (teamapi consts).
const (
	UiBlockAFacetVault    = "vault"
	UiBlockAFacetHealth   = "health"
	UiBlockAFacetLocation = "location"
)

// UiBlockADetachAfterDefault is USER_ANSWER_LIMIT_MS (10 minutes):
// the Bun detach deadline for a held prompt.
const UiBlockADetachAfterDefault = 10 * time.Minute

// Facet answer errors. A failed vault save or an invalid answer
// leaves the pending registered (Bun: respondToPrompt throws
// before deleting the pending), so the user can retry the form.
var (
	ErrUiBlockAUnknownPending = errors.New("turns: ui block facet pending not found")
	ErrUiBlockAInvalidAnswer  = errors.New("turns: ui block answer is invalid")
	ErrUiBlockABusy           = errors.New("turns: ui block facet answer already in progress")
	ErrUiBlockANotPrivileged  = errors.New("turns: ui block action needs a privileged responder")
)

// UiBlockAResponder delivers one tool result to the blocked tool
// call. Text is the JSON payload of the Bun DynamicToolResult
// value; Success mirrors its success flag (false only for expired).
type UiBlockAResponder interface {
	RespondTool(requestID string, result UiBlockAToolResult)
}

// UiBlockAResponderFunc adapts a plain func to UiBlockAResponder.
type UiBlockAResponderFunc func(requestID string, result UiBlockAToolResult)

// RespondTool implements UiBlockAResponder.
func (f UiBlockAResponderFunc) RespondTool(requestID string, result UiBlockAToolResult) {
	if f != nil {
		f(requestID, result)
	}
}

// UiBlockAToolResult is one facet tool result.
type UiBlockAToolResult struct {
	Success bool
	Text    string
}

// UiBlockAResolved is one finished pending: the surfaced block as
// produced, the resolved block to persist (normalized, secrets
// stripped by the stored read), and the routing facts the
// coordinator needs (late answer text goes to the chat as the
// user's next message in Bun; here it rides along for the sink).
type UiBlockAResolved struct {
	Surfaced   UiBlockSurfaced
	Block      teamapi.ConversationUiBlock
	Facet      string
	Status     string // answered | closed | expired
	Preview    *string
	Saved      *teamapi.UiVaultSavedItem
	Late       bool
	LateText   string
	ToolResult UiBlockAToolResult
	Delivered  bool
}

// UiBlockAVaultEntered is one enteredVaultItem (Bun
// VaultEnteredItem): the form values mapped by kind. Password and
// number stay plaintext here — this struct is the seam to the
// vault saver and must never be logged.
type UiBlockAVaultEntered struct {
	Kind         string
	Website      string
	Username     string
	Notes        string
	Password     string
	Label        string
	NameOnCard   string
	ExpMonth     int
	ExpYear      int
	ExpiryRaw    string
	BillingIDSet bool
	Number       string
	SecurityCode string
	FullName     string
	Address      string
	Address2     string
	City         string
	Region       string
	PostalCode   string
	Country      string
	Phone        string
	Email        string
}

// UiBlockAVaultSaver is the Bun VaultItems.addEntered seam.
type UiBlockAVaultSaver interface {
	AddEntered(ctx context.Context, agentID string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error)
}

// UiBlockAVaultSaverFunc adapts a plain func to UiBlockAVaultSaver.
type UiBlockAVaultSaverFunc func(ctx context.Context, agentID string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error)

// AddEntered implements UiBlockAVaultSaver.
func (f UiBlockAVaultSaverFunc) AddEntered(ctx context.Context, agentID string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
	if f == nil {
		return teamapi.UiVaultSavedItem{}, errors.New("turns: no vault saver wired")
	}
	return f(ctx, agentID, item)
}

// UiBlockAProducer is the derivation seam: the real
// *UiBlockProducer in production, a fake in tests. Its sink must
// be the consumer's Sink() for Surface registration to happen
// (NewUiBlockProducer takes the sink at construction).
type UiBlockAProducer interface {
	ObserveToolCall(ctx context.Context, agentID, threadID, turnID string, obs ToolCallObservation) UiBlockOutcome
}

// UiBlockAResponderInfo mirrors Bun PromptResponder {privileged,
// automatic}: a missing info means a local privileged responder.
type UiBlockAResponderInfo struct {
	Privileged bool
	Automatic  bool
	HasInfo    bool
}

// UiBlockAFacetConsumerOptions builds a UiBlockAFacetConsumer.
// Every field is optional; nil seams degrade honestly (no saver:
// vault answers fail and the pending stays; no responder: tool
// results are dropped but resolution still happens and is
// reported through OnResolved).
type UiBlockAFacetConsumerOptions struct {
	// Producer, when set, backs ObserveToolCall/ACPSink.
	Producer UiBlockAProducer
	// Next is the chained sink every surfaced block still goes to
	// (the persistent sink from uiblocks_ext) after registration.
	Next UiBlockSink
	// Responder receives tool results for blocked tool calls.
	Responder UiBlockAResponder
	// VaultSaver saves entered vault forms (respond-and-save).
	VaultSaver UiBlockAVaultSaver
	// OnResolved receives every resolved/expired pending.
	OnResolved func(UiBlockAResolved)
	// Now and AfterFunc are the clock/timer seams (tests inject a
	// manual timer; production defaults are time.Now/time.AfterFunc).
	Now       func() time.Time
	AfterFunc func(d time.Duration, f func()) (stop func() bool)
	// DetachAfter is the detach deadline (default
	// UiBlockADetachAfterDefault; <= 0 disables the detach timer).
	DetachAfter time.Duration
	// DetachHealthLocation also detaches health/location pendings
	// (Bun detaches them only when the provider stopped waiting,
	// unobservable here; vault always arms when DetachAfter > 0).
	DetachHealthLocation bool
	// Logf receives timer/detach failures that must not fail a turn.
	Logf func(format string, args ...any)
}

// UiBlockAPendingView is the read-only snapshot of one pending.
type UiBlockAPendingView struct {
	RequestID string
	Facet     string
	AgentID   string
	ThreadID  string
	TurnID    string
	MessageID string
	BlockID   string
	Detached  bool
	ExpiresAt time.Time
}

type uiBlockAPending struct {
	surfaced  UiBlockSurfaced
	facet     string
	detached  bool
	saving    bool
	stopTimer func() bool
	expiresAt time.Time
}

// UiBlockAFacetConsumer holds facet pendings between derivation
// (producer sink) and answer (Respond), with detach/expiry timers.
// Safe for concurrent use.
type UiBlockAFacetConsumer struct {
	opts UiBlockAFacetConsumerOptions

	mu       sync.Mutex
	pendings map[string]*uiBlockAPending // keyed by requestID
}

// NewUiBlockAFacetConsumer builds the consumer with defaults for
// the clock/timer/detach seams.
func NewUiBlockAFacetConsumer(opts UiBlockAFacetConsumerOptions) *UiBlockAFacetConsumer {
	c := &UiBlockAFacetConsumer{opts: opts, pendings: make(map[string]*uiBlockAPending)}
	if c.opts.Now == nil {
		c.opts.Now = time.Now
	}
	if c.opts.AfterFunc == nil {
		c.opts.AfterFunc = func(d time.Duration, f func()) func() bool {
			t := time.AfterFunc(d, f)
			return t.Stop
		}
	}
	if opts.DetachAfter == 0 {
		c.opts.DetachAfter = UiBlockADetachAfterDefault
	}
	return c
}

func (c *UiBlockAFacetConsumer) logf(format string, args ...any) {
	if c != nil && c.opts.Logf != nil {
		c.opts.Logf(format, args...)
	}
}

// facetOf classifies a surfaced block. Vault wins over health over
// location — the Bun respondToPrompt dispatch order (apiKey is not
// this lane's facet). Empty means not a facet block.
func uiBlockAFacetOf(block teamapi.ConversationUiBlock) string {
	switch {
	case block.Vault != nil:
		return UiBlockAFacetVault
	case block.Health != nil:
		return UiBlockAFacetHealth
	case block.Location:
		return UiBlockAFacetLocation
	}
	return ""
}

// uiBlockARequestID is the pending key: the tool-call id the
// producer observed, falling back to the block id (the
// uiBlockPersistSink precedent).
func uiBlockARequestID(s UiBlockSurfaced) string {
	if s.ToolCallID != "" {
		return s.ToolCallID
	}
	return s.Block.BlockID
}

// uiBlockAMessageID is the persisted question_prompt message id.
func uiBlockAMessageID(s UiBlockSurfaced) string {
	requestID := s.ToolCallID
	if requestID == "" {
		requestID = s.Block.BlockID
	}
	return teamapi.QuestionPromptMessageID(s.TurnID, requestID)
}

// Sink returns the UiBlockSink to hand to NewUiBlockProducer: it
// chains Next (persistence) and registers facet pendings.
func (c *UiBlockAFacetConsumer) Sink() UiBlockSink {
	return func(s UiBlockSurfaced) {
		if c != nil {
			c.Surface(s)
		}
	}
}

// Surface registers one surfaced block: chain Next first (Bun
// persists before holding), expire detached pendings in the same
// chat (Bun #expireDetachedInChat), then hold the new pending and
// arm its detach timer. Non-facet blocks pass straight through.
func (c *UiBlockAFacetConsumer) Surface(s UiBlockSurfaced) {
	if c == nil {
		return
	}
	if c.opts.Next != nil {
		c.opts.Next(s)
	}
	facet := uiBlockAFacetOf(s.Block)
	if facet == "" {
		return
	}
	c.expireDetachedInChatLocked(s.AgentID, s.ThreadID)
	c.mu.Lock()
	pending := &uiBlockAPending{surfaced: s, facet: facet}
	if c.shouldDetachLocked(facet) {
		pending.expiresAt = c.opts.Now().Add(c.opts.DetachAfter)
		requestID := uiBlockARequestID(s)
		pending.stopTimer = c.opts.AfterFunc(c.opts.DetachAfter, func() {
			c.detach(requestID)
		})
	}
	if c.pendings == nil {
		c.pendings = make(map[string]*uiBlockAPending)
	}
	c.pendings[uiBlockARequestID(s)] = pending
	c.mu.Unlock()
}

func (c *UiBlockAFacetConsumer) shouldDetachLocked(facet string) bool {
	if c.opts.DetachAfter <= 0 {
		return false
	}
	if facet == UiBlockAFacetVault {
		return true
	}
	return c.opts.DetachHealthLocation
}

// ObserveToolCall derives through the wired producer (whose sink
// must be this consumer's Sink) — the injectable ACP seam.
func (c *UiBlockAFacetConsumer) ObserveToolCall(ctx context.Context, agentID, threadID, turnID string, obs ToolCallObservation) UiBlockOutcome {
	if c == nil || c.opts.Producer == nil {
		return UiBlockOutcome{}
	}
	return c.opts.Producer.ObserveToolCall(ctx, agentID, threadID, turnID, obs)
}

// ACPSink returns the closure an ACP client calls per update: it
// adapts the update and observes through the producer seam.
func (c *UiBlockAFacetConsumer) ACPSink(agentID, threadID, turnID string) func(acp.ToolCallUpdate) {
	return func(upd acp.ToolCallUpdate) {
		if c == nil {
			return
		}
		c.ObserveToolCall(context.Background(), agentID, threadID, turnID, observationFromACP(upd))
	}
}

// Pending returns the pending registered under requestID (the
// toolCallID, or the blockID when the observation carried none).
func (c *UiBlockAFacetConsumer) Pending(requestID string) (UiBlockAPendingView, bool) {
	if c == nil {
		return UiBlockAPendingView{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pending, ok := c.pendings[requestID]
	if !ok {
		return UiBlockAPendingView{}, false
	}
	return uiBlockAPendingViewOf(requestID, pending), true
}

// PendingByBlock finds a pending by block id or message id.
func (c *UiBlockAFacetConsumer) PendingByBlock(blockID string) (UiBlockAPendingView, bool) {
	if c == nil {
		return UiBlockAPendingView{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for requestID, pending := range c.pendings {
		if pending.surfaced.Block.BlockID == blockID {
			return uiBlockAPendingViewOf(requestID, pending), true
		}
	}
	return UiBlockAPendingView{}, false
}

func uiBlockAPendingViewOf(requestID string, pending *uiBlockAPending) UiBlockAPendingView {
	return UiBlockAPendingView{
		RequestID: requestID,
		Facet:     pending.facet,
		AgentID:   pending.surfaced.AgentID,
		ThreadID:  pending.surfaced.ThreadID,
		TurnID:    pending.surfaced.TurnID,
		MessageID: uiBlockAMessageID(pending.surfaced),
		BlockID:   pending.surfaced.Block.BlockID,
		Detached:  pending.detached,
		ExpiresAt: pending.expiresAt,
	}
}

// Len reports how many pendings are held.
func (c *UiBlockAFacetConsumer) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pendings)
}

func (c *UiBlockAFacetConsumer) stopTimer(pending *uiBlockAPending) {
	if pending != nil && pending.stopTimer != nil {
		pending.stopTimer()
		pending.stopTimer = nil
	}
}

// detach moves one pending to detached (timer fired): the blocked
// tool call is answered waiting, later answers become late answers.
func (c *UiBlockAFacetConsumer) detach(requestID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	pending, ok := c.pendings[requestID]
	if !ok || pending.detached || pending.saving {
		c.mu.Unlock()
		return
	}
	pending.detached = true
	c.stopTimer(pending)
	c.mu.Unlock()
	c.deliver(requestID, UiBlockAToolResult{Success: true, Text: uiBlockADetachedResultText()})
}

func uiBlockADetachedResultText() string {
	// detachedPromptResult("ui-block") (prompts.ts:515): waiting
	// with the detached note, no blockId.
	value := map[string]any{
		"status": "waiting",
		"next":   "The user has not answered yet. The question stays open in the chat until the user answers it, writes a new message, or OpenBot restarts, and an answer arrives as the user's next message, which quotes the question. If it closes with no answer, OpenBot tells you. Do not ask it again while it is open. End your turn unless other work does not need the answer.",
	}
	return uiBlockAToolResultText(value)
}

// Expire closes one pending as expired.
func (c *UiBlockAFacetConsumer) Expire(requestID string) (UiBlockAResolved, bool) {
	if c == nil {
		return UiBlockAResolved{}, false
	}
	c.mu.Lock()
	pending, ok := c.pendings[requestID]
	if !ok {
		c.mu.Unlock()
		return UiBlockAResolved{}, false
	}
	delete(c.pendings, requestID)
	c.stopTimer(pending)
	detached := pending.detached
	surfaced := pending.surfaced
	facet := pending.facet
	c.mu.Unlock()

	resolved := c.finishExpired(surfaced, facet, detached)
	return resolved, true
}

// ExpireDetachedInChat expires every detached pending of one
// (agent, thread) — Bun #expireDetachedInChat, which runs when a
// new card surfaces in the chat. Returns how many expired.
func (c *UiBlockAFacetConsumer) ExpireDetachedInChat(agentID, threadID string) int {
	if c == nil {
		return 0
	}
	return c.expireDetachedInChatLocked(agentID, threadID)
}

func (c *UiBlockAFacetConsumer) expireDetachedInChatLocked(agentID, threadID string) int {
	type expiredPending struct {
		requestID string
		pending   *uiBlockAPending
	}
	c.mu.Lock()
	var expired []expiredPending
	for requestID, pending := range c.pendings {
		if !pending.detached || pending.saving {
			continue
		}
		if pending.surfaced.AgentID != agentID || pending.surfaced.ThreadID != threadID {
			continue
		}
		expired = append(expired, expiredPending{requestID: requestID, pending: pending})
		delete(c.pendings, requestID)
		c.stopTimer(pending)
	}
	c.mu.Unlock()
	for _, item := range expired {
		c.finishExpired(item.pending.surfaced, item.pending.facet, true)
	}
	return len(expired)
}

func (c *UiBlockAFacetConsumer) finishExpired(surfaced UiBlockSurfaced, facet string, detached bool) UiBlockAResolved {
	block := uiBlockACopyBlock(surfaced.Block)
	block.State = teamapi.UiBlockState{Status: teamapi.UiBlockStatusExpired}
	if normalized, ok := teamapi.NormalizeConversationUiBlockValue(block); ok {
		block = *normalized
	}
	toolResult := UiBlockAToolResult{Success: false, Text: uiBlockAExpiredResultText(surfaced.Block.BlockID)}
	delivered := false
	if !detached {
		delivered = c.deliver(uiBlockARequestID(surfaced), toolResult)
	}
	resolved := UiBlockAResolved{
		Surfaced: surfaced, Block: block, Facet: facet,
		Status:     teamapi.UiBlockStatusExpired,
		ToolResult: toolResult, Delivered: delivered,
	}
	if c.opts.OnResolved != nil {
		c.opts.OnResolved(resolved)
	}
	return resolved
}

func uiBlockAExpiredResultText(blockID string) string {
	// uiBlockPromptResult{status:"expired"} (prompts.ts:601).
	value := map[string]any{
		"status":  "expired",
		"blockId": blockID,
		"next":    "The block closed before the user answered. Ask again only if you still need the answer.",
	}
	return uiBlockAToolResultText(value)
}

func (c *UiBlockAFacetConsumer) deliver(requestID string, result UiBlockAToolResult) bool {
	if c == nil || c.opts.Responder == nil {
		return false
	}
	c.opts.Responder.RespondTool(requestID, result)
	return true
}

// RespondAnswers answers one pending from the Go prompt shape
// (answers by question/field id). It is the respondToPrompt slice
// for the facet pendings: preview-edit split, response build +
// validation, privileged gate, facet dispatch (vault save /
// location decode / health decode), state freeze, tool delivery
// (or late text when detached) and the resolved sink.
//
// A vault save failure or an invalid answer returns an error and
// keeps the pending (the user can correct the form), matching the
// Bun throw-before-delete. Unknown/expired requestIDs return
// ErrUiBlockAUnknownPending.
func (c *UiBlockAFacetConsumer) RespondAnswers(ctx context.Context, requestID string, answers map[string][]string, responder UiBlockAResponderInfo) (UiBlockAResolved, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return UiBlockAResolved{}, ErrUiBlockAUnknownPending
	}
	c.mu.Lock()
	pending, ok := c.pendings[requestID]
	if !ok {
		c.mu.Unlock()
		return UiBlockAResolved{}, ErrUiBlockAUnknownPending
	}
	if pending.saving {
		c.mu.Unlock()
		return UiBlockAResolved{}, ErrUiBlockABusy
	}
	surfaced := pending.surfaced
	facet := pending.facet
	detached := pending.detached
	c.mu.Unlock()

	spec := surfaced.Block.Spec
	rest, preview, okEdit := teamapi.UiConfirmPreviewEdit(&spec, answers)
	if !okEdit {
		return UiBlockAResolved{}, fmt.Errorf("%w: preview edit", ErrUiBlockAInvalidAnswer)
	}
	questionIDs := map[string]bool{}
	for _, question := range teamapi.UiBlockFallbackQuestions(&spec) {
		questionIDs[question.ID] = true
	}
	for key := range rest {
		if !questionIDs[key] {
			return UiBlockAResolved{}, fmt.Errorf("%w: answer key %q is not a question of this block", ErrUiBlockAInvalidAnswer, key)
		}
	}
	response := uiBlockAResponseFromAnswers(&spec, rest)
	if response != nil {
		if err := uiBlockACheckPrivileged(&spec, response, responder); err != nil {
			return UiBlockAResolved{}, err
		}
	}

	var (
		toolResult UiBlockAToolResult
		saved      *teamapi.UiVaultSavedItem
		frozen     *teamapi.UiBlockResponse
	)
	blockID := surfaced.Block.BlockID
	var err error
	switch facet {
	case UiBlockAFacetVault:
		saved, frozen, toolResult, err = c.saveVaultAnswer(ctx, requestID, pending, surfaced, response)
		if err != nil {
			return UiBlockAResolved{}, err
		}
	case UiBlockAFacetLocation:
		toolResult = uiBlockALocationToolResult(blockID, response)
		frozen = response
	case UiBlockAFacetHealth:
		request := surfaced.Block.Health
		toolResult = uiBlockAHealthToolResult(blockID, request, response)
		frozen = response
	default:
		toolResult = uiBlockAGenericToolResult(blockID, &spec, response, preview)
		frozen = response
	}

	resolvedBlock, err := c.freezeResolvedBlock(surfaced, spec, frozen, response, saved, preview, responder)
	if err != nil {
		return UiBlockAResolved{}, err
	}

	c.mu.Lock()
	current, still := c.pendings[requestID]
	if !still || current != pending {
		c.mu.Unlock()
		return UiBlockAResolved{}, ErrUiBlockAUnknownPending
	}
	delete(c.pendings, requestID)
	c.stopTimer(current)
	c.mu.Unlock()

	delivered := false
	lateText := ""
	if detached {
		lateText = uiBlockALateAnswerText(surfaced, facet, saved, rest, preview)
	} else {
		delivered = c.deliver(requestID, toolResult)
	}
	status := teamapi.UiBlockStatusClosed
	if frozen != nil {
		status = teamapi.UiBlockStatusAnswered
	}
	resolved := UiBlockAResolved{
		Surfaced: surfaced, Block: resolvedBlock, Facet: facet,
		Status: status, Preview: preview, Saved: saved,
		Late: detached, LateText: lateText,
		ToolResult: toolResult, Delivered: delivered,
	}
	if c.opts.OnResolved != nil {
		c.opts.OnResolved(resolved)
	}
	return resolved, nil
}

// RespondResponse answers one pending from an already-built
// response (validated here). It shares the answers path by
// converting the response back to answers (uiBlockAnswersFromResponse).
func (c *UiBlockAFacetConsumer) RespondResponse(ctx context.Context, requestID string, response *teamapi.UiBlockResponse, responder UiBlockAResponderInfo) (UiBlockAResolved, error) {
	if c == nil {
		return UiBlockAResolved{}, ErrUiBlockAUnknownPending
	}
	c.mu.Lock()
	pending, ok := c.pendings[requestID]
	c.mu.Unlock()
	if !ok {
		return UiBlockAResolved{}, ErrUiBlockAUnknownPending
	}
	if response == nil {
		return c.RespondAnswers(ctx, requestID, map[string][]string{}, responder)
	}
	spec := pending.surfaced.Block.Spec
	validated, valid := teamapi.ValidateUiBlockResponse(&spec, uiBlockAResponseValue(response))
	if !valid {
		return UiBlockAResolved{}, ErrUiBlockAInvalidAnswer
	}
	answers := uiBlockAAnswersFromResponse(&spec, validated)
	return c.RespondAnswers(ctx, requestID, answers, responder)
}

func uiBlockACheckPrivileged(spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse, responder UiBlockAResponderInfo) error {
	if !responder.HasInfo || responder.Privileged {
		return nil
	}
	privileged := false
	if response.ActionID == teamapi.UiBlockTextActionID {
		privileged = teamapi.UiBlockHasPrivilegedAction(spec)
	} else {
		privileged = teamapi.UiBlockActionIsPrivileged(spec, response.ActionID)
	}
	if privileged {
		return ErrUiBlockANotPrivileged
	}
	return nil
}

// saveVaultAnswer is #saveVaultAnswer: map the entered values, save
// through the injected saver, and shape vaultPromptResult. The
// frozen response is null unless the item saved (Bun parity).
func (c *UiBlockAFacetConsumer) saveVaultAnswer(ctx context.Context, requestID string, pending *uiBlockAPending, surfaced UiBlockSurfaced, response *teamapi.UiBlockResponse) (*teamapi.UiVaultSavedItem, *teamapi.UiBlockResponse, UiBlockAToolResult, error) {
	blockID := surfaced.Block.BlockID
	skipped := UiBlockAToolResult{Success: true, Text: uiBlockAToolResultText(map[string]any{
		"status": "skipped", "blockId": blockID,
	})}
	var values map[string]any
	if response != nil {
		values = response.Values
	}
	entered, enteredOK := uiBlockAEnteredVaultItem(surfaced.Block.Vault.Kind, values)
	if response == nil || !enteredOK {
		return nil, nil, skipped, nil
	}
	if c.opts.VaultSaver == nil {
		return nil, nil, skipped, errors.New("turns: vault answer needs a vault saver (vault unavailable)")
	}
	c.mu.Lock()
	pending.saving = true
	c.mu.Unlock()
	savedItem, err := c.opts.VaultSaver.AddEntered(ctx, surfaced.AgentID, entered)
	c.mu.Lock()
	pending.saving = false
	c.mu.Unlock()
	if err != nil {
		return nil, nil, UiBlockAToolResult{}, err
	}
	savedCopy := savedItem
	toolResult := UiBlockAToolResult{Success: true, Text: uiBlockAToolResultText(map[string]any{
		"status": "saved", "blockId": blockID,
		"id": savedCopy.ID, "kind": surfaced.Block.Vault.Kind, "name": savedCopy.Name,
	})}
	return &savedCopy, response, toolResult, nil
}

// freezeResolvedBlock builds the persisted resolved block:
// answered/closed state (+ outcome overrides, respondedAt/By,
// autoAnswer done, edited preview, vault.saved), re-normalized
// through the stored read so secret response values are stripped
// before any sink/persist sees them.
func (c *UiBlockAFacetConsumer) freezeResolvedBlock(surfaced UiBlockSurfaced, spec teamapi.UiBlockSpec, frozen, response *teamapi.UiBlockResponse, saved *teamapi.UiVaultSavedItem, preview *string, responder UiBlockAResponderInfo) (teamapi.ConversationUiBlock, error) {
	block := uiBlockACopyBlock(surfaced.Block)
	if preview != nil && block.Spec.Confirm != nil {
		previewCopy := *preview
		block.Spec.Confirm.Preview = &previewCopy
	}
	state := teamapi.UiBlockState{Status: teamapi.UiBlockStatusClosed}
	if frozen != nil {
		state.Status = teamapi.UiBlockStatusAnswered
		state.Response = frozen
	}
	outcome := ""
	if response != nil {
		outcome = uiBlockAOutcomeText(&spec, response)
	}
	switch {
	case saved != nil:
		name := saved.Name
		if name == "" {
			name = uiBlockAFormTitle(&surfaced.Block.Spec)
		}
		outcome = uiBlockAClipOutcome("Saved to Vault: " + name)
	case surfaced.Block.Location && response != nil:
		outcome = uiBlockAClipOutcome("Location shared")
	case surfaced.Block.Health != nil && uiBlockAHealthAnswered(surfaced.Block.Health, response):
		if surfaced.Block.Health.Action == "read" {
			outcome = uiBlockAClipOutcome("Health data shared")
		} else {
			outcome = uiBlockAClipOutcome("Saved to Apple Health")
		}
	}
	if outcome != "" {
		state.Outcome = &outcome
	}
	if surfaced.Block.State.AutoAnswer != nil && responder.HasInfo && responder.Automatic {
		done := true
		auto := *surfaced.Block.State.AutoAnswer
		auto.Done = &done
		state.AutoAnswer = &auto
	}
	at := uiBlockISO(c.opts.Now())
	state.RespondedAt = &at
	block.State = state
	if saved != nil && block.Vault != nil {
		savedCopy := *saved
		block.Vault.Saved = &savedCopy
	}
	normalized, ok := teamapi.NormalizeConversationUiBlockValue(block)
	if !ok {
		return teamapi.ConversationUiBlock{}, fmt.Errorf("%w: resolved block does not normalize", ErrUiBlockAInvalidAnswer)
	}
	return *normalized, nil
}

func uiBlockAFormTitle(s *teamapi.UiBlockSpec) string {
	if s != nil && s.Form != nil {
		return s.Form.Title
	}
	return ""
}

func uiBlockACopyBlock(block teamapi.ConversationUiBlock) teamapi.ConversationUiBlock {
	if normalized, ok := teamapi.NormalizeConversationUiBlockValue(block); ok {
		return *normalized
	}
	copied := block
	if block.Vault != nil {
		vaultCopy := *block.Vault
		if block.Vault.Saved != nil {
			savedCopy := *block.Vault.Saved
			vaultCopy.Saved = &savedCopy
		}
		copied.Vault = &vaultCopy
	}
	if block.Health != nil {
		copied.Health = teamapi.CopyHealthRequest(block.Health)
	}
	return copied
}

func uiBlockAClipOutcome(text string) string {
	if uiBlockUTF16Len(text) <= teamapi.UiBlockOutcomeLimit {
		return text
	}
	return uiBlockTruncateUTF16(text, teamapi.UiBlockOutcomeLimit)
}

func uiBlockAToolResultText(value map[string]any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// --- location (prompts.ts locationPromptResult) --------------------------

const uiBlockALocationUse = "Use it only for this request. Do not repeat the coordinates unless the user asks, and do not save them to memory, files, or messages."

func uiBlockALocationToolResult(blockID string, response *teamapi.UiBlockResponse) UiBlockAToolResult {
	text := ""
	if response != nil {
		if raw, present := response.Values[teamapi.UiLocationFieldID]; present {
			if value, isString := raw.(string); isString {
				text = strings.TrimSpace(value)
			}
		}
	}
	var value map[string]any
	if location, ok := teamapi.DecodeSharedLocationAnswer(text); text != "" && ok {
		value = map[string]any{
			"status": "shared", "blockId": blockID,
			"latitude": location.Latitude, "longitude": location.Longitude,
			"accuracyMeters": location.AccuracyMeters, "capturedAt": location.CapturedAt,
			"next": uiBlockALocationUse,
		}
	} else if text != "" {
		value = map[string]any{
			"status": "shared", "blockId": blockID, "place": text, "next": uiBlockALocationUse,
		}
	} else {
		value = map[string]any{
			"status": "declined", "blockId": blockID,
			"next": "Do not ask again in this turn. Ask the user for a place if you still need one.",
		}
	}
	return UiBlockAToolResult{Success: true, Text: uiBlockAToolResultText(value)}
}

// --- health (prompts.ts healthPromptResult + health.ts decoders) ---------

const uiBlockAHealthReadUse = "A missing type has no data or no read access: Apple Health does not say which. Use the data for this request only. Do not save it to memory, files or messages unless the user asks."

var uiBlockAHealthUnits = map[string]string{
	"steps": "count", "distance": "m", "activeEnergy": "kcal",
	"heartRate": "bpm", "restingHeartRate": "bpm", "heartRateVariability": "ms",
	"sleep": "min", "workouts": "min", "weight": "kg", "bodyFat": "%",
	"water": "mL", "caffeine": "mg", "dietaryEnergy": "kcal",
	"protein": "g", "carbohydrates": "g", "fat": "g", "mindfulMinutes": "min",
}

var uiBlockAHealthTotalTypes = map[string]bool{
	"steps": true, "distance": true, "activeEnergy": true, "water": true,
	"caffeine": true, "dietaryEnergy": true, "protein": true,
	"carbohydrates": true, "fat": true,
}

var uiBlockAHealthRangeTypes = map[string]bool{
	"heartRate": true, "restingHeartRate": true, "heartRateVariability": true,
	"weight": true, "bodyFat": true,
}

const (
	uiBlockAHealthAnswerLimit = 7_900
	uiBlockAHealthBucketsMax  = 400
	uiBlockAHealthWorkoutsMax = 30
	uiBlockAHealthNumberLimit = 1_000_000_000
)

var uiBlockAHealthBucketPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var uiBlockAHealthWorkoutActivities = map[string]bool{
	"running": true, "walking": true, "cycling": true, "swimming": true,
	"hiking": true, "yoga": true, "strengthTraining": true, "hiit": true,
	"elliptical": true, "rowing": true, "dance": true, "pilates": true,
	"tennis": true, "soccer": true, "basketball": true, "climbing": true,
	"crossTraining": true, "stairs": true, "coreTraining": true,
	"mindAndBody": true, "other": true,
}

type uiBlockAHealthReadAnswer struct {
	TimeZone     string
	Buckets      []string
	Totals       map[string][]*float64
	Ranges       map[string][]*[3]float64
	Latest       map[string][2]any // [float64, iso string]
	Sleep        []*[6]float64
	HasSleep     bool
	Workouts     []uiBlockAHealthWorkoutRow
	HasWorkouts  bool
	MoreWorkouts bool
}

type uiBlockAHealthWorkoutRow struct {
	Activity       string
	Start          string
	Minutes        float64
	EnergyKcal     *float64
	DistanceMeters *float64
}

func uiBlockAHealthFiniteIn(value any, min, max float64) (float64, bool) {
	number, ok := value.(float64)
	return number, ok && !math.IsNaN(number) && !math.IsInf(number, 0) && number >= min && number <= max
}

func uiBlockAHealthISO(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || len(text) > 40 {
		return "", false
	}
	parsed, parsedOK := uiBlockParseTime(text)
	if !parsedOK {
		return "", false
	}
	return uiBlockISO(parsed), true
}

func uiBlockAHealthReadNumbers(value any, length int) ([]float64, bool) {
	items, ok := value.([]any)
	if !ok || len(items) != length {
		return nil, false
	}
	numbers := make([]float64, 0, length)
	for _, item := range items {
		number, inRange := uiBlockAHealthFiniteIn(item, 0, uiBlockAHealthNumberLimit)
		if !inRange {
			return nil, false
		}
		numbers = append(numbers, number)
	}
	return numbers, true
}

// uiBlockAHealthReadSeries mirrors readSeries: null entries stay null.
func uiBlockAHealthReadTotalSeries(value any, length int) ([]*float64, bool) {
	items, ok := value.([]any)
	if !ok || len(items) != length {
		return nil, false
	}
	series := make([]*float64, 0, length)
	for _, item := range items {
		if item == nil {
			series = append(series, nil)
			continue
		}
		number, inRange := uiBlockAHealthFiniteIn(item, 0, uiBlockAHealthNumberLimit)
		if !inRange {
			return nil, false
		}
		copied := number
		series = append(series, &copied)
	}
	return series, true
}

func uiBlockAHealthReadRangeSeries(value any, length int) ([]*[3]float64, bool) {
	items, ok := value.([]any)
	if !ok || len(items) != length {
		return nil, false
	}
	series := make([]*[3]float64, 0, length)
	for _, item := range items {
		if item == nil {
			series = append(series, nil)
			continue
		}
		numbers, okNumbers := uiBlockAHealthReadNumbers(item, 3)
		if !okNumbers {
			return nil, false
		}
		row := [3]float64{numbers[0], numbers[1], numbers[2]}
		series = append(series, &row)
	}
	return series, true
}

func uiBlockAHealthOptionalNumber(value any) (*float64, bool) {
	if value == nil {
		return nil, true
	}
	number, inRange := uiBlockAHealthFiniteIn(value, 0, uiBlockAHealthNumberLimit)
	if !inRange {
		return nil, false
	}
	return &number, true
}

// uiBlockADecodeHealthReadAnswer mirrors decodeHealthReadAnswer +
// parseHealthReadAnswer (health.ts).
func uiBlockADecodeHealthReadAnswer(text string) (*uiBlockAHealthReadAnswer, bool) {
	if uiBlockUTF16Len(text) > uiBlockAHealthAnswerLimit {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, false
	}
	record, ok := decoded.(map[string]any)
	if !ok {
		return nil, false
	}
	version, okVersion := record["v"].(float64)
	if !okVersion || version != 1 {
		return nil, false
	}
	timeZone, okZone := record["timeZone"].(string)
	if !okZone || timeZone == "" || uiBlockUTF16Len(timeZone) > 64 {
		return nil, false
	}
	rawBuckets, okBuckets := record["buckets"].([]any)
	if !okBuckets || len(rawBuckets) == 0 || len(rawBuckets) > uiBlockAHealthBucketsMax {
		return nil, false
	}
	buckets := make([]string, 0, len(rawBuckets))
	for _, raw := range rawBuckets {
		bucket, isString := raw.(string)
		if !isString || !uiBlockAHealthBucketPattern.MatchString(bucket) {
			return nil, false
		}
		buckets = append(buckets, bucket)
	}
	length := len(buckets)
	answer := &uiBlockAHealthReadAnswer{
		TimeZone: timeZone, Buckets: buckets,
		Totals: map[string][]*float64{}, Ranges: map[string][]*[3]float64{},
		Latest: map[string][2]any{},
	}
	if !uiBlockAHealthReadTotals(record["totals"], length, answer) {
		return nil, false
	}
	if !uiBlockAHealthReadRanges(record["ranges"], length, answer) {
		return nil, false
	}
	if !uiBlockAHealthReadLatest(record["latest"], answer) {
		return nil, false
	}
	if rawSleep, present := record["sleep"]; present && rawSleep != nil {
		rows, okSleep := uiBlockAHealthReadSleepRows(rawSleep, length)
		if !okSleep {
			return nil, false
		}
		answer.Sleep, answer.HasSleep = rows, true
	}
	if rawWorkouts, present := record["workouts"]; present && rawWorkouts != nil {
		rows, okWorkouts := uiBlockAHealthReadWorkouts(rawWorkouts)
		if !okWorkouts {
			return nil, false
		}
		answer.Workouts, answer.HasWorkouts = rows, true
		if rawMore, presentMore := record["moreWorkouts"]; presentMore && rawMore != nil {
			more, isBool := rawMore.(bool)
			if !isBool {
				return nil, false
			}
			answer.MoreWorkouts = more
		}
	}
	return answer, true
}

func uiBlockAHealthReadTotals(value any, length int, answer *uiBlockAHealthReadAnswer) bool {
	if value == nil {
		return true
	}
	record, ok := value.(map[string]any)
	if !ok {
		return false
	}
	allowed := func(key string) bool {
		return uiBlockAHealthTotalTypes[key] || key == "mindfulMinutes"
	}
	for key, entry := range record {
		if !allowed(key) {
			return false
		}
		series, okSeries := uiBlockAHealthReadTotalSeries(entry, length)
		if !okSeries {
			return false
		}
		answer.Totals[key] = series
	}
	return true
}

func uiBlockAHealthReadRanges(value any, length int, answer *uiBlockAHealthReadAnswer) bool {
	if value == nil {
		return true
	}
	record, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for key, entry := range record {
		if !uiBlockAHealthRangeTypes[key] {
			return false
		}
		series, okSeries := uiBlockAHealthReadRangeSeries(entry, length)
		if !okSeries {
			return false
		}
		answer.Ranges[key] = series
	}
	return true
}

func uiBlockAHealthReadLatest(value any, answer *uiBlockAHealthReadAnswer) bool {
	if value == nil {
		return true
	}
	record, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for key, entry := range record {
		if !uiBlockAHealthRangeTypes[key] {
			return false
		}
		pair, okPair := entry.([]any)
		if !okPair || len(pair) != 2 {
			return false
		}
		at, okAt := uiBlockAHealthISO(pair[1])
		number, inRange := uiBlockAHealthFiniteIn(pair[0], 0, uiBlockAHealthNumberLimit)
		if !okAt || !inRange {
			return false
		}
		answer.Latest[key] = [2]any{number, at}
	}
	return true
}

func uiBlockAHealthReadSleepRows(value any, length int) ([]*[6]float64, bool) {
	items, ok := value.([]any)
	if !ok || len(items) != length {
		return nil, false
	}
	rows := make([]*[6]float64, 0, length)
	for _, item := range items {
		if item == nil {
			rows = append(rows, nil)
			continue
		}
		numbers, okNumbers := uiBlockAHealthReadNumbers(item, 6)
		if !okNumbers {
			return nil, false
		}
		var row [6]float64
		copy(row[:], numbers)
		copied := row
		rows = append(rows, &copied)
	}
	return rows, true
}

func uiBlockAHealthReadWorkouts(value any) ([]uiBlockAHealthWorkoutRow, bool) {
	items, ok := value.([]any)
	if !ok || len(items) > uiBlockAHealthWorkoutsMax {
		return nil, false
	}
	rows := make([]uiBlockAHealthWorkoutRow, 0, len(items))
	for _, item := range items {
		fields, okFields := item.([]any)
		if !okFields || len(fields) != 5 {
			return nil, false
		}
		activity, okActivity := fields[0].(string)
		if !okActivity || !uiBlockAHealthWorkoutActivities[activity] {
			return nil, false
		}
		start, okStart := uiBlockAHealthISO(fields[1])
		if !okStart {
			return nil, false
		}
		minutes, okMinutes := uiBlockAHealthFiniteIn(fields[2], 0, uiBlockAHealthNumberLimit)
		if !okMinutes {
			return nil, false
		}
		energy, okEnergy := uiBlockAHealthOptionalNumber(fields[3])
		distance, okDistance := uiBlockAHealthOptionalNumber(fields[4])
		if !okEnergy || !okDistance {
			return nil, false
		}
		rows = append(rows, uiBlockAHealthWorkoutRow{
			Activity: activity, Start: start, Minutes: minutes,
			EnergyKcal: energy, DistanceMeters: distance,
		})
	}
	return rows, true
}

var uiBlockAHealthWriteResults = map[string]bool{"saved": true, "denied": true, "failed": true}

// uiBlockADecodeHealthWriteAnswer mirrors decodeHealthWriteAnswer.
func uiBlockADecodeHealthWriteAnswer(text string, entries int) ([]string, bool) {
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, false
	}
	record, ok := decoded.(map[string]any)
	if !ok {
		return nil, false
	}
	version, okVersion := record["v"].(float64)
	if !okVersion || version != 1 {
		return nil, false
	}
	rawResults, okResults := record["results"].([]any)
	if !okResults || len(rawResults) != entries {
		return nil, false
	}
	results := make([]string, 0, len(rawResults))
	for _, raw := range rawResults {
		result, isString := raw.(string)
		if !isString || !uiBlockAHealthWriteResults[result] {
			return nil, false
		}
		results = append(results, result)
	}
	return results, true
}

func uiBlockAHealthAnswerText(response *teamapi.UiBlockResponse) string {
	if response == nil {
		return ""
	}
	raw, present := response.Values[teamapi.UiHealthFieldID]
	if !present {
		return ""
	}
	text, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

// uiBlockAHealthAnswered mirrors healthAnswered.
func uiBlockAHealthAnswered(request *teamapi.UiBlockHealthRequest, response *teamapi.UiBlockResponse) bool {
	if request == nil {
		return false
	}
	text := uiBlockAHealthAnswerText(response)
	if text == "" {
		return false
	}
	if request.Action == "read" {
		return true
	}
	results, ok := uiBlockADecodeHealthWriteAnswer(text, len(request.Entries))
	if !ok {
		return false
	}
	for _, result := range results {
		if result == "saved" {
			return true
		}
	}
	return false
}

func uiBlockAHealthToolResult(blockID string, request *teamapi.UiBlockHealthRequest, response *teamapi.UiBlockResponse) UiBlockAToolResult {
	text := uiBlockAHealthAnswerText(response)
	var value map[string]any
	switch {
	case text == "":
		value = map[string]any{
			"status": "declined",
			"next":   "Do not ask again in this turn. Ask the user for the values in your answer if you still need them.",
		}
	case request != nil && request.Action == "write":
		results, okWrite := uiBlockADecodeHealthWriteAnswer(text, len(request.Entries))
		if !okWrite {
			value = map[string]any{
				"status": "notSaved", "text": text,
				"next": "The user typed an answer and nothing was saved. Read it before you continue.",
			}
		} else {
			entries := make([]any, 0, len(request.Entries))
			for index, entry := range request.Entries {
				entries = append(entries, map[string]any{"type": entry.Type, "status": results[index]})
			}
			value = map[string]any{
				"status": "saved", "entries": entries,
				"next": "denied: the user did not allow OpenBot to save this type in Apple Health. Tell the user which entries were not saved.",
			}
		}
	default:
		answer, okRead := uiBlockADecodeHealthReadAnswer(text)
		if !okRead || request == nil {
			value = map[string]any{"status": "shared", "text": text, "next": uiBlockAHealthReadUse}
		} else {
			data, noData := uiBlockAHealthReadData(request, answer)
			value = map[string]any{
				"status": "shared", "timeZone": answer.TimeZone,
				"interval": request.Interval, "start": request.Start, "end": request.End,
				"data": data, "next": uiBlockAHealthReadUse,
			}
			if len(noData) > 0 {
				value["noData"] = noData
			}
		}
	}
	value["blockId"] = blockID
	return UiBlockAToolResult{Success: true, Text: uiBlockAToolResultText(value)}
}

// uiBlockAHealthReadData mirrors healthReadData (prompts.ts).
func uiBlockAHealthReadData(request *teamapi.UiBlockHealthRequest, answer *uiBlockAHealthReadAnswer) (map[string]any, []string) {
	data := map[string]any{}
	noData := []string{}
	for _, healthType := range request.Types {
		if healthType == "workouts" {
			if !answer.HasWorkouts || len(answer.Workouts) == 0 {
				noData = append(noData, healthType)
				continue
			}
			list := make([]any, 0, len(answer.Workouts))
			for _, workout := range answer.Workouts {
				row := map[string]any{
					"activity": workout.Activity, "start": workout.Start, "minutes": workout.Minutes,
				}
				if workout.EnergyKcal != nil {
					row["energyKcal"] = *workout.EnergyKcal
				}
				if workout.DistanceMeters != nil {
					row["distanceMeters"] = *workout.DistanceMeters
				}
				list = append(list, row)
			}
			entry := map[string]any{"list": list}
			if answer.MoreWorkouts {
				entry["more"] = true
			}
			data[healthType] = entry
			continue
		}
		rows := uiBlockAHealthSeries(healthType, answer)
		if rows == nil {
			noData = append(noData, healthType)
			continue
		}
		entry := map[string]any{"unit": uiBlockAHealthUnits[healthType], "values": rows}
		if uiBlockAHealthRangeTypes[healthType] {
			if latest, present := answer.Latest[healthType]; present {
				entry["latest"] = map[string]any{"value": latest[0], "at": latest[1]}
			}
		}
		data[healthType] = entry
	}
	return data, noData
}

func uiBlockAHealthSeries(healthType string, answer *uiBlockAHealthReadAnswer) []any {
	if healthType == "sleep" {
		if !answer.HasSleep {
			return nil
		}
		rows := []any{}
		for index, row := range answer.Sleep {
			if row == nil {
				continue
			}
			rows = append(rows, map[string]any{
				"date":   answer.Buckets[index],
				"asleep": row[0], "inBed": row[1], "awake": row[2],
				"core": row[3], "deep": row[4], "rem": row[5],
			})
		}
		if len(rows) == 0 {
			return nil
		}
		return rows
	}
	if uiBlockAHealthTotalTypes[healthType] || healthType == "mindfulMinutes" {
		series, present := answer.Totals[healthType]
		if !present {
			return nil
		}
		rows := []any{}
		for index, value := range series {
			if value == nil {
				continue
			}
			rows = append(rows, map[string]any{"date": answer.Buckets[index], "sum": *value})
		}
		if len(rows) == 0 {
			return nil
		}
		return rows
	}
	series, present := answer.Ranges[healthType]
	if !present {
		return nil
	}
	rows := []any{}
	for index, value := range series {
		if value == nil {
			continue
		}
		rows = append(rows, map[string]any{
			"date":    answer.Buckets[index],
			"average": value[0], "min": value[1], "max": value[2],
		})
	}
	if len(rows) == 0 {
		return nil
	}
	return rows
}

// --- vault entered item (attention-registry enteredVaultItem) ------------

var uiBlockAVaultExpiryPattern = regexp.MustCompile(`^(\d{1,2})\s*/\s*(\d{2}|\d{4})$`)

// uiBlockAEnteredExpiry mirrors enteredExpiry; NaN months/years in
// Bun become an invalid save there and an error here.
func uiBlockAEnteredExpiry(text string) (int, int, bool) {
	match := uiBlockAVaultExpiryPattern.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return 0, 0, false
	}
	month := uiBlockAAtoi(match[1])
	year := uiBlockAAtoi(match[2])
	if year < 100 {
		year += 2000
	}
	return month, year, true
}

func uiBlockAAtoi(text string) int {
	value := 0
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0
		}
		value = value*10 + int(r-'0')
	}
	return value
}

// uiBlockAEnteredVaultItem mirrors enteredVaultItem. The second
// result is false when the form carries no savable item (Bun null).
func uiBlockAEnteredVaultItem(kind string, values map[string]any) (UiBlockAVaultEntered, bool) {
	text := func(id string) string {
		raw, present := values[id]
		if !present {
			return ""
		}
		value, ok := raw.(string)
		if !ok {
			return ""
		}
		return strings.TrimSpace(value)
	}
	switch kind {
	case "login":
		passwordRaw, hasPassword := values["password"]
		if text("website") == "" && !hasPassword {
			return UiBlockAVaultEntered{}, false
		}
		password, _ := passwordRaw.(string)
		return UiBlockAVaultEntered{
			Kind: kind, Website: text("website"), Username: text("username"),
			Notes: "", Password: password,
		}, true
	case "card":
		if text("number") == "" {
			return UiBlockAVaultEntered{}, false
		}
		month, year, _ := uiBlockAEnteredExpiry(text("expiry"))
		security := text("securityCode")
		return UiBlockAVaultEntered{
			Kind: kind, Label: text("label"), NameOnCard: text("nameOnCard"),
			ExpMonth: month, ExpYear: year, ExpiryRaw: text("expiry"),
			Number: text("number"), SecurityCode: security,
		}, true
	case "contact":
		entered := UiBlockAVaultEntered{
			Kind: kind, Label: text("label"), FullName: text("fullName"),
			Address: text("address"), Address2: text("address2"), City: text("city"),
			Region: text("region"), PostalCode: text("postalCode"), Country: text("country"),
			Phone: text("phone"), Email: text("email"),
		}
		if entered.Label == "" && entered.FullName == "" && entered.Address == "" &&
			entered.Address2 == "" && entered.City == "" && entered.Region == "" &&
			entered.PostalCode == "" && entered.Country == "" && entered.Phone == "" && entered.Email == "" {
			return UiBlockAVaultEntered{}, false
		}
		return entered, true
	}
	return UiBlockAVaultEntered{}, false
}

var uiBlockACardBrandMastercard = regexp.MustCompile(`^(5[1-5]|2(2[2-9]|[3-6]\d|7[01]|720))`)
var uiBlockACardBrandDiscover = regexp.MustCompile(`^(6011|65|64[4-9])`)

// uiBlockACardBrand mirrors cardBrand (ipc-vault.ts) on digits.
func uiBlockACardBrandDigits(digits string) string {
	switch {
	case strings.HasPrefix(digits, "4"):
		return "visa"
	case uiBlockACardBrandMastercard.MatchString(digits):
		return "mastercard"
	case strings.HasPrefix(digits, "34") || strings.HasPrefix(digits, "37"):
		return "amex"
	case uiBlockACardBrandDiscover.MatchString(digits):
		return "discover"
	}
	return ""
}

func uiBlockAOnlyDigits(text string) string {
	var builder strings.Builder
	for _, r := range text {
		if r >= '0' && r <= '9' {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// NewVaultUiBlockASaver adapts a real *vault.Vault to the saver
// seam (Bun VaultService.addEntered): snapshot ids, Save, then
// name the created item (itemName port) and stamp brand/last4
// from the entered digits (#saveVaultAnswer). Agent scope stays
// shared (Bun agents:null); AddedBy carries the agentID (Go seam
// has no display name — documented divergence from Bun agent.name).
func NewVaultUiBlockASaver(v *vault.Vault) UiBlockAVaultSaver {
	return UiBlockAVaultSaverFunc(func(ctx context.Context, agentID string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
		if v == nil {
			return teamapi.UiVaultSavedItem{}, errors.New("turns: no vault wired")
		}
		if ctx != nil && ctx.Err() != nil {
			return teamapi.UiVaultSavedItem{}, ctx.Err()
		}
		before := map[string]bool{}
		for _, existing := range v.State().Items {
			before[existing.ID] = true
		}
		input := uiBlockAVaultSaveInput(agentID, item)
		if input.Kind == vault.KindCard {
			if _, _, okExpiry := uiBlockAEnteredExpiry(item.ExpiryRaw); item.ExpiryRaw != "" && !okExpiry {
				return teamapi.UiVaultSavedItem{}, fmt.Errorf("%w: expiry must be MM/YY", vault.ErrValidation)
			}
		}
		state, err := v.Save(input)
		if err != nil {
			return teamapi.UiVaultSavedItem{}, err
		}
		for _, summary := range state.Items {
			if before[summary.ID] {
				continue
			}
			saved := teamapi.UiVaultSavedItem{
				ID: summary.ID, Name: uiBlockAVaultItemName(summary),
			}
			if summary.Kind == vault.KindCard {
				digits := uiBlockAOnlyDigits(item.Number)
				if brand := uiBlockACardBrandDigits(digits); brand != "" {
					saved.Brand = &brand
				}
				if len(digits) >= 4 {
					last4 := digits[len(digits)-4:]
					saved.Last4 = &last4
				}
			}
			return saved, nil
		}
		return teamapi.UiVaultSavedItem{}, errors.New("turns: vault save produced no new item")
	})
}

func uiBlockAVaultSaveInput(agentID string, item UiBlockAVaultEntered) vault.SaveInput {
	input := vault.SaveInput{
		Kind: vault.Kind(item.Kind), AddedBy: agentID,
	}
	input.Label = item.Label
	switch vault.Kind(item.Kind) {
	case vault.KindLogin:
		input.Website, input.Username, input.Notes = item.Website, item.Username, item.Notes
		password := item.Password
		input.Password = &password
	case vault.KindCard:
		input.NameOnCard = item.NameOnCard
		input.ExpMonth, input.ExpYear = item.ExpMonth, item.ExpYear
		number := item.Number
		input.Number = &number
		if item.SecurityCode != "" {
			code := item.SecurityCode
			input.SecurityCode = &code
		}
	case vault.KindContact:
		input.FullName = item.FullName
		input.Address = item.Address
		input.Address2 = item.Address2
		input.City = item.City
		input.Region = item.Region
		input.PostalCode = item.PostalCode
		input.Country = item.Country
		input.Phone = item.Phone
		input.Email = item.Email
	}
	return input
}

// uiBlockAVaultItemName mirrors itemName (vault-service.ts:158).
func uiBlockAVaultItemName(summary vault.ItemSummary) string {
	switch summary.Kind {
	case vault.KindLogin:
		return uiBlockAVaultLoginTitle(summary.Website)
	case vault.KindCard:
		if summary.Label != "" {
			return summary.Label
		}
		return "•••• " + summary.Last4
	case vault.KindContact:
		for _, candidate := range []string{summary.Label, summary.FullName, summary.Email, summary.Address} {
			if candidate != "" {
				return candidate
			}
		}
	}
	return summary.ID
}

func uiBlockAVaultLoginTitle(website string) string {
	candidate := website
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	if parsed, err := url.Parse(candidate); err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}
	return website
}

// --- response-from-answers + outcome (ui-blocks.ts ports) ----------------

func uiBlockAResponseValue(response *teamapi.UiBlockResponse) any {
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil
	}
	return decoded
}

func uiBlockAMatchLabel(options []string, answer string) string {
	target := strings.ToLower(strings.TrimSpace(answer))
	for _, option := range options {
		if strings.ToLower(strings.TrimSpace(option)) == target {
			return option
		}
	}
	return ""
}

func uiBlockAAnswersText(questions []teamapi.AgentPromptQuestion, answers map[string][]string) string {
	parts := []string{}
	for _, question := range questions {
		if question.IsSecret {
			continue
		}
		given := []string{}
		for _, value := range answers[question.ID] {
			if strings.TrimSpace(value) != "" {
				given = append(given, value)
			}
		}
		if len(given) > 0 {
			parts = append(parts, question.Header+": "+strings.Join(given, ", "))
		}
	}
	return strings.Join(parts, "\n")
}

// uiBlockAResponseFromAnswers mirrors uiBlockResponseFromAnswers +
// structuredResponse: a validated structured response when the
// answers carry one, else the _text fallback, else nil.
func uiBlockAResponseFromAnswers(spec *teamapi.UiBlockSpec, answers map[string][]string) *teamapi.UiBlockResponse {
	if spec == nil {
		return nil
	}
	questions := teamapi.UiBlockFallbackQuestions(spec)
	text := uiBlockAAnswersText(questions, answers)
	secretAnswered := false
	for _, question := range questions {
		if !question.IsSecret {
			continue
		}
		for _, value := range answers[question.ID] {
			if strings.TrimSpace(value) != "" {
				secretAnswered = true
			}
		}
	}
	if text == "" && !secretAnswered {
		return nil
	}
	if structured := uiBlockAStructuredResponse(spec, answers); structured != nil {
		if validated, ok := teamapi.ValidateUiBlockResponse(spec, uiBlockAResponseValue(structured)); ok {
			return validated
		}
	}
	single := ""
	if len(questions) == 1 && !questions[0].IsSecret {
		single = strings.TrimSpace(strings.Join(answers[questions[0].ID], "\n"))
	}
	fallback := single
	if fallback == "" {
		fallback = text
	}
	clipped := uiBlockAClipUTF16(fallback, teamapi.UiBlockFieldValueLimit)
	return &teamapi.UiBlockResponse{ActionID: teamapi.UiBlockTextActionID, Text: &clipped}
}

func uiBlockAClipUTF16(text string, max int) string {
	if uiBlockUTF16Len(text) <= max {
		return text
	}
	return uiBlockTruncateUTF16(text, max)
}

func uiBlockAFirstAnswer(answers map[string][]string, id string) (string, bool) {
	for _, value := range answers[id] {
		if strings.TrimSpace(value) != "" {
			return value, true
		}
	}
	return "", false
}

func uiBlockAStructuredResponse(spec *teamapi.UiBlockSpec, answers map[string][]string) *teamapi.UiBlockResponse {
	first := func(id string) *string {
		value, ok := uiBlockAFirstAnswer(answers, id)
		if !ok {
			return nil
		}
		return &value
	}
	switch spec.Type {
	case teamapi.UiBlockTypeConfirm:
		if spec.Confirm == nil {
			return nil
		}
		rawAction := first(teamapi.UiConfirmActionQuestionID)
		if rawAction == nil {
			return nil
		}
		byLabel := map[string]string{} // label (folded) -> id
		for _, action := range spec.Confirm.Actions {
			byLabel[strings.ToLower(strings.TrimSpace(action.Label))] = action.ID
		}
		actionID, matched := byLabel[strings.ToLower(strings.TrimSpace(*rawAction))]
		if !matched {
			return nil
		}
		values := map[string]any{}
		for _, field := range spec.Confirm.Fields {
			if field.Select == nil {
				continue
			}
			given := first(*field.Select)
			if given == nil {
				continue
			}
			option := uiBlockAMatchLabel(field.Options, *given)
			if option == "" {
				return nil
			}
			values[*field.Select] = option
		}
		response := &teamapi.UiBlockResponse{ActionID: actionID}
		if len(values) > 0 {
			response.Values = values
		}
		return response
	case teamapi.UiBlockTypeQuickReplies:
		if spec.QuickReplies == nil {
			return nil
		}
		raw := first(teamapi.UiQuickRepliesQuestionID)
		if raw == nil {
			return nil
		}
		target := strings.ToLower(strings.TrimSpace(*raw))
		for _, option := range spec.QuickReplies.Options {
			if strings.ToLower(strings.TrimSpace(option.Label)) == target {
				return &teamapi.UiBlockResponse{ActionID: option.ID}
			}
		}
		return nil
	case teamapi.UiBlockTypeChoice:
		if spec.Choice == nil {
			return nil
		}
		ids := []string{}
		seen := map[string]bool{}
		for _, answer := range answers[teamapi.UiChoiceQuestionID] {
			options, okOptions := uiBlockAChoiceOptionsIn(spec.Choice.Options, answer)
			if !okOptions {
				return nil
			}
			for _, option := range options {
				if !seen[option] {
					seen[option] = true
					ids = append(ids, option)
				}
			}
		}
		return &teamapi.UiBlockResponse{
			ActionID: teamapi.UiBlockSubmitActionID,
			Values:   map[string]any{teamapi.UiChoiceValuesKey: ids},
		}
	case teamapi.UiBlockTypeForm:
		if spec.Form == nil {
			return nil
		}
		values := map[string]any{}
		for _, field := range spec.Form.Fields {
			given := first(field.ID)
			if given == nil {
				continue
			}
			if field.Kind == "select" || field.Kind == "segmented" {
				option := uiBlockAMatchLabel(field.Options, *given)
				if option == "" {
					return nil
				}
				values[field.ID] = option
			} else if field.Kind == "date" {
				values[field.ID] = strings.TrimSpace(*given)
			} else {
				values[field.ID] = *given
			}
		}
		return &teamapi.UiBlockResponse{ActionID: teamapi.UiBlockSubmitActionID, Values: values}
	}
	return nil
}

func uiBlockAChoiceOptionsIn(options []teamapi.UiChoiceOption, answer string) ([]string, bool) {
	if strings.TrimSpace(answer) == "" {
		return []string{}, true
	}
	match := func(text string) (string, bool) {
		target := strings.ToLower(strings.TrimSpace(text))
		for _, option := range options {
			if strings.ToLower(strings.TrimSpace(option.Label)) == target {
				return option.ID, true
			}
		}
		return "", false
	}
	if id, okID := match(answer); okID {
		return []string{id}, true
	}
	found := []string{}
	for _, line := range strings.Split(answer, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if id, okID := match(line); okID {
			found = append(found, id)
			continue
		}
		for _, token := range strings.FieldsFunc(line, func(r rune) bool {
			return r == ',' || r == ';'
		}) {
			if strings.TrimSpace(token) == "" {
				continue
			}
			id, okID := match(token)
			if !okID {
				return nil, false
			}
			found = append(found, id)
		}
	}
	return found, true
}

// uiBlockAAnswersFromResponse mirrors uiBlockAnswersFromResponse.
func uiBlockAAnswersFromResponse(spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse) map[string][]string {
	answers := map[string][]string{}
	if spec == nil || response == nil {
		return answers
	}
	if response.ActionID == teamapi.UiBlockTextActionID {
		questions := teamapi.UiBlockFallbackQuestions(spec)
		if len(questions) > 0 {
			text := ""
			if response.Text != nil {
				text = *response.Text
			}
			answers[questions[0].ID] = []string{text}
		}
		return answers
	}
	values := response.Values
	switch spec.Type {
	case teamapi.UiBlockTypeConfirm:
		if spec.Confirm != nil {
			label := response.ActionID
			for _, action := range spec.Confirm.Actions {
				if action.ID == response.ActionID {
					label = action.Label
				}
			}
			answers[teamapi.UiConfirmActionQuestionID] = []string{label}
		}
		for key, value := range values {
			answers[key] = []string{fmt.Sprint(value)}
		}
	case teamapi.UiBlockTypeQuickReplies:
		if spec.QuickReplies != nil {
			label := response.ActionID
			for _, option := range spec.QuickReplies.Options {
				if option.ID == response.ActionID {
					label = option.Label
				}
			}
			answers[teamapi.UiQuickRepliesQuestionID] = []string{label}
		}
	case teamapi.UiBlockTypeChoice:
		if spec.Choice != nil {
			selected := []string{}
			if raw, present := values[teamapi.UiChoiceValuesKey]; present {
				if list, isList := raw.([]any); isList {
					for _, item := range list {
						if text, isString := item.(string); isString {
							selected = append(selected, text)
						}
					}
				}
			}
			labels := make([]string, 0, len(selected))
			for _, id := range selected {
				label := id
				for _, option := range spec.Choice.Options {
					if option.ID == id {
						label = option.Label
					}
				}
				labels = append(labels, label)
			}
			if spec.Choice.Multiple != nil && *spec.Choice.Multiple {
				answers[teamapi.UiChoiceQuestionID] = []string{strings.Join(labels, "\n")}
			} else {
				answers[teamapi.UiChoiceQuestionID] = labels
			}
		}
	case teamapi.UiBlockTypeForm:
		if spec.Form != nil {
			for _, field := range spec.Form.Fields {
				value, present := values[field.ID]
				if !present {
					continue
				}
				text := fmt.Sprint(value)
				if text != "" {
					answers[field.ID] = []string{text}
				}
			}
		}
	}
	return answers
}

// uiBlockAOutcomeText mirrors uiBlockOutcomeText (secret form
// fields excluded), clipped to the outcome limit.
func uiBlockAOutcomeText(spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse) string {
	if spec == nil || response == nil {
		return ""
	}
	if response.ActionID == teamapi.UiBlockTextActionID {
		text := ""
		if response.Text != nil {
			text = *response.Text
		}
		return uiBlockAClipOutcome(text)
	}
	values := response.Values
	var text string
	switch spec.Type {
	case teamapi.UiBlockTypeQuickReplies:
		text = response.ActionID
		if spec.QuickReplies != nil {
			for _, option := range spec.QuickReplies.Options {
				if option.ID == response.ActionID {
					text = option.Label
				}
			}
		}
	case teamapi.UiBlockTypeChoice:
		parts := []string{}
		if spec.Choice != nil {
			if raw, present := values[teamapi.UiChoiceValuesKey]; present {
				if list, isList := raw.([]any); isList {
					for _, item := range list {
						id, _ := item.(string)
						label := id
						for _, option := range spec.Choice.Options {
							if option.ID == id {
								label = option.Label
							}
						}
						parts = append(parts, label)
					}
				}
			}
		}
		text = strings.Join(parts, ", ")
	case teamapi.UiBlockTypeForm:
		parts := []string{}
		if spec.Form != nil {
			for _, field := range spec.Form.Fields {
				if teamapi.IsSecretFormField(field) {
					continue
				}
				value, present := values[field.ID]
				if !present {
					continue
				}
				textValue := fmt.Sprint(value)
				if textValue == "" {
					continue
				}
				label := field.Label
				if label == nil || *label == "" {
					labelText := field.ID
					label = &labelText
				}
				parts = append(parts, *label+": "+textValue)
			}
		}
		text = strings.Join(parts, ", ")
	case teamapi.UiBlockTypeConfirm:
		label := response.ActionID
		details := []string{}
		if spec.Confirm != nil {
			for _, action := range spec.Confirm.Actions {
				if action.ID == response.ActionID {
					label = action.Label
				}
			}
		}
		for _, value := range values {
			if list, isList := value.([]any); isList {
				parts := make([]string, 0, len(list))
				for _, item := range list {
					parts = append(parts, fmt.Sprint(item))
				}
				details = append(details, strings.Join(parts, ", "))
			} else {
				details = append(details, fmt.Sprint(value))
			}
		}
		if joined := strings.Join(details, ", "); joined != "" {
			text = label + " · " + joined
		} else {
			text = label
		}
	}
	return uiBlockAClipOutcome(text)
}

// uiBlockAGenericToolResult mirrors uiBlockPromptResult for a
// plain (non-facet) ui-block outcome, including preview-edit nexts.
func uiBlockAGenericToolResult(blockID string, spec *teamapi.UiBlockSpec, response *teamapi.UiBlockResponse, preview *string) UiBlockAToolResult {
	value := map[string]any{"blockId": blockID}
	success := true
	if response == nil {
		value["status"] = "skipped"
	} else {
		value["status"] = "answered"
		value["actionId"] = response.ActionID
		if len(response.Values) > 0 {
			value["values"] = response.Values
		}
		if response.Text != nil {
			value["text"] = *response.Text
		}
		if preview != nil {
			value["preview"] = *preview
			value["next"] = "The user edited the preview. For the chosen action, use this text exactly, not your draft."
		} else if response.ActionID == teamapi.UiConfirmEditActionID {
			value["next"] = "The user wants changes to the preview. Ask what to change."
		}
	}
	return UiBlockAToolResult{Success: success, Text: uiBlockAToolResultText(value)}
}

// uiBlockALateAnswerText mirrors the detached late-answer routing:
// vault answers quote the form title + saved name; other facets
// use the generic lateAnswerText over the fallback questions.
func uiBlockALateAnswerText(surfaced UiBlockSurfaced, facet string, saved *teamapi.UiVaultSavedItem, answers map[string][]string, preview *string) string {
	if facet == UiBlockAFacetVault {
		name := ""
		if saved != nil {
			name = saved.Name
		}
		if name == "" {
			return ""
		}
		title := uiBlockAFormTitle(&surfaced.Block.Spec)
		parts := []string{}
		if title != "" {
			parts = append(parts, uiBlockAQuoted(title))
		}
		parts = append(parts, name)
		return strings.Join(parts, "\n\n")
	}
	questions := uiBlockAEditedPreviewQuestions(surfaced.Questions, &surfaced.Block.Spec, preview)
	parts := []string{}
	for _, question := range questions {
		values := answers[question.ID]
		kept := []string{}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				kept = append(kept, value)
			}
		}
		if len(kept) > 0 {
			parts = append(parts, uiBlockAQuoted(question.Question)+"\n\n"+strings.Join(kept, ", "))
		}
	}
	return strings.Join(parts, "\n\n")
}

func uiBlockAQuoted(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = "> " + line
	}
	return strings.Join(lines, "\n")
}

func uiBlockAEditedPreviewQuestions(questions []teamapi.AgentPromptQuestion, spec *teamapi.UiBlockSpec, preview *string) []teamapi.AgentPromptQuestion {
	if preview == nil || spec == nil || spec.Confirm == nil {
		return questions
	}
	edited := *spec
	confirmCopy := *spec.Confirm
	empty := ""
	confirmCopy.Preview = &empty
	edited.Confirm = &confirmCopy
	rebuilt := teamapi.UiBlockFallbackQuestions(&edited)
	for i, question := range rebuilt {
		if question.ID == teamapi.UiConfirmActionQuestionID {
			rebuilt[i].Question = strings.Replace(rebuilt[i].Question, "\n\n"+*spec.Confirm.Preview, "\n\n"+*preview, 1)
		}
	}
	return rebuilt
}

// --- driver wiring helpers (coordinator lines in the lane report) --------

// UiBlockAResolvedStore is the persist half of the resolved sink:
// *teamapi.SQLStore satisfies it (UpdateMessageUiBlock).
type UiBlockAResolvedStore interface {
	UpdateMessageUiBlock(ctx context.Context, threadID, messageID string, block *teamapi.ConversationUiBlock, text *string) error
}

// UiBlockAPersistResolvedSink adapts a resolved store to the
// consumer's OnResolved seam: each resolved/expired block is
// written back onto its question_prompt row (Bun
// #resolvePersistedPrompt). The questionPrompt resolution text is
// left untouched (nil text keeps the stored text) — the answered
// text builder belongs to the pending-answer lane. Failures are
// logged, never propagated (the sink runs off the answer path).
func UiBlockAPersistResolvedSink(store UiBlockAResolvedStore, logf func(format string, args ...any)) func(UiBlockAResolved) {
	return func(resolved UiBlockAResolved) {
		if store == nil {
			return
		}
		block := resolved.Block
		messageID := uiBlockAMessageID(resolved.Surfaced)
		// No caller context on this path (sink precedent):
		// Background, bounded by the store's own busy timeout.
		if err := store.UpdateMessageUiBlock(context.Background(), resolved.Surfaced.ThreadID, messageID, &block, nil); err != nil {
			if logf != nil {
				logf("turns: ui-block facet resolve persist thread=%s message=%s: %v", resolved.Surfaced.ThreadID, messageID, err)
			}
		}
	}
}

// uiBlockAFacetStates is the per-driver consumer slot (the
// uiBlocksExtStates precedent, kept out of the Driver struct).
var uiBlockAFacetStates sync.Map // *Driver -> *UiBlockAFacetConsumer

// AttachUiBlockAFacetConsumer registers the facet consumer the
// RespondToPrompt bridge consults. A nil consumer detaches.
func (d *Driver) AttachUiBlockAFacetConsumer(c *UiBlockAFacetConsumer) {
	if d == nil {
		return
	}
	if c == nil {
		uiBlockAFacetStates.Delete(d)
		return
	}
	uiBlockAFacetStates.Store(d, c)
}

// uiBlockAFacetConsumerNow returns the attached consumer, if any.
func (d *Driver) uiBlockAFacetConsumerNow() *UiBlockAFacetConsumer {
	if d == nil {
		return nil
	}
	if existing, ok := uiBlockAFacetStates.Load(d); ok {
		if consumer, okConsumer := existing.(*UiBlockAFacetConsumer); okConsumer {
			return consumer
		}
	}
	return nil
}

// NewUiBlockAFacetProducer builds the facet consumer and the real
// producer in one step (the daemon's one-line wiring): the
// consumer's Next defaults to the persistent sink, the producer's
// Sink defaults to the consumer, and the producer is attached on
// the driver so uiBlockToolCallSink feeds it. Leave
// producerOpts.Sink nil — a preset sink bypasses registration.
// Returns both so the daemon can keep the consumer for its
// Responder/OnResolved seams.
func (d *Driver) NewUiBlockAFacetProducer(store UiBlockStore, facetOpts UiBlockAFacetConsumerOptions, producerOpts UiBlockProducerOptions, persist UiBlockPersistOptions) (*UiBlockAFacetConsumer, *UiBlockProducer) {
	if facetOpts.Next == nil && store != nil {
		facetOpts.Next = d.uiBlockPersistSink(store, persist)
	}
	consumer := NewUiBlockAFacetConsumer(facetOpts)
	if producerOpts.Sink == nil {
		producerOpts.Sink = consumer.Sink()
	}
	producer := NewUiBlockProducer(producerOpts)
	consumer.opts.Producer = producer
	d.AttachUiBlockProducer(producer)
	d.AttachUiBlockAFacetConsumer(consumer)
	return consumer, producer
}

// uiBlockARequestKey decodes a prompt requestId (JSON string or
// number) to the consumer's plain-string pending key.
func uiBlockARequestKey(id json.RawMessage) string {
	var text string
	if err := json.Unmarshal(id, &text); err == nil {
		return text
	}
	var num json.Number
	if err := json.Unmarshal(id, &num); err == nil {
		if i, errInt := num.Int64(); errInt == nil {
			return fmt.Sprintf("%d", i)
		}
		return num.String()
	}
	return strings.TrimSpace(string(id))
}

// respondUiBlockAFacetPrompt is the Driver.RespondToPrompt bridge
// (coordinator inserts the call): handled=false means no facet
// pending owns the id and the ACP holds path should run.
func (d *Driver) respondUiBlockAFacetPrompt(id json.RawMessage, answers map[string][]string) (bool, error) {
	consumer := d.uiBlockAFacetConsumerNow()
	if consumer == nil {
		return false, nil
	}
	key := uiBlockARequestKey(id)
	if _, ok := consumer.Pending(key); !ok {
		return false, nil
	}
	// No request context exists on the RespondToPrompt seam
	// (acp precedent); the vault saver needs none beyond
	// cancellation checks.
	_, err := consumer.RespondAnswers(context.Background(), key, answers, UiBlockAResponderInfo{})
	return true, err
}
