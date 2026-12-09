package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// fakeTranscriber is a VoiceTranscriber for route tests: it records
// the audio and answers canned text or a canned error.
type fakeTranscriber struct {
	text      string
	err       error
	lastAudio []byte
}

func (f *fakeTranscriber) Transcribe(_ context.Context, wav []byte) (string, error) {
	f.lastAudio = wav
	return f.text, f.err
}

// makeVoiceTranscriptionWAV builds a canonical 16 kHz mono PCM WAV
// with the given sample count (the silentWav of the Bun
// voice-check.ts), satisfying parseVoiceTranscription.
func makeVoiceTranscriptionWAV(samples int) []byte {
	dataBytes := samples * 2
	wav := make([]byte, 44+dataBytes)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(36+dataBytes))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], 16_000)
	binary.LittleEndian.PutUint32(wav[28:32], 32_000)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(dataBytes))
	return wav
}

func voiceTranscriptionResultText(t *testing.T, result Result) string {
	t.Helper()
	encoded, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestVoiceTranscriptionRouteSuccess(t *testing.T) {
	wav := makeVoiceTranscriptionWAV(4000)
	fake := &fakeTranscriber{text: "olá, transcreva isto"}
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(fake)

	result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, json.RawMessage(wav))
	if result.Status != 200 {
		t.Fatalf("transcribe: status %d body %v, want 200", result.Status, result.Body)
	}
	body := voiceTranscriptionResultText(t, result)
	if !strings.Contains(body, "olá, transcreva isto") {
		t.Errorf("transcribe body = %s, want the fake text", body)
	}
	if string(fake.lastAudio) != string(wav) {
		t.Errorf("service received %d audio bytes, want the exact WAV", len(fake.lastAudio))
	}
}

func TestVoiceTranscriptionBase64Envelope(t *testing.T) {
	wav := makeVoiceTranscriptionWAV(3200)
	fake := &fakeTranscriber{text: "envelope text"}
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(fake)

	envelope, err := json.Marshal(map[string]string{
		"audio": base64.StdEncoding.EncodeToString(wav),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, envelope)
	if result.Status != 200 {
		t.Fatalf("transcribe envelope: status %d body %v, want 200", result.Status, result.Body)
	}
	if string(fake.lastAudio) != string(wav) {
		t.Errorf("service received %d audio bytes, want the decoded WAV", len(fake.lastAudio))
	}
}

func TestVoiceTranscriptionAbsentIsHonest400(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithVoiceTranscription(nil); announced != nil {
		t.Fatalf("WithVoiceTranscription(nil) announced %v, want nil", announced)
	}
	for _, capability := range router.Capabilities() {
		if capability == VoiceTranscriptionCapability {
			t.Fatalf("capabilities announce %q without a service", capability)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil (unannounced routes need no handler)", err)
	}

	result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, json.RawMessage(makeVoiceTranscriptionWAV(1600)))
	if result.Status != 400 {
		t.Fatalf("unwired transcribe: status %d, want 400", result.Status)
	}
	if body := voiceTranscriptionResultText(t, result); !strings.Contains(body, "unsupported") {
		t.Errorf("unwired transcribe body = %s, want unsupported", body)
	}
}

func TestVoiceTranscriptionAnnouncesOnlyWhenWired(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(&fakeTranscriber{text: "hi"})

	found := false
	for _, capability := range router.Capabilities() {
		if capability == VoiceTranscriptionCapability {
			found = true
		}
	}
	if !found {
		t.Errorf("capabilities = %v, want %q announced", router.Capabilities(), VoiceTranscriptionCapability)
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil (announced route is served)", err)
	}
}

func TestVoiceTranscriptionPeerWithoutCapabilityIs400(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(&fakeTranscriber{text: "hi"})
	wav := json.RawMessage(makeVoiceTranscriptionWAV(1600))

	peer := PeerContext{SessionID: "s1", MemberID: "m1", Capabilities: []string{"some-other-v1"}}
	result := router.DispatchPeer(context.Background(), "POST", VoiceTranscriptionRoute, peer, wav)
	if result.Status != 400 {
		t.Fatalf("peer without the capability: status %d, want 400", result.Status)
	}
	if body := voiceTranscriptionResultText(t, result); !strings.Contains(body, voiceTranscriptionUnsupportedText) {
		t.Errorf("body = %s, want the fixed unsupported text", body)
	}

	peer.Capabilities = []string{VoiceTranscriptionCapability}
	result = router.DispatchPeer(context.Background(), "POST", VoiceTranscriptionRoute, peer, wav)
	if result.Status != 200 {
		t.Fatalf("peer with the capability: status %d, want 200", result.Status)
	}
}

func TestVoiceTranscriptionBadBodies(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(&fakeTranscriber{text: "hi"})

	badRate := makeVoiceTranscriptionWAV(1600)
	binary.LittleEndian.PutUint32(badRate[24:28], 44_100)
	badSize := makeVoiceTranscriptionWAV(1600)
	binary.LittleEndian.PutUint32(badSize[40:44], 12)

	cases := []struct {
		name string
		body []byte
	}{
		{"empty", nil},
		{"short garbage", []byte("not a wav at all, definitely too short")},
		{"bad sample rate", badRate},
		{"data size mismatch", badSize},
		{"bad base64 envelope", []byte(`{"audio":"%%%not-base64%%%"}`)},
		{"envelope without audio", []byte(`{"pcm":"AAAA"}`)},
	}
	for _, tc := range cases {
		result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, json.RawMessage(tc.body))
		if result.Status != 400 {
			t.Errorf("%s: status %d, want 400 (body %s)", tc.name, result.Status, voiceTranscriptionResultText(t, result))
		}
		if body := voiceTranscriptionResultText(t, result); !strings.Contains(body, voiceTranscriptionInvalidText) {
			t.Errorf("%s: body = %s, want the fixed invalid-recording text", tc.name, body)
		}
	}
}

