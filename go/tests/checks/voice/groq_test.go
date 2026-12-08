package voicecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// rewriteTransport is an HTTPDoer that rewrites the request scheme+host
// to a mock server. The Groq and ElevenLabs clients post to const
// provider URLs, so the transport is how hermetic tests point them at
// httptest without any network.
type rewriteTransport struct {
	target string
}

func (rt *rewriteTransport) Do(req *http.Request) (*http.Response, error) {
	u, err := url.Parse(rt.target)
	if err != nil {
		return nil, err
	}
	req.URL.Scheme = u.Scheme
	req.URL.Host = u.Host
	return http.DefaultClient.Do(req)
}

// groqMock is a fake Groq transcriptions endpoint. It records the
// multipart request and answers with the configured transcript/status.
// Handler observations are recorded under a mutex (the handler runs on
// the server goroutine) and asserted from the test goroutine.
type groqMock struct {
	server   *httptest.Server
	hits     atomic.Int32
	mu       sync.Mutex
	lastFile []byte
	lastForm map[string]string
	problems []string
	status   int
	text     string
}

func newGroqMock(t *testing.T, status int, text string) *groqMock {
	t.Helper()
	m := &groqMock{status: status, text: text, lastForm: map[string]string{}}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-groq-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mediatype, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || !strings.HasPrefix(mediatype, "multipart/form-data") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			name := part.FormName()
			raw, _ := io.ReadAll(part)
			m.mu.Lock()
			if name == "file" {
				m.lastFile = raw
				if part.Header.Get("Content-Type") != "audio/wav" {
					m.problems = append(m.problems, "file part Content-Type = "+part.Header.Get("Content-Type")+", want audio/wav")
				}
				if part.FileName() != "audio.wav" {
					m.problems = append(m.problems, "file part filename = "+part.FileName()+", want audio.wav")
				}
			} else {
				m.lastForm[name] = string(raw)
			}
			m.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": text})
	}))
	t.Cleanup(m.server.Close)
	return m
}

// assertRequest checks the recorded request shape from the test goroutine.
func (m *groqMock) assertRequest(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.problems {
		t.Error(p)
	}
}

// fileAndForm returns a copy of the recorded file part and form fields.
func (m *groqMock) fileAndForm() ([]byte, map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	form := make(map[string]string, len(m.lastForm))
	for k, v := range m.lastForm {
		form[k] = v
	}
	return append([]byte{}, m.lastFile...), form
}

func TestCheckGroqTranscribeMock(t *testing.T) {
	// A Groq model + key against a mock server: the multipart shape,
	// the header strip, trimmed text.
	mock := newGroqMock(t, http.StatusOK, "  hello world  ")
	client := &voice.GroqClient{APIKey: "test-groq-key", HTTP: &rewriteTransport{target: mock.server.URL}}
	text, err := client.Transcribe(context.Background(), silentWav(), voice.ModelGroqWhisperLargeV3Turbo, "auto")
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "hello world" {
		t.Errorf("text = %q, want hello world (trimmed)", text)
	}
	if mock.hits.Load() != 1 {
		t.Fatalf("mock hit %d times, want 1", mock.hits.Load())
	}
	mock.assertRequest(t)
	file, form := mock.fileAndForm()
	// The 44-byte WAV header is stripped: the file part is raw PCM,
	// 8000 bytes for 0.25 s of 16 kHz 16-bit mono.
	if len(file) != 8000 {
		t.Errorf("file part = %d bytes, want 8000 (PCM after the header strip)", len(file))
	}
	if bytes.HasPrefix(file, []byte("RIFF")) {
		t.Errorf("file part still starts with RIFF, want raw PCM")
	}
	if form["model"] != "whisper-large-v3-turbo" {
		t.Errorf("model field = %q, want whisper-large-v3-turbo", form["model"])
	}
	if form["response_format"] != "json" {
		t.Errorf("response_format field = %q, want json", form["response_format"])
	}
	if _, ok := form["language"]; ok {
		t.Errorf("language field present for auto, want it omitted")
	}

	// An explicit language is sent.
	mock2 := newGroqMock(t, http.StatusOK, "ola")
	client2 := &voice.GroqClient{APIKey: "test-groq-key", HTTP: &rewriteTransport{target: mock2.server.URL}}
	if _, err := client2.Transcribe(context.Background(), silentWav(), voice.ModelGroqWhisperLargeV3, "pt"); err != nil {
		t.Fatalf("Transcribe pt: %v", err)
	}
	_, form2 := mock2.fileAndForm()
	if form2["language"] != "pt" {
		t.Errorf("language field = %q, want pt", form2["language"])
	}

	// Empty audio is answered empty without a request. (A WAV that is
	// only the 44-byte header is NOT empty: stripWAVHeader passes
	// short inputs through, so it is uploaded as 44 bytes of "PCM" —
	// a quirk of the lane, flagged in the report.)
	mock3 := newGroqMock(t, http.StatusOK, "never")
	client3 := &voice.GroqClient{APIKey: "test-groq-key", HTTP: &rewriteTransport{target: mock3.server.URL}}
	text, err = client3.Transcribe(context.Background(), []byte{}, voice.ModelGroqWhisperLargeV3Turbo, "auto")
	if err != nil || text != "" {
		t.Errorf("empty Transcribe = (%q, %v), want (\"\", nil)", text, err)
	}
	if mock3.hits.Load() != 0 {
		t.Errorf("mock hit %d times for empty audio, want 0 (no request)", mock3.hits.Load())
	}
}

