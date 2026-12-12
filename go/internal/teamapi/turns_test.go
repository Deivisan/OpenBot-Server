package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeTurnDriver is a TurnDriver for seam tests: each method calls its
// func field when set, else answers a canned value.
type fakeTurnDriver struct {
	startTaskFn            func(ctx context.Context, agentID, text, clientMessageID string) (Task, error)
	sendTaskFn             func(ctx context.Context, agentID, taskID, text, clientMessageID string) (map[string]any, error)
	stopTaskFn             func(ctx context.Context, agentID, taskID string) error
	closeTaskFn            func(ctx context.Context, agentID, taskID string) error
	sendMessageFn          func(ctx context.Context, agentID, text string, timeout time.Duration) (string, string, string, error)
	sendMessageWithFilesFn func(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (string, string, string, error)
	interruptFn            func(agentID string) bool
	queueListFn            func(ctx context.Context, agentID string) (any, error)
	queueReorderFn         func(ctx context.Context, agentID, taskID string, deliveryIDs []string) error
	queueUpdateFn          func(ctx context.Context, agentID, deliveryID, text string, keep, drafts []string) error
	queueEditFn            func(ctx context.Context, agentID string, req QueueEditRequest) (any, error)
	activeQueuesFn         func(ctx context.Context, agentIDs []string) (any, error)
	promoteQueuedFn        func(ctx context.Context, agentID, deliveryID string) (Task, error)

	lastText     string
	lastTimeout  time.Duration
	lastDraftIDs []string
	lastKeepIDs  []string
	lastEditReq  QueueEditRequest
	calls        []string
}

func (f *fakeTurnDriver) record(call string) { f.calls = append(f.calls, call) }

func (f *fakeTurnDriver) StartTask(ctx context.Context, agentID, text, clientMessageID string) (Task, error) {
	f.record("start")
	f.lastText = text
	if f.startTaskFn != nil {
		return f.startTaskFn(ctx, agentID, text, clientMessageID)
	}
	return Task{ID: "task-1", AgentID: agentID, ThreadID: "th-1", Origin: "user", Title: text, State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z"}, nil
}

func (f *fakeTurnDriver) SendTask(ctx context.Context, agentID, taskID, text, clientMessageID string) (map[string]any, error) {
	f.record("send")
	if f.sendTaskFn != nil {
		return f.sendTaskFn(ctx, agentID, taskID, text, clientMessageID)
	}
	return map[string]any{"messageId": "turn-1", "deliveries": []any{map[string]any{"id": "d-1", "recipientAgentId": agentID, "status": "completed", "position": 1}}}, nil
}

func (f *fakeTurnDriver) StopTask(ctx context.Context, agentID, taskID string) error {
	f.record("stop")
	if f.stopTaskFn != nil {
		return f.stopTaskFn(ctx, agentID, taskID)
	}
	return nil
}

func (f *fakeTurnDriver) CloseTask(ctx context.Context, agentID, taskID string) error {
	f.record("close")
	if f.closeTaskFn != nil {
		return f.closeTaskFn(ctx, agentID, taskID)
	}
	return nil
}

func (f *fakeTurnDriver) StartChatMessage(_ context.Context, _, text string, draftIDs []string, timeout time.Duration) (string, error) {
	f.record("messages-start")
	f.lastText = text
	f.lastTimeout = timeout
	f.lastDraftIDs = draftIDs
	return "turn-1", nil
}

func (f *fakeTurnDriver) SendMessage(ctx context.Context, agentID, text string, timeout time.Duration) (string, string, string, error) {
	f.record("messages")
	f.lastTimeout = timeout
	if f.sendMessageFn != nil {
		return f.sendMessageFn(ctx, agentID, text, timeout)
	}
	return "turn-1", "completed", "hello", nil
}

func (f *fakeTurnDriver) SendMessageWithFiles(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (string, string, string, error) {
	f.record("messages-with-files")
	f.lastTimeout = timeout
	f.lastDraftIDs = draftIDs
	if f.sendMessageWithFilesFn != nil {
		return f.sendMessageWithFilesFn(ctx, agentID, text, draftIDs, timeout)
	}
	return "turn-1", "completed", "hello", nil
}

func (f *fakeTurnDriver) Interrupt(agentID string) bool {
	f.record("interrupt")
	if f.interruptFn != nil {
		return f.interruptFn(agentID)
	}
	return true
}

func (f *fakeTurnDriver) QueueList(ctx context.Context, agentID string) (any, error) {
	f.record("queue-list")
	if f.queueListFn != nil {
		return f.queueListFn(ctx, agentID)
	}
	return map[string]any{"agentId": agentID, "threads": []any{}}, nil
}

func (f *fakeTurnDriver) QueueReorder(ctx context.Context, agentID, taskID string, deliveryIDs []string) error {
	f.record("queue-reorder")
	if f.queueReorderFn != nil {
		return f.queueReorderFn(ctx, agentID, taskID, deliveryIDs)
	}
	return nil
}

func (f *fakeTurnDriver) QueueUpdate(ctx context.Context, agentID, deliveryID, text string, keep, drafts []string) error {
	f.record("queue-update")
	f.lastText = text
	f.lastKeepIDs = keep
	f.lastDraftIDs = drafts
	if f.queueUpdateFn != nil {
		return f.queueUpdateFn(ctx, agentID, deliveryID, text, keep, drafts)
	}
	return nil
}

func (f *fakeTurnDriver) QueueEdit(ctx context.Context, agentID string, req QueueEditRequest) (any, error) {
	f.record("queue-edit")
	f.lastEditReq = req
	if f.queueEditFn != nil {
		return f.queueEditFn(ctx, agentID, req)
	}
	return map[string]any{"agentId": agentID, "botId": agentID, "deliveries": []any{}}, nil
}

func (f *fakeTurnDriver) ActiveQueues(ctx context.Context, agentIDs []string) (any, error) {
	f.record("active-queues")
	if f.activeQueuesFn != nil {
		return f.activeQueuesFn(ctx, agentIDs)
	}
	return map[string]any{"queues": []any{}, "omitted": []any{}}, nil
}

func (f *fakeTurnDriver) PromoteQueued(ctx context.Context, agentID, deliveryID string) (Task, error) {
	f.record("promote")
	if f.promoteQueuedFn != nil {
		return f.promoteQueuedFn(ctx, agentID, deliveryID)
	}
	return Task{ID: "task-2", AgentID: agentID, ThreadID: "th-2", Origin: "user", Title: "promoted", State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z"}, nil
}

func wiredTurnRouter(t *testing.T, driver TurnDriver) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithTurnDriver(driver)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithTurnDriver: %v", err)
	}
	return router
}

func dispatchJSON(t *testing.T, router *Router, method, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), method, path, json.RawMessage(body))
}

