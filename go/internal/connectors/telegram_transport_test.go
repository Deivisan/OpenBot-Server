package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeTurnRunner records turn calls and answers with a scripted
// reply/status/error. It stands in for the turn driver
// (Registry.TurnRunner), which the daemon wires to
// turns.Driver.SendMessage.
type fakeTurnRunner struct {
	calls  []turnCall
	reply  string
	status string
	turnID string
	err    error
}

type turnCall struct {
	agentID  string
	text     string
	draftIDs []string
}

func (f *fakeTurnRunner) run(_ context.Context, agentID, text string, draftIDs []string) (string, string, string, error) {
	f.calls = append(f.calls, turnCall{agentID: agentID, text: text, draftIDs: draftIDs})
	return f.turnID, f.reply, f.status, f.err
}

const (
	testTelegramBotID  = "123456789"
	testTelegramChatID = "987654321"
	testTelegramGroup  = "-1001234567890"
)

// newLinkedTelegramRegistry builds a registry with a linked Telegram
// chat (bot username "testbot", orchestrator agent-1) and a fake turn
// runner answering "ok". The fake telegram call answers getMe,
// sendMessage (messageId 1, 2, ...), answerCallbackQuery and
// setMessageReaction.
func newLinkedTelegramRegistry(t *testing.T, chatID string) (*Registry, *fakeTelegramCall, *fakeTurnRunner) {
	t.Helper()
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	fake := &fakeTelegramCall{}
	r.TelegramCall = fake.call
	turns := &fakeTurnRunner{reply: "ok", status: "completed"}
	r.TurnRunner = turns.run
	ctx := context.Background()
	if err := r.LinkTelegramChat(ctx, testTelegramBotID, chatID, "Chat"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	if err := r.SetOrchestrator(PlatformTelegram, chatID, "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	return r, fake, turns
}

// telegramUpdateJSON renders a Telegram update body from a message
// map. Extra top-level keys (edited_message, callback_query,
// my_chat_member, ...) are merged in.
func telegramUpdateJSON(t *testing.T, updateID int, extra map[string]any) []byte {
	t.Helper()
	body := map[string]any{"update_id": updateID}
	for key, value := range extra {
		body[key] = value
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	return raw
}

func telegramMessage(chatID, chatType string, messageID int, fromID int, firstName, text string) map[string]any {
	return map[string]any{
		"message_id": messageID,
		"date":       1700000000,
		"from": map[string]any{
			"id":         fromID,
			"is_bot":     false,
			"first_name": firstName,
		},
		"chat": map[string]any{
			"id":   telegramJSONNumber(chatID),
			"type": chatType,
		},
		"text": text,
	}
}

// telegramJSONNumber renders a chat id the way Telegram sends it: a
// JSON number, not a string.
func telegramJSONNumber(id string) json.Number {
	return json.Number(id)
}

func telegramDelivery(chatID string, body []byte) ingress.Delivery {
	return ingress.Delivery{
		ChatID: chatID,
		BotID:  testTelegramBotID,
		Body:   body,
		Title:  "Chat",
	}
}

// sendMessageParams decodes a recorded sendMessage call's params.
func sendMessageParams(t *testing.T, call telegramCallRecord) map[string]any {
	t.Helper()
	var params map[string]any
	if err := json.Unmarshal(call.params, &params); err != nil {
		t.Fatalf("unmarshal sendMessage params: %v", err)
	}
	return params
}

func TestTelegramTransportDirectMessage(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello bot"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if turns.calls[0].agentID != "agent-1" || turns.calls[0].text != "hello bot" {
		t.Fatalf("turn = %+v, want agent-1 / %q", turns.calls[0], "hello bot")
	}
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(sends))
	}
	params := sendMessageParams(t, sends[0])
	// chat_id travels as a JSON number (Bun #chatNumber); decoding
	// into map[string]any gives float64, and fmt.Sprint of a
	// float64 uses scientific notation — compare numerically.
	chatID, ok := params["chat_id"].(float64)
	if !ok || int64(chatID) != 987654321 {
		t.Fatalf("chat_id = %v, want %s", params["chat_id"], testTelegramChatID)
	}
	if params["text"] != telegramWorkingText {
		t.Fatalf("text = %v, want %q (working post)", params["text"], telegramWorkingText)
	}
	// The reply edits the working post into the answer (Bun
	// postAnswer): no second send.
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (reply edits the working post)", len(edits))
	}
	if edits[0]["text"] != "ok" {
		t.Fatalf("edit text = %v, want %q", edits[0]["text"], "ok")
	}
	// The message got a received reaction first, then a done reaction.
	reactions := fake.callsFor("setMessageReaction")
	if len(reactions) != 2 {
		t.Fatalf("reactions = %d, want 2 (received + done)", len(reactions))
	}
}

