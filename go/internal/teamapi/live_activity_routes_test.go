package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

func liveActivityPeer() PeerContext {
	return PeerContext{
		SessionID: "sess-1",
		MemberID:  "member-1",
		Protocol:  10,
		Capabilities: []string{
			LiveActivityPushCapabilityIOS, LiveActivityPushCapabilityAndroid,
		},
	}
}

// liveActivityRouter simulates the coordinator wiring: the four
// route entries and the three capability defs the lane report asks
// for, then the attach. Tests stay valid before that wiring lands
// in the shared files.
func liveActivityRouter(t *testing.T, deps LiveActivityDeps) (*Router, *push.LiveActivityStore) {
	t.Helper()
	store := push.NewLiveActivityStore(filepath.Join(t.TempDir(), push.LiveActivityFileName))
	if err := store.Load(); err != nil {
		t.Fatalf("LiveActivityStore Load: %v", err)
	}
	if deps.Store == nil {
		deps.Store = store
	}
	router := NewRouter(newFakeStore(), "test")
	router.AddRoutes([]Route{
		{Method: "POST", Pattern: "/v1/live-activity/registration", Capability: LiveActivityPushCapabilityIOS},
		{Method: "POST", Pattern: "/v1/live-activity/registration/remove", Capability: LiveActivityPushCapabilityIOS},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: LiveActivityPushCapabilityAndroid},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration/remove", Capability: LiveActivityPushCapabilityAndroid},
	})
	router.defs = append(router.defs,
		CapabilityDef{Name: LiveActivityPushCapabilityIOS, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/live-activity/registration"},
			{Method: "POST", Path: "/v1/live-activity/registration/remove"},
		}},
		CapabilityDef{Name: LiveActivityPushCapabilityAndroid, Routes: []RouteRef{
			{Method: "POST", Path: "/v1/live-activity/android-registration"},
			{Method: "POST", Path: "/v1/live-activity/android-registration/remove"},
		}},
		CapabilityDef{Name: PushNotificationWorkflowsCapability},
	)
	router.WithLiveActivityCapabilities(deps)
	return router, store
}

func iosLiveActivityBody(secret string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"serverId":    "host-1",
		"token":       strings.Repeat("ab", 16),
		"environment": "production",
		"secret":      secret,
		"locale":      "pt-BR",
		"away":        false,
		"photos":      []map[string]any{{"agentId": "agent-1", "file": "avatar-bloub-1.png"}},
	})
	return body
}

func androidLiveActivityBody(secret string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"serverId": "host-1",
		"token":    "android-live-token-0123456789abcdef0123",
		"secret":   secret,
		"locale":   "en",
		"away":     true,
		"photos":   []any{},
	})
	return body
}

func TestLiveActivityRegistrationIOS(t *testing.T) {
	router, store := liveActivityRouter(t, LiveActivityDeps{})
	peer := liveActivityPeer()

	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/registration", peer, iosLiveActivityBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, body = %v, want 200", res.Status, res.Body)
	}
	if string(res.Body.(json.RawMessage)) != "{}" {
		t.Fatalf("register body = %s, want {}", res.Body)
	}
	stored := store.List()
	if len(stored) != 1 || stored[0].SessionID != "sess-1" || stored[0].MemberID != "member-1" || stored[0].Platform != push.LiveActivityPlatformIOS {
		t.Fatalf("stored = %+v, want one iOS registration for sess-1/member-1", stored)
	}
	var value push.LiveActivityRegistration
	if err := json.Unmarshal(stored[0].Value, &value); err != nil {
		t.Fatalf("stored value: %v", err)
	}
	if value.Token != strings.Repeat("ab", 16) || value.Environment != "production" || len(value.Photos) != 1 {
		t.Fatalf("stored value = %+v, want the registered iOS shape", value)
	}

	// Remove is idempotent: twice is still 200 and the store empties.
	for i := 0; i < 2; i++ {
		res = router.DispatchPeer(context.Background(), "POST",
			"/v1/live-activity/registration/remove", peer, json.RawMessage("{}"))
		if res.Status != 200 {
			t.Fatalf("remove #%d status = %d, want 200", i+1, res.Status)
		}
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after remove = %d, want 0", len(store.List()))
	}
}

func TestLiveActivityRegistrationAndroid(t *testing.T) {
	router, store := liveActivityRouter(t, LiveActivityDeps{})
	peer := liveActivityPeer()

	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration", peer, androidLiveActivityBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, body = %v, want 200", res.Status, res.Body)
	}
	stored := store.List()
	if len(stored) != 1 || stored[0].Platform != push.LiveActivityPlatformAndroid {
		t.Fatalf("stored = %+v, want one android registration", stored)
	}
	var value push.AndroidLiveActivityRegistration
	if err := json.Unmarshal(stored[0].Value, &value); err != nil {
		t.Fatalf("stored value: %v", err)
	}
	if value.Token != "android-live-token-0123456789abcdef0123" || !value.Away {
		t.Fatalf("stored value = %+v, want the registered android shape", value)
	}

	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration/remove", peer, json.RawMessage("{}"))
	if res.Status != 200 {
		t.Fatalf("remove status = %d, want 200", res.Status)
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after remove = %d, want 0", len(store.List()))
	}
}

