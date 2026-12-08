package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// listMessagePins serves POST /v1/message-pins/list `{agentId}` ->
// `{agentId, pins}`: the pinned messages of the agent's current thread.
func listMessagePins(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		pins, err := store.ListPins(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if pins == nil {
			pins = []Pin{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agentId": agentID,
			"pins":    pins,
		}}, nil
	}
}

// setMessagePin serves POST /v1/message-pins/set
// `{agentId, taskId, messageId, pinned}` -> the fresh snapshot. The pin
// lands on the agent's current thread (the Rust host resolves the thread
// from the agent, not from the nullable taskId).
func setMessagePin(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "messageId", "pinned")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		// taskId is nullable: it must be a valid identifier when present.
		if string(raw["taskId"]) != "null" {
			if _, err := decodeStringField(raw, "taskId"); err != nil {
				return Result{}, err
			}
		}
		messageID, err := decodeStringField(raw, "messageId")
		if err != nil {
			return Result{}, err
		}
		var pinned bool
		if err := json.Unmarshal(raw["pinned"], &pinned); err != nil {
			return Result{}, errInvalid("pinned must be a boolean")
		}
		threadID, err := store.RequireAgent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if err := store.SetPin(ctx, agentID, threadID, messageID, pinned); err != nil {
			return Result{}, err
		}
		pins, err := store.ListPins(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if pins == nil {
			pins = []Pin{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agentId": agentID,
			"pins":    pins,
		}}, nil
	}
}

// readPinnedThread serves POST /v1/message-pins/read-thread
// `{agentId, taskId, messageId, limit}` ->
// `{conversation, hasOlder, hasNewer}`: the conversation page ending at
// the pinned message (the message is the newest of the page),
// oldest-first, with the older/newer flags around it.
func readPinnedThread(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "messageId", "limit")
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
		messageID, err := decodeStringField(raw, "messageId")
		if err != nil {
			return Result{}, err
		}
		var limit int
		if err := json.Unmarshal(raw["limit"], &limit); err != nil {
			return Result{}, errInvalid("limit is invalid")
		}
		if limit < 1 || limit > 100 {
			return Result{}, errInvalid("limit is invalid")
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		target, err := store.MessageRow(ctx, threadID, messageID)
		if err != nil {
			return Result{}, err
		}
		if target == nil {
			return Result{}, ErrMessageNotFound
		}
		targetKey := target.OrderKey()
		// Messages strictly older than the target, newest-first.
		older, err := store.ListMessages(ctx, threadID, &targetKey, limit)
		if err != nil {
			return Result{}, err
		}
		hasOlder := len(older) >= limit
		if len(older) > limit-1 {
			older = older[:limit-1]
		}
		// The page is the target plus the older messages, oldest-first.
		newestFirst := make([]MessageRow, 0, len(older)+1)
		newestFirst = append(newestFirst, *target)
		newestFirst = append(newestFirst, older...)
		projected := make([]ConversationMessage, 0, len(newestFirst))
		for _, row := range newestFirst {
			message := projectMessageRow(row)
			if message == nil {
				continue
			}
			projected = append(projected, *message)
		}
		messages := make([]ConversationMessage, 0, len(projected))
		for i := len(projected) - 1; i >= 0; i-- {
			messages = append(messages, projected[i])
		}
		// hasNewer: is there a visible message newer than the target?
		newest, err := store.ListMessages(ctx, threadID, nil, 1)
		if err != nil {
			return Result{}, err
		}
		hasNewer := len(newest) > 0 && newest[0].MessageID != messageID
		revision, activeTurnID, err := store.ThreadMeta(ctx, agentID, threadID)
		if err != nil {
			return Result{}, err
		}
		canonical, err := store.CanonicalTaskID(ctx, threadID, threadID)
		if err != nil {
			return Result{}, err
		}
		readState, err := store.ReadState(ctx, canonical, threadID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"conversation": conversationMap(agentID, threadID, revision, activeTurnID, messages, readState),
			"hasOlder":     hasOlder,
			"hasNewer":     hasNewer,
		}}, nil
	}
}
