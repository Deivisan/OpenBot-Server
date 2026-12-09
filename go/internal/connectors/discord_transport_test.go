package connectors

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

const (
	testDiscordGuildID   = "G1"
	testDiscordChannelID = "C1"
	testDiscordAppID     = "A1"
)

// newDiscordTransportRegistry builds a registry with a connected
// Discord guild (orchestrator agent-1), a fake DiscordCall, the
// threads store and the thread-aware runner wired. The legacy
// TurnRunner stays wired too, so the tests can tell which runner
// served a message.
func newDiscordTransportRegistry(t *testing.T) (*Registry, *fakeDiscordCall, *fakeTurnRunner, *fakeThreadRunner, *fakeMessagingThreads) {
	t.Helper()
	r := NewRegistry()
	fake := &fakeDiscordCall{}
	r.DiscordCall = fake.call
	agentID := "agent-1"
	r.connections[PlatformDiscord] = map[string]*MessagingConnection{
		testDiscordGuildID: {
			WorkspaceID:         testDiscordGuildID,
			Platform:            PlatformDiscord,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Guild",
			OrchestratorAgentID: &agentID,
		},
	}
	r.discordAppIDs[testDiscordGuildID] = testDiscordAppID
	turns := &fakeTurnRunner{reply: "the answer", status: "completed"}
	r.TurnRunner = turns.run
	threads := &fakeMessagingThreads{}
	threadRunner := &fakeThreadRunner{reply: "the answer", status: "completed"}
	r.MessagingThreads = threads
	r.TurnRunnerToThread = threadRunner.run
	return r, fake, turns, threadRunner, threads
}

func discordMessageDelivery(guildID string, message map[string]any) ingress.DiscordDelivery {
	raw, _ := json.Marshal(map[string]any{"kind": "message", "message": message})
	return ingress.DiscordDelivery{GuildID: guildID, Kind: "message", Delivery: raw}
}

func discordInteractionDelivery(guildID string, interaction map[string]any) ingress.DiscordDelivery {
	raw, _ := json.Marshal(map[string]any{"kind": "interaction", "interaction": interaction})
	return ingress.DiscordDelivery{GuildID: guildID, Kind: "interaction", Delivery: raw}
}

func discordTestMessage() map[string]any {
	return map[string]any{
		"id": "m1", "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "hello <@123>", "sentAt": "2026-12-09T00:00:00Z",
	}
}

func TestDiscordTransportMessageRunsTurnAndReplies(t *testing.T) {
	r, fake, legacy, threadRunner, threads := newDiscordTransportRegistry(t)
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery(testDiscordGuildID, discordTestMessage()))

	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if threadRunner.calls[0].text != "hello @123" {
		t.Fatalf("turn text = %q, want hello @123 (mentions stripped)", threadRunner.calls[0].text)
	}
	if threadRunner.calls[0].agentID != "agent-1" {
		t.Fatalf("turn agent = %q, want agent-1", threadRunner.calls[0].agentID)
	}
	if len(legacy.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (the thread runner serves it)", len(legacy.calls))
	}
	// The link thread carries the guild name and the snippet.
	waitFor(t, func() bool { return len(threads.calls) == 1 })
	link := threads.calls[0]
	if link.ConnectionID != "discord:"+testDiscordGuildID || link.PlatformChannelID != testDiscordChannelID || link.ThreadKey != "m1" || link.IsDirect {
		t.Fatalf("link = %+v, want discord:G1 / C1 / m1 / not direct", link)
	}
	if link.Title != "Guild · hello @123" {
		t.Fatalf("link title = %q, want Guild · hello @123", link.Title)
	}
	// The working post went up with a Stop button, then the answer
	// edited it.
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
	posts := fake.callsFor("createMessage")
	if len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1 (working post)", len(posts))
	}
	if posts[0]["content"] != telegramWorkingText {
		t.Fatalf("working post = %v, want %q", posts[0]["content"], telegramWorkingText)
	}
	buttons, ok := posts[0]["buttons"].([]any)
	if !ok || len(buttons) != 1 {
		t.Fatalf("working buttons = %v, want one action row", posts[0]["buttons"])
	}
	edits := fake.callsFor("editMessage")
	if edits[0]["messageId"] != "msg-1" || edits[0]["content"] != "the answer" {
		t.Fatalf("answer edit = %v, want msg-1 with the answer", edits[0])
	}
	// Reactions mark the origin message received, then done.
	waitFor(t, func() bool { return len(fake.callsFor("react")) == 2 })
	reacts := fake.callsFor("react")
	if len(reacts) != 2 {
		t.Fatalf("react calls = %d, want 2 (received, done)", len(reacts))
	}
	if reacts[0]["emoji"] != "👀" || reacts[1]["emoji"] != "✅" {
		t.Fatalf("reactions = %v, want 👀 then ✅", reacts)
	}
}

