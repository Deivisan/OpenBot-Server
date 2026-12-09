package teamapi

import (
	"reflect"
	"testing"
)

// Hermetic tests for the ReasoningApply wrapper
// (reasoning_apply.go): the identity gates (disabled wrapper,
// capable peer, typed-nil body), the per-peer legacy projection
// over Result.Body and event maps, the DispatchQuery 2xx gate,
// and the WithReasoningApply announcement matrix. No network, no
// real userData, no real keys; the router runs over the temp-dir
// SQLStore fixture.

// reasoningApplyPayload is a typed encode-point body (the shape
// agent routes return): the pure tree projector cannot see inside
// it, the wrapper must — but only past its identity gates.
type reasoningApplyPayload struct {
	ID                        string   `json:"id"`
	ReasoningEffort           string   `json:"reasoningEffort"`
	SupportedReasoningEfforts []string `json:"supportedReasoningEfforts"`
}

func reasoningApplyPeers() (capable, plain PeerContext) {
	return PeerContext{Capabilities: []string{ContextPromptsReasoningEffortsCapability}},
		PeerContext{Capabilities: []string{"something-else-v1"}}
}

func TestReasoningApplyIdentityGates(t *testing.T) {
	capable, plain := reasoningApplyPeers()
	typed := reasoningApplyPayload{
		ID: "a1", ReasoningEffort: "ultra",
		SupportedReasoningEfforts: []string{"none", "ultra"},
	}

	t.Run("zero value is disabled identity", func(t *testing.T) {
		got := ReasoningApply{}.ApplyValue(typed, plain)
		again, ok := got.(reasoningApplyPayload)
		if !ok || again.ReasoningEffort != "ultra" {
			t.Fatalf("zero wrapper got %#v, want typed ultra untouched", got)
		}
		if (ReasoningApply{}).IsEnabled() {
			t.Fatal("zero ReasoningApply reports enabled")
		}
	})

	t.Run("explicit disabled ignores peer and payload", func(t *testing.T) {
		apply := NewReasoningApply(false)
		if got := apply.ApplyValue(typed, plain); !reflect.DeepEqual(got, typed) {
			t.Fatalf("disabled got %#v, want %#v", got, typed)
		}
		tree := map[string]any{"reasoningEffort": "ultra"}
		if got := apply.ApplyValue(tree, PeerContext{}); !reflect.DeepEqual(got, tree) {
			t.Fatalf("disabled tree got %#v, want untouched", got)
		}
	})

	t.Run("capable peer keeps typed identity", func(t *testing.T) {
		got := NewReasoningApply(true).ApplyValue(typed, capable)
		again, ok := got.(reasoningApplyPayload)
		if !ok || again.ReasoningEffort != "ultra" {
			t.Fatalf("capable got %#v, want typed ultra untouched", got)
		}
	})

	t.Run("legacy-only typed body keeps identity for plain peer", func(t *testing.T) {
		clean := reasoningApplyPayload{
			ID: "a1", ReasoningEffort: "high",
			SupportedReasoningEfforts: []string{"low", "high"},
		}
		got := NewReasoningApply(true).ApplyValue(clean, plain)
		again, ok := got.(reasoningApplyPayload)
		if !ok || again.ReasoningEffort != "high" {
			t.Fatalf("clean got %#v, want typed identity preserved", got)
		}
	})
}

