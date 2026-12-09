package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// directWireFakeEmitter captures payloads handed to
// EmitMapForPeers together with the projector, so tests can apply
// the per-peer projection exactly as remote.Glue would.
type directWireFakeEmitter struct {
	payloads []map[string]any
	projects []func(map[string]any, PeerContext) map[string]any
}

func (f *directWireFakeEmitter) EmitMapForPeers(payload map[string]any, project func(map[string]any, PeerContext) map[string]any) {
	f.payloads = append(f.payloads, payload)
	f.projects = append(f.projects, project)
}

func directWireValidMessage() ChannelTailDirectMessage {
	return ChannelTailDirectMessage{
		ID:                "c-1",
		ThreadID:          ChannelTailDirectThreadID("m1", "m2"),
		SenderMemberID:    "m1",
		RecipientMemberID: "m2",
		Text:              "hello",
		CreatedAt:         "2026-12-09T10:00:00.000Z",
		Sequence:          1,
	}
}

func directWireCountRoutes(router *Router, method, pattern string) int {
	n := 0
	for _, route := range router.routes {
		if route.Method == method && route.Pattern == pattern {
			n++
		}
	}
	return n
}

func directWireCountCap(router *Router, name string) int {
	n := 0
	for _, def := range router.defs {
		if def.Name == name {
			n++
		}
	}
	return n
}

