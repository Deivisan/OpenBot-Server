// Package usage is the OpenCode Go usage producer (lane usage3):
// the real reader behind the teamapi usage seams delivered by lane
// usage2 (UsageExtSnapshotFunc and, through it,
// UsageCreditsFuncFromSnapshot).
//
// It ports src/backend/opencode-usage.ts of the pin
// (~/Projetos/openbot-0850 @ 5221b9a222):
//
//   - readOpenCodeGoUsage(apiKey) (:73-80) tries credentials in
//     order and returns the first usable answer;
//   - readOwnCredentials (:95-121) resolves, in order: the newest
//     console-served credential stored in opencode.db for
//     "opencode", the same for OPENCODE_GO_PROVIDER ("opencode-go",
//     opencode-config.ts:156), the "opencode-go" api key of
//     auth.json (type "api") or OPENCODE_API_KEY, and the "opencode"
//     auth.json key when served by the OpenCode console;
//   - readGoUsage (:367-393) GETs the usage endpoint with a Bearer
//     token (plus x-opencode-org-id for workspace credentials),
//     10 s timeout per attempt, 401/403 falling through to the next
//     credential and any other failure failing the read.
//
// Snapshot adapts that producer to teamapi.UsageExtSnapshotFunc:
// a 200 answer maps through teamapi.OpenCodeGoUsage (the port of
// openCodeGoRateLimits); a failed read (timeout, network, non-2xx
// other than 401/403, invalid JSON, or every credential rejected
// with 401/403) collapses to the readFailed limit row of
// account-usage.ts readFailedUsageLimit with a nil reason — the
// only reason the contract defines (accountVerification) is
// produced by other providers' typed failures, never by opencode
// (provider-runtime.ts:1571 records a null reason for opencode
// read failures). Divergence from the pin, deliberate at this seam:
// the Bun host returns NO_USAGE (empty snapshot) when every
// credential is rejected and the ProviderRuntime then drops the
// row (#usageUnreported, provider-runtime.ts:1238-1242); this Go
// host has no ProviderRuntime, so the exhausted-read answers the
// honest readFailed row instead. Clients without the
// usage-read-failed capability filter that row out
// (UsageWithoutReadFailed), recovering the empty answer. With no
// credential at all, Snapshot answers the honest empty snapshot
// with no HTTP call (the Bun NO_USAGE case).
//
// Tokens are secrets: this package never logs, and no error it
// returns embeds a token (the only propagated error is parent
// context cancellation). Credential's String/GoString render a
// redacted form so accidental %v/%#v logging cannot leak a token.
package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"

	_ "modernc.org/sqlite" // the "sqlite" driver, same as internal/store
)

// DefaultUsageURL is OPENCODE_GO_USAGE_URL (opencode-usage.ts:17).
const DefaultUsageURL = "https://opencode.ai/zen/go/v1/usage"

// DefaultTimeout is OPENCODE_GO_USAGE_TIMEOUT_MS (:19): one
// timeout per credential attempt.
const DefaultTimeout = 10 * time.Second

// Provider ids carrying Go credentials: the console provider and
// OPENCODE_GO_PROVIDER (opencode-config.ts:156).
const (
	ProviderOpenCode   = "opencode"
	ProviderOpenCodeGo = "opencode-go"
)

const (
	openCodeConsoleURL = "https://opencode.ai/console"
	dbBusyTimeoutMs    = 100 // OPENCODE_DB_BUSY_TIMEOUT_MS (:31)
	maxUsageBodyBytes  = 1 << 20
)

// storedCredentialQuery is newestStoredCredential's SELECT (:310-315).
const storedCredentialQuery = `SELECT value FROM credential
	WHERE integration_id = ? AND active IS NOT 0
	ORDER BY active DESC, time_created DESC, id DESC LIMIT 1`

// Env reads one environment variable (os.Getenv by default). It is
// injectable so credential resolution stays hermetic in tests.
type Env func(key string) string

func envOrDefault(env Env) Env {
	if env != nil {
		return env
	}
	return os.Getenv
}

func resolveHome(home string) string {
	if home != "" {
		return home
	}
	if resolved, err := os.UserHomeDir(); err == nil {
		return resolved
	}
	return ""
}

// OpenCodeDataDirectory mirrors openCodeDataDirectory
// (process-confinement.ts:81-83): $XDG_DATA_HOME (trimmed) or
// ~/.local/share, plus "opencode". An empty home falls back to the
// process home directory.
func OpenCodeDataDirectory(env Env, home string) string {
	get := envOrDefault(env)
	dataHome := strings.TrimSpace(get("XDG_DATA_HOME"))
	if dataHome == "" {
		dataHome = filepath.Join(resolveHome(home), ".local", "share")
	}
	return filepath.Join(dataHome, "opencode")
}