func TestTelegramTransportGroupMention(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	msg := telegramMessage(testTelegramGroup, "group", 21, 555, "Deivi", "@testbot hello group")
	msg["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 8}}
	body := telegramUpdateJSON(t, 2, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 1 || turns.calls[0].text != "hello group" {
		t.Fatalf("turns = %+v, want one turn with %q", turns.calls, "hello group")
	}
	// Working post out, reply edited into it.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(fake.callsFor("sendMessage")))
	}
	if len(fake.callsFor("editMessageText")) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1 (reply edits the working post)", len(fake.callsFor("editMessageText")))
	}
}

func TestTelegramTransportGroupWithoutMentionIgnored(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	body := telegramUpdateJSON(t, 3, map[string]any{
		"message": telegramMessage(testTelegramGroup, "group", 22, 555, "Deivi", "just chatting"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0", len(turns.calls))
	}
	if len(fake.calls) != 1 { // only the link-time getMe
		t.Fatalf("telegram calls = %d, want 1 (getMe only)", len(fake.calls))
	}
}

func TestTelegramTransportGroupReplyToBot(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	msg := telegramMessage(testTelegramGroup, "group", 23, 555, "Deivi", "and then?")
	msg["reply_to_message"] = map[string]any{
		"message_id": 20,
		"from": map[string]any{
			"id":         123456789,
			"is_bot":     true,
			"first_name": "TestBot",
		},
		"chat": map[string]any{"id": telegramJSONNumber(testTelegramGroup), "type": "group"},
		"text": "previous answer",
	}
	body := telegramUpdateJSON(t, 4, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	// The reply rides the Bun replyTo context block now, not the
	// old "> author: text" prefix.
	want := "--- the message this one replies to (context) ---\nTestBot: previous answer\n--- message ---\nand then?"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
}

func TestTelegramTransportMentionStripsAstralPrefix(t *testing.T) {
	// The mention offset is in UTF-16 units: the emoji before it
	// counts two, so the byte offset differs from the UTF-16 offset.
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	msg := telegramMessage(testTelegramGroup, "group", 24, 555, "Deivi", "😀 @testbot hi there")
	msg["entities"] = []any{map[string]any{"type": "mention", "offset": 3, "length": 8}}
	body := telegramUpdateJSON(t, 5, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 1 || turns.calls[0].text != "😀  hi there" {
		t.Fatalf("turns = %+v, want one turn with %q", turns.calls, "😀  hi there")
	}
}

func TestTelegramTransportNonMessageIgnored(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	// An edited message and a chat-member event: neither is a
	// message, so neither starts a turn nor posts anything.
	edited := telegramMessage(testTelegramGroup, "group", 25, 555, "Deivi", "edited")
	body := telegramUpdateJSON(t, 6, map[string]any{"edited_message": edited})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))
	member := map[string]any{
		"chat": map[string]any{"id": telegramJSONNumber(testTelegramGroup), "type": "group"},
		"from": map[string]any{"id": 555, "is_bot": false, "first_name": "Deivi"},
		"date": 1700000000,
		"new_chat_member": map[string]any{
			"user":   map[string]any{"id": 777, "is_bot": false, "first_name": "Ana"},
			"status": "member",
		},
	}
	body = telegramUpdateJSON(t, 7, map[string]any{"my_chat_member": member})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0", len(turns.calls))
	}
	if len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("sendMessage calls = %d, want 0", len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramTransportDedup(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 8, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 12, 555, "Deivi", "once only"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1 (duplicate update_id dropped)", len(turns.calls))
	}
}

func TestTelegramTransportNoOrchestrator(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	fake := &fakeTelegramCall{}
	r.TelegramCall = fake.call
	turns := &fakeTurnRunner{reply: "ok", status: "completed"}
	r.TurnRunner = turns.run
	ctx := context.Background()
	if err := r.LinkTelegramChat(ctx, testTelegramBotID, testTelegramChatID, "Chat"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	body := telegramUpdateJSON(t, 9, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 13, 555, "Deivi", "hello?"),
	})
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0 (no orchestrator)", len(turns.calls))
	}
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (no-agent text)", len(sends))
	}
	if !strings.Contains(fmt.Sprint(sendMessageParams(t, sends[0])["text"]), "No agent can answer here yet") {
		t.Fatalf("text = %v, want the no-agent text", sendMessageParams(t, sends[0])["text"])
	}
}

