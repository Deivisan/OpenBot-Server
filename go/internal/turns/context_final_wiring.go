// Context-session wiring (lane context_final): the one construction
// site that turns a session factory into the live-session registry,
// the conv_ext/chat-history ops and the per-turn acquire/release the
// turns driver needs to close context-compact-v1, context-reset-v1
// and chat-history-v1.
//
// Evidence (fork pin 5221b9a222; see acp/context_session_registry.go
// and teamapi/context_session_port.go for the full audit):
//
//   - Bun compacts the opencode flavor by HANDOFF: retire the active
//     provider session and start a fresh provider thread on the
//     long-lived ACP client (context-compaction.ts:624-627,
//     thread-lifecycle.ts:1632-1649); with no live provider session
//     compact answers compactContextUnavailable (409) and never
//     fabricates one (agent-service.ts:5647+). Reset ends the thread
//     context lazily so the next prompt starts fresh.
//   - The registry (acp) already implements that rotation over
//     retained *acp.Client processes (ResetSession + EnsureSession),
//     and teamapi.ContextSessionPort already adapts it to
//     PromptsExtContextOps with the Bun reserve/refusal semantics.
//     What was missing is the driver adoption: turns.go builds one
//     ephemeral client per turn (beginTurn, plus its thread-files
//     and welcome copies) and Shutdowns it in runTurn's defer, so no
//     (agent, thread) session lives between turns to compact.
//
// This file is that adoption as a standalone helper. It compiles
// and is tested WITHOUT any shared-file edit: the wiring owns the
// registry and the ops, hands out the exact fields the coordinator
// passes to WithConvExt / WithChatHistoryCapabilities /
// turns.Options, and offers AcquireTurn/Release per turn. The driver
// adoption itself is coordinator wiring (exact anchors in
// docs/lanes/context_final.md): Options/Driver/turnRecord fields in
// turns.go, one AcquireTurn call per begin* copy, Release in
// runTurn's defer, and the ops in the two teamapi attaches — all in
// ONE change.
//
// Announce policy: this file announces nothing by itself. Passing
// Deps().ContextOps (non-nil) into WithConvExt announces
// context-compact-v1 + context-reset-v1 (+ chat-history-v1 with
// channels), and WithChatHistoryCapabilities re-checks the same
// gate. That announcement is only true once turns actually run on
// registry sessions, so the coordinator must land the driver
// adoption and the ops together: before it, compact honestly
// answers 409 (no live session) and reset is a no-op — exactly the
// Bun refusals, not a fabricated success.
//
// Typed-nil discipline (the repo's recurring trap): the ops are
// stored as the concrete *teamapi.PromptsExtContextOps and only
// converted to the ConvExtContextOps interface after a nil/Ready
// check, so ContextOps() on a nil or unready wiring returns a true
// nil interface — never a typed nil that WithConvExt would mistake
// for a producer. A ClientFactory that returns a typed-nil
// *acp.Client is rejected by the registry instead of panicking.
package turns

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// ErrContextSessionWiringUnavailable means the wiring was nil or not
// ready, or the live session it acquired is not a usable
// *acp.Client (the production factory always builds one; only test
// doubles reach that branch). AcquireTurn returns it wrapped
// alongside the ephemeral fallback turn so the coordinator can log
// the degradation without failing the turn.
var ErrContextSessionWiringUnavailable = errors.New("turns: context session wiring unavailable")

// ContextSessionWiringOptions builds a ContextSessionWiring. Exactly
// one session source applies, in this precedence:
//
//   - Registry: a prebuilt registry (its factory must already mirror
//     the daemon's per-turn client customization — Env, MCP servers,
//     OnPending — or approvals/MCP identity detach from
//     registry-backed turns).
//   - Factory: builds one acp.LiveSession per (agent, thread) on
//     first use. *acp.Client satisfies it in production; tests
//     substitute fakes.
//   - ClientFactory: the daemon's existing per-turn constructor
//     (the func() *acp.Client handed to turns.Options.NewClient),
//     adapted to the registry. This is the production path: one
//     function mirrors the daemon's NewClient closure for both
//     ephemeral fallback turns and registry sessions, so the two
//     can never diverge.
//   - Neither: a plain acp.NewFromEnv(Version) client with NO host
//     hooks (the registry default). The daemon must not use this —
//     it is for tests and degenerate hosts only.
//
// Cwd is the session/new working directory for creations and
// rotations (the daemon passes its cfg.WorkDir). AcquireTimeout
// bounds Acquire when the caller's ctx has no deadline (zero means
// the registry default). Now is the registry clock (tests).
type ContextSessionWiringOptions struct {
	Registry       *acp.ContextSessionRegistry
	Factory        func() acp.LiveSession
	ClientFactory  func() *acp.Client
	Version        string
	Cwd            string
	AcquireTimeout time.Duration
	Now            func() time.Time
}

