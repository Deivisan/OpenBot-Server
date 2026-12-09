package teamapi

import (
	"encoding/json"
	"reflect"
	"testing"
)

// promptsFinalAgentPayload is a typed encode-point body (the shape
// agent routes return): the pure tree projector cannot see inside
// it, the encode-point helper must.
type promptsFinalAgentPayload struct {
	ID                        string   `json:"id"`
	ReasoningEffort           string   `json:"reasoningEffort"`
	SupportedReasoningEfforts []string `json:"supportedReasoningEfforts"`
}

func promptsFinalReasoningPeers() (capable, plain PeerContext) {
	return PeerContext{Capabilities: []string{ContextPromptsReasoningEffortsCapability}},
		PeerContext{Capabilities: []string{"something-else-v1"}}
}

func TestPromptsFinalReasoningForPeerTypedValues(t *testing.T) {
	capable, plain := promptsFinalReasoningPeers()

	t.Run("capable peer keeps typed identity", func(t *testing.T) {
		body := promptsFinalAgentPayload{ID: "a1", ReasoningEffort: "ultra", SupportedReasoningEfforts: []string{"none", "ultra"}}
		got := PromptsFinalReasoningForPeer(body, capable)
		typed, ok := got.(promptsFinalAgentPayload)
		if !ok || typed.ReasoningEffort != "ultra" {
			t.Fatalf("capable got %#v, want typed ultra untouched", got)
		}
	})

	t.Run("incapable peer gets legacy tree from typed body", func(t *testing.T) {
		body := promptsFinalAgentPayload{ID: "a1", ReasoningEffort: "ultra", SupportedReasoningEfforts: []string{"none", "minimal", "low", "ultra", "max"}}
		got := PromptsFinalReasoningForPeer(body, plain)
		record, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("incapable got %T %#v, want decoded legacy tree", got, got)
		}
		if record["reasoningEffort"] != "max" || record["id"] != "a1" {
			t.Errorf("legacy record = %#v", record)
		}
		wantSupported := []any{"low", "max"}
		if !reflect.DeepEqual(record["supportedReasoningEfforts"], wantSupported) {
			t.Errorf("supported = %#v, want %#v (mapped + deduped)", record["supportedReasoningEfforts"], wantSupported)
		}
	})

	t.Run("typed body without new efforts keeps identity", func(t *testing.T) {
		body := promptsFinalAgentPayload{ID: "a1", ReasoningEffort: "high", SupportedReasoningEfforts: []string{"low", "high"}}
		got := PromptsFinalReasoningForPeer(body, plain)
		typed, ok := got.(promptsFinalAgentPayload)
		if !ok || typed.ReasoningEffort != "high" {
			t.Fatalf("legacy-only typed got %#v, want typed identity preserved", got)
		}
	})

	t.Run("slice of typed bodies", func(t *testing.T) {
		body := []promptsFinalAgentPayload{{ID: "a1", ReasoningEffort: "minimal"}}
		got := PromptsFinalReasoningForPeer(body, plain)
		list, ok := got.([]any)
		if !ok || len(list) != 1 {
			t.Fatalf("slice got %#v, want legacy []any of 1", got)
		}
		first, _ := list[0].(map[string]any)
		if first["reasoningEffort"] != "low" {
			t.Errorf("first = %#v, want minimal collapsed to low", first)
		}
	})

	t.Run("decoded tree delegates to the legacy port", func(t *testing.T) {
		got := PromptsFinalReasoningForPeer(map[string]any{"reasoningEffort": "none"}, plain)
		if !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "low"}) {
			t.Fatalf("tree got %#v, want low", got)
		}
	})

	t.Run("unmarshalable value passes through", func(t *testing.T) {
		ch := make(chan int)
		got := PromptsFinalReasoningForPeer(ch, plain)
		if got != any(ch) {
			t.Errorf("chan got %#v, want untouched", got)
		}
	})
}

func TestPromptsFinalProjectReasoningMapForPeer(t *testing.T) {
	capable, plain := promptsFinalReasoningPeers()
	payload := map[string]any{
		"type":                      "runtime-snapshot",
		"snapshot":                  map[string]any{"reasoningEffort": "ultra", "defaultReasoningEffort": "minimal"},
		"supportedReasoningEfforts": []any{"ultra", "max"},
	}

	got := PromptsFinalProjectReasoningMapForPeer(payload, plain)
	snapshot, _ := got["snapshot"].(map[string]any)
	if snapshot["reasoningEffort"] != "max" || snapshot["defaultReasoningEffort"] != "low" {
		t.Errorf("projected snapshot = %#v", snapshot)
	}
	if !reflect.DeepEqual(got["supportedReasoningEfforts"], []any{"max"}) {
		t.Errorf("projected supported = %#v, want [max] deduped", got["supportedReasoningEfforts"])
	}
	// Input never mutated.
	if payload["supportedReasoningEfforts"].([]any)[0] != "ultra" {
		t.Errorf("input mutated: %#v", payload)
	}

	if got := PromptsFinalProjectReasoningMapForPeer(payload, capable); !reflect.DeepEqual(got, payload) {
		t.Errorf("capable got %#v, want untouched payload", got)
	}
	if got := PromptsFinalProjectReasoningMapForPeer(nil, plain); got != nil {
		t.Errorf("nil payload = %v, want nil", got)
	}
	clean := map[string]any{"reasoningEffort": "high"}
	if got := PromptsFinalProjectReasoningMapForPeer(clean, plain); !reflect.DeepEqual(got, clean) {
		t.Errorf("clean payload = %#v, want untouched", got)
	}
}

func TestPromptsFinalWithLegacyReasoningEffortsEncoded(t *testing.T) {
	capable, plain := promptsFinalReasoningPeers()

	t.Run("capable peer byte-identical", func(t *testing.T) {
		encoded := `{ "reasoningEffort": "ultra" }`
		got, err := PromptsFinalWithLegacyReasoningEffortsEncoded(encoded, capable)
		if err != nil || got != encoded {
			t.Fatalf("got %q err %v, want byte-identical", got, err)
		}
	})

	t.Run("no new effort byte-identical", func(t *testing.T) {
		encoded := `{ "reasoningEffort": "high", "n": 42 }`
		got, err := PromptsFinalWithLegacyReasoningEffortsEncoded(encoded, plain)
		if err != nil || got != encoded {
			t.Fatalf("got %q err %v, want byte-identical", got, err)
		}
	})

	t.Run("new effort rewritten", func(t *testing.T) {
		encoded := `{"agent":{"reasoningEffort":"ultra","supportedReasoningEfforts":["none","low","ultra"]}}`
		got, err := PromptsFinalWithLegacyReasoningEffortsEncoded(encoded, plain)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(got), &decoded); err != nil {
			t.Fatalf("decode: %v (%s)", err, got)
		}
		agent, _ := decoded["agent"].(map[string]any)
		if agent["reasoningEffort"] != "max" {
			t.Errorf("agent = %#v, want max", agent)
		}
		if !reflect.DeepEqual(agent["supportedReasoningEfforts"], []any{"low", "max"}) {
			t.Errorf("supported = %#v, want [low max]", agent["supportedReasoningEfforts"])
		}
	})

	t.Run("empty and malformed", func(t *testing.T) {
		if got, err := PromptsFinalWithLegacyReasoningEffortsEncoded("", plain); err != nil || got != "" {
			t.Errorf("empty = %q, %v, want unchanged nil error", got, err)
		}
		if _, err := PromptsFinalWithLegacyReasoningEffortsEncoded("{nope", plain); err == nil {
			t.Errorf("malformed err = nil, want error surfaced")
		}
	})
}
