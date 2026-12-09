package pushcheck

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// testSecret returns a fresh 32-byte notification secret, base64url
// encoded (the registration secret form).
func testSecret(t *testing.T) string {
	t.Helper()
	secret := make([]byte, push.SecretBytes)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(secret)
}

// testKeys derives seal/tag keys from a fresh secret.
func testKeys(t *testing.T) push.Keys {
	t.Helper()
	keys, err := push.DeriveKeysFromSecret(testSecret(t))
	if err != nil {
		t.Fatalf("DeriveKeysFromSecret: %v", err)
	}
	return keys
}

// fixedNonce is the deterministic seal nonce the checks use.
func fixedNonce() []byte {
	nonce := make([]byte, push.NonceBytes)
	for i := range nonce {
		nonce[i] = byte(0xA0 + i)
	}
	return nonce
}

// sealRaw seals an arbitrary JSON string with the same envelope
// SealWithNonce uses (nonce || HMAC-stream cipher || 16-byte tag), so
// the check can craft payloads no Go Content value would produce
// (old payloads, unknown kinds, bad values). It re-implements the
// envelope independently from the documented algorithm, so a
// divergence between the two implementations is visible.
func sealRaw(t *testing.T, keys push.Keys, plain string) string {
	t.Helper()
	nonce := fixedNonce()
	cipher := xorSeal([]byte(plain), keys.Seal, nonce)
	body := append(append([]byte{}, nonce...), cipher...)
	mac := hmac.New(sha256.New, keys.Tag)
	mac.Write(body)
	tag := mac.Sum(nil)[:16]
	return base64.RawURLEncoding.EncodeToString(append(body, tag...))
}

// xorSeal XORs data with the HMAC-SHA256 keystream: block i is
// HMAC-SHA256(sealKey, nonce || counterBE32(i)).
func xorSeal(data, sealKey, nonce []byte) []byte {
	out := make([]byte, len(data))
	for off := 0; off < len(data); off += 32 {
		mac := hmac.New(sha256.New, sealKey)
		mac.Write(nonce)
		var counter [4]byte
		binary.BigEndian.PutUint32(counter[:], uint32(off/32))
		mac.Write(counter[:])
		stream := mac.Sum(nil)
		for i := 0; i < 32 && off+i < len(data); i++ {
			out[off+i] = data[off+i] ^ stream[i]
		}
	}
	return out
}

func TestCheckSealRoundTrip(t *testing.T) {
	keys := testKeys(t)
	thread := "thread-1"
	content := push.Content{
		ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread,
		Kind: push.KindReply, Title: "Hello", Body: "The answer is 42.",
		MessageID: "msg-1", CreatedAt: "2026-12-08T00:00:00Z",
		PreviewText: "The answer is 42.", PreviewTruncated: true,
		UnreadCount: 3,
	}
	sealed, err := push.SealWithNonce(content, keys, fixedNonce())
	if err != nil {
		t.Fatalf("SealWithNonce: %v", err)
	}
	opened, err := push.OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed: %v", err)
	}
	if !reflect.DeepEqual(opened, content) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", opened, content)
	}

	// A null threadId round-trips as nil.
	content.ThreadID = nil
	content.UnreadCount = 0
	sealed, err = push.SealWithNonce(content, keys, fixedNonce())
	if err != nil {
		t.Fatalf("SealWithNonce null thread: %v", err)
	}
	opened, err = push.OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed null thread: %v", err)
	}
	if opened.ThreadID != nil {
		t.Fatalf("null thread opened as %v", opened.ThreadID)
	}
	if opened.UnreadCount != 0 {
		t.Fatalf("zero count opened as %d", opened.UnreadCount)
	}

	// SealContent with a random source seals and opens too.
	sealed, err = push.SealContent(content, keys, func(n int) ([]byte, error) {
		return fixedNonce()[:n], nil
	})
	if err != nil {
		t.Fatalf("SealContent: %v", err)
	}
	if _, err := push.OpenSealed(sealed, keys, "host-1"); err != nil {
		t.Fatalf("OpenSealed SealContent: %v", err)
	}
}

