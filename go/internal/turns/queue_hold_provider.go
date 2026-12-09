package turns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Real provider-lifecycle source for queue-hold-v1 /
// queue-hold-sign-in-v1 (lane queue_hold_provider), on top of the pure
// queue.Lifecycle driver and its queue.LifecycleFinal mount.
//
// What the ACP/turns path actually exposes today (no signal is
// fabricated anywhere in this file):
//
//   - Provider process death: acp.Client.PromptBlocks
//     (internal/acp/client.go:812-827) already respawns the agent and
//     retries ONCE on a transport error. A failure that still reaches
//     the turns driver therefore means the process died, was
//     restarted, and died again — or could not spawn at all
//     ("acp: spawn ..." from EnsureStarted, client.go:378, which the
//     internal retry does not cover). It surfaces as a failed
//     TurnResult whose error text carries the host's own transport
//     strings (client.go:860-874 isTransportError needles plus the
//     "prompt failed after restart:" wrapper, client.go:824), and on
//     the daemon's event sink as turn-completed{status:"failed",
//     error:<that text>} (finishTurn, turns.go:731-751). That is a
//     real provider-restart signal for this host: queued deliveries
//     are blocked on a provider process that cannot serve a turn.
//   - Recovery: a turn-completed{status:"completed"} for the agent
//     proves the provider served a full turn; it resets the failure
//     count and clears any raised hold.
//   - NOT signals: interrupted turns (user cancel / deadline say
//     nothing about the provider), refusals and empty replies (the
//     synthetic "turn ended without a reply", turns.go:723, carries
//     no transport text), generic RPC errors ("acp error <code>: ...
//     " — the wire error type is unexported in internal/acp, so no
//     typed code match is possible from here), and the harness
//     "error"/"turn_failed" frame (one code for every cause).
//   - Sign-in: the ACP client exposes NO auth signal — no auth
//     method, no error code, no stopReason (the whole of
//     client.go). Classifying sign-in from provider free-text is
//     therefore gated OFF by default: SignInNeedles is empty unless
//     the coordinator configures exact provider wording captured
//     from a real device turn, and SignInProbe is nil unless the
//     coordinator wires a probe backed by real provider auth state.
//     Without one of those seams this source never raises a sign-in
//     hold and queue-hold-sign-in-v1 stays unannounced.
//
// Two wirings, both honest:
//
//   - Push (recommended): the coordinator binds the mounted
//     *queue.LifecycleFinal as the Sink (it already has exactly
//     Restart/SignInRequired/Recover) and forwards turn events to
//     ObserveEvent from the daemon's existing Emit sink. Holds are
//     stored/emitted by LifecycleFinal with its queued-delivery gate.
//   - Pull: pass this source as LifecycleFinalDeps.Providers; Refresh
//     (or the LifecycleFinal runner) reads ProviderLifecycle below.
//     The source state only moves when events are also observed, so
//     pull alone without ObserveEvent is inert — the coordinator must
//     still forward events. Announcing via the LifecycleFinal attach
//     flips BOTH hold capabilities, so pull wiring is only honest
//     when the sign-in seam is configured too (see
//     teamapi.WithQueueHoldProvider for the split announcer).
//
// Debounce: restart raises only after Threshold CONSECUTIVE transport
// failures with no completed turn in between. The default threshold
// is 1 observed failure because every observed failure already
// survived the ACP client's internal restart-retry (two process
// deaths, or a spawn that never happened); raise it if a flapping
// provider binary proves noisy on device. State changes transition
// exactly once — repeat failures while raised never re-fire the sink.

// QueueHoldProviderSignal is the classification of one turn outcome
// for the provider lifecycle. None means the outcome says nothing
// about the provider (cancel, refusal, generic RPC error, ...).
type QueueHoldProviderSignal int

const (
	// QueueHoldProviderNone: no provider-lifecycle information.
	QueueHoldProviderNone QueueHoldProviderSignal = iota
	// QueueHoldProviderRestart: the provider process died (again)
	// or could not spawn — a restart-class hold.
	QueueHoldProviderRestart
	// QueueHoldProviderSignIn: the provider demands sign-in. Only
	// reachable with a configured seam (needles or probe); the
	// classifier alone never produces it from default deps.
	QueueHoldProviderSignIn
	// QueueHoldProviderRecovered: a turn completed; the provider
	// is serving again.
	QueueHoldProviderRecovered
)

// String renders the signal for logs/tests.
func (s QueueHoldProviderSignal) String() string {
	switch s {
	case QueueHoldProviderRestart:
		return "provider-restart"
	case QueueHoldProviderSignIn:
		return "sign-in"
	case QueueHoldProviderRecovered:
		return "recovered"
	default:
		return "none"
	}
}

