package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// Final respond-route helper for ui-block cards (lane
// uiblock_final, the K5 seam of docs/lanes/uiblock_bridge.md).
//
// pending_inputs.go's respondPrompt today calls only
// RespondToPrompt(id, answers) — no responder identity — so a
// consumer-B card can be answered only fail-closed (privileged
// actions 403) and an A-card only through the legacy reading.
// The route-derived responder (UiBlockBridgeResponderForRequest:
// privileged = role != "member") exists in
// uiblock_bridge_announce.go, and the turns Driver implements
// UiBlockPromptBridge; what was missing is the drop-in chunk
// the coordinator inserts in respondPrompt without this file
// needing to touch pending_inputs.go:
//
//	// before the existing s.src.RespondToPrompt call:
//	if handled, result, berr := UiBlockFinalRespondPrompt(ctx, s.src, req, requestID, answers); handled {
//		if berr != nil {
//			return Result{}, berr
//		}
//		s.resolved("prompt", requestID, agentID)
//		return result, nil
//	}
//
// Semantics: handled false (source is not a UiBlockPromptBridge,
// or no ui-block consumer owns the id) leaves the existing ACP
// holds path byte for byte unchanged. Handled true with a
// bridge error returns the mapped teamapi error — 403
// forbidden (unprivileged privileged action), 400 invalid
// answer, 409 conflict (inactive/claimed/closed pending) —
// and the card stays pending in the consumer, so the route
// must NOT fall through to the ACP path. Handled true with no
// error is the 204 success Result (the caller fires its
// resolved hook, which needs the agent id it already derived).
//
// Nothing here announces or registers anything: announcement
// stays behind turns.UiBlockFinalWiring.Attach's gate.

// UiBlockFinalRespondPrompt tries the ui-block bridge on src
// for one prompts/respond answer. See the file header for the
// handled/error contract.
func UiBlockFinalRespondPrompt(ctx context.Context, src any, req Request, requestID json.RawMessage, answers map[string][]string) (bool, Result, error) {
	bridge, ok := src.(UiBlockPromptBridge)
	if !ok || bridge == nil {
		return false, Result{}, nil
	}
	handled, err := bridge.RespondUiBlockBridgePromptWithInfo(ctx, requestID, answers, UiBlockBridgeResponderForRequest(req))
	if !handled {
		return false, Result{}, nil
	}
	if err != nil {
		switch UiBlockBridgeErrorStatus(err) {
		case http.StatusForbidden:
			return true, Result{}, &Error{Code: "forbidden", Message: err.Error(), Status: http.StatusForbidden}
		case http.StatusBadRequest:
			return true, Result{}, errInvalid(err.Error())
		case http.StatusConflict:
			return true, Result{}, errPendingInactive(err.Error())
		default:
			return true, Result{}, err
		}
	}
	return true, Result{Status: http.StatusNoContent, Body: nil}, nil
}
