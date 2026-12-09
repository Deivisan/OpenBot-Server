package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// fakeChannelRunner is the hermetic ChannelTurnRunner: it records
// every dispatch/interrupt, replies instantly with a per-agent
// canned answer, and can park the next N calls until an interrupt
// (or context cancel) releases them — the stop path under test.
// It never touches SQLite or ACP.
type fakeChannelRunner struct {
	mu            sync.Mutex
	calls         []ChannelTurnRequest
	interrupts    []ChannelInterruptRequest
	blockNext     int
	release       chan struct{}
	releaseClosed bool
	inflight      int
	entered       chan struct{}
}

func newFakeChannelRunner() *fakeChannelRunner {
	return &fakeChannelRunner{
		release: make(chan struct{}),
		entered: make(chan struct{}, 32),
	}
}

func (f *fakeChannelRunner) SendToChannelThread(ctx context.Context, req ChannelTurnRequest) (ChannelTurnResult, error) {
	f.mu.Lock()
	recorded := req
	recorded.AttachmentDraftIDs = append([]string(nil), req.AttachmentDraftIDs...)
	f.calls = append(f.calls, recorded)
	f.inflight++
	block := f.blockNext > 0
	if block {
		f.blockNext--
	}
	f.mu.Unlock()

	select {
	case f.entered <- struct{}{}:
	default:
	}
	if block {
		select {
		case <-f.release:
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	f.inflight--
	f.mu.Unlock()
	return ChannelTurnResult{
		TurnID:    "turn-fake-1",
		Status:    "completed",
		Reply:     "reply from " + req.AgentID,
		AgentName: "Agent " + req.AgentID,
	}, nil
}

func (f *fakeChannelRunner) InterruptChannelTurn(ctx context.Context, req ChannelInterruptRequest) bool {
	f.mu.Lock()
	f.interrupts = append(f.interrupts, req)
	running := f.inflight > 0
	if !f.releaseClosed {
		f.releaseClosed = true
		close(f.release)
	}
	f.mu.Unlock()
	return running
}

func (f *fakeChannelRunner) setBlockNext(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockNext = n
	if n > 0 && f.releaseClosed {
		// A previous interrupt closed the release channel; a new
		// block needs a fresh one to wait on.
		f.release = make(chan struct{})
		f.releaseClosed = false
	}
}

func (f *fakeChannelRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeChannelRunner) call(i int) ChannelTurnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func (f *fakeChannelRunner) interruptSnapshot() []ChannelInterruptRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ChannelInterruptRequest(nil), f.interrupts...)
}

func (f *fakeChannelRunner) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("fake runner: no dispatch entered within 5s")
	}
}

// openChannelSendRouter builds a router with the channels surface
// and the send producer attached over a real temp SQLite database.
func openChannelSendRouter(t *testing.T) (*Router, *ChannelStore, *fakeChannelRunner) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	channelStore := NewChannelStore(db, channelAgentExists)
	router := NewRouter(newFakeStore(), "test")
	router.WithChannels(ChannelsDeps{Store: channelStore})
	fake := newFakeChannelRunner()
	producer := router.WithChannelsSend(ChannelsSendDeps{Store: channelStore, Runner: fake})
	if producer == nil {
		t.Fatal("WithChannelsSend returned nil producer")
	}
	t.Cleanup(func() { producer.Close() })
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithChannelsSend: %v", err)
	}
	return router, channelStore, fake
}

func channelSendBody(operationID, channelID, text, recipientJSON, replyToJSON string) string {
	return fmt.Sprintf(`{"type":"send","operationId":%q,"channelId":%q,"text":%q,"recipientAgentId":%s,"replyToMessageId":%s,"attachmentDraftIds":[]}`,
		operationID, channelID, text, recipientJSON, replyToJSON)
}