func TestDiscordTransportMessageDeduped(t *testing.T) {
	r, _, _, threadRunner, _ := newDiscordTransportRegistry(t)
	ctx := context.Background()
	delivery := discordMessageDelivery(testDiscordGuildID, discordTestMessage())
	r.HandleDiscordDelivery(ctx, delivery)
	r.HandleDiscordDelivery(ctx, delivery)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// Give the duplicate a moment to run a second turn if dedup
	// failed: it must not.
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.calls) != 1 {
		t.Fatalf("turns = %d, want 1 (duplicate dropped)", len(threadRunner.calls))
	}
}

func TestDiscordTransportNoOrchestrator(t *testing.T) {
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	r.connections[PlatformDiscord][testDiscordGuildID].OrchestratorAgentID = nil
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	waitFor(t, func() bool { return len(fake.callsFor("createMessage")) == 1 })
	if len(threadRunner.calls) != 0 {
		t.Fatalf("turns = %d, want 0", len(threadRunner.calls))
	}
	if got := fake.callsFor("createMessage")[0]["content"]; got != discordNoAgentText {
		t.Fatalf("post = %v, want the no-agent text", got)
	}
}

func TestDiscordTransportNoTurnRunner(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	r.TurnRunner = nil
	r.TurnRunnerToThread = nil
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	if len(fake.recorded()) != 0 {
		t.Fatalf("calls = %d, want 0 (dropped, no runner)", len(fake.recorded()))
	}
}

func TestDiscordTransportFilesFallback(t *testing.T) {
	r, _, _, threadRunner, _ := newDiscordTransportRegistry(t)
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, map[string]any{
		"id": "m2", "channelId": testDiscordChannelID, "authorId": "u1", "content": "",
		"attachments": []any{map[string]any{"id": "a1", "filename": "pic.png"}},
	}))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if threadRunner.calls[0].text != "(Attached files: pic.png)" {
		t.Fatalf("turn text = %q, want the file-names fallback", threadRunner.calls[0].text)
	}
}

func TestDiscordTransportBusy(t *testing.T) {
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	threadRunner.err = &teamapi.Error{Code: "turn_busy", Message: "busy", Status: 409}
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	// The working post is removed and the busy text posts fresh.
	waitFor(t, func() bool { return len(fake.callsFor("createMessage")) == 2 })
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post dropped)", len(fake.callsFor("deleteMessage")))
	}
	posts := fake.callsFor("createMessage")
	if posts[1]["content"] != telegramBusyText {
		t.Fatalf("second post = %v, want the busy text", posts[1]["content"])
	}
	waitFor(t, func() bool { return len(fake.callsFor("react")) == 2 })
	reacts := fake.callsFor("react")
	if len(reacts) != 2 || reacts[1]["emoji"] != "❌" {
		t.Fatalf("reactions = %v, want received then failed", reacts)
	}
}

func TestDiscordTransportInterrupted(t *testing.T) {
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	threadRunner.err = turns.ErrInterrupted
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, discordTestMessage()))
	// The working post becomes "Stopped.".
	waitFor(t, func() bool { return len(fake.callsFor("editMessage")) == 1 })
	if got := fake.callsFor("editMessage")[0]["content"]; got != telegramStoppedText {
		t.Fatalf("edit = %v, want Stopped.", got)
	}
	waitFor(t, func() bool { return len(fake.callsFor("react")) == 2 })
	reacts := fake.callsFor("react")
	if len(reacts) != 2 || reacts[1]["emoji"] != "⏹️" {
		t.Fatalf("reactions = %v, want received then stopped", reacts)
	}
}