func TestTurnRoutesHonest400BeforeWiring(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, path := range []string{
		"/v1/agent-tasks/start", "/v1/agent-tasks/send", "/v1/agent-tasks/stop",
		"/v1/agent-thread-queue/list", "/v1/agent-thread-queue/reorder",
		"/v1/agents/a1/queue/update", "/v1/agents/a1/queue/edit",
		"/v1/agent-active-queues/list", "/v1/agent-tasks/from-queued-message",
		"/v1/agents/a1/messages", "/v1/agents/a1/interrupt",
	} {
		res := dispatchJSON(t, router, "POST", path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want 400 before wiring", path, res.Status)
		}
	}
	for _, cap := range []string{"agent-tasks-v1", "agent-thread-queue-v1", "agent-active-queues-v1", "agent-queue-task-v1", "queue-edit-v1"} {
		for _, got := range router.Capabilities() {
			if got == cap {
				t.Errorf("capability %q announced before wiring", cap)
			}
		}
	}
}

func TestWithTurnDriverAnnouncesCapabilities(t *testing.T) {
	router := wiredTurnRouter(t, &fakeTurnDriver{})
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range []string{"agent-tasks-v1", "agent-thread-queue-v1", "agent-active-queues-v1", "agent-queue-task-v1", "queue-edit-v1"} {
		if !announced[cap] {
			t.Errorf("capabilities %v: %s not announced after WithTurnDriver", router.Capabilities(), cap)
		}
	}
}

