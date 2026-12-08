package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c, err := EnsureCipher(KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	if !c.MadeKeyFile() {
		t.Fatalf("first EnsureCipher should report MadeKeyFile")
	}
	cases := []string{
		"",
		"hello",
		"olá 🌍 — unicode, accents, emoji",
		strings.Repeat("abcdefgh", 1280), // 10 KiB
	}
	for _, plain := range cases {
		blob, err := c.Encrypt(plain)
		if err != nil {
			t.Fatalf("Encrypt(%q): %v", plain, err)
		}
		if len(blob) < len(Magic)+IVBytes+TagBytes {
			t.Fatalf("Encrypt(%q): envelope too short: %d bytes", plain, len(blob))
		}
		if string(blob[:len(Magic)]) != string(Magic) {
			t.Fatalf("Encrypt(%q): missing obk1 magic", plain)
		}
		got, err := c.Decrypt(blob)
		if err != nil {
			t.Fatalf("Decrypt(%q): %v", plain, err)
		}
		if got != plain {
			t.Fatalf("Decrypt(%q) = %q", plain, got)
		}
	}
	// Same plaintext seals differently each time (random IV), both open.
	a, _ := c.Encrypt("same")
	b, _ := c.Encrypt("same")
	if bytes.Equal(a, b) {
		t.Fatalf("two encryptions of the same plaintext are identical (IV must be random)")
	}
	for _, blob := range [][]byte{a, b} {
		if got, err := c.Decrypt(blob); err != nil || got != "same" {
			t.Fatalf("Decrypt of second encryption: got %q, err %v", got, err)
		}
	}
	// A second Cipher on the same key file opens values sealed by the first.
	c2, err := NewCipher(KeyPath(dir))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	if c2.MadeKeyFile() {
		t.Fatalf("NewCipher should not report MadeKeyFile")
	}
	sealed, err := c.Seal("cross-instance")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if got, err := c2.Open(sealed); err != nil || got != "cross-instance" {
		t.Fatalf("cross-instance Open: got %q, err %v", got, err)
	}
}

// TestEnvelopeLayoutMatchesTS proves the envelope byte layout against the
// TypeScript construction in src/main/secret-storage-cipher.ts (fork, pin
// e65d5921e7):
//
//	const iv = randomBytes(IV_BYTES);
//	const cipher = createCipheriv("aes-256-gcm", fileKey, iv);
//	const encrypted = Buffer.concat([cipher.update(value, "utf8"), cipher.final()]);
//	return Buffer.concat([KEY_FILE_FORMAT, iv, cipher.getAuthTag(), encrypted]);
//
// i.e. "obk1" + IV(12) + auth tag(16) + ciphertext. The test re-implements
// that construction independently (raw AES-GCM, tag split out of Seal's
// trailing-tag output) with a FIXED key and IV and compares byte-for-byte
// with the package output.
func TestEnvelopeLayoutMatchesTS(t *testing.T) {
	key := []byte{
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
		0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
		0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
		0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	}
	iv := []byte{0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xab}
	plaintext := "hello obk1 — fixture probe"

	got, err := encryptWithIV(key, iv, []byte(plaintext))
	if err != nil {
		t.Fatalf("encryptWithIV: %v", err)
	}

	// Independent construction, mirroring the TS lines above.
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	sealed := gcm.Seal(nil, iv, []byte(plaintext), nil) // ciphertext + tag
	tagSize := gcm.Overhead()
	ciphertext, tag := sealed[:len(sealed)-tagSize], sealed[len(sealed)-tagSize:]
	want := make([]byte, 0, len(Magic)+IVBytes+TagBytes+len(plaintext))
	want = append(want, Magic...)
	want = append(want, iv...)
	want = append(want, tag...)
	want = append(want, ciphertext...)
	if !bytes.Equal(got, want) {
		t.Fatalf("envelope layout mismatch:\n got %x\nwant %x", got, want)
	}

	// Offsets, spelled out.
	if string(got[0:4]) != "obk1" {
		t.Fatalf("bytes [0:4] = %q, want obk1", got[0:4])
	}
	if !bytes.Equal(got[4:16], iv) {
		t.Fatalf("bytes [4:16] are not the IV")
	}
	if !bytes.Equal(got[16:32], tag) {
		t.Fatalf("bytes [16:32] are not the auth tag")
	}
	if !bytes.Equal(got[32:], ciphertext) {
		t.Fatalf("bytes [32:] are not the ciphertext")
	}

	// The package Decrypt opens the independently built envelope.
	c := &Cipher{key: key}
	if plain, err := c.Decrypt(want); err != nil || plain != plaintext {
		t.Fatalf("Decrypt(independent envelope): got %q, err %v", plain, err)
	}
	// And a raw GCM open (tag reordered to the end, as Go expects) opens
	// the package envelope.
	reordered := append(append([]byte{}, got[32:]...), got[16:32]...)
	plain, err := gcm.Open(nil, got[4:16], reordered, nil)
	if err != nil {
		t.Fatalf("raw GCM open of package envelope: %v", err)
	}
	if string(plain) != plaintext {
		t.Fatalf("raw GCM open: got %q, want %q", plain, plaintext)
	}
}

