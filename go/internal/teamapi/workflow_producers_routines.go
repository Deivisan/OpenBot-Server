package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Routine-results producer (routine-results-v1) and the
// workflows-chats-v1 gate. Bun serves the three admin routes behind
// admin.routineResults (route-routine-results.ts over
// RoutineResults.destination/setDestination/options in
// backend/routine-results), and announces workflows-chats-v1 exactly
// when workflows && routineResults are both served — the client lists
// telegram/slack workflow chats from these options. This host had the
// routes missing entirely; this file is the producer:
//
//   - options: the coordinator's RoutineResultOptionsProvider seam
//     (connections + places per messaging platform — the daemon adapts
//     its connector registry). Places are clipped at the codec limit
//     and platforms filter to slack/discord/telegram, mirroring the
//     Bun route's capability filter (the whatsapp codec variant is a
//     separate capability this host does not announce, so whatsapp
//     connections are excluded, never mislabeled).
//   - destination / setDestination: the persisted per-routine place
//     (routine_result_destinations, mirror of the Bun store table),
//     owner-checked against projection_agent_routines and the hidden
//     agent set, exactly like RoutineResults.destination/
//     setDestination (ownRoutine + connection exists).
//
// Not in scope (documented): the delivery pump (pending deliveries,
// retries, resend) has no team-codec routes and stays its own lane;
// clearing a destination here deletes the row without the Bun
// pending-delivery sweep that rides that pump.
//
// Attach with WithWorkflowProducerCapabilities; routine-results-v1
// and workflows-chats-v1 announce only with this producer (and, for
// chats, workflows) wired.

const (
	RoutineResultsCapability = "routine-results-v1"

	RoutineResultOptionsRoute        = "/v1/admin/routine-results/options"
	RoutineResultDestinationRoute    = "/v1/admin/routine-results/destination"
	RoutineResultSetDestinationRoute = "/v1/admin/routine-results/destination/update"
)

const (
	routineResultConnectionsMax = 32
	routineResultPlacesMax      = 10_000
	routineResultNameMax        = 256
	routineResultIdentifierMax  = 128
)

var routineResultPlatforms = map[string]bool{
	"slack": true, "discord": true, "telegram": true,
}

// RoutineResultPlace is one selectable place ({id, name}).
type RoutineResultPlace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RoutineResultConnection is one options connection.
type RoutineResultConnection struct {
	ConnectionID   string               `json:"connectionId"`
	Platform       string               `json:"platform"`
	ConnectionName string               `json:"connectionName"`
	Places         []RoutineResultPlace `json:"places"`
	PlacesFailed   bool                 `json:"placesFailed"`
}

// RoutineResultDestination is the persisted destination answer.
type RoutineResultDestination struct {
	ConnectionID   string `json:"connectionId"`
	Platform       string `json:"platform"`
	ConnectionName string `json:"connectionName"`
	PlaceID        string `json:"placeId"`
	PlaceName      string `json:"placeName"`
}

// RoutineResultOptionsProvider is the connections/places seam (Bun
// RoutineResultsDependencies.options over the messaging registry).
type RoutineResultOptionsProvider interface {
	Options(ctx context.Context) ([]RoutineResultConnection, error)
}

// RoutineResultsProducer serves the routine-results routes over the
// shared store plus the options provider seam.
type RoutineResultsProducer struct {
	Store    *WorkflowStore
	Provider RoutineResultOptionsProvider
	Now      func() time.Time
}