func TestReasoningApplyPeerProjection(t *testing.T) {
	_, plain := reasoningApplyPeers()
	apply := NewReasoningApply(true)

	t.Run("typed body projects to legacy tree", func(t *testing.T) {
		body := reasoningApplyPayload{
			ID: "a1", ReasoningEffort: "ultra",
			SupportedReasoningEfforts: []string{"none", "minimal", "low", "ultra", "max"},
		}
		got := apply.ApplyValue(body, plain)
		record, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("plain got %T %#v, want decoded legacy tree", got, got)
		}
		if record["reasoningEffort"] != "max" || record["id"] != "a1" {
			t.Errorf("legacy record = %#v", record)
		}
		if want := []any{"low", "max"}; !reflect.DeepEqual(record["supportedReasoningEfforts"], want) {
			t.Errorf("supported = %#v, want %#v (mapped + deduped)", record["supportedReasoningEfforts"], want)
		}
	})

	t.Run("peer without claimed capabilities gets legacy form", func(t *testing.T) {
		got := apply.ApplyValue(map[string]any{"reasoningEffort": "minimal"}, PeerContext{})
		if !reflect.DeepEqual(got, map[string]any{"reasoningEffort": "low"}) {
			t.Fatalf("no-caps peer got %#v, want low", got)
		}
	})

	t.Run("idempotent over already projected body", func(t *testing.T) {
		once := apply.ApplyValue(reasoningApplyPayload{ID: "a1", ReasoningEffort: "none"}, plain)
		twice := apply.ApplyValue(once, plain)
		if !reflect.DeepEqual(twice, once) {
			t.Fatalf("reapplied %#v, want %#v unchanged", twice, once)
		}
	})
}

func TestReasoningApplyResultTypedNil(t *testing.T) {
	_, plain := reasoningApplyPeers()
	apply := NewReasoningApply(true)

	t.Run("nil and typed-nil bodies pass untouched", func(t *testing.T) {
		bodies := []struct {
			name string
			body any
		}{
			{name: "untyped nil", body: nil},
			{name: "typed nil pointer", body: (*reasoningApplyPayload)(nil)},
			{name: "typed nil slice", body: []reasoningApplyPayload(nil)},
			{name: "typed nil map", body: map[string]any(nil)},
		}
		for _, tt := range bodies {
			t.Run(tt.name, func(t *testing.T) {
				result := apply.ApplyResult(Result{Status: 200, Body: tt.body}, plain)
				if result.Status != 200 {
					t.Fatalf("status = %d, want 200 preserved", result.Status)
				}
				if !reflect.DeepEqual(result.Body, tt.body) {
					t.Fatalf("body = %#v, want the original %#v untouched", result.Body, tt.body)
				}
			})
		}
	})

	t.Run("non-nil pointer body projects", func(t *testing.T) {
		body := &reasoningApplyPayload{ID: "a1", ReasoningEffort: "ultra"}
		got := apply.ApplyResult(Result{Status: 201, Body: body}, plain)
		record, ok := got.Body.(map[string]any)
		if !ok || record["reasoningEffort"] != "max" || got.Status != 201 {
			t.Fatalf("got %+v, want 201 with legacy max tree", got)
		}
	})

	t.Run("error body and status untouched", func(t *testing.T) {
		errBody := map[string]any{"error": map[string]any{"code": "host_error", "message": "internal error"}}
		got := apply.ApplyResult(Result{Status: 500, Body: errBody}, plain)
		if got.Status != 500 || !reflect.DeepEqual(got.Body, errBody) {
			t.Fatalf("got %+v, want the 500 result unchanged", got)
		}
	})
}

func TestReasoningApplyDispatchGate(t *testing.T) {
	capable, plain := reasoningApplyPeers()
	typed := reasoningApplyPayload{ID: "a1", ReasoningEffort: "ultra"}

	t.Run("2xx plain peer projects", func(t *testing.T) {
		got := applyReasoningApplyResult(Result{Status: 200, Body: typed}, plain)
		record, ok := got.Body.(map[string]any)
		if !ok || record["reasoningEffort"] != "max" {
			t.Fatalf("2xx got %#v, want legacy max tree", got.Body)
		}
	})

	t.Run("non-2xx keeps typed identity", func(t *testing.T) {
		got := applyReasoningApplyResult(Result{Status: 404, Body: typed}, plain)
		again, ok := got.Body.(reasoningApplyPayload)
		if !ok || again.ReasoningEffort != "ultra" {
			t.Fatalf("404 got %#v, want untouched typed body", got.Body)
		}
	})

	t.Run("capable peer keeps typed identity on 2xx", func(t *testing.T) {
		got := applyReasoningApplyResult(Result{Status: 200, Body: typed}, capable)
		again, ok := got.Body.(reasoningApplyPayload)
		if !ok || again.ReasoningEffort != "ultra" {
			t.Fatalf("capable got %#v, want untouched typed body", got.Body)
		}
	})

	t.Run("typed-nil body on 2xx passes untouched", func(t *testing.T) {
		var body *reasoningApplyPayload
		got := applyReasoningApplyResult(Result{Status: 200, Body: body}, plain)
		again, ok := got.Body.(*reasoningApplyPayload)
		if !ok || again != nil {
			t.Fatalf("typed-nil got %#v, want the typed nil back", got.Body)
		}
	})
}

