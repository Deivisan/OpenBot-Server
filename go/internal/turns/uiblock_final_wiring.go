package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Final wiring for the ui-block bridge (lane uiblock_final):
// the last mile of docs/lanes/uiblock_bridge.md (K4/K5/K7/K8)
// and uiblock_wire.md, delivered without editing shared files.
//
// uiblock_wire built the objects (hold, binding registry,
// consumers A/B, facet producer, six bridge tools) behind
// NewUiBlockDaemonWiring + (*UiBlockWiring).Attach/Close. What
// it deliberately left to the coordinator, this file closes:
//
//   - K8 (vault saver): the daemon assigns d.vault AFTER the
//     wiring point, so a static saver snapshot is impossible.
//     UiBlockFinalDeps.VaultProvider resolves the vault lazily
//     at answer time (a closure over the daemon's field) and
//     adapts it through the existing NewVaultUiBlockASaver;
//     Vault (static) and an explicit VaultSaver are the other
//     sources, in that precedence. No vault = the saver refuses
//     honestly and the pending stays (consumer A's own gate).
//     VaultRdiness derives the same way when unset.
//   - K7 (token-keyed binding): ApplyUiBlockFinalIdentity mints
//     the per-turn bridge token itself (ServersForAgent — the
//     emission the plain identity hook hides), binds it in the
//     ui-block registry alongside the agent-keyed entry, and
//     returns one combined revoke. The final Surface hook then
//     resolves token-first (mcp.UiBlockTokenFromContext, see
//     mcp/uiblock_final_token.go), falling back to the
//     context binding and finally the unique agent-keyed entry
//     — so concurrent turns of one agent stay unambiguous on
//     the token path and fail closed on the agent path.
//   - K4 (respond route, turns side): RespondUiBlockFinalPrompt
//     is the Driver method the coordinator inserts at the top
//     of RespondToPrompt; RespondLegacy/RespondWithInfo on the
//     wiring expose the same bridge for direct callers. The
//     responder-info route (K5) lives in teamapi
//     (UiBlockFinalRespondPrompt); this file only proves the
//     Driver satisfies teamapi.UiBlockPromptBridge.
//   - Announce gate: Attach announces the five facets only
//     with the whole chain live — hold open, consumers A+B,
//     producer, registry installed on the driver, final slot
//     installed, and all six tools registered on the bridge.
//     Ready names every missing piece for the daemon log.
//
// Coordinator lines are in docs/lanes/uiblock_final.md. Until
// they land the host announces nothing and MCP-originated ui
// calls refuse at Surface (no binding), exactly as before.

// UiBlockFinalWiringDeps are the final constructor's injected
// seams. Driver and Store mirror UiBlockDaemonWiringDeps; the
// vault source is the addition (precedence: VaultSaver, then
// VaultProvider, then Vault).
type UiBlockFinalWiringDeps struct {
	// Driver is the turns driver everything attaches to.
	// Nil yields an inert wiring (hold + registry exist,
	// tools refuse at Surface, nothing announces).
	Driver *Driver
	// Store backs persist + freeze writes (may be nil).
	Store UiBlockDaemonStore
	// VaultSaver is consumer A's respond-and-save seam when
	// the caller already built one. Wins over the vault
	// sources below.
	VaultSaver UiBlockAVaultSaver
	// VaultProvider resolves the live vault at answer time
	// (the daemon's late-assigned field, K8). A nil result
	// fails the save honestly, pending stays.
	VaultProvider func() *vault.Vault
	// Vault is a static vault snapshot (tests, or a daemon
	// order that assigns the vault before wiring).
	Vault *vault.Vault
	// VaultReady gates vault derivation. Nil derives: true
	// with an explicit saver or a static vault, the
	// provider's non-nil check with a provider, otherwise
	// the producer's own default.
	VaultReady func() bool
	// HoldTimeout bounds one bridge tool call's wait
	// (<= 0 = caller context governs).
	HoldTimeout time.Duration
	// Now and NewID ride the producer options.
	Now   func() time.Time
	NewID func() string
	// Logf receives diagnostics, never secrets (no token,
	// vault entry, or answer is ever formatted into it).
	Logf func(format string, args ...any)
}