func TestTurnDriverTaskRoutes(t *testing.T) {
	driver := &fakeTurnDriver{}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"  hi  "}`)
	if res.Status != 200 {
		t.Fatalf("start status = %d, want 200 (%v)", res.Status, res.Body)
	}
	task, ok := res.Body.(Task)
	if !ok {
		t.Fatalf("start body = %T, want Task", res.Body)
	}
	if task.ID != "task-1" || task.Title != "hi" {
		t.Fatalf("start task = %+v, want trimmed text as title", task)
	}
	if driver.lastText != "hi" {
		t.Fatalf("driver got text %q, want trimmed hi", driver.lastText)
	}

	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/send", `{"agentId":"a1","taskId":"task-1","text":"again"}`)
	if res.Status != 200 {
		t.Fatalf("send status = %d, want 200 (%v)", res.Status, res.Body)
	}
	receipt, ok := res.Body.(map[string]any)
	if !ok || receipt["messageId"] != "turn-1" {
		t.Fatalf("send body = %+v, want the receipt", res.Body)
	}

	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/stop", `{"agentId":"a1","taskId":"task-1"}`)
	if res.Status != 200 {
		t.Fatalf("stop status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if body, ok := res.Body.(map[string]any); !ok || len(body) != 0 {
		t.Fatalf("stop body = %+v, want {}", res.Body)
	}
}

func TestTurnDriverTaskDecodeErrors(t *testing.T) {
	router := wiredTurnRouter(t, &fakeTurnDriver{})
	cases := []struct {
		name string
		path string
		body string
	}{
		{"empty text", "/v1/agent-tasks/start", `{"agentId":"a1","text":"   "}`},
		{"missing text", "/v1/agent-tasks/start", `{"agentId":"a1"}`},
		{"extra key", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi","nope":1}`},
		{"bad agent id", "/v1/agent-tasks/start", `{"agentId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","text":"hi"}`},
		{"send missing task", "/v1/agent-tasks/send", `{"agentId":"a1","text":"hi"}`},
		{"stop missing task", "/v1/agent-tasks/stop", `{"agentId":"a1"}`},
	}
	for _, tc := range cases {
		res := dispatchJSON(t, router, "POST", tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400", tc.name, res.Status)
		}
		if body, ok := res.Body.(map[string]any); ok {
			if errObj, ok := body["error"].(map[string]any); ok && errObj["code"] != "invalid_request" {
				t.Errorf("%s: error code = %v, want invalid_request", tc.name, errObj["code"])
			}
		}
	}
}

