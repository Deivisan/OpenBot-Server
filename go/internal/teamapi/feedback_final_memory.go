package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Memory-changes writer hook (memory-changes-v1): the producer half
// the pure projection in rout_ext.go (RoutExtWithConversationMemoryChanges)
// has been waiting for. Bun stamps one system message per turn whose
// memory review changed something (memory-changes-message.ts
// memoryChangesMessage, pushed by turn-lifecycle.ts and
// memory-review.ts):
//
//   - id `${turnId}:memory-changes`, author system, status completed,
//     itemType "memory-changes" (CONVERSATION_MEMORY_CHANGES_ITEM_TYPE);
//   - text from the per-action counts ("Memory: N saved, ...", with
//     the notChanged/conflict variant when any change was refused);
//   - the validated memoryChanges list itself (at most 50 changes,
//     texts truncated to 500 UTF-16 units — INPUT_LIMITS.agentMemoryText).
//
// This file delivers the Go writer hook for that stamp:
//
//   - FeedbackFinalMemoryChangesWriter is the seam a producer calls
//     (the per-turn lifecycle and the memory review job are the two
//     coordinator wiring sites; neither exists in this lane — the
//     driver never stages per-turn memory outcomes and the review job
//     applies operations without reporting them per change).
//   - (*SQLStore).WriteMemoryChangesMessage persists the stamp row
//     transactionally shaped like InsertMessageWithAttachments plus
//     the memoryChanges key in message_json; re-writing the same
//     turn's stamp is an idempotent no-op (crash-safe re-run).
//   - FeedbackFinalMemoryChangesCollector is the per-pass accumulator
//     the wiring sites record into before one Flush writes the stamp.
//   - projectFeedbackFinalMemoryChangesRow projects a stored stamp
//     row back to the wire message plus its changes (the coordinator
//     adds the ConversationMessage.MemoryChanges field and the
//     projectMessageRow system-branch switch; see the lane report).
//
// The capability announces only when a writer is wired AND the
// coordinator certifies the projection side landed
// (FeedbackFinalDeps.MemoryChangesProjectionWired) — announcing
// memory-changes-v1 claims stamped rows ride the snapshot, which is
// true only once both halves exist. Redaction diverges from Bun
// (which runs redactMcp over change texts): this host has no MCP
// redaction hook on the memory path, so texts are only truncated.

// FeedbackFinalMemoryChangesItemType is the stamp row's itemType
// (CONVERSATION_MEMORY_CHANGES_ITEM_TYPE in contracts).
const FeedbackFinalMemoryChangesItemType = "memory-changes"

// feedbackFinalMemoryChangesLimit mirrors
// CONVERSATION_MEMORY_CHANGE_LIMIT (ipc-conversation-memory-changes.ts).
const feedbackFinalMemoryChangesLimit = 50

// FeedbackFinalMemoryChangesWriter is the writer hook seam: persist
// one turn's memory-changes stamp. Implementations answer nil for an
// empty change list (Bun produces no message then).
type FeedbackFinalMemoryChangesWriter interface {
	WriteMemoryChangesMessage(ctx context.Context, threadID, turnID string, changes []RoutExtConversationMemoryChange) error
}

var _ FeedbackFinalMemoryChangesWriter = (*SQLStore)(nil)

// FeedbackFinalMemoryChangesCollector accumulates the memory outcomes
// of one turn (or one review pass) so the wiring site can flush them
// as a single stamp. Safe for concurrent use; the driver and the
// review job are serial per pass, so the mutex only guards misuse.
type FeedbackFinalMemoryChangesCollector struct {
	mu      sync.Mutex
	changes []RoutExtConversationMemoryChange
}

// Record adds one outcome to the pending stamp.
func (c *FeedbackFinalMemoryChangesCollector) Record(change RoutExtConversationMemoryChange) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes = append(c.changes, change)
}

// RecordAll adds a batch of outcomes to the pending stamp.
func (c *FeedbackFinalMemoryChangesCollector) RecordAll(changes []RoutExtConversationMemoryChange) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes = append(c.changes, changes...)
}

