package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// UI-block answer transport: the hold that keeps one MCP bridge
// tool call blocked until the app answers its card (lane
// uiblock_transport). This is the Bun chain
//
//	agent -> MCP tools/call -> openbot-tool-router (ask_ui and kin)
//	  -> AttentionRegistry.surfaceUiBlock (card persisted + shown)
//	  -> ... user answers in the app ...
//	  -> respondToPrompt -> client.respond(toolRequest.id, result)
//
// (src/backend/local-mcp-bridge.ts CallToolRequestSchema handler,
// src/backend/agent/openbot-tool-router.ts `openbot` namespace
// dispatch, attention-registry.ts surfaceUiBlock :2553 /
// respondToPrompt :1087, fork pin 5221b9a222). In Bun the tool
// call simply never responds until the answer lands; the Go
// bridge handler (Tool.Call, mcp.go callTool) is synchronous, so
// "holding" here means the handler goroutine blocks in Wait.
//
// Consumers this transport plugs into (both already in
// internal/turns, neither wired in the daemon yet):
//
//   - B (auto-answer/preview-edit): turns.UiBlockAnswerConsumer
//     delivers through turns.UiBlockAnswerTransport
//     Answer(ctx, requestID, answers, preview) and the optional
//     Expire(ctx, requestID). This package deliberately cannot
//     import turns (teamapi imports mcp — agent_tables_writer_mcp.go
//     — so mcp -> turns -> teamapi -> mcp would cycle); the
//     signatures use only stdlib types, so *UiBlockTransportHold
//     satisfies both interfaces structurally. Compile-time proof
//     in uiblock_transport_test.go (package mcp_test).
//   - A (vault/health/location): turns.UiBlockAFacetConsumer
//     delivers through turns.UiBlockAResponder
//     RespondTool(requestID, UiBlockAToolResult{Success, Text}),
//     a type this package cannot name for the same cycle reason.
//     DeliverToolResult below takes the field-identical local
//     UiBlockToolResult; the coordinator adapts in one line with
//     a struct conversion (see the lane report).
//
// One waiter per request id: Wait/Call owns the entry, and the
// first settlement (answer, tool result, expiry, cancel, timeout,
// close) wins. A settlement that lands before Wait is buffered
// for it (the app can answer faster than the bridge goroutine
// schedules); Wait collects exactly once, and a second Wait on
// the same id answers ErrUiBlockTransportUnknownPending — the
// MCP bridge yields exactly one caller per tools/call, which is
// the only waiter this transport is built for. ACP-originated
// holds stay with acp.PendingRequest; Fanout (below) lets the
// coordinator try origins in order.
//
// Timeout honesty (Bun): the 10-minute USER_ANSWER_LIMIT_MS is a
// detach deadline owned by the consumers (turns A arms it as
// UiBlockADetachAfterDefault), and the bridge's 45 s
// LOCAL_MCP_UNEXTENDED_DETACH_MS applies only when the MCP client
// sent no progress token (this bridge sends no progress at all).
// The hold therefore imposes no deadline by default: Options.Timeout
// <= 0 means the caller's context alone governs (the HTTP request
// context, which dies with the client connection). A positive
// Timeout derives a deadline and reports ErrUiBlockTransportTimeout
// distinctly from caller cancellation.

// Sentinel transport errors. UnknownPending / Duplicate / Closed /
// Timeout / Cancelled are the "prompt inactive" family (Bun
// InactiveAttentionRequest -> HTTP 409); InvalidID is the 400
// family. UiBlockStatusMapping folds these together with the
// consumer sentinels registered by the coordinator.
var (
	// ErrUiBlockTransportUnknownPending: no live hold for the id
	// (never registered, already settled, or already waited on).
	ErrUiBlockTransportUnknownPending = errors.New("mcp: ui-block transport: no pending hold for request")
	// ErrUiBlockTransportDuplicate: Register named an id that is
	// already live.
	ErrUiBlockTransportDuplicate = errors.New("mcp: ui-block transport: request already held")
	// ErrUiBlockTransportInvalidID: empty request id.
	ErrUiBlockTransportInvalidID = errors.New("mcp: ui-block transport: request id is empty")
	// ErrUiBlockTransportTimeout: the hold's own Timeout elapsed
	// before any settlement (wraps context.DeadlineExceeded).
	ErrUiBlockTransportTimeout = errors.New("mcp: ui-block transport: answer timeout")
	// ErrUiBlockTransportCancelled: caller context cancelled, or
	// Cancel/CancelAll settled the hold (wraps the caller's
	// context error or the cancel reason when one is given).
	ErrUiBlockTransportCancelled = errors.New("mcp: ui-block transport: hold cancelled")
	// ErrUiBlockTransportClosed: any use after Close.
	ErrUiBlockTransportClosed = errors.New("mcp: ui-block transport: hold closed")
)

