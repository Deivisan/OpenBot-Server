package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// channelAgents is the roster the hermetic checker knows: a1 and a2
// exist, every other id is unknown.
func channelAgentExists(ctx context.Context, id string) (bool, error) {
	return id == "a1" || id == "a2", nil
}

// openChannelRouter builds a router with the channels surface
// attached over a real temp SQLite database.
func openChannelRouter(t *testing.T, deps ChannelsDeps) (*Router, *ChannelStore, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if deps.Store == nil {
		deps.Store = NewChannelStore(db, channelAgentExists)
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithChannels(deps)
	return router, deps.Store, db
}

func channelBody(t *testing.T, result Result) map[string]any {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return body
}

func saveChannel(t *testing.T, router *Router, channelID, draft string) Result {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", ChannelCommandRoute, json.RawMessage(
		`{"type":"save","operationId":"op-save-`+channelID+`","channelId":"`+channelID+`","draft":`+draft+`}`))
	if result.Status != 200 {
		t.Fatalf("save %s: status %d body %v, want 200", channelID, result.Status, result.Body)
	}
	return result
}

const channelDraftBasic = `{"name":"Ops","title":"Operations","instructions":"Be brief.","members":[{"agentId":"a1"},{"agentId":"a2"}],"leadAgentId":"a1"}`

