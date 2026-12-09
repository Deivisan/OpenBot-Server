package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// setAttentionTask rewrites one fake task row's outcome/error/update
// stamps (the fake store has no outcome setter).
func setAttentionTask(store *fakeStore, agentID, threadID, outcome, updatedAt, errText string) {
	for i := range store.tasks[agentID] {
		if store.tasks[agentID][i].ThreadID != threadID {
			continue
		}
		if outcome != "" {
			value := outcome
			store.tasks[agentID][i].Outcome = &value
		}
		if errText != "" {
			value := errText
			store.tasks[agentID][i].Error = &value
		}
		store.tasks[agentID][i].UpdatedAt = updatedAt
	}
}

// attentionFixture builds a router (fake store, agents a1 visible,
// a2 hidden) with the attention queue attached over src.
func attentionFixture(t *testing.T, store *fakeStore, src *fakePendingInputSource) *Router {
	t.Helper()
	router := NewRouter(store, "test")
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a2": {AgentID: "a2", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	attached := router.WithAttentionQueue(AttentionQueueDeps{Store: store, Pending: src})
	if len(attached) != 1 || attached[0] != AttentionQueueCapability {
		t.Fatalf("attached = %v, want the attention capability", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAttentionQueue: %v", err)
	}
	found := false
	for _, name := range router.Capabilities() {
		if name == AttentionQueueCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities = %v, want %s announced", router.Capabilities(), AttentionQueueCapability)
	}
	return router
}

// TestAttentionQueueUnattached: without both producers the route
// stays absent (404) and a nil side attaches nothing.
func TestAttentionQueueUnattached(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := NewRouter(store, "test")
	if res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{}`); res.Status != 404 {
		t.Fatalf("unattached status = %d, want 404", res.Status)
	}
	src := &fakePendingInputSource{}
	if attached := router.WithAttentionQueue(AttentionQueueDeps{Store: store}); attached != nil {
		t.Fatalf("nil pending attached = %v, want nil", attached)
	}
	if attached := router.WithAttentionQueue(AttentionQueueDeps{Pending: src}); attached != nil {
		t.Fatalf("nil store attached = %v, want nil", attached)
	}
	if res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{}`); res.Status != 404 {
		t.Errorf("after nil attaches status = %d, want 404", res.Status)
	}
}

// attentionItem decodes one wire item from a list result.
func attentionItem(t *testing.T, res Result, index int) map[string]any {
	t.Helper()
	items, _ := pendingBodyMap(t, res)["items"].([]any)
	if index >= len(items) {
		t.Fatalf("items = %d, want index %d present", len(items), index)
	}
	item, _ := items[index].(map[string]any)
	return item
}

