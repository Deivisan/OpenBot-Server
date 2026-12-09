package turns

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Feedback card producer: the outbound half of Bun's feedback lifecycle
// over the seams this host already has. Bun producers (fork
// ~/Projetos/openbot-0850):
//
//   - sent card: OpenBotToolRouter.#sendFeedback posts the card only
//     after the GitHub send succeeds (openbot-tool-router.ts:1758-1791):
//     #postSystemCard with itemType feedback-sent:<n>, eventType
//     "feedback.sent", author/source system, status completed. Every
//     earlier exit (signedOut, limited, send failure, declined/cancelled
//     approval, similar-issue pause) posts nothing.
//   - withdrawn cards: FeedbackWithdrawal.#markWithdrawn
//     (feedback-withdrawal.ts:89-134) rewrites every non-withdrawn card
//     for the issue on the thread to feedback-withdrawn:<n> with the
//     withdrawn text, skipping cards already in the changed set and
//     already-withdrawn ones; an empty changed set persists and publishes
//     nothing.
//
// Gating that lives outside this producer (signed-in check, the
// person-requested check, the similar-issue search dedup, the owner/phone
// approval hold, the GitHub send itself) belongs to the future
// send_feedback tool handler — this host has no such tool and no GitHub
// feedback service yet (feedback_routes.go). The producer therefore takes
// only post-send outcomes: an issue number the caller knows GitHub
// accepted. With no store attached it is inert (the honest headless
// posture: Bun headless wires no sender, so no card ever posts).
//
// Coordinator wiring owned outside this file:
//
//  1. Store rewrite seam for the withdrawn transition — no message-update
//     method exists on teamapi.SQLStore today. Add (new file, the
//     thread_reply_core.go precedent) a method satisfying
//     feedbackCardRewriter below: update the row's item_type column and
//     the itemType/text keys in message_json for (threadID, messageID).
//     Until then WithdrawFeedbackCards answers
//     ErrFeedbackCardRewriteUnavailable whenever a rewrite is actually
//     due (a no-card withdraw stays a clean no-op, Bun parity).
//  2. Projection: teamapi projectMessageRow drops system authors
//     (conversation.go) and the wire ConversationMessage carries no
//     itemType/source, so a posted card is stored but not yet visible to
//     the phone. Coordinator-owned projection change; this producer does
//     not pretend otherwise.
//  3. Daemon hook: daemon.go New, after the producer is built over
//     d.sqlStore:
//
//         producer.AttachFeedbackCardHook(d.emitFeedbackCard)
//
//     The hook fires after a successful post/rewrite only — never on a
//     no-op — mirroring Bun publishConversation. There is no bridge event
//     for cards (see teamapi/feedback_outbound.go), so the daemon emitter
//     is log-only until the projection lands.

var (
	// ErrFeedbackCardProducerUnattached marks a producer built with no
	// store: every operation refuses honestly and posts nothing.
	ErrFeedbackCardProducerUnattached = errors.New("feedback card producer is not attached to a store")
	// ErrFeedbackCardRewriteUnavailable marks a store without the
	// message-rewrite seam (coordinator step 1 above).
	ErrFeedbackCardRewriteUnavailable = errors.New("feedback card rewrite seam is not available")
)

// FeedbackCardStore is the insert seam the producer posts sent cards
// through (the TurnStore InsertMessage method, sqlstore.go).
type FeedbackCardStore interface {
	InsertMessage(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string) error
}

// feedbackCardLister is asserted optionally on the same store value for
// the dedup scans (teamapi.Store.ListMessages, already on TurnStore). A
// store without it skips dedup and posts unconditionally — documented,
// never silent: the producer's store in production is the SQLStore,
// which has it.
type feedbackCardLister interface {
	ListMessages(ctx context.Context, threadID string, before *teamapi.OrderKey, limit int) ([]teamapi.MessageRow, error)
}

// feedbackCardRewriter is asserted optionally for the withdrawn rewrite.
// It does not exist on the Go store yet (coordinator step 1 above).
type feedbackCardRewriter interface {
	RewriteFeedbackCard(ctx context.Context, threadID, messageID, itemType, text string) error
}

// feedbackCardScanLimit bounds the dedup scan like the conversation page
// load (loadConversation reads the newest 500 rows).
const feedbackCardScanLimit = 500

// FeedbackCardProducer posts and rewrites feedback cards over the store
// seams above. The zero value (or a nil store) is inert.
type FeedbackCardProducer struct {
	store FeedbackCardStore

	mu   sync.Mutex
	hook func(threadID, messageID string, withdrawn bool)
}

// NewFeedbackCardProducer builds the producer over a store. A nil store
// yields the inert producer: Post/Withdraw answer
// ErrFeedbackCardProducerUnattached and nothing is posted — the
// unattached-honest posture of the feedback routes.
func NewFeedbackCardProducer(store FeedbackCardStore) *FeedbackCardProducer {
	return &FeedbackCardProducer{store: store}
}

