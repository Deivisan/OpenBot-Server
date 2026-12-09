// Context-usage / credits event emitter (lane context_usage):
// the producer half of context-usage-v1 and the credits events,
// built on the existing OpenCode Go usage reader (opencode.go,
// lane usage3) and the pure projections already ported in teamapi
// (lane usage2, usage_ext.go). This file adds no HTTP routes —
// both capabilities are event/projection surfaces:
//
//   - context-usage-v1 (no own HTTP routes): contextStates /
//     threadContextStates ride runtime-snapshot events. Shape per
//     packages/contracts/src/team-protocol/context-usage-v1.ts at
//     the pin (~/Projetos/openbot-0850 @ 5221b9a222) — STATE_KEYS
//     botId/threadId/usage/compaction, the seven usage categories,
//     sending-mode validity filter isV1ContextState. The wire
//     projection itself is teamapi.WithRuntimeSnapshotContextUsage;
//     this emitter only builds the events it projects onto.
//   - usage-changed: {type:"usage-changed", usage: AccountUsage}
//     (contracts ipc-agent-events.ts). The base payload is the full
//     snapshot; the limits[] side-projections (groups / tertiary /
//     readFailed / readFailedReason) stay codec concerns applied
//     per peer downstream (teamapi.WithUsageEvent*), exactly as in
//     the Bun host where ProviderRuntime emits the base event and
//     the team-protocol codec projects it.
//   - credits flips (#noteCredits, src/backend/agent/
//     provider-runtime.ts:3231-3236): when a limit's
//     creditsAvailable becomes defined or changes value, Bun emits
//     {type:"usage-credits-changed"} BEFORE the usage-changed of
//     the same refresh; an undefined creditsAvailable never emits,
//     and the first defined value does. This emitter mirrors that
//     per limit id. With the current OpenCode Go reader no limit
//     defines creditsAvailable (OpenCodeGoUsage never sets it), so
//     the flip detector stays silent until a producer reports it —
//     the same early-return Bun takes today.
//   - openbot-credits-events-v1: {type:"openbot-credits-changed"}
//     (openbot-credits-events-v1.ts). In Bun its producers are the
//     media-credit spender (CreditMediaWorkflows creditsChanged,
//     agent-service.ts:830) and the Electron account live socket
//     (main/application-services.ts forwardAccountCreditsChanged) —
//     neither is derivable from the usage reader, so Poll never
//     fabricates it. EmitOpenBotCreditsChanged is the explicit
//     seam a future media/account producer calls; the builder is
//     exported so that producer (and tests) share one shape.
//
// Activation (deliberately not wired here — the daemon wiring is
// the coordinator's): context-usage-v1 and openbot-credits-events-v1
// must NOT be announced until the coordinator (1) builds an Emitter
// with Snapshot = the real Reader.Snapshot, a ContextStatesFunc
// fed by turn-driver context accounting (usedTokens/windowTokens/
// categories/compaction per bot+thread — this host's ACP driver
// reports none today, so the seam stays nil and Poll emits no
// runtime-snapshot), a SnapshotBaseFunc fed by a real runtime
// snapshot producer (this host emits no runtime-snapshot events
// today; the emitter never fabricates one — the base carries the
// daemon's agents/turns/work state), and Sink = the remote Glue
// (its EmitMap satisfies EventSink); (2) drives Poll on a ticker;
// and (3) announces the capabilities only with that wiring live.
// Until then the emitter is inert library code with hermetic
// tests, and teamapi.WithUsageExt keeps both capabilities
// registered-but-unannounced.
//
// Poll semantics: all-or-nothing reads (any source failure aborts
// the poll with no state change and no emission, so the next poll
// retries from the same baseline), then diffs. The first
// successful usage snapshot and the first successful context
// states only establish baselines (routes and snapshot-requests
// already serve current state; events are changes). Credits flips
// follow Bun instead: the first defined creditsAvailable emits.
// Errors are redacted by policy: Poll returns the sentinel errors
// below (mode of failure only, matching the package rule that no
// error embeds credentials) plus the parent context's own error
// on cancellation; underlying source error text is dropped, never
// wrapped into the returned chain.
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Event type names on the wire (ipc-agent-events.ts).
const (
	EventTypeUsageChanged    = "usage-changed"
	EventTypeRuntimeSnapshot = "runtime-snapshot"
	EventTypeUsageCredits    = "usage-credits-changed"
	EventTypeOpenBotCredits  = "openbot-credits-changed"
)

