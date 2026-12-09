package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Thread-extension tests: archived paging, branching (round-trip,
// idempotent retry, busy/unknown refusals), the naming store verb,
// and the thread-files/reply/requests seam handlers. The store
// tests run on the real SQLStore fixture (sqlStoreFixture in
// sqlstore_test.go); the seam tests use fakes that implement the
// optional driver/source interfaces the production driver/store
// does not implement yet.

func threadExtDecode(t *testing.T, res Result, into any) {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode result body %s: %v", raw, err)
	}
}

func threadExtErrorCode(t *testing.T, res Result) string {
	t.Helper()
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	threadExtDecode(t, res, &decoded)
	return decoded.Error.Code
}

func TestThreadExtensionsAttachAndValidate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	attached := router.WithThreadExtensions(sqlStore)
	if len(attached) != 2 || attached[0] != AgentArchivedThreadsCapability || attached[1] != AgentThreadBranchesCapability {
		t.Fatalf("attached %v, want archived+branches", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("validate after attach: %v", err)
	}
	// A store without the seam attaches nothing (fakeStore).
	fakeRouter := NewRouter(newFakeStore(), "test")
	if got := fakeRouter.WithThreadExtensions(newFakeStore()); got != nil {
		t.Fatalf("fake store attached %v, want nil", got)
	}
}

func TestListArchivedThreadsPaging(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	if got := router.WithThreadExtensions(sqlStore); len(got) != 2 {
		t.Fatalf("attach: %v", got)
	}

	// 55 archived rows for a1, newest = arch-54. th1 (live) must
	// never appear.
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 55; i++ {
		stamp := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05.000Z")
		threadID := fmt.Sprintf("arch-%02d", i)
		if _, err := db.Exec(ctx,
			`INSERT INTO projection_agent_threads
			   (thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at)
			 VALUES (?, 'a1', NULL, 'user', ?, 'user', 'completed', NULL, ?, ?, ?)`,
			threadID, "Archived "+threadID, stamp, stamp, stamp); err != nil {
			t.Fatalf("seed archived %s: %v", threadID, err)
		}
	}

	type page struct {
		Tasks   []Task `json:"tasks"`
		HasMore bool   `json:"hasMore"`
	}
	res := router.Dispatch(ctx, "POST", AgentArchivedThreadsRoute, json.RawMessage(`{"agentId":"a1","before":null}`))
	if res.Status != 200 {
		t.Fatalf("page1: status %d body %v, want 200", res.Status, res.Body)
	}
	var first page
	threadExtDecode(t, res, &first)
	if len(first.Tasks) != ArchivedThreadsPageLimit || !first.HasMore {
		t.Fatalf("page1: %d tasks hasMore=%v, want 50/true", len(first.Tasks), first.HasMore)
	}
	if first.Tasks[0].ThreadID != "arch-54" || first.Tasks[0].State != "closed" || first.Tasks[0].ClosedAt == nil {
		t.Fatalf("page1 first: %+v, want closed arch-54", first.Tasks[0])
	}
	for _, task := range first.Tasks {
		if task.ThreadID == "th1" {
			t.Fatal("page1: live th1 leaked into archived page")
		}
	}
	last := first.Tasks[len(first.Tasks)-1]
	if last.ThreadID != "arch-05" {
		t.Fatalf("page1 last: %s, want arch-05", last.ThreadID)
	}

	cursor, _ := json.Marshal(map[string]any{
		"agentId": "a1",
		"before":  map[string]any{"updatedAt": last.UpdatedAt, "threadId": last.ThreadID},
	})
	res = router.Dispatch(ctx, "POST", AgentArchivedThreadsRoute, cursor)
	if res.Status != 200 {
		t.Fatalf("page2: status %d body %v, want 200", res.Status, res.Body)
	}
	var second page
	threadExtDecode(t, res, &second)
	if len(second.Tasks) != 5 || second.HasMore {
		t.Fatalf("page2: %d tasks hasMore=%v, want 5/false", len(second.Tasks), second.HasMore)
	}
	if second.Tasks[0].ThreadID != "arch-04" || second.Tasks[4].ThreadID != "arch-00" {
		t.Fatalf("page2 range: %s..%s, want arch-04..arch-00", second.Tasks[0].ThreadID, second.Tasks[4].ThreadID)
	}

	// Unknown agent and malformed bodies answer honestly.
	res = router.Dispatch(ctx, "POST", AgentArchivedThreadsRoute, json.RawMessage(`{"agentId":"nope","before":null}`))
	if res.Status != 404 || threadExtErrorCode(t, res) != "agent_not_found" {
		t.Fatalf("unknown agent: status %d, want 404 agent_not_found", res.Status)
	}
	for name, body := range map[string]string{
		"missing before":    `{"agentId":"a1"}`,
		"extra key":         `{"agentId":"a1","before":null,"x":1}`,
		"cursor incomplete": `{"agentId":"a1","before":{"updatedAt":"2026-01-01T00:00:00Z"}}`,
		"before not object": `{"agentId":"a1","before":"x"}`,
	} {
		res := router.Dispatch(ctx, "POST", AgentArchivedThreadsRoute, json.RawMessage(body))
		if res.Status != 400 {
			t.Fatalf("%s: status %d, want 400", name, res.Status)
		}
	}
	// updatedAt over 160 UTF-16 units is rejected.
	longCursor, _ := json.Marshal(map[string]any{
		"agentId": "a1",
		"before":  map[string]any{"updatedAt": strings.Repeat("x", 161), "threadId": "arch-01"},
	})
	if res := router.Dispatch(ctx, "POST", AgentArchivedThreadsRoute, longCursor); res.Status != 400 {
		t.Fatalf("long updatedAt: status %d, want 400", res.Status)
	}
}

func TestThreadBranchRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	router.WithThreadExtensions(sqlStore)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('thB', 'a1', 'Side base', NULL, '2026-12-08T00:04:00Z', '2026-12-08T00:04:00Z', 3)`)
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at)
		VALUES ('thB', 'a1', 'taskB', 'user', 'Side base', 'auto', NULL, NULL, '2026-12-08T00:04:00Z', '2026-12-08T00:04:00Z', NULL)`)
	insert := func(id, author, text, createdAt string, ordinal int64, groupStart, groupID string, rank int64, extra string) {
		msg, _ := json.Marshal(map[string]any{"id": id, "author": author, "text": text})
		merged := map[string]json.RawMessage{}
		_ = json.Unmarshal(msg, &merged)
		if extra != "" {
			var extraMap map[string]json.RawMessage
			_ = json.Unmarshal([]byte(extra), &extraMap)
			for k, v := range extraMap {
				merged[k] = v
			}
		}
		msgJSON, _ := json.Marshal(merged)
		exec(`INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, item_type, created_at, ordinal,
			 message_json, group_start, group_first, group_id, turn_rank, last_event_sequence)
			VALUES (?, 'thB', 'turn-b', ?, 'completed', NULL, ?, ?, ?, ?, 1, ?, ?, 0)`,
			id, author, createdAt, ordinal, string(msgJSON), groupStart, groupID, rank)
	}
	insert("mb1", "user", "question one", "2026-12-08T00:04:01Z", 1, "2026-12-08T00:04:00Z", "turn:tb1", 0, "")
	insert("mb2", "assistant", "answer one", "2026-12-08T00:04:02Z", 2, "2026-12-08T00:04:00Z", "turn:tb1", 3,
		`{"replyToMessageId":"mb1","attachments":[{"id":"att1","name":"f.txt"}],"delivery":{"id":"d1"}}`)
	insert("mb3", "assistant", "answer two", "2026-12-08T00:04:03Z", 3, "2026-12-08T00:05:00Z", "turn:tb2", 3, "")

	branch := func(body string) Result {
		return router.Dispatch(ctx, "POST", AgentThreadBranchRoute, json.RawMessage(body))
	}

	// Before any branch the list is empty (and answers 200 []).
	res := router.Dispatch(ctx, "POST", AgentThreadBranchesRoute, json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 200 {
		t.Fatalf("branches empty: status %d, want 200", res.Status)
	}
	var emptyList struct {
		Branches []ThreadBranchListLink `json:"branches"`
	}
	threadExtDecode(t, res, &emptyList)
	if len(emptyList.Branches) != 0 {
		t.Fatalf("branches empty: %+v, want []", emptyList.Branches)
	}

	// Branch at mb2: copies mb1+mb2 only, title numbered #2.
	res = branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb2","requestId":"req-branch-a"}`)
	if res.Status != 200 {
		t.Fatalf("branch mb2: status %d body %v, want 200", res.Status, res.Body)
	}
	var answer threadBranchAnswer
	threadExtDecode(t, res, &answer)
	if answer.Title != "Side base #2" {
		t.Fatalf("branch title: %q, want %q", answer.Title, "Side base #2")
	}
	if answer.ThreadID == "" || answer.ThreadID == "thB" || answer.ID != answer.ThreadID {
		t.Fatalf("branch task: %+v, want fresh thread/task ids", answer.Task)
	}
	if answer.Branch.SourceTaskID == nil || *answer.Branch.SourceTaskID != "taskB" {
		t.Fatalf("branch sourceTaskId: %v, want taskB", answer.Branch.SourceTaskID)
	}
	if answer.Branch.SourceTitle == nil || *answer.Branch.SourceTitle != "Side base" {
		t.Fatalf("branch sourceTitle: %v, want Side base", answer.Branch.SourceTitle)
	}
	if answer.Branch.SourceMessageID != "mb2" {
		t.Fatalf("branch sourceMessageId: %q, want mb2", answer.Branch.SourceMessageID)
	}
	copied, err := sqlStore.ListMessages(ctx, answer.ThreadID, nil, 10)
	if err != nil {
		t.Fatalf("list copied: %v", err)
	}
	if len(copied) != 2 {
		t.Fatalf("copied messages: %d, want 2 (mb1, mb2)", len(copied))
	}
	texts := map[string]string{}
	for _, row := range copied {
		if row.MessageID == "mb1" || row.MessageID == "mb2" || row.MessageID == "mb3" {
			t.Fatalf("copied message kept source id %q", row.MessageID)
		}
		var parsed struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
		texts[parsed.Text] = row.MessageJSON
	}
	if _, ok := texts["question one"]; !ok {
		t.Fatalf("copied texts: %v, want question one", texts)
	}
	if answerJSON, ok := texts["answer one"]; ok {
		var parsed map[string]any
		_ = json.Unmarshal([]byte(answerJSON), &parsed)
		if _, has := parsed["delivery"]; has {
			t.Fatalf("copied answer kept delivery field: %s", answerJSON)
		}
	} else {
		t.Fatalf("copied texts: %v, want answer one", texts)
	}
	if answer.Branch.ThroughMessageID == "" || answer.Branch.ThroughMessageID == "mb2" {
		t.Fatalf("through: %q, want the fresh mb2 copy id", answer.Branch.ThroughMessageID)
	}

	// The same requestId returns the same branch (no duplicate).
	retry := branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb2","requestId":"req-branch-a"}`)
	if retry.Status != 200 {
		t.Fatalf("branch retry: status %d, want 200", retry.Status)
	}
	var retryAnswer threadBranchAnswer
	threadExtDecode(t, retry, &retryAnswer)
	if retryAnswer.ThreadID != answer.ThreadID {
		t.Fatalf("branch retry thread: %s, want %s", retryAnswer.ThreadID, answer.ThreadID)
	}

	// A second branch at mb3 numbers #3 and copies all three.
	res = branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb3","requestId":"req-branch-b"}`)
	if res.Status != 200 {
		t.Fatalf("branch mb3: status %d body %v, want 200", res.Status, res.Body)
	}
	var second threadBranchAnswer
	threadExtDecode(t, res, &second)
	if second.Title != "Side base #3" {
		t.Fatalf("second branch title: %q, want %q", second.Title, "Side base #3")
	}
	if copied2, _ := sqlStore.ListMessages(ctx, second.ThreadID, nil, 10); len(copied2) != 3 {
		t.Fatalf("second branch copies: %d, want 3", len(copied2))
	}

	// The branches list carries both links in snapshot order.
	res = router.Dispatch(ctx, "POST", AgentThreadBranchesRoute, json.RawMessage(`{"agentId":"a1"}`))
	var list struct {
		Branches []ThreadBranchListLink `json:"branches"`
	}
	threadExtDecode(t, res, &list)
	if len(list.Branches) != 2 {
		t.Fatalf("branches list: %+v, want 2 entries", list.Branches)
	}
	seen := map[string]bool{}
	for _, link := range list.Branches {
		seen[link.TaskID] = true
		if link.SourceTaskID == nil || *link.SourceTaskID != "taskB" {
			t.Fatalf("list link source: %+v, want taskB", link)
		}
	}
	if !seen[answer.ThreadID] || !seen[second.ThreadID] {
		t.Fatalf("branches list ids %v, want both branch threads", seen)
	}

	// Honest refusals: unknown task, non-assistant or unknown
	// branch point, unknown agent, malformed body.
	if res := branch(`{"agentId":"a1","taskId":"nope","messageId":"mb2","requestId":"req-branch-c"}`); res.Status != 404 {
		t.Fatalf("unknown task: status %d, want 404", res.Status)
	}
	if res := branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb1","requestId":"req-branch-d"}`); res.Status != 404 {
		t.Fatalf("user branch point: status %d, want 404", res.Status)
	}
	if res := branch(`{"agentId":"a1","taskId":"taskB","messageId":"nope","requestId":"req-branch-e"}`); res.Status != 404 {
		t.Fatalf("unknown message: status %d, want 404", res.Status)
	}
	if res := branch(`{"agentId":"nope","taskId":"taskB","messageId":"mb2","requestId":"req-branch-f"}`); res.Status != 404 || threadExtErrorCode(t, res) != "agent_not_found" {
		t.Fatalf("unknown agent: status %d code %s, want 404 agent_not_found", res.Status, threadExtErrorCode(t, res))
	}
	if res := branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb2"}`); res.Status != 400 {
		t.Fatalf("missing requestId: status %d, want 400", res.Status)
	}
	// taskId null is accepted shape-wise (current thread th1 has
	// no grouped messages in the fixture, so the branch point is
	// honestly not found rather than a decode error).
	if res := branch(`{"agentId":"a1","taskId":null,"messageId":"m2","requestId":"req-branch-g"}`); res.Status != 404 {
		t.Fatalf("null taskId: status %d, want 404 (no grouped branch point)", res.Status)
	}

	// Busy source answers 409 branch_source_busy.
	exec(`UPDATE projection_threads SET active_turn_id = 'turn-busy' WHERE thread_id = 'thB'`)
	res = branch(`{"agentId":"a1","taskId":"taskB","messageId":"mb2","requestId":"req-branch-h"}`)
	if res.Status != 409 || threadExtErrorCode(t, res) != "branch_source_busy" {
		t.Fatalf("busy source: status %d code %s, want 409 branch_source_busy", res.Status, threadExtErrorCode(t, res))
	}
	exec(`UPDATE projection_threads SET active_turn_id = NULL WHERE thread_id = 'thB'`)
}