func TestVoiceTranscriptionTooLargeIs413(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithVoiceTranscription(&fakeTranscriber{text: "hi"})

	big := make([]byte, voiceTranscriptionMaxWavBytes+1)
	result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, json.RawMessage(big))
	if result.Status != 413 {
		t.Fatalf("over-limit transcribe: status %d, want 413", result.Status)
	}
	if body := voiceTranscriptionResultText(t, result); !strings.Contains(body, voiceTranscriptionTooLongText) {
		t.Errorf("body = %s, want the fixed too-long text", body)
	}
}

func TestVoiceTranscriptionServiceErrorsMapTo409(t *testing.T) {
	wav := json.RawMessage(makeVoiceTranscriptionWAV(1600))
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"key-required", voice.ErrKeyRequired("groq"), "key-required"},
		{"runtime-unavailable", voice.ErrRuntimeUnavailable(), "runtime-unavailable"},
		{"not-set-up", voice.ErrNotSetUp(), "not-set-up"},
		{"model-unavailable", voice.ErrModelUnavailable("no-such-model"), "model-unavailable"},
		{"provider failed", voice.ErrProviderFailed("groq"), "provider-failed"},
		{"unknown error", errors.New("boom"), "transcription-failed"},
	}
	for _, tc := range cases {
		router := NewRouter(newFakeStore(), "test")
		router.WithVoiceTranscription(&fakeTranscriber{err: tc.err})
		result := router.Dispatch(context.Background(), "POST", VoiceTranscriptionRoute, wav)
		if result.Status != 409 {
			t.Errorf("%s: status %d, want 409 (never 500)", tc.name, result.Status)
		}
		if body := voiceTranscriptionResultText(t, result); !strings.Contains(body, tc.code) {
			t.Errorf("%s: body = %s, want code %q", tc.name, body, tc.code)
		}
	}
}
