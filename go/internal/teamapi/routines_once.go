package teamapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// RoutinesOnceStore is the one-shot surface the once routes call: the
// routines store's owner resolution plus list/create/update. It is the
// *routines.Store itself; the interface keeps the attach point honest
// about what the routes need.
type RoutinesOnceStore interface {
	ResolveOwner(ctx context.Context, kind, id string) (routines.Owner, error)
	ListOnce(ctx context.Context, owner routines.Owner) ([]routines.Routine, error)
	CreateOnce(ctx context.Context, owner routines.Owner, input routines.OnceInput) (routines.Routine, error)
	UpdateOnce(ctx context.Context, owner routines.Owner, routineID string, input routines.OnceInput) (routines.Routine, error)
}

// WithRoutinesOnce attaches the routines-once store to the
// list/create/update routes and announces `routines-once-v1`. Call it
// once at startup, after NewRouter, with the live store. Until it is
// called the routes answer an honest 400 and the capability stays
// unannounced. The routes follow the pinned contract
// (`packages/contracts/src/team-protocol/routines-once-v1.ts`): exactly
// three routes, no delete/read/test — a one-shot runs through the
// scheduler and is cancelled by updating it with `active: false`.
//
// onChanged, when set, fires after a successful create or update with
// the owner agent id (the `routines-changed` event; the daemon emits
// it to the bridge). It never fires when the store write fails.
func (r *Router) WithRoutinesOnce(s RoutinesOnceStore, onChanged func(agentID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/routines-once/list":
			r.routes[i].Handler = listRoutinesOnce(s)
		case "/v1/routines-once/create":
			r.routes[i].Handler = createRoutinesOnce(s, onChanged)
		case "/v1/routines-once/update":
			r.routes[i].Handler = updateRoutinesOnce(s, onChanged)
		}
	}
	for i := range r.defs {
		if r.defs[i].Name == "routines-once-v1" {
			r.defs[i].Announced = true
		}
	}
}

// routineError translates a routines-layer error into the dispatcher
// error: the routines Error already carries the wire code/message/
// status, so the translation is a retype, not a reinterpretation.
// Any other error passes through and the dispatcher answers 500.
func routineError(err error) error {
	if rerr, ok := err.(*routines.Error); ok {
		return &Error{Code: rerr.Code, Message: rerr.Message, Status: rerr.Status}
	}
	return err
}

// decodeOnceOwner extracts the `{kind, id}` owner object: exactly those
// two keys (the contract's `fields` decoder is exact), an identifier
// id. Whether the agent exists is the store's call (ResolveOwner
// 404s an unknown agent); a `channel` owner is 404 there too — this
// host has no channel store.
func decodeOnceOwner(raw map[string]json.RawMessage) (routines.Owner, error) {
	encoded, ok := raw["owner"]
	if !ok {
		return routines.Owner{}, errInvalid("request body is missing owner")
	}
	var owner map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &owner); err != nil {
		return routines.Owner{}, errInvalid("owner must be an object")
	}
	if len(owner) != 2 {
		return routines.Owner{}, errInvalid("owner must carry exactly kind and id")
	}
	var kind string
	if err := json.Unmarshal(owner["kind"], &kind); err != nil {
		return routines.Owner{}, errInvalid("owner.kind must be a string")
	}
	var id string
	if err := json.Unmarshal(owner["id"], &id); err != nil {
		return routines.Owner{}, errInvalid("owner.id must be a string")
	}
	if !validIdentifier(id) {
		return routines.Owner{}, errInvalid("invalid owner.id")
	}
	return routines.Owner{Kind: kind, ID: id}, nil
}

// resolveOnceOwner resolves the decoded owner against the store: an
// unknown agent and a `channel` owner are both 404 (the Rust host's
// `owner_of`).
func resolveOnceOwner(ctx context.Context, s RoutinesOnceStore, owner routines.Owner) (routines.Owner, error) {
	resolved, err := s.ResolveOwner(ctx, owner.Kind, owner.ID)
	if err != nil {
		return routines.Owner{}, routineError(err)
	}
	return resolved, nil
}

// decodeOnceString extracts an optional string field: absent or null
// reads as unset (the Rust host's `text_field` treats null as absent).
func decodeOnceString(raw map[string]json.RawMessage, key string) (*string, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " must be a string")
	}
	return &value, nil
}

// decodeOnceBool extracts an optional boolean field: absent or null
// reads as unset.
func decodeOnceBool(raw map[string]json.RawMessage, key string) (*bool, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var value bool
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " must be a boolean")
	}
	return &value, nil
}

// decodeOnceSchedule extracts an optional schedule field as raw JSON:
// absent or null reads as unset; the store validates the shape.
func decodeOnceSchedule(raw map[string]json.RawMessage) (json.RawMessage, error) {
	encoded, ok := raw["schedule"]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	return encoded, nil
}

