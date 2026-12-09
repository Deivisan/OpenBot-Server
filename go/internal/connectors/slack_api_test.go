package connectors

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// slackAPIRequest records one request the fake Slack Web API saw.
type slackAPIRequest struct {
	method      string
	path        string
	auth        string
	contentType string
	body        string
}

// slackAPIFixture is a fake Slack Web API server plus the client
// pointed at it. handle answers the call-th request; sleeps records
// every 429-retry wait the client asked for.
type slackAPIFixture struct {
	api      *SlackWebAPI
	mu       sync.Mutex
	requests []slackAPIRequest
	sleeps   []time.Duration
}

func (f *slackAPIFixture) recordedRequests() []slackAPIRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]slackAPIRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *slackAPIFixture) recordedSleeps() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]time.Duration, len(f.sleeps))
	copy(out, f.sleeps)
	return out
}

func newSlackAPIFixture(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, call int)) *slackAPIFixture {
	t.Helper()
	f := &slackAPIFixture{}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// The body is restored after recording: a handler that
		// reads it (the upload URL fake) must see the same bytes
		// the client sent, not an empty stream.
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		f.requests = append(f.requests, slackAPIRequest{
			method:      r.Method,
			path:        r.URL.Path,
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        string(body),
		})
		calls++
		call := calls
		f.mu.Unlock()
		handle(w, r, call)
	}))
	t.Cleanup(srv.Close)
	f.api = &SlackWebAPI{
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseURL: srv.URL,
		sleep: func(ctx context.Context, d time.Duration) error {
			f.mu.Lock()
			f.sleeps = append(f.sleeps, d)
			f.mu.Unlock()
			return nil
		},
	}
	return f
}

func writeSlackJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

func TestSlackWebAPIRevokeToken(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
	})
	if err := f.api.RevokeToken(context.Background(), "xoxb-9"); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	reqs := f.recordedRequests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.method != http.MethodPost || req.path != "/api/auth.revoke" {
		t.Errorf("request = %s %s, want POST /api/auth.revoke", req.method, req.path)
	}
	if req.auth != "Bearer xoxb-9" {
		t.Errorf("authorization = %q, want Bearer xoxb-9", req.auth)
	}
	if req.contentType != "application/x-www-form-urlencoded; charset=utf-8" {
		t.Errorf("content-type = %q, want the form content type", req.contentType)
	}
	if req.body != "" {
		t.Errorf("body = %q, want empty (auth.revoke takes no params)", req.body)
	}
}

