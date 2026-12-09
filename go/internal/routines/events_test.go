package routines

import (
	"strings"
	"testing"
)

func TestChangedEvent(t *testing.T) {
	ev, err := NewChangedEvent("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != EventRoutinesChanged || ev.AgentID != "agent-1" || ev.BotID != "agent-1" {
		t.Fatalf("event = %+v", ev)
	}
	// The wire map carries the agent id under both keys: the frozen
	// v1 codec validates `botId`, the live consumers read `agentId`.
	m := ev.Map()
	if m["type"] != EventRoutinesChanged || m["agentId"] != "agent-1" || m["botId"] != "agent-1" {
		t.Fatalf("map = %v", m)
	}
	if _, err := NewChangedEvent(""); err == nil {
		t.Fatal("expected error for an empty agent id")
	}
	if _, err := NewChangedEvent(strings.Repeat("a", 129)); err == nil {
		t.Fatal("expected error for an agent id over 128 UTF-16 units")
	}
	ev2, err := ParseChangedEvent([]byte(`{"type":"routines-changed","agentId":"a1","botId":"a1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev2.AgentID != "a1" || ev2.BotID != "a1" || ev2.Type != EventRoutinesChanged {
		t.Fatalf("event = %+v", ev2)
	}
	// A legacy payload carrying only botId is accepted.
	ev3, err := ParseChangedEvent([]byte(`{"type":"routines-changed","botId":"a2"}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev3.AgentID != "a2" || ev3.BotID != "a2" {
		t.Fatalf("event = %+v", ev3)
	}
	if _, err := ParseChangedEvent([]byte(`{"type":"other","agentId":"a1"}`)); err == nil {
		t.Fatal("expected error for an unknown event type")
	}
	if _, err := ParseChangedEvent([]byte(`not json`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}
