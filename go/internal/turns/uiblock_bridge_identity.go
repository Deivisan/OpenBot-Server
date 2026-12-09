package turns

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// Thread/turn identity for MCP-originated ui-block tool calls
// (lane uiblock_bridge, closing C3b of
// docs/lanes/uiblock_transport.md).
//
// The structural blocker, restated: mcp.UiBlockTransportHold.Tool
// blocks inside the bridge tool call, whose context today
// carries only the calling agent id (mcp.AgentIDFromContext —
// the per-turn token resolves agent-only in mcp_identity.go).
// The Surface hook must hand the producer
// (agentID, threadID, turnID) to derive+persist the card, and
// the persistent sink DROPS threadless blocks
// ("ui-block persist without thread") — announcing the facets
// without this binding would advertise cards that never
// persist and whose answers go nowhere.
//
// What this file provides (all new, no shared-file edits):
//
//   - UiBlockTurnBinding: the (agent, thread, turn) triple the
//     producer needs, plus context plumbing
//     (WithUiBlockTurnBinding / UiBlockTurnBindingFromContext)
//     for callers that already hold a turn context.
//   - UiBlockBindingRegistry: the host-side map from a live
//     turn to its binding, in two keyings the coordinator can
//     use without touching mcp_identity.go:
//     token-keyed (BindToken — the daemon hook that mints the
//     per-turn bridge token via Server.ServersForAgent also
//     registers the binding under the token's SHA-256; the
//     token itself is never stored) and agent-keyed
//     (BindAgent — for the applyMCPIdentity call sites, which
//     know agent+thread+turn but not the token).
//   - UiBlockBridgeSurfaceHookForTool: the factory for the
//     mcp.UiBlockTransportToolDef.Surface field. It resolves
//     the binding for one bridge call — context binding first,
//     then the registry by agent id, ONLY when exactly one
//     live binding exists for that agent (two concurrent turns
//     of one agent make the agent-keyed answer ambiguous and
//     the hook refuses rather than persist into the wrong
//     thread) — marshals the tool arguments into the
//     producer observation, and surfaces any producer refusal
//     as an error so the bridge tool call fails visibly
//     instead of holding forever for a card that never showed.
//
// The preferred coordinator wiring (token-keyed, unambiguous
// under concurrency) needs one daemon line in its custom
// identity hook plus ctx injection in the bridge handler; the
// agent-keyed path needs only the applyMCPIdentity call-site
// lines (turns.go beginTurn, thread_files.go, welcome_naming.go
// all have agentID+threadID+turnID in scope). Both line sets
// are in docs/lanes/uiblock_bridge.md. Until either lands, the
// host must not register the bridge ui tools and must not
// announce the facets — this file alone changes no behavior.

// ErrUiBlockBridgeBindingInvalid: a binding with an empty
// agent, thread or turn id can never derive a card (the sink
// drops threadless blocks), so registration refuses it.
var ErrUiBlockBridgeBindingInvalid = errors.New("turns: ui-block bridge binding needs agent, thread and turn ids")

// ErrUiBlockBridgeNoBinding: no live binding resolves for the
// call (anonymous bridge caller, revoked token, or a turn that
// never bound). The Surface hook refuses the tool call.
var ErrUiBlockBridgeNoBinding = errors.New("turns: ui-block bridge: no live turn binding for call")

// ErrUiBlockBridgeAmbiguousBinding: more than one live
// agent-keyed binding exists for the calling agent, so the
// agent-keyed resolution cannot know which thread/turn owns
// this call. Fail closed; the token-keyed path is unambiguous.
var ErrUiBlockBridgeAmbiguousBinding = errors.New("turns: ui-block bridge: multiple live turn bindings for agent")

// UiBlockTurnBinding is the (agent, thread, turn) triple one
// MCP-originated ui-block tool call derives under. Ids are
// host-known values only — never agent-supplied.
type UiBlockTurnBinding struct {
	AgentID  string
	ThreadID string
	TurnID   string
}

