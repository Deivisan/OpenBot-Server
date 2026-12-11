package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Feedback surfaces (feedback-withdraw-v1.ts, phone-feedback-v1.ts;
// Bun route-feedback-withdraw.ts / route-phone-feedback.ts). There
// is no "rating" codec in the pinned contract universe: the app's
// feedback thank-you card is a feedback-sent conversation message,
// and these two routes are its lifecycle:
//
//   - POST /v1/feedback/withdraw {agentId, messageId} -> {status}
//     withdraws a previously sent bug report. Bun semantics
//     (agent/feedback-withdrawal.ts): the card must be a
//     feedback-sent card on the agent's main thread (else
//     "notFound"; already-withdrawn cards answer "withdrawn"), the
//     report is taken off GitHub through the host's OpenBot account
//     (the AgentFeedback service — no account wired answers
//     "signedOut"; GitHub answers withdrawn/signedOut/notYours/
//     unavailable/limited/notFound/moved), and on success the card
//     messages are rewritten to withdrawn in the store.
//   - POST /v1/agent-approvals/send-phone-feedback {requestId,
//     phone} -> 204 answers a waiting feedback approval with
//     "accept" and attaches what only the phone knows (platform,
//     appVersion, system, network, last log lines) to the report. A
//     plain approval accept of such a report is refused by the Bun
//     agent service (403, the approval keeps waiting) — the phone
//     facts must ride this route.
//
// Neither producer exists on this host yet: there is no
// send_feedback tool, no feedback-sent card producer, no GitHub
// feedback service and no store message-rewrite seam, and the ACP
// holds behind PendingInputSource are tool-permission holds with no
// phone slot. So this lane serves both routes over explicit seams
// (below) and announces each capability ONLY when its seam is
// wired — announces only with producer + test. With a nil seam the
// handler answers the honest 400 unsupported after the Bun gates
// (capability, body, agent existence, owner), never a fabricated
// status and never a dropped phone payload. Persisting a rating to
// a local preference file is NOT Bun's shape for either surface, so
// no such store is invented here.
//
// Coordinator wiring, when the producers land: implement
// FeedbackWithdrawSource over the feedback service plus the card
// rewrite, and PhoneFeedbackSource over the feedback approval
// answer (accept + phone attach, refusing non-feedback holds), then
// pass both in FeedbackRoutesDeps at startup beside WithPendingInputs
// — the announce flips with the seams.

// Capability names and routes (the pinned contracts).
const (
	FeedbackWithdrawCapability = "feedback-withdraw-v1"
	FeedbackWithdrawRoute      = "/v1/feedback/withdraw"
	PhoneFeedbackCapability    = "phone-feedback-v1"
	PhoneFeedbackRoute         = "/v1/agent-approvals/send-phone-feedback"
)

// FeedbackWithdrawStatuses is the contract status enum
// (feedback-withdraw-v1.ts STATUSES).
var FeedbackWithdrawStatuses = []string{
	"withdrawn", "signedOut", "notYours", "unavailable", "limited", "notFound", "moved",
}

// FeedbackPhone is the phone facts payload (phone-feedback-v1.ts
// phone object; parseFeedbackPhone in contracts feedback.ts).
type FeedbackPhone struct {
	Platform   string `json:"platform"`
	AppVersion string `json:"appVersion"`
	System     string `json:"system"`
	Network    string `json:"network"`
	Log        string `json:"log"`
}

// FeedbackWithdrawSource is the withdraw producer seam: it resolves
// the feedback-sent card for (agentID, messageID), takes the report
// off GitHub and rewrites the card, answering the contract status.
// Implementations return one of FeedbackWithdrawStatuses; any other
// status is a host error (500), never passed to the app.
type FeedbackWithdrawSource interface {
	WithdrawFeedback(ctx context.Context, agentID, messageID string) (string, error)
}

// Phone-feedback source errors, mapped like the Bun route: the
// request no longer waits (or is not a feedback approval) is 409,
// a forbidden answer (non-owner, or the approval refuses the phone
// attach) is 403, and a hold whose agent the peer cannot see is
// 404 agent_not_found.
var (
	ErrPhoneFeedbackInactive    = errors.New("This approval is no longer active.")
	ErrPhoneFeedbackForbidden   = errors.New("Only the OpenBot phone app can send this report, because it adds the phone's version and support log. Open this chat on the phone. If you see this message there, update the phone app.")
	ErrPhoneFeedbackAgentHidden = errors.New("phone feedback agent not visible")
)

// PhoneFeedbackSource is the phone-feedback producer seam: it
// answers the waiting feedback approval identified by requestID
// with accept and the phone facts attached. It owns the Bun
// agent-service checks (the hold is a live feedback approval, the
// peer may answer it) and reports them through the ErrPhoneFeedback*
// sentinels above.
type PhoneFeedbackSource interface {
	SendPhoneFeedback(ctx context.Context, requestID json.RawMessage, phone FeedbackPhone) error
}

// FeedbackRoutesDeps is everything the feedback routes need. Store
// answers agent existence for the withdraw route (Bun listAgents);
// nil makes withdraw answer 404 (existence cannot be verified).
// Withdraw and Phone are the producer seams: each capability is
// announced only when its seam is non-nil.
type FeedbackRoutesDeps struct {
	Store    Store
	Withdraw FeedbackWithdrawSource
	Phone    PhoneFeedbackSource
}

// WithFeedbackRoutes appends the two feedback routes and their
// manifest entries, announcing each capability only when its
// producer seam is wired. Call it once at startup. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithFeedbackRoutes(deps FeedbackRoutesDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == FeedbackWithdrawCapability || def.Name == PhoneFeedbackCapability {
			return nil
		}
	}
	svc := &feedbackRoutesService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: FeedbackWithdrawRoute, Capability: FeedbackWithdrawCapability, Handler: svc.withdraw},
		{Method: "POST", Pattern: PhoneFeedbackRoute, Capability: PhoneFeedbackCapability, Handler: svc.sendPhoneFeedback},
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(FeedbackWithdrawCapability, routeRefsOf(routes[:1]))
	r.ensureCapabilityDefLocked(PhoneFeedbackCapability, routeRefsOf(routes[1:]))
	attached := []string{}
	if deps.Withdraw != nil {
		r.setAnnouncedLocked(FeedbackWithdrawCapability)
		attached = append(attached, FeedbackWithdrawCapability)
	}
	if deps.Phone != nil {
		r.setAnnouncedLocked(PhoneFeedbackCapability)
		attached = append(attached, PhoneFeedbackCapability)
	}
	return attached
}

