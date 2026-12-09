package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

// slackIdentifyFixture answers auth.test and bots.info the way
// Slack does: auth.test with team_id/user_id/bot_id/team plus the
// x-oauth-scopes header, bots.info with bot.app_id.
func slackIdentifyFixture(t *testing.T, authBody, botsBody string, scopes string) *slackAPIFixture {
	t.Helper()
	return newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/api/auth.test":
			if scopes != "" {
				w.Header().Set("X-Oauth-Scopes", scopes)
			}
			writeSlackJSON(w, http.StatusOK, authBody)
		case "/api/bots.info":
			writeSlackJSON(w, http.StatusOK, botsBody)
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
		}
	})
}

func slackIdentifyRegistry(t *testing.T, f *slackAPIFixture) *Registry {
	t.Helper()
	r := NewRegistry()
	r.SlackAPI = f.api
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:   testSlackTeamID,
			Platform:      PlatformSlack,
			Enabled:       true,
			State:         "connected",
			WorkspaceName: "Old Name",
			BotUserID:     strPtr(testSlackBotUserID),
			MissingScopes: []string{},
			Credentials:   "bot",
		},
	}
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	r.slackAppIDs[testSlackTeamID] = testSlackAppID
	return r
}

func TestSlackAuthTestScopes(t *testing.T) {
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","bot_id":"B123","team":"Acme"}`,
		`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
		"app_mentions:read, channels:history, chat:write")
	payload, scopes, err := f.api.AuthTest(context.Background(), "xoxb-test")
	if err != nil {
		t.Fatalf("AuthTest: %v", err)
	}
	if payload["bot_id"] != "B123" || payload["team_id"] != "T123" {
		t.Fatalf("payload = %v, want team_id T123 and bot_id B123", payload)
	}
	if len(scopes) != 3 || scopes[0] != "app_mentions:read" || scopes[2] != "chat:write" {
		t.Fatalf("scopes = %v, want the three granted scopes", scopes)
	}
}

func TestSlackIdentifyLearnsBotIDAndAppID(t *testing.T) {
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","bot_id":"B123","team":"Acme"}`,
		`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
		"app_mentions:read, channels:history, chat:write")
	r := slackIdentifyRegistry(t, f)
	identity, err := r.IdentifySlack(context.Background(), testSlackTeamID)
	if err != nil {
		t.Fatalf("IdentifySlack: %v", err)
	}
	if identity.BotID != "B123" || identity.BotUserID != "Ubot" || identity.AppID != "A999" || identity.WorkspaceName != "Acme" {
		t.Fatalf("identity = %+v, want B123/Ubot/A999/Acme", identity)
	}
	// 16 scopes, 3 granted: 13 missing.
	if len(identity.MissingScopes) != len(slackBotScopes)-3 {
		t.Fatalf("missing scopes = %v, want %d", identity.MissingScopes, len(slackBotScopes)-3)
	}
	if got := r.slackBotID(testSlackTeamID); got != "B123" {
		t.Fatalf("stored bot id = %q, want B123", got)
	}
	if got := r.slackAppIDs[testSlackTeamID]; got != "A999" {
		t.Fatalf("stored app id = %q, want A999 (identify overwrites the grant's)", got)
	}
	conn := r.connections[PlatformSlack][testSlackTeamID]
	if conn.WorkspaceName != "Acme" || *conn.BotUserID != "Ubot" || len(conn.MissingScopes) != len(slackBotScopes)-3 {
		t.Fatalf("connection = %+v, want the identified name/user/missing scopes", conn)
	}
	// The driver is re-registered with the learned bot id, so the
	// parser sees messages addressed by it.
	if driver := r.slackDriverFor(conn); driver.botID != "B123" {
		t.Fatalf("driver bot id = %q, want B123", driver.botID)
	}
}

func TestSlackIdentifyNotABotToken(t *testing.T) {
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","team":"Acme"}`,
		`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
		"")
	r := slackIdentifyRegistry(t, f)
	_, err := r.IdentifySlack(context.Background(), testSlackTeamID)
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) || apiErr.Method != "auth.test" || apiErr.Code != "not_a_bot_token" {
		t.Fatalf("IdentifySlack error = %v, want Slack auth.test not_a_bot_token", err)
	}
	if got := r.slackBotID(testSlackTeamID); got != "" {
		t.Fatalf("stored bot id = %q, want nothing stored on failure", got)
	}
	if got := r.slackAppIDs[testSlackTeamID]; got != testSlackAppID {
		t.Fatalf("stored app id = %q, want the grant's id kept on failure", got)
	}
}

func TestSlackIdentifyBotsInfoFailureKeepsNothing(t *testing.T) {
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","bot_id":"B123","team":"Acme"}`,
		`{"ok":false,"error":"bot_not_found"}`,
		"")
	r := slackIdentifyRegistry(t, f)
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the bots.info failure")
	}
	if got := r.slackBotID(testSlackTeamID); got != "" {
		t.Fatalf("stored bot id = %q, want nothing stored when bots.info fails", got)
	}
}

func TestSlackIdentifyWithoutAPI(t *testing.T) {
	r := NewRegistry()
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {WorkspaceID: testSlackTeamID, Platform: PlatformSlack, Enabled: true},
	}
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want an error with no Slack API wired")
	}
}

func TestSlackIdentifyAllContinuesPastFailure(t *testing.T) {
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","bot_id":"B123","team":"Acme"}`,
		`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
		"")
	r := slackIdentifyRegistry(t, f)
	// A second workspace with no token: identify-all logs its
	// failure and still identifies the first one.
	r.connections[PlatformSlack]["T404"] = &MessagingConnection{
		WorkspaceID: "T404", Platform: PlatformSlack, Enabled: true, State: "connected",
		BotUserID: strPtr("U404"), MissingScopes: []string{}, Credentials: "bot",
	}
	r.Logf = func(string, ...any) {}
	r.IdentifySlackAll(context.Background())
	if got := r.slackBotID(testSlackTeamID); got != "B123" {
		t.Fatalf("stored bot id = %q, want B123 after identify-all", got)
	}
	if got := r.slackBotID("T404"); got != "" {
		t.Fatalf("stored bot id for T404 = %q, want none without a token", got)
	}
}

func TestSlackInboundMessageByBotID(t *testing.T) {
	event := slackMessageEvent(testSlackChannelID, "U1", "hello <@B123>")
	body := slackEventsBody(testSlackTeamID, event)
	if msg := parseSlackInboundMessage(body, testSlackTeamID, testSlackBotUserID, "B123"); msg == nil || !msg.mentioned {
		t.Fatalf("parse with bot id = %+v, want a mentioned message reaching the agent", msg)
	}
	// Without a known bot id the same message never reaches an
	// agent: it is a plain channel message, not an app_mention.
	if msg := parseSlackInboundMessage(body, testSlackTeamID, testSlackBotUserID, ""); msg != nil {
		t.Fatalf("parse without bot id = %+v, want nil", msg)
	}
}

func TestDeliverSlackEventsMissingAppID(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	body := slackEventsBody(testSlackTeamID, event)
	delete(body, "api_app_id")
	raw, _ := json.Marshal(body)
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", raw))
	if ans.Status != 404 {
		t.Fatalf("delivery status = %d, want 404: the app id is known and the body carries none", ans.Status)
	}
	// With no known app id the check is skipped, as before.
	delete(r.slackAppIDs, testSlackTeamID)
	ans = r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", raw))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200: no known app id, check skipped", ans.Status)
	}
}
