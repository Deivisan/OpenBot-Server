package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// queueExtPeer builds an authenticated peer at a protocol claiming caps.
func queueExtPeer(protocol int, caps []string) PeerContext {
	return PeerContext{SessionID: "s1", MemberID: "m1", Protocol: protocol, Capabilities: caps}
}

func queueExtDispatch(t *testing.T, router *Router, method, path string, peer PeerContext, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.DispatchPeer(context.Background(), method, path, peer, raw)
}

// queueExtFakeSource is a QueueExtSource returning one fixed snapshot.
type queueExtFakeSource struct{ snap queue.Snapshot }

func (f queueExtFakeSource) SnapshotWithExtHold(_ context.Context, _ string) queue.Snapshot {
	return f.snap
}

func queueExtDelivery(id, status, createdAt, text string) queue.Delivery {
	return queue.Delivery{
		ID: id, MessageID: "m-" + id, RecipientAgentID: "a1", RecipientBotID: "a1",
		Sender: queue.Sender{Kind: "user"}, Text: text,
		Attachments: []json.RawMessage{}, Status: status, CreatedAt: createdAt,
	}
}

func queueExtBodyMap(t *testing.T, res Result) map[string]any {
	t.Helper()
	return agentExtDecodeMap(t, res.Body)
}

func queueExtDeliveriesOf(t *testing.T, body map[string]any) []any {
	t.Helper()
	deliveries, ok := body["deliveries"].([]any)
	if !ok {
		t.Fatalf("deliveries = %T, want []any", body["deliveries"])
	}
	return deliveries
}

// --- announce matrix -------------------------------------------------------

