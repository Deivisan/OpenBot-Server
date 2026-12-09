// Agent-creation wiring (lane agent_create_attach): the
// coordinator-facing builder between the daemon's concrete
// producers (the SQL store, the turns driver, the extras service,
// the daemon's agents-changed emitter) and the creation attach
// shipped by lane agent_create (WithAgentCreateCapabilities in
// agent_create.go). It exists so the daemon side is a one-liner
// instead of a hand-assembled AgentCreateDeps literal that can
// drift from the approved derivation:
//
//	// ... after the agent-tail attach in AttachAdmin:
//	createWiring := teamapi.NewAgentCreateWiring(teamapi.AgentCreateAttachDeps{
//		Store:         d.sqlStore,
//		Welcome:       d.turns,
//		Sender:        d.turns,
//		Extras:        svc,
//		KnownAgentIDs: d.knownAgentIDs,
//		UserData:      d.userData,
//	})
//	if attached := createWiring.Attach(d.router); len(attached) > 0 {
//		d.logf("daemon: agent create attached: %v", attached)
//	}
//
// Derivation (AgentCreateDeps builds exactly this; an explicit
// field always wins over the derived one):
//
//   - Store / Welcome: passed through untouched (modulo the
//     typed-nil guard below). They gate the announcements inside
//     WithAgentCreateCapabilities: agent-create-model,
//     agent-create-operation-v1, agent-welcome-v1 and
//     queue-welcome-v1 are announced ONLY with both wired —
//     without a welcome driver this wiring announces nothing,
//     exactly like the bare attach.
//   - SendInitial (peers that did not claim agent-welcome-v1):
//     derived when both a Sender and a thread resolver exist.
//     The sender seam is this package's own interface with the
//     exact signature of (*turns.Driver).SendMessageToThread —
//     internal/teamapi cannot import internal/turns (the driver
//     imports this package), so the coordinator passes d.turns
//     and the compiler checks the shape. The resolver is the
//     explicit ThreadResolver when set, else the Store itself
//     when it implements RequireAgent (the daemon's *SQLStore
//     does). The derived closure resolves the fresh agent's
//     thread via RequireAgent (empty thread falls back to the
//     agent id, mirroring the snippet approved in lane
//     agent_create) and sends with a zero timeout, like that
//     snippet. With no sender or no resolver there is no
//     SendInitial: creation still commits and the initial
//     message stays undelivered (the documented create-only
//     gap) — never a fabricated turn.
//   - OnLayoutAssign: derived over extras — Layout (explicit,
//     else Extras.Layout) + AgentExists (explicit, else
//     Extras.AgentExists) + KnownAgentIDs (explicit func, else
//     a reader over Extras.KnownAgentIDs) through the existing
//     AgentCreateLayoutAssigner. Without a layout store or an
//     exists predicate the hook stays nil (roster normalization
//     on the read paths still surfaces the new agent).
//   - OnCreated: explicit hook, else OnAgentsChanged wrapped
//     (the daemon passes d.emitAgentsChanged here — same shape
//     as extras.Service.OnAgentsChanged), else
//     Extras.OnAgentsChanged (AttachAdmin already wires
//     svc.OnAgentsChanged = d.emitAgentsChanged), else nil.
//   - AgentsRoot: explicit, else <UserData>/agents. Empty means
//     the relative agents/<id> workspace path with no mkdir.
//
// Typed nils: an interface holding a typed nil (e.g. a
// (*turns.Driver)(nil) from a half-built daemon) reads as absent
// for Store/Welcome/Sender/Resolver, so it can neither announce
// a producer that does not exist nor panic inside a hook.
//
// Ordering (load-bearing): call Attach AFTER
// WithAgentTailCapabilities (daemon/admin.go's attachedAgentTail
// block). agent_tail makes its own create-model/create-operation
// ruling from whether a POST /v1/agents handler exists at ITS
// attach time; this wiring owns that route and makes the final
// ruling, so it runs last and its handler/announcements win. Do
// not also pass a CreateProducer/WelcomeDriver to the agent_tail
// attach for this flow — that would double-announce; this Attach
// is the single announcer of the four capabilities above. Call
// Attach once at startup: a second call replaces the route
// handler (and, with Registry nil, its in-process dedupe).
//
// The zero value is safe: AgentCreateWiring{} derives an empty
// AgentCreateDeps, so Attach registers the route (answering the
// honest 400 while Store is nil) and announces nothing. A nil
// router attaches nothing.
package teamapi