func TestKeyFile(t *testing.T) {
	dir := t.TempDir()
	keyPath := KeyPath(dir)

	// Missing key: NewCipher errors, EnsureCipher creates it 0600.
	if _, err := NewCipher(keyPath); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("NewCipher(missing) = %v, want ErrKeyMissing", err)
	}
	c, err := EnsureCipher(keyPath)
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %o, want 0600", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(decoded) != KeyBytes {
		t.Fatalf("key file is not base64 of 32 bytes: %q", raw)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("key file does not end with a newline")
	}

	// Second EnsureCipher reuses the key (no new file, MadeKeyFile false).
	c2, err := EnsureCipher(keyPath)
	if err != nil {
		t.Fatalf("second EnsureCipher: %v", err)
	}
	if c2.MadeKeyFile() {
		t.Fatalf("second EnsureCipher should not report MadeKeyFile")
	}
	blob, _ := c.Encrypt("same-key")
	if got, err := c2.Decrypt(blob); err != nil || got != "same-key" {
		t.Fatalf("key reuse: got %q, err %v", got, err)
	}

	// Corrupt key file: wrong length.
	badDir := t.TempDir()
	badPath := KeyPath(badDir)
	if err := os.WriteFile(badPath, []byte(base64.StdEncoding.EncodeToString([]byte("short"))+"\n"), 0o600); err != nil {
		t.Fatalf("write bad key: %v", err)
	}
	if _, err := NewCipher(badPath); !errors.Is(err, ErrKeyInvalid) {
		t.Fatalf("NewCipher(short key) = %v, want ErrKeyInvalid", err)
	}
	if _, err := EnsureCipher(badPath); !errors.Is(err, ErrKeyInvalid) {
		t.Fatalf("EnsureCipher(short key) = %v, want ErrKeyInvalid", err)
	}

	// No leftover temp files in the userData dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestDecryptErrors(t *testing.T) {
	dir := t.TempDir()
	c, err := EnsureCipher(KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	// Not obk1 at all.
	if _, err := c.Decrypt([]byte("plain text, not sealed")); !errors.Is(err, ErrNotObk1) {
		t.Fatalf("Decrypt(plain) = %v, want ErrNotObk1", err)
	}
	if _, err := c.Decrypt([]byte{}); !errors.Is(err, ErrNotObk1) {
		t.Fatalf("Decrypt(empty) = %v, want ErrNotObk1", err)
	}
	// Truncated envelope.
	blob, _ := c.Encrypt("x")
	if _, err := c.Decrypt(blob[:10]); err == nil {
		t.Fatalf("Decrypt(truncated) succeeded, want error")
	}
	// Tampered ciphertext.
	tampered := append([]byte{}, blob...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := c.Decrypt(tampered); err == nil {
		t.Fatalf("Decrypt(tampered ciphertext) succeeded, want auth error")
	}
	// Tampered tag.
	tamperedTag := append([]byte{}, blob...)
	tamperedTag[16] ^= 0xff
	if _, err := c.Decrypt(tamperedTag); err == nil {
		t.Fatalf("Decrypt(tampered tag) succeeded, want auth error")
	}
	// Wrong key.
	otherDir := t.TempDir()
	other, err := EnsureCipher(KeyPath(otherDir))
	if err != nil {
		t.Fatalf("EnsureCipher(other): %v", err)
	}
	if _, err := other.Decrypt(blob); err == nil {
		t.Fatalf("Decrypt with the wrong key succeeded, want auth error")
	}
}

func TestSealOpen(t *testing.T) {
	dir := t.TempDir()
	c, err := EnsureCipher(KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	sealed, err := c.Seal("credential-value-123")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// Base64 of the raw envelope: decodes to bytes starting with obk1.
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatalf("Seal output is not base64: %v", err)
	}
	if string(raw[:4]) != "obk1" {
		t.Fatalf("Seal output does not decode to an obk1 envelope")
	}
	if got, err := c.Open(sealed); err != nil || got != "credential-value-123" {
		t.Fatalf("Open: got %q, err %v", got, err)
	}
	if _, err := c.Open("not-base64!!!"); err == nil {
		t.Fatalf("Open(invalid base64) succeeded, want error")
	}
	plainB64 := base64.StdEncoding.EncodeToString([]byte("not an envelope"))
	if _, err := c.Open(plainB64); !errors.Is(err, ErrNotObk1) {
		t.Fatalf("Open(base64 non-obk1) = %v, want ErrNotObk1", err)
	}
}