// Poll failure sentinels. A Poll error Is-checks against exactly
// one of these (or the caller's context error) and never carries
// source error text or payload bytes.
var (
	ErrSnapshotRead     = errors.New("usage context_usage: snapshot read failed")
	ErrContextRead      = errors.New("usage context_usage: context states read failed")
	ErrSnapshotBaseRead = errors.New("usage context_usage: runtime snapshot base read failed")
	ErrNoSnapshotBase   = errors.New("usage context_usage: no runtime snapshot base")
	ErrInvalidSnapshot  = errors.New("usage context_usage: invalid runtime snapshot base")
)

// SnapshotFunc is the usage snapshot source: the full AccountUsage
// (teamapi.UsageExtSnapshotFunc). *Reader satisfies it via its
// Snapshot method; tests inject a fake.
type SnapshotFunc = teamapi.UsageExtSnapshotFunc

// ContextStates is one poll's typed context accounting: the
// per-bot states (contextStates) and per-thread states
// (threadContextStates) of a runtime snapshot, in the wire's
// botId form (teamapi.ContextState). Both nil/empty means "no
// accounting reported" and Poll emits no runtime-snapshot.
type ContextStates struct {
	States       []teamapi.ContextState
	ThreadStates []teamapi.ContextState
}

// ContextStatesFunc is the context accounting source (today: no
// producer — the ACP turn driver reports no token counts). Nil
// disables the runtime-snapshot half of Poll entirely; the emitter
// never fabricates token counts.
type ContextStatesFunc func(ctx context.Context) (ContextStates, error)

// SnapshotBaseFunc supplies the daemon's real runtime-snapshot
// event ({type:"runtime-snapshot", snapshot:{...}} with the full
// snapshot the daemon owns: agents, activeTurns, work, ...). The
// emitter only injects contextStates/threadContextStates into it;
// it never invents turn state. Nil (or a nil base) disables the
// runtime-snapshot half of Poll.
type SnapshotBaseFunc func(ctx context.Context) (map[string]any, error)

// EventSink receives wire-ready broadcast event maps.
// remote.Glue satisfies it through EmitMap (authenticated peers
// only, sequence added by the transport). A sink must not call
// back into the Emitter.
type EventSink interface {
	EmitMap(payload map[string]any)
}

// EmitterOptions configures an Emitter. Every seam is optional:
// a nil Snapshot disables usage/credits polling, nil
// ContextStates or SnapshotBase disables runtime-snapshot
// emission, and a nil Sink still tracks diffs (PollResult reports
// the changes it detected) but delivers nothing.
type EmitterOptions struct {
	Snapshot      SnapshotFunc
	ContextStates ContextStatesFunc
	SnapshotBase  SnapshotBaseFunc
	Sink          EventSink
}

// PollResult reports what one Poll detected (and, when a Sink is
// wired, emitted): a changed usage snapshot, a creditsAvailable
// flip, or changed context states.
type PollResult struct {
	UsageChanged   bool
	CreditsChanged bool
	ContextChanged bool
}

// Emitter polls its injected sources and broadcasts diffs. The
// zero value is usable (every seam nil: Poll is a no-op), but
// NewEmitter is the intended constructor. Safe for concurrent
// Polls; emissions are serialized.
type Emitter struct {
	snapshot      SnapshotFunc
	contextStates ContextStatesFunc
	snapshotBase  SnapshotBaseFunc
	sink          EventSink

	mu          sync.Mutex
	usageKey    string
	usageSeen   bool
	credits     map[string]bool // limit id -> last defined creditsAvailable
	contextKey  string
	contextSeen bool
}

// NewEmitter builds an Emitter from opts.
func NewEmitter(opts EmitterOptions) *Emitter {
	return &Emitter{
		snapshot:      opts.Snapshot,
		contextStates: opts.ContextStates,
		snapshotBase:  opts.SnapshotBase,
		sink:          opts.Sink,
		credits:       make(map[string]bool),
	}
}

