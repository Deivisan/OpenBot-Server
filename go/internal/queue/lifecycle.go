package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Lifecycle seam for the route-less capability surfaces
// queue-hold-v1, queue-hold-sign-in-v1, queue-welcome-v1,
// agent-welcome-v1 and member-leave-v1 (fork pin 5221b9a222).
//
// This file is a pure driver: it translates injected lifecycle
// signals into the hold state the snapshot projections already know
// how to render (SetRestart/SetSignInHold/ClearHold and
// SnapshotWithExtHold), and it delegates welcome delivery and member
// removal to injected sources. It registers NO route and announces
// NO capability — the manifest lives in internal/teamapi, whose
// gates (ApplyQueueHoldForPeer, ApplyQueueWelcomeForPeer,
// WireQueueChangedForPeer, WireQueueEventWelcomeForPeer) already
// decide what may leave the host per peer. Announceable* below are
// activation guards for the coordinator: a capability is listed
// only when the producer behind it is actually wired.
//
// Bun semantics this mirrors (read-only fork src/):
//
//   - Hold precedence (backend/agent-service.ts:1577-1580):
//     channel queueHold (oneTurnAtATime tasks) ?? #providerRestartHold
//     ?? #signInHold. The channel hold carries no queue-hold-v1
//     reason (contracts queue-hold-v1.ts: module V1_REASONS is only
//     "provider-restart"; SIGN_IN_REASONS adds "sign-in"), so it is
//     deliberately NOT modeled here — LifecycleHoldFor implements
//     restart ?? sign-in only.
//   - #providerRestartHold (agent-service.ts:7379-7389):
//     providerForAgent(agent) exists AND (providers.isReplacingCli
//     (provider) || drain.awaitsEndpointReload(agentId) ||
//     #stoppedTurnBlocks(agentId)). #signInHold (:7408-7412):
//     drain.ownChatHold(agentId) === "sign-in"
//     (backend/agent/drain-scheduler.ts:532).
//   - MailboxSync.withHold (backend/agent/mailbox-sync.ts:247-251)
//     attaches a hold only when some delivery is `queued`, and
//     #emitProviderQueues (agent-service.ts:7370-7376) emits
//     queue-changed only for agents with queued deliveries. The
//     queued gate lives in SnapshotWithExtHold; the emit gate lives
//     in emitIfQueued below.
//   - Welcome: route-agents.ts:260-263 passes welcome=true to
//     createAgent when the peer claimed agent-welcome-v1;
//     agent-service.ts:4015-4077 enqueues the initial message
//     flagged welcome; mailbox-store.ts:71 defines the pending
//     statuses {queued, starting, running} and :984-999 sets
//     QueueSnapshot.welcome while such a delivery pends. On this
//     host the turns driver stamps queued welcomes with a
//     {"welcome":true} body marker (internal/turns DeliverWelcome);
//     the queue mirror's column rebuild drops that marker on
//     restart, so the queue-derived pending scan below is an
//     in-memory producer only — a running welcome turn is visible
//     solely through WelcomePendingSource.
//   - Member leave: contracts current.ts:371 (member-leave-v1) and
//     team-api-routes.ts:41 (POST /v1/team/leave);
//     route-team.ts:71-74 removes the requesting member and answers
//     204. This host has no writable member store, so the route
//     itself stays unserved and unannounced; MemberLeaveSource is
//     the seam the team/daemon lane fills.
//
// Activation conditions (all must hold before the coordinator
// flips any manifest entry): a ProviderLifecycleSource backed by a
// real provider CLI replace/reload/sign-in signal for the hold
// pair; a WelcomeDeliverySource backed by the agent-creation caller
// (POST /v1/agents) for agent-welcome-v1 + queue-welcome-v1; a
// MemberLeaveSource backed by a writable member store for
// member-leave-v1. Until then every method here is honest-no-op:
// no state change, no event, ErrLifecycleUnavailable where an
// error is returned, and Announceable* empty. The zero Lifecycle
// (and even a nil *Lifecycle) is safe to call.

