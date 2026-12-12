package teamapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

// Conversation projection helpers, mirroring the Rust host
// (`crates/openbot-core/src/rpc_shared.rs`: `project_message_row`,
// `load_conversation_for_thread`, `PAGE_COLUMNS`, `PAGE_VISIBLE_FILTER`,
// `PAGE_ORDER_KEY`).

// pageColumns is the message row projection of the Rust host.
const pageColumns = "message_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json"

// Chat-page visibility (user/assistant/agent authors, no
// non-commentary thought rows, no empty text, no welcome markers)
// is enforced by projectMessageRow; the store listers stay raw.

// readVisibleFilter is the unread filter: like the page filter but only
// assistant/agent authors and no commentary rows.
// readVisibleFilter mirrors the Bun UNREAD_FILTER
// (conversation-read-store.ts): only assistant/agent rows, minus the
// item types and prefixes the app's read boundary ignores
// (itemTypeCountsAsUnread). The routine prompt/quiet answer, plan,
// subagents, markers and other event rows never count as unread; a
// count that included them left a dot the app could not clear.
const readVisibleFilter = `author IN ('assistant', 'agent')
	AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought'
	AND COALESCE(json_extract(message_json, '$.text'), '') <> ''
	AND COALESCE(item_type, '') NOT IN (
		'commentary', 'plan', 'subagents', 'memory-changes', 'plan-continuation',
		'no-answer-notice', 'instructions-change', 'routine_quiet_answer',
		'agent_attachment', 'agent-exchange', 'context-reset')
	AND COALESCE(item_type, '') NOT LIKE 'visual-reply:%'
	AND COALESCE(item_type, '') NOT LIKE 'skill-event:%'
	AND COALESCE(item_type, '') NOT LIKE 'routine-event:%'
	AND COALESCE(item_type, '') NOT LIKE 'routine-run-event:%'
	AND COALESCE(item_type, '') NOT LIKE 'hosted-site-event:%'
	AND COALESCE(item_type, '') NOT LIKE 'marketplace-suggestion:%'
	AND COALESCE(item_type, '') NOT LIKE 'setting-link:%'
	AND COALESCE(item_type, '') NOT LIKE 'model-switch:%'
	AND COALESCE(item_type, '') NOT LIKE 'sign-in-failure:%'`

// pageOrderKey is the 7-component order key, ascending.
const pageOrderKey = "COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id"

// pageOrderKeyDesc is the order key, descending.
const pageOrderKeyDesc = "COALESCE(group_start, created_at) DESC, COALESCE(group_first, ordinal) DESC, COALESCE(group_id, '') DESC, COALESCE(turn_rank, 0) DESC, created_at DESC, ordinal DESC, message_id DESC"

// pageOrderKeyAsc is the order key, ascending (chronological).
const pageOrderKeyAsc = "COALESCE(group_start, created_at) ASC, COALESCE(group_first, ordinal) ASC, COALESCE(group_id, '') ASC, COALESCE(turn_rank, 0) ASC, created_at ASC, ordinal ASC, message_id ASC"