// TestDirectWireAttachGatesAndEvent covers the full wiring: roster
// adapter gates (self 400 / sender 403 / recipient 404), a real
// send, the team-direct-message payload, and the projector applied
// to it the way the remote fan-out applies it.
func TestDirectWireAttachGatesAndEvent(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	roster := NewDirectWireRosterAdapter([]DirectWireMember{
		{ID: "m1"}, {ID: "m2"}, {ID: "m3", Disabled: true},
	})
	emitter := &directWireFakeEmitter{}
	router := NewRouter(newFakeStore(), "test")
	// The chat-history attach registers honest-400 direct handlers
	// first (daemon order); the wiring Attach must replace them.
	router.WithChatHistoryCapabilities(ChatHistoryDeps{})

	wiring := NewChannelTailDirectWiring(DirectWireDeps{
		DB:      db,
		Roster:  roster,
		Emitter: emitter,
	})
	if announced := wiring.Attach(router); len(announced) != 1 || announced[0] != DirectMessagesCapability {
		t.Fatalf("Attach announced %v, want [direct-messages]", announced)
	}
	if !channelTailAnnounced(router, DirectMessagesCapability) {
		t.Fatal("direct-messages not announced with a real store")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	m1, m2 := channelTailPeer("m1"), channelTailPeer("m2")
	send := func(peer PeerContext, body string) Result {
		return router.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, peer, json.RawMessage(body))
	}

	// Self gate (400) runs before the roster probe.
	res := send(m1, `{"memberId":"m1","text":"hi","clientMessageId":"c-0"}`)
	if res.Status != 400 || channelTailErrorText(t, res) != "You cannot open a direct message with yourself." {
		t.Fatalf("self send = %d %v", res.Status, res.Body)
	}
	// Sender gate (403): ghost sender is not in the roster.
	res = send(channelTailPeer("ghost"), `{"memberId":"m1","text":"hi","clientMessageId":"c-0"}`)
	if res.Status != 403 || channelTailErrorText(t, res) != "Your team access is unavailable." {
		t.Fatalf("ghost sender = %d %v", res.Status, res.Body)
	}
	// Recipient gate (404): unknown and disabled recipients.
	res = send(m1, `{"memberId":"ghost","text":"hi","clientMessageId":"c-0"}`)
	if res.Status != 404 || channelTailErrorText(t, res) != "This team member is unavailable." {
		t.Fatalf("ghost recipient = %d %v", res.Status, res.Body)
	}
	res = send(m1, `{"memberId":"m3","text":"hi","clientMessageId":"c-0"}`)
	if res.Status != 404 || channelTailErrorText(t, res) != "This team member is unavailable." {
		t.Fatalf("disabled recipient = %d %v", res.Status, res.Body)
	}
	if len(emitter.payloads) != 0 {
		t.Fatalf("failed sends must not emit, got %d events", len(emitter.payloads))
	}

	// Valid send: 201, trimmed by the store, event published once.
	res = send(m1, `{"memberId":"m2","text":"  hello  ","clientMessageId":"c-1"}`)
	if res.Status != 201 {
		t.Fatalf("send status %d (%v)", res.Status, res.Body)
	}
	msg := routExtDecode[ChannelTailDirectMessage](t, res)
	if msg.ID != "c-1" || msg.ThreadID != ChannelTailDirectThreadID("m1", "m2") ||
		msg.Text != "hello" || msg.Sequence != 1 || msg.SenderMemberID != "m1" || msg.RecipientMemberID != "m2" {
		t.Fatalf("message = %+v", msg)
	}
	if len(emitter.payloads) != 1 {
		t.Fatalf("emitted events = %d, want 1", len(emitter.payloads))
	}
	event := emitter.payloads[0]
	if event["type"] != DirectWireDirectMessageEventType {
		t.Fatalf("event type = %v", event["type"])
	}
	ids, ok := event["memberIds"].([]string)
	if !ok || len(ids) != 2 || ids[0] != "m1" || ids[1] != "m2" {
		t.Fatalf("event memberIds = %v, want [m1 m2]", event["memberIds"])
	}
	eventMsg, _ := event["message"].(ChannelTailDirectMessage)
	if eventMsg != msg {
		t.Fatalf("event message = %+v, want the 201 body %+v", eventMsg, msg)
	}

	// The projector the emitter captured routes Bun-style: both
	// pair members claiming direct-messages receive it; an outsider
	// and a non-claiming member drop.
	project := emitter.projects[0]
	if project == nil {
		t.Fatal("captured projector is nil")
	}
	claiming := func(memberID string) PeerContext {
		return PeerContext{MemberID: memberID, Protocol: 10, Capabilities: []string{DirectMessagesCapability}}
	}
	for _, peer := range []PeerContext{claiming("m1"), claiming("m2")} {
		if got := project(event, peer); got == nil {
			t.Fatalf("projector dropped the event for pair member %s", peer.MemberID)
		}
	}
	if got := project(event, claiming("outsider")); got != nil {
		t.Fatalf("projector leaked the event to outsider: %v", got)
	}
	noClaim := PeerContext{MemberID: "m2", Protocol: 10}
	if got := project(event, noClaim); got != nil {
		t.Fatalf("projector leaked the event without the claim: %v", got)
	}

	// m2 reads the conversation back through the wired routes.
	res = router.DispatchPeer(ctx, "GET", "/v1/direct/conversations/m1", m2, nil)
	if res.Status != 200 {
		t.Fatalf("conversation status %d (%v)", res.Status, res.Body)
	}
	if snapshot := routExtDecode[ChannelTailDirectSnapshot](t, res); len(snapshot.Messages) != 1 || snapshot.Messages[0].ID != "c-1" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// TestDirectWireAttachIdempotent attaches twice over a router that
// already carries the channel_tail store wiring and asserts the
// route table and manifest stay singular and serving.
func TestDirectWireAttachIdempotent(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	router := NewRouter(newFakeStore(), "test")
	// First the channel_tail attach itself (the coordinator's step
	// 2), then the direct wiring twice.
	router.WithChannelTailCapabilities(ChannelTailDeps{Direct: NewChannelTailDirectStore(db)})
	roster := NewDirectWireRosterAdapter([]DirectWireMember{{ID: "m1"}, {ID: "m2"}})
	wiring := NewChannelTailDirectWiring(DirectWireDeps{DB: db, Roster: roster})
	for i := 0; i < 2; i++ {
		if announced := wiring.Attach(router); len(announced) != 1 || announced[0] != DirectMessagesCapability {
			t.Fatalf("attach #%d announced %v", i+1, announced)
		}
	}
	for _, ref := range channelTailDirectRefs {
		if n := directWireCountRoutes(router, ref.Method, ref.Path); n != 1 {
			t.Fatalf("route %s %s registered %d times, want 1", ref.Method, ref.Path, n)
		}
	}
	if n := directWireCountCap(router, DirectMessagesCapability); n != 1 {
		t.Fatalf("direct-messages defs = %d, want 1", n)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The Deps() builder view agrees with Attach's resolution.
	deps := wiring.ChannelTailDeps()
	if deps.Direct == nil || deps.MemberAvailable == nil {
		t.Fatalf("ChannelTailDeps() = %+v, want store+probe", deps)
	}
	// Still serving after the double attach (no duplicate-append
	// fan-out, no lost handler).
	res := router.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, channelTailPeer("m1"),
		json.RawMessage(`{"memberId":"m2","text":"hi","clientMessageId":"c-9"}`))
	if res.Status != 201 {
		t.Fatalf("send after double attach = %d (%v)", res.Status, res.Body)
	}
}

// TestDirectWireNoStoreNoAnnounce pins the announcement rule: no
// real store, no announcement, no routes registered by the wiring.
func TestDirectWireNoStoreNoAnnounce(t *testing.T) {
	ctx := context.Background()

	for name, wiring := range map[string]ChannelTailDirectWiring{
		"zero":            {},
		"nil-db store":    NewChannelTailDirectWiring(DirectWireDeps{Store: NewChannelTailDirectStore(nil)}),
		"roster only":     NewChannelTailDirectWiring(DirectWireDeps{Roster: NewDirectWireRosterAdapter([]DirectWireMember{{ID: "m1"}})}),
		"emitter only":    NewChannelTailDirectWiring(DirectWireDeps{Emitter: &directWireFakeEmitter{}}),
		"resolver only":   NewChannelTailDirectWiring(DirectWireDeps{ResolveEmitter: func() DirectWirePeerEmitter { return nil }}),
		"typed nil store": NewChannelTailDirectWiring(DirectWireDeps{Store: (*ChannelTailDirectStore)(nil)}),
	} {
		router := NewRouter(newFakeStore(), "test")
		if announced := wiring.Attach(router); len(announced) != 0 {
			t.Fatalf("%s: announced %v without a store", name, announced)
		}
		if channelTailAnnounced(router, DirectMessagesCapability) {
			t.Fatalf("%s: direct-messages announced without a store", name)
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("%s: Validate: %v", name, err)
		}
		res := router.DispatchPeer(ctx, "GET", ChannelTailDirectThreadsRoute, channelTailPeer("m1"), nil)
		if res.Status != 404 {
			t.Fatalf("%s: direct route = %d, want 404 (nothing registered)", name, res.Status)
		}
		if n := directWireCountCap(router, DirectMessagesCapability); n == 0 {
			t.Fatalf("%s: manifest entry must stay explicit (ensured, unannounced)", name)
		}
	}
	if announced := (ChannelTailDirectWiring{}).Attach(nil); announced != nil {
		t.Fatalf("nil router attach = %v, want nil", announced)
	}
}

// TestDirectWireExplicitProbeWinsOverRoster: the explicit
// MemberAvailable func takes precedence over the roster adapter.
func TestDirectWireExplicitProbeWinsOverRoster(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	router := NewRouter(newFakeStore(), "test")
	wiring := NewChannelTailDirectWiring(DirectWireDeps{
		DB:     db,
		Roster: NewDirectWireRosterAdapter(nil), // everyone unavailable
		MemberAvailable: func(_ context.Context, memberID string) (bool, error) {
			return memberID == "m1" || memberID == "m2", nil
		},
	})
	wiring.Attach(router)
	res := router.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, channelTailPeer("m1"),
		json.RawMessage(`{"memberId":"m2","text":"hi","clientMessageId":"c-1"}`))
	if res.Status != 201 {
		t.Fatalf("explicit probe must win over the empty roster: %d (%v)", res.Status, res.Body)
	}
	// A probe error surfaces as a handler error (500), not a gate.
	router2 := NewRouter(newFakeStore(), "test")
	NewChannelTailDirectWiring(DirectWireDeps{
		DB: db,
		MemberAvailable: func(_ context.Context, _ string) (bool, error) {
			return false, errors.New("roster down")
		},
	}).Attach(router2)
	res = router2.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, channelTailPeer("m1"),
		json.RawMessage(`{"memberId":"m2","text":"hi","clientMessageId":"c-1"}`))
	if res.Status != 500 {
		t.Fatalf("probe error = %d (%v), want 500", res.Status, res.Body)
	}
}

