package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// The events-v1 webhook-routines management surface
// (docs/go-parity-inventory.md §6, misc: `events-v1.ts` PARTIAL), following
// the pinned contracts in
// packages/contracts/src/team-protocol/events-v1.ts:
//
//   - POST /v1/admin/events/status {} -> {supported, connected}
//   - POST /v1/admin/events/routines/list {owner} -> [routine]
//   - POST /v1/admin/events/routines/save {owner, name, instruction,
//     active, timezone, trigger, id?, limitPolicy?} ->
//     {routine, secret}
//   - POST /v1/admin/events/routines/delete {id, owner} -> {}
//   - POST /v1/admin/events/routines/test {id, owner} -> {}
//   - POST /v1/admin/events/routines/rotate-secret {id, owner} ->
//     {secret}
//   - POST /v1/admin/events/activity {owner, routineId, limit?} ->
//     [activity]
//
// The just-landed webhooks lane (webhooks.go) already serves the
// sibling secret/domain/test-event capabilities over the same stores;
// this file is the CRUD surface it explicitly left behind. Producers:
//
//   - Schedules: *routines.Store (ResolveOwner/ListRoutines/LoadRoutine/
//     SaveRoutine/DeleteRoutine/LoadOnce) — the `schedule` trigger kind.
//   - Webhooks: *routines.WebhookStore (List/Load/Save/DeleteWebhookRoutine,
//     RotateWebhookSecret, ListReceipts) — the `webhook` trigger kind.
//     Rotate reuses the store's rotate verbatim (sealed with the host
//     cipher, plaintext returned once); this file never seals, logs or
//     persists a secret itself.
//   - Tester (optional): the manual-test producer behind
//     /routines/test (Bun's routines.test: one manual run, source
//     "test", no trigger completion, no webhook receipt).
//   - Relay (optional): connected() for /status. Unwired it answers
//     connected:false honestly — management is local, no external
//     delivery is connected (the webhook.go execution gap).
//
// EventsRoutes builds the route table from the deps actually wired, and
// EventsCapabilities names `events-v1` only when every producer behind
// the seven routes is present (announce only with producer + test):
// without the tester the test route is not registered at all (404), so
// the capability stays unannounced while the other six routes still
// serve. All seven routes are Admin (Bun adminRoute; the Router's
// Admin gate answers 403 to a remote non-admin peer).
//
// Semantics mirror the Bun host (host-events-service.ts,
// host-events-inputs.ts, routine-store.ts), with the Go house rules
// where the landed lanes set them (exact body keys, owner resolution
// 404 for unknown agent/channel, routine errors retyped through
// routineError):
//
//   - list merges schedule and webhook routines of the owner, newest
//     updated first (Bun: ORDER BY updated_at DESC, routine_id), and
//     drops `once` schedules — one-shots live on routines-once/* only
//     (the Bun route's released-schedule filter; the Go recurring
//     stores already exclude them).
//   - save replaces the whole trigger: a webhook save over a schedule
//     routine converts it (SaveWebhookRoutine carries fields over and
//     deletes the schedule trigger; a fresh secret is minted and
//     returned once), and a schedule save over a schedule routine is a
//     plain update. A schedule save over a WEBHOOK routine 404s today:
//     routines.Store.SaveRoutine loads through LoadRoutine, which
//     requires a trigger row (see coordinator additions below).
//   - delete resolves the kind by probing (webhook first, so a stale
//     webhook row is never orphaned), then deletes through the owning
//     store; unknown routine or owner is 404. A one-shot id is 404
//     here (no delete-once producer exists; once cancellation is
//     active:false on routines-once/update).
//   - test starts ONE manual run through the Tester seam and answers
//     {} (the run itself rides the runs surfaces); the draft 201 of
//     the baseline /routines/{id}/test route is a different codec.
//   - activity requires the routine to exist (any kind, once
//     included — Bun's #requireRoutine), then returns its webhook
//     receipts newest first (schedule/once routines have none: []).
//     Limit follows the Bun parser: absent = 50, else a safe integer
//     in 1..500 (the codec's `count` is looser; the impl is the bar).
//   - Text limits are UTF-16 units (JS .length). Name follows the Bun
//     impl's INPUT_LIMITS.routineName (80), not the codec's looser
//     256: routine-store validateFields rejects longer names on both
//     trigger kinds. Instruction is 100000, timezone 128.
//
// Coordinator wiring (shared files this lane must not edit):
//
//  1. Manifest: add the `events-v1` CapabilityDef to capabilityDefs()
//     in teamapi.go with the seven RouteRefs below (Announced false),
//     router.AddRoutes(EventsRoutes(deps)) at startup, and flip the
//     def's Announced to true iff EventsCapabilities(deps) contains
//     "events-v1" (the WithRoutinesOnce flip pattern). Until then the
//     routes serve unannounced once added, like the other AddRoutes
//     seams.
//
//  2. Tester producer (required for the test route + announcement):
//     Scheduler.RunNow covers schedule/once routines only — it loads
//     through LoadRoutine, which misses triggerless webhook rows. Add
//     to internal/routines (webhook_receive.go):
//
//     func (w *WebhookStore) TestRoutine(ctx context.Context,
//     owner Owner, routineID string) error
//
//     semantics: LoadWebhookRoutine (ErrNotFound when missing or not
//     a webhook routine); nil executor -> ErrInvalid("routine test is
//     not available on this host") BEFORE any run row; otherwise
//     InsertRun(manual, source "test", scheduledFor now) with the
//     routine instruction VERBATIM (no event envelope, no receipt),
//     FinishRun running -> Execute(Quiet=false) -> succeeded/failed
//     (turn failure still answers success, like RunNow), then
//     w.changed(owner.ID). The daemon then composes the
//     EventsTestRunner seam (Scheduler.RunNow first, WebhookStore.
//     TestRoutine on a routines 404) — a ~15-line adapter; no
//     Scheduler change is needed. (Bun also refuses the test while
//     the agent may not drain — "wait for the agent"; the Go host has
//     no may-drain gate on any test surface today, accepted parity
//     gap consistent with the landed baseline test route.)
//
//  3. Webhook revocation in the recurring store (already flagged in
//     routines/webhook.go): SaveRoutine/DeleteRoutine in store.go
//     must delete projection_routine_webhooks /
//     projection_webhook_receipts rows of the routine (and drop the
//     agent key through the WebhookStore seam) so (a) a schedule save
//     can convert a webhook routine instead of 404ing at LoadRoutine,
//     and (b) a baseline DELETE never orphans a webhook row. The
//     events delete above is correct today because it probes the
//     webhook store first; the events schedule-save conversion is
//     the part blocked on this item.
//
//  4. Store rune ceilings vs codec: SaveRoutine bounds instruction to
//     4000 runes (the Rust-era RecurringInstructionLimit) and both
//     save paths bound name to 120 runes, inside this codec's
//     100000/80 UTF-16 handler bounds — a codec-valid long schedule
//     instruction answers 400 from the store until the coordinator
//     aligns the ceilings (the recurring handler already enforces
//     its own tighter codec bounds, so raising the store ceilings is
//     safe there).
//
//  5. Relay: wire EventsRelay.Connected from the ingress relay when
//     it exists; url stays null and connected false until then.
const EventsCapability = "events-v1"

