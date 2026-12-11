package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// Message delete (message-delete-v1): POST /v1/messages/delete
// {agentId, messageId}, POST /v1/messages/delete-task
// {agentId, taskId, messageId} and POST /v1/channels/messages/delete
// {channelId, messageId} -> {}. Semantics mirror the Bun route
// (route-message-delete.ts + agent/message-deletion.ts +
// ChannelService.deleteMessage):
//
//   - An unknown or hidden agent answers 404 agent_not_found; a
//     message outside the target conversation answers 404.
//   - Permission: the deleter must have sent the message (a user
//     message whose senderMember.id is the requesting member, never a
//     routine message) or hold delete-any rights. Bun deleteAny is
//     the per-agent "manage" rank for agent/task routes and
//     canAdministerServer for the channel route; this host has no
//     per-agent ACL, so manage maps to server admin (or the local
//     socket), the session-settings mapping.
//   - Busy: a streaming message, a message of the active turn, a
//     message with an active delivery, or (channels) a message a
//     non-terminal task still references answers 409.
//   - Refusals carry the Bun reasons: forbidden 403, not-found 404,
//     busy 409.
//
// Announce policy: the capability is announced only when both
// producers are attached — the SQLStore delete seam (agent/task
// routes) and a ChannelStore (channel route). With no channel store
// the channel route answers an honest 400 and the capability stays
// unannounced.

// MessageDeleteCapability is the message-delete-v1 capability name.
const MessageDeleteCapability = "message-delete-v1"

// Message delete route paths (message-delete-v1.ts).
const (
	MessageDeleteAgentRoute   = "/v1/messages/delete"
	MessageDeleteTaskRoute    = "/v1/messages/delete-task"
	MessageDeleteChannelRoute = "/v1/channels/messages/delete"
)

// ErrMessageDeleteForbidden marks a delete of another member's
// message without delete-any rights (Bun reason "forbidden", 403).
var ErrMessageDeleteForbidden = &Error{Code: "forbidden", Message: "You can delete only the messages that you sent.", Status: 403}

// ErrMessageDeleteBusy marks a delete of a message still in flight
// (Bun reason "busy", 409).
var ErrMessageDeleteBusy = &Error{Code: "busy", Message: "This message is part of a running turn. Delete it when the turn ends.", Status: 409}

// MessageDeleteDeps is the attach surface for WithMessageDelete.
// Channels may be nil (the channel route then answers an honest 400
// and the capability stays unannounced). OnChannelChanged, when set,
// fires after a successful channel tombstone with the channel id and
// its post-delete revision (the daemon emits channels-changed).
type MessageDeleteDeps struct {
	Store            Store
	Channels         *ChannelStore
	OnChannelChanged func(channelID string, revision int64)
}

// messageDeleteStore is the narrow seam the agent/task routes need.
// *SQLStore implements it (conversation_extensions_store.go).
type messageDeleteStore interface {
	DeleteConversationMessage(ctx context.Context, threadID, messageID string) error
}

// messageDeliveryBusyStore is the optional queue-mirror busy check
// (Bun MailboxStore.getDelivery). Stores without it skip that one
// busy source; *SQLStore implements it.
type messageDeliveryBusyStore interface {
	MessageDeliveryActive(ctx context.Context, threadID, messageID string) (bool, error)
}

// WithMessageDelete attaches the three message-delete routes. It
// returns the capability names it announced (empty until a channel
// store is attached too). Call it once at startup.
func (r *Router) WithMessageDelete(deps MessageDeleteDeps) []string {
	seam, ok := deps.Store.(messageDeleteStore)
	if deps.Store == nil || !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == MessageDeleteCapability {
			if def.Announced {
				return []string{MessageDeleteCapability}
			}
			return nil
		}
	}
	announced := deps.Channels != nil
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: MessageDeleteAgentRoute, Capability: MessageDeleteCapability, Handler: deleteAgentMessage(deps, seam, false)},
		Route{Method: "POST", Pattern: MessageDeleteTaskRoute, Capability: MessageDeleteCapability, Handler: deleteAgentMessage(deps, seam, true)},
		Route{Method: "POST", Pattern: MessageDeleteChannelRoute, Capability: MessageDeleteCapability, Handler: deleteChannelMessage(deps)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name: MessageDeleteCapability,
		Routes: []RouteRef{
			{Method: "POST", Path: MessageDeleteAgentRoute},
			{Method: "POST", Path: MessageDeleteTaskRoute},
			{Method: "POST", Path: MessageDeleteChannelRoute},
		},
		Announced: announced,
	})
	if announced {
		return []string{MessageDeleteCapability}
	}
	return nil
}

