package teamapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func convErrCode(t *testing.T, result Result) string {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return decoded.Error.Code
}

// insertConvMessage adds one message row to the sqlstore fixture's
// thread (th1) with an explicit JSON/author/status/turn.
func insertConvMessage(t *testing.T, db *store.DB, id, author, status, turnID, messageJSON, createdAt string, ordinal int64) {
	t.Helper()
	ctx := context.Background()
	var turn any
	if turnID != "" {
		turn = turnID
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, created_at, ordinal, message_json, item_type, last_event_sequence)
		 VALUES (?, 'th1', ?, ?, ?, ?, ?, ?, NULL, 0)`,
		id, turn, author, status, createdAt, ordinal, messageJSON); err != nil {
		t.Fatalf("insert message %s: %v", id, err)
	}
}

func TestMessageDeleteAgentRoundTrip(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	// No channel store: the capability stays unannounced.
	if attached := router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore}); len(attached) != 0 {
		t.Fatalf("attached %v, want none without a channel store", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, cap := range router.Capabilities() {
		if cap == MessageDeleteCapability {
			t.Fatal("message-delete-v1 announced without the channel producer")
		}
	}

	deleted := router.Dispatch(ctx, "POST", MessageDeleteAgentRoute,
		json.RawMessage(`{"agentId":"a1","messageId":"m2"}`))
	if deleted.Status != 200 {
		t.Fatalf("delete m2: status %d body %v, want 200", deleted.Status, deleted.Body)
	}
	row, err := sqlStore.MessageRow(ctx, "th1", "m2")
	if err != nil || row != nil {
		t.Fatalf("MessageRow m2 after delete: %v %v, want gone", row, err)
	}
	rows, err := sqlStore.ListMessages(ctx, "th1", nil, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListMessages after delete: %d rows err=%v, want 2", len(rows), err)
	}
	// The thread revision bumped (fixture starts at 3).
	revision, _, err := sqlStore.ThreadMeta(ctx, "a1", "th1")
	if err != nil || revision != 4 {
		t.Fatalf("ThreadMeta revision %d err=%v, want 4", revision, err)
	}

	// Unknown message and unknown agent are honest errors.
	unknown := router.Dispatch(ctx, "POST", MessageDeleteAgentRoute,
		json.RawMessage(`{"agentId":"a1","messageId":"nope"}`))
	if unknown.Status != 404 || convErrCode(t, unknown) != "not_found" {
		t.Fatalf("delete unknown: status %d body %v, want 404 not_found", unknown.Status, unknown.Body)
	}
	noAgent := router.Dispatch(ctx, "POST", MessageDeleteAgentRoute,
		json.RawMessage(`{"agentId":"nope","messageId":"m1"}`))
	if noAgent.Status != 404 || convErrCode(t, noAgent) != "agent_not_found" {
		t.Fatalf("delete unknown agent: status %d body %v, want 404 agent_not_found", noAgent.Status, noAgent.Body)
	}
	// An over-long identifier is a 400, not a lookup.
	tooLong := router.Dispatch(ctx, "POST", MessageDeleteAgentRoute,
		json.RawMessage(`{"agentId":"a1","messageId":"`+strings.Repeat("x", 129)+`"}`))
	if tooLong.Status != 400 {
		t.Fatalf("delete long id: status %d body %v, want 400", tooLong.Status, tooLong.Body)
	}
}

func TestMessageDeleteTaskScoped(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	router := NewRouter(sqlStore, "test")
	router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore})

	deleted := router.Dispatch(ctx, "POST", MessageDeleteTaskRoute,
		json.RawMessage(`{"agentId":"a1","taskId":"th1","messageId":"m3"}`))
	if deleted.Status != 200 {
		t.Fatalf("delete-task m3: status %d body %v, want 200", deleted.Status, deleted.Body)
	}
	if row, _ := sqlStore.MessageRow(ctx, "th1", "m3"); row != nil {
		t.Fatal("delete-task: m3 still exists")
	}
	unknownTask := router.Dispatch(ctx, "POST", MessageDeleteTaskRoute,
		json.RawMessage(`{"agentId":"a1","taskId":"nope","messageId":"m1"}`))
	if unknownTask.Status != 404 {
		t.Fatalf("delete-task unknown task: status %d body %v, want 404", unknownTask.Status, unknownTask.Body)
	}
}

func TestMessageDeletePermissionsAndBusy(t *testing.T) {
	ctx := context.Background()
	memberY := PeerContext{SessionID: "s1", MemberID: "member-y", Role: RoleMember}
	memberX := PeerContext{SessionID: "s2", MemberID: "member-x", Role: RoleMember}
	admin := PeerContext{SessionID: "s3", MemberID: "member-z", Role: RoleAdmin}
	userMsg := func(id, senderID string) string {
		return `{"id":"` + id + `","author":"user","text":"mine","senderMember":{"id":"` + senderID + `"}}`
	}

	t.Run("own message deletes, other's is forbidden", func(t *testing.T) {
		sqlStore, db := sqlStoreFixture(t)
		insertConvMessage(t, db, "mx", "user", "completed", "", userMsg("mx", "member-x"), "2026-12-08T00:04:00Z", 4)
		router := NewRouter(sqlStore, "test")
		router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore})

		forbidden := router.DispatchPeer(ctx, "POST", MessageDeleteAgentRoute, memberY,
			json.RawMessage(`{"agentId":"a1","messageId":"mx"}`))
		if forbidden.Status != 403 || convErrCode(t, forbidden) != "forbidden" {
			t.Fatalf("delete other's: status %d body %v, want 403 forbidden", forbidden.Status, forbidden.Body)
		}
		own := router.DispatchPeer(ctx, "POST", MessageDeleteAgentRoute, memberX,
			json.RawMessage(`{"agentId":"a1","messageId":"mx"}`))
		if own.Status != 200 {
			t.Fatalf("delete own: status %d body %v, want 200", own.Status, own.Body)
		}
	})

	t.Run("admin deletes any", func(t *testing.T) {
		sqlStore, db := sqlStoreFixture(t)
		insertConvMessage(t, db, "mx", "user", "completed", "", userMsg("mx", "member-x"), "2026-12-08T00:04:00Z", 4)
		router := NewRouter(sqlStore, "test")
		router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore})

		byAdmin := router.DispatchPeer(ctx, "POST", MessageDeleteAgentRoute, admin,
			json.RawMessage(`{"agentId":"a1","messageId":"mx"}`))
		if byAdmin.Status != 200 {
			t.Fatalf("admin delete: status %d body %v, want 200", byAdmin.Status, byAdmin.Body)
		}
	})

	t.Run("assistant message needs delete-any", func(t *testing.T) {
		sqlStore, _ := sqlStoreFixture(t)
		router := NewRouter(sqlStore, "test")
		router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore})

		byMember := router.DispatchPeer(ctx, "POST", MessageDeleteAgentRoute, memberY,
			json.RawMessage(`{"agentId":"a1","messageId":"m2"}`))
		if byMember.Status != 403 {
			t.Fatalf("member delete assistant: status %d body %v, want 403", byMember.Status, byMember.Body)
		}
	})

	t.Run("streaming and active-turn messages are busy", func(t *testing.T) {
		sqlStore, db := sqlStoreFixture(t)
		insertConvMessage(t, db, "ms", "assistant", "streaming", "", `{"id":"ms","author":"assistant","text":"wip"}`, "2026-12-08T00:04:00Z", 4)
		insertConvMessage(t, db, "mt", "user", "completed", "turn-live", userMsg("mt", "member-x"), "2026-12-08T00:05:00Z", 5)
		if _, err := db.Exec(ctx, "UPDATE projection_threads SET active_turn_id = 'turn-live' WHERE thread_id = 'th1'"); err != nil {
			t.Fatalf("set active turn: %v", err)
		}
		router := NewRouter(sqlStore, "test")
		router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore})

		for _, id := range []string{"ms", "mt"} {
			busy := router.Dispatch(ctx, "POST", MessageDeleteAgentRoute,
				json.RawMessage(`{"agentId":"a1","messageId":"`+id+`"}`))
			if busy.Status != 409 || convErrCode(t, busy) != "busy" {
				t.Fatalf("delete busy %s: status %d body %v, want 409 busy", id, busy.Status, busy.Body)
			}
		}
	})
}

func TestMessageDeleteChannelRoundTrip(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	channels := NewChannelStore(db, channelAgentExists)
	var changed []string
	var changedRev int64
	router := NewRouter(sqlStore, "test")
	attached := router.WithMessageDelete(MessageDeleteDeps{
		Store:    sqlStore,
		Channels: channels,
		OnChannelChanged: func(channelID string, revision int64) {
			changed = append(changed, channelID)
			changedRev = revision
		},
	})
	if len(attached) != 1 || attached[0] != MessageDeleteCapability {
		t.Fatalf("attached %v, want [message-delete-v1] with a channel store", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	if _, err := channels.Save(ctx, "c1", ChannelDraftInput{
		Name: "Ops", Title: "Operations", Instructions: "Be brief.",
		Members: []ChannelMember{{AgentID: "a1"}}, LeadAgentID: strPtr("a1"),
	}, false); err != nil {
		t.Fatalf("save channel: %v", err)
	}
	insertChannelMessage := func(id, authorID string, sequence int64) {
		t.Helper()
		raw := `{"id":"` + id + `","channelId":"c1","sequence":` + strconv.FormatInt(sequence, 10) +
			`,"author":{"kind":"member","id":"` + authorID + `"},"taskId":null,` +
			`"message":{"id":"` + id + `","author":"user","text":"hello","createdAt":"2026-12-08T00:00:00Z","status":"completed"}}`
		if _, err := db.Exec(ctx,
			"INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES ('c1', ?, ?, ?)",
			id, sequence, raw); err != nil {
			t.Fatalf("insert channel message %s: %v", id, err)
		}
	}
	insertChannelMessage("cm1", "member-x", 1)
	insertChannelMessage("cm2", "member-x", 2)

	memberY := PeerContext{SessionID: "s1", MemberID: "member-y", Role: RoleMember}
	forbidden := router.DispatchPeer(ctx, "POST", MessageDeleteChannelRoute, memberY,
		json.RawMessage(`{"channelId":"c1","messageId":"cm1"}`))
	if forbidden.Status != 403 {
		t.Fatalf("channel delete other's: status %d body %v, want 403", forbidden.Status, forbidden.Body)
	}

	deleted := router.Dispatch(ctx, "POST", MessageDeleteChannelRoute,
		json.RawMessage(`{"channelId":"c1","messageId":"cm1"}`))
	if deleted.Status != 200 {
		t.Fatalf("channel delete: status %d body %v, want 200", deleted.Status, deleted.Body)
	}
	if len(changed) != 1 || changed[0] != "c1" || changedRev != 2 {
		t.Fatalf("OnChannelChanged = %v rev %d, want [c1] rev 2", changed, changedRev)
	}
	entry, err := channels.Message(ctx, "c1", "cm1")
	if err != nil || entry != nil {
		t.Fatalf("Message after tombstone: %v %v, want gone", entry, err)
	}
	rows, err := db.Query(ctx, "SELECT message_json FROM projection_channel_messages WHERE channel_id = 'c1' AND message_id = 'cm1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("tombstone row: %v %v, want 1 row", len(rows), err)
	}
	var tombstone struct {
		Deleted bool `json:"deleted"`
		Message struct {
			Text   string `json:"text"`
			Status string `json:"status"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &tombstone); err != nil {
		t.Fatalf("decode tombstone: %v", err)
	}
	if !tombstone.Deleted || tombstone.Message.Text != "" || tombstone.Message.Status != "completed" {
		t.Fatalf("tombstone %+v, want deleted/empty/completed", tombstone)
	}
	// Deleting again is not-found (the tombstone is no longer shown).
	again := router.Dispatch(ctx, "POST", MessageDeleteChannelRoute,
		json.RawMessage(`{"channelId":"c1","messageId":"cm1"}`))
	if again.Status != 404 {
		t.Fatalf("re-delete tombstone: status %d body %v, want 404", again.Status, again.Body)
	}
	noChannel := router.Dispatch(ctx, "POST", MessageDeleteChannelRoute,
		json.RawMessage(`{"channelId":"nope","messageId":"cm2"}`))
	if noChannel.Status != 404 || convErrCode(t, noChannel) != "not_found" {
		t.Fatalf("delete in unknown channel: status %d body %v, want 404 not_found", noChannel.Status, noChannel.Body)
	}
}

