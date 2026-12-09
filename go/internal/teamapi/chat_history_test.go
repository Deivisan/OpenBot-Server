package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Hermetic tests for the chat_history consolidation
// (chat_history_caps.go): announcement gates per capability, the
// clientMessageId dedupe wrapper over a fake turn driver, the
// direct-message honest seam, and the pure delta / file-request
// projectors. No network, no real userData, no real keys.

func chatHistoryAnnounced(t *testing.T, router *Router, name string) bool {
	t.Helper()
	for _, got := range router.Capabilities() {
		if got == name {
			return true
		}
	}
	return false
}

func TestChatHistoryAttachGates(t *testing.T) {
	// Bare attach on a turn-driver router: only the client-id
	// dedupe producer is complete (all three send handlers wrap).
	router := wiredTurnRouter(t, &fakeTurnDriver{})
	announced := router.WithChatHistoryCapabilities(ChatHistoryDeps{})
	if !chatHistoryAnnounced(t, router, ChatHistoryMessageClientIDCap) {
		t.Fatalf("message-client-id-v1 not announced after wrap: caps=%v result=%v", router.Capabilities(), announced)
	}
	for _, name := range []string{
		ChatHistoryCapability, ChatHistoryConversationDeltaCap,
		ChatHistoryDirectMessagesCapability, ChatHistoryChannelPictureCapability,
		ChatHistoryFileRequestIDCapability,
	} {
		if chatHistoryAnnounced(t, router, name) {
			t.Errorf("%s announced without its producer (caps=%v)", name, router.Capabilities())
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after bare attach: %v", err)
	}

	// Emitter + file-request claims flip exactly their own caps.
	router2 := wiredTurnRouter(t, &fakeTurnDriver{})
	router2.WithChatHistoryCapabilities(ChatHistoryDeps{
		ConversationDeltaEmitter: func(map[string]any) {},
		FileRequestID:            true,
	})
	if !chatHistoryAnnounced(t, router2, ChatHistoryConversationDeltaCap) {
		t.Error("conversation-delta-item-type-v1 not announced with emitter")
	}
	if !chatHistoryAnnounced(t, router2, ChatHistoryFileRequestIDCapability) {
		t.Error("file-request-id-v1 not announced with producer claim")
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate after claimed attach: %v", err)
	}

	// Without turn-driver handlers the wrap finds nothing and the
	// client-id cap stays off.
	router3 := NewRouter(newFakeStore(), "test")
	router3.WithChatHistoryCapabilities(ChatHistoryDeps{})
	if chatHistoryAnnounced(t, router3, ChatHistoryMessageClientIDCap) {
		t.Error("message-client-id-v1 announced without send handlers")
	}
	if err := router3.Validate(); err != nil {
		t.Fatalf("Validate bare router: %v", err)
	}
}

func TestChatHistoryChatHistoryCapGate(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	channels := NewChannelStore(db, channelAgentExists)
	ops := &convExtFakeOps{}

	// Full wiring: conv_ext routes served + seam + channels + ops.
	router := NewRouter(newFakeStore(), "test")
	router.WithConvExt(sqlStore, ConvExtDeps{Channels: channels, ContextOps: ops})
	announced := router.WithChatHistoryCapabilities(ChatHistoryDeps{
		Store: sqlStore, Channels: channels, ContextOps: ops,
	})
	if !chatHistoryAnnounced(t, router, ChatHistoryCapability) {
		t.Fatalf("chat-history-v1 not announced with full wiring (result=%v caps=%v)", announced, router.Capabilities())
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate full wiring: %v", err)
	}

	// Without ContextOps the channel routes cannot complete:
	// unannounced even though the routes exist.
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithConvExt(sqlStore, ConvExtDeps{Channels: channels})
	router2.WithChatHistoryCapabilities(ChatHistoryDeps{Store: sqlStore, Channels: channels})
	if chatHistoryAnnounced(t, router2, ChatHistoryCapability) {
		t.Error("chat-history-v1 announced without ContextOps")
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate without ops: %v", err)
	}

	// Typed-nil adapter is not a ready seam. WithConvExt alone
	// would announce on the typed-nil interface; this attach
	// re-checks the port is real and de-announces otherwise.
	if chatHistoryContextOpsReady(NewPromptsExtContextOps(nil)) {
		t.Error("typed-nil context adapter reported ready")
	}
	if !chatHistoryContextOpsReady(ops) {
		t.Error("fake context ops reported not ready")
	}
	if chatHistoryContextOpsReady(nil) {
		t.Error("nil context ops reported ready")
	}
	router3 := NewRouter(newFakeStore(), "test")
	router3.WithConvExt(sqlStore, ConvExtDeps{Channels: channels, ContextOps: NewPromptsExtContextOps(nil)})
	router3.WithChatHistoryCapabilities(ChatHistoryDeps{
		Store: sqlStore, Channels: channels, ContextOps: NewPromptsExtContextOps(nil),
	})
	if chatHistoryAnnounced(t, router3, ChatHistoryCapability) {
		t.Error("chat-history-v1 announced with a nil context port")
	}
}

func TestChatHistoryClientIDDedupe(t *testing.T) {
	starts := 0
	sends := 0
	driver := &fakeTurnDriver{
		startTaskFn: func(_ context.Context, agentID, _, _ string) (Task, error) {
			starts++
			return Task{ID: "task-" + string(rune('0'+starts)), AgentID: agentID, ThreadID: "th-1", Origin: "user", State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-09T00:00:00Z", UpdatedAt: "2026-12-09T00:00:00Z"}, nil
		},
		sendTaskFn: func(_ context.Context, agentID, _, _, _ string) (map[string]any, error) {
			sends++
			return map[string]any{"messageId": "turn-" + string(rune('0'+sends)), "deliveries": []any{}}, nil
		},
	}
	router := wiredTurnRouter(t, driver)
	router.WithChatHistoryCapabilities(ChatHistoryDeps{})

	body := `{"agentId":"a1","text":"hi","clientMessageId":"client-1"}`
	first := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if first.Status != 200 {
		t.Fatalf("first start status=%d body=%v", first.Status, first.Body)
	}
	second := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if second.Status != 200 || starts != 1 {
		t.Fatalf("duplicate start: status=%d driver starts=%d, want replay with 1 start", second.Status, starts)
	}
	firstTask, _ := first.Body.(Task)
	secondTask, _ := second.Body.(Task)
	if firstTask.ID == "" || firstTask.ID != secondTask.ID {
		t.Fatalf("replay mismatch: %q vs %q", firstTask.ID, secondTask.ID)
	}

	// A different client id executes again.
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi","clientMessageId":"client-2"}`)
	if starts != 2 {
		t.Fatalf("starts=%d after new client id, want 2", starts)
	}
	// No client id always executes.
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi"}`)
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", `{"agentId":"a1","text":"hi"}`)
	if starts != 4 {
		t.Fatalf("starts=%d without client ids, want 4", starts)
	}

	// Send route replays too.
	countSends := func() int {
		n := 0
		for _, call := range driver.calls {
			if call == "send" {
				n++
			}
		}
		return n
	}
	sendBody := `{"agentId":"a1","taskId":"task-1","text":"again","clientMessageId":"client-9"}`
	firstSend := dispatchJSON(t, router, "POST", "/v1/agent-tasks/send", sendBody)
	if got := countSends(); got != 1 {
		t.Fatalf("driver send calls=%d after first send, want 1", got)
	}
	secondSend := dispatchJSON(t, router, "POST", "/v1/agent-tasks/send", sendBody)
	if got := countSends(); got != 1 {
		t.Fatalf("driver send calls=%d after duplicate, want 1 (delivery reused)", got)
	}
	firstReceipt, _ := firstSend.Body.(map[string]any)
	secondReceipt, _ := secondSend.Body.(map[string]any)
	if firstReceipt["messageId"] != "turn-1" || secondReceipt["messageId"] != firstReceipt["messageId"] {
		t.Fatalf("receipts %v vs %v, want the first delivery replayed", firstReceipt, secondReceipt)
	}
}

func TestChatHistoryClientIDDedupeFailureAndExpiry(t *testing.T) {
	attempts := 0
	driver := &fakeTurnDriver{
		startTaskFn: func(_ context.Context, agentID, _, _ string) (Task, error) {
			attempts++
			if attempts == 1 {
				return Task{}, errors.New("boom")
			}
			return Task{ID: "task-ok", AgentID: agentID, ThreadID: "th-1", Origin: "user", State: "idle", QueuedMessages: []any{}, CreatedAt: "2026-12-09T00:00:00Z", UpdatedAt: "2026-12-09T00:00:00Z"}, nil
		},
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	router := wiredTurnRouter(t, driver)
	router.WithChatHistoryCapabilities(ChatHistoryDeps{
		ClientIDClock: func() time.Time { return now },
	})
	body := `{"agentId":"a1","text":"hi","clientMessageId":"client-x"}`

	failed := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if failed.Status == 200 {
		t.Fatalf("first attempt status=%d, want failure", failed.Status)
	}
	ok := dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if ok.Status != 200 || attempts != 2 {
		t.Fatalf("retry after failure: status=%d attempts=%d, want executed once more", ok.Status, attempts)
	}
	// Replay inside the window.
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if attempts != 2 {
		t.Fatalf("attempts=%d inside window, want replay", attempts)
	}
	// After the 24h retry window the key executes again.
	now = now.Add(25 * time.Hour)
	dispatchJSON(t, router, "POST", "/v1/agent-tasks/start", body)
	if attempts != 3 {
		t.Fatalf("attempts=%d after window, want re-executed", attempts)
	}
}

func TestChatHistoryClientIDDecodeAndProjection(t *testing.T) {
	id, present, err := ChatHistoryDecodeMessageClientID(json.RawMessage(`{"text":"hi"}`))
	if err != nil || present || id != "" {
		t.Fatalf("absent: id=%q present=%v err=%v", id, present, err)
	}
	id, present, err = ChatHistoryDecodeMessageClientID(json.RawMessage(`{"clientMessageId":"c-1"}`))
	if err != nil || !present || id != "c-1" {
		t.Fatalf("present: id=%q present=%v err=%v", id, present, err)
	}
	for _, body := range []string{
		`{"clientMessageId":""}`,
		`{"clientMessageId":42}`,
		`{"clientMessageId":"` + strings.Repeat("x", 129) + `"}`,
	} {
		if _, _, err := ChatHistoryDecodeMessageClientID(json.RawMessage(body)); err == nil {
			t.Errorf("invalid id %s accepted", body)
		}
	}

	projected := map[string]any{"id": "m1", "text": "hi"}
	out, err := ChatHistoryWithMessageClientID(projected, map[string]any{"clientMessageId": "c-9"})
	if err != nil || out["clientMessageId"] != "c-9" {
		t.Fatalf("projection: out=%v err=%v", out, err)
	}
	if _, mutated := projected["clientMessageId"]; mutated {
		t.Fatal("source projection mutated")
	}
	out, err = ChatHistoryWithMessageClientID(projected, map[string]any{"text": "hi"})
	if err != nil {
		t.Fatalf("absent source: %v", err)
	}
	if _, present := out["clientMessageId"]; present {
		t.Fatalf("absent source stamped id: %v", out)
	}
	if _, err := ChatHistoryWithMessageClientID(projected, map[string]any{"clientMessageId": ""}); err == nil {
		t.Fatal("invalid source id accepted")
	}
}

func TestChatHistoryDeltaBuildersAndProjectors(t *testing.T) {
	source := map[string]any{
		"agentId": "a1", "threadId": "th1", "turnId": "tu1",
		"messageId": "m1", "createdAt": "2026-12-09T00:00:00Z",
		"itemType": "final_answer",
	}
	event, err := ChatHistoryBuildConversationDelta(source, "partial", 7)
	if err != nil {
		t.Fatalf("build conversation delta: %v", err)
	}
	if event["type"] != "conversation-delta" || event["itemType"] != "final_answer" ||
		event["delta"] != "partial" || event["revision"] != int64(7) || event["messageId"] != "m1" {
		t.Fatalf("delta=%v", event)
	}

	taskEvent, err := ChatHistoryBuildAgentTaskDelta(source, "partial", 7, "task-1")
	if err != nil {
		t.Fatalf("build task delta: %v", err)
	}
	if taskEvent["type"] != "agent-task-conversation-delta" || taskEvent["taskId"] != "task-1" || taskEvent["itemType"] != "final_answer" {
		t.Fatalf("task delta=%v", taskEvent)
	}

	bad := map[string]any{
		"agentId": "a1", "threadId": "th1", "turnId": "tu1",
		"messageId": "m1", "createdAt": "2026-12-09T00:00:00Z",
		"itemType": 42,
	}
	if _, err := ChatHistoryBuildConversationDelta(bad, "x", 1); err == nil {
		t.Fatal("invalid itemType accepted by builder")
	}
	missing := map[string]any{"threadId": "th1"}
	if _, err := ChatHistoryBuildConversationDelta(missing, "x", 1); err == nil {
		t.Fatal("missing agentId accepted by builder")
	}

	// Peer projection: claimed keeps, unclaimed strips, the
	// projected input is never mutated.
	claimed := PeerContext{Capabilities: []string{ChatHistoryConversationDeltaCap}}
	projected, err := ChatHistoryProjectConversationDeltaForPeer(map[string]any{"type": "conversation-delta"}, source, claimed)
	if err != nil {
		t.Fatalf("claimed project: %v", err)
	}
	if record, _ := projected.(map[string]any); record["itemType"] != "final_answer" {
		t.Fatalf("claimed projection=%v", projected)
	}
	unclaimed := PeerContext{Capabilities: []string{"something-else"}}
	seeded := map[string]any{"type": "conversation-delta", "itemType": "final_answer"}
	projected, err = ChatHistoryProjectConversationDeltaForPeer(seeded, source, unclaimed)
	if err != nil {
		t.Fatalf("unclaimed project: %v", err)
	}
	if record, _ := projected.(map[string]any); record["itemType"] != nil {
		t.Fatalf("unclaimed projection leaked itemType: %v", projected)
	}
	if seeded["itemType"] != "final_answer" {
		t.Fatal("projector mutated its input")
	}
	// No capability list (local socket) passes like claimed.
	projected, err = ChatHistoryProjectAgentTaskDeltaForPeer(map[string]any{"type": "agent-task-conversation-delta"}, source, PeerContext{})
	if err != nil {
		t.Fatalf("local project: %v", err)
	}
	if record, _ := projected.(map[string]any); record["itemType"] != "final_answer" {
		t.Fatalf("local projection=%v", projected)
	}
}

type chatHistoryFakeDirect struct {
	sentTo, sentText, sentClient string
	readSeq                      int64
	lastAnchor                   ChatHistoryDirectPageAnchor
	lastLimit                    int
}

func (f *chatHistoryFakeDirect) ListDirectThreads(_ context.Context, memberID string) (any, error) {
	return []any{map[string]any{"otherMemberId": "m2", "memberId": memberID}}, nil
}
func (f *chatHistoryFakeDirect) SendDirectMessage(_ context.Context, _, memberID, text, clientID string) (any, error) {
	f.sentTo, f.sentText, f.sentClient = memberID, text, clientID
	return map[string]any{"id": clientID, "text": text}, nil
}
func (f *chatHistoryFakeDirect) ReadDirectConversation(_ context.Context, memberID, other string) (any, error) {
	return map[string]any{"memberId": memberID, "otherMemberId": other, "messages": []any{}}, nil
}
func (f *chatHistoryFakeDirect) ReadDirectConversationPage(_ context.Context, _, _ string, anchor ChatHistoryDirectPageAnchor, limit int) (any, error) {
	f.lastAnchor, f.lastLimit = anchor, limit
	return map[string]any{"messages": []any{}}, nil
}
func (f *chatHistoryFakeDirect) MarkDirectRead(_ context.Context, _, _ string, through int64) (any, error) {
	f.readSeq = through
	return map[string]any{"throughSequence": through}, nil
}

func TestChatHistoryDirectRoutes(t *testing.T) {
	// Unwired: the Bun headless honest answer, verbatim text.
	bare := NewRouter(newFakeStore(), "test")
	bare.WithChatHistoryCapabilities(ChatHistoryDeps{})
	res := dispatchJSON(t, bare, "GET", "/v1/direct/threads", "")
	if res.Status != 400 {
		t.Fatalf("unwired threads status=%d body=%v, want honest 400", res.Status, res.Body)
	}
	if !strings.Contains(jsonString(t, res.Body), chatHistoryDirectUnavailableText) {
		t.Fatalf("unwired body=%v, want unavailable text", res.Body)
	}
	if chatHistoryAnnounced(t, bare, ChatHistoryDirectMessagesCapability) {
		t.Fatal("direct-messages announced without a seam")
	}

	// Wired with a fake seam: routes delegate with Bun shapes and
	// the capability announces.
	fake := &chatHistoryFakeDirect{}
	router := NewRouter(newFakeStore(), "test")
	router.WithChatHistoryCapabilities(ChatHistoryDeps{DirectMessages: fake})
	if !chatHistoryAnnounced(t, router, ChatHistoryDirectMessagesCapability) {
		t.Fatalf("direct-messages not announced with seam: %v", router.Capabilities())
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate direct wired: %v", err)
	}

	res = dispatchJSON(t, router, "POST", "/v1/direct/messages", `{"memberId":"m2","text":"hello","clientMessageId":"c1"}`)
	if res.Status != 201 || fake.sentTo != "m2" || fake.sentText != "hello" || fake.sentClient != "c1" {
		t.Fatalf("send: status=%d body=%v fake=%+v", res.Status, res.Body, fake)
	}
	// Oversized text refuses before the seam.
	res = dispatchJSON(t, router, "POST", "/v1/direct/messages", `{"memberId":"m2","text":"`+strings.Repeat("x", 20001)+`","clientMessageId":"c1"}`)
	if res.Status != 400 {
		t.Fatalf("oversized text status=%d, want 400", res.Status)
	}

	query := url.Values{"before": {"cur-1"}, "limit": {"10"}}
	res = router.DispatchQuery(context.Background(), "GET", "/v1/direct/conversations/m2/page", PeerContext{}, query, nil)
	if res.Status != 200 || fake.lastAnchor.Type != "before" || fake.lastAnchor.Cursor != "cur-1" || fake.lastLimit != 10 {
		t.Fatalf("page: status=%d anchor=%+v limit=%d", res.Status, fake.lastAnchor, fake.lastLimit)
	}
	badQuery := url.Values{"before": {"x"}, "around": {"m1"}}
	res = router.DispatchQuery(context.Background(), "GET", "/v1/direct/conversations/m2/page", PeerContext{}, badQuery, nil)
	if res.Status != 400 {
		t.Fatalf("dual anchor status=%d, want 400", res.Status)
	}
	badLimit := url.Values{"limit": {"0"}}
	res = router.DispatchQuery(context.Background(), "GET", "/v1/direct/conversations/m2/page", PeerContext{}, badLimit, nil)
	if res.Status != 400 {
		t.Fatalf("bad limit status=%d, want 400", res.Status)
	}

	res = dispatchJSON(t, router, "POST", "/v1/direct/conversations/m2/read", `{"throughSequence":7}`)
	if res.Status != 200 || fake.readSeq != 7 {
		t.Fatalf("read: status=%d seq=%d", res.Status, fake.readSeq)
	}
	res = dispatchJSON(t, router, "POST", "/v1/direct/conversations/m2/read", `{"throughSequence":"x"}`)
	if res.Status != 400 {
		t.Fatalf("bad boundary status=%d, want 400", res.Status)
	}
}

func jsonString(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	return string(encoded)
}

func TestChatHistoryFileRequestIDProjector(t *testing.T) {
	meta := map[string]any{"size": int64(3), "name": "a.png"}
	claimedV10 := PeerContext{Protocol: 10, Capabilities: []string{ChatHistoryFileRequestIDCapability}}
	out := ChatHistoryWithFileRequestID(meta, "req-1", claimedV10)
	if out["requestId"] != "req-1" {
		t.Fatalf("stamped meta=%v", out)
	}
	if _, mutated := meta["requestId"]; mutated {
		t.Fatal("projector mutated its input")
	}
	for name, peer := range map[string]PeerContext{
		"protocol 9":  {Protocol: 9, Capabilities: []string{ChatHistoryFileRequestIDCapability}},
		"unclaimed":   {Protocol: 10, Capabilities: []string{"other"}},
		"no caps v10": {Protocol: 10},
	} {
		out := ChatHistoryWithFileRequestID(meta, "req-1", peer)
		if _, present := out["requestId"]; present {
			t.Errorf("%s leaked requestId: %v", name, out)
		}
	}
	if out := ChatHistoryWithFileRequestID(meta, "", claimedV10); out["requestId"] != nil {
		t.Errorf("empty request id stamped: %v", out)
	}
}
