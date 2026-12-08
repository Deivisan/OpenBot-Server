package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// fakeSpeaker is a SpeechSpeaker for route tests: it records the
// input and answers canned audio or a canned voice error.
type fakeSpeaker struct {
	lastIn voice.SpeechInput
	audio  voice.SpeechAudio
	err    error
}

func (f *fakeSpeaker) Speak(_ context.Context, in voice.SpeechInput) (voice.SpeechAudio, error) {
	f.lastIn = in
	return f.audio, f.err
}

func TestSpeechRouteUnattachedIsHonest400(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	result := dispatch(t, router, "POST", "/v1/voice/speak", `{"text":"hi","language":"en"}`)
	if result.Status != 400 {
		t.Fatalf("unattached speak: status %d, want 400", result.Status)
	}
	body, _ := json.Marshal(result.Body)
	if !strings.Contains(string(body), "unsupported") {
		t.Errorf("unattached speak body = %s, want unsupported", body)
	}
}

func TestSpeechRouteAnnouncesNothing(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithSpeech(&fakeSpeaker{audio: voice.SpeechAudio{PCM: []byte{0, 1}, SampleRate: 24000}})
	for _, cap := range router.Capabilities() {
		if strings.Contains(cap, "speech") || strings.Contains(cap, "voice") {
			t.Errorf("capabilities announce %q, want no speech capability", cap)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v", err)
	}
}

func TestSpeechRouteSuccess(t *testing.T) {
	pcm := []byte{0, 1, 2, 3, 4, 5}
	speaker := &fakeSpeaker{audio: voice.SpeechAudio{PCM: pcm, SampleRate: 24000}}
	router := NewRouter(newFakeStore(), "test")
	router.WithSpeech(speaker)

	result := dispatch(t, router, "POST", "/v1/voice/speak", `{"text":"olá","language":"pt","voice":"F3"}`)
	if result.Status != 200 {
		t.Fatalf("speak: status %d body %v, want 200", result.Status, result.Body)
	}
	body, _ := json.Marshal(result.Body)
	var decoded struct {
		PCM        string `json:"pcm"`
		SampleRate int    `json:"sampleRate"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(decoded.PCM)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(pcm) || decoded.SampleRate != 24000 {
		t.Errorf("answer = %+v, want pcm %v sampleRate 24000", decoded, pcm)
	}
	if speaker.lastIn.Text != "olá" || speaker.lastIn.Voice != "F3" {
		t.Errorf("speaker input = %+v", speaker.lastIn)
	}
	if speaker.lastIn.Language == nil || *speaker.lastIn.Language != "pt" {
		t.Errorf("speaker language = %v, want pt", speaker.lastIn.Language)
	}
}

func TestSpeechRouteNullLanguageIsNil(t *testing.T) {
	speaker := &fakeSpeaker{audio: voice.SpeechAudio{PCM: []byte{0, 1}, SampleRate: 24000}}
	router := NewRouter(newFakeStore(), "test")
	router.WithSpeech(speaker)

	// Absent language and explicit null both decode to nil (no
	// language), matching the contract's `language: T | null`.
	for _, body := range []string{`{"text":"hi"}`, `{"text":"hi","language":null}`} {
		result := dispatch(t, router, "POST", "/v1/voice/speak", body)
		if result.Status != 200 {
			t.Fatalf("body %s: status %d, want 200", body, result.Status)
		}
		if speaker.lastIn.Language != nil {
			t.Errorf("body %s: language = %v, want nil", body, *speaker.lastIn.Language)
		}
	}
}

func TestSpeechRouteMapsVoiceErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"key-required", voice.ErrKeyRequired("elevenlabs"), 409, "key-required"},
		{"runtime-unavailable", voice.ErrRuntimeUnavailable(), 409, "runtime-unavailable"},
		{"model-unavailable", voice.ErrModelUnavailable("xai-tts"), 409, "model-unavailable"},
		{"invalid input", voice.ErrInvalidSpeechInput("text must not be empty"), 400, "invalid-speech-input"},
		{"provider failed", voice.ErrProviderFailed("elevenlabs"), 502, "provider-failed"},
	}
	for _, tc := range cases {
		speaker := &fakeSpeaker{err: tc.err}
		router := NewRouter(newFakeStore(), "test")
		router.WithSpeech(speaker)
		result := dispatch(t, router, "POST", "/v1/voice/speak", `{"text":"hi","language":"en"}`)
		if result.Status != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, result.Status, tc.status)
		}
		body, _ := json.Marshal(result.Body)
		if !strings.Contains(string(body), tc.code) {
			t.Errorf("%s: body = %s, want code %q", tc.name, body, tc.code)
		}
	}
}

func TestSpeechRouteBadBodies(t *testing.T) {
	speaker := &fakeSpeaker{audio: voice.SpeechAudio{PCM: []byte{0, 1}, SampleRate: 24000}}
	router := NewRouter(newFakeStore(), "test")
	router.WithSpeech(speaker)
	bodies := []string{
		``,
		`not json`,
		`{"language":"en"}`,
		`{"text":42}`,
		`{"text":"hi","language":42}`,
		`{"text":"hi","voice":42}`,
		`{"text":"hi","bogus":true}`,
	}
	for _, body := range bodies {
		result := dispatch(t, router, "POST", "/v1/voice/speak", body)
		if result.Status != 400 {
			t.Errorf("body %q: status %d, want 400", body, result.Status)
		}
	}
}
