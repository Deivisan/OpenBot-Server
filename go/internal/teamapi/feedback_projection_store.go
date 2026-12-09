package teamapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Feedback card rewrite store seam: the method the turns producer
// (turns/feedback_outbound.go feedbackCardRewriter) asserts on the
// store it was built over. It mirrors Bun's FeedbackWithdrawal
// #markWithdrawn persistence for one card (feedback-withdrawal.ts):
// the changed card keeps its id/author/status and every other JSON
// key, and only the itemType (`feedback-sent:<n>` ->
// `feedback-withdrawn:<n>`) and text are replaced.
//
// The daemon already builds that producer over the SQLStore
// (turns.NewFeedbackCardProducer(d.sqlStore) in daemon.go), so landing this
// method is the whole wiring for the rewrite half: no daemon,
// turns or shared-file change is needed, and a withdraw with cards
// due stops answering ErrFeedbackCardRewriteUnavailable. The
// compile-time assertion below pins the exact signature the producer
// asserts, so drift on either side fails the build here first.

// feedbackProjectionRewriterSeam is the shape turns asserts
// (turns/feedback_outbound.go feedbackCardRewriter).
type feedbackProjectionRewriterSeam interface {
	RewriteFeedbackCard(ctx context.Context, threadID, messageID, itemType, text string) error
}

var _ feedbackProjectionRewriterSeam = (*SQLStore)(nil)

// RewriteFeedbackCard rewrites one feedback card row in
// `projection_thread_messages`: the `item_type` column and the
// `$.itemType`/`$.text` keys of `message_json` are set to itemType
// and text, in one transaction, preserving every other key of the
// JSON (id, turnId, author, status, createdAt, reactions,
// attachments). SQLite's json_set performs the in-place JSON edit
// (the CreateTask/repoint precedent in sqlstore.go), so untouched
// keys survive byte-for-byte inside the stored document.
//
// Validation and honesty rules:
//   - threadID and messageID must be valid identifiers
//     (validIdentifier), the message id must not be a thought row,
//     itemType must parse as a feedback card identity
//     (ParseFeedbackCardIssue over system/completed) and text must
//     be non-empty; any violation is an error and touches nothing.
//   - The addressed row must currently be a feedback card for the
//     same issue number as itemType (Bun's #markWithdrawn only ever
//     rewrites cards of the withdrawn issue); a row that is not —
//     a user/assistant message, a card of another issue, broken
//     JSON — is refused with an error and left unchanged.
//   - A row that does not exist (including a database with no
//     messages table yet) is an honest no-op: nil error, nothing
//     written, mirroring the store's empty-read posture for absent
//     projections.
//   - Idempotent: rewriting a card to the itemType/text it already
//     carries (the producer's re-run after a crash between cards)
//     succeeds and leaves the same stored values.
//
// The thread revision (`last_event_sequence`) and the
// `updated_at` timestamps are deliberately not touched here: this
// seam owns the message row only, like the producer contract in
// turns/feedback_outbound.go describes it. Bun's
// persistConversationChanges additionally bumps the revision and
// publishes the snapshot; wiring that publish is the producer hook
// the daemon already attaches, not this row rewrite.
func (s *SQLStore) RewriteFeedbackCard(ctx context.Context, threadID, messageID, itemType, text string) error {
	if s == nil || s.db == nil || s.db.SQL == nil {
		return errInvalid("feedback card rewrite store is unavailable")
	}
	if !validIdentifier(threadID) {
		return errInvalid("thread id is invalid")
	}
	if !validIdentifier(messageID) || strings.Contains(messageID, ":thought") {
		return errInvalid("message id is invalid")
	}
	target, ok := ParseFeedbackCardIssue("system", "completed", itemType)
	if !ok {
		return errInvalid("feedback card itemType is invalid")
	}
	if text == "" {
		return errInvalid("feedback card text is required")
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("teamapi: rewrite feedback card: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var author, status, messageJSON string
	err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(author, ''), COALESCE(status, ''), COALESCE(message_json, '')
		 FROM projection_thread_messages
		 WHERE thread_id = ? AND message_id = ? LIMIT 1`,
		threadID, messageID).Scan(&author, &status, &messageJSON)
	if errors.Is(err, sql.ErrNoRows) {
		// Absent row: honest no-op, nothing is created.
		return nil
	}
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return fmt.Errorf("teamapi: rewrite feedback card: %w", err)
	}
	current := MessageRow{MessageID: messageID, Author: author, Status: status, MessageJSON: messageJSON}
	issue, _, isCard := FeedbackCardIssueFromRow(&current)
	if !isCard || issue.Number != target.Number {
		return errInvalid("message is not a feedback card for this issue")
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE projection_thread_messages
		 SET item_type = ?, message_json = json_set(message_json, '$.itemType', ?, '$.text', ?)
		 WHERE thread_id = ? AND message_id = ?`,
		itemType, itemType, text, threadID, messageID)
	if err != nil {
		return fmt.Errorf("teamapi: rewrite feedback card: %w", err)
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		// The row vanished between the read and the update inside
		// the same transaction (not reachable on the single store
		// connection); treat it like the absent-row no-op.
		return nil
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("teamapi: rewrite feedback card: %w", err)
	}
	return nil
}
