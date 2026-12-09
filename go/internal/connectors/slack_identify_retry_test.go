package connectors

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slackIdentifyFlakyFixture answers auth.test with a failure for
// the first failCalls calls, then with a valid bot payload;
// bots.info always answers a valid app id. It returns the fixture
// and the count of auth.test calls so far.
func slackIdentifyFlakyFixture(t *testing.T, failCalls int, failBody string) (*slackAPIFixture, *atomic.Int32) {
	t.Helper()
	var authCalls atomic.Int32
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/api/auth.test":
			if int(authCalls.Add(1)) <= failCalls {
				writeSlackJSON(w, http.StatusOK, failBody)
				return
			}
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"team_id":"T123","user_id":"Ubot","bot_id":"B123","team":"Acme"}`)
		case "/api/bots.info":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`)
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
		}
	})
	return f, &authCalls
}

// slackIdentifySleepGate is a controllable retry timer: the wait
// blocks until release is closed (or ctx is cancelled), and records
// every delay it was asked for.
type slackIdentifySleepGate struct {
	mu      sync.Mutex
	waits   []time.Duration
	release chan struct{}
}

func newSlackIdentifySleepGate() *slackIdentifySleepGate {
	return &slackIdentifySleepGate{release: make(chan struct{})}
}

func (g *slackIdentifySleepGate) sleep(ctx context.Context, d time.Duration) error {
	g.mu.Lock()
	g.waits = append(g.waits, d)
	release := g.release
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-release:
		return nil
	}
}

func (g *slackIdentifySleepGate) delays() []time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]time.Duration(nil), g.waits...)
}

func slackIdentifyConnState(r *Registry, workspaceID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if conn, ok := r.connections[PlatformSlack][workspaceID]; ok {
		return conn.State
	}
	return ""
}

func slackIdentifyRetryPending(r *Registry, workspaceID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.slackIdentifyRetries[workspaceID]
	return ok
}

func TestSlackIdentifyRetryAfterTransientFailure(t *testing.T) {
	f, authCalls := slackIdentifyFlakyFixture(t, 1, `{"ok":false,"error":"ratelimited"}`)
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	gate := newSlackIdentifySleepGate()
	r.slackIdentifySleep = gate.sleep
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the transient failure")
	} else {
		r.handleSlackIdentifyFailure(testSlackTeamID, err)
	}
	// The failure is reported "reconnecting" and a retry waits.
	if got := slackIdentifyConnState(r, testSlackTeamID); got != "reconnecting" {
		t.Fatalf("connection state = %q, want reconnecting", got)
	}
	if !slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("no retry pending after a transient identify failure")
	}
	// Releasing the timer re-identifies: the fixture answers now.
	close(gate.release)
	waitFor(t, func() bool {
		return slackIdentifyConnState(r, testSlackTeamID) == "connected" && r.slackBotID(testSlackTeamID) == "B123"
	})
	if got := authCalls.Load(); got != 2 {
		t.Fatalf("auth.test calls = %d, want 2 (failed identify + retry)", got)
	}
	if delays := gate.delays(); len(delays) != 1 || delays[0] != 30*time.Second {
		t.Fatalf("retry delays = %v, want one 30s wait", delays)
	}
	if slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("retry still pending after a successful re-identify")
	}
}

