package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// dropSender is a RelaySender that accepts every send (registration
// paths never send).
type dropSender struct{}

func (dropSender) Send(ctx context.Context, hostID string, req push.RelayRequest) (push.SendResult, error) {
	return push.SendSent, nil
}

// testPushService builds a started push service on a scratch store with
// a sender that drops every send (registration paths never send). It
// returns the service and its store so tests can assert persistence.
func testPushService(t *testing.T) (*push.Service, *push.FileStore) {
	t.Helper()
	store := push.NewFileStore(filepath.Join(t.TempDir(), push.PushFileName))
	if err := store.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	svc, err := push.New(push.Options{
		Store:  store,
		Send:   dropSender{},
		HostID: func() string { return "host-1" },
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc, store
}

// testSecret returns a fresh 32-byte base64url secret (43 chars).
func testSecret(t *testing.T) string {
	t.Helper()
	secret := make([]byte, push.SecretBytes)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(secret)
}

// testPeer is an authenticated peer claiming both push capabilities.
func testPeer() PeerContext {
	return PeerContext{
		SessionID: "sess-1",
		MemberID:  "member-1",
		Protocol:  10,
		Capabilities: []string{
			PushCapabilityIOS, PushCapabilityAndroid,
		},
	}
}

func androidRegistrationBody(secret string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"serverId": "host-1", "token": "android-token-0123456789abcdefghij012345",
		"secret": secret, "locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
	})
	return body
}

func iosRegistrationBody(secret string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"serverId": "host-1", "token": nil, "environment": "production",
		"secret": secret, "locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
		"liveActivityStartedAt": nil,
	})
	return body
}

func TestPushRegistrationAndroid(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)

	secret := testSecret(t)
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", testPeer(),
		androidRegistrationBody(secret))
	if res.Status != 200 {
		t.Fatalf("register status = %d, body = %v, want 200", res.Status, res.Body)
	}
	if string(res.Body.(json.RawMessage)) != "{}" {
		t.Fatalf("register body = %s, want {}", res.Body)
	}
	// The registration is stored under the peer's session, not the body.
	stored := store.List()
	if len(stored) != 1 || stored[0].SessionID != "sess-1" || stored[0].MemberID != "member-1" {
		t.Fatalf("stored = %+v, want one registration for sess-1/member-1", stored)
	}
	if stored[0].Platform != "android" {
		t.Fatalf("stored platform = %q, want android", stored[0].Platform)
	}

	// Remove is idempotent: twice is still 200 and the store is empty.
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration/remove", testPeer(),
		json.RawMessage("{}"))
	if res.Status != 200 {
		t.Fatalf("remove status = %d, want 200", res.Status)
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after remove = %d, want 0", len(store.List()))
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration/remove", testPeer(),
		json.RawMessage("{}"))
	if res.Status != 200 {
		t.Fatalf("second remove status = %d, want 200", res.Status)
	}
}

func TestPushRegistrationIOS(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)

	// iOS registers with a null token (no device token yet).
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/registration", testPeer(),
		iosRegistrationBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, body = %v, want 200", res.Status, res.Body)
	}
	stored := store.List()
	if len(stored) != 1 || stored[0].Platform != "" {
		t.Fatalf("stored = %+v, want one iOS registration", stored)
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/registration/remove", testPeer(),
		json.RawMessage("{}"))
	if res.Status != 200 {
		t.Fatalf("remove status = %d, want 200", res.Status)
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after remove = %d, want 0", len(store.List()))
	}
}

