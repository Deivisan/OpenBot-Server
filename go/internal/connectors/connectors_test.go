package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// mockGitHub is an httptest stand-in for github.com + api.github.com.
// deviceCodeAnswers and tokenAnswers are served in order, one per
// request; user and repos are fixed payloads.
type mockGitHub struct {
	server            *httptest.Server
	deviceCodeAnswers []string
	tokenAnswers      []string
	deviceCalls       atomic.Int32
	tokenCalls        atomic.Int32
	user              string
	repos             string
}

func newMockGitHub(t *testing.T, deviceAnswers, tokenAnswers []string) *mockGitHub {
	t.Helper()
	m := &mockGitHub{deviceCodeAnswers: deviceAnswers, tokenAnswers: tokenAnswers}
	m.user = `{"login": "octocat", "avatar_url": "https://example.invalid/avatar.png"}`
	m.repos = `[{"full_name": "octocat/hello", "private": false}, {"full_name": "octocat/secret", "private": true}]`
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/login/device/code"):
			i := int(m.deviceCalls.Add(1)) - 1
			if i < len(m.deviceCodeAnswers) {
				fmt.Fprint(w, m.deviceCodeAnswers[i])
				return
			}
			http.Error(w, `{"error":"unexpected"}`, http.StatusBadRequest)
		case strings.HasSuffix(r.URL.Path, "/login/oauth/access_token"):
			i := int(m.tokenCalls.Add(1)) - 1
			if i < len(m.tokenAnswers) {
				fmt.Fprint(w, m.tokenAnswers[i])
				return
			}
			http.Error(w, `{"error":"unexpected"}`, http.StatusBadRequest)
		case r.URL.Path == "/user":
			fmt.Fprint(w, m.user)
		case strings.HasPrefix(r.URL.Path, "/user/repos"):
			fmt.Fprint(w, m.repos)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockGitHub) client() *GitHubClient {
	return &GitHubClient{
		ClientID:       "test-client",
		DeviceCodeURL:  m.server.URL + "/login/device/code",
		AccessTokenURL: m.server.URL + "/login/oauth/access_token",
		APIBaseURL:     m.server.URL,
	}
}

func TestRequestDeviceCode(t *testing.T) {
	m := newMockGitHub(t, []string{
		`{"device_code":"dev-1","user_code":"USER-CODE","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`,
	}, nil)
	device, err := m.client().RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("RequestDeviceCode: %v", err)
	}
	if device.UserCode != "USER-CODE" || device.VerificationURI != "https://github.com/login/device" {
		t.Fatalf("unexpected device code: %+v", device)
	}
	if device.Interval != 5*time.Second {
		t.Fatalf("interval = %v, want 5s", device.Interval)
	}
	if device.DeviceCode != "dev-1" {
		t.Fatalf("device code = %q", device.DeviceCode)
	}
}

func TestRequestDeviceCodeErrors(t *testing.T) {
	m := newMockGitHub(t, []string{
		`{"error":"device_flow_disabled"}`,
		`{"device_code":"x"}`,
	}, nil)
	if _, err := m.client().RequestDeviceCode(context.Background()); err == nil {
		t.Fatal("expected error for device_flow_disabled")
	} else if fe, ok := err.(*FlowError); !ok || fe.Failure != FlowDeviceFlowDisabled {
		t.Fatalf("failure = %v, want device_flow_disabled", err)
	}
	if _, err := m.client().RequestDeviceCode(context.Background()); err == nil {
		t.Fatal("expected error for incomplete answer")
	} else if fe, ok := err.(*FlowError); !ok || fe.Failure != FlowUnexpected {
		t.Fatalf("failure = %v, want unexpected", err)
	}
}

func TestPollTokenPendingThenSuccess(t *testing.T) {
	m := newMockGitHub(t, nil, []string{
		`{"error":"authorization_pending"}`,
		`{"access_token":"tok-1","expires_in":3600,"refresh_token":"ref-1","refresh_token_expires_in":7200}`,
	})
	device := &DeviceCode{
		DeviceCode: "dev-1", UserCode: "USER-CODE",
		VerificationURI: "https://github.com/login/device",
		ExpiresAt:       time.Now().Add(time.Hour), Interval: time.Millisecond,
	}
	tok, err := m.client().PollToken(context.Background(), device)
	if err != nil {
		t.Fatalf("PollToken: %v", err)
	}
	if tok.AccessToken != "tok-1" || tok.RefreshToken != "ref-1" {
		t.Fatalf("unexpected token set: %+v", tok)
	}
	if m.tokenCalls.Load() != 2 {
		t.Fatalf("token calls = %d, want 2", m.tokenCalls.Load())
	}
}

