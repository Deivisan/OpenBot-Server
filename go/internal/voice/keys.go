package voice

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// API key stores, mirroring VoiceApiKeyStore in
// src/main/voice-api-key-store.ts (fork, pin e65d5921e7). Each provider
// key lives in its own file under userData as JSON
// {version: 1, key: <base64 of the obk1 envelope>} — the same sealed
// form the provider credential store uses (store.Cipher.Seal/Open).
// Missing file, bad JSON, wrong version or undecryptable key all mean
// "no key" (the Bun load() silently returns on missing file and
// SyntaxError, and nulls the key on decrypt failure); the transcribe
// and speech paths then refuse with the named key-required error.

// GroqKeyFile is the Groq API key file under userData.
const GroqKeyFile = "groq-api-key.json"

// ElevenLabsKeyFile is the ElevenLabs API key file under userData.
const ElevenLabsKeyFile = "voice-api-key.json"

// keyFile is the on-disk shape of a voice API key file.
type keyFile struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
}

// LoadKey reads a provider API key from userData. It returns "" when
// there is no key (missing file, bad JSON, wrong version, no cipher
// yet, or undecryptable value) — never an error for those cases, so a
// missing key is a configuration refusal at use time, not a boot
// failure. A real I/O error other than "not exists" is returned.
func LoadKey(userData, file string) (string, error) {
	cipher, err := store.NewCipher(store.KeyPath(userData))
	if err != nil {
		// No file key yet: no sealed key can exist. Missing cipher is
		// not an error here (the Bun host provisions keys later).
		if errors.Is(err, store.ErrKeyMissing) {
			return "", nil
		}
		return "", err
	}
	var kf keyFile
	if err := store.ReadJSON(filepath.Join(userData, file), &kf); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		// Bad JSON or wrong shape: the Bun loader ignores SyntaxError
		// and keeps no key. ReadJSON does not surface a distinct
		// syntax error, so any read failure other than "not exists"
		// is treated as "no key" too.
		return "", nil
	}
	if kf.Version != 1 || kf.Key == "" {
		return "", nil
	}
	key, err := cipher.Open(kf.Key)
	if err != nil {
		return "", nil
	}
	return key, nil
}

// SaveKey writes a provider API key to userData, sealing it with the
// obk1 file key (creating the key file when needed, like the Bun host
// provisions its secretCipher). An empty key removes the file, mirroring
// VoiceApiKeyStore.set(null).
func SaveKey(userData, file, key string) error {
	path := filepath.Join(userData, file)
	if key == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		return err
	}
	sealed, err := cipher.Seal(key)
	if err != nil {
		return err
	}
	return store.WriteJSONAtomic(path, keyFile{Version: 1, Key: sealed}, 0600)
}
