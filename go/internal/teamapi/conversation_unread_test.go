package teamapi

import (
	"context"
	"encoding/json"
	"testing"
)

func dispatchUnreadFrom(t *testing.T, router *Router, from string) (int, ConversationUnreadFrom) {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", ConversationUnreadFromRoute,
		json.RawMessage(`{"agentId":"a1","fromMessageId":"`+from+`"}`))
	if result.Status != 200 {
		return result.Status, ConversationUnreadFrom{}
	}
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var state ConversationUnreadFrom
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode unread-from body %s: %v", raw, err)
	}
	return result.Status, state
}

func TestConversationUnreadFrom(t *testing.T) {
	cases := []struct {
		name       string
		from       string
		wantUnread int
		wantFirst  string
		wantThru   string // "" means null
	}{
		{name: "from assistant", from: "m2", wantUnread: 2, wantFirst: "m2", wantThru: "m1"},
		{name: "from last", from: "m3", wantUnread: 1, wantFirst: "m3", wantThru: "m2"},
		{name: "from first", from: "m1", wantUnread: 2, wantFirst: "m2", wantThru: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlStore, _ := sqlStoreFixture(t)
			router := NewRouter(sqlStore, "test")
			attached := router.WithConversationUnreadFrom(sqlStore)
			if len(attached) != 1 || attached[0] != ConversationUnreadFromCapability {
				t.Fatalf("attached %v, want [conversation-unread-from-v1]", attached)
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			status, state := dispatchUnreadFrom(t, router, tc.from)
			if status != 200 {
				t.Fatalf("unread-from %s: status %d, want 200", tc.from, status)
			}
			if state.UnreadCount != tc.wantUnread {
				t.Fatalf("unread-from %s: unreadCount %d, want %d (state %+v)", tc.from, state.UnreadCount, tc.wantUnread, state)
			}
			if state.FirstUnreadMessageID == nil || *state.FirstUnreadMessageID != tc.wantFirst {
				t.Fatalf("unread-from %s: firstUnread %v, want %s", tc.from, state.FirstUnreadMessageID, tc.wantFirst)
			}
			if tc.wantThru == "" {
				if state.ThroughMessageID != nil {
					t.Fatalf("unread-from %s: through %v, want null", tc.from, *state.ThroughMessageID)
				}
			} else if state.ThroughMessageID == nil || *state.ThroughMessageID != tc.wantThru {
				t.Fatalf("unread-from %s: through %v, want %s", tc.from, state.ThroughMessageID, tc.wantThru)
			}
			// The stored cursor moved: ReadState agrees.
			ctx := context.Background()
			canonical, err := sqlStore.CanonicalTaskID(ctx, "th1", "th1")
			if err != nil {
				t.Fatalf("CanonicalTaskID: %v", err)
			}
			stored, err := sqlStore.ReadState(ctx, canonical, "th1")
			if err != nil {
				t.Fatalf("ReadState: %v", err)
			}
			if stored.UnreadCount != tc.wantUnread {
				t.Fatalf("stored cursor unread %d, want %d", stored.UnreadCount, tc.wantUnread)
			}
		})
	}
}

func TestConversationUnreadFromHonestErrors(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	router.WithConversationUnreadFrom(sqlStore)

	unknownFrom := router.Dispatch(ctx, "POST", ConversationUnreadFromRoute,
		json.RawMessage(`{"agentId":"a1","fromMessageId":"nope"}`))
	if unknownFrom.Status != 404 || convErrCode(t, unknownFrom) != "not_found" {
		t.Fatalf("unknown from: status %d body %v, want 404 not_found", unknownFrom.Status, unknownFrom.Body)
	}
	unknownAgent := router.Dispatch(ctx, "POST", ConversationUnreadFromRoute,
		json.RawMessage(`{"agentId":"nope","fromMessageId":"m1"}`))
	if unknownAgent.Status != 404 || convErrCode(t, unknownAgent) != "agent_not_found" {
		t.Fatalf("unknown agent: status %d body %v, want 404 agent_not_found", unknownAgent.Status, unknownAgent.Body)
	}
	missing := router.Dispatch(ctx, "POST", ConversationUnreadFromRoute,
		json.RawMessage(`{"agentId":"a1"}`))
	if missing.Status != 400 {
		t.Fatalf("missing fromMessageId: status %d body %v, want 400", missing.Status, missing.Body)
	}
}
