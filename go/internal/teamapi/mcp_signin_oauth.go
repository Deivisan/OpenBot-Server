// MCP sign-in (lane mcp_signin): the OAuth state machine behind
// the MCPProducersOAuth seam (mcp_producers_attach.go) that the
// mcp_producers lane left unimplemented, keeping mcp-sign-in-v1
// and mcp-sign-in-app-v1 gated. This file implements that seam
// for real: discovery, client resolution, PKCE browser flow over
// a loopback callback, code exchange, refresh and revocation —
// with every external effect behind an injectable seam (browser
// opener, HTTP client, launcher probe) so tests run hermetically
// against httptest authorization servers and a fake browser.
//
// Fork evidence at the pin (5221b9a, read-only):
//
//   - HostSignInPages (src/main/host-sign-in-pages.ts): one
//     in-flight run per resource key (a new start interrupts the
//     previous), status = {tabId, result} with result kept 60s
//     after finish (tab closed at finish), and status for an
//     unknown/expired key falls back to
//     {tabId:null, result:{toolCount:0,error:mcpSignInAbandoned}}.
//   - McpOAuth (src/backend/mcp-oauth-provider.ts): resource key
//     mcpOAuthAccountKey (normalizeResource + #account- fragment),
//     discovery via protected-resource + authorization-server
//     metadata, dynamic registration when no saved app/client,
//     PKCE + state per attempt, 5-minute sign-in timeout
//     (MCP_SIGN_IN_TIMEOUT_MS) and 10s token-endpoint timeout
//     (MCP_TOKEN_TIMEOUT_MS), signedIn = tokens present and
//     (refresh_token or not expiring), sign-out revokes and drops
//     tokens but keeps the app/client record.
//   - McpOAuthRedirectServer: loopback listener accepting the
//     callback on /mcp-auth and /callback; ?error= refuses,
//     missing code/state is not a sign-in, unknown state is not
//     waiting. Bun pins port 28417; this machine defaults to an
//     ephemeral per-flow port (dynamic registration registers
//     that exact URI) and supports a fixed RedirectBase for
//     saved-app flows whose client was registered by the user
//     with the redirect URL the sign-in-app state advertises.
//   - Error texts are the EN i18n strings (error.backend.mcpSignIn*)
//     the app already renders; secrets (codes, verifiers, tokens,
//     client secrets) are never logged or echoed in results.
//
// Deliberate divergences from the Electron/Bun flow, documented:
//
//   - No deep-link relay (openbot.run/oauth/mcp-callback) and no
//     built-in MCP client registry: a headless host has no second
//     browser to relay through. Saved-app and dynamic-registration
//     clients only.
//   - Discovery tries the RFC 9728 inserted well-known path and
//     the authorization-server metadata at the PRM issuers (or
//     the resource itself); exotic multi-issuer fallback chains
//     of the SDK are reduced to first-metadata-wins.
//   - The post-sign-in probe (tool count) runs only when the
//     coordinator injects the launcher seam; without it a
//     successful exchange reports {toolCount:0,error:nil} — the
//     sign-in itself is real (tokens stored), only the count is
//     unclaimed. internal/mcp is NOT used as a probe: it is the
//     token-bearing agent bridge, not a user-server client.
package teamapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	gosync "sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Bun-parity texts (packages/i18n en, error.backend.mcpSignIn*).
const (
	mcpSigninAbandonedText               = "The sign-in was abandoned."
	mcpSigninCancelledText               = "The sign-in was cancelled."
	mcpSigninTimedOutText                = "The sign-in was not finished in the browser."
	mcpSigninRefusedText                 = "The sign-in page refused access. Sign in again."
	mcpSigninResponseTimeoutText         = "The sign-in response did not arrive in time."
	mcpSigninMetadataText                = "OpenBot could not read the sign-in information of this server. Check the server address and try again."
	mcpSigninAnswerText                  = "The sign-in server sent an answer that OpenBot cannot read. If the service gives you an API key or a token, add it to the settings of this server, then test the connection again."
	mcpSigninNoBrowserText               = "This MCP sign-in cannot open a browser."
	mcpSigninNotWebPageText              = "The sign-in address is not a web page."
	mcpSigninAppSecretMissingText        = "The sign-in server needs a client secret. Enter the client secret in the sign-in app of this server, then sign in again."
	mcpSigninNotAcceptedText             = "The server did not accept that sign-in."
	mcpSigninClientRefusedText           = "The sign-in server did not accept OpenBot when it completed the sign-in. Sign in again: OpenBot registers with the server again."
	mcpSigninAppRefusedText              = "The sign-in server did not accept the sign-in app of this server. Check the client ID and the client secret of the sign-in app, then sign in again."
	mcpSigninRegistrationRefusedText     = "The sign-in server does not accept OpenBot as an app yet. Your account is not the cause. Use another way to connect, such as a local MCP server."
	mcpSigninRegistrationUnavailableText = "The sign-in server cannot register OpenBot as an app. Your account is not the cause. To connect, save this server in Marketplace, Apps, then add a sign-in app to it."
	mcpSigninNeedsHttpsFormat            = "This server asks for a sign-in, and OpenBot signs in only over https. Change the URL to %s."
	// Lane text (modeled on the producers' app text; no Bun
	// equivalent reaches the wire for a stdio start).
	mcpSigninURLServerText = "Save this MCP server as a URL server before you sign in."
)

