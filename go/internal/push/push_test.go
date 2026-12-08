package push

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// testSecret returns a fixed valid 32-byte secret (base64url).
func testSecret() string {
	secret := make([]byte, SecretBytes)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	return base64.RawURLEncoding.EncodeToString(secret)
}

func androidToken() string { return "android-token-0123456789abcdef0123456789" }

func testAndroidStored(sessionID string) StoredRegistration {
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(),
		Locale: "en", Away: false, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	return StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: []string{"push-notifications-v1"},
		Platform:     "android", Value: raw,
	}
}

func testIOSStored(sessionID string) StoredRegistration {
	token := "ios-token-0123456789abcdef"
	raw, _ := json.Marshal(Registration{
		ServerID: "host-1", Token: &token, Environment: "production", Secret: testSecret(),
		Locale: "en", Away: false, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	return StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: []string{"push-notifications-v1"},
		Value:        raw,
	}
}

// mockSender records relay sends and plays back scripted results.
type mockSender struct {
	mu      sync.Mutex
	calls   []RelayRequest
	results []any // SendResult or error, consumed in order
}

func (m *mockSender) Send(_ context.Context, _ string, req RelayRequest) (SendResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, req)
	if len(m.results) > 0 {
		r := m.results[0]
		m.results = m.results[1:]
		if err, ok := r.(error); ok {
			return "", err
		}
		return r.(SendResult), nil
	}
	return SendSent, nil
}

func (m *mockSender) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// mockLogger captures warnings.
type mockLogger struct {
	mu    sync.Mutex
	warns []string
}

func (l *mockLogger) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(msg, args...))
}

func (l *mockLogger) warned() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
}

// memStore is an in-memory RegistrationStore for service tests.
type memStore struct {
	mu   sync.Mutex
	list []StoredRegistration
}

func (m *memStore) List() []StoredRegistration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]StoredRegistration(nil), m.list...)
}

func (m *memStore) Replace(rs []StoredRegistration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.list = append([]StoredRegistration(nil), rs...)
	return nil
}

func newTestService(t *testing.T, sender RelaySender) (*Service, *mockLogger, *memStore) {
	t.Helper()
	logger := &mockLogger{}
	st := &memStore{}
	now := time.Now().UnixMilli()
	svc, err := New(Options{
		Store:        st,
		Send:         sender,
		HostID:       func() string { return "host-1" },
		Now:          func() int64 { return now },
		ResendDelays: []time.Duration{time.Millisecond, time.Millisecond},
		FlushDelay:   time.Millisecond,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)
	return svc, logger, st
}

func testNotice() Notice {
	return Notice{AgentID: "agent-1", ThreadID: "thread-1", Kind: KindReply, Title: "Agent", Body: "Hello"}
}

func TestSealRoundTrip(t *testing.T) {
	secret, err := DecodeSecret(testSecret())
	if err != nil {
		t.Fatalf("DecodeSecret: %v", err)
	}
	keys, err := DeriveKeys(secret)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	thread := "thread-1"
	content := Content{ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread, Kind: KindReply, Title: "T", Body: "B"}
	nonce := make([]byte, NonceBytes)
	for i := range nonce {
		nonce[i] = byte(0xA0 + i)
	}
	sealed, err := SealWithNonce(content, keys, nonce)
	if err != nil {
		t.Fatalf("SealWithNonce: %v", err)
	}
	if strings.ContainsAny(sealed, "+/=") {
		t.Fatalf("sealed payload is not base64url: %q", sealed)
	}
	opened, err := OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed: %v", err)
	}
	if !reflect.DeepEqual(opened, content) {
		t.Fatalf("round trip mismatch: got %+v, want %+v", opened, content)
	}
	// Wrong server id fails.
	if _, err := OpenSealed(sealed, keys, "other-host"); err == nil {
		t.Fatal("OpenSealed with wrong server id succeeded")
	}
	// Tampering fails (flip a middle character, which always changes
	// decoded bytes; the last base64url character may hold unused bits).
	mid := len(sealed) / 2
	repl := byte('A')
	if sealed[mid] == 'A' {
		repl = 'B'
	}
	tampered := sealed[:mid] + string(repl) + sealed[mid+1:]
	if _, err := OpenSealed(tampered, keys, "host-1"); err == nil {
		t.Fatal("OpenSealed with tampered payload succeeded")
	}
	// Wrong-size secret fails.
	if _, err := DeriveKeys([]byte("short")); err == nil {
		t.Fatal("DeriveKeys with short secret succeeded")
	}
	if _, err := DecodeSecret("%%%"); err == nil {
		t.Fatal("DecodeSecret with invalid base64url succeeded")
	}
}

