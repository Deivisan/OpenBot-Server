package teamapi

import (
	"reflect"
	"testing"
)

// Hermetic tests for the context_prompts surface
// (context_prompts_caps.go): the legacy reasoning-effort port
// (mapping, tree rewrite, per-peer gate) and the
// WithContextPromptCapabilities announcement matrix. No network, no
// real userData, no real keys; the router runs over the temp-dir
// SQLStore fixture.

func TestContextPromptsLegacyReasoningEffortMapping(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   string
	}{
		{name: "none collapses to low", effort: "none", want: "low"},
		{name: "minimal collapses to low", effort: "minimal", want: "low"},
		{name: "low is legacy", effort: "low", want: "low"},
		{name: "medium is legacy", effort: "medium", want: "medium"},
		{name: "high is legacy", effort: "high", want: "high"},
		{name: "xhigh is legacy", effort: "xhigh", want: "xhigh"},
		{name: "max is legacy", effort: "max", want: "max"},
		{name: "ultra collapses to max", effort: "ultra", want: "max"},
		{name: "unknown passes through", effort: "banana", want: "banana"},
		{name: "empty passes through", effort: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ContextPromptsLegacyReasoningEffort(tt.effort); got != tt.want {
				t.Fatalf("LegacyReasoningEffort(%q) = %q, want %q", tt.effort, got, tt.want)
			}
		})
	}
}

func TestContextPromptsTeamReasoningEffortsClone(t *testing.T) {
	got := ContextPromptsTeamReasoningEfforts()
	want := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TeamReasoningEfforts = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if again := ContextPromptsTeamReasoningEfforts(); again[0] != "none" {
		t.Fatalf("TeamReasoningEfforts shares storage: second call starts with %q", again[0])
	}
	if AgentReasoningEfforts[0] != "none" {
		t.Fatalf("shared enum mutated: %q", AgentReasoningEfforts[0])
	}
}

func TestContextPromptsWithLegacyReasoningEfforts(t *testing.T) {
	tests := []struct {
		name   string
		input  any
		want   any
		noCopy bool // expect the input returned untouched (same value)
	}{
		{
			name:   "legacy-only tree unchanged",
			input:  map[string]any{"reasoningEffort": "high", "supportedReasoningEfforts": []any{"low", "high"}},
			want:   map[string]any{"reasoningEffort": "high", "supportedReasoningEfforts": []any{"low", "high"}},
			noCopy: true,
		},
		{
			name:  "ultra singular field collapses",
			input: map[string]any{"reasoningEffort": "ultra"},
			want:  map[string]any{"reasoningEffort": "max"},
		},
		{
			name:  "none default field collapses nested",
			input: map[string]any{"model": map[string]any{"defaultReasoningEffort": "none", "id": "m1"}},
			want:  map[string]any{"model": map[string]any{"defaultReasoningEffort": "low", "id": "m1"}},
		},
		{
			name:  "supported list maps and dedupes in order",
			input: map[string]any{"supportedReasoningEfforts": []any{"none", "minimal", "low", "ultra", "max", "high", "banana", "banana"}},
			want:  map[string]any{"supportedReasoningEfforts": []any{"low", "max", "high", "banana"}},
		},
		{
			name:  "objects inside arrays recurse by field",
			input: []any{map[string]any{"reasoningEffort": "minimal"}, map[string]any{"reasoningEffort": "xhigh"}},
			want:  []any{map[string]any{"reasoningEffort": "low"}, map[string]any{"reasoningEffort": "xhigh"}},
		},
		{
			name:  "effort words under other keys untouched",
			input: map[string]any{"note": "ultra", "reasoningEffort": "ultra", "levels": []any{"ultra", "none"}},
			want:  map[string]any{"note": "ultra", "reasoningEffort": "max", "levels": []any{"ultra", "none"}},
		},
		{
			name:  "array under singular field keeps items (TS key reset)",
			input: map[string]any{"reasoningEffort": []any{"ultra"}},
			want:  map[string]any{"reasoningEffort": []any{"ultra"}},
		},
		{
			name:   "no effort fields unchanged",
			input:  map[string]any{"id": "a1", "tags": []any{"ultra"}},
			want:   map[string]any{"id": "a1", "tags": []any{"ultra"}},
			noCopy: true,
		},
		{
			name:   "bare string unchanged",
			input:  "ultra",
			want:   "ultra",
			noCopy: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ContextPromptsWithLegacyReasoningEfforts(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("WithLegacyReasoningEfforts(%#v) = %#v, want %#v", tt.input, got, tt.want)
			}
			if tt.noCopy {
				// Untouched means the very same value back (TS returns
				// the same reference when nothing needs rewriting).
				switch in := tt.input.(type) {
				case map[string]any:
					out, ok := got.(map[string]any)
					if !ok || reflect.ValueOf(in).Pointer() != reflect.ValueOf(out).Pointer() {
						t.Fatalf("unchanged tree was copied: got %#v", got)
					}
				case []any:
					out, ok := got.([]any)
					if !ok || &in[0] != &out[0] {
						t.Fatalf("unchanged slice was copied: got %#v", got)
					}
				}
			}
		})
	}
}