func TestTurnDriverErrorMapping(t *testing.T) {
	driver := &fakeTurnDriver{
		startTaskFn: func(ctx context.Context, agentID, text, clientMessageID string) (Task, error) {
			return Task{}, ErrAgentNotFound
		},
		sendTaskFn: func(ctx context.Context, agentID, taskID, text, clientMessageID string) (map[string]any, error) {
			return nil, ErrTurnBusy
		},
		stopTaskFn: func(ctx context.Context, agentID, taskID string) error {
			return ErrTaskNotFound
		},
		promoteQueuedFn: func(ctx context.Context, agentID, deliveryID string) (Task, error) {
			return Task{}, ErrDeliveryNotFound
		},
	}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"nope","text":"hi"}`)
	if res.Status != 404 {
		t.Errorf("unknown agent start status = %d, want 404", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/send", `{"agentId":"a1","taskId":"t1","text":"hi"}`)
	if res.Status != 409 {
		t.Errorf("busy send status = %d, want 409", res.Status)
	}
	if body, ok := res.Body.(map[string]any); ok {
		if errObj, ok := body["error"].(map[string]any); ok && errObj["code"] != "turn_busy" {
			t.Errorf("busy send error code = %v, want turn_busy", errObj["code"])
		}
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/stop", `{"agentId":"a1","taskId":"nope"}`)
	if res.Status != 404 {
		t.Errorf("unknown task stop status = %d, want 404", res.Status)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/from-queued-message", `{"agentId":"a1","deliveryId":"nope"}`)
	if res.Status != 404 {
		t.Errorf("unknown delivery promote status = %d, want 404", res.Status)
	}
}

func TestQueueUpdateRoute(t *testing.T) {
	driver := &fakeTurnDriver{}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/queue/update",
		`{"deliveryId":"d1","text":"edited","keepAttachmentIds":["a1"],"attachmentDraftIds":["n1"]}`)
	if res.Status != 200 {
		t.Fatalf("queue update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if body, ok := res.Body.(map[string]any); !ok || len(body) != 0 {
		t.Fatalf("queue update body = %+v, want {}", res.Body)
	}
	if len(driver.calls) == 0 || driver.calls[len(driver.calls)-1] != "queue-update" {
		t.Fatalf("calls = %v, want queue-update last", driver.calls)
	}
	if driver.lastText != "edited" || len(driver.lastKeepIDs) != 1 || driver.lastKeepIDs[0] != "a1" ||
		len(driver.lastDraftIDs) != 1 || driver.lastDraftIDs[0] != "n1" {
		t.Fatalf("driver args = text %q keep %v drafts %v, want edited [a1] [n1]",
			driver.lastText, driver.lastKeepIDs, driver.lastDraftIDs)
	}

	// The exact codec requires all four keys.
	for _, body := range []string{
		`{"deliveryId":"d1","text":"x","keepAttachmentIds":[]}`,
		`{"deliveryId":"d1","text":"x","attachmentDraftIds":[]}`,
		`{"deliveryId":"d1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[],"extra":1}`,
		`{"deliveryId":"d1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":"n1"}`,
	} {
		if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/queue/update", body); res.Status != 400 {
			t.Errorf("body %s status = %d, want 400", body, res.Status)
		}
	}
	// 11 draft ids break the contract bound.
	var sb strings.Builder
	sb.WriteString(`{"deliveryId":"d1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[`)
	for i := 0; i < 11; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`"n"`)
	}
	sb.WriteString(`]}`)
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/queue/update", sb.String()); res.Status != 400 {
		t.Errorf("11 draftIds status = %d, want 400", res.Status)
	}
	// A bad agent id in the path is 400; empty text rides through to
	// the driver (it decides the empty-text rule, since keep counts).
	if res := dispatchJSON(t, router, "POST", "/v1/agents/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/queue/update",
		`{"deliveryId":"d1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[]}`); res.Status != 400 {
		t.Errorf("bad agentId status = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/queue/update",
		`{"deliveryId":"d1","text":"","keepAttachmentIds":[],"attachmentDraftIds":[]}`); res.Status != 200 {
		t.Errorf("empty text status = %d, want 200 (driver decides)", res.Status)
	}
	// A driver error passes through with its status.
	driver.queueUpdateFn = func(ctx context.Context, agentID, deliveryID, text string, keep, drafts []string) error {
		return ErrDeliveryNotFound
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agents/a1/queue/update",
		`{"deliveryId":"nope","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[]}`); res.Status != 404 {
		t.Errorf("unknown delivery status = %d, want 404", res.Status)
	}
}

