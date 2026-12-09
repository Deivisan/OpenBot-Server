package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Slack Web API client: auth.revoke plus the generic Call the
// Slack driver uses (Bun SlackWebApi.call in
// src/backend/messaging/slack/slack-web-api.ts). The driver itself
// (chat.postMessage, reactions, buttons) lives in slack_driver.go;
// this file stays the wire client: form POST, envelope, 429 retry.
//
// Wire shape (Bun #send): POST {origin}/api/auth.revoke with an
// empty form body, Authorization: Bearer <token>, content-type
// application/x-www-form-urlencoded; charset=utf-8, and redirects
// are an error. The JSON envelope answers {ok: true} or
// {ok: false, error: <code>}; a non-ok envelope is a SlackAPIError
// carrying the code (or http_<status> when the envelope has none).
// A 429 retries up to 3 times, waiting max(1, Retry-After) seconds
// — the same as Bun (RATE_LIMIT_RETRIES = 3). The token never
// appears in an error or a log: it travels only in the Authorization
// header.
const slackAPIBaseURL = "https://slack.com"

// slackAPIRevocationTimeout bounds a best-effort revoke. Bun sets no
// explicit timeout on the fetch; the Go client bounds the call so a
// hung Slack cannot stall a disconnect.
const slackAPIRevocationTimeout = 10 * time.Second

const slackAPIMaxRateLimitRetries = 3

const slackAPIEnvelopeMaxBytes = 64 << 10

// SlackAPIError is the Bun SlackApiError: "Slack <method> failed:
// <code>".
type SlackAPIError struct {
	Method string
	Code   string
}

func (e *SlackAPIError) Error() string {
	return fmt.Sprintf("Slack %s failed: %s", e.Method, e.Code)
}

// ErrSlackFileTooLarge reports a Slack file download that exceeded
// maxBytes (Bun too_large, from the content-length header or from
// the streamed byte count).
var ErrSlackFileTooLarge = errors.New("slack file exceeds the size limit")

// slackDownloadRedirectLimit is how many redirects a file download
// follows (Bun REDIRECT_LIMIT = 3 in slack-web-api.ts).
const slackDownloadRedirectLimit = 3