// TestDirectWireResolverHookLateGlue: with only a resolver, sends
// before the bridge exists log-only (no panic, send still 201), and
// after the resolver starts returning an emitter the event flows.
func TestDirectWireResolverHookLateGlue(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	emitter := &directWireFakeEmitter{}
	var logs []string
	var current DirectWirePeerEmitter // nil until the "bridge" appears
	router := NewRouter(newFakeStore(), "test")
	NewChannelTailDirectWiring(DirectWireDeps{
		DB: db,
		ResolveEmitter: func() DirectWirePeerEmitter {
			return current
		},
		Logf: func(format string, args ...any) {
			logs = append(logs, format)
		},
	}).Attach(router)

	send := func(text, clientID string) int {
		res := router.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, channelTailPeer("m1"),
			json.RawMessage(`{"memberId":"m2","text":"`+text+`","clientMessageId":"`+clientID+`"}`))
		return res.Status
	}
	if status := send("early", "c-early"); status != 201 {
		t.Fatalf("early send = %d, want 201 (event drop must not fail the send)", status)
	}
	if len(emitter.payloads) != 0 {
		t.Fatalf("events before the bridge exists = %d, want 0", len(emitter.payloads))
	}
	current = emitter
	if status := send("late", "c-late"); status != 201 {
		t.Fatalf("late send = %d, want 201", status)
	}
	if len(emitter.payloads) != 1 {
		t.Fatalf("events after the bridge exists = %d, want 1", len(emitter.payloads))
	}
}