// queueHoldProviderTransportNeedles mirrors the host's own transport
// strings: isTransportError (internal/acp/client.go:860-874), the
// restart-retry wrapper (client.go:824), and the spawn failure
// (client.go:378). They are matched case-insensitively against the
// failed turn's error text — the only channel this host exposes (the
// acp wire error type is unexported). Keep this list next to
// isTransportError when either changes.
var queueHoldProviderTransportNeedles = []string{
	"prompt failed after restart",
	"broken pipe",
	"closed the connection",
	"agent not running",
	"initialize failed",
	"session/new failed",
	"acp: spawn",
}

// ClassifyQueueHoldProviderFailure classifies one failed turn's error
// text. Transport-death text (this host's own strings) wins over
// sign-in needles: a dead process has no message worth trusting.
// signInNeedles is the coordinator-configured exact provider wording
// (empty by default = sign-in is never classified here). Matching is
// substring, case-insensitive — the same rule isTransportError
// applies in internal/acp.
func ClassifyQueueHoldProviderFailure(errText string, signInNeedles []string) QueueHoldProviderSignal {
	if errText == "" {
		return QueueHoldProviderNone
	}
	lowered := strings.ToLower(errText)
	for _, needle := range queueHoldProviderTransportNeedles {
		if strings.Contains(lowered, needle) {
			return QueueHoldProviderRestart
		}
	}
	for _, needle := range signInNeedles {
		needle = strings.ToLower(strings.TrimSpace(needle))
		if needle != "" && strings.Contains(lowered, needle) {
			return QueueHoldProviderSignIn
		}
	}
	return QueueHoldProviderNone
}

// ClassifyQueueHoldProviderEvent classifies one driver Event. Only
// turn-completed carries lifecycle information: failed feeds the
// error text to ClassifyQueueHoldProviderFailure, completed is a
// recovery proof, interrupted (and every other type) says nothing
// about the provider.
func ClassifyQueueHoldProviderEvent(ev Event, signInNeedles []string) QueueHoldProviderSignal {
	if ev.Type != "turn-completed" {
		return QueueHoldProviderNone
	}
	switch ev.Status {
	case StatusCompleted:
		return QueueHoldProviderRecovered
	case StatusFailed:
		return ClassifyQueueHoldProviderFailure(ev.Error, signInNeedles)
	default:
		return QueueHoldProviderNone
	}
}

// QueueHoldProviderSink receives hold transitions. *queue.LifecycleFinal
// satisfies it exactly (Restart/SignInRequired/Recover), so the
// coordinator binds the mounted final wiring directly — no adapter
// needed. A nil sink keeps pull mode only (ProviderLifecycle state).
type QueueHoldProviderSink interface {
	Restart(ctx context.Context, agentID, provider string) bool
	SignInRequired(ctx context.Context, agentID, provider string) bool
	Recover(ctx context.Context, agentID string) bool
}

// Compile-time proof the queue final wiring is a valid sink.
var _ QueueHoldProviderSink = (*queue.LifecycleFinal)(nil)

// QueueHoldProviderDeps bundles the injectable seams. Every field is
// optional; the zero deps observe transport deaths for the default
// provider (opencode) in pull mode, unwired for announcement.
type QueueHoldProviderDeps struct {
	// Sink receives transitions (daemon: the mounted
	// *queue.LifecycleFinal). Nil = pull-only state.
	Sink QueueHoldProviderSink
	// ProviderForAgent resolves the provider ref stored in holds
	// (providerForAgent in Bun). Nil means the one provider this
	// host runs (agentEventsFinalProvider). An invalid ref raises
	// nothing (queue.IsProviderID gate, LifecycleFinal parity).
	ProviderForAgent func(agentID string) (string, error)
	// SignInNeedles is the exact provider wording that means
	// sign-in, captured from a real device turn. Empty (default)
	// disables text classification of sign-in entirely.
	SignInNeedles []string
	// SignInProbe, when set, is authoritative for sign-in in pull
	// mode: it must be backed by real provider auth state. A
	// completed turn does not clear a probe-backed sign-in.
	SignInProbe func(ctx context.Context, agentID string) bool
	// Threshold is the consecutive transport failures required to
	// raise the restart hold (<= 0 selects 1; see the file header
	// for why 1 observed failure is already a double death).
	Threshold int
	// Wired asserts the coordinator actually forwards turn events
	// (ObserveEvent from the daemon Emit sink) or drives Refresh.
	// Announcement gates on it (teamapi.WithQueueHoldProvider): a
	// constructed-but-unforwarded source must never announce.
	Wired bool
	// OnTransition, when set, is called after a real state change
	// (raise/clear) with the signal that caused it. Logging/test
	// seam; called without the source lock held.
	OnTransition func(agentID string, sig QueueHoldProviderSignal)
}

