package teamapi

import (
	"encoding/json"
	"math"
	"sync"
	"time"
)

// Workflow presence relay (workflow-presence-v1): the transport-
// free port of Bun's WorkflowPresenceRelay
// (src/main/team-api/workflow-presence-relay.ts at the fork pin).
// Peers send `workflow-spot` controls while viewing a workflow;
// the relay admits a seat only when canView says the peer may see
// that workflow, sends the joiner a snapshot of the other members'
// spots, broadcasts spot changes to the workflow, and expires
// seats that go stale. The contract shapes and limits are
// team-protocol/workflow-presence-v1.ts.
//
// Synchronous adaptation (documented divergence): Bun throttles
// publishes to one per 40 ms relay interval with trailing timers
// and a stale watcher per seat. This hub publishes immediately on
// a spot change (the client already throttles sends to 50 ms),
// keeps Bun's same-spot dedupe with the keepAlive/2 republish,
// and expires stale seats only when Sweep runs (the bridge calls
// it on its tick) — no goroutine or timer lives here. Deliveries
// are collected under the lock and invoked after it is released,
// in the order Bun's relay emits them.
//
// Wiring (coordinator): the bridge feeds decoded
// `workflow-spot` controls (DecodeWorkflowSpotInput) into Update
// per peer connection, Leave on disconnect, Recheck on
// workflows-changed, and Sweep on a tick; seat Deliver forwards
// the event as the `workflow-spot-changed` control. The
// workflow-presence-v1 capability flips to announced only with
// that transport wiring (see wf_misc_caps.go).

// Presence wire constants (WORKFLOW_SPOT_CONTROL /
// WORKFLOW_SPOT_EVENT and WORKFLOW_PRESENCE_LIMITS).
const (
	WorkflowSpotControlType       = "workflow-spot"
	WorkflowSpotEventType         = "workflow-spot-changed"
	WorkflowPresenceIdentifierMax = 128
	WorkflowPresenceCoordinateMax = 10_000_000
	WorkflowPresenceKeepAlive     = 10 * time.Second
	WorkflowPresenceStaleAfter    = 30 * time.Second
)

// WorkflowSpotPoint is one canvas coordinate.
type WorkflowSpotPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// WorkflowSpot is a member's spot in a workflow: the cursor point
// and/or the selected node (both nullable).
type WorkflowSpot struct {
	At       *WorkflowSpotPoint `json:"at"`
	Selected *string            `json:"selected"`
}

// WorkflowSpotInput is the parsed `workflow-spot` control. A nil
// WorkflowID means the peer left the workflow (controls with a
// nil workflow carry nil At/Selected, Bun's normalization).
type WorkflowSpotInput struct {
	WorkflowID *string            `json:"workflowId"`
	At         *WorkflowSpotPoint `json:"at"`
	Selected   *string            `json:"selected"`
}

// WorkflowSpotEvent is one relayed `workflow-spot-changed` event;
// Spot nil means the member left (or their spot was revoked).
type WorkflowSpotEvent struct {
	Type       string        `json:"type"`
	WorkflowID string        `json:"workflowId"`
	MemberID   string        `json:"memberId"`
	Spot       *WorkflowSpot `json:"spot"`
}

// wfMiscPresenceInvalid is the decode failure (Bun throws "Invalid
// workflow presence payload." -> the bridge answers its generic
// invalid-control refusal).
var wfMiscPresenceInvalid = errInvalid("invalid workflow presence payload")

func wfMiscPresenceIdentifier(raw json.RawMessage) (*string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, wfMiscPresenceInvalid
	}
	if value == nil {
		return nil, nil
	}
	if *value == "" || utf16Len(*value) > WorkflowPresenceIdentifierMax {
		return nil, wfMiscPresenceInvalid
	}
	return value, nil
}

func wfMiscPresencePoint(raw json.RawMessage) (*WorkflowSpotPoint, error) {
	var value *WorkflowSpotPoint
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, wfMiscPresenceInvalid
	}
	if value == nil {
		return nil, nil
	}
	if math.IsNaN(value.X) || math.IsNaN(value.Y) || math.IsInf(value.X, 0) || math.IsInf(value.Y, 0) ||
		math.Abs(value.X) > WorkflowPresenceCoordinateMax || math.Abs(value.Y) > WorkflowPresenceCoordinateMax {
		return nil, wfMiscPresenceInvalid
	}
	return value, nil
}

