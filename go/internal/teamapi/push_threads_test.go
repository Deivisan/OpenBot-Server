package teamapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// countingSender records relay sends (voice-call tests assert the
// quiet effect through the send count).
type countingSender struct {
	mu sync.Mutex
	n  int
}

func (s *countingSender) Send(ctx context.Context, hostID string, req push.RelayRequest) (push.SendResult, error) {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
	return push.SendSent, nil
}

func (s *countingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// testPushServiceCounting builds a started push service on a scratch
// store with a counting sender, mirroring testPushService.
func testPushServiceCounting(t *testing.T) (*push.Service, *push.FileStore, *countingSender) {
	t.Helper()
	store := push.NewFileStore(filepath.Join(t.TempDir(), push.PushFileName))
	if err := store.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	sender := &countingSender{}
	svc, err := push.New(push.Options{
		Store:  store,
		Send:   sender,
		HostID: func() string { return "host-1" },
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc, store, sender
}

// testPushPeerAll is an authenticated peer claiming all four push
// capabilities (registration iOS/Android + threads + voice-call).
func testPushPeerAll() PeerContext {
	return PeerContext{
		SessionID: "sess-1",
		MemberID:  "member-1",
		Protocol:  10,
		Capabilities: []string{
			PushCapabilityIOS, PushCapabilityAndroid,
			PushCapabilityThreads, PushCapabilityVoiceCall,
		},
	}
}

func threadsBody(replies bool) json.RawMessage {
	body, _ := json.Marshal(map[string]any{"replies": replies})
	return body
}

func voiceCallBody(agentIDs, threadIDs []string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{"agentIds": agentIDs, "threadIds": threadIDs})
	return body
}

// androidRegistrationBodyAway is androidRegistrationBody with the
// session away, so Notify reaches it (a connected, non-away session
// holds the notice instead of sending).
func androidRegistrationBodyAway(secret string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"serverId": "host-1", "token": "android-token-0123456789abcdefghij012345",
		"secret": secret, "locale": "en", "away": true, "level": "all",
		"mutedUntil": nil, "preview": true, "sound": "default",
	})
	return body
}

func TestPushThreadsSet(t *testing.T) {
	svc, store := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)
	router.WithPushThreads(svc)
	peer := testPushPeerAll()

	// Register Android first so the choice has a registration to land on.
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer,
		androidRegistrationBody(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, want 200", res.Status)
	}

	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(false))
	if res.Status != 200 {
		t.Fatalf("threads status = %d, body = %v, want 200", res.Status, res.Body)
	}
	if string(res.Body.(json.RawMessage)) != "{}" {
		t.Fatalf("threads body = %s, want {}", res.Body)
	}
	stored := store.List()
	if len(stored) != 1 || stored[0].ThreadReplies == nil || *stored[0].ThreadReplies {
		t.Fatalf("stored threadReplies = %+v, want one registration with false", stored)
	}

	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(true))
	if res.Status != 200 {
		t.Fatalf("threads status = %d, want 200", res.Status)
	}
	stored = store.List()
	if len(stored) != 1 || stored[0].ThreadReplies == nil || !*stored[0].ThreadReplies {
		t.Fatalf("stored threadReplies = %+v, want one registration with true", stored)
	}

	// Without a registration the call is a no-op that still answers 200
	// (Bun parity) and stores nothing.
	peer2 := peer
	peer2.SessionID = "sess-9"
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer2, threadsBody(false))
	if res.Status != 200 {
		t.Fatalf("unregistered threads status = %d, want 200", res.Status)
	}
	if len(store.List()) != 1 {
		t.Fatalf("stored after unregistered threads = %d, want 1", len(store.List()))
	}
}

func TestPushVoiceCallSet(t *testing.T) {
	svc, _, sender := testPushServiceCounting(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushRegistration(svc)
	router.WithPushThreads(svc)
	peer := testPushPeerAll()

	// Away registration, so Notify reaches it instead of holding.
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/android-registration", peer,
		androidRegistrationBodyAway(testSecret(t)))
	if res.Status != 200 {
		t.Fatalf("register status = %d, want 200", res.Status)
	}
	notice := push.Notice{AgentID: "agent-1", ThreadID: "thread-1", Kind: push.KindReply, Title: "Agent", Body: "Hello"}

	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/voice-call", peer,
		voiceCallBody([]string{"agent-1"}, []string{"thread-1"}))
	if res.Status != 200 {
		t.Fatalf("voice-call status = %d, body = %v, want 200", res.Status, res.Body)
	}
	if string(res.Body.(json.RawMessage)) != "{}" {
		t.Fatalf("voice-call body = %s, want {}", res.Body)
	}

	// Matching agent/thread: quiet, no send.
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.count(); got != 0 {
		t.Fatalf("voice-call sends = %d, want 0", got)
	}

	// Non-matching thread: reaches and sends.
	svc.Notify(context.Background(), push.Notice{AgentID: "agent-1", ThreadID: "thread-2", Kind: push.KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if got := sender.count(); got != 1 {
		t.Fatalf("other-thread sends = %d, want 1", got)
	}

	// Empty lists clear the call: the matching notice sends again.
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/voice-call", peer,
		voiceCallBody([]string{}, []string{}))
	if res.Status != 200 {
		t.Fatalf("voice-call clear status = %d, want 200", res.Status)
	}
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.count(); got != 2 {
		t.Fatalf("after clear sends = %d, want 2", got)
	}
}

