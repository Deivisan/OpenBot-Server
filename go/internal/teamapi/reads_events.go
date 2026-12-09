package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// agent-thread-reads-events-v1: the `{type: "agent-thread-reads-changed",
// agentId}` event (agent-thread-reads-events-v1.ts). This file is the
// event type + constructor (the skills/routines `*events.go` pattern)
// and the router-side producer seam. The Bun producer is
// AgentService.markTaskRead (agent-service.ts): it reads the previous
// throughMessageId, marks, and emits only when the cursor actually
// moved (`state.throughMessageId !== previous`) — a same-cursor mark,
// a backwards mark, and a mark at an unknown boundary (all leave the
// cursor unchanged on both hosts) emit nothing. Opening a thread and
// a new message arriving emit NO reads event in Bun: opening surfaces
// through the mark call itself, arrival through agent-tasks-changed
// (the mobile task cache invalidates the reads query from its
// unreadKey change). So the only producer transition here is the
// mark-read cursor move on POST /v1/agent-threads/read.
//
// Go today: that route's handler (reads.go markThreadRead) is the one
// production MarkRead call site; the turns driver owns no read-state
// write at all. The router owned no event sink (thread_extensions.go),
// so the capability stayed unannounced. This file adds the sink as a
// handler swap (the WithThreadFiles precedent): WithThreadReadsEvents
// replaces the read handler with markThreadReadObserved, which
// reports (prevThrough, nextThrough) to the observer around the same
// store.MarkRead call. Dedup lives in the observer (turns);
// teamapi owns the predicate (ReadsCursorChanged).
//
// Per-peer gating (Bun team-api-server.ts): the event is member-scoped
// (only the marking member's connections), capability-gated (peers
// that did not claim agent-thread-reads-events-v1 are skipped), and
// hidden/blocked-agent filtered on delivery. None of the three exists
// in the Go remote glue: EmitMap fans out to every authenticated peer
// (remote/events.go), the same broadcast every other *Changed emitter
// here uses, and the Go read model is single-member (memberForThread
// resolves one member per thread). The deviation is documented, not
// papered over: the daemon emitter broadcasts, and hidden-agent
// filtering stays route-side exactly as the base handler behaves.
//
// Coordinator wiring (shared files this lane must not edit):
//
//  1. turns.go, Driver struct (after the personality field): add
//     `readsMu sync.Mutex` and `readsChangedHook func(agentID string)`
//     (see turns/reads_events.go).
//
//  2. daemon.go New, right after `d.router.WithTurnDriver(d.turns)`:
//
//     d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)
//     d.router.WithThreadReadsEvents(d.sqlStore, d.turns)
//
// No capabilityDefs() entry is required: WithThreadReadsEvents ensures
// the (route-less, event-only) def and flips it announced on attach —
// the Capabilities()/Validate() manifest checks are vacuous over an
// empty route set, like capability-baseline-v1. If the coordinator
// prefers a manifest entry, the flip path handles it (Announced
// false until With runs).
//
// Announcement condition: agent-thread-reads-events-v1 is announced
// ONLY when WithThreadReadsEvents attaches a non-nil observer (which
// in production is the turns driver wired to the daemon emitter) and
// the route swap actually happened. Until the coordinator lines land
// the capability stays unannounced and the base handler serves
// mark-read unchanged.
const AgentThreadReadsEventsCapability = "agent-thread-reads-events-v1"

// EventThreadReadsChanged is the event type
// (agent-thread-reads-events-v1.ts / ipc-agent-events.ts).
const EventThreadReadsChanged = "agent-thread-reads-changed"

// threadReadsAgentIDMaxUnits is the constructor bound: the contract's
// identifier decoder (INPUT_LIMITS.identifier = 128 UTF-16 units, and
// isIdentifier adds only non-empty — no charset rule, unlike the
// store-side validIdentifier).
const threadReadsAgentIDMaxUnits = 128

// ThreadReadsChangedEvent is an agent-thread-reads-changed event: one
// agent's thread read cursors changed (a mark-read moved a cursor).
// The wire shape is exactly `{type, agentId}` — no botId (the contract
// decoder returns only those two keys, and the mobile app reads
// agentId); the app refetches /v1/agent-threads/reads on receipt.
type ThreadReadsChangedEvent struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"`
}