// Defaults from the fork: MCP_SIGN_IN_TIMEOUT_MS (ipc-mcp-servers)
// and MCP_TOKEN_TIMEOUT_MS (mcp-oauth-provider).
const (
	mcpSigninDefaultTimeout  = 5 * time.Minute
	mcpSigninHTTPTimeout     = 10 * time.Second
	mcpSigninRevokeTimeout   = 5 * time.Second
	mcpSigninResultKept      = 60 * time.Second
	mcpSigninRefreshMargin   = 60 * time.Second
	mcpSigninResultErrorMax  = 2000
	mcpSigninCallbackMaxBody = 64 * 1024
)

// ---------------------------------------------------------------------
// Injectable seams
// ---------------------------------------------------------------------

// MCPSigninBrowserOpener opens the authorization URL in a browser
// (Bun BrowserHost.openPrivate). It returns an opaque tab id the
// status projection reports while the flow is pending ("" when
// the opener has no tab concept). Implementations receive the
// fully-built authorize URL; they must not log it (it carries
// state + PKCE challenge, not secrets, but hygiene is cheap).
type MCPSigninBrowserOpener interface {
	OpenMCPSigninBrowser(ctx context.Context, url string) (tabID string, err error)
}

// MCPSigninTabCloser is the optional half of the browser seam
// (Bun BrowserHost.close): when the opener also implements it,
// the machine closes the tab at finish/cancel like HostSignInPages.
type MCPSigninTabCloser interface {
	CloseMCPSigninTab(ctx context.Context, tabID string) error
}

// MCPSigninOAuthDeps is everything NewMCPSigninOAuthMachine needs.
// Browser is required — without a browser opener no producer is
// fabricated and the constructor returns a nil machine (the
// attach then leaves the sign-in capabilities gated). HTTPClient
// nil means http.DefaultClient. Launcher is the optional
// post-sign-in probe (same seam the test route uses). Store, when
// set, supplies saved sign-in apps (client id/secret/scope) and
// the cipher when Cipher is nil.
type MCPSigninOAuthDeps struct {
	Dir        string // userData for the sealed token file; "" = memory-only
	Cipher     *store.Cipher
	Store      *MCPProducersStore
	Browser    MCPSigninBrowserOpener
	HTTPClient *http.Client
	Launcher   MCPProducersLauncher

	// RedirectBase pins the loopback callback origin for
	// saved-app flows, e.g. "http://127.0.0.1:28417" (Bun's
	// port). "" = ephemeral per-flow listener (dynamic
	// registration registers the exact ephemeral URI).
	RedirectBase  string
	SignInTimeout time.Duration
	HTTPTimeout   time.Duration
	ResultKept    time.Duration
	ClientName    string
	Now           func() time.Time
}

// ---------------------------------------------------------------------
// Machine
// ---------------------------------------------------------------------

// MCPSigninOAuthMachine is the real MCPProducersOAuth: a per-key
// state machine (pending → finished, result kept briefly →
// forgotten) driving discovery/registration/PKCE over the
// injected seams, with tokens persisted only in the sealed store.
type MCPSigninOAuthMachine struct {
	browser    MCPSigninBrowserOpener
	httpClient *http.Client
	launcher   MCPProducersLauncher
	store      *MCPProducersStore
	tokens     *mcpSigninTokenStore

	redirectBase  string
	signInTimeout time.Duration
	httpTimeout   time.Duration
	resultKept    time.Duration
	clientName    string
	now           func() time.Time

	mu            gosync.Mutex
	flows         map[string]*mcpSigninFlow // by resource key
	byState       map[string]*mcpSigninFlow // fixed-base routing
	fixedListener net.Listener
	fixedServer   *http.Server
}

var _ MCPProducersOAuth = (*MCPSigninOAuthMachine)(nil)

// NewMCPSigninOAuthMachine builds the machine, or returns a nil
// machine (nil error) when Browser is nil: no browser host means
// no sign-in producer exists to wire. A token-store load failure
// (corrupt envelope, cipher missing for a persistent dir) is an
// error so the coordinator attaches gated instead of announcing
// sign-in over a broken store.
func NewMCPSigninOAuthMachine(deps MCPSigninOAuthDeps) (*MCPSigninOAuthMachine, error) {
	if deps.Browser == nil {
		return nil, nil
	}
	cipher := deps.Cipher
	if cipher == nil && deps.Store != nil {
		cipher = deps.Store.cipher
	}
	tokens, err := loadMCPSigninTokenStore(deps.Dir, cipher)
	if err != nil {
		return nil, err
	}
	base := deps.RedirectBase
	if base != "" {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Scheme != "http" || !isLoopbackHost(parsed.Hostname()) ||
			parsed.Port() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("mcp_signin: redirect base %q must be http://127.0.0.1:<port> with no path surprises", base)
		}
		base = "http://" + parsed.Host
	}
	client := deps.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	name := deps.ClientName
	if name == "" {
		name = "OpenBot"
	}
	signInTimeout := deps.SignInTimeout
	if signInTimeout <= 0 {
		signInTimeout = mcpSigninDefaultTimeout
	}
	httpTimeout := deps.HTTPTimeout
	if httpTimeout <= 0 {
		httpTimeout = mcpSigninHTTPTimeout
	}
	kept := deps.ResultKept
	if kept <= 0 {
		kept = mcpSigninResultKept
	}
	return &MCPSigninOAuthMachine{
		browser: deps.Browser, httpClient: client, launcher: deps.Launcher,
		store: deps.Store, tokens: tokens,
		redirectBase: base, signInTimeout: signInTimeout, httpTimeout: httpTimeout,
		resultKept: kept, clientName: name, now: now,
		flows: map[string]*mcpSigninFlow{}, byState: map[string]*mcpSigninFlow{},
	}, nil
}

