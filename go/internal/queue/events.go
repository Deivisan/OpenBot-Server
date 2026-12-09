package queue

import (
	"encoding/json"
	"fmt"
)

// EventQueueChanged is the queue event type (v1.ts
// TeamProtocolV1Event / ipc-agent-events.ts): the queue of one agent
// changed.
const EventQueueChanged = "queue-changed"

// ChangedEvent is a queue-changed event: the queue of one agent
// changed (an enqueue, update, edit save/cancel, reorder, promote,
// or a worker step finishing a delivery). Unlike skills-changed and
// routines-changed, which carry only the signal, the event carries
// the full fresh QueueSnapshot (Bun mailbox-sync.emitQueue parity,
// Rust queue-changed parity): the app replaces its queue view with
// the snapshot instead of refetching. The snapshot is the same
// QueueSnapshot the list route serves (agentId/botId dual key,
// deliveries in queue order, hold when set).
type ChangedEvent struct {
	Type     string   `json:"type"`
	Snapshot Snapshot `json:"snapshot"`
}

// NewChangedEvent validates and builds a queue-changed event: the
// snapshot's agent id must be non-empty and at most 128 UTF-16 units
// (the same bound routines-changed puts on its agentId; the wire
// counts strings the way JS .length does).
func NewChangedEvent(snap Snapshot) (ChangedEvent, error) {
	if snap.AgentID == "" || !utf16LenOK(snap.AgentID, 128) {
		return ChangedEvent{}, fmt.Errorf("agentId is invalid")
	}
	return ChangedEvent{Type: EventQueueChanged, Snapshot: snap}, nil
}

// ParseChangedEvent decodes and validates a queue-changed event
// value.
func ParseChangedEvent(data []byte) (ChangedEvent, error) {
	var ev ChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ChangedEvent{}, fmt.Errorf("queue event is not valid JSON")
	}
	if ev.Type != EventQueueChanged {
		return ChangedEvent{}, fmt.Errorf("unknown queue event type")
	}
	return NewChangedEvent(ev.Snapshot)
}

// Map renders the event as a wire map for the bridge event stream.
// The snapshot value marshals with its own JSON tags when the bridge
// serializes the frame.
func (e ChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type, "snapshot": e.Snapshot}
}

// utf16Len counts s in UTF-16 code units (astral runes count 2, like
// JS .length).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// utf16LenOK reports whether s fits in max UTF-16 units.
func utf16LenOK(s string, max int) bool {
	return utf16Len(s) <= max
}
