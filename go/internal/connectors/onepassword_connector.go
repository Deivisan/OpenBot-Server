package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// 1Password connector (onepassword-connector-v1): the token-based
// half of the Bun OnePasswordConnectorService that the headless
// Team API exposes (route-onepassword-connector.ts, fork pin
// 5221b9a222). The status wire shape is exactly the pinned
// contract: {state, vaultNames, loginCount, error}.
//
// Producer/announcement: this file ships routes + service + store
// + drivers, but announces nothing by itself (the teamapi manifest
// has no onepassword-connector-v1 def yet). The coordinator adds
// the def and the announce flip when wiring (see the lane report
// docs/lanes/onepassword.md for the exact lines and the gate
// condition). Bun parity note: the Bun headless host announces
// the capability whenever the connector object exists; the Go
// default driver additionally needs an `op` binary (or an
// injected HTTP Connect factory) at connect time — missing
// binary is an honest status error, never a fake connection.

// CapabilityOnePassword is the pinned capability name
// (onepassword-connector-v1.ts: ONEPASSWORD_CONNECTOR_CAPABILITY).
const CapabilityOnePassword = "onepassword-connector-v1"

// Wire limits from the pinned contract.
const (
	onePasswordTokenLimit     = 4096
	onePasswordVaultLimit     = 500
	onePasswordVaultNameLimit = 1024
	onePasswordErrorLimit     = 2000
)

// onePasswordConnectorFile is the Bun headless store file name in
// userData (openbot-onepassword-connector-v1.json).
const onePasswordConnectorFile = "openbot-onepassword-connector-v1.json"

// onePasswordMaxEnvelopeBytes mirrors MAX_ENVELOPE_BYTES in
// onepassword-connector-store.ts.
const onePasswordMaxEnvelopeBytes = 64 * 1024

// onePasswordIndexRefreshAge mirrors INDEX_REFRESH_ON_VIEW_MS:
// status refreshes the login index in the background when it is
// older than this (here: synchronously on the status call, see
// Refresh).
const onePasswordIndexRefreshAge = 30 * time.Second

// User-visible texts: the English sourceText values from
// packages/i18n/src/messages/en/error/connector.ts (fork pin
// 5221b9a222). The Go host serves English connector errors like
// its other connector surfaces; localization is the app's.
const (
	onePasswordTextTokenRejected  = "1Password did not accept the service account token."
	onePasswordTextNoVault        = "The service account cannot read a vault. Give it access to a vault, then try again."
	onePasswordTextReadFailed     = "OpenBot cannot read your logins in 1Password. Disconnect 1Password, then connect it again."
	onePasswordTextUnreachable    = "OpenBot cannot reach 1Password. Check the internet connection, then try again."
	onePasswordTextRequestLimit   = "1Password received too many requests from service accounts. Try again in 1 hour. If it still fails, your account reached its daily limit: try again in 24 hours. All service accounts of your account count toward this limit."
	onePasswordTextCLIMissing     = "OpenBot cannot find the 1Password CLI (op) on this host. Install it, then connect again."
	onePasswordTextAppUnreachable = "OpenBot cannot reach the 1Password app. Open 1Password and unlock it. In Settings > Developer, make sure that “Integrate with 1Password CLI” is on. Then try again."
)

var (
	onePasswordTokenRejectedRe = regexp.MustCompile(`(?i)invalid service account token|bad service account token|create another token|you are not authenticated`)
	onePasswordRateLimitRe     = regexp.MustCompile(`(?i)rate limit`)
	onePasswordUnreachableRe   = regexp.MustCompile(`(?i)error sending request|request timeout|connection refused|no such host|i/o timeout|tls handshake|network is unreachable|dial tcp`)
)

// OnePasswordRecord is the sealed store payload (Bun schema:
// {token min1, accountId nullable, connectedAt ms}).
type OnePasswordRecord struct {
	Token       string  `json:"token"`
	AccountID   *string `json:"accountId"`
	ConnectedAt int64   `json:"connectedAt"`
}

// OnePasswordTokenStore persists the sealed record (Bun
// OnePasswordConnectorStore: load/read/write/clear).
type OnePasswordTokenStore interface {
	Load(ctx context.Context) (*OnePasswordRecord, error)
	Save(ctx context.Context, rec OnePasswordRecord) error
	Clear(ctx context.Context) error
}

// MemoryOnePasswordStore is the in-memory OnePasswordTokenStore
// for tests and process-lifetime-only hosts.
type MemoryOnePasswordStore struct {
	mu     sync.Mutex
	record *OnePasswordRecord
}

