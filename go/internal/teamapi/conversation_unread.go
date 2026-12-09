package teamapi

import (
	"context"
	"net/http"
)

// Conversation unread-from (conversation-unread-from-v1): POST
// /v1/conversations/unread-from {agentId, fromMessageId} ->
// {unreadCount, firstUnreadMessageId, throughMessageId}. Semantics
// mirror the Bun route (route-conversation-unread-from.ts +
// ConversationReadStore.markUnreadForThread): the member's read
// cursor moves to just before fromMessageId — that message and
// everything after it become unread — and the resulting read state
// is the answer. An unknown agent answers 404 agent_not_found; a
// fromMessageId outside the agent's current conversation answers 404
// (the Bun read-boundary refusal). The cursor write and the state
// computation live in SQLStore.MarkConversationUnreadFrom
// (conversation_extensions_store.go); the per-member cursor uses the
// requesting member id when the peer carries one, else the store's
// single-user resolution (memberForThread), the Go host's existing
// read-state precedent. Bun's capability-driven marker exclusions
// (routine/hosted-site noise beyond the unread filter) ride the
// turn pipeline and are not modeled here; the Go read-visible filter
// is the local analog.

// ConversationUnreadFromCapability is the capability name.
const ConversationUnreadFromCapability = "conversation-unread-from-v1"

// ConversationUnreadFromRoute is POST /v1/conversations/unread-from.
const ConversationUnreadFromRoute = "/v1/conversations/unread-from"

// ErrReadBoundaryUnavailable marks a fromMessageId that is not in the
// conversation (Bun error.backend.readBoundaryUnavailable, 404).
var ErrReadBoundaryUnavailable = &Error{Code: "not_found", Message: "read boundary unavailable", Status: 404}

// ConversationUnreadFrom is the route answer (the contract's
// fields({unreadCount: count, firstUnreadMessageId:
// nullable(identifier), throughMessageId: nullable(identifier)})).
type ConversationUnreadFrom struct {
	UnreadCount          int     `json:"unreadCount"`
	FirstUnreadMessageID *string `json:"firstUnreadMessageId"`
	ThroughMessageID     *string `json:"throughMessageId"`
}

// conversationUnreadFromStore is the narrow seam the route needs.
// *SQLStore implements it (conversation_extensions_store.go).
type conversationUnreadFromStore interface {
	MarkConversationUnreadFrom(ctx context.Context, threadID, memberID, fromMessageID string) (ConversationUnreadFrom, error)
}

// WithConversationUnreadFrom attaches POST /v1/conversations/unread-from
// and announces conversation-unread-from-v1 when the store implements
// the seam (*SQLStore does). Without the seam it attaches nothing
// and returns nil. Call it once at startup.
func (r *Router) WithConversationUnreadFrom(store Store) []string {
	seam, ok := store.(conversationUnreadFromStore)
	if store == nil || !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == ConversationUnreadFromCapability {
			if def.Announced {
				return []string{ConversationUnreadFromCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: ConversationUnreadFromRoute, Capability: ConversationUnreadFromCapability, Handler: conversationUnreadFrom(store, seam)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name:      ConversationUnreadFromCapability,
		Routes:    []RouteRef{{Method: "POST", Path: ConversationUnreadFromRoute}},
		Announced: true,
	})
	return []string{ConversationUnreadFromCapability}
}

// conversationUnreadFrom serves POST /v1/conversations/unread-from
// {agentId, fromMessageId} -> the resulting read state.
func conversationUnreadFrom(store Store, seam conversationUnreadFromStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeConvBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
		if err != nil {
			return Result{}, err
		}
		fromMessageID, err := decodeConvIdentifier(raw["fromMessageId"], "fromMessageId")
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		threadID, err := store.RequireAgent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if threadID == "" {
			return Result{}, ErrReadBoundaryUnavailable
		}
		// The Bun route refuses a boundary the around-page cannot
		// show: only a projected (visible) message of the current
		// conversation qualifies.
		row, err := store.MessageRow(ctx, threadID, fromMessageID)
		if err != nil {
			return Result{}, err
		}
		if row == nil || projectMessageRow(*row) == nil {
			return Result{}, ErrReadBoundaryUnavailable
		}
		state, err := seam.MarkConversationUnreadFrom(ctx, threadID, convMemberID(req), fromMessageID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: state}, nil
	}
}
