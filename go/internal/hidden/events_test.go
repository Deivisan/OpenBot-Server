package hidden

import (
	"encoding/json"
	"testing"
)

func TestNewChangedEventMap(t *testing.T) {
	snap := []Entry{
		{AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
		{AgentID: "b2", HiddenAt: "2026-12-09T01:00:00Z"},
	}
	ev, err := NewChangedEvent(snap)
	if err != nil {
		t.Fatalf("NewChangedEvent: %v", err)
	}
	m := ev.Map()
	if m["type"] != EventHiddenAgentsChanged {
		t.Fatalf("type = %v, want %q", m["type"], EventHiddenAgentsChanged)
	}
	agents, ok := m["agents"].([]map[string]any)
	if !ok || len(agents) != 2 {
		t.Fatalf("agents = %v, want 2 entries", m["agents"])
	}
	if agents[0]["agentId"] != "a1" || agents[0]["hiddenAt"] != "2026-12-09T00:00:00Z" {
		t.Fatalf("agents[0] = %v, want a1 with its hiddenAt", agents[0])
	}
	if agents[1]["agentId"] != "b2" {
		t.Fatalf("agents[1] = %v, want b2", agents[1])
	}

	// The wire shape round-trips through JSON with agents as a list,
	// never null.
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if list, ok := decoded["agents"].([]any); !ok || len(list) != 2 {
		t.Fatalf("decoded agents = %v, want 2 entries", decoded["agents"])
	}
}

// TestChangedEventKeepsSnapshotOrder: the event carries the store
// snapshot as given — in hiddenAt order, the same order the read
// route serves — so the app's hidden-agents view from the event
// matches the view from a read.
func TestChangedEventKeepsSnapshotOrder(t *testing.T) {
	snap := []Entry{
		{AgentID: "b2", HiddenAt: "2026-12-09T00:00:00Z"},
		{AgentID: "c3", HiddenAt: "2026-12-09T01:00:00Z"},
		{AgentID: "a1", HiddenAt: "2026-12-09T02:00:00Z"},
	}
	ev, err := NewChangedEvent(snap)
	if err != nil {
		t.Fatalf("NewChangedEvent: %v", err)
	}
	agents, ok := ev.Map()["agents"].([]map[string]any)
	if !ok || len(agents) != 3 {
		t.Fatalf("agents = %v, want 3 entries", ev.Map()["agents"])
	}
	for i, want := range []string{"b2", "c3", "a1"} {
		if agents[i]["agentId"] != want {
			t.Fatalf("agents[%d] = %v, want %q", i, agents[i]["agentId"], want)
		}
	}
}

func TestNewChangedEventEmptySnapshot(t *testing.T) {
	ev, err := NewChangedEvent([]Entry{})
	if err != nil {
		t.Fatalf("NewChangedEvent(empty): %v", err)
	}
	m := ev.Map()
	agents, ok := m["agents"].([]map[string]any)
	if !ok || agents == nil || len(agents) != 0 {
		t.Fatalf("agents = %#v, want an empty non-nil list", m["agents"])
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(raw); got != `{"agents":[],"type":"hidden-agents-changed"}` {
		t.Fatalf("wire = %s, want agents as []", got)
	}
}

func TestNewChangedEventInvalid(t *testing.T) {
	for _, snap := range [][]Entry{
		nil,
		{{AgentID: "", HiddenAt: "2026-12-09T00:00:00Z"}},
		{{AgentID: "a b", HiddenAt: "2026-12-09T00:00:00Z"}},
		{{AgentID: "a1", HiddenAt: ""}},
		{{AgentID: "a1", HiddenAt: string(make([]byte, 65))}},
	} {
		if _, err := NewChangedEvent(snap); err == nil {
			t.Errorf("NewChangedEvent(%+v): want an error", snap)
		}
	}
}

func TestParseChangedEvent(t *testing.T) {
	raw := []byte(`{"type":"hidden-agents-changed","agents":[{"agentId":"a1","hiddenAt":"2026-12-09T00:00:00Z"}]}`)
	ev, err := ParseChangedEvent(raw)
	if err != nil {
		t.Fatalf("ParseChangedEvent: %v", err)
	}
	if ev.Type != EventHiddenAgentsChanged || len(ev.Agents) != 1 || ev.Agents[0].AgentID != "a1" {
		t.Fatalf("event = %+v, want one entry a1", ev)
	}

	// An empty list parses; a missing or null list does not (the
	// contract decoder requires an array).
	if _, err := ParseChangedEvent([]byte(`{"type":"hidden-agents-changed","agents":[]}`)); err != nil {
		t.Errorf("empty agents: %v", err)
	}
	for _, bad := range []string{
		`{"type":"hidden-agents-changed"}`,
		`{"type":"hidden-agents-changed","agents":null}`,
		`{"type":"skills-changed","agents":[]}`,
		`{"type":"hidden-agents-changed","agents":[{"agentId":"a b","hiddenAt":"x"}]}`,
		`not json`,
	} {
		if _, err := ParseChangedEvent([]byte(bad)); err == nil {
			t.Errorf("ParseChangedEvent(%s): want an error", bad)
		}
	}
}
