package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// --- remaining routes: threads, tasks read/close/reopen, reads, pages,
// search, pins ---------------------------------------------------------

func messageRow(id, author, text, createdAt string, ordinal int64) MessageRow {
	return MessageRow{
		MessageID:   id,
		Author:      author,
		Status:      "completed",
		CreatedAt:   createdAt,
		Ordinal:     ordinal,
		MessageJSON: `{"text":` + encodeBodyString(text) + `}`,
	}
}

func encodeBodyString(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// threadFixture builds a store with agent a1, thread th1 and three
// messages: m1 (user "hello"), m2 (assistant "hi there"), m3 (assistant
// "budget report").
func threadFixture() *fakeStore {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	store.addThread("a1", "th1", "First chat")
	store.addMessage("th1", messageRow("m1", "user", "hello", "2026-12-08T00:00:00Z", 1))
	store.addMessage("th1", messageRow("m2", "assistant", "hi there", "2026-12-08T00:01:00Z", 2))
	store.addMessage("th1", messageRow("m3", "assistant", "budget report", "2026-12-08T00:02:00Z", 3))
	return store
}

func dispatch(t *testing.T, router *Router, method, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.Dispatch(context.Background(), method, path, raw)
}

func TestThreadsRenameChangesTitle(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")

	result := dispatch(t, router, "POST", "/v1/agent-threads/rename", `{"agentId":"a1","taskId":"th1","title":"Renamed"}`)
	if result.Status != 200 {
		t.Fatalf("rename: status %d body %v, want 200", result.Status, result.Body)
	}
	if store.threads["th1"].title != "Renamed" {
		t.Fatalf("rename: title %q, want Renamed", store.threads["th1"].title)
	}
	// The task list carries the new title.
	listed := dispatch(t, router, "POST", "/v1/agent-tasks/list", `{"agentId":"a1"}`)
	var decoded struct {
		Tasks []Task `json:"tasks"`
	}
	raw, _ := json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(decoded.Tasks) != 1 || decoded.Tasks[0].Title != "Renamed" {
		t.Fatalf("list after rename: %+v, want one task titled Renamed", decoded.Tasks)
	}
}

func TestThreadsRenameValidation(t *testing.T) {
	router := NewRouter(threadFixture(), "test")
	for _, body := range []string{
		`{"agentId":"a1","taskId":"th1","title":""}`,
		`{"agentId":"a1","taskId":"th1","title":"   "}`,
		`{"agentId":"a1","taskId":"th1","title":"` + strings.Repeat("x", 121) + `"}`,
		`{"agentId":"a1","taskId":"th1","title":"bad` + "\u0001" + `"}`,
		`{"agentId":"a1","taskId":"th1"}`,
		`{"agentId":"a1","taskId":"th1","title":"ok","extra":1}`,
		// 61 astral runes = 122 UTF-16 units > 120 (the codec bound
		// is JS .length): a rune count would wrongly accept this.
		`{"agentId":"a1","taskId":"th1","title":"` + strings.Repeat("😀", 61) + `"}`,
	} {
		result := dispatch(t, router, "POST", "/v1/agent-threads/rename", body)
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Fatalf("body %q: status %d body %v, want 400 invalid_request", body, result.Status, result.Body)
		}
	}
	// 60 astral runes = exactly 120 UTF-16 units: accepted.
	result := dispatch(t, router, "POST", "/v1/agent-threads/rename",
		`{"agentId":"a1","taskId":"th1","title":"`+strings.Repeat("😀", 60)+`"}`)
	if result.Status != 200 {
		t.Fatalf("rename at exact UTF-16 bound: status %d body %v, want 200", result.Status, result.Body)
	}
	// Unknown task is a 404.
	result = dispatch(t, router, "POST", "/v1/agent-threads/rename", `{"agentId":"a1","taskId":"nope","title":"x"}`)
	if result.Status != 404 || errorCode(t, result) != "not_found" {
		t.Fatalf("rename unknown task: status %d body %v, want 404 not_found", result.Status, result.Body)
	}
}

