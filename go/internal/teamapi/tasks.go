package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// listTasks serves POST /v1/agent-tasks/list `{agentId}` ->
// `{agentId, tasks, limit}` with `limit` = 1. Only live (unarchived)
// tasks, newest first, capped at 50 by the store. Unknown agent answers
// 404 `agent_not_found`; a database that predates the registry table
// lists as empty. The body must carry exactly `agentId`, mirroring the
// contract's `exact` decoder.
func listTasks(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		tasks, err := store.ListTasks(ctx, agentID)
		if err != nil {
			if err == ErrAgentNotFound {
				return Result{}, errAgentNotFound()
			}
			return Result{}, err
		}
		if tasks == nil {
			tasks = []Task{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agentId": agentID,
			"tasks":   tasks,
			"limit":   1,
		}}, nil
	}
}

// decodeAgentID extracts a single `agentId` from a request body that must
// contain exactly that key.
func decodeAgentID(body json.RawMessage) (string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", errInvalid("request body must be a JSON object")
	}
	if len(raw) != 1 {
		return "", errInvalid("request body must carry exactly agentId")
	}
	encoded, ok := raw["agentId"]
	if !ok {
		return "", errInvalid("request body must carry agentId")
	}
	var agentID string
	if err := json.Unmarshal(encoded, &agentID); err != nil {
		return "", errInvalid("agentId must be a string")
	}
	if !validIdentifier(agentID) {
		return "", errInvalid("invalid agentId")
	}
	return agentID, nil
}

// routes is the route table: the single source of truth the dispatcher
// and the capability manifest are generated from. Handlers are real for
// the first batch; the remaining `agent-tasks-v1` and `agent-threads-v1`
// routes are declared with a nil handler so they answer an honest 400
// instead of a misleading 404, and their capabilities stay unannounced
// until a producer exists.
func routes(store Store) []Route {
	return []Route{
		{Method: "GET", Pattern: "/v1/agents", Handler: listAgents(store)},
		{Method: "GET", Pattern: "/v1/agents/{id}", Handler: readAgent(store)},
		{Method: "POST", Pattern: "/v1/agent-tasks/list", Capability: "agent-tasks-v1", Handler: listTasks(store)},
		{Method: "POST", Pattern: "/v1/agent-tasks/read", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/start", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/send", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/stop", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/close", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/reopen", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-threads/rename", Capability: "agent-threads-v1"},
		{Method: "POST", Pattern: "/v1/agent-threads/delete", Capability: "agent-threads-v1"},
	}
}
