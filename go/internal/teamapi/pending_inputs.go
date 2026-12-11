package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Pending user-input surfaces (pending-approval-v1, pending-prompts-v1)
// plus the baseline v1 respond routes (POST /v1/prompts/respond,
// POST /v1/approvals/respond) the Bun host serves from
// route-pending-approval.ts, route-pending-prompts.ts and
// route-agents.ts.
//
// Wire shapes follow the pinned contracts:
//   - pending-approval-v1.ts: POST /v1/agent-approvals/read
//     {agentId, requestId} -> {approval}. The approval projection
//     carries command/reason at most 100_000 UTF-16 units and
//     cwd/grantRoot at most 4_096 (isAgentApproval bounds).
//   - pending-prompts-v1.ts: POST /v1/agent-prompts/list {} ->
//     {prompts}, capped at 200 prompts (PENDING_PROMPTS_LIMIT).
//   - v1.ts prompt-response / approval-response codecs: requestId is
//     a string|number, decision is accept|decline, answers is the
//     promptAnswers map (request-helpers.ts): at most 32 keys, at
//     most 32 answers per key, each answer at most 100_000 UTF-16
//     units and 100_000 in total.
//
// Error mapping mirrors the Bun routes:
//   - approvals/read: 400 when the peer did not declare
//     pending-approval-v1, 404 for a hidden agent, 409 when no live
//     approval matches (inactive, wrong agent, or a question hold).
//   - prompts/list: 400 when the peer did not declare
//     pending-prompts-v1; hidden agents' prompts are filtered out.
//   - the respond routes answer 204 on success; an unknown or
//     already-answered id (acp.ErrUnknownHeld) is 409, a hold whose
//     agent is hidden is 404 (Bun requireRequestAgent).
//
// Announce policy (the repo invariant: announce only with route +
// producer + test): WithPendingInputs appends the four routes and
// announces pending-approval-v1 and pending-prompts-v1 through
// setAnnouncedLocked, exactly like WithAgentMemories. The manifest
// entries themselves live in capabilityDefs (teamapi.go) and are the
// coordinator's wiring: until they exist the routes serve but the
// capabilities do not list. The baseline respond routes own no
// capability (capability-baseline-v1) and announce nothing.
//
// Prompt projection limits: the pending-prompts-v1 codec allows
// header/question/option strings up to 1_000 units, but the app-side
// decoder (decodePendingPromptsResponse -> isRuntimePrompt) drops any
// prompt whose header exceeds 80, question 240 or option
// label/description 120 — the Bun producer applies exactly those
// bounds (compactRuntimeQuestion in runtime-snapshot.ts). This host
// truncates to the tighter runtime bounds so a long tool title still
// produces a visible prompt instead of a silently filtered one; the
// values also satisfy the codec bounds. Option descriptions are
// always present as "" (both decoders require the string; omitting
// the key would drop the whole prompt on the client).

// Capability names (the pinned *-v1 contracts).
const (
	PendingApprovalCapability = "pending-approval-v1"
	PendingPromptsCapability  = "pending-prompts-v1"
)

// Route patterns (the pinned contracts).
const (
	PendingApprovalReadRoute  = "/v1/agent-approvals/read"
	PendingPromptsListRoute   = "/v1/agent-prompts/list"
	PromptRespondRoute        = "/v1/prompts/respond"
	ApprovalRespondRoute      = "/v1/approvals/respond"
	pendingPromptsListLimit   = 200
	pendingApprovalTextLimit  = 100_000
	pendingApprovalPathLimit  = 4_096
	pendingPromptHeaderLimit  = 80
	pendingPromptTextLimit    = 240
	pendingPromptLabelLimit   = 120
	pendingPromptOptionsLimit = 5
	pendingPromptAnswersKeys  = 32
	pendingPromptAnswersPer   = 32
	pendingPromptAnswerText   = 100_000
	pendingPromptAnswersTotal = 100_000
	pendingRequestIDMaxLen    = 128
)

// PendingInputSource is the held-request producer the pending-input
// routes consume: the live holds across every running turn plus the
// two respond operations. *acp.Client satisfies it per client; the
// daemon aggregates the per-turn clients behind one implementation
// (turns.Driver), so a request id resolves against whichever turn
// client holds it. ErrUnknownHeld from a respond call maps to 409.
type PendingInputSource interface {
	PendingRequests() []*acp.PendingRequest
	RespondToApproval(id json.RawMessage, decision string) error
	RespondToPrompt(id json.RawMessage, answers map[string][]string) error
}

