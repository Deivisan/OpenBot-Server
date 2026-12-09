package pushcheck

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// fakeSender records relay sends and answers per its script: fail
// times, then result.
type fakeSender struct {
	mu     sync.Mutex
	calls  []sentCall
	fail   int
	result push.SendResult
}

type sentCall struct {
	hostID string
	req    push.RelayRequest
}

func (f *fakeSender) Send(ctx context.Context, hostID string, req push.RelayRequest) (push.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sentCall{hostID: hostID, req: req})
	if f.fail > 0 {
		f.fail--
		return "", errors.New("relay: connection refused")
	}
	if f.result == "" {
		return push.SendSent, nil
	}
	return f.result, nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSender) last() sentCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return sentCall{}
	}
	return f.calls[len(f.calls)-1]
}

// silentLogger swallows service warnings so a deliberately failing
// send does not spam the test log.
type silentLogger struct{}

func (silentLogger) Warn(msg string, args ...any) {}

// testClock is a controllable Now source (unix milliseconds).
type testClock struct {
	now atomic.Int64
}

func (c *testClock) Now() int64   { return c.now.Load() }
func (c *testClock) set(ms int64) { c.now.Store(ms) }

// androidToken is a valid Android push token (32+ allowed chars).
const androidToken = "android-token-0123456789abcdefghij012345"

func androidStored(t *testing.T, sessionID, secret string, away bool) push.StoredRegistration {
	t.Helper()
	raw, err := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: androidToken, Secret: secret, Locale: "en",
		Away: away, Level: push.LevelAll, Preview: true, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal android registration: %v", err)
	}
	return push.StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: []string{}, Platform: "android", Value: raw,
	}
}

func iosStored(t *testing.T, sessionID, secret string, away bool, token *string) push.StoredRegistration {
	t.Helper()
	raw, err := json.Marshal(push.Registration{
		ServerID: "host-1", Token: token, Environment: "production", Secret: secret,
		Locale: "en", Away: away, Level: push.LevelAll, Preview: true, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal ios registration: %v", err)
	}
	return push.StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: []string{}, Value: raw,
	}
}

// newCheckService builds a Service on a scratch file store with a fake
// sender and a clock pinned at 2026-12-08T00:00:00Z (ms). It returns
// the service and the registration file path (for reload assertions).
func newCheckService(t *testing.T, sender *fakeSender, clock *testClock) (*push.Service, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, push.PushFileName)
	store := push.NewFileStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("FileStore Load: %v", err)
	}
	svc, err := push.New(push.Options{
		Store: store, Send: sender,
		HostID:       func() string { return "host-1" },
		ResendDelays: []time.Duration{time.Millisecond, time.Millisecond},
		FlushDelay:   time.Millisecond,
		Now:          clock.Now,
		Random: func(n int) ([]byte, error) {
			return fixedNonce()[:n], nil
		},
		Logger: silentLogger{},
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc, path
}

func testNotice() push.Notice {
	return push.Notice{
		AgentID: "agent-1", ThreadID: "thread-1",
		Kind: push.KindReply, Title: "Reply", Body: "The answer.",
	}
}

// registerAway registers an away Android phone and fails the test on
// error; it returns the secret for opening sealed payloads.
func registerAway(t *testing.T, svc *push.Service, sessionID string) string {
	t.Helper()
	secret := testSecret(t)
	if err := svc.Register(sessionID, push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, androidStored(t, sessionID, secret, true)); err != nil {
		t.Fatalf("Register %s: %v", sessionID, err)
	}
	return secret
}

func TestCheckServiceNotifyAway(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, _ := newCheckService(t, sender, clock)
	secret := registerAway(t, svc, "sess-1")

	notice := testNotice()
	notice.UnreadCount = 42
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls = %d, want 1", sender.count())
	}
	call := sender.last()
	if call.hostID != "host-1" {
		t.Fatalf("hostID = %q, want host-1", call.hostID)
	}
	if call.req.Platform != push.PlatformAndroid {
		t.Fatalf("platform = %q, want android", call.req.Platform)
	}
	android, ok := call.req.Push.(push.AndroidRelayPush)
	if !ok {
		t.Fatalf("push is %T, want AndroidRelayPush", call.req.Push)
	}
	if android.Token != androidToken || android.SessionID != "sess-1" {
		t.Fatalf("android push = %+v", android)
	}
	if android.Sound == nil || *android.Sound != "default" {
		t.Fatalf("android sound = %v, want default", android.Sound)
	}
	if android.Timestamp != 1_700_000_000 {
		t.Fatalf("android timestamp = %d, want 1700000000", android.Timestamp)
	}
	keys, err := push.DeriveKeysFromSecret(secret)
	if err != nil {
		t.Fatalf("DeriveKeysFromSecret: %v", err)
	}
	opened, err := push.OpenSealed(android.Sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed sent payload: %v", err)
	}
	if opened.AgentID != "agent-1" || opened.Title != "Reply" || opened.Body != "The answer." || opened.Kind != push.KindReply {
		t.Fatalf("sent content = %+v", opened)
	}
	if opened.UnreadCount != 42 {
		t.Fatalf("sent UnreadCount = %d, want 42", opened.UnreadCount)
	}
	if opened.ThreadID == nil || *opened.ThreadID != "thread-1" {
		t.Fatalf("sent threadId = %v, want thread-1", opened.ThreadID)
	}
}