// UiBlockToolResult is the A-facet delivery payload, field-identical
// to turns.UiBlockAToolResult (Success mirrors the Bun
// DynamicToolResult success flag — false only for expired; Text is
// its JSON payload verbatim). The identical layout makes the
// coordinator's adapter a plain conversion:
//
//	r := turns.UiBlockAResponderFunc(func(id string, res turns.UiBlockAToolResult) {
//	    _ = hold.DeliverToolResult(id, mcp.UiBlockToolResult(res))
//	})
type UiBlockToolResult struct {
	Success bool
	Text    string
}

// UiBlockTransportResult is the settled outcome one Wait returns.
// Exactly one delivery shape is populated: Answers/Preview for a B
// delivery (empty Answers with no Preview is a skip/closed),
// Text/Success for an A delivery, or Expired for an expiry. A
// settlement by cancellation/timeout/close returns an error
// instead, with the zero result.
type UiBlockTransportResult struct {
	RequestID string
	Answers   map[string][]string
	Preview   *string
	Text      string
	Success   bool
	Expired   bool
}

// UiBlockAnswerTransport mirrors turns.UiBlockAnswerTransport
// (see the file header for why it is redeclared here).
type UiBlockAnswerTransport interface {
	Answer(ctx context.Context, requestID string, answers map[string][]string, preview *string) error
}

// UiBlockExpireTransport mirrors turns.UiBlockExpireTransport.
type UiBlockExpireTransport interface {
	Expire(ctx context.Context, requestID string) error
}

// UiBlockTransportHoldOptions builds a UiBlockTransportHold.
// Timeout <= 0 imposes no transport deadline (caller context
// governs — see the file header). Logf, when set, receives
// deliveries that found no waiter (a lost answer must be visible,
// never silent; the return error still carries it).
type UiBlockTransportHoldOptions struct {
	Timeout time.Duration
	Logf    func(format string, args ...any)
}

type uiBlockTransportPending struct {
	done   chan struct{}
	result UiBlockTransportResult
	err    error
}

// UiBlockTransportHold is the registry of blocked tool calls,
// keyed by request id (the producer's toolCallID / the id the
// bridge tool minted). Safe for concurrent use; the zero value is
// not usable — build with NewUiBlockTransportHold.
type UiBlockTransportHold struct {
	timeout time.Duration
	logf    func(format string, args ...any)

	mu      sync.Mutex
	pending map[string]*uiBlockTransportPending
	// settled holds delivered-but-uncollected entries: a delivery
	// that lands between Register and Wait (the app answering
	// faster than the bridge goroutine reaches Wait) must not be
	// lost. Wait collects (removes) its entry exactly once;
	// CancelAll/Close sweep whatever was never collected.
	settled map[string]*uiBlockTransportPending
	closed  bool
}

// NewUiBlockTransportHold builds an empty hold.
func NewUiBlockTransportHold(opts UiBlockTransportHoldOptions) *UiBlockTransportHold {
	return &UiBlockTransportHold{
		timeout: opts.Timeout,
		logf:    opts.Logf,
		pending: make(map[string]*uiBlockTransportPending),
		settled: make(map[string]*uiBlockTransportPending),
	}
}

func (h *UiBlockTransportHold) logLine(format string, args ...any) {
	if h != nil && h.logf != nil {
		h.logf(format, args...)
	}
}