// queueHoldProviderAgentState is one agent's observed lifecycle.
type queueHoldProviderAgentState struct {
	failures int  // consecutive transport failures since last completion
	restart  bool // restart hold currently raised (observed state)
	signIn   bool // sign-in hold raised via configured needles
}

// QueueHoldProviderSource adapts turn outcomes into queue hold state:
// it is the queue.ProviderLifecycleSource pull seam and the
// ObserveEvent push observer in one object, so push and pull wiring
// share one state machine (and can never disagree). Safe for
// concurrent use; the zero value observes nothing (use the
// constructor). A nil *QueueHoldProviderSource is safe to call.
type QueueHoldProviderSource struct {
	sink             QueueHoldProviderSink
	providerForAgent func(agentID string) (string, error)
	signInNeedles    []string
	signInProbe      func(ctx context.Context, agentID string) bool
	threshold        int
	wired            bool
	onTransition     func(agentID string, sig QueueHoldProviderSignal)

	mu     sync.Mutex
	states map[string]*queueHoldProviderAgentState
}

// Compile-time proof the source satisfies the queue pull seam.
var _ queue.ProviderLifecycleSource = (*QueueHoldProviderSource)(nil)

// NewQueueHoldProviderSource builds a source from its deps.
func NewQueueHoldProviderSource(deps QueueHoldProviderDeps) *QueueHoldProviderSource {
	threshold := deps.Threshold
	if threshold <= 0 {
		threshold = 1
	}
	needles := make([]string, 0, len(deps.SignInNeedles))
	for _, needle := range deps.SignInNeedles {
		if strings.TrimSpace(needle) != "" {
			needles = append(needles, needle)
		}
	}
	return &QueueHoldProviderSource{
		sink:             deps.Sink,
		providerForAgent: deps.ProviderForAgent,
		signInNeedles:    needles,
		signInProbe:      deps.SignInProbe,
		threshold:        threshold,
		wired:            deps.Wired,
		onTransition:     deps.OnTransition,
		states:           make(map[string]*queueHoldProviderAgentState),
	}
}

// BindSink attaches (or replaces) the transition sink after
// construction — the daemon builds the turns Emit closure before the
// queue final wiring exists, so the coordinator binds here once the
// final is mounted. Nil detaches (pull-only). Safe on a nil source.
func (s *QueueHoldProviderSource) BindSink(sink QueueHoldProviderSink) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = sink
}

// QueueHoldProviderWired reports whether the coordinator asserted
// this source is actually fed (events forwarded or Refresh driven).
// This is the announcement gate for queue-hold-v1.
func (s *QueueHoldProviderSource) QueueHoldProviderWired() bool {
	return s != nil && s.wired
}

// QueueHoldProviderSignInWired reports whether a real sign-in seam
// is configured (probe or captured needles) AND the source is wired.
// This is the announcement gate for queue-hold-sign-in-v1; without
// it the sign-in hold can never appear and must not announce.
func (s *QueueHoldProviderSource) QueueHoldProviderSignInWired() bool {
	if s == nil || !s.wired {
		return false
	}
	return s.signInProbe != nil || len(s.signInNeedles) > 0
}

// providerFor resolves the valid provider ref for one agent: the
// injected seam, else this host's single provider. An invalid ref
// reports "" — callers raise nothing over it.
func (s *QueueHoldProviderSource) providerFor(agentID string) string {
	provider := agentEventsFinalProvider
	if s != nil && s.providerForAgent != nil {
		resolved, err := s.providerForAgent(agentID)
		if err != nil {
			return ""
		}
		provider = resolved
	}
	if !queue.IsProviderID(provider) {
		return ""
	}
	return provider
}

func queueHoldProviderCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// ObserveEvent feeds one driver event into the state machine. The
// daemon calls it from the existing Emit sink for every event;
// non-turn-completed and unclassified outcomes are no-ops. Sink
// transitions fire outside the source lock, exactly once per real
// state change.
func (s *QueueHoldProviderSource) ObserveEvent(ctx context.Context, ev Event) {
	if s == nil || ev.AgentID == "" {
		return
	}
	sig := ClassifyQueueHoldProviderEvent(ev, s.signInNeedles)
	s.apply(ctx, ev.AgentID, sig)
}

