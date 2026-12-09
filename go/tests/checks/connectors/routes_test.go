package connectorscheck

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// testRoutesService builds a connectors.Service wired like the host
// does at startup: a GitHub service on the fake OAuth server, a
// messaging registry with no drivers, and the WhatsApp service.
func testRoutesService(t *testing.T) *connectors.Service {
	t.Helper()
	s := newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 5), tokenPendingThenOK(t, 0))
	reg := connectors.NewRegistry()
	wa := connectors.NewWhatsAppService()
	return &connectors.Service{
		GitHub:    testGitHubService(s),
		Messaging: reg,
		WhatsApp:  connectors.NewWhatsAppEngineAdapter(nil),
		Channels:  connectors.NewChannelRouter(reg, wa),
	}
}

func findRoute(t *testing.T, routes []teamapi.Route, method, pattern string) teamapi.Route {
	t.Helper()
	for _, r := range routes {
		if r.Method == method && r.Pattern == pattern {
			return r
		}
	}
	t.Fatalf("route %s %s not found", method, pattern)
	return teamapi.Route{}
}

// callRoute invokes one route handler with a JSON body.
func callRoute(t *testing.T, route teamapi.Route, body string) (teamapi.Result, error) {
	t.Helper()
	return route.Handler(context.Background(), teamapi.Request{
		Method: route.Method,
		Path:   route.Pattern,
		Body:   json.RawMessage(body),
	})
}

func checkRouteError(t *testing.T, err error, code string, status int) {
	t.Helper()
	te := asTeamAPIError(t, err)
	if te.Code != code || te.Status != status {
		t.Errorf("error = %v (code %q status %d), want code %q status %d", err, te.Code, te.Status, code, status)
	}
}

func TestCheckRoutesTable(t *testing.T) {
	// The route table: 36 POST routes, 12 connectors-v1 + 13
	// whatsapp-connector-v1 + 2 read-only + 2 every-message + 2
	// status-reactions + 2 working-message + 3 whatsapp-agent, every
	// route with a handler, no duplicate.
	svc := testRoutesService(t)
	routes := connectors.Routes(svc)
	if len(routes) != 36 {
		t.Fatalf("len(Routes) = %d, want 36", len(routes))
	}
	seen := map[string]bool{}
	counts := map[string]int{}
	for _, r := range routes {
		if r.Method != "POST" {
			t.Errorf("route %s %s: method %q, want POST", r.Method, r.Pattern, r.Method)
		}
		if !strings.HasPrefix(r.Pattern, "/v1/admin/connectors/") {
			t.Errorf("route %s: pattern %q, want it under /v1/admin/connectors/", r.Method, r.Pattern)
		}
		if r.Handler == nil {
			t.Errorf("route %s %s has a nil handler", r.Method, r.Pattern)
		}
		key := r.Method + " " + r.Pattern
		if seen[key] {
			t.Errorf("duplicate route %s", key)
		}
		seen[key] = true
		counts[r.Capability]++
	}
	if counts[connectors.CapabilityConnectors] != 12 {
		t.Errorf("connectors-v1 routes = %d, want 12", counts[connectors.CapabilityConnectors])
	}
	if counts[connectors.CapabilityWhatsApp] != 13 {
		t.Errorf("whatsapp-connector-v1 routes = %d, want 13", counts[connectors.CapabilityWhatsApp])
	}
	if counts[connectors.CapabilityWhatsAppReadOnly] != 2 {
		t.Errorf("whatsapp-read-only-v1 routes = %d, want 2", counts[connectors.CapabilityWhatsAppReadOnly])
	}
	if counts[connectors.CapabilityWhatsAppEveryMessage] != 2 {
		t.Errorf("whatsapp-every-message-v1 routes = %d, want 2", counts[connectors.CapabilityWhatsAppEveryMessage])
	}
}

