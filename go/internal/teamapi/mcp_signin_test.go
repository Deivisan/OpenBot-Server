package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- MCP sign-in (lane mcp_signin) -------------------------------------
//
// Hermetic: an httptest authorization server (PRM + AS metadata,
// dynamic registration, authorize redirect, token/refresh/revoke)
// and a fake browser that plays the user agent against the real
// loopback callback. Synthetic markers assert secrets stay sealed
// on disk and out of every projection.

const (
	mcpSigninTestDynSecret   = "dyn-client-secret-marker"
	mcpSigninTestAccess1     = "access-token-marker-1"
	mcpSigninTestAccess2     = "access-token-marker-2"
	mcpSigninTestRefresh     = "refresh-token-marker-1"
	mcpSigninTestSavedSecret = "saved-app-secret-marker"
	mcpSigninTestAuthCode    = "test-auth-code"
	mcpSigninTestDynClientID = "dyn-client-id"
	mcpSigninTestSavedClient = "my-saved-app"
)

type mcpSigninTestAS struct {
	srv *httptest.Server

	mu            sync.Mutex
	failDiscovery bool
	registered    int
	tokenHits     int
	refreshHits   int
	revokeHits    int
	pkceOK        bool
	challenge     string
	lastAuth      url.Values
	lastToken     url.Values
}

func newMCPSigninTestAS(t *testing.T) *mcpSigninTestAS {
	t.Helper()
	as := &mcpSigninTestAS{}
	as.srv = httptest.NewServer(http.HandlerFunc(as.handle))
	t.Cleanup(as.srv.Close)
	return as
}