// DecodeWorkflowSpotInput parses one `workflow-spot` control
// (Bun decodeWorkflowSpotInput): the type, when present, must be
// `workflow-spot`; workflowId/at/selected must be present and
// valid; a closed workflow (workflowId null) normalizes the spot
// fields to nil.
func DecodeWorkflowSpotInput(raw json.RawMessage) (WorkflowSpotInput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return WorkflowSpotInput{}, wfMiscPresenceInvalid
	}
	if typeRaw, ok := fields["type"]; ok {
		var typ string
		if err := json.Unmarshal(typeRaw, &typ); err != nil || typ != WorkflowSpotControlType {
			return WorkflowSpotInput{}, wfMiscPresenceInvalid
		}
	}
	wfRaw, ok := fields["workflowId"]
	if !ok {
		return WorkflowSpotInput{}, wfMiscPresenceInvalid
	}
	workflowID, err := wfMiscPresenceIdentifier(wfRaw)
	if err != nil {
		return WorkflowSpotInput{}, err
	}
	atRaw, ok := fields["at"]
	if !ok {
		return WorkflowSpotInput{}, wfMiscPresenceInvalid
	}
	at, err := wfMiscPresencePoint(atRaw)
	if err != nil {
		return WorkflowSpotInput{}, err
	}
	selRaw, ok := fields["selected"]
	if !ok {
		return WorkflowSpotInput{}, wfMiscPresenceInvalid
	}
	selected, err := wfMiscPresenceIdentifier(selRaw)
	if err != nil {
		return WorkflowSpotInput{}, err
	}
	if workflowID == nil {
		return WorkflowSpotInput{}, nil
	}
	return WorkflowSpotInput{WorkflowID: workflowID, At: at, Selected: selected}, nil
}

// WorkflowPresenceSeat is one peer connection's presence sink
// (Bun WorkflowPresenceSeat): the bridge delivers relayed events
// through Deliver.
type WorkflowPresenceSeat struct {
	MemberID string
	Deliver  func(event WorkflowSpotEvent)
}

type wfPresenceSeatState struct {
	seat        WorkflowPresenceSeat
	workflowID  *string
	spot        *WorkflowSpot
	changedAt   time.Time
	seenAt      time.Time
	publishedAt time.Time
	denied      *string
}

// WorkflowPresenceHub relays workflow spots between peer seats.
// The zero value is not usable; build it with
// NewWorkflowPresenceHub. All methods are safe for concurrent
// use; Deliver callbacks run outside the hub lock.
type WorkflowPresenceHub struct {
	mu      sync.Mutex
	seats   map[string]*wfPresenceSeatState
	canView func(key, workflowID string) bool
	now     func() time.Time
}

// NewWorkflowPresenceHub builds a hub. canView reports whether
// the peer behind key may view workflowID; nil admits every
// workflow (the local seat).
func NewWorkflowPresenceHub(canView func(key, workflowID string) bool) *WorkflowPresenceHub {
	return &WorkflowPresenceHub{
		seats:   make(map[string]*wfPresenceSeatState),
		canView: canView,
		now:     time.Now,
	}
}

func (h *WorkflowPresenceHub) allowed(key, workflowID string) bool {
	if h.canView == nil {
		return true
	}
	return h.canView(key, workflowID)
}

type wfPresenceDelivery struct {
	seat  WorkflowPresenceSeat
	event WorkflowSpotEvent
}

func (h *WorkflowPresenceHub) deliverAll(deliveries []wfPresenceDelivery) {
	for _, d := range deliveries {
		if d.seat.Deliver != nil {
			d.seat.Deliver(d.event)
		}
	}
}

func wfMiscSameSpot(a, b *WorkflowSpot) bool {
	if a == nil || b == nil {
		return a == b
	}
	if (a.Selected == nil) != (b.Selected == nil) {
		return false
	}
	if a.Selected != nil && *a.Selected != *b.Selected {
		return false
	}
	if (a.At == nil) != (b.At == nil) {
		return false
	}
	if a.At != nil && (a.At.X != b.At.X || a.At.Y != b.At.Y) {
		return false
	}
	return true
}

