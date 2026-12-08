package connectorscheck

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// githubTestServer is a fake GitHub OAuth + API server. The handler
// decides the answer per path; counts record how many times each
// endpoint was hit.
type githubTestServer struct {
	server  *httptest.Server
	polls   atomic.Int32
	codeHit atomic.Int32
	userHit atomic.Int32
}

func newGitHubTestServer(t *testing.T, deviceCode func(w http.ResponseWriter, r *http.Request), token func(w http.ResponseWriter, r *http.Request)) *githubTestServer {
	t.Helper()
	s := &githubTestServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/login/device/code", func(w http.ResponseWriter, r *http.Request) {
		s.codeHit.Add(1)
		deviceCode(w, r)
	})
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		s.polls.Add(1)
		token(w, r)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		s.userHit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"check-user","avatar_url":"https://example.invalid/avatar.png"}`))
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"full_name":"check-user/one","private":false},{"full_name":"check-user/two","private":true}]`))
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func deviceCodeOK(userCode, verificationURI string, interval int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":      "secret-device-code",
			"user_code":        userCode,
			"verification_uri": verificationURI,
			"expires_in":       900,
			"interval":         interval,
		})
	}
}

func tokenPendingThenOK(t *testing.T, pending int) func(http.ResponseWriter, *http.Request) {
	t.Helper()
	var n atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if int(n.Add(1)) <= pending {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-123",
			"token_type":    "bearer",
			"expires_in":    3600,
			"refresh_token": "ref-456",
		})
	}
}

func testGitHubClient(s *githubTestServer) *connectors.GitHubClient {
	return &connectors.GitHubClient{
		ClientID:       connectors.DefaultGitHubAppID,
		DeviceCodeURL:  s.server.URL + "/login/device/code",
		AccessTokenURL: s.server.URL + "/login/oauth/access_token",
		APIBaseURL:     s.server.URL,
		HTTP:           s.server.Client(),
	}
}

func testGitHubService(s *githubTestServer) *connectors.GitHubService {
	app := &connectors.GitHubAppConfig{ClientID: connectors.DefaultGitHubAppID, Slug: connectors.DefaultGitHubAppSlug}
	return connectors.NewGitHubService(testGitHubClient(s), app, &connectors.MemoryTokenStore{})
}

func asTeamAPIError(t *testing.T, err error) *teamapi.Error {
	t.Helper()
	var te *teamapi.Error
	if !errors.As(err, &te) {
		t.Fatalf("expected *teamapi.Error, got %T (%v)", err, err)
	}
	return te
}

func TestCheckGitHubStatusDisconnected(t *testing.T) {
	// No token, no network: the honest disconnected shape.
	svc := testGitHubService(newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 5), tokenPendingThenOK(t, 0)))
	st := svc.Status()
	if !st.Available {
		t.Errorf("Available = false, want true (app is configured)")
	}
	if st.State != "disconnected" {
		t.Errorf("State = %q, want disconnected", st.State)
	}
	if st.Login != nil {
		t.Errorf("Login = %v, want nil", *st.Login)
	}
	if st.InstallURL == nil || !strings.Contains(*st.InstallURL, "github.com/apps/") {
		t.Errorf("InstallURL = %v, want a github.com/apps/ URL", st.InstallURL)
	}
	if st.RevokeURL == nil || !strings.Contains(*st.RevokeURL, "github.com/settings/connections") {
		t.Errorf("RevokeURL = %v, want a settings/connections URL", st.RevokeURL)
	}
	if st.UserCode != nil || st.VerificationURI != nil {
		t.Errorf("UserCode/VerificationURI set with no flow pending")
	}
}

func TestCheckGitHubStatusUnconfigured(t *testing.T) {
	// No app config: the connector is unavailable, still disconnected.
	svc := connectors.NewGitHubService(testGitHubClient(newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 5), tokenPendingThenOK(t, 0))), nil, nil)
	st := svc.Status()
	if st.Available {
		t.Errorf("Available = true, want false (no app config)")
	}
	if st.State != "disconnected" {
		t.Errorf("State = %q, want disconnected", st.State)
	}
	if st.InstallURL != nil || st.RevokeURL != nil {
		t.Errorf("InstallURL/RevokeURL set with no app config")
	}
	if _, err := svc.Connect(context.Background()); err == nil {
		t.Errorf("Connect with no app config succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" || te.Status != 400 {
		t.Errorf("Connect error = %v (code %q status %d), want unsupported/400", err, te.Code, te.Status)
	}
}

func TestCheckGitHubDeviceFlow(t *testing.T) {
	srv := newGitHubTestServer(t, deviceCodeOK("WXYZ-1234", "https://github.com/login/device", 1), tokenPendingThenOK(t, 0))
	svc := testGitHubService(srv)
	ctx := context.Background()

	st, err := svc.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if st.State != "pending" {
		t.Fatalf("State = %q, want pending", st.State)
	}
	if st.UserCode == nil || *st.UserCode != "WXYZ-1234" {
		t.Errorf("UserCode = %v, want WXYZ-1234", st.UserCode)
	}
	if st.VerificationURI == nil || *st.VerificationURI != "https://github.com/login/device" {
		t.Errorf("VerificationURI = %v, want the server URI", st.VerificationURI)
	}
	// The device code itself is never returned to the app: the status
	// shape has no field for it and the JSON must not contain it.
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "secret-device-code") {
		t.Errorf("status JSON leaks the device code: %s", raw)
	}

	// Second Connect while pending is idempotent: same grant, no second
	// device-code request.
	st2, err := svc.Connect(ctx)
	if err != nil {
		t.Fatalf("second Connect: %v", err)
	}
	if st2.UserCode == nil || *st2.UserCode != "WXYZ-1234" {
		t.Errorf("second Connect UserCode = %v, want the same pending code", st2.UserCode)
	}
	if srv.codeHit.Load() != 1 {
		t.Errorf("device-code endpoint hit %d times, want 1 (idempotent Connect)", srv.codeHit.Load())
	}

	// Cancel drops the grant and returns to disconnected.
	if st := svc.Cancel(); st.State != "disconnected" {
		t.Errorf("after Cancel State = %q, want disconnected", st.State)
	}
	if st := svc.Status(); st.UserCode != nil {
		t.Errorf("after Cancel UserCode still set")
	}
}