func TestMarshalContentFieldOrder(t *testing.T) {
	thread := "thread-1"
	content := Content{ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread, Kind: KindReply, Title: "T", Body: "B"}
	raw, err := marshalContent(content)
	if err != nil {
		t.Fatalf("marshalContent: %v", err)
	}
	want := `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B"}`
	if string(raw) != want {
		t.Fatalf("marshal mismatch:\n got %s\nwant %s", raw, want)
	}
	// HTML characters are not escaped (JSON.stringify parity).
	content.Body = "a <b> & c"
	raw, _ = marshalContent(content)
	if !strings.Contains(string(raw), `"body":"a <b> & c"`) {
		t.Fatalf("HTML escaping differs from JSON.stringify: %s", raw)
	}
}

func TestSealFittedRespectsLimit(t *testing.T) {
	secret, _ := DecodeSecret(testSecret())
	keys, _ := DeriveKeys(secret)
	content := Content{
		ServerID: "host-1", AgentID: "agent-1", Kind: KindReply,
		Title: "T", Body: "B",
		PreviewText: strings.Repeat("x", 5000),
	}
	sealed, err := SealFitted(content, keys, randomBytes)
	if err != nil {
		t.Fatalf("SealFitted: %v", err)
	}
	if len(sealed) > SealedLimit {
		t.Fatalf("sealed length %d exceeds limit %d", len(sealed), SealedLimit)
	}
	opened, err := OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed fitted: %v", err)
	}
	if !opened.PreviewTruncated {
		t.Fatal("fitted content should be marked previewTruncated")
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/openbot-push-notifications-v1.json"
	fs := NewFileStore(path)
	if err := fs.Load(); err != nil {
		t.Fatalf("Load missing file: %v", err)
	}
	if got := fs.List(); len(got) != 0 {
		t.Fatalf("empty store list = %d, want 0", len(got))
	}
	stored := testAndroidStored("sess-1")
	if err := fs.Replace([]StoredRegistration{stored}); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	// Reload and check away was forced true (startAway).
	fs2 := NewFileStore(path)
	if err := fs2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	list := fs2.List()
	if len(list) != 1 {
		t.Fatalf("list = %d, want 1", len(list))
	}
	value, err := decodeValue(list[0])
	if err != nil {
		t.Fatalf("decodeValue: %v", err)
	}
	if !value.away {
		t.Fatal("stored registration should reload away=true")
	}
	// Invalid entries are dropped on load.
	raw, _ := json.Marshal(map[string]any{"version": 1, "registrations": []any{
		map[string]any{"sessionId": "bad", "memberId": "m", "protocol": 10, "capabilities": []string{}, "value": map[string]any{"serverId": "h"}},
		map[string]any{"sessionId": "good", "memberId": "m", "protocol": 10, "capabilities": []string{}, "platform": "android", "value": map[string]any{
			"serverId": "host-1", "token": androidToken(), "secret": testSecret(), "locale": "en",
			"away": true, "level": "all", "preview": true, "sound": "default",
		}},
	}})
	if err := writeFile(path, raw); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	fs3 := NewFileStore(path)
	if err := fs3.Load(); err != nil {
		t.Fatalf("Load with invalid entry: %v", err)
	}
	if got := fs3.List(); len(got) != 1 || got[0].SessionID != "good" {
		t.Fatalf("list after invalid drop = %+v", got)
	}
}

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}

