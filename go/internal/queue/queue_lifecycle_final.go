package queue

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Final wiring for the route-less lifecycle capabilities
// queue-hold-v1, queue-hold-sign-in-v1, queue-welcome-v1,
// agent-welcome-v1 and member-leave-v1 (lane queue_lifecycle_final,
// on top of the pure Lifecycle driver in lifecycle.go).
//
// Lifecycle (lifecycle.go) is the mechanism: Bun-precedence hold
// projection, welcome/member delegation, queued-gated emit hook. This
// file is the assembly the coordinator mounts once at startup over the
// daemon's real producers:
//
//   - Runtime: the daemon's *queue.Runtime (d.queue).
//   - Providers: a ProviderLifecycleSource backed by REAL provider
//     restart/sign-in signals. This host has none today (single
//     opencode provider, one fresh ACP client per turn — no
//     isReplacingCli / awaitsEndpointReload / stoppedTurnBlocks /
//     ownChatHold equivalents), so the coordinator passes nil and the
//     hold pair stays UNANNOUNCED and unapplied. The direct callbacks
//     (Restart/SignInRequired/Recover/CancelSignIn) exist for the day
//     a real lifecycle signal lands; nothing here fabricates one.
//   - WelcomePending/WelcomeDelivery: the turns driver (d.turns)
//     satisfies both seams exactly (IsWelcomePending /
//     DeliverWelcome / SkipWelcome). The creation caller is real:
//     POST /v1/agents (teamapi agent_create attach, wired in the
//     daemon with Welcome: d.turns) calls DeliverWelcome when the
//     peer claimed agent-welcome-v1. CreationWired records that
//     attach; without it the welcome pair must not announce even
//     though the delivery seam exists.
//   - MemberLeave: a queue.MemberLeaveSource over a writable member
//     store. The teamapi lane ships one over the host team file
//     (see teamapi/queue_lifecycle_final.go); nil keeps
//     member-leave-v1 unannounced and unserved.
//   - Emit: the daemon-shaped queue-changed emitter
//     (Daemon.emitQueueChanged: func(agentID string, snap Snapshot)).
//     The hook fires only after a stored hold actually changed AND
//     the agent has a queued delivery (lifecycle.go emitIfQueued,
//     Bun mailbox-sync.ts:247-251 parity), and the snapshot handed
//     over is LifecycleSnapshot (SnapshotWithExtHold — both hold
//     reasons projected) validated through ChangedEventFor, so an
//     invalid agent id emits nothing. Emit must be safe for
//     concurrent use (the daemon's is).
//
// Refresh is pull-based (ProviderLifecycleSource is a probe), so
// Run/Start poll it on RefreshInterval for a roster supplied by the
// coordinator. Polling is not a producer: with no Providers source
// Run answers ErrLifecycleUnavailable immediately instead of
// pretending to watch anything. Every goroutine here has one exit:
// Run returns when ctx is done (Start/Stop own the cancel func and a
// done channel so the daemon can wait for the exit).

// DefaultLifecycleFinalRefreshInterval is the poll cadence Run/Start
// use when LifecycleFinalDeps.RefreshInterval is not positive. It
// only bounds how stale a stored hold can be when the provider source
// is pull-based; event-driven coordinators call Refresh directly and
// ignore the runner entirely.
const DefaultLifecycleFinalRefreshInterval = 5 * time.Second

// ProviderLifecycleSourceFunc adapts a plain function to
// ProviderLifecycleSource (the coordinator's signal adapter shape).
type ProviderLifecycleSourceFunc func(ctx context.Context, agentID string) (ProviderLifecycleState, error)

// ProviderLifecycle implements ProviderLifecycleSource.
func (f ProviderLifecycleSourceFunc) ProviderLifecycle(ctx context.Context, agentID string) (ProviderLifecycleState, error) {
	if f == nil {
		return ProviderLifecycleState{}, ErrLifecycleUnavailable
	}
	return f(ctx, agentID)
}

// WelcomePendingSourceFunc adapts a plain function to
// WelcomePendingSource.
type WelcomePendingSourceFunc func(agentID string) bool

// IsWelcomePending implements WelcomePendingSource.
func (f WelcomePendingSourceFunc) IsWelcomePending(agentID string) bool {
	if f == nil {
		return false
	}
	return f(agentID)
}

// MemberLeaveSourceFunc adapts a plain function to
// MemberLeaveSource.
type MemberLeaveSourceFunc func(ctx context.Context, memberID string) error

// LeaveTeam implements MemberLeaveSource.
func (f MemberLeaveSourceFunc) LeaveTeam(ctx context.Context, memberID string) error {
	if f == nil {
		return ErrLifecycleUnavailable
	}
	return f(ctx, memberID)
}

