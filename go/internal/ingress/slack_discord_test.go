package ingress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var errTestRoute = errors.New("test route failure")

// TestSlackDeliveryAnswered drives a slack-delivery through
// handleMessage: the handler's answer is sent back as a
// slack-delivery-result, and the team joins the linked teams.
func TestSlackDeliveryAnswered(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	seen := make(chan SlackDelivery, 2)
	ing.OnSlackDelivery = func(d SlackDelivery) SlackAnswer {
		seen <- d
		return SlackAnswer{Status: 200, ContentType: "application/json", Body: `{"ok":true}`}
	}
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	body := base64.StdEncoding.EncodeToString([]byte(`{"type":"event_callback","team_id":"T123"}`))
	frame, _ := json.Marshal(map[string]any{
		"type": "slack-delivery", "version": 1,
		"requestId": "req-1", "teamId": "T123",
		"kind": "events", "retryNum": nil, "retryReason": nil,
		"bodyBase64": body,
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	select {
	case d := <-seen:
		if d.RequestID != "req-1" || d.TeamID != "T123" || d.Kind != "events" {
			t.Fatalf("delivery = %+v, want req-1/T123/events", d)
		}
		if d.RetryNum != nil {
			t.Fatalf("RetryNum = %v, want nil", *d.RetryNum)
		}
		if string(d.Body) != `{"type":"event_callback","team_id":"T123"}` {
			t.Fatalf("Body = %s, want the event JSON", d.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no slack delivery received")
	}
	waitFor(t, 2*time.Second, "slack result", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.slackResults) == 1
	})
	fake.mu.Lock()
	result := fake.slackResults[0]
	fake.mu.Unlock()
	if result["type"] != "slack-delivery-result" || result["requestId"] != "req-1" {
		t.Fatalf("result = %v, want slack-delivery-result for req-1", result)
	}
	if result["status"] != float64(200) {
		t.Fatalf("status = %v, want 200", result["status"])
	}
	if result["contentType"] != "application/json" || result["body"] != `{"ok":true}` {
		t.Fatalf("result body = %v, want the handler answer", result)
	}
	if got := ing.LinkedTeams(); len(got) != 1 || got[0] != "T123" {
		t.Fatalf("LinkedTeams = %v, want [T123]", got)
	}
}

// TestSlackDeliveryNoHandler503: without a handler the ingress
// answers 503 (Bun: no transport for the workspace), so the relay
// does not treat the delivery as lost.
func TestSlackDeliveryNoHandler503(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	body := base64.StdEncoding.EncodeToString([]byte(`{"type":"event_callback"}`))
	frame, _ := json.Marshal(map[string]any{
		"type": "slack-delivery", "version": 1,
		"requestId": "req-2", "teamId": "T999",
		"kind": "events", "bodyBase64": body,
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	waitFor(t, 2*time.Second, "slack result", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.slackResults) == 1
	})
	fake.mu.Lock()
	result := fake.slackResults[0]
	fake.mu.Unlock()
	if result["status"] != float64(503) {
		t.Fatalf("status = %v, want 503 without a handler", result["status"])
	}
	if _, ok := result["body"]; ok {
		t.Fatal("a 503 result must not carry a body")
	}
}

// TestSlackDeliveryResultDropsLongBody: an answer body over the
// 4 KiB response limit is dropped from the result (Bun), while
// the status still goes out.
func TestSlackDeliveryResultDropsLongBody(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	ing.OnSlackDelivery = func(d SlackDelivery) SlackAnswer {
		return SlackAnswer{Status: 200, ContentType: "text/plain", Body: strings.Repeat("x", 5000)}
	}
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	body := base64.StdEncoding.EncodeToString([]byte(`{}`))
	frame, _ := json.Marshal(map[string]any{
		"type": "slack-delivery", "version": 1,
		"requestId": "req-3", "teamId": "T123",
		"kind": "interactivity", "bodyBase64": body,
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	waitFor(t, 2*time.Second, "slack result", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.slackResults) == 1
	})
	fake.mu.Lock()
	result := fake.slackResults[0]
	fake.mu.Unlock()
	if result["status"] != float64(200) {
		t.Fatalf("status = %v, want 200", result["status"])
	}
	if _, ok := result["body"]; ok {
		t.Fatal("an over-limit body must be dropped from the result")
	}
}

// TestDiscordSessionEnablesCall drives a discord-session through
// handleMessage and then a DiscordCall against the fake relay
// API: the session token authenticates the call as Bearer and
// the guilds are listed.
func TestDiscordSessionEnablesCall(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	if ing.DiscordAvailable() {
		t.Fatal("DiscordAvailable must be false before any discord-session")
	}

	frame, _ := json.Marshal(map[string]any{
		"type": "discord-session", "version": 1,
		"token": "sess-token-1", "guilds": []string{"G1", "G2"},
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	if !ing.DiscordAvailable() {
		t.Fatal("expected DiscordAvailable() true after discord-session")
	}
	if got := ing.DiscordGuilds(); len(got) != 2 {
		t.Fatalf("DiscordGuilds = %v, want 2 guilds", got)
	}

	res, err := ing.DiscordCall(context.Background(), json.RawMessage(`{"op":"list_messages","guildId":"G1"}`))
	if err != nil {
		t.Fatalf("DiscordCall: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(res, &got); err != nil || got["ok"] != true {
		t.Fatalf("DiscordCall result = %s, want {ok:true}", res)
	}
	fake.mu.Lock()
	calls := fake.discordCalls
	fake.mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("discord calls = %d, want 1", len(calls))
	}
	if calls[0].auth != "Bearer sess-token-1" {
		t.Fatalf("auth = %q, want Bearer sess-token-1", calls[0].auth)
	}
	if string(calls[0].body) != `{"op":"list_messages","guildId":"G1"}` {
		t.Fatalf("body = %s, want the request JSON", calls[0].body)
	}
}

// TestDiscordCallWithoutSession: no discord-session means the
// call waits for the session and then fails instead of calling
// the relay without a token.
func TestDiscordCallWithoutSession(t *testing.T) {
	ing := New(testConfig())
	ing.cfg.Account = &fakeAccount{state: "signed_in"}
	// DiscordCall with a cancelled context fails at once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ing.DiscordCall(ctx, json.RawMessage(`{"op":"x"}`)); err == nil {
		t.Fatal("expected error for DiscordCall with a cancelled context and no session")
	}
}

// discordCallIngress brings an ingress online with a
// discord-session, so DiscordCall can run against the fake relay.
func discordCallIngress(t *testing.T, fake *fakeSignal) *Ingress {
	t.Helper()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	t.Cleanup(func() {
		ing.Stop()
		release()
	})
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	frame, _ := json.Marshal(map[string]any{
		"type": "discord-session", "version": 1,
		"token": "sess-token-1", "guilds": []string{"G1", "G2"},
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	return ing
}

// TestDiscordCallTypedAPIError: a relay error body decodes to a
// DiscordAPIError (Bun decodeDiscordApiError), so the driver can
// retry rate limits by code instead of matching strings.
func TestDiscordCallTypedAPIError(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.discordStatus = 429
	fake.discordBody = `{"error":{"code":"rate_limited","retryAfterMs":2500}}`
	ing := discordCallIngress(t, fake)
	_, err := ing.DiscordCall(context.Background(), json.RawMessage(`{"op":"createMessage","guildId":"G1"}`))
	if err == nil {
		t.Fatal("DiscordCall: want error")
	}
	var apiErr *DiscordAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want a DiscordAPIError", err)
	}
	if apiErr.Op != "createMessage" || apiErr.Code != "rate_limited" || apiErr.RetryAfterMs != 2500 {
		t.Fatalf("error = %+v, want op createMessage / rate_limited / 2500ms", apiErr)
	}
}

// TestDiscordCallErrorFallback: a relay error body that is not a
// Discord API error stays the plain http_<status> error, and a
// string retryAfterMs is ignored (Bun decodeDiscordApiError only
// takes a JSON number).
func TestDiscordCallErrorFallback(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	ing := discordCallIngress(t, fake)
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{500, `{"error":{"code":"weird"}}`, "http_500"},
		{500, `not json`, "http_500"},
		{429, `{"error":{"code":"rate_limited","retryAfterMs":"3"}}`, "rate_limited"},
	} {
		fake.mu.Lock()
		fake.discordStatus = tc.status
		fake.discordBody = tc.body
		fake.mu.Unlock()
		_, err := ing.DiscordCall(context.Background(), json.RawMessage(`{"op":"createMessage","guildId":"G1"}`))
		if err == nil {
			t.Fatalf("DiscordCall status %d body %s: want error", tc.status, tc.body)
		}
		var apiErr *DiscordAPIError
		if tc.want == "http_500" {
			if errors.As(err, &apiErr) {
				t.Fatalf("error = %v, want plain http_500, not a DiscordAPIError", err)
			}
			if !strings.Contains(err.Error(), "http_500") {
				t.Fatalf("error = %v, want http_500", err)
			}
			continue
		}
		if !errors.As(err, &apiErr) || apiErr.Code != "rate_limited" || apiErr.RetryAfterMs != 0 {
			t.Fatalf("error = %v, want rate_limited with retryAfterMs 0 (string ignored)", err)
		}
	}
}

// TestDiscordDeliveryRouted drives a discord-delivery through
// handleMessage to the handler, with the decoded kind.
func TestDiscordDeliveryRouted(t *testing.T) {
	ing := New(testConfig())
	seen := make(chan DiscordDelivery, 2)
	ing.OnDiscordDelivery = func(d DiscordDelivery) { seen <- d }

	frame, _ := json.Marshal(map[string]any{
		"type": "discord-delivery", "version": 1, "guildId": "G1",
		"delivery": map[string]any{
			"kind": "message",
			"message": map[string]any{
				"id": "M1", "channelId": "C1", "authorId": "U1",
				"authorIsBot": false, "content": "hello",
			},
		},
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	select {
	case d := <-seen:
		if d.GuildID != "G1" || d.Kind != "message" {
			t.Fatalf("delivery = %+v, want G1/message", d)
		}
		var raw map[string]any
		if err := json.Unmarshal(d.Delivery, &raw); err != nil {
			t.Fatalf("Delivery is not JSON: %v", err)
		}
		if raw["kind"] != "message" {
			t.Fatalf("Delivery kind = %v, want message", raw["kind"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no discord delivery received")
	}
}

// TestDecodeSlackDiscordMessages covers the decode rules of the
// three new server messages: bad kinds, bad numbers, over-limit
// bodies and over-limit guild lists are invalid (the caller
// closes the socket with 1002, like Bun).
func TestDecodeSlackDiscordMessages(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte(`{"type":"event_callback"}`))
	msg, err := decodeServerMessage([]byte(`{"type":"slack-delivery","version":1,"requestId":"r1","teamId":"T1","kind":"events","retryNum":2,"retryReason":"timeout","bodyBase64":"` + body + `"}`))
	if err != nil {
		t.Fatalf("slack-delivery: %v", err)
	}
	if msg.SlackKind != "events" || msg.SlackRetryNum == nil || *msg.SlackRetryNum != 2 || msg.SlackRetryReason != "timeout" {
		t.Fatalf("slack-delivery = %+v, want events/retry 2/timeout", msg)
	}
	if _, err := decodeServerMessage([]byte(`{"type":"slack-delivery","version":1,"requestId":"r1","teamId":"T1","kind":"other","bodyBase64":"` + body + `"}`)); err == nil {
		t.Fatal("expected error for unknown slack kind")
	}
	if _, err := decodeServerMessage([]byte(`{"type":"slack-delivery","version":1,"requestId":"r1","teamId":"T1","kind":"events","retryNum":-1,"bodyBase64":"` + body + `"}`)); err == nil {
		t.Fatal("expected error for negative retryNum")
	}
	if _, err := decodeServerMessage([]byte(`{"type":"slack-delivery","version":1,"requestId":"r1","teamId":"T1","kind":"events","retryNum":"2","bodyBase64":"` + body + `"}`)); err == nil {
		t.Fatal("expected error for string retryNum")
	}
	if _, err := decodeServerMessage([]byte(`{"type":"slack-delivery","version":1,"requestId":"r1","teamId":"T1","kind":"events","bodyBase64":"!!!not-base64"}`)); err == nil {
		t.Fatal("expected error for non-base64 body")
	}

	msg, err = decodeServerMessage([]byte(`{"type":"discord-session","version":1,"token":"tok","guilds":["G1","G2"]}`))
	if err != nil {
		t.Fatalf("discord-session: %v", err)
	}
	if msg.DiscordToken != "tok" || len(msg.DiscordGuilds) != 2 {
		t.Fatalf("discord-session = %+v, want tok + 2 guilds", msg)
	}
	guilds := make([]string, 33)
	for i := range guilds {
		guilds[i] = "G"
	}
	guildsJSON, _ := json.Marshal(guilds)
	if _, err := decodeServerMessage([]byte(`{"type":"discord-session","version":1,"token":"tok","guilds":` + string(guildsJSON) + `}`)); err == nil {
		t.Fatal("expected error for a guild list over the 32 limit")
	}

	msg, err = decodeServerMessage([]byte(`{"type":"discord-delivery","version":1,"guildId":"G1","delivery":{"kind":"removed"}}`))
	if err != nil {
		t.Fatalf("discord-delivery: %v", err)
	}
	if msg.DiscordGuildID != "G1" || msg.DiscordKind != "removed" {
		t.Fatalf("discord-delivery = %+v, want G1/removed", msg)
	}
	if _, err := decodeServerMessage([]byte(`{"type":"discord-delivery","version":1,"guildId":"G1","delivery":{"kind":"typing"}}`)); err == nil {
		t.Fatal("expected error for unknown discord delivery kind")
	}
	if _, err := decodeServerMessage([]byte(`{"type":"discord-delivery","version":1,"guildId":"G1"}`)); err == nil {
		t.Fatal("expected error for a discord-delivery without a delivery")
	}
}

// TestSlackRouteFailureBlocksSocket: a Slack route is required at
// opening (Bun #issueOpening), so a failing IssueSlackRoute means
// the socket never opens — the ingress backs off and retries
// instead of coming online without Slack.
func TestSlackRouteFailureBlocksSocket(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url, slackRouteErr: errTestRoute}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	time.Sleep(150 * time.Millisecond)
	if ing.State() == StateOnline {
		t.Fatal("state must not be online when the slack route fails")
	}
	if ing.SlackAvailable() {
		t.Fatal("SlackAvailable must be false when the slack route fails")
	}
	fake.mu.Lock()
	conns := fake.conns
	fake.mu.Unlock()
	if conns != 0 {
		t.Fatalf("fake signal accepted %d connections, want 0", conns)
	}
}

// TestDiscordRouteFailureBlocksSocket mirrors the Slack case for
// the Discord route.
func TestDiscordRouteFailureBlocksSocket(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url, discordRouteErr: errTestRoute}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	time.Sleep(150 * time.Millisecond)
	if ing.State() == StateOnline {
		t.Fatal("state must not be online when the discord route fails")
	}
	fake.mu.Lock()
	conns := fake.conns
	fake.mu.Unlock()
	if conns != 0 {
		t.Fatalf("fake signal accepted %d connections, want 0", conns)
	}
}