type feedbackRoutesService struct {
	deps FeedbackRoutesDeps
}

// withdraw serves POST /v1/feedback/withdraw {agentId, messageId}
// -> {status}. Order mirrors the Bun route: capability gate,
// exact body, hidden/unknown agent 404, owner 403 (remote peers
// only; the local socket is the owner's), then the producer.
func (s *feedbackRoutesService) withdraw(ctx context.Context, req Request) (Result, error) {
	if err := pendingPeerGate(req, FeedbackWithdrawCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "messageId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	messageID, err := decodeStringField(raw, "messageId")
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] || s.deps.Store == nil {
		return Result{}, errAgentNotFound()
	}
	if _, found, err := s.deps.Store.Agent(ctx, agentID); err != nil {
		return Result{}, err
	} else if !found {
		return Result{}, errAgentNotFound()
	}
	if req.Peer.IsRemote() && req.Peer.Role != RoleOwner {
		return Result{}, errOwnerRequired()
	}
	if s.deps.Withdraw == nil {
		return Result{}, errUnsupported("To remove this report, ask the agent to remove it.")
	}
	status, err := s.deps.Withdraw.WithdrawFeedback(ctx, agentID, messageID)
	if err != nil {
		return Result{}, err
	}
	valid := false
	for _, candidate := range FeedbackWithdrawStatuses {
		if candidate == status {
			valid = true
			break
		}
	}
	if !valid {
		return Result{}, fmt.Errorf("feedback withdraw: invalid status %q", status)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"status": status}}, nil
}

// decodeFeedbackPhone decodes the phone object (parseFeedbackPhone):
// platform iOS|Android; appVersion/system/network required,
// non-blank, at most 200 UTF-16 units; log required, non-blank, at
// most 6000. Extra keys are refused (the codec's fields decoder).
func decodeFeedbackPhone(encoded json.RawMessage) (FeedbackPhone, error) {
	raw, err := decodeExactBody(encoded, "platform", "appVersion", "system", "network", "log")
	if err != nil {
		return FeedbackPhone{}, errInvalid("phone is invalid")
	}
	phone := FeedbackPhone{}
	if err := json.Unmarshal(raw["platform"], &phone.Platform); err != nil ||
		(phone.Platform != "iOS" && phone.Platform != "Android") {
		return FeedbackPhone{}, errInvalid("phone is invalid")
	}
	fields := []struct {
		encoded json.RawMessage
		out     *string
		limit   int
	}{
		{raw["appVersion"], &phone.AppVersion, 200},
		{raw["system"], &phone.System, 200},
		{raw["network"], &phone.Network, 200},
		{raw["log"], &phone.Log, 6000},
	}
	for _, field := range fields {
		if err := json.Unmarshal(field.encoded, field.out); err != nil {
			return FeedbackPhone{}, errInvalid("phone is invalid")
		}
		if strings.TrimSpace(*field.out) == "" || utf16Len(*field.out) > field.limit {
			return FeedbackPhone{}, errInvalid("phone is invalid")
		}
	}
	return phone, nil
}

// sendPhoneFeedback serves POST /v1/agent-approvals/send-phone-feedback
// {requestId, phone} -> 204. Order mirrors the Bun route:
// capability gate, request id, phone facts, then the producer
// (which owns the agent-visibility answer: hidden agent 404,
// inactive or non-feedback hold 409, forbidden 403).
func (s *feedbackRoutesService) sendPhoneFeedback(ctx context.Context, req Request) (Result, error) {
	if err := pendingPeerGate(req, PhoneFeedbackCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "requestId", "phone")
	if err != nil {
		return Result{}, err
	}
	requestID, err := decodePendingRequestID(raw["requestId"])
	if err != nil {
		return Result{}, err
	}
	phone, err := decodeFeedbackPhone(raw["phone"])
	if err != nil {
		return Result{}, err
	}
	if s.deps.Phone == nil {
		return Result{}, errUnsupported("Sending a report from the phone app is not supported by this connection.")
	}
	if err := s.deps.Phone.SendPhoneFeedback(ctx, requestID, phone); err != nil {
		switch {
		case errors.Is(err, ErrPhoneFeedbackInactive):
			return Result{}, errPendingInactive(ErrPhoneFeedbackInactive.Error())
		case errors.Is(err, ErrPhoneFeedbackForbidden):
			return Result{}, &Error{Code: "forbidden", Message: ErrPhoneFeedbackForbidden.Error(), Status: http.StatusForbidden}
		case errors.Is(err, ErrPhoneFeedbackAgentHidden):
			return Result{}, errAgentNotFound()
		}
		return Result{}, err
	}
	return Result{Status: http.StatusNoContent, Body: nil}, nil
}
