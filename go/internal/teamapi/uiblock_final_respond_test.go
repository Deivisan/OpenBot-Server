package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

// Hermetic tests for the final respond-route helper (lane
// uiblock_final): bridge assertion, responder derivation, and
// the 403/400/409 mapping the coordinator's respondPrompt
// chunk relies on. Fakes only; no store, no network.

type uiBlockFinalFakeBridge struct {
	handled  bool
	err      error
	gotInfo  UiBlockBridgeResponderInfo
	gotID    string
	gotAsked bool
}

func (f *uiBlockFinalFakeBridge) RespondUiBlockBridgePromptWithInfo(_ context.Context, id json.RawMessage, _ map[string][]string, info UiBlockBridgeResponderInfo) (bool, error) {
	f.gotAsked = true
	f.gotID = string(id)
	f.gotInfo = info
	return f.handled, f.err
}

func TestUiBlockFinalRespondPromptNotABridgeOrUnhandled(t *testing.T) {
	req := Request{Peer: PeerContext{MemberID: "m1", Role: "member"}}
	answers := map[string][]string{"action": {"Send"}}

	handled, _, err := UiBlockFinalRespondPrompt(context.Background(), struct{}{}, req, json.RawMessage(`"x"`), answers)
	if handled || err != nil {
		t.Fatalf("non-bridge handled=%v err=%v", handled, err)
	}

	bridge := &uiBlockFinalFakeBridge{handled: false}
	handled, _, err = UiBlockFinalRespondPrompt(context.Background(), bridge, req, json.RawMessage(`"x"`), answers)
	if handled || err != nil {
		t.Fatalf("unhandled handled=%v err=%v (ACP path must run)", handled, err)
	}
	if !bridge.gotAsked {
		t.Fatal("bridge was not consulted")
	}
}

func TestUiBlockFinalRespondPromptSuccessDerivesResponder(t *testing.T) {
	bridge := &uiBlockFinalFakeBridge{handled: true}
	req := Request{Peer: PeerContext{MemberID: "m-member", Role: "member"}}
	handled, result, err := UiBlockFinalRespondPrompt(context.Background(), bridge, req,
		json.RawMessage(`"tc-1"`), map[string][]string{"action": {"Send"}})
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if result.Status != http.StatusNoContent || result.Body != nil {
		t.Fatalf("result=%+v want 204 nil body", result)
	}
	if bridge.gotID != `"tc-1"` {
		t.Fatalf("bridge id=%s", bridge.gotID)
	}
	if !bridge.gotInfo.HasInfo || bridge.gotInfo.Privileged || bridge.gotInfo.PeerID != "m-member" {
		t.Fatalf("responder info=%+v want member unprivileged with info", bridge.gotInfo)
	}

	bridge2 := &uiBlockFinalFakeBridge{handled: true}
	req2 := Request{Peer: PeerContext{MemberID: "m-owner", Role: "owner"}}
	handled, _, err = UiBlockFinalRespondPrompt(context.Background(), bridge2, req2,
		json.RawMessage(`"tc-2"`), map[string][]string{"action": {"Delete"}})
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if !bridge2.gotInfo.Privileged {
		t.Fatalf("owner must be privileged, info=%+v", bridge2.gotInfo)
	}
}

func TestUiBlockFinalRespondPromptStatusMapping(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		wantCode   string
		wantStatus int
	}{
		{name: "forbidden", status: http.StatusForbidden, wantCode: "forbidden", wantStatus: http.StatusForbidden},
		{name: "invalid", status: http.StatusBadRequest, wantCode: "invalid_request", wantStatus: http.StatusBadRequest},
		{name: "conflict", status: http.StatusConflict, wantCode: "conflict", wantStatus: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge := &uiBlockFinalFakeBridge{handled: true, err: uiBlockBridgeStatusError{status: tt.status}}
			handled, result, err := UiBlockFinalRespondPrompt(context.Background(), bridge, Request{},
				json.RawMessage(`"tc-x"`), map[string][]string{"action": {"Send"}})
			if !handled {
				t.Fatal("bridge error must be handled (no ACP fallthrough)")
			}
			if result.Status != 0 {
				t.Fatalf("result=%+v want zero on error", result)
			}
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err type %T want *Error (%v)", err, err)
			}
			if apiErr.Status != tt.wantStatus || apiErr.Code != tt.wantCode {
				t.Fatalf("api err=%+v want code=%q status=%d", apiErr, tt.wantCode, tt.wantStatus)
			}
		})
	}

	t.Run("unmapped error passes through", func(t *testing.T) {
		plain := errors.New("boom")
		bridge := &uiBlockFinalFakeBridge{handled: true, err: plain}
		handled, _, err := UiBlockFinalRespondPrompt(context.Background(), bridge, Request{},
			json.RawMessage(`"tc-x"`), map[string][]string{})
		if !handled || !errors.Is(err, plain) {
			t.Fatalf("handled=%v err=%v want passthrough", handled, err)
		}
	})
}
