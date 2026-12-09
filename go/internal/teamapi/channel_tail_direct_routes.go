package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Direct-message routes (lane channel_tail): the five
// TEAM_API_ROUTES.direct routes of route-direct.ts at the fork pin
// 5221b9a222, over ChannelTailDirectStore:
//
//   - GET  /v1/direct/threads                        -> [DirectThreadSummary]
//   - POST /v1/direct/messages                       -> 201 DirectMessage
//   - GET  /v1/direct/conversations/{memberId}       -> DirectConversationSnapshot
//   - GET  /v1/direct/conversations/{memberId}/page  -> DirectConversationPage
//   - POST /v1/direct/conversations/{memberId}/read  -> DirectConversationReadState
//
// Gates mirror team-api-server.ts #requireDirectRecipient (called by
// every direct operation except listThreads): self-conversation 400
// first, then sender availability 403, then recipient availability
// 404. This host has no team-member roster (identity is attested by
// the bridge per peer), so availability is a deps seam
// (ChannelTailDeps.MemberAvailable): unwired, only the self-check and
// the authenticated-member check run — the documented divergence from
// the Bun roster lookup. A sent message publishes the Bun
// `team-direct-message` event ({type, message, memberIds}) through
// deps.OnDirectMessage; the daemon turns it into the peer broadcast
// (coordinator wiring — the store route works without it).

// Route patterns (TEAM_API_ROUTES.direct, team-api-routes.ts:47-52).
const (
	ChannelTailDirectThreadsRoute      = "/v1/direct/threads"
	ChannelTailDirectMessagesRoute     = "/v1/direct/messages"
	ChannelTailDirectConversationRoute = "/v1/direct/conversations/{memberId}"
	ChannelTailDirectPageRoute         = "/v1/direct/conversations/{memberId}/page"
	ChannelTailDirectReadRoute         = "/v1/direct/conversations/{memberId}/read"
)

// channelTailDirectRefs is the manifest route set of direct-messages
// (the baseline def baseline_caps_ext.go already ensures).
var channelTailDirectRefs = []RouteRef{
	{Method: "GET", Path: ChannelTailDirectThreadsRoute},
	{Method: "POST", Path: ChannelTailDirectMessagesRoute},
	{Method: "GET", Path: ChannelTailDirectConversationRoute},
	{Method: "GET", Path: ChannelTailDirectPageRoute},
	{Method: "POST", Path: ChannelTailDirectReadRoute},
}

type channelTailDirectService struct {
	store           *ChannelTailDirectStore
	memberAvailable func(ctx context.Context, memberID string) (bool, error)
	onDirectMessage func(event map[string]any)
}

func (s *channelTailDirectService) routes() []Route {
	return []Route{
		{Method: "GET", Pattern: ChannelTailDirectThreadsRoute, Capability: DirectMessagesCapability, Handler: s.listThreads},
		{Method: "POST", Pattern: ChannelTailDirectMessagesRoute, Capability: DirectMessagesCapability, Handler: s.sendMessage},
		{Method: "GET", Pattern: ChannelTailDirectConversationRoute, Capability: DirectMessagesCapability, Handler: s.readConversation},
		{Method: "GET", Pattern: ChannelTailDirectPageRoute, Capability: DirectMessagesCapability, Handler: s.readConversationPage},
		{Method: "POST", Pattern: ChannelTailDirectReadRoute, Capability: DirectMessagesCapability, Handler: s.markRead},
	}
}

// channelTailDirectGate is #requireDirectRecipient: self 400, sender
// (the authenticated member) 403, recipient 404. The availability
// seam is optional (see the file header).
func (s *channelTailDirectService) channelTailDirectGate(ctx context.Context, memberID, otherMemberID string) error {
	if memberID == otherMemberID {
		return errChannelTailDirectSelf
	}
	if memberID == "" {
		return errChannelTailDirectSenderUnavailable
	}
	if s.memberAvailable == nil {
		return nil
	}
	available, err := s.memberAvailable(ctx, memberID)
	if err != nil {
		return err
	}
	if !available {
		return errChannelTailDirectSenderUnavailable
	}
	available, err = s.memberAvailable(ctx, otherMemberID)
	if err != nil {
		return err
	}
	if !available {
		return errChannelTailDirectRecipientUnavailable
	}
	return nil
}

// channelTailDirectMember is the requesting member id; an absent
// member context is the Bun sender gate (403).
func channelTailDirectMember(req Request) (string, error) {
	memberID := convMemberID(req)
	if memberID == "" {
		return "", errChannelTailDirectSenderUnavailable
	}
	return memberID, nil
}

// channelTailDirectPathIdentifier is Bun pathIdentifier: URL-decode
// the segment, non-empty and at most 128 UTF-16 units, else 400.
func channelTailDirectPathIdentifier(value string) (string, error) {
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return "", errInvalid("memberId is invalid.")
	}
	if decoded == "" || utf16Len(decoded) > channelTailDirectIdentifierUTF16 {
		return "", errInvalid("memberId is invalid.")
	}
	return decoded, nil
}

// channelTailJSONObject decodes a request body that must be a JSON
// object (the Bun readJson on these routes).
func channelTailJSONObject(body json.RawMessage) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if len(strings.TrimSpace(string(body))) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	return raw, nil
}

