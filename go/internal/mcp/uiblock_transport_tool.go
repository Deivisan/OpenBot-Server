package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
)

// Bridge tools for the ui-block facets: the MCP-originated half
// of the Bun chain (local-mcp-bridge.ts tools/call ->
// openbot-tool-router namespace "openbot" -> surfaceUiBlock ->
// hold -> respond). UiBlockTransportHold.Tool builds the bridge
// Tool whose Call:
//
//  1. mints (or takes) the request id the producer will key the
//     pending card by — the same id the app later answers;
//  2. runs Surface, the coordinator's hook that derives+persist
//     the card through turns.UiBlockProducer and registers it
//     with the answer consumers (Bun persists before holding;
//     turns consumers register on the producer sink, so Surface
//     is normally one ObserveToolCall with this request id);
//  3. blocks in Wait until a consumer delivers the answer
//     through the hold (Answer / DeliverToolResult / Expire), the
//     caller's context dies, or the hold's Timeout elapses;
//  4. returns the settled result as the tool value the agent
//     reads (bridge callTool marshals it to one JSON text block).
//
// A Surface error settles the hold as cancelled and returns the
// error (the bridge turns it into an isError result — the agent
// sees the refusal and can correct its arguments, the Bun
// openBotToolFailure shape). A nil Surface holds without ever
// showing a card: honest only for callers that surface through
// another path before calling; the coordinator wiring surfaces
// here (lane report).
//
// Activation condition (why no such tool is registered by this
// lane): Surface needs (agentID, threadID, turnID) to derive and
// persist the question_prompt card, but the bridge today carries
// only agentID in the call context (mcp_identity.go) and the tool
// list is frozen when daemon.go builds the bridge, before the
// turns producer exists. Until the coordinator threads the turn
// binding into the identity hook and registers these tools, the
// host must not offer them — and must not announce the facets.

// UiBlockTransportToolDef defines one hold-backed bridge tool.
type UiBlockTransportToolDef struct {
	Name        string
	Description string
	InputSchema map[string]any
	// RequestID derives the pending key from the call arguments.
	// Nil mints a random 128-bit hex id per call. The id must be
	// unique among live holds (the producer's toolCallID in the
	// coordinator's Surface hook is normally this same value).
	RequestID func(ctx context.Context, args map[string]any) string
	// Surface runs after Register and before Wait: derive +
	// persist + register-with-consumers for requestID. It receives
	// the call context (agent identity rides it — see
	// AgentIdentityFromContext) and the raw tool arguments.
	Surface func(ctx context.Context, requestID string, args map[string]any) error
}

// Tool builds the bridge Tool for def on this hold.
func (h *UiBlockTransportHold) Tool(def UiBlockTransportToolDef) Tool {
	return Tool{
		Name:        def.Name,
		Description: def.Description,
		InputSchema: def.InputSchema,
		Call: func(ctx context.Context, args map[string]any) (any, error) {
			if ctx == nil {
				ctx = context.Background()
			}
			if args == nil {
				args = map[string]any{}
			}
			requestID := ""
			if def.RequestID != nil {
				requestID = def.RequestID(ctx, args)
			}
			if requestID == "" {
				requestID = mintUiBlockTransportRequestID()
			}
			if err := h.Register(requestID); err != nil {
				return nil, err
			}
			if def.Surface != nil {
				if err := def.Surface(ctx, requestID, args); err != nil {
					h.Cancel(requestID, err)
					return nil, err
				}
			}
			result, err := h.Wait(ctx, requestID)
			if err != nil {
				return nil, err
			}
			return uiBlockTransportToolValue(result), nil
		},
	}
}

func mintUiBlockTransportRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is a broken host; an empty id would
		// silently collide, so surface it as a constant that
		// Register will reject as duplicate on the second call
		// rather than minting predictable ids.
		return "ui-block-request-unavailable"
	}
	return hex.EncodeToString(b[:])
}

// uiBlockTransportToolValue shapes one settled result as the
// value the agent reads back:
//
//   - A delivery: Text verbatim when it is JSON (the facet
//     payloads — vaultPromptResult, healthPromptResult,
//     locationPromptResult — are JSON the agent parses), else a
//     {requestId, success, text} object.
//   - Expiry: {requestId, status:"expired", success:false}
//     (Bun uiBlockPromptResult{status:"expired"}).
//   - Skip (empty B answers, no preview): {requestId,
//     status:"closed", success:true}.
//   - B answer: {requestId, success:true, answers:{...}} with
//     "preview" when the user edited it (the Bun result's
//     preview field rides next to the outcome text there; here
//     the edited draft must reach the agent verbatim).
func uiBlockTransportToolValue(result UiBlockTransportResult) any {
	if result.Expired {
		return map[string]any{
			"requestId": result.RequestID,
			"status":    "expired",
			"success":   false,
		}
	}
	if result.Text != "" {
		if json.Valid([]byte(result.Text)) {
			return json.RawMessage(result.Text)
		}
		return map[string]any{
			"requestId": result.RequestID,
			"success":   result.Success,
			"text":      result.Text,
		}
	}
	if len(result.Answers) == 0 && result.Preview == nil {
		return map[string]any{
			"requestId": result.RequestID,
			"status":    "closed",
			"success":   true,
			"answers":   map[string][]string{},
		}
	}
	value := map[string]any{
		"requestId": result.RequestID,
		"success":   true,
		"answers":   result.Answers,
	}
	if result.Preview != nil {
		value["preview"] = *result.Preview
	}
	return value
}

// Compile-time proofs that the hold satisfies the consumer seams
// it advertises (structural mirror — see uiblock_transport.go
// header). The turns-side assertions live in the test file.
var (
	_ UiBlockAnswerTransport = (*UiBlockTransportHold)(nil)
	_ UiBlockExpireTransport = (*UiBlockTransportHold)(nil)
	_ UiBlockAnswerTransport = UiBlockTransportFanout{}
	_ UiBlockExpireTransport = UiBlockTransportFanout{}
)
