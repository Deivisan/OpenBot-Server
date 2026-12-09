package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// chanExtPeer builds a peer context claiming exactly caps.
func chanExtPeer(caps ...string) PeerContext {
	// Non-nil even with no caps: nil means the local socket (every
	// gate passes); a remote peer that claimed nothing is an empty
	// slice and must read the base shapes.
	return PeerContext{MemberID: "m1", Capabilities: append([]string{}, caps...)}
}

func chanExtSeedTask(t *testing.T, s *ChannelStore, channelID, id, owner, state string, deps []string) {
	t.Helper()
	ownerPtr := &owner
	if owner == "" {
		ownerPtr = nil
	}
	err := s.UpdateChannelTasks(context.Background(), channelID, []ChannelTask{{
		ID: id, ChannelID: channelID, RootTaskID: id, OwnerAgentID: ownerPtr,
		RequestMessageID: "req-" + id, Instruction: "do " + id,
		Dependencies: deps, State: state,
	}})
	if err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
}

func chanExtSeedAssignment(t *testing.T, db *store.DB, channelID, assignmentID, taskID, agentID, state string, awaited []string) {
	t.Helper()
	row := map[string]any{
		"id": assignmentID, "channelId": channelID, "taskId": taskID,
		"agentId": agentID, "taskRevision": 1, "requestMessageId": nil,
		"resources": []string{}, "deliveryId": nil, "turnId": nil,
		"state": state, "throughSequence": 0, "summaryVersion": 0,
		"awaitedTaskIds": awaited, "pendingRevision": nil, "pendingOutcome": nil,
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal assignment: %v", err)
	}
	_, err = db.Exec(context.Background(), `
		INSERT INTO projection_channel_assignments
			(assignment_id, channel_id, task_id, delivery_id, assignment_json)
		VALUES (?, ?, ?, NULL, ?)`, assignmentID, channelID, taskID, string(encoded))
	if err != nil {
		t.Fatalf("seed assignment %s: %v", assignmentID, err)
	}
}

func chanExtPageTask(t *testing.T, page map[string]any, id string) map[string]any {
	t.Helper()
	tasks, ok := page["tasks"].([]any)
	if !ok {
		t.Fatalf("page tasks type %T", page["tasks"])
	}
	for _, entry := range tasks {
		task, ok := entry.(map[string]any)
		if ok && task["id"] == id {
			return task
		}
	}
	t.Fatalf("task %s not on page: %v", id, tasks)
	return nil
}

func chanExtWaitFor(t *testing.T, page map[string]any, taskID string) map[string]any {
	t.Helper()
	waits, ok := page["waits"].([]any)
	if !ok {
		return nil
	}
	for _, entry := range waits {
		wait, ok := entry.(map[string]any)
		if ok && wait["taskId"] == taskID {
			return wait
		}
	}
	return nil
}