// uiBlockFinalWiringStates is the per-driver final-wiring slot
// (the uiBlockDaemonWiringStates precedent, kept out of the
// Driver struct in turns.go).
var uiBlockFinalWiringStates sync.Map // *Driver -> *UiBlockFinalWiring

// Compile-time proof the coordinator's K5 line type-checks:
// the Driver is the prompt bridge the pending route asserts.
var _ teamapi.UiBlockPromptBridge = (*Driver)(nil)

// UiBlockFinalWiring is the built final bridge: the wire-lane
// objects plus token-aware tools, the identity/binding verbs
// for the turn copies, the respond bridge, and publish /
// shutdown. Safe for concurrent use; Attach is retryable and
// announces once, Close is idempotent.
type UiBlockFinalWiring struct {
	// Driver/Hold/Registry/ConsumerA/ConsumerB/Producer
	// mirror the inner UiBlockWiring's objects (the same
	// pointers the inner wiring built and attached).
	Driver    *Driver
	Hold      *mcp.UiBlockTransportHold
	Registry  *UiBlockBindingRegistry
	ConsumerA *UiBlockAFacetConsumer
	ConsumerB *UiBlockAnswerConsumer
	Producer  *UiBlockProducer

	inner      *UiBlockWiring
	vaultSaver UiBlockAVaultSaver
	tools      []mcp.Tool

	mu          sync.Mutex // guards closed/bridge/bridgeAdded/announced
	closed      bool
	bridge      *mcp.Server
	bridgeAdded []string
	announced   []string
}

// NewUiBlockFinalWiring builds the full final wiring (see the
// file header). It delegates construction to
// NewUiBlockDaemonWiring (hold, registry, consumers A/B,
// producer, driver attaches) and then replaces the tool set
// with token-aware final tools on the same hold.
func NewUiBlockFinalWiring(deps UiBlockFinalWiringDeps) *UiBlockFinalWiring {
	w := &UiBlockFinalWiring{Driver: deps.Driver}
	w.vaultSaver = uiBlockFinalVaultSaver(deps)
	w.inner = NewUiBlockDaemonWiring(UiBlockDaemonWiringDeps{
		Driver:      deps.Driver,
		Store:       deps.Store,
		VaultSaver:  w.vaultSaver,
		VaultReady:  uiBlockFinalVaultReady(deps),
		HoldTimeout: deps.HoldTimeout,
		Now:         deps.Now,
		NewID:       deps.NewID,
		Logf:        deps.Logf,
	})
	w.Hold = w.inner.Hold
	w.Registry = w.inner.Registry
	w.ConsumerA = w.inner.ConsumerA
	w.ConsumerB = w.inner.ConsumerB
	w.Producer = w.inner.Producer
	w.tools = uiBlockFinalTools(w.Hold, w.inner.Producer, w.inner.Registry)
	if deps.Driver != nil {
		uiBlockFinalWiringStates.Store(deps.Driver, w)
	}
	return w
}

// uiBlockFinalVaultSaver resolves the saver with the documented
// precedence. The provider-backed saver reads the vault at call
// time (NewVaultUiBlockASaver per call — it is a stateless
// closure over the vault value, so re-resolving is exact) and
// never logs the entered item.
func uiBlockFinalVaultSaver(deps UiBlockFinalWiringDeps) UiBlockAVaultSaver {
	if deps.VaultSaver != nil {
		return deps.VaultSaver
	}
	if deps.VaultProvider == nil && deps.Vault == nil {
		return nil
	}
	return UiBlockAVaultSaverFunc(func(ctx context.Context, agentID string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
		v := deps.Vault
		if deps.VaultProvider != nil {
			v = deps.VaultProvider()
		}
		if v == nil {
			return teamapi.UiVaultSavedItem{}, errors.New("turns: ui-block final: no vault wired")
		}
		return NewVaultUiBlockASaver(v).AddEntered(ctx, agentID, item)
	})
}

// uiBlockFinalVaultReady derives the derivation gate (see
// UiBlockFinalWiringDeps.VaultReady).
func uiBlockFinalVaultReady(deps UiBlockFinalWiringDeps) func() bool {
	if deps.VaultReady != nil {
		return deps.VaultReady
	}
	if deps.VaultSaver != nil || deps.Vault != nil {
		return func() bool { return true }
	}
	if deps.VaultProvider != nil {
		return func() bool { return deps.VaultProvider() != nil }
	}
	return nil
}

