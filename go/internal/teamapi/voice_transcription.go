package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// Voice transcription route — POST /v1/voice/transcribe
// (voice-transcription-v1, packages/contracts/src/team-protocol/
// voice-transcription-v1.ts at the pin; Bun route
// src/main/team-api/route-voice-transcription.ts).
//
// Bun semantics mirrored here:
//   - POST only (the router answers 405 for other methods, 400
//     unsupported while unserved); capability voice-transcription-v1.
//   - Binary body: a 16 kHz mono 16-bit PCM WAV (parseVoiceTranscription
//     in src/main/ipc/voice-inputs.ts), at most
//     VOICE_AUDIO_LIMITS.maximumWavBytes = 19_200_044 bytes
//     (packages/contracts/src/ipc-voice.ts). Over the limit answers
//     413 with the fixed too-long text; a missing/short/malformed WAV
//     answers 400 with the fixed invalid-recording text
//     (error.voice.host.tooLong / error.voice.host.invalidRecording).
//   - Success answers 200 {"text": ...} (the contract codec
//     adminRoute(empty, fields({text}))).
//   - Service failures never answer a bare 500: the Bun route maps
//     fixed source texts to an honest 409, and every named error the
//     Go voice service produces (key-required, runtime-unavailable,
//     not-set-up, model-unavailable, provider-*) is such a fixed
//     text, so this handler maps any service error to 409 with the
//     voice error's code/message — unknown errors collapse to the
//     fixed transcription-failed text at 409 too.
//   - Unsupported answers 400 with the fixed unsupported text
//     (error.team.voiceTranscriptionUnsupported) when the service is
//     not wired or when a bridged peer's claimed capabilities do not
//     include voice-transcription-v1 (Bun:
//     `!voice || !capabilities.has(VOICE_TRANSCRIPTION_CAPABILITY)`).
//     Peers arriving without a capability list (local socket / the
//     in-process Dispatch used by tests) skip the claim check, the
//     same way other Go routes read Request.Peer only when present.
//
// Go-frame adaptation: the Bun route reads a raw binary HTTP body
// (readBinary). The Go Router's Request.Body is a json.RawMessage,
// and raw non-JSON bodies already ride it in this host (the extras
// agent-import stage route takes raw zip bytes the same way), so the
// primary shape here is the raw WAV bytes of req.Body. Because the
// remote bridge's frame is JSON, a {"audio": "<base64>"} envelope is
// also accepted and decoded to the same WAV before validation; the
// size limit applies to the decoded audio either way. Over the real
// WebRTC transport the app sends the WAV as a staged file transfer
// (bodyTransferId, body null) — resolving that transfer into the
// Body is bridge wiring owned by the coordinator (see the lane
// report); until it lands, bridged dictation answers the honest 400
// invalid-recording instead of a fake success.
//
// Announcement policy (the repo invariant: announce only with route
// + producer + test): WithVoiceTranscription appends the route and
// flips voice-transcription-v1 to announced only when a non-nil
// transcriber is attached; with no service the route stays declared
// unserved (honest 400) and the capability unannounced — the shape a
// service-less host (no Groq key, local sherpa runtime absent)
// still answers per-request through the service's named 409 errors,
// exactly like the Bun headless host (voice-check.ts).
//
// Producer: *voice.Service (internal/voice) — Groq batch when a Groq
// model + key are configured, runtime-unavailable for a local model
// (no sherpa-onnx addon on this host), not-set-up with no model. The
// ElevenLabs Scribe realtime path is a separate stream surface and
// is not part of this batch route.
//
// Deferred, deliberately not faked here:
//   - agent-voices-v1 (/v1/agent-voices[/set]): the per-agent
//     live/spoken voice fields (agent.liveVoice / agent.spokenVoice
//     in agent_json, updated through the Bun agents.updateAgent)
//     have no producer in this host — the Store interface exposes no
//     agent-voice read/update, so the route would need new store
//     machinery. Deferred until that exists.
//   - host-voice-model-v1 (/v1/admin/host/voice-model[/change]): the
//     snapshot/change surface needs the transcription preference
//     store (voice-preference.json get/setSettings) plus per-model
//     status/download/cancel/remove, none of which the Go voice
//     Service carries today (it takes the selected model as config
//     and has no model downloader). Deferred until that machinery
//     lands; the speech-preference store is a different (TTS) file
//     and is not a substitute.

// VoiceTranscriptionCapability is the voice-transcription-v1
// capability name.
const VoiceTranscriptionCapability = "voice-transcription-v1"

// VoiceTranscriptionRoute is POST /v1/voice/transcribe.
const VoiceTranscriptionRoute = "/v1/voice/transcribe"

// voiceTranscriptionMaxWavBytes is VOICE_AUDIO_LIMITS.maximumWavBytes
// (packages/contracts/src/ipc-voice.ts): 600 s of 16 kHz 16-bit mono
// PCM plus the 44-byte WAV header.
const voiceTranscriptionMaxWavBytes = 19_200_044

// Fixed route texts (Bun source texts, error.team.* /
// error.voice.host.* in packages/i18n/src/messages/en).
const (
	voiceTranscriptionUnsupportedText = "This server does not support dictation. Update OpenBot on the computer that runs it."
	voiceTranscriptionTooLongText     = "The recording is too long. Speak for 2 minutes or less."
	voiceTranscriptionInvalidText     = "The recording is not valid. Record again."
	voiceTranscriptionFailedText      = "OpenBot could not transcribe this recording."
)

// VoiceTranscriber is the transcription producer the route consumes:
// *voice.Service satisfies it (Transcribe(ctx, wav) (string, error)).
type VoiceTranscriber interface {
	Transcribe(ctx context.Context, wav []byte) (string, error)
}

