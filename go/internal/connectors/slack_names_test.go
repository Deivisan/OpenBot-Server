package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// slackNamesFixture answers users.info from a display-name map
// (the name rides profile.display_name) and conversations.replies
// with the given messages; every other call gets a bare ok
// envelope. errByUser maps a user id to a Slack error code for
// users.info failures; a user with no name and no error answers
// user_not_found.
func slackNamesFixture(t *testing.T, names, errByUser map[string]string, replies []map[string]any) *slackAPIFixture {
	t.Helper()
	return newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/api/users.info":
			_ = r.ParseForm()
			user := r.Form.Get("user")
			if code, ok := errByUser[user]; ok {
				writeSlackJSON(w, http.StatusOK, fmt.Sprintf(`{"ok":false,"error":%q}`, code))
				return
			}
			name, ok := names[user]
			if !ok {
				writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"user_not_found"}`)
				return
			}
			writeSlackJSON(w, http.StatusOK, fmt.Sprintf(`{"ok":true,"user":{"id":%q,"name":%q,"profile":{"display_name":%q}}}`, user, user, name))
		case "/api/conversations.replies":
			messages, _ := json.Marshal(map[string]any{"ok": true, "messages": replies})
			writeSlackJSON(w, http.StatusOK, string(messages))
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
		}
	})
}

// countSlackCalls counts the fixture requests for one API path.
func countSlackCalls(f *slackAPIFixture, path string) int {
	n := 0
	for _, req := range f.recordedRequests() {
		if req.path == path {
			n++
		}
	}
	return n
}

func TestSlackUserNameFromInfo(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]any
		want string
	}{
		{"display name wins", map[string]any{"user": map[string]any{"name": "u1", "real_name": "Real One", "profile": map[string]any{"display_name": "Deivi", "real_name": "Real Two"}}}, "Deivi"},
		{"blank display falls through", map[string]any{"user": map[string]any{"name": "u1", "real_name": "Real One", "profile": map[string]any{"display_name": "  "}}}, "Real One"},
		{"profile real name before user real name", map[string]any{"user": map[string]any{"name": "u1", "real_name": "Real One", "profile": map[string]any{"real_name": "Profile Real"}}}, "Profile Real"},
		{"user name last", map[string]any{"user": map[string]any{"name": "u1"}}, "u1"},
		{"no user falls back to the id", map[string]any{}, "U9"},
		{"non-string candidates ignored", map[string]any{"user": map[string]any{"name": 42, "profile": map[string]any{"display_name": true}}}, "U9"},
	}
	for _, tc := range cases {
		if got := slackUserNameFromInfo(tc.resp, "U9"); got != tc.want {
			t.Fatalf("%s: name = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func slackNameRegistry(t *testing.T, f *slackAPIFixture) *Registry {
	t.Helper()
	r := NewRegistry()
	r.SlackAPI = f.api
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	return r
}

func TestSlackUserNameCaches(t *testing.T) {
	f := slackNamesFixture(t, map[string]string{"U1": "Deivi"}, nil, nil)
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	if got := r.slackUserName(ctx, testSlackTeamID, "U1"); got != "Deivi" {
		t.Fatalf("name = %q, want Deivi", got)
	}
	if got := r.slackUserName(ctx, testSlackTeamID, "U1"); got != "Deivi" {
		t.Fatalf("second name = %q, want Deivi", got)
	}
	if n := countSlackCalls(f, "/api/users.info"); n != 1 {
		t.Fatalf("users.info calls = %d, want 1 (second lookup is cached)", n)
	}
}

func TestSlackUserNameTemporaryFailureNotCached(t *testing.T) {
	f := slackNamesFixture(t, map[string]string{"U1": "Deivi"}, map[string]string{"U1": "ratelimited"}, nil)
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	// The first lookup fails temporary and falls back to the id.
	if got := r.slackUserName(ctx, testSlackTeamID, "U1"); got != "U1" {
		t.Fatalf("name = %q, want the id U1", got)
	}
	// The failure was not cached: the next lookup retries (the
	// fixture keeps failing, so the retry still falls back — the
	// point is the second users.info call happened at all).
	if got := r.slackUserName(ctx, testSlackTeamID, "U1"); got != "U1" {
		t.Fatalf("second name = %q, want the id U1", got)
	}
	if n := countSlackCalls(f, "/api/users.info"); n != 2 {
		t.Fatalf("users.info calls = %d, want 2 (temporary failures are not cached)", n)
	}
}

func TestSlackUserNamePermanentFailureCachesID(t *testing.T) {
	f := slackNamesFixture(t, nil, nil, nil)
	r := slackNameRegistry(t, f)
	ctx := context.Background()
	if got := r.slackUserName(ctx, testSlackTeamID, "U9"); got != "U9" {
		t.Fatalf("name = %q, want the id U9", got)
	}
	if got := r.slackUserName(ctx, testSlackTeamID, "U9"); got != "U9" {
		t.Fatalf("second name = %q, want the id U9", got)
	}
	if n := countSlackCalls(f, "/api/users.info"); n != 1 {
		t.Fatalf("users.info calls = %d, want 1 (permanent failures cache the id)", n)
	}
}

func TestSlackUserNameNoAPI(t *testing.T) {
	r := NewRegistry()
	if got := r.slackUserName(context.Background(), testSlackTeamID, "U1"); got != "U1" {
		t.Fatalf("name = %q, want the id U1 without an API", got)
	}
}

func TestSlackDriverHistoryResolvesNames(t *testing.T) {
	replies := []map[string]any{
		{"user": "U2", "ts": "1700000001.500", "text": "hi <@U3>"},
		{"user": "U3", "ts": "1700000001.250", "text": "older"},
	}
	f := slackNamesFixture(t, map[string]string{"U2": "Ana", "U3": "Beto"}, nil, replies)
	r := slackNameRegistry(t, f)
	conn := &MessagingConnection{
		WorkspaceID: testSlackTeamID, Platform: PlatformSlack,
		Enabled: true, State: "connected", WorkspaceName: "Acme",
		BotUserID: strPtr(testSlackBotUserID),
	}
	driver := r.slackDriverFor(conn)
	entries, err := driver.History(context.Background(), testSlackChannelID, "1700000000.000100", "", "1700000002.000")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	want := []turnContextMessage{
		{id: "1700000001.250", authorName: "Beto", text: "older", sentAt: "2023-11-14T22:13:21.250Z"},
		{id: "1700000001.500", authorName: "Ana", text: "hi @Beto", sentAt: "2023-11-14T22:13:21.500Z"},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %+v", entries, want)
	}
	for i, w := range want {
		if entries[i] != w {
			t.Fatalf("entries[%d] = %+v, want %+v", i, entries[i], w)
		}
	}
}

func TestSlackTransportResolvesAuthorAndMentions(t *testing.T) {
	f := slackNamesFixture(t, map[string]string{"U1": "Deivi", "U2": "Ana"}, nil, []map[string]any{})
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
	event := slackMessageEvent(testSlackChannelID, "U1", "hi <@U2>")
	event["channel_type"] = "im"
	event["ts"] = "1700000001.500"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if got := threadRunner.calls[0].text; got != "hi @Ana" {
		t.Fatalf("turn text = %q, want \"hi @Ana\"", got)
	}
	// A DM link title is the author name, resolved, not the id.
	key := "slack:" + testSlackTeamID + "|" + testSlackChannelID + "|1700000001.500"
	link, ok := threads.links[key]
	if !ok {
		t.Fatalf("links = %+v, want a link for the DM", threads.links)
	}
	if link.Title != "Deivi" {
		t.Fatalf("link title = %q, want Deivi", link.Title)
	}
	if n := countSlackCalls(f, "/api/users.info"); n != 2 {
		t.Fatalf("users.info calls = %d, want 2 (author + mention)", n)
	}
	// A second message from the same author reuses the cache:
	// no new users.info call. (A fresh event_id: the fixed
	// Ev01 of the helper would dedup the delivery.)
	event2 := slackMessageEvent(testSlackChannelID, "U1", "again <@U2>")
	event2["channel_type"] = "im"
	event2["ts"] = "1700000001.600"
	body2 := slackEventsBody(testSlackTeamID, event2)
	body2["event_id"] = "Ev02"
	delivery2, _ := json.Marshal(body2)
	ans = r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", delivery2))
	if ans.Status != 200 {
		t.Fatalf("second delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 2 })
	if got := threadRunner.calls[1].text; got != "again @Ana" {
		t.Fatalf("second turn text = %q, want \"again @Ana\"", got)
	}
	if n := countSlackCalls(f, "/api/users.info"); n != 2 {
		t.Fatalf("users.info calls = %d, want still 2 (both names cached)", n)
	}
}

func TestSlackMentionNamesDropsIDsWithoutNames(t *testing.T) {
	f := slackNamesFixture(t, map[string]string{"U2": "Ana"}, nil, nil)
	r := slackNameRegistry(t, f)
	names := r.slackMentionNames(context.Background(), testSlackTeamID, []string{"U2", "U9", "U2"})
	if len(names) != 1 || names["U2"] != "Ana" {
		t.Fatalf("names = %v, want only U2=Ana", names)
	}
	if got := slackWithMentionNames("hi @U2 and @U9", names); got != "hi @Ana and @U9" {
		t.Fatalf("text = %q, want \"hi @Ana and @U9\"", got)
	}
	if got := slackPlainMentionIDs("hi @U2 and @U9 @U2"); len(got) != 2 || got[0] != "U2" || got[1] != "U9" {
		t.Fatalf("plain ids = %v, want [U2 U9]", got)
	}
}