// decodeOncePolicies extracts the three optional policy fields; the
// store validates the values.
func decodeOncePolicies(raw map[string]json.RawMessage) (limit, missed, runIn *string, err error) {
	if limit, err = decodeOnceString(raw, "limitPolicy"); err != nil {
		return nil, nil, nil, err
	}
	if missed, err = decodeOnceString(raw, "missedPolicy"); err != nil {
		return nil, nil, nil, err
	}
	if runIn, err = decodeOnceString(raw, "runIn"); err != nil {
		return nil, nil, nil, err
	}
	return limit, missed, runIn, nil
}

// listRoutinesOnce serves POST /v1/routines-once/list `{owner}` ->
// `{routines}` with the owner's one-shot routines, newest first.
func listRoutinesOnce(s RoutinesOnceStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"owner"}, nil)
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveOnceOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		found, err := s.ListOnce(ctx, owner)
		if err != nil {
			return Result{}, routineError(err)
		}
		if found == nil {
			found = []routines.Routine{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"routines": found}}, nil
	}
}

// createRoutinesOnce serves POST /v1/routines-once/create `{owner,
// name, instruction, active, timezone, schedule, limitPolicy?,
// missedPolicy?, runIn?}` -> `{routine}`. The instant must be in the
// future (400 otherwise) and the owner must stay under the codec cap.
func createRoutinesOnce(s RoutinesOnceStore, onChanged func(agentID string)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"owner", "name", "instruction", "active", "timezone", "schedule"},
			[]string{"limitPolicy", "missedPolicy", "runIn"})
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveOnceOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		name, err := decodeOnceString(raw, "name")
		if err != nil {
			return Result{}, err
		}
		instruction, err := decodeOnceString(raw, "instruction")
		if err != nil {
			return Result{}, err
		}
		active, err := decodeOnceBool(raw, "active")
		if err != nil {
			return Result{}, err
		}
		timezone, err := decodeOnceString(raw, "timezone")
		if err != nil {
			return Result{}, err
		}
		schedule, err := decodeOnceSchedule(raw)
		if err != nil {
			return Result{}, err
		}
		limitPolicy, missedPolicy, runIn, err := decodeOncePolicies(raw)
		if err != nil {
			return Result{}, err
		}
		routine, err := s.CreateOnce(ctx, owner, routines.OnceInput{
			Name: name, Instruction: instruction, Active: active,
			Timezone: timezone, Schedule: schedule,
			LimitPolicy: limitPolicy, MissedPolicy: missedPolicy, RunIn: runIn,
		})
		if err != nil {
			return Result{}, routineError(err)
		}
		if onChanged != nil {
			onChanged(owner.ID)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"routine": routine}}, nil
	}
}

// updateRoutinesOnce serves POST /v1/routines-once/update `{owner, id,
// name?, instruction?, active?, schedule?, limitPolicy?,
// missedPolicy?, runIn?}` -> `{routine}`. Missing fields keep the
// stored value; a supplied schedule recomputes `nextRunAt`, and a
// `once` instant in the past is a 400.
//
// The contract lists no `timezone` among the update options, so the
// route rejects it as an unexpected key — even though the Rust host
// reads it leniently and the store would honour it. A supplied
// schedule may use any released kind; the row is then kept but hidden
// from the once surface, so the answer is 404 `routine not found`
// (the Rust host's `load_row` filters through the once wire too).
func updateRoutinesOnce(s RoutinesOnceStore, onChanged func(agentID string)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"owner", "id"},
			[]string{"name", "instruction", "active", "schedule", "limitPolicy", "missedPolicy", "runIn"})
		if err != nil {
			return Result{}, err
		}
		owner, err := decodeOnceOwner(raw)
		if err != nil {
			return Result{}, err
		}
		owner, err = resolveOnceOwner(ctx, s, owner)
		if err != nil {
			return Result{}, err
		}
		routineID, err := decodeStringField(raw, "id")
		if err != nil {
			return Result{}, err
		}
		name, err := decodeOnceString(raw, "name")
		if err != nil {
			return Result{}, err
		}
		instruction, err := decodeOnceString(raw, "instruction")
		if err != nil {
			return Result{}, err
		}
		active, err := decodeOnceBool(raw, "active")
		if err != nil {
			return Result{}, err
		}
		schedule, err := decodeOnceSchedule(raw)
		if err != nil {
			return Result{}, err
		}
		limitPolicy, missedPolicy, runIn, err := decodeOncePolicies(raw)
		if err != nil {
			return Result{}, err
		}
		routine, err := s.UpdateOnce(ctx, owner, routineID, routines.OnceInput{
			Name: name, Instruction: instruction, Active: active,
			Schedule:    schedule,
			LimitPolicy: limitPolicy, MissedPolicy: missedPolicy, RunIn: runIn,
		})
		if err != nil {
			return Result{}, routineError(err)
		}
		if onChanged != nil {
			onChanged(owner.ID)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"routine": routine}}, nil
	}
}
