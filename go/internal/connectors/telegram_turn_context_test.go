package connectors

import (
	"context"
	"strings"
	"testing"
)

func TestTelegramTurnContextReply(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	msg := telegramMessage(testTelegramGroup, "group", 23, 555, "Deivi", "answer this")
	msg["reply_to_message"] = map[string]any{
		"message_id": 20,
		"date":       1699999000,
		"from": map[string]any{
			"id":         556,
			"is_bot":     false,
			"first_name": "Ana",
		},
		"chat": map[string]any{"id": telegramJSONNumber(testTelegramGroup), "type": "group"},
		"text": "quoted",
	}
	body := telegramUpdateJSON(t, 4, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	// The replied-to message is also the thread root, so Bun
	// shows it in the earlier-messages block too (history thread
	// branch) and in the replyTo block.
	want := "--- earlier messages (context, oldest first, with their message id) ---\n" +
		"[2023-11-14T21:56:40.000Z] (id 20) Ana: quoted\n" +
		"--- the message this one replies to (context) ---\n" +
		"[2023-11-14T21:56:40.000Z] Ana: quoted\n" +
		"--- message ---\nanswer this"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
}

func TestTelegramTurnContextHistory(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramGroup)
	// Two plain group messages: remembered, no turn (no mention).
	for i, m := range []map[string]any{
		telegramMessage(testTelegramGroup, "group", 11, 555, "Deivi", "first"),
		telegramMessage(testTelegramGroup, "group", 12, 556, "Ana", "second"),
	} {
		body := telegramUpdateJSON(t, 11+i, map[string]any{"message": m})
		r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))
	}
	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0 before the mention", len(turns.calls))
	}
	msg := telegramMessage(testTelegramGroup, "group", 13, 555, "Deivi", "@testbot third")
	msg["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 8}}
	body := telegramUpdateJSON(t, 13, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramGroup, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	want := "--- earlier messages (context, oldest first, with their message id) ---\n" +
		"[2023-11-14T22:13:20.000Z] (id 11) Deivi: first\n" +
		"[2023-11-14T22:13:20.000Z] (id 12) Ana: second\n" +
		"--- message ---\nthird"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
}

func TestTelegramTurnContextDirectNoContext(t *testing.T) {
	r, _, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	msg := telegramMessage(testTelegramChatID, "private", 31, 555, "Deivi", "hi")
	body := telegramUpdateJSON(t, 6, map[string]any{"message": msg})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if len(turns.calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns.calls))
	}
	if turns.calls[0].text != "hi" {
		t.Fatalf("turn text = %q, want the message unchanged (no context in a direct chat)", turns.calls[0].text)
	}
	if strings.Contains(turns.calls[0].text, "--- message ---") {
		t.Fatalf("turn text = %q, want no context marker", turns.calls[0].text)
	}
}