func TestTelegramTransportTurnBusy(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.err = teamapi.ErrTurnBusy
	body := telegramUpdateJSON(t, 10, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 14, 555, "Deivi", "are you busy?"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working + busy)", len(sends))
	}
	if !strings.Contains(fmt.Sprint(sendMessageParams(t, sends[1])["text"]), "Too many requests are waiting") {
		t.Fatalf("text = %v, want the busy text", sendMessageParams(t, sends[1])["text"])
	}
	// The turn never started, so the working post is deleted.
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post)", len(fake.callsFor("deleteMessage")))
	}
	reactions := fake.callsFor("setMessageReaction")
	if len(reactions) != 2 {
		t.Fatalf("reactions = %d, want 2 (received + failed)", len(reactions))
	}
}

func TestTelegramTransportCallbackQuery(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 11, map[string]any{
		"callback_query": map[string]any{
			"id": "cb-1",
			"from": map[string]any{
				"id":         555,
				"is_bot":     false,
				"first_name": "Deivi",
			},
			"message": telegramMessage(testTelegramChatID, "private", 15, 555, "Deivi", "approve?"),
			"data":    "a:token-1",
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0 (callback is not a message)", len(turns.calls))
	}
	answers := fake.callsFor("answerCallbackQuery")
	if len(answers) != 1 {
		t.Fatalf("answerCallbackQuery calls = %d, want 1", len(answers))
	}
}

func TestTelegramTransportRemoved(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramGroup)
	body := telegramUpdateJSON(t, 12, map[string]any{
		"my_chat_member": map[string]any{
			"chat": map[string]any{"id": telegramJSONNumber(testTelegramGroup), "type": "group"},
			"from": map[string]any{"id": 555, "is_bot": false, "first_name": "Deivi"},
			"date": 1700000000,
			"new_chat_member": map[string]any{
				"user":   map[string]any{"id": 123456789, "is_bot": true, "first_name": "TestBot"},
				"status": "left",
			},
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	// The connection stays, marked removed; the driver is gone, so
	// Registry.Send fails honestly instead of posting to a dead chat.
	if _, err := r.Send(context.Background(), PlatformTelegram, testTelegramGroup, OutgoingMessage{Text: "hi"}); err == nil {
		t.Fatal("Send to removed chat succeeded, want error")
	}
	if len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("sendMessage calls = %d, want 0", len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramTransportRenamed(t *testing.T) {
	r, _, _ := newLinkedTelegramRegistry(t, testTelegramGroup)
	body := telegramUpdateJSON(t, 13, map[string]any{
		"message": map[string]any{
			"message_id": 26,
			"date":       1700000000,
			"from": map[string]any{
				"id":         555,
				"is_bot":     false,
				"first_name": "Deivi",
			},
			"chat": map[string]any{
				"id":   telegramJSONNumber(testTelegramGroup),
				"type": "group",
			},
			"new_chat_title": "New Group Name",
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	conn, ok := r.connections[PlatformTelegram][testTelegramGroup]
	if !ok {
		t.Fatal("connection gone after rename")
	}
	if conn.WorkspaceName != "New Group Name" {
		t.Fatalf("WorkspaceName = %q, want %q", conn.WorkspaceName, "New Group Name")
	}
}

func TestTelegramTransportMigration(t *testing.T) {
	r, _, _ := newLinkedTelegramRegistry(t, testTelegramGroup)
	body := telegramUpdateJSON(t, 14, map[string]any{
		"message": map[string]any{
			"message_id": 27,
			"date":       1700000000,
			"from": map[string]any{
				"id":         555,
				"is_bot":     false,
				"first_name": "Deivi",
			},
			"chat": map[string]any{
				"id":   telegramJSONNumber(testTelegramGroup),
				"type": "group",
			},
			"migrate_to_chat_id": -100999888777,
		},
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if _, ok := r.connections[PlatformTelegram][testTelegramGroup]; ok {
		t.Fatal("old chat connection still present after migration")
	}
	moved, ok := r.connections[PlatformTelegram]["-100999888777"]
	if !ok {
		t.Fatal("migrated chat connection missing")
	}
	if moved.State != "connected" {
		t.Fatalf("migrated state = %q, want connected", moved.State)
	}
}

func TestTelegramTransportSendChunks(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	long := strings.Repeat("x", 5000)
	id, err := r.Send(context.Background(), PlatformTelegram, testTelegramChatID, OutgoingMessage{Text: long})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 chunks", len(sends))
	}
	if id != "1" {
		t.Fatalf("first id = %q, want %q (first chunk)", id, "1")
	}
	for _, send := range sends {
		if got := telegramUTF16Len(fmt.Sprint(sendMessageParams(t, send)["text"])); got > telegramChunkLimit {
			t.Fatalf("chunk length = %d UTF-16 units, want <= %d", got, telegramChunkLimit)
		}
	}
}

func TestTelegramChunksFenceAware(t *testing.T) {
	text := "```\n" + strings.Repeat("code line\n", 400) + "```\n" + "after"
	chunks := telegramChunks(text, telegramChunkLimit)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want >= 2", len(chunks))
	}
	for _, chunk := range chunks {
		if telegramUTF16Len(chunk) > telegramChunkLimit {
			t.Fatalf("chunk length = %d, want <= %d", telegramUTF16Len(chunk), telegramChunkLimit)
		}
	}
	// The first chunk closes the fence it opened.
	if !strings.HasSuffix(chunks[0], "```") {
		t.Fatalf("first chunk = %q..., want it to close the fence", chunks[0][:40])
	}
}

func TestTelegramChunksAstralCountsTwo(t *testing.T) {
	// 2000 astral characters are 4000 UTF-16 units: over the limit,
	// so they must split even though they are only 2000 runes.
	text := strings.Repeat("😀", 2000)
	chunks := telegramChunks(text, telegramChunkLimit)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	if telegramUTF16Len(chunks[0]) > telegramChunkLimit {
		t.Fatalf("first chunk = %d UTF-16 units, want <= %d", telegramUTF16Len(chunks[0]), telegramChunkLimit)
	}
}

func TestTelegramTransportLoadRestoresTelegram(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	ctx := context.Background()
	if err := store.SaveCredentials(ctx, "telegram:"+testTelegramChatID, map[string]string{
		"botId":     testTelegramBotID,
		"chatId":    testTelegramChatID,
		"chatTitle": "Restored Chat",
	}); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	r := NewRegistry()
	r.CredentialStore = store
	fake := &fakeTelegramCall{}
	r.TelegramCall = fake.call
	if err := r.Load(ctx); err != nil {
		t.Fatalf("Load: %v", err)
	}
	conn, ok := r.connections[PlatformTelegram][testTelegramChatID]
	if !ok || !conn.Enabled || conn.State != "connected" {
		t.Fatalf("restored connection = %+v, ok=%v, want enabled+connected", conn, ok)
	}
	id, err := r.Send(ctx, PlatformTelegram, testTelegramChatID, OutgoingMessage{Text: "restored"})
	if err != nil {
		t.Fatalf("Send after Load: %v", err)
	}
	if id != "1" {
		t.Fatalf("first id = %q, want %q", id, "1")
	}
}

func TestTelegramTransportUnknownChatIgnored(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 15, map[string]any{
		"message": telegramMessage("111222333", "private", 30, 555, "Deivi", "wrong chat"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery("111222333", body))

	if len(turns.calls) != 0 || len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("turns = %d, sends = %d, want 0/0 (unknown chat)", len(turns.calls), len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramTransportBotMismatchIgnored(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	body := telegramUpdateJSON(t, 16, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 31, 555, "Deivi", "wrong bot"),
	})
	d := telegramDelivery(testTelegramChatID, body)
	d.BotID = "999888777"
	r.HandleTelegramDelivery(context.Background(), d)

	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0 (bot id mismatch)", len(turns.calls))
	}
}

func TestTelegramTransportEmptyReplyPostsNothing(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = ""
	body := telegramUpdateJSON(t, 17, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 32, 555, "Deivi", "say nothing"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	// An empty reply deletes the working post and posts nothing
	// else: the working post is the only send.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(fake.callsFor("sendMessage")))
	}
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post)", len(fake.callsFor("deleteMessage")))
	}
}

func TestTelegramTransportTurnFailure(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.err = errors.New("boom")
	body := telegramUpdateJSON(t, 18, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 33, 555, "Deivi", "break it"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	// A failed turn reacts failed and posts nothing but the working
	// post — which is deleted.
	if len(fake.callsFor("sendMessage")) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(fake.callsFor("sendMessage")))
	}
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (working post)", len(fake.callsFor("deleteMessage")))
	}
	reactions := fake.callsFor("setMessageReaction")
	if len(reactions) != 2 {
		t.Fatalf("reactions = %d, want 2 (received + failed)", len(reactions))
	}
}

func TestTelegramTransportNoTurnRunnerDrops(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	fake := &fakeTelegramCall{}
	r.TelegramCall = fake.call
	ctx := context.Background()
	if err := r.LinkTelegramChat(ctx, testTelegramBotID, testTelegramChatID, "Chat"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	body := telegramUpdateJSON(t, 19, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 34, 555, "Deivi", "nobody home"),
	})
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID, body))

	// No orchestrator is assigned, so the adapter posts the
	// telegramNoAgent text (Bun parity) — it does not need a turn
	// runner to tell the user no agent can answer yet. The text
	// rides through the HTML renderer like any other post, so the
	// ">" is escaped and parse_mode is HTML.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (no-agent text)", len(sends))
	}
	params := sendMessageParams(t, sends[0])
	if params["parse_mode"] != "HTML" {
		t.Fatalf("parse_mode = %v, want HTML", params["parse_mode"])
	}
	if params["text"] != "No agent can answer here yet. In OpenBot, open Marketplace &gt; Apps &gt; Telegram and click Add agent." {
		t.Fatalf("text = %v, want the rendered no-agent text", params["text"])
	}
}

