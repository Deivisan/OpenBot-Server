package voicecheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// speechMock is a fake ElevenLabs TTS endpoint. It records the request
// and answers with raw PCM or a JSON audio body.
type speechMock struct {
	server  *httptest.Server
	lastReq map[string]any
	lastKey string
	lastURL string
	mode    string // "pcm" | "json" | "status"
	status  int
	pcm     []byte
}

func newSpeechMock(t *testing.T, mode string, status int, pcm []byte) *speechMock {
	t.Helper()
	m := &speechMock{mode: mode, status: status, pcm: pcm}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.lastKey = r.Header.Get("xi-api-key")
		m.lastURL = r.URL.String()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &m.lastReq)
		switch mode {
		case "json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"audio": base64.StdEncoding.EncodeToString(pcm)})
		case "status":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"detail":{"status":"quota_exceeded","message":"out of quota"}}`))
		default: // pcm
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(status)
			_, _ = w.Write(pcm)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func TestCheckSpeechAdapter(t *testing.T) {
	ctx := context.Background()
	pcm := make([]byte, 4800)
	for i := range pcm {
		pcm[i] = byte(i % 251)
	}

	// Raw PCM answer: 24 kHz, even length kept.
	mock := newSpeechMock(t, "pcm", http.StatusOK, pcm)
	client := &voice.SpeechClient{APIKey: "test-eleven-key", HTTP: &rewriteTransport{target: mock.server.URL}}
	audio, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hello", Model: "elevenlabs-flash-v2.5", Voice: "sarah", Language: "en"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if audio.SampleRate != 24000 {
		t.Errorf("SampleRate = %d, want 24000", audio.SampleRate)
	}
	if len(audio.PCM) != len(pcm) {
		t.Errorf("PCM = %d bytes, want %d", len(audio.PCM), len(pcm))
	}
	if mock.lastKey != "test-eleven-key" {
		t.Errorf("xi-api-key header = %q, want the configured key", mock.lastKey)
	}
	if !strings.Contains(mock.lastURL, "EXAVITQu4vr4xnSDxMaL") {
		t.Errorf("request URL = %q, want the sarah voice id", mock.lastURL)
	}
	if !strings.Contains(mock.lastURL, "output_format=pcm_24000") {
		t.Errorf("request URL = %q, want output_format=pcm_24000", mock.lastURL)
	}
	if mock.lastReq["text"] != "hello" || mock.lastReq["model_id"] != "eleven_flash_v2_5" {
		t.Errorf("request body = %v, want text=hello model_id=eleven_flash_v2_5", mock.lastReq)
	}
	if mock.lastReq["language_code"] != "en" {
		t.Errorf("language_code = %v, want en", mock.lastReq["language_code"])
	}

	// JSON audio answer: base64 decoded to the same PCM.
	mockJSON := newSpeechMock(t, "json", http.StatusOK, pcm)
	clientJSON := &voice.SpeechClient{APIKey: "test-eleven-key", HTTP: &rewriteTransport{target: mockJSON.server.URL}}
	audio, err = clientJSON.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "alice"})
	if err != nil || len(audio.PCM) != len(pcm) {
		t.Errorf("JSON audio Synthesize = (%d bytes, %v), want %d bytes", len(audio.PCM), err, len(pcm))
	}

	// Odd trailing byte is truncated (PCM is 2 bytes per sample).
	odd := append(append([]byte{}, pcm...), 0x07)
	mockOdd := newSpeechMock(t, "pcm", http.StatusOK, odd)
	clientOdd := &voice.SpeechClient{APIKey: "test-eleven-key", HTTP: &rewriteTransport{target: mockOdd.server.URL}}
	audio, err = clientOdd.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "alice"})
	if err != nil || len(audio.PCM) != len(pcm) {
		t.Errorf("odd-length PCM = (%d bytes, %v), want %d (truncated)", len(audio.PCM), err, len(pcm))
	}
}

func TestCheckSpeechErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("no key", func(t *testing.T) {
		client := &voice.SpeechClient{APIKey: ""}
		_, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
		checkVoiceError(t, err, "key-required", 409)
	})
	t.Run("unknown model", func(t *testing.T) {
		client := &voice.SpeechClient{APIKey: "k"}
		_, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "no-such-model", Voice: "sarah"})
		checkVoiceError(t, err, "model-unavailable", 409)
	})
	t.Run("unknown voice", func(t *testing.T) {
		client := &voice.SpeechClient{APIKey: "k"}
		_, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "no-such-voice"})
		checkVoiceError(t, err, "invalid-voice", 400)
	})

	cases := []struct {
		name   string
		status int
		mode   string
		code   string
	}{
		{"unauthorized", http.StatusUnauthorized, "pcm", "key-rejected"},
		{"rate limited", http.StatusTooManyRequests, "pcm", "rate-limited"},
		{"quota", http.StatusPaymentRequired, "status", "quota-exceeded"},
		{"server error", http.StatusInternalServerError, "pcm", "provider-failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newSpeechMock(t, tc.mode, tc.status, []byte{1, 2, 3, 4})
			client := &voice.SpeechClient{APIKey: "k", HTTP: &rewriteTransport{target: mock.server.URL}}
			_, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
			if err == nil {
				t.Fatalf("Synthesize with HTTP %d succeeded, want an error", tc.status)
			}
			ve := asVoiceError(t, err)
			if ve.Code != tc.code {
				t.Errorf("error code = %q, want %q", ve.Code, tc.code)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		mock := newSpeechMock(t, "pcm", http.StatusOK, []byte{1, 2})
		mock.server.Close()
		client := &voice.SpeechClient{APIKey: "k", HTTP: &rewriteTransport{target: mock.server.URL}}
		_, err := client.Synthesize(ctx, voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
		checkVoiceError(t, err, "provider-unreachable", 502)
	})
}

func TestCheckLocalSpeechAlwaysUnavailable(t *testing.T) {
	// The local TTS adapter has no runtime on this host: it always
	// refuses with the named error.
	var local voice.LocalSpeech
	_, err := local.Synthesize(context.Background(), voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
	checkVoiceError(t, err, "runtime-unavailable", 409)
}

func TestCheckSpeechViaService(t *testing.T) {
	// Synthesize through the Service is adapter-only (no team-API
	// route consumes it yet): the adapter itself works, and without
	// the ElevenLabs key it refuses naming the provider.
	userData := t.TempDir()
	svc, err := voice.NewService(voice.ServiceConfig{UserData: userData}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	_, err = svc.Synthesize(context.Background(), voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
	checkVoiceError(t, err, "key-required", 409)

	if err := voice.SaveKey(userData, voice.ElevenLabsKeyFile, "test-eleven-key"); err != nil {
		t.Fatalf("SaveKey: %v", err)
	}
	pcm := make([]byte, 2400)
	mock := newSpeechMock(t, "pcm", http.StatusOK, pcm)
	svc2, err := voice.NewService(voice.ServiceConfig{UserData: userData}, &rewriteTransport{target: mock.server.URL})
	if err != nil {
		t.Fatalf("NewService with key: %v", err)
	}
	audio, err := svc2.Synthesize(context.Background(), voice.SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
	if err != nil || len(audio.PCM) != len(pcm) {
		t.Errorf("Synthesize via Service = (%d bytes, %v), want %d bytes", len(audio.PCM), err, len(pcm))
	}
}