// OAuth returns the seam value for MCPTailDeps, converting a nil
// machine to a true nil interface (the typed-nil trap the wire
// lane documents). Callers wiring by hand should use this.
func (m *MCPSigninOAuthMachine) OAuth() MCPProducersOAuth {
	if m == nil {
		return nil
	}
	return m
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// mcpSigninFlow is one sign-in attempt for one resource key.
type mcpSigninFlow struct {
	key         string
	state       string
	verifier    string
	redirectURI string

	mu        gosync.Mutex
	tabID     string
	result    *MCPTailTestResult
	finished  bool
	cancelled bool

	grantCh  chan mcpSigninGrant
	cancelFn context.CancelFunc
	listener net.Listener // ephemeral mode only
	server   *http.Server // ephemeral mode only
}

type mcpSigninGrant struct {
	code    string
	refused bool
}

func (f *mcpSigninFlow) finish(result MCPTailTestResult) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished {
		return false
	}
	f.finished = true
	r := result
	f.result = &r
	return true
}

func (f *mcpSigninFlow) status() (tabID string, result *MCPTailTestResult, finished bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.result != nil {
		r := *f.result
		return "", &r, true
	}
	return f.tabID, nil, false
}

func (f *mcpSigninFlow) setTab(tabID string) {
	f.mu.Lock()
	f.tabID = tabID
	f.mu.Unlock()
}

// deliver posts the callback outcome without blocking the
// loopback handler (first delivery wins, duplicates dropped).
func (f *mcpSigninFlow) deliver(g mcpSigninGrant) {
	select {
	case f.grantCh <- g:
	default:
	}
}

// ---------------------------------------------------------------------
// Seam: Start / Status / Cancel
// ---------------------------------------------------------------------

// StartMCPProducersSignIn begins (or interrupts and restarts) the
// browser flow for config. It returns after the flow is launched
// in the background — discovery/browser/token errors surface via
// Status as the result error, exactly like Bun's forked fiber.
// The request ctx is detached (WithoutCancel): the route answers
// immediately and the flow must outlive it, bounded by the
// sign-in timeout instead.
func (m *MCPSigninOAuthMachine) StartMCPProducersSignIn(ctx context.Context, config MCPTailServerConfig) error {
	if m == nil {
		return errUnsupported(mcpProducersNoSignInText)
	}
	if config.Transport != "http" {
		return errInvalid(mcpSigninURLServerText)
	}
	resource := mcpProducersNormalizeResource(config.URL)
	if resource == "" {
		return errInvalid(fmt.Sprintf(mcpSigninNeedsHttpsFormat, httpsVariant(config.URL)))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := mcpProducersSignInKey(config.URL)

	// Already signed in with a usable token: finish immediately
	// with the probe result, no browser (Bun begin() == false).
	if access, ok := m.validAccessToken(ctx, key); ok {
		result := m.probeResult(ctx, config, access)
		m.mu.Lock()
		m.interruptLocked(key)
		f := &mcpSigninFlow{key: key, result: &result, finished: true, grantCh: make(chan mcpSigninGrant, 1)}
		m.flows[key] = f
		m.mu.Unlock()
		m.scheduleForget(key, f)
		return nil
	}

	flowCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.signInTimeout)
	state, err := mcpSigninRandomToken()
	if err != nil {
		cancel()
		return fmt.Errorf("mcp_signin: state: %w", err)
	}
	verifier, err := mcpSigninRandomToken()
	if err != nil {
		cancel()
		return fmt.Errorf("mcp_signin: verifier: %w", err)
	}
	f := &mcpSigninFlow{
		key: key, state: state, verifier: verifier,
		grantCh: make(chan mcpSigninGrant, 1), cancelFn: cancel,
	}
	m.mu.Lock()
	m.interruptLocked(key)
	m.flows[key] = f
	if m.redirectBase != "" {
		m.byState[state] = f
		f.redirectURI = m.redirectBase + "/mcp-auth"
	}
	m.mu.Unlock()

	go m.runFlow(flowCtx, f, config, key, resource)
	return nil
}

// interruptLocked cancels and removes any current flow for key.
// Caller holds m.mu.
func (m *MCPSigninOAuthMachine) interruptLocked(key string) {
	old := m.flows[key]
	if old == nil {
		return
	}
	delete(m.flows, key)
	if old.state != "" {
		delete(m.byState, old.state)
	}
	old.mu.Lock()
	old.cancelled = true
	cancelFn := old.cancelFn
	old.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	m.closeFlowServerLocked(old)
}

func (m *MCPSigninOAuthMachine) closeFlowServerLocked(f *mcpSigninFlow) {
	if f.server != nil {
		_ = f.server.Close()
		f.server = nil
	}
	if f.listener != nil {
		_ = f.listener.Close()
		f.listener = nil
	}
}

// MCPProducersSignInStatus polls the flow for url (Bun
// McpHostSignIns.status): pending → tab id + nil result;
// finished → result; unknown/expired → the abandoned generic.
func (m *MCPSigninOAuthMachine) MCPProducersSignInStatus(_ context.Context, rawURL string) (MCPTailSignInStatus, error) {
	if m == nil {
		text := mcpSigninAbandonedText
		return MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 0, Error: &text}}, nil
	}
	key := mcpProducersSignInKey(rawURL)
	m.mu.Lock()
	f := m.flows[key]
	m.mu.Unlock()
	if f == nil {
		text := mcpSigninAbandonedText
		return MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 0, Error: &text}}, nil
	}
	tabID, result, _ := f.status()
	status := MCPTailSignInStatus{Result: result}
	if result == nil && tabID != "" {
		tab := tabID
		status.TabID = &tab
	}
	return status, nil
}