func TestRegisterInvalidSecret(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	bad := testAndroidStored("sess-1")
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: "not-valid!!", Locale: "en",
		Level: LevelAll, Sound: SoundDefault,
	})
	bad.Value = raw
	err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, bad)
	if err == nil {
		t.Fatal("Register with invalid secret succeeded")
	}
}

func TestHeldAwaySemantics(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)

	// Away phone: sends immediately.
	away := testAndroidStored("sess-away")
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Away: true, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	away.Value = raw
	if err := svc.Register("sess-away", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register away: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := sender.callCount(); got != 1 {
		t.Fatalf("away phone calls = %d, want 1", got)
	}

	// Connected, not-away phone: held, not sent.
	held := testAndroidStored("sess-held")
	if err := svc.Register("sess-held", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, held); err != nil {
		t.Fatalf("Register held: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := sender.callCount(); got != 1 {
		t.Fatalf("held phone calls = %d, want 1 (held, not sent)", got)
	}

	// Disconnect flushes the held event.
	svc.Disconnected("sess-held")
	time.Sleep(50 * time.Millisecond)
	svc.Wait()
	if got := sender.callCount(); got != 2 {
		t.Fatalf("after disconnect calls = %d, want 2", got)
	}

	// Reconnect while not away drops held events.
	svc.Reconnected("sess-held")
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := sender.callCount(); got != 2 {
		t.Fatalf("reconnected hold calls = %d, want 2", got)
	}
	svc.Reconnected("sess-held")
	svc.Disconnected("sess-held")
	time.Sleep(50 * time.Millisecond)
	svc.Wait()
	if got := sender.callCount(); got != 2 {
		t.Fatalf("dropped held calls = %d, want 2", got)
	}
}

func TestResolveRequestDropsHeld(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	if err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, testAndroidStored("sess-1")); err != nil {
		t.Fatalf("Register: %v", err)
	}
	notice := testNotice()
	notice.Kind = KindInput
	notice.RequestID = "req-1"
	svc.Notify(context.Background(), notice)
	svc.Wait()
	if got := sender.callCount(); got != 0 {
		t.Fatalf("calls = %d, want 0 (held)", got)
	}
	svc.ResolveRequest("agent-1", "req-1")
	svc.Disconnected("sess-1")
	time.Sleep(50 * time.Millisecond)
	svc.Wait()
	if got := sender.callCount(); got != 0 {
		t.Fatalf("resolved held calls = %d, want 0", got)
	}
}

func TestMutedAndVoiceCallSuppress(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	muted := testAndroidStored("sess-1")
	// mutedUntil is seconds; set it an hour ahead.
	future := time.Now().Unix() + 3600
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Level: LevelAll, Sound: SoundDefault, MutedUntil: &future,
	})
	muted.Value = raw
	if err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, muted); err != nil {
		t.Fatalf("Register muted: %v", err)
	}
	// Away so it would send if not muted.
	svc.Disconnected("sess-1")
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := sender.callCount(); got != 0 {
		t.Fatalf("muted calls = %d, want 0", got)
	}

	// Voice call quiet.
	sender2 := &mockSender{}
	svc2, _, _ := newTestService(t, sender2)
	away := testAndroidStored("sess-2")
	raw, _ = json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Away: true, Level: LevelAll, Sound: SoundDefault,
	})
	away.Value = raw
	if err := svc2.Register("sess-2", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register voice: %v", err)
	}
	svc2.SetVoiceCall("sess-2", []string{"agent-1"}, []string{"thread-1"})
	svc2.Notify(context.Background(), testNotice())
	svc2.Wait()
	if got := sender2.callCount(); got != 0 {
		t.Fatalf("voice-call calls = %d, want 0", got)
	}
}

