package connectors

import (
	"strings"
	"testing"
)

func TestDiscordReplyRefParse(t *testing.T) {
	delivery := map[string]any{"message": map[string]any{
		"id": "m1", "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "see this", "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{},
		"replyTo": map[string]any{
			"messageId": "m0", "authorIsBot": false, "rootId": nil,
			"quote": map[string]any{
				"authorId": "u2", "authorName": "Ana", "content": "the file",
				"sentAt": "2026-12-09T00:00:00Z",
				"attachments": []any{map[string]any{
					"id": "a0", "filename": "quoted.pdf", "contentType": "application/pdf",
					"size": float64(16), "url": "https://cdn.discordapp.com/attachments/1/quoted.pdf",
				}},
				"embeds": []any{}, "forwarded": false,
			},
		},
	}}
	msg := parseDiscordInboundMessage(delivery)
	if msg == nil || msg.replyTo == nil {
		t.Fatalf("message = %+v, want a replyTo", msg)
	}
	if msg.replyTo.authorName != "Ana" || msg.replyTo.sentAt != "2026-12-09T00:00:00Z" {
		t.Fatalf("replyTo = %+v, want Ana/2026-12-09T00:00:00Z", msg.replyTo)
	}
	// The Bun discordContextText of the quote: plain text plus the
	// attached file names.
	if msg.replyTo.text != "the file\n(Attached files: quoted.pdf)" {
		t.Fatalf("replyTo text = %q, want the file plus the attached names", msg.replyTo.text)
	}
	// The quote's attachments still merge into the own files.
	if len(msg.files) != 1 || msg.files[0].name != "quoted.pdf" {
		t.Fatalf("files = %+v, want the quoted attachment as an own file", msg.files)
	}
}

func TestDiscordContextText(t *testing.T) {
	if got := discordContextText("hi", nil, nil, false); got != "hi" {
		t.Fatalf("context = %q, want the text alone", got)
	}
	if got := discordContextText("", nil, nil, true); got != "(Forwarded message: Discord did not give its text or files)" {
		t.Fatalf("context = %q, want the empty-forward marker", got)
	}
	if got := discordContextText("hi", nil, []string{"embed text"}, true); got != "(Forwarded message)\nhi\n(Embed)\nembed text" {
		t.Fatalf("context = %q, want forward + text + embed", got)
	}
}

func TestDiscordHistoryEntryText(t *testing.T) {
	body := discordHistoryAnswer(discordHistoryFixtureMessage(
		discordTestSnowflake(discordTestBaseMS), "Ana", false, "earlier", "",
		[]any{map[string]any{
			"id": discordTestSnowflake(discordTestBaseMS), "filename": "a.pdf",
			"contentType": "application/pdf", "size": float64(10),
			"url": "https://cdn.discordapp.com/attachments/1/a.pdf",
		}},
	))
	messages, err := decodeDiscordHistory(body)
	if err != nil {
		t.Fatalf("decodeDiscordHistory: %v", err)
	}
	entries := discordHistoryEntries(messages, "")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].text != "earlier\n(Attached files: a.pdf)" || entries[0].sentAt != "2026-12-09T00:00:00Z" {
		t.Fatalf("entry = %+v, want the context text and sentAt", entries[0])
	}
}

func TestDiscordTurnContextReplyAndHistory(t *testing.T) {
	before := discordTestSnowflake(discordTestBaseMS)
	earlier := []map[string]any{
		discordHistoryFixtureMessage(discordTestSnowflake(discordTestBaseMS-5*60_000), "Ana", false, "earlier", "", []any{}),
	}
	r, _, _, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), earlier)
	msg := map[string]any{
		"id": before, "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": "see this", "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{},
		"replyTo": map[string]any{
			"messageId": "m0", "authorIsBot": false, "rootId": nil,
			"quote": map[string]any{
				"authorId": "u2", "authorName": "Ana", "content": "the file",
				"sentAt":      "2026-12-09T00:00:00Z",
				"attachments": []any{}, "embeds": []any{}, "forwarded": false,
			},
		},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	text := threadRunner.calls[0].text
	earlierID := discordTestSnowflake(discordTestBaseMS - 5*60_000)
	want := "--- earlier messages (context, oldest first, with their message id) ---\n" +
		"[2026-12-09T00:00:00Z] (id " + earlierID + ") Ana: earlier\n" +
		"--- the message this one replies to (context) ---\n" +
		"[2026-12-09T00:00:00Z] Ana: the file\n" +
		"--- message ---\nsee this"
	if text != want {
		t.Fatalf("turn text = %q, want %q", text, want)
	}
}

func TestDiscordTurnContextNone(t *testing.T) {
	r, _, _, threadRunner := discordHistoryRegistry(t, []byte("discord-bytes"), nil)
	msg := map[string]any{
		"id": discordTestSnowflake(discordTestBaseMS), "channelId": testDiscordChannelID,
		"authorId": "u1", "authorName": "Deivi", "content": "hello",
		"sentAt": "2026-12-09T00:00:00Z", "attachments": []any{},
	}
	deliverDiscordFileMessage(t, r, msg)
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if got := threadRunner.calls[0].text; got != "hello" {
		t.Fatalf("turn text = %q, want the message unchanged (no context)", got)
	}
	if strings.Contains(threadRunner.calls[0].text, "--- message ---") {
		t.Fatalf("turn text = %q, want no context marker", threadRunner.calls[0].text)
	}
}