func (as *mcpSigninTestAS) handle(w http.ResponseWriter, r *http.Request) {
	base := as.srv.URL
	writeJSON := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	path := r.URL.Path
	switch {
	case strings.Contains(path, ".well-known/oauth-protected-resource"):
		as.mu.Lock()
		fail := as.failDiscovery
		as.mu.Unlock()
		if fail {
			http.NotFound(w, r)
			return
		}
		writeJSON(200, map[string]any{
			"resource":              base + "/mcp",
			"authorization_servers": []string{base},
			"scopes_supported":      []string{"read", "offline_access"},
		})
	case strings.Contains(path, ".well-known/oauth-authorization-server") ||
		strings.Contains(path, ".well-known/openid-configuration"):
		as.mu.Lock()
		fail := as.failDiscovery
		as.mu.Unlock()
		if fail {
			http.NotFound(w, r)
			return
		}
		writeJSON(200, map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"registration_endpoint":                 base + "/register",
			"revocation_endpoint":                   base + "/revoke",
			"scopes_supported":                      []string{"read", "offline_access"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
		})
	case path == "/register":
		as.mu.Lock()
		as.registered++
		as.mu.Unlock()
		writeJSON(201, map[string]any{"client_id": mcpSigninTestDynClientID, "client_secret": mcpSigninTestDynSecret})
	case path == "/authorize":
		q := r.URL.Query()
		as.mu.Lock()
		as.lastAuth = q
		as.challenge = q.Get("code_challenge")
		as.mu.Unlock()
		redirectURI := q.Get("redirect_uri")
		sep := "?"
		if strings.Contains(redirectURI, "?") {
			sep = "&"
		}
		http.Redirect(w, r, redirectURI+sep+"code="+mcpSigninTestAuthCode+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	case path == "/token":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		as.mu.Lock()
		as.tokenHits++
		as.lastToken = r.Form
		grant := r.Form.Get("grant_type")
		challenge := as.challenge
		as.mu.Unlock()
		switch grant {
		case "authorization_code":
			verifier := r.Form.Get("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			as.mu.Lock()
			as.pkceOK = len(verifier) >= 43 && base64.RawURLEncoding.EncodeToString(sum[:]) == challenge &&
				r.Form.Get("code") == mcpSigninTestAuthCode
			as.mu.Unlock()
			writeJSON(200, map[string]any{
				"access_token": mcpSigninTestAccess1, "refresh_token": mcpSigninTestRefresh,
				"token_type": "Bearer", "expires_in": 3600, "scope": "read offline_access",
			})
		case "refresh_token":
			as.mu.Lock()
			as.refreshHits++
			as.mu.Unlock()
			writeJSON(200, map[string]any{
				"access_token": mcpSigninTestAccess2, "token_type": "Bearer", "expires_in": 3600,
			})
		default:
			writeJSON(400, map[string]any{"error": "unsupported_grant_type"})
		}
	case path == "/revoke":
		as.mu.Lock()
		as.revokeHits++
		as.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func (as *mcpSigninTestAS) counts() (registered, tokenHits, refreshHits, revokeHits int, pkceOK bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.registered, as.tokenHits, as.refreshHits, as.revokeHits, as.pkceOK
}

// mcpSigninTestBrowser plays the user agent: approve follows the
// authorize redirect target manually (the loopback callback),
// refuse sends ?error=, wrongstate corrupts state, silent never
// calls back, fail errors on open.
type mcpSigninTestBrowser struct {
	mode string

	mu     sync.Mutex
	opened []string
	closed []string
}

func (b *mcpSigninTestBrowser) OpenMCPSigninBrowser(_ context.Context, rawURL string) (string, error) {
	b.mu.Lock()
	b.opened = append(b.opened, rawURL)
	b.mu.Unlock()
	switch b.mode {
	case "fail":
		return "", errTestBrowserOpen
	case "silent":
		return "tab-silent-1", nil
	}
	// Play the user agent honestly: GET the authorize URL, take
	// the AS redirect to the loopback callback, then (per mode)
	// deliver it, corrupt its state, or turn it into a refusal.
	noFollow := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	authResp, err := noFollow.Get(rawURL) //nolint:gosec // httptest AS in tests
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, authResp.Body)
	_ = authResp.Body.Close()
	location := authResp.Header.Get("Location")
	if location == "" {
		return "", errTestBrowserOpen
	}
	target, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	cb := target.Query()
	switch b.mode {
	case "refuse":
		cb.Del("code")
		cb.Set("error", "access_denied")
	case "wrongstate":
		cb.Set("state", "not-the-real-state")
	default: // approve: deliver the AS redirect verbatim
	}
	target.RawQuery = cb.Encode()
	resp, err := http.Get(target.String()) //nolint:gosec // loopback test callback
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return "tab-fake-1", nil
}

func (b *mcpSigninTestBrowser) CloseMCPSigninTab(_ context.Context, tabID string) error {
	b.mu.Lock()
	b.closed = append(b.closed, tabID)
	b.mu.Unlock()
	return nil
}

func (b *mcpSigninTestBrowser) openedURLs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.opened...)
}

var errTestBrowserOpen = &testBrowserError{"no browser in test"}

type testBrowserError struct{ s string }

func (e *testBrowserError) Error() string { return e.s }

func mcpSigninTestCipher(t *testing.T, dir string) *store.Cipher {
	t.Helper()
	cipher, err := store.EnsureCipher(filepath.Join(dir, "test.key"))
	if err != nil {
		t.Fatalf("test cipher: %v", err)
	}
	return cipher
}

func mcpSigninTestProducersStore(t *testing.T, dir string, cipher *store.Cipher) *MCPProducersStore {
	t.Helper()
	st, err := LoadMCPProducersStore(dir, cipher)
	if err != nil {
		t.Fatalf("load producers store: %v", err)
	}
	return st
}

func mcpSigninTestMachine(t *testing.T, dir string, cipher *store.Cipher, st *MCPProducersStore, browser MCPSigninBrowserOpener, as *mcpSigninTestAS) *MCPSigninOAuthMachine {
	t.Helper()
	m, err := NewMCPSigninOAuthMachine(MCPSigninOAuthDeps{
		Dir: dir, Cipher: cipher, Store: st, Browser: browser,
		HTTPClient:    as.srv.Client(),
		SignInTimeout: 3 * time.Second, HTTPTimeout: 2 * time.Second, ResultKept: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewMCPSigninOAuthMachine: %v", err)
	}
	if m == nil {
		t.Fatal("machine is nil with a browser opener")
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func mcpSigninTestConfig(as *mcpSigninTestAS) MCPTailServerConfig {
	return MCPTailServerConfig{
		Name: "Demo", Transport: "http", Enabled: true, URL: as.srv.URL + "/mcp",
		Args: []string{}, Env: []MCPTailKeyValue{}, EnvPassthrough: []string{}, Headers: []MCPTailKeyValue{},
	}
}

func mcpSigninWaitResult(t *testing.T, status func() (MCPTailSignInStatus, error)) MCPTailSignInStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := status()
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		if st.Result != nil {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never finished (last=%+v)", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mcpSigninAssertFileFreeOf(t *testing.T, path string, markers ...string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, marker := range markers {
		if strings.Contains(string(raw), marker) {
			t.Errorf("%s contains plaintext secret marker %q", filepath.Base(path), marker)
		}
	}
}

// Headline: full discovery→registration→browser→callback→exchange
// flow, tokens sealed at rest, producer list/sign-out projections.
func TestMCPSigninFullFlowAndSealedPersistence(t *testing.T) {
	dir := t.TempDir()
	cipher := mcpSigninTestCipher(t, dir)
	st := mcpSigninTestProducersStore(t, dir, cipher)
	as := newMCPSigninTestAS(t)
	browser := &mcpSigninTestBrowser{mode: "approve"}
	machine := mcpSigninTestMachine(t, dir, cipher, st, browser, as)
	ctx := context.Background()
	cfg := mcpSigninTestConfig(as)

	servers := NewMCPProducersServersProducer(st, nil, nil)
	rows, err := servers.SaveMCPTailServer(ctx, MCPTailCaller{}, cfg)
	if err != nil || len(rows) != 1 {
		t.Fatalf("save server: rows=%d err=%v", len(rows), err)
	}
	serverID := rows[0].ID
	signIns := NewMCPProducersSignInsProducer(st, machine, nil)
	if signIns == nil {
		t.Fatal("sign-ins producer nil with machine")
	}

	if err := signIns.StartMCPTailSignIn(ctx, MCPTailCaller{}, cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	st2 := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
		return signIns.MCPTailSignInStatus(ctx, MCPTailCaller{}, cfg.URL)
	})
	if st2.Result.Error != nil {
		t.Fatalf("flow result error: %s (status %+v)", *st2.Result.Error, st2)
	}
	if st2.TabID != nil {
		t.Errorf("finished status tabId = %v, want nil (tab closed)", *st2.TabID)
	}
	registered, tokenHits, _, _, pkceOK := as.counts()
	if registered != 1 || tokenHits != 1 || !pkceOK {
		t.Errorf("AS counts registered=%d token=%d pkceOK=%v, want 1/1/true", registered, tokenHits, pkceOK)
	}
	as.mu.Lock()
	authQ := as.lastAuth
	tokenForm := as.lastToken
	as.mu.Unlock()
	if authQ.Get("client_id") != mcpSigninTestDynClientID || authQ.Get("resource") != as.srv.URL+"/mcp" ||
		!strings.Contains(authQ.Get("scope"), "offline_access") {
		t.Errorf("authorize query off: %v", authQ)
	}
	if tokenForm.Get("client_secret") != mcpSigninTestDynSecret {
		t.Errorf("token form client_secret mismatch (dyn registration)")
	}
	if len(browser.openedURLs()) != 1 {
		t.Fatalf("browser opened %d times, want 1", len(browser.openedURLs()))
	}
	browser.mu.Lock()
	closed := append([]string(nil), browser.closed...)
	browser.mu.Unlock()
	if len(closed) != 1 || closed[0] != "tab-fake-1" {
		t.Errorf("tab closes = %v, want [tab-fake-1]", closed)
	}

	signedIn, err := machine.MCPProducersSignedIn(ctx, cfg)
	if err != nil || !signedIn {
		t.Fatalf("SignedIn = %v, %v", signedIn, err)
	}
	list, err := signIns.ListMCPTailSignIns(ctx, MCPTailCaller{})
	if err != nil || len(list) != 1 || list[0].MCPServerID != serverID || !list[0].SignedIn {
		t.Fatalf("ListMCPTailSignIns = %+v, %v", list, err)
	}

	// Sealed at rest: neither store file carries a marker plaintext.
	mcpSigninAssertFileFreeOf(t, filepath.Join(dir, MCPSigninStoreFileName),
		mcpSigninTestAccess1, mcpSigninTestRefresh, mcpSigninTestDynSecret)
	mcpSigninAssertFileFreeOf(t, filepath.Join(dir, MCPProducersFileName),
		mcpSigninTestAccess1, mcpSigninTestRefresh, mcpSigninTestDynSecret)

	// Reload: a fresh machine over the same dir+cipher is signed in.
	reloaded := mcpSigninTestMachine(t, dir, cipher, st, &mcpSigninTestBrowser{mode: "silent"}, as)
	if ok, _ := reloaded.MCPProducersSignedIn(ctx, cfg); !ok {
		t.Error("reloaded machine not signed in")
	}

	// Sign-out: tokens revoked + dropped, list reads signed-out.
	if _, err := signIns.SignOutMCPTailServer(ctx, MCPTailCaller{}, serverID); err != nil {
		t.Fatalf("sign-out: %v", err)
	}
	if ok, _ := machine.MCPProducersSignedIn(ctx, cfg); ok {
		t.Error("still signed in after sign-out")
	}
	if _, _, _, revokeHits, _ := as.counts(); revokeHits != 1 {
		t.Errorf("revoke hits = %d, want 1", revokeHits)
	}
	list, err = signIns.ListMCPTailSignIns(ctx, MCPTailCaller{})
	if err != nil || len(list) != 1 || list[0].SignedIn {
		t.Errorf("post-sign-out list = %+v, %v", list, err)
	}
}

func TestMCPSigninSignedOutStatusAndCancel(t *testing.T) {
	dir := t.TempDir()
	cipher := mcpSigninTestCipher(t, dir)
	st := mcpSigninTestProducersStore(t, dir, cipher)
	as := newMCPSigninTestAS(t)
	browser := &mcpSigninTestBrowser{mode: "silent"}
	machine := mcpSigninTestMachine(t, dir, cipher, st, browser, as)
	ctx := context.Background()
	cfg := mcpSigninTestConfig(as)

	// No flow: Bun's abandoned fallback, honestly signed-out.
	before, err := machine.MCPProducersSignInStatus(ctx, cfg.URL)
	if err != nil || before.TabID != nil || before.Result == nil || before.Result.Error == nil ||
		*before.Result.Error != mcpSigninAbandonedText {
		t.Fatalf("signed-out status = %+v, %v; want abandoned result", before, err)
	}
	if ok, _ := machine.MCPProducersSignedIn(ctx, cfg); ok {
		t.Fatal("signed in with no record")
	}
	if err := machine.CancelMCPProducersSignIn(ctx, cfg.URL); err != nil {
		t.Fatalf("cancel with no flow: %v", err)
	}

	// Pending: tab id reported, result nil; cancel finishes it.
	if err := machine.StartMCPProducersSignIn(ctx, cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		pending, err := machine.MCPProducersSignInStatus(ctx, cfg.URL)
		if err != nil {
			t.Fatalf("pending status: %v", err)
		}
		if pending.TabID != nil && *pending.TabID == "tab-silent-1" && pending.Result == nil {
			break
		}
		if pending.Result != nil {
			t.Fatalf("flow finished before cancel unexpectedly: %+v", pending)
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending tab never appeared: %+v", pending)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := machine.CancelMCPProducersSignIn(ctx, cfg.URL); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
		return machine.MCPProducersSignInStatus(ctx, cfg.URL)
	})
	if done.Result.Error == nil || *done.Result.Error != mcpSigninCancelledText {
		t.Fatalf("cancelled result = %+v, want cancelled text", done.Result)
	}
	if _, _, tokenHits, _, _ := as.counts(); tokenHits != 0 {
		t.Errorf("token hits = %d after cancel, want 0", tokenHits)
	}
}

func TestMCPSigninTimeoutRefusedWrongState(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		timeout time.Duration
		wantErr string
	}{
		{"timeout waiting on browser", "silent", 150 * time.Millisecond, mcpSigninTimedOutText},
		{"refused by sign-in page", "refuse", 3 * time.Second, mcpSigninRefusedText},
		{"wrong state never grants", "wrongstate", 300 * time.Millisecond, mcpSigninTimedOutText},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cipher := mcpSigninTestCipher(t, dir)
			st := mcpSigninTestProducersStore(t, dir, cipher)
			as := newMCPSigninTestAS(t)
			machine, err := NewMCPSigninOAuthMachine(MCPSigninOAuthDeps{
				Dir: dir, Cipher: cipher, Store: st,
				Browser: &mcpSigninTestBrowser{mode: tc.mode}, HTTPClient: as.srv.Client(),
				SignInTimeout: tc.timeout, HTTPTimeout: time.Second, ResultKept: 200 * time.Millisecond,
			})
			if err != nil || machine == nil {
				t.Fatalf("machine: %v nil=%v", err, machine == nil)
			}
			defer func() { _ = machine.Close() }()
			cfg := mcpSigninTestConfig(as)
			if err := machine.StartMCPProducersSignIn(context.Background(), cfg); err != nil {
				t.Fatalf("start: %v", err)
			}
			done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
				return machine.MCPProducersSignInStatus(context.Background(), cfg.URL)
			})
			if done.Result.Error == nil || *done.Result.Error != tc.wantErr {
				t.Fatalf("result error = %v, want %q", done.Result.Error, tc.wantErr)
			}
			if _, tokenHits, _, _, _ := as.counts(); tokenHits != 0 {
				t.Errorf("token hits = %d, want 0", tokenHits)
			}
		})
	}
}

