package teamapi

import (
	"context"
	"net/http"
	"testing"
)

// Issue #33 (helper half): the page read-state map is the thread's
// STORED read state (Bun readStateForThread), not a page-local
// empty state.
func TestPageReadStateMapUsesStoredState(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	// Nothing read yet: every assistant message (m2, m3) is unread.
	got, err := pageReadStateMap(ctx, sqlStore, "th1")
	if err != nil {
		t.Fatalf("pageReadStateMap: %v", err)
	}
	if got["unreadCount"] != 2 || got["throughMessageId"] != nil {
		t.Fatalf("no-cursor readState = %v, want unread 2 through nil", got)
	}

	if _, err := sqlStore.MarkRead(ctx, "th1", "th1", "m2"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	got, err = pageReadStateMap(ctx, sqlStore, "th1")
	if err != nil {
		t.Fatalf("pageReadStateMap after mark: %v", err)
	}
	if got["unreadCount"] != 1 || got["throughMessageId"] != "m2" || got["firstUnreadMessageId"] != "m3" {
		t.Fatalf("stored readState = %v, want unread 1 first m3 through m2", got)
	}

	// No thread: the empty state, without touching the store.
	got, err = pageReadStateMap(ctx, sqlStore, "")
	if err != nil {
		t.Fatalf("pageReadStateMap(empty thread): %v", err)
	}
	if got["unreadCount"] != 0 || got["throughMessageId"] != nil || got["firstUnreadMessageId"] != nil {
		t.Fatalf("empty-thread readState = %v, want the empty state", got)
	}
}

// Issue #33 (route half, passes once pages.go serves the stored
// state): every window of the page — latest, a one-message page, an
// older page and the unknown-anchor empty page — carries the same
// stored read state, never a page-local unread 0 / through-last.
func TestConversationPageReadStateIsStoredNotPageLocal(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := sqlStore.MarkRead(ctx, "th1", "th1", "m1"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	router := NewRouter(sqlStore, "test")

	for _, query := range []string{"", "limit=1", "before=m3", "around=nope"} {
		_, body := getConversationPage(t, router, "a1", query)
		if body.ReadState.UnreadCount != 2 || body.ReadState.ThroughMessageID == nil || *body.ReadState.ThroughMessageID != "m1" {
			t.Fatalf("query %q: readState %+v, want unread 2 through m1 (stored)", query, body.ReadState)
		}
	}
}

// Issue #34 (route half): a driver refusal answers 409 with the
// queueOrderStale message, the Bun route's shape.
func TestReorderStaleAnswers409(t *testing.T) {
	driver := &fakeTurnDriver{
		queueReorderFn: func(context.Context, string, string, []string) error {
			return ErrQueueOrderStale
		},
	}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agent-thread-queue/reorder", `{"agentId":"a1","taskId":"t1","deliveryIds":["d1","ghost"]}`)
	if res.Status != http.StatusConflict {
		t.Fatalf("stale reorder status = %d, want 409 (%v)", res.Status, res.Body)
	}
	if code := errorCode(t, res); code != "conflict" {
		t.Fatalf("stale reorder code = %q, want conflict", code)
	}
	if ErrQueueOrderStale.Status != http.StatusConflict ||
		ErrQueueOrderStale.Message != "Queue order is stale. Refresh the queue and try again." {
		t.Fatalf("ErrQueueOrderStale = %+v, want the Bun 409 source text", ErrQueueOrderStale)
	}
}
