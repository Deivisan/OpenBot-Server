package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// listAgents serves GET /v1/agents: the agent list as the base protocol
// decoders expect it — an array of each agent's `bot` value (the parsed
// `agent_json` of `projection_agents`). Empty lists answer `[]`, never null.
// Hidden agents are dropped from the list (Bun: lists filter hidden ids).
func listAgents(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agents, err := store.ListAgents(ctx)
		if err != nil {
			return Result{}, err
		}
		if agents == nil {
			agents = []json.RawMessage{}
		}
		if len(req.HiddenAgents) > 0 {
			visible := make([]json.RawMessage, 0, len(agents))
			for _, raw := range agents {
				if !req.HiddenAgents[agentIDOf(raw)] {
					visible = append(visible, raw)
				}
			}
			agents = visible
		}
		return Result{Status: http.StatusOK, Body: agents}, nil
	}
}

// readAgent serves GET /v1/agents/{id}: one agent's `bot` value.
// Unknown id answers 404 `agent_not_found`. Neither the Rust host nor the
// Bun host serves a single-agent GET (the app reads via the list); this
// route exists so a read does not have to scan the whole list, and it is
// baseline (owned by no single capability).
func readAgent(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id := req.Params["id"]
		if !validIdentifier(id) {
			return Result{}, errInvalid("invalid agent id")
		}
		bot, found, err := store.Agent(ctx, id)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, errAgentNotFound()
		}
		return Result{Status: http.StatusOK, Body: bot}, nil
	}
}

// agentPatchStore is the optional store surface patchAgent needs:
// apply validated profile/model fields to one agent's bot JSON and
// the model column, returning the updated bot value. SQLStore
// implements it; stores without it answer honest 400.
type agentPatchStore interface {
	PatchAgent(ctx context.Context, id string, fields map[string]any) (json.RawMessage, error)
}

// patchAgent serves PATCH /v1/agents/{id} (Bun route-agents.ts
// agentUpdate): a partial profile/model update answering the updated
// bot value. The phone's model picker persists its choice here
// ({model, reasoningEffort}); without this route the selection
// cannot save. Unknown keys are rejected (the codec's `object`
// request is the nine keys below); values validate like Bun's
// request-helpers agentUpdate (text bounds, provider enum, V6 model
// id, client reasoning efforts). An empty body is a no-op update.
func patchAgent(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id := req.Params["id"]
		if !validIdentifier(id) {
			return Result{}, errInvalid("invalid agent id")
		}
		raw, err := decodeTurnBody(req.Body, nil, []string{
			"name", "title", "description", "notifications", "provider",
			"model", "reasoningEffort", "avatarSeed", "avatarHue",
		})
		if err != nil {
			return Result{}, err
		}
		fields := make(map[string]any, len(raw))
		for key, value := range raw {
			switch key {
			case "name", "title", "description":
				var text string
				if err := json.Unmarshal(value, &text); err != nil {
					return Result{}, errInvalid(key + " is invalid.")
				}
				limit := agentCreateNameMaxUTF16
				if key == "title" {
					limit = 120
				}
				if key == "description" {
					limit = agentCreateDescriptionMaxUTF16
				}
				if utf16Len(text) > limit {
					return Result{}, errInvalid(key + " is invalid.")
				}
				fields[key] = text
			case "notifications":
				var flag bool
				if err := json.Unmarshal(value, &flag); err != nil {
					return Result{}, errInvalid("notifications is invalid.")
				}
				fields[key] = flag
			case "provider":
				var provider string
				if err := json.Unmarshal(value, &provider); err != nil || !agentTurnRetryProviders[provider] {
					return Result{}, errInvalid("provider is invalid.")
				}
				fields[key] = provider
			case "model":
				var model string
				if err := json.Unmarshal(value, &model); err != nil || !IsValidUsageModel(model) {
					return Result{}, errInvalid("model is invalid.")
				}
				fields[key] = model
			case "reasoningEffort":
				var effort string
				if err := json.Unmarshal(value, &effort); err != nil || !agentCreateReasoningEfforts[effort] {
					return Result{}, errInvalid("reasoningEffort is invalid.")
				}
				fields[key] = effort
			case "avatarSeed":
				var seed string
				if err := json.Unmarshal(value, &seed); err != nil || !validIdentifier(seed) {
					return Result{}, errInvalid("avatarSeed is invalid.")
				}
				fields[key] = seed
			case "avatarHue":
				if string(value) == "null" {
					fields[key] = nil
				} else {
					// The client sends the numeric enum (or null),
					// never a string; validate like agent create.
					var hue float64
					if err := json.Unmarshal(value, &hue); err != nil || hue != float64(int64(hue)) || !agentCreateAvatarHues[int64(hue)] {
						return Result{}, errInvalid("avatarHue is invalid.")
					}
					fields[key] = int64(hue)
				}
			}
		}
		patcher, ok := store.(agentPatchStore)
		if !ok {
			return Result{}, errUnsupported("route not served by this host")
		}
		bot, err := patcher.PatchAgent(ctx, id, fields)
		if err != nil {
			if errors.Is(err, ErrAgentNotFound) {
				return Result{}, errAgentNotFound()
			}
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: bot}, nil
	}
}