// fakeTelegramSleep records 429 waits instead of sleeping: the
// driver retry must never block a test on a real retry-after.
type fakeTelegramSleep struct {
	waits []time.Duration
}

func (f *fakeTelegramSleep) sleep(_ context.Context, d time.Duration) error {
	f.waits = append(f.waits, d)
	return nil
}

// driveTelegramMessage delivers one inbound DM through the
// transport (turn reply "ok" from the helper registry).
func driveTelegramMessage(t *testing.T, r *Registry, updateID int, text string) {
	t.Helper()
	body := telegramUpdateJSON(t, updateID, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", text),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))
}

func rateLimitedCallError(retryAfter int) *ingress.CallError {
	return &ingress.CallError{Code: 429, Description: "Too Many Requests: retry after", RetryAfter: retryAfter}
}

// TestTelegramPostRetries429WithRetryAfter makes the first
// sendMessage fail with a 429 carrying retryAfter 2 and checks the
// driver waits 2s and wins on the second attempt (Bun #call: wait
// = retryAfter, capped at 60s).
func TestTelegramPostRetries429WithRetryAfter(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{rateLimitedCallError(2)}

	driveTelegramMessage(t, r, 1, "hi")

	// The 429 hits the working post (the first send): it retries
	// after 2s and wins, and the reply edits the working post into
	// the answer.
	if sends := fake.callsFor("sendMessage"); len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (429 then retry)", len(sends))
	}
	if len(sleep.waits) != 1 || sleep.waits[0] != 2*time.Second {
		t.Fatalf("waits = %v, want [2s]", sleep.waits)
	}
	if params := sendMessageParams(t, fake.callsFor("sendMessage")[1]); params["text"] != telegramWorkingText {
		t.Fatalf("retry text = %v, want the working text", params["text"])
	}
	edits := editParams(t, fake)
	if len(edits) != 1 || edits[0]["text"] != "ok" {
		t.Fatalf("edits = %+v, want one edit to the turn reply", edits)
	}
}