// EventsScheduleStore is the schedule-kind surface the events routes
// call. *routines.Store implements it.
type EventsScheduleStore interface {
	ResolveOwner(ctx context.Context, kind, id string) (routines.Owner, error)
	ListRoutines(ctx context.Context, agentID string) ([]routines.Routine, error)
	LoadRoutine(ctx context.Context, agentID, routineID string) (routines.Routine, error)
	SaveRoutine(ctx context.Context, agentID, routineID string, input routines.RoutineInput) (routines.Routine, error)
	DeleteRoutine(ctx context.Context, agentID, routineID string) error
	LoadOnce(ctx context.Context, owner routines.Owner, routineID string) (routines.Routine, error)
}

// EventsWebhookStore is the webhook-kind surface the events routes
// call. *routines.WebhookStore implements it.
type EventsWebhookStore interface {
	ListWebhookRoutines(ctx context.Context, agentID string) ([]routines.WebhookRoutine, error)
	LoadWebhookRoutine(ctx context.Context, agentID, routineID string) (routines.WebhookRoutine, error)
	SaveWebhookRoutine(ctx context.Context, agentID, routineID string, input routines.WebhookSaveInput) (routines.WebhookRoutine, *string, error)
	DeleteWebhookRoutine(ctx context.Context, agentID, routineID string) error
	RotateWebhookSecret(ctx context.Context, owner routines.Owner, routineID string) (string, error)
	ListReceipts(ctx context.Context, owner routines.Owner, routineID string, limit int) ([]routines.WebhookReceipt, error)
}

