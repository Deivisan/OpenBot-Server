// Context-usage producer (lane context_usage_producer): the real
// ContextStatesFunc / SnapshotBaseFunc seams behind the emitter in
// context_usage.go, fed by this host's actual token sources — the
// ACP prompt usage the agent_events lanes surfaced
// (acp.Client.LastPromptUsage, parsed by
// turns.AgentEventsFinalParsePromptUsage) and the runtime-snapshot
// builder the agent_events_final lane delivered
// (teamapi.AgentEventsFinalBuildSnapshot). This file adds no HTTP
// routes and announces nothing by itself: Attach injects the seams
// into a rebuilt Emitter (the emitter's fields are private and
// have no setter, so injection is by construction through
// EmitterOptions) and asks teamapi to announce only what is real.
//
// Evidence (fork pin 5221b9a222; see docs/lanes/
// context_usage_producer.md):
//
//   - Bun's producer is ContextCompaction.snapshot()
//     (context-compaction.ts:218): per agent with an active
//     provider session, the display keyed by external session id,
//     falling back to UNKNOWN_CONTEXT {usage:null,
//     compaction:null} (:139) for flavors that compact on request.
//     observeUsage (:262) is fed ONLY by thread/tokenUsage/updated
//     (turn-lifecycle.ts:2333: used=last.totalTokens,
//     window=modelContextWindow) — a Codex app-server event. The
//     OpenCode flavor is contextCompaction "handoff"
//     (acp-flavor-opencode.ts:383) and never emits it, so in Bun
//     display.usage stays null for opencode; response.usage of the
//     ACP prompt (acp-client.ts:3259 openbot/usage) feeds only the
//     analytics recorder (usage-collection.ts).
//   - This host mirrors that shape honestly: the per-prompt tokens
//     are real (ObservePromptUsage keeps the latest prompt's parsed
//     buckets per agent+thread), but no source here reports a
//     provider context window (no modelContextWindow equivalent in
//     the Go host), so ContextUsage stays nil — the Bun handoff
//     UNKNOWN_CONTEXT state — unless a fact arrives carrying a real
//     WindowTokens (TurnFactsFunc). When it does, usedTokens is the
//     prompt's input side (uncached+cached+creation) marked
//     estimated:true, nativeManaged:false, autoCompactAt:nil —
//     handoff semantics (threadSnapshot forces autoCompactAt null
//     for handoff, context-compaction.ts:244), never a fabricated
//     cumulative context total.
//   - Compaction display: this host's ACP client does not surface
//     provider compaction events (session_info_update is dropped),
//     so facts carry Compaction=nil today; a future fact source may
//     supply the observed compaction (dropped unless Valid()).
//   - openbot-credits-changed has no producer here (its Bun
//     producers are the Electron media spender and account socket);
//     EmitOpenBotCreditsChanged forwards to the attached emitter
//     as the explicit seam, and the announce gate in teamapi only
//     opens for openbot-credits-events-v1 when a real credits
//     producer is declared in the deps.
package usage

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// TurnUsageFact is one observed per-(agent, thread) token fact: the
// latest prompt's parsed usage (Tokens, from
// turns.AgentEventsFinalParsePromptUsage over
// acp.Client.LastPromptUsage) plus whatever a real source knows
// about window/compaction. Zero WindowTokens/Compaction mean "no
// source reported them" — never invented here.
type TurnUsageFact struct {
	AgentID      string
	ThreadID     string
	TurnID       string
	SessionID    string
	Tokens       teamapi.AnalyticsExtUsageTokens
	HasTokens    bool
	WindowTokens *float64
	Compaction   *teamapi.ContextCompaction
}

// TurnFactsFunc is the optional pull source of facts (a future
// tokenUsage-style producer). nil means the producer lives off
// ObservePromptUsage only.
type TurnFactsFunc func(ctx context.Context) ([]TurnUsageFact, error)

// ContextUsageSnapshotDriver is the turns-side snapshot source
// seam (*turns.Driver satisfies it; declared here so this package
// never imports turns — turns imports this package for the
// ObserveContextUsagePrompt line).
type ContextUsageSnapshotDriver interface {
	AgentEventsFinalActiveTurns() []teamapi.AgentEventsFinalActiveTurnRow
	AgentEventsFinalFailedTurns() []teamapi.AgentEventsFinalFailedTurnRow
	AgentEventsFinalSubagentTurns(agentIDs []string) []teamapi.AgentEventsFinalSubagentTurnRow
	AgentEventsFinalWorkItems(ctx context.Context, agentIDs []string) []teamapi.AgentEventsFinalWorkItemRow
	AgentEventsFinalBackgroundWork(agentIDs []string) []teamapi.AgentEventsBackgroundEntry
	AgentEventsFinalPlanSteps(agentIDs []string) []teamapi.AgentEventsPlanStepEntry
}