// CancelMCPProducersSignIn cancels the pending flow for url
// (idempotent; an unknown key is a no-op success like Bun's
// cancel path). The cancelled result stays pollable until the
// kept-window expires.
func (m *MCPSigninOAuthMachine) CancelMCPProducersSignIn(_ context.Context, rawURL string) error {
	if m == nil {
		return nil
	}
	key := mcpProducersSignInKey(rawURL)
	m.mu.Lock()
	f := m.flows[key]
	m.mu.Unlock()
	if f == nil {
		return nil
	}
	f.mu.Lock()
	f.cancelled = true
	cancelFn := f.cancelFn
	f.mu.Unlock()
	if cancelFn != nil {
		cancelFn() // runFlow observes ctx.Done and finishes cancelled
	}
	return nil
}

// Close cancels every in-flight flow and closes the fixed-base
// listener. Coordinator lifecycle hook; flows are timeout-bound
// even without it.
func (m *MCPSigninOAuthMachine) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, f := range m.flows {
		f.mu.Lock()
		f.cancelled = true
		c := f.cancelFn
		f.mu.Unlock()
		if c != nil {
			c()
		}
		m.closeFlowServerLocked(f)
		delete(m.flows, key)
	}
	m.byState = map[string]*mcpSigninFlow{}
	if m.fixedServer != nil {
		err := m.fixedServer.Close()
		m.fixedServer = nil
		m.fixedListener = nil
		return err
	}
	return nil
}

// ---------------------------------------------------------------------
// Flow runner
// ---------------------------------------------------------------------

func (m *MCPSigninOAuthMachine) runFlow(ctx context.Context, f *mcpSigninFlow, config MCPTailServerConfig, key, resource string) {
	result := m.executeFlow(ctx, f, config, key, resource)
	f.mu.Lock()
	wasCancelled := f.cancelled
	f.mu.Unlock()
	if ctx.Err() == context.DeadlineExceeded && !wasCancelled {
		result = MCPTailTestResult{ToolCount: 0, Error: mcpSigninStrPtr(mcpSigninTimedOutText)}
	} else if wasCancelled {
		result = MCPTailTestResult{ToolCount: 0, Error: mcpSigninStrPtr(mcpSigninCancelledText)}
	}
	m.completeFlow(f, result)
}

func (m *MCPSigninOAuthMachine) executeFlow(ctx context.Context, f *mcpSigninFlow, config MCPTailServerConfig, key, resource string) MCPTailTestResult {
	fail := func(text string) MCPTailTestResult {
		return MCPTailTestResult{ToolCount: 0, Error: mcpSigninStrPtr(truncateUTF16(text, mcpSigninResultErrorMax))}
	}

	// Loopback callback endpoint for this flow.
	if f.redirectURI == "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return fail(mcpSigninNoBrowserText)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.handleCallback(w, r, f)
		}), ReadHeaderTimeout: 10 * time.Second}
		f.mu.Lock()
		f.listener, f.server = ln, srv
		f.mu.Unlock()
		go func() { _ = srv.Serve(ln) }()
		f.mu.Lock()
		f.redirectURI = "http://" + ln.Addr().String() + "/callback"
		f.mu.Unlock()
	} else if err := m.ensureFixedListener(); err != nil {
		return fail(mcpSigninNoBrowserText)
	}

	rec, _ := m.tokens.get(key)

	// Discovery (cached endpoints first, like Bun's stored
	// discovery state; metadata is re-read only when absent).
	disc := rec.Discovery
	if disc == nil || disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		found, err := m.discover(ctx, resource)
		if err != nil {
			return fail(mcpSigninMetadataText)
		}
		disc = found
		rec.Discovery = disc
		if err := m.tokens.put(key, rec); err != nil {
			return fail(mcpSigninMetadataText)
		}
	}

	// Client resolution: saved app > stored dynamic client >
	// fresh dynamic registration.
	clientID, clientSecret, scope, fromApp, ferr := m.resolveClient(ctx, f, key, disc, &rec)
	if ferr != "" {
		return fail(ferr)
	}
	if !isWebPageURL(disc.AuthorizationEndpoint) {
		return fail(mcpSigninNotWebPageText)
	}

	authURL := buildAuthorizeURL(disc.AuthorizationEndpoint, authorizeParams{
		ClientID: clientID, RedirectURI: f.redirectURI, State: f.state,
		Verifier: f.verifier, Scope: scope, Resource: resource,
	})
	tabID, err := m.browser.OpenMCPSigninBrowser(ctx, authURL)
	if err != nil {
		return fail(mcpSigninNoBrowserText)
	}
	f.setTab(tabID)

	var grant mcpSigninGrant
	select {
	case grant = <-f.grantCh:
	case <-ctx.Done():
		return fail(mcpSigninTimedOutText) // runFlow maps cancel/timeout precisely
	}
	if grant.refused {
		return fail(mcpSigninRefusedText)
	}

	toks, exchangeErrText := m.exchangeCode(ctx, disc, clientID, clientSecret, fromApp, f, resource, grant.code)
	if exchangeErrText != "" {
		return fail(exchangeErrText)
	}
	rec.AccessToken = toks.AccessToken
	rec.TokenType = toks.TokenType
	rec.RefreshToken = toks.RefreshToken
	rec.Scope = toks.Scope
	rec.ObtainedAt = m.now().Unix()
	if toks.ExpiresIn > 0 {
		rec.ExpiresAt = m.now().Add(time.Duration(toks.ExpiresIn) * time.Second).Unix()
	} else {
		rec.ExpiresAt = 0
	}
	if err := m.tokens.put(key, rec); err != nil {
		return fail(mcpSigninAnswerText)
	}
	return m.probeResult(ctx, config, toks.AccessToken)
}

