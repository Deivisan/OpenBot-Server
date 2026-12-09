package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Hermetic tests for the conv2 surface (conv_ext.go): file search over
// a temp SQLite fixture carrying the Bun projections, the compact /
// reset seam gating, chat-history deletes (agent + channel), history
// extent producers and the pure side-projection transformers. No
// network, no real userData, no real keys.

// convExtFakeOps is the in-memory ConvExtContextOps seam.
type convExtFakeOps struct {
	compactErr   error
	clearErr     error
	compactAgent []string
	compactTask  []string
	compactChan  []string
	clearAgent   []string
}

func (f *convExtFakeOps) CompactAgentContext(_ context.Context, agentID, threadID string) error {
	f.compactAgent = append(f.compactAgent, agentID+"|"+threadID)
	return f.compactErr
}

func (f *convExtFakeOps) CompactTaskContext(_ context.Context, agentID, taskID, threadID string) error {
	f.compactTask = append(f.compactTask, agentID+"|"+taskID+"|"+threadID)
	return f.compactErr
}

func (f *convExtFakeOps) ClearAgentContext(_ context.Context, agentID, threadID string) error {
	f.clearAgent = append(f.clearAgent, agentID+"|"+threadID)
	return f.clearErr
}

func (f *convExtFakeOps) CompactChannelContext(_ context.Context, channelID, agentID, threadID string) error {
	f.compactChan = append(f.compactChan, channelID+"|"+agentID+"|"+threadID)
	return f.compactErr
}

// convExtFixture extends sqlStoreFixture (agent a1 on th1, messages
// m1..m3) with the attachment tables and a non-registry main thread
// thM carrying the searchable attachments:
//
//	attBad  thM:mM1 00:06 invalid kind (dropped after paging)
//	att1    thM:mM1 00:05 "Budget Report 2026.pdf" (valid)
//	att2    thM:mM2 00:04 "budget-notes.txt" (valid)
//	attQ    thM:mMQ 00:07 delivery queued (SQL-excluded)
//	attReg  th1:m1  00:08 registry thread (SQL-excluded)
func convExtFixture(t *testing.T) (*SQLStore, *store.DB) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("fixture exec %q: %v", query, err)
		}
	}
	exec(`CREATE TABLE projection_attachments (
		attachment_id TEXT PRIMARY KEY, owner_kind TEXT NOT NULL, owner_id TEXT NOT NULL,
		name TEXT NOT NULL, path TEXT NOT NULL, metadata_json TEXT NOT NULL,
		created_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL)`)
	exec(`CREATE TABLE projection_queue_deliveries (
		delivery_id TEXT PRIMARY KEY, thread_id TEXT, message_id TEXT, status TEXT)`)
	exec(`CREATE TABLE projection_thread_summaries (
		summary_id TEXT PRIMARY KEY, thread_id TEXT, through_message_id TEXT,
		summary_text TEXT, estimated_tokens INTEGER, created_at TEXT, last_event_sequence INTEGER)`)
	exec(`CREATE TABLE projection_deleted_thread_messages (
		thread_id TEXT, message_id TEXT, deleted_at TEXT, PRIMARY KEY (thread_id, message_id))`)
	exec(`INSERT INTO projection_threads (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('thM', 'a1', 'Main', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', 3)`)
	insertMsg := func(threadID, id, author, text, createdAt string, ordinal int64, extra string) {
		t.Helper()
		body := map[string]any{"id": id, "author": author, "text": text, "createdAt": createdAt, "status": "completed"}
		if extra != "" {
			var raw map[string]any
			if err := json.Unmarshal([]byte(extra), &raw); err != nil {
				t.Fatalf("fixture extra: %v", err)
			}
			for k, v := range raw {
				body[k] = v
			}
		}
		encoded, _ := json.Marshal(body)
		exec(`INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type, last_event_sequence)
			VALUES (?, ?, NULL, ?, 'completed', ?, ?, ?, NULL, 0)`,
			id, threadID, author, createdAt, ordinal, string(encoded))
	}
	insertMsg("thM", "mM1", "assistant", "see attached", "2026-12-08T00:01:00Z", 1, "")
	insertMsg("thM", "mM2", "assistant", "notes attached", "2026-12-08T00:02:00Z", 2, "")
	insertMsg("thM", "mMQ", "user", "queued one", "2026-12-08T00:03:00Z", 3, `{"delivery":{"status":"queued"}}`)
	summary := func(id, name string, size int, kind, mime, preview string) string {
		t.Helper()
		encoded, _ := json.Marshal(map[string]any{
			"id": id, "name": name, "size": size, "kind": kind,
			"mimeType": mime, "previewKind": preview, "previewUrl": nil,
		})
		return string(encoded)
	}
	insertAtt := func(attID, owner, name, createdAt, metadata string) {
		t.Helper()
		exec(`INSERT INTO projection_attachments
			(attachment_id, owner_kind, owner_id, name, path, metadata_json, created_at, last_event_sequence)
			VALUES (?, 'thread-message', ?, ?, '', ?, ?, 1)`,
			"thM:"+owner+":"+attID, owner, name, metadata, createdAt)
		if strings.HasPrefix(owner, "th1:") {
			exec(`UPDATE projection_attachments SET attachment_id = ? WHERE owner_id = ? AND name = ?`,
				"th1:m1:"+attID, owner, name)
		}
	}
	insertAtt("attBad", "thM:mM1", "budget broken.bin", "2026-12-08T00:06:00Z",
		summary("attBad", "budget broken.bin", 10, "bogus", "application/octet-stream", "none"))
	insertAtt("att1", "thM:mM1", "Budget Report 2026.pdf", "2026-12-08T00:05:00Z",
		summary("att1", "Budget Report 2026.pdf", 2048, "file", "application/pdf", "pdf"))
	insertAtt("att2", "thM:mM2", "budget-notes.txt", "2026-12-08T00:04:00Z",
		summary("att2", "budget-notes.txt", 12, "file", "text/plain", "text"))
	insertAtt("attQ", "thM:mMQ", "budget queued.pdf", "2026-12-08T00:07:00Z",
		summary("attQ", "budget queued.pdf", 99, "file", "application/pdf", "pdf"))
	insertAtt("attReg", "th1:m1", "budget task.pdf", "2026-12-08T00:08:00Z",
		summary("attReg", "budget task.pdf", 77, "file", "application/pdf", "pdf"))
	return sqlStore, db
}

