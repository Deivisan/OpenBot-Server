package teamapi

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

// welcomeNamingFakeSource is a WelcomeNamingSource +
// NamingStartDriver + AgentWelcomeDriver fake for the projection
// wiring tests: pending sets are plain maps the test flips, and the
// naming start seam records its calls (and pends its task, like the
// real pipeline registers before the first turn).
type welcomeNamingFakeSource struct {
	naming  map[string]bool
	welcome map[string]bool

	startCalls   []string
	promoteCalls []string
}

func newWelcomeNamingFakeSource() *welcomeNamingFakeSource {
	return &welcomeNamingFakeSource{
		naming:  map[string]bool{},
		welcome: map[string]bool{},
	}
}

func (f *welcomeNamingFakeSource) IsNamingPending(taskID string) bool {
	return f.naming[taskID]
}

func (f *welcomeNamingFakeSource) IsWelcomePending(agentID string) bool {
	return f.welcome[agentID]
}

func (f *welcomeNamingFakeSource) StartTaskWithNaming(_ context.Context, agentID, _, _ string) (Task, error) {
	f.startCalls = append(f.startCalls, agentID)
	f.naming["task-named"] = true
	return Task{
		ID: "task-named", AgentID: agentID, ThreadID: "th-named", Origin: "user",
		Title: "opening text", State: "idle", QueuedMessages: []any{},
		CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z",
	}, nil
}

func (f *welcomeNamingFakeSource) PromoteQueuedWithNaming(_ context.Context, agentID, deliveryID string) (Task, error) {
	f.promoteCalls = append(f.promoteCalls, deliveryID)
	f.naming["task-promoted"] = true
	return Task{
		ID: "task-promoted", AgentID: agentID, ThreadID: "th-promoted", Origin: "user",
		Title: "queued text", State: "idle", QueuedMessages: []any{},
		CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z",
	}, nil
}

func (f *welcomeNamingFakeSource) DeliverWelcome(_ context.Context, agentID, _ string) (string, bool, error) {
	f.welcome[agentID] = true
	return "turn-welcome", false, nil
}

func (f *welcomeNamingFakeSource) SkipWelcome(agentID string) bool {
	if !f.welcome[agentID] {
		return false
	}
	delete(f.welcome, agentID)
	return true
}

// pendingOnlySource implements WelcomeNamingSource but NOT the
// naming start seam: WithWelcomeNaming must then wrap (not replace)
// the start handlers and announce nothing.
type pendingOnlySource struct{ inner *welcomeNamingFakeSource }

func (s pendingOnlySource) IsNamingPending(taskID string) bool {
	return s.inner.IsNamingPending(taskID)
}
func (s pendingOnlySource) IsWelcomePending(agentID string) bool {
	return s.inner.IsWelcomePending(agentID)
}

func welcomeNamingRouter(t *testing.T, src WelcomeNamingSource) (*Router, *fakeTurnDriver) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	store.addThread("a1", "th1", "First chat")
	driver := &fakeTurnDriver{
		activeQueuesFn: func(_ context.Context, _ []string) (any, error) {
			return map[string]any{
				"queues": []any{
					map[string]any{"agentId": "a1", "deliveries": []any{}},
					map[string]any{"agentId": "a2", "deliveries": []any{}},
				},
				"omitted": []any{},
			}, nil
		},
		queueEditFn: func(_ context.Context, agentID string, _ QueueEditRequest) (any, error) {
			return map[string]any{"agentId": agentID, "deliveries": []any{}}, nil
		},
	}
	router := NewRouter(store, "test")
	router.WithTurnDriver(driver)
	if announced := router.WithWelcomeNaming(src); announced != nil {
		_ = announced
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithWelcomeNaming: %v", err)
	}
	return router, driver
}

