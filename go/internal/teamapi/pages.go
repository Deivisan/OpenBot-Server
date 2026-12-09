package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
)

// conversationPage serves GET /v1/agents/{id}/conversation-page
// `?before=&around=&limit=` -> the v1 `GET conversation-page` answer
// `{botId, threadId, activeTurnId, revision, messages, references,
// pageInfo, readState}`, mirroring the Rust host
// (`load_conversation_page` in crates/openbot-core/src/rpc_shared.rs)
// and the contract (`GET conversation-page` in
// packages/contracts/src/team-protocol/v1.ts). The app reads the chat
// page through this route (app_sim asks
// `GET /v1/agents/{agent_id}/conversation-page?limit=10`).
//
// Anchor/limit rules follow the Rust `parse_page_params`: at most one
// of before/around, limit defaults to 50 and must be 1..=100. The
// thread resolves from the agent's projection_agents.thread_id
// (RequireAgent: unknown agent is 404 `agent_not_found`, empty thread
// is an empty page). The read state is the page's own
// (`empty_read_state` in Rust: unread 0, through = last message id),
// not the stored unread state.
func conversationPage(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		threadID, err := store.RequireAgent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		revision, activeTurnID, err := store.ThreadMeta(ctx, agentID, threadID)
		if err != nil {
			return Result{}, err
		}
		emptyPage := func() map[string]any {
			thread := any(nil)
			if threadID != "" {
				thread = threadID
			}
			return map[string]any{
				"botId":        agentID,
				"threadId":     thread,
				"activeTurnId": activeTurnID,
				"revision":     revision,
				"messages":     []ConversationMessage{},
				"references":   map[string]any{},
				"pageInfo":     map[string]any{"hasOlder": false, "olderCursor": nil},
				"readState": map[string]any{
					"unreadCount":          0,
					"firstUnreadMessageId": nil,
					"throughMessageId":     nil,
				},
			}
		}
		if threadID == "" {
			return Result{Status: http.StatusOK, Body: emptyPage()}, nil
		}
		before := req.Query.Get("before")
		around := req.Query.Get("around")
		if before != "" && around != "" {
			return Result{}, errInvalid("choose one conversation page anchor")
		}
		limit := 50
		if raw := req.Query.Get("limit"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > 100 {
				return Result{}, errInvalid("conversation page limit is invalid")
			}
			limit = value
		}

		// Fetch the window newest-first, then reverse to chronological
		// order for projection (Rust fetches DESC LIMIT limit+1 and
		// reverses; ListMessages is already newest-first).
		var rows []MessageRow
		switch {
		case before != "":
			anchor, err := store.MessageRow(ctx, threadID, before)
			if err != nil {
				return Result{}, err
			}
			if anchor == nil {
				return Result{}, errInvalid("invalid conversation page cursor")
			}
			key := anchor.OrderKey()
			rows, err = store.ListMessages(ctx, threadID, &key, limit+1)
			if err != nil {
				return Result{}, err
			}
			rows = newestTake(rows, limit)
		case around != "":
			anchor, err := store.MessageRow(ctx, threadID, around)
			if err != nil {
				return Result{}, err
			}
			if anchor == nil {
				// Unknown anchor: empty page for the thread (Rust).
				return Result{Status: http.StatusOK, Body: emptyPage()}, nil
			}
			key := anchor.OrderKey()
			// Older side, newest-first, strictly below the anchor.
			older, err := store.ListMessages(ctx, threadID, &key, limit+1)
			if err != nil {
				return Result{}, err
			}
			// Anchor side, oldest-first, at or after the anchor: the
			// anchor itself first. ListMessagesFrom (not a newest-first
			// fetch) so an old anchor is not dropped by the limit
			// before it is ever reached.
			newer, err := store.ListMessagesFrom(ctx, threadID, &key, limit+1)
			if err != nil {
				return Result{}, err
			}
			olderTake := len(older)
			if olderTake > limit/2 {
				olderTake = limit / 2
			}
			room := limit - olderTake
			// Oldest-first: the olderTake newest older rows, then the
			// room oldest newer rows (the anchor first).
			olderPart := reverseRows(older[:olderTake])
			newerPart := newer
			if len(newerPart) > room {
				newerPart = newerPart[:room]
			}
			rows = append(olderPart, newerPart...)
			return pageResult(ctx, store, agentID, threadID, revision, activeTurnID, rows)
		default:
			var err error
			rows, err = store.ListMessages(ctx, threadID, nil, limit+1)
			if err != nil {
				return Result{}, err
			}
			rows = newestTake(rows, limit)
		}
		return pageResult(ctx, store, agentID, threadID, revision, activeTurnID, reverseRows(rows))
	}
}

// newestTake trims a newest-first fetch to at most limit rows.
func newestTake(rows []MessageRow, limit int) []MessageRow {
	if len(rows) > limit {
		return rows[:limit]
	}
	return rows
}

// reverseRows returns a copy of rows in reverse order.
func reverseRows(rows []MessageRow) []MessageRow {
	out := make([]MessageRow, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		out = append(out, rows[i])
	}
	return out
}