// completeFlow records the terminal result (first finish wins),
// closes the tab/server, and schedules the kept-window cleanup.
func (m *MCPSigninOAuthMachine) completeFlow(f *mcpSigninFlow, result MCPTailTestResult) {
	if !f.finish(result) {
		return
	}
	f.mu.Lock()
	tabID := f.tabID
	f.tabID = ""
	f.verifier = ""
	cancelFn := f.cancelFn
	f.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if tabID != "" {
		if closer, ok := m.browser.(MCPSigninTabCloser); ok {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), m.httpTimeout)
			_ = closer.CloseMCPSigninTab(ctx, tabID)
			cancel()
		}
	}
	m.mu.Lock()
	m.closeFlowServerLocked(f)
	m.mu.Unlock()
	m.scheduleForget(f.key, f)
}

func (m *MCPSigninOAuthMachine) scheduleForget(key string, f *mcpSigninFlow) {
	time.AfterFunc(m.resultKept, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.flows[key] == f {
			delete(m.flows, key)
		}
		if f.state != "" && m.byState[f.state] == f {
			delete(m.byState, f.state)
		}
	})
}

// ensureFixedListener starts the shared fixed-base callback
// server on first use.
func (m *MCPSigninOAuthMachine) ensureFixedListener() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fixedListener != nil {
		return nil
	}
	u, err := url.Parse(m.redirectBase)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", u.Host)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleCallback(w, r, nil)
	}), ReadHeaderTimeout: 10 * time.Second}
	m.fixedListener, m.fixedServer = ln, srv
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// handleCallback is the loopback redirect endpoint (Bun
// mcp-oauth-redirect-server): /callback and /mcp-auth only;
// ?error= refuses; code+state must match a waiting flow —
// constant-time state compare so a stray local page cannot
// inject a grant into another flow.
func (m *MCPSigninOAuthMachine) handleCallback(w http.ResponseWriter, r *http.Request, bound *mcpSigninFlow) {
	if r.URL.Path != "/callback" && r.URL.Path != "/mcp-auth" {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	f := bound
	if f == nil {
		m.mu.Lock()
		f = m.byState[state]
		m.mu.Unlock()
	}
	if f == nil || !mcpSigninStateEqual(state, f.state) {
		http.Error(w, "The sign-in is not waiting.", http.StatusBadRequest)
		return
	}
	if q.Get("error") != "" {
		f.deliver(mcpSigninGrant{refused: true})
		http.Error(w, "The sign-in page refused access.", http.StatusBadRequest)
		return
	}
	code := q.Get("code")
	if code == "" || state == "" {
		http.Error(w, "This is not a sign-in redirect.", http.StatusBadRequest)
		return
	}
	f.deliver(mcpSigninGrant{code: code})
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "Signed in. You can close this tab.\n")
}

func mcpSigninStateEqual(got, want string) bool {
	gh := sha256.Sum256([]byte(got))
	wh := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gh[:], wh[:]) == 1
}

// ---------------------------------------------------------------------
// Seam: SignedIn / SignOut / RedirectURL
// ---------------------------------------------------------------------

// MCPProducersSignedIn reports whether a usable token record
// exists for config's resource (Bun signedIn(): tokens present
// and (refresh_token or not expired)). Pure local read — the
// list route must stay network-free; refresh happens on the
// probe/start paths via validAccessToken.
func (m *MCPSigninOAuthMachine) MCPProducersSignedIn(_ context.Context, config MCPTailServerConfig) (bool, error) {
	if m == nil {
		return false, nil
	}
	rec, ok := m.tokens.get(mcpProducersSignInKey(config.URL))
	if !ok || rec.AccessToken == "" {
		return false, nil
	}
	if rec.RefreshToken != "" {
		return true, nil
	}
	if rec.ExpiresAt == 0 {
		return true, nil
	}
	return m.now().Unix() < rec.ExpiresAt, nil
}

// SignOutMCPSigninServer drops the tokens for config's resource
// (best-effort revocation first, like Bun), keeping the saved
// app/client/discovery record. Idempotent.
func (m *MCPSigninOAuthMachine) SignOutMCPProducersServer(ctx context.Context, config MCPTailServerConfig) error {
	if m == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := mcpProducersSignInKey(config.URL)
	// Cancel any in-flight flow for this resource.
	m.mu.Lock()
	f := m.flows[key]
	m.mu.Unlock()
	if f != nil {
		m.CancelMCPProducersSignIn(ctx, config.URL)
	}
	rec, ok := m.tokens.get(key)
	if !ok {
		return nil
	}
	if rec.Discovery != nil && rec.Discovery.RevocationEndpoint != "" && rec.AccessToken != "" {
		m.revokeBestEffort(key, rec)
	}
	rec.clearTokens()
	return m.tokens.put(key, rec)
}