// ContextUsageProducerDeps is everything NewContextUsageProducer
// needs. Store+Driver+Pending build a real SnapshotBaseFunc
// (teamapi.AgentEventsFinalBuildSnapshot over the store roster and
// driver readers, the agent_events_apply sources); an explicit
// SnapshotBase wins over that build. Facts is the optional pull
// source. CreditsProducer declares that a real media/account
// producer will call ContextUsageProducer.EmitOpenBotCreditsChanged
// — it gates the openbot-credits-events-v1 announcement and must
// stay false until such a producer exists.
type ContextUsageProducerDeps struct {
	Store           *teamapi.SQLStore
	Driver          ContextUsageSnapshotDriver
	Pending         teamapi.PendingInputSource
	Facts           TurnFactsFunc
	SnapshotBase    SnapshotBaseFunc
	CreditsProducer bool
}

type contextUsageProducerKey struct {
	agentID  string
	threadID string
}

// ContextUsageProducer is the real producer behind the emitter's
// context seams. Safe for concurrent Observe/States; the zero
// value is not usable (use NewContextUsageProducer), but every
// method is nil-receiver safe.
type ContextUsageProducer struct {
	store           *teamapi.SQLStore
	facts           TurnFactsFunc
	snapshotBase    SnapshotBaseFunc
	creditsProducer bool

	mu       sync.Mutex
	observed map[contextUsageProducerKey]TurnUsageFact

	emitter atomic.Pointer[Emitter]
}

// contextUsageProducerIsNil probes an interface value for the
// typed-nil trap (a (*Driver)(nil) boxed in the seam interface
// would panic on its first reader call).
func contextUsageProducerIsNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// NewContextUsageProducer builds the producer from deps. A nil
// SnapshotBase with a nil Store or Driver leaves the snapshot half
// unwired (Ready false) — the producer never fabricates a runtime
// snapshot.
func NewContextUsageProducer(deps ContextUsageProducerDeps) *ContextUsageProducer {
	p := &ContextUsageProducer{
		store:           deps.Store,
		facts:           deps.Facts,
		creditsProducer: deps.CreditsProducer,
		observed:        make(map[contextUsageProducerKey]TurnUsageFact),
	}
	switch {
	case deps.SnapshotBase != nil:
		p.snapshotBase = deps.SnapshotBase
	case deps.Store != nil && !contextUsageProducerIsNil(deps.Driver):
		p.snapshotBase = contextUsageProducerSnapshotBase(deps.Store, deps.Driver, deps.Pending)
	}
	return p
}

// contextUsageProducerSnapshotBase builds the real SnapshotBaseFunc:
// the daemon's runtime-snapshot event from
// teamapi.AgentEventsFinalBuildSnapshot over the store roster and
// the driver readers (the same sources remote's
// AgentEventsApplyWiring mounts). Context states are NOT baked in
// here — the emitter's projection injects them per poll.
func contextUsageProducerSnapshotBase(store *teamapi.SQLStore, driver ContextUsageSnapshotDriver, pending teamapi.PendingInputSource) SnapshotBaseFunc {
	sources := teamapi.AgentEventsFinalSourcesFromStore(store)
	sources.ActiveTurns = driver.AgentEventsFinalActiveTurns
	sources.FailedTurns = driver.AgentEventsFinalFailedTurns
	sources.SubagentTurns = driver.AgentEventsFinalSubagentTurns
	sources.WorkItems = driver.AgentEventsFinalWorkItems
	sources.BackgroundWork = driver.AgentEventsFinalBackgroundWork
	sources.PlanSteps = driver.AgentEventsFinalPlanSteps
	if !contextUsageProducerIsNil(pending) {
		sources.Pending = pending
	}
	return func(ctx context.Context) (map[string]any, error) {
		return teamapi.AgentEventsFinalBuildSnapshot(ctx, sources)
	}
}

// Ready reports whether the producer is complete enough to feed
// the emitter's context half and to announce context-usage-v1: a
// snapshot base exists AND a real facts path exists (the roster
// store that classifies main threads, or the pull FactsFunc). The
// Observe store alone, with neither, cannot classify states the
// Bun way, so it does not count.
func (p *ContextUsageProducer) Ready() bool {
	if p == nil {
		return false
	}
	if p.snapshotBase == nil {
		return false
	}
	return p.store != nil || p.facts != nil
}

