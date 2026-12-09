package teamapi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

// Conversation-page tests: GET /v1/agents/{id}/conversation-page over the
// sqlStoreFixture (agent a1, thread th1, messages m1/m2/m3). The handler
// mirrors the Rust host's load_conversation_page and the v1
// `GET conversation-page` response keys.

type conversationPageBody struct {
	BotID    string  `json:"botId"`
	ThreadID *string `json:"threadId"`
	Revision uint64  `json:"revision"`
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	References map[string]any `json:"references"`
	PageInfo   struct {
		HasOlder    bool    `json:"hasOlder"`
		OlderCursor *string `json:"olderCursor"`
	} `json:"pageInfo"`
	ReadState struct {
		UnreadCount      int     `json:"unreadCount"`
		ThroughMessageID *string `json:"throughMessageId"`
	} `json:"readState"`
}

func pageIDs(t *testing.T, body conversationPageBody) []string {
	t.Helper()
	ids := make([]string, 0, len(body.Messages))
	for _, m := range body.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func getConversationPage(t *testing.T, router *Router, agent, rawQuery string) (int, conversationPageBody) {
	t.Helper()
	var query url.Values
	if rawQuery != "" {
		var err error
		query, err = url.ParseQuery(rawQuery)
		if err != nil {
			t.Fatalf("parse query %q: %v", rawQuery, err)
		}
	}
	res := router.DispatchQuery(context.Background(), "GET", "/v1/agents/"+agent+"/conversation-page", PeerContext{}, query, nil)
	var body conversationPageBody
	raw, _ := json.Marshal(res.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode page body %s: %v", raw, err)
	}
	return res.Status, body
}

func TestConversationPageLatest(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	status, body := getConversationPage(t, router, "a1", "")
	if status != 200 {
		t.Fatalf("latest: status %d, want 200", status)
	}
	if body.BotID != "a1" || body.ThreadID == nil || *body.ThreadID != "th1" || body.Revision != 3 {
		t.Fatalf("latest: %+v, want botId a1 threadId th1 revision 3", body)
	}
	if got := strings.Join(pageIDs(t, body), ","); got != "m1,m2,m3" {
		t.Fatalf("latest: messages %s, want m1,m2,m3", got)
	}
	if body.PageInfo.HasOlder || body.PageInfo.OlderCursor != nil {
		t.Fatalf("latest: pageInfo %+v, want hasOlder false", body.PageInfo)
	}
	if body.ReadState.UnreadCount != 0 || body.ReadState.ThroughMessageID == nil || *body.ReadState.ThroughMessageID != "m3" {
		t.Fatalf("latest: readState %+v, want unread 0 through m3", body.ReadState)
	}
	if len(body.References) != 0 {
		t.Fatalf("latest: references %v, want empty", body.References)
	}
}

func TestConversationPageLimitAndBefore(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")

	status, body := getConversationPage(t, router, "a1", "limit=1")
	if status != 200 {
		t.Fatalf("limit=1: status %d, want 200", status)
	}
	if got := strings.Join(pageIDs(t, body), ","); got != "m3" {
		t.Fatalf("limit=1: messages %s, want m3", got)
	}
	if !body.PageInfo.HasOlder || body.PageInfo.OlderCursor == nil || *body.PageInfo.OlderCursor != "m3" {
		t.Fatalf("limit=1: pageInfo %+v, want hasOlder true olderCursor m3", body.PageInfo)
	}

	status, body = getConversationPage(t, router, "a1", "limit=2")
	if got := strings.Join(pageIDs(t, body), ","); got != "m2,m3" {
		t.Fatalf("limit=2: messages %s, want m2,m3", got)
	}
	if !body.PageInfo.HasOlder || body.PageInfo.OlderCursor == nil || *body.PageInfo.OlderCursor != "m2" {
		t.Fatalf("limit=2: pageInfo %+v, want hasOlder true olderCursor m2", body.PageInfo)
	}

	status, body = getConversationPage(t, router, "a1", "before=m3")
	if status != 200 {
		t.Fatalf("before=m3: status %d, want 200", status)
	}
	if got := strings.Join(pageIDs(t, body), ","); got != "m1,m2" {
		t.Fatalf("before=m3: messages %s, want m1,m2", got)
	}
	if body.PageInfo.HasOlder {
		t.Fatalf("before=m3: pageInfo %+v, want hasOlder false", body.PageInfo)
	}

	status, body = getConversationPage(t, router, "a1", "before=m2")
	if status != 200 {
		t.Fatalf("before=m2: status %d, want 200", status)
	}
	if got := strings.Join(pageIDs(t, body), ","); got != "m1" {
		t.Fatalf("before=m2: messages %s, want m1", got)
	}
}

func TestConversationPageAround(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")

	status, body := getConversationPage(t, router, "a1", "around=m2&limit=3")
	if status != 200 {
		t.Fatalf("around=m2: status %d, want 200", status)
	}
	if got := strings.Join(pageIDs(t, body), ","); got != "m1,m2,m3" {
		t.Fatalf("around=m2 limit=3: messages %s, want m1,m2,m3", got)
	}

	status, body = getConversationPage(t, router, "a1", "around=m1&limit=1")
	if got := strings.Join(pageIDs(t, body), ","); got != "m1" {
		t.Fatalf("around=m1 limit=1: messages %s, want m1", got)
	}

	// Unknown anchor: empty page for the thread (Rust parity).
	status, body = getConversationPage(t, router, "a1", "around=nope")
	if status != 200 || len(body.Messages) != 0 || body.ThreadID == nil || *body.ThreadID != "th1" {
		t.Fatalf("around unknown: status %d body %+v, want 200 empty page on th1", status, body)
	}
}

func TestConversationPageErrors(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")

	for _, rawQuery := range []string{"limit=0", "limit=101", "limit=x", "before=m3&around=m2"} {
		res := router.DispatchQuery(context.Background(), "GET", "/v1/agents/a1/conversation-page", PeerContext{}, mustParseQuery(t, rawQuery), nil)
		if res.Status != 400 || errorCode(t, res) != "invalid_request" {
			t.Fatalf("query %q: status %d code %s, want 400 invalid_request", rawQuery, res.Status, errorCode(t, res))
		}
	}

	res := router.DispatchQuery(context.Background(), "GET", "/v1/agents/a1/conversation-page", PeerContext{}, mustParseQuery(t, "before=nope"), nil)
	if res.Status != 400 || errorCode(t, res) != "invalid_request" {
		t.Fatalf("before unknown: status %d code %s, want 400 invalid_request", res.Status, errorCode(t, res))
	}

	res = router.DispatchQuery(context.Background(), "GET", "/v1/agents/ghost/conversation-page", PeerContext{}, nil, nil)
	if res.Status != 404 || errorCode(t, res) != "agent_not_found" {
		t.Fatalf("unknown agent: status %d code %s, want 404 agent_not_found", res.Status, errorCode(t, res))
	}
}

func mustParseQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	query, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatalf("parse query %q: %v", raw, err)
	}
	return query
}

