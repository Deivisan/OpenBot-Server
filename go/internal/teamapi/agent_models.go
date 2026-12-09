package teamapi

import (
	"context"
	"net/http"
	"regexp"
)

// Agent model catalog (GET /v1/agents/models).
//
// The Bun host answers agents.listModels() filtered by the protocol
// model-id regex, projected to AgentModelOption rows (route-agents.ts).
// The phone's picker (agent-model-picker-screen) filters options by
// `option.provider === agent.provider` and drops providers it does
// not know client-side, so rows must carry the descriptor provider
// the agents use ("opencode" for this host's ACP agent) with the
// full ACP model id ("opencode-go/muse-ember-1.1-free") as `id` —
// that id round-trips into PATCH /v1/agents/{id} {model} verbatim
// and into the ACP SetModel config option the turns driver applies.
//
// The route is baseline (no capability owns it, like GET /v1/agents):
// without an attached catalog function it does not exist and the
// /v1/agents/{id} pattern would capture "models" as an agent id —
// the exact failure the phone hit (404 agent_not_found, picker never
// opened). With the producer attached, a catalog failure or an empty
// catalog answers an honest empty list, never a fabricated row.

// AgentModelOption is one GET /v1/agents/models row
// (ipc-agent-identity AgentModelOption wire projection: both codecs
// project to exactly provider/id/name/description/
// defaultReasoningEffort/supportedReasoningEfforts).
type AgentModelOption struct {
	Provider                  string   `json:"provider"`
	ID                        string   `json:"id"`
	Name                      string   `json:"name"`
	Description               string   `json:"description"`
	DefaultReasoningEffort    string   `json:"defaultReasoningEffort"`
	SupportedReasoningEfforts []string `json:"supportedReasoningEfforts"`
}

// AgentModelsFunc is the model catalog seam behind
// GET /v1/agents/models (Bun agents.listModels()). The daemon backs
// it with the ACP agent's session model list. A nil func leaves the
// route unregistered.
type AgentModelsFunc func(ctx context.Context) ([]AgentModelOption, error)

// agentModelEfforts is the client reasoning-effort set both codecs
// accept for an option (low..max); the Go host's wider internal set
// (none/minimal/ultra) must not leak onto this wire.
var agentModelEfforts = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// agentModelEffortOrder is the canonical supportedReasoningEfforts.
var agentModelEffortOrder = []string{"low", "medium", "high", "xhigh", "max"}

// WithAgentModels attaches GET /v1/agents/models backed by fn. Call
// once at startup; a nil fn attaches nothing.
func (r *Router) WithAgentModels(fn AgentModelsFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, Route{
		Method:  "GET",
		Pattern: "/v1/agents/models",
		Handler: agentModels(fn),
	})
}

func agentModels(fn AgentModelsFunc) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		options, err := fn(ctx)
		if err != nil {
			// Honest empty: the picker shows "no models" instead of
			// a fabricated catalog; the failure is the caller's to
			// surface (daemon logs catalog errors at attach/use).
			return Result{Status: http.StatusOK, Body: []AgentModelOption{}}, nil
		}
		return Result{Status: http.StatusOK, Body: sanitizeAgentModelOptions(options)}, nil
	}
}

// agentModelProviderPattern is the client open-provider shape
// (^[a-z][a-z0-9-]{0,63}$): the phone validates EVERY catalog row
// with isClientAgentModelOption and one bad provider fails the
// whole list, so anything else falls back to "opencode".
var agentModelProviderPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// sanitizeAgentModelOptions projects catalog rows onto the wire the
// client validators accept: V6-shaped bounded id, known provider,
// non-empty name, bounded description, client reasoning efforts with
// the default among the supported. Rows that cannot be made valid
// are dropped, never repaired into a different model. The result is
// never nil ([] on the wire).
func sanitizeAgentModelOptions(options []AgentModelOption) []AgentModelOption {
	out := make([]AgentModelOption, 0, len(options))
	for _, option := range options {
		if !IsValidUsageModel(option.ID) {
			continue
		}
		provider := option.Provider
		if !agentModelProviderPattern.MatchString(provider) {
			provider = "opencode"
		}
		name := option.Name
		if name == "" {
			name = option.ID
		}
		if utf16Len(name) > 160 {
			continue
		}
		description := option.Description
		if utf16Len(description) > 2000 {
			description = ""
		}
		supported := make([]string, 0, len(agentModelEffortOrder))
		seen := map[string]bool{}
		for _, effort := range option.SupportedReasoningEfforts {
			if agentModelEfforts[effort] && !seen[effort] {
				seen[effort] = true
				supported = append(supported, effort)
			}
		}
		def := option.DefaultReasoningEffort
		if !agentModelEfforts[def] {
			def = "medium"
		}
		if !seen[def] {
			supported = append(supported, def)
			seen[def] = true
		}
		if len(supported) == 0 {
			supported = append(supported, agentModelEffortOrder...)
		}
		out = append(out, AgentModelOption{
			Provider:                  provider,
			ID:                        option.ID,
			Name:                      name,
			Description:               description,
			DefaultReasoningEffort:    def,
			SupportedReasoningEfforts: supported,
		})
	}
	return out
}
