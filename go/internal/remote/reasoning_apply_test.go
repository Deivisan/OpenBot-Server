package remote

import (
	"reflect"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the reasoning_apply event compositors
// (reasoning_apply.go): the turn-event chain keeps its drops,
// the legacy projection applies per peer after the inner
// projector, and a terminal inner drop is never leaked through.

func reasoningApplyTestPeers() (capable, plain teamapi.PeerContext) {
	return teamapi.PeerContext{Capabilities: []string{teamapi.ContextPromptsReasoningEffortsCapability}},
		teamapi.PeerContext{Capabilities: []string{"something-else-v1"}}
}

func TestReasoningApplyProjectTurnEventForPeerSignature(t *testing.T) {
	// The turn projector must have the exact EmitMapForPeers
	// signature (events.go).
	var project func(map[string]any, teamapi.PeerContext) map[string]any = ReasoningApplyProjectTurnEventForPeer
	if project == nil {
		t.Fatal("ReasoningApplyProjectTurnEventForPeer does not have the EmitMapForPeers signature")
	}
}

func TestReasoningApplyProjectTurnEventForPeer(t *testing.T) {
	capable, plain := reasoningApplyTestPeers()
	payload := map[string]any{
		"type": "agents-changed",
		"agents": []any{
			map[string]any{"id": "a1", "reasoningEffort": "minimal"},
		},
	}

	t.Run("plain peer gets legacy efforts through the chain", func(t *testing.T) {
		got := ReasoningApplyProjectTurnEventForPeer(payload, plain)
		agents, _ := got["agents"].([]any)
		if len(agents) != 1 {
			t.Fatalf("agents = %#v, want 1 entry", got["agents"])
		}
		agent, _ := agents[0].(map[string]any)
		if agent["reasoningEffort"] != "low" {
			t.Errorf("agent = %#v, want minimal collapsed to low", agent)
		}
		// Input never mutated.
		orig, _ := payload["agents"].([]any)[0].(map[string]any)
		if orig["reasoningEffort"] != "minimal" {
			t.Errorf("input mutated: %#v", payload)
		}
	})

	t.Run("capable peer keeps new-form efforts", func(t *testing.T) {
		got := ReasoningApplyProjectTurnEventForPeer(payload, capable)
		agents, _ := got["agents"].([]any)
		agent, _ := agents[0].(map[string]any)
		if agent["reasoningEffort"] != "minimal" {
			t.Errorf("capable agent = %#v, want minimal untouched", agent)
		}
	})

	t.Run("nil payload projects to nil", func(t *testing.T) {
		if got := ReasoningApplyProjectTurnEventForPeer(nil, plain); got != nil {
			t.Errorf("nil payload = %v, want nil", got)
		}
	})
}

func TestReasoningApplyComposeProjector(t *testing.T) {
	capable, plain := reasoningApplyTestPeers()
	payload := map[string]any{"reasoningEffort": "ultra"}

	t.Run("inner terminal drop stays dropped", func(t *testing.T) {
		drop := func(map[string]any, teamapi.PeerContext) map[string]any { return nil }
		project := ReasoningApplyComposeProjector(teamapi.NewReasoningApply(true), drop)
		if got := project(payload, plain); got != nil {
			t.Fatalf("dropped payload = %#v, want nil (no fallthrough leak)", got)
		}
	})

	t.Run("nil inner applies reasoning only", func(t *testing.T) {
		project := ReasoningApplyComposeProjector(teamapi.NewReasoningApply(true), nil)
		if got := project(payload, plain); !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "max"}) {
			t.Fatalf("plain got %#v, want ultra collapsed to max", got)
		}
		if got := project(payload, capable); !reflect.DeepEqual(got, payload) {
			t.Fatalf("capable got %#v, want untouched payload", got)
		}
	})

	t.Run("disabled apply keeps inner output untouched", func(t *testing.T) {
		project := ReasoningApplyComposeProjector(teamapi.NewReasoningApply(false), nil)
		if got := project(payload, plain); !reflect.DeepEqual(got, payload) {
			t.Fatalf("disabled got %#v, want untouched payload", got)
		}
	})

	t.Run("nil payload never reaches the inner projector", func(t *testing.T) {
		called := false
		spy := func(p map[string]any, peer teamapi.PeerContext) map[string]any {
			called = true
			return p
		}
		project := ReasoningApplyComposeProjector(teamapi.NewReasoningApply(true), spy)
		if got := project(nil, plain); got != nil || called {
			t.Fatalf("nil payload got %#v called=%v, want nil without calling inner", got, called)
		}
	})
}
