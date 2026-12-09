package teamapi

import (
	"context"
	"encoding/json"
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
