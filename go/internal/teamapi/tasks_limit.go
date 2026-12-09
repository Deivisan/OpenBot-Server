package teamapi

import (
	"context"
	"encoding/json"
)

// agentTaskListLimit resolves the `limit` of the agent-tasks/list
// snapshot the Bun way (agentTaskLimit in ipc-agent-tasks.ts,
// snapshot via agent-tasks.ts limit() and the wire clamp in
// route-agent-tasks.ts agentTasksWireSnapshot):
//
//   - a provider without concurrent turns (only `acp` in the pinned
//     descriptor table) always limits to 1;
//   - otherwise the agent's own taskLimit (1..4, agent-task-limit-v1)
//     wins when set;
//   - otherwise the default applies (AGENT_TASK_LIMIT_DEFAULT = 4,
//     DefaultHostAgentTaskLimit).
//
// The wire answer clamps to AGENT_TASK_LIMIT_MAX (4). A store that
// cannot answer the per-agent limit (test fakes) reads as unset, so
// the default applies. The host-preference override of the default
// (Bun hooks.defaultTaskLimit) has no producer reachable from this
// handler yet; the default constant is the fallback until one wires.
func agentTaskListLimit(ctx context.Context, store Store, agentID string) (int, error) {
	limit := DefaultHostAgentTaskLimit
	if ls, ok := store.(AgentTaskLimitStore); ok {
		agentLimit, found, err := ls.AgentTaskLimit(ctx, agentID)
		if err != nil {
			return 0, err
		}
		if found && agentLimit != nil {
			limit = *agentLimit
		}
	}
	if raw, found, err := store.Agent(ctx, agentID); err != nil {
		return 0, err
	} else if found {
		var probe struct {
			Provider string `json:"provider"`
		}
		_ = json.Unmarshal(raw, &probe)
		if probe.Provider == "acp" {
			// The one pinned provider without concurrent turns:
			// Bun agentTaskLimit returns 1 before consulting the
			// agent or host limits.
			return AgentTaskLimitMin, nil
		}
	}
	if limit > AgentTaskLimitMax {
		limit = AgentTaskLimitMax
	}
	if limit < AgentTaskLimitMin {
		limit = AgentTaskLimitMin
	}
	return limit, nil
}