// WithPendingInputs appends the pending-input routes and announces
// the two pending capabilities. Call it once at startup, after
// NewRouter, with the live source. It returns the capability names
// it announced, for the daemon to log; a nil source attaches nothing
// (the routes stay absent, 404, like WithAgentMemories).
//
// onPending is retained by the service so the attach owns the whole
// wiring: the daemon installs the same function as the OnPending
// hook of every per-turn ACP client (chained with the existing
// messaging approval hook), which is what makes a new hold appear
// in the app. onResolved, when set, fires after a successful
// respond with the event kind ("approval" or "prompt"), the raw
// request id and the owning agent id — the daemon turns it into the
// agent-input-resolved broadcast.
func (r *Router) WithPendingInputs(src PendingInputSource, onPending func(*acp.PendingRequest), onResolved func(kind string, requestID json.RawMessage, agentID string)) []string {
	if src == nil {
		return nil
	}
	svc := &pendingInputsService{src: src, onPending: onPending, onResolved: onResolved}
	routes := []Route{
		{Method: "POST", Pattern: PendingApprovalReadRoute, Capability: PendingApprovalCapability, Handler: svc.readApproval},
		{Method: "POST", Pattern: PendingPromptsListRoute, Capability: PendingPromptsCapability, Handler: svc.listPrompts},
		{Method: "POST", Pattern: PromptRespondRoute, Handler: svc.respondPrompt},
		{Method: "POST", Pattern: ApprovalRespondRoute, Handler: svc.respondApproval},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	attached := []string{}
	for _, name := range []string{PendingApprovalCapability, PendingPromptsCapability} {
		r.setAnnouncedLocked(name)
		attached = append(attached, name)
	}
	return attached
}

type pendingInputsService struct {
	src        PendingInputSource
	onPending  func(*acp.PendingRequest)
	onResolved func(kind string, requestID json.RawMessage, agentID string)
}

func (s *pendingInputsService) resolved(kind string, requestID json.RawMessage, agentID string) {
	if s.onResolved != nil {
		s.onResolved(kind, requestID, agentID)
	}
}

// pendingPeerGate mirrors the Bun capability gate for the pending
// routes (route-pending-approval.ts / route-pending-prompts.ts, plus
// the feedback and attention-queue callers that share this helper):
// a peer that sent a capability list without the route's capability
// gets the honest 400 with that route's Bun text
// (error.team.pendingApprovalUnsupported / pendingPromptsUnsupported /
// backend.feedbackWithdrawRemoteUnsupported / team.phoneFeedbackUnsupported /
// team.attentionQueueUnsupported). A nil list (local socket, tests)
// passes — the voice-transcription precedent.
func pendingPeerGate(req Request, capability string) error {
	if !req.Peer.IsRemote() {
		return nil
	}
	for _, c := range req.Peer.Capabilities {
		if c == capability {
			return nil
		}
	}
	switch capability {
	case PendingApprovalCapability:
		return errUnsupported("Reading a whole approval is not supported by this connection.")
	case FeedbackWithdrawCapability:
		return errUnsupported("To remove this report, ask the agent to remove it.")
	case PhoneFeedbackCapability:
		return errUnsupported("Sending a report from the phone app is not supported by this connection.")
	case AttentionQueueCapability:
		return errUnsupported("Reading the list of things that need you is not supported by this connection.")
	default: // PendingPromptsCapability (and any future caller of this gate)
		return errUnsupported("Reading the open questions is not supported by this connection.")
	}
}

// errPendingInactive is the 409 for a respond/read that names no live
// hold of the expected kind (Bun approvalInactive / inactive prompt):
// unknown id, already answered, expired, wrong agent, or a hold of
// the other kind.
func errPendingInactive(message string) *Error {
	return &Error{Code: "conflict", Message: message, Status: http.StatusConflict}
}

// decodePendingRequestID validates a requestId field against the
// contracts' requestId decoder (pending-approval-v1.ts): a finite
// JSON number, or a string of 1..128 UTF-16 units. The raw token is
// returned verbatim so a numeric id stays numeric on the wire and in
// callback payloads.
func decodePendingRequestID(encoded json.RawMessage) (json.RawMessage, error) {
	var num json.Number
	if err := json.Unmarshal(encoded, &num); err == nil {
		f, err := num.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, errInvalid("requestId is invalid")
		}
		return append(json.RawMessage(nil), encoded...), nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid("requestId is invalid")
	}
	if value == "" || utf16Len(value) > pendingRequestIDMaxLen {
		return nil, errInvalid("requestId is invalid")
	}
	return append(json.RawMessage(nil), encoded...), nil
}

// pendingInputKey renders a wire request id the way the ACP registry
// keys holds (acp.pendingKey): integral numbers normalise so 1 and
// 1.0 address the same entry. It mirrors that unexported helper so
// the handlers can match a caller-supplied id against PendingRequest.Key.
func pendingInputKey(id json.RawMessage) string {
	var num json.Number
	if err := json.Unmarshal(id, &num); err == nil {
		if i, err := num.Int64(); err == nil {
			return fmt.Sprintf("%d", i)
		}
		if f, err := num.Float64(); err == nil {
			return fmt.Sprintf("%v", f)
		}
		return num.String()
	}
	return string(id)
}