func TestBranchTitleHelpers(t *testing.T) {
	if got := branchTitleFor("Chat", []string{"Chat", "Chat #2", "Chat #10", "Other #99"}); got != "Chat #11" {
		t.Fatalf("branchTitleFor: %q, want Chat #11", got)
	}
	if got := branchTitleFor("Chat", []string{"Chat"}); got != "Chat #2" {
		t.Fatalf("branchTitleFor fresh: %q, want Chat #2", got)
	}
	long := strings.Repeat("a", 200)
	got := branchTitleFor(long, nil)
	if utf16Len(got) > 120 || !strings.HasPrefix(got, strings.Repeat("a", 113)+"… #") {
		t.Fatalf("branchTitleFor long: %q (utf16 %d), want 113 a's + ellipsis + number", got, utf16Len(got))
	}
	if got := stripBranchNumberSuffix("Side base #12"); got != "Side base" {
		t.Fatalf("strip: %q, want Side base", got)
	}
	if got := stripBranchNumberSuffix("Side base #x"); got != "Side base #x" {
		t.Fatalf("strip non-number: %q, want unchanged", got)
	}
	if got := stripBranchNumberSuffix("No number"); got != "No number" {
		t.Fatalf("strip none: %q, want unchanged", got)
	}
}

func TestNameThreadAutomatically(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	// th1 starts title_source='auto': naming renames and marks it.
	if err := sqlStore.NameThreadAutomatically(ctx, "th1", "Auto name"); err != nil {
		t.Fatalf("name automatically: %v", err)
	}
	rows, _ := db.Query(ctx, "SELECT title, title_source FROM projection_agent_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "title") != "Auto name" || rowString(rows[0], "title_source") != "agent" {
		t.Fatalf("after naming: %v, want Auto name/agent", rows)
	}
	// A user rename wins over later naming passes.
	rows, _ = db.Query(ctx, "SELECT title FROM projection_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "title") != "Auto name" {
		t.Fatalf("thread title after naming: %v, want Auto name", rows)
	}
	if err := sqlStore.RenameThread(ctx, "a1", "th1", "User name"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := sqlStore.NameThreadAutomatically(ctx, "th1", "Later name"); err != nil {
		t.Fatalf("name after user rename: %v", err)
	}
	rows, _ = db.Query(ctx, "SELECT title, title_source FROM projection_agent_threads WHERE thread_id = 'th1'")
	if len(rows) != 1 || rowString(rows[0], "title") != "User name" || rowString(rows[0], "title_source") != "user" {
		t.Fatalf("after user rename + naming: %v, want User name/user", rows)
	}
}

// fakeThreadFilesDriver implements the thread-files and reply
// seams over the canned fakeTurnDriver, recording what the
// handlers passed through.
type fakeThreadFilesDriver struct {
	*fakeTurnDriver
	startErr      error
	sendErr       error
	replyErr      error
	startedWith   string
	sentWith      string
	repliedTo     string
	startDraftIDs []string
}

func (f *fakeThreadFilesDriver) StartTaskWithFiles(_ context.Context, agentID, text string, draftIDs []string, _ string) (Task, error) {
	if f.startErr != nil {
		return Task{}, f.startErr
	}
	f.startedWith = text
	f.startDraftIDs = draftIDs
	return Task{ID: "task-files", AgentID: agentID, ThreadID: "th-files", Origin: "user", Title: text, State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z"}, nil
}

func (f *fakeThreadFilesDriver) SendTaskWithFiles(_ context.Context, agentID, _, text string, _ []string, _ string) (map[string]any, error) {
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.sentWith = text
	return map[string]any{"messageId": "turn-files", "deliveries": []any{}}, nil
}

func (f *fakeThreadFilesDriver) SendTaskReply(_ context.Context, agentID, _, text string, _ []string, replyTo, _ string) (map[string]any, error) {
	if f.replyErr != nil {
		return nil, f.replyErr
	}
	f.sentWith = text
	f.repliedTo = replyTo
	return map[string]any{"messageId": "turn-reply", "deliveries": []any{}}, nil
}

func TestThreadFilesSeam(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	// Without the seam the declared routes stay honest-400 and
	// nothing is announced.
	router := NewRouter(sqlStore, "test")
	if got := router.WithThreadFiles(&fakeTurnDriver{}); got != nil {
		t.Fatalf("WithThreadFiles(fakeTurnDriver) = %v, want nil", got)
	}
	res := router.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files",
		json.RawMessage(`{"agentId":"a1","text":"hi","attachmentDraftIds":[]}`))
	if res.Status != 400 {
		t.Fatalf("unattached start-with-files: status %d, want honest 400", res.Status)
	}

	// With the seam the handlers attach and announce.
	fake := &fakeThreadFilesDriver{fakeTurnDriver: &fakeTurnDriver{}}
	router2 := NewRouter(sqlStore, "test")
	if got := router2.WithThreadFiles(fake); len(got) != 1 || got[0] != AgentThreadFilesCapability {
		t.Fatalf("WithThreadFiles(seam) = %v, want [agent-thread-files-v1]", got)
	}
	res = router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files",
		json.RawMessage(`{"agentId":"a1","text":"hello files","attachmentDraftIds":["d1"]}`))
	if res.Status != 200 {
		t.Fatalf("start with files: status %d body %v, want 200", res.Status, res.Body)
	}
	var task Task
	threadExtDecode(t, res, &task)
	if task.ID != "task-files" || fake.startedWith != "hello files" || len(fake.startDraftIDs) != 1 {
		t.Fatalf("start with files: task %+v seam text %q drafts %v", task, fake.startedWith, fake.startDraftIDs)
	}
	// Empty text is allowed with drafts, refused without.
	res = router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files",
		json.RawMessage(`{"agentId":"a1","text":"  ","attachmentDraftIds":["d1"]}`))
	if res.Status != 200 {
		t.Fatalf("empty text with drafts: status %d, want 200", res.Status)
	}
	res = router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files",
		json.RawMessage(`{"agentId":"a1","text":"  ","attachmentDraftIds":[]}`))
	if res.Status != 400 {
		t.Fatalf("empty text without drafts: status %d, want 400", res.Status)
	}
	// Draft cap and UTF-16 text bound.
	manyDrafts := make([]string, 11)
	for i := range manyDrafts {
		manyDrafts[i] = fmt.Sprintf("d%d", i)
	}
	body, _ := json.Marshal(map[string]any{"agentId": "a1", "text": "x", "attachmentDraftIds": manyDrafts})
	if res := router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files", body); res.Status != 400 {
		t.Fatalf("11 drafts: status %d, want 400", res.Status)
	}
	body, _ = json.Marshal(map[string]any{"agentId": "a1", "text": strings.Repeat("😀", 50001), "attachmentDraftIds": []string{"d1"}})
	if res := router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files", body); res.Status != 400 {
		t.Fatalf("over-long UTF-16 text: status %d, want 400", res.Status)
	}
	// Send answers 202; driver errors propagate (404 agent).
	res = router2.Dispatch(ctx, "POST", "/v1/agent-threads/send-with-files",
		json.RawMessage(`{"agentId":"a1","taskId":"th1","text":"more","attachmentDraftIds":["d2"]}`))
	if res.Status != 202 {
		t.Fatalf("send with files: status %d, want 202", res.Status)
	}
	fake.startErr = ErrAgentNotFound
	res = router2.Dispatch(ctx, "POST", "/v1/agent-threads/start-with-files",
		json.RawMessage(`{"agentId":"nope","text":"hi","attachmentDraftIds":[]}`))
	if res.Status != 404 {
		t.Fatalf("driver agent error: status %d, want 404", res.Status)
	}
}