// ContextSessionWiring owns one live-session registry and the single
// ContextOps adapter built over it. The same ops instance must go to
// every attach (WithConvExt and WithChatHistoryCapabilities): the
// adapter carries the manual-compact reserve store, and a second
// ops would be a second, divergent store. All methods are
// nil-receiver safe: a nil wiring is the feature-off state and
// answers honestly (ephemeral fallback turns, nil ops, no-op close)
// instead of panicking. The wiring spawns no goroutines of its own.
type ContextSessionWiring struct {
	registry *acp.ContextSessionRegistry
	ops      *teamapi.PromptsExtContextOps
}

// NewContextSessionWiring builds the registry+ops pair from opts
// (see ContextSessionWiringOptions for the factory precedence).
// A typed-nil *acp.ContextSessionRegistry in opts.Registry is a nil
// pointer here (the field is concrete) and falls through to the
// factory chain, exactly like an absent registry.
func NewContextSessionWiring(opts ContextSessionWiringOptions) *ContextSessionWiring {
	reg := opts.Registry
	if reg == nil {
		factory := opts.Factory
		switch {
		case factory != nil:
			// Used as-is; the registry rejects typed-nil sessions.
		case opts.ClientFactory != nil:
			// Adapt *acp.Client to LiveSession. A typed-nil client
			// survives the interface conversion on purpose: the
			// registry's typed-nil check rejects it (unavailable)
			// instead of storing a session that panics on first use.
			makeClient := opts.ClientFactory
			factory = func() acp.LiveSession { return makeClient() }
		default:
			version := opts.Version
			factory = func() acp.LiveSession { return acp.NewFromEnv(version) }
		}
		reg = acp.NewContextSessionRegistry(acp.ContextSessionRegistryOptions{
			Factory:        factory,
			Cwd:            opts.Cwd,
			AcquireTimeout: opts.AcquireTimeout,
			Now:            opts.Now,
		})
	}
	return NewContextSessionWiringFromRegistry(reg)
}

// NewContextSessionWiringFromRegistry wraps a prebuilt registry, or
// returns nil when reg is nil (no registry, no ops, no producer —
// the caller keeps the honest unannounced state).
func NewContextSessionWiringFromRegistry(reg *acp.ContextSessionRegistry) *ContextSessionWiring {
	if reg == nil {
		return nil
	}
	return &ContextSessionWiring{
		registry: reg,
		ops:      teamapi.NewContextSessionOps(reg),
	}
}

// Ready reports whether the wiring carries a real registry and a
// ready ops adapter. Nil-receiver safe, so the coordinator can gate
// on wiring.Ready() without a separate nil check.
func (w *ContextSessionWiring) Ready() bool {
	return w != nil && w.registry != nil && w.ops != nil && w.ops.Ready()
}

// Registry returns the owned live-session registry (nil on a nil or
// unready wiring). The coordinator passes the wiring itself to the
// turns driver (turns.Options.ContextWiring in the adoption
// snippet); tests use Registry() to drive the registry directly.
func (w *ContextSessionWiring) Registry() *acp.ContextSessionRegistry {
	if !w.Ready() {
		return nil
	}
	return w.registry
}

// Ops returns the concrete ops adapter, or nil when the wiring is
// unavailable. This is the only safe shape to nil-check: assigning
// a nil *PromptsExtContextOps into a ConvExtContextOps interface
// elsewhere would create a typed nil that announces capabilities
// with no producer behind them.
func (w *ContextSessionWiring) Ops() *teamapi.PromptsExtContextOps {
	if !w.Ready() {
		return nil
	}
	return w.ops
}

