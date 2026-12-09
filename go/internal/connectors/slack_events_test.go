package connectors

import (
	"testing"
)

// slackEventsBody builds an Events API body for tests: the team,
// the event_callback type and the event map.
func slackEventsBody(teamID string, event map[string]any) map[string]any {
	return map[string]any{
		"team_id":       teamID,
		"api_app_id":    "A123",
		"type":          "event_callback",
		"event_id":      "Ev01",
		"event_time":    1700000000,
		"event":         event,
		"authed_users":  []any{"Ubot"},
		"event_context": "1",
	}
}

func slackMessageEvent(channel, user, text string) map[string]any {
	return map[string]any{
		"type":         "message",
		"channel":      channel,
		"user":         user,
		"text":         text,
		"ts":           "1700000000.000100",
		"channel_type": "channel",
	}
}

func TestSlackInboundMessageAppMention(t *testing.T) {
	body := slackEventsBody("T123", map[string]any{
		"type":         "app_mention",
		"channel":      "C1",
		"user":         "U1",
		"text":         "hello <@Ubot> there",
		"ts":           "1700000000.000100",
		"channel_type": "channel",
	})
	msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1")
	if msg == nil {
		t.Fatal("app_mention returned nil, want a message")
	}
	if !msg.mentioned || msg.threadKey != "1700000000.000100" || msg.isDirect || msg.requiresLink {
		t.Fatalf("message = %+v, want a mentioned channel message", msg)
	}
	if msg.text != "hello  there" {
		t.Fatalf("text = %q, want the bot mention stripped", msg.text)
	}
	if msg.dedupKey != "C1:1700000000.000100" {
		t.Fatalf("dedupKey = %q", msg.dedupKey)
	}
}

func TestSlackInboundMessageDM(t *testing.T) {
	body := slackEventsBody("T123", slackMessageEvent("D1", "U1", "hi"))
	body["event"].(map[string]any)["channel_type"] = "im"
	msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1")
	if msg == nil || !msg.isDirect {
		t.Fatalf("DM message = %+v, want a direct message", msg)
	}
}

func TestSlackInboundMessageChannelWithoutMentionDropped(t *testing.T) {
	body := slackEventsBody("T123", slackMessageEvent("C1", "U1", "just chatting"))
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("channel message without a mention = %+v, want nil", msg)
	}
}

func TestSlackInboundMessageThreadReplyRequiresLink(t *testing.T) {
	event := slackMessageEvent("C1", "U1", "a reply")
	event["thread_ts"] = "1700000000.000050"
	body := slackEventsBody("T123", event)
	msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1")
	if msg == nil || !msg.requiresLink || msg.threadKey != "1700000000.000050" {
		t.Fatalf("thread reply = %+v, want requiresLink with the thread key", msg)
	}
}

func TestSlackInboundMessageThreadReplyMentioningBotDropped(t *testing.T) {
	event := slackMessageEvent("C1", "U1", "hey <@Ubot> in a thread")
	event["thread_ts"] = "1700000000.000050"
	body := slackEventsBody("T123", event)
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("thread reply mentioning the bot = %+v, want nil", msg)
	}
}

func TestSlackInboundMessageBotAndWrongTeamDropped(t *testing.T) {
	event := slackMessageEvent("C1", "Ubot", "from the bot")
	body := slackEventsBody("T123", event)
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("bot message = %+v, want nil", msg)
	}
	event = slackMessageEvent("C1", "U1", "hi")
	event["bot_id"] = "Bother"
	body = slackEventsBody("T123", event)
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("bot_id message = %+v, want nil", msg)
	}
	body = slackEventsBody("T999", slackMessageEvent("C1", "U1", "hi"))
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("wrong-team message = %+v, want nil", msg)
	}
}

func TestSlackInboundMessageFileShare(t *testing.T) {
	event := slackMessageEvent("D1", "U1", "")
	event["channel_type"] = "im"
	event["subtype"] = "file_share"
	event["files"] = []any{
		map[string]any{"id": "F1", "name": "notes.txt", "mimetype": "text/plain", "size": float64(12), "url_private_download": "https://files.slack.com/F1"},
		map[string]any{"id": "F2"},
	}
	body := slackEventsBody("T123", event)
	msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1")
	if msg == nil || len(msg.files) != 1 || msg.files[0].name != "notes.txt" {
		t.Fatalf("file_share message = %+v, want one file", msg)
	}
	event["subtype"] = "channel_join"
	body = slackEventsBody("T123", event)
	if msg := parseSlackInboundMessage(body, "T123", "Ubot", "B1"); msg != nil {
		t.Fatalf("channel_join message = %+v, want nil", msg)
	}
}

func TestSlackPlainText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hello <@Ubot>", "hello"},
		{"hi <@U123|bob>", "hi @U123"},
		{"see <#C1|general>", "see #general"},
		{"ping <!here> and <!subteam^S1|team>", "ping @here and team"},
		{"ping <!subteam^S1>", "ping @group:S1"},
		{"<https://example.com|Example>", "Example (https://example.com)"},
		{"<https://example.com>", "https://example.com"},
		{"<mailto:a@b.c|a@b.c>", "a@b.c"},
		{"<mailto:a@b.c|Alice>", "Alice (a@b.c)"},
		{"a &lt;b&gt; &amp; c", "a <b> & c"},
		{"  padded  ", "padded"},
	}
	for _, c := range cases {
		if got := slackPlainText(c.in, "Ubot", "B1"); got != c.want {
			t.Errorf("slackPlainText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// A mention of the bot id (not the bot user) disappears too.
	if got := slackPlainText("hey <@B1>", "Ubot", "B1"); got != "hey" {
		t.Errorf("slackPlainText bot-id mention = %q, want %q", got, "hey")
	}
}

func TestSlackInboundAction(t *testing.T) {
	payload := map[string]any{
		"type":    "block_actions",
		"team":    map[string]any{"id": "T123"},
		"user":    map[string]any{"id": "U1"},
		"channel": map[string]any{"id": "C1"},
		"message": map[string]any{"ts": "1700000000.000200", "thread_ts": "1700000000.000100"},
		"actions": []any{map[string]any{"action_id": "openbot_accept", "value": "tok1"}},
	}
	action := parseSlackInboundAction(payload, "T123")
	if action == nil || action.kind != "approval" || action.decision != "accept" || action.token != "tok1" {
		t.Fatalf("accept action = %+v, want an approval accept", action)
	}
	if action.threadID != "1700000000.000100" || action.messageID != "1700000000.000200" {
		t.Fatalf("action target = %+v", action)
	}
	payload["actions"] = []any{map[string]any{"action_id": "openbot_stop", "value": "tok2"}}
	action = parseSlackInboundAction(payload, "T123")
	if action == nil || action.kind != "stop" || action.token != "tok2" {
		t.Fatalf("stop action = %+v, want a stop", action)
	}
	payload["actions"] = []any{map[string]any{"action_id": "openbot_other", "value": "tok3"}}
	if action := parseSlackInboundAction(payload, "T123"); action != nil {
		t.Fatalf("unknown action = %+v, want nil", action)
	}
	payload["actions"] = []any{map[string]any{"action_id": "openbot_accept", "value": "tok1"}}
	payload["team"] = map[string]any{"id": "T999"}
	if action := parseSlackInboundAction(payload, "T123"); action != nil {
		t.Fatalf("wrong-team action = %+v, want nil", action)
	}
}
