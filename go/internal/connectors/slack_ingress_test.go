package connectors

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// The hermetic seam tests: a real ingress.Ingress that is never
// Acquire'd (no socket, no dial) with AttachSlackIngress bound to
// a fake transport registry (newSlackTransportRegistry: fake Slack
// Web API fixture + fake turn runner). Deliveries are driven
// through the socket's OnSlackDelivery field, exactly as the
// ingress read loop would invoke it.

func TestAttachSlackIngressNilNoop(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	r.AttachSlackIngress(nil) // must not panic

	var nilRegistry *Registry
	nilRegistry.AttachSlackIngress(nil)
	nilRegistry.AttachSlackIngress(ingress.New(ingress.Config{}))

	// A nil registry's handler answers 503 (no transport), never
	// panics in the read loop.
	ans := nilRegistry.SlackIngressHandler()(ingress.SlackDelivery{TeamID: testSlackTeamID, Kind: "events"})
	if ans.Status != 503 {
		t.Fatalf("nil-registry slack answer = %d, want 503", ans.Status)
	}
}

func TestSlackIngressAttachedDMRunsTurn(t *testing.T) {
	r, _, turns := newSlackTransportRegistry(t)
	ing := ingress.New(ingress.Config{})
	r.AttachSlackIngress(ing)
	if ing.OnSlackDelivery == nil {
		t.Fatal("AttachSlackIngress did not set OnSlackDelivery")
	}
	if r.SlackReady == nil {
		t.Fatal("AttachSlackIngress did not wire SlackReady")
	}
	// The readiness seam is the socket's own check: a never-opened
	// socket is not online, so it reports false.
	if r.SlackReady() {
		t.Fatal("SlackReady on a never-connected ingress = true, want false")
	}

	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := ing.OnSlackDelivery(ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if turns.calls[0].agentID != "agent-1" || turns.calls[0].text != "hi" {
		t.Fatalf("turn call = %+v, want agent-1/hi", turns.calls[0])
	}
}

func TestSlackIngressUnknownTeam404(t *testing.T) {
	r, _, turns := newSlackTransportRegistry(t)
	// Drive the handler constructor directly (the fake-transport
	// seam): no ingress socket involved.
	handler := r.SlackIngressHandler()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := handler(ingressSlackDelivery("T999", "events", slackEventsDelivery("T999", event)))
	if ans.Status != 404 {
		t.Fatalf("unknown-team status = %d, want 404", ans.Status)
	}
	// The delivery is still recorded (bounded record, no body).
	if got := r.SlackDeliveries(); len(got) != 1 || got[0].TeamID != "T999" || got[0].Status != 404 {
		t.Fatalf("recorded deliveries = %+v, want one T999/404 record", got)
	}
	time.Sleep(50 * time.Millisecond)
	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0 for an unknown team", len(turns.calls))
	}
}

func TestSlackIngressBotMessagesDropped(t *testing.T) {
	r, _, turns := newSlackTransportRegistry(t)
	handler := r.SlackIngressHandler()

	// The bot's own user id (loop prevention, Bun
	// slackInboundMessage: user == botUserID never reaches an agent).
	selfEvent := slackMessageEvent(testSlackChannelID, testSlackBotUserID, "my own post")
	selfEvent["channel_type"] = "im"
	body, _ := json.Marshal(slackEventsBody(testSlackTeamID, selfEvent))
	ans := handler(ingressSlackDelivery(testSlackTeamID, "events", body))
	if ans.Status != 200 {
		t.Fatalf("self-message status = %d, want 200 (answered, ignored)", ans.Status)
	}

	// Any bot-attributed message (bot_id set), even from another user.
	botEvent := slackMessageEvent(testSlackChannelID, "U1", "bot post")
	botEvent["channel_type"] = "im"
	botEvent["bot_id"] = "B999"
	botBodyMap := slackEventsBody(testSlackTeamID, botEvent)
	botBodyMap["event_id"] = "Ev02"
	botBody, _ := json.Marshal(botBodyMap)
	ans = handler(ingressSlackDelivery(testSlackTeamID, "events", botBody))
	if ans.Status != 200 {
		t.Fatalf("bot-message status = %d, want 200 (answered, ignored)", ans.Status)
	}

	time.Sleep(50 * time.Millisecond)
	if len(turns.calls) != 0 {
		t.Fatalf("turns = %d, want 0: bot/self messages never reach an agent", len(turns.calls))
	}
}

func TestSlackIngressFilesRideAsNamesWithoutStore(t *testing.T) {
	r, _, turns := newSlackTransportRegistry(t)
	ing := ingress.New(ingress.Config{})
	r.AttachSlackIngress(ing)

	event := map[string]any{
		"type":         "message",
		"subtype":      "file_share",
		"channel":      testSlackChannelID,
		"user":         "U1",
		"text":         "",
		"ts":           "1700000000.000200",
		"channel_type": "im",
		"files": []any{
			map[string]any{
				"id":                   "F1",
				"name":                 "report.txt",
				"mimetype":             "text/plain",
				"size":                 float64(12),
				"url_private_download": "https://files.slack.com/files/F1/report.txt",
			},
		},
	}
	bodyMap := slackEventsBody(testSlackTeamID, event)
	bodyMap["event_id"] = "Ev03"
	body, _ := json.Marshal(bodyMap)
	ans := ing.OnSlackDelivery(ingressSlackDelivery(testSlackTeamID, "events", body))
	if ans.Status != 200 {
		t.Fatalf("file-share status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	// No file store wired in this registry: the download is
	// skipped in degraded mode and the file rides as a name (the
	// downloaded-drafts path is covered by slack_files_test.go).
	if !strings.Contains(turns.calls[0].text, "report.txt") {
		t.Fatalf("turn text = %q, want the attached file name", turns.calls[0].text)
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("draftIDs = %v, want none without a file store", turns.calls[0].draftIDs)
	}
}

func TestSlackIngressHandlerNeedsNoCallerContext(t *testing.T) {
	// The socket callback carries no context: the seam starts the
	// work from context.Background() at the socket entry point, so
	// nothing upstream can cancel the detached turn. Pin the shape
	// by driving the handler with no caller context at all (there
	// is no context parameter to pass).
	r, _, turns := newSlackTransportRegistry(t)
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := r.SlackIngressHandler()(ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
}