// --- pure builders -----------------------------------------------------------

// UsageChangedEvent builds the base usage-changed event
// {type:"usage-changed", usage:{limits:[...]}} from a snapshot.
// A nil Limits renders [] (the wire shape), never null.
func UsageChangedEvent(usage teamapi.AccountUsage) map[string]any {
	if usage.Limits == nil {
		usage.Limits = []teamapi.AccountUsageLimit{}
	}
	raw, err := json.Marshal(usage)
	if err != nil {
		// AccountUsage contains only JSON-safe fields; keep the
		// builder total regardless.
		return map[string]any{
			"type":  EventTypeUsageChanged,
			"usage": map[string]any{"limits": []any{}},
		}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return map[string]any{
			"type":  EventTypeUsageChanged,
			"usage": map[string]any{"limits": []any{}},
		}
	}
	return map[string]any{"type": EventTypeUsageChanged, "usage": decoded}
}

// UsageCreditsChangedEvent builds the bare usage-credits-changed
// event fired by a creditsAvailable flip (#noteCredits).
func UsageCreditsChangedEvent() map[string]any {
	return map[string]any{"type": teamapi.EventUsageCreditsChanged}
}

// OpenBotCreditsChangedEvent builds the bare
// openbot-credits-changed event of openbot-credits-events-v1.
func OpenBotCreditsChangedEvent() map[string]any {
	return map[string]any{"type": teamapi.EventOpenBotCreditsChanged}
}

// RuntimeSnapshotContextEvent injects states into a copy of base
// (the daemon's real runtime-snapshot event) and runs the
// context-usage-v1 wire projection (teamapi.
// WithRuntimeSnapshotContextUsage) in sending mode: states pick
// the v1 keys, unknown categories drop, non-cacheExpiry compaction
// reasons drop, and states failing isV1ContextState drop. The
// base must be a runtime-snapshot record with a snapshot record —
// anything else is ErrInvalidSnapshot (a nil base is
// ErrNoSnapshotBase); turn state is never fabricated to fill one.
func RuntimeSnapshotContextEvent(base map[string]any, states ContextStates) (map[string]any, error) {
	if base == nil {
		return nil, ErrNoSnapshotBase
	}
	if base["type"] != EventTypeRuntimeSnapshot {
		return nil, fmt.Errorf("%w: type", ErrInvalidSnapshot)
	}
	if _, ok := base["snapshot"].(map[string]any); !ok {
		return nil, fmt.Errorf("%w: snapshot", ErrInvalidSnapshot)
	}
	source := map[string]any{
		"type": EventTypeRuntimeSnapshot,
		"snapshot": map[string]any{
			"contextStates":       contextStatesJSON(states.States),
			"threadContextStates": contextStatesJSON(states.ThreadStates),
		},
	}
	projected, err := teamapi.WithRuntimeSnapshotContextUsage(base, source, true)
	if err != nil {
		return nil, fmt.Errorf("%w: projection", ErrInvalidSnapshot)
	}
	event, ok := projected.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: projection result", ErrInvalidSnapshot)
	}
	return event, nil
}

// contextStatesJSON round-trips typed states to decoded JSON
// values ([]any of records), with a nil slice rendering [].
func contextStatesJSON(states []teamapi.ContextState) any {
	if states == nil {
		states = []teamapi.ContextState{}
	}
	raw, err := json.Marshal(states)
	if err != nil {
		return []any{}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return []any{}
	}
	return decoded
}

// --- Poll --------------------------------------------------------------------