// channelTailStringField is Bun stringField (request-helpers.ts): a
// string whose trim is non-empty and whose JS length fits the cap.
// Missing/non-string/blank answers "<field> is required."; over the
// cap answers "<field> is too long.".
func channelTailStringField(raw map[string]json.RawMessage, field string, maxUTF16 int) (string, error) {
	encoded, ok := raw[field]
	if !ok {
		return "", errInvalid(field + " is required.")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || strings.TrimSpace(value) == "" {
		return "", errInvalid(field + " is required.")
	}
	if utf16Len(value) > maxUTF16 {
		return "", errInvalid(field + " is too long.")
	}
	return value, nil
}

// listThreads serves GET /v1/direct/threads -> [DirectThreadSummary].
func (s *channelTailDirectService) listThreads(ctx context.Context, req Request) (Result, error) {
	memberID, err := channelTailDirectMember(req)
	if err != nil {
		return Result{}, err
	}
	threads, err := s.store.ListThreads(ctx, memberID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: threads}, nil
}

// sendMessage serves POST /v1/direct/messages
// {memberId, text, clientMessageId} -> 201 DirectMessage, then
// publishes the team-direct-message event (#publishDirectMessage).
func (s *channelTailDirectService) sendMessage(ctx context.Context, req Request) (Result, error) {
	raw, err := channelTailJSONObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	recipientID, err := channelTailStringField(raw, "memberId", channelTailDirectIdentifierUTF16)
	if err != nil {
		return Result{}, err
	}
	text, err := channelTailStringField(raw, "text", channelTailDirectTextUTF16)
	if err != nil {
		return Result{}, err
	}
	clientMessageID, err := channelTailStringField(raw, "clientMessageId", channelTailDirectIdentifierUTF16)
	if err != nil {
		return Result{}, err
	}
	memberID, err := channelTailDirectMember(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.channelTailDirectGate(ctx, memberID, recipientID); err != nil {
		return Result{}, err
	}
	message, err := s.store.SendMessage(ctx, memberID, recipientID, text, clientMessageID)
	if err != nil {
		return Result{}, err
	}
	if s.onDirectMessage != nil {
		s.onDirectMessage(map[string]any{
			"type":      "team-direct-message",
			"message":   message,
			"memberIds": []string{memberID, recipientID},
		})
	}
	return Result{Status: http.StatusCreated, Body: message}, nil
}

// readConversation serves GET /v1/direct/conversations/{memberId}.
func (s *channelTailDirectService) readConversation(ctx context.Context, req Request) (Result, error) {
	otherID, err := channelTailDirectPathIdentifier(req.Params["memberId"])
	if err != nil {
		return Result{}, err
	}
	memberID, err := channelTailDirectMember(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.channelTailDirectGate(ctx, memberID, otherID); err != nil {
		return Result{}, err
	}
	snapshot, err := s.store.ReadConversation(ctx, memberID, otherID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// readConversationPage serves GET
// /v1/direct/conversations/{memberId}/page?before=&around=&limit=
// (pageAnchor/pageLimit, request-helpers.ts).
func (s *channelTailDirectService) readConversationPage(ctx context.Context, req Request) (Result, error) {
	otherID, err := channelTailDirectPathIdentifier(req.Params["memberId"])
	if err != nil {
		return Result{}, err
	}
	// Bun parses the anchor/limit before the recipient gate.
	before := req.Query.Get("before")
	around := req.Query.Get("around")
	if before != "" && around != "" {
		return Result{}, errInvalid("Choose one conversation page anchor.")
	}
	anchor := ChannelTailDirectPageAnchor{Type: "latest"}
	if before != "" {
		anchor = ChannelTailDirectPageAnchor{Type: "before", Cursor: before}
	} else if around != "" {
		anchor = ChannelTailDirectPageAnchor{Type: "around", MessageID: around}
	}
	limit := 50
	if raw := req.Query.Get("limit"); raw != "" {
		value, perr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if perr != nil || value < 1 || value > channelTailDirectPageMax {
			return Result{}, errInvalid("The conversation page limit must be between 1 and 100.")
		}
		limit = int(value)
	}
	memberID, err := channelTailDirectMember(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.channelTailDirectGate(ctx, memberID, otherID); err != nil {
		return Result{}, err
	}
	page, err := s.store.ReadConversationPage(ctx, memberID, otherID, anchor, limit)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: page}, nil
}

// markRead serves POST /v1/direct/conversations/{memberId}/read
// {throughSequence} -> DirectConversationReadState. The boundary
// must be a safe integer (Bun: isNumber && Number.isSafeInteger),
// else the Bun 400 text.
func (s *channelTailDirectService) markRead(ctx context.Context, req Request) (Result, error) {
	otherID, err := channelTailDirectPathIdentifier(req.Params["memberId"])
	if err != nil {
		return Result{}, err
	}
	// Bun validates the boundary before the recipient gate.
	raw, err := channelTailJSONObject(req.Body)
	if err != nil {
		return Result{}, err
	}
	through, err := channelTailSafeInteger(raw["throughSequence"])
	if err != nil {
		return Result{}, errInvalid("Invalid direct-message read boundary.")
	}
	memberID, err := channelTailDirectMember(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.channelTailDirectGate(ctx, memberID, otherID); err != nil {
		return Result{}, err
	}
	state, err := s.store.MarkRead(ctx, memberID, otherID, through)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: state}, nil
}

// channelTailSafeInteger reports whether the raw JSON value is a
// safe integer (Bun Number.isSafeInteger) and returns it.
func channelTailSafeInteger(encoded json.RawMessage) (int64, error) {
	trimmed := strings.TrimSpace(string(encoded))
	if trimmed == "" || trimmed[0] == '"' {
		return 0, fmt.Errorf("missing integer")
	}
	var num json.Number
	if err := json.Unmarshal(encoded, &num); err != nil {
		return 0, err
	}
	value, err := num.Int64()
	if err != nil {
		return 0, err
	}
	if value > 9007199254740991 || value < -9007199254740991 {
		return 0, fmt.Errorf("integer out of safe range")
	}
	return value, nil
}
