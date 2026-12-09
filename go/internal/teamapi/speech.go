package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// Speech (TTS) route — POST /v1/voice/speak.
//
// This route is defined by the Go host API, not by a team-protocol
// contract: the pin has no speech/TTS contract or route (grep speech
// in packages/contracts/src/team-protocol/ is empty) and the app does
// not consume it yet. The Bun host deliberately does not instantiate
// VoiceSpeechService either (headless-voice-host.ts: the adapter is
// ready for the slice that adds a consumer). This lane is that slice
// on the Go side: the service and the route are complete and served,
// but NO capability is announced for them — there is no contract
// capability name to announce, and announcing one the app cannot
// decode would violate the golden rule (capability only with a real
// consumer). Until the contract gains a speech route, the route
// answers this documented honest shape:
//
//	Request:  {text: string, language?: string|null, voice?: string}
//	          text is the text to render (max 1000 UTF-16 units, the
//	          SPEECH_LIMITS.maximumTextLength of the contract);
//	          language is a BCP-47 code from SPEECH_LANGUAGES, or
//	          null/absent (null means "no language": the local model
//	          refuses it, the cloud path synthesizes without a
//	          language_code); voice is a spoken voice F1..F5/M1..M5,
//	          or absent for the configured default voice.
//	Answer:   {pcm: "<base64>", sampleRate: 24000} — raw 24 kHz PCM
//	          as base64, because the Team API frame is JSON and
//	          cannot carry bytes. The local model answers the named
//	          409 runtime-unavailable; a cloud model without its key
//	          answers the named 409 key-required; provider failures
//	          keep the voice error's own status (401/429/502).
//
// Wiring seam: Router.WithSpeech attaches the producer. Until it is
// called the route answers an honest 400 and nothing is announced
// (there is no capability to announce even after wiring).
//
// The proposed contract shape for the orchestrator lives in the lane
// report (PERGUNTA ao orquestrador): a `voice-speech-v1` capability
// owning this route, with the request/response above as its codec.

// SpeechSpeaker is the speech producer the route consumes:
// *voice.SpeechService satisfies it.
type SpeechSpeaker interface {
	Speak(ctx context.Context, in voice.SpeechInput) (voice.SpeechAudio, error)
}

// speakVoice serves POST /v1/voice/speak.
func speakVoice(s SpeechSpeaker) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, err := decodeSpeechInput(req.Body)
		if err != nil {
			return Result{}, err
		}
		audio, err := s.Speak(ctx, input)
		if err != nil {
			var verr *voice.Error
			if errors.As(err, &verr) {
				return Result{}, &Error{Code: verr.Code, Message: verr.Message, Status: verr.Status}
			}
			return Result{}, err
		}
		return Result{Status: 200, Body: map[string]any{
			"pcm":        base64.StdEncoding.EncodeToString(audio.PCM),
			"sampleRate": audio.SampleRate,
		}}, nil
	}
}

// decodeSpeechInput decodes {text, language?, voice?}: the body must
// be a JSON object carrying only those keys, text is a required
// string, language is absent/null (nil) or a string, voice is an
// optional string. Value validation (length, known voice/language)
// is the service's job, so its named errors surface unchanged.
func decodeSpeechInput(body json.RawMessage) (voice.SpeechInput, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return voice.SpeechInput{}, errInvalid("request body must be a JSON object")
	}
	for key := range raw {
		switch key {
		case "text", "language", "voice":
		default:
			return voice.SpeechInput{}, errInvalid("request body has unexpected key " + key)
		}
	}
	encoded, ok := raw["text"]
	if !ok {
		return voice.SpeechInput{}, errInvalid("request body must carry text")
	}
	var input voice.SpeechInput
	if err := json.Unmarshal(encoded, &input.Text); err != nil {
		return voice.SpeechInput{}, errInvalid("text must be a string")
	}
	if encoded, ok := raw["language"]; ok && string(encoded) != "null" {
		var language string
		if err := json.Unmarshal(encoded, &language); err != nil {
			return voice.SpeechInput{}, errInvalid("language must be a string or null")
		}
		input.Language = &language
	}
	if encoded, ok := raw["voice"]; ok {
		if err := json.Unmarshal(encoded, &input.Voice); err != nil {
			return voice.SpeechInput{}, errInvalid("voice must be a string")
		}
	}
	return input, nil
}

// WithSpeech attaches the speech producer to POST /v1/voice/speak.
// Call it once at startup, after NewRouter, with the live
// *voice.SpeechService. It announces nothing: there is no speech
// capability in the pinned contracts to announce. Until it is called
// the route answers an honest 400.
func (r *Router) WithSpeech(s SpeechSpeaker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		if r.routes[i].Pattern == "/v1/voice/speak" {
			r.routes[i].Handler = speakVoice(s)
		}
	}
}