func TestCheckGitHubPollAuthorizes(t *testing.T) {
	// Two pendings, then a token: the background poll authorizes and
	// the status becomes connected with the login.
	srv := newGitHubTestServer(t, deviceCodeOK("WXYZ-1234", "https://github.com/login/device", 1), tokenPendingThenOK(t, 2))
	svc := testGitHubService(srv)
	ctx := context.Background()

	if _, err := svc.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	svc.StartPolling(ctx)

	deadline := time.Now().Add(15 * time.Second)
	for {
		if st := svc.Status(); st.State == "connected" {
			if st.Login == nil || *st.Login != "check-user" {
				t.Fatalf("connected but Login = %v, want check-user", st.Login)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("poll did not connect within 15s (state %q)", svc.Status().State)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if srv.userHit.Load() != 1 {
		t.Errorf("user endpoint hit %d times, want 1 (identity fetch after poll)", srv.userHit.Load())
	}
}

func TestCheckGitHubDeviceFlowErrors(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name    string
		answer  map[string]any
		failure connectors.FlowFailure
	}{
		{"denied", map[string]any{"error": "access_denied"}, connectors.FlowDenied},
		{"expired", map[string]any{"error": "expired_token"}, connectors.FlowExpired},
		{"disabled", map[string]any{"error": "device_flow_disabled"}, connectors.FlowDeviceFlowDisabled},
		{"unknown client", map[string]any{"error": "incorrect_client_credentials"}, connectors.FlowClientUnknown},
		{"unexpected", map[string]any{"error": "something_new"}, connectors.FlowUnexpected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGitHubTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tc.answer)
			}, tokenPendingThenOK(t, 0))
			client := testGitHubClient(srv)
			_, err := client.RequestDeviceCode(ctx)
			var fe *connectors.FlowError
			if !errors.As(err, &fe) {
				t.Fatalf("expected *FlowError, got %T (%v)", err, err)
			}
			if fe.Failure != tc.failure {
				t.Errorf("Failure = %q, want %q", fe.Failure, tc.failure)
			}
		})
	}

	t.Run("incomplete answer", func(t *testing.T) {
		srv := newGitHubTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_code":"x"}`))
		}, tokenPendingThenOK(t, 0))
		if _, err := testGitHubClient(srv).RequestDeviceCode(ctx); err == nil {
			t.Errorf("incomplete device-code answer succeeded, want an error")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 1), tokenPendingThenOK(t, 0))
		srv.server.Close()
		client := testGitHubClient(srv)
		_, err := client.RequestDeviceCode(ctx)
		var fe *connectors.FlowError
		if !errors.As(err, &fe) || fe.Failure != connectors.FlowUnreachable {
			t.Errorf("unreachable error = %v, want FlowUnreachable", err)
		}
	})

	t.Run("poll denial", func(t *testing.T) {
		srv := newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 1), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":"access_denied"}`))
		})
		client := testGitHubClient(srv)
		device := &connectors.DeviceCode{
			DeviceCode: "d", UserCode: "ABCD-EFGH",
			VerificationURI: "https://github.com/login/device",
			ExpiresAt:       time.Now().Add(time.Hour),
			Interval:        time.Second,
		}
		_, err := client.PollToken(ctx, device)
		var fe *connectors.FlowError
		if !errors.As(err, &fe) || fe.Failure != connectors.FlowDenied {
			t.Errorf("poll denial error = %v, want FlowDenied", err)
		}
	})
}