func wfMiscCloneSpot(spot *WorkflowSpot) *WorkflowSpot {
	if spot == nil {
		return nil
	}
	out := &WorkflowSpot{Selected: spot.Selected}
	if spot.At != nil {
		at := *spot.At
		out.At = &at
	}
	return out
}

// snapshotLocked returns the newest spot event per other member
// in workflowID (Bun #snapshot). The caller holds mu.
func (h *WorkflowPresenceHub) snapshotLocked(excludeMember, workflowID string) []WorkflowSpotEvent {
	newest := make(map[string]*wfPresenceSeatState)
	for _, state := range h.seats {
		if state.workflowID == nil || *state.workflowID != workflowID || state.seat.MemberID == excludeMember {
			continue
		}
		known := newest[state.seat.MemberID]
		if known == nil || known.changedAt.Before(state.changedAt) {
			newest[state.seat.MemberID] = state
		}
	}
	events := make([]WorkflowSpotEvent, 0, len(newest))
	for _, state := range newest {
		events = append(events, WorkflowSpotEvent{
			Type:       WorkflowSpotEventType,
			WorkflowID: workflowID,
			MemberID:   state.seat.MemberID,
			Spot:       wfMiscCloneSpot(state.spot),
		})
	}
	return events
}

// broadcastLocked appends the event for every seat in workflowID
// except the sender member's seats (Bun #broadcast). The caller
// holds mu.
func (h *WorkflowPresenceHub) broadcastLocked(deliveries *[]wfPresenceDelivery, workflowID, memberID string, spot *WorkflowSpot) {
	for _, state := range h.seats {
		if state.workflowID == nil || *state.workflowID != workflowID || state.seat.MemberID == memberID {
			continue
		}
		*deliveries = append(*deliveries, wfPresenceDelivery{
			seat: state.seat,
			event: WorkflowSpotEvent{
				Type:       WorkflowSpotEventType,
				WorkflowID: workflowID,
				MemberID:   memberID,
				Spot:       wfMiscCloneSpot(spot),
			},
		})
	}
}

// exitLocked leaves the current workflow, broadcasting the
// remaining-seat spot (or null) for this member (Bun #exit). The
// caller holds mu.
func (h *WorkflowPresenceHub) exitLocked(state *wfPresenceSeatState, deliveries *[]wfPresenceDelivery) {
	workflowID := state.workflowID
	if workflowID == nil {
		return
	}
	state.workflowID = nil
	state.spot = nil
	memberID := state.seat.MemberID
	var remaining *wfPresenceSeatState
	for _, other := range h.seats {
		if other.workflowID == nil || *other.workflowID != *workflowID || other.seat.MemberID != memberID {
			continue
		}
		if remaining == nil || remaining.changedAt.Before(other.changedAt) {
			remaining = other
		}
	}
	var spot *WorkflowSpot
	if remaining != nil {
		spot = remaining.spot
	}
	h.broadcastLocked(deliveries, *workflowID, memberID, spot)
}