// Register opens the hold for requestID without waiting. The
// caller pairs it with exactly one Wait (or Call, which does
// both). An empty id is ErrUiBlockTransportInvalidID; a live id
// is ErrUiBlockTransportDuplicate (the first hold keeps the id —
// Bun pending prompts are single-consumption).
func (h *UiBlockTransportHold) Register(requestID string) error {
	if requestID == "" {
		return ErrUiBlockTransportInvalidID
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrUiBlockTransportClosed
	}
	if _, live := h.pending[requestID]; live {
		return fmt.Errorf("%w: %s", ErrUiBlockTransportDuplicate, requestID)
	}
	if _, done := h.settled[requestID]; done {
		return fmt.Errorf("%w: %s", ErrUiBlockTransportDuplicate, requestID)
	}
	h.pending[requestID] = &uiBlockTransportPending{done: make(chan struct{})}
	return nil
}

// Pending reports whether a live hold waits on requestID.
func (h *UiBlockTransportHold) Pending(requestID string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, live := h.pending[requestID]
	return live
}

// Len is the number of live holds.
func (h *UiBlockTransportHold) Len() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pending)
}

// Closed reports whether Close has run.
func (h *UiBlockTransportHold) Closed() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// Wait blocks until the hold for requestID settles or ctx ends,
// then collects the settlement (exactly one Wait per id; a
// second finds nothing). A delivery that lands before Wait is
// buffered in the settled set and returned immediately — the
// app can answer faster than the bridge goroutine schedules.
// Timeout and cancellation settle the entry (exactly-once) so a
// late delivery answers ErrUiBlockTransportUnknownPending
// instead of landing nowhere: the consumer then keeps its card
// pending and the answer can be retried through whichever
// origin still owns it.
func (h *UiBlockTransportHold) Wait(ctx context.Context, requestID string) (UiBlockTransportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if requestID == "" {
		return UiBlockTransportResult{}, ErrUiBlockTransportInvalidID
	}
	h.mu.Lock()
	if settled, done := h.settled[requestID]; done {
		delete(h.settled, requestID)
		h.mu.Unlock()
		return settled.result, settled.err
	}
	entry, live := h.pending[requestID]
	closed := h.closed
	h.mu.Unlock()
	if !live {
		if closed {
			return UiBlockTransportResult{}, ErrUiBlockTransportClosed
		}
		return UiBlockTransportResult{}, fmt.Errorf("%w: %s", ErrUiBlockTransportUnknownPending, requestID)
	}
	waitCtx := ctx
	var cancel context.CancelFunc
	if h.timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, h.timeout)
		defer cancel()
	}
	select {
	case <-entry.done:
		h.collect(requestID, entry)
		return entry.result, entry.err
	case <-waitCtx.Done():
		// Classify by origin: a done parent is a cancellation,
		// otherwise our own derived deadline fired.
		var waitErr error
		if ctx.Err() != nil {
			waitErr = fmt.Errorf("%w: %w", ErrUiBlockTransportCancelled, ctx.Err())
		} else {
			waitErr = fmt.Errorf("%w: %w", ErrUiBlockTransportTimeout, context.DeadlineExceeded)
		}
		if h.settle(requestID, UiBlockTransportResult{}, waitErr) {
			h.collect(requestID, entry)
			return UiBlockTransportResult{}, waitErr
		}
		<-entry.done
		h.collect(requestID, entry)
		return entry.result, entry.err
	}
}

// collect removes a settled entry the waiter has taken.
func (h *UiBlockTransportHold) collect(requestID string, entry *uiBlockTransportPending) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if current, ok := h.settled[requestID]; ok && current == entry {
		delete(h.settled, requestID)
	}
}

// Call is Register + Wait in one step (the bridge tool handler's
// shape). A Register failure never blocks.
func (h *UiBlockTransportHold) Call(ctx context.Context, requestID string) (UiBlockTransportResult, error) {
	if err := h.Register(requestID); err != nil {
		return UiBlockTransportResult{}, err
	}
	return h.Wait(ctx, requestID)
}

// settle claims the single settlement of requestID and buffers
// it for the (single) Wait to collect. False means the entry was
// absent (unknown or already settled). The write to the entry
// happens-before close(done), so Wait may read it after <-done
// without the lock.
func (h *UiBlockTransportHold) settle(requestID string, result UiBlockTransportResult, err error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, live := h.pending[requestID]
	if !live {
		return false
	}
	entry.result = result
	entry.err = err
	delete(h.pending, requestID)
	h.settled[requestID] = entry
	close(entry.done)
	return true
}