func TestPollTokenSlowDownThenSuccess(t *testing.T) {
	m := newMockGitHub(t, nil, []string{
		`{"error":"slow_down","interval":1}`,
		`{"access_token":"tok-2"}`,
	})
	device := &DeviceCode{
		DeviceCode: "dev-1", ExpiresAt: time.Now().Add(time.Hour),
		Interval: time.Millisecond,
	}
	tok, err := m.client().PollToken(context.Background(), device)
	if err != nil {
		t.Fatalf("PollToken: %v", err)
	}
	if tok.AccessToken != "tok-2" {
		t.Fatalf("access token = %q", tok.AccessToken)
	}
}

func TestPollTokenExpiredAndDenied(t *testing.T) {
	m := newMockGitHub(t, nil, []string{
		`{"error":"access_denied"}`,
	})
	expired := &DeviceCode{DeviceCode: "dev-1", ExpiresAt: time.Now().Add(-time.Minute), Interval: time.Millisecond}
	if _, err := m.client().PollToken(context.Background(), expired); err == nil {
		t.Fatal("expected error for expired grant")
	} else if fe, ok := err.(*FlowError); !ok || fe.Failure != FlowExpired {
		t.Fatalf("failure = %v, want expired", err)
	}
	live := &DeviceCode{DeviceCode: "dev-1", ExpiresAt: time.Now().Add(time.Hour), Interval: time.Millisecond}
	if _, err := m.client().PollToken(context.Background(), live); err == nil {
		t.Fatal("expected error for access_denied")
	} else if fe, ok := err.(*FlowError); !ok || fe.Failure != FlowDenied {
		t.Fatalf("failure = %v, want denied", err)
	}
}

func TestPollTokenUnreachable(t *testing.T) {
	client := &GitHubClient{
		ClientID:       "test-client",
		DeviceCodeURL:  "http://127.0.0.1:1/login/device/code",
		AccessTokenURL: "http://127.0.0.1:1/login/oauth/access_token",
		APIBaseURL:     "http://127.0.0.1:1",
	}
	device := &DeviceCode{DeviceCode: "dev-1", ExpiresAt: time.Now().Add(time.Hour), Interval: time.Millisecond}
	if _, err := client.PollToken(context.Background(), device); err == nil {
		t.Fatal("expected error for unreachable host")
	} else if fe, ok := err.(*FlowError); !ok || fe.Failure != FlowUnreachable {
		t.Fatalf("failure = %v, want unreachable", err)
	}
}

func TestRefreshToken(t *testing.T) {
	m := newMockGitHub(t, nil, []string{
		`{"access_token":"tok-new","expires_in":3600,"refresh_token":"ref-new"}`,
	})
	tok, err := m.client().RefreshToken(context.Background(), "ref-old")
	if err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if tok.AccessToken != "tok-new" || tok.RefreshToken != "ref-new" {
		t.Fatalf("unexpected token set: %+v", tok)
	}
}

func TestFetchUserAndRepositories(t *testing.T) {
	m := newMockGitHub(t, nil, nil)
	user, err := m.client().FetchUser(context.Background(), "tok-1")
	if err != nil {
		t.Fatalf("FetchUser: %v", err)
	}
	if user.Login != "octocat" {
		t.Fatalf("login = %q", user.Login)
	}
	repos, err := m.client().FetchRepositories(context.Background(), "tok-1")
	if err != nil {
		t.Fatalf("FetchRepositories: %v", err)
	}
	if len(repos) != 2 || repos[0].FullName != "octocat/hello" || !repos[1].Private {
		t.Fatalf("unexpected repos: %+v", repos)
	}
}

