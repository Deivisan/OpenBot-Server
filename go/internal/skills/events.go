package skills

import "encoding/json"

// EventSkillsChanged is the skills event type (skills-events-v1.ts).
const EventSkillsChanged = "skills-changed"

// ChangedEvent is a skills-changed event: the installed skills of one
// agent changed (install, uninstall or set-enabled). The host emits it
// after a change (the Bun host notifies the agent service, which emits
// the event to the app).
type ChangedEvent struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"`
}

// NewChangedEvent validates and builds a skills-changed event: the
// agent id must be non-empty and at most 128 UTF-16 units
// (skills-events-v1.ts).
func NewChangedEvent(agentID string) (ChangedEvent, error) {
	if agentID == "" || !utf16LenOK(agentID, 128) {
		return ChangedEvent{}, errInvalid("agentId is invalid")
	}
	return ChangedEvent{Type: EventSkillsChanged, AgentID: agentID}, nil
}

// ParseChangedEvent decodes and validates a skills-changed event value.
func ParseChangedEvent(data []byte) (ChangedEvent, error) {
	var ev ChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ChangedEvent{}, errInvalid("skills event is not valid JSON")
	}
	if ev.Type != EventSkillsChanged {
		return ChangedEvent{}, errInvalid("unknown skills event type")
	}
	return NewChangedEvent(ev.AgentID)
}

// Map renders the event as a wire map for the bridge event stream.
func (e ChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type, "agentId": e.AgentID}
}