func (h *UiBlockTransportHold) settleOrUnknown(requestID string, result UiBlockTransportResult) error {
	if requestID == "" {
		return ErrUiBlockTransportInvalidID
	}
	if h.settle(requestID, result, nil) {
		return nil
	}
	h.logLine("mcp: ui-block delivery without waiter request=%s expired=%v", requestID, result.Expired)
	if h.Closed() {
		return ErrUiBlockTransportClosed
	}
	return fmt.Errorf("%w: %s", ErrUiBlockTransportUnknownPending, requestID)
}

// Answer implements UiBlockAnswerTransport (the B consumer's
// delivery): the validated answer map (preview already split off
// by the consumer) plus the edited preview when one applied.
// Answers are deep-copied so later caller mutation cannot rewrite
// the settled result. An empty map is a skip — still a settlement.
func (h *UiBlockTransportHold) Answer(ctx context.Context, requestID string, answers map[string][]string, preview *string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUiBlockTransportCancelled, err)
	}
	var previewCopy *string
	if preview != nil {
		v := *preview
		previewCopy = &v
	}
	return h.settleOrUnknown(requestID, UiBlockTransportResult{
		RequestID: requestID,
		Answers:   copyUiBlockAnswers(answers),
		Preview:   previewCopy,
		Success:   true,
	})
}

// Expire implements UiBlockExpireTransport: settles the hold as
// expired (Success false, mirroring the A consumer's expired tool
// result), which is how a turn-end expiry releases a blocked
// bridge tool call instead of hanging it.
func (h *UiBlockTransportHold) Expire(ctx context.Context, requestID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUiBlockTransportCancelled, err)
	}
	return h.settleOrUnknown(requestID, UiBlockTransportResult{
		RequestID: requestID,
		Success:   false,
		Expired:   true,
	})
}

// DeliverToolResult settles the hold with one A-facet tool result
// (see UiBlockToolResult for the coordinator's one-line adapter
// from turns.UiBlockAResponder).
func (h *UiBlockTransportHold) DeliverToolResult(requestID string, result UiBlockToolResult) error {
	return h.settleOrUnknown(requestID, UiBlockTransportResult{
		RequestID: requestID,
		Text:      result.Text,
		Success:   result.Success,
	})
}

// Cancel settles one hold with ErrUiBlockTransportCancelled
// (joined with reason when given, so errors.Is finds both).
// Returns false when no live hold owned the id. Turn-end cleanup
// (Bun #expirePrompt on client clear / turn cancel) calls this
// per pending or CancelAll.
func (h *UiBlockTransportHold) Cancel(requestID string, reason error) bool {
	if requestID == "" {
		return false
	}
	err := ErrUiBlockTransportCancelled
	if reason != nil {
		err = errors.Join(ErrUiBlockTransportCancelled, reason)
	}
	return h.settle(requestID, UiBlockTransportResult{}, fmt.Errorf("%w: %s", err, requestID))
}

// CancelAll settles every live hold as cancelled, sweeps any
// delivered-but-uncollected settlements, and returns how many
// live holds were released.
func (h *UiBlockTransportHold) CancelAll(reason error) int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	ids := make([]string, 0, len(h.pending))
	for id := range h.pending {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	n := 0
	for _, id := range ids {
		if h.Cancel(id, reason) {
			n++
		}
	}
	h.mu.Lock()
	h.settled = make(map[string]*uiBlockTransportPending)
	h.mu.Unlock()
	return n
}

// Close settles every live hold (ErrUiBlockTransportClosed) and
// refuses new registrations. Idempotent. The daemon calls it at
// shutdown after expiring/abandoning what it owns — in-flight
// bridge HTTP handlers then return the closed error to their
// (already dying) clients instead of hanging.
func (h *UiBlockTransportHold) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	ids := make([]string, 0, len(h.pending))
	for id := range h.pending {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.settle(id, UiBlockTransportResult{}, fmt.Errorf("%w: %s", ErrUiBlockTransportClosed, id))
	}
	h.mu.Lock()
	h.settled = make(map[string]*uiBlockTransportPending)
	h.mu.Unlock()
}

