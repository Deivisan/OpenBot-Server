package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ElevenLabs Scribe realtime transcription, porting ScribeRealtimeSession
// in src/main/voice-cloud-stream.ts (fork, pin e65d5921e7). The stream
// sends 16 kHz PCM chunks over a WebSocket and the server answers with
// partial and committed transcripts; the session joins the committed
// segments into the final text.
//
// Timeouts (same values as the Bun session): open 15s, final segment
// 10s, quiet finish 1.5s, idle 15s. Failure categories map to the named
// errors in errors.go (failureFor in voice-cloud-stream.ts).

const (
	// scribeRealtimeURL is the ElevenLabs Scribe realtime endpoint.
	scribeRealtimeURL = "wss://api.elevenlabs.io/v1/speech-to-text/realtime"
	// scribeSampleRate is the PCM sample rate of the stream (16 kHz).
	scribeSampleRate = 16000
	// scribeModelID is the realtime model.
	scribeModelID = "scribe_v2_realtime"
	// scribeOpenTimeout is how long session_started may take.
	scribeOpenTimeout = 15 * time.Second
	// scribeFinalSegmentTimeout is how long a partial segment may take
	// to commit once finishing started.
	scribeFinalSegmentTimeout = 10 * time.Second
	// scribeQuietFinish is how long finishing waits with no partial
	// segment before ending.
	scribeQuietFinish = 1500 * time.Millisecond
	// scribeIdleTimeout is how long without appended audio the stream
	// stays alive.
	scribeIdleTimeout = 15 * time.Second
)

