package voice

import "context"

// Service is the voice transcription orchestrator, mirroring
// voiceTranscriptionForTeamApi + VoiceTranscriptionService.transcribe
// in the fork (pin e65d5921e7): the selected model gates which engine
// answers, and every refusal is a named honest error (the route maps
// these to an honest 409, never a bare 500).
//
//   - Groq model + key -> Groq batch transcription.
//   - Groq model without key -> key-required.
//   - Local model -> runtime-unavailable (no sherpa-onnx addon here;
//     the Bun "preparing" background-download path does not exist in
//     Go — there is no model downloader).
//   - No model configured -> not-set-up.
//   - Unknown model ID -> model-unavailable.
//
// The realtime stream (ElevenLabs Scribe) is a separate path:
// StartStream needs the ElevenLabs key, else key-required. TTS is an
// adapter only (Synthesize) — no team-API route consumes it yet.
type Service struct {
	modelID    string
	language   string
	groqKey    string
	elevenKey  string
	groq       *GroqClient
	speech     *SpeechClient
	streamOpen StreamOpener
}

// ServiceConfig configures a Service. ModelID is the selected
// transcription model (a Groq or local model ID, or "" for none);
// Language is the transcription language ("" / "auto" for automatic).
// The model selection normally comes from voice-preference.json; the
// route that reads preferences is a later wiring step, so the Service
// takes the selection as config.
type ServiceConfig struct {
	UserData string
	ModelID  string
	Language string
}

// NewService builds a Service, loading the provider keys from the
// userData key stores (missing keys are "", not an error — the
// transcribe/speech paths refuse with key-required at use time).
// HTTP is the transport for the cloud clients (nil means
// http.DefaultClient).
func NewService(cfg ServiceConfig, httpClient HTTPDoer) (*Service, error) {
	groqKey, err := LoadKey(cfg.UserData, GroqKeyFile)
	if err != nil {
		return nil, err
	}
	elevenKey, err := LoadKey(cfg.UserData, ElevenLabsKeyFile)
	if err != nil {
		return nil, err
	}
	return &Service{
		modelID:    cfg.ModelID,
		language:   cfg.Language,
		groqKey:    groqKey,
		elevenKey:  elevenKey,
		groq:       &GroqClient{APIKey: groqKey, HTTP: httpClient},
		speech:     &SpeechClient{APIKey: elevenKey, HTTP: httpClient},
		streamOpen: OpenStreamSocket,
	}, nil
}

// Status reports the selected model status, mirroring getModelStatus:
// a Groq model is ready (cloud, no download); a local model is an
// error (no runtime); no model is missing.
func (s *Service) Status() ModelStatus {
	switch {
	case s.modelID == "":
		return ModelStatus{ModelID: "", Phase: PhaseMissing}
	case IsGroqModelID(s.modelID):
		return ModelStatus{ModelID: s.modelID, Phase: PhaseReady, Progress: readyProgress()}
	case IsLocalModelID(s.modelID):
		return ModelStatus{
			ModelID: s.modelID,
			Phase:   PhaseError,
			Message: statusMessage("runtime-unavailable: no local voice runtime on this host"),
		}
	default:
		return ModelStatus{
			ModelID: s.modelID,
			Phase:   PhaseError,
			Message: statusMessage("model-unavailable: unknown voice model"),
		}
	}
}

// Transcribe transcribes WAV audio (16 kHz 16-bit mono) with the
// selected model, following the Bun gate in
// voiceTranscriptionForTeamApi. The Bun also strips a 44-byte WAV
// header and runs a local silence check; the header strip lives in
// the Groq client, and the silence check has no equivalent here (no
// VAD) — silence is sent and comes back as empty text.
func (s *Service) Transcribe(ctx context.Context, wav []byte) (string, error) {
	switch {
	case s.modelID == "":
		return "", ErrNotSetUp()
	case IsGroqModelID(s.modelID):
		return s.groq.Transcribe(ctx, wav, s.modelID, s.language)
	case IsLocalModelID(s.modelID):
		return "", ErrRuntimeUnavailable()
	default:
		return "", ErrModelUnavailable(s.modelID)
	}
}

// StartStream opens an ElevenLabs Scribe realtime session for language
// ("" / "auto" for automatic detection). The caller awaits
// WaitReady, appends PCM with Append, and ends with Finish. onText is
// called with the current joined text on every partial/committed
// transcript.
func (s *Service) StartStream(ctx context.Context, language string, onText func(text string)) (*ScribeSession, error) {
	if s.elevenKey == "" {
		return nil, ErrKeyRequired("elevenlabs")
	}
	return OpenScribe(ctx, s.streamOpen, language, s.elevenKey, onText)
}

// Synthesize renders text to PCM via the cloud TTS adapter. The
// team-API route POST /v1/voice/speak consumes SpeechService.Speak,
// which gates on the configured model and falls through to this
// adapter for the cloud path; this method stays as the direct
// adapter entry point for callers that already resolved the model
// and voice.
func (s *Service) Synthesize(ctx context.Context, req SpeechRequest) (SpeechAudio, error) {
	if s.elevenKey == "" {
		return SpeechAudio{}, ErrKeyRequired("elevenlabs")
	}
	return s.speech.Synthesize(ctx, req)
}