func TestSlackWebAPIRevokeTokenFailure(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"token_revoked"}`)
	})
	err := f.api.RevokeToken(context.Background(), "xoxb-9")
	if err == nil {
		t.Fatal("RevokeToken with ok:false succeeded, want an error")
	}
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T, want *SlackAPIError", err)
	}
	if apiErr.Method != "auth.revoke" || apiErr.Code != "token_revoked" {
		t.Errorf("error = %+v, want auth.revoke/token_revoked", apiErr)
	}
	if apiErr.Error() != "Slack auth.revoke failed: token_revoked" {
		t.Errorf("error text = %q", apiErr.Error())
	}
	if strings.Contains(err.Error(), "xoxb-9") {
		t.Errorf("error leaks the token: %q", err.Error())
	}
}

func TestSlackWebAPIRevokeTokenHTTPError(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "not json")
	})
	err := f.api.RevokeToken(context.Background(), "xoxb-9")
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "http_500" {
		t.Fatalf("error = %v, want *SlackAPIError http_500", err)
	}
}

func TestSlackWebAPIRevokeTokenRateLimit(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		if call == 1 {
			w.Header().Set("Retry-After", "2")
			writeSlackJSON(w, http.StatusTooManyRequests, `{"ok":false,"error":"ratelimited"}`)
			return
		}
		writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
	})
	if err := f.api.RevokeToken(context.Background(), "xoxb-9"); err != nil {
		t.Fatalf("RevokeToken after 429: %v", err)
	}
	if reqs := f.recordedRequests(); len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (one retry)", len(reqs))
	}
	if sleeps := f.recordedSleeps(); len(sleeps) != 1 || sleeps[0] != 2*time.Second {
		t.Errorf("sleeps = %v, want [2s]", sleeps)
	}
}

func TestSlackWebAPIRevokeTokenRateLimitExhausted(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Retry-After", "1")
		writeSlackJSON(w, http.StatusTooManyRequests, `{"ok":false,"error":"ratelimited"}`)
	})
	err := f.api.RevokeToken(context.Background(), "xoxb-9")
	if err == nil {
		t.Fatal("RevokeToken with endless 429s succeeded, want an error")
	}
	if reqs := f.recordedRequests(); len(reqs) != 4 {
		t.Errorf("requests = %d, want 4 (initial + 3 retries)", len(reqs))
	}
	if sleeps := f.recordedSleeps(); len(sleeps) != 3 {
		t.Errorf("sleeps = %d, want 3", len(sleeps))
	}
}

func TestSlackWebAPIRevokeTokenTimeout(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		time.Sleep(200 * time.Millisecond)
		writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
	})
	f.api.httpClient.Timeout = 50 * time.Millisecond
	err := f.api.RevokeToken(context.Background(), "xoxb-9")
	if err == nil {
		t.Fatal("RevokeToken with a hung server succeeded, want a timeout error")
	}
	if strings.Contains(err.Error(), "xoxb-9") {
		t.Errorf("error leaks the token: %q", err.Error())
	}
}

// connectTestSlackWorkspace drives Connect + Complete with the fake
// authorizer and returns the workspace id, mirroring
// TestConnectCentralAuthSlack.
func connectTestSlackWorkspace(t *testing.T, r *Registry) string {
	t.Helper()
	auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack?x=1"}
	r.Authorizer = auth
	ctx := context.Background()
	page, err := r.Connect(ctx, PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	grant := SlackGrant{BotToken: "xoxb-9", BotUserID: "U9", AppID: "A9", WorkspaceID: "T9", WorkspaceName: "Acme"}
	sealed := sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, grant)
	accepted, err := r.Complete(ctx, PlatformSlack, *page.Nonce, sealed)
	if err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
	return "T9"
}

func TestRegistryDisconnectRevokesSlackToken(t *testing.T) {
	ctx := context.Background()
	// Identify runs best-effort on Complete: auth.test and
	// bots.info answer a valid bot, so it succeeds silently and
	// the only request under test is the revoke.
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		switch r.URL.Path {
		case "/api/auth.test":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"team_id":"T9","user_id":"U9","bot_id":"B9","team":"Acme"}`)
		case "/api/bots.info":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"bot":{"id":"B9","app_id":"A9"}}`)
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
		}
	})
	store := &MemoryMessagingCredentialStore{}
	reg := NewRegistry()
	reg.CredentialStore = store
	reg.SlackAPI = f.api
	var logs []string
	reg.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	workspaceID := connectTestSlackWorkspace(t, reg)
	if err := reg.Disconnect(ctx, PlatformSlack, workspaceID); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	reqs := f.recordedRequests()
	var revokes []slackAPIRequest
	for _, req := range reqs {
		if req.path == "/api/auth.revoke" {
			revokes = append(revokes, req)
		}
	}
	if len(revokes) != 1 || revokes[0].auth != "Bearer xoxb-9" {
		t.Fatalf("revoke requests = %+v, want one POST /api/auth.revoke with the bot token", revokes)
	}
	if got := reg.Overview(PlatformSlack); len(got) != 0 {
		t.Errorf("after Disconnect Overview = %d, want 0", len(got))
	}
	if stored, _ := store.LoadCredentials(ctx); len(stored) != 0 {
		t.Errorf("after Disconnect stored credentials = %d, want 0", len(stored))
	}
	if len(logs) != 0 {
		t.Errorf("logs = %v, want none on a clean revoke", logs)
	}
}

func TestRegistryDisconnectRevokeFailureIsBestEffort(t *testing.T) {
	ctx := context.Background()
	// Identify answers a valid bot, so only the revoke fails.
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		switch r.URL.Path {
		case "/api/auth.test":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"team_id":"T9","user_id":"U9","bot_id":"B9","team":"Acme"}`)
		case "/api/bots.info":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"bot":{"id":"B9","app_id":"A9"}}`)
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"invalid_auth"}`)
		}
	})
	store := &MemoryMessagingCredentialStore{}
	reg := NewRegistry()
	reg.CredentialStore = store
	reg.SlackAPI = f.api
	var logs []string
	reg.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	workspaceID := connectTestSlackWorkspace(t, reg)
	// A failed revoke only warns: the disconnect still goes through.
	if err := reg.Disconnect(ctx, PlatformSlack, workspaceID); err != nil {
		t.Fatalf("Disconnect with a failed revoke: %v", err)
	}
	if got := reg.Overview(PlatformSlack); len(got) != 0 {
		t.Errorf("after Disconnect Overview = %d, want 0", len(got))
	}
	if stored, _ := store.LoadCredentials(ctx); len(stored) != 0 {
		t.Errorf("after Disconnect stored credentials = %d, want 0", len(stored))
	}
	if len(logs) != 1 {
		t.Fatalf("logs = %v, want one revoke warning", logs)
	}
	if !strings.Contains(logs[0], "auth.revoke") || strings.Contains(logs[0], "xoxb-9") {
		t.Errorf("log = %q, want the revoke failure without the token", logs[0])
	}
}