// deleteAgentMessage serves POST /v1/messages/delete {agentId,
// messageId} and POST /v1/messages/delete-task {agentId, taskId,
// messageId} -> {}. The agent form targets the agent's current
// thread; the task form the task's thread.
func deleteAgentMessage(deps MessageDeleteDeps, seam messageDeleteStore, taskScoped bool) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeConvBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
		if err != nil {
			return Result{}, err
		}
		messageID, err := decodeConvIdentifier(raw["messageId"], "messageId")
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		var threadID string
		if taskScoped {
			taskID, err := decodeConvIdentifier(raw["taskId"], "taskId")
			if err != nil {
				return Result{}, err
			}
			threadID, err = deps.Store.ResolveTaskThread(ctx, agentID, taskID)
			if err != nil {
				return Result{}, err
			}
		} else {
			threadID, err = deps.Store.RequireAgent(ctx, agentID)
			if err != nil {
				return Result{}, err
			}
			if threadID == "" {
				return Result{}, ErrMessageNotFound
			}
		}
		row, err := deps.Store.MessageRow(ctx, threadID, messageID)
		if err != nil {
			return Result{}, err
		}
		if row == nil {
			return Result{}, ErrMessageNotFound
		}
		memberID := convMemberID(req)
		if !channelPrivileged(req) && !messageSentBy(*row, memberID) {
			return Result{}, ErrMessageDeleteForbidden
		}
		busy, err := convMessageBusy(ctx, deps.Store, agentID, threadID, row)
		if err != nil {
			return Result{}, err
		}
		if busy {
			return Result{}, ErrMessageDeleteBusy
		}
		if err := seam.DeleteConversationMessage(ctx, threadID, messageID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// deleteChannelMessage serves POST /v1/channels/messages/delete
// {channelId, messageId} -> {}. Without a channel store it answers
// the Bun flag-off 400 (channelsUnsupported). An unknown channel
// answers 404; the tombstone itself is ChannelStore.DeleteMessage.
func deleteChannelMessage(deps MessageDeleteDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeConvBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeConvIdentifier(raw["channelId"], "channelId")
		if err != nil {
			return Result{}, err
		}
		messageID, err := decodeConvIdentifier(raw["messageId"], "messageId")
		if err != nil {
			return Result{}, err
		}
		if deps.Channels == nil {
			return Result{}, errUnsupported("Channel chats are not supported by this connection.")
		}
		if _, found, err := deps.Channels.Get(ctx, channelID); err != nil {
			return Result{}, err
		} else if !found {
			return Result{}, ErrChannelNotFound
		}
		entry, err := deps.Channels.Message(ctx, channelID, messageID)
		if err != nil {
			return Result{}, err
		}
		if entry == nil {
			return Result{}, ErrMessageNotFound
		}
		memberID := convMemberID(req)
		deleteAny := channelPrivileged(req)
		if !deleteAny && !(entry.AuthorKind == "member" && entry.AuthorID == memberID) {
			return Result{}, ErrMessageDeleteForbidden
		}
		busy, err := deps.Channels.MessageBusy(ctx, channelID, entry)
		if err != nil {
			return Result{}, err
		}
		if busy {
			return Result{}, ErrMessageDeleteBusy
		}
		updated, err := deps.Channels.DeleteMessage(ctx, channelID, messageID)
		if err != nil {
			return Result{}, err
		}
		if deps.OnChannelChanged != nil && updated != nil {
			deps.OnChannelChanged(channelID, updated.Revision)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// convMemberID is the requesting member id (Request.Member already
// carries the peer's; the fallback covers direct handler calls).
func convMemberID(req Request) string {
	if req.Member != "" {
		return req.Member
	}
	return req.Peer.MemberID
}

// convMessageMeta is the slice of a message's JSON the delete rules
// read (Bun sentBy + delivery busy check).
type convMessageMeta struct {
	Source       string `json:"source"`
	SenderMember *struct {
		ID string `json:"id"`
	} `json:"senderMember"`
	Delivery *struct {
		Status string `json:"status"`
	} `json:"delivery"`
}

func parseConvMessageMeta(row MessageRow) convMessageMeta {
	var meta convMessageMeta
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &meta)
	}
	return meta
}

// messageSentBy mirrors Bun sentBy: a user message, not from a
// routine, sent by the requesting member.
func messageSentBy(row MessageRow, memberID string) bool {
	if row.Author != "user" || memberID == "" {
		return false
	}
	meta := parseConvMessageMeta(row)
	if meta.Source == "routine" {
		return false
	}
	return meta.SenderMember != nil && meta.SenderMember.ID != "" && meta.SenderMember.ID == memberID
}

// convMessageBusy mirrors the Bun #busy check over what this host can
// see: streaming status, the thread's active turn, an active delivery
// on the message, and the queue mirror's active delivery.
func convMessageBusy(ctx context.Context, store Store, agentID, threadID string, row *MessageRow) (bool, error) {
	if row.Status == "streaming" {
		return true, nil
	}
	if _, activeTurnID, err := store.ThreadMeta(ctx, agentID, threadID); err != nil {
		return false, err
	} else if activeTurnID != nil && *activeTurnID != "" && row.TurnID == *activeTurnID {
		return true, nil
	}
	if meta := parseConvMessageMeta(*row); meta.Delivery != nil {
		switch meta.Delivery.Status {
		case "queued", "starting", "running":
			return true, nil
		}
	}
	if busyStore, ok := store.(messageDeliveryBusyStore); ok {
		active, err := busyStore.MessageDeliveryActive(ctx, threadID, row.MessageID)
		if err != nil {
			return false, err
		}
		if active {
			return true, nil
		}
	}
	return false, nil
}

// decodeConvBody decodes a request body that must be a JSON object.
// Extra keys are ignored, matching the Bun route's field picks
// (stringField) over the non-exact contract fields decoder.
func decodeConvBody(body json.RawMessage) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	return raw, nil
}

// decodeConvIdentifier validates one contract identifier: a non-empty
// string of at most 128 UTF-16 units with no whitespace or control
// characters (admin-wire identifier + the route's stringField trim
// rule).
func decodeConvIdentifier(raw json.RawMessage, field string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errInvalid(field + " must be a string")
	}
	if value == "" || utf16Len(value) > 128 {
		return "", errInvalid("invalid " + field)
	}
	for _, r := range value {
		if r <= ' ' || r == 0x7f {
			return "", errInvalid("invalid " + field)
		}
	}
	return value, nil
}