func TestCheckGitHubRepositoriesHonest(t *testing.T) {
	ctx := context.Background()
	srv := newGitHubTestServer(t, deviceCodeOK("ABCD-EFGH", "https://github.com/login/device", 1), tokenPendingThenOK(t, 0))
	svc := testGitHubService(srv)

	// No token: an honest 400, never a fabricated list.
	if _, err := svc.Repositories(ctx); err == nil {
		t.Errorf("Repositories with no token succeeded, want unsupported")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" || te.Status != 400 {
		t.Errorf("Repositories error = %v (code %q status %d), want unsupported/400", err, te.Code, te.Status)
	}

	// With a token (via the poll path), the list comes from the server.
	if _, err := svc.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	svc.StartPolling(ctx)
	deadline := time.Now().Add(15 * time.Second)
	for svc.Status().State != "connected" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if svc.Status().State != "connected" {
		t.Fatalf("poll did not connect within 15s")
	}
	repos, err := svc.Repositories(ctx)
	if err != nil {
		t.Fatalf("Repositories: %v", err)
	}
	if repos.Total != 2 || len(repos.Repositories) != 2 {
		t.Errorf("Total = %d len = %d, want 2", repos.Total, len(repos.Repositories))
	}
	if repos.Repositories[0].FullName != "check-user/one" || repos.Repositories[1].Private != true {
		t.Errorf("repositories = %+v, want the server list", repos.Repositories)
	}
}

func TestCheckGitHubTokenStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	tok := &connectors.TokenSet{AccessToken: "tok-123", RefreshToken: "ref-456"}

	// Memory store.
	mem := &connectors.MemoryTokenStore{}
	if got, err := mem.LoadGitHubToken(ctx); err != nil || got != nil {
		t.Fatalf("memory load empty = %v, %v", got, err)
	}
	if err := mem.SaveGitHubToken(ctx, tok); err != nil {
		t.Fatalf("memory save: %v", err)
	}
	got, err := mem.LoadGitHubToken(ctx)
	if err != nil || got == nil || got.AccessToken != "tok-123" {
		t.Fatalf("memory load = %+v, %v", got, err)
	}
	if err := mem.DeleteGitHubToken(ctx); err != nil {
		t.Fatalf("memory delete: %v", err)
	}
	if got, _ := mem.LoadGitHubToken(ctx); got != nil {
		t.Errorf("memory load after delete = %+v, want nil", got)
	}

	// File store: obk1-sealed in a scratch userData dir, 0600.
	userData := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	file := connectors.NewFileTokenStore(cipher, userData)
	if got, err := file.LoadGitHubToken(ctx); err != nil || got != nil {
		t.Fatalf("file load empty = %v, %v", got, err)
	}
	if err := file.SaveGitHubToken(ctx, tok); err != nil {
		t.Fatalf("file save: %v", err)
	}
	info, err := os.Stat(filepath.Join(userData, "github-connector.json"))
	if err != nil {
		t.Fatalf("token file missing: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("token file perm = %o, want 0600", info.Mode().Perm())
	}
	got, err = file.LoadGitHubToken(ctx)
	if err != nil || got == nil || got.AccessToken != "tok-123" || got.RefreshToken != "ref-456" {
		t.Fatalf("file load = %+v, %v", got, err)
	}
	if err := file.DeleteGitHubToken(ctx); err != nil {
		t.Fatalf("file delete: %v", err)
	}
	if got, _ := file.LoadGitHubToken(ctx); got != nil {
		t.Errorf("file load after delete = %+v, want nil", got)
	}
	// A second store over the same dir reads the saved token back.
	if err := file.SaveGitHubToken(ctx, tok); err != nil {
		t.Fatalf("file save again: %v", err)
	}
	other := connectors.NewFileTokenStore(cipher, userData)
	got, err = other.LoadGitHubToken(ctx)
	if err != nil || got == nil || got.AccessToken != "tok-123" {
		t.Fatalf("second store load = %+v, %v", got, err)
	}
}

func TestCheckGitHubAppConfig(t *testing.T) {
	// Defaults when the env is empty.
	cfg := connectors.GitHubAppConfigFromEnv(func(string) string { return "" })
	if cfg == nil || cfg.ClientID != connectors.DefaultGitHubAppID || cfg.Slug != connectors.DefaultGitHubAppSlug {
		t.Fatalf("defaults = %+v, want %s/%s", cfg, connectors.DefaultGitHubAppID, connectors.DefaultGitHubAppSlug)
	}
	// Env override wins.
	env := map[string]string{"OPENBOT_GITHUB_CLIENT_ID": "Iv23abc", "OPENBOT_GITHUB_APP_SLUG": "my-app"}
	cfg = connectors.GitHubAppConfigFromEnv(func(k string) string { return env[k] })
	if cfg == nil || cfg.ClientID != "Iv23abc" || cfg.Slug != "my-app" {
		t.Fatalf("override = %+v, want Iv23abc/my-app", cfg)
	}
	// Invalid values mean unconfigured.
	if cfg := connectors.GitHubAppConfigFromEnv(func(string) string { return "BAD ID!" }); cfg != nil {
		t.Errorf("invalid client ID accepted: %+v", cfg)
	}
	if cfg := connectors.GitHubAppConfigFromEnv(func(k string) string {
		if k == "OPENBOT_GITHUB_APP_SLUG" {
			return "Bad_Slug"
		}
		return ""
	}); cfg != nil {
		t.Errorf("invalid slug accepted: %+v", cfg)
	}
}