// Poll reads every wired source once and emits the diffs since
// the last successful poll: a credits flip (usage-credits-changed)
// and/or a usage change (usage-changed), in Bun's order, then a
// runtime-snapshot when the context states changed. The first
// successful usage snapshot / context states establish baselines
// silently; the first defined creditsAvailable per limit emits
// (Bun #noteCredits). A nil/empty ContextStates, or a nil
// SnapshotBase seam, skips the runtime-snapshot half (no producer,
// nothing fabricated).
//
// Poll is all-or-nothing: any source failure aborts before any
// state change or emission and returns the matching sentinel
// (ErrSnapshotRead / ErrContextRead / ErrSnapshotBaseRead, or
// ErrInvalidSnapshot for an unusable base) — or the parent
// context's error. Returned errors never embed source error text.
func (e *Emitter) Poll(ctx context.Context) (PollResult, error) {
	if err := ctx.Err(); err != nil {
		return PollResult{}, fmt.Errorf("usage context_usage: %w", err)
	}

	var usage teamapi.AccountUsage
	haveUsage := e.snapshot != nil
	if haveUsage {
		read, err := e.snapshot(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return PollResult{}, fmt.Errorf("usage context_usage: %w", ctxErr)
			}
			return PollResult{}, ErrSnapshotRead
		}
		usage = read
	}

	haveContext := e.contextStates != nil && e.snapshotBase != nil
	var states ContextStates
	var contextEvent map[string]any
	if haveContext {
		read, err := e.contextStates(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return PollResult{}, fmt.Errorf("usage context_usage: %w", ctxErr)
			}
			return PollResult{}, ErrContextRead
		}
		states = read
		if len(states.States) == 0 && len(states.ThreadStates) == 0 {
			haveContext = false
		}
	}
	if haveContext {
		base, err := e.snapshotBase(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return PollResult{}, fmt.Errorf("usage context_usage: %w", ctxErr)
			}
			return PollResult{}, ErrSnapshotBaseRead
		}
		event, err := RuntimeSnapshotContextEvent(base, states)
		if err != nil {
			return PollResult{}, err
		}
		contextEvent = event
	}

	if err := ctx.Err(); err != nil {
		return PollResult{}, fmt.Errorf("usage context_usage: %w", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.credits == nil {
		e.credits = make(map[string]bool)
	}

	var result PollResult
	var events []map[string]any

	if haveUsage {
		key := canonicalUsageKey(usage)
		creditsFlipped := false
		for _, limit := range usage.Limits {
			if limit.ID == "" || limit.CreditsAvailable == nil {
				continue
			}
			available := *limit.CreditsAvailable
			if last, seen := e.credits[limit.ID]; !seen || last != available {
				creditsFlipped = true
				e.credits[limit.ID] = available
			}
		}
		if creditsFlipped {
			result.CreditsChanged = true
			events = append(events, UsageCreditsChangedEvent())
		}
		if e.usageSeen && key != e.usageKey {
			result.UsageChanged = true
			events = append(events, UsageChangedEvent(usage))
		}
		e.usageKey = key
		e.usageSeen = true
	}

	if haveContext {
		key := canonicalContextKey(contextEvent)
		if e.contextSeen && key != e.contextKey {
			result.ContextChanged = true
			events = append(events, contextEvent)
		}
		e.contextKey = key
		e.contextSeen = true
	}

	if e.sink != nil {
		for _, event := range events {
			e.sink.EmitMap(event)
		}
	}
	return result, nil
}

// EmitOpenBotCreditsChanged broadcasts the bare
// openbot-credits-changed event. It returns false when no Sink is
// wired. This is the seam for the future real producers (media
// credit spend, account live socket); Poll never calls it.
func (e *Emitter) EmitOpenBotCreditsChanged() bool {
	if e.sink == nil {
		return false
	}
	e.sink.EmitMap(OpenBotCreditsChangedEvent())
	return true
}

// canonicalUsageKey is the diff key for a snapshot: its exact
// wire JSON (struct field order, Limits normalized to []).
func canonicalUsageKey(usage teamapi.AccountUsage) string {
	if usage.Limits == nil {
		usage.Limits = []teamapi.AccountUsageLimit{}
	}
	raw, err := json.Marshal(usage)
	if err != nil {
		return ""
	}
	return string(raw)
}

// canonicalContextKey is the diff key for a projected
// runtime-snapshot event: only its contextStates /
// threadContextStates fields (the rest of the snapshot — turns,
// work — legitimately changes without any context change).
func canonicalContextKey(event map[string]any) string {
	snapshot, _ := event["snapshot"].(map[string]any)
	fields := map[string]any{
		"contextStates":       snapshot["contextStates"],
		"threadContextStates": snapshot["threadContextStates"],
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	return string(raw)
}