// EventsTestRunner is the manual-test producer (Bun's routines.test):
// start one manual run (source "test") of the routine and report only
// failure. It must 404 an unknown routine or foreign owner. The
// coordinator wires it (see the file doc, item 2); until then the
// test route is not registered.
type EventsTestRunner interface {
	TestRoutine(ctx context.Context, owner routines.Owner, routineID string) error
}

// EventsRelay is the ingress-relay status surface /status reads.
type EventsRelay interface {
	Connected() bool
}

// EventsRoutinesDeps is everything the events routes need. A nil
// Webhooks or Schedules drops the whole surface (the two kinds are
// served together, like the Bun unified list); a nil Tester drops
// only the test route; a nil Relay reports connected:false.
type EventsRoutinesDeps struct {
	Webhooks  EventsWebhookStore
	Schedules EventsScheduleStore
	Tester    EventsTestRunner
	Relay     EventsRelay
}

// EventsCapabilities returns the capability names this deps set can
// honestly announce: `events-v1` only when every producer behind all
// seven routes is wired (see the file doc).
func EventsCapabilities(deps EventsRoutinesDeps) []string {
	if deps.Webhooks != nil && deps.Schedules != nil && deps.Tester != nil {
		return []string{EventsCapability}
	}
	return []string{}
}

// EventsRoutes builds the admin routes for the producers present.
// Every route is Admin; the manager gates by peer role in
// DispatchQuery before any handler runs.
func EventsRoutes(deps EventsRoutinesDeps) []Route {
	if deps.Webhooks == nil || deps.Schedules == nil {
		return []Route{}
	}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/admin/events/status", Capability: EventsCapability, Admin: true, Handler: eventsStatus(deps.Relay)},
		{Method: "POST", Pattern: "/v1/admin/events/routines/list", Capability: EventsCapability, Admin: true, Handler: listEventsRoutines(deps)},
		{Method: "POST", Pattern: "/v1/admin/events/routines/save", Capability: EventsCapability, Admin: true, Handler: saveEventsRoutine(deps)},
		{Method: "POST", Pattern: "/v1/admin/events/routines/delete", Capability: EventsCapability, Admin: true, Handler: deleteEventsRoutine(deps)},
		{Method: "POST", Pattern: "/v1/admin/events/routines/rotate-secret", Capability: EventsCapability, Admin: true, Handler: rotateEventsSecret(deps)},
		{Method: "POST", Pattern: "/v1/admin/events/activity", Capability: EventsCapability, Admin: true, Handler: listEventsActivity(deps)},
	}
	if deps.Tester != nil {
		routes = append(routes, Route{Method: "POST", Pattern: "/v1/admin/events/routines/test", Capability: EventsCapability, Admin: true, Handler: testEventsRoutine(deps)})
	}
	return routes
}

// --- wire shapes ------------------------------------------------------------

// eventsRoutineWire is one routine in the events-v1 wire shape: the
// contract's `routine` codec (owner-carrying, trigger as the
// schedule/webhook variants, limitPolicy optional, no
// missedPolicy/runIn — those keys would fail the client decoder).
// Timestamps are plain strings: a legacy row without one emits ""
// (the codec's string(64) accepts it; null would not decode).
type eventsRoutineWire struct {
	ID          string          `json:"id"`
	Owner       eventsOwnerWire `json:"owner"`
	Name        string          `json:"name"`
	Instruction string          `json:"instruction"`
	Active      bool            `json:"active"`
	Timezone    string          `json:"timezone"`
	Trigger     map[string]any  `json:"trigger"`
	LimitPolicy *string         `json:"limitPolicy,omitempty"`
	CreatedAt   string          `json:"createdAt"`
	UpdatedAt   string          `json:"updatedAt"`
}

type eventsOwnerWire struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// derefOrEmpty renders a nullable stored timestamp for the wire.
func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// eventsLimitPolicy keeps only values the codec's oneOf accepts, so a
// legacy row with an unknown stored policy omits the key instead of
// poisoning the client's response decoder.
func eventsLimitPolicy(s *string) *string {
	if s == nil {
		return nil
	}
	if *s == routines.LimitPolicyWait || *s == routines.LimitPolicySkip {
		return s
	}
	return nil
}