// Capability names, matching the teamapi constants of the same
// strings (queue_hold.go, welcome_naming.go, baseline_caps_ext.go).
// They are redeclared here because teamapi imports queue (queue
// cannot import teamapi); the coordinator must assert equality if
// it wires Announceable* into the manifest.
const (
	LifecycleQueueHoldCapability       = "queue-hold-v1"
	LifecycleQueueHoldSignInCapability = "queue-hold-sign-in-v1"
	LifecycleAgentWelcomeCapability    = "agent-welcome-v1"
	LifecycleQueueWelcomeCapability    = "queue-welcome-v1"
	LifecycleMemberLeaveCapability     = "member-leave-v1"
)

// Lifecycle errors. Coordinator mapping hints: ErrLifecycleInvalid
// -> 400, ErrLifecycleUnavailable -> the surface stays unserved
// (404 for a route, empty flag/hold for a projection),
// ErrLifecycleNotFound (returned by sources, preserved through the
// %w wraps here) -> 404.
var (
	ErrLifecycleUnavailable = errors.New("queue: lifecycle source unavailable")
	ErrLifecycleInvalid     = errors.New("queue: invalid lifecycle input")
	ErrLifecycleNotFound    = errors.New("queue: lifecycle target not found")
)

// ProviderLifecycleState is one agent's provider signals at one
// instant — the injectable half of Bun #providerRestartHold and
// #signInHold. The bool for sign-in simplifies Bun's
// ownChatHold(agentId) === "sign-in" string compare
// (drain-scheduler.ts:532); the source adapter the coordinator
// writes must perform that exact compare against its drain state.
type ProviderLifecycleState struct {
	// Provider is providerForAgent(agent) (a valid provider ref).
	Provider             string
	ReplacingCLI         bool // providers.isReplacingCli(provider)
	AwaitsEndpointReload bool // drain.awaitsEndpointReload(agentId)
	StoppedTurnBlocks    bool // #stoppedTurnBlocks(agentId)
	SignInRequired       bool // drain.ownChatHold(agentId) == "sign-in"
}

// ProviderLifecycleSource reports the current provider signals for
// one agent. Implementations may return ErrLifecycleNotFound for an
// unknown agent; ApplyProviderLifecycle preserves it.
type ProviderLifecycleSource interface {
	ProviderLifecycle(ctx context.Context, agentID string) (ProviderLifecycleState, error)
}

// WelcomePendingSource is the pending-welcome probe (the turns
// driver's IsWelcomePending shape). When wired it is authoritative
// — it also sees a running welcome turn, which the queue cannot.
type WelcomePendingSource interface {
	IsWelcomePending(agentID string) bool
}

// WelcomeDeliverySource is the welcome producer seam (the turns
// driver's DeliverWelcome/SkipWelcome shape): DeliverWelcome
// returns the started turn id, or ("", true, nil) when queued, or
// ("", false, nil) when already delivered/skipped.
type WelcomeDeliverySource interface {
	DeliverWelcome(ctx context.Context, agentID, text string) (turnID string, queued bool, err error)
	SkipWelcome(agentID string) bool
}

// MemberLeaveSource removes one member (Bun store.removeMember +
// session revoke). The queue driver only delegates and validates.
type MemberLeaveSource interface {
	LeaveTeam(ctx context.Context, memberID string) error
}

// LifecycleChangedHook fires after a lifecycle transition changed
// an agent's stored hold (and the agent has a queued delivery —
// the Bun emit gate). The coordinator's hook emits the peer-gated
// queue-changed event (ChangedEventFor builds the un-gated event;
// teamapi.WireQueueChangedForPeer/WireQueueEventWelcomeForPeer gate
// it per peer). The hook is called without any queue lock held, so
// it may safely read snapshots.
type LifecycleChangedHook func(ctx context.Context, agentID string)

