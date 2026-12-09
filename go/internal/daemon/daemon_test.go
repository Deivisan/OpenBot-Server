package daemon

import (
	"context"
	"encoding/json"
	"testing"
)

// TestNewWiresProducers builds a daemon in a temp userData dir and
// checks the router state: the guard passes, session-settings and the
// four turn-driver capabilities are the newly announced ones, both
// connector capabilities are announced (the service is wired), and
// the push registration routes are served (401 without a peer
// context — the bridge supplies it) instead of 404.
func TestNewWiresProducers(t *testing.T) {
	d, err := New(Config{Version: "0.0.1-test", UserData: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer d.Close()

	router := d.Router()
	if router == nil {
		t.Fatal("Router() is nil")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	if !announced["agent-session-settings-v1"] {
		t.Errorf("capabilities %v: agent-session-settings-v1 not announced", router.Capabilities())
	}
	for _, cap := range []string{"agent-tasks-v1", "agent-thread-queue-v1", "agent-active-queues-v1", "agent-queue-task-v1", "queue-edit-v1"} {
		if !announced[cap] {
			t.Errorf("capabilities %v: %s not announced", router.Capabilities(), cap)
		}
	}
	if !announced["routines-once-v1"] {
		t.Errorf("capabilities %v: routines-once-v1 not announced", router.Capabilities())
	}
	for _, cap := range []string{"push-notifications-v1", "push-notifications-android-v1", "push-notification-threads-v1", "push-notification-voice-call-v1"} {
		if !announced[cap] {
			t.Errorf("capabilities %v: %s not announced", router.Capabilities(), cap)
		}
	}
	for _, cap := range []string{"connectors-v1", "whatsapp-connector-v1"} {
		if !announced[cap] {
			t.Errorf("capability %q not announced, want announced (service wired)", cap)
		}
	}

	ctx := context.Background()
	// Connectors route exists (not 404): GitHub status answers from
	// the service.
	res := router.Dispatch(ctx, "POST", "/v1/admin/connectors/github/status", json.RawMessage(`{}`))
	if res.Status == 404 {
		t.Errorf("github status = 404, want a served route")
	}
	// Speech route exists: default local model answers
	// runtime-unavailable, never 404/400-unsupported.
	res = router.Dispatch(ctx, "POST", "/v1/voice/speak", json.RawMessage(`{"text":"hi","language":"en"}`))
	if res.Status == 404 || res.Status == 400 {
		t.Errorf("voice speak status = %d, want a served producer answer", res.Status)
	}
	// Routines-once is served: the list answers from the store (an
	// unknown agent is 404, not 400-unsupported) in a fresh daemon.
	res = router.Dispatch(ctx, "POST", "/v1/routines-once/list", json.RawMessage(`{"owner":{"kind":"agent","id":"nobody"}}`))
	if res.Status != 404 {
		t.Errorf("routines-once list status = %d, want 404", res.Status)
	}
	// Push registration is served but needs the authenticated peer
	// context the bridge supplies: a plain dispatch is 401, not 400.
	res = router.Dispatch(ctx, "POST", "/v1/push-notifications/android-registration", json.RawMessage(`{}`))
	if res.Status != 401 {
		t.Errorf("push registration status = %d, want 401", res.Status)
	}
	// Hidden agents are announced and the read route answers the empty
	// snapshot on the local socket (no peer, so no admin gate).
	if !announced["agent-hidden-v1"] {
		t.Errorf("capabilities %v: agent-hidden-v1 not announced", router.Capabilities())
	}
	res = router.Dispatch(ctx, "POST", "/v1/hidden-agents", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Errorf("hidden read status = %d, want 200", res.Status)
	}
	// Unknown route still 404s.
	res = router.Dispatch(ctx, "POST", "/v1/nope", json.RawMessage(`{}`))
	if res.Status != 404 {
		t.Errorf("unknown route status = %d, want 404", res.Status)
	}
}
