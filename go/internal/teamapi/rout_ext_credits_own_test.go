package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// TestRoutExtCreditsHoldOwn pins credits-hold-own-v1 (v0.88):
// the owner-pays route forces action "own", announces only with
// the media-approval producer, and the hold's `own` amount rides
// the wire only for an owner peer claiming the capability
// (Bun shownHold rule) — stripped everywhere else.
func TestRoutExtCreditsHoldOwn(t *testing.T) {
	ownAmt := 80.0
	hold := &RoutExtCreditsHold{Reason: "balance", Images: 1, Cost: 5, CanEnable: true, Own: &ownAmt}
	fake := &routExtFakeMedia{hold: hold}
	router, _ := routExtRouter(t, RoutExtDeps{MediaApproval: fake})
	if !routExtAnnounced(router, RoutExtCreditsHoldOwnCapability) {
		t.Fatal("credits-hold-own-v1 not announced with its seam")
	}

	body := `{"agentId":"a1","requestId":"req1"}`
	// Owner + claim: forced own answer reaches the seam, own shown.
	peer := PeerContext{Role: RoleOwner, Capabilities: []string{RoutExtCreditsHoldOwnCapability, RoutExtMediaApprovalChoiceCapability}}
	res := routExtDispatchPeer(t, router, peer, "/v1/agent-approvals/media/hold/own", body)
	if res.Status != 200 {
		t.Fatalf("hold/own status = %d (%v)", res.Status, res.Body)
	}
	if len(fake.holdActions) != 1 || fake.holdActions[0] != "own" {
		t.Fatalf("hold actions = %v, want [own]", fake.holdActions)
	}
	wire := routExtDecode[struct {
		Hold *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if wire.Hold == nil || wire.Hold.Own == nil || *wire.Hold.Own != 80 {
		t.Fatalf("owner+claim hold = %+v, want own=80 shown", wire.Hold)
	}

	// Owner with an explicit capability list NOT claiming
	// credits-hold-own-v1: the claim gate refuses (house pattern:
	// nil lists are local/legacy and pass, explicit lists must claim).
	res = routExtDispatchPeer(t, router, PeerContext{Role: RoleOwner, Capabilities: []string{RoutExtMediaApprovalChoiceCapability}}, "/v1/agent-approvals/media/hold/own", body)
	if res.Status != 400 {
		t.Fatalf("hold/own without claim status = %d, want 400 (%v)", res.Status, res.Body)
	}

	// Read route: media claim passes the gate, but `own` strips
	// without the credits-hold-own claim.
	res = routExtDispatchPeer(t, router, PeerContext{Role: RoleOwner, Capabilities: []string{RoutExtMediaApprovalChoiceCapability}}, "/v1/agent-approvals/media/read", body)
	if res.Status != 200 {
		t.Fatalf("read status = %d (%v)", res.Status, res.Body)
	}
	readWire := routExtDecode[struct {
		Hold *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if readWire.Hold == nil || readWire.Hold.Own != nil {
		t.Fatalf("stripped hold = %+v, want own hidden without claim", readWire.Hold)
	}
	// The minted hold itself is never mutated by stripping.
	if hold.Own == nil || *hold.Own != 80 {
		t.Fatalf("minted hold mutated: %+v", hold)
	}

	// Regular hold route rejects action "own" (Bun parity).
	res = routExtDispatch(t, router, "/v1/agent-approvals/media/hold", `{"agentId":"a1","requestId":"req1","action":"own"}`)
	if res.Status != 400 {
		t.Fatalf("hold action=own status = %d, want 400", res.Status)
	}
}

func TestRoutExtCreditsHoldOwnUnannouncedWithoutProducer(t *testing.T) {
	router, _ := routExtRouter(t, RoutExtDeps{})
	if routExtAnnounced(router, RoutExtCreditsHoldOwnCapability) {
		t.Fatal("credits-hold-own-v1 announced without a producer")
	}
	peer := PeerContext{Role: RoleOwner, Capabilities: []string{RoutExtCreditsHoldOwnCapability}}
	res := routExtDispatchPeer(t, router, peer, "/v1/agent-approvals/media/hold/own", `{"agentId":"a1","requestId":"req1"}`)
	if res.Status != 400 {
		t.Fatalf("hold/own without producer status = %d, want honest 400 (%v)", res.Status, res.Body)
	}
}

// TestFeedbackFinalMediaOwnAnswer pins the registry side: "own"
// is owner-only (403 for non-owner), resolves the hold for the
// owner, and a second answer is the inactive 409.
func TestFeedbackFinalMediaOwnAnswer(t *testing.T) {
	reg := NewFeedbackFinalMediaRegistry(nil, nil)
	ownAmt := 42.0
	hold := &RoutExtCreditsHold{Reason: "balance", Cost: 5, Own: &ownAmt}
	reqID := json.RawMessage(`"req-own"`)
	if err := reg.RegisterMediaOffer("a1", reqID, nil, hold, false); err != nil {
		t.Fatalf("RegisterMediaOffer: %v", err)
	}
	ctx := context.Background()
	if _, err := reg.RespondToCreditsHold(ctx, "a1", reqID, "own", false, false); !errors.Is(err, ErrRoutExtMediaApprovalForbidden) {
		t.Fatalf("non-owner own err = %v, want forbidden", err)
	}
	// Still pending after the refused answer.
	if _, pending, err := reg.PendingMediaApproval(ctx, "a1", reqID); err != nil || pending == nil {
		t.Fatalf("pending after refused own = %v/%v, want hold standing", pending, err)
	}
	got, err := reg.RespondToCreditsHold(ctx, "a1", reqID, "own", true, false)
	if err != nil || got != nil {
		t.Fatalf("owner own = %v/%v, want nil hold resolved", got, err)
	}
	if _, err := reg.RespondToCreditsHold(ctx, "a1", reqID, "own", true, false); !errors.Is(err, ErrRoutExtMediaApprovalInactive) {
		t.Fatalf("second own err = %v, want inactive", err)
	}
}