func TestGitHubServiceStatusFlow(t *testing.T) {
	m := newMockGitHub(t, []string{
		`{"device_code":"dev-1","user_code":"USER-CODE","verification_uri":"https://github.com/login/device","expires_in":900,"interval":1}`,
	}, []string{
		`{"access_token":"tok-1","expires_in":3600}`,
	})
	app := &GitHubAppConfig{ClientID: "test-client", Slug: "testapp"}
	svc := NewGitHubService(m.client(), app, &MemoryTokenStore{})
	defer svc.Shutdown()

	if st := svc.Status(); st.State != "disconnected" || !st.Available {
		t.Fatalf("initial status = %+v", st)
	}
	status, err := svc.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if status.State != "pending" || status.UserCode == nil || *status.UserCode != "USER-CODE" {
		t.Fatalf("pending status = %+v", status)
	}
	if status.VerificationURI == nil || *status.VerificationURI != "https://github.com/login/device" {
		t.Fatalf("verification uri = %+v", status.VerificationURI)
	}
	if status.InstallURL == nil || *status.InstallURL != "https://github.com/apps/testapp/installations/new" {
		t.Fatalf("install url = %+v", status.InstallURL)
	}
	svc.StartPolling()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status()
		// Wait for the full connected snapshot: the poll goroutine may
		// flip the state and set the login in two steps, and asserting
		// on state alone races (Login nil right after connected).
		if st.State == "connected" && st.Login != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := svc.Status(); st.State != "connected" || st.Login == nil || *st.Login != "octocat" {
		t.Fatalf("connected status = %+v", st)
	}
	repos, err := svc.Repositories(context.Background())
	if err != nil {
		t.Fatalf("Repositories: %v", err)
	}
	if repos.Total != 2 || repos.Repositories[0].FullName != "octocat/hello" {
		t.Fatalf("unexpected repositories: %+v", repos)
	}
	if st, err := svc.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect: %v", err)
	} else if st.State != "disconnected" || st.Login != nil {
		t.Fatalf("status after disconnect = %+v", st)
	}
}

func TestGitHubServiceUnconfigured(t *testing.T) {
	svc := NewGitHubService(&GitHubClient{ClientID: "c"}, nil, &MemoryTokenStore{})
	defer svc.Shutdown()
	if st := svc.Status(); st.Available || st.State != "disconnected" {
		t.Fatalf("status = %+v", st)
	}
	if _, err := svc.Connect(context.Background()); err == nil {
		t.Fatal("expected error connecting an unconfigured service")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "unsupported" {
		t.Fatalf("error = %v, want unsupported", err)
	}
	if _, err := svc.Repositories(context.Background()); err == nil {
		t.Fatal("expected error listing repositories without a token")
	}
}

func TestFileTokenStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileTokenStore(cipher, dir)
	ctx := context.Background()
	if tok, err := fs.LoadGitHubToken(ctx); err != nil || tok != nil {
		t.Fatalf("load empty = %+v, %v", tok, err)
	}
	want := &TokenSet{AccessToken: "tok-file", RefreshToken: "ref-file"}
	if err := fs.SaveGitHubToken(ctx, want); err != nil {
		t.Fatalf("SaveGitHubToken: %v", err)
	}
	got, err := fs.LoadGitHubToken(ctx)
	if err != nil {
		t.Fatalf("LoadGitHubToken: %v", err)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken {
		t.Fatalf("round trip = %+v", got)
	}
	if err := fs.DeleteGitHubToken(ctx); err != nil {
		t.Fatalf("DeleteGitHubToken: %v", err)
	}
	if tok, err := fs.LoadGitHubToken(ctx); err != nil || tok != nil {
		t.Fatalf("load after delete = %+v, %v", tok, err)
	}
}

// writeBunGitHubFile writes a Bun-format GitHub record file
// (openbot-github-connector-v1.json) into dir: {"version": 1,
// "record": "<base64 of the obk1 envelope>"}, sealed with cipher —
// the exact shape github-connector-store.ts writes (fork pin
// e65d5921e7).
func writeBunGitHubFile(t *testing.T, cipher *store.Cipher, dir, record string) {
	t.Helper()
	sealed, err := cipher.Seal(record)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	envelope, err := json.Marshal(map[string]any{"version": 1, "record": sealed})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, bunGitHubConnectorFile), envelope, 0600); err != nil {
		t.Fatalf("write Bun file: %v", err)
	}
}

