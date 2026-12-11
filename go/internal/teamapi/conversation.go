package teamapi

import (
	"context"
	"encoding/json"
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
const readVisibleFilter = "author IN ('assistant', 'agent') AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' AND COALESCE(json_extract(message_json, '$.text'), '') <> '' AND COALESCE(item_type, '') != 'commentary'"

// pageOrderKey is the 7-component order key, ascending.
const pageOrderKey = "COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id"

// pageOrderKeyDesc is the order key, descending.
const pageOrderKeyDesc = "COALESCE(group_start, created_at) DESC, COALESCE(group_first, ordinal) DESC, COALESCE(group_id, '') DESC, COALESCE(turn_rank, 0) DESC, created_at DESC, ordinal DESC, message_id DESC"

// pageOrderKeyAsc is the order key, ascending (chronological).
const pageOrderKeyAsc = "COALESCE(group_start, created_at) ASC, COALESCE(group_first, ordinal) ASC, COALESCE(group_id, '') ASC, COALESCE(turn_rank, 0) ASC, created_at ASC, ordinal ASC, message_id ASC"

// truncateChars cuts s to at most max runes. The Rust host truncates
// message text and wire strings by char count (not bytes, not UTF-16
// units) in the chat projections.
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
	text := truncateChars(parsed.Text, 50000)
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
		createdAt = truncateChars(createdAt, 160)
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
	// Only the routine-quiet marker and commentary project their
	// itemType (final_answer and the other item types stay hidden,
	// as today). Commentary must carry it: the app keys the
	// thinking block on itemType "commentary".
	if parsed.ItemType == RoutExtRoutineQuietAnswerItemType || parsed.ItemType == "commentary" || parsed.ItemType == ConversationPlanItemType {
		message.ItemType = parsed.ItemType
	}
	if parsed.ItemType == ConversationPlanItemType {
		message.Plan = planFromMessageJSON(row.MessageJSON)
	}
	message.Subagents = SubagentsFromMessageJSON(row.MessageJSON)
	return message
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
// the newest 100 visible messages (at most ~1.2M chars), oldest-first,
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
	chars := 0
	for _, row := range rows {
		if len(newestFirst) >= 100 || chars > 1200000 {
			break
		}
		message := projectMessageRow(row)
		if message == nil {
			continue
		}
		chars += len([]rune(message.Text))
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
