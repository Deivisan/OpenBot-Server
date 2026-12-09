package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// TestNewWiresProducers builds a daemon in a temp userData dir and
// checks the router state: the guard passes, session-settings and the
// four turn-driver capabilities are the newly announced ones,
// connectors routes exist but stay unannounced, and the push
// registration routes answer honest 400 (declared, unserved) instead
// of 404.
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
	for _, cap := range []string{"agent-tasks-v1", "agent-thread-queue-v1", "agent-active-queues-v1", "agent-queue-task-v1"} {
		if !announced[cap] {
			t.Errorf("capabilities %v: %s not announced", router.Capabilities(), cap)
		}
	}
	for _, cap := range []string{"connectors-v1", "whatsapp-connector-v1", "live-voice-v1", "push-notifications-android-v1"} {
		if announced[cap] {
			t.Errorf("capability %q announced, want unannounced", cap)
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
	// Push registration is declared but unserved: honest 400.
	res = router.Dispatch(ctx, "POST", "/v1/push-notifications/android-registration", json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Errorf("push registration status = %d, want 400", res.Status)
	}
	// Unknown route still 404s.
	res = router.Dispatch(ctx, "POST", "/v1/nope", json.RawMessage(`{}`))
	if res.Status != 404 {
		t.Errorf("unknown route status = %d, want 404", res.Status)
	}

	// The live-voice Ready probe settles (no Codex binary here, so it
	// refuses) without blocking New.
	deadline := time.Now().Add(10 * time.Second)
	for !d.LiveVoiceReady() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !d.LiveVoiceReady() {
		t.Error("live-voice probe did not settle in 10s")
	}
	if announced["live-voice-v1"] {
		t.Error("live-voice-v1 announced without a signed-in account")
	}
}

// TestACPRelayEmptyRequest refuses an empty ask without spawning a client.
func TestACPRelayEmptyRequest(t *testing.T) {
	d, err := New(Config{Version: "0.0.1-test", UserData: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer d.Close()
	relay := &acpRelay{driver: d.turns}
	if _, err := relay.Ask(context.Background(), "agent-1", "   ", nil); err == nil {
		t.Error("empty Ask: want an error")
	}
}
