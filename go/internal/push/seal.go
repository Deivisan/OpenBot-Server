package push

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Seal constants from live-activity-seal.ts and
// push-notification-seal.ts.
const (
	// SecretBytes is the notification secret size (LIVE_ACTIVITY_SECRET_BYTES).
	SecretBytes = 32
	// NonceBytes is the seal nonce size (LIVE_ACTIVITY_NONCE_BYTES).
	NonceBytes = 16
	// tagBytes is the authentication tag size (TAG_BYTES).
	tagBytes = 16
	// blockBytes is the keystream block size (BLOCK_BYTES).
	blockBytes = 32
)

// Keys are the derived seal/tag keys (PushNotificationKeys).
type Keys struct {
	Seal []byte
	Tag  []byte
}

// base64URL is the unpadded base64url alphabet the seal uses
// (base64Url in live-activity-seal.ts).
var base64URL = base64.RawURLEncoding

var base64URLPattern = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)

// DecodeSecret decodes a registration secret (base64url) to 32 bytes.
// It mirrors decodeLiveActivityBytes: only the base64url alphabet, and
// the length must not be 1 mod 4.
func DecodeSecret(secret string) ([]byte, error) {
	if !base64URLPattern.MatchString(secret) || len(secret)%4 == 1 {
		return nil, fmt.Errorf("push: the notification secret is not valid base64url")
	}
	decoded, err := base64URL.DecodeString(secret)
	if err != nil {
		return nil, fmt.Errorf("push: the notification secret is not valid base64url: %w", err)
	}
	if len(decoded) != SecretBytes {
		return nil, fmt.Errorf("push: the notification secret has a wrong size")
	}
	return decoded, nil
}

// DeriveKeys derives the seal/tag keys from a 32-byte secret
// (pushNotificationKeys: HMAC-SHA256 over "openbot push notification
// seal"/"tag").
func DeriveKeys(secret []byte) (Keys, error) {
	if len(secret) != SecretBytes {
		return Keys{}, fmt.Errorf("push: the notification secret has a wrong size")
	}
	derive := func(label string) []byte {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte("openbot push notification " + label))
		return mac.Sum(nil)
	}
	return Keys{Seal: derive("seal"), Tag: derive("tag")}, nil
}

// DeriveKeysFromSecret decodes a registration secret string and derives
// the keys.
func DeriveKeysFromSecret(secret string) (Keys, error) {
	decoded, err := DecodeSecret(secret)
	if err != nil {
		return Keys{}, err
	}
	return DeriveKeys(decoded)
}

// randomBytes returns n crypto-random bytes.
func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// SealFitted seals content, shrinking it to the relay limit when needed
// (the Bun #send logic): a too-long sealed payload first shrinks the
// preview text by binary search, then falls back to the content without
// preview fields, title truncated to 64 characters and the plain body.
func SealFitted(content Content, keys Keys, random func(n int) ([]byte, error)) (string, error) {
	sealed, err := SealContent(content, keys, random)
	if err != nil {
		return "", err
	}
	if len(sealed) <= SealedLimit {
		return sealed, nil
	}
	if content.PreviewText != "" {
		if fitted := fitPreview(content, keys, random); fitted != "" {
			return fitted, nil
		}
	}
	fallback := content
	fallback.MessageID = ""
	fallback.CreatedAt = ""
	fallback.PreviewText = ""
	fallback.PreviewTruncated = false
	fallback.Title = truncateRunes(fallback.Title, 64)
	return SealContent(fallback, keys, random)
}