func copyOnePasswordRecord(rec *OnePasswordRecord) *OnePasswordRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if rec.AccountID != nil {
		id := *rec.AccountID
		cp.AccountID = &id
	}
	return &cp
}

func (s *MemoryOnePasswordStore) Load(context.Context) (*OnePasswordRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyOnePasswordRecord(s.record), nil
}

func (s *MemoryOnePasswordStore) Save(_ context.Context, rec OnePasswordRecord) error {
	if rec.Token == "" {
		return errors.New("onepassword: token must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = copyOnePasswordRecord(&rec)
	return nil
}

func (s *MemoryOnePasswordStore) Clear(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = nil
	return nil
}

// FileOnePasswordStore is the obk1-sealed file store in the Bun
// envelope shape {version: 1, record: "<base64 obk1 JSON>"} —
// byte-compatible with onepassword-connector-store.ts, so this
// host opens Bun-written connections directly.
type FileOnePasswordStore struct {
	cipher *store.Cipher
	path   string
	mu     sync.Mutex
}

// NewFileOnePasswordStore builds the store for a userData dir;
// the file is <userDataDir>/openbot-onepassword-connector-v1.json.
func NewFileOnePasswordStore(cipher *store.Cipher, userDataDir string) *FileOnePasswordStore {
	return &FileOnePasswordStore{cipher: cipher, path: filepath.Join(userDataDir, onePasswordConnectorFile)}
}

type onePasswordEnvelope struct {
	Version int    `json:"version"`
	Record  string `json:"record"`
}

func (s *FileOnePasswordStore) Load(context.Context) (*OnePasswordRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(raw) > onePasswordMaxEnvelopeBytes {
		return nil, errors.New("onepassword: connection file is too large")
	}
	if s.cipher == nil {
		return nil, errors.New("onepassword: connection file is unreadable (no cipher)")
	}
	var envelope onePasswordEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, errors.New("onepassword: connection file is unreadable")
	}
	if envelope.Version != 1 {
		return nil, fmt.Errorf("onepassword: connection file version %d, want 1", envelope.Version)
	}
	opened, err := s.cipher.Open(envelope.Record)
	if err != nil {
		return nil, errors.New("onepassword: connection file is unreadable")
	}
	var rec OnePasswordRecord
	if err := json.Unmarshal([]byte(opened), &rec); err != nil || rec.Token == "" {
		return nil, errors.New("onepassword: connection file is unreadable")
	}
	if rec.AccountID != nil && *rec.AccountID == "" {
		return nil, errors.New("onepassword: connection file is unreadable")
	}
	return &rec, nil
}

func (s *FileOnePasswordStore) Save(_ context.Context, rec OnePasswordRecord) error {
	if rec.Token == "" {
		return errors.New("onepassword: token must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cipher == nil {
		return errors.New("onepassword: cannot seal the connection file (no cipher)")
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	sealed, err := s.cipher.Seal(string(plain))
	if err != nil {
		return err
	}
	return store.WriteJSONAtomic(s.path, onePasswordEnvelope{Version: 1, Record: sealed}, 0o600)
}

func (s *FileOnePasswordStore) Clear(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// OnePasswordWireStatus is the pinned status response body
// (fields{} in onepassword-connector-v1.ts). loginCount and
// error are nullable pointers; vaultNames is never nil.
type OnePasswordWireStatus struct {
	State      string   `json:"state"`
	VaultNames []string `json:"vaultNames"`
	LoginCount *int     `json:"loginCount"`
	Error      *string  `json:"error"`
}

// onePasswordStatus is the internal snapshot before wire caps
// (Bun status()).
type onePasswordStatus struct {
	state      string
	vaultNames []string
	loginCount *int
	errText    *string
}

type onePasswordIndex struct {
	vaultNames []string
	loginCount int
	readAt     time.Time
}

// truncateOnePasswordUTF16 cuts s to at most limit UTF-16 code
// units (JS String.slice semantics; an astral rune straddling
// the boundary is dropped rather than split).
func truncateOnePasswordUTF16(s string, limit int) string {
	if limit < 0 {
		limit = 0
	}
	var b strings.Builder
	units := 0
	for _, r := range s {
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if units+width > limit {
			break
		}
		b.WriteRune(r)
		units += width
	}
	return b.String()
}

// onePasswordWireStatus applies the Bun wireStatus projection:
// choose-account reads as disconnected off-headless, and
// vaultNames/loginCount only ride a connected state.
func onePasswordWireStatus(s onePasswordStatus) OnePasswordWireStatus {
	state := s.state
	if state == "choose-account" {
		state = "disconnected"
	}
	connected := state == "connected"
	names := []string{}
	if connected {
		for _, name := range s.vaultNames {
			if len(names) >= onePasswordVaultLimit {
				break
			}
			names = append(names, truncateOnePasswordUTF16(name, onePasswordVaultNameLimit))
		}
	}
	var loginCount *int
	if connected && s.loginCount != nil {
		count := *s.loginCount
		loginCount = &count
	}
	var errText *string
	if s.errText != nil {
		text := truncateOnePasswordUTF16(*s.errText, onePasswordErrorLimit)
		errText = &text
	}
	return OnePasswordWireStatus{
		State:      state,
		VaultNames: names,
		LoginCount: loginCount,
		Error:      errText,
	}
}

// OnePasswordOptions wires the connector service.
type OnePasswordOptions struct {
	// Store is required (nil → the service stays disconnected
	// and refuses to save; it never falls back to plaintext).
	Store OnePasswordTokenStore
	// Factory builds vault clients. Nil → the CLI driver
	// (system `op`); hosts with a 1Password Connect server or
	// tests inject their own.
	Factory OnePasswordClientFactory
	// Now stamps connectedAt/index reads (nil: time.Now).
	Now func() time.Time
}

// OnePasswordConnectorService is the token connector behind the
// three wire routes. Safe for concurrent use; one connect at a
// time (a new connect supersedes the previous, like Bun
// #startConnecting aborting the prior controller).
type OnePasswordConnectorService struct {
	store   OnePasswordTokenStore
	factory OnePasswordClientFactory
	now     func() time.Time

	mu            sync.Mutex
	record        *OnePasswordRecord
	index         *onePasswordIndex
	errText       *string
	readErrText   *string
	connecting    bool
	connectCancel context.CancelFunc
	connectSeq    int64
	generation    int64
}

// NewOnePasswordConnectorService builds the service. With no
// factory it defaults to the CLI driver over the system `op`.
func NewOnePasswordConnectorService(opts OnePasswordOptions) *OnePasswordConnectorService {
	factory := opts.Factory
	if factory == nil {
		factory = NewOnePasswordCLIDriver().Factory()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &OnePasswordConnectorService{store: opts.Store, factory: factory, now: now}
}

// Load reads the sealed record into memory (Bun load). An error
// leaves the service disconnected; the caller logs it like the
// other connector loads. Load does no network: the first
// Refresh builds the vault index.
func (s *OnePasswordConnectorService) Load(ctx context.Context) error {
	if s.store == nil {
		return errors.New("onepassword: no token store wired")
	}
	rec, err := s.store.Load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = nil
	if err != nil {
		return err
	}
	s.record = copyOnePasswordRecord(rec)
	return nil
}

// Connected reports a stored connection (Bun connected()),
// regardless of vault readability.
func (s *OnePasswordConnectorService) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record != nil
}

// statusLocked snapshots the internal status. Caller holds mu.
func (s *OnePasswordConnectorService) statusLocked() onePasswordStatus {
	connected := s.record != nil && !s.connecting
	status := onePasswordStatus{state: "disconnected"}
	switch {
	case s.connecting:
		status.state = "connecting"
	case connected:
		status.state = "connected"
	}
	if connected && s.index != nil {
		status.vaultNames = append([]string{}, s.index.vaultNames...)
		count := s.index.loginCount
		status.loginCount = &count
	}
	switch {
	case s.errText != nil:
		text := *s.errText
		status.errText = &text
	case connected && s.readErrText != nil:
		text := *s.readErrText
		status.errText = &text
	}
	return status
}

// Status returns the current wire status without touching the
// vault (Bun status()).
func (s *OnePasswordConnectorService) Status() OnePasswordWireStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return onePasswordWireStatus(s.statusLocked())
}

// Refresh is the status route's read (Bun refreshLogins): when
// connected and the index is missing or stale (≥30s), rebuild it
// from the vault client; read failures land in status.error and
// keep the last good index. Bun refreshes in the background —
// here the status call awaits the rebuild so the answer is
// never a stale guess pretending to be fresh.
func (s *OnePasswordConnectorService) Refresh(ctx context.Context) OnePasswordWireStatus {
	s.mu.Lock()
	if s.record == nil || s.connecting {
		s.mu.Unlock()
		return s.Status()
	}
	if s.index != nil && s.now().Sub(s.index.readAt) < onePasswordIndexRefreshAge {
		s.mu.Unlock()
		return s.Status()
	}
	token := s.record.Token
	gen := s.generation
	s.mu.Unlock()

	index, err := s.buildIndex(ctx, token)

	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == s.generation {
		if err != nil {
			text := onePasswordReadErrorText(err, token)
			s.readErrText = &text
		} else {
			s.index = index
			s.readErrText = nil
		}
	}
	return onePasswordWireStatus(s.statusLocked())
}

// buildIndex lists vaults and counts Login items per vault
// (Bun #buildIndex). Categories compare case-insensitively:
// the SDK says "Login", the CLI says "LOGIN".
func (s *OnePasswordConnectorService) buildIndex(ctx context.Context, token string) (*onePasswordIndex, error) {
	client, err := s.factory(ctx, token)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, &OnePasswordCLIError{Detail: "1Password client factory returned no client"}
	}
	vaults, err := client.ListVaults(ctx)
	if err != nil {
		return nil, err
	}
	index := &onePasswordIndex{readAt: s.now()}
	for _, vault := range vaults {
		index.vaultNames = append(index.vaultNames, vault.Title)
		items, err := client.ListItems(ctx, vault.ID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if strings.EqualFold(item.Category, "login") {
				index.loginCount++
			}
		}
	}
	if index.vaultNames == nil {
		index.vaultNames = []string{}
	}
	return index, nil
}

// ConnectWithToken validates a service-account token against
// the vaults and, only on success, seals it (Bun
// connectWithToken + #save). Failures return the status with
// the reason in its error field — HTTP 200 like Bun — and never
// persist the token or drop a prior connection.
func (s *OnePasswordConnectorService) ConnectWithToken(ctx context.Context, token string) OnePasswordWireStatus {
	trimmed := strings.TrimSpace(token)

	s.mu.Lock()
	if s.connectCancel != nil {
		s.connectCancel()
	}
	opCtx, cancel := context.WithCancel(ctx)
	s.connectCancel = cancel
	s.connecting = true
	s.connectSeq++
	seq := s.connectSeq
	s.errText = nil
	gen := s.generation
	s.mu.Unlock()
	defer cancel()

	// finish clears the connecting flag for this attempt only
	// (matched by sequence, not generation: a successful save
	// bumps the generation before finish runs).
	finish := func() {
		s.mu.Lock()
		if s.connectSeq == seq {
			s.connecting = false
			s.connectCancel = nil
		}
		s.mu.Unlock()
	}
	fail := func(err error) OnePasswordWireStatus {
		text := onePasswordConnectErrorText(err, trimmed)
		s.mu.Lock()
		if s.generation == gen {
			s.errText = &text
		}
		s.mu.Unlock()
		finish()
		return s.Status()
	}

	if trimmed == "" {
		return fail(errors.New("empty 1Password token"))
	}
	if s.store == nil {
		return fail(errors.New("onepassword: no token store wired"))
	}
	index, err := s.buildIndex(opCtx, trimmed)
	if err == nil && len(index.vaultNames) == 0 {
		err = ErrOnePasswordNoVault
	}
	if err != nil {
		return fail(err)
	}

	rec := OnePasswordRecord{Token: trimmed, AccountID: nil, ConnectedAt: s.now().UnixMilli()}
	s.mu.Lock()
	if s.generation != gen {
		s.mu.Unlock()
		finish()
		return s.Status()
	}
	if err := s.store.Save(opCtx, rec); err != nil {
		text := onePasswordConnectErrorText(err, trimmed)
		if s.generation == gen {
			s.errText = &text
		}
		s.mu.Unlock()
		finish()
		return s.Status()
	}
	s.generation++
	s.record = copyOnePasswordRecord(&rec)
	s.index = index
	s.errText = nil
	s.readErrText = nil
	s.mu.Unlock()
	finish()
	return s.Status()
}

// Disconnect drops the sealed token and every in-memory trace
// (Bun disconnect). It does not revoke the service-account
// token server-side — Bun does not either.
func (s *OnePasswordConnectorService) Disconnect(ctx context.Context) (OnePasswordWireStatus, error) {
	s.mu.Lock()
	if s.connectCancel != nil {
		s.connectCancel()
	}
	s.generation++
	s.connecting = false
	s.connectCancel = nil
	s.record = nil
	s.index = nil
	s.errText = nil
	s.readErrText = nil
	s.mu.Unlock()

	if s.store != nil {
		if err := s.store.Clear(ctx); err != nil {
			return s.Status(), err
		}
	}
	return s.Status(), nil
}

// onePasswordPassingErrorText maps transport-level failures the
// way Bun passingFailureText does (rate limit, unreachable).
// Returns "" when the error is none of those.
func onePasswordPassingErrorText(err error) string {
	var httpErr *OnePasswordHTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
		return onePasswordTextRequestLimit
	}
	message := err.Error()
	if onePasswordRateLimitRe.MatchString(message) {
		return onePasswordTextRequestLimit
	}
	if onePasswordUnreachableRe.MatchString(message) {
		return onePasswordTextUnreachable
	}
	return ""
}

// onePasswordConnectErrorText is Bun tokenConnectErrorText for
// the Go drivers: typed causes first, then passing failures,
// then token rejection, then a redacted unexpected-answer text.
func onePasswordConnectErrorText(err error, secrets ...string) string {
	if errors.Is(err, ErrOnePasswordCLIMissing) {
		return onePasswordTextCLIMissing
	}
	if errors.Is(err, ErrOnePasswordNoVault) {
		return onePasswordTextNoVault
	}
	var cliErr *OnePasswordCLIError
	if errors.As(err, &cliErr) {
		if cliErr.AppUnreachable {
			return onePasswordTextAppUnreachable
		}
		detail := onePasswordRedact(onePasswordLastLine(cliErr.Detail), secrets...)
		if detail == "" {
			detail = "1Password CLI failed"
		}
		return "The 1Password CLI failed: " + detail
	}
	var httpErr *OnePasswordHTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return onePasswordTextTokenRejected
		case http.StatusTooManyRequests:
			return onePasswordTextRequestLimit
		}
	}
	if text := onePasswordPassingErrorText(err); text != "" {
		return text
	}
	if onePasswordTokenRejectedRe.MatchString(err.Error()) {
		return onePasswordTextTokenRejected
	}
	detail := onePasswordRedact(onePasswordLastLine(err.Error()), secrets...)
	return "1Password sent an unexpected answer: " + detail
}