func TestFileTokenStoreReadsBunFile(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileTokenStore(cipher, dir)
	ctx := context.Background()
	if tok, err := fs.LoadGitHubToken(ctx); err != nil || tok != nil {
		t.Fatalf("load empty = %+v, %v", tok, err)
	}

	// A Bun-written record: expiries in epoch milliseconds, identity
	// inline, userId/mcpProxy present (no Go counterpart — dropped).
	exp := time.Now().Add(time.Hour).UnixMilli()
	record := fmt.Sprintf(`{"accessToken":"tok-bun","accessTokenExpiresAt":%d,"refreshToken":"ref-bun","refreshTokenExpiresAt":null,"login":"octocat","userId":1,"avatarUrl":"https://example.com/a.png","mcpProxy":null}`, exp)
	writeBunGitHubFile(t, cipher, dir, record)
	got, err := fs.LoadGitHubToken(ctx)
	if err != nil {
		t.Fatalf("LoadGitHubToken (Bun file): %v", err)
	}
	if got == nil || got.AccessToken != "tok-bun" || got.RefreshToken != "ref-bun" {
		t.Fatalf("Bun record = %+v", got)
	}
	if got.AccessTokenExpiresAt == nil || got.AccessTokenExpiresAt.UnixMilli() != exp {
		t.Fatalf("Bun expiry = %v, want %d ms", got.AccessTokenExpiresAt, exp)
	}
	if got.Login == nil || *got.Login != "octocat" || got.AvatarURL == nil || *got.AvatarURL != "https://example.com/a.png" {
		t.Fatalf("Bun identity = login %v avatar %v", got.Login, got.AvatarURL)
	}
	if got.Expired(time.Now()) {
		t.Fatalf("Bun token reports expired with 1h left")
	}

	// The Go-native file wins when both exist: it is what the running
	// host wrote last.
	if err := fs.SaveGitHubToken(ctx, &TokenSet{AccessToken: "tok-go"}); err != nil {
		t.Fatalf("SaveGitHubToken: %v", err)
	}
	if got, err := fs.LoadGitHubToken(ctx); err != nil || got == nil || got.AccessToken != "tok-go" {
		t.Fatalf("native file wins = %+v, %v", got, err)
	}

	// Delete removes both files: a Bun-written token left behind
	// would resurrect the disconnect on the next boot.
	if err := fs.DeleteGitHubToken(ctx); err != nil {
		t.Fatalf("DeleteGitHubToken: %v", err)
	}
	if tok, err := fs.LoadGitHubToken(ctx); err != nil || tok != nil {
		t.Fatalf("load after delete = %+v, %v", tok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, bunGitHubConnectorFile)); !os.IsNotExist(err) {
		t.Fatalf("Bun file still exists after delete: %v", err)
	}
}