// Valid reports whether all three ids are present.
func (b UiBlockTurnBinding) Valid() bool {
	return b.AgentID != "" && b.ThreadID != "" && b.TurnID != ""
}

// uiBlockTurnBindingContextKey is the unexported context key
// for UiBlockTurnBinding (mcp_identity.go precedent: another
// package cannot forge or collide with the value).
type uiBlockTurnBindingContextKey struct{}

// WithUiBlockTurnBinding returns ctx carrying binding. An
// invalid binding or a nil ctx is a no-op (it never clears a
// binding already present). The bridge cannot call this today
// (its handler injects agent identity only); it serves direct
// Tool.Call invocations and the coordinator's future handler
// line.
func WithUiBlockTurnBinding(ctx context.Context, binding UiBlockTurnBinding) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !binding.Valid() {
		return ctx
	}
	return context.WithValue(ctx, uiBlockTurnBindingContextKey{}, binding)
}

// UiBlockTurnBindingFromContext returns the binding carried by
// ctx, or the zero binding and false when none was injected.
func UiBlockTurnBindingFromContext(ctx context.Context) (UiBlockTurnBinding, bool) {
	if ctx == nil {
		return UiBlockTurnBinding{}, false
	}
	binding, ok := ctx.Value(uiBlockTurnBindingContextKey{}).(UiBlockTurnBinding)
	return binding, ok && binding.Valid()
}

// UiBlockBindingRegistry is the host-side live-turn binding
// map. Safe for concurrent use; spawns no goroutine (revoke is
// explicit, riding the existing turn-cancel paths). Tokens are
// stored only as SHA-256 digests (the mcp.IdentityRegistry
// precedent) — the map never holds a usable credential.
type UiBlockBindingRegistry struct {
	mu      sync.RWMutex
	byToken map[[32]byte]UiBlockTurnBinding
	byAgent map[string]map[string]UiBlockTurnBinding // agentID -> turnID -> binding
}

// NewUiBlockBindingRegistry builds an empty registry.
func NewUiBlockBindingRegistry() *UiBlockBindingRegistry {
	return &UiBlockBindingRegistry{
		byToken: map[[32]byte]UiBlockTurnBinding{},
		byAgent: map[string]map[string]UiBlockTurnBinding{},
	}
}

// BindToken registers binding under a live per-turn bridge
// token (the coordinator's custom identity hook calls it with
// the token ServersForAgent just minted). Empty token or an
// invalid binding is ErrUiBlockBridgeBindingInvalid.
func (r *UiBlockBindingRegistry) BindToken(token string, binding UiBlockTurnBinding) error {
	if r == nil || token == "" || !binding.Valid() {
		return ErrUiBlockBridgeBindingInvalid
	}
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byToken[key] = binding
	return nil
}