func TestCheckGroqTranscribeErrors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		status int
		code   string
	}{
		{"unauthorized", http.StatusUnauthorized, "key-rejected"},
		{"forbidden", http.StatusForbidden, "key-rejected"},
		{"rate limited", http.StatusTooManyRequests, "rate-limited"},
		{"server error", http.StatusInternalServerError, "provider-failed"},
		{"bad gateway", http.StatusBadGateway, "provider-failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newGroqMock(t, tc.status, "")
			client := &voice.GroqClient{APIKey: "test-groq-key", HTTP: &rewriteTransport{target: mock.server.URL}}
			_, err := client.Transcribe(ctx, silentWav(), voice.ModelGroqWhisperLargeV3Turbo, "auto")
			if err == nil {
				t.Fatalf("Transcribe with HTTP %d succeeded, want an error", tc.status)
			}
			ve := asVoiceError(t, err)
			if ve.Code != tc.code {
				t.Errorf("error code = %q, want %q", ve.Code, tc.code)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		mock := newGroqMock(t, http.StatusOK, "x")
		mock.server.Close()
		client := &voice.GroqClient{APIKey: "test-groq-key", HTTP: &rewriteTransport{target: mock.server.URL}}
		_, err := client.Transcribe(ctx, silentWav(), voice.ModelGroqWhisperLargeV3Turbo, "auto")
		if err == nil {
			t.Fatalf("Transcribe to a closed server succeeded, want an error")
		}
		checkVoiceError(t, err, "provider-unreachable", 502)
	})

	t.Run("no key", func(t *testing.T) {
		client := &voice.GroqClient{APIKey: ""}
		_, err := client.Transcribe(ctx, silentWav(), voice.ModelGroqWhisperLargeV3Turbo, "auto")
		checkVoiceError(t, err, "key-required", 409)
	})

	t.Run("unknown model", func(t *testing.T) {
		client := &voice.GroqClient{APIKey: "test-groq-key"}
		_, err := client.Transcribe(ctx, silentWav(), "no-such-model", "auto")
		checkVoiceError(t, err, "model-unavailable", 409)
	})
}

func TestCheckGroqViaService(t *testing.T) {
	// The Service path end to end: key saved in userData, Groq model
	// selected, mock server answers.
	userData := t.TempDir()
	if err := voice.SaveKey(userData, voice.GroqKeyFile, "test-groq-key"); err != nil {
		t.Fatalf("SaveKey: %v", err)
	}
	mock := newGroqMock(t, http.StatusOK, "via service")
	svc, err := voice.NewService(voice.ServiceConfig{
		UserData: userData,
		ModelID:  voice.ModelGroqWhisperLargeV3Turbo,
		Language: "auto",
	}, &rewriteTransport{target: mock.server.URL})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	text, err := svc.Transcribe(context.Background(), silentWav())
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "via service" {
		t.Errorf("text = %q, want via service", text)
	}
}