// scheduleWire renders a recurring routine in the events shape.
func scheduleWire(owner routines.Owner, r routines.Routine) eventsRoutineWire {
	return eventsRoutineWire{
		ID:          r.ID,
		Owner:       eventsOwnerWire{Kind: owner.Kind, ID: owner.ID},
		Name:        r.Name,
		Instruction: r.Instruction,
		Active:      r.Active,
		Timezone:    r.Timezone,
		Trigger:     map[string]any{"kind": "schedule", "schedule": r.Trigger.Schedule},
		LimitPolicy: eventsLimitPolicy(r.LimitPolicy),
		CreatedAt:   derefOrEmpty(r.CreatedAt),
		UpdatedAt:   derefOrEmpty(r.UpdatedAt),
	}
}

// webhookWire renders a webhook routine in the events shape (the
// store's TriggerWire is the codec's webhook variant verbatim).
func webhookWire(owner routines.Owner, r routines.WebhookRoutine) eventsRoutineWire {
	return eventsRoutineWire{
		ID:          r.ID,
		Owner:       eventsOwnerWire{Kind: owner.Kind, ID: owner.ID},
		Name:        r.Name,
		Instruction: r.Instruction,
		Active:      r.Active,
		Timezone:    r.Timezone,
		Trigger:     r.TriggerWire(),
		LimitPolicy: eventsLimitPolicy(r.LimitPolicy),
		CreatedAt:   derefOrEmpty(r.CreatedAt),
		UpdatedAt:   derefOrEmpty(r.UpdatedAt),
	}
}

// resolveEventsOwner resolves the decoded owner against the schedule
// store: unknown agent and channel owners are 404 (no channel store
// on this host), the rolled-out house rule.
func resolveEventsOwner(ctx context.Context, deps EventsRoutinesDeps, owner routines.Owner) (routines.Owner, error) {
	resolved, err := deps.Schedules.ResolveOwner(ctx, owner.Kind, owner.ID)
	if err != nil {
		return routines.Owner{}, routineError(err)
	}
	return resolved, nil
}

// --- handlers ---------------------------------------------------------------

// eventsStatus serves POST /v1/admin/events/status {} ->
// {supported:true, connected}: supported because the management
// surface is served; connected reports the relay seam (false until
// one is wired — the Bun shape with relay.connected()).
func eventsStatus(relay EventsRelay) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		connected := relay != nil && relay.Connected()
		return Result{Status: http.StatusOK, Body: map[string]any{"supported": true, "connected": connected}}, nil
	}
}

// listEventsRoutines serves POST /v1/admin/events/routines/list
// {owner} -> [routine]: the owner's schedule and webhook routines
// merged, updatedAt descending then id ascending (the Bun list
// order). `once` rows never appear (the recurring stores exclude
// them, and the handler filters again defensively).
func listEventsRoutines(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		schedules, err := deps.Schedules.ListRoutines(ctx, owner.ID)
		if err != nil {
			return Result{}, routineError(err)
		}
		webhooks, err := deps.Webhooks.ListWebhookRoutines(ctx, owner.ID)
		if err != nil {
			return Result{}, routineError(err)
		}
		out := make([]eventsRoutineWire, 0, len(schedules)+len(webhooks))
		for _, r := range schedules {
			if routines.ScheduleKind(r.Trigger.Schedule) == "once" {
				continue
			}
			out = append(out, scheduleWire(owner, r))
		}
		for _, r := range webhooks {
			out = append(out, webhookWire(owner, r))
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].UpdatedAt != out[j].UpdatedAt {
				return out[i].UpdatedAt > out[j].UpdatedAt
			}
			return out[i].ID < out[j].ID
		})
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// eventsTextField extracts a required wire text field: a string,
// non-blank after trimming, at most maxUTF16 UTF-16 units (the
// Bun requiredString rule; the store trims on save).
func eventsTextField(raw map[string]json.RawMessage, key string, maxUTF16 int) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	if strings.TrimSpace(value) == "" || utf16Len(value) > maxUTF16 {
		return "", errInvalid(key + " is invalid")
	}
	return value, nil
}

// decodeEventsRefID extracts a required routine id (identifier,
// at most 128 UTF-16 units — the contract's identifier decoder).
func decodeEventsRefID(raw map[string]json.RawMessage, key string) (string, error) {
	var id string
	if err := json.Unmarshal(raw[key], &id); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	if !validIdentifier(id) || utf16Len(id) > 128 {
		return "", errInvalid("invalid " + key)
	}
	return id, nil
}

