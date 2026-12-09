package turns

import (
	"context"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// feedbackOutboundFakeStore is the producer's store seam with the
// optional lister and rewriter attached, recording every call. Rows are
// preloaded as stored message JSON in the InsertMessage shape.
type feedbackOutboundFakeStore struct {
	rows     []teamapi.MessageRow
	inserted []feedbackInsertedMessage
	rewrites []feedbackRewriteCall
}

type feedbackInsertedMessage struct {
	threadID, messageID, turnID, author, status, itemType, text string
}

type feedbackRewriteCall struct {
	threadID, messageID, itemType, text string
}

func (f *feedbackOutboundFakeStore) InsertMessage(_ context.Context, threadID, messageID, turnID, author, status, itemType, text string) error {
	f.inserted = append(f.inserted, feedbackInsertedMessage{threadID, messageID, turnID, author, status, itemType, text})
	return nil
}

func (f *feedbackOutboundFakeStore) ListMessages(_ context.Context, _ string, _ *teamapi.OrderKey, _ int) ([]teamapi.MessageRow, error) {
	return f.rows, nil
}

func (f *feedbackOutboundFakeStore) RewriteFeedbackCard(_ context.Context, threadID, messageID, itemType, text string) error {
	f.rewrites = append(f.rewrites, feedbackRewriteCall{threadID, messageID, itemType, text})
	return nil
}

// feedbackOutboundInsertOnlyStore lacks both optional seams (lister and
// rewriter): posting proceeds undeduped, withdraw refuses honestly.
type feedbackOutboundInsertOnlyStore struct {
	inserted []feedbackInsertedMessage
}

func (f *feedbackOutboundInsertOnlyStore) InsertMessage(_ context.Context, threadID, messageID, turnID, author, status, itemType, text string) error {
	f.inserted = append(f.inserted, feedbackInsertedMessage{threadID, messageID, turnID, author, status, itemType, text})
	return nil
}

func feedbackCardRow(messageID, itemType, text string) teamapi.MessageRow {
	return teamapi.MessageRow{
		MessageID:   messageID,
		Author:      "system",
		Status:      "completed",
		MessageJSON: `{"id":"` + messageID + `","author":"system","status":"completed","itemType":"` + itemType + `","text":"` + text + `"}`,
	}
}

// TestFeedbackCardProducerUnattached: a nil-store producer (the honest
// headless posture — no sender wired, nothing posts) refuses both
// operations with the sentinel and inserts nothing.
func TestFeedbackCardProducerUnattached(t *testing.T) {
	producer := NewFeedbackCardProducer(nil)
	ctx := context.Background()
	if _, _, err := producer.PostFeedbackSentCard(ctx, "th1", "turn1", 42, "Crash"); !errors.Is(err, ErrFeedbackCardProducerUnattached) {
		t.Fatalf("post err = %v, want ErrFeedbackCardProducerUnattached", err)
	}
	if _, err := producer.WithdrawFeedbackCards(ctx, "th1", 42); !errors.Is(err, ErrFeedbackCardProducerUnattached) {
		t.Fatalf("withdraw err = %v, want ErrFeedbackCardProducerUnattached", err)
	}
	var nilProducer *FeedbackCardProducer
	if _, _, err := nilProducer.PostFeedbackSentCard(ctx, "th1", "turn1", 42, "Crash"); !errors.Is(err, ErrFeedbackCardProducerUnattached) {
		t.Fatalf("nil producer post err = %v, want sentinel", err)
	}
}

// TestPostFeedbackSentCardShape pins the posted card exactly (Bun
// #postSystemCard feedback branch) and the hook firing once.
func TestPostFeedbackSentCardShape(t *testing.T) {
	store := &feedbackOutboundFakeStore{}
	producer := NewFeedbackCardProducer(store)
	var hookCalls [][3]any
	producer.AttachFeedbackCardHook(func(threadID, messageID string, withdrawn bool) {
		hookCalls = append(hookCalls, [3]any{threadID, messageID, withdrawn})
	})

	messageID, posted, err := producer.PostFeedbackSentCard(context.Background(), "th1", "turn1", 42, "Crash on open")
	if err != nil || !posted || messageID == "" {
		t.Fatalf("post = %q, %v, %v; want id/true/nil", messageID, posted, err)
	}
	if len(store.inserted) != 1 {
		t.Fatalf("inserted = %v, want exactly one insert", store.inserted)
	}
	got := store.inserted[0]
	want := feedbackInsertedMessage{
		threadID: "th1", messageID: messageID, turnID: "turn1",
		author: "system", status: "completed", itemType: "feedback-sent:42",
		text: "Sent to the OpenBot team: Crash on open",
	}
	if got != want {
		t.Fatalf("inserted card = %+v, want %+v", got, want)
	}
	if len(hookCalls) != 1 || hookCalls[0] != [3]any{"th1", messageID, false} {
		t.Fatalf("hook calls = %v, want one sent hook for the posted id", hookCalls)
	}

	// Invalid issue numbers and empty threads post nothing.
	for _, tc := range []struct {
		thread string
		number int64
	}{{"th1", 0}, {"th1", -3}, {"", 42}} {
		if _, posted, err := producer.PostFeedbackSentCard(context.Background(), tc.thread, "turn1", tc.number, "x"); err == nil || posted {
			t.Fatalf("post thread=%q number=%d = posted %v err %v, want error/no post", tc.thread, tc.number, posted, err)
		}
	}
	if len(store.inserted) != 1 {
		t.Fatalf("invalid posts inserted: %v", store.inserted)
	}
}

// TestPostFeedbackSentCardDedup: an existing sent or withdrawn card for
// the same issue makes the post a no-op (no insert, no hook); a card for
// a different issue does not block.
func TestPostFeedbackSentCardDedup(t *testing.T) {
	ctx := context.Background()
	for _, existing := range []string{"feedback-sent:42", "feedback-withdrawn:42"} {
		store := &feedbackOutboundFakeStore{rows: []teamapi.MessageRow{
			feedbackCardRow("m1", existing, "Sent to the OpenBot team: Crash on open"),
		}}
		producer := NewFeedbackCardProducer(store)
		fired := 0
		producer.AttachFeedbackCardHook(func(string, string, bool) { fired++ })
		messageID, posted, err := producer.PostFeedbackSentCard(ctx, "th1", "turn1", 42, "Crash on open")
		if err != nil || posted || messageID != "" {
			t.Fatalf("existing %s: post = %q, %v, %v; want no-op", existing, messageID, posted, err)
		}
		if len(store.inserted) != 0 || fired != 0 {
			t.Fatalf("existing %s: inserted %v fired %d, want none", existing, store.inserted, fired)
		}
	}

	store := &feedbackOutboundFakeStore{rows: []teamapi.MessageRow{
		feedbackCardRow("m1", "feedback-sent:7", "Sent to the OpenBot team: Other"),
	}}
	producer := NewFeedbackCardProducer(store)
	if _, posted, err := producer.PostFeedbackSentCard(ctx, "th1", "turn1", 42, "Crash on open"); err != nil || !posted {
		t.Fatalf("different issue: posted %v err %v, want post", posted, err)
	}
}

// TestWithdrawFeedbackCards pins the #markWithdrawn rewrite set: every
// non-withdrawn card for the issue, deduped by message id, rewritten to
// the withdrawn itemType/text; already-withdrawn and other-issue cards
// are untouched, and an empty set is a clean no-op.
func TestWithdrawFeedbackCards(t *testing.T) {
	ctx := context.Background()
	store := &feedbackOutboundFakeStore{rows: []teamapi.MessageRow{
		feedbackCardRow("m1", "feedback-sent:42", "Sent to the OpenBot team: Crash on open"),
		feedbackCardRow("m1", "feedback-sent:42", "Sent to the OpenBot team: Crash on open"), // dup id, skipped
		feedbackCardRow("m2", "feedback-sent:42", "Sent to the OpenBot team: Crash on open"),
		feedbackCardRow("m3", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"), // already withdrawn
		feedbackCardRow("m4", "feedback-sent:7", "Sent to the OpenBot team: Other"),          // other issue
	}}
	producer := NewFeedbackCardProducer(store)
	var hooked []string
	producer.AttachFeedbackCardHook(func(_, messageID string, withdrawn bool) {
		if !withdrawn {
			t.Fatalf("withdraw hook fired with withdrawn=false")
		}
		hooked = append(hooked, messageID)
	})

	n, err := producer.WithdrawFeedbackCards(ctx, "th1", 42)
	if err != nil || n != 2 {
		t.Fatalf("withdraw = %d, %v; want 2 rewrites", n, err)
	}
	want := []feedbackRewriteCall{
		{"th1", "m1", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
		{"th1", "m2", "feedback-withdrawn:42", "Removed from GitHub: Crash on open"},
	}
	if len(store.rewrites) != len(want) {
		t.Fatalf("rewrites = %v, want %v", store.rewrites, want)
	}
	for i := range want {
		if store.rewrites[i] != want[i] {
			t.Fatalf("rewrite %d = %+v, want %+v", i, store.rewrites[i], want[i])
		}
	}
	if len(hooked) != 2 || hooked[0] != "m1" || hooked[1] != "m2" {
		t.Fatalf("hooked = %v, want [m1 m2]", hooked)
	}

	// No cards for the issue: clean no-op, no hook.
	empty := &feedbackOutboundFakeStore{}
	producer = NewFeedbackCardProducer(empty)
	fired := 0
	producer.AttachFeedbackCardHook(func(string, string, bool) { fired++ })
	if n, err := producer.WithdrawFeedbackCards(ctx, "th1", 42); err != nil || n != 0 || fired != 0 {
		t.Fatalf("empty withdraw = %d, %v, fired %d; want 0/nil/0", n, err, fired)
	}
	// Invalid number refuses before any scan verdict.
	if _, err := producer.WithdrawFeedbackCards(ctx, "th1", 0); err == nil {
		t.Fatal("withdraw issue 0 accepted, want error")
	}
}

// TestWithdrawFeedbackCardsWithoutRewriter: with cards due but no
// rewrite seam the producer refuses honestly and rewrites nothing; with
// no cards due the no-op stays clean even without the seam.
func TestWithdrawFeedbackCardsWithoutRewriter(t *testing.T) {
	ctx := context.Background()
	// Lister present, rewriter absent: use a store with only the lister
	// by wrapping the fake without its RewriteFeedbackCard method — the
	// insert-only fake has neither seam, so add a lister-only fake here.
	store := &feedbackOutboundListOnlyStore{rows: []teamapi.MessageRow{
		feedbackCardRow("m1", "feedback-sent:42", "Sent to the OpenBot team: Crash on open"),
	}}
	producer := NewFeedbackCardProducer(store)
	if _, err := producer.WithdrawFeedbackCards(ctx, "th1", 42); !errors.Is(err, ErrFeedbackCardRewriteUnavailable) {
		t.Fatalf("withdraw without rewriter err = %v, want ErrFeedbackCardRewriteUnavailable", err)
	}

	insertOnly := &feedbackOutboundInsertOnlyStore{}
	producer = NewFeedbackCardProducer(insertOnly)
	if _, err := producer.WithdrawFeedbackCards(ctx, "th1", 42); !errors.Is(err, ErrFeedbackCardRewriteUnavailable) {
		t.Fatalf("withdraw without lister err = %v, want ErrFeedbackCardRewriteUnavailable", err)
	}
	// Posting still works over the insert-only seam (undeduped).
	if _, posted, err := producer.PostFeedbackSentCard(ctx, "th1", "turn1", 42, "Crash on open"); err != nil || !posted || len(insertOnly.inserted) != 1 {
		t.Fatalf("insert-only post = posted %v err %v inserted %v, want one insert", posted, err, insertOnly.inserted)
	}
}

// feedbackOutboundListOnlyStore has the lister but no rewriter.
type feedbackOutboundListOnlyStore struct {
	rows []teamapi.MessageRow
}

func (f *feedbackOutboundListOnlyStore) InsertMessage(context.Context, string, string, string, string, string, string, string) error {
	return nil
}

func (f *feedbackOutboundListOnlyStore) ListMessages(context.Context, string, *teamapi.OrderKey, int) ([]teamapi.MessageRow, error) {
	return f.rows, nil
}