func TestRegistryDisconnectRevokeTimeoutIsBestEffort(t *testing.T) {
	ctx := context.Background()
	// Identify answers fast; only the revoke hangs.
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		switch r.URL.Path {
		case "/api/auth.test":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"team_id":"T9","user_id":"U9","bot_id":"B9","team":"Acme"}`)
		case "/api/bots.info":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"bot":{"id":"B9","app_id":"A9"}}`)
		default:
			time.Sleep(200 * time.Millisecond)
			writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
		}
	})
	f.api.httpClient.Timeout = 50 * time.Millisecond
	reg := NewRegistry()
	reg.SlackAPI = f.api
	var logs []string
	reg.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	workspaceID := connectTestSlackWorkspace(t, reg)
	if err := reg.Disconnect(ctx, PlatformSlack, workspaceID); err != nil {
		t.Fatalf("Disconnect with a hung revoke: %v", err)
	}
	if got := reg.Overview(PlatformSlack); len(got) != 0 {
		t.Errorf("after Disconnect Overview = %d, want 0", len(got))
	}
	if len(logs) != 1 || strings.Contains(logs[0], "xoxb-9") {
		t.Errorf("logs = %v, want one revoke warning without the token", logs)
	}
}

func TestRegistryDisconnectNoRevokeForDiscord(t *testing.T) {
	ctx := context.Background()
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, call int) {
		t.Errorf("Slack API hit on a Discord disconnect")
		writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
	})
	reg := NewRegistry()
	reg.SlackAPI = f.api
	reg.mu.Lock()
	reg.connections[PlatformDiscord] = map[string]*MessagingConnection{
		"G1": {WorkspaceID: "G1", Platform: PlatformDiscord, Enabled: true, State: "connected"},
	}
	reg.mu.Unlock()
	if err := reg.Disconnect(ctx, PlatformDiscord, "G1"); err != nil {
		t.Fatalf("Disconnect Discord: %v", err)
	}
	if reqs := f.recordedRequests(); len(reqs) != 0 {
		t.Errorf("Slack API requests = %d, want 0 on a Discord disconnect", len(reqs))
	}
}

func TestRegistryDisconnectNoRevokeWithoutAPI(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	workspaceID := connectTestSlackWorkspace(t, reg)
	// No SlackAPI wired: Disconnect only deletes locally, as before.
	if err := reg.Disconnect(ctx, PlatformSlack, workspaceID); err != nil {
		t.Fatalf("Disconnect without SlackAPI: %v", err)
	}
	if got := reg.Overview(PlatformSlack); len(got) != 0 {
		t.Errorf("after Disconnect Overview = %d, want 0", len(got))
	}
}