// LifecycleDeps bundles every injectable source. Every field is
// optional: nil means that producer does not exist on this host
// yet, and the matching methods answer honestly instead of
// inventing state.
type LifecycleDeps struct {
	Runtime         *Runtime
	Providers       ProviderLifecycleSource
	WelcomePending  WelcomePendingSource
	WelcomeDelivery WelcomeDeliverySource
	MemberLeave     MemberLeaveSource
	OnQueueChanged  LifecycleChangedHook
}

// Lifecycle is the pure lifecycle driver over one Runtime. It is
// immutable after construction; the sources and the Runtime carry
// their own synchronization.
type Lifecycle struct {
	rt              *Runtime
	providers       ProviderLifecycleSource
	welcomePending  WelcomePendingSource
	welcomeDelivery WelcomeDeliverySource
	memberLeave     MemberLeaveSource
	onQueueChanged  LifecycleChangedHook
}

// NewLifecycle builds a driver from its deps. A zero-value
// Lifecycle is equally usable (every producer absent).
func NewLifecycle(deps LifecycleDeps) *Lifecycle {
	return &Lifecycle{
		rt:              deps.Runtime,
		providers:       deps.Providers,
		welcomePending:  deps.WelcomePending,
		welcomeDelivery: deps.WelcomeDelivery,
		memberLeave:     deps.MemberLeave,
		onQueueChanged:  deps.OnQueueChanged,
	}
}

func (l *Lifecycle) runtime() *Runtime {
	if l == nil {
		return nil
	}
	return l.rt
}

func (l *Lifecycle) providerSource() ProviderLifecycleSource {
	if l == nil {
		return nil
	}
	return l.providers
}

func (l *Lifecycle) welcomePendingSource() WelcomePendingSource {
	if l == nil {
		return nil
	}
	return l.welcomePending
}

func (l *Lifecycle) welcomeDeliverySource() WelcomeDeliverySource {
	if l == nil {
		return nil
	}
	return l.welcomeDelivery
}

func (l *Lifecycle) memberLeaveSource() MemberLeaveSource {
	if l == nil {
		return nil
	}
	return l.memberLeave
}

func (l *Lifecycle) changedHook() LifecycleChangedHook {
	if l == nil {
		return nil
	}
	return l.onQueueChanged
}

// lifecycleCtx keeps a nil ctx from panicking inside a source; a
// nil context is a caller bug, but the driver must never panic
// over one (golang-context: propagate the caller's ctx).
func lifecycleCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// providerRestartBlocked reports the Bun #providerRestartHold
// signal disjunction.
func providerRestartBlocked(state ProviderLifecycleState) bool {
	return state.ReplacingCLI || state.AwaitsEndpointReload || state.StoppedTurnBlocks
}

// LifecycleHoldFor projects one provider state onto the stored
// hold value, Bun precedence: provider-restart (any restart
// signal) wins over sign-in. An invalid provider ref projects
// nothing — projectHold would drop it on read anyway, and storing
// it would poison the sign-in precedence in SetSignInHold.
func LifecycleHoldFor(state ProviderLifecycleState) (map[string]any, bool) {
	if !IsProviderID(state.Provider) {
		return nil, false
	}
	if providerRestartBlocked(state) {
		return map[string]any{"reason": HoldProviderRestart, "provider": state.Provider}, true
	}
	if state.SignInRequired {
		return map[string]any{"reason": HoldSignIn, "provider": state.Provider}, true
	}
	return nil, false
}

// holdKeyOf reads one agent's stored hold as a comparable
// (reason, provider, ok) triple. rt must be non-nil.
func holdKeyOf(rt *Runtime, agentID string) (string, string, bool) {
	hold, ok := rt.CurrentHold(agentID)
	if !ok {
		return "", "", false
	}
	reason, _ := hold["reason"].(string)
	provider, _ := hold["provider"].(string)
	return reason, provider, true
}