// MCPProducersSignInRedirectURL returns the fixed redirect the
// sign-in app must register (Bun signInAppRedirectUrl), or nil
// in ephemeral mode where no stable redirect exists to publish.
// Pure lookup, no IO (called under the producers store lock).
func (m *MCPSigninOAuthMachine) MCPProducersSignInRedirectURL(config MCPTailServerConfig) *string {
	if m == nil || config.Transport != "http" || m.redirectBase == "" {
		return nil
	}
	u := m.redirectBase + "/mcp-auth"
	return &u
}

// ---------------------------------------------------------------------
//-valid access token (refresh-on-use for probe/start paths)
// ---------------------------------------------------------------------

func (m *MCPSigninOAuthMachine) validAccessToken(ctx context.Context, key string) (string, bool) {
	rec, ok := m.tokens.get(key)
	if !ok || rec.AccessToken == "" {
		return "", false
	}
	expired := rec.ExpiresAt != 0 && !m.now().Before(time.Unix(rec.ExpiresAt, 0).Add(-mcpSigninRefreshMargin))
	if !expired {
		return rec.AccessToken, true
	}
	if rec.RefreshToken == "" {
		return "", false
	}
	refreshed, ok := m.refresh(ctx, key, rec)
	if !ok {
		return "", false
	}
	return refreshed.AccessToken, true
}

// refresh trades the refresh token for a new access token. A
// refused refresh (invalid_grant) drops the tokens so projections
// read signed-out honestly; transient failures keep the record.
func (m *MCPSigninOAuthMachine) refresh(ctx context.Context, key string, rec mcpSigninRecord) (mcpSigninRecord, bool) {
	if rec.Discovery == nil || rec.Discovery.TokenEndpoint == "" || rec.ClientID == "" {
		return rec, false
	}
	secret, fromApp := "", false
	if id, savedSecret, _, sealed, ok := m.savedApp(key); ok && id == rec.ClientID {
		secret, fromApp = savedSecret, true
		_ = sealed
	} else {
		secret = rec.ClientSecret
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", rec.RefreshToken)
	form.Set("client_id", rec.ClientID)
	form.Set("resource", mcpProducersNormalizeResource(key))
	toks, errText, refused := m.postTokenForm(ctx, rec.Discovery, form, secret, fromApp)
	if refused {
		rec.clearTokens()
		_ = m.tokens.put(key, rec)
		return rec, false
	}
	if errText != "" {
		return rec, false
	}
	rec.AccessToken = toks.AccessToken
	if toks.RefreshToken != "" {
		rec.RefreshToken = toks.RefreshToken
	}
	if toks.Scope != "" {
		rec.Scope = toks.Scope
	}
	rec.ObtainedAt = m.now().Unix()
	if toks.ExpiresIn > 0 {
		rec.ExpiresAt = m.now().Add(time.Duration(toks.ExpiresIn) * time.Second).Unix()
	}
	if err := m.tokens.put(key, rec); err != nil {
		return rec, false
	}
	return rec, true
}

func (m *MCPSigninOAuthMachine) revokeBestEffort(key string, rec mcpSigninRecord) {
	_ = key
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), mcpSigninRevokeTimeout)
	defer cancel()
	form := url.Values{}
	form.Set("token", rec.AccessToken)
	if rec.ClientID != "" {
		form.Set("client_id", rec.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rec.Discovery.RevocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec.ClientSecret != "" && rec.ClientID != "" {
		req.SetBasicAuth(rec.ClientID, rec.ClientSecret)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, mcpSigninCallbackMaxBody))
	_ = resp.Body.Close()
}

// ---------------------------------------------------------------------
// Probe
// ---------------------------------------------------------------------