func TestQueueExtAnnounceMatrix(t *testing.T) {
	src := newWelcomeNamingFakeSource()

	// No producers: nothing announces, defs ensured unannounced.
	router := NewRouter(newFakeStore(), "test")
	if attached := router.WithQueueExt(QueueExtDeps{}); len(attached) != 0 {
		t.Fatalf("attached = %v, want none without producers", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range []string{
		QueueWindowCapability, SidebarLayoutCapability, MemberLeaveCapability,
		QueueHoldCapability, QueueHoldSignInCapability,
		AgentWelcomeCapability, QueueWelcomeCapability,
	} {
		if def := agentExtDef(t, router, name); def.Announced {
			t.Fatalf("%s announced without a producer", name)
		}
		if capabilityAnnounced(router, name) {
			t.Fatalf("capabilities lists %s without a producer", name)
		}
	}

	// Queue source only: queue-window-v1 announces; holds stay off.
	router = NewRouter(newFakeStore(), "test")
	attached := router.WithQueueExt(QueueExtDeps{Queue: queueExtFakeSource{}, Welcome: src})
	if !capabilityAnnounced(router, QueueWindowCapability) {
		t.Fatalf("queue-window-v1 not announced with a queue source: %v", attached)
	}
	for _, name := range []string{SidebarLayoutCapability, QueueHoldCapability, QueueHoldSignInCapability, QueueWelcomeCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced ahead of its producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Extras only: sidebar-layout announces.
	svc, _ := extras.LoadService(t.TempDir())
	router = NewRouter(newFakeStore(), "test")
	router.WithQueueExt(QueueExtDeps{Extras: svc})
	if !capabilityAnnounced(router, SidebarLayoutCapability) {
		t.Fatal("sidebar-layout not announced with the extras service")
	}
	if capabilityAnnounced(router, QueueWindowCapability) {
		t.Fatal("queue-window-v1 announced without a queue source")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Welcome driver: WithAgentWelcome flips both welcome entries.
	router = NewRouter(newFakeStore(), "test")
	attached = router.WithQueueExt(QueueExtDeps{WelcomeDriver: src})
	for _, name := range []string{AgentWelcomeCapability, QueueWelcomeCapability} {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s not announced with a welcome driver (attached %v)", name, attached)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- GET snapshot route -----------------------------------------------------

func TestQueueExtSnapshotRouteGatesHoldAndWelcome(t *testing.T) {
	src := newWelcomeNamingFakeSource()
	src.welcome["a1"] = true
	snap := queue.Snapshot{
		AgentID: "a1", BotID: "a1",
		Deliveries: []queue.Delivery{queueExtDelivery("d1", "queued", "2026-12-09T00:00:00.000Z", "hi")},
		Hold:       map[string]any{"reason": "sign-in", "provider": "opencode"},
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithQueueExt(QueueExtDeps{Queue: queueExtFakeSource{snap: snap}, Welcome: src})

	// Claiming peer (protocol 10): hold kept, welcome set.
	res := queueExtDispatch(t, router, "GET", "/v1/agents/a1/queue",
		queueExtPeer(10, []string{QueueHoldCapability, QueueHoldSignInCapability, QueueWelcomeCapability}), "")
	if res.Status != 200 {
		t.Fatalf("status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	body := queueExtBodyMap(t, res)
	hold, _ := body["hold"].(map[string]any)
	if hold["reason"] != "sign-in" || hold["provider"] != "opencode" {
		t.Fatalf("hold = %v, want sign-in/opencode", body["hold"])
	}
	if body["welcome"] != true {
		t.Fatalf("welcome = %v, want true", body["welcome"])
	}

	// Peer with no claims: both projections drop.
	res = queueExtDispatch(t, router, "GET", "/v1/agents/a1/queue", queueExtPeer(10, []string{}), "")
	body = queueExtBodyMap(t, res)
	if _, present := body["hold"]; present {
		t.Fatalf("hold leaked to a non-claiming peer: %v", body["hold"])
	}
	if _, present := body["welcome"]; present {
		t.Fatalf("welcome leaked to a non-claiming peer: %v", body["welcome"])
	}

	// queue-hold-v1 only: the sign-in hold still drops (needs both).
	res = queueExtDispatch(t, router, "GET", "/v1/agents/a1/queue",
		queueExtPeer(10, []string{QueueHoldCapability, QueueWelcomeCapability}), "")
	body = queueExtBodyMap(t, res)
	if _, present := body["hold"]; present {
		t.Fatalf("sign-in hold leaked with only queue-hold-v1: %v", body["hold"])
	}
	if body["welcome"] != true {
		t.Fatalf("welcome = %v, want true for protocol 10 + claim", body["welcome"])
	}

	// Protocol 9 peer: welcome never leaves (V10 capability).
	res = queueExtDispatch(t, router, "GET", "/v1/agents/a1/queue",
		queueExtPeer(9, []string{QueueHoldCapability, QueueHoldSignInCapability, QueueWelcomeCapability}), "")
	body = queueExtBodyMap(t, res)
	if _, present := body["welcome"]; present {
		t.Fatalf("welcome leaked to a protocol 9 peer: %v", body["welcome"])
	}
}

func TestQueueExtSnapshotRouteUnknownAgentAndBadID(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithQueueExt(QueueExtDeps{Queue: queueExtFakeSource{snap: queue.Snapshot{
		AgentID: "ghost", BotID: "ghost", Deliveries: []queue.Delivery{},
	}}})
	// Unknown agent: the empty snapshot, 200 (Bun listQueue parity).
	res := queueExtDispatch(t, router, "GET", "/v1/agents/ghost/queue", queueExtPeer(10, []string{QueueWindowCapability}), "")
	if res.Status != 200 {
		t.Fatalf("status = %d, want 200", res.Status)
	}
	if got := queueExtDeliveriesOf(t, queueExtBodyMap(t, res)); len(got) != 0 {
		t.Fatalf("deliveries = %v, want empty", got)
	}
	// Over-long id: 400 invalid.
	long := strings.Repeat("a", 161)
	res = queueExtDispatch(t, router, "GET", "/v1/agents/"+long+"/queue", queueExtPeer(10, nil), "")
	if res.Status != 400 {
		t.Fatalf("over-long id status = %d, want 400", res.Status)
	}
}

// --- queue window ------------------------------------------------------------

func queueExtWindowBody(deliveries []any) map[string]any {
	return map[string]any{"agentId": "a1", "botId": "a1", "deliveries": deliveries}
}

func queueExtWindowDelivery(id, status, createdAt, text string) map[string]any {
	return map[string]any{
		"id": id, "messageId": "m-" + id, "status": status,
		"createdAt": createdAt, "text": text,
	}
}

func TestQueueWindowTrimsCompletedToHundredNewest(t *testing.T) {
	deliveries := []any{}
	for i := 0; i < 150; i++ {
		deliveries = append(deliveries, queueExtWindowDelivery(
			fmt.Sprintf("d%03d", i), "completed",
			fmt.Sprintf("2026-12-09T00:%02d:%02d.000Z", i/60, i%60), "done"))
	}
	// One active delivery in the middle must always stay.
	deliveries = append(deliveries, queueExtWindowDelivery("live", "queued", "2026-12-08T00:00:00.000Z", "waiting"))

	body := queueWindowForPeer(queueExtWindowBody(deliveries),
		queueExtPeer(10, []string{QueueWindowCapability}))
	m, ok := body.(map[string]any)
	if !ok {
		t.Fatalf("windowed body type = %T, want decoded map", body)
	}
	kept := m["deliveries"].([]any)
	if len(kept) != 101 {
		t.Fatalf("kept = %d deliveries, want 100 completed + 1 active", len(kept))
	}
	seen := map[string]bool{}
	completed := 0
	for _, entry := range kept {
		d := entry.(map[string]any)
		seen[d["id"].(string)] = true
		if d["status"] == "completed" {
			completed++
		}
	}
	if !seen["live"] {
		t.Fatal("active delivery dropped by the window")
	}
	if completed != 100 {
		t.Fatalf("completed kept = %d, want 100", completed)
	}
	// The kept completed are the newest by createdAt (the last 100
	// appended are d050..d149 given the monotonic suffixes).
	for i := 50; i < 150; i++ {
		if !seen[fmt.Sprintf("d%03d", i)] {
			t.Fatalf("newest completed d%03d dropped", i)
		}
	}
	for i := 0; i < 50; i++ {
		if seen[fmt.Sprintf("d%03d", i)] {
			t.Fatalf("old completed d%03d kept", i)
		}
	}
}

func TestQueueWindowByteBudgetAndGates(t *testing.T) {
	big := strings.Repeat("x", 100_000)
	deliveries := []any{}
	for i := 0; i < 30; i++ {
		deliveries = append(deliveries, queueExtWindowDelivery(
			fmt.Sprintf("f%02d", i), "failed",
			fmt.Sprintf("2026-12-09T01:00:%02d.000Z", i), big))
	}
	body := queueExtWindowBody(deliveries)

	// Protocol 6: untouched (the typed map passes through).
	if got := queueWindowForPeer(body, queueExtPeer(6, []string{QueueWindowCapability})); fmt.Sprintf("%v", got) != fmt.Sprintf("%v", body) {
		t.Fatal("protocol 6 peer windowed the snapshot")
	}
	// No claim: untouched.
	if got := queueWindowForPeer(body, queueExtPeer(10, []string{})); fmt.Sprintf("%v", got) != fmt.Sprintf("%v", body) {
		t.Fatal("non-claiming peer windowed the snapshot")
	}

	// Claiming peer: the byte budget binds (7 x 100 KiB fits, the 8th
	// would pass 786432 with the base).
	windowed := queueWindowForPeer(body, queueExtPeer(10, []string{QueueWindowCapability}))
	m, ok := windowed.(map[string]any)
	if !ok {
		t.Fatalf("windowed body type = %T, want decoded map", windowed)
	}
	kept := m["deliveries"].([]any)
	if len(kept) >= 30 {
		t.Fatalf("byte budget did not bind: kept %d of 30", len(kept))
	}
	if len(kept) != 7 {
		t.Fatalf("kept = %d, want 7 by the byte budget", len(kept))
	}
	// Newest first wins the budget: f23..f29 survive.
	for _, entry := range kept {
		id := entry.(map[string]any)["id"].(string)
		if id < "f23" {
			t.Fatalf("older failed delivery %s kept over a newer one", id)
		}
	}
	if encoded := queueExtMarshalJSON(windowed); len(encoded) > queueExtWindowBytes+2 {
		t.Fatalf("windowed snapshot = %d bytes, over the %d budget", len(encoded), queueExtWindowBytes)
	}
}

func TestQueueWindowNoTrimWhenNothingToTrim(t *testing.T) {
	body := queueExtWindowBody([]any{
		queueExtWindowDelivery("d1", "queued", "2026-12-09T00:00:00.000Z", "a"),
		queueExtWindowDelivery("d2", "running", "2026-12-09T00:01:00.000Z", "b"),
	})
	got := queueWindowForPeer(body, queueExtPeer(10, []string{QueueWindowCapability}))
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("body type = %T, want the untouched typed map", got)
	}
	if len(m["deliveries"].([]any)) != 2 {
		t.Fatalf("deliveries = %v, want both actives", m["deliveries"])
	}
}

// TestQueueExtEditWindowWrap: the window also wraps queue/edit
// answers (Bun queueResponse over the shared snapshot() helper).
func TestQueueExtEditWindowWrap(t *testing.T) {
	deliveries := []any{}
	for i := 0; i < 150; i++ {
		deliveries = append(deliveries, map[string]any{
			"id": fmt.Sprintf("d%03d", i), "status": "completed",
			"createdAt": fmt.Sprintf("2026-12-09T00:%02d:%02d.000Z", i/60, i%60), "text": "done",
		})
	}
	driver := &fakeTurnDriver{
		queueEditFn: func(_ context.Context, agentID string, _ QueueEditRequest) (any, error) {
			return map[string]any{"agentId": agentID, "botId": agentID, "deliveries": deliveries}, nil
		},
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithTurnDriver(driver)
	router.WithQueueExt(QueueExtDeps{Queue: queueExtFakeSource{}})
	editBody := `{"action":"begin","deliveryId":"d1","editId":"e1"}`

	claiming := queueExtPeer(10, []string{"queue-edit-v1", QueueWindowCapability})
	res := queueExtDispatch(t, router, "POST", "/v1/agents/a1/queue/edit", claiming, editBody)
	if res.Status != 200 {
		t.Fatalf("edit status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	if got := queueExtDeliveriesOf(t, queueExtBodyMap(t, res)); len(got) != 100 {
		t.Fatalf("edit deliveries = %d, want the windowed 100", len(got))
	}

	nonClaiming := queueExtPeer(10, []string{"queue-edit-v1"})
	res = queueExtDispatch(t, router, "POST", "/v1/agents/a1/queue/edit", nonClaiming, editBody)
	if res.Status != 200 {
		t.Fatalf("edit status = %d, want 200", res.Status)
	}
	if got := queueExtDeliveriesOf(t, queueExtBodyMap(t, res)); len(got) != 150 {
		t.Fatalf("edit deliveries = %d, want the untrimmed 150", len(got))
	}
}

// --- sidebar-layout pin routes ----------------------------------------------

func TestQueueExtSidebarLayoutPinRoutes(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentExists = func(string) bool { return true }
	svc.KnownAgentIDs = []string{"a1"}
	router := NewRouter(newFakeStore(), "test")
	router.WithQueueExt(QueueExtDeps{Extras: svc})
	peer := queueExtPeer(10, nil)

	res := queueExtDispatch(t, router, "GET", "/v1/sidebar-layout", peer, "")
	if res.Status != 200 {
		t.Fatalf("GET sidebar-layout status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	before := queueExtBodyMap(t, res)
	sectionsBefore, _ := before["sections"].([]any)
	if _, ok := before["revision"]; !ok {
		t.Fatalf("layout snapshot missing revision: %v", before)
	}

	res = queueExtDispatch(t, router, "POST", "/v1/sidebar-layout/actions", peer, `{"type":"create","name":"Work"}`)
	if res.Status != 200 {
		t.Fatalf("POST sidebar-layout/actions status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	after := queueExtBodyMap(t, res)
	sectionsAfter, _ := after["sections"].([]any)
	if len(sectionsAfter) != len(sectionsBefore)+1 {
		t.Fatalf("sections = %d -> %d, want +1 from the create action", len(sectionsBefore), len(sectionsAfter))
	}
	found := false
	for _, entry := range sectionsAfter {
		section, _ := entry.(map[string]any)
		if section["name"] == "Work" {
			found = true
		}
	}
	if !found {
		t.Fatalf("created section missing from the snapshot: %v", sectionsAfter)
	}

	// The pin read now serves the mutated snapshot (same store).
	res = queueExtDispatch(t, router, "GET", "/v1/sidebar-layout", peer, "")
	sections, _ := queueExtBodyMap(t, res)["sections"].([]any)
	if len(sections) != len(sectionsAfter) {
		t.Fatalf("pin GET sections = %d, want %d", len(sections), len(sectionsAfter))
	}
}

// POST /v1/agents stays unregistered until the creation lane lands
// (the deferred half documented in queue_ext.go): the decode seam
// exists, the route does not.
func TestQueueExtCreateRouteDeferred(t *testing.T) {
	svc, _ := extras.LoadService(t.TempDir())
	router := NewRouter(newFakeStore(), "test")
	router.WithQueueExt(QueueExtDeps{
		Queue:  queueExtFakeSource{},
		Extras: svc,
	})
	res := queueExtDispatch(t, router, "POST", "/v1/agents", queueExtPeer(10, nil),
		`{"name":"N","description":"","avatarSeed":"seed-1","avatarHue":null,"initialMessage":"hi"}`)
	// GET /v1/agents exists, so an unregistered POST answers 405 —
	// the point is that no creation handler serves it.
	if res.Status != 405 {
		t.Fatalf("POST /v1/agents status = %d, want 405 until the creation lane lands", res.Status)
	}
	if capabilityAnnounced(router, "agent-create-operation-v1") {
		t.Fatal("agent-create-operation-v1 announced without the creation route")
	}
}

// --- create decoder -----------------------------------------------------------

func TestDecodeQueueExtCreateValid(t *testing.T) {
	hue := int64(100)
	input, err := DecodeQueueExtCreate(json.RawMessage(`{
		"name":"Helper","description":"does things","avatarSeed":"agent-1:x",
		"avatarHue":100,"initialMessage":"  hello there  ","provider":"opencode",
		"model":"opencode/gpt-5","reasoningEffort":"high",
		"operationId":"550e8400-e29b-41d4-a716-446655440000"}`))
	if err != nil {
		t.Fatalf("DecodeQueueExtCreate: %v", err)
	}
	if input.Name != "Helper" || input.Description != "does things" || input.AvatarSeed != "agent-1:x" {
		t.Fatalf("input = %+v", input)
	}
	if input.AvatarHue == nil || *input.AvatarHue != hue {
		t.Fatalf("avatarHue = %v, want 100", input.AvatarHue)
	}
	if input.InitialMessage != "  hello there  " {
		t.Fatalf("initialMessage = %q, want the untrimmed original", input.InitialMessage)
	}
	if input.Provider != "opencode" || input.Model != "opencode/gpt-5" || input.ReasoningEffort != "high" {
		t.Fatalf("provider/model/effort = %+v", input)
	}
	if input.OperationID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("operationId = %q", input.OperationID)
	}

	// Minimal: null hue, no optionals.
	input, err = DecodeQueueExtCreate(json.RawMessage(
		`{"name":"N","description":"","avatarSeed":"s","avatarHue":null,"initialMessage":"hi"}`))
	if err != nil {
		t.Fatalf("minimal decode: %v", err)
	}
	if input.AvatarHue != nil || input.Provider != "" || input.OperationID != "" {
		t.Fatalf("minimal input = %+v", input)
	}
}

func TestDecodeQueueExtCreateInvalid(t *testing.T) {
	valid := func(mut func(map[string]any)) string {
		body := map[string]any{
			"name": "N", "description": "", "avatarSeed": "seed-1",
			"avatarHue": nil, "initialMessage": "hi",
		}
		if mut != nil {
			mut(body)
		}
		encoded, _ := json.Marshal(body)
		return string(encoded)
	}
	tests := []struct {
		name string
		body string
	}{
		{"avatarHue absent", `{"name":"N","description":"","avatarSeed":"seed-1","initialMessage":"hi"}`},
		{"avatarHue outside enum", valid(func(b map[string]any) { b["avatarHue"] = 42 })},
		{"avatarSeed bad pattern", valid(func(b map[string]any) { b["avatarSeed"] = "Bad Seed" })},
		{"avatarSeed missing", valid(func(b map[string]any) { delete(b, "avatarSeed") })},
		{"description too long", valid(func(b map[string]any) { b["description"] = strings.Repeat("d", 2001) })},
		{"description not string", valid(func(b map[string]any) { b["description"] = 7 })},
		{"name blank", valid(func(b map[string]any) { b["name"] = "  " })},
		{"name too long", valid(func(b map[string]any) { b["name"] = strings.Repeat("n", 81) })},
		{"initialMessage blank", valid(func(b map[string]any) { b["initialMessage"] = "" })},
		{"provider unknown", valid(func(b map[string]any) { b["provider"] = "notaprovider" })},
		{"provider null", valid(func(b map[string]any) { b["provider"] = nil })},
		{"model bad chars", valid(func(b map[string]any) { b["model"] = "bad model" })},
		{"effort unknown", valid(func(b map[string]any) { b["reasoningEffort"] = "turbo" })},
		{"operationId not uuid", valid(func(b map[string]any) { b["operationId"] = "nope" })},
		{"body not object", `[1,2]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeQueueExtCreate(json.RawMessage(tc.body))
			if err == nil {
				t.Fatalf("decode succeeded, want 400")
			}
			rpcErr, ok := err.(*Error)
			if !ok || rpcErr.Status != 400 {
				t.Fatalf("error = %T %v, want *Error 400", err, err)
			}
		})
	}
}