// uiBlockFinalTools builds the six bridge tools on hold with
// the token-aware Surface hook (uiBlockDaemonToolNames from
// the wire lane: the six ui tools minus request_api_key).
func uiBlockFinalTools(hold *mcp.UiBlockTransportHold, producer *UiBlockProducer, registry *UiBlockBindingRegistry) []mcp.Tool {
	// Untyped-nil producer for the inert construction: a
	// typed-nil *UiBlockProducer wrapped in the interface
	// would defeat the hook's nil check (the wire lane's
	// inert tools refuse with "no producer", promptly).
	var producerIface UiBlockAProducer
	if producer != nil {
		producerIface = producer
	}
	tools := make([]mcp.Tool, 0, len(uiBlockDaemonToolNames))
	for _, name := range uiBlockDaemonToolNames {
		tools = append(tools, hold.Tool(mcp.UiBlockTransportToolDef{
			Name:    name,
			Surface: UiBlockFinalSurfaceHookForTool(name, producerIface, registry, mcp.AgentIDFromContext, mcp.UiBlockTokenFromContext),
		}))
	}
	return tools
}

// UiBlockFinalSurfaceHookForTool builds the Surface hook for
// one bridge ui tool: it resolves the call's turn binding
// token-first, then context, then the unique agent-keyed
// entry (see the file header), derives the card through
// producer.ObserveToolCall with ToolCallID = requestID, and
// turns any producer refusal into an error so the hold
// settles instead of hanging on a card that never showed.
// A presented token that resolves to a different agent than
// the handler injected refuses fail-closed; a token the ui
// registry does not know falls through to the agent path
// (the handler resolved the agent from that same token).
// resolveToken may be nil (agent path only).
func UiBlockFinalSurfaceHookForTool(toolName string, producer UiBlockAProducer, registry *UiBlockBindingRegistry, resolveAgent func(context.Context) string, resolveToken func(context.Context) string) func(ctx context.Context, requestID string, args map[string]any) error {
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
		binding, err := uiBlockFinalResolveBinding(ctx, registry, resolveAgent, resolveToken)
		if err != nil {
			return err
		}
		if args == nil {
			args = map[string]any{}
		}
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

// uiBlockFinalResolveBinding is the token-first resolution
// order documented on UiBlockFinalSurfaceHookForTool.
func uiBlockFinalResolveBinding(ctx context.Context, registry *UiBlockBindingRegistry, resolveAgent func(context.Context) string, resolveToken func(context.Context) string) (UiBlockTurnBinding, error) {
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
	if resolveToken != nil && registry != nil {
		if token := resolveToken(ctx); token != "" {
			if binding, ok := registry.ResolveToken(token); ok {
				if agentID == "" || binding.AgentID == agentID {
					return binding, nil
				}
				return UiBlockTurnBinding{}, fmt.Errorf("%w: token agent %s != context agent %s", ErrUiBlockBridgeNoBinding, binding.AgentID, agentID)
			}
		}
	}
	if agentID == "" {
		return UiBlockTurnBinding{}, ErrUiBlockBridgeNoBinding
	}
	if registry == nil {
		return UiBlockTurnBinding{}, ErrUiBlockBridgeNoBinding
	}
	return registry.ResolveForAgent(agentID)
}

// DaemonWiring returns the inner wire-lane wiring (escape
// hatch for callers that already hold wire-lane lines; the
// final Attach — not the inner one — owns registration and
// announcement of the final tool set).
func (w *UiBlockFinalWiring) DaemonWiring() *UiBlockWiring {
	if w == nil {
		return nil
	}
	return w.inner
}

// VaultSaver returns the resolved saver (nil when no vault
// source was supplied — vault answers then fail honestly).
func (w *UiBlockFinalWiring) VaultSaver() UiBlockAVaultSaver {
	if w == nil {
		return nil
	}
	return w.vaultSaver
}

// MCPTools returns a copy of the six final bridge tools.
func (w *UiBlockFinalWiring) MCPTools() []mcp.Tool {
	if w == nil {
		return nil
	}
	return append([]mcp.Tool(nil), w.tools...)
}

// ToolNames returns the six final tool names in registration
// order (nil-safe).
func (w *UiBlockFinalWiring) ToolNames() []string {
	if w == nil {
		return nil
	}
	names := make([]string, 0, len(w.tools))
	for _, tool := range w.tools {
		names = append(names, tool.Name)
	}
	return names
}

// Announced returns the facets Attach announced (a copy; nil
// before announcement).
func (w *UiBlockFinalWiring) Announced() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.announced...)
}

