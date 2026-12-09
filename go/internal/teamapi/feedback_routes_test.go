package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// fakeWithdrawSource records withdraw calls and answers a
// configured status/error.
type fakeWithdrawSource struct {
	status string
	err    error
	calls  []fakeWithdrawCall
}

type fakeWithdrawCall struct {
	agentID   string
	messageID string
}

func (f *fakeWithdrawSource) WithdrawFeedback(_ context.Context, agentID, messageID string) (string, error) {
	f.calls = append(f.calls, fakeWithdrawCall{agentID: agentID, messageID: messageID})
	if f.err != nil {
		return "", f.err
	}
	return f.status, nil
}

// fakePhoneSource records phone-feedback answers and returns a
// configured error.
type fakePhoneSource struct {
	err   error
	calls []fakePhoneCall
}

type fakePhoneCall struct {
	requestID string
	phone     FeedbackPhone
}

func (f *fakePhoneSource) SendPhoneFeedback(_ context.Context, requestID json.RawMessage, phone FeedbackPhone) error {
	f.calls = append(f.calls, fakePhoneCall{requestID: string(requestID), phone: phone})
	return f.err
}

// feedbackFixture builds a router (fake store, agent a1) with the
// feedback routes attached over the given seams.
func feedbackFixture(t *testing.T, deps FeedbackRoutesDeps) *Router {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	if deps.Store == nil {
		deps.Store = store
	}
	router := NewRouter(store, "test")
	router.WithFeedbackRoutes(deps)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithFeedbackRoutes: %v", err)
	}
	return router
}

func feedbackAnnounced(router *Router, name string) bool {
	for _, announced := range router.Capabilities() {
		if announced == name {
			return true
		}
	}
	return false
}

// feedbackPeer builds a remote peer context with the given role and
// claimed capabilities.
func feedbackPeer(role string, caps ...string) PeerContext {
	return PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: role, Capabilities: caps}
}

// TestFeedbackWithdrawUnwired: with no seams the routes serve the
// honest 400 after the gates (never a fabricated status) and
// neither capability is announced.
func TestFeedbackWithdrawUnwired(t *testing.T) {
	router := feedbackFixture(t, FeedbackRoutesDeps{})
	owner := feedbackPeer(RoleOwner, FeedbackWithdrawCapability, PhoneFeedbackCapability)
	ctx := context.Background()

	res := router.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, owner, json.RawMessage(`{"agentId":"a1","messageId":"m1"}`))
	if res.Status != 400 {
		t.Fatalf("unwired withdraw status = %d, want honest 400 (%v)", res.Status, res.Body)
	}
	if convErrCode(t, res) != "unsupported" {
		t.Fatalf("unwired withdraw code = %q, want unsupported", convErrCode(t, res))
	}
	phoneBody := `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi","log":"line"}}`
	res = router.DispatchPeer(ctx, "POST", PhoneFeedbackRoute, owner, json.RawMessage(phoneBody))
	if res.Status != 400 || convErrCode(t, res) != "unsupported" {
		t.Fatalf("unwired phone status/code = %d/%q, want 400/unsupported", res.Status, convErrCode(t, res))
	}
	if feedbackAnnounced(router, FeedbackWithdrawCapability) || feedbackAnnounced(router, PhoneFeedbackCapability) {
		t.Fatalf("unwired capabilities announced: %v", router.Capabilities())
	}
}

// TestFeedbackRoutesUnattached: without WithFeedbackRoutes both
// routes are absent (404).
func TestFeedbackRoutesUnattached(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{FeedbackWithdrawRoute, PhoneFeedbackRoute} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("%s unattached status = %d, want 404", path, res.Status)
		}
	}
}

