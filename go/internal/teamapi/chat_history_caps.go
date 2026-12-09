// Chat-history capability consolidation (lane chat_history): the
// single decision point for chat-history-v1,
// conversation-delta-item-type-v1, message-client-id-v1,
// direct-messages, channel-picture-v1 and file-request-id-v1.
// Entry point: WithChatHistoryCapabilities (the established With*
// pattern — ensure the manifest def idempotently, register or wrap
// routes, announce ONLY with route + real producer + hermetic test).
// The daemon wiring is a coordinator line (see docs/lanes/
// chat_history.md for the exact anchors).
//
// Evidence at the fork pin (5221b9a222):
//
//   - chat-history-v1 (chat-history-v1.ts): POST
//     /v1/agent-history/delete {agentId}, /v1/channels/context/clear
//     {channelId}, /v1/channels/context/compact {channelId},
//     /v1/channels/history/delete {channelId} -> {}. Bun producer:
//     route-chat-history.ts -> AgentService.deleteAgentHistory /
//     clearChannelContext / compactChannelContext /
//     deleteChannelHistory. Go: conv_ext.go already serves all four
//     routes over the SQL store (ConvExtDeleteThreadHistory,
//     ChannelStore.ConvExtClearChannelContext /
//     ConvExtDeleteChannelHistory) behind the ConvExtContextOps seam
//     (the channel clear/delete hooks end member sessions through
//     it). Announced here only when the store implements the seam, a
//     channel store AND a ready ContextOps are wired AND the four
//     routes are served — the conv_ext gate, re-checked so this
//     attach is the one place the ruling is made. Without a live
//     provider-session port (prompts_ext.go: ephemeral per-turn ACP
//     clients cannot compact/rotate) the channel routes answer the
//     honest 400 and the capability stays unannounced.
//   - conversation-delta-item-type-v1 (no routes): the pure
//     transformers live in conv_ext.go
//     (ConvExtWithConversationDeltaItemType /
//     ConvExtWithAgentTaskDeltaItemType). The Bun producer is
//     agent/delta-buffer.ts #send (conversation-delta events carry
//     the stored/streaming message itemType) translated to
//     agent-task-conversation-delta by agent-tasks.ts. This host's
//     turn driver streams agent_message_chunk and emits NO
//     conversation-delta event today, so there is no emitter: this
//     file ships the event builders + per-peer projectors over the
//     stored-message source (itemType final_answer /
//     routine_quiet_answer, turns_ext.go) and announces only when
//     deps.ConversationDeltaEmitter is wired — i.e. only together
//     with a real fan-out that emits both delta event types.
//   - message-client-id-v1 (no routes): decodeMessageClientId
//     (identifier rule) in the contracts; the Bun adapters copy
//     clientMessageId from send requests onto the decoded request
//     and agent-service dedupes by userSendKey (mailbox
//     taskIdForKey, USER_SEND_RETRY_WINDOW_MS = 24h); the renderer
//     only treats a send as retry-safe when the capability is
//     announced. This host today: sends accept clientMessageId with
//     the silent-drop decode, StartTaskWithOptions discards it
//     ("the client id rides no row", turns.go), the stored message
//     JSON carries no clientMessageId, and only the queued path
//     uses it (as the queue entry MessageID). This file adds the
//     missing producer at the Router layer: a singleflight dedupe
//     wrapper (24h replay window, failures never cached) around
//     the already-routed agent-tasks/start, agent-tasks/send and
//     agents/{id}/messages handlers. Announced only when all three
//     handlers were present and wrapped at attach time. Conversion
//     note: the wrapper keys on the route layer's silent-drop
//     decode (decodeClientMessageID), matching the existing Go
//     send routes — a malformed id simply bypasses dedupe instead
//     of throwing like the Bun protocol adapter.
//   - direct-messages: GET /v1/direct/threads, POST
//     /v1/direct/messages, GET /v1/direct/conversations/{memberId}
//     (+/page, POST /read) (route-direct.ts over TeamChatStore).
//     The Bun HEADLESS host passes no chat option, so its routes
//     answer "Direct messages are unavailable." (#requireChat) and
//     Go has no direct-message store either (no projection_direct_*
//     tables are created or read here). This file registers the
//     five routes behind the ChatHistoryDirectMessages seam: with a
//     nil seam they answer the Bun headless honest 400 verbatim;
//     the capability announces only with a real seam, which this
//     lane deliberately does not fabricate.
//   - channel-picture-v1: GET/PUT/DELETE /v1/channels/image move
//     raw image bytes + Content-Type, which the JSON Router cannot
//     carry (no binary seam — channels.go, attachment_extras.go).
//     The producer half is complete in chat_history_picture.go
//     (ChatHistoryChannelPicture over ChanExtChannelImages +
//     ChannelStore, mirroring route-channels.ts routeChannelImage
//     and ChannelService.setImage). Announced here only when the
//     three routes are actually served by the Router; until the
//     coordinator's binary REF lands the def stays declared and
//     unannounced (see the picture file header).
//   - file-request-id-v1 (no routes): framing marker
//     (webrtc-framing.ts); the Bun host peer passes the RPC
//     requestId into the file result (FileMeta.requestId) for
//     protocol >= 10 peers that claimed it
//     (team-webrtc-host-peer.ts). Go's webrtc.FileMeta has no
//     requestId field yet (bridge_binary_filemeta.go records the
//     extension as coordinator work), so this file ships the pure
//     per-peer projector (ChatHistoryWithFileRequestID) and
//     announces only when deps.FileRequestID is set — the
//     coordinator sets it in the same batch that adds the FileMeta
//     field and stamps it in the remote bridge.
//
// Announce rule (repo invariant): route + real producer + hermetic
// test. Call WithChatHistoryCapabilities once at startup AFTER
// NewRouter, WithTurnDriver, WithChannels and WithConvExt (it
// re-checks their routes and wraps the turn-driver send handlers).
// It returns the capability names this call announced, for the
// daemon to log.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Lane-prefixed aliases for the six capability names (the string
// constants live with their owning attaches: conv_ext.go,
// chan_ext.go, baseline_caps_ext.go).
const (
	ChatHistoryCapability               = ConvExtChatHistoryCapability
	ChatHistoryConversationDeltaCap     = ConvExtConversationDeltaCapability
	ChatHistoryMessageClientIDCap       = ConvExtMessageClientIDCapability
	ChatHistoryDirectMessagesCapability = DirectMessagesCapability
	ChatHistoryChannelPictureCapability = ChannelPictureCapability
	ChatHistoryFileRequestIDCapability  = FileRequestIDCapability
)