func TestDiscordTransportApprovalCardAndTap(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	ctx := context.Background()
	// The turn started on this guild/channel/thread, by u1.
	r.recordDiscordTurnOrigin("agent-1", "thread-1", testDiscordGuildID, testDiscordChannelID, "m1", "u1")
	var responderCalls []string
	r.ApprovalResponder = func(_ context.Context, requestID json.RawMessage, decision string) error {
		responderCalls = append(responderCalls, decision)
		return nil
	}
	req := &acp.PendingRequest{ID: json.RawMessage("7"), AgentID: "agent-1", ThreadID: "thread-1"}
	r.HandlePendingApproval(req)
	// The card posts to the channel that started the turn, with
	// Approve/Deny buttons carrying the shared tokens.
	waitFor(t, func() bool { return len(fake.callsFor("createMessage")) == 1 })
	card := fake.callsFor("createMessage")[0]
	if card["channelId"] != testDiscordChannelID {
		t.Fatalf("card channel = %v, want C1", card["channelId"])
	}
	buttons, ok := card["buttons"].([]any)
	if !ok || len(buttons) != 1 {
		t.Fatalf("card buttons = %v, want one action row", card["buttons"])
	}
	row, _ := buttons[0].(map[string]any)
	elements, _ := row["components"].([]any)
	if len(elements) != 2 {
		t.Fatalf("card elements = %v, want Approve + Deny", row["components"])
	}
	acceptBtn, _ := elements[0].(map[string]any)
	acceptID, _ := acceptBtn["custom_id"].(string)
	if !strings.HasPrefix(acceptID, "openbot:accept:") {
		t.Fatalf("accept custom id = %q, want openbot:accept:<token>", acceptID)
	}
	if acceptBtn["style"] != float64(1) {
		t.Errorf("accept style = %v, want 1 (primary)", acceptBtn["style"])
	}
	denyBtn, _ := elements[1].(map[string]any)
	if denyBtn["style"] != float64(4) {
		t.Errorf("deny style = %v, want 4 (danger)", denyBtn["style"])
	}
	// The author taps Approve: the held request is answered and
	// the card is edited with the outcome.
	r.HandleDiscordDelivery(ctx, discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i1", "channelId": testDiscordChannelID, "messageId": "msg-1", "userId": "u1", "customId": acceptID,
	}))
	if len(responderCalls) != 1 || responderCalls[0] != "accept" {
		t.Fatalf("responder calls = %v, want [accept]", responderCalls)
	}
	waitFor(t, func() bool {
		for _, edit := range fake.callsFor("editMessage") {
			if content, _ := edit["content"].(string); strings.Contains(content, "Approved by <@u1>.") {
				return true
			}
		}
		return false
	})
}

func TestDiscordTransportApprovalWrongUser(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	ctx := context.Background()
	req := &acp.PendingRequest{ID: json.RawMessage("7"), AgentID: "agent-1"}
	r.mu.Lock()
	_, accept, _, err := r.registerPendingApproval(req, testDiscordGuildID, "m1", testDiscordChannelID, "u1", PlatformDiscord, "card text")
	r.mu.Unlock()
	if err != nil {
		t.Fatalf("registerPendingApproval: %v", err)
	}
	called := false
	r.ApprovalResponder = func(_ context.Context, _ json.RawMessage, _ string) error {
		called = true
		return nil
	}
	r.HandleDiscordDelivery(ctx, discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i1", "channelId": testDiscordChannelID, "messageId": "m9", "userId": "u2", "customId": "openbot:accept:" + accept,
	}))
	if called {
		t.Fatal("responder called by the wrong user, want no answer")
	}
	// The private note posts in a goroutine, like the Slack lane.
	waitFor(t, func() bool { return len(fake.callsFor("interactionReply")) == 1 })
	privates := fake.callsFor("interactionReply")
	if len(privates) != 1 {
		t.Fatalf("interactionReply calls = %d, want 1 (only-requester note)", len(privates))
	}
	if content, _ := privates[0]["content"].(string); !strings.Contains(content, "Only <@u1>") {
		t.Fatalf("private note = %q, want the only-requester note naming u1", content)
	}
}

func TestDiscordTransportApprovalUnknownToken(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	r.HandleDiscordDelivery(context.Background(), discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i1", "channelId": testDiscordChannelID, "messageId": "m9", "userId": "u1", "customId": "openbot:accept:nope",
	}))
	edits := fake.callsFor("editMessage")
	if len(edits) != 1 || edits[0]["content"] != telegramRequestInactiveText {
		t.Fatalf("edits = %v, want the card edited with the inactive text", edits)
	}
}