// TestFeedbackWithdrawFlow: an owner withdraw forwards agent and
// message ids to the seam and answers the contract status; the
// capability announces with the seam wired.
func TestFeedbackWithdrawFlow(t *testing.T) {
	withdraw := &fakeWithdrawSource{status: "withdrawn"}
	router := feedbackFixture(t, FeedbackRoutesDeps{Withdraw: withdraw})
	if !feedbackAnnounced(router, FeedbackWithdrawCapability) {
		t.Fatalf("withdraw capability not announced with seam: %v", router.Capabilities())
	}
	if feedbackAnnounced(router, PhoneFeedbackCapability) {
		t.Fatalf("phone capability announced without its seam: %v", router.Capabilities())
	}
	owner := feedbackPeer(RoleOwner, FeedbackWithdrawCapability)
	res := router.DispatchPeer(context.Background(), "POST", FeedbackWithdrawRoute, owner, json.RawMessage(`{"agentId":"a1","messageId":"m1"}`))
	if res.Status != 200 {
		t.Fatalf("withdraw status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body := pendingBodyMap(t, res)
	if body["status"] != "withdrawn" {
		t.Fatalf("withdraw body = %v, want {status:withdrawn}", body)
	}
	if len(withdraw.calls) != 1 || withdraw.calls[0].agentID != "a1" || withdraw.calls[0].messageID != "m1" {
		t.Fatalf("withdraw calls = %+v, want one a1/m1", withdraw.calls)
	}

	// The local socket (no peer) is the owner's and passes the
	// owner gate too.
	withdraw.calls = nil
	if res := dispatchJSON(t, router, "POST", FeedbackWithdrawRoute, `{"agentId":"a1","messageId":"m2"}`); res.Status != 200 {
		t.Errorf("local withdraw status = %d, want 200", res.Status)
	}
}

// TestFeedbackWithdrawGates: capability gate 400, unknown/hidden
// agent 404, non-owner remote 403, bad bodies 400, and an invalid
// seam status is a 500 — the seam is never reached on gate failures.
func TestFeedbackWithdrawGates(t *testing.T) {
	withdraw := &fakeWithdrawSource{status: "withdrawn"}
	router := feedbackFixture(t, FeedbackRoutesDeps{Withdraw: withdraw})
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	// a1 is hidden in this router; use a second agent for the
	// success-shaped gates by unhiding via a fresh router below.
	ctx := context.Background()
	owner := feedbackPeer(RoleOwner, FeedbackWithdrawCapability)

	if res := router.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, owner, json.RawMessage(`{"agentId":"a1","messageId":"m1"}`)); res.Status != 404 {
		t.Errorf("hidden agent status = %d, want 404", res.Status)
	}
	if len(withdraw.calls) != 0 {
		t.Fatalf("seam called for hidden agent: %+v", withdraw.calls)
	}

	router2 := feedbackFixture(t, FeedbackRoutesDeps{Withdraw: withdraw})
	member := feedbackPeer(RoleMember, FeedbackWithdrawCapability)
	admin := feedbackPeer(RoleAdmin, FeedbackWithdrawCapability)
	noCaps := feedbackPeer(RoleOwner)

	cases := []struct {
		name string
		peer PeerContext
		body string
		want int
	}{
		{"no capability", noCaps, `{"agentId":"a1","messageId":"m1"}`, 400},
		{"unknown agent", owner, `{"agentId":"zz","messageId":"m1"}`, 404},
		{"member not owner", member, `{"agentId":"a1","messageId":"m1"}`, 403},
		{"admin not owner", admin, `{"agentId":"a1","messageId":"m1"}`, 403},
		{"missing messageId", owner, `{"agentId":"a1"}`, 400},
		{"empty agentId", owner, `{"agentId":"","messageId":"m1"}`, 400},
		{"extra key", owner, `{"agentId":"a1","messageId":"m1","x":1}`, 400},
		{"messageId not string", owner, `{"agentId":"a1","messageId":3}`, 400},
	}
	for _, tc := range cases {
		if res := router2.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, tc.peer, json.RawMessage(tc.body)); res.Status != tc.want {
			t.Errorf("%s status = %d, want %d", tc.name, res.Status, tc.want)
		}
	}
	if len(withdraw.calls) != 0 {
		t.Fatalf("seam called on gate failures: %+v", withdraw.calls)
	}

	// A non-owner refusal carries the owner_required code.
	res := router2.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, member, json.RawMessage(`{"agentId":"a1","messageId":"m1"}`))
	if convErrCode(t, res) != "owner_required" {
		t.Fatalf("member code = %q, want owner_required", convErrCode(t, res))
	}

	// An off-contract seam status never reaches the app.
	withdraw.status = "bogus"
	if res := router2.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, owner, json.RawMessage(`{"agentId":"a1","messageId":"m1"}`)); res.Status != 500 {
		t.Fatalf("invalid seam status status = %d, want 500", res.Status)
	}
}