// Direct-message route paths (TEAM_API_ROUTES.direct,
// route-direct.ts).
const (
	ChatHistoryDirectThreadsRoute        = "/v1/direct/threads"
	ChatHistoryDirectMessagesRoute       = "/v1/direct/messages"
	ChatHistoryDirectConversationRoute   = "/v1/direct/conversations/{memberId}"
	ChatHistoryDirectPageRoute           = "/v1/direct/conversations/{memberId}/page"
	ChatHistoryDirectReadRoute           = "/v1/direct/conversations/{memberId}/read"
	chatHistoryDirectMessageTextMaxUTF16 = 20_000 // INPUT_LIMITS.directMessageText
	chatHistoryDirectUnavailableText     = "Direct messages are unavailable."
)

// chatHistoryClientIDWindow is USER_SEND_RETRY_WINDOW_MS
// (agent-service.ts): a clientMessageId send key replays its first
// successful answer for 24 hours.
const chatHistoryClientIDWindow = 24 * time.Hour

// chatHistoryClientIDMaxEntries bounds the dedupe registry; the
// oldest keys are evicted first (the Bun mailbox forgets expired
// keys the same way, by window).
const chatHistoryClientIDMaxEntries = 4096

// ChatHistoryDirectPageAnchor is Bun pageAnchor(url)
// (request-helpers.ts): {type:"before", cursor},
// {type:"around", messageId} or {type:"latest"}.
type ChatHistoryDirectPageAnchor struct {
	Type      string
	Cursor    string
	MessageID string
}

