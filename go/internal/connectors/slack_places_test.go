package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// slackPlacesFixture answers conversations.info from a channel-name
// map and users.info for one author; every other call gets a bare
// ok envelope, and conversations.replies an empty list. errByChannel
// maps a channel id to a Slack error code for conversations.info
// failures; a channel with no name and no error answers
// channel_not_found.
func slackPlacesFixture(t *testing.T, channels, errByChannel map[string]string) *slackAPIFixture {
	t.Helper()
	return newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/api/conversations.info":
			_ = r.ParseForm()
			channel := r.Form.Get("channel")
			if code, ok := errByChannel[channel]; ok {
				writeSlackJSON(w, http.StatusOK, fmt.Sprintf(`{"ok":false,"error":%q}`, code))
				return
			}
			name, ok := channels[channel]
			if !ok {
				writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"channel_not_found"}`)
				return
			}
			writeSlackJSON(w, http.StatusOK, fmt.Sprintf(`{"ok":true,"channel":{"id":%q,"name":%q}}`, channel, name))
		case "/api/users.info":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"user":{"id":"U1","name":"U1","profile":{"display_name":"Deivi"}}}`)
		case "/api/conversations.replies":
			messages, _ := json.Marshal(map[string]any{"ok": true, "messages": []any{}})
			writeSlackJSON(w, http.StatusOK, string(messages))
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
		}
	})
}