// OpenCodeDatabasePath mirrors openCodeDatabasePath (:33-36):
// $OPENCODE_DB or "opencode.db" resolved inside the data
// directory; ":memory:" reports ok=false (no stored credentials).
func OpenCodeDatabasePath(env Env, home string) (path string, ok bool) {
	get := envOrDefault(env)
	file := get("OPENCODE_DB")
	if file == "" {
		file = "opencode.db"
	}
	if file == ":memory:" {
		return "", false
	}
	if filepath.IsAbs(file) {
		return filepath.Clean(file), true
	}
	return filepath.Join(OpenCodeDataDirectory(get, home), file), true
}

// Credential is one usable OpenCode Go credential: a bearer Token
// and, for stored oauth sign-ins, the Workspace (org id) sent as
// x-opencode-org-id. Token is a secret: never log a Credential
// (String/GoString are redacted as a seat belt, but field access
// is not).
type Credential struct {
	Token     string
	Workspace string
}

// String renders a redacted form (never the token).
func (c Credential) String() string { return "usage.Credential{redacted}" }

// GoString renders a redacted form (never the token).
func (c Credential) GoString() string { return "usage.Credential{redacted}" }

// Options configures a Reader. The zero value reads the process
// environment and home directory and talks to DefaultUsageURL
// with DefaultTimeout — what the daemon wiring should use.
type Options struct {
	// APIKey, when non-empty, is the sole credential, mirroring
	// readOpenCodeGoUsage(apiKey) (:74): the caller's configured
	// opencode key (Bun: credentials.apiKey("opencode")) replaces
	// own-credential resolution entirely. It is not trimmed,
	// exactly like the pin.
	APIKey string
	// Env resolves environment variables; nil means os.Getenv.
	Env Env
	// Home overrides the home directory when discovering the
	// opencode data directory; empty means os.UserHomeDir.
	Home string
	// UsageURL overrides the usage endpoint (tests point it at an
	// httptest server); empty means DefaultUsageURL.
	UsageURL string
	// Timeout bounds each credential attempt; <=0 means
	// DefaultTimeout.
	Timeout time.Duration
	// HTTPClient performs the attempts; nil means a fresh
	// http.Client (per-attempt deadlines ride the context).
	HTTPClient *http.Client
	// Now supplies the clock for stored-oauth expiry checks;
	// nil means time.Now.
	Now func() time.Time
}

// Reader is the OpenCode Go usage producer. It is immutable after
// construction and safe for concurrent Snapshots.
type Reader struct {
	apiKey   string
	env      Env
	home     string
	usageURL string
	timeout  time.Duration
	client   *http.Client
	now      func() time.Time
}

// NewReader builds a Reader from opts.
func NewReader(opts Options) *Reader {
	r := &Reader{
		apiKey:   opts.APIKey,
		env:      envOrDefault(opts.Env),
		home:     opts.Home,
		usageURL: opts.UsageURL,
		timeout:  opts.Timeout,
		client:   opts.HTTPClient,
		now:      opts.Now,
	}
	if r.usageURL == "" {
		r.usageURL = DefaultUsageURL
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
	}
	if r.client == nil {
		r.client = &http.Client{}
	}
	if r.now == nil {
		r.now = time.Now
	}
	return r
}

// Credentials resolves the usable credentials in pin order
// (:115-120), deduplicated by token. With an explicit Options.APIKey
// it returns exactly that one credential. It never fails: unreadable
// auth files and databases simply contribute nothing, mirroring the
// pin's orElseSucceed fallbacks.
func (r *Reader) Credentials(ctx context.Context) []Credential {
	if r.apiKey != "" {
		return []Credential{{Token: r.apiKey}}
	}
	return r.ownCredentials(ctx)
}

// Snapshot is the teamapi.UsageExtSnapshotFunc producer: the first
// credential answering 200 wins (mapped via teamapi.OpenCodeGoUsage);
// 401/403 falls through to the next credential; timeouts, network
// errors, other HTTP statuses and invalid JSON collapse to the
// readFailed row. The only error returned is parent-context
// cancellation. No credential answers the honest empty snapshot
// without any HTTP call.
func (r *Reader) Snapshot(ctx context.Context) (teamapi.AccountUsage, error) {
	credentials := r.Credentials(ctx)
	if len(credentials) == 0 {
		return emptyUsage(), nil
	}
	for _, credential := range credentials {
		usage, outcome, err := r.fetch(ctx, credential)
		if err != nil {
			return teamapi.AccountUsage{}, err
		}
		switch outcome {
		case attemptOK:
			return usage, nil
		case attemptRejected:
			continue
		default:
			return readFailedUsage(), nil
		}
	}
	// Every credential was rejected (401/403): the pinned read
	// fails as a whole, answered with the readFailed row (see the
	// package doc for the NO_USAGE divergence).
	return readFailedUsage(), nil
}