// ObserveTurnResult feeds one finished turn (the Wait-path seam for
// coordinators that hold TurnResults instead of events). Context
// cancellation/deadline classifies as none even when the error text
// incidentally contains a transport needle, matching the interrupted
// rule in runTurn (turns.go:688).
func (s *QueueHoldProviderSource) ObserveTurnResult(ctx context.Context, agentID string, result TurnResult) {
	if s == nil || agentID == "" {
		return
	}
	var sig QueueHoldProviderSignal
	switch {
	case result.Status == StatusCompleted:
		sig = QueueHoldProviderRecovered
	case result.Status == StatusFailed:
		if result.Err != nil && !errors.Is(result.Err, context.Canceled) && !errors.Is(result.Err, context.DeadlineExceeded) {
			sig = ClassifyQueueHoldProviderFailure(result.Err.Error(), s.signInNeedles)
		}
	default:
		sig = QueueHoldProviderNone
	}
	s.apply(ctx, agentID, sig)
}

// apply folds one classified signal into the agent state and fires
// the resulting transition (sink + callback) outside the lock.
func (s *QueueHoldProviderSource) apply(ctx context.Context, agentID string, sig QueueHoldProviderSignal) {
	if sig == QueueHoldProviderNone {
		return
	}
	ctx = queueHoldProviderCtx(ctx)
	provider := s.providerFor(agentID)

	s.mu.Lock()
	state := s.states[agentID]
	if state == nil {
		state = &queueHoldProviderAgentState{}
		s.states[agentID] = state
	}
	var transition QueueHoldProviderSignal
	var raiseRestart, raiseSignIn, recover bool
	switch sig {
	case QueueHoldProviderRestart:
		state.failures++
		if state.failures >= s.threshold && !state.restart && provider != "" {
			state.restart = true
			raiseRestart = true
			transition = QueueHoldProviderRestart
		}
	case QueueHoldProviderSignIn:
		if provider != "" && !state.signIn {
			state.signIn = true
			raiseSignIn = true
			transition = QueueHoldProviderSignIn
		}
	case QueueHoldProviderRecovered:
		state.failures = 0
		had := state.restart || state.signIn
		state.restart = false
		state.signIn = false
		if had {
			recover = true
			transition = QueueHoldProviderRecovered
		}
	}
	sink := s.sink
	onTransition := s.onTransition
	s.mu.Unlock()

	if transition == QueueHoldProviderNone {
		return
	}
	switch {
	case raiseRestart && sink != nil:
		sink.Restart(ctx, agentID, provider)
	case raiseSignIn && sink != nil:
		sink.SignInRequired(ctx, agentID, provider)
	case recover && sink != nil:
		sink.Recover(ctx, agentID)
	}
	if onTransition != nil {
		onTransition(agentID, transition)
	}
}

// ProviderLifecycle implements queue.ProviderLifecycleSource (pull):
// the observed restart/sign-in state for one agent. Sign-in comes
// from the probe when configured (authoritative — a completed turn
// does not clear it), else from needle-raised state. An empty agent
// id is ErrLifecycleInvalid (queue.ErrLifecycleInvalid); an unknown
// agent reads its provider with no holds (never invented state).
func (s *QueueHoldProviderSource) ProviderLifecycle(ctx context.Context, agentID string) (queue.ProviderLifecycleState, error) {
	if agentID == "" {
		return queue.ProviderLifecycleState{}, fmt.Errorf("%w: empty agent id", queue.ErrLifecycleInvalid)
	}
	if s == nil {
		return queue.ProviderLifecycleState{
			Provider: agentEventsFinalProvider,
		}, nil
	}
	s.mu.Lock()
	state := s.states[agentID]
	var restart, signIn bool
	if state != nil {
		restart = state.restart
		signIn = state.signIn
	}
	s.mu.Unlock()
	if s.signInProbe != nil {
		// Authoritative even over needle-raised state: the probe
		// is backed by real provider auth state.
		signIn = s.signInProbe(queueHoldProviderCtx(ctx), agentID)
	}
	return queue.ProviderLifecycleState{
		Provider:             s.providerFor(agentID),
		ReplacingCLI:         restart,
		StoppedTurnBlocks:    false,
		AwaitsEndpointReload: false,
		SignInRequired:       signIn,
	}, nil
}

// LifecycleFinalDeps returns deps with this source bound as the pull
// Providers source — the one-line wiring for the pull path:
//
//	final := queue.NewLifecycleFinal(source.LifecycleFinalDeps(deps))
//
// Pull-only awareness: LifecycleFinal.HoldAnnounceable flips BOTH
// hold capabilities, so use this only when the sign-in seam is also
// configured; otherwise keep Providers nil and let push + the
// teamapi attach announce per-arm.
func (s *QueueHoldProviderSource) LifecycleFinalDeps(deps queue.LifecycleFinalDeps) queue.LifecycleFinalDeps {
	if s != nil && deps.Providers == nil {
		deps.Providers = s
	}
	return deps
}