func TestPushRegistrationInvalid(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)
	peer := testPeer()

	// Token too short for the Android pattern.
	bad, _ := json.Marshal(map[string]any{
		"serverId": "host-1", "token": "short", "secret": testSecret(t),
		"locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
	})
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer, bad)
	if res.Status != 400 {
		t.Fatalf("short token status = %d, want 400", res.Status)
	}

	// Secret with the wrong shape.
	bad, _ = json.Marshal(map[string]any{
		"serverId": "host-1", "token": "android-token-0123456789abcdefghij012345",
		"secret": "not-a-secret", "locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
	})
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer, bad)
	if res.Status != 400 {
		t.Fatalf("bad secret status = %d, want 400", res.Status)
	}

	// Missing field (level).
	bad, _ = json.Marshal(map[string]any{
		"serverId": "host-1", "token": "android-token-0123456789abcdefghij012345",
		"secret": testSecret(t), "locale": "en", "away": false,
		"mutedUntil": nil, "preview": true, "sound": "default",
	})
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer, bad)
	if res.Status != 400 {
		t.Fatalf("missing field status = %d, want 400", res.Status)
	}

	// Unknown key.
	bad, _ = json.Marshal(map[string]any{
		"serverId": "host-1", "token": "android-token-0123456789abcdefghij012345",
		"secret": testSecret(t), "locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default", "surprise": 1,
	})
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer, bad)
	if res.Status != 400 {
		t.Fatalf("unknown key status = %d, want 400", res.Status)
	}

	// iOS with a bad environment.
	bad, _ = json.Marshal(map[string]any{
		"serverId": "host-1", "token": nil, "environment": "staging",
		"secret": testSecret(t), "locale": "en", "away": false, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
		"liveActivityStartedAt": nil,
	})
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/registration", peer, bad)
	if res.Status != 400 {
		t.Fatalf("bad environment status = %d, want 400", res.Status)
	}

	// Nothing was stored by the invalid attempts.
	if len(store.List()) != 0 {
		t.Fatalf("stored after invalid attempts = %d, want 0", len(store.List()))
	}
}

func TestPushRegistrationUnauthenticated(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)

	// No peer context at all (plain Dispatch): the route refuses.
	res := router.Dispatch(context.Background(), "POST",
		"/v1/push-notifications/android-registration",
		androidRegistrationBody(testSecret(t)))
	if res.Status != 401 {
		t.Fatalf("no-peer status = %d, want 401", res.Status)
	}
	// Peer with a session but no member (ticket without membership).
	peer := testPeer()
	peer.MemberID = ""
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer,
		androidRegistrationBody(testSecret(t)))
	if res.Status != 401 {
		t.Fatalf("no-member status = %d, want 401", res.Status)
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after unauthenticated attempts = %d, want 0", len(store.List()))
	}
}

func TestPushRegistrationCapabilityGate(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)

	// The peer claims iOS but not Android: Android register is refused,
	// iOS register passes (Bun parity: pushNotificationsUnsupported).
	peer := testPeer()
	peer.Capabilities = []string{PushCapabilityIOS}
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer,
		androidRegistrationBody(testSecret(t)))
	if res.Status != 400 {
		t.Fatalf("undeclared android status = %d, want 400", res.Status)
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/registration", peer,
		iosRegistrationBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("declared ios status = %d, want 200", res.Status)
	}
	if len(store.List()) != 1 {
		t.Fatalf("stored = %d, want 1", len(store.List()))
	}
}

func TestPushRegistrationAnnouncesCapabilities(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	for _, name := range []string{PushCapabilityIOS, PushCapabilityAndroid} {
		if announced(router, name) {
			t.Fatalf("%s announced before attach", name)
		}
	}
	// Unserved routes answer honest 400, not 404.
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", testPeer(),
		androidRegistrationBody(testSecret(t)))
	if res.Status != 400 {
		t.Fatalf("unserved status = %d, want 400", res.Status)
	}

	router.WithPushRegistration(svc)
	for _, name := range []string{PushCapabilityIOS, PushCapabilityAndroid} {
		if !announced(router, name) {
			t.Fatalf("%s not announced after attach", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
}

func announced(router *Router, name string) bool {
	for _, def := range router.Capabilities() {
		if def == name {
			return true
		}
	}
	return false
}