// TestDirectWireProjector pins the #sendToMembers gate table,
// including both memberIds wire forms and malformed events.
func TestDirectWireProjector(t *testing.T) {
	claiming := func(memberID string) PeerContext {
		return PeerContext{MemberID: memberID, Protocol: 10, Capabilities: []string{DirectMessagesCapability}}
	}
	event, ok := DirectWireDirectMessageEvent(directWireValidMessage())
	if !ok {
		t.Fatal("builder must accept the valid message")
	}
	// The JSON round-trip form EmitMapForPeers hands the projector:
	// message becomes a generic map, memberIds a []any.
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	var roundTripped map[string]any
	if err := json.Unmarshal(raw, &roundTripped); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}

	malformed := func(mutate func(map[string]any)) map[string]any {
		copy := map[string]any{}
		for k, v := range event {
			copy[k] = v
		}
		mutate(copy)
		return copy
	}
	longText := strings.Repeat("x", channelTailDirectTextUTF16+1)

	tests := []struct {
		name    string
		payload map[string]any
		peer    PeerContext
		want    bool // payload passes through (non-nil)
	}{
		{name: "sender claiming", payload: event, peer: claiming("m1"), want: true},
		{name: "recipient claiming", payload: event, peer: claiming("m2"), want: true},
		{name: "round-tripped sender", payload: roundTripped, peer: claiming("m1"), want: true},
		{name: "round-tripped recipient", payload: roundTripped, peer: claiming("m2"), want: true},
		{name: "outsider", payload: event, peer: claiming("outsider"), want: false},
		{name: "no claim", payload: event, peer: PeerContext{MemberID: "m2", Protocol: 10}, want: false},
		{name: "empty member", payload: event, peer: PeerContext{Protocol: 10, Capabilities: []string{DirectMessagesCapability}}, want: false},
		{name: "wrong capability", payload: event, peer: PeerContext{MemberID: "m1", Capabilities: []string{"something-else"}}, want: false},
		{name: "non-direct passes through", payload: map[string]any{"type": "channels-changed"}, peer: PeerContext{}, want: true},
		{name: "nil payload", payload: nil, peer: claiming("m1"), want: false},
		{name: "memberIds swapped", payload: malformed(func(m map[string]any) { m["memberIds"] = []string{"m2", "m1"} }), peer: claiming("m1"), want: false},
		{name: "memberIds short", payload: malformed(func(m map[string]any) { m["memberIds"] = []string{"m1"} }), peer: claiming("m1"), want: false},
		{name: "memberIds missing", payload: malformed(func(m map[string]any) { delete(m, "memberIds") }), peer: claiming("m1"), want: false},
		{name: "message missing", payload: malformed(func(m map[string]any) { delete(m, "message") }), peer: claiming("m1"), want: false},
		{name: "self message", payload: malformed(func(m map[string]any) {
			msg := directWireValidMessage()
			msg.RecipientMemberID = "m1"
			m["message"] = msg
			m["memberIds"] = []string{"m1", "m1"}
		}), peer: claiming("m1"), want: false},
		{name: "over-limit text", payload: malformed(func(m map[string]any) {
			msg := directWireValidMessage()
			msg.Text = longText
			m["message"] = msg
		}), peer: claiming("m1"), want: false},
		{name: "bad timestamp", payload: malformed(func(m map[string]any) {
			msg := directWireValidMessage()
			msg.CreatedAt = "not-a-time"
			m["message"] = msg
		}), peer: claiming("m1"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DirectWireProjectDirectMessageForPeer(tt.payload, tt.peer)
			if tt.want && got == nil {
				t.Fatalf("projector dropped, want pass-through")
			}
			if !tt.want && got != nil {
				t.Fatalf("projector passed %v, want drop", got)
			}
		})
	}
}