// ResolveToken returns the binding a token was bound under, or
// false for an unknown/revoked/empty token.
func (r *UiBlockBindingRegistry) ResolveToken(token string) (UiBlockTurnBinding, bool) {
	if r == nil || token == "" {
		return UiBlockTurnBinding{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	binding, ok := r.byToken[sha256.Sum256([]byte(token))]
	return binding, ok
}

// RevokeToken forgets one token binding (turn end). Unknown or
// empty tokens are a no-op.
func (r *UiBlockBindingRegistry) RevokeToken(token string) {
	if r == nil || token == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byToken, sha256.Sum256([]byte(token)))
}

// BindAgent registers binding in the agent-keyed map and
// returns the revoke to run at turn end (idempotent). An
// invalid binding registers nothing and returns a no-op
// revoke.
func (r *UiBlockBindingRegistry) BindAgent(binding UiBlockTurnBinding) func() {
	if r == nil || !binding.Valid() {
		return func() {}
	}
	r.mu.Lock()
	turns := r.byAgent[binding.AgentID]
	if turns == nil {
		turns = map[string]UiBlockTurnBinding{}
		r.byAgent[binding.AgentID] = turns
	}
	turns[binding.TurnID] = binding
	r.mu.Unlock()
	return func() { r.RevokeAgent(binding.AgentID, binding.TurnID) }
}

// RevokeAgent forgets one agent-keyed binding.
func (r *UiBlockBindingRegistry) RevokeAgent(agentID, turnID string) {
	if r == nil || agentID == "" || turnID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if turns := r.byAgent[agentID]; turns != nil {
		delete(turns, turnID)
		if len(turns) == 0 {
			delete(r.byAgent, agentID)
		}
	}
}

// ResolveForAgent returns the agent's sole live binding.
// Zero bindings → ErrUiBlockBridgeNoBinding; more than one →
// ErrUiBlockBridgeAmbiguousBinding (fail closed: persisting
// into the wrong thread is worse than refusing the call).
func (r *UiBlockBindingRegistry) ResolveForAgent(agentID string) (UiBlockTurnBinding, error) {
	if r == nil || agentID == "" {
		return UiBlockTurnBinding{}, ErrUiBlockBridgeNoBinding
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	turns := r.byAgent[agentID]
	switch len(turns) {
	case 0:
		return UiBlockTurnBinding{}, ErrUiBlockBridgeNoBinding
	case 1:
		for _, binding := range turns {
			return binding, nil
		}
	}
	return UiBlockTurnBinding{}, fmt.Errorf("%w: agent %s", ErrUiBlockBridgeAmbiguousBinding, agentID)
}

// ResolveForContext resolves the binding for one bridge call:
// the context binding when present (and consistent with the
// agent the bridge resolved, when both are known), else the
// agent-keyed registry entry via resolveAgent (the daemon
// passes mcp.AgentIDFromContext).
func (r *UiBlockBindingRegistry) ResolveForContext(ctx context.Context, resolveAgent func(context.Context) string) (UiBlockTurnBinding, error) {
	agentID := ""
	if resolveAgent != nil {
		agentID = resolveAgent(ctx)
	}
	if binding, ok := UiBlockTurnBindingFromContext(ctx); ok {
		if agentID == "" || binding.AgentID == agentID {
			return binding, nil
		}
		return UiBlockTurnBinding{}, fmt.Errorf("%w: context agent %s != binding agent %s", ErrUiBlockBridgeNoBinding, agentID, binding.AgentID)
	}
	if agentID == "" {
		return UiBlockTurnBinding{}, ErrUiBlockBridgeNoBinding
	}
	return r.ResolveForAgent(agentID)
}

// Len reports live bindings (token-keyed plus agent-keyed;
// tests and diagnostics).
func (r *UiBlockBindingRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := len(r.byToken)
	for _, turns := range r.byAgent {
		n += len(turns)
	}
	return n
}

// RevokeAll forgets every live binding (daemon shutdown, next
// to the bridge token sweep).
func (r *UiBlockBindingRegistry) RevokeAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byToken = map[[32]byte]UiBlockTurnBinding{}
	r.byAgent = map[string]map[string]UiBlockTurnBinding{}
}

// uiBlockBindingRegistryStates is the per-driver registry
// slot (the uiBlockAFacetStates precedent, kept out of the
// Driver struct in turns.go), so the begin* call sites can
// bind without a Driver field — the coordinator lines are in
// docs/lanes/uiblock_bridge.md.
var uiBlockBindingRegistryStates sync.Map // *Driver -> *UiBlockBindingRegistry

// AttachUiBlockBindingRegistry registers the registry the
// begin* turn copies bind into (via applyUiBlockBinding). A
// nil registry detaches (Surface then refuses MCP-originated
// ui calls honestly). Call once at startup, before any turn.
func (d *Driver) AttachUiBlockBindingRegistry(registry *UiBlockBindingRegistry) {
	if d == nil {
		return
	}
	if registry == nil {
		uiBlockBindingRegistryStates.Delete(d)
		return
	}
	uiBlockBindingRegistryStates.Store(d, registry)
}

// uiBlockBindingRegistryNow returns the attached registry, if
// any.
func (d *Driver) uiBlockBindingRegistryNow() *UiBlockBindingRegistry {
	if d == nil {
		return nil
	}
	if existing, ok := uiBlockBindingRegistryStates.Load(d); ok {
		if registry, okRegistry := existing.(*UiBlockBindingRegistry); okRegistry {
			return registry
		}
	}
	return nil
}

// applyUiBlockBinding binds one live turn into the attached
// registry and returns the revoke to ride the turn's existing
// cancel path (the applyMCPIdentity precedent in
// mcp_identity_turns.go). No registry or an invalid binding
// returns nil — the turn runs unchanged and MCP-originated ui
// calls for it refuse at Surface time. The coordinator wraps
// this beside applyMCPIdentity at turns.go beginTurn,
// thread_files.go and welcome_naming.go (all have
// agentID+threadID+turnID in scope); askThreadTitleACP has no
// thread/turn and binds nothing, correctly.
func (d *Driver) applyUiBlockBinding(agentID, threadID, turnID string) func() {
	registry := d.uiBlockBindingRegistryNow()
	if registry == nil {
		return nil
	}
	binding := UiBlockTurnBinding{AgentID: agentID, ThreadID: threadID, TurnID: turnID}
	if !binding.Valid() {
		return nil
	}
	return registry.BindAgent(binding)
}

// UiBlockBridgeSurfaceHookForTool builds the Surface hook for
// one bridge ui tool (mcp.UiBlockTransportToolDef.Surface): it
// resolves the call's binding and derives the card through
// producer.ObserveToolCall with ToolCallID = requestID (the id
// the hold registered, the id the app answers). A producer
// refusal (outcome.Block == nil) becomes an error carrying the
// refusal text, so the hold settles cancelled and the agent
// reads the refusal instead of hanging on a card that never
// showed (the Bun openBotToolFailure shape).
//
// resolveAgent is the bridge's agent resolver
// (mcp.AgentIDFromContext in daemon wiring — injected here so
// turns need not import mcp for identity). A nil producer or
// registry refuses every call honestly.
func UiBlockBridgeSurfaceHookForTool(toolName string, producer UiBlockAProducer, registry *UiBlockBindingRegistry, resolveAgent func(context.Context) string) func(ctx context.Context, requestID string, args map[string]any) error {
	return func(ctx context.Context, requestID string, args map[string]any) error {
		if ctx == nil {
			ctx = context.Background()
		}
		if producer == nil {
			return errors.New("turns: ui-block bridge: no producer wired")
		}
		if strings.TrimSpace(toolName) == "" {
			return errors.New("turns: ui-block bridge: tool name is empty")
		}
		if strings.TrimSpace(requestID) == "" {
			return fmt.Errorf("%w: empty request id", ErrUiBlockBridgeNoBinding)
		}
		binding, err := registry.ResolveForContext(ctx, resolveAgent)
		if err != nil {
			return err
		}
		if args == nil {
			args = map[string]any{}
		}
		// RawInput takes the decoded argument object directly
		// (the ToolCallObservation contract); Status/UpdateKind
		// mark the initial call, the only update kind that
		// derives (a bridge tool call is exactly that).
		outcome := producer.ObserveToolCall(ctx, binding.AgentID, binding.ThreadID, binding.TurnID, ToolCallObservation{
			ToolCallID: requestID,
			Name:       toolName,
			Status:     "pending",
			UpdateKind: "tool_call",
			RawInput:   args,
		})
		if outcome.Block == nil {
			refusal := outcome.Refusal
			if refusal == "" {
				refusal = "the ui block was refused"
			}
			return fmt.Errorf("turns: ui-block bridge: %s refused: %s", toolName, refusal)
		}
		return nil
	}
}