func TestThreadReplySeam(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	fake := &fakeThreadFilesDriver{fakeTurnDriver: &fakeTurnDriver{}}
	router := NewRouter(sqlStore, "test")
	if got := router.WithThreadReplies(&fakeTurnDriver{}); got != nil {
		t.Fatalf("WithThreadReplies(fakeTurnDriver) = %v, want nil", got)
	}
	if res := router.Dispatch(ctx, "POST", AgentThreadReplyRoute,
		json.RawMessage(`{"agentId":"a1","taskId":"th1","text":"re","attachmentDraftIds":[],"replyToMessageId":"m1"}`)); res.Status != 404 {
		t.Fatalf("unattached send-reply: status %d, want 404 (no route)", res.Status)
	}
	if got := router.WithThreadReplies(fake); len(got) != 1 || got[0] != AgentThreadRepliesCapability {
		t.Fatalf("WithThreadReplies(seam) = %v, want [agent-thread-replies-v1]", got)
	}
	res := router.Dispatch(ctx, "POST", AgentThreadReplyRoute,
		json.RawMessage(`{"agentId":"a1","taskId":"th1","text":"reply text","attachmentDraftIds":[],"replyToMessageId":"m1"}`))
	if res.Status != 202 {
		t.Fatalf("send reply: status %d body %v, want 202", res.Status, res.Body)
	}
	if fake.repliedTo != "m1" || fake.sentWith != "reply text" {
		t.Fatalf("reply seam args: to=%q text=%q, want m1/reply text", fake.repliedTo, fake.sentWith)
	}
	if res := router.Dispatch(ctx, "POST", AgentThreadReplyRoute,
		json.RawMessage(`{"agentId":"a1","taskId":"th1","text":"x","attachmentDraftIds":[]}`)); res.Status != 400 {
		t.Fatalf("missing replyToMessageId: status %d, want 400", res.Status)
	}
}