// WithVoiceTranscription attaches the transcription producer to
// POST /v1/voice/transcribe and announces voice-transcription-v1.
// Call it once at startup, after NewRouter, with the live
// *voice.Service. It is self-contained: it appends the route and the
// manifest entry when the core table does not already declare them,
// and flips the entry to announced when it does. With a nil
// transcriber it only ensures the route is declared unserved
// (honest 400, capability unannounced) and returns nil. It returns
// the capability names it announced, for the daemon to log.
func (r *Router) WithVoiceTranscription(t VoiceTranscriber) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	foundRoute := false
	for i := range r.routes {
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == VoiceTranscriptionRoute {
			foundRoute = true
			if t != nil {
				r.routes[i].Capability = VoiceTranscriptionCapability
				r.routes[i].Handler = transcribeVoice(t)
			}
		}
	}
	if !foundRoute {
		var handler Handler
		if t != nil {
			handler = transcribeVoice(t)
		}
		r.routes = append(r.routes, Route{
			Method:     "POST",
			Pattern:    VoiceTranscriptionRoute,
			Capability: VoiceTranscriptionCapability,
			Handler:    handler,
		})
	}
	foundDef := false
	for i := range r.defs {
		if r.defs[i].Name == VoiceTranscriptionCapability {
			foundDef = true
			if t != nil {
				r.defs[i].Announced = true
			}
		}
	}
	if !foundDef {
		r.defs = append(r.defs, CapabilityDef{
			Name: VoiceTranscriptionCapability,
			Routes: []RouteRef{
				{Method: "POST", Path: VoiceTranscriptionRoute},
			},
			Announced: t != nil,
		})
	}
	if t != nil {
		return []string{VoiceTranscriptionCapability}
	}
	return nil
}

// transcribeVoice serves POST /v1/voice/transcribe.
func transcribeVoice(t VoiceTranscriber) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if t == nil {
			return Result{}, errUnsupported(voiceTranscriptionUnsupportedText)
		}
		if req.Peer.Capabilities != nil && !voiceTranscriptionPeerCapable(req.Peer.Capabilities) {
			return Result{}, errUnsupported(voiceTranscriptionUnsupportedText)
		}
		audio, err := decodeVoiceAudio(req.Body)
		if err != nil {
			return Result{}, err
		}
		text, err := t.Transcribe(ctx, audio)
		if err != nil {
			var verr *voice.Error
			if errors.As(err, &verr) {
				return Result{}, &Error{Code: verr.Code, Message: verr.Message, Status: 409}
			}
			return Result{}, &Error{Code: "transcription-failed", Message: voiceTranscriptionFailedText, Status: 409}
		}
		return Result{Status: 200, Body: map[string]any{"text": text}}, nil
	}
}

// voiceTranscriptionPeerCapable reports whether the peer's claimed
// capabilities include voice-transcription-v1.
func voiceTranscriptionPeerCapable(capabilities []string) bool {
	for _, capability := range capabilities {
		if capability == VoiceTranscriptionCapability {
			return true
		}
	}
	return false
}

// decodeVoiceAudio extracts the WAV bytes from a transcription
// request body: the raw bytes, or the {"audio": "<base64>"} frame
// envelope. The size limit is enforced before the WAV shape check,
// mirroring readBinary running before parseVoiceTranscription in
// Bun: over-limit answers 413, anything malformed answers 400.
func decodeVoiceAudio(body json.RawMessage) ([]byte, error) {
	if len(body) == 0 {
		return nil, errInvalid(voiceTranscriptionInvalidText)
	}
	audio := []byte(body)
	trimmed := body
	for len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '\n' || trimmed[0] == '\r') {
		trimmed = trimmed[1:]
	}
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil || len(raw) != 1 {
			return nil, errInvalid(voiceTranscriptionInvalidText)
		}
		encoded, ok := raw["audio"]
		if !ok {
			return nil, errInvalid(voiceTranscriptionInvalidText)
		}
		var encodedText string
		if err := json.Unmarshal(encoded, &encodedText); err != nil {
			return nil, errInvalid(voiceTranscriptionInvalidText)
		}
		decoded, err := base64.StdEncoding.DecodeString(encodedText)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(encodedText)
		}
		if err != nil {
			return nil, errInvalid(voiceTranscriptionInvalidText)
		}
		audio = decoded
	}
	if len(audio) > voiceTranscriptionMaxWavBytes {
		return nil, &Error{Code: "request_too_large", Message: voiceTranscriptionTooLongText, Status: 413}
	}
	if !isValidVoiceWAV(audio) {
		return nil, errInvalid(voiceTranscriptionInvalidText)
	}
	return audio, nil
}

// isValidVoiceWAV reports whether audio is a canonical 44-byte-header
// 16 kHz mono 16-bit PCM WAV, mirroring parseVoiceTranscription:
// RIFF/WAVE/fmt , fmt size 16, PCM format 1, channels 1, sample rate
// 16000, bits per sample 16, data chunk whose declared size is
// exactly the bytes after the header.
func isValidVoiceWAV(audio []byte) bool {
	if len(audio) < 44 {
		return false
	}
	return string(audio[0:4]) == "RIFF" &&
		string(audio[8:12]) == "WAVE" &&
		string(audio[12:16]) == "fmt " &&
		binary.LittleEndian.Uint32(audio[16:20]) == 16 &&
		binary.LittleEndian.Uint16(audio[20:22]) == 1 &&
		binary.LittleEndian.Uint16(audio[22:24]) == 1 &&
		binary.LittleEndian.Uint32(audio[24:28]) == 16_000 &&
		binary.LittleEndian.Uint16(audio[34:36]) == 16 &&
		string(audio[36:40]) == "data" &&
		binary.LittleEndian.Uint32(audio[40:44]) == uint32(len(audio)-44)
}