// LifecycleFinalEmitter is the daemon-shaped queue-changed sink
// (Daemon.emitQueueChanged). It receives the lifecycle snapshot
// (ext-hold projection) for one agent whose stored hold changed.
type LifecycleFinalEmitter func(agentID string, snap Snapshot)

// LifecycleFinalDeps bundles every real producer the final wiring
// mounts. Every field is optional and nil means "this producer does
// not exist on this host yet": the matching surface stays honest and
// unannounced (see the file header).
type LifecycleFinalDeps struct {
	Runtime         *Runtime
	Providers       ProviderLifecycleSource
	WelcomePending  WelcomePendingSource
	WelcomeDelivery WelcomeDeliverySource
	MemberLeave     MemberLeaveSource
	// Emit receives queue-changed snapshots after hold transitions
	// (daemon: d.emitQueueChanged). Nil discards events; holds are
	// still stored and projected on the next snapshot read.
	Emit LifecycleFinalEmitter
	// CreationWired asserts the agent-creation caller that delivers
	// welcomes is attached (daemon: the teamapi agent-create attach
	// with Welcome: d.turns has run). It gates the welcome pair at
	// this final layer on top of the queue-level delivery guard:
	// without the creation route a welcome can never be produced in
	// production, however real the delivery seam is.
	CreationWired bool
	// RefreshInterval is the Run/Start poll cadence (<= 0 selects
	// DefaultLifecycleFinalRefreshInterval).
	RefreshInterval time.Duration
	// OnError receives per-agent Refresh failures from RefreshAll
	// and Run (agentID "" for runner-level failures). Nil discards;
	// RefreshAll still returns the first error to its caller.
	OnError func(agentID string, err error)
}

