package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// obk1 envelope, mirroring src/main/secret-storage-cipher.ts in the fork
// (pin e65d5921e7). On the headless Linux host Electron safeStorage is
// unavailable, so the file-key path is the only one: the key lives in
// <userData>/secret-storage.key (base64 of 32 random bytes + "\n", 0600),
// and every sealed value is "obk1" + IV(12) + auth tag(16) + ciphertext,
// AES-256-GCM.
const (
	KeyBytes = 32
	IVBytes  = 12
	TagBytes = 16
)

// Magic is the obk1 envelope prefix (KEY_FILE_FORMAT in the TS).
var Magic = []byte("obk1")

var (
	// ErrKeyMissing is returned when the key file does not exist.
	ErrKeyMissing = errors.New("store: secret storage key file is missing")
	// ErrKeyInvalid is returned when the key file is not base64 of 32 bytes.
	ErrKeyInvalid = errors.New("store: secret storage key file is not valid")
	// ErrNotObk1 is returned when a value does not start with the obk1 magic.
	// There is no Electron safeStorage fallback on the headless host.
	ErrNotObk1 = errors.New("store: value is not an obk1 envelope")
	// ErrDecrypt wraps authentication failures.
	ErrDecrypt = errors.New("store: failed to decrypt value")
)

// Cipher is the obk1 file-key cipher for one userData dir.
type Cipher struct {
	keyPath     string
	key         []byte
	madeKeyFile bool
}

// NewCipher loads the existing key file. It errors when the file is missing
// or invalid; it never creates a key.
func NewCipher(keyPath string) (*Cipher, error) {
	key, err := readKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	return &Cipher{keyPath: keyPath, key: key}, nil
}

// EnsureCipher loads the key file, creating it atomically (0600) when it does
// not exist yet — mirroring createKey in secret-storage-cipher.ts: write the
// base64 key to a temp file, fsync, chmod 0600, hard-link it into place,
// fsync the directory, re-read. A concurrent creator wins via the link
// (EEXIST) and the existing key is used.
func EnsureCipher(keyPath string) (*Cipher, error) {
	key, err := readKeyFile(keyPath)
	if err == nil {
		return &Cipher{keyPath: keyPath, key: key}, nil
	}
	if !errors.Is(err, ErrKeyMissing) {
		return nil, err
	}
	if err := createKeyFile(keyPath); err != nil {
		return nil, err
	}
	key, err = readKeyFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("store: key file was not made: %w", err)
	}
	return &Cipher{keyPath: keyPath, key: key, madeKeyFile: true}, nil
}

func readKeyFile(keyPath string) ([]byte, error) {
	data, err := os.ReadFile(keyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrKeyMissing
		}
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != KeyBytes {
		return nil, ErrKeyInvalid
	}
	return key, nil
}

func createKeyFile(keyPath string) error {
	dir := filepath.Dir(keyPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw := make([]byte, KeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".secret-storage.key.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.WriteString(base64.StdEncoding.EncodeToString(raw) + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	// Hard-link into place: a concurrent creator wins (EEXIST) and the
	// existing key is used, exactly like the TS createKey.
	if err := os.Link(tmpName, keyPath); err != nil && !os.IsExist(err) {
		return err
	}
	if dh, err := os.Open(dir); err == nil {
		_ = dh.Sync()
		_ = dh.Close()
	}
	return nil
}

// MadeKeyFile reports whether this Cipher created the key file (mirrors the
// TS SecretStorage.madeKeyFile).
func (c *Cipher) MadeKeyFile() bool { return c.madeKeyFile }

// KeyPath returns the key file path this Cipher uses.
func (c *Cipher) KeyPath() string { return c.keyPath }

// Encrypt seals plaintext with AES-256-GCM under the file key and returns
// the obk1 envelope: "obk1" + IV(12 random) + auth tag(16) + ciphertext.
func (c *Cipher) Encrypt(plaintext string) ([]byte, error) {
	iv := make([]byte, IVBytes)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	return encryptWithIV(c.key, iv, []byte(plaintext))
}

// encryptWithIV builds the envelope for a fixed IV. The Go GCM Seal appends
// the tag AFTER the ciphertext, while the TS layout is IV + tag +
// ciphertext, so the tag is split out and placed before the ciphertext.
func encryptWithIV(key, iv, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv, plaintext, nil)
	tagSize := gcm.Overhead()
	ciphertext, tag := sealed[:len(sealed)-tagSize], sealed[len(sealed)-tagSize:]
	out := make([]byte, 0, len(Magic)+IVBytes+TagBytes+len(plaintext))
	out = append(out, Magic...)
	out = append(out, iv...)
	out = append(out, tag...)
	out = append(out, ciphertext...)
	return out, nil
}

// Decrypt opens an obk1 envelope. Non-obk1 input fails with ErrNotObk1
// (there is no Electron safeStorage on the headless host).
func (c *Cipher) Decrypt(blob []byte) (string, error) {
	if len(blob) < len(Magic) || string(blob[:len(Magic)]) != string(Magic) {
		return "", ErrNotObk1
	}
	body := blob[len(Magic):]
	if len(body) < IVBytes+TagBytes {
		return "", fmt.Errorf("%w: envelope too short", ErrDecrypt)
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := body[:IVBytes]
	tag := body[IVBytes : IVBytes+TagBytes]
	ciphertext := body[IVBytes+TagBytes:]
	// GCM.Open expects ciphertext + tag (tag last); the envelope stores the
	// tag first, so reorder before opening.
	reordered := make([]byte, 0, len(ciphertext)+TagBytes)
	reordered = append(reordered, ciphertext...)
	reordered = append(reordered, tag...)
	plain, err := gcm.Open(nil, iv, reordered, nil)
	if err != nil {
		return "", fmt.Errorf("%w: authentication failed", ErrDecrypt)
	}
	return string(plain), nil
}

// Seal encrypts and base64-encodes (standard encoding) — the form the Bun
// JSON stores use (e.g. provider-credential-store.ts:
// cipher.encrypt(key).toString("base64")).
func (c *Cipher) Seal(plaintext string) (string, error) {
	blob, err := c.Encrypt(plaintext)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(blob), nil
}

// Open base64-decodes and decrypts a sealed JSON-store value.
func (c *Cipher) Open(sealed string) (string, error) {
	blob, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", fmt.Errorf("store: sealed value is not base64: %w", err)
	}
	return c.Decrypt(blob)
}