func TestQueueEditRoute(t *testing.T) {
	driver := &fakeTurnDriver{}
	router := wiredTurnRouter(t, driver)
	peer := PeerContext{SessionID: "sess-1", MemberID: "member-1", Protocol: 10, Capabilities: []string{QueueEditCapability}}
	dispatch := func(body string) Result {
		return router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/queue/edit", peer, json.RawMessage(body))
	}

	// begin decodes to the driver and answers the snapshot through.
	res := dispatch(`{"action":"begin","deliveryId":"d1","editId":"e1"}`)
	if res.Status != 200 {
		t.Fatalf("begin status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(driver.calls) == 0 || driver.calls[len(driver.calls)-1] != "queue-edit" {
		t.Fatalf("calls = %v, want queue-edit last", driver.calls)
	}
	if req := driver.lastEditReq; req.Action != QueueEditBegin || req.DeliveryID != "d1" || req.EditID != "e1" {
		t.Fatalf("driver request = %+v, want begin d1/e1", req)
	}
	if body, ok := res.Body.(map[string]any); !ok || body["agentId"] != "a1" {
		t.Fatalf("begin body = %v, want the snapshot", res.Body)
	}

	// save decodes text + both attachment lists.
	if res := dispatch(`{"action":"save","deliveryId":"d1","editId":"e1","text":"edited","keepAttachmentIds":["a1"],"attachmentDraftIds":["n1"]}`); res.Status != 200 {
		t.Fatalf("save status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if req := driver.lastEditReq; req.Action != QueueEditSave || req.Text != "edited" || len(req.KeepAttachmentIDs) != 1 || req.KeepAttachmentIDs[0] != "a1" || len(req.AttachmentDraftIDs) != 1 || req.AttachmentDraftIDs[0] != "n1" {
		t.Fatalf("driver request = %+v, want save with keep [a1] drafts [n1]", req)
	}

	// retain-attachments decodes its draft list.
	if res := dispatch(`{"action":"retain-attachments","deliveryId":"d1","editId":"e1","attachmentDraftIds":["n1","n2"]}`); res.Status != 200 {
		t.Fatalf("retain status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if req := driver.lastEditReq; req.Action != QueueEditRetain || len(req.AttachmentDraftIDs) != 2 {
		t.Fatalf("driver request = %+v, want retain with 2 drafts", req)
	}

	// The peer gate: no peer is 401, protocol < 3 is 400, a peer
	// without the capability is 400 (Bun queueEditUnsupported).
	if res := router.Dispatch(context.Background(), "POST", "/v1/agents/a1/queue/edit", json.RawMessage(`{"action":"begin","deliveryId":"d1","editId":"e1"}`)); res.Status != 401 {
		t.Errorf("no peer status = %d, want 401", res.Status)
	}
	oldPeer := PeerContext{SessionID: "sess-1", MemberID: "member-1", Protocol: 2, Capabilities: []string{QueueEditCapability}}
	if res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/queue/edit", oldPeer, json.RawMessage(`{"action":"begin","deliveryId":"d1","editId":"e1"}`)); res.Status != 400 {
		t.Errorf("protocol 2 status = %d, want 400", res.Status)
	}
	noCapPeer := PeerContext{SessionID: "sess-1", MemberID: "member-1", Protocol: 10, Capabilities: []string{"agent-thread-queue-v1"}}
	if res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/queue/edit", noCapPeer, json.RawMessage(`{"action":"begin","deliveryId":"d1","editId":"e1"}`)); res.Status != 400 {
		t.Errorf("no capability status = %d, want 400", res.Status)
	}

	// Codec errors are 400: unknown action, missing edit id, retain
	// without its draft list, save without text, save with 11 ids.
	for _, body := range []string{
		`{"action":"hold","deliveryId":"d1","editId":"e1"}`,
		`{"action":"begin","deliveryId":"d1"}`,
		`{"action":"begin","deliveryId":"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","editId":"e1"}`,
		`{"action":"retain-attachments","deliveryId":"d1","editId":"e1"}`,
		`{"action":"save","deliveryId":"d1","editId":"e1","keepAttachmentIds":[],"attachmentDraftIds":[]}`,
		`{"action":"save","deliveryId":"d1","editId":"e1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":"n1"}`,
	} {
		if res := dispatch(body); res.Status != 400 {
			t.Errorf("body %s status = %d, want 400", body, res.Status)
		}
	}
	var sb strings.Builder
	sb.WriteString(`{"action":"save","deliveryId":"d1","editId":"e1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[`)
	for i := 0; i < 11; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`"n"`)
	}
	sb.WriteString(`]}`)
	if res := dispatch(sb.String()); res.Status != 400 {
		t.Errorf("11 draftIds status = %d, want 400", res.Status)
	}
	// A bad agent id in the path is 400.
	if res := router.DispatchPeer(context.Background(), "POST", "/v1/agents/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/queue/edit", peer, json.RawMessage(`{"action":"begin","deliveryId":"d1","editId":"e1"}`)); res.Status != 400 {
		t.Errorf("bad agentId status = %d, want 400", res.Status)
	}
	// A driver error passes through with its status.
	driver.queueEditFn = func(ctx context.Context, agentID string, req QueueEditRequest) (any, error) {
		return nil, &Error{Code: "conflict", Message: "Queue edit rejected: no open edit session for this edit id", Status: 409}
	}
	if res := dispatch(`{"action":"save","deliveryId":"d1","editId":"e1","text":"x","keepAttachmentIds":[],"attachmentDraftIds":[]}`); res.Status != 409 {
		t.Errorf("driver conflict status = %d, want 409", res.Status)
	}
}

