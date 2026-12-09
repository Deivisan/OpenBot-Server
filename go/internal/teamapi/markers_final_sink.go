package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Persistence sink and conversation projection for the routine
// markers (lane markers_final; Bun pin 5221b9a222).
//
// MarkersFinalSink is the teamapi side of routines.MarkerSink: it
// resolves the agent's main conversation thread (RequireAgent's
// thread_id, the Go counterpart of Bun's agent.threadId in
// withConversationTransaction) and inserts the row with
// SQLStore.InsertMessage — author "system", status "completed",
// the marker itemType, text = routine name, no turn id (the Bun
// route-originated mutations carry no turnId either; only
// tool-originated ones do, and this host has no routine tools).
// InsertMessage bumps the thread revision, matching the Bun
// persistConversationChanges revision bump.
//
// The sink is deliberately routine-only: it refuses any itemType
// outside the routine-event: / routine-run-event: families.
// setting-link cards, hosted-site events and near payments have
// no Go producer (see the attach header in
// markers_final_attach.go), so no row of those families is ever
// written through here. An agent whose thread_id is still empty
// has no conversation to stamp: AppendMarker skips silently
// (the routine state is already persisted; only the cosmetic
// marker is lost, the documented best-effort posture).
//
// markersFinalProjectRow is the read half, wired by the
// coordinator into projectMessageRow's system branch next to
// projectFeedbackCardRow (conversation.go). It projects a stored
// row only when the row is a contract-valid routine or routine-run
// marker: system author, completed status, and a marker that
// passes the routines_markers parsers (RoutinesMarkersRoutine-
// EventFromText / RoutinesMarkersRoutineRunEventFromText — action/
// status enums, identifier segments, trimmed non-empty name of at
// most 80 UTF-16 units). Anything else — feedback cards (handled
// by their own helper), setting-link/hosted-site rows (producers
// absent; Bun-written rows in a shared DB stay hidden here),
// streaming system rows — returns nil.
//
// Peer gating divergence, recorded honestly: Bun filters marker
// messages per peer with markerSupported (request-helpers.ts:213;
// RoutinesMarkersMarkerSupported mirrors it purely). Go's
// projectMessageRow has no peer context (the feedback precedent
// projects ungated too), so a connected peer that did not claim
// routine-event-markers still receives the marker row with its
// itemType. The client projection keys cards off itemType, so an
// unknown-itemType peer ignores the card body; the text (routine
// name) is visible as a system line. Per-peer gating needs the
// encoders to carry claimed capabilities into the page loads —
// that is coordinator work beyond this lane, and the attach only
// announces once this projection is wired (see
// markers_final_attach.go).

// MarkersFinalSink adapts a SQLStore to routines.MarkerSink.
type MarkersFinalSink struct {
	store *SQLStore
}

// NewMarkersFinalSink builds the sink over the conversation
// store. A nil store yields a nil sink, so the daemon wires
// nothing and the attach announces nothing.
func NewMarkersFinalSink(store *SQLStore) *MarkersFinalSink {
	if store == nil {
		return nil
	}
	return &MarkersFinalSink{store: store}
}

// AppendMarker persists one routine marker message on the agent's
// main thread. See the file header for the refusal and skip rules.
func (s *MarkersFinalSink) AppendMarker(ctx context.Context, agentID string, msg routines.MarkerMessage) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("markers final: sink is not attached to a store")
	}
	if agentID == "" {
		return fmt.Errorf("markers final: agent id is required")
	}
	if msg.Author != routines.MarkerMessageAuthor || msg.Source != routines.MarkerMessageSource || msg.Status != routines.MarkerMessageStatus {
		return fmt.Errorf("markers final: marker envelope is not system/completed")
	}
	if !strings.HasPrefix(msg.ItemType, routines.MarkerRoutineEventPrefix) &&
		!strings.HasPrefix(msg.ItemType, routines.MarkerRoutineRunEventPrefix) {
		return fmt.Errorf("markers final: unsupported marker itemType %q", msg.ItemType)
	}
	threadID, err := s.store.RequireAgent(ctx, agentID)
	if err != nil {
		return err
	}
	if threadID == "" {
		return nil
	}
	return s.store.InsertMessage(ctx, threadID, newUUID(), "", msg.Author, msg.Status, msg.ItemType, msg.Text)
}

// markersFinalProjectRow projects one stored system row to the
// wire ConversationMessage when — and only when — it is a valid
// routine-event or routine-run-event marker (see the file
// header). Visibility rules mirror projectFeedbackCardRow: empty
// id and thought rows are invisible, text truncated at 50_000
// chars, createdAt falls back to the epoch and is truncated at
// 160 chars, turnId only when it is a valid identifier.
func markersFinalProjectRow(row MessageRow) *ConversationMessage {
	if row.MessageID == "" || strings.Contains(row.MessageID, ":thought") {
		return nil
	}
	if row.Author != "system" || row.Status != "completed" {
		return nil
	}
	var parsed struct {
		Text     string `json:"text"`
		ItemType string `json:"itemType"`
	}
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
	}
	if _, _, ok := RoutinesMarkersRoutineEventFromText(parsed.ItemType, parsed.Text); !ok {
		if _, _, ok := RoutinesMarkersRoutineRunEventFromText(parsed.ItemType, parsed.Text); !ok {
			return nil
		}
	}
	text := truncateChars(parsed.Text, 50000)
	if text == "" {
		return nil
	}
	createdAt := row.CreatedAt
	if createdAt == "" {
		createdAt = "1970-01-01T00:00:00Z"
	} else {
		createdAt = truncateChars(createdAt, 160)
	}
	message := &ConversationMessage{
		ID:        row.MessageID,
		Text:      text,
		CreatedAt: createdAt,
		Author:    "system",
		Status:    "completed",
		ItemType:  parsed.ItemType,
	}
	if validIdentifier(row.TurnID) {
		turnID := row.TurnID
		message.TurnID = &turnID
	}
	return message
}