// applyTargetHold stores target (or clears when ok is false) and
// reports whether the stored hold actually changed. A sign-in
// target clears first: SetSignInHold alone is a no-op while a
// restart hold is stored, which would lose a restart->sign-in
// transition.
func (l *Lifecycle) applyTargetHold(agentID string, target map[string]any, ok bool) bool {
	rt := l.runtime()
	if rt == nil || agentID == "" {
		return false
	}
	beforeReason, beforeProvider, beforeOK := holdKeyOf(rt, agentID)
	if ok {
		reason, _ := target["reason"].(string)
		provider, _ := target["provider"].(string)
		if reason == HoldProviderRestart {
			rt.SetRestart(agentID, provider)
		} else {
			rt.ClearHold(agentID)
			rt.SetSignInHold(agentID, provider)
		}
	} else {
		rt.ClearHold(agentID)
	}
	afterReason, afterProvider, afterOK := holdKeyOf(rt, agentID)
	return beforeOK != afterOK || beforeReason != afterReason || beforeProvider != afterProvider
}

// emitIfQueued fires the changed hook only when the agent has a
// queued delivery (SnapshotWithExtHold would gate the hold itself
// the same way, so this only saves a pointless event).
func (l *Lifecycle) emitIfQueued(ctx context.Context, agentID string) {
	hook := l.changedHook()
	rt := l.runtime()
	if hook == nil || rt == nil {
		return
	}
	for _, delivery := range rt.Snapshot(ctx, agentID).Deliveries {
		if delivery.Status == StatusQueued {
			hook(ctx, agentID)
			return
		}
	}
}

// finishChanged emits (when queued) and returns changed.
func (l *Lifecycle) finishChanged(ctx context.Context, agentID string, changed bool) bool {
	if changed {
		l.emitIfQueued(ctx, agentID)
	}
	return changed
}

// ApplyProviderLifecycle reads the injected provider state for one
// agent and rewrites its stored hold to match, firing
// OnQueueChanged when the hold changed and a delivery is queued.
// Without a Runtime or a Providers source it changes nothing and
// returns ErrLifecycleUnavailable. A source error changes nothing
// and is preserved for errors.Is.
func (l *Lifecycle) ApplyProviderLifecycle(ctx context.Context, agentID string) (bool, error) {
	if agentID == "" {
		return false, fmt.Errorf("%w: empty agent id", ErrLifecycleInvalid)
	}
	src, rt := l.providerSource(), l.runtime()
	if src == nil || rt == nil {
		return false, ErrLifecycleUnavailable
	}
	ctx = lifecycleCtx(ctx)
	state, err := src.ProviderLifecycle(ctx, agentID)
	if err != nil {
		return false, fmt.Errorf("queue: provider lifecycle for agent %s: %w", agentID, err)
	}
	target, ok := LifecycleHoldFor(state)
	return l.finishChanged(ctx, agentID, l.applyTargetHold(agentID, target, ok)), nil
}

// ProviderRestarting records a provider-restart hold from a direct
// lifecycle callback (the coordinator calls this from the real
// CLI-replace/reload/stopped-turn signal when one exists). An
// invalid provider or empty agent is a no-op returning false.
func (l *Lifecycle) ProviderRestarting(ctx context.Context, agentID, provider string) bool {
	if agentID == "" || !IsProviderID(provider) {
		return false
	}
	target := map[string]any{"reason": HoldProviderRestart, "provider": provider}
	return l.finishChanged(lifecycleCtx(ctx), agentID, l.applyTargetHold(agentID, target, true))
}

// ProviderSignInRequired records a sign-in hold from a direct
// lifecycle callback. Bun precedence applies: while a restart hold
// is stored this changes nothing (SetSignInHold parity) and
// returns false.
func (l *Lifecycle) ProviderSignInRequired(ctx context.Context, agentID, provider string) bool {
	if agentID == "" || !IsProviderID(provider) {
		return false
	}
	if rt := l.runtime(); rt != nil {
		// Bun precedence for a lone sign-in event: a stored
		// restart hold still wins (SetSignInHold parity). Only a
		// full ApplyProviderLifecycle recompute — where the
		// source reports the restart signal gone — may replace
		// restart with sign-in.
		if reason, _, ok := holdKeyOf(rt, agentID); ok && reason == HoldProviderRestart {
			return false
		}
	}
	target := map[string]any{"reason": HoldSignIn, "provider": provider}
	return l.finishChanged(lifecycleCtx(ctx), agentID, l.applyTargetHold(agentID, target, true))
}

