package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// Agent turn retry (agent-turn-retry-v1): POST
// /v1/agents/{id}/retry-turn {turnId} and POST
// /v1/agents/{id}/retry-turn/model {turnId, model} -> 204. Semantics
// mirror the Bun route (route-agent-queue.ts) and service
// (AgentService.#retryTurn):
//
//   - The agent must exist (requireListedAgent; unknown or hidden
//     answers 404 agent_not_found — the dispatcher refuses hidden
//     path ids before the handler, and the handler re-checks).
//   - The /model form's model must be a valid AgentModelChoice
//     (isAgentModelChoice), else 400. The provider must be one of the
//     contract's AGENT_PROVIDERS, the model the codec pattern, and
//     providerAccountId, when present, default|a<16 hex>.
//   - The driver then re-runs the failed turn: with a model override
//     it first validates the choice against the available models and
//     applies it to the agent (reasoning effort preserved when
//     supported); a turn with no failed delivery to requeue is an
//     honest refusal, never a fresh message.
//
// The Go turn driver (internal/turns) has no failed-turn requeue
// today, so the route forwards to the narrow TurnRetryDriver seam
// below. Announce policy (route + producer + test): the capability
// is announced only when a driver is attached. With a nil driver the
// routes still decode and validate exactly like the Bun route and
// then answer an honest 400 unsupported — they never fabricate a
// retry. Coordinator wiring: attach the driver once
// internal/turns grows RetryTurn (requeue the failed delivery, Bun
// #turn.requeueFailedTurn parity); see the lane report.

// TurnRetryCapability is the agent-turn-retry-v1 capability name.
const TurnRetryCapability = "agent-turn-retry-v1"

// ErrRetryUnavailable marks a retry with no failed turn to re-run
// (Bun error.agent.retryUnavailable).
var ErrRetryUnavailable = &Error{Code: "retry_unavailable", Message: "turn retry unavailable", Status: 409}

// ErrRetryModelUnavailable marks a retry model the driver does not
// offer for the agent (Bun error.agent.retryModelUnavailable).
var ErrRetryModelUnavailable = &Error{Code: "retry_model_unavailable", Message: "retry model unavailable", Status: 409}

// RetryModelChoice is one validated retry model override
// (AgentModelChoice in the contracts): {provider, model,
// providerAccountId?}. A nil ProviderAccountID means the choice
// carries no account (the driver keeps the agent's own).
type RetryModelChoice struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`
	ProviderAccountID *string `json:"providerAccountId,omitempty"`
}

// TurnRetryDriver is the seam the retry routes forward to. The
// internal/turns driver does not implement it yet; the coordinator
// attaches an adapter once it requeues failed turns. Implementations
// return ErrRetryUnavailable / ErrRetryModelUnavailable for the
// honest refusals; any other error answers 500.
type TurnRetryDriver interface {
	RetryTurn(ctx context.Context, agentID, turnID string, model *RetryModelChoice) error
}

// agentTurnRetryProviders is the contract's AGENT_PROVIDERS list
// (agent-providers.ts at the fork pin): isAgentModelChoice admits
// only these providers, not open provider ids.
var agentTurnRetryProviders = map[string]bool{
	"codex": true, "claude": true, "grok": true, "opencode": true,
	"antigravity": true, "cursor": true, "cline": true, "pi": true,
	"muse": true, "inception": true, "deepseek": true, "openrouter": true,
	"hermes": true, "acp": true, "kimi": true, "devin": true,
	"copilot": true, "mistral": true,
}

// WithTurnRetry attaches the two retry-turn routes. store answers
// agent existence (requireListedAgent); driver may be nil, in which
// case the routes decode/validate and answer an honest 400 without
// announcing the capability. With a driver it announces
// agent-turn-retry-v1 and returns it. Call it once at startup.
func (r *Router) WithTurnRetry(store Store, driver TurnRetryDriver) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == TurnRetryCapability {
			if def.Announced {
				return []string{TurnRetryCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn", Capability: TurnRetryCapability, Handler: retryTurn(store, driver, false)},
		Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn/model", Capability: TurnRetryCapability, Handler: retryTurn(store, driver, true)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name: TurnRetryCapability,
		Routes: []RouteRef{
			{Method: "POST", Path: "/v1/agents/{id}/retry-turn"},
			{Method: "POST", Path: "/v1/agents/{id}/retry-turn/model"},
		},
		Announced: driver != nil,
	})
	if driver != nil {
		return []string{TurnRetryCapability}
	}
	return nil
}

// retryTurn serves POST /v1/agents/{id}/retry-turn[ /model]. The
// plain form ignores any model key (Bun reads the model only on the
// /model action); the /model form requires a valid choice.
func retryTurn(store Store, driver TurnRetryDriver, withModel bool) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if agentID == "" || utf16Len(agentID) > 128 {
			return Result{}, errInvalid("invalid agentId")
		}
		raw, err := decodeConvBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		// requireListedAgent: the agent must be known (the
		// dispatcher already refused a hidden path id).
		if store != nil {
			if _, found, err := store.Agent(ctx, agentID); err != nil {
				return Result{}, err
			} else if !found {
				return Result{}, ErrAgentNotFound
			}
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		var model *RetryModelChoice
		if withModel {
			choice, err := decodeRetryModel(raw["model"])
			if err != nil {
				return Result{}, err
			}
			model = choice
		}
		turnID, err := decodeConvIdentifier(raw["turnId"], "turnId")
		if err != nil {
			return Result{}, err
		}
		if driver == nil {
			return Result{}, errUnsupported("This server cannot retry a turn. Update OpenBot on the server.")
		}
		if err := driver.RetryTurn(ctx, agentID, turnID, model); err != nil {
			if rpcErr, ok := err.(*Error); ok {
				return Result{}, rpcErr
			}
			return Result{}, &Error{Code: "host_error", Message: err.Error(), Status: 500}
		}
		return Result{Status: http.StatusNoContent}, nil
	}
}

// decodeRetryModel validates one AgentModelChoice value
// (isAgentModelChoice): provider in AGENT_PROVIDERS, model matching
// the codec pattern (1-160 UTF-16 units, alphanumeric first char),
// and providerAccountId, when present, default|a<16 lowercase hex>.
// Extra keys are ignored (the contract decoder rebuilds the choice
// from those three fields).
func decodeRetryModel(raw json.RawMessage) (*RetryModelChoice, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errInvalid("invalid retry model")
	}
	var provider string
	if err := json.Unmarshal(fields["provider"], &provider); err != nil || !agentTurnRetryProviders[provider] {
		return nil, errInvalid("invalid retry model")
	}
	var model string
	if err := json.Unmarshal(fields["model"], &model); err != nil || !IsValidUsageModel(model) {
		return nil, errInvalid("invalid retry model")
	}
	choice := &RetryModelChoice{Provider: provider, Model: model}
	if encoded, ok := fields["providerAccountId"]; ok {
		var account string
		if err := json.Unmarshal(encoded, &account); err != nil || !IsValidProviderAccountID(account) {
			return nil, errInvalid("invalid retry model")
		}
		choice.ProviderAccountID = &account
	}
	return choice, nil
}