// ContextOps returns the ops as the teamapi seam interface — the
// exact field for ConvExtDeps.ContextOps and
// ChatHistoryDeps.ContextOps. It returns a true nil interface when
// the wiring is unavailable (the typed-nil-safe conversion happens
// here, once).
func (w *ContextSessionWiring) ContextOps() teamapi.ConvExtContextOps {
	ops := w.Ops()
	if ops == nil {
		return nil
	}
	return ops
}

// ContextSessionDeps is the coordinator's shopping list: the fields
// this wiring contributes to the shared attaches. The turns driver
// takes the wiring itself (turns.Options.ContextWiring);
// ContextOps — the SAME instance — goes to both WithConvExt and
// WithChatHistoryCapabilities.
type ContextSessionDeps struct {
	// Sessions is the live-session registry (diagnostics and tests;
	// the driver reaches it through the wiring).
	Sessions *acp.ContextSessionRegistry
	// ContextOps is the compact/reset seam (nil interface when the
	// wiring is unavailable: routes answer honest 400, capabilities
	// stay unannounced).
	ContextOps teamapi.ConvExtContextOps
}

// Deps returns the coordinator fields for this wiring (zero value on
// a nil wiring).
func (w *ContextSessionWiring) Deps() ContextSessionDeps {
	return ContextSessionDeps{
		Sessions:   w.Registry(),
		ContextOps: w.ContextOps(),
	}
}

// ApplyToConvExtDeps installs this wiring's ContextOps on deps and
// returns the copy. It REPLACES any ContextOps already present —
// deliberately: one wiring, one ops instance, one reserve store
// across every attach. On a nil wiring it installs nil (the
// feature-off state), so a stale ops can never survive a rewire.
func (w *ContextSessionWiring) ApplyToConvExtDeps(deps teamapi.ConvExtDeps) teamapi.ConvExtDeps {
	deps.ContextOps = w.ContextOps()
	return deps
}

// ApplyToChatHistoryDeps is ApplyToConvExtDeps for the chat-history
// attach: the same instance, so the chat-history gate and the
// conv_ext gate can never disagree about the producer.
func (w *ContextSessionWiring) ApplyToChatHistoryDeps(deps teamapi.ChatHistoryDeps) teamapi.ChatHistoryDeps {
	deps.ContextOps = w.ContextOps()
	return deps
}

// CloseAll retires every live session and closes the registry
// (later Acquire/compact answer closed/unavailable honestly).
// Returns how many entries were removed; idempotent and nil-safe.
// The daemon calls it on shutdown, after the turns driver has
// released its handles.
func (w *ContextSessionWiring) CloseAll() int {
	if w == nil || w.registry == nil {
		return 0
	}
	return w.registry.CloseAll()
}

// ContextSessionTurn is one turn's hold on a live session, or an
// ephemeral fallback client when the registry could not serve the
// turn. Release is the only teardown the driver needs: a
// registry-backed turn releases the slot and keeps the session (and
// its process) alive for the next turn on the thread; an ephemeral
// turn is shut down, exactly like today's per-turn clients.
type ContextSessionTurn struct {
	// Handle is the registry slot hold, or nil for an ephemeral
	// fallback turn.
	Handle *acp.ContextSessionHandle
	// Session is the live session behind Handle (or the ephemeral
	// client itself on a fallback turn).
	Session acp.LiveSession
	// Client is Session as *acp.Client — the type the turns driver
	// runs prompts on. With a production fallback it is always
	// usable on a non-nil turn; it is nil only for a registry-backed
	// turn over a non-*acp.Client session (test doubles) acquired
	// without a fallback.
	Client *acp.Client

	releaseOnce sync.Once
}

// RegistryBacked reports whether the turn holds a registry session
// (true) or runs on an ephemeral fallback client (false).
func (t *ContextSessionTurn) RegistryBacked() bool {
	return t != nil && t.Handle != nil
}

