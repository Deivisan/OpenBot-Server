package connectors

import (
	"context"
	"errors"
	"time"
)

// Slack identify retry (Bun MessagingService.#startConnection,
// fork pin e65d5921e7): when identify fails with a transient error,
// Bun reports the connection "reconnecting" and restarts it after
// IDENTIFY_RETRY_MS (30s); the restart re-runs identify, so the
// retry is unbounded until it succeeds or the connection goes away.
// The retry timer is guarded by the live-connection identity: a
// restart or disconnect replaces the live entry, and the fired
// timer is a no-op (Bun checks #live.get(connectionId) === live);
// the transport's stop() clears it.
//
// An auth error is terminal instead. The Slack web API maps
// invalid_auth, not_authed, token_revoked, token_expired and
// account_inactive to MessagingConnectionError("invalid_token")
// (slack-web-api.ts AUTH_ERRORS), and #startConnection reports
// that state with no retry at all. not_a_bot_token is NOT in that
// set — Bun retries it too, so the Go host does the same.

// slackIdentifyRetryDelay is the Bun IDENTIFY_RETRY_MS: 30s between
// identify attempts after a transient failure.
const slackIdentifyRetryDelay = 30 * time.Second

// slackIdentifyAuthErrors is the Bun AUTH_ERRORS set
// (slack-web-api.ts): the Slack envelope codes that mean the token
// is dead, so identify must not be retried.
var slackIdentifyAuthErrors = map[string]struct{}{
	"invalid_auth":     {},
	"not_authed":       {},
	"token_revoked":    {},
	"token_expired":    {},
	"account_inactive": {},
}

// slackIdentifyRetry is one pending identify retry: the cancel stops
// the wait. The pointer is the entry's identity — the goroutine only
// clears the map slot when it still holds its own entry, so a newer
// retry scheduled in the meantime is never dropped.
type slackIdentifyRetry struct {
	cancel context.CancelFunc
}

// slackIdentifyTerminal reports whether an identify failure is a
// terminal auth error (Bun MessagingConnectionError): the token is
// dead and retrying cannot help. Every other failure — network,
// rate limit, not_a_bot_token, bots.info — is transient and retried.
func slackIdentifyTerminal(err error) bool {
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	_, terminal := slackIdentifyAuthErrors[apiErr.Code]
	return terminal
}

// handleSlackIdentifyFailure decides what a failed identify means
// for the connection (Bun #startConnection): a terminal auth error
// reports "invalid_token" with no retry, while any other failure
// reports "reconnecting" and arms the 30s retry. A failure with no
// Slack API or token to identify with is neither — Bun never starts
// the connection in that case, so the state is left alone and
// nothing is scheduled. Callers keep logging the failure themselves.
func (r *Registry) handleSlackIdentifyFailure(workspaceID string, err error) {
	if err != nil && slackIdentifyTerminal(err) {
		r.mu.Lock()
		if conn, ok := r.connections[PlatformSlack][workspaceID]; ok {
			conn.State = "invalid_token"
		}
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	api := r.SlackAPI
	_, hasToken := r.tokens[PlatformSlack][workspaceID]
	_, ok := r.connections[PlatformSlack][workspaceID]
	r.mu.Unlock()
	if err == nil || api == nil || !hasToken || !ok {
		return
	}
	r.scheduleSlackIdentifyRetry(workspaceID)
}

// scheduleSlackIdentifyRetry marks the connection "reconnecting"
// and starts the 30s retry loop for a workspace (Bun
// #startConnection). A pending retry for the same workspace is
// replaced first: at most one goroutine waits per workspace.
func (r *Registry) scheduleSlackIdentifyRetry(workspaceID string) {
	r.mu.Lock()
	conn, ok := r.connections[PlatformSlack][workspaceID]
	if !ok {
		r.mu.Unlock()
		return
	}
	conn.State = "reconnecting"
	r.cancelSlackIdentifyRetryLocked(workspaceID)
	ctx, cancel := context.WithCancel(context.Background())
	mine := &slackIdentifyRetry{cancel: cancel}
	if r.slackIdentifyRetries == nil {
		r.slackIdentifyRetries = map[string]*slackIdentifyRetry{}
	}
	r.slackIdentifyRetries[workspaceID] = mine
	r.mu.Unlock()
	go r.runSlackIdentifyRetry(ctx, workspaceID, mine)
}

// cancelSlackIdentifyRetry stops any pending identify retry for a
// workspace (disconnect, or a fresh identify that supersedes it).
// The goroutine exits on its own when its context is cancelled;
// nothing blocks on it.
func (r *Registry) cancelSlackIdentifyRetry(workspaceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelSlackIdentifyRetryLocked(workspaceID)
}

func (r *Registry) cancelSlackIdentifyRetryLocked(workspaceID string) {
	if retry, ok := r.slackIdentifyRetries[workspaceID]; ok {
		retry.cancel()
		delete(r.slackIdentifyRetries, workspaceID)
	}
}

// runSlackIdentifyRetry is the retry loop for one workspace: wait
// 30s, re-identify, and wait again on another transient failure
// (Bun #restart re-running #startConnection). It ends when identify
// succeeds, when the failure turns terminal, when the connection
// goes away or is disabled (Bun #restart only restarts enabled
// connections), or when its context is cancelled (disconnect, or a
// newer retry superseded it).
func (r *Registry) runSlackIdentifyRetry(ctx context.Context, workspaceID string, mine *slackIdentifyRetry) {
	defer func() {
		r.mu.Lock()
		if r.slackIdentifyRetries[workspaceID] == mine {
			delete(r.slackIdentifyRetries, workspaceID)
		}
		r.mu.Unlock()
	}()
	for {
		if err := r.slackIdentifySleepOrDefault(ctx, slackIdentifyRetryDelay); err != nil {
			return
		}
		r.mu.Lock()
		conn, ok := r.connections[PlatformSlack][workspaceID]
		enabled := ok && conn.Enabled
		r.mu.Unlock()
		if !ok || !enabled {
			return
		}
		if _, err := r.IdentifySlack(context.Background(), workspaceID); err == nil {
			return
		} else if slackIdentifyTerminal(err) {
			r.mu.Lock()
			if conn, ok := r.connections[PlatformSlack][workspaceID]; ok {
				conn.State = "invalid_token"
			}
			r.mu.Unlock()
			return
		} else if r.Logf != nil {
			r.Logf("slack identify for workspace=%s failed: %v", workspaceID, err)
		}
		// Transient failure again: the connection stays
		// "reconnecting" and the loop waits another 30s.
	}
}

// slackIdentifySleepOrDefault waits out the retry delay, cancelled
// by ctx. The seam lets tests drive the timer without sleeping 30s;
// the daemon leaves it nil.
func (r *Registry) slackIdentifySleepOrDefault(ctx context.Context, d time.Duration) error {
	if r.slackIdentifySleep != nil {
		return r.slackIdentifySleep(ctx, d)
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
