package hidden

import (
	"encoding/json"
	"fmt"
)

// EventHiddenAgentsChanged is the hidden-agents event type
// (agent-hidden-v1.ts).
const EventHiddenAgentsChanged = "hidden-agents-changed"

// maxChangedAgents is the event list cap: the contract codec is
// list(fields({agentId, hiddenAt}), 1000).
const maxChangedAgents = 1000

// ChangedEvent is a hidden-agents-changed event: the hidden-agents
// list changed (one agent hidden or unhidden). Unlike
// skills/routines-changed, which carry only a signal, this event
// carries the full new snapshot — the contract
// (`AgentHiddenEvent`, agent-hidden-v1.ts) is `{type, agents}`, the
// Bun host emits `snapshot.agents` after every set, and the app
// replaces its hidden-agents view from the payload (it also watches
// the `hidden-agents.v1` sync collection, which the host does not
// serve — the event is the delivery here).
//
// The list is the user-hidden list itself, the same snapshot the
// read route serves to any member, so carrying it leaks nothing the
// app could not read already. The Bun server filters the event per
// viewer (provider-hidden/access-blocked ids are removed); this host
// has no such sources, so the snapshot goes out as-is.
type ChangedEvent struct {
	Type   string  `json:"type"`
	Agents []Entry `json:"agents"`
}

// NewChangedEvent validates and builds a hidden-agents-changed
// event: at most 1000 entries, each with a valid agent id and a
// non-empty hiddenAt (the contract codec requires hiddenAt to be a
// non-empty date string of at most 64 chars). The snapshot must be
// non-nil so the wire renders `agents: []` instead of null when the
// list is empty.
func NewChangedEvent(snapshot []Entry) (ChangedEvent, error) {
	if snapshot == nil {
		return ChangedEvent{}, fmt.Errorf("hidden: snapshot is nil")
	}
	if len(snapshot) > maxChangedAgents {
		return ChangedEvent{}, fmt.Errorf("hidden: snapshot exceeds %d agents", maxChangedAgents)
	}
	for _, e := range snapshot {
		if !validAgentID(e.AgentID) {
			return ChangedEvent{}, fmt.Errorf("hidden: invalid agent id %q", e.AgentID)
		}
		if e.HiddenAt == "" || len(e.HiddenAt) > 64 {
			return ChangedEvent{}, fmt.Errorf("hidden: invalid hiddenAt for %q", e.AgentID)
		}
	}
	return ChangedEvent{Type: EventHiddenAgentsChanged, Agents: snapshot}, nil
}

// ParseChangedEvent decodes and validates a hidden-agents-changed
// event value. A missing or null `agents` is rejected, like the
// contract decoder (which requires an array).
func ParseChangedEvent(data []byte) (ChangedEvent, error) {
	var ev ChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ChangedEvent{}, fmt.Errorf("hidden: event is not valid JSON: %w", err)
	}
	if ev.Type != EventHiddenAgentsChanged {
		return ChangedEvent{}, fmt.Errorf("hidden: unknown event type %q", ev.Type)
	}
	if ev.Agents == nil {
		return ChangedEvent{}, fmt.Errorf("hidden: event has no agents")
	}
	return NewChangedEvent(ev.Agents)
}

// Map renders the event as a wire map for the bridge event stream.
// The agents list is always non-nil, so the wire renders [] instead
// of null when the list is empty.
func (e ChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type, "agents": agentsBody(e.Agents)}
}

// agentsBody renders entries as the wire snapshot: one map per
// agent, `{agentId, hiddenAt}`, in snapshot order.
func agentsBody(snapshot []Entry) []map[string]any {
	out := make([]map[string]any, 0, len(snapshot))
	for _, e := range snapshot {
		out = append(out, map[string]any{"agentId": e.AgentID, "hiddenAt": e.HiddenAt})
	}
	return out
}