// NewThreadReadsChangedEvent validates and builds an
// agent-thread-reads-changed event: the agent id must be non-empty
// and at most 128 UTF-16 units (agent-thread-reads-events-v1.ts).
func NewThreadReadsChangedEvent(agentID string) (ThreadReadsChangedEvent, error) {
	if agentID == "" || utf16Len(agentID) > threadReadsAgentIDMaxUnits {
		return ThreadReadsChangedEvent{}, errInvalid("agentId is invalid")
	}
	return ThreadReadsChangedEvent{Type: EventThreadReadsChanged, AgentID: agentID}, nil
}

// ParseThreadReadsChangedEvent decodes and validates an
// agent-thread-reads-changed event value.
func ParseThreadReadsChangedEvent(data []byte) (ThreadReadsChangedEvent, error) {
	var ev ThreadReadsChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ThreadReadsChangedEvent{}, errInvalid("thread reads event is not valid JSON")
	}
	if ev.Type != EventThreadReadsChanged {
		return ThreadReadsChangedEvent{}, errInvalid("unknown thread reads event type")
	}
	return NewThreadReadsChangedEvent(ev.AgentID)
}

// Map renders the event as a wire map for the bridge event stream.
func (e ThreadReadsChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type, "agentId": e.AgentID}
}

// ReadsCursorChanged reports whether a mark-read transition moved the
// read cursor: Bun's `state.throughMessageId !== previous`, with nil
// (no cursor) distinct from any message id. A nil-to-nil, same-id, or
// unchanged-store result is false — no event.
func ReadsCursorChanged(prevThrough, nextThrough *string) bool {
	if prevThrough == nil || nextThrough == nil {
		return (prevThrough == nil) != (nextThrough == nil)
	}
	return *prevThrough != *nextThrough
}

// ThreadReadsObserver is the producer seam the observed mark-read
// handler reports to: every successful mark, with the cursor before
// and after. The turns driver implements it (ObserveThreadReadTransition
// applies ReadsCursorChanged and forwards real transitions to its
// attached hook). Implementations must not retain the pointers.
type ThreadReadsObserver interface {
	ObserveThreadReadTransition(agentID string, prevThrough, nextThrough *string)
}

// WithThreadReadsEvents swaps the POST /v1/agent-threads/read handler
// for the observed variant and announces
// agent-thread-reads-events-v1 (event-only: the def carries no
// routes). It returns the capability name when attached; a nil
// observer (or a router whose route table lost the read route)
// attaches nothing, announces nothing, and returns nil — the base
// handler keeps serving. Call it once at startup, after NewRouter.
func (r *Router) WithThreadReadsEvents(store Store, obs ThreadReadsObserver) []string {
	if store == nil || obs == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	swapped := false
	for i := range r.routes {
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == "/v1/agent-threads/read" {
			r.routes[i].Handler = markThreadReadObserved(store, obs)
			swapped = true
		}
	}
	if !swapped {
		return nil
	}
	found := false
	for _, def := range r.defs {
		if def.Name == AgentThreadReadsEventsCapability {
			found = true
			break
		}
	}
	if !found {
		r.defs = append(r.defs, CapabilityDef{
			Name:      AgentThreadReadsEventsCapability,
			Announced: true,
		})
	} else {
		r.setAnnouncedLocked(AgentThreadReadsEventsCapability)
	}
	return []string{AgentThreadReadsEventsCapability}
}

// markThreadReadObserved is markThreadRead (reads.go) plus the
// transition report: it reads the previous cursor before MarkRead
// (Bun markTaskRead order), then reports (agentID, prev, next) after
// a successful mark — including no-op marks, whose prev equals next;
// dedup is the observer's job. The previous cursor is copied before
// the mark so a store that aliases its cursor value cannot rewrite
// the reported transition. A ReadState failure aborts before the
// mark, like Bun's previous read.
func markThreadReadObserved(store Store, obs ThreadReadsObserver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "throughMessageId")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		throughID, err := decodeStringField(raw, "throughMessageId")
		if err != nil {
			return Result{}, err
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		prev, err := store.ReadState(ctx, taskID, threadID)
		if err != nil {
			return Result{}, err
		}
		var prevThrough *string
		if prev.ThroughMessageID != nil {
			copied := *prev.ThroughMessageID
			prevThrough = &copied
		}
		state, err := store.MarkRead(ctx, taskID, threadID, throughID)
		if err != nil {
			return Result{}, err
		}
		obs.ObserveThreadReadTransition(agentID, prevThrough, state.ThroughMessageID)
		return Result{Status: http.StatusOK, Body: state}, nil
	}
}