func TestCheckRoutesGitHub(t *testing.T) {
	svc := testRoutesService(t)
	routes := connectors.Routes(svc)

	// status: honest disconnected, available, no login, install URL
	// from the app slug — no network, under 10 s, like the Bun check.
	res, err := callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/github/status"), "")
	if err != nil {
		t.Fatalf("github/status: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("github/status status = %d, want 200", res.Status)
	}
	status, ok := res.Body.(connectors.GitHubStatus)
	if !ok {
		t.Fatalf("github/status body = %#v, want GitHubStatus", res.Body)
	}
	if !status.Available || status.State != "disconnected" {
		t.Errorf("status = %+v, want available + disconnected", status)
	}
	if status.Login != nil || status.UserCode != nil {
		t.Errorf("status = %+v, want no login and no user code while disconnected", status)
	}
	if status.InstallURL == nil || !strings.Contains(*status.InstallURL, connectors.DefaultGitHubAppSlug) {
		t.Errorf("install URL = %v, want it built from the app slug %q", status.InstallURL, connectors.DefaultGitHubAppSlug)
	}

	// status with a body is refused (the route takes an empty body).
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/github/status"), `{"x":1}`)
	checkRouteError(t, err, "invalid_request", 400)

	// repositories without a token: honest 400 (unsupported), never a 500.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/github/repositories"), "")
	checkRouteError(t, err, "unsupported", 400)

	// A non-object body is refused.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/github/status"), `[1,2]`)
	checkRouteError(t, err, "invalid_request", 400)
}

func TestCheckRoutesMessaging(t *testing.T) {
	svc := testRoutesService(t)
	routes := connectors.Routes(svc)

	// overview: 200 with an empty connections list for slack.
	res, err := callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/overview"), `{"platform":"slack"}`)
	if err != nil {
		t.Fatalf("messaging/overview: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("messaging/overview status = %d, want 200", res.Status)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("overview body = %#v, want a map", res.Body)
	}
	conns, ok := body["connections"].([]connectors.MessagingConnection)
	if !ok || conns == nil || len(conns) != 0 {
		t.Errorf("connections = %#v, want an empty list", body["connections"])
	}

	// Unknown platform and missing platform are 400s.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/overview"), `{"platform":"irc"}`)
	checkRouteError(t, err, "invalid_request", 400)
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/overview"), `{}`)
	checkRouteError(t, err, "invalid_request", 400)

	// connect with no relay: honest unsupported 400.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/connect"), `{"platform":"slack"}`)
	checkRouteError(t, err, "unsupported", 400)

	// complete with a bad nonce: 200 {accepted:false}, Bun parity
	// (the app ignores the boolean and drops the install silently;
	// only a failed grant open is an error).
	res, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/complete"),
		`{"platform":"slack","nonce":"no-such-nonce","grant":"g"}`)
	if err != nil {
		t.Fatalf("messaging/complete with bad nonce: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("messaging/complete status = %d, want 200", res.Status)
	}
	completeBody, ok := res.Body.(map[string]any)
	if !ok || completeBody["accepted"] != false {
		t.Errorf("complete body = %#v, want {accepted:false}", res.Body)
	}

	// disconnect of an unknown workspace: 404.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/disconnect"),
		`{"platform":"slack","workspaceId":"ws-unknown"}`)
	checkRouteError(t, err, "not_found", 404)

	// orchestrator with no assignment: honest unsupported 400.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/orchestrator"),
		`{"platform":"slack","workspaceId":"ws-1"}`)
	checkRouteError(t, err, "unsupported", 400)
}

// routeFakeAuthorizer answers the CentralAuth authorize calls with a
// fixed URL so the connect route can mint a page in route tests.
type routeFakeAuthorizer struct{}

func (routeFakeAuthorizer) AuthorizeSlack(_ context.Context, _, _ string) (string, error) {
	return "https://auth.example.invalid/slack", nil
}