func tasksFromBody(t *testing.T, res Result) []map[string]any {
	t.Helper()
	body := decodeBody(t, res.Body)
	tasks, _ := body["tasks"].([]any)
	out := make([]map[string]any, 0, len(tasks))
	for _, entry := range tasks {
		if task, ok := entry.(map[string]any); ok {
			out = append(out, task)
		}
	}
	return out
}

func TestWithWelcomeNamingAnnouncesNamingOnly(t *testing.T) {
	src := newWelcomeNamingFakeSource()
	router, _ := welcomeNamingRouter(t, src)
	caps := router.Capabilities()
	contains := func(name string) bool {
		for _, cap := range caps {
			if cap == name {
				return true
			}
		}
		return false
	}
	if !contains(AgentThreadNamingCapability) {
		t.Fatalf("capabilities = %v, want %s announced (pipeline reachable via the swapped start handler)", caps, AgentThreadNamingCapability)
	}
	// No live welcome caller exists (no agent-creation route on this
	// host), so neither welcome capability may be announced yet.
	if contains(AgentWelcomeCapability) || contains(QueueWelcomeCapability) {
		t.Fatalf("capabilities = %v, want welcome capabilities unannounced until the creation caller lands", caps)
	}
}

func TestWithWelcomeNamingWithoutSeamAnnouncesNothing(t *testing.T) {
	inner := newWelcomeNamingFakeSource()
	router, driver := welcomeNamingRouter(t, pendingOnlySource{inner: inner})
	for _, cap := range router.Capabilities() {
		if cap == AgentThreadNamingCapability {
			t.Fatalf("naming announced without the start seam; the flag could never be produced")
		}
	}
	// The plain start handler must still serve (wrapped, not replaced).
	res := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi"}`)
	if res.Status != 200 {
		t.Fatalf("start status = %d, want 200 through the wrapped plain handler", res.Status)
	}
	found := false
	for _, call := range driver.calls {
		if call == "start" {
			found = true
		}
	}
	if !found {
		t.Fatalf("driver calls = %v, want the plain StartTask used", driver.calls)
	}
}

