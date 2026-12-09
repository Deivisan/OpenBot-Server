package routines

import "encoding/json"

// EventRoutinesChanged is the routines event type (v1.ts
// TeamProtocolV1Event): the routines of one agent changed.
const EventRoutinesChanged = "routines-changed"

// ChangedEvent is a routines-changed event: the routines of one agent
// changed (create, update, delete, pause/resume, a scheduler fire
// advancing a trigger, or a one-shot completing). The host emits it
// after the stored state changes so the app refetches the agent's
// routines (and the routine webhooks); the event carries no routine
// data, only the signal — the client reads the list again.
//
// The payload carries the agent id under both keys: the frozen v1
// codec validates `botId`, while the live emitters and consumers
// (agent-service, team-client, the mobile app) read `agentId`. Go
// turn events already emit both keys the same way.
type ChangedEvent struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"`
	BotID   string `json:"botId"`
}

// NewChangedEvent validates and builds a routines-changed event: the
// agent id must be non-empty and at most 128 UTF-16 units (the same
// bound skills-events-v1.ts puts on its agentId).
func NewChangedEvent(agentID string) (ChangedEvent, error) {
	if agentID == "" || !utf16LenOK(agentID, 128) {
		return ChangedEvent{}, ErrInvalid("agentId is invalid")
	}
	return ChangedEvent{Type: EventRoutinesChanged, AgentID: agentID, BotID: agentID}, nil
}

// ParseChangedEvent decodes and validates a routines-changed event
// value. A legacy payload carrying only `botId` is accepted with the
// id read from there.
func ParseChangedEvent(data []byte) (ChangedEvent, error) {
	var ev ChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ChangedEvent{}, ErrInvalid("routines event is not valid JSON")
	}
	if ev.Type != EventRoutinesChanged {
		return ChangedEvent{}, ErrInvalid("unknown routines event type")
	}
	if ev.AgentID == "" {
		ev.AgentID = ev.BotID
	}
	return NewChangedEvent(ev.AgentID)
}

// Map renders the event as a wire map for the bridge event stream.
func (e ChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type, "agentId": e.AgentID, "botId": e.BotID}
}