import (
	"context"
	"path/filepath"
	"reflect"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// AgentCreateAttachSender is the initial-message sender seam: the
// exact SendMessageToThread signature of the turns driver
// (internal/turns imports this package, so the concrete driver
// cannot be named here). The coordinator passes d.turns.
type AgentCreateAttachSender interface {
	SendMessageToThread(ctx context.Context, agentID, threadID, text string, timeout time.Duration) (turnID, status, reply string, err error)
}

// AgentCreateAttachThreadResolver resolves an agent's current
// thread id (the *SQLStore.RequireAgent shape) for the derived
// SendInitial closure.
type AgentCreateAttachThreadResolver interface {
	RequireAgent(ctx context.Context, agentID string) (string, error)
}

// AgentCreateAttachDeps is everything NewAgentCreateWiring maps the
// daemon's producers onto. Every field is optional; an explicit
// field always wins over its derived counterpart (see the file
// header for the full derivation table).
type AgentCreateAttachDeps struct {
	// Store is the creation persistence seam (daemon: d.sqlStore).
	Store AgentCreateStore
	// Welcome is the welcome producer seam (daemon: d.turns,
	// which implements AgentWelcomeDriver).
	Welcome AgentWelcomeDriver

	// Sender delivers the initial message to the fresh agent's
	// thread (daemon: d.turns). Nil disables the SendInitial
	// derivation.
	Sender AgentCreateAttachSender
	// ThreadResolver resolves the fresh agent's thread for the
	// derived SendInitial. Nil falls back to Store when the store
	// implements RequireAgent.
	ThreadResolver AgentCreateAttachThreadResolver
	// SendInitial is the explicit initial-message sender; wins
	// over the Sender+resolver derivation.
	SendInitial func(ctx context.Context, agentID, text string) error

	// Extras is the shared extras service the daemon already
	// built (svc in AttachAdmin): source of Layout, AgentExists,
	// KnownAgentIDs and OnAgentsChanged fallbacks.
	Extras *extras.Service
	// Layout wins over Extras.Layout for the derived
	// OnLayoutAssign hook.
	Layout *extras.LayoutStore
	// AgentExists wins over Extras.AgentExists.
	AgentExists func(agentID string) bool
	// KnownAgentIDs wins over the Extras.KnownAgentIDs snapshot
	// reader (the daemon passes its live d.knownAgentIDs).
	KnownAgentIDs func() []string
	// OnLayoutAssign is the explicit best-effort layout hook;
	// wins over the extras derivation.
	OnLayoutAssign func(agentID string) error

	// OnCreated is the explicit post-create hook (success and
	// rollback); wins over OnAgentsChanged.
	OnCreated func(ctx context.Context, agentID string)
	// OnAgentsChanged is the daemon-shaped agents-changed emitter
	// (daemon: d.emitAgentsChanged); wrapped into OnCreated when
	// OnCreated is nil. Extras.OnAgentsChanged is the last
	// fallback.
	OnAgentsChanged func()

	// UserData backs the derived AgentsRoot (<UserData>/agents)
	// when AgentsRoot is empty (daemon: d.userData).
	UserData string
	// AgentsRoot wins over the UserData derivation.
	AgentsRoot string

	// Defaults and Registry pass through to AgentCreateDeps
	// untouched (Registry nil builds a fresh in-process dedupe).
	Defaults AgentCreateDefaults
	Registry *AgentExtCreateOperationRegistry
}

// AgentCreateWiring is the built agent-creation attach input:
// Attach registers the creation route, or AgentCreateDeps feeds
// WithAgentCreateCapabilities directly.
type AgentCreateWiring struct {
	Deps AgentCreateAttachDeps
}

// NewAgentCreateWiring captures the daemon-shaped deps. The zero
// value is safe: it derives an empty AgentCreateDeps (route
// registered, nothing announced).
func NewAgentCreateWiring(deps AgentCreateAttachDeps) AgentCreateWiring {
	return AgentCreateWiring{Deps: deps}
}

// agentCreateAttachIsNil reports whether v is nil, including a
// typed nil wrapped in an interface.
func agentCreateAttachIsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// createStore resolves the store seam, dropping a typed nil so
// the announcement gate in WithAgentCreateCapabilities sees a
// plain nil.
func (w AgentCreateWiring) createStore() AgentCreateStore {
	if agentCreateAttachIsNil(w.Deps.Store) {
		return nil
	}
	return w.Deps.Store
}

// createWelcome resolves the welcome seam, dropping a typed nil
// the same way.
func (w AgentCreateWiring) createWelcome() AgentWelcomeDriver {
	if agentCreateAttachIsNil(w.Deps.Welcome) {
		return nil
	}
	return w.Deps.Welcome
}

// createResolver resolves the thread resolver: the explicit seam,
// else the store when it implements RequireAgent, else nil.
func (w AgentCreateWiring) createResolver() AgentCreateAttachThreadResolver {
	if !agentCreateAttachIsNil(w.Deps.ThreadResolver) {
		return w.Deps.ThreadResolver
	}
	if store := w.createStore(); store != nil {
		if resolver, ok := store.(AgentCreateAttachThreadResolver); ok && !agentCreateAttachIsNil(resolver) {
			return resolver
		}
	}
	return nil
}

// createSendInitial resolves the initial-message sender: the
// explicit func wins; otherwise it is derived from Sender +
// resolver (RequireAgent, empty thread falling back to the agent
// id, then SendMessageToThread with a zero timeout). Nil when
// either half is missing.
func (w AgentCreateWiring) createSendInitial() func(ctx context.Context, agentID, text string) error {
	if w.Deps.SendInitial != nil {
		return w.Deps.SendInitial
	}
	if agentCreateAttachIsNil(w.Deps.Sender) {
		return nil
	}
	resolver := w.createResolver()
	if resolver == nil {
		return nil
	}
	sender := w.Deps.Sender
	return func(ctx context.Context, agentID, text string) error {
		if ctx == nil {
			ctx = context.Background()
		}
		threadID, err := resolver.RequireAgent(ctx, agentID)
		if err != nil {
			return err
		}
		if threadID == "" {
			threadID = agentID
		}
		_, _, _, err = sender.SendMessageToThread(ctx, agentID, threadID, text, 0)
		return err
	}
}

// createLayout resolves the layout store: explicit wins, else the
// extras service's.
func (w AgentCreateWiring) createLayout() *extras.LayoutStore {
	if w.Deps.Layout != nil {
		return w.Deps.Layout
	}
	if w.Deps.Extras != nil {
		return w.Deps.Extras.Layout
	}
	return nil
}

// createAgentExists resolves the roster predicate: explicit
// wins, else the extras service's.
func (w AgentCreateWiring) createAgentExists() func(agentID string) bool {
	if w.Deps.AgentExists != nil {
		return w.Deps.AgentExists
	}
	if w.Deps.Extras != nil {
		return w.Deps.Extras.AgentExists
	}
	return nil
}

// createKnownAgentIDs resolves the roster snapshot reader:
// explicit func wins, else a live read of the extras service's
// KnownAgentIDs field.
func (w AgentCreateWiring) createKnownAgentIDs() func() []string {
	if w.Deps.KnownAgentIDs != nil {
		return w.Deps.KnownAgentIDs
	}
	if svc := w.Deps.Extras; svc != nil {
		return func() []string { return svc.KnownAgentIDs }
	}
	return nil
}

// createOnLayoutAssign resolves the best-effort layout hook: the
// explicit func wins; otherwise it is derived over extras via
// AgentCreateLayoutAssigner. Nil without a layout store or an
// exists predicate (the assign could only fail or panic).
func (w AgentCreateWiring) createOnLayoutAssign() func(agentID string) error {
	if w.Deps.OnLayoutAssign != nil {
		return w.Deps.OnLayoutAssign
	}
	layout := w.createLayout()
	exists := w.createAgentExists()
	if layout == nil || exists == nil {
		return nil
	}
	return AgentCreateLayoutAssigner(layout, exists, w.createKnownAgentIDs())
}

// createOnCreated resolves the post-create hook: explicit wins,
// else OnAgentsChanged (explicit, then the extras service's),
// wrapped to the (ctx, agentID) shape.
func (w AgentCreateWiring) createOnCreated() func(ctx context.Context, agentID string) {
	if w.Deps.OnCreated != nil {
		return w.Deps.OnCreated
	}
	emit := w.Deps.OnAgentsChanged
	if emit == nil && w.Deps.Extras != nil {
		emit = w.Deps.Extras.OnAgentsChanged
	}
	if emit == nil {
		return nil
	}
	return func(ctx context.Context, agentID string) { emit() }
}

// createAgentsRoot resolves the workspace root: explicit wins,
// else <UserData>/agents.
func (w AgentCreateWiring) createAgentsRoot() string {
	if w.Deps.AgentsRoot != "" {
		return w.Deps.AgentsRoot
	}
	if w.Deps.UserData != "" {
		return filepath.Join(w.Deps.UserData, "agents")
	}
	return ""
}

// AgentCreateDeps builds the AgentCreateDeps this wiring owns,
// for a coordinator that prefers passing them into
// WithAgentCreateCapabilities directly. Prefer Attach: it is the
// same derivation plus the nil-router guard.
func (w AgentCreateWiring) AgentCreateDeps() AgentCreateDeps {
	return AgentCreateDeps{
		Store:          w.createStore(),
		Welcome:        w.createWelcome(),
		SendInitial:    w.createSendInitial(),
		OnLayoutAssign: w.createOnLayoutAssign(),
		OnCreated:      w.createOnCreated(),
		AgentsRoot:     w.createAgentsRoot(),
		Defaults:       w.Deps.Defaults,
		Registry:       w.Deps.Registry,
	}
}

// Attach registers POST /v1/agents with the derived deps and
// returns the capability names the attach announced (the four
// creation capabilities with Store+Welcome wired, none
// otherwise) for the daemon log. Call it once at startup AFTER
// WithAgentTailCapabilities (see the file header).
func (w AgentCreateWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	return r.WithAgentCreateCapabilities(w.AgentCreateDeps())
}