func TestCheckServiceRegisterRefusals(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, _ := newCheckService(t, sender, clock)

	// An invalid secret refuses.
	bad := androidStored(t, "sess-bad", "not-a-secret", true)
	if err := svc.Register("sess-bad", push.Viewer{MemberID: "member-1", Protocol: 10}, bad); err == nil {
		t.Fatalf("Register invalid secret: no error")
	}
	// The session id in the registration must match the call.
	secret := testSecret(t)
	mismatch := androidStored(t, "sess-other", secret, true)
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, mismatch); err == nil {
		t.Fatalf("Register session mismatch: no error")
	}
	// A registration with a bad Android token refuses.
	raw, err := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: "short", Secret: secret, Locale: "en",
		Away: true, Level: push.LevelAll, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal bad token registration: %v", err)
	}
	badToken := push.StoredRegistration{
		SessionID: "sess-1", MemberID: "member-1", Protocol: 10,
		Capabilities: []string{}, Platform: "android", Value: raw,
	}
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, badToken); err == nil {
		t.Fatalf("Register bad android token: no error")
	}
	if sender.count() != 0 {
		t.Fatalf("sender calls after refused registers = %d, want 0", sender.count())
	}
}

func TestCheckServiceHeldAndFlush(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, _ := newCheckService(t, sender, clock)
	secret := testSecret(t)
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, false)); err != nil {
		t.Fatalf("Register connected: %v", err)
	}

	// Connected and not away: the notice is held, not sent.
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sender calls while held = %d, want 0", sender.count())
	}

	// Disconnect flushes the held event.
	svc.Disconnected("sess-1")
	svc.Flush(context.Background(), "sess-1")
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls after flush = %d, want 1", sender.count())
	}

	// Reconnect, then a new notice is held again (connected, not away).
	svc.Reconnected("sess-1")
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls while held again = %d, want 1", sender.count())
	}
	// A second reconnect drops the held event: the user saw it in the app.
	svc.Reconnected("sess-1")
	svc.Disconnected("sess-1")
	svc.Flush(context.Background(), "sess-1")
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls after reconnect-drop = %d, want 1", sender.count())
	}
}

func TestCheckServiceFlushTimer(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, _ := newCheckService(t, sender, clock)
	secret := testSecret(t)
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, false)); err != nil {
		t.Fatalf("Register connected: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	// Disconnect arms the flush timer (1ms in this check); the held
	// event goes out without an explicit Flush call.
	svc.Disconnected("sess-1")
	time.Sleep(50 * time.Millisecond)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls after flush timer = %d, want 1", sender.count())
	}
}