// ChatHistoryDirectMessages is the direct-chat producer seam
// (route-direct.ts DirectRouteDependencies). No implementation
// ships with this lane: the Go host has no direct store and the
// Bun headless host itself runs without one. Implementations
// return wire-shaped values (the shapes TeamChatStore produces:
// thread summaries, conversation snapshots/pages, the sent
// message, the read state); *Error values pass through to the
// peer, any other error answers 500.
type ChatHistoryDirectMessages interface {
	ListDirectThreads(ctx context.Context, memberID string) (any, error)
	SendDirectMessage(ctx context.Context, senderMemberID, memberID, text, clientMessageID string) (any, error)
	ReadDirectConversation(ctx context.Context, memberID, otherMemberID string) (any, error)
	ReadDirectConversationPage(ctx context.Context, memberID, otherMemberID string, anchor ChatHistoryDirectPageAnchor, limit int) (any, error)
	MarkDirectRead(ctx context.Context, memberID, otherMemberID string, throughSequence int64) (any, error)
}

// ChatHistoryDeps is everything WithChatHistoryCapabilities needs.
// Every field is optional; a nil producer keeps its capability
// unannounced. ConversationDeltaEmitter is the producer claim
// behind conversation-delta-item-type-v1: pass it ONLY together
// with a fan-out that actually emits conversation-delta and
// agent-task-conversation-delta events (built via
// ChatHistoryBuildConversationDelta /
// ChatHistoryBuildAgentTaskDelta). FileRequestID is the producer
// claim behind file-request-id-v1: set it ONLY in the batch that
// adds the FileMeta requestId field and stamps it in the bridge.
// ClientIDClock overrides the dedupe registry clock (tests).
type ChatHistoryDeps struct {
	Store                    Store
	Channels                 *ChannelStore
	ContextOps               ConvExtContextOps
	DirectMessages           ChatHistoryDirectMessages
	ChannelPicture           *ChatHistoryChannelPicture
	ConversationDeltaEmitter func(event map[string]any)
	FileRequestID            bool
	ClientIDClock            func() time.Time
}

// chatHistoryContextOpsReady reports whether ops is a usable
// context seam (a typed-nil *PromptsExtContextOps interface value
// is not ready).
func chatHistoryContextOpsReady(ops ConvExtContextOps) bool {
	if ops == nil {
		return false
	}
	if adapter, ok := ops.(*PromptsExtContextOps); ok {
		return adapter.Ready()
	}
	return true
}

// ---------------------------------------------------------------------
// conversation-delta-item-type-v1: builders + per-peer projectors
// ---------------------------------------------------------------------

// chatHistoryDeltaString reads one required string field of a
// delta source record.
func chatHistoryDeltaString(source map[string]any, field string) (string, error) {
	value, ok := source[field].(string)
	if !ok || value == "" {
		return "", fmt.Errorf("chat_history: delta source missing %s", field)
	}
	return value, nil
}

// ChatHistoryBuildConversationDelta builds one conversation-delta
// event the way Bun delta-buffer #send does: from the stored (or
// streaming) source message — {type, agentId, threadId, turnId,
// messageId, delta, createdAt, revision, itemType?} — copying a
// bounded source itemType through the contract transformer. An
// invalid source itemType errors (host-side emission, not the
// sending drop).
func ChatHistoryBuildConversationDelta(source map[string]any, delta string, revision int64) (map[string]any, error) {
	event, err := chatHistoryDeltaBase(source, delta, revision, "conversation-delta")
	if err != nil {
		return nil, err
	}
	projected, err := ConvExtWithConversationDeltaItemType(event, source, false)
	if err != nil {
		return nil, err
	}
	record, ok := projected.(map[string]any)
	if !ok {
		return nil, errors.New("chat_history: delta projection lost its record")
	}
	return record, nil
}