func TestWelcomeNamingProjections(t *testing.T) {
	src := newWelcomeNamingFakeSource()
	src.naming["th1"] = true
	src.welcome["a1"] = true
	router, driver := welcomeNamingRouter(t, src)

	// Tasks list: naming:true rides the pending task (local peer).
	res := dispatchJSON(t, router, "POST", "/v1/agent-tasks/list", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	}
	tasks := tasksFromBody(t, res)
	if len(tasks) != 1 || tasks[0]["naming"] != true {
		t.Fatalf("list tasks = %v, want the pending task with naming:true", tasks)
	}

	// A peer that did not claim agent-thread-naming-v1 never sees it.
	peer := PeerContext{SessionID: "s", MemberID: "m", Protocol: 10, Capabilities: []string{}}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-tasks/list", peer, json.RawMessage(`{"agentId":"a1"}`))
	tasks = tasksFromBody(t, res)
	if _, present := tasks[0]["naming"]; present {
		t.Fatalf("naming leaked to a peer without the capability: %v", tasks[0])
	}

	// Start goes through the naming seam, not the plain driver start,
	// and its answer carries naming:true.
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hello there"}`)
	if res.Status != 200 {
		t.Fatalf("start status = %d, want 200", res.Status)
	}
	if len(src.startCalls) != 1 {
		t.Fatalf("naming start calls = %v, want exactly one seam call", src.startCalls)
	}
	for _, call := range driver.calls {
		if call == "start" {
			t.Fatalf("plain StartTask called alongside the seam: calls = %v", driver.calls)
		}
	}
	if body := decodeBody(t, res.Body); body["naming"] != true || body["id"] != "task-named" {
		t.Fatalf("start answer = %v, want naming:true on task-named", body)
	}

	// From-queued-message likewise.
	res = dispatchJSON(t, router, "POST", "/v1/agent-tasks/from-queued-message", `{"agentId":"a1","deliveryId":"d1"}`)
	if res.Status != 200 {
		t.Fatalf("promote status = %d, want 200", res.Status)
	}
	if len(src.promoteCalls) != 1 || src.promoteCalls[0] != "d1" {
		t.Fatalf("promote calls = %v, want [d1]", src.promoteCalls)
	}
	if body := decodeBody(t, res.Body); body["naming"] != true {
		t.Fatalf("promote answer = %v, want naming:true", body)
	}

	// Active queues: welcome:true only on the pending agent's entry.
	res = dispatchJSON(t, router, "POST", "/v1/agent-active-queues/list", `{}`)
	body := decodeBody(t, res.Body)
	queues, _ := body["queues"].([]any)
	if len(queues) != 2 {
		t.Fatalf("queues = %v, want two entries", queues)
	}
	first, _ := queues[0].(map[string]any)
	second, _ := queues[1].(map[string]any)
	if first["welcome"] != true {
		t.Fatalf("a1 queue = %v, want welcome:true", first)
	}
	if _, present := second["welcome"]; present {
		t.Fatalf("a2 queue = %v, want no welcome key", second)
	}

	// Protocol 9 peer: never welcome (supportsQueueWelcome floor).
	oldPeer := PeerContext{SessionID: "s", MemberID: "m", Protocol: 9, Capabilities: []string{QueueWelcomeCapability}}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agent-active-queues/list", oldPeer, json.RawMessage(`{}`))
	body = decodeBody(t, res.Body)
	queues, _ = body["queues"].([]any)
	first, _ = queues[0].(map[string]any)
	if _, present := first["welcome"]; present {
		t.Fatalf("welcome leaked to a protocol 9 peer: %v", first)
	}

	// Queue/edit answers gain welcome:true for a claiming peer.
	editPeer := PeerContext{
		SessionID: "s", MemberID: "m", Protocol: 10,
		Capabilities: []string{QueueEditCapability, QueueWelcomeCapability},
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/queue/edit", editPeer,
		json.RawMessage(`{"action":"begin","deliveryId":"d1","editId":"e1"}`))
	if res.Status != 200 {
		t.Fatalf("queue/edit status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	if body := decodeBody(t, res.Body); body["welcome"] != true {
		t.Fatalf("queue/edit answer = %v, want welcome:true", body)
	}
}

func TestWithAgentWelcomeFlipsBothEntries(t *testing.T) {
	src := newWelcomeNamingFakeSource()
	router, _ := welcomeNamingRouter(t, src)
	announced := router.WithAgentWelcome(src)
	if !reflect.DeepEqual(announced, []string{AgentWelcomeCapability, QueueWelcomeCapability}) {
		t.Fatalf("WithAgentWelcome announced %v, want both welcome capabilities", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentWelcome: %v", err)
	}
	caps := router.Capabilities()
	for _, want := range []string{AgentWelcomeCapability, QueueWelcomeCapability, AgentThreadNamingCapability} {
		found := false
		for _, cap := range caps {
			if cap == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("capabilities = %v, want %s (with WithAgentWelcome called)", caps, want)
		}
	}
	if got := router.WithAgentWelcome(nil); got != nil {
		t.Fatalf("WithAgentWelcome(nil) = %v, want nil", got)
	}
}

func TestApplyQueueWelcomeForPeerGates(t *testing.T) {
	snapshot := map[string]any{"agentId": "a1", "deliveries": []any{}}
	claiming := PeerContext{Protocol: 10, Capabilities: []string{QueueWelcomeCapability}}

	got := ApplyQueueWelcomeForPeer(snapshot, true, claiming)
	m, ok := got.(map[string]any)
	if !ok || m["welcome"] != true {
		t.Fatalf("claiming peer snapshot = %v (%T), want welcome:true decoded", got, got)
	}
	// Never a false flag, and no pending welcome leaves the typed
	// body untouched (the ApplyQueueHoldForPeer precedent).
	if got := ApplyQueueWelcomeForPeer(snapshot, false, claiming); !reflect.DeepEqual(got, any(snapshot)) {
		t.Fatalf("no-pending snapshot changed: %v", got)
	}
	if got := ApplyQueueWelcomeForPeer(snapshot, true, PeerContext{Protocol: 10, Capabilities: []string{}}); !reflect.DeepEqual(got, any(snapshot)) {
		t.Fatalf("non-claiming peer snapshot changed: %v", got)
	}
	// A body without a deliveries array is not a queue snapshot.
	other := map[string]any{"agentId": "a1", "threads": []any{}}
	if got := ApplyQueueWelcomeForPeer(other, true, claiming); !reflect.DeepEqual(got, any(other)) {
		t.Fatalf("thread-queue-shaped body changed: %v", got)
	}

	event := map[string]any{
		"type":     "queue-changed",
		"snapshot": map[string]any{"agentId": "a1", "deliveries": []any{}},
	}
	wired := WireQueueEventWelcomeForPeer(event, true, claiming)
	m, _ = wired.(map[string]any)
	snap, _ := m["snapshot"].(map[string]any)
	if snap["welcome"] != true {
		t.Fatalf("queue-changed snapshot = %v, want welcome:true", snap)
	}
	if got := WireQueueEventWelcomeForPeer(event, false, claiming); !reflect.DeepEqual(got, any(event)) {
		t.Fatalf("no-pending event changed: %v", got)
	}
}

func TestWelcomeNamingStoreVerbs(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()

	has, err := sqlStore.HasWelcomeMessage(ctx, "th1")
	if err != nil || has {
		t.Fatalf("HasWelcomeMessage before welcome = (%v, %v), want (false, nil)", has, err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (message_id, thread_id, turn_id, author, status, item_type, created_at, ordinal, message_json, last_event_sequence)
		 VALUES ('mw', 'th1', 'tw', 'user', 'completed', 'agent_welcome', '2026-12-08T00:03:00Z', 9, '{"text":"setup"}', 0)`); err != nil {
		t.Fatalf("seed welcome message: %v", err)
	}
	has, err = sqlStore.HasWelcomeMessage(ctx, "th1")
	if err != nil || !has {
		t.Fatalf("HasWelcomeMessage after welcome = (%v, %v), want (true, nil)", has, err)
	}

	info, found, err := sqlStore.ThreadNamingInfo(ctx, "a1", "th1")
	if err != nil || !found {
		t.Fatalf("ThreadNamingInfo = (%+v, %v, %v)", info, found, err)
	}
	if info.Origin != "user" || info.TitleSource != "auto" || info.Branch || info.RoutineID != "" || info.Closed {
		t.Fatalf("naming info = %+v, want user/auto, no branch/routine, open", info)
	}
	if _, found, err := sqlStore.ThreadNamingInfo(ctx, "a1", "missing"); err != nil || found {
		t.Fatalf("ThreadNamingInfo missing = (found=%v, %v), want (false, nil)", found, err)
	}

	taskID, threadID, err := sqlStore.CreateTaskAutoTitled(ctx, "a1", "First line title")
	if err != nil {
		t.Fatalf("CreateTaskAutoTitled: %v", err)
	}
	if info, found, err := sqlStore.ThreadNamingInfo(ctx, "a1", threadID); err != nil || !found ||
		info.TitleSource != "auto" || info.Title != "First line title" {
		t.Fatalf("auto task info = (%+v, %v, %v), want auto-titled row", info, found, err)
	}
	if err := sqlStore.NameThreadAutomatically(ctx, threadID, "Pipeline title"); err != nil {
		t.Fatalf("NameThreadAutomatically: %v", err)
	}
	task, err := sqlStore.TaskRow(ctx, "a1", taskID)
	if err != nil || task.Title != "Pipeline title" {
		t.Fatalf("TaskRow after naming = (%+v, %v), want the pipeline title", task, err)
	}
}