func TestChanExtAnnouncementGating(t *testing.T) {
	ctx := context.Background()

	// Without WithChannels the handlers do not exist: nothing is
	// announced, but the manifest entries are recorded.
	bare := NewRouter(newFakeStore(), "test")
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	channelStore := NewChannelStore(db, channelAgentExists)
	if attached := bare.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore}); len(attached) != 0 {
		t.Fatalf("bare attach announced %v, want none", attached)
	}
	for _, name := range []string{
		ChannelAttentionCapability, ChannelPictureCapability, ChannelSeenSubtasksCapability,
		ChannelTaskStartsCapability, ChannelTaskWaitsCapability, ChannelTaskWaitsV2Capability,
		QueueHoldCapability, QueueHoldSignInCapability, QueueWelcomeCapability,
	} {
		for _, announced := range bare.Capabilities() {
			if announced == name {
				t.Fatalf("bare router announced %s", name)
			}
		}
	}

	// With the store wired and handlers installed the five
	// producible capabilities announce; the three without a
	// producer (picture binary seam, queue holds, welcome) do not.
	router, _, _ := openChannelRouter(t, ChannelsDeps{})
	attached := router.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore})
	want := []string{
		ChannelAttentionCapability, ChannelSeenSubtasksCapability,
		ChannelTaskStartsCapability, ChannelTaskWaitsCapability, ChannelTaskWaitsV2Capability,
	}
	if len(attached) != len(want) {
		t.Fatalf("attached %v, want %v", attached, want)
	}
	for i, name := range want {
		if attached[i] != name {
			t.Fatalf("attached[%d] = %s, want %s (%v)", i, attached[i], name, attached)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
	for _, name := range []string{ChannelPictureCapability, QueueHoldCapability, QueueHoldSignInCapability, QueueWelcomeCapability} {
		for _, announced := range router.Capabilities() {
			if announced == name {
				t.Fatalf("%s announced without a producer", name)
			}
		}
	}

	// Nil store: manifest only, announces nothing.
	router2, _, _ := openChannelRouter(t, ChannelsDeps{})
	if attached := router2.WithChanExt(newFakeStore(), ChanExtDeps{}); len(attached) != 0 {
		t.Fatalf("nil-store attach announced %v", attached)
	}
	_ = ctx
}

func TestChanExtListAttentionGate(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	router.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore})
	saveChannel(t, router, "c1", channelDraftBasic)
	if _, err := channelStore.EnsureChannelContext(ctx, "c1", "a1", "Ops"); err != nil {
		t.Fatalf("ensure context: %v", err)
	}
	chanExtSeedTask(t, channelStore, "c1", "task-q", "a1", ChannelTaskQueued, nil)
	if _, err := channelStore.AppendChannelMessage(ctx, ChannelMessageRecord{
		ID: "msg-1", ChannelID: "c1",
		Author: ChannelMessageAuthor{Kind: "agent", ID: "a1", Name: "Agent One"},
		Message: ChannelConversationMessage{
			ID: "msg-1", Text: "hello there", Author: "assistant",
			CreatedAt: "2026-01-01T00:00:00.000Z", Status: "completed",
		},
	}); err != nil {
		t.Fatalf("append message: %v", err)
	}

	decodeList := func(result Result) map[string]any {
		t.Helper()
		if result.Status != 200 {
			t.Fatalf("list status %d body %v", result.Status, result.Body)
		}
		raw, err := json.Marshal(result.Body)
		if err != nil {
			t.Fatal(err)
		}
		var summaries []map[string]any
		if err := json.Unmarshal(raw, &summaries); err != nil {
			t.Fatal(err)
		}
		if len(summaries) != 1 {
			t.Fatalf("summaries %v", summaries)
		}
		return summaries[0]
	}

	// Claimed (and local nil-peers): attention fields ride along.
	claimed := decodeList(router.DispatchPeer(ctx, "GET", ChannelListRoute, chanExtPeer(ChannelAttentionCapability), nil))
	if claimed["openTasks"] != float64(1) {
		t.Fatalf("openTasks %v, want 1", claimed["openTasks"])
	}
	threads, ok := claimed["threads"].([]any)
	if !ok || len(threads) != 1 {
		t.Fatalf("threads %v, want one member thread", claimed["threads"])
	}
	preview, ok := claimed["lastMessage"].(map[string]any)
	if !ok {
		t.Fatalf("lastMessage %v", claimed["lastMessage"])
	}
	if author, ok := preview["author"].(map[string]any); !ok || author["kind"] != "agent" || author["id"] != "a1" {
		t.Fatalf("preview author %v", preview["author"])
	}
	if preview["status"] != "completed" {
		t.Fatalf("preview status %v", preview["status"])
	}

	// Unclaimed remote peer: the Bun base summary.
	unclaimed := decodeList(router.DispatchPeer(ctx, "GET", ChannelListRoute, chanExtPeer(), nil))
	for _, key := range []string{"threads", "openTasks"} {
		if _, present := unclaimed[key]; present {
			t.Fatalf("unclaimed list carries %s: %v", key, unclaimed)
		}
	}
	basePreview, ok := unclaimed["lastMessage"].(map[string]any)
	if !ok {
		t.Fatalf("base lastMessage %v", unclaimed["lastMessage"])
	}
	for _, key := range []string{"author", "status"} {
		if _, present := basePreview[key]; present {
			t.Fatalf("unclaimed preview carries %s: %v", key, basePreview)
		}
	}
	if basePreview["authorName"] != "Agent One" || basePreview["text"] != "hello there" {
		t.Fatalf("base preview fields lost: %v", basePreview)
	}
}

