// Check: Push (#17) — hermetic proof of the end-of-turn push wiring.
//
// Mirrors packages/server-headless/scripts/push-check.ts (fork, pin
// e65d5921e7): the compatibility announcement, the android registration
// round-trip into the flat JSON store, exactly one relay send per completed
// turn, and the failure path (send fails -> retried -> logged). No network,
// no FCM; the relay is a stub closure. The check drives the service
// directly via NotifyTurnCompleted — the event subscription/wiring that
// calls it when a turn completes belongs to the daemon integration.
//
// ASSUMED INTERFACE (package internal/push — does not exist yet at this
// base; written by a parallel lane — the coordinator adjusts this check at
// merge time if the real API differs):
//
//	const Capability = "push-notifications-android-v1"
//
//	type Registration struct {
//		ServerID   string
//		Token      string
//		Secret     string
//		Locale     string
//		Away       bool
//		Level      string // "all" | ...
//		MutedUntil *string
//		Preview    bool
//		Sound      string
//	}
//
//	func NewStore(path string) (*Store, error)
//	func (s *Store) Load() error
//	func (s *Store) Save() error
//	func (s *Store) Register(r Registration) error
//	func (s *Store) Registrations() []Registration
//
//	type SendRequest struct { Platform, AgentID, ThreadID, TurnID string }
//	type SendFunc func(ctx context.Context, req SendRequest) error
//
//	func NewService(store *Store, send SendFunc, logger *log.Logger, opts ...Option) (*Service, error)
//	func WithRetryDelays(d ...time.Duration) Option
//	  // Retry delays for the failure path. The production default mirrors
//	  // the Bun service (10s + 60s); the check passes tiny delays so the
//	  // 3-attempt behavior is verified in milliseconds instead of ~75s.
//	func (s *Service) NotifyTurnCompleted(ctx context.Context, agentID, threadID, turnID string) error
//	  // Sends exactly one relay push on success. On send failure it
//	  // retries (3 attempts total, initial + 2 retries) and then logs
//	  // the failure ("Push notification was not sent") and returns nil —
//	  // the turn already completed; the failure is observable via the
//	  // log and the attempt count, not via the returned error.
//
// The HTTP half of the Bun check (GET /v1/compatibility + POST
// /v1/push-notifications/android-registration over loopback) is NOT covered
// here — the P3 routes are not wired yet; it belongs to the remote-e2e /
// integration gate. The capability name is asserted in-process via the
// Capability constant.
package checks_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// errRelayDown is the stub relay's failure: the central relay is
// unreachable. The service must retry and then log it, never crash.
var errRelayDown = errors.New("relay unavailable")

func TestCheckPush(t *testing.T) {
	ctx := context.Background()
	work := newScratchDir(t)
	serverID := "push-check-server"
	agentID := "push-check-agent"
	threadID := "push-check-thread"

	t.Run("capability announced", func(t *testing.T) {
		if push.Capability != "push-notifications-android-v1" {
			t.Fatalf("push.Capability = %q, want %q", push.Capability, "push-notifications-android-v1")
		}
	})

	storePath := filepath.Join(work, "openbot-push-notifications-v1.json")
	store, err := push.NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Load(); err != nil {
		t.Fatalf("Store.Load: %v", err)
	}

	// Android registration. This is setup for the send subtests (the
	// service sends to registered devices), so it runs in the parent body.
	reg := push.Registration{
		ServerID: serverID,
		Token:    randomToken(t, 48),
		Secret:   randomToken(t, 32),
		Locale:   "en",
		Away:     true,
		Level:    "all",
		Preview:  false,
		Sound:    "default",
	}
	if err := store.Register(reg); err != nil {
		t.Fatalf("android registration (Register): %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("Store.Save: %v", err)
	}
	data, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read store file: %v", err)
	}
	if !json.Valid(data) {
		t.Fatalf("store file is not valid JSON: %q", string(data))
	}
	if got := len(store.Registrations()); got != 1 {
		t.Fatalf("Registrations() = %d, want 1", got)
	}

	// Happy path: host identity present -> one relay send per completed turn.
	t.Run("turn-completed sends exactly one relay push", func(t *testing.T) {
		var sends int
		var platforms []string
		logger, _ := captureLogger()
		svc, err := push.NewService(store, func(_ context.Context, req push.SendRequest) error {
			sends++
			platforms = append(platforms, req.Platform)
			return nil
		}, logger)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if err := svc.NotifyTurnCompleted(ctx, agentID, threadID, "push-check-turn"); err != nil {
			t.Fatalf("NotifyTurnCompleted: %v", err)
		}
		if sends != 1 {
			t.Fatalf("relay sends = %d, want exactly 1", sends)
		}
		if len(platforms) != 1 || platforms[0] != "android" {
			t.Fatalf("relay platforms = %v, want [android]", platforms)
		}
	})

	// Failure path: relay unavailable -> 3 attempts, then logged.
	t.Run("failure retries then logs", func(t *testing.T) {
		var attempts int
		logger, logBuf := captureLogger()
		svc, err := push.NewService(store, func(_ context.Context, _ push.SendRequest) error {
			attempts++
			return errRelayDown
		}, logger, push.WithRetryDelays(time.Millisecond, 2*time.Millisecond))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if err := svc.NotifyTurnCompleted(ctx, agentID, threadID, "push-check-turn-fail"); err != nil {
			t.Fatalf("NotifyTurnCompleted (failure path) returned error: %v (want nil; failure is logged, not returned)", err)
		}
		if attempts != 3 {
			t.Fatalf("failed send attempted %d times, want 3", attempts)
		}
		if !strings.Contains(strings.ToLower(logBuf.String()), "not sent") {
			t.Fatalf("failure was not logged (log=%q, want it to contain %q)", logBuf.String(), "not sent")
		}
	})
}
