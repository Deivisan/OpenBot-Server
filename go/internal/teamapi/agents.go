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