// TestTelegramPostRetries429WithoutRetryAfter checks a 429 with no
// retryAfter waits 1s (Bun: retryAfter ?? 1).
func TestTelegramPostRetries429WithoutRetryAfter(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{rateLimitedCallError(0)}

	driveTelegramMessage(t, r, 1, "hi")

	// The 429 hits the working post (the first send): it retries
	// after 1s and wins, and the reply edits the working post.
	if sends := fake.callsFor("sendMessage"); len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (429 then retry)", len(sends))
	}
	if len(sleep.waits) != 1 || sleep.waits[0] != time.Second {
		t.Fatalf("waits = %v, want [1s]", sleep.waits)
	}
}

// TestTelegramPostRetries429CapsWait checks a 429 with retryAfter
// 120 waits the 60s cap (Bun RATE_LIMIT_WAIT_LIMIT_S), not 120s.
func TestTelegramPostRetries429CapsWait(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{rateLimitedCallError(120)}

	driveTelegramMessage(t, r, 1, "hi")

	// The 429 hits the working post (the first send): it waits the
	// 60s cap, wins, and the reply edits the working post.
	if sends := fake.callsFor("sendMessage"); len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (429 then retry)", len(sends))
	}
	if len(sleep.waits) != 1 || sleep.waits[0] != 60*time.Second {
		t.Fatalf("waits = %v, want [60s]", sleep.waits)
	}
}

