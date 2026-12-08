package voice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- helpers ------------------------------------------------------------

func isVoiceErrCode(err error, code string) bool {
	var verr *Error
	return errors.As(err, &verr) && verr.Code == code
}

func speechServiceWith(t *testing.T, settings SpeechSettings, key string) *SpeechService {
	t.Helper()
	dir := t.TempDir()
	if err := SaveSpeechSettings(dir, settings); err != nil {
		t.Fatal(err)
	}
	if key != "" {
		if err := SaveKey(dir, ElevenLabsKeyFile, key); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewSpeechService(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// --- settings -----------------------------------------------------------

func TestSpeechSettingsDefaultsOnMissingFile(t *testing.T) {
	got := LoadSpeechSettings(t.TempDir())
	want := DefaultSpeechSettings()
	if got != want {
		t.Errorf("missing file: got %+v, want %+v", got, want)
	}
}

func TestSpeechSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := SpeechSettings{
		ReadReplies:     true,
		ModelID:         "elevenlabs-v3",
		Voice:           "M2",
		ElevenLabsVoice: "sarah",
		XAIVoice:        "rex",
		Speed:           1.5,
		CodexLive:       true,
		CodexLiveVoice:  "sol",
		TurnPauseMs:     3000,
	}
	if err := SaveSpeechSettings(dir, want); err != nil {
		t.Fatal(err)
	}
	if got := LoadSpeechSettings(dir); got != want {
		t.Errorf("round-trip: got %+v, want %+v", got, want)
	}
	raw, err := os.ReadFile(filepath.Join(dir, SpeechPreferenceFile))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["version"] != float64(1) {
		t.Errorf("version = %v, want 1", decoded["version"])
	}
	if decoded["modelId"] != "elevenlabs-v3" || decoded["voice"] != "M2" {
		t.Errorf("file fields = %v", decoded)
	}
}

func TestSpeechSettingsInvalidFieldsFallBack(t *testing.T) {
	dir := t.TempDir()
	// Invalid model, voices, speed and pause fall back to defaults;
	// a valid voice keeps the rest of the file.
	raw := `{"version":1,"readReplies":true,"modelId":"nope","voice":"F2","elevenLabsVoice":"nope","xaiVoice":"nope","speed":7,"codexLive":false,"codexLiveVoice":"nope","turnPauseMs":42}`
	if err := os.WriteFile(filepath.Join(dir, SpeechPreferenceFile), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	got := LoadSpeechSettings(dir)
	want := DefaultSpeechSettings()
	want.ReadReplies = true
	want.Voice = "F2"
	if got != want {
		t.Errorf("invalid fields: got %+v, want %+v", got, want)
	}
}

func TestSpeechSettingsInvalidVoiceRejectsFile(t *testing.T) {
	dir := t.TempDir()
	// The Bun loader requires isSpeechVoice(parsed.voice) before
	// accepting anything: an invalid voice rejects the whole file.
	raw := `{"version":1,"readReplies":true,"modelId":"elevenlabs-v3","voice":"X9","elevenLabsVoice":"sarah","xaiVoice":"eve","speed":1,"codexLive":false,"codexLiveVoice":null,"turnPauseMs":1500}`
	if err := os.WriteFile(filepath.Join(dir, SpeechPreferenceFile), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadSpeechSettings(dir); got != DefaultSpeechSettings() {
		t.Errorf("invalid voice: got %+v, want defaults", got)
	}
}

func TestSpeechSettingsCorruptFileIsDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, SpeechPreferenceFile), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadSpeechSettings(dir); got != DefaultSpeechSettings() {
		t.Errorf("corrupt file: got %+v, want defaults", got)
	}
}

func TestSpeechSettingsSaveNormalizes(t *testing.T) {
	dir := t.TempDir()
	bad := SpeechSettings{
		ModelID: "nope", Voice: "X9", ElevenLabsVoice: "nope",
		XAIVoice: "nope", Speed: 9, TurnPauseMs: 1,
	}
	if err := SaveSpeechSettings(dir, bad); err != nil {
		t.Fatal(err)
	}
	got := LoadSpeechSettings(dir)
	want := DefaultSpeechSettings()
	if got != want {
		t.Errorf("normalized save: got %+v, want %+v", got, want)
	}
}

// --- voice resolution ---------------------------------------------------

func TestElevenLabsVoiceForSpokenVoice(t *testing.T) {
	cases := map[string]string{
		"F1": "alice", "F2": "jessica", "F3": "sarah",
		"F4": "alice", "F5": "jessica",
		"M1": "chris", "M2": "eric", "M3": "george",
		"M4": "chris", "M5": "eric",
		"": "alice",
	}
	for voice, want := range cases {
		if got := ElevenLabsVoiceForSpokenVoice(voice); got != want {
			t.Errorf("voice %q: got %q, want %q", voice, got, want)
		}
	}
}

func TestSpeechModelIDs(t *testing.T) {
	if !IsSpeechModelID("supertonic-3") || !IsSpeechModelID("elevenlabs-v3") || !IsSpeechModelID("xai-tts") {
		t.Error("known speech models not recognized")
	}
	if IsSpeechModelID("groq-whisper-large-v3-turbo") || IsSpeechModelID("") {
		t.Error("transcription model / empty id accepted as speech model")
	}
	if CloudSpeechProvider("elevenlabs-v4") != "elevenlabs" || CloudSpeechProvider("xai-tts") != "xai" {
		t.Error("cloud provider lookup wrong")
	}
	if CloudSpeechProvider("supertonic-3") != "" {
		t.Error("local model reported a cloud provider")
	}
}

// --- status -------------------------------------------------------------

func TestSpeechServiceStatus(t *testing.T) {
	def := DefaultSpeechSettings()

	// Default local model, no runtime: error/runtime-unavailable.
	svc := speechServiceWith(t, def, "")
	if st := svc.Status(); st.Phase != PhaseError || st.ModelID != "supertonic-3" {
		t.Errorf("local status = %+v", st)
	}

	// Cloud model without key: missing + key-required message.
	cloud := def
	cloud.ModelID = "elevenlabs-flash-v2.5"
	svc = speechServiceWith(t, cloud, "")
	if st := svc.Status(); st.Phase != PhaseMissing || !strings.Contains(*st.Message, "key-required") {
		t.Errorf("cloud without key status = %+v", st)
	}

	// Cloud model with key: ready.
	svc = speechServiceWith(t, cloud, "el-k")
	if st := svc.Status(); st.Phase != PhaseReady || st.Progress == nil || *st.Progress != 100 {
		t.Errorf("cloud with key status = %+v", st)
	}

	// xAI: known model, unported provider: error/model-unavailable.
	xai := def
	xai.ModelID = "xai-tts"
	svc = speechServiceWith(t, xai, "el-k")
	if st := svc.Status(); st.Phase != PhaseError || !strings.Contains(*st.Message, "model-unavailable") {
		t.Errorf("xai status = %+v", st)
	}

	// Unknown model: error/model-unavailable. The preference store
	// normalizes an unknown model ID to the default (Bun parity), so
	// the gate is exercised on the in-memory settings, not via the store.
	unknown := def
	unknown.ModelID = "nope"
	svc = speechServiceWith(t, unknown, "")
	svc.settings.ModelID = "nope"
	if st := svc.Status(); st.Phase != PhaseError || !strings.Contains(*st.Message, "model-unavailable") {
		t.Errorf("unknown status = %+v", st)
	}
}

// --- speak --------------------------------------------------------------

// elevenMock is a fake ElevenLabs TTS endpoint answering raw PCM.
func elevenMock(t *testing.T, pcm []byte) (HTTPDoer, *string, *map[string]any) {
	t.Helper()
	var lastURL string
	var lastReq map[string]any
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		lastURL = req.URL.String()
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &lastReq)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
			Body:       io.NopCloser(strings.NewReader(string(pcm))),
		}, nil
	})
	return doer, &lastURL, &lastReq
}

