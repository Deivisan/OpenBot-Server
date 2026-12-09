package voice

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- Groq batch ---

func TestGroqTranscribeSuccess(t *testing.T) {
	var gotModel, gotFilename, gotContentType, gotFormat, gotLanguage string
	var gotFile []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openai/v1/audio/transcriptions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-groq-key" {
			t.Errorf("Authorization = %q", got)
		}
		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			name := part.FormName()
			data, _ := io.ReadAll(part)
			switch name {
			case "file":
				gotFilename = part.FileName()
				gotContentType = part.Header.Get("Content-Type")
				gotFile = data
			case "model":
				gotModel = string(data)
			case "response_format":
				gotFormat = string(data)
			case "language":
				gotLanguage = string(data)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"  hello world  "}`))
	}))
	defer srv.Close()

	// Point the client at the test server by rebuilding the address:
	// the production address is a constant, so the test uses a client
	// whose transport rewrites the request URL to the test server.
	client := &GroqClient{APIKey: "test-groq-key", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})}
	// WAV with a 44-byte RIFF header + PCM body.
	wav := append([]byte("RIFFxxxxWAVEfmt "), make([]byte, 28)...)
	wav = append(wav, []byte("PCM-DATA-HERE")...)
	text, err := client.Transcribe(context.Background(), wav, ModelGroqWhisperLargeV3Turbo, "pt")
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello world" {
		t.Errorf("text = %q (want trimmed)", text)
	}
	if gotModel != "whisper-large-v3-turbo" {
		t.Errorf("model = %q", gotModel)
	}
	if gotFilename != "audio.wav" || gotContentType != "audio/wav" {
		t.Errorf("file = %q (%q)", gotFilename, gotContentType)
	}
	if string(gotFile) != "PCM-DATA-HERE" {
		t.Errorf("file body = %q (want header stripped)", gotFile)
	}
	if gotFormat != "json" {
		t.Errorf("response_format = %q", gotFormat)
	}
	if gotLanguage != "pt" {
		t.Errorf("language = %q", gotLanguage)
	}
}

func TestGroqTranscribeAutomaticLanguageOmitsField(t *testing.T) {
	var gotLanguage *string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, _ := r.MultipartReader()
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			if part.FormName() == "language" {
				data, _ := io.ReadAll(part)
				s := string(data)
				gotLanguage = &s
			}
		}
		_, _ = w.Write([]byte(`{"text":"hi"}`))
	}))
	defer srv.Close()
	client := &GroqClient{APIKey: "k", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})}
	if _, err := client.Transcribe(context.Background(), []byte("RIFF"+strings.Repeat("x", 60)), ModelGroqWhisperLargeV3, "auto"); err != nil {
		t.Fatal(err)
	}
	if gotLanguage != nil {
		t.Errorf("language field present for auto: %q", *gotLanguage)
	}
}

func TestGroqTranscribeErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unauthorized", 401, `{"error":"bad key"}`, "key-rejected"},
		{"forbidden", 403, `{"error":"bad key"}`, "key-rejected"},
		{"rate-limited", 429, `{"error":"slow down"}`, "rate-limited"},
		{"server-error", 500, `{"error":"boom"}`, "provider-failed"},
		{"bad-json", 200, `not json`, "transcription-failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := &GroqClient{APIKey: "k", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req.URL.Scheme = "http"
				req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return http.DefaultTransport.RoundTrip(req)
			})}
			_, err := client.Transcribe(context.Background(), []byte("RIFF"+strings.Repeat("x", 60)), ModelGroqWhisperLargeV3Turbo, "")
			var ve *Error
			if !errors.As(err, &ve) || ve.Code != tc.want {
				t.Errorf("err = %v, want code %q", err, tc.want)
			}
		})
	}
}

func TestGroqTranscribeNoKeyAndUnknownModel(t *testing.T) {
	client := &GroqClient{APIKey: "", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatal("no HTTP request should happen without a key")
		return nil, nil
	})}
	if _, err := client.Transcribe(context.Background(), []byte("x"), ModelGroqWhisperLargeV3Turbo, ""); !isCode(err, "key-required") {
		t.Errorf("no-key err = %v", err)
	}
	client2 := &GroqClient{APIKey: "k"}
	if _, err := client2.Transcribe(context.Background(), []byte("x"), "no-such-model", ""); !isCode(err, "model-unavailable") {
		t.Errorf("unknown-model err = %v", err)
	}
}

func TestStripWAVHeader(t *testing.T) {
	pcm := []byte("PCM")
	if got := stripWAVHeader(pcm); string(got) != "PCM" {
		t.Errorf("short input changed: %q", got)
	}
	wav := append([]byte("RIFF"), make([]byte, 40)...)
	wav = append(wav, []byte("DATA")...)
	if got := stripWAVHeader(wav); string(got) != "DATA" {
		t.Errorf("header not stripped: %q", got)
	}
	nonWAV := []byte(strings.Repeat("x", 100))
	if got := stripWAVHeader(nonWAV); string(got) != string(nonWAV) {
		t.Errorf("non-WAV input changed")
	}
}

// --- Scribe URL + segment joining ---

func TestScribeURL(t *testing.T) {
	u := ScribeURL("")
	if strings.Contains(u, "language_code") {
		t.Errorf("auto URL carries language_code: %s", u)
	}
	if !strings.Contains(u, "model_id=scribe_v2_realtime") || !strings.Contains(u, "audio_format=pcm_16000") || !strings.Contains(u, "commit_strategy=vad") {
		t.Errorf("URL missing params: %s", u)
	}
	u = ScribeURL("pt")
	if !strings.Contains(u, "language_code=pt") {
		t.Errorf("pt URL: %s", u)
	}
	u = ScribeURL("jw")
	if !strings.Contains(u, "language_code=jv") {
		t.Errorf("jw must map to jv: %s", u)
	}
}

func TestJoinSegments(t *testing.T) {
	if got := joinSegments([]string{"hello", "world"}); got != "hello world" {
		t.Errorf("english: %q", got)
	}
	if got := joinSegments([]string{"你好", "世界"}); got != "你好世界" {
		t.Errorf("han: %q", got)
	}
	if got := joinSegments([]string{"สวัสดี", "ครับ"}); got != "สวัสดีครับ" {
		t.Errorf("thai: %q", got)
	}
	if got := joinSegments([]string{"hello", "世界"}); got != "hello 世界" {
		t.Errorf("mixed: %q", got)
	}
	if got := joinSegments([]string{"", "  ", "hi", ""}); got != "hi" {
		t.Errorf("empty segments: %q", got)
	}
}

// --- Key stores ---

func TestLoadKeyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal("secret-groq-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteJSONAtomic(dir+"/groq-api-key.json", keyFile{Version: 1, Key: sealed}, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadKey(dir, GroqKeyFile)
	if err != nil || got != "secret-groq-key" {
		t.Errorf("LoadKey = %q, %v", got, err)
	}
}

func TestLoadKeyMissingAndBad(t *testing.T) {
	dir := t.TempDir()
	if _, err := store.EnsureCipher(store.KeyPath(dir)); err != nil {
		t.Fatal(err)
	}
	// Missing file -> "".
	if got, err := LoadKey(dir, GroqKeyFile); err != nil || got != "" {
		t.Errorf("missing file: %q, %v", got, err)
	}
	// Wrong version -> "".
	if err := store.WriteJSONAtomic(dir+"/groq-api-key.json", keyFile{Version: 2, Key: "x"}, 0600); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadKey(dir, GroqKeyFile); got != "" {
		t.Errorf("wrong version: %q", got)
	}
	// Bad JSON -> "".
	if err := writeFile(dir+"/groq-api-key.json", "{not json"); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadKey(dir, GroqKeyFile); got != "" {
		t.Errorf("bad json: %q", got)
	}
	// No cipher at all (fresh userData) -> "".
	fresh := t.TempDir()
	if got, err := LoadKey(fresh, GroqKeyFile); err != nil || got != "" {
		t.Errorf("fresh userData: %q, %v", got, err)
	}
}

func TestSaveKey(t *testing.T) {
	dir := t.TempDir()
	if err := SaveKey(dir, ElevenLabsKeyFile, "el-key"); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadKey(dir, ElevenLabsKeyFile); err != nil || got != "el-key" {
		t.Errorf("round trip: %q, %v", got, err)
	}
	if err := SaveKey(dir, ElevenLabsKeyFile, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadKey(dir, ElevenLabsKeyFile); got != "" {
		t.Errorf("delete: %q", got)
	}
}

// --- helpers ---

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (f roundTripFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func isCode(err error, code string) bool {
	var ve *Error
	return errors.As(err, &ve) && ve.Code == code
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0600)
}

// --- Scribe realtime session (fake socket) ---

type fakeMsg struct {
	isText bool
	data   []byte
	err    error
}

type fakeSocket struct {
	sent   chan string
	recv   chan fakeMsg
	closed chan struct{}
	mu     sync.Mutex
	dead   bool
}

func newFakeSocket() *fakeSocket {
	return &fakeSocket{
		sent:   make(chan string, 16),
		recv:   make(chan fakeMsg, 16),
		closed: make(chan struct{}),
	}
}

func (f *fakeSocket) SendText(text string) error {
	select {
	case f.sent <- text:
		return nil
	case <-f.closed:
		return errors.New("closed")
	}
}

func (f *fakeSocket) ReadMessage(ctx context.Context) (bool, []byte, error) {
	select {
	case m := <-f.recv:
		return m.isText, m.data, m.err
	case <-ctx.Done():
		return false, nil, ctx.Err()
	case <-f.closed:
		return false, nil, ErrWSClosed
	}
}

func (f *fakeSocket) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dead {
		f.dead = true
		close(f.closed)
	}
	return nil
}

func (f *fakeSocket) push(text string) {
	f.recv <- fakeMsg{isText: true, data: []byte(text)}
}

func openFakeSocket(sock *fakeSocket) StreamOpener {
	return func(ctx context.Context, rawURL, apiKey string) (StreamSocket, error) {
		return sock, nil
	}
}

func TestScribeSessionHappyPath(t *testing.T) {
	sock := newFakeSocket()
	var texts []string
	var mu sync.Mutex
	sess, err := OpenScribe(context.Background(), openFakeSocket(sock), "pt", "el-key", func(text string) {
		mu.Lock()
		texts = append(texts, text)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}

	sock.push(`{"message_type":"session_started"}`)
	if err := sess.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if err := sess.Append([]byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	sent := <-sock.sent
	var chunk map[string]any
	if err := json.Unmarshal([]byte(sent), &chunk); err != nil {
		t.Fatal(err)
	}
	if chunk["message_type"] != "input_audio_chunk" || chunk["commit"] != false || chunk["sample_rate"] != float64(16000) {
		t.Errorf("chunk = %s", sent)
	}
	if chunk["audio_base_64"] != "AQIDBA==" {
		t.Errorf("audio_base_64 = %v", chunk["audio_base_64"])
	}
	sock.push(`{"message_type":"partial_transcript","text":"olá"}`)
	sock.push(`{"message_type":"committed_transcript","text":"olá mundo"}`)
	// The pushes only enqueue into the fake socket; the session's read
	// loop processes them asynchronously. Finish must wait until the
	// "olá mundo" commit has been observed, otherwise the read loop may
	// still be behind when Finish flips the phase to finishing — and
	// then that commit ends the finish with "olá mundo" before "fim"
	// arrives. (Flaked once in CI, run 48197574837, 0.00s, with exactly
	// that text; the session itself is correct — a committed transcript
	// arriving while finishing is supposed to end the finish.)
	waitForText(t, &mu, &texts, "olá mundo", 5*time.Second)
	// Finish: sends the commit chunk, then the server commits.
	done := make(chan struct{})
	var finishText string
	var finishErr error
	go func() {
		finishText, finishErr = sess.Finish(context.Background())
		close(done)
	}()
	commit := <-sock.sent
	var commitMsg map[string]any
	if err := json.Unmarshal([]byte(commit), &commitMsg); err != nil {
		t.Fatal(err)
	}
	if commitMsg["commit"] != true || commitMsg["audio_base_64"] != "" {
		t.Errorf("commit chunk = %s", commit)
	}
	sock.push(`{"message_type":"committed_transcript","text":"fim"}`)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Finish timed out")
	}
	if finishErr != nil {
		t.Fatalf("Finish: %v", finishErr)
	}
	if finishText != "olá mundo fim" {
		t.Errorf("finish text = %q", finishText)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(texts) == 0 {
		t.Error("onText was never called")
	}
}

// waitForText polls the onText transcript log until want appears (or
// the deadline passes). It is the sync point between pushing a server
// message into the fake socket and asserting on the session state: the
// read loop runs on its own goroutine, so a push alone proves nothing
// about what the session has observed.
func waitForText(t *testing.T, mu *sync.Mutex, texts *[]string, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		mu.Lock()
		found := false
		for _, got := range *texts {
			if got == want {
				found = true
				break
			}
		}
		mu.Unlock()
		if found {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("onText never reported %q (got %v)", want, *texts)
}

func TestScribeSessionUnknownMessageFails(t *testing.T) {
	sock := newFakeSocket()
	sess, err := OpenScribe(context.Background(), openFakeSocket(sock), "", "el-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	sock.push(`{"message_type":"session_started"}`)
	if err := sess.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	sock.push(`{"message_type":"weird_unknown_type"}`)
	// The next Append must fail: the session failed on the bad message.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := sess.Append([]byte{1}); err != nil {
			if !isCode(err, "transcription-failed") {
				t.Errorf("Append err = %v", err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not fail on unknown message")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScribeSessionOpenTimeout(t *testing.T) {
	sock := newFakeSocket()
	sess := newScribeSession(sock, nil, scribeTimeouts{open: 5 * time.Millisecond, idle: time.Hour, finalSegment: time.Hour, quietFinish: time.Hour})
	if err := sess.WaitReady(context.Background()); !isCode(err, "transcription-failed") {
		t.Errorf("WaitReady err = %v, want transcription-failed", err)
	}
	sock.Close()
}

func TestScribeSessionNoKey(t *testing.T) {
	if _, err := OpenScribe(context.Background(), openFakeSocket(newFakeSocket()), "", "", nil); !isCode(err, "key-required") {
		t.Errorf("err = %v", err)
	}
}

func TestScribeSessionCancel(t *testing.T) {
	sock := newFakeSocket()
	sess, err := OpenScribe(context.Background(), openFakeSocket(sock), "", "el-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	sock.push(`{"message_type":"session_started"}`)
	if err := sess.WaitReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess.Cancel()
	if err := sess.Append([]byte{1}); !isCode(err, "stream-ended") {
		t.Errorf("Append after cancel = %v", err)
	}
}

// --- WebSocket client against a real test server ---

// testWSServer is a minimal WebSocket server for the ws client test:
// it answers the handshake, echoes text frames, and records pings.
type testWSServer struct {
	t        *testing.T
	received chan wsFrame
}

type wsFrame struct {
	opcode  byte
	payload []byte
}

func startTestWSServer(t *testing.T) (url string, srv *testWSServer) {
	s := &testWSServer{t: t, received: make(chan wsFrame, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handle)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return "ws://" + strings.TrimPrefix(hs.URL, "http://") + "/ws", s
}

func (s *testWSServer) handle(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, br, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	key := r.Header.Get("Sec-WebSocket-Key")
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		return
	}
	// Probe the client's ping handling: send a ping right after the
	// handshake; a correct client answers with a pong.
	if err := writeTestFrame(conn, 0x9, []byte("probe")); err != nil {
		return
	}
	for {
		fin, opcode, payload, err := readTestFrame(br.Reader)
		if err != nil {
			return
		}
		if !fin {
			// The test client never fragments; drop fragments.
			continue
		}
		switch opcode {
		case 0x1: // text -> echo
			s.received <- wsFrame{opcode: opcode, payload: payload}
			if err := writeTestFrame(conn, 0x1, payload); err != nil {
				return
			}
		case 0xA: // pong (the client's answer to our ping)
			s.received <- wsFrame{opcode: opcode, payload: payload}
		case 0x8:
			return
		}
	}
}

func readTestFrame(br *bufio.Reader) (bool, byte, []byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil {
		return false, 0, nil, err
	}
	fin := head[0]&0x80 != 0
	opcode := head[0] & 0x0f
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return false, 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return fin, opcode, payload, nil
}

func writeTestFrame(w io.Writer, opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode}
	switch {
	case len(payload) < 126:
		header = append(header, byte(len(payload)))
	case len(payload) < 65536:
		header = append(header, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		return errors.New("frame too large for test server")
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func TestWSClientEchoAndPing(t *testing.T) {
	url, srv := startTestWSServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := DialWS(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteText(ctx, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	// The server echoes; the client must read its own echo back.
	isText, data, err := conn.ReadMessage(ctx)
	if err != nil || !isText || string(data) != "hello" {
		t.Fatalf("echo = %q, %v, %v", data, isText, err)
	}
	// The server must have received the masked text frame.
	select {
	case f := <-srv.received:
		if f.opcode != 0x1 || string(f.payload) != "hello" {
			t.Errorf("server got opcode %d %q", f.opcode, f.payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never received the text frame")
	}
	// The client must have answered the server's ping with a pong.
	timeout := time.After(2 * time.Second)
	for {
		select {
		case f := <-srv.received:
			if f.opcode == 0xA && string(f.payload) == "probe" {
				return
			}
		case <-timeout:
			t.Fatal("client never answered the ping with a pong")
		}
	}
}

func TestWSClientHandshakeRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := DialWS(ctx, "ws://"+strings.TrimPrefix(srv.URL, "http://")+"/ws", nil)
	var hs *handshakeError
	if !errors.As(err, &hs) || hs.status != 401 {
		t.Errorf("err = %v, want handshake 401", err)
	}
}

// --- Service ---

func TestServiceStatus(t *testing.T) {
	svc := &Service{modelID: ModelGroqWhisperLargeV3Turbo}
	if st := svc.Status(); st.Phase != PhaseReady || st.Progress == nil || *st.Progress != 100 {
		t.Errorf("groq status = %+v", st)
	}
	svc = &Service{modelID: "parakeet-tdt-0.6b-v3"}
	if st := svc.Status(); st.Phase != PhaseError || st.Message == nil || !strings.Contains(*st.Message, "runtime-unavailable") {
		t.Errorf("local status = %+v", st)
	}
	svc = &Service{modelID: ""}
	if st := svc.Status(); st.Phase != PhaseMissing {
		t.Errorf("empty status = %+v", st)
	}
	svc = &Service{modelID: "nope"}
	if st := svc.Status(); st.Phase != PhaseError {
		t.Errorf("unknown status = %+v", st)
	}
}

func TestServiceTranscribe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"text":"transcribed"}`))
	}))
	defer srv.Close()
	rewrite := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})
	svc := &Service{modelID: ModelGroqWhisperLargeV3Turbo, language: "en", groqKey: "k", groq: &GroqClient{APIKey: "k", HTTP: rewrite}}
	text, err := svc.Transcribe(context.Background(), []byte("RIFF"+strings.Repeat("x", 60)))
	if err != nil || text != "transcribed" {
		t.Errorf("transcribe = %q, %v", text, err)
	}
	// Groq model without a key.
	svcNoKey := &Service{modelID: ModelGroqWhisperLargeV3Turbo, groqKey: "", groq: &GroqClient{APIKey: ""}}
	if _, err := svcNoKey.Transcribe(context.Background(), []byte("x")); !isCode(err, "key-required") {
		t.Errorf("no-key err = %v", err)
	}
	// Local model.
	svcLocal := &Service{modelID: "whisper-turbo"}
	if _, err := svcLocal.Transcribe(context.Background(), []byte("x")); !isCode(err, "runtime-unavailable") {
		t.Errorf("local err = %v", err)
	}
	// No model.
	svcNone := &Service{modelID: ""}
	if _, err := svcNone.Transcribe(context.Background(), []byte("x")); !isCode(err, "not-set-up") {
		t.Errorf("none err = %v", err)
	}
}