func TestChannelsCRUDRoundTrip(t *testing.T) {
	ctx := context.Background()
	var changed []string
	router, _, _ := openChannelRouter(t, ChannelsDeps{
		OnChanged: func(channelID string, revision int64) { changed = append(changed, channelID) },
	})

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range []string{
		ChannelIsolationCapability, ChannelBrowserCapability, ChannelDeleteCapability,
		ChannelCompactAvailabilityCapability, ChannelPageTasksCapability,
	} {
		found := false
		for _, cap := range router.Capabilities() {
			if cap == name {
				found = true
			}
		}
		if !found {
			t.Errorf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
	for _, cap := range router.Capabilities() {
		if cap == ChannelChatsCapability {
			t.Errorf("capabilities %v: channel-chats-v1 announced without a send producer", router.Capabilities())
		}
	}

	created := saveChannel(t, router, "c1", channelDraftBasic)
	body := channelBody(t, created)
	if body["id"] != "c1" || body["name"] != "Ops" || body["archived"] != false {
		t.Fatalf("create: body %v, want the saved channel", body)
	}
	if body["revision"] != float64(1) {
		t.Fatalf("create: revision %v, want 1 (Bun commit increments the fresh 0)", body["revision"])
	}

	listed := router.Dispatch(ctx, "GET", ChannelListRoute, nil)
	if listed.Status != 200 {
		t.Fatalf("list: status %d body %v, want 200", listed.Status, listed.Body)
	}
	rawList, err := json.Marshal(listed.Body)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	var summaries []map[string]any
	if err := json.Unmarshal(rawList, &summaries); err != nil || len(summaries) != 1 {
		t.Fatalf("list: %s, want 1 summary", rawList)
	}
	summary := summaries[0]
	if summary["unreadCount"] != float64(0) || summary["activeTasks"] != float64(0) ||
		summary["openTasks"] != float64(0) || summary["lastMessage"] != nil {
		t.Fatalf("list summary: %v, want zero counts and null preview", summary)
	}
	if threads, ok := summary["threads"].([]any); !ok || len(threads) != 0 {
		t.Fatalf("list summary threads: %v, want []", summary["threads"])
	}

	read := router.Dispatch(ctx, "POST", ChannelReadRoute, json.RawMessage(`{"channelId":"c1"}`))
	if read.Status != 200 {
		t.Fatalf("read: status %d body %v, want 200", read.Status, read.Body)
	}
	page := channelBody(t, read)
	if page["throughSequence"] != float64(0) || page["olderCursor"] != nil {
		t.Fatalf("read page: %v, want throughSequence 0 and null cursor", page)
	}
	if messages, ok := page["messages"].([]any); !ok || len(messages) != 0 {
		t.Fatalf("read messages: %v, want []", page["messages"])
	}
	if tasks, ok := page["tasks"].([]any); !ok || len(tasks) != 0 {
		t.Fatalf("read tasks: %v, want []", page["tasks"])
	}

	// Update through save: revision increments, fields replace.
	updated := saveChannel(t, router, "c1",
		`{"name":"Ops renamed","title":"Operations","instructions":"Be brief.","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)
	updatedBody := channelBody(t, updated)
	if updatedBody["name"] != "Ops renamed" || updatedBody["revision"] != float64(2) {
		t.Fatalf("update: %v, want renamed at revision 2", updatedBody)
	}

	archive := router.Dispatch(ctx, "POST", ChannelCommandRoute,
		json.RawMessage(`{"type":"archive","operationId":"op-archive","channelId":"c1"}`))
	if archive.Status != 200 || channelBody(t, archive)["archived"] != true {
		t.Fatalf("archive: status %d body %v, want archived channel", archive.Status, archive.Body)
	}
	restore := router.Dispatch(ctx, "POST", ChannelCommandRoute,
		json.RawMessage(`{"type":"restore","operationId":"op-restore","channelId":"c1"}`))
	if restore.Status != 200 || channelBody(t, restore)["archived"] != false {
		t.Fatalf("restore: status %d body %v, want unarchived channel", restore.Status, restore.Body)
	}

	removed := router.Dispatch(ctx, "POST", ChannelDeleteRoute, json.RawMessage(`{"channelId":"c1"}`))
	if removed.Status != 204 {
		t.Fatalf("delete: status %d body %v, want 204", removed.Status, removed.Body)
	}
	gone := router.Dispatch(ctx, "POST", ChannelReadRoute, json.RawMessage(`{"channelId":"c1"}`))
	if gone.Status != 404 || errorCode(t, gone) != "not_found" {
		t.Fatalf("read after delete: status %d code %s, want 404 not_found", gone.Status, errorCode(t, gone))
	}
	if len(changed) < 4 {
		t.Fatalf("onChanged fired %d times (%v), want at least save/update/archive/restore/delete", len(changed), changed)
	}
}

func TestChannelsSaveUpdateFlagRequiresExisting(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})

	result := router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(
		`{"type":"save","update":true,"operationId":"op-x","channelId":"missing","draft":`+channelDraftBasic+`}`))
	if result.Status != 404 || errorCode(t, result) != "not_found" {
		t.Fatalf("save update on missing: status %d code %s, want 404 not_found", result.Status, errorCode(t, result))
	}
}

func TestChannelsUnknownChannelHonestErrors(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"read", "POST", ChannelReadRoute, `{"channelId":"ghost"}`},
		{"delete", "POST", ChannelDeleteRoute, `{"channelId":"ghost"}`},
		{"compact availability", "POST", ChannelCompactRoute, `{"channelId":"ghost"}`},
		{"archive", "POST", ChannelCommandRoute, `{"type":"archive","operationId":"op-a","channelId":"ghost"}`},
		{"restore", "POST", ChannelCommandRoute, `{"type":"restore","operationId":"op-r","channelId":"ghost"}`},
		{"mark read", "POST", ChannelCommandRoute, `{"type":"read","operationId":"op-m","channelId":"ghost","throughSequence":0}`},
	} {
		result := router.Dispatch(ctx, tc.method, tc.path, json.RawMessage(tc.body))
		if result.Status != 404 || errorCode(t, result) != "not_found" {
			t.Errorf("%s unknown channel: got status %d code %s, want 404 not_found", tc.name, result.Status, errorCode(t, result))
		}
	}

	// The compact probe answers honestly for a known channel: no
	// compaction producer in this host.
	saveChannel(t, router, "c1", channelDraftBasic)
	probe := router.Dispatch(ctx, "POST", ChannelCompactRoute, json.RawMessage(`{"channelId":"c1"}`))
	if probe.Status != 200 || channelBody(t, probe)["available"] != false {
		t.Fatalf("compact availability: status %d body %v, want {available:false}", probe.Status, probe.Body)
	}
}

func TestChannelsValidation(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})

	astralName := strings.Repeat("😀", 41)         // 82 UTF-16 units > 80
	longInstructions := strings.Repeat("😀", 1001) // 2002 UTF-16 units > 2000
	for _, tc := range []struct {
		name   string
		draft  string
		status int
		code   string
	}{
		{"blank name", `{"name":"  ","title":"t","instructions":"i","members":[],"leadAgentId":null}`, 400, "invalid_request"},
		{"name over 80 units", `{"name":"` + astralName + `","title":"t","instructions":"i","members":[],"leadAgentId":null}`, 400, "invalid_request"},
		{"instructions over 2000 units", `{"name":"n","title":"t","instructions":"` + longInstructions + `","members":[],"leadAgentId":null}`, 400, "invalid_request"},
		{"duplicate members", `{"name":"n","title":"t","instructions":"i","members":[{"agentId":"a1"},{"agentId":"a1"}],"leadAgentId":"a1"}`, 400, "invalid_request"},
		{"lead outside members", `{"name":"n","title":"t","instructions":"i","members":[{"agentId":"a1"}],"leadAgentId":"a2"}`, 400, "invalid_request"},
		{"unknown member agent", `{"name":"n","title":"t","instructions":"i","members":[{"agentId":"ghost"}],"leadAgentId":"ghost"}`, 400, "invalid_request"},
		{"bad browser kind", `{"name":"n","title":"t","instructions":"i","members":[],"leadAgentId":null,"browser":{"kind":"somebody"}}`, 400, "invalid_request"},
		{"bad browser member shape", `{"name":"n","title":"t","instructions":"i","members":[],"leadAgentId":null,"browser":{"kind":"member"}}`, 400, "invalid_request"},
		{"bad icon name", `{"name":"n","title":"t","instructions":"i","members":[],"leadAgentId":null,"icon":{"name":"HasCaps","hue":10}}`, 400, "invalid_request"},
		{"bad icon hue", `{"name":"n","title":"t","instructions":"i","members":[],"leadAgentId":null,"icon":{"name":"ok-name","hue":360}}`, 400, "invalid_request"},
		{"non-boolean isolated", `{"name":"n","title":"t","instructions":"i","members":[],"leadAgentId":null,"isolated":"yes"}`, 400, "invalid_request"},
		{"missing draft title", `{"name":"n","instructions":"i","members":[],"leadAgentId":null}`, 400, "invalid_request"},
	} {
		result := router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(
			`{"type":"save","operationId":"op-v","channelId":"cv","draft":`+tc.draft+`}`))
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}

	// Exactly-at-limit astral values pass: 40 emoji = 80 units,
	// 1000 emoji = 2000 units.
	okName := strings.Repeat("😀", 40)
	okInstructions := strings.Repeat("😀", 1000)
	result := router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(
		`{"type":"save","operationId":"op-ok","channelId":"cv","draft":{"name":"`+okName+`","title":"t","instructions":"`+okInstructions+`","members":[],"leadAgentId":null}}`))
	if result.Status != 200 {
		t.Fatalf("at-limit astral save: status %d body %v, want 200", result.Status, result.Body)
	}

	// Legacy purpose draft: instructions fall back to purpose.
	legacy := router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(
		`{"type":"save","operationId":"op-legacy","channelId":"clegacy","draft":{"name":"Old","purpose":"legacy purpose","members":[],"leadAgentId":null}}`))
	if legacy.Status != 200 {
		t.Fatalf("legacy purpose save: status %d body %v, want 200", legacy.Status, legacy.Body)
	}
	if got := channelBody(t, legacy)["instructions"]; got != "legacy purpose" {
		t.Fatalf("legacy purpose: instructions %v, want legacy purpose", got)
	}
}

func TestChannelsIsolationBrowserIconRoundTrip(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})

	saveChannel(t, router, "c1", `{"name":"Ops","title":"t","instructions":"i","members":[{"agentId":"a1"}],`+
		`"leadAgentId":"a1","isolated":true,"browser":{"kind":"member","agentId":"a1"},`+
		`"icon":{"name":"shield","hue":210}}`)

	read := router.Dispatch(ctx, "POST", ChannelReadRoute, json.RawMessage(`{"channelId":"c1"}`))
	page := channelBody(t, read)
	channel, ok := page["channel"].(map[string]any)
	if !ok {
		t.Fatalf("read channel: %v, want object", page["channel"])
	}
	if channel["isolated"] != true {
		t.Fatalf("isolated: %v, want true", channel["isolated"])
	}
	browser, ok := channel["browser"].(map[string]any)
	if !ok || browser["kind"] != "member" || browser["agentId"] != "a1" {
		t.Fatalf("browser: %v, want member a1", channel["browser"])
	}
	icon, ok := channel["icon"].(map[string]any)
	if !ok || icon["name"] != "shield" || icon["hue"] != float64(210) {
		t.Fatalf("icon: %v, want shield@210", channel["icon"])
	}

	// A save without the side fields keeps the stored values (Bun
	// spread semantics); an explicit null icon clears the icon.
	saveChannel(t, router, "c1", `{"name":"Ops","title":"t","instructions":"i2","members":[{"agentId":"a1"},{"agentId":"a2"}],"leadAgentId":"a1"}`)
	again := channelBody(t, router.Dispatch(ctx, "POST", ChannelReadRoute, json.RawMessage(`{"channelId":"c1"}`)))
	kept := again["channel"].(map[string]any)
	if kept["isolated"] != true {
		t.Fatalf("isolated after plain save: %v, want kept true", kept["isolated"])
	}
	saveChannel(t, router, "c1", `{"name":"Ops","title":"t","instructions":"i3","members":[{"agentId":"a1"}],"leadAgentId":"a1","icon":null,"browser":{"kind":"member","agentId":"a2"}}`)
	cleared := channelBody(t, router.Dispatch(ctx, "POST", ChannelReadRoute, json.RawMessage(`{"channelId":"c1"}`)))
	channel = cleared["channel"].(map[string]any)
	if channel["icon"] != nil {
		t.Fatalf("icon after null save: %v, want nil", channel["icon"])
	}
	// Browser member a2 left the member list: coerced to none.
	browser, _ = channel["browser"].(map[string]any)
	if browser["kind"] != "none" {
		t.Fatalf("browser after member removal: %v, want coerced none", channel["browser"])
	}
}

func TestChannelsDeferredCommandsAreHonest400(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)

	for _, tc := range []struct {
		name string
		body string
		code string
	}{
		{"send", `{"type":"send","operationId":"op-s","channelId":"c1","text":"hello","recipientAgentId":null,"replyToMessageId":null,"attachmentDraftIds":[]}`, "unsupported"},
		{"send empty text", `{"type":"send","operationId":"op-s2","channelId":"c1","text":"  ","recipientAgentId":null,"replyToMessageId":null,"attachmentDraftIds":[]}`, "invalid_request"},
		{"cancel", `{"type":"cancel","operationId":"op-c","channelId":"c1","taskId":"t1","recipientAgentId":null}`, "unsupported"},
		{"stop", `{"type":"stop","operationId":"op-st","channelId":"c1","taskId":"t1","recipientAgentId":null}`, "unsupported"},
		{"unknown type", `{"type":"explode","operationId":"op-e","channelId":"c1"}`, "invalid_request"},
	} {
		result := router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(tc.body))
		if result.Status != 400 || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s, want 400 %s", tc.name, result.Status, errorCode(t, result), tc.code)
		}
	}
}

func TestChannelsDeleteRequiresAdminForRemotePeers(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	result := router.DispatchPeer(ctx, "POST", ChannelDeleteRoute, member, json.RawMessage(`{"channelId":"c1"}`))
	if result.Status != 403 || errorCode(t, result) != "admin_required" {
		t.Fatalf("member delete: status %d code %s, want 403 admin_required", result.Status, errorCode(t, result))
	}

	// Archive from a plain member is refused in-handler too.
	archive := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, member,
		json.RawMessage(`{"type":"archive","operationId":"op-am","channelId":"c1"}`))
	if archive.Status != 403 {
		t.Fatalf("member archive: status %d, want 403", archive.Status)
	}

	admin := PeerContext{SessionID: "s2", MemberID: "m2", Role: RoleOwner}
	removed := router.DispatchPeer(ctx, "POST", ChannelDeleteRoute, admin, json.RawMessage(`{"channelId":"c1"}`))
	if removed.Status != 204 {
		t.Fatalf("admin delete: status %d body %v, want 204", removed.Status, removed.Body)
	}
}

func TestChannelsHiddenAgentVisibility(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	router := NewRouter(newFakeStore(), "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	router.WithChannels(ChannelsDeps{Store: NewChannelStore(db, channelAgentExists)})

	// c1 has only the hidden member a1; c2 also has a2.
	saveChannel(t, router, "c1", `{"name":"Hidden","title":"t","instructions":"i","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)
	saveChannel(t, router, "c2", `{"name":"Shown","title":"t","instructions":"i","members":[{"agentId":"a1"},{"agentId":"a2"}],"leadAgentId":"a2"}`)

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	listed := router.DispatchPeer(ctx, "GET", ChannelListRoute, member, nil)
	rawList, err := json.Marshal(listed.Body)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	var summaries []map[string]any
	if err := json.Unmarshal(rawList, &summaries); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(summaries) != 1 || summaries[0]["id"] != "c2" {
		t.Fatalf("member list: %v, want only c2", summaries)
	}
	read := router.DispatchPeer(ctx, "POST", ChannelReadRoute, member, json.RawMessage(`{"channelId":"c1"}`))
	if read.Status != 404 {
		t.Fatalf("member read of all-hidden channel: status %d, want 404", read.Status)
	}

	// An admin peer sees every channel.
	admin := PeerContext{SessionID: "s2", MemberID: "m2", Role: RoleAdmin}
	adminList := router.DispatchPeer(ctx, "GET", ChannelListRoute, admin, nil)
	rawAdmin, _ := json.Marshal(adminList.Body)
	var adminSummaries []map[string]any
	if err := json.Unmarshal(rawAdmin, &adminSummaries); err != nil || len(adminSummaries) != 2 {
		t.Fatalf("admin list: %s, want 2 summaries", rawAdmin)
	}
}

// TestChannelsReadPageStoredRows seeds Bun-shaped projection rows
// directly and proves the read page passes them through, the
// page-tasks filter applies only when the peer claims the
// capability, and the mark-read command moves the unread count.
func TestChannelsReadPageStoredRows(t *testing.T) {
	ctx := context.Background()
	router, channelStore, db := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)
	if err := channelStore.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES (?, ?, ?, ?)`,
			[]any{"c1", "m1", 1, `{"id":"m1","channelId":"c1","sequence":1,"author":{"kind":"member","id":"m1","name":"Owner"},"taskId":null,"superseded":false,"message":{"id":"m1","text":"hello team","createdAt":"2026-12-09T00:00:00.000Z","author":"user","status":"completed"}}`}},
		{`INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES (?, ?, ?, ?)`,
			[]any{"c1", "m2", 2, `{"id":"m2","channelId":"c1","sequence":2,"author":{"kind":"agent","id":"a1","name":"Agent One"},"taskId":"t2","superseded":false,"message":{"id":"m2","text":"on it","createdAt":"2026-12-09T00:01:00.000Z","author":"assistant","status":"completed"}}`}},
		{`INSERT INTO projection_channel_tasks (task_id, channel_id, task_json) VALUES (?, ?, ?)`,
			[]any{"t1", "c1", `{"id":"t1","rootTaskId":"t1","requestMessageId":"m1","state":"completed","ownerAgentId":"a1"}`}},
		{`INSERT INTO projection_channel_tasks (task_id, channel_id, task_json) VALUES (?, ?, ?)`,
			[]any{"t2", "c1", `{"id":"t2","rootTaskId":"t2","requestMessageId":"m2","state":"queued","ownerAgentId":"a1"}`}},
		{`INSERT INTO projection_channel_tasks (task_id, channel_id, task_json) VALUES (?, ?, ?)`,
			[]any{"t3", "c1", `{"id":"t3","rootTaskId":"t3","requestMessageId":"gone","state":"completed","ownerAgentId":"a2"}`}},
	}
	for _, stmt := range seed {
		if _, err := db.Exec(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatalf("seed %q: %v", stmt.query, err)
		}
	}

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	page := channelBody(t, router.DispatchPeer(ctx, "POST", ChannelReadRoute, member, json.RawMessage(`{"channelId":"c1"}`)))
	if page["throughSequence"] != float64(2) {
		t.Fatalf("throughSequence: %v, want 2", page["throughSequence"])
	}
	if messages, ok := page["messages"].([]any); !ok || len(messages) != 2 {
		t.Fatalf("messages: %v, want 2 rows", page["messages"])
	}
	if tasks, ok := page["tasks"].([]any); !ok || len(tasks) != 3 {
		t.Fatalf("tasks without capability: %v, want all 3 stored rows", page["tasks"])
	}

	// Unread: only m2 (a1's message after the cursor) counts for m1;
	// the member's own m1 is excluded.
	listed := router.DispatchPeer(ctx, "GET", ChannelListRoute, member, nil)
	rawList, err := json.Marshal(listed.Body)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	var summaries []map[string]any
	if err := json.Unmarshal(rawList, &summaries); err != nil || len(summaries) != 1 {
		t.Fatalf("list: %s, want 1 summary", rawList)
	}
	if summaries[0]["unreadCount"] != float64(1) {
		t.Fatalf("unreadCount: %v, want 1", summaries[0]["unreadCount"])
	}
	preview, ok := summaries[0]["lastMessage"].(map[string]any)
	if !ok || preview["text"] != "on it" {
		t.Fatalf("lastMessage preview: %v, want text 'on it'", summaries[0]["lastMessage"])
	}
	author, ok := preview["author"].(map[string]any)
	if !ok || author["kind"] != "agent" || author["id"] != "a1" {
		t.Fatalf("preview author: %v, want agent a1", preview["author"])
	}

	// Page-tasks: t1 stays (linked to shown m1), t2 stays (open
	// run), t3 drops (completed and unlinked).
	claiming := PeerContext{SessionID: "s3", MemberID: "m1", Role: RoleMember, Capabilities: []string{ChannelPageTasksCapability}}
	filtered := channelBody(t, router.DispatchPeer(ctx, "POST", ChannelReadRoute, claiming, json.RawMessage(`{"channelId":"c1"}`)))
	if tasks, ok := filtered["tasks"].([]any); !ok || len(tasks) != 2 {
		t.Fatalf("page-tasks tasks: %v, want 2 (t1 linked, t2 open; t3 completed+unlinked drops)", filtered["tasks"])
	}

	// Mark-read command moves the cursor; unread drops to zero.
	marked := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, member,
		json.RawMessage(`{"type":"read","operationId":"op-mark","channelId":"c1","throughSequence":2}`))
	if marked.Status != 200 {
		t.Fatalf("mark read: status %d body %v, want 200", marked.Status, marked.Body)
	}
	after := router.DispatchPeer(ctx, "GET", ChannelListRoute, member, nil)
	rawAfter, err := json.Marshal(after.Body)
	if err != nil {
		t.Fatalf("marshal list after mark: %v", err)
	}
	var afterSummaries []map[string]any
	if err := json.Unmarshal(rawAfter, &afterSummaries); err != nil || len(afterSummaries) != 1 {
		t.Fatalf("list after mark: %s, want 1 summary", rawAfter)
	}
	if afterSummaries[0]["unreadCount"] != float64(0) {
		t.Fatalf("unreadCount after mark: %v, want 0", afterSummaries[0]["unreadCount"])
	}
}

func TestChannelsUnattachedIs404(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, tc := range []struct {
		method string
		path   string
	}{
		{"GET", ChannelListRoute},
		{"POST", ChannelReadRoute},
		{"POST", ChannelCommandRoute},
		{"POST", ChannelDeleteRoute},
		{"POST", ChannelCompactRoute},
	} {
		result := router.Dispatch(ctx, tc.method, tc.path, json.RawMessage(`{"channelId":"c1"}`))
		if result.Status != 404 {
			t.Errorf("%s %s unattached: got status %d, want 404 route not found", tc.method, tc.path, result.Status)
		}
	}
	for _, cap := range router.Capabilities() {
		switch cap {
		case ChannelIsolationCapability, ChannelBrowserCapability, ChannelDeleteCapability,
			ChannelCompactAvailabilityCapability, ChannelPageTasksCapability, ChannelChatsCapability:
			t.Errorf("capabilities %v: %s announced before attach", router.Capabilities(), cap)
		}
	}
}
