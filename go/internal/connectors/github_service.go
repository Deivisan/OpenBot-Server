package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// GitHubStatus is the connectors-v1 github status shape: the same fields
// the Bun host returns (available, state, login, avatarUrl, userCode,
// verificationUri, error, installUrl, revokeUrl).
type GitHubStatus struct {
	Available       bool    `json:"available"`
	State           string  `json:"state"`
	Login           *string `json:"login"`
	AvatarURL       *string `json:"avatarUrl"`
	UserCode        *string `json:"userCode"`
	VerificationURI *string `json:"verificationUri"`
	Error           *string `json:"error"`
	InstallURL      *string `json:"installUrl"`
	RevokeURL       *string `json:"revokeUrl"`
}

// GitHubRepositories is the connectors-v1 repositories shape.
type GitHubRepositories struct {
	Repositories []GitHubRepository `json:"repositories"`
	Total        int                `json:"total"`
}

// GitHubRepository is one repository entry.
type GitHubRepository struct {
	FullName string `json:"fullName"`
	Private  bool   `json:"private"`
}

// TokenStore persists a GitHub token set. The host wires the file-backed
// store (FileTokenStore, obk1-sealed in userData); tests use the memory
// store. Load returns (nil, nil) when nothing is stored.
type TokenStore interface {
	LoadGitHubToken(ctx context.Context) (*TokenSet, error)
	SaveGitHubToken(ctx context.Context, tok *TokenSet) error
	DeleteGitHubToken(ctx context.Context) error
}

// MemoryTokenStore is an in-memory TokenStore for tests and for hosts
// that keep the token only for the process lifetime.
type MemoryTokenStore struct {
	mu  sync.Mutex
	tok *TokenSet
}

func (s *MemoryTokenStore) LoadGitHubToken(context.Context) (*TokenSet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok == nil {
		return nil, nil
	}
	cp := *s.tok
	return &cp, nil
}

func (s *MemoryTokenStore) SaveGitHubToken(_ context.Context, tok *TokenSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *tok
	s.tok = &cp
	return nil
}

func (s *MemoryTokenStore) DeleteGitHubToken(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tok = nil
	return nil
}

// FileTokenStore is the obk1-sealed TokenStore in userData. The file
// holds the token set as JSON sealed with the host cipher (0600).
//
// The store reads two files. The Go-native file
// (<userData>/github-connector.json) holds the token set as a sealed
// JSON string, written by SaveGitHubToken. The Bun file
// (<userData>/openbot-github-connector-v1.json) holds the Bun host's
// record: {"version": 1, "record": "<base64 of the obk1 envelope>"}
// (github-connector-store.ts, fork pin e65d5921e7). The envelope is
// the same obk1 cipher over the same <userData>/secret-storage.key,
// so this host opens Bun-written tokens directly — no migration step.
// The Go-native file wins when both exist: it is what the running
// host wrote last. Delete removes both, so a disconnect under Go
// cannot resurrect a Bun-written token on the next boot.
type FileTokenStore struct {
	cipher  *store.Cipher
	path    string
	bunPath string
}

// bunGitHubConnectorFile is the Bun host's GitHub record file in
// userData (packages/server-headless/src/main.ts:558, fork pin
// e65d5921e7).
const bunGitHubConnectorFile = "openbot-github-connector-v1.json"

// bunGitHubRecord is the Bun host's stored GitHub record
// (github-connector-store.ts): expiries are epoch milliseconds,
// login is always present, avatarUrl and the refresh token may be
// null. userId and mcpProxy have no Go counterpart and are dropped.
type bunGitHubRecord struct {
	AccessToken           string  `json:"accessToken"`
	AccessTokenExpiresAt  *int64  `json:"accessTokenExpiresAt"`
	RefreshToken          *string `json:"refreshToken"`
	RefreshTokenExpiresAt *int64  `json:"refreshTokenExpiresAt"`
	Login                 string  `json:"login"`
	AvatarURL             *string `json:"avatarUrl"`
}