// SlackWebAPI is a minimal Slack Web API client: auth.revoke only.
type SlackWebAPI struct {
	httpClient *http.Client
	// downloadClient performs file downloads: no total timeout —
	// Bun's download fetch has none either (the caller's context
	// bounds it) — and redirects are manual, like the API client.
	// Nil falls back to httpClient (test fixtures that build the
	// struct literally).
	downloadClient *http.Client
	baseURL        string
	// sleep waits between 429 retries; nil uses a context-aware
	// time.Sleep. Tests inject a fake to stay hermetic and fast.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewSlackWebAPI builds the client against https://slack.com.
func NewSlackWebAPI() *SlackWebAPI {
	redirectManual := func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &SlackWebAPI{
		httpClient: &http.Client{
			Timeout:       slackAPIRevocationTimeout,
			CheckRedirect: redirectManual,
		},
		downloadClient: &http.Client{
			CheckRedirect: redirectManual,
		},
		baseURL: slackAPIBaseURL,
	}
}

func (c *SlackWebAPI) sleepOrDefault(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Call performs one Slack Web API call (Bun SlackWebApi.call in
// src/backend/messaging/slack/slack-web-api.ts): POST
// {origin}/api/{method} with a form body (string params as-is,
// other values JSON-encoded), Authorization: Bearer <token>, and
// redirects are an error. The JSON envelope answers {ok: true} or
// {ok: false, error: <code>}; a non-ok envelope is a
// *SlackAPIError carrying the code (or http_<status> when the
// envelope has none), and an unreadable envelope is http_<status>.
// A 429 retries up to 3 times, waiting max(1, Retry-After)
// seconds — the same as Bun (RATE_LIMIT_RETRIES = 3). The token
// never appears in the returned error: it travels only in the
// Authorization header. Params are nil for methods that take none.
func (c *SlackWebAPI) Call(ctx context.Context, token, method string, params map[string]any) (map[string]any, error) {
	envelope, _, err := c.callRaw(ctx, token, method, params)
	return envelope, err
}

// AuthTest runs auth.test and reports the granted scopes (Bun
// SlackWebApi.authTest): the payload carries team_id, user_id and
// bot_id, and the scopes ride the x-oauth-scopes response header
// (comma-separated). The header is why this is not Call: Call
// discards response headers.
func (c *SlackWebAPI) AuthTest(ctx context.Context, token string) (map[string]any, []string, error) {
	envelope, header, err := c.callRaw(ctx, token, "auth.test", nil)
	if err != nil {
		return nil, nil, err
	}
	var scopes []string
	for _, scope := range strings.Split(header.Get("X-Oauth-Scopes"), ",") {
		if scope = strings.TrimSpace(scope); scope != "" {
			scopes = append(scopes, scope)
		}
	}
	return envelope, scopes, nil
}

// callRaw is Call plus the response headers (AuthTest needs them).
func (c *SlackWebAPI) callRaw(ctx context.Context, token, method string, params map[string]any) (map[string]any, http.Header, error) {
	form := url.Values{}
	for key, value := range params {
		if value == nil {
			continue
		}
		if s, ok := value.(string); ok {
			form.Set(key, s)
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, nil, fmt.Errorf("slack %s: %w", method, err)
		}
		form.Set(key, string(encoded))
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/"+method, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, nil, fmt.Errorf("slack %s: %w", method, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("slack %s: %w", method, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, slackAPIEnvelopeMaxBytes))
		header := resp.Header
		resp.Body.Close()
		if readErr != nil {
			return nil, nil, fmt.Errorf("slack %s: %w", method, readErr)
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < slackAPIMaxRateLimitRetries {
			if err := c.sleepOrDefault(ctx, retryAfter(resp.Header.Get("Retry-After"))); err != nil {
				return nil, nil, fmt.Errorf("slack %s: %w", method, err)
			}
			continue
		}
		var envelope map[string]any
		if err := json.Unmarshal(body, &envelope); err != nil {
			return nil, nil, &SlackAPIError{Method: method, Code: fmt.Sprintf("http_%d", resp.StatusCode)}
		}
		ok, _ := envelope["ok"].(bool)
		if !ok {
			code, _ := envelope["error"].(string)
			if code == "" {
				code = fmt.Sprintf("http_%d", resp.StatusCode)
			}
			return nil, nil, &SlackAPIError{Method: method, Code: code}
		}
		return envelope, header, nil
	}
}

// RevokeToken revokes a Slack bot token (auth.revoke). It returns a
// *SlackAPIError when Slack answers ok:false (including the
// already-revoked token_revoked — the caller treats every revoke
// failure as best-effort) and a wrapped error when the request
// itself fails. The token never appears in the returned error.
func (c *SlackWebAPI) RevokeToken(ctx context.Context, token string) error {
	_, err := c.Call(ctx, token, "auth.revoke", nil)
	return err
}

// Download fetches one Slack file (Bun SlackWebApi.download in
// src/backend/messaging/slack/slack-web-api.ts): a direct GET of
// the file's url_private_download with Authorization: Bearer
// <token> — it does NOT go through the Signal relay (unlike the
// Telegram download, which has no direct URL). The destination is
// written 0600 and removed on any error. The token never appears
// in the returned error: it travels only in the Authorization
// header.
//
// Trust (Bun #trusted): with the default origin only https URLs
// on slack.com or *.slack.com are fetched; with a custom origin
// (tests) only URLs of that same origin. Redirects are followed
// manually, up to 3, and each hop is re-trusted; a missing
// Location or a fourth redirect is a redirect error. A non-2xx
// status is http_<status>; a content-length above maxBytes, or
// more than maxBytes streamed, is ErrSlackFileTooLarge. There is
// no 429 retry: Bun's download does not retry either.
func (c *SlackWebAPI) Download(ctx context.Context, token, rawURL, dest string, maxBytes int64) error {
	client := c.downloadClient
	if client == nil {
		client = c.httpClient
	}
	current := rawURL
	for redirects := 0; ; redirects++ {
		if !c.trustedSlackURL(current) {
			return &SlackAPIError{Method: "files.download", Code: "untrusted_file_url"}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return fmt.Errorf("slack files.download: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("slack files.download: %w", err)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if location == "" || redirects >= slackDownloadRedirectLimit {
				return &SlackAPIError{Method: "files.download", Code: "redirect"}
			}
			next, err := url.Parse(location)
			if err != nil {
				return &SlackAPIError{Method: "files.download", Code: "redirect"}
			}
			base, err := url.Parse(current)
			if err != nil {
				return &SlackAPIError{Method: "files.download", Code: "redirect"}
			}
			current = base.ResolveReference(next).String()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Body == nil {
			_ = resp.Body.Close()
			return &SlackAPIError{Method: "files.download", Code: fmt.Sprintf("http_%d", resp.StatusCode)}
		}
		if length := resp.Header.Get("Content-Length"); length != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(length), 10, 64); err == nil && n > maxBytes {
				_ = resp.Body.Close()
				// A pre-existing dest is removed on any error,
				// like the streaming path below.
				_ = os.Remove(dest)
				return ErrSlackFileTooLarge
			}
		}
		err = c.downloadBody(resp.Body, dest, maxBytes)
		_ = resp.Body.Close()
		return err
	}
}

// downloadBody streams one response body into dest (0600),
// removing dest on any error. More than maxBytes streamed is
// ErrSlackFileTooLarge.
func (c *SlackWebAPI) downloadBody(body io.Reader, dest string, maxBytes int64) error {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("slack files.download: %w", err)
	}
	var received int64
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > maxBytes {
				_ = f.Close()
				_ = os.Remove(dest)
				return ErrSlackFileTooLarge
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				_ = os.Remove(dest)
				return fmt.Errorf("slack files.download: %w", werr)
			}
		}
		if err != nil {
			_ = f.Close()
			if err == io.EOF {
				return nil
			}
			_ = os.Remove(dest)
			return fmt.Errorf("slack files.download: %w", err)
		}
	}
}