// ProviderRecovered clears any hold: the provider lifecycle ended
// (restart finished and sign-in no longer required).
func (l *Lifecycle) ProviderRecovered(ctx context.Context, agentID string) bool {
	return l.finishChanged(lifecycleCtx(ctx), agentID, l.applyTargetHold(agentID, nil, false))
}

// SignInCompleted clears only a sign-in hold (a stored restart
// hold survives, SetSignInHold/ClearSignInHold parity).
func (l *Lifecycle) SignInCompleted(ctx context.Context, agentID string) bool {
	rt := l.runtime()
	if rt == nil || agentID == "" {
		return false
	}
	_, _, beforeOK := holdKeyOf(rt, agentID)
	if !beforeOK {
		return false
	}
	rt.ClearSignInHold(agentID)
	_, _, afterOK := holdKeyOf(rt, agentID)
	return l.finishChanged(lifecycleCtx(ctx), agentID, beforeOK && !afterOK)
}

// LifecycleSnapshot returns the agent snapshot with the stored
// hold projected under both known reasons (SnapshotWithExtHold:
// queued-delivery gate included). A nil Runtime answers the empty
// snapshot an unknown agent would get — never a panic, never an
// invented hold.
func (l *Lifecycle) LifecycleSnapshot(ctx context.Context, agentID string) Snapshot {
	if rt := l.runtime(); rt != nil {
		return rt.SnapshotWithExtHold(lifecycleCtx(ctx), agentID)
	}
	return Snapshot{AgentID: agentID, BotID: agentID, Deliveries: []Delivery{}}
}

// ChangedEventFor builds the queue-changed event for the current
// lifecycle snapshot. ok is false when there is nothing honest to
// emit (no Runtime, empty/invalid agent id).
func (l *Lifecycle) ChangedEventFor(ctx context.Context, agentID string) (ChangedEvent, bool) {
	if agentID == "" || l.runtime() == nil {
		return ChangedEvent{}, false
	}
	ev, err := NewChangedEvent(l.LifecycleSnapshot(ctx, agentID))
	if err != nil {
		return ChangedEvent{}, false
	}
	return ev, true
}

// EntryIsWelcome reports whether one entry is a pending welcome
// delivery: status in the Bun pending set {queued, starting,
// running} (mailbox-store.ts:71; Go carries queued/running) and
// the replay body flagged {"welcome":true} — the marker the turns
// driver's DeliverWelcome stamps. Invalid bodies read as false.
func EntryIsWelcome(entry Entry) bool {
	switch entry.Status {
	case StatusQueued, StatusRunning, "starting":
	default:
		return false
	}
	if len(entry.Body) == 0 {
		return false
	}
	var body map[string]any
	if err := json.Unmarshal(entry.Body, &body); err != nil {
		return false
	}
	welcome, _ := body["welcome"].(bool)
	return welcome
}

// WelcomePendingInEntries is the pure pending scan over entries.
func WelcomePendingInEntries(entries []Entry) bool {
	for _, entry := range entries {
		if EntryIsWelcome(entry) {
			return true
		}
	}
	return false
}