// saveEventsRoutine serves POST /v1/admin/events/routines/save
// {owner, name, instruction, active, timezone, trigger, id?,
// limitPolicy?} -> {routine, secret}: create (no id) or full update
// of either trigger kind. The response secret is non-null exactly
// when a new webhook route was minted (create or conversion) — shown
// once, then only sealed ciphertext remains in the store.
func saveEventsRoutine(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"owner", "name", "instruction", "active", "timezone", "trigger"},
			[]string{"id", "limitPolicy"})
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		// Bun impl bound (INPUT_LIMITS.routineName = 80 UTF-16), not
		// the codec's 256 — see the file doc.
		name, err := eventsTextField(raw, "name", 80)
		if err != nil {
			return Result{}, err
		}
		instruction, err := eventsTextField(raw, "instruction", 100000)
		if err != nil {
			return Result{}, err
		}
		timezone, err := eventsTextField(raw, "timezone", 128)
		if err != nil {
			return Result{}, err
		}
		var active bool
		if string(raw["active"]) == "null" {
			return Result{}, errInvalid("active must be a boolean")
		}
		if err := json.Unmarshal(raw["active"], &active); err != nil {
			return Result{}, errInvalid("active must be a boolean")
		}
		routineID := ""
		if _, present := raw["id"]; present && string(raw["id"]) != "null" {
			if routineID, err = decodeEventsRefID(raw, "id"); err != nil {
				return Result{}, err
			}
		}
		var limitPolicy *string
		if _, present := raw["limitPolicy"]; present && string(raw["limitPolicy"]) != "null" {
			var value string
			if err := json.Unmarshal(raw["limitPolicy"], &value); err != nil {
				return Result{}, errInvalid("limitPolicy must be a string")
			}
			if value != routines.LimitPolicyWait && value != routines.LimitPolicySkip {
				return Result{}, errInvalid("limitPolicy is invalid")
			}
			limitPolicy = &value
		}

		var trigger map[string]json.RawMessage
		if err := json.Unmarshal(raw["trigger"], &trigger); err != nil {
			return Result{}, errInvalid("trigger must be an object")
		}
		var kind string
		if err := json.Unmarshal(trigger["kind"], &kind); err != nil {
			return Result{}, errInvalid("trigger.kind must be a string")
		}
		switch kind {
		case "schedule":
			if err := eventsExactKeys(trigger, "kind", "schedule"); err != nil {
				return Result{}, err
			}
			schedule := trigger["schedule"]
			if err := validateEventsSchedule(schedule); err != nil {
				return Result{}, err
			}
			routine, err := deps.Schedules.SaveRoutine(ctx, owner.ID, routineID, routines.RoutineInput{
				Name:        &name,
				Instruction: &instruction,
				Active:      &active,
				Timezone:    &timezone,
				Schedule:    schedule,
				LimitPolicy: limitPolicy,
			})
			if err != nil {
				return Result{}, routineError(err)
			}
			return Result{Status: http.StatusOK, Body: map[string]any{
				"routine": scheduleWire(owner, routine),
				"secret":  nil,
			}}, nil
		case "webhook":
			if err := eventsExactKeys(trigger, "kind", "eventType", "filters"); err != nil {
				return Result{}, err
			}
			eventType, filters, err := decodeEventsWebhookTrigger(trigger)
			if err != nil {
				return Result{}, err
			}
			routine, secret, err := deps.Webhooks.SaveWebhookRoutine(ctx, owner.ID, routineID, routines.WebhookSaveInput{
				Name:        &name,
				Instruction: &instruction,
				Active:      &active,
				Timezone:    &timezone,
				EventType:   eventType,
				Filters:     filters,
				LimitPolicy: limitPolicy,
			})
			if err != nil {
				return Result{}, routineError(err)
			}
			return Result{Status: http.StatusOK, Body: map[string]any{
				"routine": webhookWire(owner, routine),
				"secret":  secret,
			}}, nil
		default:
			return Result{}, errInvalid("trigger.kind is invalid")
		}
	}
}