// ChatHistoryBuildAgentTaskDelta builds the agent-task twin of a
// conversation delta (agent-tasks.ts: {...event,
// type:"agent-task-conversation-delta", taskId}).
func ChatHistoryBuildAgentTaskDelta(source map[string]any, delta string, revision int64, taskID string) (map[string]any, error) {
	if taskID == "" {
		return nil, errors.New("chat_history: delta source missing taskId")
	}
	event, err := chatHistoryDeltaBase(source, delta, revision, "agent-task-conversation-delta")
	if err != nil {
		return nil, err
	}
	event["taskId"] = taskID
	projected, err := ConvExtWithAgentTaskDeltaItemType(event, source, false)
	if err != nil {
		return nil, err
	}
	record, ok := projected.(map[string]any)
	if !ok {
		return nil, errors.New("chat_history: delta projection lost its record")
	}
	return record, nil
}

func chatHistoryDeltaBase(source map[string]any, delta string, revision int64, eventType string) (map[string]any, error) {
	if source == nil {
		return nil, errors.New("chat_history: delta source is nil")
	}
	event := map[string]any{"type": eventType, "delta": delta, "revision": revision}
	for _, field := range []string{"agentId", "threadId", "turnId", "messageId", "createdAt"} {
		value, err := chatHistoryDeltaString(source, field)
		if err != nil {
			return nil, err
		}
		event[field] = value
	}
	// Wire dual-key (v8 codec requires botId; the optional
	// agent-task-conversation-delta validator reads agentId and
	// ignores extras): without botId the client rejects the frame
	// as malformed and drops the peer on the first chunk.
	event["botId"] = event["agentId"]
	if _, present := source["itemType"]; present {
		// Copied (and validated) by the transformers in the
		// builders; seed it so a sending-drop keeps parity
		// obvious in tests.
		event["itemType"] = source["itemType"]
	}
	return event, nil
}

// ChatHistoryProjectConversationDeltaForPeer applies the
// conversation-delta-item-type-v1 projection for one peer: a peer
// that claimed the capability (or carries no capability list) gets
// the source itemType copied; any other peer gets the event with
// itemType stripped. The input is never mutated.
func ChatHistoryProjectConversationDeltaForPeer(projected, source any, peer PeerContext) (any, error) {
	return chatHistoryProjectDeltaForPeer(projected, source, peer, "conversation-delta", ChatHistoryConversationDeltaCap, ConvExtWithConversationDeltaItemType)
}

// ChatHistoryProjectAgentTaskDeltaForPeer is the agent-task twin
// of ChatHistoryProjectConversationDeltaForPeer.
func ChatHistoryProjectAgentTaskDeltaForPeer(projected, source any, peer PeerContext) (any, error) {
	return chatHistoryProjectDeltaForPeer(projected, source, peer, "agent-task-conversation-delta", ChatHistoryConversationDeltaCap, ConvExtWithAgentTaskDeltaItemType)
}