func TestCheckServiceResolveRequest(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, _ := newCheckService(t, sender, clock)
	secret := testSecret(t)
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, false)); err != nil {
		t.Fatalf("Register connected: %v", err)
	}

	answered := testNotice()
	answered.RequestID = "req-1"
	answered.Kind = push.KindInput
	pending := testNotice()
	pending.RequestID = "req-2"
	pending.Kind = push.KindInput
	svc.Notify(context.Background(), answered)
	svc.Notify(context.Background(), pending)
	svc.Wait()
	// Resolving req-1 drops only the answered held event.
	svc.ResolveRequest("agent-1", "req-1")
	svc.Disconnected("sess-1")
	svc.Flush(context.Background(), "sess-1")
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls after resolve = %d, want 1 (req-2 only)", sender.count())
	}
}

func TestCheckServiceRetryAndGone(t *testing.T) {
	t.Run("retry then success", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{fail: 2}
		svc, _ := newCheckService(t, sender, clock)
		registerAway(t, svc, "sess-1")
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 3 {
			t.Fatalf("sender calls = %d, want 3 (2 failures + 1 success)", sender.count())
		}
	})

	t.Run("retry exhaustion", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{fail: 99}
		svc, _ := newCheckService(t, sender, clock)
		registerAway(t, svc, "sess-1")
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		// 1 initial attempt + 2 resends, then the failure is logged.
		if sender.count() != 3 {
			t.Fatalf("sender calls = %d, want 3", sender.count())
		}
	})

	t.Run("gone removes the registration", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{result: push.SendGone}
		svc, path := newCheckService(t, sender, clock)
		registerAway(t, svc, "sess-1")
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 1 {
			t.Fatalf("sender calls = %d, want 1", sender.count())
		}
		// A second notice finds no registration.
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 1 {
			t.Fatalf("sender calls after gone = %d, want 1", sender.count())
		}
		// The removal persisted to the store.
		fresh := push.NewFileStore(path)
		if err := fresh.Load(); err != nil {
			t.Fatalf("fresh Load: %v", err)
		}
		if len(fresh.List()) != 0 {
			t.Fatalf("stored registrations after gone = %d, want 0", len(fresh.List()))
		}
	})
}

func TestCheckServiceMutedAndVoiceCall(t *testing.T) {
	t.Run("muted", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		svc, _ := newCheckService(t, sender, clock)
		secret := testSecret(t)
		mutedUntil := int64(1_700_000_000 + 3600) // one hour ahead (seconds)
		raw, err := json.Marshal(push.AndroidRegistration{
			ServerID: "host-1", Token: androidToken, Secret: secret, Locale: "en",
			Away: true, Level: push.LevelAll, Sound: push.SoundDefault, MutedUntil: &mutedUntil,
		})
		if err != nil {
			t.Fatalf("marshal muted registration: %v", err)
		}
		stored := push.StoredRegistration{
			SessionID: "sess-1", MemberID: "member-1", Protocol: 10,
			Capabilities: []string{}, Platform: "android", Value: raw,
		}
		if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, stored); err != nil {
			t.Fatalf("Register muted: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls while muted = %d, want 0", sender.count())
		}
		// Past the mute, the same notice goes out.
		clock.set(1_700_000_000_000 + 3601*1000)
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 1 {
			t.Fatalf("sender calls after mute expiry = %d, want 1", sender.count())
		}
	})

	t.Run("voice call quiet", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		svc, _ := newCheckService(t, sender, clock)
		registerAway(t, svc, "sess-1")
		svc.SetVoiceCall("sess-1", []string{"agent-1"}, []string{"thread-1"})
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls during voice call = %d, want 0", sender.count())
		}
		// A different thread is not quiet.
		other := testNotice()
		other.ThreadID = "thread-2"
		svc.Notify(context.Background(), other)
		svc.Wait()
		if sender.count() != 1 {
			t.Fatalf("sender calls for other thread = %d, want 1", sender.count())
		}
		// Clearing the call unmutes the original thread.
		svc.SetVoiceCall("sess-1", nil, nil)
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 2 {
			t.Fatalf("sender calls after clearing call = %d, want 2", sender.count())
		}
	})
}