func TestMCPSigninBrowserFailureAndMetadataUnreadable(t *testing.T) {
	t.Run("browser cannot open", func(t *testing.T) {
		dir := t.TempDir()
		cipher := mcpSigninTestCipher(t, dir)
		st := mcpSigninTestProducersStore(t, dir, cipher)
		as := newMCPSigninTestAS(t)
		machine := mcpSigninTestMachine(t, dir, cipher, st, &mcpSigninTestBrowser{mode: "fail"}, as)
		cfg := mcpSigninTestConfig(as)
		if err := machine.StartMCPProducersSignIn(context.Background(), cfg); err != nil {
			t.Fatalf("start: %v", err)
		}
		done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
			return machine.MCPProducersSignInStatus(context.Background(), cfg.URL)
		})
		if done.Result.Error == nil || *done.Result.Error != mcpSigninNoBrowserText {
			t.Fatalf("result = %+v, want no-browser text", done.Result)
		}
	})
	t.Run("discovery unreadable", func(t *testing.T) {
		dir := t.TempDir()
		cipher := mcpSigninTestCipher(t, dir)
		st := mcpSigninTestProducersStore(t, dir, cipher)
		as := newMCPSigninTestAS(t)
		as.mu.Lock()
		as.failDiscovery = true
		as.mu.Unlock()
		machine := mcpSigninTestMachine(t, dir, cipher, st, &mcpSigninTestBrowser{mode: "approve"}, as)
		cfg := mcpSigninTestConfig(as)
		if err := machine.StartMCPProducersSignIn(context.Background(), cfg); err != nil {
			t.Fatalf("start: %v", err)
		}
		done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
			return machine.MCPProducersSignInStatus(context.Background(), cfg.URL)
		})
		if done.Result.Error == nil || *done.Result.Error != mcpSigninMetadataText {
			t.Fatalf("result = %+v, want metadata text", done.Result)
		}
	})
}