// SessionID returns the provider session id of the turn's session,
// or "" when none is established (right after a reset, or on a nil
// turn).
func (t *ContextSessionTurn) SessionID() string {
	if t == nil {
		return ""
	}
	if t.Handle != nil {
		return t.Handle.SessionID()
	}
	if t.Client != nil {
		return t.Client.SessionID()
	}
	if t.Session != nil {
		return t.Session.SessionID()
	}
	return ""
}

// Generation returns the registry generation at Acquire time (0 for
// an ephemeral turn). It bumps on every compact/reset rotation, so
// the coordinator can prove a compact actually rotated the session
// a turn ran on.
func (t *ContextSessionTurn) Generation() uint64 {
	if t == nil || t.Handle == nil {
		return 0
	}
	return t.Handle.Generation()
}

// Release ends the turn's hold: idempotent and nil-safe. A
// registry-backed turn returns its slot (the session stays live —
// that is what makes between-turns compact possible); an ephemeral
// turn shuts its client down, mirroring today's runTurn defer. The
// coordinator keeps CancelAllPending/ClearTurnContext BEFORE
// Release in the defer (per-turn state on a shared client), and the
// MCP-identity revoke rides the turn cancel ahead of both.
func (t *ContextSessionTurn) Release() {
	if t == nil {
		return
	}
	t.releaseOnce.Do(func() {
		if t.Handle != nil {
			t.Handle.Release()
			return
		}
		if t.Client != nil {
			t.Client.Shutdown()
		}
	})
}

// AcquireTurn takes the live session for (agentID, threadID) for one
// turn, creating it on first use (exclusive slot per thread; see
// acp.ContextSessionRegistry.Acquire for the wait/timeout rules).
//
// Failure policy — a turn must never fail because context sessions
// are unavailable: when the wiring is nil/unready, the acquire
// errors (cancelled ctx, closed registry), or the acquired session
// is not a usable *acp.Client, AcquireTurn hands back an ephemeral
// turn built from fallback (the coordinator passes its existing
// newClient, so the fallback client is customized exactly like
// today's per-turn clients) AND the error, for the coordinator to
// log. errors.Is keeps context.Canceled/DeadlineExceeded and the
// registry sentinels recognizable. With no fallback, the same
// failures return (nil, err) — except a successfully acquired
// non-*acp.Client session, which is returned held (Client nil) for
// test doubles to own via Release.
//
// Concurrency: the slot is exclusive per (agent, thread) and the
// registry spawns no goroutines; AcquireTurn itself is a single
// blocking call bounded by ctx (plus the registry AcquireTimeout).
func (w *ContextSessionWiring) AcquireTurn(ctx context.Context, agentID, threadID string, fallback func() *acp.Client) (*ContextSessionTurn, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	// ephemeral builds the fallback turn for cause aerr, or reports
	// aerr alone when no usable fallback exists.
	ephemeral := func(aerr error) (*ContextSessionTurn, error) {
		if fallback == nil {
			return nil, aerr
		}
		client := fallback()
		if client == nil {
			return nil, fmt.Errorf("turns: context session fallback client is nil: %w", aerr)
		}
		return &ContextSessionTurn{Session: client, Client: client}, aerr
	}

	if !w.Ready() {
		return ephemeral(ErrContextSessionWiringUnavailable)
	}
	handle, err := w.registry.Acquire(ctx, agentID, threadID)
	if err != nil {
		return ephemeral(err)
	}
	sess := handle.Session()
	client, _ := sess.(*acp.Client)
	if client == nil {
		if fallback != nil {
			// Not a promptable client (test double or a factory
			// that does not mirror the daemon's): release the slot
			// — the session stays live in the registry — and run
			// this turn ephemerally rather than on a nil client.
			handle.Release()
			return ephemeral(fmt.Errorf("turns: live session for %s/%s is not an *acp.Client: %w", agentID, threadID, ErrContextSessionWiringUnavailable))
		}
		// No fallback: hand the held session to the caller as-is
		// (Client nil). Production always passes a fallback.
		return &ContextSessionTurn{Handle: handle, Session: sess}, nil
	}
	return &ContextSessionTurn{Handle: handle, Session: sess, Client: client}, nil
}
