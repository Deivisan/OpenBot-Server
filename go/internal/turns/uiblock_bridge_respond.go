package turns

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// The RespondToPrompt bridge for ui-block cards (lane
// uiblock_bridge, C6 + C6b of docs/lanes/
// uiblock_transport.md).
//
// Why a wrapper instead of editing RespondToPrompt in place:
// Driver.RespondToPrompt(id, answers) — turns.go, coordinator-
// owned — carries no responder identity, and consumer B's
// contract needs one (peer claim + privileged check, Bun
// PromptResponder). The signature therefore cannot express the
// B bridge honestly, so this file delivers the alternative
// wrapper pair the lane brief asks for:
//
//   - RespondUiBlockBridgePrompt: the legacy seam (no info).
//     A resolves exactly as the pre-existing
//     respondUiBlockAFacetPrompt did (UiBlockAResponderInfo{}
//     — HasInfo false = local privileged responder, the A
//     lane's established reading). B resolves fail-closed
//     (Privileged false, no peer): non-privileged cards
//     answer, privileged actions refuse 403. Asymmetry is
//     deliberate and documented: A's reading pre-exists this
//     lane; widening B to "legacy = privileged" would let any
//     caller of the info-less seam answer privileged B cards.
//   - RespondUiBlockBridgePromptWithInfo: the route seam.
//     Takes ctx + teamapi.UiBlockBridgeResponderInfo (derived
//     by teamapi.UiBlockBridgeResponderForRequest from the
//     authenticated peer — Bun route-agents.ts:361). This is
//     the method the coordinator wires into pending_inputs.go
//     behind teamapi.UiBlockPromptBridge; until that line
//     lands the route keeps calling the legacy RespondToPrompt
//     and the first coordinator line below (insert at the top
//     of RespondToPrompt) still gains A fully and B
//     fail-closed.
//
// Ownership order mirrors Bun respondToPrompt's dispatch:
// facet consumers first (A vault/health/location, then B
// auto-answer/preview-edit — their pending keyspaces are
// disjoint by construction: A registers only facet blocks, B
// refuses facet blocks with ErrUiBlockBUnsupportedFacet), the
// ACP holds only when neither consumer owns the id
// (handled == false). Errors return wrapped in
// *UiBlockBridgeError carrying the mapped HTTP status
// (UiBlockBridgeHTTPStatus) so the route layer can render
// 409/400/403 without importing turns — teamapi reads it
// through UiBlockBridgeErrorStatus.

// uiBlockAnswerConsumerStates is the per-driver consumer-B
// slot (the uiBlockAFacetStates precedent, kept out of the
// Driver struct in turns.go).
var uiBlockAnswerConsumerStates sync.Map // *Driver -> *UiBlockAnswerConsumer

// AttachUiBlockAnswerConsumer registers the consumer-B the
// respond bridge consults. A nil consumer detaches (the bridge
// then resolves A only, and B cards fall through to the ACP
// holds — honest only while B is unwired, which is also why
// the daemon must not announce the B facets before attaching).
// Safe for concurrent use; call once at startup.
func (d *Driver) AttachUiBlockAnswerConsumer(c *UiBlockAnswerConsumer) {
	if d == nil {
		return
	}
	if c == nil {
		uiBlockAnswerConsumerStates.Delete(d)
		return
	}
	uiBlockAnswerConsumerStates.Store(d, c)
}

// uiBlockAnswerConsumerNow returns the attached consumer-B, if
// any.
func (d *Driver) uiBlockAnswerConsumerNow() *UiBlockAnswerConsumer {
	if d == nil {
		return nil
	}
	if existing, ok := uiBlockAnswerConsumerStates.Load(d); ok {
		if consumer, okConsumer := existing.(*UiBlockAnswerConsumer); okConsumer {
			return consumer
		}
	}
	return nil
}

// UiBlockBridgeError is a bridge answer error with its mapped
// HTTP status (Bun route-agents.ts refusedPromptAnswer over
// attention-registry.ts: inactive/already-claimed → 409,
// invalid answer → 400, unprivileged answer to a privileged
// action → 403). teamapi extracts the status through
// UiBlockBridgeErrorStatus (the HTTPStatus method), never by
// importing turns.
type UiBlockBridgeError struct {
	Status int
	Err    error
}

func (e *UiBlockBridgeError) Error() string { return e.Err.Error() }
func (e *UiBlockBridgeError) Unwrap() error { return e.Err }