// LifecycleWelcomePending is the queue-derived pending scan for
// one agent (in-memory entries only; see the file header on the
// mirror marker loss). A nil Runtime reads false.
func (rt *Runtime) LifecycleWelcomePending(ctx context.Context, agentID string) bool {
	if rt == nil || agentID == "" {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return WelcomePendingInEntries(rt.hydrateLocked(lifecycleCtx(ctx), agentID).entries)
}

// WelcomePending reports whether a welcome pends for the agent.
// A wired WelcomePendingSource is authoritative (it sees running
// turns); otherwise the queue-derived scan answers. No source and
// no Runtime reads false.
func (l *Lifecycle) WelcomePending(ctx context.Context, agentID string) bool {
	if agentID == "" {
		return false
	}
	if src := l.welcomePendingSource(); src != nil {
		return src.IsWelcomePending(agentID)
	}
	if rt := l.runtime(); rt != nil {
		return rt.LifecycleWelcomePending(ctx, agentID)
	}
	return false
}

// DeliverWelcome delegates to the injected welcome producer. The
// guard runs first: empty agent or blank text is
// ErrLifecycleInvalid (the source is not called), a missing
// producer is ErrLifecycleUnavailable. Text is passed through
// untrimmed — validation beyond non-blank belongs to the source.
func (l *Lifecycle) DeliverWelcome(ctx context.Context, agentID, text string) (string, bool, error) {
	if agentID == "" || strings.TrimSpace(text) == "" {
		return "", false, fmt.Errorf("%w: welcome needs an agent id and text", ErrLifecycleInvalid)
	}
	src := l.welcomeDeliverySource()
	if src == nil {
		return "", false, ErrLifecycleUnavailable
	}
	turnID, queued, err := src.DeliverWelcome(lifecycleCtx(ctx), agentID, text)
	if err != nil {
		return "", false, fmt.Errorf("queue: deliver welcome for agent %s: %w", agentID, err)
	}
	return turnID, queued, nil
}

// SkipWelcome delegates the Bun welcome skip. No producer (or an
// empty agent) reads false — nothing was skipped because nothing
// could be pending through this seam.
func (l *Lifecycle) SkipWelcome(agentID string) bool {
	src := l.welcomeDeliverySource()
	if src == nil || agentID == "" {
		return false
	}
	return src.SkipWelcome(agentID)
}

// LeaveTeam delegates member removal to the injected source. An
// empty member id is ErrLifecycleInvalid (source not called); a
// missing source is ErrLifecycleUnavailable — the honest answer
// while member-leave-v1 has no writable store behind it.
func (l *Lifecycle) LeaveTeam(ctx context.Context, memberID string) error {
	if memberID == "" {
		return fmt.Errorf("%w: empty member id", ErrLifecycleInvalid)
	}
	src := l.memberLeaveSource()
	if src == nil {
		return ErrLifecycleUnavailable
	}
	if err := src.LeaveTeam(lifecycleCtx(ctx), memberID); err != nil {
		return fmt.Errorf("queue: member leave for %s: %w", memberID, err)
	}
	return nil
}

// --- activation guards -------------------------------------------------------

// HoldCapabilities lists the hold capabilities whose producer is
// wired: both names when a Providers source exists (it reports
// restart and sign-in signals), nil otherwise. The coordinator
// still owns the manifest flip and the per-peer gates.
func (l *Lifecycle) HoldCapabilities() []string {
	if l.providerSource() == nil {
		return nil
	}
	return []string{LifecycleQueueHoldCapability, LifecycleQueueHoldSignInCapability}
}

// WelcomeCapabilities lists agent-welcome-v1 and queue-welcome-v1
// only when a WelcomeDeliverySource is wired: without the
// creation-caller producer the flag can never appear in
// production, and announcing would advertise a welcome that
// cannot be delivered (the WithAgentWelcome rule in teamapi). A
// WelcomePendingSource alone does not activate this pair.
func (l *Lifecycle) WelcomeCapabilities() []string {
	if l.welcomeDeliverySource() == nil {
		return nil
	}
	return []string{LifecycleAgentWelcomeCapability, LifecycleQueueWelcomeCapability}
}

// MemberLeaveAnnounceable reports whether a MemberLeaveSource is
// wired.
func (l *Lifecycle) MemberLeaveAnnounceable() bool {
	return l.memberLeaveSource() != nil
}

// AnnounceableCapabilities is the union of the guards above, in
// fixed order (hold pair, welcome pair, member-leave). It returns
// nil when no producer is wired — the state of this host today —
// and a fresh slice on every call.
func (l *Lifecycle) AnnounceableCapabilities() []string {
	var out []string
	out = append(out, l.HoldCapabilities()...)
	out = append(out, l.WelcomeCapabilities()...)
	if l.MemberLeaveAnnounceable() {
		out = append(out, LifecycleMemberLeaveCapability)
	}
	return out
}