func copyUiBlockAnswers(answers map[string][]string) map[string][]string {
	if answers == nil {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(answers))
	for key, values := range answers {
		out[key] = append([]string(nil), values...)
	}
	return out
}

// UiBlockTransportFanout tries several answer transports in order
// (the two-origin problem: a B-consumer card may be held by this
// MCP hold or by an ACP pending request, and the consumer has one
// transport slot). The first success wins; when every transport
// refuses, the errors are joined (errors.Is still finds each
// sentinel). An empty fanout refuses with UnknownPending.
type UiBlockTransportFanout struct {
	Transports []UiBlockAnswerTransport
	Logf       func(format string, args ...any)
}

func (f UiBlockTransportFanout) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// Answer implements UiBlockAnswerTransport.
func (f UiBlockTransportFanout) Answer(ctx context.Context, requestID string, answers map[string][]string, preview *string) error {
	var errs []error
	for i, transport := range f.Transports {
		if transport == nil {
			continue
		}
		if err := transport.Answer(ctx, requestID, answers, preview); err != nil {
			f.logf("mcp: ui-block fanout answer transport=%d request=%s: %v", i, requestID, err)
			errs = append(errs, err)
			continue
		}
		return nil
	}
	if len(errs) == 0 {
		return fmt.Errorf("%w: %s", ErrUiBlockTransportUnknownPending, requestID)
	}
	return errors.Join(errs...)
}

// Expire implements UiBlockExpireTransport: transports with an
// expire seam get Expire; the rest get the empty (skip-shaped)
// answer, the B consumer's own fallback for transports without
// one (uiblock_b_facets.go sendDelivery).
func (f UiBlockTransportFanout) Expire(ctx context.Context, requestID string) error {
	var errs []error
	for i, transport := range f.Transports {
		if transport == nil {
			continue
		}
		var err error
		if exp, ok := transport.(UiBlockExpireTransport); ok && exp != nil {
			err = exp.Expire(ctx, requestID)
		} else {
			err = transport.Answer(ctx, requestID, map[string][]string{}, nil)
		}
		if err != nil {
			f.logf("mcp: ui-block fanout expire transport=%d request=%s: %v", i, requestID, err)
			errs = append(errs, err)
			continue
		}
		return nil
	}
	if len(errs) == 0 {
		return fmt.Errorf("%w: %s", ErrUiBlockTransportUnknownPending, requestID)
	}
	return errors.Join(errs...)
}

// UiBlockTransportError is an answer error with its mapped HTTP
// status (the route layer's *teamapi.Error shape lives across the
// import cycle; the coordinator converts Status + Err there).
type UiBlockTransportError struct {
	Status int
	Err    error
}

func (e *UiBlockTransportError) Error() string { return e.Err.Error() }
func (e *UiBlockTransportError) Unwrap() error { return e.Err }

// UiBlockStatusMapping maps answer errors to the Bun respond
// statuses (route-agents.ts inactiveAsConflict/refusedPromptAnswer
// over attention-registry.ts): inactive or already-claimed prompt
// -> 409, invalid answer -> 400, unprivileged answer to a
// privileged action -> 403. The transport's own sentinels always
// map (UnknownPending/Duplicate/Closed/Timeout/Cancelled -> 409,
// InvalidID -> 400); the coordinator registers the turns consumer
// sentinels (ErrUiBlockBNotPending/ErrUiBlockBClaimed/
// ErrUiBlockAUnknownPending/ErrUiBlockABusy as Conflict,
// ErrUiBlockBInvalidAnswer/ErrUiBlockAInvalidAnswer as Invalid,
// ErrUiBlockBForbidden/ErrUiBlockANotPrivileged as Forbidden) —
// this package cannot name them (import cycle, file header).
type UiBlockStatusMapping struct {
	Conflict  []error
	Invalid   []error
	Forbidden []error
}

