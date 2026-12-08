package voice

import (
	"context"
	"strings"
	"sync"
	"time"
)

// SpeechService is the Go port of VoiceSpeechService.speak in
// src/main/voice-speech-service.ts (fork, pin e65d5921e7): the speech
// (TTS) orchestrator the team-API route consumes. The selected model
// (from speech-preference.json) gates which engine answers, and every
// refusal is a named honest error (the route maps these to their
// status, never a bare 500):
//
//   - Cloud ElevenLabs model + key -> ElevenLabs TTS (24 kHz PCM).
//   - Cloud ElevenLabs model without key -> key-required.
//   - xai-tts -> model-unavailable: the xAI provider path is not
//     ported in Go (same gap as the TTS adapter in speech.go).
//   - Local model (supertonic-3) -> runtime-unavailable (no
//     sherpa-onnx addon on this host; the Bun "preparing"
//     background-download path does not exist in Go — there is no
//     model downloader, so a local model is refused directly).
//   - No model configured -> not-set-up.
//   - Unknown model ID -> model-unavailable.
//   - Language null with the local model -> speech-failed (the Bun
//     speak() fails the same way before touching the model).
//
// The local path is serialized behind one permit with the Bun
// 120s timeout (SPEECH_TIMEOUT_MS); the cloud path is not
// serialized, matching the Bun service (only the local request
// goes through #requests.withPermit).
type SpeechService struct {
	mu        sync.Mutex
	settings  SpeechSettings
	elevenKey string
	cloud     *SpeechClient
	local     LocalSpeech
	localMu   sync.Mutex
	userData  string
}

// SpeechInput is one speak request, mirroring SpeechInput in
// packages/contracts/src/ipc-voice.ts: text, a language that may be
// null (nil), and an optional spoken voice (F1..M5; "" means the
// configured default voice).
type SpeechInput struct {
	Text     string
	Language *string
	Voice    string
}

// SpeechLanguage returns a *string for a language code, for building
// SpeechInput values in tests and callers.
func SpeechLanguage(lang string) *string { return &lang }

// NewSpeechService builds a SpeechService, loading the speech
// preferences from <userData>/speech-preference.json (defaults when
// the file is missing) and the ElevenLabs key from the userData key
// store (missing keys are "", not an error — Speak refuses with
// key-required at use time). HTTP is the transport for the cloud
// client (nil means http.DefaultClient).
func NewSpeechService(userData string, httpClient HTTPDoer) (*SpeechService, error) {
	elevenKey, err := LoadKey(userData, ElevenLabsKeyFile)
	if err != nil {
		return nil, err
	}
	return &SpeechService{
		settings:  LoadSpeechSettings(userData),
		elevenKey: elevenKey,
		cloud:     &SpeechClient{APIKey: elevenKey, HTTP: httpClient},
		userData:  userData,
	}, nil
}

// Settings returns a copy of the current speech preferences.
func (s *SpeechService) Settings() SpeechSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// SetSettings persists new speech preferences (invalid fields fall
// back to their defaults, like the Bun preference store) and returns
// the saved settings.
func (s *SpeechService) SetSettings(settings SpeechSettings) (SpeechSettings, error) {
	if err := SaveSpeechSettings(s.userData, settings); err != nil {
		return SpeechSettings{}, err
	}
	s.mu.Lock()
	s.settings = LoadSpeechSettings(s.userData)
	saved := s.settings
	s.mu.Unlock()
	return saved, nil
}

// Status reports the selected speech model status, mirroring
// getModelStatus + #cloudStatus + #runtimeMissing: a cloud model is
// ready when its key is present and missing (with the key-required
// message) without it; the local model is an error (no runtime); no
// model is missing.
func (s *SpeechService) Status() ModelStatus {
	settings := s.Settings()
	switch {
	case settings.ModelID == "":
		return ModelStatus{ModelID: "", Phase: PhaseMissing}
	case IsCloudSpeechModelID(settings.ModelID):
		if settings.ModelID == "xai-tts" {
			return ModelStatus{
				ModelID: settings.ModelID,
				Phase:   PhaseError,
				Message: statusMessage("model-unavailable: xai-tts provider is not ported on this host"),
			}
		}
		if s.elevenKey == "" {
			return ModelStatus{
				ModelID: settings.ModelID,
				Phase:   PhaseMissing,
				Message: statusMessage("key-required: no API key configured for elevenlabs"),
			}
		}
		return ModelStatus{ModelID: settings.ModelID, Phase: PhaseReady, Progress: readyProgress()}
	case settings.ModelID == SpeechModelLocal:
		return ModelStatus{
			ModelID: settings.ModelID,
			Phase:   PhaseError,
			Message: statusMessage("runtime-unavailable: no local voice runtime on this host"),
		}
	default:
		return ModelStatus{
			ModelID: settings.ModelID,
			Phase:   PhaseError,
			Message: statusMessage("model-unavailable: unknown voice model"),
		}
	}
}