func chatHistoryProjectDeltaForPeer(projected, source any, peer PeerContext, eventType, capability string, apply func(projected, source any, sending bool) (any, error)) (any, error) {
	claimed := len(peer.Capabilities) == 0 || PromptsExtPeerHasCapability(peer, capability)
	if claimed {
		return apply(projected, source, false)
	}
	record, ok := projected.(map[string]any)
	if !ok || record["type"] != eventType {
		return projected, nil
	}
	if _, present := record["itemType"]; !present {
		return projected, nil
	}
	out := make(map[string]any, len(record)-1)
	for key, value := range record {
		if key != "itemType" {
			out[key] = value
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------
// message-client-id-v1: strict decode + source projection
// ---------------------------------------------------------------------

// ChatHistoryDecodeMessageClientID mirrors decodeMessageClientId
// over a raw request body: an absent clientMessageId yields
// ok=false; a present one must be an identifier (non-empty, at
// most 128 UTF-16 units) or it errors. This is the strict adapter
// rule; the send routes keep their silent-drop decode.
func ChatHistoryDecodeMessageClientID(body json.RawMessage) (string, bool, error) {
	if len(body) == 0 {
		return "", false, nil
	}
	var record map[string]any
	if err := json.Unmarshal(body, &record); err != nil {
		return "", false, errInvalid("request body must be a JSON object")
	}
	return ConvExtDecodeMessageClientID(record)
}

// ChatHistoryWithMessageClientID copies a source message's
// clientMessageId onto its projection (the v8-adapter rule),
// validating it strictly. The source is read-only; the returned
// record is a copy. A source without the field projects
// unchanged.
func ChatHistoryWithMessageClientID(projected map[string]any, source any) (map[string]any, error) {
	id, present, err := ConvExtDecodeMessageClientID(source)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(projected))
	for key, value := range projected {
		out[key] = value
	}
	if present {
		out["clientMessageId"] = id
	}
	return out, nil
}

// ---------------------------------------------------------------------
// message-client-id-v1: send dedupe wrapper (the producer)
// ---------------------------------------------------------------------

type chatHistoryClientIDEntry struct {
	result  Result
	expires time.Time
}

type chatHistoryClientIDCall struct {
	done   chan struct{}
	result Result
	err    error
}

// chatHistoryClientIDRegistry is the in-router dedupe store
// behind message-client-id-v1 (Bun: mailbox taskIdForKey +
// #pendingTaskStarts). One call per key executes; concurrent
// duplicates wait for it; a successful answer replays for the
// retry window. Failures are never cached. Keys are scoped by
// route pattern + member + agent + client id (Bun userSendKey
// scopes by sender + agent + client id).
type chatHistoryClientIDRegistry struct {
	mu       sync.Mutex
	entries  map[string]chatHistoryClientIDEntry
	order    []string
	inFlight map[string]*chatHistoryClientIDCall
	now      func() time.Time
}

func newChatHistoryClientIDRegistry(now func() time.Time) *chatHistoryClientIDRegistry {
	if now == nil {
		now = time.Now
	}
	return &chatHistoryClientIDRegistry{
		entries:  make(map[string]chatHistoryClientIDEntry),
		inFlight: make(map[string]*chatHistoryClientIDCall),
		now:      now,
	}
}

// chatHistorySendAgentID extracts the agent scope of one send
// request (body agentId for the task routes, the {id} param for
// the messages route). An unreadable scope yields "" and the
// wrapper passes through to the inner handler, which owns the
// real validation errors.
func chatHistorySendAgentID(req Request) string {
	if agentID := req.Params["id"]; agentID != "" {
		return agentID
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &raw); err != nil {
		return ""
	}
	var agentID string
	if err := json.Unmarshal(raw["agentId"], &agentID); err != nil {
		return ""
	}
	return agentID
}

// wrap returns inner guarded by the dedupe registry for this
// route pattern.
func (reg *chatHistoryClientIDRegistry) wrap(pattern string, inner Handler) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &raw); err != nil {
			return inner(ctx, req)
		}
		clientID := decodeClientMessageID(raw)
		if clientID == "" {
			return inner(ctx, req)
		}
		key := pattern + "\x00" + convMemberID(req) + "\x00" + chatHistorySendAgentID(req) + "\x00" + clientID

		reg.mu.Lock()
		if entry, ok := reg.entries[key]; ok {
			if reg.now().Before(entry.expires) {
				reg.mu.Unlock()
				return entry.result, nil
			}
			delete(reg.entries, key)
		}
		if call, ok := reg.inFlight[key]; ok {
			reg.mu.Unlock()
			select {
			case <-call.done:
				return call.result, call.err
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}
		call := &chatHistoryClientIDCall{done: make(chan struct{})}
		reg.inFlight[key] = call
		reg.mu.Unlock()

		result, err := inner(ctx, req)

		reg.mu.Lock()
		delete(reg.inFlight, key)
		if err == nil && result.Status >= 200 && result.Status < 300 {
			if _, exists := reg.entries[key]; !exists {
				reg.order = append(reg.order, key)
				for len(reg.order) > chatHistoryClientIDMaxEntries {
					oldest := reg.order[0]
					reg.order = reg.order[1:]
					delete(reg.entries, oldest)
				}
			}
			reg.entries[key] = chatHistoryClientIDEntry{
				result:  result,
				expires: reg.now().Add(chatHistoryClientIDWindow),
			}
		}
		call.result, call.err = result, err
		close(call.done)
		reg.mu.Unlock()
		return result, err
	}
}