func TestLiveActivityRegistrationInvalid(t *testing.T) {
	router, store := liveActivityRouter(t, LiveActivityDeps{})
	peer := liveActivityPeer()
	secret := testSecret(t)

	cases := []struct {
		name string
		path string
		body json.RawMessage
	}{
		{"ios uppercase token", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("AB", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false, "photos": []any{},
			})
			return body
		}()},
		{"ios bad environment", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "staging", "secret": secret, "locale": "en",
				"away": false, "photos": []any{},
			})
			return body
		}()},
		{"ios bad secret", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": "not-a-secret", "locale": "en",
				"away": false, "photos": []any{},
			})
			return body
		}()},
		{"ios locale too long", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": strings.Repeat("x", 36),
				"away": false, "photos": []any{},
			})
			return body
		}()},
		{"ios away null", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": nil, "photos": []any{},
			})
			return body
		}()},
		{"ios photos null", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false, "photos": nil,
			})
			return body
		}()},
		{"ios photo bad file", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false, "photos": []map[string]any{{"agentId": "agent-1", "file": "avatar-bloub-1.gif"}},
			})
			return body
		}()},
		{"ios photo missing file", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false, "photos": []map[string]any{{"agentId": "agent-1"}},
			})
			return body
		}()},
		{"ios missing photos", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false,
			})
			return body
		}()},
		{"ios unknown key", "/v1/live-activity/registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": strings.Repeat("ab", 16),
				"environment": "production", "secret": secret, "locale": "en",
				"away": false, "photos": []any{}, "surprise": 1,
			})
			return body
		}()},
		{"android short token", "/v1/live-activity/android-registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": "short",
				"secret": secret, "locale": "en", "away": false, "photos": []any{},
			})
			return body
		}()},
		{"android environment key rejected", "/v1/live-activity/android-registration", func() json.RawMessage {
			body, _ := json.Marshal(map[string]any{
				"serverId": "host-1", "token": "android-live-token-0123456789abcdef0123",
				"environment": "production",
				"secret":      secret, "locale": "en", "away": false, "photos": []any{},
			})
			return body
		}()},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			res := router.DispatchPeer(context.Background(), "POST", tt.path, peer, tt.body)
			if res.Status != 400 {
				t.Fatalf("status = %d, body = %v, want 400", res.Status, res.Body)
			}
		})
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored after invalid attempts = %d, want 0", len(store.List()))
	}
}

func TestLiveActivityUnauthenticatedAndCapabilityGate(t *testing.T) {
	router, store := liveActivityRouter(t, LiveActivityDeps{})

	// No peer context at all (plain Dispatch): the route refuses.
	res := router.Dispatch(context.Background(), "POST",
		"/v1/live-activity/registration", iosLiveActivityBody(testSecret(t)))
	if res.Status != 401 {
		t.Fatalf("no-peer status = %d, want 401", res.Status)
	}

	// Peer declaring only the push capability, not live-activity.
	peer := liveActivityPeer()
	peer.Capabilities = []string{PushCapabilityIOS}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/registration", peer, iosLiveActivityBody(testSecret(t)))
	if res.Status != 400 {
		t.Fatalf("undeclared capability status = %d, want 400", res.Status)
	}
	if len(store.List()) != 0 {
		t.Fatalf("stored = %d, want 0", len(store.List()))
	}
}

func TestLiveActivityAnnouncePolicy(t *testing.T) {
	routerOff, _ := liveActivityRouter(t, LiveActivityDeps{})
	for _, name := range []string{LiveActivityPushCapabilityIOS, LiveActivityPushCapabilityAndroid, PushNotificationWorkflowsCapability} {
		if announced(routerOff, name) {
			t.Fatalf("%s announced with all producer flags off", name)
		}
	}
	// The routes still serve with announcements off (the peer gate
	// is per-request); only the advertisement is withheld.
	res := routerOff.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration", liveActivityPeer(), androidLiveActivityBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register with announcements off status = %d, want 200", res.Status)
	}

	router, _ := liveActivityRouter(t, LiveActivityDeps{AnnounceLiveActivityIOS: true})
	if !announced(router, LiveActivityPushCapabilityIOS) {
		t.Fatal("live-activity-push-v1 not announced with its flag on")
	}
	if announced(router, LiveActivityPushCapabilityAndroid) || announced(router, PushNotificationWorkflowsCapability) {
		t.Fatal("android/workflows announced without their flags")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with iOS announced: %v", err)
	}

	router, _ = liveActivityRouter(t, LiveActivityDeps{
		AnnounceLiveActivityAndroid: true,
		AnnounceWorkflows:           true,
	})
	if !announced(router, LiveActivityPushCapabilityAndroid) {
		t.Fatal("live-activity-push-android-v1 not announced with its flag on")
	}
	if !announced(router, PushNotificationWorkflowsCapability) {
		t.Fatal("push-notification-workflows-v1 not announced with its flag on")
	}
	if announced(router, LiveActivityPushCapabilityIOS) {
		t.Fatal("iOS announced without its flag")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate with android+workflows announced: %v", err)
	}
}

func TestLiveActivityNilStoreAttachIsNoop(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.AddRoutes([]Route{
		{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: LiveActivityPushCapabilityAndroid},
	})
	router.WithLiveActivityCapabilities(LiveActivityDeps{AnnounceLiveActivityAndroid: true})
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/live-activity/android-registration", liveActivityPeer(), androidLiveActivityBody(testSecret(t)))
	if res.Status == 200 {
		t.Fatal("nil-store attach served the route, want honest refusal")
	}
}