// truncateChars cuts s to at most max runes. Kept for test fakes;
// wire projections use truncateUTF16: contract bounds count JS
// .length (UTF-16 units), and rune counting over-admits astral text.
func truncateChars(s string, max int) string {
	if max < 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// projectMessageRow projects one raw message row to the wire
// `ConversationMessage`, or nil when the row is not a visible message
// (empty id, non-commentary thought row, unknown author, empty
// text). Commentary thought rows (`<turnId>:thought:<n>` with
// itemType "commentary", the Bun reasoning rows) DO project — with
// their itemType propagated — so the app renders the thinking
// block (its isTurnThought is author assistant + itemType
// commentary + non-empty text). The unread filter
// (readVisibleFilter) still excludes them: thought is not unread.
// Text is truncated at 50_000 chars; status defaults to completed.
func projectMessageRow(row MessageRow) *ConversationMessage {
	if row.MessageID == "" {
		return nil
	}
	var parsed struct {
		Text     string `json:"text"`
		ItemType string `json:"itemType"`
		// Passthrough fields the app renders (reply quote,
		// attachments, queue delivery state, sender, reactions,
		// source). Raw where the stored value may be null or a
		// non-string shape, so one malformed field never sinks the
		// text/itemType parse (UnmarshalTypeError still fills the
		// rest); each is validated before it reaches the wire.
		Source           string            `json:"source"`
		SenderBotID      string            `json:"senderBotId"`
		SenderAgentID    string            `json:"senderAgentId"`
		Sender           json.RawMessage   `json:"sender"`
		ReplyToMessageID json.RawMessage   `json:"replyToMessageId"`
		Attachments      []json.RawMessage `json:"attachments"`
		Delivery         json.RawMessage   `json:"delivery"`
		Reactions        []json.RawMessage `json:"reactions"`
		Routine          json.RawMessage   `json:"routine"`
	}
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
	}
	if strings.Contains(row.MessageID, ":thought") && parsed.ItemType != "commentary" {
		return nil
	}
	author := row.Author
	switch author {
	case "user", "assistant", "agent":
	case "system":
		// Memory-changes stamps, feedback cards and routine markers
		// are the system rows projected to the chat; anything else
		// stays hidden.
		if message, changes := projectFeedbackFinalMemoryChangesRow(row); message != nil {
			message.MemoryChanges = changes
			return message
		}
		if message := projectFeedbackCardRow(row); message != nil {
			return message
		}
		if message := SettingLinkMarkerProjectRow(row); message != nil {
			return message
		}
		return MarkersWireProjectRow(row)
	default:
		return nil
	}
	if parsed.ItemType == AgentWelcomeItemType {
		// The welcome setup message is a hidden user row (Bun
		// never projects it as a chat bubble).
		return nil
	}
	// Wire length limits are UTF-16 code units (JS .length), so the
	// text bound counts UTF-16, not runes (astral text cut by runes
	// could still exceed the wire bound and fail the whole message).
	text := truncateUTF16(parsed.Text, 50000)
	if text == "" {
		return nil
	}
	status := row.Status
	switch status {
	case "failed", "interrupted", "streaming":
	default:
		status = "completed"
	}
	createdAt := row.CreatedAt
	if createdAt == "" {
		createdAt = "1970-01-01T00:00:00Z"
	} else {
		createdAt = truncateUTF16(createdAt, 160)
	}
	message := &ConversationMessage{
		ID:        row.MessageID,
		Text:      text,
		CreatedAt: createdAt,
		Author:    author,
		Status:    status,
	}
	if validIdentifier(row.TurnID) {
		turnID := row.TurnID
		message.TurnID = &turnID
	}
	// Only the routine-quiet marker, the routine prompt marker and
	// commentary project their itemType (final_answer and the other
	// item types stay hidden, as today). Commentary must carry it:
	// the app keys the thinking block on itemType "commentary".
	if parsed.ItemType == RoutExtRoutineQuietAnswerItemType || parsed.ItemType == "commentary" || parsed.ItemType == ConversationPlanItemType || parsed.ItemType == RoutinePromptItemType {
		message.ItemType = parsed.ItemType
	}
	if parsed.ItemType == ConversationPlanItemType {
		message.Plan = planFromMessageJSON(row.MessageJSON)
	}
	message.Subagents = SubagentsFromMessageJSON(row.MessageJSON)
	// Passthrough of the stored fields the app renders. Every value
	// is validated/clamped on its own: an invalid one is dropped
	// (key omitted), never the message — a stored null, a wrong-typed
	// value or an out-of-enum enum simply leaves the field unset, so
	// plain messages stay byte-identical.
	switch parsed.Source {
	case "user", "assistant", "agent", "system", "routine":
		message.Source = parsed.Source
	}
	if senderBotID := conversationSenderBotID(parsed.SenderBotID, parsed.SenderAgentID, parsed.Sender); senderBotID != "" {
		message.SenderBotID = senderBotID
	}
	if len(parsed.ReplyToMessageID) > 0 {
		var replyTo *string
		if err := json.Unmarshal(parsed.ReplyToMessageID, &replyTo); err == nil && replyTo != nil && validIdentifier(*replyTo) {
			message.ReplyToMessageID = replyTo
		}
	}
	message.Attachments = conversationAttachments(parsed.Attachments)
	message.Delivery = conversationDelivery(parsed.Delivery)
	message.Reactions = conversationReactions(parsed.Reactions)
	message.Routine = routinePayloadFromMessageJSON(parsed.Routine)
	return message
}

// conversationMaxAttachments is the wire cap on a message's
// attachments (INPUT_LIMITS.attachments, ipc; isV1Attachments, v1).
const conversationMaxAttachments = 10

// conversationMaxReactions is the wire cap on a message's reactions
// (INPUT_LIMITS.teamMembers, ipc; isV1ConversationMessage, v1).
const conversationMaxReactions = 100

// conversationMaxReactionBytes bounds one passthrough reaction
// element; a contract reaction (emoji <= 32 UTF-16 units, actor kind
// plus an identifier) is far below this.
const conversationMaxReactionBytes = 4096