// ---------------------------------------------------------------------
// file-request-id-v1: per-peer FileMeta projector
// ---------------------------------------------------------------------

// ChatHistoryWithFileRequestID stamps the RPC requestId onto one
// file-result meta for a protocol >= 10 peer that claimed
// file-request-id-v1 (team-webrtc-host-peer.ts: the file result
// carries the request id so the client transport can correlate
// the transfer). Any other peer, or an unusable request id, gets
// the meta back unchanged (a copy; the input is never mutated).
func ChatHistoryWithFileRequestID(meta map[string]any, requestID string, peer PeerContext) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for key, value := range meta {
		out[key] = value
	}
	if peer.Protocol < 10 || !PromptsExtPeerHasCapability(peer, ChatHistoryFileRequestIDCapability) {
		return out
	}
	if requestID == "" || utf16Len(requestID) > 128 || !validIdentifier(requestID) {
		return out
	}
	out["requestId"] = requestID
	return out
}

// ---------------------------------------------------------------------
// direct-messages: honest routes behind the seam
// ---------------------------------------------------------------------

type chatHistoryDirectService struct {
	direct ChatHistoryDirectMessages
}

// chatHistoryDirectUnavailable is the Bun headless answer
// (#requireChat): the routes exist, the producer does not.
var chatHistoryDirectUnavailable = errUnsupported(chatHistoryDirectUnavailableText)

func (s *chatHistoryDirectService) listThreads(ctx context.Context, req Request) (Result, error) {
	if s.direct == nil {
		return Result{}, chatHistoryDirectUnavailable
	}
	body, err := s.direct.ListDirectThreads(ctx, convMemberID(req))
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *chatHistoryDirectService) sendMessage(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "memberId", "text", "clientMessageId")
	if err != nil {
		return Result{}, err
	}
	memberID, err := decodeStringField(raw, "memberId")
	if err != nil {
		return Result{}, err
	}
	clientID, err := decodeStringField(raw, "clientMessageId")
	if err != nil {
		return Result{}, err
	}
	var text string
	if err := json.Unmarshal(raw["text"], &text); err != nil {
		return Result{}, errInvalid("text must be a string")
	}
	if utf16Len(text) > chatHistoryDirectMessageTextMaxUTF16 {
		return Result{}, errInvalid("text is too long")
	}
	if s.direct == nil {
		return Result{}, chatHistoryDirectUnavailable
	}
	body, err := s.direct.SendDirectMessage(ctx, convMemberID(req), memberID, text, clientID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusCreated, Body: body}, nil
}

// chatHistoryPathMemberID validates one routed memberId path
// segment with the package identifier decoder.
func chatHistoryPathMemberID(req Request) (string, error) {
	encoded, err := json.Marshal(req.Params["memberId"])
	if err != nil {
		return "", errInvalid("invalid memberId")
	}
	return decodeStringField(map[string]json.RawMessage{"memberId": encoded}, "memberId")
}