func TestPushThreadsInvalid(t *testing.T) {
	svc, _ := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushThreads(svc)
	peer := testPushPeerAll()

	cases := []struct {
		name string
		path string
		body json.RawMessage
	}{
		{"threads missing replies", "/v1/push-notifications/threads", json.RawMessage(`{}`)},
		{"threads replies string", "/v1/push-notifications/threads", json.RawMessage(`{"replies": "yes"}`)},
		{"threads replies null", "/v1/push-notifications/threads", json.RawMessage(`{"replies": null}`)},
		{"threads unknown key", "/v1/push-notifications/threads", json.RawMessage(`{"replies": true, "surprise": 1}`)},
		{"voice-call missing threadIds", "/v1/push-notifications/voice-call", json.RawMessage(`{"agentIds": ["agent-1"]}`)},
		{"voice-call agentIds null", "/v1/push-notifications/voice-call", json.RawMessage(`{"agentIds": null, "threadIds": []}`)},
		{"voice-call non-string id", "/v1/push-notifications/voice-call", json.RawMessage(`{"agentIds": [1], "threadIds": []}`)},
		{"voice-call invalid id", "/v1/push-notifications/voice-call", json.RawMessage(`{"agentIds": ["gggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggggg"], "threadIds": []}`)},
	}
	for _, tc := range cases {
		res := router.DispatchPeer(context.Background(), "POST", tc.path, peer, tc.body)
		if res.Status != 400 {
			t.Fatalf("%s: status = %d, want 400", tc.name, res.Status)
		}
	}

	// Over the contract's list(identifier, 100) bound.
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = "agent-1"
	}
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/voice-call", peer, voiceCallBody(ids, []string{}))
	if res.Status != 400 {
		t.Fatalf("voice-call 101 ids: status = %d, want 400", res.Status)
	}
}

func TestPushThreadsUnauthenticated(t *testing.T) {
	svc, _ := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushThreads(svc)

	// No peer context at all (plain Dispatch): both routes refuse.
	for _, path := range []string{"/v1/push-notifications/threads", "/v1/push-notifications/voice-call"} {
		body := threadsBody(true)
		if path == "/v1/push-notifications/voice-call" {
			body = voiceCallBody([]string{"agent-1"}, []string{"thread-1"})
		}
		res := router.Dispatch(context.Background(), "POST", path, body)
		if res.Status != 401 {
			t.Fatalf("%s no-peer status = %d, want 401", path, res.Status)
		}
	}

	// Peer with a session but no member (ticket without membership).
	peer := testPushPeerAll()
	peer.MemberID = ""
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(true))
	if res.Status != 401 {
		t.Fatalf("no-member threads status = %d, want 401", res.Status)
	}
}

func TestPushThreadsCapabilityGate(t *testing.T) {
	svc, _ := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	router.WithPushThreads(svc)

	// The peer claims threads but not voice-call: threads passes,
	// voice-call is refused (Bun parity: pushNotificationsUnsupported).
	peer := testPushPeerAll()
	peer.Capabilities = []string{PushCapabilityThreads}
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/voice-call", peer,
		voiceCallBody([]string{"agent-1"}, []string{"thread-1"}))
	if res.Status != 400 {
		t.Fatalf("undeclared voice-call status = %d, want 400", res.Status)
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(true))
	if res.Status != 200 {
		t.Fatalf("declared threads status = %d, want 200", res.Status)
	}

	// The peer claims voice-call but not threads: the mirror holds.
	peer.Capabilities = []string{PushCapabilityVoiceCall}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(true))
	if res.Status != 400 {
		t.Fatalf("undeclared threads status = %d, want 400", res.Status)
	}
	res = router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/voice-call", peer,
		voiceCallBody([]string{"agent-1"}, []string{"thread-1"}))
	if res.Status != 200 {
		t.Fatalf("declared voice-call status = %d, want 200", res.Status)
	}
}

func TestPushThreadsAnnouncesCapabilities(t *testing.T) {
	svc, _ := testPushService(t)
	router := NewRouter(newFakeStore(), "test")
	peer := testPushPeerAll()
	for _, name := range []string{PushCapabilityThreads, PushCapabilityVoiceCall} {
		if announced(router, name) {
			t.Fatalf("%s announced before attach", name)
		}
	}
	// Unserved routes answer honest 400, not 404.
	res := router.DispatchPeer(context.Background(), "POST",
		"/v1/push-notifications/threads", peer, threadsBody(true))
	if res.Status != 400 {
		t.Fatalf("unserved status = %d, want 400", res.Status)
	}

	router.WithPushThreads(svc)
	for _, name := range []string{PushCapabilityThreads, PushCapabilityVoiceCall} {
		if !announced(router, name) {
			t.Fatalf("%s not announced after attach", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after attach: %v", err)
	}
}