func TestSlackPlaceNameFromInfo(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]any
		want string
	}{
		{"name wins with the Bun prefix", map[string]any{"channel": map[string]any{"id": "C1", "name": "general"}}, "#general"},
		{"blank name falls back to the id", map[string]any{"channel": map[string]any{"id": "C1", "name": "  "}}, "C1"},
		{"no channel falls back to the id", map[string]any{}, "C1"},
		{"non-string name ignored", map[string]any{"channel": map[string]any{"id": "C1", "name": 42}}, "C1"},
	}
	for _, tc := range cases {
		if got := slackPlaceNameFromInfo(tc.resp, "C1"); got != tc.want {
			t.Fatalf("%s: name = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSlackPlaceNameCache(t *testing.T) {
	f := slackPlacesFixture(t, map[string]string{"C1": "general"}, nil)
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "#general" {
		t.Fatalf("place = %q, want #general", got)
	}
	// A second lookup for the same channel reuses the cache: no
	// new conversations.info call.
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "#general" {
		t.Fatalf("second place = %q, want #general", got)
	}
	if n := countSlackCalls(f, "/api/conversations.info"); n != 1 {
		t.Fatalf("conversations.info calls = %d, want 1", n)
	}
}

func TestSlackPlaceNameTemporaryFailureRetries(t *testing.T) {
	f := slackPlacesFixture(t, nil, map[string]string{"C1": "ratelimited"})
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "C1" {
		t.Fatalf("place = %q, want the channel id", got)
	}
	// A temporary failure is not cached: the next lookup calls
	// conversations.info again.
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "C1" {
		t.Fatalf("second place = %q, want the channel id", got)
	}
	if n := countSlackCalls(f, "/api/conversations.info"); n != 2 {
		t.Fatalf("conversations.info calls = %d, want 2", n)
	}
}

func TestSlackPlaceNamePermanentFailureCachesID(t *testing.T) {
	f := slackPlacesFixture(t, nil, map[string]string{"C1": "channel_not_found"})
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "C1" {
		t.Fatalf("place = %q, want the channel id", got)
	}
	if got := r.slackPlaceName(ctx, testSlackTeamID, "C1"); got != "C1" {
		t.Fatalf("second place = %q, want the channel id", got)
	}
	if n := countSlackCalls(f, "/api/conversations.info"); n != 1 {
		t.Fatalf("conversations.info calls = %d, want 1", n)
	}
}

func TestSlackPlaceNameNoAPI(t *testing.T) {
	r := NewRegistry()
	if got := r.slackPlaceName(context.Background(), testSlackTeamID, "C1"); got != "C1" {
		t.Fatalf("place = %q, want the channel id", got)
	}
}

func TestSlackTransportChannelTitleUsesPlaceName(t *testing.T) {
	f := slackPlacesFixture(t, map[string]string{"C1": "general"}, nil)
	r := NewRegistry()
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
	threads := &fakeMessagingThreads{}
	r.MessagingThreads = threads
	threadRunner := &fakeThreadRunner{reply: "the answer", status: "completed"}
	r.TurnRunnerToThread = threadRunner.run

	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi there")
	// A plain channel message never reaches the agent (Bun drops
	// it unless it mentions the bot or answers in an existing
	// thread): the event must be an app_mention to run a turn.
	event["type"] = "app_mention"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// A channel link title is the channel name, not the workspace.
	key := "slack:" + testSlackTeamID + "|" + testSlackChannelID + "|1700000000.000100"
	link, ok := threads.links[key]
	if !ok {
		t.Fatalf("links = %+v, want a link for the channel", threads.links)
	}
	if link.Title != "#general · hi there" {
		t.Fatalf("link title = %q, want \"#general · hi there\"", link.Title)
	}
	if n := countSlackCalls(f, "/api/conversations.info"); n != 1 {
		t.Fatalf("conversations.info calls = %d, want 1", n)
	}
	// A second message in the same channel reuses the cache: no
	// new conversations.info call.
	event2 := slackMessageEvent(testSlackChannelID, "U1", "again")
	event2["type"] = "app_mention"
	event2["ts"] = "1700000000.000200"
	body2 := slackEventsBody(testSlackTeamID, event2)
	body2["event_id"] = "Ev02"
	delivery2, _ := json.Marshal(body2)
	ans = r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", delivery2))
	if ans.Status != 200 {
		t.Fatalf("second delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 2 })
	if n := countSlackCalls(f, "/api/conversations.info"); n != 1 {
		t.Fatalf("conversations.info calls after second message = %d, want 1", n)
	}
}

func TestSlackTransportDMTitleSkipsPlaceLookup(t *testing.T) {
	f := slackPlacesFixture(t, map[string]string{"C1": "general"}, nil)
	r := NewRegistry()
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
	threads := &fakeMessagingThreads{}
	r.MessagingThreads = threads
	threadRunner := &fakeThreadRunner{reply: "the answer", status: "completed"}
	r.TurnRunnerToThread = threadRunner.run

	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	event["ts"] = "1700000001.500"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	key := "slack:" + testSlackTeamID + "|" + testSlackChannelID + "|1700000001.500"
	link, ok := threads.links[key]
	if !ok {
		t.Fatalf("links = %+v, want a link for the DM", threads.links)
	}
	if link.Title != "Deivi" {
		t.Fatalf("link title = %q, want Deivi", link.Title)
	}
	// A DM never calls conversations.info.
	if n := countSlackCalls(f, "/api/conversations.info"); n != 0 {
		t.Fatalf("conversations.info calls = %d, want 0", n)
	}
}

func TestSlackTransportChannelTitleFallsBackToWorkspace(t *testing.T) {
	// conversations.info fails permanently: the title falls back
	// to the workspace name, as before, and the turn still runs.
	f := slackPlacesFixture(t, nil, map[string]string{"C1": "channel_not_found"})
	r := NewRegistry()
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
	threads := &fakeMessagingThreads{}
	r.MessagingThreads = threads
	threadRunner := &fakeThreadRunner{reply: "the answer", status: "completed"}
	r.TurnRunnerToThread = threadRunner.run

	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi there")
	// A plain channel message never reaches the agent (Bun drops
	// it unless it mentions the bot or answers in an existing
	// thread): the event must be an app_mention to run a turn.
	event["type"] = "app_mention"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	key := "slack:" + testSlackTeamID + "|" + testSlackChannelID + "|1700000000.000100"
	link, ok := threads.links[key]
	if !ok {
		t.Fatalf("links = %+v, want a link for the channel", threads.links)
	}
	// placeName failed, so no name is kept and the title falls
	// back to the workspace name, as before. That is a
	// deliberate deviation from Bun, whose placeName fallback
	// (the channel id) would title the link "C1 · hi there";
	// the lane brief keeps the workspace fallback on failure.
	if link.Title != "Workspace · hi there" {
		t.Fatalf("link title = %q, want \"Workspace · hi there\"", link.Title)
	}
}