// probeResult counts tools through the injected launcher with
// the freshly minted bearer token, or claims only success when
// no launcher is wired (see header divergence).
func (m *MCPSigninOAuthMachine) probeResult(ctx context.Context, config MCPTailServerConfig, accessToken string) MCPTailTestResult {
	if m.launcher == nil {
		return MCPTailTestResult{ToolCount: 0, Error: nil}
	}
	cfg := mcpProducersCloneConfig(config)
	if accessToken != "" {
		headers := make([]MCPTailKeyValue, 0, len(cfg.Headers)+1)
		for _, h := range cfg.Headers {
			if !equalFoldASCII(h.Key, "Authorization") {
				headers = append(headers, h)
			}
		}
		headers = append(headers, MCPTailKeyValue{Key: "Authorization", Value: "Bearer " + accessToken})
		cfg.Headers = headers
	}
	res, err := m.launcher.TestMCPProducersServer(ctx, cfg)
	if err != nil {
		text := truncateUTF16(err.Error(), mcpSigninResultErrorMax)
		return MCPTailTestResult{ToolCount: 0, Error: &text}
	}
	return res
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------
// Client resolution + token endpoint
// ---------------------------------------------------------------------

// savedApp reads the producers store's sign-in app for key
// (clientId, unsealed secret, scope). sealed reports a sealed
// secret exists but could not be opened (no cipher) — the caller
// maps that to the app-secret-missing text.
func (m *MCPSigninOAuthMachine) savedApp(key string) (clientID, secret, scope string, sealed bool, ok bool) {
	if m.store == nil {
		return "", "", "", false, false
	}
	m.store.mu.Lock()
	rec, present := m.store.file.SignInApps[key]
	m.store.mu.Unlock()
	if !present || rec.ClientID == "" {
		return "", "", "", false, false
	}
	if rec.SecretSealed != "" {
		sealed = true
		if m.store.cipher != nil {
			if plain, err := m.store.cipher.Open(rec.SecretSealed); err == nil {
				secret = plain
			}
		}
	}
	return rec.ClientID, secret, rec.Scope, sealed, true
}

func (m *MCPSigninOAuthMachine) resolveClient(ctx context.Context, f *mcpSigninFlow, key string, disc *mcpSigninDiscovery, rec *mcpSigninRecord) (clientID, secret, scope string, fromApp bool, failText string) {
	if id, savedSecret, appScope, sealed, ok := m.savedApp(key); ok {
		if sealed && savedSecret == "" {
			// The AS may still accept a public client, but a
			// saved secret we cannot open means the app was
			// registered as confidential — fail with the Bun
			// guidance instead of a doomed silent attempt.
			return "", "", "", true, mcpSigninAppSecretMissingText
		}
		if appScope != "" {
			scope = appScope
		}
		return id, savedSecret, scope, true, ""
	}
	if rec.ClientID != "" && rec.RedirectURI == f.redirectURI {
		scope = mcpSigninScope(disc, "")
		return rec.ClientID, rec.ClientSecret, scope, false, ""
	}
	if disc.RegistrationEndpoint == "" {
		return "", "", "", false, mcpSigninRegistrationUnavailableText
	}
	id, regSecret, status := m.registerClient(ctx, disc, f.redirectURI)
	if id == "" {
		if status == http.StatusBadRequest {
			return "", "", "", false, mcpSigninRegistrationRefusedText
		}
		return "", "", "", false, mcpSigninRegistrationUnavailableText
	}
	rec.ClientID, rec.ClientSecret, rec.RedirectURI = id, regSecret, f.redirectURI
	if err := m.tokens.put(key, *rec); err != nil {
		return "", "", "", false, mcpSigninRegistrationUnavailableText
	}
	return id, regSecret, mcpSigninScope(disc, ""), false, ""
}

func mcpSigninScope(disc *mcpSigninDiscovery, appScope string) string {
	var scopes []string
	seen := map[string]bool{}
	add := func(list []string) {
		for _, s := range list {
			if s != "" && !seen[s] {
				seen[s] = true
				scopes = append(scopes, s)
			}
		}
	}
	if appScope != "" {
		for _, s := range splitScopes(appScope) {
			add([]string{s})
		}
	} else if len(disc.ResourceScopes) > 0 {
		add(disc.ResourceScopes)
	} else {
		add(disc.ScopesSupported)
	}
	for _, s := range disc.ScopesSupported {
		if s == "offline_access" && !seen[s] {
			scopes = append(scopes, s)
		}
	}
	out := ""
	for i, s := range scopes {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}

func splitScopes(text string) []string {
	var out []string
	cur := ""
	for _, r := range text {
		if r == ' ' || r == '\t' {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

type mcpSigninRegistrationRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

type mcpSigninRegistrationResponse struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Error        string `json:"error"`
}

func (m *MCPSigninOAuthMachine) registerClient(ctx context.Context, disc *mcpSigninDiscovery, redirectURI string) (string, string, int) {
	method := ""
	for _, candidate := range []string{"client_secret_post", "client_secret_basic"} {
		for _, supported := range disc.TokenAuthMethods {
			if supported == candidate {
				method = candidate
			}
		}
	}
	body, _ := json.Marshal(mcpSigninRegistrationRequest{
		ClientName:              m.clientName,
		RedirectURIs:            []string{redirectURI},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: method,
		Scope:                   joinScopes(disc.ResourceScopes),
	})
	rctx, cancel := context.WithTimeout(ctx, m.httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, disc.RegistrationEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", "", 0
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", "", 0
	}
	defer func() { _ = resp.Body.Close() }()
	status := resp.StatusCode
	var out mcpSigninRegistrationResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&out); err != nil || out.ClientID == "" {
		return "", "", status
	}
	return out.ClientID, out.ClientSecret, status
}

type mcpSigninTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

func (m *MCPSigninOAuthMachine) exchangeCode(ctx context.Context, disc *mcpSigninDiscovery, clientID, clientSecret string, fromApp bool, f *mcpSigninFlow, resource, code string) (mcpSigninTokenResponse, string) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code) // authorization code from the loopback callback
	form.Set("redirect_uri", f.redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", f.verifier)
	form.Set("resource", resource)
	toks, errText, _ := m.postTokenForm(ctx, disc, form, clientSecret, fromApp)
	if errText != "" {
		return mcpSigninTokenResponse{}, errText
	}
	if toks.AccessToken == "" {
		return mcpSigninTokenResponse{}, mcpSigninAnswerText
	}
	return toks, ""
}

// postTokenForm posts a token-endpoint form with client auth per
// the discovered methods (basic when offered and a secret
// exists, else client_secret_post). refused reports an
// invalid_grant-class answer.
func (m *MCPSigninOAuthMachine) postTokenForm(ctx context.Context, disc *mcpSigninDiscovery, form url.Values, clientSecret string, fromApp bool) (mcpSigninTokenResponse, string, bool) {
	clientID := form.Get("client_id")
	useBasic := false
	if clientSecret != "" {
		for _, method := range disc.TokenAuthMethods {
			if method == "client_secret_basic" {
				useBasic = true
			}
		}
		if useBasic {
			form.Del("client_secret")
		} else {
			form.Set("client_secret", clientSecret)
		}
	}
	rctx, cancel := context.WithTimeout(ctx, m.httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, disc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return mcpSigninTokenResponse{}, mcpSigninAnswerText, false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if useBasic {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		// Deadline at the HTTP layer reads as response timeout.
		if ctx.Err() != nil {
			return mcpSigninTokenResponse{}, "", false
		}
		return mcpSigninTokenResponse{}, mcpSigninResponseTimeoutText, false
	}
	defer func() { _ = resp.Body.Close() }()
	var toks mcpSigninTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&toks); err != nil {
		return mcpSigninTokenResponse{}, mcpSigninAnswerText, false
	}
	if resp.StatusCode == http.StatusOK && toks.AccessToken != "" {
		return toks, "", false
	}
	switch toks.Error {
	case "invalid_client":
		if fromApp {
			return toks, mcpSigninAppRefusedText, true
		}
		// A refused dynamic client re-registers next attempt.
		return toks, mcpSigninClientRefusedText, true
	case "invalid_grant":
		return toks, mcpSigninNotAcceptedText, true
	default:
		if fromApp {
			return toks, mcpSigninAppRefusedText, true
		}
		return toks, mcpSigninNotAcceptedText, true
	}
}

// ---------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------

type mcpSigninPRM struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type mcpSigninASMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

func (m *MCPSigninOAuthMachine) discover(ctx context.Context, resource string) (*mcpSigninDiscovery, error) {
	issuers := []string{resource}
	var resourceScopes []string
	if prm, ok := m.discoverPRM(ctx, resource); ok {
		resourceScopes = prm.ScopesSupported
		if len(prm.AuthorizationServers) > 0 {
			issuers = prm.AuthorizationServers
		}
	}
	for _, issuer := range issuers {
		if meta, ok := m.discoverASMetadata(ctx, issuer); ok {
			if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
				continue
			}
			if len(meta.CodeChallengeMethodsSupported) > 0 && !containsString(meta.CodeChallengeMethodsSupported, "S256") {
				continue
			}
			return &mcpSigninDiscovery{
				AuthorizationServerURL: issuer,
				Resource:               resource,
				AuthorizationEndpoint:  meta.AuthorizationEndpoint,
				TokenEndpoint:          meta.TokenEndpoint,
				RegistrationEndpoint:   meta.RegistrationEndpoint,
				RevocationEndpoint:     meta.RevocationEndpoint,
				ScopesSupported:        meta.ScopesSupported,
				ResourceScopes:         resourceScopes,
				TokenAuthMethods:       meta.TokenEndpointAuthMethodsSupported,
			}, nil
		}
	}
	return nil, fmt.Errorf("mcp_signin: discovery failed for %s", resource)
}

func (m *MCPSigninOAuthMachine) discoverPRM(ctx context.Context, resource string) (mcpSigninPRM, bool) {
	var prm mcpSigninPRM
	u, err := url.Parse(resource)
	if err != nil {
		return prm, false
	}
	origin := u.Scheme + "://" + u.Host
	path := u.Path
	if path == "/" {
		path = ""
	}
	candidates := []string{
		origin + "/.well-known/oauth-protected-resource" + path,
		origin + "/.well-known/oauth-protected-resource",
	}
	for _, candidate := range candidates {
		if ok := m.getJSON(ctx, candidate, &prm); ok {
			return prm, true
		}
	}
	return prm, false
}

func (m *MCPSigninOAuthMachine) discoverASMetadata(ctx context.Context, issuer string) (mcpSigninASMetadata, bool) {
	var meta mcpSigninASMetadata
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return meta, false
	}
	origin := u.Scheme + "://" + u.Host
	path := u.Path
	if path == "/" {
		path = ""
	}
	candidates := []string{
		origin + "/.well-known/oauth-authorization-server" + path,
		origin + "/.well-known/openid-configuration" + path,
		issuer + "/.well-known/oauth-authorization-server",
	}
	for _, candidate := range candidates {
		if ok := m.getJSON(ctx, candidate, &meta); ok && (meta.AuthorizationEndpoint != "" || meta.TokenEndpoint != "") {
			return meta, true
		}
	}
	return meta, false
}