func TestCheckServiceHeldTTLAndLimit(t *testing.T) {
	t.Run("ttl", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		svc, _ := newCheckService(t, sender, clock)
		secret := testSecret(t)
		if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, false)); err != nil {
			t.Fatalf("Register connected: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		// Six minutes later the held event is stale: the flush sends
		// nothing.
		clock.set(1_700_000_000_000 + 6*60*1000)
		svc.Disconnected("sess-1")
		svc.Flush(context.Background(), "sess-1")
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls for stale held event = %d, want 0", sender.count())
		}
	})

	t.Run("limit", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		svc, _ := newCheckService(t, sender, clock)
		secret := testSecret(t)
		if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, false)); err != nil {
			t.Fatalf("Register connected: %v", err)
		}
		for i := 0; i < push.HeldEventLimit+1; i++ {
			svc.Notify(context.Background(), testNotice())
		}
		svc.Wait()
		svc.Disconnected("sess-1")
		svc.Flush(context.Background(), "sess-1")
		svc.Wait()
		if sender.count() != push.HeldEventLimit {
			t.Fatalf("sender calls = %d, want HeldEventLimit %d", sender.count(), push.HeldEventLimit)
		}
	})
}

func TestCheckServiceDuplicateTokenAndThreadReplies(t *testing.T) {
	clock := &testClock{}
	clock.set(1_700_000_000_000)
	sender := &fakeSender{}
	svc, path := newCheckService(t, sender, clock)
	secret := testSecret(t)
	if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, true)); err != nil {
		t.Fatalf("Register sess-1: %v", err)
	}
	// The same device token on a second session evicts the first.
	if err := svc.Register("sess-2", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-2", secret, true)); err != nil {
		t.Fatalf("Register sess-2: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sender calls = %d, want 1 (sess-2 only)", sender.count())
	}
	call := sender.last()
	android, ok := call.req.Push.(push.AndroidRelayPush)
	if !ok {
		t.Fatalf("push is %T, want AndroidRelayPush", call.req.Push)
	}
	if android.SessionID != "sess-2" {
		t.Fatalf("sent session = %q, want sess-2", android.SessionID)
	}

	// Thread replies persist: the stored registration carries the
	// choice after a reload.
	svc.SetThreadReplies("sess-2", true)
	fresh := push.NewFileStore(path)
	if err := fresh.Load(); err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	list := fresh.List()
	if len(list) != 1 {
		t.Fatalf("stored registrations = %d, want 1", len(list))
	}
	if list[0].ThreadReplies == nil || !*list[0].ThreadReplies {
		t.Fatalf("stored ThreadReplies = %v, want true", list[0].ThreadReplies)
	}
	// SetThreadReplies on an unknown session is a silent no-op.
	svc.SetThreadReplies("sess-9", true)
}