func TestFileTokenStoreRejectsBadBunFile(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileTokenStore(cipher, dir)
	ctx := context.Background()
	// Wrong envelope version.
	sealed, err := cipher.Seal(`{"accessToken":"x","login":"octocat"}`)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	envelope, _ := json.Marshal(map[string]any{"version": 2, "record": sealed})
	if err := os.WriteFile(filepath.Join(dir, bunGitHubConnectorFile), envelope, 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := fs.LoadGitHubToken(ctx); err == nil {
		t.Fatal("Bun file version 2 accepted, want an error")
	}
	// Unopenable record (sealed with another key).
	other, err := store.EnsureCipher(store.KeyPath(t.TempDir()))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	sealed, err = other.Seal(`{"accessToken":"x","login":"octocat"}`)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	envelope, _ = json.Marshal(map[string]any{"version": 1, "record": sealed})
	if err := os.WriteFile(filepath.Join(dir, bunGitHubConnectorFile), envelope, 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := fs.LoadGitHubToken(ctx); err == nil {
		t.Fatal("Bun record sealed with another key accepted, want an error")
	}
}

func TestGitHubServiceLoadRestoresBunIdentity(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileTokenStore(cipher, dir)
	exp := time.Now().Add(time.Hour).UnixMilli()
	record := fmt.Sprintf(`{"accessToken":"tok-bun","accessTokenExpiresAt":%d,"refreshToken":null,"refreshTokenExpiresAt":null,"login":"octocat","userId":1,"avatarUrl":"https://example.com/a.png","mcpProxy":null}`, exp)
	writeBunGitHubFile(t, cipher, dir, record)

	// No network is touched: the token is live, so Load never
	// refreshes and the client is never called.
	app := &GitHubAppConfig{ClientID: "test-client", Slug: "testapp"}
	svc := NewGitHubService(&GitHubClient{ClientID: "test-client"}, app, fs)
	defer svc.Shutdown()
	if err := svc.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	st := svc.Status()
	if st.State != "connected" || st.Login == nil || *st.Login != "octocat" || st.AvatarURL == nil || *st.AvatarURL != "https://example.com/a.png" {
		t.Fatalf("status after Bun load = %+v", st)
	}
}

func TestGitHubAppConfigFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	cfg := GitHubAppConfigFromEnv(get)
	if cfg == nil || cfg.ClientID != DefaultGitHubAppID || cfg.Slug != DefaultGitHubAppSlug {
		t.Fatalf("default config = %+v", cfg)
	}
	env["OPENBOT_GITHUB_CLIENT_ID"] = "bad id!"
	if cfg := GitHubAppConfigFromEnv(get); cfg != nil {
		t.Fatalf("invalid client id accepted: %+v", cfg)
	}
}

func TestRegistryConnectFlow(t *testing.T) {
	r := NewRegistry()
	if got := r.Overview(PlatformSlack); len(got) != 0 {
		t.Fatalf("overview = %v, want empty", got)
	}
	if _, err := r.Connect(context.Background(), PlatformSlack, "group"); err == nil {
		t.Fatal("expected error connecting without a relay")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "unsupported" {
		t.Fatalf("error = %v, want unsupported", err)
	}
	r.RelayBaseURL = "https://relay.example.invalid"
	page, err := r.Connect(context.Background(), PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if page.URL == nil || !strings.HasPrefix(*page.URL, "https://relay.example.invalid/connect/slack?nonce=") {
		t.Fatalf("page url = %+v", page.URL)
	}
	if accepted, err := r.Complete(context.Background(), PlatformSlack, "nope", "grant"); err != nil || accepted {
		t.Fatalf("Complete with bad nonce = %v, %v; want accepted=false, nil error", accepted, err)
	}
	accepted, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, "grant-1")
	if err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
	if _, _, err := r.Orchestrator(PlatformSlack, ""); err == nil {
		t.Fatal("expected error for orchestrator without a workspace")
	}
}

func TestRegistryDrivers(t *testing.T) {
	r := NewRegistry()
	driver := NewWebhookDriver(PlatformTelegram, "", MessagingConnection{
		WorkspaceID: "ws-1", WorkspaceName: "test", Enabled: true,
	})
	r.RegisterDriver("ws-1", driver)
	conns := r.Overview(PlatformTelegram)
	if len(conns) != 1 || conns[0].State != "disconnected" {
		t.Fatalf("overview = %+v", conns)
	}
	if _, err := r.Send(context.Background(), PlatformTelegram, "ws-1", OutgoingMessage{To: "chat-1", Text: "hi"}); err == nil {
		t.Fatal("expected error sending through an unconfigured driver")
	}
	if err := r.SetEnabled(PlatformTelegram, "ws-1", false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if err := r.SetOrchestrator(PlatformTelegram, "ws-1", "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	agentID, _, err := r.Orchestrator(PlatformTelegram, "ws-1")
	if err != nil || agentID != "agent-1" {
		t.Fatalf("orchestrator = %q, %v", agentID, err)
	}
	if err := r.Disconnect(context.Background(), PlatformTelegram, "ws-1"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if got := r.Overview(PlatformTelegram); len(got) != 0 {
		t.Fatalf("overview after disconnect = %v", got)
	}
}

func TestWebhookDriverSend(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"m-42"}`)
	}))
	defer server.Close()
	driver := NewWebhookDriver(PlatformDiscord, server.URL, MessagingConnection{WorkspaceID: "g-1"})
	id, err := driver.Send(context.Background(), OutgoingMessage{To: "chan-1", Text: "hello"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id != "m-42" {
		t.Fatalf("message id = %q", id)
	}
	if !strings.Contains(gotBody, `"hello"`) || !strings.Contains(gotBody, "chan-1") {
		t.Fatalf("request body = %s", gotBody)
	}
	if _, err := driver.Send(context.Background(), OutgoingMessage{To: "chan-1", Text: "  "}); err == nil {
		t.Fatal("expected error for empty text")
	}
}

func TestWhatsAppService(t *testing.T) {
	svc := NewWhatsAppService()
	if st := svc.LinkState(); st.Status != "idle" || st.QR != nil {
		t.Fatalf("link state = %+v", st)
	}
	if ov := svc.Overview(); len(ov.Connections) != 0 || len(ov.Accounts) != 0 {
		t.Fatalf("overview = %+v", ov)
	}
	if _, err := svc.LinkStart("qr", "", false); err == nil {
		t.Fatal("expected error starting a link without a runtime")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "unsupported" {
		t.Fatalf("error = %v, want unsupported", err)
	}
	if err := svc.Disconnect("ws-1"); err == nil {
		t.Fatal("expected error disconnecting an unknown workspace")
	}
	svc.AddAccount(&WhatsAppAccount{WorkspaceID: "ws-1"})
	groups, err := svc.Groups("ws-1")
	if err != nil || len(groups) != 0 {
		t.Fatalf("groups = %v, %v", groups, err)
	}
	if err := svc.AddSender("ws-1", WhatsAppSender{ID: "s-1", Kind: "contact", Name: "Ana"}); err != nil {
		t.Fatalf("AddSender: %v", err)
	}
	if err := svc.RemoveSender("ws-1", "s-1"); err != nil {
		t.Fatalf("RemoveSender: %v", err)
	}
	if err := svc.RemoveSender("ws-1", "s-1"); err == nil {
		t.Fatal("expected error removing an unknown sender")
	}
	if err := svc.SetOwnNumber("ws-1", true); err != nil {
		t.Fatalf("SetOwnNumber: %v", err)
	}
}

func TestChannelRouter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"m-7"}`)
	}))
	defer server.Close()
	registry := NewRegistry()
	registry.RegisterDriver("ws-1", NewWebhookDriver(PlatformSlack, server.URL, MessagingConnection{WorkspaceID: "ws-1"}))
	router := NewChannelRouter(registry, NewWhatsAppService())

	if err := router.AddChannel(Channel{ID: "bad", Platform: "irc", Target: "x"}); err == nil {
		t.Fatal("expected error for unknown platform")
	}
	if err := router.AddChannel(Channel{ID: "ch-1", Name: "general", Platform: "slack", WorkspaceID: "ws-1", Target: "C123", Enabled: true}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	if err := router.AddChannel(Channel{ID: "ch-2", Name: "off", Platform: "slack", WorkspaceID: "ws-1", Target: "C124", Enabled: false}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	id, err := router.Route(context.Background(), "ch-1", OutgoingMessage{Text: "hello"})
	if err != nil || id != "m-7" {
		t.Fatalf("Route = %q, %v", id, err)
	}
	if _, err := router.Route(context.Background(), "nope", OutgoingMessage{Text: "hi"}); err == nil {
		t.Fatal("expected error routing an unknown channel")
	}
	if _, err := router.Route(context.Background(), "ch-2", OutgoingMessage{Text: "hi"}); err == nil {
		t.Fatal("expected error routing a disabled channel")
	}
	ch, err := router.FindChannel("slack", "ws-1", "C123")
	if err != nil || ch.ID != "ch-1" {
		t.Fatalf("FindChannel = %+v, %v", ch, err)
	}
	if list := router.ListChannels(); len(list) != 2 {
		t.Fatalf("channels = %d, want 2", len(list))
	}
	if err := router.RemoveChannel("ch-2"); err != nil {
		t.Fatalf("RemoveChannel: %v", err)
	}
}

func TestRoutesTable(t *testing.T) {
	svc := &Service{
		GitHub:    NewGitHubService(&GitHubClient{ClientID: "c"}, nil, &MemoryTokenStore{}),
		Messaging: NewRegistry(),
		WhatsApp:  NewWhatsAppEngineAdapter(nil),
	}
	defer svc.GitHub.Shutdown()
	routes := Routes(svc)
	if len(routes) != 36 {
		t.Fatalf("routes = %d, want 36", len(routes))
	}
	seen := map[string]int{}
	for _, r := range routes {
		if r.Method != "POST" {
			t.Fatalf("route %s %s is not POST", r.Method, r.Pattern)
		}
		if r.Handler == nil {
			t.Fatalf("route %s has no handler", r.Pattern)
		}
		seen[r.Capability]++
	}
	if seen[CapabilityConnectors] != 12 || seen[CapabilityWhatsApp] != 13 || seen[CapabilityWhatsAppReadOnly] != 2 || seen[CapabilityWhatsAppEveryMessage] != 2 ||
		seen[CapabilityWhatsAppStatusReactions] != 2 || seen[CapabilityWhatsAppWorkingMessage] != 2 || seen[CapabilityWhatsAppAgent] != 3 {
		t.Fatalf("capabilities = %v, want 12 connectors-v1 + 13 whatsapp-connector-v1 + 2 read-only + 2 every-message + 2 status-reactions + 2 working-message + 3 whatsapp-agent", seen)
	}
}

func TestRouteHandlers(t *testing.T) {
	m := newMockGitHub(t, nil, nil)
	svc := &Service{
		GitHub:    NewGitHubService(m.client(), &GitHubAppConfig{ClientID: "c", Slug: "s"}, &MemoryTokenStore{}),
		Messaging: NewRegistry(),
		WhatsApp:  NewWhatsAppEngineAdapter(nil),
	}
	defer svc.GitHub.Shutdown()
	svc.Channels = NewChannelRouter(svc.Messaging, svc.WhatsApp)
	routes := map[string]teamapi.Handler{}
	for _, r := range Routes(svc) {
		routes[r.Pattern] = r.Handler
	}
	ctx := context.Background()
	call := func(pattern, body string) (teamapi.Result, error) {
		return routes[pattern](ctx, teamapi.Request{Method: "POST", Path: pattern, Body: json.RawMessage(body)})
	}

	res, err := call("/v1/admin/connectors/github/status", `{}`)
	if err != nil {
		t.Fatalf("github status: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("github status = %d", res.Status)
	}
	statusJSON, _ := json.Marshal(res.Body)
	if !strings.Contains(string(statusJSON), `"state":"disconnected"`) {
		t.Fatalf("github status body = %s", statusJSON)
	}

	res, err = call("/v1/admin/connectors/whatsapp/link/state", ``)
	if err != nil {
		t.Fatalf("whatsapp link state: %v", err)
	}
	linkJSON, _ := json.Marshal(res.Body)
	if !strings.Contains(string(linkJSON), `"status":"idle"`) {
		t.Fatalf("link state body = %s", linkJSON)
	}

	if _, err := call("/v1/admin/connectors/messaging/overview", `{"platform":"irc"}`); err == nil {
		t.Fatal("expected error for unknown platform")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "invalid_request" {
		t.Fatalf("error = %v, want invalid_request", err)
	}

	res, err = call("/v1/admin/connectors/messaging/overview", `{"platform":"slack"}`)
	if err != nil {
		t.Fatalf("messaging overview: %v", err)
	}
	ovJSON, _ := json.Marshal(res.Body)
	if !strings.Contains(string(ovJSON), `"connections":[]`) {
		t.Fatalf("overview body = %s", ovJSON)
	}

	if _, err := call("/v1/admin/connectors/whatsapp/link/start", `{"method":"qr","ownNumber":false}`); err == nil {
		t.Fatal("expected error starting a whatsapp link")
	}
	if _, err := call("/v1/admin/connectors/github/status", `{"unexpected":true}`); err == nil {
		t.Fatal("expected error for a non-empty body on an empty-body route")
	}
}

func TestUTF16Len(t *testing.T) {
	if utf16Len("abc") != 3 || utf16Len("😀") != 2 || utf16Len("a😀b") != 4 {
		t.Fatalf("utf16Len wrong: %d %d %d", utf16Len("abc"), utf16Len("😀"), utf16Len("a😀b"))
	}
}

func TestGitHubAppConfigValidation(t *testing.T) {
	if !validGitHubClientID("Iv23lik5pzHz70cb0RUL") || !validGitHubSlug("openbotgit") {
		t.Fatal("valid config rejected")
	}
	if validGitHubClientID("bad id!") || validGitHubSlug("Bad_Slug") {
		t.Fatal("invalid config accepted")
	}
}
