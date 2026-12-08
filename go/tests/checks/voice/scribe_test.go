package voicecheck

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// fakeSocket is a StreamSocket backed by a channel: the test feeds
// server messages in, and inspects what the session sent.
type fakeSocket struct {
	mu     sync.Mutex
	sent   []string
	recv   chan string
	closed chan struct{}
	once   sync.Once
}

func newFakeSocket() *fakeSocket {
	return &fakeSocket{recv: make(chan string, 16), closed: make(chan struct{})}
}

func (f *fakeSocket) SendText(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.closed:
		return errors.New("fake socket closed")
	default:
	}
	f.sent = append(f.sent, text)
	return nil
}

func (f *fakeSocket) ReadMessage(ctx context.Context) (bool, []byte, error) {
	select {
	case msg := <-f.recv:
		return true, []byte(msg), nil
	case <-f.closed:
		return false, nil, errors.New("fake socket closed")
	case <-ctx.Done():
		return false, nil, ctx.Err()
	}
}

func (f *fakeSocket) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeSocket) feed(msg string) { f.recv <- msg }

func (f *fakeSocket) sentMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.sent...)
}

func fakeOpener(sock *fakeSocket) voice.StreamOpener {
	return func(_ context.Context, rawURL, _ string) (voice.StreamSocket, error) {
		return sock, nil
	}
}

