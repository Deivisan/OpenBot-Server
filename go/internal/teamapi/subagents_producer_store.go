package teamapi

import (
	"context"
	"encoding/json"
	"strings"
)

// Subagent producer persistence (subagents-v1): the store side of
// the turns folding lane (internal/turns/subagents_producer.go).
// The folder attaches the clamped list onto the assistant message's
// message_json under the "subagents" key at finishTurn, and the
// conversation projection reads it back from there. This diverges
// deliberately from the Bun host, which persists a separate
// `${turnId}:subagents` itemType=subagents message
// (turn-lifecycle.ts #applySubagents): the Go host's projection
// (subagents.go) already attaches lists onto the assistant message
// itself, and one row keeps the page/visible filters untouched.
//
// Coordinator lines this file needs (shared files, this lane must
// not edit them):
//
//  1. store.go, ConversationMessage struct, after the TurnID field
//     (line 267):
//
//         Subagents []ConversationSubagent `json:"subagents,omitempty"`
//
//  2. conversation.go, projectMessageRow, after the `message :=
//     &ConversationMessage{...}` literal (line 90) and before the
//     `if validIdentifier(row.TurnID)` block:
//
//         if subs := SubagentsFromMessageJSON(row.MessageJSON); subs != nil {
//             message.Subagents = subs
//         }
//
// projectMessageRow has no peer context, so (2) attaches whenever a
// row carries a valid list. The capability gate the Bun adapters
// apply (attach only when the peer claimed subagents-v1) belongs to
// the announcement decision documented in subagents.go: flip
// DeclareSubagentsCapability to announced only once the producer
// chain is wired end-to-end (acp forwarding + child meta, turns
// sink/folding, this fill) — see the turns producer file header.

// SubagentsFromMessageJSON extracts the clamped subagent list from
// one persisted message_json, or nil when the row carries none (or
// a malformed one: a bad stored list must never fail a conversation
// read). Validation mirrors IsConversationSubagents, then the list
// is clamped like every other producer output.
func SubagentsFromMessageJSON(raw string) []ConversationSubagent {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return nil
	}
	value, present := record["subagents"]
	if !present || !IsConversationSubagents(value) {
		return nil
	}
	typed, err := decodeConversationSubagents(value)
	if err != nil {
		return nil
	}
	return ClampConversationSubagents(typed)
}

// AttachMessageSubagents clamps subagents and writes them onto one
// message's message_json under the "subagents" key, bumping the
// thread revision exactly like the message inserts
// (InsertMessageWithAttachments). An empty clamp is a no-op — the
// key is omitted entirely, mirroring the attachments key. A missing
// message row (a failed/interrupted turn persisted no assistant
// row) is also a silent no-op: attaching is best-effort, like the
// assistant insert itself. Other message_json entries are preserved
// byte-for-byte via a RawMessage round-trip.
func (s *SQLStore) AttachMessageSubagents(ctx context.Context, threadID, messageID string, subagents []ConversationSubagent) error {
	clamped := ClampConversationSubagents(subagents)
	if len(clamped) == 0 {
		return nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT message_json FROM projection_thread_messages WHERE thread_id = ? AND message_id = ? LIMIT 1",
		threadID, messageID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	record := make(map[string]json.RawMessage)
	if raw := rowString(rows[0], "message_json"); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(clamped)
	if err != nil {
		return err
	}
	record["subagents"] = encoded
	messageJSON, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_thread_messages SET message_json = ? WHERE thread_id = ? AND message_id = ?",
		string(messageJSON), threadID, messageID); err != nil {
		return err
	}
	_, _ = s.db.Exec(ctx,
		"UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1 WHERE thread_id = ?",
		threadID)
	return nil
}