// AttachFeedbackCardHook attaches the downstream hook fired after a
// successful card post (withdrawn=false) or rewrite batch
// (withdrawn=true, once per call); attaching nil detaches. It mirrors
// AttachThreadReadsChangedHook (reads_events.go).
func (p *FeedbackCardProducer) AttachFeedbackCardHook(hook func(threadID, messageID string, withdrawn bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hook = hook
}

func (p *FeedbackCardProducer) feedbackHook() func(string, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hook
}

// PostFeedbackSentCard posts the sent card for a report GitHub already
// accepted (Bun #postSystemCard feedback branch): author/system status
// completed, itemType feedback-sent:<number>, text from
// teamapi.FeedbackSentCardText(title). It returns the new message id and
// posted=true. Dedup: when the store can list the thread, an existing
// sent or withdrawn card for the same issue makes the call a no-op
// ("", false, nil) — Bun's rewrite-side dedup applied at post time so a
// retried tool call cannot double-card one issue. An invalid issue
// number or empty thread is an error and posts nothing.
func (p *FeedbackCardProducer) PostFeedbackSentCard(ctx context.Context, threadID, turnID string, issueNumber int64, title string) (string, bool, error) {
	if p == nil || p.store == nil {
		return "", false, ErrFeedbackCardProducerUnattached
	}
	itemType, err := teamapi.FeedbackSentItemType(issueNumber)
	if err != nil {
		return "", false, fmt.Errorf("feedback card: %w", err)
	}
	if threadID == "" {
		return "", false, fmt.Errorf("feedback card: thread id is required")
	}
	if lister, ok := p.store.(feedbackCardLister); ok {
		rows, err := lister.ListMessages(ctx, threadID, nil, feedbackCardScanLimit)
		if err != nil {
			return "", false, fmt.Errorf("feedback card: list thread: %w", err)
		}
		for i := range rows {
			if issue, _, isCard := teamapi.FeedbackCardIssueFromRow(&rows[i]); isCard && issue.Number == issueNumber {
				return "", false, nil
			}
		}
	}
	messageID := newUUID()
	if err := p.store.InsertMessage(ctx, threadID, messageID, turnID, "system", "completed", itemType, teamapi.FeedbackSentCardText(title)); err != nil {
		return "", false, fmt.Errorf("feedback card: insert: %w", err)
	}
	if hook := p.feedbackHook(); hook != nil {
		hook(threadID, messageID, false)
	}
	return messageID, true, nil
}

// WithdrawFeedbackCards rewrites every non-withdrawn sent card for the
// issue on the thread to its withdrawn form (Bun #markWithdrawn): cards
// are collected from the stored thread rows, already-withdrawn cards and
// rows already collected are skipped, and each remaining card is
// rewritten with itemType feedback-withdrawn:<number> and
// teamapi.FeedbackWithdrawnCardText of its current text. It returns the
// number of rewritten cards; zero rewrites is the clean no-op (Bun
// returns before persisting when the changed set is empty). When a
// rewrite is due but the store has no rewrite seam, it answers
// ErrFeedbackCardRewriteUnavailable and rewrites nothing.
func (p *FeedbackCardProducer) WithdrawFeedbackCards(ctx context.Context, threadID string, issueNumber int64) (int, error) {
	if p == nil || p.store == nil {
		return 0, ErrFeedbackCardProducerUnattached
	}
	withdrawnType, err := teamapi.FeedbackWithdrawnItemType(issueNumber)
	if err != nil {
		return 0, fmt.Errorf("feedback card: %w", err)
	}
	if threadID == "" {
		return 0, fmt.Errorf("feedback card: thread id is required")
	}
	lister, ok := p.store.(feedbackCardLister)
	if !ok {
		return 0, ErrFeedbackCardRewriteUnavailable
	}
	rows, err := lister.ListMessages(ctx, threadID, nil, feedbackCardScanLimit)
	if err != nil {
		return 0, fmt.Errorf("feedback card: list thread: %w", err)
	}
	type target struct {
		messageID string
		text      string
	}
	targets := []target{}
	seen := map[string]bool{}
	for i := range rows {
		issue, text, isCard := teamapi.FeedbackCardIssueFromRow(&rows[i])
		if !isCard || issue.Number != issueNumber || issue.Withdrawn || seen[rows[i].MessageID] {
			continue
		}
		seen[rows[i].MessageID] = true
		targets = append(targets, target{messageID: rows[i].MessageID, text: text})
	}
	if len(targets) == 0 {
		return 0, nil
	}
	rewriter, ok := p.store.(feedbackCardRewriter)
	if !ok {
		return 0, ErrFeedbackCardRewriteUnavailable
	}
	for _, t := range targets {
		if err := rewriter.RewriteFeedbackCard(ctx, threadID, t.messageID, withdrawnType, teamapi.FeedbackWithdrawnCardText(t.text)); err != nil {
			return 0, fmt.Errorf("feedback card: rewrite %s: %w", t.messageID, err)
		}
	}
	if hook := p.feedbackHook(); hook != nil {
		for _, t := range targets {
			hook(threadID, t.messageID, true)
		}
	}
	return len(targets), nil
}
