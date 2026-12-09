package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHub OAuth endpoints, mirroring the Bun host
// (src/main/github-device-flow.ts in the fork).
const (
	githubDeviceCodeURL  = "https://github.com/login/device/code"
	githubAccessTokenURL = "https://github.com/login/oauth/access_token"
	githubAPIBaseURL     = "https://api.github.com"

	// githubDeviceGrant is the device-code grant type.
	githubDeviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

	// githubRequestTimeout is the per-request timeout (Bun: 30s).
	githubRequestTimeout = 30 * time.Second

	// githubSlowDownStep is added to the poll interval on `slow_down`
	// (Bun: 5s).
	githubSlowDownStep = 5 * time.Second

	// githubDefaultInterval is the poll interval when the device-code
	// answer carries none (Bun: 5s, minimum 1s).
	githubDefaultInterval = 5 * time.Second
)

// DefaultGitHubAppID and DefaultGitHubAppSlug are the public OAuth app
// the Bun host uses (src/main/github-connector-config.ts in the fork).
// A client ID is not a secret: the device flow needs it in the request.
// Overridable with OPENBOT_GITHUB_CLIENT_ID / OPENBOT_GITHUB_APP_SLUG.
const (
	DefaultGitHubAppID   = "Iv23lik5pzHz70cb0RUL"
	DefaultGitHubAppSlug = "openbotgit"
)

// GitHubAppConfig is the OAuth app the device flow authenticates against.
type GitHubAppConfig struct {
	ClientID string
	Slug     string
}

// GitHubAppConfigFromEnv mirrors the Bun host: env override, else the
// compiled-in default. It returns nil when the resulting values fail the
// Bun host's validation (client ID alphanumerics/dots, slug lowercase
// with dashes), in which case the connector is unconfigured.
func GitHubAppConfigFromEnv(getenv func(string) string) *GitHubAppConfig {
	clientID := strings.TrimSpace(getenv("OPENBOT_GITHUB_CLIENT_ID"))
	if clientID == "" {
		clientID = DefaultGitHubAppID
	}
	slug := strings.TrimSpace(getenv("OPENBOT_GITHUB_APP_SLUG"))
	if slug == "" {
		slug = DefaultGitHubAppSlug
	}
	if !validGitHubClientID(clientID) || !validGitHubSlug(slug) {
		return nil
	}
	return &GitHubAppConfig{ClientID: clientID, Slug: slug}
}

func validGitHubClientID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.') {
			return false
		}
	}
	return true
}

func validGitHubSlug(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// FlowFailure names why a GitHub device flow failed, mirroring the Bun
// host's GitHubDeviceFlowFailure.
type FlowFailure string

const (
	FlowDenied             FlowFailure = "denied"
	FlowExpired            FlowFailure = "expired"
	FlowDeviceFlowDisabled FlowFailure = "device_flow_disabled"
	FlowClientUnknown      FlowFailure = "client_unknown"
	FlowRefreshRejected    FlowFailure = "refresh_rejected"
	FlowUnreachable        FlowFailure = "unreachable"
	FlowUnexpected         FlowFailure = "unexpected"
)

// FlowError is a GitHub device-flow failure: a machine-readable kind
// plus a human-readable message. Network failures map to unreachable;
// anything unrecognized maps to unexpected.
type FlowError struct {
	Failure FlowFailure
	Message string
}

func (e *FlowError) Error() string {
	return fmt.Sprintf("github device flow %s: %s", e.Failure, e.Message)
}

func flowError(failure FlowFailure, message string) *FlowError {
	return &FlowError{Failure: failure, Message: message}
}

// flowErrorForCode maps a GitHub OAuth error code to a FlowError,
// mirroring the Bun host's flowError.
func flowErrorForCode(code, description string) *FlowError {
	switch code {
	case "access_denied":
		return flowError(FlowDenied, "github authorization was denied")
	case "expired_token", "token_expired":
		return flowError(FlowExpired, "github device code expired")
	case "device_flow_disabled":
		return flowError(FlowDeviceFlowDisabled, "github device flow is disabled for this app")
	case "incorrect_client_credentials", "unauthorized_client":
		return flowError(FlowClientUnknown, "github client is unknown")
	case "bad_refresh_token":
		return flowError(FlowRefreshRejected, "github refresh token was rejected")
	default:
		detail := code
		if description != "" {
			detail += ": " + description
		}
		return flowError(FlowUnexpected, detail)
	}
}

// DeviceCode is one issued device-code grant: the secret device code
// (never logged, never returned to the app), the user code and
// verification URI the user is shown, and the expiry/poll interval.
type DeviceCode struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	ExpiresAt       time.Time
	Interval        time.Duration
}

