package push

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Badge count (Server #24, go-wave2-scope-addendum item 7): the sealed
// push payload carries the unread-message count the app renders as the
// notification number. The field is additive: old payloads without it
// decode with UnreadCount 0, and payloads with a zero count serialize
// byte-identical to the Bun host's (the field is omitted).

func testKeys(t *testing.T) Keys {
	t.Helper()
	secret, err := DecodeSecret(testSecret())
	if err != nil {
		t.Fatalf("DecodeSecret: %v", err)
	}
	keys, err := DeriveKeys(secret)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	return keys
}

func testNonce() []byte {
	nonce := make([]byte, NonceBytes)
	for i := range nonce {
		nonce[i] = byte(0xA0 + i)
	}
	return nonce
}

// sealRawJSON seals an arbitrary JSON string with the same envelope as
// SealWithNonce, so tests can craft payloads no Go Content value would
// produce (old payloads without the field, foreign senders, bad values).
func sealRawJSON(t *testing.T, keys Keys, plain string) string {
	t.Helper()
	nonce := testNonce()
	cipher := xorStream([]byte(plain), keys.Seal, nonce)
	body := append(append([]byte{}, nonce...), cipher...)
	tag := hmacTag(keys.Tag, body)
	return base64URL.EncodeToString(append(body, tag...))
}

func TestBadgeCountSealRoundTrip(t *testing.T) {
	keys := testKeys(t)
	thread := "thread-1"
	for _, count := range []int{0, 1, 42} {
		content := Content{
			ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread,
			Kind: KindReply, Title: "T", Body: "B", UnreadCount: count,
		}
		sealed, err := SealWithNonce(content, keys, testNonce())
		if err != nil {
			t.Fatalf("count %d: SealWithNonce: %v", count, err)
		}
		opened, err := OpenSealed(sealed, keys, "host-1")
		if err != nil {
			t.Fatalf("count %d: OpenSealed: %v", count, err)
		}
		if !reflect.DeepEqual(opened, content) {
			t.Fatalf("count %d: round trip mismatch: got %+v, want %+v", count, opened, content)
		}
	}

	// A zero count is omitted: the sealed JSON is byte-identical to the
	// payload shape the Bun host (and old Go) seals.
	content := Content{
		ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread,
		Kind: KindReply, Title: "T", Body: "B",
	}
	raw, err := marshalContent(content)
	if err != nil {
		t.Fatalf("marshalContent: %v", err)
	}
	want := `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B"}`
	if string(raw) != want {
		t.Fatalf("zero-count marshal mismatch:\n got %s\nwant %s", raw, want)
	}

	// A positive count is appended last, after the preview fields.
	content.UnreadCount = 42
	raw, err = marshalContent(content)
	if err != nil {
		t.Fatalf("marshalContent: %v", err)
	}
	want = `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B","unreadCount":42}`
	if string(raw) != want {
		t.Fatalf("count marshal mismatch:\n got %s\nwant %s", raw, want)
	}
}

func TestBadgeCountOldPayloadCompat(t *testing.T) {
	keys := testKeys(t)

	// Old payload: no unreadCount field at all (what the Bun host and
	// old Go seal today). It must decode fine, with UnreadCount 0.
	oldJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B"}`
	opened, err := OpenSealed(sealRawJSON(t, keys, oldJSON), keys, "host-1")
	if err != nil {
		t.Fatalf("old payload OpenSealed: %v", err)
	}
	if opened.UnreadCount != 0 {
		t.Fatalf("old payload UnreadCount = %d, want 0", opened.UnreadCount)
	}
	if opened.AgentID != "agent-1" || opened.Title != "T" || opened.Body != "B" {
		t.Fatalf("old payload content lost: %+v", opened)
	}

	// Foreign sender: raw JSON with the field (what the future TS sender
	// seals). The decoder must read the count.
	newJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"reply","title":"T","body":"B","unreadCount":42}`
	opened, err = OpenSealed(sealRawJSON(t, keys, newJSON), keys, "host-1")
	if err != nil {
		t.Fatalf("new payload OpenSealed: %v", err)
	}
	if opened.UnreadCount != 42 {
		t.Fatalf("new payload UnreadCount = %d, want 42", opened.UnreadCount)
	}

	// A negative count in a sealed payload never surfaces: it clamps to 0.
	badJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"reply","title":"T","body":"B","unreadCount":-3}`
	opened, err = OpenSealed(sealRawJSON(t, keys, badJSON), keys, "host-1")
	if err != nil {
		t.Fatalf("negative payload OpenSealed: %v", err)
	}
	if opened.UnreadCount != 0 {
		t.Fatalf("negative payload UnreadCount = %d, want 0", opened.UnreadCount)
	}
}

func TestBadgeCountServiceSendsCount(t *testing.T) {
	keys := testKeys(t)
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	away := testAndroidStored("sess-1")
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(), Locale: "en",
		Away: true, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	away.Value = raw
	if err := svc.Register("sess-1", Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, away); err != nil {
		t.Fatalf("Register: %v", err)
	}

	sealedOf := func(t *testing.T) string {
		t.Helper()
		sender.mu.Lock()
		defer sender.mu.Unlock()
		if len(sender.calls) == 0 {
			t.Fatal("no relay call recorded")
		}
		push, ok := sender.calls[len(sender.calls)-1].Push.(AndroidRelayPush)
		if !ok {
			t.Fatalf("push is %T, want AndroidRelayPush", sender.calls[len(sender.calls)-1].Push)
		}
		return push.Sealed
	}

	// A notice with 42 unread seals the count.
	notice := testNotice()
	notice.UnreadCount = 42
	svc.Notify(context.Background(), notice)
	svc.Wait()
	opened, err := OpenSealed(sealedOf(t), keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed sent payload: %v", err)
	}
	if opened.UnreadCount != 42 {
		t.Fatalf("sent UnreadCount = %d, want 42", opened.UnreadCount)
	}

	// A notice with 0 unread seals no field at all.
	notice.UnreadCount = 0
	svc.Notify(context.Background(), notice)
	svc.Wait()
	plain, err := openSealed(sealedOf(t), keys)
	if err != nil {
		t.Fatalf("openSealed sent payload: %v", err)
	}
	if strings.Contains(string(plain), "unreadCount") {
		t.Fatalf("zero-count sealed plaintext contains unreadCount: %s", plain)
	}

	// A negative count clamps to zero instead of sealing a bogus number.
	notice.UnreadCount = -5
	svc.Notify(context.Background(), notice)
	svc.Wait()
	plain, err = openSealed(sealedOf(t), keys)
	if err != nil {
		t.Fatalf("openSealed sent payload: %v", err)
	}
	if strings.Contains(string(plain), "unreadCount") {
		t.Fatalf("negative-count sealed plaintext contains unreadCount: %s", plain)
	}
}