func TestCheckScribeHappyPath(t *testing.T) {
	sock := newFakeSocket()
	var mu sync.Mutex
	var texts []string
	sess, err := voice.OpenScribe(context.Background(), fakeOpener(sock), "en",
		"test-eleven-key", func(text string) {
			mu.Lock()
			texts = append(texts, text)
			mu.Unlock()
		})
	if err != nil {
		t.Fatalf("OpenScribe: %v", err)
	}
	defer sess.Cancel()

	// The server says hello: the session is ready.
	sock.feed(`{"message_type":"session_started"}`)
	readyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.WaitReady(readyCtx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	// An audio chunk goes out as a JSON input_audio_chunk with base64.
	if err := sess.Append([]byte{0, 0, 0, 0}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	sent := sock.sentMessages()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(sent))
	}
	var chunk map[string]any
	if err := json.Unmarshal([]byte(sent[0]), &chunk); err != nil {
		t.Fatalf("chunk is not JSON: %v", err)
	}
	if chunk["message_type"] != "input_audio_chunk" {
		t.Errorf("chunk message_type = %v, want input_audio_chunk", chunk["message_type"])
	}
	if chunk["commit"] != false {
		t.Errorf("chunk commit = %v, want false", chunk["commit"])
	}
	data, _ := chunk["audio_base_64"].(string)
	if data != "AAAAAA==" {
		t.Errorf("chunk audio_base_64 = %q, want AAAAAA== (base64 of the 4 zero bytes)", data)
	}

	// A partial transcript arrives, then a committed one: the join is
	// the committed text (the partial is replaced, not appended).
	sock.feed(`{"message_type":"partial_transcript","text":"hello"}`)
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := len(texts)
		mu.Unlock()
		if got >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sock.feed(`{"message_type":"committed_transcript","text":"hello world"}`)
	deadline = time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := len(texts)
		mu.Unlock()
		if got >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sess.Text() != "hello world" {
		t.Errorf("Text() = %q, want hello world", sess.Text())
	}

	// Finish: the session commits, the server answers commit_throttled,
	// the final text is the joined transcript. (A second
	// committed_transcript here would append a duplicate segment, so
	// the server answer is the throttle message, not another commit.)
	type finishResult struct {
		text string
		err  error
	}
	done := make(chan finishResult, 1)
	go func() {
		text, err := sess.Finish(context.Background())
		done <- finishResult{text, err}
	}()
	// Wait until the session sends the commit chunk, then answer.
	commitDeadline := time.Now().Add(2 * time.Second)
	for {
		found := false
		for _, m := range sock.sentMessages() {
			if strings.Contains(m, `"commit":true`) {
				found = true
				break
			}
		}
		if found || time.Now().After(commitDeadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sock.feed(`{"message_type":"commit_throttled"}`)
	select {
	case res := <-done:
		if res.err != nil || res.text != "hello world" {
			t.Errorf("Finish = (%q, %v), want (hello world, nil)", res.text, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Finish timed out waiting for the server answer")
	}
}

func TestCheckScribeKeyRequiredBeforeDial(t *testing.T) {
	// No key: the opener is never called, the refusal names the key.
	called := false
	opener := func(_ context.Context, _ string, _ string) (voice.StreamSocket, error) {
		called = true
		return newFakeSocket(), nil
	}
	_, err := voice.OpenScribe(context.Background(), opener, "en", "", nil)
	if err == nil {
		t.Fatalf("OpenScribe with no key succeeded, want an error")
	}
	checkVoiceError(t, err, "key-required", 409)
	if called {
		t.Errorf("opener was called without a key, want it untouched")
	}
}

func TestCheckScribeUnknownMessageFails(t *testing.T) {
	sock := newFakeSocket()
	sess, err := voice.OpenScribe(context.Background(), fakeOpener(sock), "en", "k", nil)
	if err != nil {
		t.Fatalf("OpenScribe: %v", err)
	}
	defer sess.Cancel()
	sock.feed(`{"message_type":"session_started"}`)
	readyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.WaitReady(readyCtx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	// An unknown server message fails the session honestly.
	sock.feed(`{"message_type":"bogus_thing"}`)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := sess.Append([]byte{0, 0}); err != nil || time.Now().After(deadline) {
			if err == nil {
				t.Errorf("Append after an unknown message succeeded, want transcription-failed")
			} else {
				checkVoiceError(t, err, "transcription-failed", 502)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCheckScribeCancelEndsStream(t *testing.T) {
	sock := newFakeSocket()
	sess, err := voice.OpenScribe(context.Background(), fakeOpener(sock), "en", "k", nil)
	if err != nil {
		t.Fatalf("OpenScribe: %v", err)
	}
	sock.feed(`{"message_type":"session_started"}`)
	readyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.WaitReady(readyCtx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	sess.Cancel()
	if err := sess.Append([]byte{0, 0}); err == nil {
		t.Errorf("Append after Cancel succeeded, want stream-ended")
	} else {
		checkVoiceError(t, err, "stream-ended", 502)
	}
}

// newScribeRejectServer is an HTTP server that answers every request
// with the given status — a stand-in for a provider that rejects the
// WebSocket upgrade.
func newScribeRejectServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCheckScribeHandshake401KeyRejected(t *testing.T) {
	// The real DialWS against a server that answers 401 to the
	// upgrade: the handshake maps to key-rejected.
	server := newScribeRejectServer(t, 401)
	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	opener := func(ctx context.Context, _ string, apiKey string) (voice.StreamSocket, error) {
		return voice.OpenStreamSocket(ctx, wsURL, apiKey)
	}
	_, err := voice.OpenScribe(context.Background(), opener, "en", "bad-key", nil)
	if err == nil {
		t.Fatalf("OpenScribe with a 401 handshake succeeded, want an error")
	}
	checkVoiceError(t, err, "key-rejected", 401)
}

func TestCheckScribeOpenerFailureUnreachable(t *testing.T) {
	// The opener failing with a generic error maps to
	// provider-unreachable (the stream could not even start).
	opener := func(_ context.Context, _ string, _ string) (voice.StreamSocket, error) {
		return nil, errors.New("dial tcp: connection refused")
	}
	_, err := voice.OpenScribe(context.Background(), opener, "en", "k", nil)
	if err == nil {
		t.Fatalf("OpenScribe with a failing opener succeeded, want an error")
	}
	checkVoiceError(t, err, "provider-unreachable", 502)
}

func TestCheckScribeURL(t *testing.T) {
	// The realtime URL: 16 kHz PCM, VAD commit strategy, language
	// omitted for auto, jw mapped to jv. Params are sorted by
	// url.Values.Encode (audio_format, commit_strategy,
	// language_code, model_id).
	cases := []struct {
		language string
		want     string
	}{
		{"en", "wss://api.elevenlabs.io/v1/speech-to-text/realtime?audio_format=pcm_16000&commit_strategy=vad&language_code=en&model_id=scribe_v2_realtime"},
		{"pt", "wss://api.elevenlabs.io/v1/speech-to-text/realtime?audio_format=pcm_16000&commit_strategy=vad&language_code=pt&model_id=scribe_v2_realtime"},
		{"auto", "wss://api.elevenlabs.io/v1/speech-to-text/realtime?audio_format=pcm_16000&commit_strategy=vad&model_id=scribe_v2_realtime"},
		{"", "wss://api.elevenlabs.io/v1/speech-to-text/realtime?audio_format=pcm_16000&commit_strategy=vad&model_id=scribe_v2_realtime"},
		{"jw", "wss://api.elevenlabs.io/v1/speech-to-text/realtime?audio_format=pcm_16000&commit_strategy=vad&language_code=jv&model_id=scribe_v2_realtime"},
	}
	for _, tc := range cases {
		if got := voice.ScribeURL(tc.language); got != tc.want {
			t.Errorf("ScribeURL(%q) = %q, want %q", tc.language, got, tc.want)
		}
	}
}

func TestCheckScribeStartStreamNoKey(t *testing.T) {
	// StartStream through the Service without the ElevenLabs key
	// refuses naming the key, before any dial.
	svc, err := voice.NewService(voice.ServiceConfig{UserData: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	_, err = svc.StartStream(context.Background(), "en", nil)
	if err == nil {
		t.Fatalf("StartStream with no key succeeded, want an error")
	}
	ve := asVoiceError(t, err)
	if ve.Code != "key-required" || ve.Status != 409 {
		t.Errorf("error = %v (code %q status %d), want key-required/409", err, ve.Code, ve.Status)
	}
	if !containsFold(ve.Message, "elevenlabs") {
		t.Errorf("error message = %q, want it to name elevenlabs", ve.Message)
	}
}