// TestDirectWireEventBuilderAndEmit pins the pure builder and the
// emit helpers (nil/typed-nil emitter, invalid event, resolver).
func TestDirectWireEventBuilderAndEmit(t *testing.T) {
	msg := directWireValidMessage()
	event, ok := DirectWireDirectMessageEvent(msg)
	if !ok {
		t.Fatal("valid message must build")
	}
	if event["type"] != DirectWireDirectMessageEventType {
		t.Fatalf("type = %v", event["type"])
	}
	if ids, _ := event["memberIds"].([]string); len(ids) != 2 || ids[0] != "m1" || ids[1] != "m2" {
		t.Fatalf("memberIds = %v", event["memberIds"])
	}

	invalid := []ChannelTailDirectMessage{
		{},
		{ID: "c-1", ThreadID: "t", SenderMemberID: "m1", RecipientMemberID: "m1", CreatedAt: msg.CreatedAt},
		{ID: "", ThreadID: "t", SenderMemberID: "m1", RecipientMemberID: "m2", CreatedAt: msg.CreatedAt},
		{ID: "c-1", ThreadID: "t", SenderMemberID: "m1", RecipientMemberID: "m2", CreatedAt: "bogus", Sequence: 1},
		{ID: "c-1", ThreadID: "t", SenderMemberID: "m1", RecipientMemberID: "m2", CreatedAt: msg.CreatedAt, Sequence: -1},
	}
	for i, bad := range invalid {
		if _, ok := DirectWireDirectMessageEvent(bad); ok {
			t.Fatalf("invalid[%d] %+v built an event", i, bad)
		}
	}

	emitter := &directWireFakeEmitter{}
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, format) }

	if !DirectWireEmitDirectMessage(emitter, event, logf) {
		t.Fatal("valid emit must return true")
	}
	if len(emitter.payloads) != 1 || emitter.projects[0] == nil {
		t.Fatalf("emitter captured = %d payloads", len(emitter.payloads))
	}
	// Nil and typed-nil emitters: false, log-only, no panic. The
	// typed nil mimics a (*remote.Glue)(nil) wrapped in the seam.
	if DirectWireEmitDirectMessage(nil, event, logf) {
		t.Fatal("nil emitter must return false")
	}
	if DirectWireEmitDirectMessage((*directWireFakeEmitter)(nil), event, logf) {
		t.Fatal("typed-nil emitter must return false")
	}
	if DirectWireEmitDirectMessageFromResolver(nil, event, logf) {
		t.Fatal("nil resolver must return false")
	}
	// Invalid event: false and nothing emitted.
	if DirectWireEmitDirectMessage(emitter, map[string]any{"type": "team-direct-message"}, logf) {
		t.Fatal("malformed event must return false")
	}
	if len(emitter.payloads) != 1 {
		t.Fatalf("malformed event emitted, payloads = %d", len(emitter.payloads))
	}
	// The hook builders never return nil and never panic.
	if hook := DirectWireOnDirectMessage(nil, logf); hook == nil {
		t.Fatal("OnDirectMessage(nil) must still return a hook")
	} else {
		hook(event)
	}
	if hook := DirectWireOnDirectMessageFromResolver(nil, logf); hook == nil {
		t.Fatal("OnDirectMessageFromResolver(nil) must still return a hook")
	} else {
		hook(event)
	}
	if len(logs) == 0 {
		t.Fatal("dropped events must be logged")
	}
}

// TestDirectWireRosterAdapters pins the set/func adapters,
// including nil receivers and disabled members.
func TestDirectWireRosterAdapters(t *testing.T) {
	ctx := context.Background()
	adapter := NewDirectWireRosterAdapter([]DirectWireMember{
		{ID: "m1"}, {ID: "m2", Disabled: true}, {ID: ""}, {ID: "m1", Disabled: true},
	})
	// Later entry overwrites: m1 ends disabled.
	for memberID, want := range map[string]bool{"m1": false, "m2": false, "ghost": false, "": false} {
		got, err := adapter.MemberAvailable(ctx, memberID)
		if err != nil || got != want {
			t.Fatalf("adapter[%q] = %v %v, want %v", memberID, got, err, want)
		}
	}
	var nilAdapter *DirectWireRosterAdapter
	if got, err := nilAdapter.MemberAvailable(ctx, "m1"); err != nil || got {
		t.Fatalf("nil adapter = %v %v, want false nil", got, err)
	}
	var nilFunc DirectWireRosterFunc
	if got, err := nilFunc.MemberAvailable(ctx, "m1"); err != nil || got {
		t.Fatalf("nil roster func = %v %v, want false nil", got, err)
	}
	probe := DirectWireRosterFunc(func(_ context.Context, memberID string) (bool, error) {
		return memberID == "m1", nil
	})
	if got, _ := probe.MemberAvailable(ctx, "m1"); !got {
		t.Fatal("roster func must pass through the probe")
	}
	// The adapters satisfy the roster interface the wiring reads.
	var _ DirectWireMemberRoster = adapter
	var _ DirectWireMemberRoster = probe
}
