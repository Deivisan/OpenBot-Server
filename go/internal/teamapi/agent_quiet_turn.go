// Quiet turn completion (quiet-turn-v1): the event-only surface a
// host emits when a QUIET turn finishes — a turn whose answer goes
// nowhere user-visible (a scheduled routine run, a background
// check). The contract (quiet-turn-v1.ts) has no HTTP routes; it is
// the typed `quiet-turn-completed` event:
//
//	{type, agentId, threadId, turnId, status, origin?}
//
// with origin one of "user" | "routine" | "agent" | "unknown".
//
// Producer ownership (honest read-only lane): the turn driver owns
// producing quiet completions — internal/turns already ends every
// quiet run with a `turn-completed` event carrying `quiet: true`
// (Turns.Event.Quiet / Map), which older clients read directly. The
// Bun host additionally projects the quiet completion onto the
// dedicated `quiet-turn-completed` type for protocol-10 clients
// (optional-events.ts maps it back to turn-completed+quiet for
// older ones). This file is the read side of that projection: the
// decoder mirroring quietTurnEvent() plus the constructor the
// bridge/turns lane uses to build the event. It deliberately does
// NOT announce the capability: announcing quiet-turn-v1 claims the
// wire carries the dedicated event type, and that claim belongs to
// the lane that owns the bridge projection (turns/remote) once it
// audits the mapping — announcing it from here would advertise a
// type this package never emits.
package teamapi

import (
	"encoding/json"
)

// QuietTurnCapability is the quiet-turn-v1 capability name. It is
// declared (not announced) here; see the file header.
const QuietTurnCapability = "quiet-turn-v1"

// QuietTurnCompletedEvent is the wire shape of a quiet turn
// completion (QuietTurnCompletedEvent in quiet-turn-v1.ts). Origin
// is omitted when unknown (the codec's `origin?`).
type QuietTurnCompletedEvent struct {
	Type     string  `json:"type"`
	AgentID  string  `json:"agentId"`
	ThreadID string  `json:"threadId"`
	TurnID   string  `json:"turnId"`
	Status   string  `json:"status"`
	Origin   *string `json:"origin,omitempty"`
}

// IsValidQuietTurnOrigin reports whether origin is one of the codec
// origins ("user" | "routine" | "agent" | "unknown").
func IsValidQuietTurnOrigin(origin string) bool {
	switch origin {
	case "user", "routine", "agent", "unknown":
		return true
	}
	return false
}

// NewQuietTurnCompleted builds a quiet-turn-completed event. An
// origin outside the codec enum is dropped (omitted), mirroring the
// Bun producer which only sets origin when it knows a valid one.
// The internal wire rewrite maps agent origins to "bot" for base
// turn events; the quiet optional-event form carries "agent", so
// translate back before validating.
func NewQuietTurnCompleted(agentID, threadID, turnID, status, origin string) QuietTurnCompletedEvent {
	event := QuietTurnCompletedEvent{
		Type: "quiet-turn-completed", AgentID: agentID,
		ThreadID: threadID, TurnID: turnID, Status: status,
	}
	if origin == "bot" {
		origin = "agent"
	}
	if IsValidQuietTurnOrigin(origin) {
		value := origin
		event.Origin = &value
	}
	return event
}

// DecodeQuietTurnEvent mirrors quietTurnEvent(): a payload whose
// type is not "quiet-turn-completed" decodes to (nil, nil) — it is
// simply not this event; a payload of the right type with a missing
// or non-string agentId/threadId/turnId/status, or an origin
// outside the enum, is an invalid quiet turn completion (400-class
// error for dispatcher callers). String fields are type-checked
// only (Bun isString), never trimmed or length-bounded.
func DecodeQuietTurnEvent(body json.RawMessage) (*QuietTurnCompletedEvent, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("Invalid quiet turn completion.")
	}
	var eventType string
	if err := json.Unmarshal(raw["type"], &eventType); err != nil || eventType != "quiet-turn-completed" {
		return nil, nil
	}
	field := func(key string) (string, error) {
		var value string
		if err := json.Unmarshal(raw[key], &value); err != nil {
			return "", errInvalid("Invalid quiet turn completion.")
		}
		return value, nil
	}
	agentID, err := field("agentId")
	if err != nil {
		return nil, err
	}
	threadID, err := field("threadId")
	if err != nil {
		return nil, err
	}
	turnID, err := field("turnId")
	if err != nil {
		return nil, err
	}
	status, err := field("status")
	if err != nil {
		return nil, err
	}
	event := &QuietTurnCompletedEvent{
		Type: "quiet-turn-completed", AgentID: agentID,
		ThreadID: threadID, TurnID: turnID, Status: status,
	}
	if encoded, ok := raw["origin"]; ok {
		var origin string
		if err := json.Unmarshal(encoded, &origin); err != nil || !IsValidQuietTurnOrigin(origin) {
			return nil, errInvalid("Invalid quiet turn completion.")
		}
		value := origin
		event.Origin = &value
	}
	return event, nil
}
