package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
)

// Transport adapters for the answer consumers (lane
// uiblock_bridge, closing the transport half of C4 in
// docs/lanes/uiblock_transport.md).
//
// Import-cycle note, why these adapters live in turns: mcp
// cannot import turns (teamapi imports mcp; turns imports
// teamapi), so the mcp lane shipped the hold with a
// field-identical payload type and left the one-line A adapter
// to the coordinator. Here the cycle is safe — mcp imports
// only acp — so turns can name *mcp.UiBlockTransportHold
// directly and the coordinator's daemon wiring shrinks to
// passing the hold in.
//
//   - NewUiBlockAResponder adapts the hold to consumer A's
//     UiBlockAResponder (vault/health/location tool results).
//   - UiBlockACPAnswerTransport adapts the driver's live ACP
//     clients to consumer B's UiBlockAnswerTransport, so a
//     card whose tool call arrived over ACP (observed via
//     tool_call, no MCP waiter) still delivers through
//     Client.RespondToPrompt instead of failing against the
//     MCP hold. Combined through mcp.UiBlockTransportFanout
//     (UiBlockFanoutTransport), the single B transport slot
//     serves both origins — MCP first (the bridge waiter is
//     the blocked call in the bridge case), ACP second.
//     Answering an MCP-originated card through the ACP leg
//     cannot happen: no ACP client holds that id, every
//     client answers ErrUnknownHeld, and the fanout has
//     already succeeded on the MCP leg. The reverse order
//     would be equally safe; MCP-first matches where the
//     blocked goroutine most often waits.

// NewUiBlockAResponder adapts a UiBlockTransportHold to
// consumer A's UiBlockAResponder: each facet tool result
// settles the hold for its request id (mcp.UiBlockToolResult
// is field-identical to UiBlockAToolResult, so the conversion
// is exact). A nil hold yields a responder that drops
// deliveries (resolution still happens in the consumer and is
// reported through OnResolved — the consumer's own nil-
// responder degradation, kept honest rather than panicking).
// A delivery error (no waiter) is dropped by the responder
// seam's no-error shape; the hold logs it (UiBlockTransportHold
// Logf), so a lost answer stays visible.
func NewUiBlockAResponder(hold *mcp.UiBlockTransportHold) UiBlockAResponder {
	return UiBlockAResponderFunc(func(requestID string, result UiBlockAToolResult) {
		if hold == nil {
			return
		}
		_ = hold.DeliverToolResult(requestID, mcp.UiBlockToolResult(result))
	})
}

// uiBlockACPAnswerTransport delivers B-consumer answers to
// whichever live ACP client holds the prompt. clients is a
// snapshot func (Driver.liveClients) so the adapter tracks
// turns starting and ending without a registration lifecycle.
type uiBlockACPAnswerTransport struct {
	clients func() []*acp.Client
	logf    func(format string, args ...any)
}

func (t uiBlockACPAnswerTransport) log(format string, args ...any) {
	if t.logf != nil {
		t.logf(format, args...)
	}
}

// Answer implements UiBlockAnswerTransport. The preview the
// consumer split off rides back in the answers map under
// "_preview" (the ACP prompt reply carries no separate
// preview field; the B consumer re-splits it on its side of
// the Bun chain, and an ACP-held card's agent reads the
// edited draft from the answer map). Request ids reach this
// adapter in consumer string form: try the JSON-string form
// first, then the bare numeric form (acp.pendingKey parses
// numbers before strings, and uiBlockARequestKey renders
// numeric pending ids unquoted). All clients refusing with
// ErrUnknownHeld collapses to ErrUiBlockBNotPending so the
// fanout and the bridge status mapping read it as the usual
// inactive-prompt conflict; any other error is returned
// wrapped (the consumer releases its claim for retry).
func (t uiBlockACPAnswerTransport) Answer(ctx context.Context, requestID string, answers map[string][]string, preview *string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	payload := answers
	if preview != nil {
		payload = make(map[string][]string, len(answers)+1)
		for key, values := range answers {
			payload[key] = values
		}
		payload["_preview"] = []string{*preview}
	}
	ids := []json.RawMessage{uiBlockACPRequestID(requestID)}
	if _, err := strconv.ParseInt(requestID, 10, 64); err == nil {
		ids = append(ids, json.RawMessage(requestID))
	}
	var errs []error
	for _, client := range t.clients() {
		if client == nil {
			continue
		}
		for _, id := range ids {
			err := client.RespondToPrompt(id, payload)
			if err == nil {
				return nil
			}
			if !errors.Is(err, acp.ErrUnknownHeld) {
				t.log("turns: ui-block ACP answer delivery request=%s: %v", requestID, err)
				errs = append(errs, err)
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %s: %w", ErrUiBlockBNotPending, requestID, errors.Join(errs...))
	}
	return fmt.Errorf("%w: %s", ErrUiBlockBNotPending, requestID)
}

// Expire deliberately absent: ACP prompt holds have no expire
// seam (turn-end cancellation releases them), so the fanout's
// fallback (empty-answer skip) applies — documented in
// uiblock_bridge_respond.go's consumer wiring notes.

// uiBlockACPRequestID renders a consumer request id as the
// JSON string the ACP pending key expects.
func uiBlockACPRequestID(requestID string) json.RawMessage {
	encoded, _ := json.Marshal(requestID)
	return encoded
}

// UiBlockACPAnswerTransport returns the B-transport adapter
// over this driver's live ACP clients (see the file header).
// Safe on a nil Driver (no clients: every answer refuses with
// ErrUiBlockBNotPending).
func (d *Driver) UiBlockACPAnswerTransport() UiBlockAnswerTransport {
	return uiBlockACPAnswerTransport{
		clients: func() []*acp.Client {
			if d == nil {
				return nil
			}
			return d.liveClients()
		},
	}
}

// UiBlockFanoutTransport composes the MCP hold and the ACP
// adapter into consumer B's single transport slot
// (mcp.UiBlockTransportFanout): the MCP hold first, ACP
// second. A nil hold leaves the ACP leg alone. The result
// satisfies both mcp.UiBlockAnswerTransport and turns'
// UiBlockAnswerTransport structurally (identical signatures) —
// asserted in the tests.
func (d *Driver) UiBlockFanoutTransport(hold *mcp.UiBlockTransportHold) UiBlockAnswerTransport {
	transports := make([]mcp.UiBlockAnswerTransport, 0, 2)
	if hold != nil {
		transports = append(transports, hold)
	}
	transports = append(transports, d.UiBlockACPAnswerTransport())
	return mcp.UiBlockTransportFanout{Transports: transports}
}