// fitPreview binary-searches the longest preview text whose sealed form
// fits the limit (fitPushPreviewText). It returns "" when no prefix fits.
func fitPreview(content Content, keys Keys, random func(n int) ([]byte, error)) string {
	runes := []rune(content.PreviewText)
	low, high := 1, len(runes)-1
	best := ""
	for low <= high {
		mid := (low + high) / 2
		candidate := content
		candidate.PreviewText = strings.TrimRight(string(runes[:mid]), " \t\n\r") + "…"
		candidate.PreviewTruncated = true
		sealed, err := SealContent(candidate, keys, random)
		if err != nil {
			return ""
		}
		if len(sealed) <= SealedLimit {
			best = sealed
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best
}

// truncateRunes truncates s to at most n runes.
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// SealContent seals a notification content: JSON-marshal (without HTML
// escaping, like JSON.stringify), then Seal. The nonce comes from
// random; tests pass a fixed one via SealWithNonce.
func SealContent(content Content, keys Keys, random func(n int) ([]byte, error)) (string, error) {
	nonce, err := random(NonceBytes)
	if err != nil {
		return "", fmt.Errorf("push: seal nonce: %w", err)
	}
	return SealWithNonce(content, keys, nonce)
}

// SealWithNonce seals content with an explicit nonce (deterministic for
// tests and for cross-checks against the TypeScript implementation).
func SealWithNonce(content Content, keys Keys, nonce []byte) (string, error) {
	if len(nonce) != NonceBytes {
		return "", fmt.Errorf("push: the seal nonce has a wrong size")
	}
	if len(keys.Seal) == 0 || len(keys.Tag) == 0 {
		return "", fmt.Errorf("push: seal keys are empty")
	}
	plain, err := marshalContent(content)
	if err != nil {
		return "", err
	}
	cipher := xorStream(plain, keys.Seal, nonce)
	body := append(append([]byte{}, nonce...), cipher...)
	tag := hmacTag(keys.Tag, body)
	return base64URL.EncodeToString(append(body, tag...)), nil
}

// OpenSealed opens a sealed payload and validates the content shape
// (openPushNotification): the server id must match, agentId/title/body
// must be strings, kind must be known, threadId null or a string.
func OpenSealed(sealed string, keys Keys, expectedServerID string) (Content, error) {
	plain, err := openSealed(sealed, keys)
	if err != nil {
		return Content{}, err
	}
	var raw struct {
		ServerID         string  `json:"serverId"`
		AgentID          string  `json:"agentId"`
		ThreadID         *string `json:"threadId"`
		Kind             Kind    `json:"kind"`
		Title            string  `json:"title"`
		Body             string  `json:"body"`
		MessageID        string  `json:"messageId"`
		CreatedAt        string  `json:"createdAt"`
		PreviewText      string  `json:"previewText"`
		PreviewTruncated bool    `json:"previewTruncated"`
		UnreadCount      int     `json:"unreadCount"`
	}
	dec := json.NewDecoder(bytes.NewReader(plain))
	if err := dec.Decode(&raw); err != nil {
		return Content{}, fmt.Errorf("push: sealed content is not valid JSON: %w", err)
	}
	if raw.ServerID != expectedServerID {
		return Content{}, fmt.Errorf("push: sealed content serverId mismatch")
	}
	if raw.AgentID == "" || raw.Title == "" || raw.Body == "" {
		return Content{}, fmt.Errorf("push: sealed content is missing agentId, title or body")
	}
	if !ValidKind(raw.Kind) {
		return Content{}, fmt.Errorf("push: sealed content kind %q is not valid", raw.Kind)
	}
	content := Content{
		ServerID: raw.ServerID,
		AgentID:  raw.AgentID,
		ThreadID: raw.ThreadID,
		Kind:     raw.Kind,
		Title:    raw.Title,
		Body:     raw.Body,
	}
	if raw.MessageID != "" {
		content.MessageID = raw.MessageID
	}
	if raw.CreatedAt != "" {
		content.CreatedAt = raw.CreatedAt
	}
	if raw.PreviewText != "" {
		content.PreviewText = raw.PreviewText
	}
	if raw.PreviewTruncated {
		content.PreviewTruncated = true
	}
	// Absent in old payloads (zero value); a negative count is clamped —
	// the field is only ever written by noticeContent with a positive
	// value, so anything else is a corrupt or hand-made payload.
	if raw.UnreadCount > 0 {
		content.UnreadCount = raw.UnreadCount
	}
	return content, nil
}

// openSealed verifies the tag and decrypts a sealed payload
// (openLiveActivity).
func openSealed(sealed string, keys Keys) ([]byte, error) {
	if !base64URLPattern.MatchString(sealed) || len(sealed)%4 == 1 {
		return nil, fmt.Errorf("push: sealed payload is not valid base64url")
	}
	bytes, err := base64URL.DecodeString(sealed)
	if err != nil {
		return nil, fmt.Errorf("push: sealed payload is not valid base64url: %w", err)
	}
	if len(bytes) <= NonceBytes+tagBytes {
		return nil, fmt.Errorf("push: sealed payload is too short")
	}
	body := bytes[:len(bytes)-tagBytes]
	tag := bytes[len(bytes)-tagBytes:]
	expected := hmacTag(keys.Tag, body)
	if subtle.ConstantTimeCompare(tag, expected) != 1 {
		return nil, fmt.Errorf("push: sealed payload tag mismatch")
	}
	nonce := body[:NonceBytes]
	cipher := body[NonceBytes:]
	plain := xorStream(cipher, keys.Seal, nonce)
	if !utf8.Valid(plain) {
		return nil, fmt.Errorf("push: sealed payload is not valid UTF-8")
	}
	return plain, nil
}

// xorStream XORs data with the HMAC-SHA256 keystream: block i is
// HMAC-SHA256(sealKey, nonce || counterBE32(i)), 32 bytes per block
// (sealLiveActivity).
func xorStream(data, sealKey, nonce []byte) []byte {
	out := make([]byte, len(data))
	for offset := 0; offset < len(data); offset += blockBytes {
		stream := hmacBlock(sealKey, nonce, offset/blockBytes)
		for i := 0; i < blockBytes && offset+i < len(data); i++ {
			out[offset+i] = data[offset+i] ^ stream[i]
		}
	}
	return out
}

// hmacBlock returns HMAC-SHA256(key, nonce || counterBE32(block)).
func hmacBlock(key, nonce []byte, block int) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(nonce)
	var counter [4]byte
	binary.BigEndian.PutUint32(counter[:], uint32(block))
	mac.Write(counter[:])
	return mac.Sum(nil)
}

// hmacTag returns the first tagBytes of HMAC-SHA256(key, body).
func hmacTag(key, body []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return mac.Sum(nil)[:tagBytes]
}

// marshalContent marshals a Content like JSON.stringify: field order is
// the struct order and <, > and & are NOT escaped.
func marshalContent(content Content) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(content); err != nil {
		return nil, fmt.Errorf("push: marshal content: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