func TestNewServiceLoadsKeys(t *testing.T) {
	dir := t.TempDir()
	if err := SaveKey(dir, GroqKeyFile, "groq-k"); err != nil {
		t.Fatal(err)
	}
	if err := SaveKey(dir, ElevenLabsKeyFile, "el-k"); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{UserData: dir, ModelID: ModelGroqWhisperLargeV3Turbo, Language: "auto"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if svc.groqKey != "groq-k" || svc.elevenKey != "el-k" {
		t.Errorf("keys = %q / %q", svc.groqKey, svc.elevenKey)
	}
	if st := svc.Status(); st.Phase != PhaseReady {
		t.Errorf("status = %+v", st)
	}
}

// --- Speech (TTS) ---

func TestSpeechSynthesizeSuccess(t *testing.T) {
	var gotPath, gotKey, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.String()
		gotKey = r.Header.Get("xi-api-key")
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		w.Header().Set("Content-Type", "audio/pcm")
		_, _ = w.Write([]byte{0x01, 0x02, 0x03, 0x04, 0x05})
	}))
	defer srv.Close()
	client := &SpeechClient{APIKey: "el-k", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})}
	audio, err := client.Synthesize(context.Background(), SpeechRequest{Text: "olá", Model: "elevenlabs-flash-v2.5", Voice: "sarah", Language: "pt"})
	if err != nil {
		t.Fatal(err)
	}
	if audio.SampleRate != 24000 || len(audio.PCM) != 4 {
		t.Errorf("audio = %d bytes @ %d Hz (odd byte must be truncated)", len(audio.PCM), audio.SampleRate)
	}
	if !strings.Contains(gotPath, "EXAVITQu4vr4xnSDxMaL") || !strings.Contains(gotPath, "output_format=pcm_24000") {
		t.Errorf("path = %s", gotPath)
	}
	if gotKey != "el-k" {
		t.Errorf("xi-api-key = %q", gotKey)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatal(err)
	}
	if body["text"] != "olá" || body["model_id"] != "eleven_flash_v2_5" || body["language_code"] != "pt" {
		t.Errorf("body = %s", gotBody)
	}
}

func TestSpeechSynthesizeJSONAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"audio":"AQIDBA=="}`))
	}))
	defer srv.Close()
	client := &SpeechClient{APIKey: "k", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})}
	audio, err := client.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "elevenlabs-v3", Voice: "alice"})
	if err != nil || len(audio.PCM) != 4 {
		t.Errorf("audio = %v, %v", audio.PCM, err)
	}
}

func TestSpeechSynthesizeErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unauthorized", 401, `{"detail":"bad key"}`, "key-rejected"},
		{"rate-limited", 429, `{"detail":"slow"}`, "rate-limited"},
		{"quota", 402, `{"detail":{"status":"quota_exceeded","message":"out"}}`, "quota-exceeded"},
		{"failed", 500, `{"detail":"boom"}`, "provider-failed"},
		{"short-body", 200, ``, "provider-failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 200 {
					w.Header().Set("Content-Type", "audio/pcm")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := &SpeechClient{APIKey: "k", HTTP: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req.URL.Scheme = "http"
				req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return http.DefaultTransport.RoundTrip(req)
			})}
			_, err := client.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "elevenlabs-flash-v2.5", Voice: "sarah"})
			if !isCode(err, tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSpeechSynthesizeValidation(t *testing.T) {
	client := &SpeechClient{APIKey: ""}
	if _, err := client.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "elevenlabs-v3", Voice: "alice"}); !isCode(err, "key-required") {
		t.Errorf("no-key err = %v", err)
	}
	client = &SpeechClient{APIKey: "k"}
	if _, err := client.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "nope", Voice: "alice"}); !isCode(err, "model-unavailable") {
		t.Errorf("bad model err = %v", err)
	}
	if _, err := client.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "elevenlabs-v3", Voice: "nope"}); !isCode(err, "invalid-voice") {
		t.Errorf("bad voice err = %v", err)
	}
}

func TestLocalSpeechAlwaysUnavailable(t *testing.T) {
	var s LocalSpeech
	if _, err := s.Synthesize(context.Background(), SpeechRequest{Text: "hi", Model: "elevenlabs-v3", Voice: "alice"}); !isCode(err, "runtime-unavailable") {
		t.Errorf("err = %v", err)
	}
}
