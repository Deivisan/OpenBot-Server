package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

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