func (s *chatHistoryDirectService) conversation(ctx context.Context, req Request) (Result, error) {
	otherID, err := chatHistoryPathMemberID(req)
	if err != nil {
		return Result{}, err
	}
	if s.direct == nil {
		return Result{}, chatHistoryDirectUnavailable
	}
	body, err := s.direct.ReadDirectConversation(ctx, convMemberID(req), otherID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *chatHistoryDirectService) conversationPage(ctx context.Context, req Request) (Result, error) {
	otherID, err := chatHistoryPathMemberID(req)
	if err != nil {
		return Result{}, err
	}
	before := req.Query.Get("before")
	around := req.Query.Get("around")
	if before != "" && around != "" {
		return Result{}, errInvalid("Choose one conversation page anchor.")
	}
	anchor := ChatHistoryDirectPageAnchor{Type: "latest"}
	if before != "" {
		anchor = ChatHistoryDirectPageAnchor{Type: "before", Cursor: before}
	} else if around != "" {
		anchor = ChatHistoryDirectPageAnchor{Type: "around", MessageID: around}
	}
	limit := 50
	if rawLimit := req.Query.Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 100 {
			return Result{}, errInvalid("The conversation page limit must be between 1 and 100.")
		}
		limit = parsed
	}
	if s.direct == nil {
		return Result{}, chatHistoryDirectUnavailable
	}
	body, err := s.direct.ReadDirectConversationPage(ctx, convMemberID(req), otherID, anchor, limit)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *chatHistoryDirectService) conversationRead(ctx context.Context, req Request) (Result, error) {
	otherID, err := chatHistoryPathMemberID(req)
	if err != nil {
		return Result{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &raw); err != nil {
		return Result{}, errInvalid("request body must be a JSON object")
	}
	encoded, ok := raw["throughSequence"]
	if !ok {
		return Result{}, errInvalid("Invalid direct-message read boundary.")
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return Result{}, errInvalid("Invalid direct-message read boundary.")
	}
	num, isNum := value.(json.Number)
	if !isNum {
		return Result{}, errInvalid("Invalid direct-message read boundary.")
	}
	through, err := num.Int64()
	if err != nil {
		return Result{}, errInvalid("Invalid direct-message read boundary.")
	}
	if s.direct == nil {
		return Result{}, chatHistoryDirectUnavailable
	}
	body, err := s.direct.MarkDirectRead(ctx, convMemberID(req), otherID, through)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

// ---------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------

// WithChatHistoryCapabilities ensures the manifest entries of the
// six lane capabilities, registers the direct-message routes
// (honest-400 while the seam is unwired), wraps the turn-driver
// send handlers with the clientMessageId dedupe producer, and
// announces each capability whose route + producer are complete
// (see the file header for the per-capability ruling). Call it
// once at startup AFTER NewRouter, WithTurnDriver, WithChannels
// and WithConvExt. Idempotent in effect: direct routes are
// upserted and the send wrappers re-decide the same announcements
// (a second call wraps around the first wrapper with a fresh
// registry — replays still short-circuit at the outer layer). It
// returns the capability names this call announced, for the
// daemon to log.
func (r *Router) WithChatHistoryCapabilities(deps ChatHistoryDeps) []string {
	// The chat-history gate mirrors conv_ext: the SQL seam, a
	// channel store and a ready ContextOps. Computed before the
	// lock (no router state touched).
	_, hasSQLSeam := deps.Store.(convExtStore)
	chatHistoryReady := deps.Store != nil && hasSQLSeam && deps.Channels != nil && chatHistoryContextOpsReady(deps.ContextOps)

	direct := &chatHistoryDirectService{direct: deps.DirectMessages}
	registry := newChatHistoryClientIDRegistry(deps.ClientIDClock)

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}

	// Manifest entries (idempotent; refs union with earlier
	// attaches — channel-picture keeps the chan_ext refs).
	r.ensureCapabilityDefLocked(ChatHistoryCapability, []RouteRef{
		{Method: "POST", Path: ConvExtAgentHistoryDeleteRoute},
		{Method: "POST", Path: ConvExtChannelContextClearRoute},
		{Method: "POST", Path: ConvExtChannelContextCompact},
		{Method: "POST", Path: ConvExtChannelHistoryDeleteRoute},
	})
	r.ensureCapabilityDefLocked(ChatHistoryConversationDeltaCap, nil)
	r.ensureCapabilityDefLocked(ChatHistoryMessageClientIDCap, nil)
	r.ensureCapabilityDefLocked(ChatHistoryDirectMessagesCapability, []RouteRef{
		{Method: "GET", Path: ChatHistoryDirectThreadsRoute},
		{Method: "POST", Path: ChatHistoryDirectMessagesRoute},
		{Method: "GET", Path: ChatHistoryDirectConversationRoute},
		{Method: "GET", Path: ChatHistoryDirectPageRoute},
		{Method: "POST", Path: ChatHistoryDirectReadRoute},
	})
	r.ensureCapabilityDefLocked(ChatHistoryChannelPictureCapability, []RouteRef{
		{Method: "GET", Path: ChannelImageRoute},
		{Method: "PUT", Path: ChannelImageRoute},
		{Method: "DELETE", Path: ChannelImageRoute},
	})
	r.ensureCapabilityDefLocked(ChatHistoryFileRequestIDCapability, nil)

	upsertRoute := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				return
			}
		}
		r.routes = append(r.routes, route)
	}

	// direct-messages routes (honest-400 until a seam lands).
	upsertRoute(Route{Method: "GET", Pattern: ChatHistoryDirectThreadsRoute, Capability: ChatHistoryDirectMessagesCapability, Handler: direct.listThreads})
	upsertRoute(Route{Method: "POST", Pattern: ChatHistoryDirectMessagesRoute, Capability: ChatHistoryDirectMessagesCapability, Handler: direct.sendMessage})
	upsertRoute(Route{Method: "GET", Pattern: ChatHistoryDirectConversationRoute, Capability: ChatHistoryDirectMessagesCapability, Handler: direct.conversation})
	upsertRoute(Route{Method: "GET", Pattern: ChatHistoryDirectPageRoute, Capability: ChatHistoryDirectMessagesCapability, Handler: direct.conversationPage})
	upsertRoute(Route{Method: "POST", Pattern: ChatHistoryDirectReadRoute, Capability: ChatHistoryDirectMessagesCapability, Handler: direct.conversationRead})

	// message-client-id-v1: wrap the send handlers the turn
	// driver installed (start/send/messages). Announced only when
	// all three were present with handlers and got wrapped.
	wrapped := map[string]bool{}
	for i := range r.routes {
		if r.routes[i].Handler == nil || r.routes[i].Method != "POST" {
			continue
		}
		switch r.routes[i].Pattern {
		case "/v1/agent-tasks/start", "/v1/agent-tasks/send", "/v1/agents/{id}/messages":
			r.routes[i].Handler = registry.wrap(r.routes[i].Pattern, r.routes[i].Handler)
			wrapped[r.routes[i].Pattern] = true
		}
	}

	// --- announcements (route + producer + test gates) ----------
	if chatHistoryReady &&
		r.baselineRouteServedLocked("POST", ConvExtAgentHistoryDeleteRoute) &&
		r.baselineRouteServedLocked("POST", ConvExtChannelContextClearRoute) &&
		r.baselineRouteServedLocked("POST", ConvExtChannelContextCompact) &&
		r.baselineRouteServedLocked("POST", ConvExtChannelHistoryDeleteRoute) {
		announce(ChatHistoryCapability)
	} else {
		// Enforce the gate in both directions: WithConvExt
		// announces chat-history-v1 on a non-nil ContextOps
		// interface, which a typed-nil *PromptsExtContextOps
		// satisfies. A port-less adapter must never leave the
		// capability announced.
		for i := range r.defs {
			if r.defs[i].Name == ChatHistoryCapability {
				r.defs[i].Announced = false
			}
		}
	}
	if deps.ConversationDeltaEmitter != nil {
		announce(ChatHistoryConversationDeltaCap)
	}
	if wrapped["/v1/agent-tasks/start"] && wrapped["/v1/agent-tasks/send"] && wrapped["/v1/agents/{id}/messages"] {
		announce(ChatHistoryMessageClientIDCap)
	}
	if deps.DirectMessages != nil {
		announce(ChatHistoryDirectMessagesCapability)
	}
	if deps.ChannelPicture != nil &&
		r.baselineRouteServedLocked("GET", ChannelImageRoute) &&
		r.baselineRouteServedLocked("PUT", ChannelImageRoute) &&
		r.baselineRouteServedLocked("DELETE", ChannelImageRoute) {
		announce(ChatHistoryChannelPictureCapability)
	}
	if deps.FileRequestID {
		announce(ChatHistoryFileRequestIDCapability)
	}
	return announced
}