func TestTurnDriverQueueRoutes(t *testing.T) {
	driver := &fakeTurnDriver{}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agent-thread-queue/list", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("queue list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-thread-queue/reorder", `{"agentId":"a1","taskId":"t1","deliveryIds":["d1","d2"]}`)
	if res.Status != 200 {
		t.Fatalf("queue reorder status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-active-queues/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("active queues status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-active-queues/list", ``)
	if res.Status != 200 {
		t.Fatalf("active queues empty body status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/from-queued-message", `{"agentId":"a1","deliveryId":"d1"}`)
	if res.Status != 200 {
		t.Fatalf("promote status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if task, ok := res.Body.(Task); !ok || task.ID != "task-2" {
		t.Fatalf("promote body = %+v, want the task", res.Body)
	}

	// 101 delivery ids break the contract bound.
	var sb strings.Builder
	sb.WriteString(`{"agentId":"a1","taskId":"t1","deliveryIds":[`)
	for i := 0; i < 101; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`"d"`)
	}
	sb.WriteString(`]}`)
	res = dispatchJSON(t, router, "POST", "/v1/agent-thread-queue/reorder", sb.String())
	if res.Status != 400 {
		t.Errorf("101 deliveryIds status = %d, want 400", res.Status)
	}
}

func TestTurnDriverMessagesRoute(t *testing.T) {
	driver := &fakeTurnDriver{}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi","timeout_s":5}`)
	if res.Status != 202 {
		t.Fatalf("messages status = %d, want 202 (%v)", res.Status, res.Body)
	}
	// Wire receipt (Bun 202 {messageId, deliveries}); the harness
	// {id,status,text} shape failed the phone's core response codec.
	body, ok := res.Body.(map[string]any)
	if !ok || body["messageId"] != "turn-1" {
		t.Fatalf("messages body = %+v, want receipt with messageId turn-1", res.Body)
	}
	deliveries, ok := body["deliveries"].([]any)
	if !ok || len(deliveries) != 1 {
		t.Fatalf("messages deliveries = %+v, want one delivery", body["deliveries"])
	}
	delivery, ok := deliveries[0].(map[string]any)
	if !ok || delivery["recipientBotId"] != "a1" || delivery["status"] != "completed" {
		t.Fatalf("messages delivery = %+v, want completed delivery to a1", deliveries[0])
	}
	if driver.lastTimeout != 5*time.Second {
		t.Fatalf("driver timeout = %v, want 5s", driver.lastTimeout)
	}

	// Attachment drafts go through SendMessageWithFiles, with the ids.
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi","attachmentDraftIds":["att-1","att-2"]}`)
	if res.Status != 202 {
		t.Errorf("attachments messages status = %d, want 202 (%v)", res.Status, res.Body)
	}
	if len(driver.calls) == 0 || driver.calls[len(driver.calls)-1] != "messages-with-files" {
		t.Errorf("attachments messages calls = %v, want messages-with-files last", driver.calls)
	}
	if len(driver.lastDraftIDs) != 2 || driver.lastDraftIDs[0] != "att-1" || driver.lastDraftIDs[1] != "att-2" {
		t.Errorf("draft ids = %v, want [att-1 att-2]", driver.lastDraftIDs)
	}
	// Empty text is allowed with drafts (contract parity).
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"","attachmentDraftIds":["att-1"]}`)
	if res.Status != 202 {
		t.Errorf("empty text with drafts status = %d, want 202 (%v)", res.Status, res.Body)
	}
	// 11 draft ids break the contract bound.
	var sb strings.Builder
	sb.WriteString(`{"text":"hi","attachmentDraftIds":[`)
	for i := 0; i < 11; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`"att"`)
	}
	sb.WriteString(`]}`)
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", sb.String())
	if res.Status != 400 {
		t.Errorf("11 draftIds status = %d, want 400", res.Status)
	}
	// A malformed draft id is invalid.
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi","attachmentDraftIds":["dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"]}`)
	if res.Status != 400 {
		t.Errorf("malformed draftId status = %d, want 400", res.Status)
	}
	// A driver attachment error passes through with its status.
	driver.sendMessageWithFilesFn = func(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (string, string, string, error) {
		return "", "", "", ErrAttachmentNotFound
	}
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi","attachmentDraftIds":["att-1"]}`)
	if res.Status != 404 {
		t.Errorf("unknown draft status = %d, want 404 (%v)", res.Status, res.Body)
	}
	// A fractional timeout is invalid.
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi","timeout":1.5}`)
	if res.Status != 400 {
		t.Errorf("fractional timeout status = %d, want 400", res.Status)
	}
	// A failed turn answers 500, never a shape.
	driver.sendMessageFn = func(ctx context.Context, agentID, text string, timeout time.Duration) (string, string, string, error) {
		return "turn-9", "failed", "", errors.New("turn failed")
	}
	res = dispatchJSON(t, router, "POST", "/v1/agents/a1/messages", `{"text":"hi"}`)
	if res.Status != 500 {
		t.Errorf("failed turn messages status = %d, want 500", res.Status)
	}
}

func TestTurnDriverInterruptRoute(t *testing.T) {
	driver := &fakeTurnDriver{interruptFn: func(agentID string) bool { return agentID == "a1" }}
	router := wiredTurnRouter(t, driver)

	res := dispatchJSON(t, router, "POST", "/v1/agents/a1/interrupt", `{}`)
	if res.Status != 200 {
		t.Fatalf("interrupt status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok || body["cancelled"] != true {
		t.Fatalf("interrupt body = %+v, want {cancelled:true}", res.Body)
	}
	// No agent-existence check: a quiet agent is still 200.
	res = dispatchJSON(t, router, "POST", "/v1/agents/nope/interrupt", `{}`)
	if res.Status != 200 {
		t.Fatalf("interrupt unknown agent status = %d, want 200", res.Status)
	}
	body, _ = res.Body.(map[string]any)
	if body["cancelled"] != false {
		t.Fatalf("interrupt unknown agent body = %+v, want {cancelled:false}", res.Body)
	}
}
