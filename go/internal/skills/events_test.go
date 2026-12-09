package skills

import "testing"

func TestChangedEvent(t *testing.T) {
	ev, err := NewChangedEvent("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != EventSkillsChanged || ev.AgentID != "agent-1" {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := NewChangedEvent(""); err == nil {
		t.Fatal("expected error for an empty agent id")
	}
	ev2, err := ParseChangedEvent([]byte(`{"type":"skills-changed","agentId":"a1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev2.AgentID != "a1" || ev2.Type != EventSkillsChanged {
		t.Fatalf("event = %+v", ev2)
	}
	if _, err := ParseChangedEvent([]byte(`{"type":"other","agentId":"a1"}`)); err == nil {
		t.Fatal("expected error for an unknown event type")
	}
	if _, err := ParseChangedEvent([]byte(`not json`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
	if m := ev.Map(); m["type"] != EventSkillsChanged || m["agentId"] != "agent-1" {
		t.Fatalf("map = %v", m)
	}
}