// conversationSenderBotID resolves the wire senderBotId from the
// stored keys in precedence order: the wire-shaped `senderBotId`,
// the stored/current `senderAgentId` (the key current-agent-keys.ts
// maps senderBotId to), a bare-string `sender`, and finally a
// `sender` object carrying `agentId`/`botId` (the queue-sender
// shape). The first valid identifier wins; "" when none qualifies.
func conversationSenderBotID(senderBotID, senderAgentID string, senderRaw json.RawMessage) string {
	if validIdentifier(senderBotID) {
		return senderBotID
	}
	if validIdentifier(senderAgentID) {
		return senderAgentID
	}
	if len(senderRaw) == 0 || string(senderRaw) == "null" {
		return ""
	}
	var sender string
	if err := json.Unmarshal(senderRaw, &sender); err == nil {
		if validIdentifier(sender) {
			return sender
		}
		return ""
	}
	var senderObj struct {
		AgentID string `json:"agentId"`
		BotID   string `json:"botId"`
	}
	if err := json.Unmarshal(senderRaw, &senderObj); err == nil {
		if validIdentifier(senderObj.BotID) {
			return senderObj.BotID
		}
		if validIdentifier(senderObj.AgentID) {
			return senderObj.AgentID
		}
	}
	return ""
}

// conversationAttachments validates each stored attachment element
// with the AttachmentSummary validator (convExtParseAttachmentSummary,
// the isAttachmentSummary mirror) and keeps the valid ones, capped
// at conversationMaxAttachments. Invalid elements drop out
// individually; nil when none survive (the key is omitted).
func conversationAttachments(raws []json.RawMessage) []ConvExtAttachmentSummary {
	var out []ConvExtAttachmentSummary
	for _, raw := range raws {
		if len(out) >= conversationMaxAttachments {
			break
		}
		if summary, ok := convExtParseAttachmentSummary(string(raw)); ok {
			out = append(out, summary)
		}
	}
	return out
}

// conversationDelivery projects the stored `delivery` value to the
// wire pick {id, status, position}: both validators (ipc
// isConversationDelivery, v1 isV1ConversationDelivery) require an
// identifier id and a queue-delivery status, so a delivery without
// either drops out entirely. Position is null unless the stored
// value is an integer >= 1 (absent, null, fractional or otherwise
// invalid all read as null — the status still surfaces).
func conversationDelivery(raw json.RawMessage) *ConversationDelivery {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var parsed struct {
		ID       string          `json:"id"`
		Status   string          `json:"status"`
		Position json.RawMessage `json:"position"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	if !validIdentifier(parsed.ID) {
		return nil
	}
	switch parsed.Status {
	case "queued", "starting", "running", "completed", "failed", "interrupted", "cancelled":
	default:
		return nil
	}
	delivery := &ConversationDelivery{ID: parsed.ID, Status: parsed.Status}
	// Only a bare integer token counts as a position: a quoted,
	// fractional or otherwise non-integer stored value reads as null
	// (json.Number would also accept a quoted number, so parse the
	// raw token strictly instead).
	if token := strings.TrimSpace(string(parsed.Position)); token != "" && token != "null" {
		if position, err := strconv.ParseInt(token, 10, 64); err == nil && position >= 1 {
			delivery.Position = &position
		}
	}
	return delivery
}

// conversationReactions passes the stored reaction elements through
// (bounded), keeping only elements with a plausible single emoji
// (non-empty, at most 32 UTF-16 units, containing a non-ASCII rune —
// every RGI grapheme does; pure-ASCII strings like "thumbsup" never
// validate) and a strict actor shape ({kind:"user"}, or
// {kind:"agent"|"bot"} with a non-empty id). Anything looser fails
// isConversationReaction for the WHOLE message client-side (the
// validators run every() over the array), so invalid elements drop,
// never the message. Nil when none survive (key omitted).
func conversationReactions(raws []json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	for _, raw := range raws {
		if len(out) >= conversationMaxReactions {
			break
		}
		if len(raw) > conversationMaxReactionBytes {
			continue
		}
		var parsed struct {
			Emoji string `json:"emoji"`
			Actor struct {
				Kind    string `json:"kind"`
				AgentID string `json:"agentId"`
				BotID   string `json:"botId"`
			} `json:"actor"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			continue
		}
		if parsed.Emoji == "" || utf16Len(parsed.Emoji) > 32 || isASCIReaction(parsed.Emoji) {
			continue
		}
		switch parsed.Actor.Kind {
		case "user":
		case "agent":
			if !validIdentifier(parsed.Actor.AgentID) {
				continue
			}
		case "bot":
			if !validIdentifier(parsed.Actor.BotID) {
				continue
			}
		default:
			continue
		}
		out = append(out, raw)
	}
	return out
}