// onePasswordReadErrorText is Bun readErrorText (passing
// failures surface verbatim, other read failures get the
// disconnect-and-reconnect guidance), plus the Go-specific CLI
// absence so a missing binary is diagnosable from status.
func onePasswordReadErrorText(err error, secrets ...string) string {
	if errors.Is(err, ErrOnePasswordCLIMissing) {
		return onePasswordTextCLIMissing
	}
	if text := onePasswordPassingErrorText(err); text != "" {
		return text
	}
	return onePasswordTextReadFailed
}

// OnePasswordRoutes is the route table for
// onepassword-connector-v1 (route-onepassword-connector.ts):
// three admin POSTs. The Capability field lets the teamapi
// guard check the manifest once the coordinator declares the
// def; this package announces nothing on its own.
func OnePasswordRoutes(svc *OnePasswordConnectorService) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/onepassword/status", Capability: CapabilityOnePassword, Handler: onePasswordStatusHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/onepassword/connect", Capability: CapabilityOnePassword, Handler: onePasswordConnectHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/onepassword/disconnect", Capability: CapabilityOnePassword, Handler: onePasswordDisconnectHandler(svc), Admin: true},
	}
}

// WithOnePassword attaches the 1Password connector routes to
// the router (via WithConnectors, like the rest of the
// connectors package). It is the one-call alternative to
// appending OnePasswordRoutes(svc) inside Routes(): either
// wiring attaches the routes; announcing the capability is the
// coordinator's manifest line (see docs/lanes/onepassword.md).
func WithOnePassword(router *teamapi.Router, svc *OnePasswordConnectorService) {
	if router == nil || svc == nil {
		return
	}
	router.WithConnectors(OnePasswordRoutes(svc))
}

func onePasswordStatusHandler(svc *OnePasswordConnectorService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported("connectors unsupported")
		}
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(svc.Refresh(ctx))
	}
}

func onePasswordConnectHandler(svc *OnePasswordConnectorService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported("connectors unsupported")
		}
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		token, err := stringField(raw, "token", onePasswordTokenLimit)
		if err != nil {
			return teamapi.Result{}, err
		}
		if strings.TrimSpace(token) == "" {
			return teamapi.Result{}, errInvalid("token is required.")
		}
		return ok(svc.ConnectWithToken(ctx, token))
	}
}

func onePasswordDisconnectHandler(svc *OnePasswordConnectorService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if svc == nil {
			return teamapi.Result{}, errUnsupported("connectors unsupported")
		}
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		status, err := svc.Disconnect(ctx)
		if err != nil {
			return teamapi.Result{}, errHost("1Password disconnect failed")
		}
		return ok(status)
	}
}