// Speak renders text to PCM with the configured model, mirroring
// VoiceSpeechService.speak. Text is validated first (empty or over
// SPEECH_LIMITS.maximumTextLength UTF-16 units, unknown spoken
// voice, unknown language); then the model gate above decides.
func (s *SpeechService) Speak(ctx context.Context, in SpeechInput) (SpeechAudio, error) {
	if strings.TrimSpace(in.Text) == "" {
		return SpeechAudio{}, ErrInvalidSpeechInput("text must not be empty")
	}
	if utf16Len(in.Text) > MaxSpeechTextLength {
		return SpeechAudio{}, ErrInvalidSpeechInput("text exceeds the 1000 character limit")
	}
	if in.Voice != "" && !IsSpeechVoice(in.Voice) {
		return SpeechAudio{}, ErrInvalidSpeechInput("unknown voice")
	}
	if in.Language != nil && *in.Language != "" && !IsSpeechLanguage(*in.Language) {
		return SpeechAudio{}, ErrInvalidSpeechInput("unknown language")
	}
	settings := s.Settings()
	if IsCloudSpeechModelID(settings.ModelID) {
		return s.speakCloud(ctx, settings, in)
	}
	if settings.ModelID == "" {
		return SpeechAudio{}, ErrNotSetUp()
	}
	if settings.ModelID != SpeechModelLocal {
		return SpeechAudio{}, ErrModelUnavailable(settings.ModelID)
	}
	// Local model: null language fails before the model is touched
	// (Bun speak()), then the model is never ready on this host.
	if in.Language == nil {
		return SpeechAudio{}, ErrSpeechFailed()
	}
	return s.speakLocal(ctx, in)
}

// speakCloud renders text through the cloud provider of the
// configured model.
func (s *SpeechService) speakCloud(ctx context.Context, settings SpeechSettings, in SpeechInput) (SpeechAudio, error) {
	switch CloudSpeechProvider(settings.ModelID) {
	case "elevenlabs":
		if s.elevenKey == "" {
			return SpeechAudio{}, ErrKeyRequired("elevenlabs")
		}
		voice := in.Voice
		if voice == "" {
			voice = settings.Voice
		}
		language := ""
		if in.Language != nil {
			language = *in.Language
		}
		return s.cloud.Synthesize(ctx, SpeechRequest{
			Text:     in.Text,
			Model:    settings.ModelID,
			Voice:    ElevenLabsVoiceForSpokenVoice(voice),
			Language: language,
		})
	case "xai":
		// The xAI provider path (api.x.ai/v1/tts) is not ported in
		// Go; refusing as model-unavailable is honest, not a
		// key/configuration error.
		return SpeechAudio{}, ErrModelUnavailable(settings.ModelID)
	default:
		return SpeechAudio{}, ErrModelUnavailable(settings.ModelID)
	}
}

// speakLocal renders text through the local adapter, serialized
// behind one permit with the Bun 120s timeout (SPEECH_TIMEOUT_MS).
// The Go host ships no local runtime, so LocalSpeech always answers
// runtime-unavailable; the permit and timeout exist so a future
// local runtime can plug in behind the same gate.
func (s *SpeechService) speakLocal(ctx context.Context, in SpeechInput) (SpeechAudio, error) {
	s.localMu.Lock()
	defer s.localMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	language := ""
	if in.Language != nil {
		language = *in.Language
	}
	return s.local.Synthesize(ctx, SpeechRequest{
		Text:     in.Text,
		Model:    SpeechModelLocal,
		Language: language,
	})
}