// ScribeURL builds the Scribe realtime URL for a language. Language is
// a BCP-47 code, or "" / "auto" for automatic detection (no
// language_code parameter, like the Bun client). "jw" maps to "jv",
// mirroring scribeRealtimeUrl.
func ScribeURL(language string) string {
	u, _ := url.Parse(scribeRealtimeURL)
	q := u.Query()
	q.Set("model_id", scribeModelID)
	q.Set("audio_format", "pcm_16000")
	q.Set("commit_strategy", "vad")
	if language != "" && language != "auto" {
		if language == "jw" {
			language = "jv"
		}
		q.Set("language_code", language)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// StreamSocket is the transport of a realtime session: the real
// WSConn implements it; tests substitute a fake.
type StreamSocket interface {
	SendText(text string) error
	ReadMessage(ctx context.Context) (isText bool, data []byte, err error)
	Close() error
}

// wsSocket adapts WSConn to StreamSocket.
type wsSocket struct{ conn *WSConn }

func (s *wsSocket) SendText(text string) error {
	return s.conn.WriteText(context.Background(), []byte(text))
}

func (s *wsSocket) ReadMessage(ctx context.Context) (bool, []byte, error) {
	return s.conn.ReadMessage(ctx)
}

func (s *wsSocket) Close() error { return s.conn.Close() }

// OpenStreamSocket opens a realtime socket: the production opener,
// dialing the Scribe endpoint with the xi-api-key header.
func OpenStreamSocket(ctx context.Context, rawURL, apiKey string) (StreamSocket, error) {
	conn, err := DialWS(ctx, rawURL, map[string]string{"xi-api-key": apiKey})
	if err != nil {
		return nil, err
	}
	return &wsSocket{conn: conn}, nil
}

// StreamOpener opens a StreamSocket for a Scribe session. Tests pass a
// fake; production passes OpenStreamSocket.
type StreamOpener func(ctx context.Context, rawURL, apiKey string) (StreamSocket, error)

// scribePhase is the session state (SessionState in
// voice-cloud-stream.ts).
type scribePhase int

const (
	scribePhaseOpening scribePhase = iota
	scribePhaseStreaming
	scribePhaseFinishing
	scribePhaseEnded
	scribePhaseFailed
)

// ScribeSession is one ElevenLabs Scribe realtime transcription
// session. It is safe for concurrent use; Append/Finish/Cancel may be
// called from different goroutines. onText is called (without holding
// the session lock) with the current joined text whenever a partial or
// committed transcript arrives.
type ScribeSession struct {
	socket StreamSocket
	onText func(text string)

	mu        sync.Mutex
	phase     scribePhase
	failure   *Error
	committed []string
	partial   string
	readyCh   chan error
	finishCh  chan error
	openTimer *time.Timer
	idleTimer *time.Timer
	finishTmr *time.Timer
	timeouts  scribeTimeouts
}

// scribeTimeouts carries the session timeouts. Production uses the
// scribe* constants; tests pass shrunk values.
type scribeTimeouts struct {
	open         time.Duration
	idle         time.Duration
	finalSegment time.Duration
	quietFinish  time.Duration
}

// defaultScribeTimeouts is the production timeout set (same values as
// the Bun session).
func defaultScribeTimeouts() scribeTimeouts {
	return scribeTimeouts{
		open:         scribeOpenTimeout,
		idle:         scribeIdleTimeout,
		finalSegment: scribeFinalSegmentTimeout,
		quietFinish:  scribeQuietFinish,
	}
}

// OpenScribe opens a Scribe realtime session for language ("" / "auto"
// for automatic detection). The returned session's WaitReady must be
// awaited before appending audio. The session reads in the background;
// Cancel (or a terminal failure) stops it.
func OpenScribe(ctx context.Context, open StreamOpener, language, apiKey string, onText func(text string)) (*ScribeSession, error) {
	if apiKey == "" {
		return nil, ErrKeyRequired("elevenlabs")
	}
	socket, err := open(ctx, ScribeURL(language), apiKey)
	if err != nil {
		// A rejected handshake keeps its status meaning (401/403 is
		// a rejected key, 429 a rate limit); anything else is the
		// provider being unreachable.
		var hs *handshakeError
		if errors.As(err, &hs) {
			switch hs.status {
			case 401, 403:
				return nil, ErrKeyRejected("elevenlabs")
			case 429:
				return nil, ErrRateLimited("elevenlabs")
			}
		}
		if ve, ok := err.(*Error); ok {
			return nil, ve
		}
		return nil, ErrProviderUnreachable("elevenlabs")
	}
	return newScribeSession(socket, onText, defaultScribeTimeouts()), nil
}

// newScribeSession builds a session around an already-open socket and
// starts its read loop and open timer.
func newScribeSession(socket StreamSocket, onText func(text string), timeouts scribeTimeouts) *ScribeSession {
	s := &ScribeSession{
		socket:   socket,
		onText:   onText,
		phase:    scribePhaseOpening,
		readyCh:  make(chan error, 1),
		finishCh: make(chan error, 1),
		timeouts: timeouts,
	}
	s.openTimer = time.AfterFunc(s.timeouts.open, func() { s.fail("open-timeout") })
	go s.readLoop()
	return s
}

// Text returns the current joined transcript (committed segments plus
// the partial one), mirroring the session's text getter.
func (s *ScribeSession) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return joinSegments(append(append([]string{}, s.committed...), s.partial))
}

// WaitReady blocks until the server answers session_started, the
// session fails, or ctx ends.
func (s *ScribeSession) WaitReady(ctx context.Context) error {
	select {
	case err := <-s.readyCh:
		return err
	case <-ctx.Done():
		return ErrStreamEnded()
	}
}

// Append sends one PCM chunk (16 kHz 16-bit mono). Empty audio is a
// no-op that still re-arms the idle timer, like the Bun session.
func (s *ScribeSession) Append(pcm []byte) error {
	s.mu.Lock()
	if s.phase == scribePhaseFailed {
		failure := s.failure
		s.mu.Unlock()
		return failure
	}
	if s.phase != scribePhaseStreaming {
		s.mu.Unlock()
		return ErrStreamEnded()
	}
	s.armIdleLocked()
	s.mu.Unlock()
	if len(pcm) == 0 {
		return nil
	}
	return s.sendChunk(pcm, false)
}

// Finish commits the stream and returns the final transcript. It
// waits for the server to commit the last segment (or the finish
// timeout), then closes the socket.
func (s *ScribeSession) Finish(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.phase == scribePhaseFailed {
		failure := s.failure
		s.mu.Unlock()
		return "", failure
	}
	if s.phase != scribePhaseStreaming {
		s.mu.Unlock()
		return "", ErrStreamEnded()
	}
	s.phase = scribePhaseFinishing
	s.stopIdleLocked()
	s.armFinishLocked()
	s.mu.Unlock()

	if err := s.sendChunk(nil, true); err != nil {
		return "", err
	}
	select {
	case err := <-s.finishCh:
		s.socket.Close()
		if err != nil {
			return "", err
		}
		return s.Text(), nil
	case <-ctx.Done():
		s.socket.Close()
		return "", ErrStreamEnded()
	}
}

// Cancel ends the session without a transcript. It is a no-op once the
// session ended or failed.
func (s *ScribeSession) Cancel() {
	s.mu.Lock()
	if s.phase == scribePhaseEnded || s.phase == scribePhaseFailed {
		s.mu.Unlock()
		return
	}
	if s.phase == scribePhaseFinishing {
		s.endFinishLocked(ErrStreamEnded())
		s.mu.Unlock()
		return
	}
	s.phase = scribePhaseEnded
	s.clearTimersLocked()
	ready := s.readyCh
	s.readyCh = nil
	s.mu.Unlock()
	if ready != nil {
		ready <- ErrStreamEnded()
	}
	s.socket.Close()
}

// sendChunk sends one input_audio_chunk message (commit ends the
// stream, like the Bun #sendChunk).
func (s *ScribeSession) sendChunk(pcm []byte, commit bool) error {
	msg, err := json.Marshal(map[string]any{
		"message_type":  "input_audio_chunk",
		"audio_base_64": encodeBase64(pcm),
		"commit":        commit,
		"sample_rate":   scribeSampleRate,
	})
	if err != nil {
		return ErrTranscriptionFailed()
	}
	if err := s.socket.SendText(string(msg)); err != nil {
		s.fail("closed")
		// If the session failure is already latched (e.g. an
		// unknown server message failed it while this send was
		// in flight), surface THAT failure, not stream-ended:
		// Append callers key on the failure code, and racing
		// the read loop's fail() must not mask it.
		s.mu.Lock()
		failure := s.failure
		failed := s.phase == scribePhaseFailed
		s.mu.Unlock()
		if failed && failure != nil {
			return failure
		}
		return ErrStreamEnded()
	}
	return nil
}

// readLoop is the background reader: server messages drive the state
// machine; a read error ends the session (as a normal finish when
// finishing, as a failure otherwise), mirroring #closed.
func (s *ScribeSession) readLoop() {
	for {
		_, data, err := s.socket.ReadMessage(context.Background())
		if err != nil {
			s.mu.Lock()
			if s.phase == scribePhaseFinishing {
				s.endFinishLocked(nil)
			} else if s.phase != scribePhaseEnded && s.phase != scribePhaseFailed {
				s.failLocked("closed")
			}
			s.mu.Unlock()
			return
		}
		s.receive(string(data))
	}
}

// receive handles one server message (the #receive state machine).
// Text is a pointer so an empty transcript ("") is accepted (the Bun
// checks text !== null, not non-empty); a missing text field fails the
// message.
func (s *ScribeSession) receive(raw string) {
	var message struct {
		MessageType string  `json:"message_type"`
		Text        *string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &message); err != nil || message.MessageType == "" {
		s.fail("invalid-message")
		return
	}
	s.mu.Lock()
	typ := message.MessageType
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	var emit string
	var emitOK bool
	switch {
	case typ == "session_started":
		if s.phase != scribePhaseOpening {
			s.mu.Unlock()
			return
		}
		s.phase = scribePhaseStreaming
		s.stopOpenLocked()
		s.armIdleLocked()
		ready := s.readyCh
		s.readyCh = nil
		s.mu.Unlock()
		if ready != nil {
			ready <- nil
		}
		return
	case typ == "partial_transcript" && message.Text != nil:
		s.partial = text
		emit, emitOK = s.joinedLocked(), true
		if s.phase == scribePhaseFinishing {
			s.armFinishLocked()
		}
	case typ == "committed_transcript" && message.Text != nil:
		s.committed = append(s.committed, text)
		s.partial = ""
		emit, emitOK = s.joinedLocked(), true
		if s.phase == scribePhaseFinishing {
			s.endFinishLocked(nil)
			s.mu.Unlock()
			if emitOK && s.onText != nil {
				s.onText(emit)
			}
			return
		}
	case typ == "warning" || strings.HasPrefix(typ, "committed_transcript_") || typ == "edited_transcript":
		s.mu.Unlock()
		return
	case s.phase == scribePhaseFinishing && (typ == "commit_throttled" || typ == "insufficient_audio_activity"):
		s.endFinishLocked(nil)
		s.mu.Unlock()
		return
	default:
		s.mu.Unlock()
		s.fail(typ)
		return
	}
	s.mu.Unlock()
	if emitOK && s.onText != nil {
		s.onText(emit)
	}
}

// joinedLocked returns the joined transcript; the caller holds mu.
func (s *ScribeSession) joinedLocked() string {
	return joinSegments(append(append([]string{}, s.committed...), s.partial))
}

// fail ends the session with the failure for a category (the #fail
// path). While finishing, the failure settles the finish instead.
func (s *ScribeSession) fail(category string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failLocked(category)
}

// failLocked is fail with mu held.
func (s *ScribeSession) failLocked(category string) {
	if s.phase == scribePhaseEnded || s.phase == scribePhaseFailed {
		return
	}
	failure := failureFor(category)
	if s.phase == scribePhaseFinishing {
		s.endFinishLocked(failure)
		return
	}
	s.phase = scribePhaseFailed
	s.failure = failure
	s.clearTimersLocked()
	ready := s.readyCh
	s.readyCh = nil
	if ready != nil {
		ready <- failure
	}
	s.socket.Close()
}

// endFinishLocked settles a finishing session; the caller holds mu. A
// nil failure commits the pending partial segment into the transcript.
func (s *ScribeSession) endFinishLocked(failure *Error) {
	if s.finishCh == nil {
		return
	}
	done := s.finishCh
	s.finishCh = nil
	s.clearTimersLocked()
	if failure != nil {
		s.phase = scribePhaseFailed
		s.failure = failure
	} else {
		s.phase = scribePhaseEnded
		if s.partial != "" {
			s.committed = append(s.committed, s.partial)
			s.partial = ""
		}
	}
	// Send a plain nil error on success: sending the typed nil *Error
	// would arrive as a non-nil error interface and Finish would report
	// a phantom failure.
	if failure != nil {
		done <- failure
	} else {
		done <- nil
	}
}

// armIdleLocked (re)arms the idle timer; the caller holds mu.
func (s *ScribeSession) armIdleLocked() {
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.idleTimer = time.AfterFunc(s.timeouts.idle, func() { s.fail("idle") })
}

// stopIdleLocked stops the idle timer; the caller holds mu.
func (s *ScribeSession) stopIdleLocked() {
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

// stopOpenLocked stops the open timer; the caller holds mu.
func (s *ScribeSession) stopOpenLocked() {
	if s.openTimer != nil {
		s.openTimer.Stop()
		s.openTimer = nil
	}
}

// armFinishLocked (re)arms the finish timer; the caller holds mu. With
// a partial segment it waits for the final segment timeout, otherwise
// the quiet finish, mirroring #armFinishTimer.
func (s *ScribeSession) armFinishLocked() {
	if s.finishTmr != nil {
		s.finishTmr.Stop()
	}
	wait := s.timeouts.quietFinish
	if s.partial != "" {
		wait = s.timeouts.finalSegment
	}
	s.finishTmr = time.AfterFunc(wait, func() {
		s.mu.Lock()
		s.endFinishLocked(nil)
		s.mu.Unlock()
	})
}

// clearTimersLocked stops all timers; the caller holds mu.
func (s *ScribeSession) clearTimersLocked() {
	s.stopOpenLocked()
	s.stopIdleLocked()
	if s.finishTmr != nil {
		s.finishTmr.Stop()
		s.finishTmr = nil
	}
}

// encodeBase64 is base64 standard encoding (audio chunks ride as
// base64 in the JSON messages).
func encodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// failureFor maps a Scribe failure category to the named error
// (failureFor in voice-cloud-stream.ts).
func failureFor(category string) *Error {
	switch category {
	case "auth_error", "http-401", "http-403":
		return ErrKeyRejected("elevenlabs")
	case "quota_exceeded":
		return ErrQuotaExceeded("elevenlabs")
	case "rate_limited", "http-429", "resource_exhausted":
		return ErrRateLimited("elevenlabs")
	case "unaccepted_terms":
		return ErrTermsRequired("elevenlabs")
	default:
		return ErrTranscriptionFailed()
	}
}

// joinSegments joins transcript segments, porting joinSegments from
// voice-cloud-stream.ts: segments join with a space, except when the
// last rune of the text so far and the first rune of the next segment
// are both in a no-space script (Han, Hiragana, Katakana, Thai).
func joinSegments(segments []string) string {
	var text string
	for _, segment := range segments {
		next := strings.TrimSpace(segment)
		if next == "" {
			continue
		}
		if text != "" {
			last, _ := lastRune(text)
			first, _ := firstRune(next)
			if !(isNoSpaceRune(last) && isNoSpaceRune(first)) {
				text += " "
			}
		}
		text += next
	}
	return text
}

// isNoSpaceRune reports whether r is in a script that joins without a
// space (Han, Hiragana, Katakana, Thai).
func isNoSpaceRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Thai, r)
}

func lastRune(s string) (rune, bool) {
	runes := []rune(s)
	if len(runes) == 0 {
		return 0, false
	}
	return runes[len(runes)-1], true
}

func firstRune(s string) (rune, bool) {
	for _, r := range s {
		return r, true
	}
	return 0, false
}