func TestSlackIdentifyRetryTerminalAuthError(t *testing.T) {
	for _, code := range []string{"invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive"} {
		t.Run(code, func(t *testing.T) {
			f := slackIdentifyFixture(t,
				`{"ok":false,"error":"`+code+`"}`,
				`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
				"")
			r := slackIdentifyRegistry(t, f)
			r.Logf = func(string, ...any) {}
			r.slackIdentifySleep = func(context.Context, time.Duration) error {
				t.Errorf("sleep called for a terminal auth error")
				return nil
			}
			if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
				t.Fatalf("IdentifySlack error = nil, want the %s failure", code)
			} else {
				r.handleSlackIdentifyFailure(testSlackTeamID, err)
			}
			if got := slackIdentifyConnState(r, testSlackTeamID); got != "invalid_token" {
				t.Fatalf("connection state = %q, want invalid_token", got)
			}
			if slackIdentifyRetryPending(r, testSlackTeamID) {
				t.Fatalf("retry pending after a terminal auth error")
			}
		})
	}
}

func TestSlackIdentifyRetryNotABotTokenRetries(t *testing.T) {
	// not_a_bot_token is NOT a Bun AUTH_ERRORS code, so Bun retries
	// it — and so does the Go host.
	f := slackIdentifyFixture(t,
		`{"ok":true,"team_id":"T123","user_id":"Ubot","team":"Acme"}`,
		`{"ok":true,"bot":{"id":"B123","app_id":"A999"}}`,
		"")
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	gate := newSlackIdentifySleepGate()
	r.slackIdentifySleep = gate.sleep
	_, err := r.IdentifySlack(context.Background(), testSlackTeamID)
	if err == nil {
		t.Fatalf("IdentifySlack error = nil, want not_a_bot_token")
	}
	r.handleSlackIdentifyFailure(testSlackTeamID, err)
	if got := slackIdentifyConnState(r, testSlackTeamID); got != "reconnecting" {
		t.Fatalf("connection state = %q, want reconnecting", got)
	}
	if !slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("no retry pending after not_a_bot_token")
	}
	r.cancelSlackIdentifyRetry(testSlackTeamID)
}

func TestSlackIdentifyRetryRepeatsUntilSuccess(t *testing.T) {
	f, authCalls := slackIdentifyFlakyFixture(t, 2, `{"ok":false,"error":"ratelimited"}`)
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	// The timer returns at once: the loop spins through its
	// retries until the fixture answers, with no real waiting.
	r.slackIdentifySleep = func(context.Context, time.Duration) error { return nil }
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the transient failure")
	} else {
		r.handleSlackIdentifyFailure(testSlackTeamID, err)
	}
	waitFor(t, func() bool {
		return slackIdentifyConnState(r, testSlackTeamID) == "connected" && authCalls.Load() == 3
	})
	if slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("retry still pending after the re-identify succeeded")
	}
}

func TestSlackIdentifyRetryStopsOnDisconnect(t *testing.T) {
	f, authCalls := slackIdentifyFlakyFixture(t, 100, `{"ok":false,"error":"ratelimited"}`)
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	gate := newSlackIdentifySleepGate()
	r.slackIdentifySleep = gate.sleep
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the transient failure")
	} else {
		r.handleSlackIdentifyFailure(testSlackTeamID, err)
	}
	if !slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("no retry pending after a transient identify failure")
	}
	if err := r.Disconnect(context.Background(), PlatformSlack, testSlackTeamID); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	// The wait is cancelled at once: the goroutine exits without
	// another identify attempt, and the learned ids go with the
	// connection.
	waitFor(t, func() bool { return !slackIdentifyRetryPending(r, testSlackTeamID) })
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("auth.test calls = %d, want 1: no retry after disconnect", got)
	}
	if got := r.slackBotID(testSlackTeamID); got != "" {
		t.Fatalf("stored bot id = %q, want none after disconnect", got)
	}
}

func TestSlackIdentifyRetryCancelledByFreshIdentify(t *testing.T) {
	f, authCalls := slackIdentifyFlakyFixture(t, 1, `{"ok":false,"error":"ratelimited"}`)
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	gate := newSlackIdentifySleepGate()
	r.slackIdentifySleep = gate.sleep
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the transient failure")
	} else {
		r.handleSlackIdentifyFailure(testSlackTeamID, err)
	}
	if !slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("no retry pending after a transient identify failure")
	}
	// A fresh identify succeeds while the retry waits: it cancels
	// the wait, so no further attempt ever runs.
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err != nil {
		t.Fatalf("fresh IdentifySlack: %v", err)
	}
	if slackIdentifyRetryPending(r, testSlackTeamID) {
		t.Fatalf("retry still pending after a fresh identify succeeded")
	}
	close(gate.release)
	time.Sleep(50 * time.Millisecond)
	if got := authCalls.Load(); got != 2 {
		t.Fatalf("auth.test calls = %d, want 2: the cancelled retry never ran", got)
	}
}

func TestSlackIdentifyRetrySkipsDisabled(t *testing.T) {
	f, authCalls := slackIdentifyFlakyFixture(t, 100, `{"ok":false,"error":"ratelimited"}`)
	r := slackIdentifyRegistry(t, f)
	r.Logf = func(string, ...any) {}
	gate := newSlackIdentifySleepGate()
	r.slackIdentifySleep = gate.sleep
	if _, err := r.IdentifySlack(context.Background(), testSlackTeamID); err == nil {
		t.Fatalf("IdentifySlack error = nil, want the transient failure")
	} else {
		r.handleSlackIdentifyFailure(testSlackTeamID, err)
	}
	if err := r.SetEnabled(PlatformSlack, testSlackTeamID, false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	// The wait is released, but the loop finds the workspace
	// disabled and exits without another attempt (Bun #restart
	// only restarts enabled connections).
	close(gate.release)
	waitFor(t, func() bool { return !slackIdentifyRetryPending(r, testSlackTeamID) })
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("auth.test calls = %d, want 1: no retry for a disabled workspace", got)
	}
}