func (routeFakeAuthorizer) AuthorizeDiscord(_ context.Context, _, _ string) (string, error) {
	return "https://auth.example.invalid/discord", nil
}

func (routeFakeAuthorizer) CreateTelegramLink(_ context.Context) (string, string, error) {
	return "testbot", "0123456789abcdef0123456789abcdef", nil
}

func TestCheckRoutesMessagingConnectTelegramGate(t *testing.T) {
	svc := testRoutesService(t)
	svc.Messaging.Authorizer = routeFakeAuthorizer{}
	routes := connectors.Routes(svc)
	connect := findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/connect")

	// No telegram ingress on this host: the link is held with the
	// Bun telegramServiceUnavailable text (500 host_error), not
	// issued — without the ingress the chat would link on the
	// server but the host would never receive the /start update.
	_, err := callRoute(t, connect, `{"platform":"telegram"}`)
	checkRouteError(t, err, "host_error", 500)
	if te := asTeamAPIError(t, err); te.Message != "OpenBot cannot connect Telegram now. Try again later." {
		t.Errorf("message = %q, want the Bun telegramServiceUnavailable text", te.Message)
	}

	// With the ingress ready the route issues the t.me link.
	svc.Messaging.TelegramReady = func() bool { return true }
	res, err := callRoute(t, connect, `{"platform":"telegram"}`)
	if err != nil {
		t.Fatalf("messaging/connect telegram ready: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("messaging/connect telegram status = %d, want 200", res.Status)
	}
	page, ok := res.Body.(connectors.MessagingPage)
	if !ok || page.URL == nil || *page.URL != "https://t.me/testbot?startgroup=0123456789abcdef0123456789abcdef" {
		t.Errorf("connect body = %#v, want the group t.me link", res.Body)
	}
	if page.Nonce != nil {
		t.Errorf("connect nonce = %#v, want nil (Telegram has no complete step)", page.Nonce)
	}
}

func TestCheckRoutesMessagingTelegramLink(t *testing.T) {
	svc := testRoutesService(t)
	svc.Messaging.CredentialStore = &connectors.MemoryMessagingCredentialStore{}
	svc.Messaging.TelegramCall = func(_ context.Context, _, method string, _ json.RawMessage) (json.RawMessage, error) {
		if method != "getMe" {
			t.Errorf("unexpected telegram call %q", method)
		}
		return json.RawMessage(`{"username":"testbot"}`), nil
	}
	routes := connectors.Routes(svc)

	// The /start delivery links the chat: no new route is needed —
	// the linked connection shows up in the existing overview.
	if err := svc.Messaging.LinkTelegramChat(context.Background(), "123456", "-100123", "DeiviTech"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	res, err := callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/overview"), `{"platform":"telegram"}`)
	if err != nil {
		t.Fatalf("messaging/overview: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("messaging/overview status = %d, want 200", res.Status)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("overview body = %#v, want a map", res.Body)
	}
	conns, ok := body["connections"].([]connectors.MessagingConnection)
	if !ok || len(conns) != 1 {
		t.Fatalf("connections = %#v, want the one linked chat", body["connections"])
	}
	conn := conns[0]
	if conn.WorkspaceID != "-100123" || conn.WorkspaceName != "DeiviTech" || !conn.Enabled || conn.State != "connected" {
		t.Errorf("connection = %+v, want the enabled connected chat", conn)
	}
	if conn.BotUserID == nil || *conn.BotUserID != "123456" || conn.Credentials != "saved" {
		t.Errorf("connection = %+v, want bot user + saved credentials", conn)
	}
}

func TestCheckRoutesMessagingCompleteGrantOpen(t *testing.T) {
	svc := testRoutesService(t)
	svc.Messaging.Authorizer = routeFakeAuthorizer{}
	routes := connectors.Routes(svc)
	complete := findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/complete")

	// Mint a page through the connect route so the nonce has a
	// pending grant entry.
	res, err := callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/messaging/connect"),
		`{"platform":"slack"}`)
	if err != nil {
		t.Fatalf("messaging/connect: %v", err)
	}
	page, ok := res.Body.(connectors.MessagingPage)
	if !ok || page.Nonce == nil || *page.Nonce == "" {
		t.Fatalf("connect body = %#v, want a page with a nonce", res.Body)
	}
	nonce := *page.Nonce

	// A grant that does not open is a 500 host_error: in Bun the
	// open failure is an Effect failure the dispatcher does not list
	// among the expected errors, so it answers 500
	// error.team.requestFailed.
	_, err = callRoute(t, complete,
		`{"platform":"slack","nonce":"`+nonce+`","grant":"not-a-grant"}`)
	checkRouteError(t, err, "host_error", 500)

	// The failed open spent the nonce (Bun deletes the pending entry
	// before opening the grant), so the retry answers 200
	// {accepted:false} with no error.
	res, err = callRoute(t, complete,
		`{"platform":"slack","nonce":"`+nonce+`","grant":"not-a-grant"}`)
	if err != nil {
		t.Fatalf("messaging/complete retry after a failed open: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("complete retry status = %d, want 200", res.Status)
	}
	completeBody, ok := res.Body.(map[string]any)
	if !ok || completeBody["accepted"] != false {
		t.Errorf("complete retry body = %#v, want {accepted:false}", res.Body)
	}

	// An empty grant is still a 400: Bun requires a non-empty grant
	// in the body parse (stringField with allowEmpty=false).
	_, err = callRoute(t, complete,
		`{"platform":"slack","nonce":"`+nonce+`","grant":""}`)
	checkRouteError(t, err, "invalid_request", 400)
}

func TestCheckRoutesWhatsApp(t *testing.T) {
	svc := testRoutesService(t)
	routes := connectors.Routes(svc)

	// overview: 200, empty.
	res, err := callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/overview"), "")
	if err != nil {
		t.Fatalf("whatsapp/overview: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("whatsapp/overview status = %d, want 200", res.Status)
	}
	ov, ok := res.Body.(connectors.WhatsAppOverview)
	if !ok {
		t.Fatalf("overview body = %#v, want WhatsAppOverview", res.Body)
	}
	if len(ov.Connections) != 0 || len(ov.Accounts) != 0 {
		t.Errorf("overview = %+v, want empty", ov)
	}

	// link/state: idle.
	res, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/link/state"), "")
	if err != nil || res.Status != 200 {
		t.Fatalf("link/state = (%v, %v), want 200", res, err)
	}
	state, ok := res.Body.(connectors.WhatsAppLinkState)
	if !ok || state.Status != "idle" {
		t.Errorf("link state = %#v, want idle", res.Body)
	}

	// link/start qr: no runtime, honest unsupported.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/link/start"),
		`{"method":"qr","ownNumber":false}`)
	checkRouteError(t, err, "unsupported", 400)
	// A bad method is invalid, and ownNumber is required.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/link/start"),
		`{"method":"smoke-signal","ownNumber":false}`)
	checkRouteError(t, err, "invalid_request", 400)
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/link/start"),
		`{"method":"qr"}`)
	checkRouteError(t, err, "invalid_request", 400)

	// groups/disconnect of an unknown workspace: 404.
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/groups"),
		`{"workspaceId":"ws-unknown"}`)
	checkRouteError(t, err, "not_found", 404)
	_, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/disconnect"),
		`{"workspaceId":"ws-unknown"}`)
	checkRouteError(t, err, "not_found", 404)

	// link/cancel is a no-op 200 with an empty body.
	res, err = callRoute(t, findRoute(t, routes, "POST", "/v1/admin/connectors/whatsapp/link/cancel"), "")
	if err != nil || res.Status != 200 {
		t.Errorf("link/cancel = (%v, %v), want 200", res, err)
	}
}