func TestReasoningApplyProjectEventMap(t *testing.T) {
	capable, plain := reasoningApplyPeers()

	// The method value must have the exact EmitMapForPeers
	// projector signature (remote/events.go).
	var project func(map[string]any, PeerContext) map[string]any = NewReasoningApply(true).ProjectEventMap

	roster := map[string]any{
		"type": "agents-changed",
		"agents": []any{
			map[string]any{"id": "a1", "reasoningEffort": "ultra", "supportedReasoningEfforts": []any{"none", "ultra"}},
		},
	}

	t.Run("plain peer gets legacy roster", func(t *testing.T) {
		got := project(roster, plain)
		agents, _ := got["agents"].([]any)
		if len(agents) != 1 {
			t.Fatalf("agents = %#v, want 1 entry", got["agents"])
		}
		agent, _ := agents[0].(map[string]any)
		if agent["reasoningEffort"] != "max" {
			t.Errorf("agent = %#v, want ultra collapsed to max", agent)
		}
		if want := []any{"low", "max"}; !reflect.DeepEqual(agent["supportedReasoningEfforts"], want) {
			t.Errorf("supported = %#v, want %#v", agent["supportedReasoningEfforts"], want)
		}
		// Input never mutated.
		orig, _ := roster["agents"].([]any)[0].(map[string]any)
		if orig["reasoningEffort"] != "ultra" {
			t.Errorf("input mutated: %#v", roster)
		}
	})

	t.Run("capable peer and disabled wrapper keep payload", func(t *testing.T) {
		if got := project(roster, capable); !reflect.DeepEqual(got, roster) {
			t.Errorf("capable got %#v, want untouched payload", got)
		}
		if got := NewReasoningApply(false).ProjectEventMap(roster, plain); !reflect.DeepEqual(got, roster) {
			t.Errorf("disabled got %#v, want untouched payload", got)
		}
	})

	t.Run("nil payload stays nil", func(t *testing.T) {
		if got := project(nil, plain); got != nil {
			t.Errorf("nil payload = %v, want nil", got)
		}
	})
}

func TestWithReasoningApplyAnnouncesOnlyEnabled(t *testing.T) {
	defState := func(router *Router) (announced, ensured bool) {
		for _, def := range router.defs {
			if def.Name == ContextPromptsReasoningEffortsCapability {
				return def.Announced, true
			}
		}
		return false, false
	}

	t.Run("disabled ensures the def without announcing", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		announced := router.WithReasoningApply(ReasoningApply{})
		if len(announced) != 0 {
			t.Fatalf("announced %v, want none while disabled", announced)
		}
		if flag, ensured := defState(router); !ensured || flag {
			t.Fatalf("def ensured=%v announced=%v, want ensured unannounced", ensured, flag)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("enabled announces reasoning-efforts-v1 idempotently", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		announced := router.WithReasoningApply(NewReasoningApply(true))
		if len(announced) != 1 || announced[0] != ContextPromptsReasoningEffortsCapability {
			t.Fatalf("announced %v, want [reasoning-efforts-v1]", announced)
		}
		if flag, ensured := defState(router); !ensured || !flag {
			t.Fatalf("def ensured=%v announced=%v, want ensured announced", ensured, flag)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		again := router.WithReasoningApply(NewReasoningApply(true))
		if len(again) != 1 {
			t.Fatalf("second attach announced %v, want 1", again)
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
	})

	t.Run("nil router announces nothing and does not panic", func(t *testing.T) {
		var router *Router
		if got := router.WithReasoningApply(NewReasoningApply(true)); got != nil {
			t.Fatalf("nil router announced %v, want nil", got)
		}
	})
}
