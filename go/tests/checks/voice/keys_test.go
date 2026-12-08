package voicecheck

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

func TestCheckKeyStoreRoundTrip(t *testing.T) {
	userData := t.TempDir()

	// Missing file means "no key", never an error.
	key, err := voice.LoadKey(userData, voice.GroqKeyFile)
	if err != nil || key != "" {
		t.Fatalf("LoadKey missing = (%q, %v), want (\"\", nil)", key, err)
	}

	// Save + load round-trip, sealed with the obk1 file key.
	if err := voice.SaveKey(userData, voice.GroqKeyFile, "groq-secret-1"); err != nil {
		t.Fatalf("SaveKey: %v", err)
	}
	info, err := os.Stat(filepath.Join(userData, voice.GroqKeyFile))
	if err != nil {
		t.Fatalf("key file missing: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("key file perm = %o, want 0600", info.Mode().Perm())
	}
	key, err = voice.LoadKey(userData, voice.GroqKeyFile)
	if err != nil || key != "groq-secret-1" {
		t.Fatalf("LoadKey = (%q, %v), want (groq-secret-1, nil)", key, err)
	}

	// The two providers keep separate files.
	if err := voice.SaveKey(userData, voice.ElevenLabsKeyFile, "eleven-secret-1"); err != nil {
		t.Fatalf("SaveKey elevenlabs: %v", err)
	}
	key, err = voice.LoadKey(userData, voice.GroqKeyFile)
	if err != nil || key != "groq-secret-1" {
		t.Errorf("Groq key after ElevenLabs save = (%q, %v), want groq-secret-1", key, err)
	}
	key, err = voice.LoadKey(userData, voice.ElevenLabsKeyFile)
	if err != nil || key != "eleven-secret-1" {
		t.Errorf("ElevenLabs key = (%q, %v), want eleven-secret-1", key, err)
	}

	// Saving an empty key removes the file (VoiceApiKeyStore.set(null)).
	if err := voice.SaveKey(userData, voice.GroqKeyFile, ""); err != nil {
		t.Fatalf("SaveKey empty: %v", err)
	}
	if _, err := os.Stat(filepath.Join(userData, voice.GroqKeyFile)); !os.IsNotExist(err) {
		t.Errorf("key file still exists after saving an empty key")
	}
	key, err = voice.LoadKey(userData, voice.GroqKeyFile)
	if err != nil || key != "" {
		t.Errorf("LoadKey after removal = (%q, %v), want (\"\", nil)", key, err)
	}
}

func TestCheckKeyStoreCorruptMeansNoKey(t *testing.T) {
	// Bad JSON, wrong version and undecryptable values all mean "no
	// key" — a corrupt key file is a configuration refusal at use
	// time, never a boot failure.
	cases := map[string]string{
		"bad json":      `not json at all`,
		"wrong version": `{"version": 2, "key": "abc"}`,
		"empty key":     `{"version": 1, "key": ""}`,
		"bad envelope":  `{"version": 1, "key": "aGVsbG8="}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, voice.GroqKeyFile), []byte(content), 0600); err != nil {
				t.Fatalf("write key file: %v", err)
			}
			key, err := voice.LoadKey(dir, voice.GroqKeyFile)
			if err != nil || key != "" {
				t.Errorf("LoadKey corrupt = (%q, %v), want (\"\", nil)", key, err)
			}
		})
	}
}

func TestCheckVoiceErrorCodes(t *testing.T) {
	// Every named honest error carries its documented code + status;
	// server-side failures (>= 500) are retryable, client refusals
	// are not.
	cases := []struct {
		name      string
		err       *voice.Error
		code      string
		status    int
		retryable bool
	}{
		{"key-required", voice.ErrKeyRequired("groq"), "key-required", 409, false},
		{"runtime-unavailable", voice.ErrRuntimeUnavailable(), "runtime-unavailable", 409, false},
		{"model-unavailable", voice.ErrModelUnavailable("x"), "model-unavailable", 409, false},
		{"not-set-up", voice.ErrNotSetUp(), "not-set-up", 409, false},
		{"preparing", voice.ErrPreparing("x"), "preparing", 409, false},
		{"key-rejected", voice.ErrKeyRejected("groq"), "key-rejected", 401, false},
		{"quota-exceeded", voice.ErrQuotaExceeded("groq"), "quota-exceeded", 429, false},
		{"rate-limited", voice.ErrRateLimited("groq"), "rate-limited", 429, false},
		{"terms-required", voice.ErrTermsRequired("elevenlabs"), "terms-required", 409, false},
		{"provider-failed", voice.ErrProviderFailed("groq"), "provider-failed", 502, true},
		{"provider-unreachable", voice.ErrProviderUnreachable("groq"), "provider-unreachable", 502, true},
		{"transcription-failed", voice.ErrTranscriptionFailed(), "transcription-failed", 502, true},
		{"stream-ended", voice.ErrStreamEnded(), "stream-ended", 502, true},
		{"invalid-voice", voice.ErrInvalidVoice("x"), "invalid-voice", 400, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err.Code != tc.code || tc.err.Status != tc.status {
				t.Errorf("error = (%q, %d), want (%q, %d)", tc.err.Code, tc.err.Status, tc.code, tc.status)
			}
			if tc.err.Retryable() != tc.retryable {
				t.Errorf("Retryable() = %v, want %v", tc.err.Retryable(), tc.retryable)
			}
			if tc.err.Error() == "" {
				t.Errorf("Error() is empty")
			}
		})
	}
}