// findPending returns the live hold for a raw request id, or nil.
func (s *pendingInputsService) findPending(requestID json.RawMessage) *acp.PendingRequest {
	key := pendingInputKey(requestID)
	for _, hold := range s.src.PendingRequests() {
		if hold == nil {
			continue
		}
		holdKey := hold.Key
		if holdKey == "" {
			holdKey = pendingInputKey(hold.ID)
		}
		if holdKey == key {
			return hold
		}
	}
	return nil
}

// WirePendingApproval renders one hold for the
// pending-approval-v1 read route (the contract fields). The request
// id passes through verbatim: a numeric ACP id stays a number, a
// string id stays a string. grantRoot and permissions have no
// producer on this host and ride null, as the contract allows.
func WirePendingApproval(hold *acp.PendingRequest) map[string]any {
	title := ""
	if hold.Title != nil {
		title = *hold.Title
	}
	var reason any
	if hold.Title != nil {
		reason = truncateUTF16(title, pendingApprovalTextLimit)
	}
	kind := hold.ApprovalKind()
	var command any
	if kind == "command" {
		if text, ok := hold.RawInput.(string); ok {
			command = truncateUTF16(text, pendingApprovalTextLimit)
		}
	}
	return map[string]any{
		"requestId":   json.RawMessage(hold.ID),
		"agentId":     hold.AgentID,
		"botId":       hold.AgentID,
		"threadId":    hold.ThreadID,
		"turnId":      hold.TurnID,
		"kind":        kind,
		"command":     command,
		"cwd":         truncateUTF16(hold.Cwd, pendingApprovalPathLimit),
		"reason":      reason,
		"grantRoot":   nil,
		"permissions": nil,
	}
}

// WirePendingPrompt renders one question hold for the
// pending-prompts-v1 list route: a single question built from the
// tool title and the option names. ACP question holds carry no
// secret/multi-select/detail signal, so isSecret and multiSelect
// ride false and detail is omitted.
func WirePendingPrompt(hold *acp.PendingRequest) map[string]any {
	title := ""
	if hold.Title != nil {
		title = *hold.Title
	}
	var options any
	if len(hold.Options) > 0 {
		wire := make([]map[string]any, 0, min(len(hold.Options), pendingPromptOptionsLimit))
		for i, option := range hold.Options {
			if i >= pendingPromptOptionsLimit {
				break
			}
			wire = append(wire, map[string]any{
				"label":       truncateUTF16(option.Name, pendingPromptLabelLimit),
				"description": "",
			})
		}
		options = wire
	}
	question := map[string]any{
		"id":          hold.QuestionID,
		"header":      truncateUTF16(title, pendingPromptHeaderLimit),
		"question":    truncateUTF16(title, pendingPromptTextLimit),
		"isSecret":    false,
		"multiSelect": false,
		"options":     options,
	}
	return map[string]any{
		"requestId": json.RawMessage(hold.ID),
		"agentId":   hold.AgentID,
		"botId":     hold.AgentID,
		"threadId":  hold.ThreadID,
		"turnId":    hold.TurnID,
		"questions": []map[string]any{question},
	}
}

// readApproval serves POST /v1/agent-approvals/read {agentId,
// requestId} -> {approval}. A hidden agent is 404 (the dispatcher
// does not pre-check this pattern's body agentId, so the handler
// filters req.HiddenAgents itself, like the list surfaces). Any
// other miss — unknown id, another agent's hold, a question hold —
// is the Bun 409 approvalInactive. Note: an agent id that does not
// exist at all also lands on the 409, because the seam carries no
// agent roster to tell it from an inactive hold.
func (s *pendingInputsService) readApproval(ctx context.Context, req Request) (Result, error) {
	if err := pendingPeerGate(req, PendingApprovalCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "requestId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	requestID, err := decodePendingRequestID(raw["requestId"])
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] {
		return Result{}, errAgentNotFound()
	}
	hold := s.findPending(requestID)
	if hold == nil || hold.AgentID != agentID || hold.IsQuestion() {
		return Result{}, errPendingInactive("This approval is no longer active.")
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"approval": WirePendingApproval(hold),
	}}, nil
}