// decodeEventsWebhookTrigger decodes the events webhook triggerInput
// variant: {kind:"webhook", eventType: string|null, filters:
// [{pointer, value}]} with the contract bounds (eventType 256 UTF-16,
// at most 128 filters, pointer a valid JSON Pointer ≤2048, value a
// scalar). The store re-validates; this keeps the 400 at the codec.
func decodeEventsWebhookTrigger(trigger map[string]json.RawMessage) (*string, []routines.WebhookFilter, error) {
	var eventType *string
	if string(trigger["eventType"]) != "null" {
		var value string
		if err := json.Unmarshal(trigger["eventType"], &value); err != nil {
			return nil, nil, errInvalid("trigger.eventType must be a string or null")
		}
		if utf16Len(value) > routines.WebhookEventTypeMaxLength {
			return nil, nil, errInvalid("trigger.eventType is too long")
		}
		eventType = &value
	}
	var filterObjects []map[string]json.RawMessage
	if err := json.Unmarshal(trigger["filters"], &filterObjects); err != nil {
		return nil, nil, errInvalid("trigger.filters must be an array")
	}
	if len(filterObjects) > routines.WebhookFiltersLimit {
		return nil, nil, errInvalid("trigger.filters is too long")
	}
	for _, obj := range filterObjects {
		if err := eventsExactKeys(obj, "pointer", "value"); err != nil {
			return nil, nil, err
		}
	}
	var filters []routines.WebhookFilter
	if err := json.Unmarshal(trigger["filters"], &filters); err != nil {
		return nil, nil, errInvalid("trigger.filters is invalid")
	}
	for _, filter := range filters {
		if utf16Len(filter.Pointer) > routines.WebhookFilterPointerMaxLength ||
			!routines.ValidFilterPointer(filter.Pointer) || !routines.IsEventScalar(filter.Value) {
			return nil, nil, errInvalid("trigger.filters is invalid")
		}
	}
	if filters == nil {
		filters = []routines.WebhookFilter{}
	}
	return eventType, filters, nil
}

// deleteEventsRoutine serves POST /v1/admin/events/routines/delete
// {id, owner} -> {}: the kind is resolved by probing the webhook
// store first (so a webhook routine — or a stale row behind one —
// is deleted whole), then the schedule store. Unknown routine,
// one-shot id, unknown agent and channel owners are 404.
func deleteEventsRoutine(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		if _, err := deps.Webhooks.LoadWebhookRoutine(ctx, owner.ID, id); err == nil {
			if err := deps.Webhooks.DeleteWebhookRoutine(ctx, owner.ID, id); err != nil {
				return Result{}, routineError(err)
			}
			return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
		} else if !routines.IsNotFound(err) {
			return Result{}, routineError(err)
		}
		if _, err := deps.Schedules.LoadRoutine(ctx, owner.ID, id); err != nil {
			// Unknown, foreign, triggerless-without-webhook and
			// one-shot ids all land here: events delete has no
			// once producer, so the answer is the same 404.
			return Result{}, routineError(err)
		}
		if err := deps.Schedules.DeleteRoutine(ctx, owner.ID, id); err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// testEventsRoutine serves POST /v1/admin/events/routines/test
// {id, owner} -> {}: one manual test run through the Tester seam
// (any trigger kind; the seam 404s unknown routines). Registered
// only when a tester is wired.
func testEventsRoutine(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		if err := deps.Tester.TestRoutine(ctx, owner, id); err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// rotateEventsSecret serves POST /v1/admin/events/routines/
// rotate-secret {id, owner} -> {secret}: the store mints and seals a
// new signing secret and returns the plaintext once; the old secret
// stops verifying immediately. A schedule (non-webhook) routine is
// 404 through the store's route requirement. The secret is never
// logged here.
func rotateEventsSecret(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"id", "owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, owner, err := decodeWebhookRef(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		secret, err := deps.Webhooks.RotateWebhookSecret(ctx, owner, id)
		if err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"secret": secret}}, nil
	}
}

// listEventsActivity serves POST /v1/admin/events/activity {owner,
// routineId, limit?} -> [activity]: the routine's webhook receipts,
// newest first. The routine must exist (any kind — Bun's
// #requireRoutine); schedule and once routines simply have no
// receipts. Limit: absent = 50, else a safe integer in 1..500 (the
// Bun parser's bound).
func listEventsActivity(deps EventsRoutinesDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"owner", "routineId"}, []string{"limit"})
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		routineID, err := decodeEventsRefID(raw, "routineId")
		if err != nil {
			return Result{}, err
		}
		limit := 50
		if encoded, present := raw["limit"]; present {
			var value float64
			if err := json.Unmarshal(encoded, &value); err != nil ||
				math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) ||
				value < 1 || value > 500 {
				return Result{}, errInvalid("limit is invalid")
			}
			limit = int(value)
		}
		owner, err = resolveEventsOwner(ctx, deps, owner)
		if err != nil {
			return Result{}, err
		}
		// Existence probe, Bun #requireRoutine parity: webhook,
		// schedule, then once rows all count; receipts only ever
		// exist for webhook routines.
		if _, err := deps.Webhooks.LoadWebhookRoutine(ctx, owner.ID, routineID); err == nil {
			receipts, err := deps.Webhooks.ListReceipts(ctx, owner, routineID, limit)
			if err != nil {
				return Result{}, routineError(err)
			}
			if receipts == nil {
				receipts = []routines.WebhookReceipt{}
			}
			return Result{Status: http.StatusOK, Body: receipts}, nil
		} else if !routines.IsNotFound(err) {
			return Result{}, routineError(err)
		}
		if _, err := deps.Schedules.LoadRoutine(ctx, owner.ID, routineID); err == nil {
			return Result{Status: http.StatusOK, Body: []routines.WebhookReceipt{}}, nil
		} else if !routines.IsNotFound(err) {
			return Result{}, routineError(err)
		}
		if _, err := deps.Schedules.LoadOnce(ctx, owner, routineID); err != nil {
			return Result{}, routineError(err)
		}
		return Result{Status: http.StatusOK, Body: []routines.WebhookReceipt{}}, nil
	}
}