// Changes returns a copy of the pending outcomes (nil when empty).
func (c *FeedbackFinalMemoryChangesCollector) Changes() []RoutExtConversationMemoryChange {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.changes) == 0 {
		return nil
	}
	out := make([]RoutExtConversationMemoryChange, len(c.changes))
	copy(out, c.changes)
	return out
}

// Len reports the number of pending outcomes.
func (c *FeedbackFinalMemoryChangesCollector) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.changes)
}

// Reset drops every pending outcome without writing.
func (c *FeedbackFinalMemoryChangesCollector) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes = nil
}

// Flush writes the pending outcomes as one stamp through w and clears
// the collector on success. An empty collector (or a nil writer with
// an empty collector) is a no-op; a nil writer with pending outcomes
// is an error rather than a silent drop. A failed write keeps the
// outcomes pending so the wiring site can retry or log them whole.
func (c *FeedbackFinalMemoryChangesCollector) Flush(ctx context.Context, w FeedbackFinalMemoryChangesWriter, threadID, turnID string) error {
	changes := c.Changes()
	if len(changes) == 0 {
		return nil
	}
	if !feedbackFinalPresent(w) {
		return errInvalid("memory changes writer is unavailable")
	}
	if err := w.WriteMemoryChangesMessage(ctx, threadID, turnID, changes); err != nil {
		return err
	}
	c.Reset()
	return nil
}

// FeedbackFinalMemoryChangesText renders the stamp text from the
// per-action counts, mirroring memoryChangesText
// (memory-changes-message.ts) with the en source strings
// (status.agent.memoryChanges / ...WithConflicts).
func FeedbackFinalMemoryChangesText(changes []RoutExtConversationMemoryChange) string {
	counts := map[string]int{}
	for _, change := range changes {
		counts[change.Action]++
	}
	if counts["notChanged"] > 0 {
		return fmt.Sprintf("Memory: %d saved, %d updated, %d forgotten, %d not changed because another thread changed it first.",
			counts["saved"], counts["updated"], counts["forgotten"], counts["notChanged"])
	}
	return fmt.Sprintf("Memory: %d saved, %d updated, %d forgotten.",
		counts["saved"], counts["updated"], counts["forgotten"])
}

// feedbackFinalNormalizeMemoryChanges applies the Bun stamp bounds
// (slice to 50, truncate texts to 500 UTF-16 units) and validates the
// result through the same decoder the projection uses, so a stamp
// this writer persists always re-projects. An empty input (or one
// that is empty after slicing) normalizes to nil.
func feedbackFinalNormalizeMemoryChanges(changes []RoutExtConversationMemoryChange) ([]RoutExtConversationMemoryChange, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	if len(changes) > feedbackFinalMemoryChangesLimit {
		changes = changes[:feedbackFinalMemoryChangesLimit]
	}
	prepared := make([]RoutExtConversationMemoryChange, len(changes))
	for i, change := range changes {
		change.Text = truncateUTF16(change.Text, 500)
		if change.PreviousText != nil {
			previous := truncateUTF16(*change.PreviousText, 500)
			change.PreviousText = &previous
		}
		prepared[i] = change
	}
	encoded, err := json.Marshal(prepared)
	if err != nil {
		return nil, errInvalid("memory changes are invalid")
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, errInvalid("memory changes are invalid")
	}
	validated, err := routExtDecodeMemoryChanges(decoded)
	if err != nil {
		return nil, err
	}
	if len(validated) == 0 {
		return nil, nil
	}
	return validated, nil
}