func TestSpeakLocalRuntimeUnavailable(t *testing.T) {
	svc := speechServiceWith(t, DefaultSpeechSettings(), "")
	_, err := svc.Speak(context.Background(), SpeechInput{Text: "hello", Language: SpeechLanguage("en")})
	if !isVoiceErrCode(err, "runtime-unavailable") {
		t.Errorf("local speak err = %v, want runtime-unavailable", err)
	}
}

func TestSpeakLocalNullLanguageFailsFirst(t *testing.T) {
	svc := speechServiceWith(t, DefaultSpeechSettings(), "")
	// Null language with the local model fails as speech-failed
	// before the model is touched (Bun speak()).
	_, err := svc.Speak(context.Background(), SpeechInput{Text: "hello"})
	if !isVoiceErrCode(err, "speech-failed") {
		t.Errorf("null-language speak err = %v, want speech-failed", err)
	}
}

func TestSpeakCloudWithoutKey(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-v3"
	svc := speechServiceWith(t, settings, "")
	_, err := svc.Speak(context.Background(), SpeechInput{Text: "hello", Language: SpeechLanguage("en")})
	if !isVoiceErrCode(err, "key-required") {
		t.Errorf("cloud without key err = %v, want key-required", err)
	}
}

func TestSpeakCloudSuccess(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-flash-v2.5"
	settings.Voice = "F2" // default voice when the request omits one
	pcm := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	doer, lastURL, lastReq := elevenMock(t, pcm)
	dir := t.TempDir()
	if err := SaveSpeechSettings(dir, settings); err != nil {
		t.Fatal(err)
	}
	if err := SaveKey(dir, ElevenLabsKeyFile, "el-k"); err != nil {
		t.Fatal(err)
	}
	svc, err := NewSpeechService(dir, doer)
	if err != nil {
		t.Fatal(err)
	}
	audio, err := svc.Speak(context.Background(), SpeechInput{Text: "olá", Language: SpeechLanguage("pt")})
	if err != nil {
		t.Fatal(err)
	}
	if string(audio.PCM) != string(pcm) || audio.SampleRate != 24000 {
		t.Errorf("audio = %+v", audio)
	}
	// F2 -> jessica (cgSgspJ2msm6clMCkdW9), flash model, pt language.
	if !strings.Contains(*lastURL, "cgSgspJ2msm6clMCkdW9") {
		t.Errorf("url = %s, want jessica voice id", *lastURL)
	}
	if (*lastReq)["model_id"] != "eleven_flash_v2_5" {
		t.Errorf("model_id = %v", (*lastReq)["model_id"])
	}
	if (*lastReq)["language_code"] != "pt" {
		t.Errorf("language_code = %v", (*lastReq)["language_code"])
	}
}