func TestMCPSigninStartValidationHonest(t *testing.T) {
	dir := t.TempDir()
	cipher := mcpSigninTestCipher(t, dir)
	st := mcpSigninTestProducersStore(t, dir, cipher)
	as := newMCPSigninTestAS(t)
	machine := mcpSigninTestMachine(t, dir, cipher, st, &mcpSigninTestBrowser{mode: "approve"}, as)
	ctx := context.Background()

	stdio := MCPTailServerConfig{Name: "Tool", Transport: "stdio", Enabled: true, Command: "srv"}
	if err := machine.StartMCPProducersSignIn(ctx, stdio); err == nil ||
		!strings.Contains(err.Error(), mcpSigninURLServerText) {
		t.Errorf("stdio start err = %v, want URL-server text", err)
	}
	remote := MCPTailServerConfig{Name: "Web", Transport: "http", Enabled: true, URL: "http://example.com/mcp"}
	if err := machine.StartMCPProducersSignIn(ctx, remote); err == nil ||
		!strings.Contains(err.Error(), "only over https") {
		t.Errorf("http start err = %v, want https-only guidance", err)
	}
}

// Saved sign-in app (producers store) supplies the client; dynamic
// registration must NOT run, and the secret reaches the token
// endpoint yet never touches either file in plaintext.
func TestMCPSigninSavedAppSkipsRegistration(t *testing.T) {
	dir := t.TempDir()
	cipher := mcpSigninTestCipher(t, dir)
	st := mcpSigninTestProducersStore(t, dir, cipher)
	as := newMCPSigninTestAS(t)
	browser := &mcpSigninTestBrowser{mode: "approve"}
	machine := mcpSigninTestMachine(t, dir, cipher, st, browser, as)
	ctx := context.Background()
	cfg := mcpSigninTestConfig(as)

	servers := NewMCPProducersServersProducer(st, nil, nil)
	rows, err := servers.SaveMCPTailServer(ctx, MCPTailCaller{}, cfg)
	if err != nil || len(rows) != 1 {
		t.Fatalf("save: %v", err)
	}
	signIns := NewMCPProducersSignInsProducer(st, machine, nil)
	secret := mcpSigninTestSavedSecret
	state, err := signIns.SaveMCPTailSignInApp(ctx, MCPTailCaller{}, MCPTailSaveSignInApp{
		MCPServerID: rows[0].ID, ClientID: mcpSigninTestSavedClient, ClientSecret: &secret, Scope: "read",
	})
	if err != nil || state.App == nil || !state.App.SecretSaved || state.App.ClientID != mcpSigninTestSavedClient {
		t.Fatalf("save app: state=%+v err=%v", state, err)
	}

	if err := signIns.StartMCPTailSignIn(ctx, MCPTailCaller{}, cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
		return signIns.MCPTailSignInStatus(ctx, MCPTailCaller{}, cfg.URL)
	})
	if done.Result.Error != nil {
		t.Fatalf("flow error: %s", *done.Result.Error)
	}
	registered, _, _, _, _ := as.counts()
	if registered != 0 {
		t.Errorf("dynamic registrations = %d with saved app, want 0", registered)
	}
	as.mu.Lock()
	form := as.lastToken
	as.mu.Unlock()
	if form.Get("client_id") != mcpSigninTestSavedClient || form.Get("client_secret") != mcpSigninTestSavedSecret {
		t.Errorf("token form client = %q secret-ok=%v, want saved app", form.Get("client_id"), form.Get("client_secret") == mcpSigninTestSavedSecret)
	}
	mcpSigninAssertFileFreeOf(t, filepath.Join(dir, MCPProducersFileName), mcpSigninTestSavedSecret, mcpSigninTestAccess1)
	mcpSigninAssertFileFreeOf(t, filepath.Join(dir, MCPSigninStoreFileName), mcpSigninTestSavedSecret, mcpSigninTestAccess1)
}