// readyLocked reports whether the full chain is live and
// names every missing piece. Caller holds w.mu (or accepts
// the benign race in the public Ready snapshot).
func (w *UiBlockFinalWiring) readyLocked() (bool, []string) {
	var missing []string
	if w.closed {
		missing = append(missing, "wiring closed")
	}
	if w.Hold == nil || w.Hold.Closed() {
		missing = append(missing, "transport hold closed")
	}
	if w.ConsumerA == nil {
		missing = append(missing, "consumer A missing")
	}
	if w.ConsumerB == nil {
		missing = append(missing, "consumer B missing")
	}
	if w.Producer == nil {
		missing = append(missing, "producer missing")
	}
	if w.Registry == nil {
		missing = append(missing, "binding registry missing")
	}
	if w.Driver == nil {
		missing = append(missing, "driver missing")
	} else {
		if w.Registry != nil && w.Driver.uiBlockBindingRegistryNow() != w.Registry {
			missing = append(missing, "binding registry not installed on driver")
		}
		if current := w.Driver.uiBlockFinalWiringNow(); current != w {
			missing = append(missing, "final wiring not installed on driver")
		}
	}
	return len(missing) == 0, missing
}

// Ready reports the announce gate: true only with hold open,
// both consumers, producer, and the binding registry + final
// slot installed on a real driver (the binding path armed —
// per-turn bindings themselves are created by the begin*
// copies through ApplyUiBlockFinalIdentity/BindTurn).
func (w *UiBlockFinalWiring) Ready() (bool, []string) {
	if w == nil {
		return false, []string{"nil wiring"}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.readyLocked()
}

// Attach publishes the final wiring: it stores the bridge
// (for ApplyIdentity token minting), re-asserts the driver
// attaches, registers the six final tools on the bridge, and
// announces the five facets through router — only when Ready
// and the registration lands whole. It returns the announced
// names (nil when nothing announced).
//
// Idempotent and retryable: a nil bridge, a refusing bridge
// (already listening — see mcp.Server.RegisterTools), a
// partial registration, a closed hold, or a not-ready wiring
// announces nothing; a later Attach may still succeed. Only
// the announce is one-shot. Attach after Close is a no-op.
func (w *UiBlockFinalWiring) Attach(router mcp.UiBlockCapabilityAnnouncer, bridge *mcp.Server) []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if bridge != nil {
		w.bridge = bridge
	}
	if w.Driver != nil {
		if w.ConsumerB != nil {
			w.Driver.AttachUiBlockAnswerConsumer(w.ConsumerB)
		}
		if w.Registry != nil {
			w.Driver.AttachUiBlockBindingRegistry(w.Registry)
		}
		if w.inner != nil {
			uiBlockDaemonWiringStates.Store(w.Driver, w.inner)
		}
		uiBlockFinalWiringStates.Store(w.Driver, w)
	}
	if w.announced != nil {
		return append([]string(nil), w.announced...)
	}
	if ready, _ := w.readyLocked(); !ready || w.bridge == nil {
		return nil
	}
	if len(w.bridgeAdded) == 0 {
		added := w.bridge.RegisterTools(w.tools)
		if len(added) != len(w.tools) {
			return nil
		}
		w.bridgeAdded = added
	}
	w.announced = mcp.WithUiBlockCapabilities(router, w.Hold, mcp.UiBlockTransportWiring{
		ConsumerA: w.ConsumerA != nil,
		ConsumerB: w.ConsumerB != nil,
	})
	if len(w.announced) == 0 {
		return nil
	}
	return append([]string(nil), w.announced...)
}

