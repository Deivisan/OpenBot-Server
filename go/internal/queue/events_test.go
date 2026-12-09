package queue

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewChangedEvent(t *testing.T) {
	snap := Snapshot{
		AgentID: "a1",
		BotID:   "a1",
		Deliveries: []Delivery{{
			ID: "d1", MessageID: "m1", RecipientAgentID: "a1",
			RecipientBotID: "a1", Sender: Sender{Kind: "user"},
			Text: "hi", Attachments: []json.RawMessage{},
			Status: StatusQueued, CreatedAt: "2026-12-08T00:00:00.000Z",
		}},
	}
	ev, err := NewChangedEvent(snap)
	if err != nil {
		t.Fatalf("NewChangedEvent: %v", err)
	}
	if ev.Type != EventQueueChanged {
		t.Fatalf("type = %q, want queue-changed", ev.Type)
	}
	m := ev.Map()
	if m["type"] != EventQueueChanged {
		t.Fatalf("map type = %v, want queue-changed", m["type"])
	}
	// The map round-trips through JSON as the bridge frame does, and
	// the snapshot keeps its wire shape (agentId + deliveries).
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal map: %v", err)
	}
	var decoded struct {
		Type     string `json:"type"`
		Snapshot struct {
			AgentID    string `json:"agentId"`
			Deliveries []struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"deliveries"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	if decoded.Snapshot.AgentID != "a1" || len(decoded.Snapshot.Deliveries) != 1 ||
		decoded.Snapshot.Deliveries[0].ID != "d1" || decoded.Snapshot.Deliveries[0].Text != "hi" {
		t.Fatalf("decoded snapshot = %+v, want a1 with delivery d1/hi", decoded.Snapshot)
	}

	// Parse round-trips the same payload.
	parsed, err := ParseChangedEvent(raw)
	if err != nil {
		t.Fatalf("ParseChangedEvent: %v", err)
	}
	if parsed.Snapshot.AgentID != "a1" || len(parsed.Snapshot.Deliveries) != 1 {
		t.Fatalf("parsed = %+v, want a1 with 1 delivery", parsed)
	}

	// An empty agent id and a wrong type are rejected.
	if _, err := NewChangedEvent(Snapshot{}); err == nil {
		t.Error("empty agent id: want an error")
	}
	if _, err := ParseChangedEvent([]byte(`{"type":"nope","snapshot":{"agentId":"a1"}}`)); err == nil {
		t.Error("wrong type: want an error")
	}
	if _, err := ParseChangedEvent([]byte(`not json`)); err == nil {
		t.Error("bad JSON: want an error")
	}

	// An agent id over 128 UTF-16 units is rejected (astral runes
	// count 2, like JS .length).
	if _, err := NewChangedEvent(Snapshot{AgentID: strings.Repeat("😀", 65)}); err == nil {
		t.Error("65 astral runes (130 units): want an error")
	}
	if _, err := NewChangedEvent(Snapshot{AgentID: strings.Repeat("a", 128)}); err != nil {
		t.Errorf("128 ascii units: want ok, got %v", err)
	}
}
