package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Slack Web API client, minimal: only auth.revoke, the one call the
// host makes outside a driver. Bun reference (pin e65d5921e7):
// SlackWebApi.call("auth.revoke") in disconnectSlackWorkspace
// (src/backend/messaging/messaging-service.ts:743), implemented in
// src/backend/messaging/slack/slack-web-api.ts. The driver calls
// (bots.info, chat.postMessage, conversations.history, ...) belong
// to a Slack driver this host does not have yet; this client does
// not grow into one.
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

// SlackWebAPI is a minimal Slack Web API client: auth.revoke only.
type SlackWebAPI struct {
	httpClient *http.Client
	baseURL    string
	// sleep waits between 429 retries; nil uses a context-aware
	// time.Sleep. Tests inject a fake to stay hermetic and fast.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewSlackWebAPI builds the client against https://slack.com.
func NewSlackWebAPI() *SlackWebAPI {
	return &SlackWebAPI{
		httpClient: &http.Client{
			Timeout: slackAPIRevocationTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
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

// RevokeToken revokes a Slack bot token (auth.revoke). It returns a
// *SlackAPIError when Slack answers ok:false (including the
// already-revoked token_revoked — the caller treats every revoke
// failure as best-effort) and a wrapped error when the request
// itself fails. The token never appears in the returned error.
func (c *SlackWebAPI) RevokeToken(ctx context.Context, token string) error {
	const method = "auth.revoke"
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/"+method, strings.NewReader(""))
		if err != nil {
			return fmt.Errorf("slack %s: %w", method, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("slack %s: %w", method, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, slackAPIEnvelopeMaxBytes))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("slack %s: %w", method, readErr)
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < slackAPIMaxRateLimitRetries {
			if err := c.sleepOrDefault(ctx, retryAfter(resp.Header.Get("Retry-After"))); err != nil {
				return fmt.Errorf("slack %s: %w", method, err)
			}
			continue
		}
		var envelope struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return &SlackAPIError{Method: method, Code: fmt.Sprintf("http_%d", resp.StatusCode)}
		}
		if !envelope.OK {
			code := envelope.Error
			if code == "" {
				code = fmt.Sprintf("http_%d", resp.StatusCode)
			}
			return &SlackAPIError{Method: method, Code: code}
		}
		return nil
	}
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