// WriteMemoryChangesMessage persists the memory-changes stamp row
// for one turn (see the file header). The row mirrors
// InsertMessageWithAttachments' shape plus the memoryChanges key:
// thread revision is bumped so snapshot revisions stay ahead of
// streamed deltas, exactly like an inserted message. Re-writing the
// same (threadID, turnID) stamp is an idempotent no-op.
func (s *SQLStore) WriteMemoryChangesMessage(ctx context.Context, threadID, turnID string, changes []RoutExtConversationMemoryChange) error {
	if s == nil || s.db == nil || s.db.SQL == nil {
		return errInvalid("memory changes writer store is unavailable")
	}
	if !validIdentifier(threadID) {
		return errInvalid("thread id is invalid")
	}
	if !validIdentifier(turnID) {
		return errInvalid("turn id is invalid")
	}
	normalized, err := feedbackFinalNormalizeMemoryChanges(changes)
	if err != nil {
		return err
	}
	if len(normalized) == 0 {
		return nil
	}
	messageID := turnID + ":memory-changes"
	existing, err := s.db.Query(ctx,
		"SELECT message_id FROM projection_thread_messages WHERE thread_id = ? AND message_id = ? LIMIT 1",
		threadID, messageID)
	if err != nil {
		return fmt.Errorf("teamapi: write memory changes stamp: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT COALESCE(MAX(ordinal),0) AS m FROM projection_thread_messages WHERE thread_id = ?", threadID)
	if err != nil {
		return fmt.Errorf("teamapi: write memory changes stamp: %w", err)
	}
	var ordinal int64 = 1
	if len(rows) > 0 {
		ordinal = rowInt(rows[0], "m") + 1
	}
	now := nowRFC3339Millis()
	msg := map[string]any{
		"id":            messageID,
		"turnId":        turnID,
		"author":        "system",
		"text":          FeedbackFinalMemoryChangesText(normalized),
		"createdAt":     now,
		"status":        "completed",
		"itemType":      FeedbackFinalMemoryChangesItemType,
		"memoryChanges": normalized,
		"reactions":     []any{},
		"reaction":      nil,
	}
	msgJSON, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("teamapi: write memory changes stamp: %w", err)
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, group_start, group_first, group_id, turn_rank)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		threadID, messageID, turnID, "system", "completed", FeedbackFinalMemoryChangesItemType, now, ordinal, string(msgJSON),
		now, 1, "turn:"+turnID, 0); err != nil {
		return fmt.Errorf("teamapi: write memory changes stamp: %w", err)
	}
	_, _ = s.db.Exec(ctx,
		`UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1 WHERE thread_id = ?`,
		threadID)
	return nil
}

// projectFeedbackFinalMemoryChangesRow projects one stored stamp row
// to its wire message and validated changes, or (nil, nil) when the
// row is not a well-formed stamp (not system/completed, wrong
// itemType, empty text, invalid changes — hidden, never partial,
// mirroring projectMessageRow's posture for system rows). The
// coordinator wires it into projectMessageRow's system branch next
// to projectFeedbackCardRow and attaches the changes to the new
// ConversationMessage.MemoryChanges field.
func projectFeedbackFinalMemoryChangesRow(row MessageRow) (*ConversationMessage, []RoutExtConversationMemoryChange) {
	if row.MessageID == "" || strings.Contains(row.MessageID, ":thought") {
		return nil, nil
	}
	var parsed struct {
		TurnID        string          `json:"turnId"`
		Author        string          `json:"author"`
		Status        string          `json:"status"`
		ItemType      string          `json:"itemType"`
		Text          string          `json:"text"`
		MemoryChanges json.RawMessage `json:"memoryChanges"`
	}
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
	}
	author := parsed.Author
	if author == "" {
		author = row.Author
	}
	status := parsed.Status
	if status == "" {
		status = row.Status
	}
	if status == "" {
		status = "completed"
	}
	if author != "system" || status != "completed" || parsed.ItemType != FeedbackFinalMemoryChangesItemType {
		return nil, nil
	}
	text := truncateChars(parsed.Text, 50000)
	if text == "" {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal(parsed.MemoryChanges, &decoded); err != nil {
		return nil, nil
	}
	changes, err := routExtDecodeMemoryChanges(decoded)
	if err != nil || len(changes) == 0 {
		return nil, nil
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
		ItemType:  FeedbackFinalMemoryChangesItemType,
	}
	turnID := row.TurnID
	if turnID == "" {
		turnID = parsed.TurnID
	}
	if validIdentifier(turnID) {
		message.TurnID = &turnID
	}
	return message, changes
}