// Update applies one spot control from the seat behind key.
// Joining (or switching to) a workflow the peer may view sends
// the snapshot to the joiner and broadcasts their spot; a denied
// workflow is ignored until Recheck or a different workflow.
func (h *WorkflowPresenceHub) Update(key string, seat WorkflowPresenceSeat, input WorkflowSpotInput) {
	h.mu.Lock()
	state, ok := h.seats[key]
	if !ok {
		state = &wfPresenceSeatState{seat: seat}
		h.seats[key] = state
	}
	state.seat = seat
	now := h.now()
	var deliveries []wfPresenceDelivery

	if input.WorkflowID == nil {
		h.exitLocked(state, &deliveries)
		state.denied = nil
		h.mu.Unlock()
		h.deliverAll(deliveries)
		return
	}

	workflowID := *input.WorkflowID
	spot := &WorkflowSpot{At: input.At, Selected: input.Selected}

	if state.workflowID != nil && *state.workflowID == workflowID {
		state.seenAt = now
		if wfMiscSameSpot(state.spot, spot) {
			if !now.Before(state.publishedAt.Add(WorkflowPresenceKeepAlive / 2)) {
				state.publishedAt = now
				h.broadcastLocked(&deliveries, workflowID, state.seat.MemberID, state.spot)
			}
			h.mu.Unlock()
			h.deliverAll(deliveries)
			return
		}
		state.spot = spot
		state.changedAt = now
		state.publishedAt = now
		h.broadcastLocked(&deliveries, workflowID, state.seat.MemberID, spot)
		h.mu.Unlock()
		h.deliverAll(deliveries)
		return
	}

	if state.denied != nil && *state.denied == workflowID {
		h.mu.Unlock()
		h.deliverAll(deliveries)
		return
	}

	h.exitLocked(state, &deliveries)
	state.denied = nil
	if !h.allowed(key, workflowID) {
		denied := workflowID
		state.denied = &denied
		h.mu.Unlock()
		h.deliverAll(deliveries)
		return
	}
	state.workflowID = &workflowID
	state.spot = spot
	state.changedAt = now
	state.seenAt = now
	state.publishedAt = now
	for _, event := range h.snapshotLocked(state.seat.MemberID, workflowID) {
		deliveries = append(deliveries, wfPresenceDelivery{seat: state.seat, event: event})
	}
	h.broadcastLocked(&deliveries, workflowID, state.seat.MemberID, spot)
	h.mu.Unlock()
	h.deliverAll(deliveries)
}

// Leave drops the seat behind key (disconnect): peers see the
// member's exit (or their remaining seat's spot).
func (h *WorkflowPresenceHub) Leave(key string) {
	h.mu.Lock()
	state, ok := h.seats[key]
	if !ok {
		h.mu.Unlock()
		return
	}
	var deliveries []wfPresenceDelivery
	h.exitLocked(state, &deliveries)
	delete(h.seats, key)
	h.mu.Unlock()
	h.deliverAll(deliveries)
}

// Recheck re-validates open seats (Bun #recheck, called on
// workflows-changed): denied marks for workflowID (or all, when
// workflowID is "") clear, and a seat that lost view gets the
// nulled snapshot plus the exit broadcast.
func (h *WorkflowPresenceHub) Recheck(workflowID string) {
	h.mu.Lock()
	var deliveries []wfPresenceDelivery
	for key, state := range h.seats {
		if state.denied != nil && (workflowID == "" || *state.denied == workflowID) {
			state.denied = nil
		}
		open := state.workflowID
		if open == nil || (workflowID != "" && *open != workflowID) {
			continue
		}
		if h.allowed(key, *open) {
			continue
		}
		for _, event := range h.snapshotLocked(state.seat.MemberID, *open) {
			event.Spot = nil
			deliveries = append(deliveries, wfPresenceDelivery{seat: state.seat, event: event})
		}
		h.exitLocked(state, &deliveries)
		denied := *open
		state.denied = &denied
	}
	h.mu.Unlock()
	h.deliverAll(deliveries)
}

// Sweep expires seats unseen for longer than the stale window
// (Bun's per-seat watcher, driven by the caller's tick).
func (h *WorkflowPresenceHub) Sweep() {
	h.mu.Lock()
	now := h.now()
	var deliveries []wfPresenceDelivery
	for _, state := range h.seats {
		if state.workflowID != nil && now.Sub(state.seenAt) > WorkflowPresenceStaleAfter {
			h.exitLocked(state, &deliveries)
		}
	}
	h.mu.Unlock()
	h.deliverAll(deliveries)
}

// Clear drops every seat, telling each open seat its peers left
// (Bun #clear on server shutdown).
func (h *WorkflowPresenceHub) Clear() {
	h.mu.Lock()
	var deliveries []wfPresenceDelivery
	for _, state := range h.seats {
		if state.workflowID == nil {
			continue
		}
		for _, event := range h.snapshotLocked(state.seat.MemberID, *state.workflowID) {
			event.Spot = nil
			deliveries = append(deliveries, wfPresenceDelivery{seat: state.seat, event: event})
		}
	}
	h.seats = make(map[string]*wfPresenceSeatState)
	h.mu.Unlock()
	h.deliverAll(deliveries)
}
