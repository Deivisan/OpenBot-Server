package teamapi

import (
	"context"
	"errors"
)

// Feedback withdraw producer over the store (feedback-withdraw-v1):
// the FeedbackWithdrawSource seam of feedback_routes.go, resolved
// against the conversation store exactly like Bun's
// FeedbackWithdrawal.withdrawCard (src/backend/agent/
// feedback-withdrawal.ts at the pin):
//
//   - the card is looked up on the agent's main thread (Bun #target:
//     agent threadId → snapshot/DB message by id); a missing agent
//     thread, a missing message, or a message that is not a
//     feedback-sent card answers "notFound";
//   - an already-withdrawn card answers "withdrawn" without any
//     remote call (Bun withdrawCard checks issue.withdrawn first);
//   - otherwise the report is taken off GitHub through the host's
//     feedback service. This host has none (the Go host has no
//     GitHub feedback sender and no OpenBot account wiring — see
//     feedback_routes.go), and the Bun headless host has none
//     either (packages/server-headless builds AgentService without
//     feedback/feedbackSender, so #feedback is null and withdraw
//     answers {status:"signedOut"} at feedback-withdrawal.ts:66
//     without rewriting any card). Parity therefore answers
//     "signedOut" and rewrites nothing: a local card rewrite
//     without the GitHub removal would print "Removed from
//     GitHub" for a report that still exists upstream — a lie the
//     contract statuses exist to prevent.
//
// Activation condition for the remote half: inject RemoteWithdraw
// (the GitHub removal, answering one of FeedbackWithdrawStatuses)
// together with RewriteWithdrawnCards (the card rewrite batch —
// turns.FeedbackCardProducer.WithdrawFeedbackCards over the same
// store, which the daemon already builds). When RemoteWithdraw
// answers "withdrawn" the rewrite hook fires exactly once with
// the agent's main thread and the issue number, mirroring Bun
// #markWithdrawn; any other status rewrites nothing. Until a
// GitHub feedback service exists on this host both hooks stay nil
// and the producer above is the complete honest behavior.

// FeedbackMemoriesWithdrawSource is the store-backed
// FeedbackWithdrawSource. Store is required; with a nil Store every
// call is an error (the route layer already refuses nil stores with
// a 404 before the seam runs, so this is defense in depth).
type FeedbackMemoriesWithdrawSource struct {
	Store Store

	// RemoteWithdraw, when set, takes the report off GitHub and
	// answers the contract status. Nil (today): "signedOut".
	RemoteWithdraw func(ctx context.Context, issueNumber int64) (string, error)
	// RewriteWithdrawnCards, when set, rewrites the withdrawn
	// cards of one issue on one thread after a successful remote
	// withdraw. Fired only on a "withdrawn" remote answer.
	RewriteWithdrawnCards func(ctx context.Context, threadID string, issueNumber int64) (int, error)
}

// WithdrawFeedback resolves the card for (agentID, messageID) on the
// agent's main thread and answers the contract status per the file
// header. Store errors other than a missing agent propagate (the
// dispatcher renders them 500); a missing agent/thread/message or
// a non-card message is the honest "notFound" status, never an
// error — Bun answers it as a 200 {status} too.
func (s *FeedbackMemoriesWithdrawSource) WithdrawFeedback(ctx context.Context, agentID, messageID string) (string, error) {
	if s == nil || s.Store == nil {
		return "", errInvalid("feedback withdraw store is unavailable")
	}
	threadID, err := s.Store.RequireAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, ErrAgentNotFound) {
			return "notFound", nil
		}
		return "", err
	}
	if threadID == "" {
		return "notFound", nil
	}
	row, err := s.Store.MessageRow(ctx, threadID, messageID)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "notFound", nil
	}
	issue, _, isCard := FeedbackCardIssueFromRow(row)
	if !isCard {
		return "notFound", nil
	}
	if issue.Withdrawn {
		return "withdrawn", nil
	}
	if s.RemoteWithdraw == nil {
		return "signedOut", nil
	}
	status, err := s.RemoteWithdraw(ctx, issue.Number)
	if err != nil {
		return "", err
	}
	if status == "withdrawn" && s.RewriteWithdrawnCards != nil {
		if _, err := s.RewriteWithdrawnCards(ctx, threadID, issue.Number); err != nil {
			// Bun logs the failed card update and still answers
			// the remote status (feedback-withdrawal.ts #markWithdrawn
			// catchTag): the report IS off GitHub; a stale local card
			// must not turn that success into a 500.
			return status, nil
		}
	}
	return status, nil
}