// --- schedule codec validation ----------------------------------------------

// eventsExactKeys rejects any key outside the allowed set (the
// contract's fields decoder is exact at the Go boundary, the house
// rule) — missing-key checks ride on the per-kind validators.
func eventsExactKeys(obj map[string]json.RawMessage, allowed ...string) error {
	set := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		set[key] = true
	}
	for key := range obj {
		if !set[key] {
			return errInvalid("unexpected key " + key)
		}
	}
	return nil
}

func eventsObj(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, errInvalid("schedule is invalid")
	}
	return obj, nil
}

// eventsScheduleInt reads one integer field in [min, max]: a JSON
// number that is a safe integer in range (the codec's
// integerInRange). Key presence is the caller's exact-keys check.
func eventsScheduleInt(obj map[string]json.RawMessage, key string, min, max int64) error {
	encoded, ok := obj[key]
	if !ok {
		return errInvalid("schedule." + key + " is required")
	}
	var value float64
	if string(encoded) == "null" {
		return errInvalid("schedule is invalid")
	}
	if err := json.Unmarshal(encoded, &value); err != nil ||
		math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) ||
		value < float64(min) || value > float64(max) || math.Abs(value) > 9007199254740991 {
		return errInvalid("schedule is invalid")
	}
	return nil
}

