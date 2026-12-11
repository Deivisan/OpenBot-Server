package teamapi

import (
	"encoding/json"
)

// Routine prompt stamping (routine leak fix; Bun drain-scheduler.ts
// parity).
//
// A scheduled routine's instruction used to persist as a PLAIN user
// message (itemType "" and no routine payload), so the app rendered
// the whole instruction as a user bubble in the agent's main chat —
// "routine prompts appearing in the main chat". The Bun host stamps
// the same message with itemType "routine" plus the routine identity
// (drain-scheduler.ts: routineConversationEvent payload shape), and
// the mobile store then renders a compact routine marker row and
// SKIPS the bubble (`if (message.routine) continue` in
// chat-messages.ts). The analytics turn-owner query already assumes
// this shape (`COALESCE(m.item_type,'') NOT IN ('routine', ...)` in
// turns_ext.go), so the write path was the only outlier.
//
// Callers pass a validated RoutinePromptRef (ValidRoutinePromptRef);
// the projection drops an invalid stored payload instead of the
// message (plain bubble fallback, today's behavior).

// RoutinePromptNameLimit mirrors INPUT_LIMITS.routineName (80 UTF-16
// units); RoutinePromptScheduledForLimit is the contract's 160 bound
// on the routine payload's scheduledFor.
const (
	RoutinePromptNameLimit         = 80
	RoutinePromptScheduledForLimit = 160
	// RoutinePromptItemType is the item type of a routine turn's
	// persisted user prompt (Bun drain-scheduler parity).
	RoutinePromptItemType = "routine"
)

// RoutinePromptRef is the validated identity of one routine run,
// stamped on the routine turn's persisted user message.
type RoutinePromptRef struct {
	RoutineID    string
	RunID        string
	Name         string
	ScheduledFor string
}

// ValidRoutinePromptRef validates one routine payload: routine and run
// ids must be usable identifiers; name/scheduledFor are trimmed to
// their contract bounds (empty stays empty — the contract bounds
// allow it and Bun always sends real values in practice).
func ValidRoutinePromptRef(routineID, runID, name, scheduledFor string) (RoutinePromptRef, bool) {
	if !validIdentifier(routineID) || !validIdentifier(runID) {
		return RoutinePromptRef{}, false
	}
	return RoutinePromptRef{
		RoutineID:    routineID,
		RunID:        runID,
		Name:         truncateUTF16(name, RoutinePromptNameLimit),
		ScheduledFor: truncateUTF16(scheduledFor, RoutinePromptScheduledForLimit),
	}, true
}

// ConversationRoutinePayload is the wire `routine` object on a routine
// prompt message (contracts ipc-conversation-messages.ts).
type ConversationRoutinePayload struct {
	RoutineID    string `json:"routineId"`
	RunID        string `json:"runId"`
	Name         string `json:"name"`
	ScheduledFor string `json:"scheduledFor"`
}

// routinePayloadFromMessageJSON validates one stored `routine` value:
// identifiers for routineId/runId, bounded strings for name/
// scheduledFor. Anything else yields nil and the message keeps its
// plain-bubble projection.
func routinePayloadFromMessageJSON(raw json.RawMessage) *ConversationRoutinePayload {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var parsed struct {
		RoutineID    string `json:"routineId"`
		RunID        string `json:"runId"`
		Name         string `json:"name"`
		ScheduledFor string `json:"scheduledFor"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	if !validIdentifier(parsed.RoutineID) || !validIdentifier(parsed.RunID) {
		return nil
	}
	if utf16Len(parsed.Name) > RoutinePromptNameLimit || utf16Len(parsed.ScheduledFor) > RoutinePromptScheduledForLimit {
		return nil
	}
	return &ConversationRoutinePayload{
		RoutineID:    parsed.RoutineID,
		RunID:        parsed.RunID,
		Name:         parsed.Name,
		ScheduledFor: parsed.ScheduledFor,
	}
}