func TestMessageDeleteChannelBusyTask(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	channels := NewChannelStore(db, channelAgentExists)
	router := NewRouter(sqlStore, "test")
	router.WithMessageDelete(MessageDeleteDeps{Store: sqlStore, Channels: channels})
	if _, err := channels.Save(ctx, "c1", ChannelDraftInput{
		Name: "Ops", Title: "Operations", Members: []ChannelMember{{AgentID: "a1"}},
	}, false); err != nil {
		t.Fatalf("save channel: %v", err)
	}
	raw := `{"id":"cm1","channelId":"c1","sequence":1,"author":{"kind":"member","id":"member-x"},"taskId":"task1","message":{"id":"cm1","author":"user","text":"hello","createdAt":"2026-12-08T00:00:00Z","status":"completed"}}`
	if _, err := db.Exec(ctx,
		"INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES ('c1', 'cm1', 1, ?)", raw); err != nil {
		t.Fatalf("insert channel message: %v", err)
	}
	if _, err := db.Exec(ctx,
		"INSERT INTO projection_channel_tasks (task_id, channel_id, task_json) VALUES ('task1', 'c1', ?)",
		`{"id":"task1","state":"running","requestMessageId":"other"}`); err != nil {
		t.Fatalf("insert channel task: %v", err)
	}
	busy := router.Dispatch(ctx, "POST", MessageDeleteChannelRoute,
		json.RawMessage(`{"channelId":"c1","messageId":"cm1"}`))
	if busy.Status != 409 || convErrCode(t, busy) != "busy" {
		t.Fatalf("channel delete busy: status %d body %v, want 409 busy", busy.Status, busy.Body)
	}
}

func strPtr(s string) *string { return &s }