func anyIs(err error, sentinels []error) bool {
	for _, sentinel := range sentinels {
		if sentinel != nil && errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// Status maps err to its HTTP status: 204 for nil (the respond
// routes' success), 403/400/409 per above, 500 for anything
// unmapped (the teamapi dispatch generic host_error).
func (m UiBlockStatusMapping) Status(err error) int {
	if err == nil {
		return http.StatusNoContent
	}
	var mapped *UiBlockTransportError
	if errors.As(err, &mapped) && mapped.Status != 0 {
		return mapped.Status
	}
	switch {
	case anyIs(err, m.Forbidden):
		return http.StatusForbidden
	case anyIs(err, m.Invalid):
		return http.StatusBadRequest
	case anyIs(err, m.Conflict),
		anyIs(err, []error{
			ErrUiBlockTransportUnknownPending,
			ErrUiBlockTransportDuplicate,
			ErrUiBlockTransportTimeout,
			ErrUiBlockTransportCancelled,
			ErrUiBlockTransportClosed,
		}):
		return http.StatusConflict
	case anyIs(err, []error{ErrUiBlockTransportInvalidID}):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// Wrap maps err through Status and returns it as a
// *UiBlockTransportError (nil stays nil).
func (m UiBlockStatusMapping) Wrap(err error) error {
	if err == nil {
		return nil
	}
	return &UiBlockTransportError{Status: m.Status(err), Err: err}
}

// Capability names of the five answer facets (the pinned
// *-v1 contracts). The strings mirror teamapi's UiBlock*Capability
// consts verbatim; they are restated here because teamapi imports
// this package (file header) — a drift test in
// uiblock_transport_test.go pins them equal.
const (
	UiBlockVaultCapability       = "ui-block-vault-v1"
	UiBlockHealthCapability      = "ui-block-health-v1"
	UiBlockLocationCapability    = "ui-block-location-v1"
	UiBlockAutoAnswerCapability  = "ui-block-auto-answer-v1"
	UiBlockPreviewEditCapability = "ui-block-preview-edit-v1"
)

// UiBlockFacetCapabilities returns the five facet capability names
// in contract order (a copy; callers may mutate it).
func UiBlockFacetCapabilities() []string {
	return []string{
		UiBlockVaultCapability,
		UiBlockHealthCapability,
		UiBlockLocationCapability,
		UiBlockAutoAnswerCapability,
		UiBlockPreviewEditCapability,
	}
}

// UiBlockCapabilityAnnouncer is the one-method seam
// WithUiBlockCapabilities announces through. *teamapi.Router does
// not implement it today (announcing lives behind the router's
// setAnnouncedLocked); the coordinator adds the three-line method
// to teamapi (lane report) — until then this gate is exercised by
// tests only and the host announces none of the five.
type UiBlockCapabilityAnnouncer interface {
	AnnounceUiBlockCapabilities(names []string)
}

// UiBlockTransportWiring states which answer consumers the
// coordinator actually attached. The bools are computed there
// (consumer != nil) because this package cannot name the turns
// consumer types (import cycle, file header): ConsumerA covers
// vault/health/location (turns.UiBlockAFacetConsumer), ConsumerB
// covers auto-answer/preview-edit (turns.UiBlockAnswerConsumer).
type UiBlockTransportWiring struct {
	ConsumerA bool
	ConsumerB bool
}

// WithUiBlockCapabilities announces the facets whose full chain —
// this transport hold plus the answering consumer — is wired:
// vault/health/location with ConsumerA, auto-answer/preview-edit
// with ConsumerB. A nil/closed hold or a nil announcer announces
// nothing (the honest pre-wiring state: cards whose answers go
// nowhere must never be advertised — uiblocks_ext.go header). It
// returns the announced names, for the daemon to log.
func WithUiBlockCapabilities(announcer UiBlockCapabilityAnnouncer, hold *UiBlockTransportHold, wiring UiBlockTransportWiring) []string {
	if announcer == nil || hold == nil || hold.Closed() {
		return nil
	}
	names := []string{}
	if wiring.ConsumerA {
		names = append(names, UiBlockVaultCapability, UiBlockHealthCapability, UiBlockLocationCapability)
	}
	if wiring.ConsumerB {
		names = append(names, UiBlockAutoAnswerCapability, UiBlockPreviewEditCapability)
	}
	if len(names) == 0 {
		return nil
	}
	announcer.AnnounceUiBlockCapabilities(names)
	return names
}