// isASCIReaction reports whether s is pure ASCII: no RGI emoji
// grapheme is, so ASCII-only "emoji" strings always fail the
// contract validators.
func isASCIReaction(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// ConversationSnapshotStore is the narrow READ surface the
// conversation snapshot builders read (thread meta, message rows,
// canonical task id, read state) — every method is already on the
// big Store interface, so a Store value satisfies it directly.
// *SQLStore satisfies it; tests fake just these four methods. The
// revision reserve lives outside this interface (see
// ReserveConversationDeltaRevision on *SQLStore): builders stay
// read-only, callers reserve first when they need a fresh revision.
type ConversationSnapshotStore interface {
	ThreadMeta(ctx context.Context, agentID, threadID string) (uint64, *string, error)
	ListMessages(ctx context.Context, threadID string, before *OrderKey, limit int) ([]MessageRow, error)
	CanonicalTaskID(ctx context.Context, threadID, fallback string) (string, error)
	ReadState(ctx context.Context, taskID, threadID string) (ReadState, error)
}

// BuildConversationSnapshot builds the Bun `emitConversation`
// snapshot (`{type:"conversation",snapshot}` wire event, ipc
// `ConversationSnapshot`): the same newest-100/oldest-first message
// list as loadConversation, minus readState (event snapshots carry
// none), with BOTH identity keys — `agentId` for the ipc shape and
// `botId` for the v1 wire projection (Bun dual-key precedent in
// turns.Event.Map). activeTurnId is whatever the store holds; at
// turn completion the driver has already cleared it, so the final
// snapshot the app reconciles from shows no active turn.
func BuildConversationSnapshot(ctx context.Context, store ConversationSnapshotStore, agentID, threadID string) (map[string]any, error) {
	snapshot, err := loadConversation(ctx, store, agentID, threadID)
	if err != nil {
		return nil, err
	}
	delete(snapshot, "readState")
	snapshot["agentId"] = agentID
	return snapshot, nil
}

// loadConversation builds the `agent-tasks-v1` read answer for a thread:
// the newest 100 visible messages (at most ~1.2M bytes), oldest-first,
// plus the thread meta and the read state. It mirrors the Rust
// `load_conversation_for_thread`.
func loadConversation(ctx context.Context, store ConversationSnapshotStore, agentID, threadID string) (map[string]any, error) {
	revision, activeTurnID, err := store.ThreadMeta(ctx, agentID, threadID)
	if err != nil {
		return nil, err
	}
	rows, err := store.ListMessages(ctx, threadID, nil, 500)
	if err != nil {
		return nil, err
	}
	newestFirst := make([]ConversationMessage, 0, 100)
	// Frame guard in bytes: the transport cap is byte-based (2 MiB),
	// unlike the UTF-16 wire string limits.
	textBytes := 0
	for _, row := range rows {
		if len(newestFirst) >= 100 || textBytes > 1200000 {
			break
		}
		message := projectMessageRow(row)
		if message == nil {
			continue
		}
		textBytes += len(message.Text)
		newestFirst = append(newestFirst, *message)
	}
	// Oldest-first for the wire.
	messages := make([]ConversationMessage, 0, len(newestFirst))
	for i := len(newestFirst) - 1; i >= 0; i-- {
		messages = append(messages, newestFirst[i])
	}
	taskID, err := store.CanonicalTaskID(ctx, threadID, threadID)
	if err != nil {
		return nil, err
	}
	readState, err := store.ReadState(ctx, taskID, threadID)
	if err != nil {
		return nil, err
	}
	return conversationMap(agentID, threadID, revision, activeTurnID, messages, readState), nil
}

// conversationMap builds the `agent-tasks-v1` read answer shape for a
// message list that is already oldest-first.
func conversationMap(agentID, threadID string, revision uint64, activeTurnID *string, messages []ConversationMessage, readState ReadState) map[string]any {
	return map[string]any{
		"botId":        agentID,
		"threadId":     threadID,
		"activeTurnId": activeTurnID,
		"revision":     revision,
		"messages":     messages,
		"readState": map[string]any{
			"unreadCount":          readState.UnreadCount,
			"firstUnreadMessageId": readState.FirstUnreadMessageID,
			"throughMessageId":     readState.ThroughMessageID,
		},
	}
}