func emptyUsage() teamapi.AccountUsage {
	return teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{}}
}

func readFailedUsage() teamapi.AccountUsage {
	return teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{
		teamapi.ReadFailedUsageLimit(ProviderOpenCode, nil),
	}}
}

type attemptOutcome int

const (
	attemptOK       attemptOutcome = iota
	attemptRejected                // 401/403: try the next credential
	attemptFailed                  // terminal: answer the readFailed row
)

// fetch performs one readGoUsage attempt (:367-393).
func (r *Reader) fetch(ctx context.Context, credential Credential) (teamapi.AccountUsage, attemptOutcome, error) {
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.usageURL, nil)
	if err != nil {
		// An unbuildable request URL is a terminal read failure,
		// never a token-bearing error.
		return teamapi.AccountUsage{}, attemptFailed, nil
	}
	req.Header.Set("Authorization", "Bearer "+credential.Token)
	if credential.Workspace != "" {
		req.Header.Set("x-opencode-org-id", credential.Workspace)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up; propagate cancellation (the
			// error carries no credential material).
			return teamapi.AccountUsage{}, attemptFailed, fmt.Errorf("usage: opencode usage request: %w", ctx.Err())
		}
		return teamapi.AccountUsage{}, attemptFailed, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return teamapi.AccountUsage{}, attemptRejected, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return teamapi.AccountUsage{}, attemptFailed, nil
	}
	var body any
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxUsageBodyBytes))
	if err := dec.Decode(&body); err != nil {
		return teamapi.AccountUsage{}, attemptFailed, nil
	}
	// response.json() requires the whole body to be one JSON
	// value; trailing data is a failed read.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return teamapi.AccountUsage{}, attemptFailed, nil
	}
	return teamapi.OpenCodeGoUsage(body), attemptOK, nil
}

// --- own-credential resolution (readOwnCredentials, :95-121) ----------------

func (r *Reader) ownCredentials(ctx context.Context) []Credential {
	inline := r.env("OPENCODE_AUTH_CONTENT")
	hasInline := inline != ""
	authText := inline
	if !hasInline {
		dataDir := OpenCodeDataDirectory(r.env, r.home)
		if raw, err := os.ReadFile(filepath.Join(dataDir, "auth.json")); err == nil {
			authText = string(raw)
		}
	}
	auth := parseAuthFile(authText)

	// goKey: the auth.json "opencode-go" api key wins over the env
	// even when it trims to empty (:106) — the ?? only falls to
	// the env when the auth entry is absent.
	goKey := r.env("OPENCODE_API_KEY")
	if entry, ok := auth[ProviderOpenCodeGo]; ok {
		goKey = entry.key
	}
	goKey = strings.TrimSpace(goKey)

	var consoleFileKey string
	if entry, ok := auth[ProviderOpenCode]; ok && entry.servedByConsole {
		consoleFileKey = strings.TrimSpace(entry.key)
	}

	// Stored credentials are read only without inline auth
	// (:110): OPENCODE_AUTH_CONTENT replaces the whole on-disk
	// credential world.
	var storedConsole, storedGo *Credential
	if !hasInline {
		if dbPath, ok := OpenCodeDatabasePath(r.env, r.home); ok {
			storedConsole = r.storedConsoleCredential(ctx, dbPath, ProviderOpenCode)
			storedGo = r.storedConsoleCredential(ctx, dbPath, ProviderOpenCodeGo)
		}
	}

	candidates := []*Credential{
		storedConsole,
		storedGo,
		keyCredential(goKey),
		keyCredential(consoleFileKey),
	}
	return distinctCredentials(candidates)
}

func keyCredential(token string) *Credential {
	if token == "" {
		return nil
	}
	return &Credential{Token: token}
}

func distinctCredentials(candidates []*Credential) []Credential {
	var out []Credential
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil || candidate.Token == "" || seen[candidate.Token] {
			continue
		}
		seen[candidate.Token] = true
		out = append(out, *candidate)
	}
	return out
}

// --- auth.json ---------------------------------------------------------------

type authFileEntry struct {
	key             string
	servedByConsole bool
}

