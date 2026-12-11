package teamapi

import "strings"

// Feedback card projection: the display half of Bun's feedback cards
// (contracts/feedback.ts feedbackSentIssue; renderer
// app-message-projection.ts feedback-sent card).
//
// Bun recognizes a card on the wire message with author and source
// "system", status "completed" and an itemType of
// `feedback-sent:<issueNumber>` or `feedback-withdrawn:<issueNumber>`.
// The Go wire ConversationMessage carries no source/itemType fields and
// the stored message JSON has no source key (sqlstore.go
// InsertMessageWithAttachments), so — as documented in
// feedback_outbound.go — the card identity here is parsed from the
// stored row (author + status columns, itemType/text in the JSON) via
// FeedbackCardIssueFromRow. The raw issue (number, URL) is producer-
// internal identity and is deliberately NOT exposed on the wire shape:
// the phone receives the card text exactly as Bun persists it, with
// author "system" and status "completed".
//
// projectMessageRow (conversation.go) currently drops every author
// outside user/assistant/agent. The coordinator wires this helper in
// with two lines in that switch:
//
//	author := row.Author
//	switch author {
//	case "user", "assistant", "agent":
//	case "system":
//		return projectFeedbackCardRow(row)
//	default:
//		return nil
//	}
//
// Until that switch lands the helper is exercised only by tests, and
// no card becomes visible to the phone (the producer in
// turns/feedback_outbound.go already documents this gap). Adding the
// branch makes every projectMessageRow caller (conversation pages,
// search, pins, sync) see feedback cards like any other visible
// system message, mirroring Bun's snapshot projection.

// projectFeedbackCardRow projects one raw message row to a wire
// ConversationMessage when — and only when — the row is a feedback
// card, or returns nil for every other row. Visibility rules mirror
// projectMessageRow: an empty id and thought rows are invisible, the
// text is truncated at 50_000 chars and an empty text hides the row,
// createdAt falls back to the epoch and is truncated at 160 chars,
// and turnId is carried only when it is a valid identifier. The card
// texts are status "completed" by construction: ParseFeedbackCardIssue
// (inside FeedbackCardIssueFromRow) rejects any other status, so a
// streaming/failed system row carrying a feedback itemType is not a
// card and stays invisible. Subagents are not projected for cards.
func projectFeedbackCardRow(row MessageRow) *ConversationMessage {
	if row.MessageID == "" || strings.Contains(row.MessageID, ":thought") {
		return nil
	}
	_, text, ok := FeedbackCardIssueFromRow(&row)
	if !ok {
		return nil
	}
	text = truncateUTF16(text, 50000)
	if text == "" {
		return nil
	}
	createdAt := row.CreatedAt
	if createdAt == "" {
		createdAt = "1970-01-01T00:00:00Z"
	} else {
		createdAt = truncateUTF16(createdAt, 160)
	}
	message := &ConversationMessage{
		ID:        row.MessageID,
		Text:      text,
		CreatedAt: createdAt,
		Author:    "system",
		Status:    "completed",
	}
	if validIdentifier(row.TurnID) {
		turnID := row.TurnID
		message.TurnID = &turnID
	}
	return message
}