// Close runs the shutdown sequence through the inner wiring
// (consumer B close, registry revoke-all, hold close, driver
// slot detach) and removes the final slot. Idempotent; safe
// on a nil wiring. Per-turn bridge tokens are revoked by
// their turn revokes (and the daemon's RevokeAllTurnTokens).
func (w *UiBlockFinalWiring) Close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()

	if w.Driver != nil {
		if current, ok := uiBlockFinalWiringStates.Load(w.Driver); ok {
			if wiring, okWiring := current.(*UiBlockFinalWiring); okWiring && wiring == w {
				uiBlockFinalWiringStates.Delete(w.Driver)
			}
		}
	}
	if w.inner != nil {
		w.inner.Close()
	}
}

// isClosed reports the final closed flag under the lock.
func (w *UiBlockFinalWiring) isClosed() bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// bridgeNow returns the bridge stored by Attach (nil-safe).
func (w *UiBlockFinalWiring) bridgeNow() *mcp.Server {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bridge
}

// BindTurn registers binding agent-keyed in the registry and
// returns the revoke for turn end (nil for an invalid binding
// or a closed wiring — the title-ask shape binds nothing).
func (w *UiBlockFinalWiring) BindTurn(agentID, threadID, turnID string) func() {
	if w == nil || w.Registry == nil || w.isClosed() {
		return nil
	}
	if w.inner != nil {
		return w.inner.BindTurn(agentID, threadID, turnID)
	}
	binding := UiBlockTurnBinding{AgentID: agentID, ThreadID: threadID, TurnID: turnID}
	if !binding.Valid() {
		return nil
	}
	return w.Registry.BindAgent(binding)
}

// BindToken registers binding under a per-turn bridge token
// (stored only as its SHA-256). Empty token, invalid binding,
// or a closed wiring is ErrUiBlockBridgeBindingInvalid.
func (w *UiBlockFinalWiring) BindToken(token string, binding UiBlockTurnBinding) error {
	if w == nil || w.Registry == nil || w.isClosed() {
		return ErrUiBlockBridgeBindingInvalid
	}
	if w.inner != nil {
		return w.inner.BindToken(token, binding)
	}
	return w.Registry.BindToken(token, binding)
}

// RevokeToken forgets one token binding (turn end). Unknown
// or empty tokens are a no-op.
func (w *UiBlockFinalWiring) RevokeToken(token string) {
	if w == nil || w.Registry == nil {
		return
	}
	w.Registry.RevokeToken(token)
}

// uiBlockFinalWiringNow returns the final wiring installed on
// the driver, if any.
func (d *Driver) uiBlockFinalWiringNow() *UiBlockFinalWiring {
	if d == nil {
		return nil
	}
	if existing, ok := uiBlockFinalWiringStates.Load(d); ok {
		if wiring, okWiring := existing.(*UiBlockFinalWiring); okWiring {
			return wiring
		}
	}
	return nil
}

// combineUiBlockFinalRevokes folds revokes into one
// idempotent revoke (nil when the list is empty).
func combineUiBlockFinalRevokes(revokes []func()) func() {
	if len(revokes) == 0 {
		return nil
	}
	copied := append(make([]func(), 0, len(revokes)), revokes...)
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, revoke := range copied {
				if revoke != nil {
					revoke()
				}
			}
		})
	}
}

// ApplyUiBlockFinalBinding binds one live turn into the
// final wiring's registry (agent-keyed) and returns the
// revoke to ride the turn's cancel path. It is the K3-final
// wrapper for the begin* copies that keep their existing
// applyMCPIdentity call: no final wiring installed falls
// back to the wire-lane wrapper; no wiring at all returns
// nil (turn unchanged, ui calls refuse honestly).
func (d *Driver) ApplyUiBlockFinalBinding(agentID, threadID, turnID string) func() {
	if d == nil {
		return nil
	}
	if wiring := d.uiBlockFinalWiringNow(); wiring != nil {
		return wiring.BindTurn(agentID, threadID, turnID)
	}
	return d.ApplyUiBlockDaemonBinding(agentID, threadID, turnID)
}