// TestTelegramPostRetries429Exhausts fails all four working-post
// attempts (1 + 3 retries, Bun RATE_LIMIT_RETRIES) and checks the
// driver stops there: no fifth working attempt. The turn still
// runs and its reply goes out as a fresh post.
func TestTelegramPostRetries429Exhausts(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{
		rateLimitedCallError(1),
		rateLimitedCallError(1),
		rateLimitedCallError(1),
		rateLimitedCallError(1),
	}

	driveTelegramMessage(t, r, 1, "hi")

	if sends := fake.callsFor("sendMessage"); len(sends) != 5 {
		t.Fatalf("sendMessage calls = %d, want 5 (4 working attempts + reply post)", len(sends))
	}
	if len(sleep.waits) != 3 {
		t.Fatalf("waits = %v, want 3 waits of 1s", sleep.waits)
	}
	for _, w := range sleep.waits {
		if w != time.Second {
			t.Fatalf("wait = %v, want 1s", w)
		}
	}
	if params := sendMessageParams(t, fake.callsFor("sendMessage")[4]); params["text"] != "ok" {
		t.Fatalf("fifth text = %v, want the turn reply", params["text"])
	}
}

// TestTelegramPostNoRetryOn403 checks a 403 is returned at once:
// one call, no wait, no retry.
func TestTelegramPostNoRetryOn403(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{
		&ingress.CallError{Code: 403, Description: "Forbidden: bot was blocked by the user"},
	}

	driveTelegramMessage(t, r, 1, "hi")

	// The 403 hits the working post (the first send): one call, no
	// wait, no retry — and the turn still runs, its reply going out
	// as a fresh post.
	if sends := fake.callsFor("sendMessage"); len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (failed working post + reply post)", len(sends))
	}
	if len(sleep.waits) != 0 {
		t.Fatalf("waits = %v, want none", sleep.waits)
	}
	if params := sendMessageParams(t, fake.callsFor("sendMessage")[1]); params["text"] != "ok" {
		t.Fatalf("second text = %v, want the turn reply", params["text"])
	}
}

// TestTelegramPost429ThenUnparsableFallsBack composes the two
// paths: the working post's first HTML send hits a 429 (retried),
// the retry hits a 400 parse-entities (plain fallback) — 3 sends,
// one 1s wait, the third plain with no parse_mode — and the reply
// edits the working post into the answer.
func TestTelegramPost429ThenUnparsableFallsBack(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = "a **bold** b"
	sleep := &fakeTelegramSleep{}
	r.TelegramSleep = sleep.sleep
	fake.sendMessageErrs = []error{
		rateLimitedCallError(1),
		&ingress.CallError{Code: 400, Description: "Bad Request: can't parse entities: ..."},
	}

	driveTelegramMessage(t, r, 1, "hi")

	sends := fake.callsFor("sendMessage")
	if len(sends) != 3 {
		t.Fatalf("sendMessage calls = %d, want 3 (HTML, HTML retry, plain)", len(sends))
	}
	if len(sleep.waits) != 1 || sleep.waits[0] != time.Second {
		t.Fatalf("waits = %v, want [1s]", sleep.waits)
	}
	if params := sendMessageParams(t, sends[1]); params["parse_mode"] != "HTML" {
		t.Errorf("retry parse_mode = %v, want HTML", params["parse_mode"])
	}
	third := sendMessageParams(t, sends[2])
	if _, ok := third["parse_mode"]; ok {
		t.Errorf("third parse_mode = %v, want absent (plain fallback)", third["parse_mode"])
	}
	if third["text"] != telegramWorkingText {
		t.Errorf("third text = %v, want the working text", third["text"])
	}
	edits := editParams(t, fake)
	if len(edits) != 1 || edits[0]["text"] != "a <b>bold</b> b" {
		t.Errorf("edits = %+v, want one edit to the rendered reply", edits)
	}
}