func (p *RoutineResultsProducer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

var routineResultSchema = []string{
	`CREATE TABLE IF NOT EXISTS routine_result_destinations (
		routine_id TEXT PRIMARY KEY,
		connection_id TEXT NOT NULL,
		platform TEXT NOT NULL,
		connection_name TEXT NOT NULL,
		place_id TEXT NOT NULL,
		place_name TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
}

// EnsureSchema creates the destinations table (idempotent).
func (p *RoutineResultsProducer) EnsureSchema(ctx context.Context) error {
	if p.Store == nil {
		return errInvalid("routine results store not wired")
	}
	for _, ddl := range routineResultSchema {
		if _, err := p.Store.db.Exec(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

// RoutineOwner mirrors RoutineResultStore.routineOwner.
func (p *RoutineResultsProducer) RoutineOwner(ctx context.Context, routineID string) (string, bool, error) {
	rows, err := p.Store.db.Query(ctx,
		`SELECT agent_id FROM projection_agent_routines WHERE routine_id = ?`, routineID)
	if err != nil {
		return "", false, err
	}
	if len(rows) == 0 {
		return "", false, nil
	}
	return rowString(rows[0], "agent_id"), true, nil
}

// Destination reads the persisted destination (nil = none).
func (p *RoutineResultsProducer) Destination(ctx context.Context, routineID string) (*RoutineResultDestination, error) {
	if err := p.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := p.Store.db.Query(ctx,
		`SELECT connection_id, platform, connection_name, place_id, place_name
		 FROM routine_result_destinations WHERE routine_id = ?`, routineID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	return &RoutineResultDestination{
		ConnectionID:   rowString(row, "connection_id"),
		Platform:       rowString(row, "platform"),
		ConnectionName: rowString(row, "connection_name"),
		PlaceID:        rowString(row, "place_id"),
		PlaceName:      rowString(row, "place_name"),
	}, nil
}

// SetDestination mirrors RoutineResultStore.setDestination for the
// destination row (null destination deletes). The updated_at keep
// rule mirrors Bun: rewriting the same connection+place preserves the
// stored timestamp.
func (p *RoutineResultsProducer) SetDestination(ctx context.Context, routineID string, destination *RoutineResultDestination) error {
	if err := p.EnsureSchema(ctx); err != nil {
		return err
	}
	now := p.now().UTC().Format("2006-01-02T15:04:05.000Z")
	if destination == nil {
		_, err := p.Store.db.Exec(ctx,
			`DELETE FROM routine_result_destinations WHERE routine_id = ?`, routineID)
		return err
	}
	_, err := p.Store.db.Exec(ctx,
		`INSERT INTO routine_result_destinations
			(routine_id, connection_id, platform, connection_name, place_id, place_name, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(routine_id) DO UPDATE SET
			platform = excluded.platform, connection_name = excluded.connection_name,
			place_name = excluded.place_name,
			updated_at = CASE
			  WHEN connection_id = excluded.connection_id AND place_id = excluded.place_id THEN updated_at
			  ELSE excluded.updated_at END,
			connection_id = excluded.connection_id, place_id = excluded.place_id`,
		routineID, destination.ConnectionID, destination.Platform, destination.ConnectionName,
		destination.PlaceID, destination.PlaceName, now)
	return err
}

func routineResultVisible(req Request, agentID string) error {
	if req.HiddenAgents != nil && req.HiddenAgents[agentID] {
		return errInvalid("agent not found")
	}
	return nil
}

// ownRoutine mirrors RoutineResults.ownRoutine: the routine must
// belong to the body agent, else the Bun 400 (routineGone message).
func (p *RoutineResultsProducer) ownRoutine(ctx context.Context, req Request, agentID, routineID string) error {
	if err := routineResultVisible(req, agentID); err != nil {
		return err
	}
	owner, found, err := p.RoutineOwner(ctx, routineID)
	if err != nil {
		return err
	}
	if !found || owner != agentID {
		return errInvalid("routine not found")
	}
	return nil
}

func routineResultValidName(s string) bool {
	return utf16Len(s) <= routineResultNameMax
}

func routineResultValidIdentifier(s string) bool {
	return s != "" && utf16Len(s) <= routineResultIdentifierMax
}

// Options implements the options producer step: provider rows filtered
// to the announced platforms, places clipped, codec bounds enforced
// (an out-of-contract provider answer is a host error, never clipped
// silently beyond the Bun route's own places slice).
func (p *RoutineResultsProducer) Options(ctx context.Context) ([]RoutineResultConnection, error) {
	if p.Provider == nil {
		return nil, errInvalid("routine result connections not wired")
	}
	rows, err := p.Provider.Options(ctx)
	if err != nil {
		return nil, err
	}
	out := []RoutineResultConnection{}
	for _, conn := range rows {
		if !routineResultPlatforms[conn.Platform] {
			continue
		}
		if !routineResultValidIdentifier(conn.ConnectionID) || !routineResultValidName(conn.ConnectionName) {
			return nil, &Error{Code: "host_error", Message: "routine result options failed validation", Status: http.StatusInternalServerError}
		}
		places := conn.Places
		if len(places) > routineResultPlacesMax {
			places = places[:routineResultPlacesMax]
		}
		checked := make([]RoutineResultPlace, 0, len(places))
		for _, place := range places {
			if !routineResultValidIdentifier(place.ID) || !routineResultValidName(place.Name) {
				return nil, &Error{Code: "host_error", Message: "routine result options failed validation", Status: http.StatusInternalServerError}
			}
			checked = append(checked, place)
		}
		out = append(out, RoutineResultConnection{
			ConnectionID:   conn.ConnectionID,
			Platform:       conn.Platform,
			ConnectionName: conn.ConnectionName,
			Places:         checked,
			PlacesFailed:   conn.PlacesFailed,
		})
	}
	if len(out) > routineResultConnectionsMax {
		return nil, &Error{Code: "host_error", Message: "routine result options failed validation", Status: http.StatusInternalServerError}
	}
	return out, nil
}

// connection finds one provider connection by id (setDestination's
// existence check, Bun dependencies.connection).
func (p *RoutineResultsProducer) connection(ctx context.Context, connectionID string) (RoutineResultConnection, bool, error) {
	options, err := p.Options(ctx)
	if err != nil {
		return RoutineResultConnection{}, false, err
	}
	for _, conn := range options {
		if conn.ConnectionID == connectionID {
			return conn, true, nil
		}
	}
	return RoutineResultConnection{}, false, nil
}

type routineResultDestinationBody struct {
	Destination *RoutineResultDestination `json:"destination"`
}

type routineResultOptionsBody struct {
	Connections []RoutineResultConnection `json:"connections"`
}

func routineResultRoutineInput(req Request) (agentID, routineID string, err error) {
	raw, err := decodeTurnBody(req.Body, []string{"agentId", "routineId"}, nil)
	if err != nil {
		return "", "", err
	}
	agentID, err = decodeWorkflowIdentifier(raw["agentId"], "agentId")
	if err != nil {
		return "", "", err
	}
	routineID, err = decodeWorkflowIdentifier(raw["routineId"], "routineId")
	return agentID, routineID, err
}

// OptionsHandler serves POST /v1/admin/routine-results/options.
func (p *RoutineResultsProducer) OptionsHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		connections, err := p.Options(ctx)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: routineResultOptionsBody{Connections: connections}}, nil
	}
}

// DestinationHandler serves POST /v1/admin/routine-results/destination.
func (p *RoutineResultsProducer) DestinationHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, routineID, err := routineResultRoutineInput(req)
		if err != nil {
			return Result{}, err
		}
		if err := p.ownRoutine(ctx, req, agentID, routineID); err != nil {
			return Result{}, err
		}
		destination, err := p.Destination(ctx, routineID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: routineResultDestinationBody{Destination: destination}}, nil
	}
}

// SetDestinationHandler serves POST
// /v1/admin/routine-results/destination/update.
func (p *RoutineResultsProducer) SetDestinationHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "routineId", "destination"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeWorkflowIdentifier(raw["agentId"], "agentId")
		if err != nil {
			return Result{}, err
		}
		routineID, err := decodeWorkflowIdentifier(raw["routineId"], "routineId")
		if err != nil {
			return Result{}, err
		}
		if err := p.ownRoutine(ctx, req, agentID, routineID); err != nil {
			return Result{}, err
		}
		var chosen *struct {
			ConnectionID string `json:"connectionId"`
			PlaceID      string `json:"placeId"`
			PlaceName    string `json:"placeName"`
		}
		if err := json.Unmarshal(raw["destination"], &chosen); err != nil {
			return Result{}, errInvalid("invalid destination")
		}
		if chosen == nil {
			if err := p.SetDestination(ctx, routineID, nil); err != nil {
				return Result{}, err
			}
			return Result{Status: http.StatusOK, Body: routineResultDestinationBody{}}, nil
		}
		if !routineResultValidIdentifier(chosen.ConnectionID) || !routineResultValidIdentifier(chosen.PlaceID) || !routineResultValidName(chosen.PlaceName) {
			return Result{}, errInvalid("invalid destination")
		}
		connection, found, err := p.connection(ctx, chosen.ConnectionID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, errInvalid("routine result connection is off")
		}
		destination := &RoutineResultDestination{
			ConnectionID:   connection.ConnectionID,
			Platform:       connection.Platform,
			ConnectionName: connection.ConnectionName,
			PlaceID:        chosen.PlaceID,
			PlaceName:      chosen.PlaceName,
		}
		if err := p.SetDestination(ctx, routineID, destination); err != nil {
			return Result{}, err
		}
		saved, err := p.Destination(ctx, routineID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: routineResultDestinationBody{Destination: saved}}, nil
	}
}