func TestChanExtReadSeenWaitsStarts(t *testing.T) {
	ctx := context.Background()
	router, channelStore, db := openChannelRouter(t, ChannelsDeps{})
	router.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore})
	saveChannel(t, router, "c1", channelDraftBasic)

	chanExtSeedTask(t, channelStore, "c1", "task-d", "a1", ChannelTaskCompleted, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-r1", "a1", ChannelTaskRunning, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-r2", "a2", ChannelTaskRunning, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-w", "a1", ChannelTaskWaiting, []string{"task-d"})
	chanExtSeedTask(t, channelStore, "c1", "task-q1", "a1", ChannelTaskQueued, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-q3", "a3", ChannelTaskQueued, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-s", "a2", ChannelTaskQueued, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-q4", "a3", ChannelTaskQueued, []string{"task-r1"})
	chanExtSeedTask(t, channelStore, "c1", "task-p1", "a3", ChannelTaskPaused, nil)
	err := channelStore.UpdateChannelTasks(ctx, "c1", []ChannelTask{{
		ID: "task-q5", ChannelID: "c1", RootTaskID: "task-p1",
		OwnerAgentID:     func() *string { v := "a3"; return &v }(),
		RequestMessageID: "req-task-q5", Instruction: "do task-q5",
		Dependencies: []string{}, State: ChannelTaskQueued,
	}})
	if err != nil {
		t.Fatalf("seed task-q5: %v", err)
	}

	chanExtSeedAssignment(t, db, "c1", "asg-d", "task-d", "a1", "completed", []string{})
	chanExtSeedAssignment(t, db, "c1", "asg-w", "task-w", "a1", "queued", []string{"task-d"})
	chanExtSeedAssignment(t, db, "c1", "asg-s", "task-s", "a2", "starting", []string{})

	read := func(peer PeerContext, body string) map[string]any {
		t.Helper()
		result := router.DispatchPeer(ctx, "POST", ChannelReadRoute, peer, json.RawMessage(body))
		if result.Status != 200 {
			t.Fatalf("read status %d body %v", result.Status, result.Body)
		}
		return channelBody(t, result)
	}

	// v1 waits claim: seen + agent-busy here + channel-full (v1
	// shape) + starting ids; dependency/root gates hold.
	page := read(chanExtPeer(
		ChannelSeenSubtasksCapability, ChannelTaskStartsCapability, ChannelTaskWaitsCapability,
	), `{"channelId":"c1"}`)
	waiting := chanExtPageTask(t, page, "task-w")
	seen, ok := waiting["seenDependencies"].([]any)
	if !ok || len(seen) != 1 || seen[0] != "task-d" {
		t.Fatalf("task-w seenDependencies %v", waiting["seenDependencies"])
	}
	q1Wait := chanExtWaitFor(t, page, "task-q1")
	if q1Wait == nil || q1Wait["reason"] != "agent-busy" || q1Wait["channelId"] != "c1" || q1Wait["channelName"] != "Ops" {
		t.Fatalf("task-q1 wait %v", q1Wait)
	}
	q3Wait := chanExtWaitFor(t, page, "task-q3")
	if q3Wait == nil || q3Wait["reason"] != "channel-full" {
		t.Fatalf("task-q3 wait %v", q3Wait)
	}
	if _, present := q3Wait["workingAgentIds"]; present {
		t.Fatalf("v1 channel-full must omit workingAgentIds: %v", q3Wait)
	}
	if chanExtWaitFor(t, page, "task-q4") != nil {
		t.Fatal("task-q4 has an unsettled dependency and must carry no wait")
	}
	if chanExtWaitFor(t, page, "task-q5") != nil {
		t.Fatal("task-q5 root is paused and must carry no wait")
	}
	starting, ok := page["startingTaskIds"].([]any)
	if !ok || len(starting) != 1 || starting[0] != "task-s" {
		t.Fatalf("startingTaskIds %v", page["startingTaskIds"])
	}

	// v2 claim: channel-full gains the working agents.
	pageV2 := read(chanExtPeer(ChannelTaskWaitsV2Capability), `{"channelId":"c1"}`)
	q3V2 := chanExtWaitFor(t, pageV2, "task-q3")
	working, ok := q3V2["workingAgentIds"].([]any)
	if !ok || len(working) != 2 || working[0] != "a1" || working[1] != "a2" {
		t.Fatalf("v2 workingAgentIds %v", q3V2)
	}

	// No claims: no side fields at all.
	pageNone := read(chanExtPeer(), `{"channelId":"c1"}`)
	if _, present := chanExtPageTask(t, pageNone, "task-w")["seenDependencies"]; present {
		t.Fatal("unclaimed read carries seenDependencies")
	}
	if _, present := pageNone["waits"]; present {
		t.Fatal("unclaimed read carries waits")
	}
	if _, present := pageNone["startingTaskIds"]; present {
		t.Fatal("unclaimed read carries startingTaskIds")
	}

	// Older page (beforeSequence): side fields stay off even when
	// claimed (Bun gates all three to the first page).
	pageOld := read(chanExtPeer(
		ChannelSeenSubtasksCapability, ChannelTaskStartsCapability, ChannelTaskWaitsCapability,
	), `{"channelId":"c1","beforeSequence":1}`)
	if _, present := pageOld["waits"]; present {
		t.Fatal("older page carries waits")
	}
	if _, present := pageOld["startingTaskIds"]; present {
		t.Fatal("older page carries startingTaskIds")
	}
	if _, present := chanExtPageTask(t, pageOld, "task-w")["seenDependencies"]; present {
		t.Fatal("older page carries seenDependencies")
	}
}

func TestChanExtWaitsElsewhereAndWorking(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)
	saveChannel(t, router, "c2", `{"name":"Labs","title":"Labs","instructions":"x","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)

	chanExtSeedTask(t, channelStore, "c2", "task-x", "a1", ChannelTaskRunning, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-y", "a1", ChannelTaskQueued, nil)

	extras, err := channelStore.ChanExtReadExtras(ctx, "c1", ChanExtDeps{})
	if err != nil {
		t.Fatalf("extras: %v", err)
	}
	found := false
	for _, wait := range extras.waits {
		if wait.TaskID == "task-y" && wait.Reason == "agent-busy" && wait.ChannelID == "c2" && wait.ChannelName == "Labs" {
			found = true
		}
	}
	if !found {
		t.Fatalf("task-y elsewhere wait missing: %+v", extras.waits)
	}

	// Turn limit 2: one elsewhere channel no longer saturates.
	extras, err = channelStore.ChanExtReadExtras(ctx, "c1", ChanExtDeps{
		ChannelTurnLimit: func(agentID string) int { return 2 },
	})
	if err != nil {
		t.Fatalf("extras limit2: %v", err)
	}
	for _, wait := range extras.waits {
		if wait.TaskID == "task-y" {
			t.Fatalf("task-y wait under limit 2: %+v", wait)
		}
	}

	// agent-working rides the seam only.
	chanExtSeedTask(t, channelStore, "c1", "task-z", "a2", ChannelTaskRunning, nil)
	chanExtSeedTask(t, channelStore, "c1", "task-q", "a1", ChannelTaskQueued, nil)
	// a1 is busy in c2, so clear that by using a fresh owner a3 for
	// the working probe; active count in c1 is 1 so channel-full
	// does not preempt.
	chanExtSeedTask(t, channelStore, "c1", "task-qw", "a3", ChannelTaskQueued, nil)
	extras, err = channelStore.ChanExtReadExtras(ctx, "c1", ChanExtDeps{
		AgentWorking: func(agentID, channelID string) bool { return agentID == "a3" && channelID == "c1" },
	})
	if err != nil {
		t.Fatalf("extras working: %v", err)
	}
	workingFound := false
	for _, wait := range extras.waits {
		if wait.TaskID == "task-qw" && wait.Reason == "agent-working" {
			workingFound = true
		}
	}
	if !workingFound {
		t.Fatalf("agent-working wait missing: %+v", extras.waits)
	}
}

func TestChanExtReadUiBlocksProjection(t *testing.T) {
	ctx := context.Background()
	router, channelStore, db := openChannelRouter(t, ChannelsDeps{})
	router.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore})
	saveChannel(t, router, "c1", channelDraftBasic)

	block := `{"version":1,"blockId":"b1","spec":` + uiBlockFormSpecJSON +
		`,"state":{"status":"pending"},"apiKey":true,"location":true}`
	messageJSON := `{"id":"msg-1","channelId":"c1","sequence":1,` +
		`"author":{"kind":"agent","id":"a1","name":"Agent One"},"taskId":null,"superseded":false,` +
		`"message":{"id":"msg-1","text":"hi","author":"assistant",` +
		`"createdAt":"2026-01-01T00:00:00.000Z","status":"completed","uiBlock":` + block + `}}`
	if _, err := db.Exec(ctx, `
		INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json)
		VALUES ('c1', 'msg-1', 1, ?)`, messageJSON); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	badJSON := `{"id":"msg-2","channelId":"c1","sequence":2,` +
		`"author":{"kind":"agent","id":"a1","name":"Agent One"},"taskId":null,"superseded":false,` +
		`"message":{"id":"msg-2","text":"yo","author":"assistant",` +
		`"createdAt":"2026-01-01T00:00:01.000Z","status":"completed","uiBlock":{"version":9}}}`
	if _, err := db.Exec(ctx, `
		INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json)
		VALUES ('c1', 'msg-2', 2, ?)`, badJSON); err != nil {
		t.Fatalf("seed bad message: %v", err)
	}

	readPage := func(peer PeerContext) (Result, map[string]any) {
		result := router.DispatchPeer(ctx, "POST", ChannelReadRoute, peer, json.RawMessage(`{"channelId":"c1"}`))
		return result, channelBody(t, result)
	}
	pageMessages := func(page map[string]any) []map[string]any {
		raw, _ := page["messages"].([]any)
		out := []map[string]any{}
		for _, entry := range raw {
			if message, ok := entry.(map[string]any); ok {
				out = append(out, message)
			}
		}
		return out
	}

	// Malformed stored block: the read never fails (fail-open);
	// the page passes through untouched.
	result, page := readPage(chanExtPeer(ChannelAttentionCapability))
	if result.Status != 200 {
		t.Fatalf("read with malformed block status %d", result.Status)
	}
	if len(pageMessages(page)) != 2 {
		t.Fatalf("messages %v", page["messages"])
	}

	// Remove the malformed row: the valid block projects with its
	// host-only facets stripped.
	if _, err := db.Exec(ctx, "DELETE FROM projection_channel_messages WHERE message_id = 'msg-2'"); err != nil {
		t.Fatalf("delete bad message: %v", err)
	}
	_, page = readPage(chanExtPeer(ChannelAttentionCapability))
	messages := pageMessages(page)
	if len(messages) != 1 {
		t.Fatalf("messages %v", messages)
	}
	inner, ok := messages[0]["message"].(map[string]any)
	if !ok {
		t.Fatalf("inner message %v", messages[0])
	}
	uiBlock, ok := inner["uiBlock"].(map[string]any)
	if !ok {
		t.Fatalf("uiBlock missing after projection: %v", inner)
	}
	for _, facet := range []string{"apiKey", "location", "vault", "health"} {
		if _, present := uiBlock[facet]; present {
			t.Fatalf("projection must strip %s: %v", facet, uiBlock)
		}
	}

	// Unclaimed peer: no uiBlock leaves the host at all.
	_, page = readPage(chanExtPeer())
	messages = pageMessages(page)
	inner, _ = messages[0]["message"].(map[string]any)
	if _, present := inner["uiBlock"]; present {
		t.Fatalf("unclaimed read leaks uiBlock: %v", inner)
	}
}

func TestChanExtPictureStore(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)

	images := NewChanExtChannelImages(t.TempDir())
	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("fake-pixels")...)
	path, imageURL, err := images.WriteChanExt(ctx, "c1", "image/png", png)
	if err != nil {
		t.Fatalf("write png: %v", err)
	}
	if !strings.HasPrefix(imageURL, "openbot-avatar://channel/c1?v=") || !strings.Contains(imageURL, "&type=image/png") {
		t.Fatalf("imageURL %s", imageURL)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stored file: %v", err)
	}
	resolvedPath, mimeType, version, ok := images.ResolveChanExt("c1", imageURL)
	if !ok || resolvedPath != path || mimeType != "image/png" || !chanExtIsUUIDv4(version) {
		t.Fatalf("resolve = %s %s %s %v", resolvedPath, mimeType, version, ok)
	}
	if _, _, _, ok := images.ResolveChanExt("c2", imageURL); ok {
		t.Fatal("resolve for the wrong channel must fail")
	}
	if _, _, err := images.WriteChanExt(ctx, "c1", "image/gif", png); err == nil {
		t.Fatal("gif mime must be refused")
	}
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00}
	if _, _, err := images.WriteChanExt(ctx, "c1", "image/png", jpegBytes); err == nil {
		t.Fatal("jpeg bytes under png mime must be refused")
	}
	oversize := append(append([]byte{}, png...), make([]byte, ChanExtAvatarStoredBytes)...)
	if _, _, err := images.WriteChanExt(ctx, "c1", "image/png", oversize); err == nil {
		t.Fatal("oversize image must be refused")
	}

	channel, err := channelStore.SetChanExtChannelImage(ctx, "c1", &imageURL)
	if err != nil {
		t.Fatalf("set image: %v", err)
	}
	if channel.ImageURL == nil || *channel.ImageURL != imageURL {
		t.Fatalf("stored imageUrl %v", channel.ImageURL)
	}
	stored, found, err := channelStore.Get(ctx, "c1")
	if err != nil || !found || stored.ImageURL == nil || *stored.ImageURL != imageURL {
		t.Fatalf("get after set: found=%v url=%v err=%v", found, stored.ImageURL, err)
	}
	if _, err := channelStore.SetChanExtChannelImage(ctx, "c1", nil); err != nil {
		t.Fatalf("clear image: %v", err)
	}
	if _, err := channelStore.SetChanExtChannelImage(ctx, "nope", &imageURL); err == nil {
		t.Fatal("unknown channel must error")
	}
	if err := images.RemoveChanExt(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := images.RemoveAllChanExt("c1"); err != nil {
		t.Fatalf("remove all: %v", err)
	}
}