// fakeThreadRequestsStore wraps the SQL store with a canned
// thread-requests source.
type fakeThreadRequestsStore struct {
	*SQLStore
	groups []ThreadRequestsGroup
}

func (f *fakeThreadRequestsStore) ListThreadRequests(_ context.Context, _ string) ([]ThreadRequestsGroup, error) {
	return f.groups, nil
}

func TestThreadRequestsSeam(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	// Stores without the source attach nothing (404, no route).
	router := NewRouter(newFakeStore(), "test")
	if got := router.WithThreadRequests(newFakeStore()); got != nil {
		t.Fatalf("WithThreadRequests(fakeStore) = %v, want nil", got)
	}
	res := router.Dispatch(ctx, "POST", AgentThreadRequestsRoute, json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 404 {
		t.Fatalf("unattached requests list: status %d, want 404", res.Status)
	}

	wrapped := &fakeThreadRequestsStore{
		SQLStore: sqlStore,
		groups: []ThreadRequestsGroup{{
			TaskID:   "task-1",
			Requests: []ThreadAwaitedRequest{{MessageID: "m-9", RecipientAgentID: "a2", Status: "queued"}},
		}},
	}
	router2 := NewRouter(wrapped, "test")
	if got := router2.WithThreadRequests(wrapped); len(got) != 1 || got[0] != AgentThreadRequestsCapability {
		t.Fatalf("WithThreadRequests(seam) = %v, want [agent-thread-requests-v1]", got)
	}
	res = router2.Dispatch(ctx, "POST", AgentThreadRequestsRoute, json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 200 {
		t.Fatalf("requests list: status %d body %v, want 200", res.Status, res.Body)
	}
	var decoded struct {
		AgentID string                `json:"agentId"`
		Threads []ThreadRequestsGroup `json:"threads"`
	}
	threadExtDecode(t, res, &decoded)
	if decoded.AgentID != "a1" || len(decoded.Threads) != 1 || decoded.Threads[0].Requests[0].Status != "queued" {
		t.Fatalf("requests list: %+v, want one queued request", decoded)
	}
	// Unknown agent is an honest 404 over the real store check.
	res = router2.Dispatch(ctx, "POST", AgentThreadRequestsRoute, json.RawMessage(`{"agentId":"nope"}`))
	if res.Status != 404 || threadExtErrorCode(t, res) != "agent_not_found" {
		t.Fatalf("requests unknown agent: status %d, want 404 agent_not_found", res.Status)
	}
}