// NewFileTokenStore builds the store for a userData dir. The cipher is
// the host's (created once at startup); the path is
// <userData>/github-connector.json.
func NewFileTokenStore(cipher *store.Cipher, userDataDir string) *FileTokenStore {
	return &FileTokenStore{
		cipher:  cipher,
		path:    filepath.Join(userDataDir, "github-connector.json"),
		bunPath: filepath.Join(userDataDir, bunGitHubConnectorFile),
	}
}

func (s *FileTokenStore) LoadGitHubToken(context.Context) (*TokenSet, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		var sealed string
		if err := json.Unmarshal(raw, &sealed); err != nil {
			return nil, err
		}
		opened, err := s.cipher.Open(sealed)
		if err != nil {
			return nil, err
		}
		var tok TokenSet
		if err := json.Unmarshal([]byte(opened), &tok); err != nil {
			return nil, err
		}
		return &tok, nil
	}
	return s.loadBunRecord()
}

// loadBunRecord reads the Bun host's GitHub record file. It returns
// (nil, nil) when the file does not exist; a present but unreadable
// record is an error, like a corrupt native file.
func (s *FileTokenStore) loadBunRecord() (*TokenSet, error) {
	raw, err := os.ReadFile(s.bunPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var envelope struct {
		Version int    `json:"version"`
		Record  string `json:"record"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Version != 1 {
		return nil, fmt.Errorf("github connector file version %d, want 1", envelope.Version)
	}
	opened, err := s.cipher.Open(envelope.Record)
	if err != nil {
		return nil, err
	}
	var rec bunGitHubRecord
	if err := json.Unmarshal([]byte(opened), &rec); err != nil {
		return nil, err
	}
	if rec.AccessToken == "" {
		return nil, errors.New("github connector file has no access token")
	}
	tok := &TokenSet{AccessToken: rec.AccessToken}
	if rec.AccessTokenExpiresAt != nil {
		t := time.UnixMilli(*rec.AccessTokenExpiresAt).UTC()
		tok.AccessTokenExpiresAt = &t
	}
	if rec.RefreshToken != nil {
		tok.RefreshToken = *rec.RefreshToken
	}
	if rec.RefreshTokenExpiresAt != nil {
		t := time.UnixMilli(*rec.RefreshTokenExpiresAt).UTC()
		tok.RefreshTokenExpiresAt = &t
	}
	if rec.Login != "" {
		login := rec.Login
		tok.Login = &login
	}
	tok.AvatarURL = rec.AvatarURL
	return tok, nil
}

func (s *FileTokenStore) SaveGitHubToken(_ context.Context, tok *TokenSet) error {
	plain, err := json.Marshal(tok)
	if err != nil {
		return err
	}
	sealed, err := s.cipher.Seal(string(plain))
	if err != nil {
		return err
	}
	return store.WriteJSONAtomic(s.path, sealed, 0600)
}

func (s *FileTokenStore) DeleteGitHubToken(context.Context) error {
	// Both files go: a Bun-written token left behind would be
	// reloaded on the next boot and resurrect the disconnect.
	for _, p := range []string{s.path, s.bunPath} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// GitHubService owns the GitHub connector state: the device-flow client,
// the stored token, the pending grant, and the cached user identity.
// It mirrors the Bun host's github-connector-service: status/connect/
// cancel/disconnect/repositories, with pages (installUrl/revokeUrl)
// from the app config. The service never opens a browser: the
// verification URI is returned to the app and only logged (see Log).
type GitHubService struct {
	client *GitHubClient
	app    *GitHubAppConfig
	store  TokenStore

	// Log receives log lines (verification URI included, device code
	// never). Nil discards.
	Log func(format string, args ...any)

	// Now returns the current time; nil uses time.Now.
	Now func() time.Time

	mu           sync.Mutex
	token        *TokenSet
	pending      *DeviceCode
	login        *string
	avatarURL    *string
	lastErr      *string
	pollCancel   context.CancelFunc
	pollRunning  bool
	pollRoot     context.Context
	pollRootStop context.CancelFunc
}

// NewGitHubService builds the service. app may be nil (connector
// unconfigured: every action answers disconnected/unsupported). store
// may be nil for a memory-only service.
func NewGitHubService(client *GitHubClient, app *GitHubAppConfig, tokenStore TokenStore) *GitHubService {
	if tokenStore == nil {
		tokenStore = &MemoryTokenStore{}
	}
	root, stop := context.WithCancel(context.Background())
	return &GitHubService{client: client, app: app, store: tokenStore, pollRoot: root, pollRootStop: stop}
}

// Shutdown cancels any running poll. The host calls it at teardown.
func (s *GitHubService) Shutdown() {
	s.pollRootStop()
}

func (s *GitHubService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *GitHubService) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

// Load restores a token persisted by an earlier run. A stored token
// past its expiry is refreshed when a refresh token exists; when the
// refresh fails the token is dropped and the service stays
// disconnected. The host calls it once at startup.
func (s *GitHubService) Load(ctx context.Context) error {
	tok, err := s.store.LoadGitHubToken(ctx)
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if tok.Expired(s.now()) && tok.RefreshToken != "" {
		refreshed, err := s.client.RefreshToken(ctx, tok.RefreshToken)
		if err != nil {
			_ = s.store.DeleteGitHubToken(ctx)
			return nil
		}
		tok = refreshed
		if err := s.store.SaveGitHubToken(ctx, tok); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.token = tok
	s.login = tok.Login
	s.avatarURL = tok.AvatarURL
	s.mu.Unlock()
	return nil
}

// Status returns the connectors-v1 github status shape.
func (s *GitHubService) Status() GitHubStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := GitHubStatus{
		Available: s.app != nil,
		State:     "disconnected",
	}
	if s.app != nil {
		install := fmt.Sprintf("https://github.com/apps/%s/installations/new", s.app.Slug)
		revoke := fmt.Sprintf("https://github.com/settings/connections/applications/%s", s.app.ClientID)
		st.InstallURL = &install
		st.RevokeURL = &revoke
	}
	switch {
	case s.pending != nil && !s.pending.Expired(s.now()):
		st.State = "pending"
		st.UserCode = &s.pending.UserCode
		st.VerificationURI = &s.pending.VerificationURI
	case s.token != nil && s.token.Expired(s.now()):
		st.State = "expired"
	case s.token != nil:
		st.State = "connected"
		st.Login = s.login
		st.AvatarURL = s.avatarURL
	}
	st.Error = s.lastErr
	return st
}

// Connect starts a device flow and returns the status carrying the user
// code and verification URI. It is idempotent while a grant is pending:
// a second call returns the same pending status. The verification URI
// is only logged; the host never opens it.
func (s *GitHubService) Connect(ctx context.Context) (GitHubStatus, error) {
	if s.app == nil {
		return GitHubStatus{}, errUnsupported("github connector is not configured on this host")
	}
	s.mu.Lock()
	if s.pending != nil && !s.pending.Expired(s.now()) {
		s.mu.Unlock()
		return s.Status(), nil
	}
	s.mu.Unlock()
	device, err := s.client.RequestDeviceCode(ctx)
	if err != nil {
		return GitHubStatus{}, err
	}
	s.mu.Lock()
	s.pending = device
	s.lastErr = nil
	s.mu.Unlock()
	s.logf("github device flow started: user code %s — open %s", device.UserCode, device.VerificationURI)
	return s.Status(), nil
}

// Cancel drops a pending device-code grant and returns the status.
func (s *GitHubService) Cancel() GitHubStatus {
	s.mu.Lock()
	s.pending = nil
	if s.pollCancel != nil {
		s.pollCancel()
		s.pollCancel = nil
		s.pollRunning = false
	}
	s.mu.Unlock()
	return s.Status()
}

// Disconnect deletes the stored token and returns the status. It also
// drops any pending device-code grant and its poll. There is no
// server-side revocation: the host holds no client secret, so the user
// revokes access through the revokeUrl the status carries.
func (s *GitHubService) Disconnect(ctx context.Context) (GitHubStatus, error) {
	if err := s.store.DeleteGitHubToken(ctx); err != nil {
		return GitHubStatus{}, err
	}
	s.mu.Lock()
	s.token = nil
	s.pending = nil
	s.login = nil
	s.avatarURL = nil
	s.lastErr = nil
	if s.pollCancel != nil {
		s.pollCancel()
		s.pollCancel = nil
		s.pollRunning = false
	}
	s.mu.Unlock()
	return s.Status(), nil
}

// StartPolling runs the device-code poll in the background until the
// user authorizes, the grant expires, the poll fails, or the service
// is shut down. It runs on the service's own background context, not
// the request context: the poll outlives the connect request. On
// success the token is stored and the user identity is fetched; on
// failure the error is recorded on the status. Only one poll runs at a
// time; a second call is a no-op.
func (s *GitHubService) StartPolling() {
	s.mu.Lock()
	if s.pollRunning || s.pending == nil {
		s.mu.Unlock()
		return
	}
	device := s.pending
	pollCtx, cancel := context.WithCancel(s.pollRoot)
	s.pollCancel = cancel
	s.pollRunning = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.pollRunning = false
			s.pollCancel = nil
			s.mu.Unlock()
		}()
		tok, err := s.client.PollToken(pollCtx, device)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			s.mu.Lock()
			if s.pending == device {
				s.pending = nil
			}
			msg := err.Error()
			s.lastErr = &msg
			s.mu.Unlock()
			return
		}
		if err := s.store.SaveGitHubToken(pollCtx, tok); err != nil {
			s.mu.Lock()
			msg := err.Error()
			s.lastErr = &msg
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		s.token = tok
		s.pending = nil
		s.lastErr = nil
		s.mu.Unlock()
		if user, err := s.client.FetchUser(pollCtx, tok.AccessToken); err == nil {
			s.mu.Lock()
			s.login = &user.Login
			s.avatarURL = &user.AvatarURL
			login, avatarURL := s.login, s.avatarURL
			s.mu.Unlock()
			// Persist the identity with the token so a restart keeps
			// the connected shape without refetching (same as a
			// Bun-written record, which carries login/avatarUrl).
			enriched := *tok
			enriched.Login = login
			enriched.AvatarURL = avatarURL
			if err := s.store.SaveGitHubToken(pollCtx, &enriched); err != nil {
				s.mu.Lock()
				msg := err.Error()
				s.lastErr = &msg
				s.mu.Unlock()
			}
		}
	}()
}

// Repositories lists the authenticated user's repositories. It needs a
// stored token; without one it answers an honest 400.
func (s *GitHubService) Repositories(ctx context.Context) (GitHubRepositories, error) {
	s.mu.Lock()
	tok := s.token
	s.mu.Unlock()
	if tok == nil {
		return GitHubRepositories{}, errUnsupported("github is not connected on this host")
	}
	if tok.Expired(s.now()) {
		return GitHubRepositories{}, errUnsupported("github token expired; reconnect to continue")
	}
	repos, err := s.client.FetchRepositories(ctx, tok.AccessToken)
	if err != nil {
		var fe *FlowError
		if errors.As(err, &fe) && fe.Failure == FlowExpired {
			s.mu.Lock()
			s.token = nil
			s.mu.Unlock()
			_ = s.store.DeleteGitHubToken(ctx)
			return GitHubRepositories{}, errUnsupported("github token expired; reconnect to continue")
		}
		return GitHubRepositories{}, err
	}
	out := GitHubRepositories{Repositories: make([]GitHubRepository, 0, len(repos)), Total: len(repos)}
	for _, r := range repos {
		out.Repositories = append(out.Repositories, GitHubRepository{FullName: r.FullName, Private: r.Private})
	}
	return out, nil
}