func TestCheckServiceIOSAndNoHost(t *testing.T) {
	t.Run("ios tokenless skipped", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		svc, _ := newCheckService(t, sender, clock)
		secret := testSecret(t)
		// iOS with no device token cannot receive a push.
		if err := svc.Register("sess-ios", push.Viewer{MemberID: "member-1", Protocol: 10}, iosStored(t, "sess-ios", secret, true, nil)); err != nil {
			t.Fatalf("Register ios tokenless: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls for tokenless ios = %d, want 0", sender.count())
		}
		// With a token it sends on the iOS platform.
		token := "ios-device-token"
		if err := svc.Register("sess-ios", push.Viewer{MemberID: "member-1", Protocol: 10}, iosStored(t, "sess-ios", secret, true, &token)); err != nil {
			t.Fatalf("Register ios with token: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 1 {
			t.Fatalf("sender calls for ios with token = %d, want 1", sender.count())
		}
		call := sender.last()
		if call.req.Platform != push.PlatformIOS {
			t.Fatalf("platform = %q, want ios", call.req.Platform)
		}
		ios, ok := call.req.Push.(push.IOSRelayPush)
		if !ok {
			t.Fatalf("push is %T, want IOSRelayPush", call.req.Push)
		}
		if ios.Environment != "production" || ios.Token != token {
			t.Fatalf("ios push = %+v", ios)
		}
		// Sound "none" is sent as JSON null. A different token: the
		// same token on a second session would evict the first.
		token2 := "ios-device-token-2"
		raw, err := json.Marshal(push.Registration{
			ServerID: "host-1", Token: &token2, Environment: "production", Secret: secret,
			Locale: "en", Away: true, Level: push.LevelAll, Sound: push.SoundNone,
		})
		if err != nil {
			t.Fatalf("marshal silent registration: %v", err)
		}
		silent := push.StoredRegistration{
			SessionID: "sess-silent", MemberID: "member-1", Protocol: 10,
			Capabilities: []string{}, Value: raw,
		}
		if err := svc.Register("sess-silent", push.Viewer{MemberID: "member-1", Protocol: 10}, silent); err != nil {
			t.Fatalf("Register silent ios: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 3 {
			t.Fatalf("sender calls after silent register = %d, want 3 (1 ios + 2)", sender.count())
		}
		// Find the silent session's call (sends run concurrently,
		// so the last call is not necessarily this session's).
		var silentCall *sentCall
		sender.mu.Lock()
		for i := range sender.calls {
			push, ok := sender.calls[i].req.Push.(push.IOSRelayPush)
			if ok && push.SessionID == "sess-silent" {
				c := sender.calls[i]
				silentCall = &c
			}
		}
		sender.mu.Unlock()
		if silentCall == nil {
			t.Fatalf("no relay call for sess-silent")
		}
		ios, ok = silentCall.req.Push.(push.IOSRelayPush)
		if !ok {
			t.Fatalf("push is %T, want IOSRelayPush", silentCall.req.Push)
		}
		if ios.Sound != nil {
			t.Fatalf("silent sound = %v, want nil (JSON null)", ios.Sound)
		}
	})

	t.Run("no host credential", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		dir := t.TempDir()
		store := push.NewFileStore(filepath.Join(dir, push.PushFileName))
		svc, err := push.New(push.Options{
			Store: store, Send: sender,
			ResendDelays: []time.Duration{time.Millisecond},
			FlushDelay:   time.Millisecond,
			Now:          clock.Now,
			Logger:       silentLogger{},
		})
		if err != nil {
			t.Fatalf("push.New without HostID: %v", err)
		}
		svc.Start()
		defer svc.Stop()
		secret := testSecret(t)
		if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, true)); err != nil {
			t.Fatalf("Register: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls without host credential = %d, want 0", sender.count())
		}
	})

	t.Run("not started", func(t *testing.T) {
		clock := &testClock{}
		clock.set(1_700_000_000_000)
		sender := &fakeSender{}
		dir := t.TempDir()
		store := push.NewFileStore(filepath.Join(dir, push.PushFileName))
		svc, err := push.New(push.Options{
			Store: store, Send: sender, HostID: func() string { return "host-1" },
			Logger: silentLogger{},
		})
		if err != nil {
			t.Fatalf("push.New: %v", err)
		}
		// Register and Notify before Start are silent no-ops.
		secret := testSecret(t)
		if err := svc.Register("sess-1", push.Viewer{MemberID: "member-1", Protocol: 10}, androidStored(t, "sess-1", secret, true)); err != nil {
			t.Fatalf("Register before Start: %v", err)
		}
		svc.Notify(context.Background(), testNotice())
		svc.Wait()
		if sender.count() != 0 {
			t.Fatalf("sender calls before Start = %d, want 0", sender.count())
		}
		// New refuses a missing store or sender.
		if _, err := push.New(push.Options{Send: sender}); err == nil {
			t.Fatalf("push.New without Store: no error")
		}
		if _, err := push.New(push.Options{Store: store}); err == nil {
			t.Fatalf("push.New without Send: no error")
		}
	})
}