// TestPhoneFeedbackFlow: a valid phone payload forwards the raw
// request id (numeric and string verbatim) and the phone facts to
// the seam, answers 204 with no body, and announces with the seam.
func TestPhoneFeedbackFlow(t *testing.T) {
	phone := &fakePhoneSource{}
	router := feedbackFixture(t, FeedbackRoutesDeps{Phone: phone})
	if !feedbackAnnounced(router, PhoneFeedbackCapability) {
		t.Fatalf("phone capability not announced with seam: %v", router.Capabilities())
	}
	if feedbackAnnounced(router, FeedbackWithdrawCapability) {
		t.Fatalf("withdraw capability announced without its seam: %v", router.Capabilities())
	}
	peer := feedbackPeer(RoleOwner, PhoneFeedbackCapability)
	body := `{"requestId":7,"phone":{"platform":"iOS","appVersion":"2.1","system":"iOS 18","network":"5g","log":"redacted line"}}`
	res := router.DispatchPeer(context.Background(), "POST", PhoneFeedbackRoute, peer, json.RawMessage(body))
	if res.Status != 204 {
		t.Fatalf("phone status = %d, want 204 (%v)", res.Status, res.Body)
	}
	if res.Body != nil {
		t.Fatalf("phone body = %v, want nil", res.Body)
	}
	if len(phone.calls) != 1 || phone.calls[0].requestID != "7" {
		t.Fatalf("phone calls = %+v, want one numeric 7", phone.calls)
	}
	got := phone.calls[0].phone
	if got.Platform != "iOS" || got.AppVersion != "2.1" || got.System != "iOS 18" || got.Network != "5g" || got.Log != "redacted line" {
		t.Fatalf("phone facts = %+v", got)
	}

	// String request ids pass through verbatim too.
	phone.calls = nil
	body = `{"requestId":"req-9","phone":{"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi vpn","log":"x"}}`
	if res := router.DispatchPeer(context.Background(), "POST", PhoneFeedbackRoute, peer, json.RawMessage(body)); res.Status != 204 {
		t.Fatalf("string-id phone status = %d, want 204", res.Status)
	}
	if len(phone.calls) != 1 || phone.calls[0].requestID != `"req-9"` {
		t.Fatalf("phone calls = %+v, want one string req-9", phone.calls)
	}
}

// TestPhoneFeedbackValidation: the phone facts decoder refuses bad
// platforms, blank or oversize fields, extra keys and bad request
// ids with 400 before the seam is touched; a peer without the
// capability gets the honest 400 gate.
func TestPhoneFeedbackValidation(t *testing.T) {
	phone := &fakePhoneSource{}
	router := feedbackFixture(t, FeedbackRoutesDeps{Phone: phone})
	peer := feedbackPeer(RoleOwner, PhoneFeedbackCapability)
	ctx := context.Background()

	validPhone := `"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi","log":"line"`
	for _, tc := range []struct{ name, body string }{
		{"bad platform", `{"requestId":7,"phone":{"platform":"web","appVersion":"1.0","system":"s","network":"n","log":"l"}}`},
		{"blank appVersion", `{"requestId":7,"phone":{"platform":"Android","appVersion":"  ","system":"s","network":"n","log":"l"}}`},
		{"missing log", `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"s","network":"n"}}`},
		{"oversize appVersion", `{"requestId":7,"phone":{"platform":"Android","appVersion":"` + strings.Repeat("v", 201) + `","system":"s","network":"n","log":"l"}}`},
		{"oversize log", `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"s","network":"n","log":"` + strings.Repeat("x", 6001) + `"}}`},
		{"extra phone key", `{"requestId":7,"phone":{` + validPhone + `,"extra":1}}`},
		{"extra top key", `{"requestId":7,"phone":{` + validPhone + `},"x":1}`},
		{"phone not object", `{"requestId":7,"phone":"x"}`},
		{"bool requestId", `{"requestId":true,"phone":{` + validPhone + `}}`},
		{"missing requestId", `{"phone":{` + validPhone + `}}`},
	} {
		if res := router.DispatchPeer(ctx, "POST", PhoneFeedbackRoute, peer, json.RawMessage(tc.body)); res.Status != 400 {
			t.Errorf("%s status = %d, want 400 (%v)", tc.name, res.Status, tc.body)
		}
	}
	if len(phone.calls) != 0 {
		t.Fatalf("seam called on invalid input: %+v", phone.calls)
	}

	noCaps := feedbackPeer(RoleOwner)
	if res := router.DispatchPeer(ctx, "POST", PhoneFeedbackRoute, noCaps, json.RawMessage(`{"requestId":7,"phone":{`+validPhone+`}}`)); res.Status != 400 {
		t.Errorf("no-cap status = %d, want 400", res.Status)
	}
}

// TestPhoneFeedbackErrors: the seam sentinels map to the Bun codes
// (inactive 409, forbidden 403, hidden agent 404); any other error
// is the dispatcher's 500.
func TestPhoneFeedbackErrors(t *testing.T) {
	phone := &fakePhoneSource{}
	router := feedbackFixture(t, FeedbackRoutesDeps{Phone: phone})
	peer := feedbackPeer(RoleOwner, PhoneFeedbackCapability)
	ctx := context.Background()
	body := `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"s","network":"n","log":"l"}}`

	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"inactive", ErrPhoneFeedbackInactive, 409},
		{"forbidden", ErrPhoneFeedbackForbidden, 403},
		{"agent hidden", ErrPhoneFeedbackAgentHidden, 404},
		{"generic", errors.New("boom"), 500},
	} {
		phone.err = tc.err
		if res := router.DispatchPeer(ctx, "POST", PhoneFeedbackRoute, peer, json.RawMessage(body)); res.Status != tc.want {
			t.Errorf("%s status = %d, want %d", tc.name, res.Status, tc.want)
		}
	}
}