// ApplyIdentity prepares one turn's client for ui-block calls
// and binds the turn, in one step (the K3+K7 wrapper the
// begin* copies call INSTEAD of the applyMCPIdentity +
// binding pair): when the bridge is known (Attach stored
// it), the per-turn token is minted here and bound token-
// and agent-keyed; otherwise the attached plain identity
// hook runs and only the agent-keyed binding lands. An
// invalid binding (no thread/turn — the title ask) applies
// identity only and binds nothing. The returned revoke is
// idempotent and covers every piece installed.
func (w *UiBlockFinalWiring) ApplyIdentity(client *acp.Client, agentID, threadID, turnID string) func() {
	if w == nil || w.Driver == nil || client == nil || agentID == "" {
		return nil
	}
	binding := UiBlockTurnBinding{AgentID: agentID, ThreadID: threadID, TurnID: turnID}
	if !binding.Valid() {
		return w.Driver.applyMCPIdentity(client, agentID)
	}
	var revokes []func()
	tokenBound := false
	if bridge := w.bridgeNow(); bridge != nil {
		if servers, token, err := bridge.ServersForAgent(agentID); err == nil && token != "" {
			client.WithMCPServers(servers)
			if bindErr := w.BindToken(token, binding); bindErr == nil {
				tokenBound = true
			}
			// The bridge token revoke rides regardless: a
			// minted token must never outlive the turn.
			revokes = append(revokes, func() {
				bridge.RevokeTurnToken(token)
				w.RevokeToken(token)
			})
		}
	}
	if !tokenBound {
		if revoke := w.Driver.applyMCPIdentity(client, agentID); revoke != nil {
			revokes = append(revokes, revoke)
		}
	}
	if revoke := w.BindTurn(agentID, threadID, turnID); revoke != nil {
		revokes = append(revokes, revoke)
	}
	return combineUiBlockFinalRevokes(revokes)
}

// ApplyUiBlockFinalIdentity is the Driver-side wrapper the
// begin* copies call (see (*UiBlockFinalWiring).ApplyIdentity).
// Without a final wiring it degrades to the pre-final pair
// (plain identity hook + wire-lane agent binding) so the
// coordinator lines are safe to land before the daemon lines.
func (d *Driver) ApplyUiBlockFinalIdentity(client *acp.Client, agentID, threadID, turnID string) func() {
	if d == nil || client == nil || agentID == "" {
		return nil
	}
	if wiring := d.uiBlockFinalWiringNow(); wiring != nil {
		return wiring.ApplyIdentity(client, agentID, threadID, turnID)
	}
	var revokes []func()
	if revoke := d.applyMCPIdentity(client, agentID); revoke != nil {
		revokes = append(revokes, revoke)
	}
	if revoke := d.ApplyUiBlockDaemonBinding(agentID, threadID, turnID); revoke != nil {
		revokes = append(revokes, revoke)
	}
	return combineUiBlockFinalRevokes(revokes)
}

// RespondLegacy resolves one ui-block answer through the
// legacy seam (no responder info — consumer A reads it as
// the local privileged responder, B fails closed). handled
// false means no consumer owns the id (run the ACP holds).
func (w *UiBlockFinalWiring) RespondLegacy(id json.RawMessage, answers map[string][]string) (bool, error) {
	if w == nil || w.Driver == nil {
		return false, nil
	}
	return w.Driver.RespondUiBlockBridgePrompt(id, answers)
}

// RespondWithInfo resolves one ui-block answer with the
// route-derived responder info (the K5 seam, via teamapi).
func (w *UiBlockFinalWiring) RespondWithInfo(ctx context.Context, id json.RawMessage, answers map[string][]string, info teamapi.UiBlockBridgeResponderInfo) (bool, error) {
	if w == nil || w.Driver == nil {
		return false, nil
	}
	return w.Driver.RespondUiBlockBridgePromptWithInfo(ctx, id, answers, info)
}

// RespondUiBlockFinalPrompt is the K4 one-liner target: the
// coordinator inserts
// `if handled, err := d.RespondUiBlockFinalPrompt(id, answers); handled { return err }`
// at the top of Driver.RespondToPrompt. It delegates to the
// bridge-lane wrapper (A fully, B fail-closed without
// responder info); the route seam with info stays K5.
func (d *Driver) RespondUiBlockFinalPrompt(id json.RawMessage, answers map[string][]string) (bool, error) {
	return d.RespondUiBlockBridgePrompt(id, answers)
}