func TestContextPromptsWithLegacyReasoningEffortsDoesNotMutateInput(t *testing.T) {
	input := map[string]any{
		"reasoningEffort":           "ultra",
		"supportedReasoningEfforts": []any{"none", "ultra"},
	}
	got := ContextPromptsWithLegacyReasoningEfforts(input)
	want := map[string]any{
		"reasoningEffort":           "max",
		"supportedReasoningEfforts": []any{"low", "max"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projection = %#v, want %#v", got, want)
	}
	if input["reasoningEffort"] != "ultra" ||
		!reflect.DeepEqual(input["supportedReasoningEfforts"], []any{"none", "ultra"}) {
		t.Fatalf("input mutated by projection: %#v", input)
	}
}

func TestContextPromptsWithLegacyReasoningEffortsForPeer(t *testing.T) {
	input := map[string]any{"reasoningEffort": "ultra"}
	capable := PeerContext{Capabilities: []string{"reasoning-efforts-v1"}}
	plain := PeerContext{Capabilities: []string{"something-else-v1"}}

	t.Run("capable peer untouched", func(t *testing.T) {
		got := ContextPromptsWithLegacyReasoningEffortsForPeer(input, capable)
		if !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "ultra"}) {
			t.Fatalf("capable peer got %#v, want untouched ultra", got)
		}
	})
	t.Run("peer without capability gets legacy", func(t *testing.T) {
		got := ContextPromptsWithLegacyReasoningEffortsForPeer(input, plain)
		if !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "max"}) {
			t.Fatalf("plain peer got %#v, want max", got)
		}
	})
	t.Run("zero peer gets legacy", func(t *testing.T) {
		got := ContextPromptsWithLegacyReasoningEffortsForPeer(input, PeerContext{})
		if !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "max"}) {
			t.Fatalf("zero peer got %#v, want max", got)
		}
	})
}

func TestContextPromptsAnnounceMatrix(t *testing.T) {
	family := []string{
		ConvExtContextCompactCapability,
		ConvExtContextResetCapability,
		ConvExtPromptDetailCapability,
		ConvExtPromptMultiSelectCapability,
		ConvExtUserAnswerTurnCapability,
		ContextPromptsReasoningEffortsCapability,
		ContextUsageCapability,
		OpenBotCreditsEventsCapability,
	}
	defState := func(router *Router) map[string]bool {
		state := map[string]bool{}
		for _, def := range router.defs {
			state[def.Name] = def.Announced
		}
		return state
	}

	t.Run("no deps announces nothing but ensures defs", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		announced := router.WithContextPromptCapabilities(ContextPromptsDeps{})
		if len(announced) != 0 {
			t.Fatalf("Announced %v, want empty without the projector", announced)
		}
		state := defState(router)
		for _, name := range family {
			flag, ensured := state[name]
			if !ensured {
				t.Fatalf("manifest def for %s not ensured", name)
			}
			if flag {
				t.Fatalf("%s announced without its producer", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("projector wired announces reasoning only", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		announced := router.WithContextPromptCapabilities(ContextPromptsDeps{LegacyReasoningProjector: true})
		if len(announced) != 1 || announced[0] != ContextPromptsReasoningEffortsCapability {
			t.Fatalf("Announced %v, want [reasoning-efforts-v1]", announced)
		}
		state := defState(router)
		if !state[ContextPromptsReasoningEffortsCapability] {
			t.Fatal("reasoning-efforts-v1 def not announced with the projector wired")
		}
		for _, name := range family {
			if name == ContextPromptsReasoningEffortsCapability {
				continue
			}
			if state[name] {
				t.Fatalf("%s announced by WithContextPromptCapabilities; owner attach decides", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		// Idempotent second attach: same announcement, no duplicate defs.
		again := router.WithContextPromptCapabilities(ContextPromptsDeps{LegacyReasoningProjector: true})
		if len(again) != 1 {
			t.Fatalf("second attach Announced %v, want 1", again)
		}
		count := 0
		for _, def := range router.defs {
			if def.Name == ContextPromptsReasoningEffortsCapability {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("reasoning-efforts-v1 defs = %d, want 1", count)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate after second attach: %v", err)
		}
	})
}
