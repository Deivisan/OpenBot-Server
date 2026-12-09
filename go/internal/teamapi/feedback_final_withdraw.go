package teamapi

import (
	"context"
)

// Feedback withdraw producer for the feedback_final lane
// (feedback-withdraw-v1, POST /v1/feedback/withdraw): the store-backed
// producer already landed by the feedback_memories lane
// (FeedbackMemoriesWithdrawSource over the conversation store,
// feedback_memories_withdraw.go). This file is the feedback_final
// face of that producer: the alias keeps one implementation (card
// resolution on the agent's main thread; absent/non-card ->
// "notFound"; already withdrawn -> "withdrawn"; no GitHub feedback
// service on this host -> "signedOut", Bun headless parity), and the
// constructor is the seam WithFeedbackFinalCapabilities wires when a
// Store is present. The remote/rewrite hooks stay nil until a GitHub
// feedback service exists on the Go host; when RemoteWithdraw answers
// "withdrawn" the rewrite hook fires exactly once (Bun
// FeedbackWithdrawal #markWithdrawn), mirroring the turns
// FeedbackCardProducer rewrite batch.

// FeedbackFinalWithdrawSource is the feedback_final name for the
// store-backed feedback-withdraw-v1 producer.
type FeedbackFinalWithdrawSource = FeedbackMemoriesWithdrawSource

// NewFeedbackFinalWithdrawSource builds the withdraw producer over a
// Store. remoteWithdraw and rewriteWithdrawnCards may be nil (the
// honest headless behavior today: "signedOut" for a live card).
// A nil store answers an error from the producer itself; the attach
// only calls this with a present (non-typed-nil) store.
func NewFeedbackFinalWithdrawSource(
	store Store,
	remoteWithdraw func(ctx context.Context, issueNumber int64) (string, error),
	rewriteWithdrawnCards func(ctx context.Context, threadID string, issueNumber int64) (int, error),
) *FeedbackFinalWithdrawSource {
	return &FeedbackFinalWithdrawSource{
		Store:                 store,
		RemoteWithdraw:        remoteWithdraw,
		RewriteWithdrawnCards: rewriteWithdrawnCards,
	}
}

var _ FeedbackWithdrawSource = (*FeedbackFinalWithdrawSource)(nil)
