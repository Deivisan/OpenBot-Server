package connectors

import (
	"encoding/json"
	"testing"
)

func discordMessageBody(t *testing.T, message map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"kind": "message", "message": message})
	if err != nil {
		t.Fatalf("marshal delivery: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal delivery: %v", err)
	}
	return body
}

func TestDiscordPlainText(t *testing.T) {
	cases := map[string]string{
		"hello <@123>":               "hello @123",
		"hello <@!123>":              "hello @123",
		"ping <@&456>":               "ping @role:456",
		"see <#789>":                 "see #789",
		"emoji <:wave:111>":          "emoji :wave:",
		"animated <a:party:222>":     "animated :party:",
		"  padded  ":                 "padded",
		"no markup":                  "no markup",
		"<@123> <@123>":              "@123 @123",
		"mix <@1> <@&2> <#3> <:e:4>": "mix @1 @role:2 #3 :e:",
	}
	for in, want := range cases {
		if got := discordPlainText(in); got != want {
			t.Errorf("discordPlainText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiscordMentionIDs(t *testing.T) {
	got := discordMentionIDs("hi <@123> and <@!456> and <@123> but not <@&789> or <#111>")
	want := []string{"123", "456"}
	if len(got) != len(want) {
		t.Fatalf("mentions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mentions = %v, want %v", got, want)
		}
	}
	if got := discordMentionIDs("no mentions"); len(got) != 0 {
		t.Fatalf("mentions = %v, want none", got)
	}
}

func TestDiscordCustomID(t *testing.T) {
	if got := discordCustomID("accept", "tok1"); got != "openbot:accept:tok1" {
		t.Fatalf("custom id = %q, want openbot:accept:tok1", got)
	}
}

func TestParseDiscordInboundMessage(t *testing.T) {
	body := discordMessageBody(t, map[string]any{
		"id":            "m1",
		"channelId":     "c1",
		"authorId":      "u1",
		"authorName":    "Deivi",
		"authorRoleIds": []any{"r1", "r2"},
		"content":       "hello <@123> and <@&456> in <#789> <:wave:111>",
		"attachments": []any{
			map[string]any{"id": "a1", "filename": "doc.pdf", "contentType": "application/pdf", "size": float64(123), "url": "https://cdn.example/doc.pdf"},
		},
		"sentAt": "2026-12-09T00:00:00Z",
	})
	msg := parseDiscordInboundMessage(body)
	if msg == nil {
		t.Fatal("message is nil, want parsed")
	}
	if msg.dedupKey != "c1:m1" {
		t.Errorf("dedupKey = %q, want c1:m1", msg.dedupKey)
	}
	if msg.threadKey != "m1" {
		t.Errorf("threadKey = %q, want m1 (no reply)", msg.threadKey)
	}
	if msg.text != "hello @123 and @role:456 in #789 :wave:" {
		t.Errorf("text = %q", msg.text)
	}
	if len(msg.mentionedUserIDs) != 1 || msg.mentionedUserIDs[0] != "123" {
		t.Errorf("mentions = %v, want [123]", msg.mentionedUserIDs)
	}
	if len(msg.authorRoleIDs) != 2 || msg.authorRoleIDs[0] != "r1" {
		t.Errorf("roles = %v, want [r1 r2]", msg.authorRoleIDs)
	}
	if len(msg.files) != 1 || msg.files[0].name != "doc.pdf" || msg.files[0].mimeType != "application/pdf" || msg.files[0].size != 123 {
		t.Errorf("files = %+v", msg.files)
	}
	if msg.isDirect || msg.requiresLink {
		t.Errorf("isDirect=%v requiresLink=%v, want both false (Bun always false)", msg.isDirect, msg.requiresLink)
	}
}

func TestParseDiscordInboundMessageReplyThread(t *testing.T) {
	// A reply to the bot's own message continues that message's
	// thread (rootId wins, messageId is the fallback).
	body := discordMessageBody(t, map[string]any{
		"id": "m2", "channelId": "c1", "authorId": "u1", "content": "follow-up",
		"replyTo": map[string]any{"messageId": "m0", "authorIsBot": true, "rootId": "root1"},
	})
	if msg := parseDiscordInboundMessage(body); msg == nil || msg.threadKey != "root1" {
		t.Fatalf("threadKey = %v, want root1", msg)
	}
	body = discordMessageBody(t, map[string]any{
		"id": "m3", "channelId": "c1", "authorId": "u1", "content": "follow-up",
		"replyTo": map[string]any{"messageId": "m0", "authorIsBot": true},
	})
	if msg := parseDiscordInboundMessage(body); msg == nil || msg.threadKey != "m0" {
		t.Fatalf("threadKey = %v, want m0", msg)
	}
	// A reply to another user starts a thread of its own.
	body = discordMessageBody(t, map[string]any{
		"id": "m4", "channelId": "c1", "authorId": "u1", "content": "reply",
		"replyTo": map[string]any{"messageId": "m0", "authorIsBot": false, "rootId": "root1"},
	})
	if msg := parseDiscordInboundMessage(body); msg == nil || msg.threadKey != "m4" {
		t.Fatalf("threadKey = %v, want m4", msg)
	}
}

func TestParseDiscordInboundMessageInvalid(t *testing.T) {
	for _, body := range []map[string]any{
		{},
		{"kind": "message"},
		discordMessageBody(t, map[string]any{"channelId": "c1", "authorId": "u1", "content": "x"}),
		discordMessageBody(t, map[string]any{"id": "m1", "authorId": "u1", "content": "x"}),
		discordMessageBody(t, map[string]any{"id": "m1", "channelId": "c1", "content": "x"}),
	} {
		if msg := parseDiscordInboundMessage(body); msg != nil {
			t.Errorf("parse(%v) = %+v, want nil", body, msg)
		}
	}
	// A message with no text but an attachment still parses: the
	// file names ride as the turn text.
	body := discordMessageBody(t, map[string]any{
		"id": "m5", "channelId": "c1", "authorId": "u1", "content": "",
		"attachments": []any{map[string]any{"id": "a1", "filename": "pic.png"}},
	})
	if msg := parseDiscordInboundMessage(body); msg == nil || len(msg.files) != 1 {
		t.Fatalf("attachment-only message = %v, want parsed with 1 file", msg)
	}
}

func discordInteractionBody(t *testing.T, interaction map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"kind": "interaction", "interaction": interaction})
	if err != nil {
		t.Fatalf("marshal delivery: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal delivery: %v", err)
	}
	return body
}