// LifecycleFinal is the mounted lifecycle wiring. It is immutable
// after construction except for the Start/Stop runner state. The
// zero value and a nil *LifecycleFinal are safe to call: every method
// answers honestly (no-op / ErrLifecycleUnavailable / false) instead
// of panicking — the daemon may hold one from boot.
type LifecycleFinal struct {
	lc            *Lifecycle
	creationWired bool
	interval      time.Duration
	onError       func(agentID string, err error)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewLifecycleFinal mounts the pure Lifecycle driver over deps and
// routes its queued-gated changed hook to deps.Emit through
// ChangedEventFor validation.
func NewLifecycleFinal(deps LifecycleFinalDeps) *LifecycleFinal {
	emit := deps.Emit
	var lc *Lifecycle
	hook := func(ctx context.Context, agentID string) {
		if emit == nil || lc == nil {
			return
		}
		if ev, ok := lc.ChangedEventFor(ctx, agentID); ok {
			emit(agentID, ev.Snapshot)
		}
	}
	lc = NewLifecycle(LifecycleDeps{
		Runtime:         deps.Runtime,
		Providers:       deps.Providers,
		WelcomePending:  deps.WelcomePending,
		WelcomeDelivery: deps.WelcomeDelivery,
		MemberLeave:     deps.MemberLeave,
		OnQueueChanged:  hook,
	})
	interval := deps.RefreshInterval
	if interval <= 0 {
		interval = DefaultLifecycleFinalRefreshInterval
	}
	return &LifecycleFinal{
		lc:            lc,
		creationWired: deps.CreationWired,
		interval:      interval,
		onError:       deps.OnError,
	}
}

// Lifecycle returns the underlying pure driver (ChangedEventFor,
// LifecycleSnapshot, the announce guards of the queue seam). It
// returns nil on a nil receiver; on a zero LifecycleFinal it returns
// a usable empty driver.
func (f *LifecycleFinal) Lifecycle() *Lifecycle {
	if f == nil {
		return nil
	}
	if f.lc != nil {
		return f.lc
	}
	return NewLifecycle(LifecycleDeps{})
}

func (f *LifecycleFinal) driver() *Lifecycle {
	if f == nil {
		return nil
	}
	return f.lc
}

func (f *LifecycleFinal) reportError(agentID string, err error) {
	if f != nil && f.onError != nil && err != nil {
		f.onError(agentID, err)
	}
}

// --- hold application --------------------------------------------------------

// Refresh recomputes one agent's stored hold from the injected
// provider source (ApplyProviderLifecycle): restart wins over
// sign-in, a recovered provider clears, and the emitter fires only
// on a real change with a queued delivery. Without a Runtime or a
// Providers source it changes nothing: ErrLifecycleUnavailable. A
// source error changes nothing and is preserved for errors.Is.
func (f *LifecycleFinal) Refresh(ctx context.Context, agentID string) (bool, error) {
	lc := f.driver()
	if lc == nil {
		if agentID == "" {
			return false, fmt.Errorf("%w: empty agent id", ErrLifecycleInvalid)
		}
		return false, ErrLifecycleUnavailable
	}
	return lc.ApplyProviderLifecycle(ctx, agentID)
}

// RefreshAll refreshes each agent once, in order, de-duplicated by
// first occurrence (a roster may repeat an id). It continues past a
// per-agent failure, reporting each to OnError, and returns the
// number of agents whose stored hold changed plus the FIRST error
// encountered (nil when every refresh succeeded). An empty agent id
// counts as a failure (ErrLifecycleInvalid via Refresh) without
// stopping the sweep.
func (f *LifecycleFinal) RefreshAll(ctx context.Context, agentIDs []string) (int, error) {
	seen := make(map[string]bool, len(agentIDs))
	changed := 0
	var firstErr error
	for _, agentID := range agentIDs {
		if seen[agentID] {
			continue
		}
		seen[agentID] = true
		didChange, err := f.Refresh(ctx, agentID)
		if err != nil {
			f.reportError(agentID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if didChange {
			changed++
		}
	}
	return changed, firstErr
}

// Restart records a provider-restart hold from a direct lifecycle
// callback (Lifecycle.ProviderRestarting). False when nothing
// changed (same hold stored, invalid provider/agent, no Runtime).
func (f *LifecycleFinal) Restart(ctx context.Context, agentID, provider string) bool {
	if lc := f.driver(); lc != nil {
		return lc.ProviderRestarting(ctx, agentID, provider)
	}
	return false
}

// SignInRequired records a sign-in hold from a direct lifecycle
// callback. Bun precedence applies: a stored restart hold still
// wins (only a Refresh recompute may replace restart with sign-in).
func (f *LifecycleFinal) SignInRequired(ctx context.Context, agentID, provider string) bool {
	if lc := f.driver(); lc != nil {
		return lc.ProviderSignInRequired(ctx, agentID, provider)
	}
	return false
}

// Recover clears any stored hold: the provider lifecycle ended
// (restart finished and sign-in no longer required).
func (f *LifecycleFinal) Recover(ctx context.Context, agentID string) bool {
	if lc := f.driver(); lc != nil {
		return lc.ProviderRecovered(ctx, agentID)
	}
	return false
}

// CancelSignIn clears only a sign-in hold (a stored restart hold
// survives, SetSignInHold/ClearSignInHold parity).
func (f *LifecycleFinal) CancelSignIn(ctx context.Context, agentID string) bool {
	if lc := f.driver(); lc != nil {
		return lc.SignInCompleted(ctx, agentID)
	}
	return false
}

// Snapshot returns the agent snapshot with the stored hold projected
// under both known reasons (queued-delivery gate included).
func (f *LifecycleFinal) Snapshot(ctx context.Context, agentID string) Snapshot {
	if lc := f.driver(); lc != nil {
		return lc.LifecycleSnapshot(ctx, agentID)
	}
	return Snapshot{AgentID: agentID, BotID: agentID, Deliveries: []Delivery{}}
}

// --- welcome / member delegation --------------------------------------------

// WelcomePending reports whether a welcome pends for the agent
// (injected source authoritative, queue scan otherwise).
func (f *LifecycleFinal) WelcomePending(ctx context.Context, agentID string) bool {
	if lc := f.driver(); lc != nil {
		return lc.WelcomePending(ctx, agentID)
	}
	return false
}

// DeliverWelcome delegates to the injected welcome producer
// (daemon: d.turns). Empty agent/blank text is ErrLifecycleInvalid;
// a missing producer is ErrLifecycleUnavailable.
func (f *LifecycleFinal) DeliverWelcome(ctx context.Context, agentID, text string) (string, bool, error) {
	if lc := f.driver(); lc != nil {
		return lc.DeliverWelcome(ctx, agentID, text)
	}
	return "", false, ErrLifecycleUnavailable
}

// SkipWelcome applies the welcome skip through the injected
// producer. False when nothing was skipped.
func (f *LifecycleFinal) SkipWelcome(agentID string) bool {
	if lc := f.driver(); lc != nil {
		return lc.SkipWelcome(agentID)
	}
	return false
}

// LeaveTeam delegates member removal to the injected member store.
// Empty member id is ErrLifecycleInvalid; a missing store is
// ErrLifecycleUnavailable; a store error is preserved via %w.
func (f *LifecycleFinal) LeaveTeam(ctx context.Context, memberID string) error {
	if lc := f.driver(); lc != nil {
		return lc.LeaveTeam(ctx, memberID)
	}
	if memberID == "" {
		return fmt.Errorf("%w: empty member id", ErrLifecycleInvalid)
	}
	return ErrLifecycleUnavailable
}

// --- announcement guards (final layer) ---------------------------------------

// HoldAnnounceable reports whether a Providers source is wired — the
// only condition under which queue-hold-v1 and
// queue-hold-sign-in-v1 may announce. Without a real provider
// restart/sign-in signal both stays gated, exactly as today.
func (f *LifecycleFinal) HoldAnnounceable() bool {
	if lc := f.driver(); lc != nil {
		return len(lc.HoldCapabilities()) > 0
	}
	return false
}

// WelcomeAnnounceable reports whether the welcome pair may announce
// at this final layer: a WelcomeDelivery producer is wired (queue
// guard) AND CreationWired asserts the agent-creation caller that
// delivers welcomes is attached. Delivery alone (turns driver
// present, creation route absent) never announces.
func (f *LifecycleFinal) WelcomeAnnounceable() bool {
	if f == nil || !f.creationWired {
		return false
	}
	if lc := f.driver(); lc != nil {
		return len(lc.WelcomeCapabilities()) > 0
	}
	return false
}

// MemberLeaveAnnounceable reports whether a MemberLeave source is
// wired behind the (route-bearing) member-leave-v1 capability.
func (f *LifecycleFinal) MemberLeaveAnnounceable() bool {
	if lc := f.driver(); lc != nil {
		return lc.MemberLeaveAnnounceable()
	}
	return false
}

// AnnounceableCapabilities is the final-layer union of the guards
// above, in fixed order (hold pair, welcome pair, member-leave).
// Nil when no producer is complete — the state of a bare daemon
// today except for the already-announced welcome pair, which this
// layer re-asserts only when CreationWired is set. A fresh slice is
// returned on every call.
func (f *LifecycleFinal) AnnounceableCapabilities() []string {
	var out []string
	if f.HoldAnnounceable() {
		out = append(out, LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability)
	}
	if f.WelcomeAnnounceable() {
		out = append(out, LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability)
	}
	if f.MemberLeaveAnnounceable() {
		out = append(out, LifecycleMemberLeaveCapability)
	}
	return out
}

// --- runner ------------------------------------------------------------------

// Run refreshes the roster from listAgents once immediately, then on
// every RefreshInterval tick, until ctx is done; it then returns
// ctx.Err(). Per-agent failures go to OnError and never stop the
// loop. Run blocks: callers that need it asynchronous own the
// goroutine (or use Start). Without a Providers source Run returns
// ErrLifecycleUnavailable at once — polling a producer that does not
// exist would be theater. A nil listAgents refreshes nobody (the
// loop still drains ctx so Start/Stop semantics stay uniform).
func (f *LifecycleFinal) Run(ctx context.Context, listAgents func() []string) error {
	if !f.HoldAnnounceable() {
		return ErrLifecycleUnavailable
	}
	ctx = lifecycleCtx(ctx)
	interval := DefaultLifecycleFinalRefreshInterval
	if f != nil && f.interval > 0 {
		interval = f.interval
	}
	refresh := func() {
		if listAgents == nil {
			return
		}
		_, _ = f.RefreshAll(ctx, listAgents())
	}
	refresh()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			refresh()
		}
	}
}

// Start launches Run in its own goroutine under a context derived
// from ctx and returns a done channel closed when Run exits.
// Calling Start twice returns the same done channel and starts no
// second goroutine; Stop cancels the runner. Runner failures that
// are not context cancellation are reported to OnError with an empty
// agent id. The caller must eventually Stop (or cancel ctx) — the
// goroutine's only exits are ctx cancellation.
func (f *LifecycleFinal) Start(ctx context.Context, listAgents func() []string) <-chan struct{} {
	if f == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done != nil {
		return f.done
	}
	runCtx, cancel := context.WithCancel(lifecycleCtx(ctx))
	done := make(chan struct{})
	f.cancel = cancel
	f.done = done
	go func() {
		defer close(done)
		if err := f.Run(runCtx, listAgents); err != nil && ctxErrIs(err, runCtx) == false {
			f.reportError("", err)
		}
	}()
	return done
}

// Stop cancels a runner started by Start. It is idempotent and safe
// on a never-started or nil receiver. It does not wait: read the
// done channel from Start to await the goroutine's exit.
func (f *LifecycleFinal) Stop() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancel != nil {
		f.cancel()
	}
}

// ctxErrIs reports whether err is the runner context's own
// cancellation (the normal Stop path, not a failure to report).
func ctxErrIs(err error, ctx context.Context) bool {
	return err != nil && ctx.Err() != nil && err == ctx.Err()
}