// ObservePromptUsage records the latest prompt's parsed tokens for
// (agentID, threadID) — the display-map overwrite of Bun's
// observeUsage, fed here by the coordinator line next to
// RecordAgentEventsFinalPromptUsage (turns.go) with tokens from
// turns.AgentEventsFinalParsePromptUsage over
// rec.client.LastPromptUsage(). Empty agent/thread ids and nil
// producers are no-ops. WindowTokens/Compaction stay unset: the
// per-prompt source reports neither.
func (p *ContextUsageProducer) ObservePromptUsage(agentID, threadID, turnID, sessionID string, tokens teamapi.AnalyticsExtUsageTokens) {
	if p == nil || agentID == "" || threadID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.observed == nil {
		p.observed = make(map[contextUsageProducerKey]TurnUsageFact)
	}
	p.observed[contextUsageProducerKey{agentID: agentID, threadID: threadID}] = TurnUsageFact{
		AgentID:   agentID,
		ThreadID:  threadID,
		TurnID:    turnID,
		SessionID: sessionID,
		Tokens:    tokens,
		HasTokens: true,
	}
}

// activeContextUsageProducer is the process-wide producer the
// turns driver reports prompt usage to (the coordinator's
// one-line hook). Set once at startup by the daemon attach; the
// package-level ObserveContextUsagePrompt is a no-op until then.
var activeContextUsageProducer atomic.Pointer[ContextUsageProducer]

// SetActiveContextUsageProducer registers p as the process-wide
// producer (first registration wins; a nil or typed-nil producer
// never registers). It reports whether this call registered p.
func SetActiveContextUsageProducer(p *ContextUsageProducer) bool {
	if p == nil {
		return false
	}
	return activeContextUsageProducer.CompareAndSwap(nil, p)
}

// ObserveContextUsagePrompt forwards one prompt's parsed tokens to
// the active producer, if any. This is the exact call the
// coordinator adds in turns.go next to
// RecordAgentEventsFinalPromptUsage.
func ObserveContextUsagePrompt(agentID, threadID, turnID, sessionID string, tokens teamapi.AnalyticsExtUsageTokens) {
	if p := activeContextUsageProducer.Load(); p != nil {
		p.ObservePromptUsage(agentID, threadID, turnID, sessionID, tokens)
	}
}

// contextUsageProducerUsage builds the usage half of a state from
// a fact: nil unless the fact carries real tokens AND a real
// window. usedTokens is the prompt's input side
// (uncached+cached+creation) — a per-prompt figure, hence
// estimated:true; the handoff flavor is not native-managed and
// carries no autoCompactAt (context-compaction.ts threadSnapshot).
func contextUsageProducerUsage(fact TurnUsageFact) *teamapi.ContextUsage {
	if !fact.HasTokens || fact.WindowTokens == nil || *fact.WindowTokens <= 0 {
		return nil
	}
	if fact.Tokens.UncachedInput == nil {
		return nil
	}
	used := float64(*fact.Tokens.UncachedInput)
	if fact.Tokens.CachedInput != nil {
		used += float64(*fact.Tokens.CachedInput)
	}
	if fact.Tokens.CacheCreation != nil {
		used += float64(*fact.Tokens.CacheCreation)
	}
	if used < 0 {
		return nil
	}
	estimated := true
	return &teamapi.ContextUsage{
		UsedTokens:    used,
		WindowTokens:  *fact.WindowTokens,
		AutoCompactAt: nil,
		NativeManaged: false,
		Estimated:     &estimated,
	}
}