// Expired reports whether the grant can no longer be polled.
func (d *DeviceCode) Expired(now time.Time) bool {
	return !now.Before(d.ExpiresAt)
}

// TokenSet is the token pair the device flow yields. Login and
// AvatarURL are the identity fetched for the token (or read from a
// Bun-written record); they are persisted with the token so a restart
// keeps the connected status shape without refetching.
type TokenSet struct {
	AccessToken           string     `json:"accessToken"`
	AccessTokenExpiresAt  *time.Time `json:"accessTokenExpiresAt,omitempty"`
	RefreshToken          string     `json:"refreshToken,omitempty"`
	RefreshTokenExpiresAt *time.Time `json:"refreshTokenExpiresAt,omitempty"`
	Login                 *string    `json:"login,omitempty"`
	AvatarURL             *string    `json:"avatarUrl,omitempty"`
}

// Expired reports whether the access token is past its expiry, when an
// expiry is known. A token with no known expiry is treated as live.
func (t *TokenSet) Expired(now time.Time) bool {
	return t.AccessTokenExpiresAt != nil && !now.Before(*t.AccessTokenExpiresAt)
}

// HTTPDoer is the minimal HTTP client the GitHub flow needs, so tests
// can inject an httptest transport. http.Client satisfies it.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// GitHubClient is the device-flow client: request a device code, poll
// for the token, refresh a token. Endpoints are fields so tests can
// point them at an httptest server; the zero value uses the real GitHub
// endpoints. ClientID comes from GitHubAppConfig.
type GitHubClient struct {
	ClientID string

	DeviceCodeURL  string
	AccessTokenURL string
	APIBaseURL     string

	// HTTP is the transport; nil uses a default client with the
	// 30s per-request timeout.
	HTTP HTTPDoer
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

func (c *GitHubClient) deviceCodeURL() string {
	if c.DeviceCodeURL != "" {
		return c.DeviceCodeURL
	}
	return githubDeviceCodeURL
}

func (c *GitHubClient) accessTokenURL() string {
	if c.AccessTokenURL != "" {
		return c.AccessTokenURL
	}
	return githubAccessTokenURL
}

func (c *GitHubClient) apiBaseURL() string {
	if c.APIBaseURL != "" {
		return c.APIBaseURL
	}
	return githubAPIBaseURL
}

func (c *GitHubClient) http() HTTPDoer {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: githubRequestTimeout}
}