func TestThreadsDeleteRepointsAndRotates(t *testing.T) {
	// Two threads: deleting the current one repoints at the other.
	store := threadFixture()
	store.addThread("a1", "th2", "Second chat")
	router := NewRouter(store, "test")
	result := dispatch(t, router, "POST", "/v1/agent-threads/delete", `{"agentId":"a1","taskId":"th1"}`)
	if result.Status != 200 {
		t.Fatalf("delete: status %d body %v, want 200", result.Status, result.Body)
	}
	if _, ok := store.threads["th1"]; ok {
		t.Fatal("delete: th1 still exists")
	}
	if store.agentThread["a1"] != "th2" {
		t.Fatalf("delete: current thread %q, want th2", store.agentThread["a1"])
	}

	// Only thread left: deleting it rotates a fresh one.
	result = dispatch(t, router, "POST", "/v1/agent-threads/delete", `{"agentId":"a1","taskId":"th2"}`)
	if result.Status != 200 {
		t.Fatalf("delete last: status %d body %v, want 200", result.Status, result.Body)
	}
	if current := store.agentThread["a1"]; current == "th2" || current == "" {
		t.Fatalf("delete last: current thread %q, want a fresh thread", current)
	}
	if _, ok := store.threads["th2"]; ok {
		t.Fatal("delete last: th2 still exists")
	}
}

func TestTasksReadCloseReopen(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")

	read := dispatch(t, router, "POST", "/v1/agent-tasks/read", `{"agentId":"a1","taskId":"th1"}`)
	if read.Status != 200 {
		t.Fatalf("read: status %d body %v, want 200", read.Status, read.Body)
	}
	var conversation struct {
		BotID    string `json:"botId"`
		ThreadID string `json:"threadId"`
		Messages []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"messages"`
		ReadState struct {
			UnreadCount int `json:"unreadCount"`
		} `json:"readState"`
	}
	raw, _ := json.Marshal(read.Body)
	if err := json.Unmarshal(raw, &conversation); err != nil {
		t.Fatalf("decode read: %v", err)
	}
	if conversation.BotID != "a1" || conversation.ThreadID != "th1" || len(conversation.Messages) != 3 {
		t.Fatalf("read: %+v, want 3 messages of th1", conversation)
	}
	if conversation.Messages[0].ID != "m1" || conversation.Messages[2].Text != "budget report" {
		t.Fatalf("read: messages %+v, want oldest-first m1..m3", conversation.Messages)
	}
	if conversation.ReadState.UnreadCount != 2 {
		t.Fatalf("read: unread %d, want 2 (the two assistant messages)", conversation.ReadState.UnreadCount)
	}

	// Close archives: the list no longer shows the task.
	closed := dispatch(t, router, "POST", "/v1/agent-tasks/close", `{"agentId":"a1","taskId":"th1"}`)
	if closed.Status != 200 {
		t.Fatalf("close: status %d body %v, want 200", closed.Status, closed.Body)
	}
	listed := dispatch(t, router, "POST", "/v1/agent-tasks/list", `{"agentId":"a1"}`)
	raw, _ = json.Marshal(listed.Body)
	var list struct {
		Tasks []Task `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Tasks) != 0 {
		t.Fatalf("list after close: %+v, want empty", list.Tasks)
	}

	// Reopen brings it back.
	reopened := dispatch(t, router, "POST", "/v1/agent-tasks/reopen", `{"agentId":"a1","taskId":"th1"}`)
	if reopened.Status != 200 {
		t.Fatalf("reopen: status %d body %v, want 200", reopened.Status, reopened.Body)
	}
	listed = dispatch(t, router, "POST", "/v1/agent-tasks/list", `{"agentId":"a1"}`)
	raw, _ = json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Tasks) != 1 || list.Tasks[0].State != "idle" {
		t.Fatalf("list after reopen: %+v, want one idle task", list.Tasks)
	}

	// Unknown task is a 404 on read/close/reopen.
	for _, path := range []string{"/v1/agent-tasks/read", "/v1/agent-tasks/close", "/v1/agent-tasks/reopen"} {
		result := dispatch(t, router, "POST", path, `{"agentId":"a1","taskId":"nope"}`)
		if result.Status != 404 || errorCode(t, result) != "not_found" {
			t.Fatalf("%s unknown task: status %d body %v, want 404 not_found", path, result.Status, result.Body)
		}
	}
}