func TestCheckSealRefusals(t *testing.T) {
	keys := testKeys(t)
	content := push.Content{
		ServerID: "host-1", AgentID: "agent-1",
		Kind: push.KindReply, Title: "T", Body: "B",
	}
	sealed, err := push.SealWithNonce(content, keys, fixedNonce())
	if err != nil {
		t.Fatalf("SealWithNonce: %v", err)
	}

	// A tampered payload fails the tag check. Flip a character in the
	// middle of the encoding: the last character may only carry padding
	// bits, so flipping it can decode to identical bytes.
	mid := len(sealed) / 2
	tampered := sealed[:mid] + "A" + sealed[mid+1:]
	if sealed[mid] == 'A' {
		tampered = sealed[:mid] + "B" + sealed[mid+1:]
	}
	if _, err := push.OpenSealed(tampered, keys, "host-1"); err == nil {
		t.Fatalf("OpenSealed tampered: no error")
	}

	// The wrong server id refuses, as does a payload sealed under
	// different keys.
	if _, err := push.OpenSealed(sealed, keys, "host-2"); err == nil {
		t.Fatalf("OpenSealed wrong server: no error")
	}
	other := testKeys(t)
	if _, err := push.OpenSealed(sealed, other, "host-1"); err == nil {
		t.Fatalf("OpenSealed wrong keys: no error")
	}
	if _, err := push.OpenSealed("!!!not-base64url!!!", keys, "host-1"); err == nil {
		t.Fatalf("OpenSealed bad alphabet: no error")
	}
	if _, err := push.OpenSealed("AAAA", keys, "host-1"); err == nil {
		t.Fatalf("OpenSealed too short: no error")
	}

	// Crafted payloads: an unknown kind and a missing title refuse.
	badKind := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"nope","title":"T","body":"B"}`
	if _, err := push.OpenSealed(sealRaw(t, keys, badKind), keys, "host-1"); err == nil {
		t.Fatalf("OpenSealed unknown kind: no error")
	}
	noTitle := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"reply","title":"","body":"B"}`
	if _, err := push.OpenSealed(sealRaw(t, keys, noTitle), keys, "host-1"); err == nil {
		t.Fatalf("OpenSealed empty title: no error")
	}

	// Sealing refuses empty keys and a wrong-size nonce.
	if _, err := push.SealWithNonce(content, push.Keys{}, fixedNonce()); err == nil {
		t.Fatalf("SealWithNonce empty keys: no error")
	}
	if _, err := push.SealWithNonce(content, keys, []byte{1, 2, 3}); err == nil {
		t.Fatalf("SealWithNonce short nonce: no error")
	}
}

func TestCheckSealKeys(t *testing.T) {
	if _, err := push.DecodeSecret("!!!"); err == nil {
		t.Fatalf("DecodeSecret bad alphabet: no error")
	}
	if _, err := push.DecodeSecret("AAAA"); err == nil {
		t.Fatalf("DecodeSecret short secret: no error")
	}
	// 31 bytes is the wrong size; 32 bytes is fine.
	short := base64.RawURLEncoding.EncodeToString(make([]byte, 31))
	if _, err := push.DecodeSecret(short); err == nil {
		t.Fatalf("DecodeSecret 31 bytes: no error")
	}
	secret := testSecret(t)
	decoded, err := push.DecodeSecret(secret)
	if err != nil {
		t.Fatalf("DecodeSecret valid: %v", err)
	}
	if len(decoded) != push.SecretBytes {
		t.Fatalf("DecodeSecret len = %d, want %d", len(decoded), push.SecretBytes)
	}
	if _, err := push.DeriveKeys(make([]byte, 31)); err == nil {
		t.Fatalf("DeriveKeys 31 bytes: no error")
	}
	keys, err := push.DeriveKeys(decoded)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	if len(keys.Seal) != 32 || len(keys.Tag) != 32 {
		t.Fatalf("DeriveKeys key sizes = %d/%d, want 32/32", len(keys.Seal), len(keys.Tag))
	}
	// Derivation is deterministic and the two keys differ.
	again, err := push.DeriveKeys(decoded)
	if err != nil {
		t.Fatalf("DeriveKeys again: %v", err)
	}
	if !bytes.Equal(keys.Seal, again.Seal) || !bytes.Equal(keys.Tag, again.Tag) {
		t.Fatalf("DeriveKeys not deterministic")
	}
	if bytes.Equal(keys.Seal, keys.Tag) {
		t.Fatalf("seal and tag keys are identical")
	}

	if !push.ValidKind(push.KindReply) || !push.ValidKind(push.KindWorkflow) {
		t.Fatalf("ValidKind known: false")
	}
	if push.ValidKind("nope") {
		t.Fatalf("ValidKind unknown: true")
	}
	if !push.ValidSound(push.SoundDefault) || !push.ValidSound(push.SoundNone) {
		t.Fatalf("ValidSound known: false")
	}
	if push.ValidSound("loud") {
		t.Fatalf("ValidSound unknown: true")
	}
}