// UploadBytes POSTs file bytes to a Slack upload URL (Bun
// SlackWebApi.uploadBytes in
// src/backend/messaging/slack/slack-web-api.ts): the upload URL
// comes from files.getUploadURLExternal, the body is the raw bytes
// with the MIME type (or application/octet-stream) as the
// content-type, and a redirect is an error. A non-2xx status is a
// *SlackAPIError with http_<status> (Bun SlackApiError("files",
// "http_<status>") — the method is "files.upload" here, matching
// the Call error shape). There is no 429 retry: Bun's uploadBytes
// is a plain fetch, not the retrying call path. The URL follows
// the same trust rule as downloads (Bun #trusted covers both).
func (c *SlackWebAPI) UploadBytes(ctx context.Context, uploadURL string, data []byte, mimeType string) error {
	if !c.trustedSlackURL(uploadURL) {
		return &SlackAPIError{Method: "files.upload", Code: "untrusted_upload_url"}
	}
	client := c.downloadClient
	if client == nil {
		client = c.httpClient
	}
	contentType := mimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("slack files.upload: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("slack files.upload: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &SlackAPIError{Method: "files.upload", Code: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	return nil
}

// trustedSlackURL reports whether a Slack URL may be fetched (Bun
// SlackWebApi.#trusted): with the default origin only https
// slack.com / *.slack.com; with a custom origin only URLs of that
// same origin. It guards both downloads and upload URLs — Bun's
// #trusted covers both paths.
func (c *SlackWebAPI) trustedSlackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if c.baseURL != slackAPIBaseURL {
		origin, err := url.Parse(c.baseURL)
		if err != nil {
			return false
		}
		return u.Scheme == origin.Scheme && u.Host == origin.Host
	}
	return u.Scheme == "https" && (u.Host == "slack.com" || strings.HasSuffix(u.Host, ".slack.com"))
}

// retryAfter parses a Retry-After header in seconds, clamped to at
// least 1s (Bun: Math.max(1, retry-after) * 1000).
func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 1 {
		return time.Second
	}
	return time.Duration(seconds) * time.Second
}
