package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// TestAgentModelsRoute pins GET /v1/agents/models (Bun route-agents.ts
// agents.listModels()): the exact static route must win over
// GET /v1/agents/{id} — capturing "models" as an agent id answered
// 404 agent_not_found on device and the phone's model picker never
// opened. Rows sanitize onto the client wire (provider/id/name/
// description/defaultReasoningEffort/supportedReasoningEfforts);
// catalog failures answer an honest empty list.
func TestAgentModelsRoute(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","provider":"opencode","model":"opencode/muse-ember-1.1-free"}`)
	router := NewRouter(store, "test")
	router.WithAgentModels(func(ctx context.Context) ([]AgentModelOption, error) {
		return []AgentModelOption{
			{Provider: "opencode", ID: "opencode-go/muse-ember-1.1-free", Name: "Muse Ember 1.1 Free"},
			{Provider: "", ID: "bad id with spaces", Name: "Broken"},
			{Provider: "opencode", ID: "opencode-go/deepseek-v4.1-flash", Name: ""},
		}, nil
	})

	res := dispatch(t, router, "GET", "/v1/agents/models", "")
	if res.Status != 200 {
		t.Fatalf("agent-models: status %d body %v, want 200", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var options []AgentModelOption
	if err := json.Unmarshal(raw, &options); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	if len(options) != 2 {
		t.Fatalf("options = %s, want the 2 valid rows (bad id dropped)", raw)
	}
	first := options[0]
	if first.Provider != "opencode" || first.ID != "opencode-go/muse-ember-1.1-free" ||
		first.Name != "Muse Ember 1.1 Free" || first.DefaultReasoningEffort != "medium" ||
		len(first.SupportedReasoningEfforts) == 0 {
		t.Fatalf("first option = %+v, want sanitized opencode-go ember row", first)
	}
	if options[1].Name != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("second option name = %q, want id fallback", options[1].Name)
	}

	// The parameterized route still serves real agent ids.
	res = dispatch(t, router, "GET", "/v1/agents/a1", "")
	if res.Status != 200 {
		t.Fatalf("readAgent a1: status %d body %v, want 200", res.Status, res.Body)
	}
}

// TestAgentModelsCatalogFailure: producer error and empty catalog
// both answer an honest [] (never null, never a 404 via {id}).
func TestAgentModelsCatalogFailure(t *testing.T) {
	for name, fn := range map[string]AgentModelsFunc{
		"error": func(ctx context.Context) ([]AgentModelOption, error) {
			return nil, errors.New("acp unavailable")
		},
		"empty": func(ctx context.Context) ([]AgentModelOption, error) {
			return nil, nil
		},
	} {
		router := NewRouter(newFakeStore(), "test")
		router.WithAgentModels(fn)
		res := dispatch(t, router, "GET", "/v1/agents/models", "")
		if res.Status != 200 {
			t.Fatalf("%s: status %d body %v, want 200", name, res.Status, res.Body)
		}
		raw, _ := json.Marshal(res.Body)
		if string(raw) != "[]" {
			t.Fatalf("%s: body = %s, want []", name, raw)
		}
	}
}

// TestPatchAgentModel: PATCH /v1/agents/{id} persists the picker's
// choice ({model, reasoningEffort}) and answers the updated bot;
// invalid values and unknown agents are honest errors.
func TestPatchAgentModel(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","provider":"opencode","model":"opencode/muse-ember-1.1-free"}`)
	router := NewRouter(store, "test")

	res := dispatch(t, router, "PATCH", "/v1/agents/a1",
		`{"model":"opencode-go/muse-ember-1.1-free","reasoningEffort":"high"}`)
	if res.Status != 200 {
		t.Fatalf("patch model: status %d body %v, want 200", res.Status, res.Body)
	}
	var bot struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	}
	encoded, _ := json.Marshal(res.Body)
	if err := json.Unmarshal(encoded, &bot); err != nil {
		t.Fatalf("decode patch body %s: %v", encoded, err)
	}
	if bot.Model != "opencode-go/muse-ember-1.1-free" || bot.ReasoningEffort != "high" {
		t.Fatalf("patched bot = %+v, want opencode-go ember + high", bot)
	}

	for name, tc := range map[string]struct {
		path, body string
		want       int
	}{
		"unknown agent":  {"/v1/agents/ghost", `{"model":"opencode-go/muse-ember-1.1-free"}`, 404},
		"invalid model":  {"/v1/agents/a1", `{"model":"bad model"}`, 400},
		"unknown key":    {"/v1/agents/a1", `{"model":"opencode-go/muse-ember-1.1-free","bogus":1}`, 400},
		"invalid effort": {"/v1/agents/a1", `{"reasoningEffort":"turbo"}`, 400},
	} {
		res := dispatch(t, router, "PATCH", tc.path, tc.body)
		if res.Status != tc.want {
			t.Errorf("%s: status %d body %v, want %d", name, res.Status, res.Body, tc.want)
		}
	}
}