// pageResult projects chronological rows into the conversation-page
// answer: messages oldest-first with the ~1.2M char frame guard,
// references (reply targets not on the page), pageInfo (hasOlder probe
// on the oldest projected message) and the page read state.
func pageResult(ctx context.Context, store Store, agentID, threadID string, revision uint64, activeTurnID *string, chrono []MessageRow) (Result, error) {
	type projected struct {
		message ConversationMessage
		replyTo string
		key     OrderKey
	}
	items := make([]projected, 0, len(chrono))
	chars := 0
	for _, row := range chrono {
		message := projectMessageRow(row)
		if message == nil {
			continue
		}
		var parsed struct {
			ReplyTo *string `json:"replyToMessageId"`
		}
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
		replyTo := ""
		if parsed.ReplyTo != nil {
			replyTo = *parsed.ReplyTo
		}
		chars += len([]rune(message.Text))
		items = append(items, projected{message: *message, replyTo: replyTo, key: row.OrderKey()})
	}
	for len(items) > 1 && chars > 1200000 {
		chars -= len([]rune(items[0].message.Text))
		items = items[1:]
	}
	messages := make([]ConversationMessage, 0, len(items))
	onPage := make(map[string]bool, len(items))
	for _, item := range items {
		messages = append(messages, item.message)
		onPage[item.message.ID] = true
	}
	// references: reply targets that are not themselves on the page.
	references := map[string]any{}
	wanted := map[string]bool{}
	for _, item := range items {
		if item.replyTo == "" || onPage[item.replyTo] || wanted[item.replyTo] {
			continue
		}
		wanted[item.replyTo] = true
		target, err := store.MessageRow(ctx, threadID, item.replyTo)
		if err != nil {
			return Result{}, err
		}
		if target == nil {
			continue
		}
		if message := projectMessageRow(*target); message != nil {
			references[item.replyTo] = message
		}
	}
	// pageInfo: is there any visible message older than the page start?
	hasOlder := false
	var olderCursor any
	if len(items) > 0 {
		oldestKey := items[0].key
		older, err := store.ListMessages(ctx, threadID, &oldestKey, 1)
		if err != nil {
			return Result{}, err
		}
		hasOlder = len(older) > 0
		if hasOlder {
			olderCursor = items[0].message.ID
		}
	}
	var through any
	if len(messages) > 0 {
		through = messages[len(messages)-1].ID
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"botId":        agentID,
		"threadId":     threadID,
		"activeTurnId": activeTurnID,
		"revision":     revision,
		"messages":     messages,
		"references":   references,
		"pageInfo":     map[string]any{"hasOlder": hasOlder, "olderCursor": olderCursor},
		"readState": map[string]any{
			"unreadCount":          0,
			"firstUnreadMessageId": nil,
			"throughMessageId":     through,
		},
	}}, nil
}

// readOlder serves POST /v1/agent-threads/read-older
// `{agentId, taskId, beforeMessageId, limit}` ->
// `{conversation, hasOlder}`: the page of messages strictly older than
// the cursor, oldest-first, mirroring the Bun `readTaskPage` shape (an
// empty page with revision 0 for limit 0 or an unknown cursor).
func readOlder(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "beforeMessageId", "limit")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		beforeID, err := decodeStringField(raw, "beforeMessageId")
		if err != nil {
			return Result{}, err
		}
		limit, err := decodePageLimit(raw["limit"])
		if err != nil {
			return Result{}, err
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		emptyPage := func(hasOlder bool) map[string]any {
			return map[string]any{
				"conversation": map[string]any{
					"botId":        agentID,
					"threadId":     threadID,
					"activeTurnId": nil,
					"revision":     0,
					"messages":     []ConversationMessage{},
				},
				"hasOlder": hasOlder,
			}
		}
		cursor, err := store.MessageRow(ctx, threadID, beforeID)
		if err != nil {
			return Result{}, err
		}
		if cursor == nil {
			return Result{Status: http.StatusOK, Body: emptyPage(false)}, nil
		}
		cursorKey := cursor.OrderKey()
		if limit == 0 {
			// Only the hasOlder question is answered: is there any
			// visible message older than the cursor?
			older, err := store.ListMessages(ctx, threadID, &cursorKey, 1)
			if err != nil {
				return Result{}, err
			}
			return Result{Status: http.StatusOK, Body: emptyPage(len(older) > 0)}, nil
		}
		// One extra row detects whether an older page exists.
		rows, err := store.ListMessages(ctx, threadID, &cursorKey, limit+1)
		if err != nil {
			return Result{}, err
		}
		hasOlder := len(rows) > limit
		if hasOlder {
			rows = rows[:limit]
		}
		// Same frame-size guard as the conversation snapshot: drop the
		// oldest messages while the page text exceeds ~1.2M chars.
		projected := make([]ConversationMessage, 0, len(rows))
		chars := 0
		for _, row := range rows {
			message := projectMessageRow(row)
			if message == nil {
				continue
			}
			chars += len([]rune(message.Text))
			projected = append(projected, *message)
		}
		for len(projected) > 1 && chars > 1200000 {
			chars -= len([]rune(projected[0].Text))
			projected = projected[1:]
		}
		// Oldest-first for the wire.
		messages := make([]ConversationMessage, 0, len(projected))
		for i := len(projected) - 1; i >= 0; i-- {
			messages = append(messages, projected[i])
		}
		revision, activeTurnID, err := store.ThreadMeta(ctx, agentID, threadID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"conversation": map[string]any{
				"botId":        agentID,
				"threadId":     threadID,
				"activeTurnId": activeTurnID,
				"revision":     revision,
				"messages":     messages,
			},
			"hasOlder": hasOlder,
		}}, nil
	}
}

// decodePageLimit decodes the read-older limit: an integer in 0..=100
// (the codec requires the key; the Rust host defaults a missing key to
// 50, but the contract decoder rejects an absent limit).
func decodePageLimit(raw json.RawMessage) (int, error) {
	var limit int
	if err := json.Unmarshal(raw, &limit); err != nil {
		return 0, errInvalid("limit is invalid")
	}
	if limit < 0 || limit > 100 {
		return 0, errInvalid("limit is invalid")
	}
	return limit, nil
}