func TestCheckSealFitted(t *testing.T) {
	keys := testKeys(t)
	// A preview far over the relay limit still seals under it: the
	// preview shrinks (or falls back) instead of failing.
	big := push.Content{
		ServerID: "host-1", AgentID: "agent-1",
		Kind: push.KindReply, Title: "T", Body: "B",
		MessageID: "msg-1", CreatedAt: "2026-12-08T00:00:00Z",
		PreviewText: strings.Repeat("x", 5000),
	}
	sealed, err := push.SealFitted(big, keys, func(n int) ([]byte, error) {
		return fixedNonce()[:n], nil
	})
	if err != nil {
		t.Fatalf("SealFitted big preview: %v", err)
	}
	if len(sealed) > push.SealedLimit {
		t.Fatalf("SealFitted len = %d, want <= %d", len(sealed), push.SealedLimit)
	}
	opened, err := push.OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed fitted: %v", err)
	}
	if opened.AgentID != "agent-1" || opened.Title != "T" || opened.Body != "B" {
		t.Fatalf("fitted content lost: %+v", opened)
	}
	// A small payload fits without shrinking.
	small := push.Content{
		ServerID: "host-1", AgentID: "agent-1",
		Kind: push.KindReply, Title: "T", Body: "B", PreviewText: "hi",
	}
	sealed, err = push.SealFitted(small, keys, func(n int) ([]byte, error) {
		return fixedNonce()[:n], nil
	})
	if err != nil {
		t.Fatalf("SealFitted small: %v", err)
	}
	opened, err = push.OpenSealed(sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed small fitted: %v", err)
	}
	if opened.PreviewText != "hi" {
		t.Fatalf("small fitted preview = %q, want hi", opened.PreviewText)
	}
}

func TestCheckBadgeCount(t *testing.T) {
	keys := testKeys(t)
	thread := "thread-1"

	t.Run("round-trip", func(t *testing.T) {
		for _, count := range []int{0, 1, 42} {
			content := push.Content{
				ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread,
				Kind: push.KindReply, Title: "T", Body: "B", UnreadCount: count,
			}
			sealed, err := push.SealWithNonce(content, keys, fixedNonce())
			if err != nil {
				t.Fatalf("count %d: SealWithNonce: %v", count, err)
			}
			opened, err := push.OpenSealed(sealed, keys, "host-1")
			if err != nil {
				t.Fatalf("count %d: OpenSealed: %v", count, err)
			}
			if !reflect.DeepEqual(opened, content) {
				t.Fatalf("count %d: mismatch: got %+v, want %+v", count, opened, content)
			}
		}
	})

	t.Run("old payload compat", func(t *testing.T) {
		// An old payload has no unreadCount field at all: it decodes
		// fine with count zero.
		oldJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B"}`
		opened, err := push.OpenSealed(sealRaw(t, keys, oldJSON), keys, "host-1")
		if err != nil {
			t.Fatalf("old payload OpenSealed: %v", err)
		}
		if opened.UnreadCount != 0 {
			t.Fatalf("old payload UnreadCount = %d, want 0", opened.UnreadCount)
		}
		// A payload from a sender that writes the field reads it.
		newJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"reply","title":"T","body":"B","unreadCount":42}`
		opened, err = push.OpenSealed(sealRaw(t, keys, newJSON), keys, "host-1")
		if err != nil {
			t.Fatalf("new payload OpenSealed: %v", err)
		}
		if opened.UnreadCount != 42 {
			t.Fatalf("new payload UnreadCount = %d, want 42", opened.UnreadCount)
		}
		// A negative count in a sealed payload never surfaces.
		badJSON := `{"serverId":"host-1","agentId":"agent-1","threadId":null,"kind":"reply","title":"T","body":"B","unreadCount":-3}`
		opened, err = push.OpenSealed(sealRaw(t, keys, badJSON), keys, "host-1")
		if err != nil {
			t.Fatalf("negative payload OpenSealed: %v", err)
		}
		if opened.UnreadCount != 0 {
			t.Fatalf("negative payload UnreadCount = %d, want 0", opened.UnreadCount)
		}
	})

	t.Run("marshal omits zero", func(t *testing.T) {
		// The zero-count content marshals without the field: the
		// sealed JSON is the Bun shape, byte for byte.
		content := push.Content{
			ServerID: "host-1", AgentID: "agent-1", ThreadID: &thread,
			Kind: push.KindReply, Title: "T", Body: "B",
		}
		raw, err := json.Marshal(content)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		want := `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B"}`
		if string(raw) != want {
			t.Fatalf("zero-count marshal:\n got %s\nwant %s", raw, want)
		}
		content.UnreadCount = 42
		raw, err = json.Marshal(content)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		want = `{"serverId":"host-1","agentId":"agent-1","threadId":"thread-1","kind":"reply","title":"T","body":"B","unreadCount":42}`
		if string(raw) != want {
			t.Fatalf("count marshal:\n got %s\nwant %s", raw, want)
		}
	})
}
