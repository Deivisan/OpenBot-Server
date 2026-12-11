package turns

import "testing"

func TestCountACPModels(t *testing.T) {
	tests := []struct {
		name        string
		in          any
		wantCount   int
		wantCurrent string
	}{
		{"nil", nil, 0, ""},
		{"normalized map", map[string]any{
			"availableModels": []any{map[string]any{"modelId": "a"}, map[string]any{"modelId": "b"}, map[string]any{"modelId": "c"}},
			"currentModelId":  "b",
		}, 3, "b"},
		{"bare list", []any{map[string]any{}, map[string]any{}}, 2, ""},
		{"other shapes", "nope", 0, ""},
		{"empty map", map[string]any{}, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, current := countACPModels(tt.in)
			if count != tt.wantCount || current != tt.wantCurrent {
				t.Fatalf("countACPModels(%T) = %d/%q, want %d/%q", tt.in, count, current, tt.wantCount, tt.wantCurrent)
			}
		})
	}
}

func TestAgentStatusProbeLatch(t *testing.T) {
	d := &Driver{}
	ready, failed, models, current := d.AgentStatusProbe()
	if ready || failed || models != 0 || current != "" {
		t.Fatalf("fresh driver probe = %v/%v/%d/%q, want all zero (starting)", ready, failed, models, current)
	}

	// A turn that never establishes a session latches failed.
	d.noteAgentProbeFrom("", nil)
	ready, failed, _, _ = d.AgentStatusProbe()
	if ready || !failed {
		t.Fatalf("after sessionless turn: ready=%v failed=%v, want false/true", ready, failed)
	}

	// A session latches ready and clears failed, with catalog.
	d.noteAgentProbeFrom("sess-1", map[string]any{
		"availableModels": []any{map[string]any{"modelId": "m1"}, map[string]any{"modelId": "m2"}},
		"currentModelId":  "m2",
	})
	ready, failed, models, current = d.AgentStatusProbe()
	if !ready || failed || models != 2 || current != "m2" {
		t.Fatalf("after session: ready=%v failed=%v models=%d current=%q, want true/false/2/m2", ready, failed, models, current)
	}

	// Ready is sticky: a later sessionless attempt must not
	// un-ready the agent or clear the catalog.
	d.noteAgentProbeFrom("", nil)
	ready, failed, models, current = d.AgentStatusProbe()
	if !ready || failed || models != 2 || current != "m2" {
		t.Fatalf("sticky ready broken: ready=%v failed=%v models=%d current=%q", ready, failed, models, current)
	}
}