// listPrompts serves POST /v1/agent-prompts/list {} -> {prompts}:
// every live question hold whose agent is visible, oldest first,
// capped at 200 (PENDING_PROMPTS_LIMIT).
func (s *pendingInputsService) listPrompts(ctx context.Context, req Request) (Result, error) {
	if err := pendingPeerGate(req, PendingPromptsCapability); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	prompts := make([]map[string]any, 0)
	for _, hold := range s.src.PendingRequests() {
		if hold == nil || !hold.IsQuestion() || req.HiddenAgents[hold.AgentID] {
			continue
		}
		prompts = append(prompts, PromptsFinalWirePendingPromptForPeer(hold, req.Peer))
		if len(prompts) >= pendingPromptsListLimit {
			break
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"prompts": prompts}}, nil
}

// decodePromptAnswers decodes the prompt-response answers map
// (Bun promptAnswers, request-helpers.ts): an object of at most 32
// keys, each key at most 128 UTF-16 units, each value an array of at
// most 32 strings of at most 100_000 units, 100_000 units in total.
func decodePromptAnswers(encoded json.RawMessage) (map[string][]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &raw); err != nil || raw == nil {
		return nil, errInvalid("answers is required")
	}
	if len(raw) > pendingPromptAnswersKeys {
		return nil, errInvalid("too many prompt answers")
	}
	answers := make(map[string][]string, len(raw))
	total := 0
	for key, value := range raw {
		if utf16Len(key) > pendingRequestIDMaxLen {
			return nil, errInvalid("a prompt answer is invalid")
		}
		var values []string
		if err := json.Unmarshal(value, &values); err != nil {
			return nil, errInvalid("a prompt answer is invalid")
		}
		if len(values) > pendingPromptAnswersPer {
			return nil, errInvalid("a prompt answer is invalid")
		}
		for _, item := range values {
			n := utf16Len(item)
			if n > pendingPromptAnswerText {
				return nil, errInvalid("a prompt answer is invalid")
			}
			total += n
			if total > pendingPromptAnswersTotal {
				return nil, errInvalid("prompt answers are too long")
			}
		}
		if values == nil {
			values = []string{}
		}
		answers[key] = values
	}
	return answers, nil
}

// respondPrompt serves POST /v1/prompts/respond {requestId, answers}
// -> 204. A hold owned by a hidden agent is 404 before the source is
// called; ErrUnknownHeld (unknown, already answered, or an approval
// hold) is 409. Success fires onResolved with kind "prompt".
func (s *pendingInputsService) respondPrompt(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "requestId", "answers")
	if err != nil {
		return Result{}, err
	}
	requestID, err := decodePendingRequestID(raw["requestId"])
	if err != nil {
		return Result{}, err
	}
	// Bun order (route-agents.ts): the request's agent visibility
	// check (404) runs before the answers decode (400).
	agentID := ""
	if hold := s.findPending(requestID); hold != nil {
		if req.HiddenAgents[hold.AgentID] {
			return Result{}, errAgentNotFound()
		}
		agentID = hold.AgentID
	}
	answers, err := decodePromptAnswers(raw["answers"])
	if err != nil {
		return Result{}, err
	}
	if handled, result, berr := UiBlockFinalRespondPrompt(ctx, s.src, req, requestID, answers); handled {
		if berr != nil {
			return Result{}, berr
		}
		s.resolved("prompt", requestID, agentID)
		return result, nil
	}
	if err := s.src.RespondToPrompt(requestID, answers); err != nil {
		if errors.Is(err, acp.ErrUnknownHeld) {
			return Result{}, errPendingInactive("This prompt is no longer active.")
		}
		return Result{}, err
	}
	s.resolved("prompt", requestID, agentID)
	return Result{Status: http.StatusNoContent, Body: nil}, nil
}

// respondApproval serves POST /v1/approvals/respond {requestId,
// decision} -> 204, decision accept|decline. The hidden-agent 404
// and the ErrUnknownHeld 409 mirror respondPrompt; success fires
// onResolved with kind "approval".
func (s *pendingInputsService) respondApproval(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "requestId", "decision")
	if err != nil {
		return Result{}, err
	}
	requestID, err := decodePendingRequestID(raw["requestId"])
	if err != nil {
		return Result{}, err
	}
	// Bun order (route-agents.ts): agent visibility (404) before
	// the decision decode (400).
	agentID := ""
	if hold := s.findPending(requestID); hold != nil {
		if req.HiddenAgents[hold.AgentID] {
			return Result{}, errAgentNotFound()
		}
		agentID = hold.AgentID
	}
	decision, err := decodeRawString(raw, "decision")
	if err != nil {
		return Result{}, err
	}
	if decision != "accept" && decision != "decline" {
		return Result{}, errInvalid("approval decision is invalid")
	}
	if err := s.src.RespondToApproval(requestID, decision); err != nil {
		if errors.Is(err, acp.ErrUnknownHeld) {
			return Result{}, errPendingInactive("This approval is no longer active.")
		}
		return Result{}, err
	}
	s.resolved("approval", requestID, agentID)
	return Result{Status: http.StatusNoContent, Body: nil}, nil
}