// Expired access token + refresh token: SignedIn stays true (Bun
// parity) and Start refreshes instead of opening the browser.
func TestMCPSigninRefreshAfterExpiry(t *testing.T) {
	dir := t.TempDir()
	cipher := mcpSigninTestCipher(t, dir)
	st := mcpSigninTestProducersStore(t, dir, cipher)
	as := newMCPSigninTestAS(t)
	browser := &mcpSigninTestBrowser{mode: "approve"}
	machine := mcpSigninTestMachine(t, dir, cipher, st, browser, as)
	ctx := context.Background()
	cfg := mcpSigninTestConfig(as)
	key := mcpProducersSignInKey(cfg.URL)

	seed := mcpSigninRecord{
		ClientID: mcpSigninTestDynClientID, ClientSecret: mcpSigninTestDynSecret,
		AccessToken: "stale-access", RefreshToken: mcpSigninTestRefresh,
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
		Discovery: &mcpSigninDiscovery{
			AuthorizationServerURL: as.srv.URL, AuthorizationEndpoint: as.srv.URL + "/authorize",
			TokenEndpoint: as.srv.URL + "/token", TokenAuthMethods: []string{"client_secret_post"},
		},
	}
	if err := machine.tokens.put(key, seed); err != nil {
		t.Fatalf("seed record: %v", err)
	}
	if ok, _ := machine.MCPProducersSignedIn(ctx, cfg); !ok {
		t.Fatal("SignedIn false with refresh token present")
	}
	if err := machine.StartMCPProducersSignIn(ctx, cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := mcpSigninWaitResult(t, func() (MCPTailSignInStatus, error) {
		return machine.MCPProducersSignInStatus(ctx, cfg.URL)
	})
	if done.Result.Error != nil {
		t.Fatalf("refresh-start result error: %s", *done.Result.Error)
	}
	if _, _, refreshHits, _, _ := as.counts(); refreshHits != 1 {
		t.Errorf("refresh hits = %d, want 1", refreshHits)
	}
	if len(browser.openedURLs()) != 0 {
		t.Errorf("browser opened %d times on refresh path, want 0", len(browser.openedURLs()))
	}
	rec, _ := machine.tokens.get(key)
	if rec.AccessToken != mcpSigninTestAccess2 {
		t.Errorf("access token after refresh = %q, want %q", rec.AccessToken, mcpSigninTestAccess2)
	}
}

// Attach: sign-in capabilities announce only with a browser
// opener behind the machine; routes then serve real projections.
func TestMCPSigninAttachAnnouncesOnlyWithBrowser(t *testing.T) {
	t.Run("with browser opener", func(t *testing.T) {
		dir := t.TempDir()
		as := newMCPSigninTestAS(t)
		router := NewRouter(newFakeStore(), "test")
		router.WithMCPAdmin(MCPAdminDeps{})
		announced, err := router.WithMCPSigninOAuth(MCPSigninOAuthAttachDeps{
			UserData: dir, Browser: &mcpSigninTestBrowser{mode: "approve"},
			HTTPClient: as.srv.Client(),
		})
		if err != nil {
			t.Fatalf("WithMCPSigninOAuth: %v", err)
		}
		for _, name := range []string{MCPServersCapability, MCPAccessCapability, MCPSignInCapability, MCPSignInAppCapability} {
			found := false
			for _, got := range announced {
				if got == name {
					found = true
				}
			}
			if !found {
				t.Errorf("%s not in newly announced %v", name, announced)
			}
			if !hostCapabilityAnnounced(router, name) {
				t.Errorf("%s not announced on router", name)
			}
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		peer := PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Role: "admin",
			Capabilities: []string{MCPSignInCapability, MCPSignInAppCapability}}
		res := router.DispatchPeer(context.Background(), "POST", MCPTailSignInsRoute, peer, json.RawMessage(`{}`))
		if res.Status != http.StatusOK {
			t.Fatalf("sign-ins list status = %d (%v)", res.Status, res.Body)
		}
		// Signed-out honesty over the wire: empty list, no error.
		raw, _ := json.Marshal(res.Body)
		if string(raw) != "[]" {
			t.Errorf("sign-ins list body = %s, want []", raw)
		}
	})
	t.Run("without browser opener stays gated", func(t *testing.T) {
		dir := t.TempDir()
		router := NewRouter(newFakeStore(), "test")
		router.WithMCPAdmin(MCPAdminDeps{})
		announced, err := router.WithMCPSigninOAuth(MCPSigninOAuthAttachDeps{UserData: dir})
		if err != nil {
			t.Fatalf("WithMCPSigninOAuth: %v", err)
		}
		for _, name := range []string{MCPSignInCapability, MCPSignInAppCapability} {
			if hostCapabilityAnnounced(router, name) {
				t.Errorf("%s announced without browser opener (%v)", name, announced)
			}
		}
		for _, name := range []string{MCPServersCapability, MCPAccessCapability} {
			if !hostCapabilityAnnounced(router, name) {
				t.Errorf("%s should announce on the producers store (%v)", name, announced)
			}
		}
	})
}

func TestMCPSigninExecOpenerValidation(t *testing.T) {
	ctx := context.Background()
	empty := &MCPSigninExecBrowserOpener{}
	if _, err := empty.OpenMCPSigninBrowser(ctx, "https://example.com/auth"); err == nil {
		t.Error("empty opener command accepted a URL")
	}
	if _, err := NewMCPSigninExecBrowserOpener().OpenMCPSigninBrowser(ctx, "javascript:alert(1)"); err == nil ||
		!strings.Contains(err.Error(), "refuses non-web URL") {
		t.Errorf("javascript URL err = %v, want refusal before exec", err)
	}
	android := NewMCPSigninAndroidIntentBrowserOpener()
	if android.Command != "am" || len(android.ArgsPrefix) != 4 {
		t.Errorf("android opener = %+v, want am start VIEW -d", android)
	}
}

func TestMCPSigninNilBrowserBuildsNilMachine(t *testing.T) {
	m, err := NewMCPSigninOAuthMachine(MCPSigninOAuthDeps{Dir: t.TempDir(), Cipher: mcpSigninTestCipher(t, t.TempDir())})
	if err != nil || m != nil {
		t.Fatalf("machine = %v, err = %v; want nil,nil (no fabricated producer)", m, err)
	}
	if m.OAuth() != nil {
		t.Fatal("nil machine OAuth() must be a true nil interface")
	}
}