func TestResendAndFailureLogged(t *testing.T) {
	sender := &mockSender{results: []any{
		fmt.Errorf("relay down"), fmt.Errorf("relay down"), SendSent,
	}}
	svc, logger, _ := newTestService(t, sender)
	away := testAndroidStored("sess-1")
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Away: true, Level: LevelAll, Sound: SoundDefault,
	})
	away.Value = raw
	if err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := sender.callCount(); got != 3 {
		t.Fatalf("resend calls = %d, want 3", got)
	}
	if warns := logger.warned(); len(warns) != 0 {
		t.Fatalf("warnings = %v, want none (eventual success)", warns)
	}

	// Permanent failure is logged.
	sender2 := &mockSender{results: []any{
		fmt.Errorf("relay down"), fmt.Errorf("relay down"), fmt.Errorf("relay down"),
	}}
	svc2, logger2, _ := newTestService(t, sender2)
	if err := svc2.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc2.Notify(context.Background(), testNotice())
	svc2.Wait()
	if got := sender2.callCount(); got != 3 {
		t.Fatalf("failed calls = %d, want 3 (initial + 2 retries)", got)
	}
	warns := logger2.warned()
	if len(warns) != 1 || !strings.Contains(warns[0], "was not sent") {
		t.Fatalf("warnings = %v, want one 'was not sent'", warns)
	}
}

func TestGoneRemovesRegistration(t *testing.T) {
	sender := &mockSender{results: []any{SendGone}}
	svc, _, st := newTestService(t, sender)
	away := testAndroidStored("sess-1")
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Away: true, Level: LevelAll, Sound: SoundDefault,
	})
	away.Value = raw
	if err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc.Notify(context.Background(), testNotice())
	svc.Wait()
	if got := len(st.List()); got != 0 {
		t.Fatalf("registrations after gone = %d, want 0", got)
	}
}

func TestCentralRelayShape(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
	}))
	defer server.Close()

	relay := &CentralRelay{
		BaseURL:      server.URL,
		HTTP:         server.Client(),
		MachineToken: func(_ context.Context, _ string) (string, error) { return "machine-1", nil },
	}
	req := RelayRequest{
		Platform: PlatformAndroid,
		Push: AndroidRelayPush{
			Token: androidToken(), SessionID: "sess-1", Sealed: "sealed-payload", Timestamp: 123,
		},
	}
	result, err := relay.Send(context.Background(), "host-1", req)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if result != SendSent {
		t.Fatalf("result = %q, want sent", result)
	}
	if gotPath != "/v2/remote/hosts/host-1/android-notification" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotBody["machineToken"] != "machine-1" || gotBody["token"] != androidToken() || gotBody["sealed"] != "sealed-payload" {
		t.Fatalf("body = %v", gotBody)
	}

	// 410 means gone.
	status = http.StatusGone
	result, err = relay.Send(context.Background(), "host-1", req)
	if err != nil || result != SendGone {
		t.Fatalf("410: result=%q err=%v, want gone, nil", result, err)
	}

	// 500 is a failure.
	status = http.StatusInternalServerError
	if _, err := relay.Send(context.Background(), "host-1", req); err == nil {
		t.Fatal("500: expected error")
	}

	// iOS uses the /notification route.
	status = http.StatusOK
	iosReq := RelayRequest{
		Platform: PlatformIOS,
		Push: IOSRelayPush{
			Token: "ios-token", Environment: "production", SessionID: "sess-2", Sealed: "s", Timestamp: 1,
		},
	}
	result, err = relay.Send(context.Background(), "host-1", iosReq)
	if err != nil {
		t.Fatalf("iOS Send: %v", err)
	}
	if result != SendSent {
		t.Fatalf("iOS result = %q, want sent", result)
	}
	if gotPath != "/v2/remote/hosts/host-1/notification" {
		t.Fatalf("iOS path = %q", gotPath)
	}
}