// parseAuthFile decodes the type:"api" entries the pin reads
// (AuthFile/AuthFileKey :48-52, authFileApiKey :288-299). Invalid
// JSON and non-object entries yield no entries, like the pin's
// decodeUnknownOption.
func parseAuthFile(text string) map[string]authFileEntry {
	entries := make(map[string]authFileEntry)
	if strings.TrimSpace(text) == "" {
		return entries
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return entries
	}
	for _, name := range []string{ProviderOpenCode, ProviderOpenCodeGo} {
		record, ok := decoded[name].(map[string]any)
		if !ok || record["type"] != "api" {
			continue
		}
		key, ok := record["key"].(string)
		if !ok {
			continue
		}
		var server any
		if metadata, ok := record["metadata"].(map[string]any); ok {
			server = metadata["server"]
		}
		entries[name] = authFileEntry{
			key:             key,
			servedByConsole: servedByOpenCodeConsole(server),
		}
	}
	return entries
}

// servedByOpenCodeConsole is :301-305: a missing or non-string
// server counts as console-served; otherwise the URL origin plus
// trailing-slash-trimmed path must equal the console URL.
func servedByOpenCodeConsole(server any) bool {
	text, ok := server.(string)
	if !ok {
		return true
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return false
	}
	origin := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
	return origin+strings.TrimRight(parsed.Path, "/") == openCodeConsoleURL
}

// --- opencode.db stored credentials -------------------------------------------

type storedCredential struct {
	server     any
	credential *Credential // nil when the stored shape yields no usable credential
}

// storedConsoleCredential mirrors readConsoleServedCredential
// (:348-360): the newest console-served stored credential for the
// integration, or nil (any failure reads as no credential).
func (r *Reader) storedConsoleCredential(ctx context.Context, dbPath, integration string) *Credential {
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	stored, ok := newestStoredCredential(ctx, dbPath, integration, r.now())
	if !ok || !servedByOpenCodeConsole(stored.server) {
		return nil
	}
	return stored.credential
}

// newestStoredCredential opens the database read-only with the
// pin's 100 ms busy timeout (readOpenCodeDatabase :38-46) and
// decodes the newest credential row's JSON value.
func newestStoredCredential(ctx context.Context, dbPath, integration string, now time.Time) (storedCredential, bool) {
	u := &url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return storedCredential{}, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", dbBusyTimeoutMs)); err != nil {
		return storedCredential{}, false
	}
	var value any
	if err := db.QueryRowContext(ctx, storedCredentialQuery, integration).Scan(&value); err != nil {
		return storedCredential{}, false
	}
	text, ok := sqlText(value)
	if !ok {
		return storedCredential{}, false
	}
	return parseStoredCredential(text, now)
}

func sqlText(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case []byte:
		return string(v), true
	default:
		return "", false
	}
}

// parseStoredCredential decodes StoredCredential (:58-65) and
// applies usageCredential (:324-331): keys trim to a token; oauth
// sign-ins need a trimmed access token, an orgID workspace and an
// unexpired deadline (expires is epoch milliseconds, 0 means
// never). A malformed metadata value fails the decode, like the
// pin's schema union.
func parseStoredCredential(text string, now time.Time) (storedCredential, bool) {
	var record map[string]any
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		return storedCredential{}, false
	}
	var metadata map[string]any
	if raw, present := record["metadata"]; present && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return storedCredential{}, false
		}
		metadata = m
	}
	out := storedCredential{}
	if metadata != nil {
		out.server = metadata["server"]
	}
	switch record["type"] {
	case "key":
		key, ok := record["key"].(string)
		if !ok {
			return storedCredential{}, false
		}
		out.credential = keyCredential(strings.TrimSpace(key))
		return out, true
	case "oauth":
		access, ok := record["access"].(string)
		if !ok {
			return storedCredential{}, false
		}
		expires, ok := record["expires"].(float64)
		if !ok || math.IsNaN(expires) || math.IsInf(expires, 0) {
			return storedCredential{}, false
		}
		token := strings.TrimSpace(access)
		workspace := ""
		if metadata != nil {
			if orgID, ok := metadata["orgID"].(string); ok {
				workspace = strings.TrimSpace(orgID)
			}
		}
		if token == "" || workspace == "" || signInExpired(expires, now) {
			return out, true
		}
		out.credential = &Credential{Token: token, Workspace: workspace}
		return out, true
	default:
		return storedCredential{}, false
	}
}

// signInExpired is :320-322 (expires in epoch milliseconds).
func signInExpired(expires float64, now time.Time) bool {
	return expires != 0 && expires <= float64(now.UnixMilli())
}