func eventsScheduleTime(obj map[string]json.RawMessage, key string) error {
	encoded, ok := obj[key]
	if !ok {
		return errInvalid("schedule." + key + " is required")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || !routines.ValidTime(value) {
		return errInvalid("schedule is invalid")
	}
	return nil
}

func eventsScheduleString(obj map[string]json.RawMessage, key string, maxUTF16 int) error {
	encoded, ok := obj[key]
	if !ok {
		return errInvalid("schedule." + key + " is required")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || value == "" || utf16Len(value) > maxUTF16 {
		return errInvalid("schedule is invalid")
	}
	return nil
}

// eventsScheduleIntList validates a non-empty integer list field
// (the codec's nonEmptyList): length 1..maxLen, each a safe integer
// in [min, max].
func eventsScheduleIntList(obj map[string]json.RawMessage, key string, min, max int64, maxLen int) error {
	encoded, ok := obj[key]
	if !ok {
		return errInvalid("schedule." + key + " is required")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil || len(items) == 0 || len(items) > maxLen {
		return errInvalid("schedule is invalid")
	}
	for _, item := range items {
		var value float64
		if string(item) == "null" {
			return errInvalid("schedule is invalid")
		}
		if err := json.Unmarshal(item, &value); err != nil ||
			math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) ||
			value < float64(min) || value > float64(max) {
			return errInvalid("schedule is invalid")
		}
	}
	return nil
}

// eventsScheduleTimestamp validates the interval anchorAt (the
// codec's routineTimestamp: non-empty, ≤64 UTF-16, Date.parse-able;
// Go accepts the RFC3339 family plus a bare date).
func eventsScheduleTimestamp(obj map[string]json.RawMessage, key string) error {
	encoded, ok := obj[key]
	if !ok {
		return errInvalid("schedule." + key + " is required")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || value == "" || utf16Len(value) > 64 {
		return errInvalid("schedule is invalid")
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if _, err := time.Parse(layout, value); err == nil {
			return nil
		}
	}
	return errInvalid("schedule is invalid")
}

func eventsChoice(obj map[string]json.RawMessage, key string, choices ...string) error {
	var value string
	if err := json.Unmarshal(obj[key], &value); err != nil {
		return errInvalid("schedule is invalid")
	}
	for _, choice := range choices {
		if value == choice {
			return nil
		}
	}
	return errInvalid("schedule is invalid")
}

// validateEventsSchedule validates a trigger.schedule document
// against the events-v1 routineSchedule codec exactly (variant,
// keys, integer ranges, HH:MM times, non-empty lists, custom
// expression ≤255). `once` is not an events schedule kind and is
// rejected here; the store re-validates what it persists (next
// occurrence, timezone).
func validateEventsSchedule(raw json.RawMessage) error {
	obj, err := eventsObj(raw)
	if err != nil {
		return err
	}
	var kind string
	if err := json.Unmarshal(obj["kind"], &kind); err != nil {
		return errInvalid("schedule.kind must be a string")
	}
	switch kind {
	case "hourly":
		if err := eventsExactKeys(obj, "kind", "minute"); err != nil {
			return err
		}
		return eventsScheduleInt(obj, "minute", 0, 59)
	case "daily", "weekdays":
		if err := eventsExactKeys(obj, "kind", "time"); err != nil {
			return err
		}
		return eventsScheduleTime(obj, "time")
	case "weekly":
		if err := eventsExactKeys(obj, "kind", "weekday", "time"); err != nil {
			return err
		}
		if err := eventsScheduleInt(obj, "weekday", 0, 6); err != nil {
			return err
		}
		return eventsScheduleTime(obj, "time")
	case "monthly":
		if err := eventsExactKeys(obj, "kind", "day", "time"); err != nil {
			return err
		}
		if err := eventsScheduleInt(obj, "day", 1, 31); err != nil {
			return err
		}
		return eventsScheduleTime(obj, "time")
	case "interval":
		if err := eventsExactKeys(obj, "kind", "amount", "unit", "anchorAt"); err != nil {
			return err
		}
		if err := eventsScheduleInt(obj, "amount", 1, 100000); err != nil {
			return err
		}
		if err := eventsChoice(obj, "unit", "minutes", "hours", "days"); err != nil {
			return err
		}
		return eventsScheduleTimestamp(obj, "anchorAt")
	case "advanced":
		return validateEventsAdvancedSchedule(obj)
	case "custom":
		if err := eventsExactKeys(obj, "kind", "expression"); err != nil {
			return err
		}
		return eventsScheduleString(obj, "expression", 255)
	default:
		return errInvalid("schedule.kind is invalid")
	}
}

func validateEventsAdvancedSchedule(obj map[string]json.RawMessage) error {
	if err := eventsExactKeys(obj, "kind", "months", "days", "time"); err != nil {
		return err
	}
	if err := eventsScheduleIntList(obj, "months", 1, 12, 12); err != nil {
		return err
	}
	days, err := eventsObj(obj["days"])
	if err != nil {
		return err
	}
	var daysKind string
	if err := json.Unmarshal(days["kind"], &daysKind); err != nil {
		return errInvalid("schedule is invalid")
	}
	switch daysKind {
	case "every-day":
		if err := eventsExactKeys(days, "kind"); err != nil {
			return err
		}
	case "days-of-week":
		if err := eventsExactKeys(days, "kind", "days"); err != nil {
			return err
		}
		if err := eventsScheduleIntList(days, "days", 0, 6, 7); err != nil {
			return err
		}
	case "days-of-month":
		if err := eventsExactKeys(days, "kind", "days"); err != nil {
			return err
		}
		if err := eventsScheduleIntList(days, "days", 1, 31, 31); err != nil {
			return err
		}
	default:
		return errInvalid("schedule is invalid")
	}
	times, err := eventsObj(obj["time"])
	if err != nil {
		return err
	}
	var timeKind string
	if err := json.Unmarshal(times["kind"], &timeKind); err != nil {
		return errInvalid("schedule is invalid")
	}
	switch timeKind {
	case "at-time":
		if err := eventsExactKeys(times, "kind", "time"); err != nil {
			return err
		}
		return eventsScheduleTime(times, "time")
	case "every":
		if err := eventsExactKeys(times, "kind", "amount", "unit"); err != nil {
			return err
		}
		if err := eventsScheduleInt(times, "amount", 1, 100000); err != nil {
			return err
		}
		return eventsChoice(times, "unit", "minutes", "hours")
	default:
		return errInvalid("schedule is invalid")
	}
}