func TestSpeakCloudRequestVoiceWins(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-v3"
	settings.Voice = "F1" // configured alice
	pcm := []byte{0, 1}
	doer, lastURL, _ := elevenMock(t, pcm)
	dir := t.TempDir()
	if err := SaveSpeechSettings(dir, settings); err != nil {
		t.Fatal(err)
	}
	if err := SaveKey(dir, ElevenLabsKeyFile, "el-k"); err != nil {
		t.Fatal(err)
	}
	svc, err := NewSpeechService(dir, doer)
	if err != nil {
		t.Fatal(err)
	}
	// Request voice M3 -> george, overriding the configured F1.
	if _, err := svc.Speak(context.Background(), SpeechInput{Text: "hi", Language: SpeechLanguage("en"), Voice: "M3"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*lastURL, "JBFqnCBsd6RMkjVDRZzb") {
		t.Errorf("url = %s, want george voice id", *lastURL)
	}
}

func TestSpeakCloudProviderErrorMapping(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-v3"
	dir := t.TempDir()
	if err := SaveSpeechSettings(dir, settings); err != nil {
		t.Fatal(err)
	}
	if err := SaveKey(dir, ElevenLabsKeyFile, "el-k"); err != nil {
		t.Fatal(err)
	}
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"detail":"bad key"}`)),
		}, nil
	})
	svc, err := NewSpeechService(dir, doer)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Speak(context.Background(), SpeechInput{Text: "hi", Language: SpeechLanguage("en")})
	if !isVoiceErrCode(err, "key-rejected") {
		t.Errorf("401 speak err = %v, want key-rejected", err)
	}
}

func TestSpeakXaiModelUnavailable(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "xai-tts"
	svc := speechServiceWith(t, settings, "el-k")
	_, err := svc.Speak(context.Background(), SpeechInput{Text: "hi", Language: SpeechLanguage("en")})
	if !isVoiceErrCode(err, "model-unavailable") {
		t.Errorf("xai speak err = %v, want model-unavailable", err)
	}
}

func TestSpeakUnknownModelUnavailable(t *testing.T) {
	settings := DefaultSpeechSettings()
	settings.ModelID = "nope"
	svc := speechServiceWith(t, settings, "")
	// The store normalizes an unknown model ID to the default (Bun
	// parity); exercise the gate on the in-memory settings.
	svc.settings.ModelID = "nope"
	_, err := svc.Speak(context.Background(), SpeechInput{Text: "hi", Language: SpeechLanguage("en")})
	if !isVoiceErrCode(err, "model-unavailable") {
		t.Errorf("unknown model speak err = %v, want model-unavailable", err)
	}
}

func TestSpeakValidation(t *testing.T) {
	svc := speechServiceWith(t, DefaultSpeechSettings(), "")
	ctx := context.Background()
	cases := []struct {
		name  string
		input SpeechInput
	}{
		{"empty text", SpeechInput{Text: "", Language: SpeechLanguage("en")}},
		{"blank text", SpeechInput{Text: "   ", Language: SpeechLanguage("en")}},
		{"too long", SpeechInput{Text: strings.Repeat("a", 1001), Language: SpeechLanguage("en")}},
		{"bad voice", SpeechInput{Text: "hi", Language: SpeechLanguage("en"), Voice: "X9"}},
		{"bad language", SpeechInput{Text: "hi", Language: SpeechLanguage("xx")}},
	}
	for _, tc := range cases {
		if _, err := svc.Speak(ctx, tc.input); !isVoiceErrCode(err, "invalid-speech-input") {
			t.Errorf("%s: err = %v, want invalid-speech-input", tc.name, err)
		}
	}
	// Exactly 1000 UTF-16 units passes validation (then fails on the
	// local model, proving the length gate let it through).
	if _, err := svc.Speak(ctx, SpeechInput{Text: strings.Repeat("a", 1000), Language: SpeechLanguage("en")}); !isVoiceErrCode(err, "runtime-unavailable") {
		t.Errorf("1000 chars: err = %v, want runtime-unavailable", err)
	}
}

func TestSpeakSetSettingsRoundTrip(t *testing.T) {
	svc := speechServiceWith(t, DefaultSpeechSettings(), "")
	next := DefaultSpeechSettings()
	next.ModelID = "elevenlabs-v4"
	next.Voice = "M1"
	saved, err := svc.SetSettings(next)
	if err != nil {
		t.Fatal(err)
	}
	if saved != next {
		t.Errorf("saved = %+v, want %+v", saved, next)
	}
	if got := svc.Settings(); got != next {
		t.Errorf("settings = %+v, want %+v", got, next)
	}
	// A fresh service over the same userData loads the saved model.
	dir := t.TempDir()
	if err := SaveSpeechSettings(dir, next); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewSpeechService(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := fresh.Settings(); got != next {
		t.Errorf("fresh settings = %+v, want %+v", got, next)
	}
}