func TestDiscordTransportStopTap(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	ctx := context.Background()
	r.mu.Lock()
	token, _, err := r.discordRegisterStop("agent-1", "thread-1", testDiscordGuildID, testDiscordChannelID, "u1")
	r.mu.Unlock()
	if err != nil {
		t.Fatalf("discordRegisterStop: %v", err)
	}
	var interrupts []string
	r.TurnInterrupt = func(_ context.Context, agentID string) bool {
		interrupts = append(interrupts, agentID)
		return true
	}
	r.HandleDiscordDelivery(ctx, discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i1", "channelId": testDiscordChannelID, "messageId": "m9", "userId": "u1", "customId": "openbot:stop:" + token,
	}))
	waitFor(t, func() bool { return len(interrupts) == 1 })
	if interrupts[0] != "agent-1" {
		t.Fatalf("interrupts = %v, want [agent-1]", interrupts)
	}
	// A second tap on the same token finds nothing (claimed).
	r.HandleDiscordDelivery(ctx, discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i2", "channelId": testDiscordChannelID, "messageId": "m9", "userId": "u1", "customId": "openbot:stop:" + token,
	}))
	// A tap by anyone but the author gets the private note and no
	// interrupt.
	r.mu.Lock()
	token2, _, err := r.discordRegisterStop("agent-1", "thread-1", testDiscordGuildID, testDiscordChannelID, "u1")
	r.mu.Unlock()
	if err != nil {
		t.Fatalf("discordRegisterStop: %v", err)
	}
	r.HandleDiscordDelivery(ctx, discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i3", "channelId": testDiscordChannelID, "messageId": "m9", "userId": "u2", "customId": "openbot:stop:" + token2,
	}))
	waitFor(t, func() bool { return len(fake.callsFor("interactionReply")) == 1 })
	if len(interrupts) != 1 {
		t.Fatalf("interrupts = %d, want 1 (wrong-user tap ignored)", len(interrupts))
	}
}

func TestDiscordTransportRemoved(t *testing.T) {
	r, _, _, _, _ := newDiscordTransportRegistry(t)
	raw, _ := json.Marshal(map[string]any{"kind": "removed"})
	r.HandleDiscordDelivery(context.Background(), ingress.DiscordDelivery{GuildID: testDiscordGuildID, Kind: "removed", Delivery: raw})
	if got := r.connections[PlatformDiscord][testDiscordGuildID].State; got != "invalid_token" {
		t.Fatalf("connection state = %q, want invalid_token", got)
	}
}

func TestDiscordTransportUnknownGuildAndKind(t *testing.T) {
	r, fake, _, threadRunner, _ := newDiscordTransportRegistry(t)
	ctx := context.Background()
	r.HandleDiscordDelivery(ctx, discordMessageDelivery("G9", discordTestMessage()))
	if len(threadRunner.calls) != 0 || len(fake.recorded()) != 0 {
		t.Fatalf("unknown guild ran a turn or posted, want dropped")
	}
	if len(r.DiscordDeliveries()) != 1 {
		t.Fatalf("recorded deliveries = %d, want 1 (still recorded)", len(r.DiscordDeliveries()))
	}
	raw, _ := json.Marshal(map[string]any{"kind": "message", "message": discordTestMessage()})
	r.HandleDiscordDelivery(ctx, ingress.DiscordDelivery{GuildID: testDiscordGuildID, Kind: "bogus", Delivery: raw})
	if len(threadRunner.calls) != 0 {
		t.Fatalf("unknown kind ran a turn, want dropped")
	}
}

func TestDiscordTransportApprovalCardNeedsOrigin(t *testing.T) {
	r, fake, _, _, _ := newDiscordTransportRegistry(t)
	// No turn origin recorded for this agent/thread: no card.
	req := &acp.PendingRequest{ID: json.RawMessage("7"), AgentID: "agent-1", ThreadID: "thread-9"}
	r.HandlePendingApproval(req)
	if len(fake.recorded()) != 0 {
		t.Fatalf("calls = %d, want 0 (no origin, no card)", len(fake.recorded()))
	}
}