// conversationReadWire is the HTTP projection of one agent's read
// state. Both contract codecs project ConversationReadState to
// exactly these three keys (v1.ts / provider-aware-codec.ts
// project*ConversationReadState); taskId and the sync-only agentId
// ride only the sync entry, never this map.
type conversationReadWire struct {
	UnreadCount          int     `json:"unreadCount"`
	FirstUnreadMessageID *string `json:"firstUnreadMessageId"`
	ThroughMessageID     *string `json:"throughMessageId"`
}

// markConversationRead serves POST /v1/agents/{id}/conversation/read
// (Bun route-agent-conversation.ts): {throughMessageId} moves the
// agent's current-thread read cursor and answers the resulting
// {unreadCount, firstUnreadMessageId, throughMessageId} state. An
// unknown agent answers 404 agent_not_found; an agent with no
// current thread/task answers the zero state. The phone fires this
// on every conversation open (use-conversation-reads), so a missing
// route surfaced as a 404 on the happy path.
func markConversationRead(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id := req.Params["id"]
		if !validIdentifier(id) {
			return Result{}, errInvalid("invalid agent id")
		}
		raw, err := decodeTurnBody(req.Body, []string{"throughMessageId"}, nil)
		if err != nil {
			return Result{}, err
		}
		through := ""
		if string(raw["throughMessageId"]) != "null" {
			if err := json.Unmarshal(raw["throughMessageId"], &through); err != nil {
				return Result{}, errInvalid("throughMessageId is invalid.")
			}
		}
		threadID, err := store.RequireAgent(ctx, id)
		if err != nil {
			if errors.Is(err, ErrAgentNotFound) {
				return Result{}, errAgentNotFound()
			}
			return Result{}, err
		}
		zero := conversationReadWire{}
		if threadID == "" {
			return Result{Status: http.StatusOK, Body: zero}, nil
		}
		tasks, err := store.ListTasks(ctx, id)
		if err != nil {
			return Result{}, err
		}
		taskID := ""
		for _, task := range tasks {
			if task.ThreadID == threadID {
				taskID = task.ID
				break
			}
		}
		if taskID == "" {
			// The current thread often has no agent_tasks registry
			// row (every agent main thread on device; only topics
			// register). Bun's markRead keys on agent.threadId
			// directly — gating on the task lookup silently skipped
			// marking, freezing the cursor and the unread dot
			// forever (device bug 2026-12-11). The thread id is the
			// task label fallback (taskId never reaches this wire).
			taskID = threadID
		}
		state, err := store.MarkRead(ctx, taskID, threadID, through)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: conversationReadWire{
			UnreadCount:          state.UnreadCount,
			FirstUnreadMessageID: clampReadID(state.FirstUnreadMessageID),
			ThroughMessageID:     clampReadID(state.ThroughMessageID),
		}}, nil
	}
}

// clampReadID projects a stored message id onto the client
// validator bound (identifier ≤128 UTF-16 units): an overlong or
// malformed stored id answers null instead of poisoning the whole
// read-state response.
func clampReadID(id *string) *string {
	if id == nil || utf16Len(*id) > 128 {
		return nil
	}
	return id
}

// conversationReads serves GET /v1/agents/conversation-reads (Bun
// route-agents.ts visibleConversationReads): a map of agent id to
// read state for every visible agent that has a current thread.
// Hidden agents are dropped, agents without a current thread are
// absent, and an empty host answers `{}` — never null, and never via
// the /v1/agents/{id} route (the exact static pattern wins in
// lookupLocked, so "conversation-reads" is never read as an agent id).
func conversationReads(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agents, err := store.ListAgents(ctx)
		if err != nil {
			return Result{}, err
		}
		reads := make(map[string]conversationReadWire, len(agents))
		for _, raw := range agents {
			id := agentIDOf(raw)
			if id == "" || req.HiddenAgents[id] {
				continue
			}
			state, ok, err := agentReadState(ctx, store, id)
			if err != nil {
				return Result{}, err
			}
			if !ok {
				continue
			}
			reads[id] = conversationReadWire{
				UnreadCount:          state.UnreadCount,
				FirstUnreadMessageID: state.FirstUnreadMessageID,
				ThroughMessageID:     state.ThroughMessageID,
			}
		}
		return Result{Status: http.StatusOK, Body: reads}, nil
	}
}