func TestConversationPageEmptyThread(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a2', '', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a2","name":"Empty","threadId":""}', 2)`); err != nil {
		t.Fatalf("insert agent a2: %v", err)
	}
	router := NewRouter(sqlStore, "test")

	status, body := getConversationPage(t, router, "a2", "")
	if status != 200 {
		t.Fatalf("empty thread: status %d, want 200", status)
	}
	if len(body.Messages) != 0 || body.ThreadID != nil || body.Revision != 0 || body.PageInfo.HasOlder {
		t.Fatalf("empty thread: %+v, want empty page with null threadId revision 0", body)
	}
}

func TestConversationPageReferences(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO projection_thread_messages
		(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type)
		VALUES ('m4', 'th1', NULL, 'assistant', 'completed', '2026-12-08T00:03:00Z', 4,
		'{"text":"replying","replyToMessageId":"m1"}', NULL)`); err != nil {
		t.Fatalf("insert m4: %v", err)
	}
	router := NewRouter(sqlStore, "test")

	// Full page: the reply target m1 is on the page, so no references.
	_, body := getConversationPage(t, router, "a1", "")
	if len(body.References) != 0 {
		t.Fatalf("full page: references %v, want empty", body.References)
	}
	// limit=1: only m4 is on the page; its reply target m1 is a reference.
	_, body = getConversationPage(t, router, "a1", "limit=1")
	if got := strings.Join(pageIDs(t, body), ","); got != "m4" {
		t.Fatalf("limit=1: messages %s, want m4", got)
	}
	ref, ok := body.References["m1"]
	if !ok {
		t.Fatalf("limit=1: references %v, want m1", body.References)
	}
	raw, _ := json.Marshal(ref)
	var decoded struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.ID != "m1" || decoded.Text != "hello" {
		t.Fatalf("reference m1: %s, want id m1 text hello", raw)
	}
}