func TestThreadReadsListAndMark(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")

	listed := dispatch(t, router, "POST", "/v1/agent-threads/reads", `{"agentId":"a1"}`)
	if listed.Status != 200 {
		t.Fatalf("reads list: status %d body %v, want 200", listed.Status, listed.Body)
	}
	var list struct {
		Reads []ReadState `json:"reads"`
	}
	raw, _ := json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode reads: %v", err)
	}
	if len(list.Reads) != 1 || list.Reads[0].UnreadCount != 2 {
		t.Fatalf("reads: %+v, want one state with 2 unread", list.Reads)
	}
	if list.Reads[0].ThroughMessageID != nil {
		t.Fatalf("reads: through %v, want null before any mark", list.Reads[0].ThroughMessageID)
	}

	// Mark through m2: one unread left (m3).
	marked := dispatch(t, router, "POST", "/v1/agent-threads/read", `{"agentId":"a1","taskId":"th1","throughMessageId":"m2"}`)
	if marked.Status != 200 {
		t.Fatalf("mark: status %d body %v, want 200", marked.Status, marked.Body)
	}
	var state ReadState
	raw, _ = json.Marshal(marked.Body)
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode mark: %v", err)
	}
	if state.UnreadCount != 1 || state.ThroughMessageID == nil || *state.ThroughMessageID != "m2" {
		t.Fatalf("mark m2: %+v, want unread 1 through m2", state)
	}
	if state.FirstUnreadMessageID == nil || *state.FirstUnreadMessageID != "m3" {
		t.Fatalf("mark m2: first unread %v, want m3", state.FirstUnreadMessageID)
	}

	// Marking an older message never rewinds the cursor.
	rewound := dispatch(t, router, "POST", "/v1/agent-threads/read", `{"agentId":"a1","taskId":"th1","throughMessageId":"m1"}`)
	raw, _ = json.Marshal(rewound.Body)
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode rewind: %v", err)
	}
	if state.UnreadCount != 1 || *state.ThroughMessageID != "m2" {
		t.Fatalf("mark older: %+v, want cursor still at m2", state)
	}

	// An unknown boundary leaves the state unchanged.
	unknown := dispatch(t, router, "POST", "/v1/agent-threads/read", `{"agentId":"a1","taskId":"th1","throughMessageId":"nope"}`)
	raw, _ = json.Marshal(unknown.Body)
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode unknown mark: %v", err)
	}
	if state.UnreadCount != 1 || *state.ThroughMessageID != "m2" {
		t.Fatalf("mark unknown: %+v, want cursor still at m2", state)
	}
}