// States is the producer's ContextStatesFunc: merge observed
// facts with the pull source (pull wins per agent+thread),
// classify main-thread states (contextStates) against task-thread
// states (threadContextStates) by the store roster — the Bun
// snapshot()/threadSnapshot() split — and drop facts whose state
// fails teamapi validation rather than emitting wire-invalid
// rows. Without a roster store every fact lands in
// ThreadStates (documented; production passes the store). A nil
// producer answers empty.
func (p *ContextUsageProducer) States(ctx context.Context) (ContextStates, error) {
	if p == nil {
		return ContextStates{}, nil
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	merged := make(map[contextUsageProducerKey]TurnUsageFact)
	p.mu.Lock()
	for key, fact := range p.observed {
		merged[key] = fact
	}
	p.mu.Unlock()
	if p.facts != nil {
		pulled, err := p.facts(ctx)
		if err != nil {
			return ContextStates{}, err
		}
		for _, fact := range pulled {
			if fact.AgentID == "" || fact.ThreadID == "" {
				continue
			}
			merged[contextUsageProducerKey{agentID: fact.AgentID, threadID: fact.ThreadID}] = fact
		}
	}
	mainThreads := map[string]string{}
	if p.store != nil {
		roster, err := p.store.AgentEventsFinalRoster(ctx)
		if err != nil {
			return ContextStates{}, err
		}
		for _, entry := range roster {
			if entry.ID != "" && entry.ThreadID != "" {
				mainThreads[entry.ID] = entry.ThreadID
			}
		}
	}
	keys := make([]contextUsageProducerKey, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].agentID != keys[j].agentID {
			return keys[i].agentID < keys[j].agentID
		}
		return keys[i].threadID < keys[j].threadID
	})
	out := ContextStates{
		States:       []teamapi.ContextState{},
		ThreadStates: []teamapi.ContextState{},
	}
	for _, key := range keys {
		fact := merged[key]
		state := teamapi.ContextState{
			BotID:      fact.AgentID,
			ThreadID:   fact.ThreadID,
			Usage:      contextUsageProducerUsage(fact),
			Compaction: fact.Compaction,
		}
		if !state.Valid() {
			continue
		}
		if main, ok := mainThreads[key.agentID]; ok && main == key.threadID {
			out.States = append(out.States, state)
		} else {
			out.ThreadStates = append(out.ThreadStates, state)
		}
	}
	return out, nil
}

// ContextStatesFunc returns the producer as the emitter's
// ContextStatesFunc seam (nil on a nil producer).
func (p *ContextUsageProducer) ContextStatesFunc() ContextStatesFunc {
	if p == nil {
		return nil
	}
	return p.States
}

// SnapshotBase returns the producer's SnapshotBaseFunc (nil when
// no base was built or injected).
func (p *ContextUsageProducer) SnapshotBase() SnapshotBaseFunc {
	if p == nil {
		return nil
	}
	return p.snapshotBase
}

// EmitterOptions returns base with the context seams injected
// when the producer is Ready; an unready producer returns base
// untouched (the emitter keeps today's usage-only polling).
func (p *ContextUsageProducer) EmitterOptions(base EmitterOptions) EmitterOptions {
	out := base
	if p.Ready() {
		out.ContextStates = p.ContextStatesFunc()
		out.SnapshotBase = p.SnapshotBase()
	}
	return out
}

// Attach builds the emitter with this producer injected (from
// base's Snapshot/Sink) and announces through the router:
// context-usage-v1 only when Ready (real states func + real
// snapshot base), openbot-credits-events-v1 only when Ready AND a
// real credits producer was declared. The built emitter is
// remembered so EmitOpenBotCreditsChanged can forward to it. A
// nil router still builds (and remembers) the emitter, announcing
// nothing. A nil producer builds the untouched base emitter.
func (p *ContextUsageProducer) Attach(router *teamapi.Router, base EmitterOptions) (*Emitter, []string) {
	opts := base
	ready := false
	creditsReady := false
	if p != nil {
		opts = p.EmitterOptions(base)
		ready = p.Ready()
		creditsReady = ready && p.creditsProducer
	}
	emitter := NewEmitter(opts)
	if p != nil {
		p.emitter.Store(emitter)
		// First registration wins (daemon startup calls once; a
		// second producer never silently replaces the hook the
		// turns driver reports to).
		SetActiveContextUsageProducer(p)
	}
	if router == nil {
		return emitter, nil
	}
	announced := router.WithContextUsageProducer(teamapi.ContextUsageProducerDeps{
		ContextReady: ready,
		CreditsReady: creditsReady,
	})
	return emitter, announced
}

// WithContextUsageProducer is Attach under the name the lane brief
// gives the attach point.
func (p *ContextUsageProducer) WithContextUsageProducer(router *teamapi.Router, base EmitterOptions) (*Emitter, []string) {
	return p.Attach(router, base)
}

// EmitOpenBotCreditsChanged forwards the bare
// openbot-credits-changed event through the attached emitter —
// the seam a future real media/account producer calls. False
// until Attach built an emitter with a sink.
func (p *ContextUsageProducer) EmitOpenBotCreditsChanged() bool {
	if p == nil {
		return false
	}
	emitter := p.emitter.Load()
	if emitter == nil {
		return false
	}
	return emitter.EmitOpenBotCreditsChanged()
}
