package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// authorizeServer is a fakeAuth scripted to answer the authorize and
// host-route endpoints with fixed values. The machine token is already
// stored, so no register round-trip happens.
func authorizeServer(t *testing.T) (*httptest.Server, *fakeAuth) {
	t.Helper()
	f := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "access-1"})
		},
		authorize: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"authorizeUrl": "https://auth.example.invalid/oauth?x=1"})
		},
		hostRoute: func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/telegram-link"):
				writeJSON(w, http.StatusOK, map[string]any{
					"botUsername": "openbot_link_bot",
					"code":        strings.Repeat("a", 40),
				})
			case strings.HasSuffix(r.URL.Path, "/slack-route"):
				writeJSON(w, http.StatusOK, map[string]any{"ticket": "ticket-slack", "teams": []string{"T1", "T2"}})
			case strings.HasSuffix(r.URL.Path, "/telegram-route"):
				writeJSON(w, http.StatusOK, map[string]any{"ticket": "ticket-tg", "chats": []string{"C1"}})
			case strings.HasSuffix(r.URL.Path, "/discord-route"):
				writeJSON(w, http.StatusOK, map[string]any{"ticket": "ticket-discord"})
			default:
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":"not found"}`)
			}
		},
	}
	return httptest.NewServer(f.handler()), f
}

func TestAuthorizeSlack(t *testing.T) {
	srv, f := authorizeServer(t)
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	url, err := c.AuthorizeSlack(context.Background(), "nonce-1", "pubkey-1")
	if err != nil {
		t.Fatalf("AuthorizeSlack: %v", err)
	}
	if url != "https://auth.example.invalid/oauth?x=1" {
		t.Fatalf("url = %q", url)
	}
	req, ok := f.lastRequest("/v2/slack/authorize")
	if !ok {
		t.Fatal("no authorize request recorded")
	}
	if req.method != "POST" {
		t.Fatalf("method = %q, want POST", req.method)
	}
	if req.auth != "Bearer access-1" {
		t.Fatalf("auth = %q, want the exchanged access token", req.auth)
	}
	if req.body["hostId"] != "host-1" || req.body["hostNonce"] != "nonce-1" || req.body["hostPublicKey"] != "pubkey-1" {
		t.Fatalf("body = %v, want hostId/hostNonce/hostPublicKey", req.body)
	}
}

func TestAuthorizeDiscord(t *testing.T) {
	srv, f := authorizeServer(t)
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	url, err := c.AuthorizeDiscord(context.Background(), "nonce-2", "pubkey-2")
	if err != nil {
		t.Fatalf("AuthorizeDiscord: %v", err)
	}
	if url != "https://auth.example.invalid/oauth?x=1" {
		t.Fatalf("url = %q", url)
	}
	if _, ok := f.lastRequest("/v2/discord/authorize"); !ok {
		t.Fatal("no discord authorize request recorded")
	}
}

func TestAuthorizeSignedOut(t *testing.T) {
	srv, _ := authorizeServer(t)
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("OPENBOT_AUTH_API_URL", srv.URL)
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := c.AuthorizeSlack(context.Background(), "n", "p"); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("err = %v, want ErrSignedOut", err)
	}
}

func TestAuthorizeHTTPError(t *testing.T) {
	f := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "access-1"})
		},
		authorize: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "bad session"})
		},
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	_, err := c.AuthorizeSlack(context.Background(), "n", "p")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v, want an HTTP 401 error", err)
	}
	// The session token never leaks into the error.
	if strings.Contains(err.Error(), "session-1") {
		t.Fatalf("err leaks the session token: %v", err)
	}
}

func TestAuthorizeNoURL(t *testing.T) {
	f := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "access-1"})
		},
		authorize: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"authorizeUrl": ""})
		},
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	if _, err := c.AuthorizeSlack(context.Background(), "n", "p"); err == nil {
		t.Fatal("expected an error for an empty authorizeUrl")
	}
}

func TestCreateTelegramLink(t *testing.T) {
	srv, f := authorizeServer(t)
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	username, code, err := c.CreateTelegramLink(context.Background())
	if err != nil {
		t.Fatalf("CreateTelegramLink: %v", err)
	}
	if username != "openbot_link_bot" || code != strings.Repeat("a", 40) {
		t.Fatalf("link = %q %q", username, code)
	}
	req, ok := f.lastRequest("/v2/remote/hosts/host-1/telegram-link")
	if !ok {
		t.Fatal("no telegram-link request recorded")
	}
	if req.body["machineToken"] != "machine-1" {
		t.Fatalf("body = %v, want the machine token", req.body)
	}
	if req.auth != "Bearer access-1" {
		t.Fatalf("auth = %q, want the exchanged access token", req.auth)
	}
}

func TestCreateTelegramLinkInvalid(t *testing.T) {
	f := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "access-1"})
		},
		hostRoute: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"botUsername": "bad name!", "code": "short"})
		},
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	if _, _, err := c.CreateTelegramLink(context.Background()); err == nil {
		t.Fatal("expected an error for an invalid telegram link")
	}
}

func TestIssueRoutes(t *testing.T) {
	srv, _ := authorizeServer(t)
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})
	ctx := context.Background()

	slack, err := c.IssueSlackRoute(ctx)
	if err != nil {
		t.Fatalf("IssueSlackRoute: %v", err)
	}
	if slack.Ticket != "ticket-slack" || len(slack.IDs) != 2 || slack.IDs[0] != "T1" {
		t.Fatalf("slack route = %+v", slack)
	}
	discord, err := c.IssueDiscordRoute(ctx)
	if err != nil {
		t.Fatalf("IssueDiscordRoute: %v", err)
	}
	if discord != "ticket-discord" {
		t.Fatalf("discord ticket = %q", discord)
	}
	tg, err := c.IssueTelegramRoute(ctx)
	if err != nil {
		t.Fatalf("IssueTelegramRoute: %v", err)
	}
	if tg.Ticket != "ticket-tg" || len(tg.IDs) != 1 || tg.IDs[0] != "C1" {
		t.Fatalf("telegram route = %+v", tg)
	}
}

func TestIssueRouteNoIDs(t *testing.T) {
	f := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "access-1"})
		},
		hostRoute: func(w http.ResponseWriter, r *http.Request) {
			// No "teams" field: ids come back nil, not an empty list.
			writeJSON(w, http.StatusOK, map[string]any{"ticket": "ticket-x"})
		},
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "session-1", map[string]string{"host-1": "machine-1"})

	route, err := c.IssueSlackRoute(context.Background())
	if err != nil {
		t.Fatalf("IssueSlackRoute: %v", err)
	}
	if route.Ticket != "ticket-x" || route.IDs != nil {
		t.Fatalf("route = %+v, want ticket with nil ids", route)
	}
}