// TestAttentionQueueList covers the whole aggregation: waits first
// (approval on a task thread before a main-thread question, hidden
// and unknown-agent holds dropped), then finished unread threads
// (failed with its error and reply pictures, reply with its text;
// the read thread is dropped).
func TestAttentionQueueList(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	store.addAgent("a2", `{"id":"a2","name":"Two"}`)

	store.addThread("a1", "th1", "Main")
	store.addThread("a1", "th2", "Second")
	setAttentionTask(store, "a1", "th2", "completed", "2026-12-09T04:00:00Z", "")

	store.addThread("a1", "th3", "Failing")
	setAttentionTask(store, "a1", "th3", "failed", "2026-12-09T03:00:00Z", "boom failed")
	store.addMessage("th3", MessageRow{
		MessageID: "m3", TurnID: "t3", Author: "assistant", Status: "completed",
		CreatedAt: "2026-12-09T03:00:00Z", Ordinal: 1,
		MessageJSON: `{"id":"m3","text":"attempt failed","attachments":[` +
			`{"id":"pic1","name":"a.png","size":10,"mimeType":"image/png","kind":"image"},` +
			`{"id":"doc1","name":"d.txt","size":3,"mimeType":"text/plain","kind":"file"},` +
			`{"id":"pic1","name":"a.png","size":10,"mimeType":"image/png","kind":"image"},` +
			`{"id":"pic2","name":"b.jpg","size":20,"mimeType":"image/jpeg","kind":"image"}]}`,
	})

	store.addThread("a1", "th4", "Read")
	setAttentionTask(store, "a1", "th4", "completed", "2026-12-09T05:00:00Z", "")
	store.addMessage("th4", MessageRow{
		MessageID: "m4", TurnID: "t4", Author: "assistant", Status: "completed",
		CreatedAt: "2026-12-09T05:00:00Z", Ordinal: 1,
		MessageJSON: `{"id":"m4","text":"already seen"}`,
	})
	if _, err := store.MarkRead(context.Background(), "th4", "th4", "m4"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}

	store.addThread("a1", "th5", "Replied")
	setAttentionTask(store, "a1", "th5", "completed", "2026-12-09T02:00:00Z", "")
	store.addMessage("th5", MessageRow{
		MessageID: "m5", TurnID: "t5", Author: "assistant", Status: "completed",
		CreatedAt: "2026-12-09T02:00:00Z", Ordinal: 1,
		MessageJSON: `{"id":"m5","text":"All done"}`,
	})

	approval := approvalHold("7", "a1")
	approval.ThreadID = "th2"
	router := attentionFixture(t, store, &fakePendingInputSource{holds: []*acp.PendingRequest{
		questionHold("42", "a1"),
		approval,
		questionHold("9", "a2"),
		approvalHold("11", "zz"),
	}})

	res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	items, _ := pendingBodyMap(t, res)["items"].([]any)
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4 (approval, question, failed, reply): %v", len(items), items)
	}

	// Approval first: its task updatedAt (04:00) beats the question's
	// null (main thread carries no task).
	approvalItem := attentionItem(t, res, 0)
	if approvalItem["id"] != "approval:a1:7" || approvalItem["kind"] != "approval" {
		t.Fatalf("approval item = %v", approvalItem)
	}
	if approvalItem["taskId"] != "th2" || approvalItem["updatedAt"] != "2026-12-09T04:00:00Z" {
		t.Fatalf("approval task = %v/%v, want th2/04:00", approvalItem["taskId"], approvalItem["updatedAt"])
	}
	if approvalItem["title"] != "ls -la" || approvalItem["summary"] != "Run ls" {
		t.Fatalf("approval text = %v/%v, want ls -la/Run ls", approvalItem["title"], approvalItem["summary"])
	}
	if approvalItem["messageId"] != nil {
		t.Fatalf("approval messageId = %v, want nil", approvalItem["messageId"])
	}
	if pictures, _ := approvalItem["pictures"].([]any); pictures == nil || len(pictures) != 0 {
		t.Fatalf("approval pictures = %v, want []", approvalItem["pictures"])
	}

	questionItem := attentionItem(t, res, 1)
	if questionItem["id"] != "prompt:a1:42" || questionItem["kind"] != "question" {
		t.Fatalf("question item = %v", questionItem)
	}
	if questionItem["taskId"] != nil || questionItem["updatedAt"] != nil {
		t.Fatalf("question task = %v/%v, want nil/nil (main thread)", questionItem["taskId"], questionItem["updatedAt"])
	}
	if questionItem["title"] != "Which package manager?" {
		t.Fatalf("question title = %v", questionItem["title"])
	}

	failedItem := attentionItem(t, res, 2)
	if failedItem["id"] != "thread:th3" || failedItem["kind"] != "failed" {
		t.Fatalf("failed item = %v", failedItem)
	}
	if failedItem["summary"] != "boom failed" || failedItem["messageId"] != "m3" {
		t.Fatalf("failed summary/message = %v/%v", failedItem["summary"], failedItem["messageId"])
	}
	if failedItem["title"] != "Failing" {
		t.Fatalf("failed title = %v, want task title", failedItem["title"])
	}
	pictures, _ := failedItem["pictures"].([]any)
	if len(pictures) != 2 {
		t.Fatalf("failed pictures = %v, want pic1+pic2 (file/dup dropped)", failedItem["pictures"])
	}
	first, _ := pictures[0].(map[string]any)
	if first["id"] != "pic1" || first["name"] != "a.png" || first["size"] != float64(10) ||
		first["mimeType"] != "image/png" || first["width"] != nil || first["height"] != nil {
		t.Fatalf("first picture = %v", first)
	}

	replyItem := attentionItem(t, res, 3)
	if replyItem["id"] != "thread:th5" || replyItem["kind"] != "reply" {
		t.Fatalf("reply item = %v", replyItem)
	}
	if replyItem["summary"] != "All done" || replyItem["messageId"] != "m5" {
		t.Fatalf("reply summary/message = %v/%v", replyItem["summary"], replyItem["messageId"])
	}
}

// TestAttentionQueueCap: the list stops at 100 items; waits alone
// (no finished threads) cap without pulling threads in.
func TestAttentionQueueCap(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	src := &fakePendingInputSource{}
	for i := 0; i < 105; i++ {
		src.holds = append(src.holds, questionHold(fmt.Sprintf("%d", i+1), "a1"))
	}
	router := attentionFixture(t, store, src)
	res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("cap list status = %d, want 200", res.Status)
	}
	items, _ := pendingBodyMap(t, res)["items"].([]any)
	if len(items) != 100 {
		t.Fatalf("items = %d, want cap 100", len(items))
	}
}

// TestAttentionQueuePeerGate: a peer without the capability gets
// the honest 400; with it (or the local socket) the list serves. A
// non-empty body is refused.
func TestAttentionQueuePeerGate(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	router := attentionFixture(t, store, &fakePendingInputSource{holds: []*acp.PendingRequest{questionHold("1", "a1")}})
	ctx := context.Background()

	noCaps := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: []string{}}
	if res := router.DispatchPeer(ctx, "POST", AttentionQueueListRoute, noCaps, json.RawMessage(`{}`)); res.Status != 400 {
		t.Errorf("no-cap status = %d, want 400", res.Status)
	}
	withCaps := noCaps
	withCaps.Capabilities = []string{AttentionQueueCapability}
	if res := router.DispatchPeer(ctx, "POST", AttentionQueueListRoute, withCaps, json.RawMessage(`{}`)); res.Status != 200 {
		t.Errorf("with-cap status = %d, want 200", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{}`); res.Status != 200 {
		t.Errorf("local status = %d, want 200", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", AttentionQueueListRoute, `{"x":1}`); res.Status != 400 {
		t.Errorf("non-empty body status = %d, want 400", res.Status)
	}
}
