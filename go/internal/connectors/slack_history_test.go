package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// newSlackTransportRegistryWithReplies mirrors
// newSlackTransportRegistry, but the fake Slack Web API answers
// conversations.replies with the given messages (or ok:false when
// repliesOK is false) and every other call with a bare ok envelope.
func newSlackTransportRegistryWithReplies(t *testing.T, replies []map[string]any, repliesOK bool) (*Registry, *slackAPIFixture, *fakeTurnRunner) {
	t.Helper()
	r := NewRegistry()
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, req *http.Request, _ int) {
		if req.URL.Path == "/api/conversations.replies" {
			if !repliesOK {
				writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"ratelimited"}`)
				return
			}
			messages, _ := json.Marshal(map[string]any{"ok": true, "messages": replies})
			writeSlackJSON(w, http.StatusOK, string(messages))
			return
		}
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
	})
	r.SlackAPI = f.api
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	r.slackAppIDs[testSlackTeamID] = testSlackAppID
	turns := &fakeTurnRunner{reply: "the answer", status: "completed"}
	r.TurnRunner = turns.run
	return r, f, turns
}

func TestSlackDriverHistory(t *testing.T) {
	replies := []map[string]any{
		{"user": testSlackBotUserID, "ts": "1700000001.750", "text": "own post"},
		{"bot_id": "B1", "ts": "1700000001.600", "text": "other bot"},
		{"user": "U2", "ts": "1700000001.500", "text": "earlier"},
		{"user": "U3", "ts": "1700000001.250", "text": "older"},
		{"user": "U4", "ts": "1700000002.500", "text": "after"},
		{"user": "U5", "ts": "1700000001.100", "text": "with file", "files": []any{
			map[string]any{"name": "a.pdf"},
		}},
	}
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, req *http.Request, _ int) {
		if req.URL.Path != "/api/conversations.replies" {
			t.Errorf("request path = %q, want /api/conversations.replies", req.URL.Path)
		}
		messages, _ := json.Marshal(map[string]any{"ok": true, "messages": replies})
		writeSlackJSON(w, http.StatusOK, string(messages))
	})
	driver := NewSlackDriver(testSlackTeamID, "Acme", testSlackBotUserID, "", testSlackAppID, func(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
		return f.api.Call(ctx, "xoxb-test", method, params)
	}, nil)
	entries, err := driver.History(context.Background(), testSlackChannelID, "1700000000.000100", "", "1700000002.000")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	// The bot's own posts, bot_id posts and anything at or after
	// the before id are dropped; the rest come back oldest first.
	want := []turnContextMessage{
		{id: "1700000001.100", authorName: "U5", text: "with file\n(Attached files: a.pdf)", sentAt: "2023-11-14T22:13:21.100Z"},
		{id: "1700000001.250", authorName: "U3", text: "older", sentAt: "2023-11-14T22:13:21.250Z"},
		{id: "1700000001.500", authorName: "U2", text: "earlier", sentAt: "2023-11-14T22:13:21.500Z"},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %+v", entries, want)
	}
	for i, w := range want {
		if entries[i] != w {
			t.Fatalf("entries[%d] = %+v, want %+v", i, entries[i], w)
		}
	}
	reqs := f.recordedRequests()
	if len(reqs) != 1 || reqs[0].path != "/api/conversations.replies" {
		t.Fatalf("requests = %+v, want one conversations.replies call", reqs)
	}
	params, err := url.ParseQuery(reqs[0].body)
	if err != nil {
		t.Fatalf("request body = %q: %v", reqs[0].body, err)
	}
	if params.Get("ts") != "1700000000.000100" || params.Get("latest") != "1700000002.000" || params.Get("channel") != testSlackChannelID {
		t.Fatalf("params = %v, want ts/latest/channel", params)
	}
}

func TestSlackDriverHistoryFailure(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"ratelimited"}`)
	})
	driver := NewSlackDriver(testSlackTeamID, "Acme", testSlackBotUserID, "", testSlackAppID, func(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
		return f.api.Call(ctx, "xoxb-test", method, params)
	}, nil)
	if _, err := driver.History(context.Background(), testSlackChannelID, "1700000000.000100", "", ""); err == nil {
		t.Fatalf("History error = nil, want the Slack error")
	}
}

func TestSlackTurnContextHistory(t *testing.T) {
	replies := []map[string]any{
		{"user": "U2", "ts": "1700000001.250", "text": "earlier"},
	}
	r, _, turns := newSlackTransportRegistryWithReplies(t, replies, true)
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	event["ts"] = "1700000001.500"
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	want := "--- earlier messages (context, oldest first, with their message id) ---\n" +
		"[2023-11-14T22:13:21.250Z] (id 1700000001.250) U2: earlier\n" +
		"--- message ---\nhi"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
}

func TestSlackTurnContextHistoryFailure(t *testing.T) {
	r, _, turns := newSlackTransportRegistryWithReplies(t, nil, false)
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	event["ts"] = "1700000001.500"
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	// A failed history read is logged and the turn runs with the
	// bare message, never a context block.
	if turns.calls[0].text != "hi" {
		t.Fatalf("turn text = %q, want the bare message", turns.calls[0].text)
	}
	if strings.Contains(turns.calls[0].text, "--- message ---") {
		t.Fatalf("turn text = %q, want no context marker", turns.calls[0].text)
	}
}
