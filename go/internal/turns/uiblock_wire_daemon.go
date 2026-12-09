package turns

import (
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Daemon wiring for the ui-block bridge (lane uiblock_wire,
// executing K1/K2/K6 of docs/lanes/uiblock_bridge.md without
// touching shared files).
//
// What the coordinator used to write by hand in daemon.go —
// hold, binding registry, consumers A/B, the facet producer,
// the six bridge tools, the capability announce, the shutdown
// sequence — is built here in one constructor and published
// by two verbs:
//
//   - NewUiBlockDaemonWiring(deps) builds everything and
//     driver-attaches producer + consumer A (inside
//     NewUiBlockAFacetProducer), consumer B and the binding
//     registry. It returns the wiring so the daemon keeps the
//     objects (and the tool list for inspection).
//   - (*UiBlockWiring).Attach(router, mcpBridge) registers the
//     six tools on the bridge and announces the five facets —
//     idempotently, and only when the full chain is live:
//     transport hold open, both consumers built, binding
//     registry installed on a real driver. A nil bridge, a
//     bridge that refuses registration (already listening —
//     see mcp.RegisterTools), a closed hold, or a nil driver
//     announces nothing.
//   - (*UiBlockWiring).Close runs the K6 sequence (consumer B
//     close, registry revoke-all, hold close) and detaches the
//     driver slots.
//
// Ordering vs the daemon's construction sequence (the reason
// Attach exists at all): mcp.New freezes the bridge tool list
// before turns.New creates the driver whose methods build the
// producer — so the tools cannot ride mcp.New. Attach instead
// registers them pre-Listen via mcp.Server.RegisterTools
// (mcp/uiblock_wire_register.go), which the daemon satisfies
// by attaching during startup, before the first turn's client
// factory calls Servers(). The coordinator lines are in
// docs/lanes/uiblock_wire.md (K1/K2/K3b/K6); K4/K5 (respond
// route), K7 (token-keyed binding) and K8 (vault saver
// adapter) stay coordinator/later-lane work — VaultSaver is
// an injected dep here, nil meaning vault answers fail
// honestly and the pending stays (consumer A's own gate).
//
// MCP-originated calls still need the K3 lines (begin* turn
// copies calling ApplyUiBlockDaemonBinding beside
// applyMCPIdentity): until they land, the Surface hooks
// refuse for lack of a live binding and no card persists from
// the bridge — which is why the coordinator must apply K3
// before calling Attach in the daemon.

// UiBlockDaemonStore is the store surface the wiring needs:
// the persistent sink's insert/probe plus consumer B's freeze
// write. *teamapi.SQLStore satisfies it.
type UiBlockDaemonStore interface {
	UiBlockStore
	UiBlockAnswerStore
}

// UiBlockDaemonWiringDeps are the constructor's injected
// seams. Driver and Store are the production requirements;
// everything else is optional and degrades honestly (nil
// VaultSaver: vault answers fail, pending stays; nil
// VaultReady: vault derivation refuses; zero HoldTimeout: the
// caller's context governs the hold).
type UiBlockDaemonWiringDeps struct {
	// Driver is the turns driver the producer/consumers/
	// registry attach to. Nil yields an inert wiring: hold
	// and registry exist, the six tools refuse at Surface
	// (no producer), and Attach announces nothing.
	Driver *Driver
	// Store backs the persistent sink and both consumers'
	// freeze writes. May be nil (cards derive and answer in
	// memory only; the sink logs the missing store).
	Store UiBlockDaemonStore
	// VaultSaver is consumer A's respond-and-save seam (K8:
	// the daemon adapter over its vault). Nil = honest vault
	// failure, pending stays.
	VaultSaver UiBlockAVaultSaver
	// VaultReady gates vault derivation in the producer.
	VaultReady func() bool
	// HoldTimeout bounds one bridge tool call's wait
	// (<= 0 = no transport deadline; Bun's 45 s local detach
	// is not reproduced — see mcp/uiblock_transport.go).
	HoldTimeout time.Duration
	// Now and NewID ride the producer options (tests pin
	// them; production defaults apply when nil).
	Now   func() time.Time
	NewID func() string
	// Logf receives wiring/transport diagnostics. Never
	// carries secrets (tokens, vault entries, answers are
	// never formatted into it by this file or its callees'
	// wiring lines).
	Logf func(format string, args ...any)
}

// uiBlockDaemonToolNames is the exact bridge tool set: the
// six ui tools minus request_api_key (the apiKey facet is
// refused by both consumers — announcing or offering it
// would advertise a card nobody can answer).
var uiBlockDaemonToolNames = []string{
	"ask_ui",
	"acknowledge_request",
	"request_location",
	"read_health",
	"write_health",
	"request_vault_item",
}

// UiBlockWiring is the built ui-block bridge: every object
// the daemon needs, plus the publish/shutdown verbs. Safe
// for concurrent use; Close is idempotent and Attach may be
// retried with a bridge that arrives later (only the
// announce is one-shot).
type UiBlockWiring struct {
	// Driver is the driver everything attached to (nil in
	// the inert construction).
	Driver *Driver
	// Hold is the MCP answer transport (single-waiter per
	// request id; consumer A's responder and consumer B's
	// fanout leg both deliver here).
	Hold *mcp.UiBlockTransportHold
	// Registry maps live turns (agent-keyed; token-keyed
	// after K7) to their ui-block binding.
	Registry *UiBlockBindingRegistry
	// ConsumerA holds vault/health/location pendings.
	// Nil only in the inert (nil-driver) construction.
	ConsumerA *UiBlockAFacetConsumer
	// ConsumerB holds auto-answer/preview-edit pendings.
	// Nil only in the inert construction.
	ConsumerB *UiBlockAnswerConsumer
	// Producer derives cards from tool calls (attached to
	// the driver in the full construction). Nil only in
	// the inert construction.
	Producer *UiBlockProducer

	tools         []mcp.Tool
	slotInstalled bool

	mu          sync.Mutex // guards bridgeAdded/announced/closed
	closed      bool
	bridgeAdded []string
	announced   []string
}

// Compile-time proof the coordinator's K2 line type-checks:
// *teamapi.Router is the announcer Attach announces through.
var _ mcp.UiBlockCapabilityAnnouncer = (*teamapi.Router)(nil)

// NewUiBlockDaemonWiring builds the full wiring (see the
// file header). With a nil Driver it builds the inert form:
// the hold and registry exist and the six tools refuse at
// Surface, but nothing attaches and Attach announces
// nothing — the honest pre-wiring state.
func NewUiBlockDaemonWiring(deps UiBlockDaemonWiringDeps) *UiBlockWiring {
	w := &UiBlockWiring{Driver: deps.Driver}
	w.Hold = mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{
		Timeout: deps.HoldTimeout,
		Logf:    deps.Logf,
	})
	w.Registry = NewUiBlockBindingRegistry()
	if deps.Driver == nil {
		w.tools = uiBlockDaemonTools(w.Hold, nil, w.Registry)
		return w
	}

	// Consumer B first: consumer A's Next chain feeds it
	// the non-facet blocks (facet blocks belong to A; an
	// unfiltered feed would register stale B entries that
	// answer 409 UnsupportedFacet).
	consumerB := NewUiBlockAnswerConsumer(UiBlockAnswerConsumerOptions{
		Transport: deps.Driver.UiBlockFanoutTransport(w.Hold),
		Store:     deps.Store,
		Logf:      deps.Logf,
	})
	w.ConsumerB = consumerB

	persist := UiBlockPersistOptions{Logf: deps.Logf}
	next := ChainUiBlockSinks(
		deps.Driver.UiBlockPersistSink(deps.Store, persist),
		func(s UiBlockSurfaced) {
			if s.Block.Vault == nil && s.Block.Health == nil && !s.Block.Location {
				consumerB.Observe(s)
			}
		},
	)
	facetOpts := UiBlockAFacetConsumerOptions{
		Responder:  NewUiBlockAResponder(w.Hold),
		VaultSaver: deps.VaultSaver,
		Next:       next,
		Logf:       deps.Logf,
	}
	if deps.Store != nil {
		// Freeze resolved A blocks back onto their
		// question_prompt rows (the B consumer's store
		// write, A-side). Without it the persisted card
		// would keep its pending form forever.
		facetOpts.OnResolved = UiBlockAPersistResolvedSink(deps.Store, deps.Logf)
	}
	// Attaches producer + consumer A to the driver.
	w.ConsumerA, w.Producer = deps.Driver.NewUiBlockAFacetProducer(
		deps.Store,
		facetOpts,
		UiBlockProducerOptions{
			VaultReady: deps.VaultReady,
			Now:        deps.Now,
			NewID:      deps.NewID,
		},
		persist,
	)
	deps.Driver.AttachUiBlockAnswerConsumer(consumerB)
	deps.Driver.AttachUiBlockBindingRegistry(w.Registry)
	uiBlockDaemonWiringStates.Store(deps.Driver, w)
	w.slotInstalled = true
	w.tools = uiBlockDaemonTools(w.Hold, w.Producer, w.Registry)
	return w
}

// uiBlockDaemonTools builds the six bridge tools on hold:
// each tool's Surface resolves the call's turn binding via
// the registry (agent identity from the bridge context,
// mcp.AgentIDFromContext) and derives the card through the
// producer — the UiBlockBridgeSurfaceHookForTool contract.
func uiBlockDaemonTools(hold *mcp.UiBlockTransportHold, producer UiBlockAProducer, registry *UiBlockBindingRegistry) []mcp.Tool {
	tools := make([]mcp.Tool, 0, len(uiBlockDaemonToolNames))
	for _, name := range uiBlockDaemonToolNames {
		tools = append(tools, hold.Tool(mcp.UiBlockTransportToolDef{
			Name:    name,
			Surface: UiBlockBridgeSurfaceHookForTool(name, producer, registry, mcp.AgentIDFromContext),
		}))
	}
	return tools
}

// MCPTools returns a copy of the six bridge tools (the
// daemon may pass them to mcp.New itself if its construction
// order ever allows; Attach registers them instead).
func (w *UiBlockWiring) MCPTools() []mcp.Tool {
	if w == nil {
		return nil
	}
	return append([]mcp.Tool(nil), w.tools...)
}

// ToolNames returns the six tool names in registration
// order (nil-safe; empty for a nil wiring).
func (w *UiBlockWiring) ToolNames() []string {
	if w == nil {
		return nil
	}
	names := make([]string, 0, len(w.tools))
	for _, tool := range w.tools {
		names = append(names, tool.Name)
	}
	return names
}

// bindingReadyLocked reports whether the full chain is
// live: hold open, both consumers built, registry installed
// on a real driver (the K3 wrapper resolvable). Caller
// holds w.mu.
func (w *UiBlockWiring) bindingReadyLocked() bool {
	return w.Hold != nil && !w.Hold.Closed() &&
		w.ConsumerA != nil && w.ConsumerB != nil &&
		w.Registry != nil && w.Driver != nil && w.slotInstalled
}

// Attach publishes the wiring: it (re)asserts the driver
// attaches, registers the six tools on mcpBridge, then
// announces the facets whose chain is live through router
// (mcp.WithUiBlockCapabilities). It returns the announced
// capability names (nil when nothing announced).
//
// Idempotent: repeat calls register nothing twice (the
// bridge dedups by name; this wiring caches the first
// success) and announce once. A nil mcpBridge, a bridge
// that refuses registration (already listening — see
// mcp.Server.RegisterTools), a partial registration, a
// closed hold, or an inert (nil-driver) wiring announce
// nothing; a later Attach with a usable bridge may still
// succeed. Attach after Close is a no-op.
func (w *UiBlockWiring) Attach(router mcp.UiBlockCapabilityAnnouncer, mcpBridge *mcp.Server) []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if w.Driver != nil {
		if w.ConsumerB != nil {
			w.Driver.AttachUiBlockAnswerConsumer(w.ConsumerB)
		}
		if w.Registry != nil {
			w.Driver.AttachUiBlockBindingRegistry(w.Registry)
		}
		uiBlockDaemonWiringStates.Store(w.Driver, w)
		w.slotInstalled = true
	}
	if w.announced != nil {
		return append([]string(nil), w.announced...)
	}
	if !w.bindingReadyLocked() || mcpBridge == nil {
		return nil
	}
	if len(w.bridgeAdded) == 0 {
		added := mcpBridge.RegisterTools(w.tools)
		if len(added) != len(w.tools) {
			// Refused or partial (a same-name tool
			// already registered, or the bridge is
			// listening): the MCP chain is not fully
			// live, so the facets stay dark.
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

// Announced returns the facet capabilities Attach
// announced (a copy; nil before announcement).
func (w *UiBlockWiring) Announced() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.announced...)
}

// Close runs the shutdown sequence and detaches the driver
// slots: consumer B closes (timers stop, answers refuse),
// the registry forgets every binding, and the hold settles
// its waiters. Idempotent; safe on a nil wiring.
func (w *UiBlockWiring) Close() {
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

	if w.ConsumerB != nil {
		w.ConsumerB.Close()
	}
	if w.Registry != nil {
		w.Registry.RevokeAll()
	}
	if w.Hold != nil {
		w.Hold.Close()
	}
	if w.Driver != nil {
		w.Driver.AttachUiBlockAnswerConsumer(nil)
		w.Driver.AttachUiBlockBindingRegistry(nil)
		if current, ok := uiBlockDaemonWiringStates.Load(w.Driver); ok {
			if wiring, okWiring := current.(*UiBlockWiring); okWiring && wiring == w {
				uiBlockDaemonWiringStates.Delete(w.Driver)
			}
		}
	}
}

// --- K3 binding wrapper ------------------------------------

// uiBlockDaemonWiringStates is the per-driver wiring slot
// (the uiBlockBindingRegistryStates precedent, kept out of
// the Driver struct in turns.go). The K3 coordinator lines
// resolve the wiring through it.
var uiBlockDaemonWiringStates sync.Map // *Driver -> *UiBlockWiring

// ApplyUiBlockDaemonBinding binds one live turn into the
// wiring's registry and returns the revoke to ride the
// turn's cancel path. It is the K3 wrapper: the begin* turn
// copies call it beside applyMCPIdentity (all have
// agentID+threadID+turnID in scope). No wiring attached,
// an invalid binding, or a closed wiring returns nil — the
// turn runs unchanged and MCP-originated ui calls for it
// refuse at Surface time, honestly.
func (d *Driver) ApplyUiBlockDaemonBinding(agentID, threadID, turnID string) func() {
	if d == nil {
		return nil
	}
	if current, ok := uiBlockDaemonWiringStates.Load(d); ok {
		if wiring, okWiring := current.(*UiBlockWiring); okWiring && wiring != nil {
			return wiring.BindTurn(agentID, threadID, turnID)
		}
	}
	return nil
}

// BindTurn registers binding in the wiring's registry
// (agent-keyed) and returns the revoke for turn end. An
// invalid binding (missing ids — e.g. the title ask, which
// has no thread/turn and must bind nothing) returns nil.
func (w *UiBlockWiring) BindTurn(agentID, threadID, turnID string) func() {
	if w == nil || w.Registry == nil {
		return nil
	}
	binding := UiBlockTurnBinding{AgentID: agentID, ThreadID: threadID, TurnID: turnID}
	if !binding.Valid() {
		return nil
	}
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return nil
	}
	return w.Registry.BindAgent(binding)
}

// BindToken registers binding under a live per-turn bridge
// token (token-keyed resolution — the K7 seam: the daemon's
// identity hook already mints the token in ServersForAgent;
// binding it here makes Surface resolution unambiguous
// under concurrent turns of one agent). The token is
// stored only as its SHA-256; the caller revokes with
// Registry.RevokeToken at turn end. Empty token or invalid
// binding is ErrUiBlockBridgeBindingInvalid.
func (w *UiBlockWiring) BindToken(token string, binding UiBlockTurnBinding) error {
	if w == nil || w.Registry == nil {
		return ErrUiBlockBridgeBindingInvalid
	}
	return w.Registry.BindToken(token, binding)
}