func (m *MCPSigninOAuthMachine) getJSON(ctx context.Context, rawURL string, out any) bool {
	rctx, cancel := context.WithTimeout(ctx, m.httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, mcpSigninCallbackMaxBody))
		return false
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(out) == nil
}

// ---------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------

type authorizeParams struct {
	ClientID, RedirectURI, State, Verifier, Scope, Resource string
}

func buildAuthorizeURL(endpoint string, p authorizeParams) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.ClientID)
	q.Set("redirect_uri", p.RedirectURI)
	q.Set("state", p.State)
	challengeBytes := sha256.Sum256([]byte(p.Verifier))
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challengeBytes[:]))
	q.Set("code_challenge_method", "S256")
	if p.Scope != "" {
		q.Set("scope", p.Scope)
	}
	if p.Resource != "" {
		q.Set("resource", p.Resource)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isWebPageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && isLoopbackHost(u.Hostname())
}

func httpsVariant(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Scheme = "https"
	return u.String()
}

func mcpSigninRandomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func mcpSigninStrPtr(s string) *string { return &s }

// containsString (misc_admin_routes.go) is reused for the
// S256 capability check; a lane-local copy collided at compile
// time and was removed.

func joinScopes(scopes []string) string {
	out := ""
	for i, s := range scopes {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}

// truncateUTF16 (teamapi/store.go) is reused for result-error
// caps: at most max UTF-16 units, valid UTF-8, like Bun's
// slice(0,2000) on JS text. (Lane-local copy removed 2026-12-09:
// it collided with the package helper at compile time.)