func channelTaskBody(commandType, operationID, channelID, taskID, recipientJSON string) string {
	return fmt.Sprintf(`{"type":%q,"operationId":%q,"channelId":%q,"taskId":%q,"recipientAgentId":%s}`,
		commandType, operationID, channelID, taskID, recipientJSON)
}

func dispatchChannelCommand(ctx context.Context, router *Router, body string) Result {
	return router.Dispatch(ctx, "POST", ChannelCommandRoute, json.RawMessage(body))
}

// pollSendTaskState waits (bounded) for one task to reach a state.
func pollSendTaskState(t *testing.T, channelStore *ChannelStore, channelID, taskID, want string) ChannelTask {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	var last *ChannelTask
	for time.Now().Before(deadline) {
		task, found, err := channelStore.GetChannelTask(ctx, channelID, taskID)
		if err != nil {
			t.Fatalf("GetChannelTask: %v", err)
		}
		if found {
			last = task
			if task.State == want {
				return *task
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if last != nil {
		t.Fatalf("task %s state after 5s: %q, want %q (task %+v)", taskID, last.State, want, *last)
	}
	t.Fatalf("task %s not found after 5s, want state %q", taskID, want)
	return ChannelTask{}
}

func listSendTasks(t *testing.T, channelStore *ChannelStore, channelID string) []ChannelTask {
	t.Helper()
	tasks, err := channelStore.ListChannelTasks(context.Background(), channelID)
	if err != nil {
		t.Fatalf("ListChannelTasks: %v", err)
	}
	return tasks
}

// sendLanePageMessages reads one channel page through the route and
// returns its messages as maps.
func sendLanePageMessages(t *testing.T, router *Router, channelID string) []map[string]any {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", ChannelReadRoute,
		json.RawMessage(fmt.Sprintf(`{"channelId":%q}`, channelID)))
	if result.Status != 200 {
		t.Fatalf("read %s: status %d body %v, want 200", channelID, result.Status, result.Body)
	}
	page := channelBody(t, result)
	raw, ok := page["messages"].([]any)
	if !ok {
		t.Fatalf("read messages: %v, want a list", page["messages"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		message, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("read message shape: %v, want an object", item)
		}
		out = append(out, message)
	}
	return out
}

func TestChannelSendHappyPathReplyAttribution(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	for _, name := range []string{ChannelChatsCapability, ChannelTaskCancelCapability} {
		found := false
		for _, cap := range router.Capabilities() {
			if cap == name {
				found = true
			}
		}
		if !found {
			t.Errorf("capabilities %v: %s not announced after WithChannelsSend with a runner", router.Capabilities(), name)
		}
	}

	result := dispatchChannelCommand(ctx, router,
		channelSendBody("op-send-1", "c1", "hello team", `"a1"`, "null"))
	if result.Status != 200 {
		t.Fatalf("send: status %d body %v, want 200", result.Status, result.Body)
	}
	if body := channelBody(t, result); body["id"] != "c1" {
		t.Fatalf("send response: %v, want the channel object", body)
	}

	tasks := listSendTasks(t, channelStore, "c1")
	if len(tasks) != 1 {
		t.Fatalf("tasks after send: %d, want 1 (%+v)", len(tasks), tasks)
	}
	task := pollSendTaskState(t, channelStore, "c1", tasks[0].ID, ChannelTaskCompleted)
	if task.OwnerAgentID == nil || *task.OwnerAgentID != "a1" {
		t.Fatalf("task owner: %v, want a1", task.OwnerAgentID)
	}
	if task.Instruction != "hello team" || task.State != ChannelTaskCompleted {
		t.Fatalf("task: %+v, want completed instruction 'hello team'", task)
	}

	if got := fake.callCount(); got != 1 {
		t.Fatalf("runner calls: %d, want 1", got)
	}
	call := fake.call(0)
	if call.AgentID != "a1" || call.Text != "hello team" || call.TaskID != task.ID || call.ThreadID == "" {
		t.Fatalf("runner call: %+v, want a1 on a channel thread for task %s", call, task.ID)
	}

	messages := sendLanePageMessages(t, router, "c1")
	if len(messages) != 2 {
		t.Fatalf("page messages: %d, want member + reply (%v)", len(messages), messages)
	}
	member := messages[0]
	if author, _ := member["author"].(map[string]any); author["kind"] != "member" || author["id"] != "local" {
		t.Fatalf("member author: %v, want member/local (local socket)", member["author"])
	}
	if member["taskId"] != task.ID || task.RequestMessageID != member["id"] {
		t.Fatalf("member link: message taskId %v / task request %q, want task %s", member["taskId"], task.RequestMessageID, task.ID)
	}
	reply := messages[1]
	if author, _ := reply["author"].(map[string]any); author["kind"] != "agent" || author["id"] != "a1" || author["name"] != "Agent a1" {
		t.Fatalf("reply author: %v, want agent a1 'Agent a1'", reply["author"])
	}
	if reply["taskId"] != task.ID {
		t.Fatalf("reply taskId: %v, want %s", reply["taskId"], task.ID)
	}
	if inner, _ := reply["message"].(map[string]any); inner["text"] != "reply from a1" {
		t.Fatalf("reply text: %v, want 'reply from a1'", inner["text"])
	}
}

func TestChannelSendEveryoneExpandsToMembers(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	result := dispatchChannelCommand(ctx, router,
		channelSendBody("op-everyone", "c1", "@everyone please report", "null", "null"))
	if result.Status != 200 {
		t.Fatalf("send @everyone: status %d body %v, want 200", result.Status, result.Body)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		tasks := listSendTasks(t, channelStore, "c1")
		if len(tasks) == 2 && tasks[0].State == ChannelTaskCompleted && tasks[1].State == ChannelTaskCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tasks after @everyone: %+v, want 2 completed", tasks)
		}
		time.Sleep(10 * time.Millisecond)
	}
	tasks := listSendTasks(t, channelStore, "c1")
	owners := map[string]bool{}
	for _, task := range tasks {
		if task.OwnerAgentID == nil {
			t.Fatalf("task owner nil: %+v, want one per member", task)
		}
		owners[*task.OwnerAgentID] = true
		if task.RequestMessageID != tasks[0].RequestMessageID {
			t.Fatalf("sibling request ids differ: %+v", tasks)
		}
	}
	if !owners["a1"] || !owners["a2"] || len(owners) != 2 {
		t.Fatalf("task owners: %v, want a1 and a2", owners)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("runner calls: %d, want 2", got)
	}
	messages := sendLanePageMessages(t, router, "c1")
	if len(messages) != 3 {
		t.Fatalf("page messages: %d, want 1 member + 2 replies", len(messages))
	}
}

func TestChannelSendGatesUnknownsAndArchived(t *testing.T) {
	ctx := context.Background()
	router, _, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)
	saveChannel(t, router, "c2", `{"name":"Solo","title":"t","instructions":"i","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)

	cases := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"unknown channel", channelSendBody("op-g1", "ghost", "hi", "null", "null"), 404, "not_found"},
		{"unknown recipient", channelSendBody("op-g2", "c1", "hi", `"ghost"`, "null"), 400, "invalid_request"},
		{"recipient not a member", channelSendBody("op-g3", "c2", "hi", `"a2"`, "null"), 400, "invalid_request"},
		{"unknown reply reference", channelSendBody("op-g4", "c1", "hi", "null", `"nope"`), 400, "invalid_request"},
		{"unknown task stop", channelTaskBody("stop", "op-g5", "c1", "nope", "null"), 404, "not_found"},
	}
	for _, tc := range cases {
		result := dispatchChannelCommand(ctx, router, tc.body)
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}
	if got := fake.callCount(); got != 0 {
		t.Fatalf("runner calls after refused sends: %d, want 0", got)
	}

	archived := dispatchChannelCommand(ctx, router, `{"type":"archive","operationId":"op-g6","channelId":"c1"}`)
	if archived.Status != 200 {
		t.Fatalf("archive: status %d body %v, want 200", archived.Status, archived.Body)
	}
	result := dispatchChannelCommand(ctx, router, channelSendBody("op-g7", "c1", "hi", `"a1"`, "null"))
	if result.Status != 400 || errorCode(t, result) != "invalid_request" {
		t.Fatalf("send to archived channel: status %d code %s, want 400 invalid_request", result.Status, errorCode(t, result))
	}
	if got := fake.callCount(); got != 0 {
		t.Fatalf("runner calls after archived send: %d, want 0", got)
	}
}

func TestChannelStopResumeCancelLifecycle(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	fake.setBlockNext(1)
	result := dispatchChannelCommand(ctx, router,
		channelSendBody("op-life-1", "c1", "long work", `"a1"`, "null"))
	if result.Status != 200 {
		t.Fatalf("send: status %d body %v, want 200", result.Status, result.Body)
	}
	fake.waitEntered(t)
	tasks := listSendTasks(t, channelStore, "c1")
	if len(tasks) != 1 {
		t.Fatalf("tasks: %d, want 1", len(tasks))
	}
	taskID := tasks[0].ID
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskRunning)

	// Cancel requires a stopped task (Bun channelTaskNotStopped).
	cancelled := dispatchChannelCommand(ctx, router, channelTaskBody("cancel", "op-life-2", "c1", taskID, "null"))
	if cancelled.Status != 400 || errorCode(t, cancelled) != "invalid_request" {
		t.Fatalf("cancel running task: status %d code %s, want 400 invalid_request", cancelled.Status, errorCode(t, cancelled))
	}

	stopped := dispatchChannelCommand(ctx, router, channelTaskBody("stop", "op-life-3", "c1", taskID, "null"))
	if stopped.Status != 200 {
		t.Fatalf("stop: status %d body %v, want 200", stopped.Status, stopped.Body)
	}
	interrupts := fake.interruptSnapshot()
	if len(interrupts) != 1 || interrupts[0].AgentID != "a1" || interrupts[0].TaskID != taskID {
		t.Fatalf("runner interrupts: %+v, want one for a1 task %s", interrupts, taskID)
	}
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskPaused)
	if messages := sendLanePageMessages(t, router, "c1"); len(messages) != 1 {
		t.Fatalf("messages after stop: %d, want 1 (no reply persisted on interrupt)", len(messages))
	}

	// Resume: the released fake now answers instantly.
	resumed := dispatchChannelCommand(ctx, router, channelTaskBody("resume", "op-life-4", "c1", taskID, "null"))
	if resumed.Status != 200 {
		t.Fatalf("resume: status %d body %v, want 200", resumed.Status, resumed.Body)
	}
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskCompleted)
	if messages := sendLanePageMessages(t, router, "c1"); len(messages) != 2 {
		t.Fatalf("messages after resume: %d, want member + reply", len(messages))
	}

	// A completed task is terminal for every task command.
	for _, commandType := range []string{"stop", "resume", "cancel"} {
		result := dispatchChannelCommand(ctx, router,
			channelTaskBody(commandType, "op-life-5-"+commandType, "c1", taskID, "null"))
		if result.Status != 400 || errorCode(t, result) != "invalid_request" {
			t.Errorf("%s completed task: status %d code %s, want 400 invalid_request", commandType, result.Status, errorCode(t, result))
		}
	}

	// Second run: stop parks it, cancel then discards it.
	fake.setBlockNext(1)
	result = dispatchChannelCommand(ctx, router,
		channelSendBody("op-life-6", "c1", "second work", `"a1"`, "null"))
	if result.Status != 200 {
		t.Fatalf("second send: status %d body %v, want 200", result.Status, result.Body)
	}
	fake.waitEntered(t)
	secondID := ""
	for _, task := range listSendTasks(t, channelStore, "c1") {
		if task.ID != taskID {
			secondID = task.ID
		}
	}
	if secondID == "" {
		t.Fatal("second task not found")
	}
	pollSendTaskState(t, channelStore, "c1", secondID, ChannelTaskRunning)
	if stopped := dispatchChannelCommand(ctx, router, channelTaskBody("stop", "op-life-7", "c1", secondID, "null")); stopped.Status != 200 {
		t.Fatalf("stop second: status %d body %v, want 200", stopped.Status, stopped.Body)
	}
	pollSendTaskState(t, channelStore, "c1", secondID, ChannelTaskPaused)
	if cancelled := dispatchChannelCommand(ctx, router, channelTaskBody("cancel", "op-life-8", "c1", secondID, "null")); cancelled.Status != 200 {
		t.Fatalf("cancel stopped task: status %d body %v, want 200", cancelled.Status, cancelled.Body)
	}
	pollSendTaskState(t, channelStore, "c1", secondID, ChannelTaskCancelled)
}

func TestChannelReassignMovesRunningTask(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	fake.setBlockNext(1)
	result := dispatchChannelCommand(ctx, router,
		channelSendBody("op-re-1", "c1", "transfer me", `"a1"`, "null"))
	if result.Status != 200 {
		t.Fatalf("send: status %d body %v, want 200", result.Status, result.Body)
	}
	fake.waitEntered(t)
	tasks := listSendTasks(t, channelStore, "c1")
	taskID := tasks[0].ID
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskRunning)

	noRecipient := dispatchChannelCommand(ctx, router, channelTaskBody("reassign", "op-re-2", "c1", taskID, "null"))
	if noRecipient.Status != 400 || errorCode(t, noRecipient) != "invalid_request" {
		t.Fatalf("reassign without recipient: status %d code %s, want 400 invalid_request", noRecipient.Status, errorCode(t, noRecipient))
	}
	badRecipient := dispatchChannelCommand(ctx, router, channelTaskBody("reassign", "op-re-3", "c1", taskID, `"ghost"`))
	if badRecipient.Status != 400 || errorCode(t, badRecipient) != "invalid_request" {
		t.Fatalf("reassign to ghost: status %d code %s, want 400 invalid_request", badRecipient.Status, errorCode(t, badRecipient))
	}

	moved := dispatchChannelCommand(ctx, router, channelTaskBody("reassign", "op-re-4", "c1", taskID, `"a2"`))
	if moved.Status != 200 {
		t.Fatalf("reassign: status %d body %v, want 200", moved.Status, moved.Body)
	}
	interrupts := fake.interruptSnapshot()
	if len(interrupts) != 1 || interrupts[0].AgentID != "a1" {
		t.Fatalf("runner interrupts: %+v, want the old owner a1 interrupted", interrupts)
	}
	task := pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskCompleted)
	if task.OwnerAgentID == nil || *task.OwnerAgentID != "a2" {
		t.Fatalf("task owner after reassign: %v, want a2", task.OwnerAgentID)
	}
	deadline := time.Now().Add(5 * time.Second)
	for fake.callCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("runner calls: %d, want 2 (a1 interrupted, a2 dispatched)", got)
	}
	if second := fake.call(1); second.AgentID != "a2" || second.TaskID != taskID {
		t.Fatalf("second runner call: %+v, want a2 on task %s", second, taskID)
	}
	messages := sendLanePageMessages(t, router, "c1")
	if len(messages) != 2 {
		t.Fatalf("page messages: %d, want member + a2 reply", len(messages))
	}
	if author, _ := messages[1]["author"].(map[string]any); author["id"] != "a2" {
		t.Fatalf("reply author: %v, want a2", messages[1]["author"])
	}
}

func TestChannelSendValidationUTF16(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	// 50_001 astral runes = 100_002 UTF-16 units > the 100_000 bound.
	over := dispatchChannelCommand(ctx, router,
		channelSendBody("op-u1", "c1", strings.Repeat("😀", 50001), `"a1"`, "null"))
	if over.Status != 400 || errorCode(t, over) != "invalid_request" {
		t.Fatalf("over-limit text: status %d code %s, want 400 invalid_request", over.Status, errorCode(t, over))
	}

	// Exactly 50_000 astral runes = 100_000 units passes (JS .length).
	atLimit := dispatchChannelCommand(ctx, router,
		channelSendBody("op-u2", "c1", strings.Repeat("😀", 50000), `"a1"`, "null"))
	if atLimit.Status != 200 {
		t.Fatalf("at-limit text: status %d body %v, want 200", atLimit.Status, atLimit.Body)
	}
	tasks := listSendTasks(t, channelStore, "c1")
	if len(tasks) != 1 {
		t.Fatalf("tasks: %d, want 1", len(tasks))
	}
	pollSendTaskState(t, channelStore, "c1", tasks[0].ID, ChannelTaskCompleted)

	blank := dispatchChannelCommand(ctx, router, channelSendBody("op-u3", "c1", "   ", "null", "null"))
	if blank.Status != 400 || errorCode(t, blank) != "invalid_request" {
		t.Fatalf("blank text without drafts: status %d code %s, want 400 invalid_request", blank.Status, errorCode(t, blank))
	}

	duplicateDrafts := dispatchChannelCommand(ctx, router,
		`{"type":"send","operationId":"op-u4","channelId":"c1","text":"hi","recipientAgentId":null,"replyToMessageId":null,"attachmentDraftIds":["d1","d1"]}`)
	if duplicateDrafts.Status != 400 || errorCode(t, duplicateDrafts) != "invalid_request" {
		t.Fatalf("duplicate drafts: status %d code %s, want 400 invalid_request", duplicateDrafts.Status, errorCode(t, duplicateDrafts))
	}

	missingTask := dispatchChannelCommand(ctx, router,
		`{"type":"stop","operationId":"op-u5","channelId":"c1","recipientAgentId":null}`)
	if missingTask.Status != 400 || errorCode(t, missingTask) != "invalid_request" {
		t.Fatalf("stop without taskId: status %d code %s, want 400 invalid_request", missingTask.Status, errorCode(t, missingTask))
	}
}

func TestChannelCancelCapabilityGateRemotePeer(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	fake.setBlockNext(1)
	if result := dispatchChannelCommand(ctx, router,
		channelSendBody("op-cap-1", "c1", "work", `"a1"`, "null")); result.Status != 200 {
		t.Fatalf("send: status %d body %v, want 200", result.Status, result.Body)
	}
	fake.waitEntered(t)
	taskID := listSendTasks(t, channelStore, "c1")[0].ID
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskRunning)
	if stopped := dispatchChannelCommand(ctx, router, channelTaskBody("stop", "op-cap-2", "c1", taskID, "null")); stopped.Status != 200 {
		t.Fatalf("stop: status %d body %v, want 200", stopped.Status, stopped.Body)
	}
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskPaused)

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	refused := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, member,
		json.RawMessage(channelTaskBody("cancel", "op-cap-3", "c1", taskID, "null")))
	if refused.Status != 400 || errorCode(t, refused) != "unsupported" {
		t.Fatalf("remote cancel without capability: status %d code %s, want 400 unsupported", refused.Status, errorCode(t, refused))
	}

	claiming := member
	claiming.Capabilities = []string{ChannelTaskCancelCapability}
	allowed := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, claiming,
		json.RawMessage(channelTaskBody("cancel", "op-cap-4", "c1", taskID, "null")))
	if allowed.Status != 200 {
		t.Fatalf("remote cancel with capability: status %d body %v, want 200", allowed.Status, allowed.Body)
	}
	pollSendTaskState(t, channelStore, "c1", taskID, ChannelTaskCancelled)
}

func TestChannelSendOperationIsIdempotent(t *testing.T) {
	ctx := context.Background()
	router, channelStore, fake := openChannelSendRouter(t)
	saveChannel(t, router, "c1", channelDraftBasic)

	body := channelSendBody("op-dup", "c1", "once", `"a1"`, "null")
	for i := 0; i < 2; i++ {
		result := dispatchChannelCommand(ctx, router, body)
		if result.Status != 200 {
			t.Fatalf("send attempt %d: status %d body %v, want 200", i+1, result.Status, result.Body)
		}
	}
	tasks := listSendTasks(t, channelStore, "c1")
	if len(tasks) != 1 {
		t.Fatalf("tasks after replayed send: %d, want 1", len(tasks))
	}
	pollSendTaskState(t, channelStore, "c1", tasks[0].ID, ChannelTaskCompleted)
	if got := fake.callCount(); got != 1 {
		t.Fatalf("runner calls: %d, want 1 (replay is a no-op)", got)
	}
	if messages := sendLanePageMessages(t, router, "c1"); len(messages) != 2 {
		t.Fatalf("page messages: %d, want member + reply, no duplicate", len(messages))
	}
}

func TestChannelSendHiddenChannelGateForMember(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	channelStore := NewChannelStore(db, channelAgentExists)
	router := NewRouter(newFakeStore(), "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	router.WithChannels(ChannelsDeps{Store: channelStore})
	producer := router.WithChannelsSend(ChannelsSendDeps{Store: channelStore, Runner: newFakeChannelRunner()})
	if producer == nil {
		t.Fatal("WithChannelsSend returned nil producer")
	}
	defer producer.Close()

	saveChannel(t, router, "c1", `{"name":"Hidden","title":"t","instructions":"i","members":[{"agentId":"a1"}],"leadAgentId":"a1"}`)

	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	refused := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, member,
		json.RawMessage(channelSendBody("op-hid-1", "c1", "hi", `"a1"`, "null")))
	if refused.Status != 404 || errorCode(t, refused) != "not_found" {
		t.Fatalf("member send to all-hidden channel: status %d code %s, want 404 not_found", refused.Status, errorCode(t, refused))
	}

	admin := PeerContext{SessionID: "s2", MemberID: "m2", Role: RoleAdmin}
	allowed := router.DispatchPeer(ctx, "POST", ChannelCommandRoute, admin,
		json.RawMessage(channelSendBody("op-hid-2", "c1", "hi", `"a1"`, "null")))
	if allowed.Status != 200 {
		t.Fatalf("admin send to hidden-member channel: status %d body %v, want 200", allowed.Status, allowed.Body)
	}
}

func TestWithChannelsSendNilRunnerStaysHonest(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	channelStore := NewChannelStore(db, channelAgentExists)
	router := NewRouter(newFakeStore(), "test")
	router.WithChannels(ChannelsDeps{Store: channelStore})
	producer := router.WithChannelsSend(ChannelsSendDeps{Store: channelStore})
	if producer == nil {
		t.Fatal("WithChannelsSend returned nil producer")
	}
	defer producer.Close()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, cap := range router.Capabilities() {
		if cap == ChannelChatsCapability || cap == ChannelTaskCancelCapability {
			t.Errorf("capabilities %v: %s announced without a runner", router.Capabilities(), cap)
		}
	}

	// Core commands still serve through the swapped handler.
	saveChannel(t, router, "c1", channelDraftBasic)
	result := dispatchChannelCommand(ctx, router, channelSendBody("op-nil-1", "c1", "hi", `"a1"`, "null"))
	if result.Status != 400 || errorCode(t, result) != "unsupported" {
		t.Fatalf("send without runner: status %d code %s, want 400 unsupported", result.Status, errorCode(t, result))
	}
}