func TestParseDiscordInboundAction(t *testing.T) {
	cases := []struct {
		customID string
		kind     string
		decision string
		token    string
	}{
		{"openbot:accept:tok1", "approval", "accept", "tok1"},
		{"openbot:decline:tok2", "approval", "decline", "tok2"},
		{"openbot:stop:tok3", "stop", "", "tok3"},
	}
	for _, tc := range cases {
		body := discordInteractionBody(t, map[string]any{
			"id": "i1", "channelId": "c1", "messageId": "m9", "userId": "u1", "customId": tc.customID,
		})
		action := parseDiscordInboundAction(body)
		if action == nil {
			t.Fatalf("parse(%q) is nil", tc.customID)
		}
		if action.kind != tc.kind || action.decision != tc.decision || action.token != tc.token {
			t.Errorf("parse(%q) = %+v, want kind=%s decision=%s token=%s", tc.customID, action, tc.kind, tc.decision, tc.token)
		}
		if action.actorID != "u1" || action.channelID != "c1" || action.messageID != "m9" || action.replyHandle != "i1" {
			t.Errorf("parse(%q) = %+v, want actor u1 channel c1 message m9 handle i1", tc.customID, action)
		}
	}
}

func TestParseDiscordInboundActionInvalid(t *testing.T) {
	invalid := []string{
		"accept:tok1",              // missing prefix
		"other:accept:tok1",        // wrong prefix
		"openbot:accept",           // no token
		"openbot:accept:",          // empty token
		"openbot:accept:tok:extra", // extra part
		"openbot:foo:tok1",         // unknown action
		"openbot::tok1",            // empty action
		"",
	}
	for _, customID := range invalid {
		body := discordInteractionBody(t, map[string]any{
			"id": "i1", "channelId": "c1", "messageId": "m9", "userId": "u1", "customId": customID,
		})
		if action := parseDiscordInboundAction(body); action != nil {
			t.Errorf("parse(%q) = %+v, want nil", customID, action)
		}
	}
	// No interaction, no user, no channel: nil.
	if action := parseDiscordInboundAction(map[string]any{"kind": "interaction"}); action != nil {
		t.Errorf("parse without interaction = %+v, want nil", action)
	}
	body := discordInteractionBody(t, map[string]any{
		"id": "i1", "channelId": "c1", "customId": "openbot:accept:tok1",
	})
	if action := parseDiscordInboundAction(body); action != nil {
		t.Errorf("parse without user = %+v, want nil", action)
	}
}
