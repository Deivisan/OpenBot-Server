package turns

// validateTaskText is the StartTaskWithOptions text rule (issue
// #31): empty text is allowed only when the turn carries
// attachments, mirroring StartTurnWithOptions (validateTurnText
// with len(opts.Attachments) > 0) and the queue/update rule
// ("text is required when the delivery has no attachments").
//
// PromoteQueued needs it: a queued delivery may hold attachments
// with no text (queue/update allows exactly that), and promoting
// it must not fail the strict validateText gate — Bun's
// runQueuedMessageAsTask creates the task from delivery.text and
// moveToTask re-parents the message row itself, with no text
// validation anywhere. Without this rule such a delivery could
// never be promoted (400 invalid_request, entry restored forever).
//
// Wiring (coordinator, turns.go StartTaskWithOptions — this file
// only defines the helper): the strict `text, err :=
// validateText(text)` line becomes `text, err :=
// validateTaskText(text, opts.Attachments)`. StartTask delegates
// with empty RunOptions, so plain task starts keep the strict
// rule unchanged.
func validateTaskText(text string, atts []Attachment) (string, error) {
	return validateTurnText(text, len(atts) > 0)
}