func TestReadOlderPage(t *testing.T) {
	router := NewRouter(threadFixture(), "test")

	// Before m3, limit 10: the two older messages, no older page.
	page := dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"m3","limit":10}`)
	if page.Status != 200 {
		t.Fatalf("read-older: status %d body %v, want 200", page.Status, page.Body)
	}
	var decoded struct {
		Conversation struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		} `json:"conversation"`
		HasOlder bool `json:"hasOlder"`
	}
	raw, _ := json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 2 || decoded.Conversation.Messages[0].ID != "m1" || decoded.HasOlder {
		t.Fatalf("read-older before m3: %+v, want m1,m2 and hasOlder false", decoded)
	}

	// Limit 1: only m2, and an older page still exists (m1).
	page = dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"m3","limit":1}`)
	raw, _ = json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 1 || decoded.Conversation.Messages[0].ID != "m2" || !decoded.HasOlder {
		t.Fatalf("read-older limit 1: %+v, want m2 and hasOlder true", decoded)
	}

	// Before the oldest message: empty page, no older page.
	page = dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"m1","limit":10}`)
	raw, _ = json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 0 || decoded.HasOlder {
		t.Fatalf("read-older before m1: %+v, want empty and hasOlder false", decoded)
	}

	// Unknown cursor: empty page, no older page.
	page = dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"nope","limit":10}`)
	raw, _ = json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 0 || decoded.HasOlder {
		t.Fatalf("read-older unknown cursor: %+v, want empty and hasOlder false", decoded)
	}

	// Limit 0: empty page, but hasOlder answers the question.
	page = dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"m3","limit":0}`)
	raw, _ = json.Marshal(page.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(decoded.Conversation.Messages) != 0 || !decoded.HasOlder {
		t.Fatalf("read-older limit 0: %+v, want empty and hasOlder true", decoded)
	}

	// Limit out of range is a 400.
	bad := dispatch(t, router, "POST", "/v1/agent-threads/read-older", `{"agentId":"a1","taskId":"th1","beforeMessageId":"m3","limit":101}`)
	if bad.Status != 400 || errorCode(t, bad) != "invalid_request" {
		t.Fatalf("read-older limit 101: status %d body %v, want 400 invalid_request", bad.Status, bad.Body)
	}
}

func TestSearchThreads(t *testing.T) {
	router := NewRouter(threadFixture(), "test")

	found := dispatch(t, router, "POST", "/v1/messages/search-threads", `{"query":"budget"}`)
	if found.Status != 200 {
		t.Fatalf("search: status %d body %v, want 200", found.Status, found.Body)
	}
	var decoded struct {
		Results []struct {
			AgentID string `json:"agentId"`
			Message struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"message"`
			TaskID *string `json:"taskId"`
		} `json:"results"`
		Total      int     `json:"total"`
		NextCursor *string `json:"nextCursor"`
	}
	raw, _ := json.Marshal(found.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if decoded.Total != 1 || len(decoded.Results) != 1 || decoded.Results[0].Message.ID != "m3" {
		t.Fatalf("search budget: %+v, want one hit on m3", decoded)
	}
	if decoded.Results[0].AgentID != "a1" || decoded.Results[0].TaskID == nil || *decoded.Results[0].TaskID != "th1" {
		t.Fatalf("search budget: hit %+v, want agent a1 task th1", decoded.Results[0])
	}
	if decoded.NextCursor != nil {
		t.Fatalf("search budget: nextCursor %v, want null (single page)", decoded.NextCursor)
	}

	// Case-insensitive, multi-term: "HI THERE" matches m2 only.
	found = dispatch(t, router, "POST", "/v1/messages/search-threads", `{"query":"  HI   there "}`)
	raw, _ = json.Marshal(found.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if decoded.Total != 1 || decoded.Results[0].Message.ID != "m2" {
		t.Fatalf("search multi-term: %+v, want one hit on m2", decoded)
	}

	// Paging: limit 1 over two "h" matches, cursor walks the pages.
	first := dispatch(t, router, "POST", "/v1/messages/search-threads", `{"query":"h","limit":1}`)
	raw, _ = json.Marshal(first.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if decoded.Total != 2 || len(decoded.Results) != 1 || decoded.NextCursor == nil {
		t.Fatalf("search page 1: %+v, want total 2, one result, a cursor", decoded)
	}
	second := dispatch(t, router, "POST", "/v1/messages/search-threads", `{"query":"h","limit":1,"cursor":`+encodeBodyString(*decoded.NextCursor)+`}`)
	raw, _ = json.Marshal(second.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(decoded.Results) != 1 || decoded.NextCursor != nil {
		t.Fatalf("search page 2: %+v, want one result and no further cursor", decoded)
	}

	// No match: empty page, total 0.
	none := dispatch(t, router, "POST", "/v1/messages/search-threads", `{"query":"zzz"}`)
	raw, _ = json.Marshal(none.Body)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if decoded.Total != 0 || len(decoded.Results) != 0 {
		t.Fatalf("search no match: %+v, want empty", decoded)
	}

	// Empty query and bad cursor are 400s.
	for _, body := range []string{
		`{"query":""}`,
		`{"query":"   "}`,
		`{"query":"x","cursor":"!!!"}`,
		`{"query":"x","limit":0}`,
		`{"query":"x","limit":101}`,
		`{"query":"x","unknown":1}`,
	} {
		result := dispatch(t, router, "POST", "/v1/messages/search-threads", body)
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Fatalf("body %s: status %d body %v, want 400 invalid_request", body, result.Status, result.Body)
		}
	}
}

func TestMessagePinsListSetReadThread(t *testing.T) {
	store := threadFixture()
	router := NewRouter(store, "test")

	// Empty at first.
	listed := dispatch(t, router, "POST", "/v1/message-pins/list", `{"agentId":"a1"}`)
	var snapshot struct {
		AgentID string `json:"agentId"`
		Pins    []Pin  `json:"pins"`
	}
	raw, _ := json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode pins: %v", err)
	}
	if len(snapshot.Pins) != 0 {
		t.Fatalf("pins list: %+v, want empty", snapshot.Pins)
	}

	// Pin m2: the snapshot carries it.
	pinned := dispatch(t, router, "POST", "/v1/message-pins/set", `{"agentId":"a1","taskId":null,"messageId":"m2","pinned":true}`)
	if pinned.Status != 200 {
		t.Fatalf("pin set: status %d body %v, want 200", pinned.Status, pinned.Body)
	}
	raw, _ = json.Marshal(pinned.Body)
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode pins: %v", err)
	}
	if len(snapshot.Pins) != 1 || snapshot.Pins[0].MessageID != "m2" || snapshot.Pins[0].Text != "hi there" {
		t.Fatalf("pins after set: %+v, want one pin on m2", snapshot.Pins)
	}
	if snapshot.Pins[0].Author != "assistant" {
		t.Fatalf("pin author %q, want assistant", snapshot.Pins[0].Author)
	}

	// Read-thread around m2: the page ends at m2, m3 is newer.
	read := dispatch(t, router, "POST", "/v1/message-pins/read-thread", `{"agentId":"a1","taskId":"th1","messageId":"m2","limit":10}`)
	if read.Status != 200 {
		t.Fatalf("pin read-thread: status %d body %v, want 200", read.Status, read.Body)
	}
	var threadPage struct {
		Conversation struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		} `json:"conversation"`
		HasOlder bool `json:"hasOlder"`
		HasNewer bool `json:"hasNewer"`
	}
	raw, _ = json.Marshal(read.Body)
	if err := json.Unmarshal(raw, &threadPage); err != nil {
		t.Fatalf("decode read-thread: %v", err)
	}
	if len(threadPage.Conversation.Messages) != 2 || threadPage.Conversation.Messages[1].ID != "m2" {
		t.Fatalf("read-thread: %+v, want m1,m2", threadPage.Conversation.Messages)
	}
	if threadPage.HasOlder || !threadPage.HasNewer {
		t.Fatalf("read-thread: hasOlder %v hasNewer %v, want false/true", threadPage.HasOlder, threadPage.HasNewer)
	}

	// Unpin: empty again.
	unpinned := dispatch(t, router, "POST", "/v1/message-pins/set", `{"agentId":"a1","taskId":null,"messageId":"m2","pinned":false}`)
	raw, _ = json.Marshal(unpinned.Body)
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode pins: %v", err)
	}
	if len(snapshot.Pins) != 0 {
		t.Fatalf("pins after unpin: %+v, want empty", snapshot.Pins)
	}

	// Pinning an unknown message is a 404.
	missing := dispatch(t, router, "POST", "/v1/message-pins/set", `{"agentId":"a1","taskId":null,"messageId":"nope","pinned":true}`)
	if missing.Status != 404 || errorCode(t, missing) != "not_found" {
		t.Fatalf("pin unknown: status %d body %v, want 404 not_found", missing.Status, missing.Body)
	}
}

func TestSearchCursorRoundTrip(t *testing.T) {
	encoded := encodeSearchCursor(7)
	offset, err := decodeSearchCursor(encoded)
	if err != nil || offset != 7 {
		t.Fatalf("cursor round-trip: offset %d err %v, want 7 nil", offset, err)
	}
	for _, bad := range []string{"", "!!!", "e30", "eyJ2ZXJzaW9uIjoyLCJvZmZzZXQiOjF9"} {
		if _, err := decodeSearchCursor(bad); err == nil {
			t.Fatalf("cursor %q: want an error", bad)
		}
	}
}