// HTTPStatus implements the carrier teamapi reads.
func (e *UiBlockBridgeError) HTTPStatus() int { return e.Status }

// UiBlockBridgeHTTPStatus maps a consumer/transport answer
// error to its HTTP status: 204 for nil, 403 for the
// not-privileged/forbidden sentinels, 400 for invalid answers
// (and empty transport ids), 409 for unknown/already-claimed/
// busy/closed pendings and settled transport holds, 500 for
// anything unmapped (the dispatcher's generic host_error).
// The mcp transport sentinels map alongside the turns
// consumer sentinels so a fanout delivery failure arriving
// through consumer B still reads 409/400, not 500.
func UiBlockBridgeHTTPStatus(err error) int {
	if err == nil {
		return http.StatusNoContent
	}
	var carrier *UiBlockBridgeError
	if errors.As(err, &carrier) && carrier.Status != 0 {
		return carrier.Status
	}
	switch {
	case errors.Is(err, ErrUiBlockANotPrivileged),
		errors.Is(err, ErrUiBlockBForbidden):
		return http.StatusForbidden
	case errors.Is(err, ErrUiBlockAInvalidAnswer),
		errors.Is(err, ErrUiBlockBInvalidAnswer),
		errors.Is(err, mcp.ErrUiBlockTransportInvalidID):
		return http.StatusBadRequest
	case errors.Is(err, ErrUiBlockAUnknownPending),
		errors.Is(err, ErrUiBlockABusy),
		errors.Is(err, ErrUiBlockBNotPending),
		errors.Is(err, ErrUiBlockBClaimed),
		errors.Is(err, ErrUiBlockBNoAutoAnswer),
		errors.Is(err, ErrUiBlockBClosed),
		errors.Is(err, ErrUiBlockBUnsupportedFacet),
		errors.Is(err, acp.ErrUnknownHeld),
		errors.Is(err, mcp.ErrUiBlockTransportUnknownPending),
		errors.Is(err, mcp.ErrUiBlockTransportDuplicate),
		errors.Is(err, mcp.ErrUiBlockTransportTimeout),
		errors.Is(err, mcp.ErrUiBlockTransportCancelled),
		errors.Is(err, mcp.ErrUiBlockTransportClosed):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func uiBlockBridgeWrap(err error) error {
	if err == nil {
		return nil
	}
	return &UiBlockBridgeError{Status: UiBlockBridgeHTTPStatus(err), Err: err}
}

// RespondUiBlockBridgePrompt is the legacy-seam wrapper (no
// responder info — see the file header for the deliberate
// A/B asymmetry). handled == false means no ui-block consumer
// owns the id and the caller should run the ACP holds path.
func (d *Driver) RespondUiBlockBridgePrompt(id json.RawMessage, answers map[string][]string) (bool, error) {
	return d.RespondUiBlockBridgePromptWithInfo(context.Background(), id, answers, teamapi.UiBlockBridgeResponderInfo{})
}

// RespondUiBlockBridgePromptWithInfo resolves one ui-block
// answer through consumers A then B with the route-derived
// responder info (see the file header). handled == false,
// err == nil means no consumer owns the id (the ACP holds path
// should run). A handled answer that fails validation returns
// handled == true with a *UiBlockBridgeError — the card stays
// pending in the consumer, so the route must NOT fall through
// to the ACP path (Bun throws before deleting the pending).
func (d *Driver) RespondUiBlockBridgePromptWithInfo(ctx context.Context, id json.RawMessage, answers map[string][]string, info teamapi.UiBlockBridgeResponderInfo) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil {
		return false, nil
	}
	key := uiBlockARequestKey(id)
	if consumerA := d.uiBlockAFacetConsumerNow(); consumerA != nil {
		if _, ok := consumerA.Pending(key); ok {
			_, err := consumerA.RespondAnswers(ctx, key, answers, UiBlockAResponderInfo{
				Privileged: info.Privileged,
				HasInfo:    info.HasInfo,
			})
			return true, uiBlockBridgeWrap(err)
		}
	}
	if consumerB := d.uiBlockAnswerConsumerNow(); consumerB != nil {
		if _, ok := consumerB.Pending(key); ok {
			_, err := consumerB.Answer(ctx, UiBlockBAnswerRequest{
				RequestID:  key,
				PeerID:     info.PeerID,
				PeerName:   info.PeerName,
				Privileged: info.Privileged,
				Answers:    answers,
			})
			return true, uiBlockBridgeWrap(err)
		}
	}
	return false, nil
}
