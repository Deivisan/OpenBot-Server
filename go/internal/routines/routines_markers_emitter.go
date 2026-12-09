package routines

import "strings"

// Conversation marker builders for the routine-event-markers and
// routine-run-event-markers capabilities (lane routines_markers).
//
// What these markers are (contracts ipc-conversation-events.ts, pin
// 5221b9a222): system conversation messages whose itemType carries
// the event fact — `routine-event:<action>:<routineId>` after a
// routine is created/updated/deleted, and
// `routine-run-event:<status>:<routineId>:<runId>` on every run
// status transition (the routine-excluded "queued" never stamps).
// The message text is the routine name; the teamapi gate decides
// per peer whether such a message may be projected at all
// (Bun markerSupported, request-helpers.ts).
//
// The Bun producer is the routine scheduler itself: it appends the
// message inside the same conversation transaction that mutates the
// routine (#appendRunTransition stamps run transitions,
// routine-scheduler.ts:1423; the mutate wrapper stamps
// created/updated/deleted, :1531). This Go scheduler does not append
// conversation messages today — execute() only writes run rows —
// and the teamapi conversation projection hides system rows, so
// neither capability is announced yet. These builders are the pure
// producer seam: the coordinator wires the scheduler to persist the
// returned MarkerMessage through the conversation store (author
// "system", source "system", status "completed") and only then may
// teamapi.WithRoutineMarkerCapabilities announce the markers.
// Building the values here fabricates nothing: no caller stamps a
// message until that wiring exists.
const (
	// MarkerRoutineEventPrefix is ROUTINE_EVENT_ITEM_TYPE_PREFIX.
	MarkerRoutineEventPrefix = "routine-event:"
	// MarkerRoutineRunEventPrefix is
	// ROUTINE_RUN_EVENT_ITEM_TYPE_PREFIX.
	MarkerRoutineRunEventPrefix = "routine-run-event:"
	// MarkerMessageAuthor/Source/Status are the fixed envelope of a
	// marker message (contracts routineConversationEvent requires
	// exactly author "system", source "system", status "completed").
	MarkerMessageAuthor = "system"
	MarkerMessageSource = "system"
	MarkerMessageStatus = "completed"
	// markerItemTypeLimit is INPUT_LIMITS.identifier (128 UTF-16
	// units): both Bun builders reject a longer itemType, and every
	// identifier segment must itself fit it non-empty.
	markerItemTypeLimit = 128
)

// Routine marker actions (RoutineConversationEventAction).
const (
	MarkerActionCreated = "created"
	MarkerActionUpdated = "updated"
	MarkerActionDeleted = "deleted"
)

// Routine-run marker statuses
// (RoutineRunConversationEventStatus: every RoutineRunStatus except
// the excluded "queued").
var markerRunStatuses = []string{
	"running", "needs-attention", "succeeded", "failed", "interrupted", "cancelled",
}

// MarkerMessage is one conversation marker message fact: the
// envelope plus the itemType stamp and the visible text (the
// routine name). It carries no persistence — the daemon inserts it
// through the conversation store when the scheduler wiring lands.
type MarkerMessage struct {
	Author   string
	Source   string
	Status   string
	ItemType string
	Text     string
}

// IsMarkerRunStatus reports whether status stamps a routine-run
// marker (every run status except "queued").
func IsMarkerRunStatus(status string) bool {
	for _, allowed := range markerRunStatuses {
		if status == allowed {
			return true
		}
	}
	return false
}

func markerIsIdentifier(value string) bool {
	return value != "" && utf16LenOK(value, markerItemTypeLimit)
}

func markerItemType(segments ...string) (string, bool) {
	itemType := strings.Join(segments, "")
	if !utf16LenOK(itemType, markerItemTypeLimit) {
		return "", false
	}
	return itemType, true
}

// RoutineMarkerMessage builds the marker for one routine mutation
// (Bun routineConversationEventItemType + the system message the
// scheduler appends, text = routine name verbatim). ok is false for
// an unknown action, a non-identifier routine id, or an itemType
// over the wire limit — the same rejections as the Bun builder.
func RoutineMarkerMessage(action string, routine Routine) (MarkerMessage, bool) {
	switch action {
	case MarkerActionCreated, MarkerActionUpdated, MarkerActionDeleted:
	default:
		return MarkerMessage{}, false
	}
	if !markerIsIdentifier(routine.ID) {
		return MarkerMessage{}, false
	}
	itemType, ok := markerItemType(MarkerRoutineEventPrefix, action, ":", routine.ID)
	if !ok {
		return MarkerMessage{}, false
	}
	return MarkerMessage{
		Author:   MarkerMessageAuthor,
		Source:   MarkerMessageSource,
		Status:   MarkerMessageStatus,
		ItemType: itemType,
		Text:     routine.Name,
	}, true
}

// RoutineRunMarkerMessage builds the marker for one run status
// transition (Bun routineRunConversationEventItemType + the message
// #appendRunTransition appends, text = run routineName). ok is false
// when the run carries no status/routine id/name, the status is the
// excluded "queued" (or unknown), or an identifier/itemType breaks
// the wire limits.
func RoutineRunMarkerMessage(run RoutineRun) (MarkerMessage, bool) {
	if run.Status == nil || run.RoutineID == nil || run.RoutineName == nil {
		return MarkerMessage{}, false
	}
	status := *run.Status
	if !IsMarkerRunStatus(status) {
		return MarkerMessage{}, false
	}
	if !markerIsIdentifier(*run.RoutineID) || !markerIsIdentifier(run.ID) {
		return MarkerMessage{}, false
	}
	itemType, ok := markerItemType(MarkerRoutineRunEventPrefix, status, ":", *run.RoutineID, ":", run.ID)
	if !ok {
		return MarkerMessage{}, false
	}
	return MarkerMessage{
		Author:   MarkerMessageAuthor,
		Source:   MarkerMessageSource,
		Status:   MarkerMessageStatus,
		ItemType: itemType,
		Text:     *run.RoutineName,
	}, true
}