func convExtDispatchPage(t *testing.T, router *Router, body string) (int, ConvExtFileSearchPage) {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", ConvExtConversationFilesRoute, json.RawMessage(body))
	if result.Status != 200 {
		return result.Status, ConvExtFileSearchPage{}
	}
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal page: %v", err)
	}
	var page ConvExtFileSearchPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode page %s: %v", raw, err)
	}
	return result.Status, page
}

func TestConvExtFileSearch(t *testing.T) {
	sqlStore, _ := convExtFixture(t)
	router := NewRouter(sqlStore, "test")
	attached := router.WithConvExt(sqlStore, ConvExtDeps{})
	found := false
	for _, name := range attached {
		if name == ConvExtConversationFileSearchCap {
			found = true
		}
	}
	if !found {
		t.Fatalf("attached %v, want conversation-file-search-v1 announced", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Page 1: rows are [attBad(dropped), att1, att2]; limit 2 slices
	// the first two, attBad fails summary validation, hasMore holds.
	status, page := convExtDispatchPage(t, router, `{"query":"budget","cursor":null,"limit":2}`)
	if status != 200 {
		t.Fatalf("page1: status %d, want 200", status)
	}
	if len(page.Results) != 1 || page.Results[0].Attachment.ID != "att1" {
		t.Fatalf("page1 results %+v, want [att1]", page.Results)
	}
	if page.Results[0].AgentID != "a1" || page.Results[0].MessageID != "mM1" {
		t.Fatalf("page1 result identity %+v, want a1/mM1", page.Results[0])
	}
	if string(page.Results[0].Attachment.Size) != "2048" {
		t.Fatalf("page1 size %s, want 2048 verbatim", page.Results[0].Attachment.Size)
	}
	if page.NextCursor == nil {
		t.Fatal("page1 nextCursor nil, want offset 2 cursor")
	}
	offset, err := convExtDecodeSearchCursor(*page.NextCursor)
	if err != nil || offset != 2 {
		t.Fatalf("page1 cursor offset %d err %v, want 2", offset, err)
	}

	// Page 2 via the cursor: att2 remains, cursor closes.
	status, page = convExtDispatchPage(t, router, fmt.Sprintf(`{"query":"budget","cursor":%q,"limit":2}`, *page.NextCursor))
	if status != 200 || len(page.Results) != 1 || page.Results[0].Attachment.ID != "att2" {
		t.Fatalf("page2: status %d results %+v, want [att2]", status, page.Results)
	}
	if page.NextCursor != nil {
		t.Fatalf("page2 nextCursor %v, want null", *page.NextCursor)
	}

	// Normalized multi-word query (trim + collapse + lowercase).
	status, page = convExtDispatchPage(t, router, `{"query":"  BUDGET   report "}`)
	if status != 200 || len(page.Results) != 1 || page.Results[0].Attachment.ID != "att1" {
		t.Fatalf("normalized: status %d results %+v, want [att1]", status, page.Results)
	}

	// Empty query lists every surviving attachment (attBad dropped).
	status, page = convExtDispatchPage(t, router, `{"query":""}`)
	if status != 200 || len(page.Results) != 2 {
		t.Fatalf("empty query: status %d results %+v, want 2", status, page.Results)
	}

	// Limit clamps: 0 -> 1 result, string limit -> default page.
	status, page = convExtDispatchPage(t, router, `{"query":"budget","limit":0}`)
	if status != 200 || len(page.Results) != 0 {
		// First row is the invalid attBad, dropped after slicing.
		t.Fatalf("limit 0: status %d results %+v, want [] (attBad dropped)", status, page.Results)
	}
	status, page = convExtDispatchPage(t, router, `{"query":"budget","limit":"many"}`)
	if status != 200 || len(page.Results) != 2 {
		t.Fatalf("string limit: status %d results %+v, want 2 (default)", status, page.Results)
	}

	ctx := context.Background()
	// Invalid cursor: the Bun throw surfaces as 500.
	bad := router.Dispatch(ctx, "POST", ConvExtConversationFilesRoute, json.RawMessage(`{"query":"budget","cursor":"!!!"}`))
	if bad.Status != 500 {
		t.Fatalf("bad cursor: status %d body %v, want 500", bad.Status, bad.Body)
	}
	// Over-long query in UTF-16 units (astral chars count twice).
	longQuery := strings.Repeat("\U0001F600", 128)
	tooLong := router.Dispatch(ctx, "POST", ConvExtConversationFilesRoute,
		json.RawMessage(`{"query":`+mustQuote(longQuery)+`}`))
	if tooLong.Status != 400 {
		t.Fatalf("long query: status %d body %v, want 400", tooLong.Status, tooLong.Body)
	}
	// Missing query: 400.
	missing := router.Dispatch(ctx, "POST", ConvExtConversationFilesRoute, json.RawMessage(`{"cursor":null}`))
	if missing.Status != 400 {
		t.Fatalf("missing query: status %d, want 400", missing.Status)
	}
}

func mustQuote(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

func TestConvExtFileSearchHiddenExclusion(t *testing.T) {
	sqlStore, _ := convExtFixture(t)
	ctx := context.Background()
	page, err := sqlStore.ConvExtSearchConversationFiles(ctx, "budget", 0, 50, map[string]bool{"a1": true})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(page.Results) != 0 {
		t.Fatalf("hidden agent search returned %+v, want empty", page.Results)
	}
	// Route-level: a hidden agent via the router hidden store.
	router := NewRouter(sqlStore, "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	router.WithConvExt(sqlStore, ConvExtDeps{})
	status, page := convExtDispatchPage(t, router, `{"query":"budget"}`)
	if status != 200 || len(page.Results) != 0 {
		t.Fatalf("route hidden: status %d results %+v, want empty", status, page.Results)
	}
}

func TestConvExtContextSeamGating(t *testing.T) {
	ctx := context.Background()

	t.Run("nil seam honest 400 unannounced", func(t *testing.T) {
		sqlStore, _ := convExtFixture(t)
		router := NewRouter(sqlStore, "test")
		router.WithConvExt(sqlStore, ConvExtDeps{})
		for path, body := range map[string]string{
			ConvExtContextClearRoute:       `{"agentId":"a1"}`,
			ConvExtContextCompactRoute:     `{"agentId":"a1"}`,
			ConvExtContextCompactTaskRoute: `{"agentId":"a1","taskId":"th1"}`,
		} {
			result := router.Dispatch(ctx, "POST", path, json.RawMessage(body))
			if result.Status != 400 || convErrCode(t, result) != "unsupported" {
				t.Fatalf("%s: status %d body %v, want 400 unsupported", path, result.Status, result.Body)
			}
		}
		for _, name := range router.Capabilities() {
			if name == ConvExtContextCompactCapability || name == ConvExtContextResetCapability {
				t.Fatalf("capabilities announce %s without a seam", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("seam wired clear appends one marker", func(t *testing.T) {
		sqlStore, _ := convExtFixture(t)
		ops := &convExtFakeOps{}
		router := NewRouter(sqlStore, "test")
		attached := router.WithConvExt(sqlStore, ConvExtDeps{ContextOps: ops})
		for _, want := range []string{ConvExtContextCompactCapability, ConvExtContextResetCapability} {
			found := false
			for _, name := range attached {
				if name == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("attached %v, want %s announced", attached, want)
			}
		}
		result := router.Dispatch(ctx, "POST", ConvExtContextClearRoute, json.RawMessage(`{"agentId":"a1"}`))
		if result.Status != 200 {
			t.Fatalf("clear: status %d body %v, want 200", result.Status, result.Body)
		}
		if len(ops.clearAgent) != 1 || ops.clearAgent[0] != "a1|th1" {
			t.Fatalf("seam clears %v, want [a1|th1]", ops.clearAgent)
		}
		countMarkers := func() int {
			rows, err := sqlStore.ListMessages(ctx, "th1", nil, 100)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			count := 0
			for _, row := range rows {
				var parsed struct {
					ItemType string `json:"itemType"`
				}
				_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
				if parsed.ItemType == ConvExtContextResetItemType {
					count++
				}
			}
			return count
		}
		if got := countMarkers(); got != 1 {
			t.Fatalf("markers after clear: %d, want 1", got)
		}
		// Second clear: the trailing marker suppresses the append.
		result = router.Dispatch(ctx, "POST", ConvExtContextClearRoute, json.RawMessage(`{"agentId":"a1"}`))
		if result.Status != 200 {
			t.Fatalf("second clear: status %d, want 200", result.Status)
		}
		if got := countMarkers(); got != 1 {
			t.Fatalf("markers after second clear: %d, want 1", got)
		}
		// Compact agent + task forms reach the seam.
		result = router.Dispatch(ctx, "POST", ConvExtContextCompactRoute, json.RawMessage(`{"agentId":"a1"}`))
		if result.Status != 200 || len(ops.compactAgent) != 1 {
			t.Fatalf("compact: status %d seam %v, want 200 + one call", result.Status, ops.compactAgent)
		}
		result = router.Dispatch(ctx, "POST", ConvExtContextCompactTaskRoute, json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
		if result.Status != 200 || len(ops.compactTask) != 1 || ops.compactTask[0] != "a1|th1|th1" {
			t.Fatalf("compact-task: status %d seam %v, want 200 + a1|th1|th1", result.Status, ops.compactTask)
		}
		// Unknown agent: 404 agent_not_found before the seam.
		result = router.Dispatch(ctx, "POST", ConvExtContextClearRoute, json.RawMessage(`{"agentId":"nope"}`))
		if result.Status != 404 || convErrCode(t, result) != "agent_not_found" {
			t.Fatalf("unknown agent: status %d body %v, want 404 agent_not_found", result.Status, result.Body)
		}
	})

	t.Run("busy and refusal", func(t *testing.T) {
		sqlStore, db := convExtFixture(t)
		ops := &convExtFakeOps{}
		router := NewRouter(sqlStore, "test")
		router.WithConvExt(sqlStore, ConvExtDeps{ContextOps: ops})
		if _, err := db.Exec(ctx, "UPDATE projection_threads SET active_turn_id = 'turn-1' WHERE thread_id = 'th1'"); err != nil {
			t.Fatalf("set active turn: %v", err)
		}
		for path := range map[string]string{
			ConvExtContextClearRoute:       `{"agentId":"a1"}`,
			ConvExtContextCompactRoute:     `{"agentId":"a1"}`,
			ConvExtContextCompactTaskRoute: `{"agentId":"a1","taskId":"th1"}`,
		} {
			result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{"agentId":"a1","taskId":"th1"}`))
			if result.Status != 409 {
				t.Fatalf("busy %s: status %d body %v, want 409", path, result.Status, result.Body)
			}
		}
		if _, err := db.Exec(ctx, "UPDATE projection_threads SET active_turn_id = NULL WHERE thread_id = 'th1'"); err != nil {
			t.Fatalf("clear active turn: %v", err)
		}
		ops.compactErr = ErrConvExtContextRefused
		result := router.Dispatch(ctx, "POST", ConvExtContextCompactRoute, json.RawMessage(`{"agentId":"a1"}`))
		if result.Status != 409 {
			t.Fatalf("refused compact: status %d body %v, want 409", result.Status, result.Body)
		}
	})
}

func TestConvExtChatHistoryAgentDelete(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := convExtFixture(t)
	router := NewRouter(sqlStore, "test")
	var changed []string
	router.WithConvExt(sqlStore, ConvExtDeps{OnAgentChanged: func(id string) { changed = append(changed, id) }})

	if _, err := db.Exec(ctx, `INSERT INTO projection_pinned_thread_messages (thread_id, message_id, pinned_at, pinned_by_kind, pinned_by_name)
		VALUES ('th1', 'm3', '2026-12-08T01:00:00Z', 'person', 'Deivi')`); err != nil {
		t.Fatalf("pin fixture: %v", err)
	}
	revisionBefore, _, err := sqlStore.ThreadMeta(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("meta: %v", err)
	}

	// A remote non-admin member hits the manage gate (403).
	member := router.DispatchPeer(ctx, "POST", ConvExtAgentHistoryDeleteRoute,
		memberPeer("member"), json.RawMessage(`{"agentId":"a1"}`))
	if member.Status != 403 {
		t.Fatalf("member delete: status %d body %v, want 403", member.Status, member.Body)
	}
	// An admin peer deletes: messages, pins and attachments go; the
	// thread row stays with a bumped revision.
	admin := router.DispatchPeer(ctx, "POST", ConvExtAgentHistoryDeleteRoute,
		memberPeer("admin"), json.RawMessage(`{"agentId":"a1"}`))
	if admin.Status != 200 {
		t.Fatalf("admin delete: status %d body %v, want 200", admin.Status, admin.Body)
	}
	rows, err := sqlStore.ListMessages(ctx, "th1", nil, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("messages after delete: %d err %v, want 0", len(rows), err)
	}
	pins, err := sqlStore.ListPins(ctx, "a1")
	if err != nil || len(pins) != 0 {
		t.Fatalf("pins after delete: %d err %v, want 0", len(pins), err)
	}
	attRows, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM projection_attachments WHERE owner_id LIKE 'th1:%'")
	if err != nil || len(attRows) == 0 || rowInt(attRows[0], "n") != 0 {
		t.Fatalf("attachments after delete: %v err %v, want 0", attRows, err)
	}
	revisionAfter, _, err := sqlStore.ThreadMeta(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("meta after: %v", err)
	}
	if revisionAfter != revisionBefore+1 {
		t.Fatalf("revision %d -> %d, want +1", revisionBefore, revisionAfter)
	}
	if len(changed) != 1 || changed[0] != "a1" {
		t.Fatalf("OnAgentChanged %v, want [a1]", changed)
	}
	// Deleted ids are recorded for the Bun replay guard.
	deleted, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM projection_deleted_thread_messages WHERE thread_id = 'th1'")
	if err != nil || rowInt(deleted[0], "n") != 3 {
		t.Fatalf("deleted log rows %v err %v, want 3", deleted, err)
	}

	// Busy (active turn) refuses with 409; unknown agent 404.
	sqlStore2, db2 := convExtFixture(t)
	router2 := NewRouter(sqlStore2, "test")
	router2.WithConvExt(sqlStore2, ConvExtDeps{})
	if _, err := db2.Exec(ctx, "UPDATE projection_threads SET active_turn_id = 'turn-9' WHERE thread_id = 'th1'"); err != nil {
		t.Fatalf("set active turn: %v", err)
	}
	busy := router2.Dispatch(ctx, "POST", ConvExtAgentHistoryDeleteRoute, json.RawMessage(`{"agentId":"a1"}`))
	if busy.Status != 409 {
		t.Fatalf("busy delete: status %d body %v, want 409", busy.Status, busy.Body)
	}
	unknown := router2.Dispatch(ctx, "POST", ConvExtAgentHistoryDeleteRoute, json.RawMessage(`{"agentId":"nope"}`))
	if unknown.Status != 404 || convErrCode(t, unknown) != "agent_not_found" {
		t.Fatalf("unknown delete: status %d body %v, want 404 agent_not_found", unknown.Status, unknown.Body)
	}
	missing := router2.Dispatch(ctx, "POST", ConvExtAgentHistoryDeleteRoute, json.RawMessage(`{}`))
	if missing.Status != 400 {
		t.Fatalf("missing agentId: status %d, want 400", missing.Status)
	}
}

// convExtChannelFixture builds channel c1 (a1 member on th1, two shown
// messages, summary version 3) and archived channel c2 over the
// convExtFixture database.
func convExtChannelFixture(t *testing.T, db *store.DB) *ChannelStore {
	t.Helper()
	ctx := context.Background()
	cs := NewChannelStore(db, nil)
	if err := cs.EnsureSchema(ctx); err != nil {
		t.Fatalf("channel schema: %v", err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("channel fixture %q: %v", query, err)
		}
	}
	channelJSON := func(id string, archived bool, revision int64) string {
		encoded, _ := json.Marshal(map[string]any{
			"id": id, "name": id, "title": "Chan", "instructions": "",
			"members": []map[string]any{{"agentId": "a1"}}, "leadAgentId": nil,
			"icon": nil, "imageUrl": nil, "archived": archived, "revision": revision,
			"createdAt": "2026-12-08T00:00:00Z",
		})
		return string(encoded)
	}
	exec(`INSERT INTO projection_channels (channel_id, channel_json) VALUES ('c1', ?)`, channelJSON("c1", false, 5))
	exec(`INSERT INTO projection_channels (channel_id, channel_json) VALUES ('c2', ?)`, channelJSON("c2", true, 2))
	entry := func(id string, seq int64, authorKind, authorID, author, text, createdAt string) string {
		encoded, _ := json.Marshal(map[string]any{
			"id": id, "channelId": "c1", "taskId": nil,
			"author":     map[string]any{"kind": authorKind, "id": authorID, "name": authorID},
			"sequence":   seq,
			"superseded": false,
			"message": map[string]any{
				"id": id, "text": text, "author": author, "source": author,
				"createdAt": createdAt, "status": "completed",
			},
		})
		return string(encoded)
	}
	exec(`INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES ('c1', 'cm1', 1, ?)`,
		entry("cm1", 1, "member", "member-1", "user", "hello channel", "2026-12-08T00:00:00Z"))
	exec(`INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES ('c1', 'cm2', 2, ?)`,
		entry("cm2", 2, "agent", "a1", "assistant", "hi there", "2026-12-08T00:01:00Z"))
	exec(`INSERT INTO projection_channel_contexts (channel_id, agent_id, thread_id, session_id, through_sequence, summary_version)
		VALUES ('c1', 'a1', 'th1', NULL, 0, 0)`)
	exec(`INSERT INTO projection_channel_summaries (channel_id, version, through_sequence, text)
		VALUES ('c1', 3, 1, 'old summary')`)
	return cs
}

func convExtChannelShownMessages(t *testing.T, cs *ChannelStore, channelID string) []map[string]any {
	t.Helper()
	page, err := cs.Page(context.Background(), channelID, nil, 100)
	if err != nil {
		t.Fatalf("channel page: %v", err)
	}
	out := make([]map[string]any, 0, len(page.Messages))
	for _, raw := range page.Messages {
		var entry map[string]any
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Fatalf("decode entry: %v", err)
		}
		out = append(out, entry)
	}
	return out
}

func TestConvExtChatHistoryChannels(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := convExtFixture(t)
	cs := convExtChannelFixture(t, db)
	ops := &convExtFakeOps{}
	router := NewRouter(sqlStore, "test")
	var changed []string
	attached := router.WithConvExt(sqlStore, ConvExtDeps{
		Channels: cs, ContextOps: ops,
		OnChannelChanged: func(id string, rev int64) { changed = append(changed, fmt.Sprintf("%s:%d", id, rev)) },
	})
	found := false
	for _, name := range attached {
		if name == ConvExtChatHistoryCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("attached %v, want chat-history-v1 announced", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Clear (any visible member): marker appended at seq 3, summary
	// reset to version 4 / through 3, member context ended via seam.
	clear := router.DispatchPeer(ctx, "POST", ConvExtChannelContextClearRoute,
		memberPeer("member"), json.RawMessage(`{"channelId":"c1"}`))
	if clear.Status != 200 {
		t.Fatalf("channel clear: status %d body %v, want 200", clear.Status, clear.Body)
	}
	messages := convExtChannelShownMessages(t, cs, "c1")
	if len(messages) != 3 {
		t.Fatalf("messages after clear: %d, want 3", len(messages))
	}
	last := messages[2]
	lastMessage, _ := last["message"].(map[string]any)
	if lastMessage["itemType"] != ConvExtContextResetItemType {
		t.Fatalf("last message itemType %v, want context-reset", lastMessage["itemType"])
	}
	if last["sequence"] != float64(3) {
		t.Fatalf("marker sequence %v, want 3", last["sequence"])
	}
	summaryVersion, summaryThrough, err := cs.convExtChannelSummaryRead(ctx, "c1")
	if err != nil || summaryVersion != 4 || summaryThrough != 3 {
		t.Fatalf("summary v%d through %d err %v, want v4/3", summaryVersion, summaryThrough, err)
	}
	if len(ops.clearAgent) != 1 || ops.clearAgent[0] != "a1|th1" {
		t.Fatalf("seam ends %v, want [a1|th1]", ops.clearAgent)
	}
	// Second clear: trailing marker suppresses the append and the
	// summary version stays.
	clear2 := router.Dispatch(ctx, "POST", ConvExtChannelContextClearRoute, json.RawMessage(`{"channelId":"c1"}`))
	if clear2.Status != 200 {
		t.Fatalf("second clear: status %d, want 200", clear2.Status)
	}
	messages = convExtChannelShownMessages(t, cs, "c1")
	if len(messages) != 3 {
		t.Fatalf("messages after second clear: %d, want 3", len(messages))
	}
	summaryVersion, _, _ = cs.convExtChannelSummaryRead(ctx, "c1")
	if summaryVersion != 4 {
		t.Fatalf("summary version after second clear %d, want 4", summaryVersion)
	}

	// Compact through the seam; a refusal with no success is 409.
	compact := router.Dispatch(ctx, "POST", ConvExtChannelContextCompact, json.RawMessage(`{"channelId":"c1"}`))
	if compact.Status != 200 || len(ops.compactChan) != 1 || ops.compactChan[0] != "c1|a1|th1" {
		t.Fatalf("channel compact: status %d seam %v, want 200 + c1|a1|th1", compact.Status, ops.compactChan)
	}
	ops.compactErr = ErrConvExtContextRefused
	refused := router.Dispatch(ctx, "POST", ConvExtChannelContextCompact, json.RawMessage(`{"channelId":"c1"}`))
	if refused.Status != 409 {
		t.Fatalf("refused compact: status %d body %v, want 409", refused.Status, refused.Body)
	}
	ops.compactErr = nil

	// Archived channel refuses clear with 409; unknown channel 404.
	archived := router.Dispatch(ctx, "POST", ConvExtChannelContextClearRoute, json.RawMessage(`{"channelId":"c2"}`))
	if archived.Status != 409 {
		t.Fatalf("archived clear: status %d body %v, want 409", archived.Status, archived.Body)
	}
	unknown := router.Dispatch(ctx, "POST", ConvExtChannelContextClearRoute, json.RawMessage(`{"channelId":"nope"}`))
	if unknown.Status != 404 {
		t.Fatalf("unknown clear: status %d body %v, want 404", unknown.Status, unknown.Body)
	}

	// Delete: member 403, admin tombstones everything and deletes the
	// member thread histories.
	memberDelete := router.DispatchPeer(ctx, "POST", ConvExtChannelHistoryDeleteRoute,
		memberPeer("member"), json.RawMessage(`{"channelId":"c1"}`))
	if memberDelete.Status != 403 {
		t.Fatalf("member delete: status %d body %v, want 403", memberDelete.Status, memberDelete.Body)
	}
	adminDelete := router.DispatchPeer(ctx, "POST", ConvExtChannelHistoryDeleteRoute,
		memberPeer("admin"), json.RawMessage(`{"channelId":"c1"}`))
	if adminDelete.Status != 200 {
		t.Fatalf("admin delete: status %d body %v, want 200", adminDelete.Status, adminDelete.Body)
	}
	messages = convExtChannelShownMessages(t, cs, "c1")
	if len(messages) != 0 {
		t.Fatalf("shown messages after delete: %d, want 0 (tombstoned)", len(messages))
	}
	threadRows, err := sqlStore.ListMessages(ctx, "th1", nil, 10)
	if err != nil || len(threadRows) != 0 {
		t.Fatalf("th1 messages after channel delete: %d err %v, want 0", len(threadRows), err)
	}
	if len(changed) == 0 {
		t.Fatal("OnChannelChanged never fired")
	}
}

func TestConvExtChatHistoryChannelsUnwired(t *testing.T) {
	ctx := context.Background()
	sqlStore, _ := convExtFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithConvExt(sqlStore, ConvExtDeps{ContextOps: &convExtFakeOps{}})
	for _, route := range []string{ConvExtChannelContextClearRoute, ConvExtChannelContextCompact, ConvExtChannelHistoryDeleteRoute} {
		result := router.Dispatch(ctx, "POST", route, json.RawMessage(`{"channelId":"c1"}`))
		if result.Status != 400 || convErrCode(t, result) != "unsupported" {
			t.Fatalf("%s without channel store: status %d body %v, want 400 unsupported", route, result.Status, result.Body)
		}
	}
	for _, name := range router.Capabilities() {
		if name == ConvExtChatHistoryCapability {
			t.Fatal("chat-history-v1 announced without a channel store")
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestConvExtHistoryExtentStore(t *testing.T) {
	ctx := context.Background()
	sqlStore, db := convExtFixture(t)
	cs := convExtChannelFixture(t, db)

	rowM3, err := sqlStore.MessageRow(ctx, "th1", "m3")
	if err != nil || rowM3 == nil {
		t.Fatalf("m3 row: %v %v", rowM3, err)
	}
	key := rowM3.OrderKey()
	extent, err := sqlStore.ConvExtHistoryExtent(ctx, "th1", &key)
	if err != nil {
		t.Fatalf("extent: %v", err)
	}
	if extent.OlderCount != 2 {
		t.Fatalf("olderCount before m3: %d, want 2", extent.OlderCount)
	}
	if extent.OldestAt == nil || *extent.OldestAt != "2026-12-08T00:00:00Z" {
		t.Fatalf("oldestAt: %v, want fixture start", extent.OldestAt)
	}
	rowM1, err := sqlStore.MessageRow(ctx, "th1", "m1")
	if err != nil || rowM1 == nil {
		t.Fatalf("m1 row: %v %v", rowM1, err)
	}
	key1 := rowM1.OrderKey()
	extent, err = sqlStore.ConvExtHistoryExtent(ctx, "th1", &key1)
	if err != nil {
		t.Fatalf("extent m1: %v", err)
	}
	if extent.OlderCount != 0 {
		t.Fatalf("olderCount before m1: %d, want 0", extent.OlderCount)
	}
	if extent.OldestAt == nil {
		t.Fatal("oldestAt before m1 nil, want thread oldest")
	}

	channelExtent, err := cs.ConvExtOlderExtent(ctx, "c1", 2)
	if err != nil {
		t.Fatalf("channel extent: %v", err)
	}
	if channelExtent.OlderCount != 1 {
		t.Fatalf("channel olderCount before seq2: %d, want 1", channelExtent.OlderCount)
	}
	if channelExtent.OldestAt == nil || *channelExtent.OldestAt != "2026-12-08T00:00:00Z" {
		t.Fatalf("channel oldestAt: %v, want cm1 time", channelExtent.OldestAt)
	}
}

func TestConvExtPureProjections(t *testing.T) {
	rec := func(v any) map[string]any {
		t.Helper()
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("not a record: %#v", v)
		}
		return m
	}

	t.Run("delta item type", func(t *testing.T) {
		projected := map[string]any{"type": "conversation-delta", "text": "hi"}
		source := map[string]any{"itemType": "commentary"}
		out, err := ConvExtWithConversationDeltaItemType(projected, source, false)
		if err != nil || rec(out)["itemType"] != "commentary" {
			t.Fatalf("valid: out %v err %v", out, err)
		}
		if _, mutated := projected["itemType"]; mutated {
			t.Fatal("projected input mutated")
		}
		long := map[string]any{"itemType": strings.Repeat("x", 129)}
		if _, err := ConvExtWithConversationDeltaItemType(projected, long, false); err == nil {
			t.Fatal("129-unit itemType: want error")
		}
		out, err = ConvExtWithConversationDeltaItemType(projected, long, true)
		if err != nil {
			t.Fatalf("sending invalid: err %v, want drop", err)
		}
		if _, present := rec(out)["itemType"]; present {
			t.Fatal("sending invalid copied itemType")
		}
		other := map[string]any{"type": "turn-started"}
		out, err = ConvExtWithConversationDeltaItemType(other, source, false)
		if err != nil || rec(out)["type"] != "turn-started" {
			t.Fatalf("wrong type: out %v err %v, want unchanged", out, err)
		}
		taskEvent := map[string]any{"type": "agent-task-conversation-delta"}
		out, err = ConvExtWithAgentTaskDeltaItemType(taskEvent, source, false)
		if err != nil || rec(out)["itemType"] != "commentary" {
			t.Fatalf("task delta: out %v err %v", out, err)
		}
		if _, err := ConvExtWithAgentTaskDeltaItemType(taskEvent, long, false); err == nil {
			t.Fatal("task delta invalid: want error")
		}
	})

	t.Run("history extent validation and merge", func(t *testing.T) {
		if _, err := ConvExtValidateHistoryExtent(map[string]any{"olderCount": float64(-1)}); err == nil {
			t.Fatal("negative olderCount: want error")
		}
		if _, err := ConvExtValidateHistoryExtent(map[string]any{"olderCount": 1.5}); err == nil {
			t.Fatal("fractional olderCount: want error")
		}
		// 33 astral runes = 66 UTF-16 units > 64.
		if _, err := ConvExtValidateHistoryExtent(map[string]any{"oldestAt": strings.Repeat("\U0001F600", 33)}); err == nil {
			t.Fatal("66-unit oldestAt: want error")
		}
		fields, err := ConvExtValidateHistoryExtent(map[string]any{
			"olderCount": float64(7), "oldestAt": strings.Repeat("\U0001F600", 32),
		})
		if err != nil || fields["olderCount"] != int64(7) {
			t.Fatalf("valid extent: fields %v err %v", fields, err)
		}
		projected := map[string]any{"pageInfo": map[string]any{"hasOlder": true}}
		source := map[string]any{"pageInfo": map[string]any{"olderCount": float64(3), "oldestAt": "2026-12-08T00:00:00Z"}}
		out, err := ConvExtWithPageHistoryExtent(projected, source)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		pageInfo := rec(rec(out)["pageInfo"])
		if pageInfo["olderCount"] != int64(3) || pageInfo["hasOlder"] != true {
			t.Fatalf("merged pageInfo %v, want olderCount 3 preserved hasOlder", pageInfo)
		}
		out, err = ConvExtWithChannelHistoryExtent(map[string]any{"messages": []any{}},
			map[string]any{"olderCount": float64(2)})
		if err != nil || rec(out)["olderCount"] != int64(2) {
			t.Fatalf("channel merge: out %v err %v", out, err)
		}
	})

	t.Run("message client id", func(t *testing.T) {
		if _, ok, err := ConvExtDecodeMessageClientID(map[string]any{}); ok || err != nil {
			t.Fatalf("absent: ok %v err %v, want false/nil", ok, err)
		}
		id, ok, err := ConvExtDecodeMessageClientID(map[string]any{"clientMessageId": "abc-123"})
		if !ok || err != nil || id != "abc-123" {
			t.Fatalf("valid: id %q ok %v err %v", id, ok, err)
		}
		for _, bad := range []any{"", 42, strings.Repeat("x", 129)} {
			if _, _, err := ConvExtDecodeMessageClientID(map[string]any{"clientMessageId": bad}); err == nil {
				t.Fatalf("invalid %v: want error", bad)
			}
		}
	})

	t.Run("prompt detail", func(t *testing.T) {
		source := map[string]any{
			"messages": []any{
				map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{
					map[string]any{"id": "q1", "detail": "because reasons"},
					map[string]any{"id": "q2", "detail": ""},
				}}},
			},
			"prompt": map[string]any{
				"requestId": "r1", "botId": "a1", "threadId": "th1", "turnId": "t1",
				"questions": []any{map[string]any{"id": "q9", "detail": "prompt detail"}},
			},
		}
		target := map[string]any{
			"messages": []any{
				map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{
					map[string]any{"id": "q1"}, map[string]any{"id": "q2"},
				}}},
			},
			"prompts": []any{
				map[string]any{"requestId": "r1", "agentId": "a1", "threadId": "th1", "turnId": "t1",
					"questions": []any{map[string]any{"id": "q9"}}},
			},
		}
		ConvExtAddPromptQuestionDetails(target, source)
		msgs := rec(target["messages"].([]any)[0])
		qs := rec(msgs["questionPrompt"].(map[string]any)["questions"].([]any)[0])
		if qs["detail"] != "because reasons" {
			t.Fatalf("message question detail %v, want copied", qs["detail"])
		}
		qs2 := rec(msgs["questionPrompt"].(map[string]any)["questions"].([]any)[1])
		if _, present := qs2["detail"]; present {
			t.Fatal("empty source detail was copied")
		}
		prompts := rec(target["prompts"].([]any)[0])
		pqs := rec(prompts["questions"].([]any)[0])
		if pqs["detail"] != "prompt detail" {
			t.Fatalf("prompt question detail %v, want prompt detail (botId/agentId same key)", pqs["detail"])
		}
		// Encoded-text variant.
		encoded, _ := json.Marshal(map[string]any{"messages": []any{
			map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{map[string]any{"id": "q1"}}}},
		}})
		out, err := ConvExtWithPromptQuestionDetails(string(encoded), source)
		if err != nil || !strings.Contains(out, "because reasons") {
			t.Fatalf("encoded variant: out %s err %v", out, err)
		}
		unchanged, err := ConvExtWithPromptQuestionDetails(string(encoded), map[string]any{})
		if err != nil || unchanged != string(encoded) {
			t.Fatalf("no-detail variant changed text: %s err %v", unchanged, err)
		}
	})

	t.Run("prompt multi-select", func(t *testing.T) {
		source := map[string]any{"messages": []any{
			map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{
				map[string]any{"id": "q1", "multiSelect": true},
				map[string]any{"id": "q2", "multiSelect": false},
			}}},
		}}
		projected := map[string]any{"messages": []any{
			map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{
				map[string]any{"id": "q1"}, map[string]any{"id": "q2"},
			}}},
		}}
		out, err := ConvExtWithConversationPromptMultiSelect(projected, source)
		if err != nil {
			t.Fatalf("conversation: %v", err)
		}
		qs := rec(rec(out)["messages"].([]any)[0])["questionPrompt"].(map[string]any)["questions"].([]any)
		if rec(qs[0])["multiSelect"] != true {
			t.Fatalf("q1 multiSelect %v, want true", rec(qs[0])["multiSelect"])
		}
		if _, present := rec(qs[1])["multiSelect"]; present {
			t.Fatal("false multiSelect was copied")
		}
		// Invalid flag throws.
		badSource := map[string]any{"messages": []any{
			map[string]any{"id": "m1", "questionPrompt": map[string]any{"questions": []any{
				map[string]any{"id": "q1", "multiSelect": "yes"},
			}}},
		}}
		if _, err := ConvExtWithConversationPromptMultiSelect(projected, badSource); err == nil {
			t.Fatal("non-boolean multiSelect: want error")
		}
		// Prompt event and runtime-snapshot forms.
		promptEvent := map[string]any{"type": "prompt", "questions": []any{map[string]any{"id": "q1"}}}
		promptSource := map[string]any{"questions": []any{map[string]any{"id": "q1", "multiSelect": true}}}
		out, err = ConvExtWithEventPromptMultiSelect(promptEvent, promptSource)
		if err != nil || rec(rec(out)["questions"].([]any)[0])["multiSelect"] != true {
			t.Fatalf("prompt event: out %v err %v", out, err)
		}
		snapshotEvent := map[string]any{"type": "runtime-snapshot", "snapshot": map[string]any{
			"pendingPrompts": []any{map[string]any{"questions": []any{map[string]any{"id": "q1"}}}},
		}}
		snapshotSource := map[string]any{"snapshot": map[string]any{
			"pendingPrompts": []any{map[string]any{"questions": []any{map[string]any{"id": "q1", "multiSelect": true}}}},
		}}
		out, err = ConvExtWithEventPromptMultiSelect(snapshotEvent, snapshotSource)
		if err != nil {
			t.Fatalf("snapshot event: %v", err)
		}
		pending := rec(rec(out)["snapshot"])["pendingPrompts"].([]any)
		if rec(rec(pending[0])["questions"].([]any)[0])["multiSelect"] != true {
			t.Fatalf("snapshot pending multiSelect not copied: %v", out)
		}
		if !ConvExtEventHasPromptQuestions("conversation") || ConvExtEventHasPromptQuestions("turn-started") {
			t.Fatal("eventHasPromptQuestions matrix wrong")
		}
		// Channel path gate + agent-task path gate.
		channelProjected := map[string]any{"messages": []any{
			map[string]any{"id": "cm1", "message": map[string]any{"questionPrompt": map[string]any{"questions": []any{map[string]any{"id": "q1"}}}}},
		}}
		channelSource := map[string]any{"messages": []any{
			map[string]any{"id": "cm1", "message": map[string]any{"questionPrompt": map[string]any{"questions": []any{map[string]any{"id": "q1", "multiSelect": true}}}}},
		}}
		out, err = ConvExtWithChannelPromptMultiSelect("/v1/channels/read", channelProjected, channelSource)
		if err != nil {
			t.Fatalf("channel: %v", err)
		}
		entry := rec(rec(out)["messages"].([]any)[0])
		msg := rec(entry["message"])
		cqs := rec(msg["questionPrompt"])["questions"].([]any)
		if rec(cqs[0])["multiSelect"] != true {
			t.Fatalf("channel multiSelect not copied: %v", out)
		}
		out, err = ConvExtWithChannelPromptMultiSelect("/v1/channels", channelProjected, channelSource)
		if err != nil {
			t.Fatalf("wrong path: %v", err)
		}
		if rec(rec(rec(out)["messages"].([]any)[0])["message"])["questionPrompt"] == nil {
			t.Fatal("wrong path changed the shape")
		}
		out, err = ConvExtWithAgentTaskPromptMultiSelect("/v1/agent-tasks/read", projected, source)
		if err != nil {
			t.Fatalf("agent task path: %v", err)
		}
		aqs := rec(rec(out)["messages"].([]any)[0])["questionPrompt"].(map[string]any)["questions"].([]any)
		if rec(aqs[0])["multiSelect"] != true {
			t.Fatal("agent task path did not copy")
		}
		// Agent-task event: snapshot validates; a shapeless snapshot fails.
		event := map[string]any{"type": "agent-task-conversation", "snapshot": projected}
		eventSource := map[string]any{"snapshot": source}
		out, err = ConvExtWithAgentTaskEventPromptMultiSelect(event, eventSource)
		if err != nil {
			t.Fatalf("agent task event: %v", err)
		}
		if rec(out)["type"] != "agent-task-conversation" {
			t.Fatalf("agent task event type changed: %v", out)
		}
		badEvent := map[string]any{"type": "agent-task-conversation", "snapshot": map[string]any{"nope": true}}
		if _, err := ConvExtWithAgentTaskEventPromptMultiSelect(badEvent, eventSource); err == nil {
			t.Fatal("shapeless snapshot: want validation error")
		}
	})

	t.Run("user answer turn", func(t *testing.T) {
		ev, err := ConvExtDecodeUserAnswerTurn(map[string]any{
			"type": "user-answer-turn-completed", "agentId": "a1",
			"threadId": "th1", "turnId": "t1", "status": "completed",
		})
		if err != nil || ev == nil || ev.AgentID != "a1" {
			t.Fatalf("decode: ev %+v err %v", ev, err)
		}
		current := ConvExtUserAnswerTurnToCurrent(ev)
		if current["type"] != "turn-completed" || current["origin"] != "agent" || current["answersUser"] != true {
			t.Fatalf("toCurrent %v, want turn-completed/agent/answersUser", current)
		}
		ev, err = ConvExtDecodeUserAnswerTurn(map[string]any{"type": "turn-completed"})
		if ev != nil || err != nil {
			t.Fatalf("mismatch: ev %v err %v, want nil/nil", ev, err)
		}
		if _, err := ConvExtDecodeUserAnswerTurn(map[string]any{
			"type": "user-answer-turn-completed", "agentId": 7,
			"threadId": "th1", "turnId": "t1", "status": "completed",
		}); err == nil {
			t.Fatal("non-string agentId: want error")
		}
		turn := map[string]any{"type": "turn-completed", "answersUser": true}
		if !ConvExtShouldEmitUserAnswerTurn(turn, true) {
			t.Fatal("should emit: capable answersUser turn")
		}
		if ConvExtShouldEmitUserAnswerTurn(turn, false) {
			t.Fatal("should not emit without the capability")
		}
		quiet := map[string]any{"type": "turn-completed", "answersUser": true, "quiet": true}
		if ConvExtShouldEmitUserAnswerTurn(quiet, true) {
			t.Fatal("should not emit a quiet turn")
		}
	})
}

func TestConvExtAnnouncementMatrix(t *testing.T) {
	cases := []struct {
		name        string
		channels    bool
		ops         bool
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name:        "store only",
			wantPresent: []string{ConvExtConversationFileSearchCap, ConvExtHistoryExtentCapability},
			wantAbsent:  []string{ConvExtChatHistoryCapability, ConvExtContextCompactCapability, ConvExtContextResetCapability},
		},
		{
			name:        "store + channels",
			channels:    true,
			wantPresent: []string{ConvExtConversationFileSearchCap, ConvExtHistoryExtentCapability},
			wantAbsent:  []string{ConvExtChatHistoryCapability},
		},
		{
			name:        "store + ops",
			ops:         true,
			wantPresent: []string{ConvExtConversationFileSearchCap, ConvExtContextCompactCapability, ConvExtContextResetCapability},
			wantAbsent:  []string{ConvExtChatHistoryCapability},
		},
		{
			name:        "store + channels + ops",
			channels:    true,
			ops:         true,
			wantPresent: []string{ConvExtChatHistoryCapability, ConvExtContextCompactCapability, ConvExtContextResetCapability, ConvExtConversationFileSearchCap, ConvExtHistoryExtentCapability},
			wantAbsent:  []string{ConvExtConversationDeltaCapability, ConvExtMessageClientIDCapability, ConvExtPromptDetailCapability, ConvExtPromptMultiSelectCapability, ConvExtUserAnswerTurnCapability},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlStore, db := convExtFixture(t)
			deps := ConvExtDeps{}
			if tc.channels {
				deps.Channels = convExtChannelFixture(t, db)
			}
			if tc.ops {
				deps.ContextOps = &convExtFakeOps{}
			}
			router := NewRouter(sqlStore, "test")
			attached := router.WithConvExt(sqlStore, deps)
			announced := map[string]bool{}
			for _, name := range router.Capabilities() {
				announced[name] = true
			}
			for _, want := range tc.wantPresent {
				if !announced[want] {
					t.Fatalf("capabilities miss %s (attached %v)", want, attached)
				}
			}
			for _, unwanted := range tc.wantAbsent {
				if announced[unwanted] {
					t.Fatalf("capabilities announce %s without its producer", unwanted)
				}
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			// Idempotent second attach: same announcement, no dup defs.
			again := router.WithConvExt(sqlStore, deps)
			if len(again) != len(attached) {
				t.Fatalf("second attach announced %v, want %v", again, attached)
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate after second attach: %v", err)
			}
		})
	}
}