func (c *GitHubClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// oauthAnswer is the decoded GitHub OAuth answer for both endpoints.
// Unknown fields are ignored; error fields carry the failure.
type oauthAnswer struct {
	Error                   string `json:"error"`
	ErrorDescription        string `json:"error_description"`
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               *int64 `json:"expires_in"`
	Interval                *int64 `json:"interval"`
	AccessToken             string `json:"access_token"`
	RefreshToken            string `json:"refresh_token"`
	RefreshTokenExpiresIn   *int64 `json:"refresh_token_expires_in"`
	TokenType               string `json:"token_type"`
	Scope                   string `json:"scope"`
}

// postForm posts a form to a GitHub OAuth endpoint and decodes the JSON
// answer. A transport error maps to unreachable; a body that is not a
// JSON object maps to unexpected with the HTTP status.
func (c *GitHubClient) postForm(ctx context.Context, endpoint string, fields map[string]string) (*oauthAnswer, error) {
	form := url.Values{}
	for k, v := range fields {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http().Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, flowError(FlowUnreachable, err.Error())
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	var answer oauthAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, flowError(FlowUnexpected, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	return &answer, nil
}

// RequestDeviceCode starts a device flow: it asks GitHub for a device
// code and returns the grant. The caller shows UserCode and
// VerificationURI to the user and polls with PollToken. The device code
// itself must never be logged or returned to the app.
func (c *GitHubClient) RequestDeviceCode(ctx context.Context) (*DeviceCode, error) {
	answer, err := c.postForm(ctx, c.deviceCodeURL(), map[string]string{
		"client_id": c.ClientID,
	})
	if err != nil {
		return nil, err
	}
	if answer.Error != "" {
		return nil, flowErrorForCode(answer.Error, answer.ErrorDescription)
	}
	if answer.DeviceCode == "" || answer.UserCode == "" ||
		!strings.HasPrefix(answer.VerificationURI, "https://") ||
		answer.ExpiresIn == nil {
		return nil, flowError(FlowUnexpected, "incomplete device code answer")
	}
	interval := githubDefaultInterval
	if answer.Interval != nil && *answer.Interval >= 1 {
		interval = time.Duration(*answer.Interval) * time.Second
	}
	return &DeviceCode{
		DeviceCode:      answer.DeviceCode,
		UserCode:        answer.UserCode,
		VerificationURI: answer.VerificationURI,
		ExpiresAt:       c.now().Add(time.Duration(*answer.ExpiresIn) * time.Second),
		Interval:        interval,
	}, nil
}

// PollToken waits for the user to authorize a device code and returns
// the token set. It mirrors the Bun host: wait the interval before each
// attempt, keep polling on `authorization_pending`, back off on
// `slow_down` (+5s, or the interval the server sent when larger), fail
// on expiry, denial, or any other error. A transport failure is
// unreachable and aborts the poll; context cancellation aborts it.
func (c *GitHubClient) PollToken(ctx context.Context, device *DeviceCode) (*TokenSet, error) {
	interval := device.Interval
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		if !c.now().Before(device.ExpiresAt) {
			return nil, flowError(FlowExpired, "github device code expired")
		}
		answer, err := c.postForm(ctx, c.accessTokenURL(), map[string]string{
			"client_id":   c.ClientID,
			"device_code": device.DeviceCode,
			"grant_type":  githubDeviceGrant,
		})
		if err != nil {
			return nil, err
		}
		switch answer.Error {
		case "":
			return tokenSetFromAnswer(answer, c.now())
		case "authorization_pending":
			continue
		case "slow_down":
			if answer.Interval != nil {
				if next := time.Duration(*answer.Interval) * time.Second; next > interval {
					interval = next
				}
			} else {
				interval += githubSlowDownStep
			}
			continue
		default:
			return nil, flowErrorForCode(answer.Error, answer.ErrorDescription)
		}
	}
}

// RefreshToken exchanges a refresh token for a new token set.
func (c *GitHubClient) RefreshToken(ctx context.Context, refreshToken string) (*TokenSet, error) {
	answer, err := c.postForm(ctx, c.accessTokenURL(), map[string]string{
		"client_id":     c.ClientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	})
	if err != nil {
		return nil, err
	}
	if answer.Error != "" {
		return nil, flowErrorForCode(answer.Error, answer.ErrorDescription)
	}
	return tokenSetFromAnswer(answer, c.now())
}

func tokenSetFromAnswer(answer *oauthAnswer, now time.Time) (*TokenSet, error) {
	if answer.AccessToken == "" {
		return nil, flowError(FlowUnexpected, "token answer without access_token")
	}
	set := &TokenSet{AccessToken: answer.AccessToken, RefreshToken: answer.RefreshToken}
	if answer.ExpiresIn != nil {
		at := now.Add(time.Duration(*answer.ExpiresIn) * time.Second)
		set.AccessTokenExpiresAt = &at
	}
	if answer.RefreshTokenExpiresIn != nil {
		at := now.Add(time.Duration(*answer.RefreshTokenExpiresIn) * time.Second)
		set.RefreshTokenExpiresAt = &at
	}
	return set, nil
}

// githubUser is the subset of GET /user the status shape needs.
type githubUser struct {
	Login     string `json:"login"`
	AvatarURL string `json:"avatar_url"`
}

// FetchUser returns the authenticated user's login and avatar URL.
func (c *GitHubClient) FetchUser(ctx context.Context, token string) (*githubUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBaseURL()+"/user", nil)
	if err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http().Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, flowError(FlowUnreachable, err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, flowError(FlowExpired, "github token is no longer valid")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, flowError(FlowUnexpected, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	var user githubUser
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&user); err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	return &user, nil
}

// githubRepository is one entry of GET /user/repos.
type githubRepository struct {
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
}

// FetchRepositories lists the authenticated user's repositories.
func (c *GitHubClient) FetchRepositories(ctx context.Context, token string) ([]githubRepository, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBaseURL()+"/user/repos?per_page=100", nil)
	if err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http().Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, flowError(FlowUnreachable, err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, flowError(FlowExpired, "github token is no longer valid")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, flowError(FlowUnexpected, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	var repos []githubRepository
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&repos); err != nil {
		return nil, flowError(FlowUnexpected, err.Error())
	}
	if repos == nil {
		repos = []githubRepository{}
	}
	return repos, nil
}
