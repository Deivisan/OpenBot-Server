package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Cloud speech (TTS), porting speakInCloud in
// src/main/voice-cloud-speech.ts (fork, pin e65d5921e7). The ElevenLabs
// path is implemented; the fork also has an xAI provider path
// (api.x.ai/v1/tts), which this lane does not port (recorded in the
// lane report — the task names ElevenLabs only).
//
// ElevenLabs TTS: POST
// https://api.elevenlabs.io/v1/text-to-speech/{voiceId}?output_format=pcm_24000
// with {"text", "model_id", "language_code"?} and the xi-api-key
// header; the answer is raw 24 kHz PCM, or JSON {"audio": "<base64>"}
// when the content type is JSON. Body limit 16 MB; answers shorter
// than 2 bytes are a provider failure; odd trailing bytes are
// truncated (PCM is 2 bytes per sample).
//
// This is an adapter only: the pin has no speech/TTS team-API route
// (the Bun host deliberately does not instantiate VoiceSpeechService),
// so nothing calls Synthesize yet.

const (
	// speechTimeout is the TTS request timeout (Bun: SPEECH_TIMEOUT_MS
	// 60s).
	speechTimeout = 60 * time.Second
	// speechBodyLimit is the max accepted audio body (Bun:
	// SPEECH_BODY_LIMIT 16 MB).
	speechBodyLimit = 16 * 1024 * 1024
	// speechSampleRate is the PCM sample rate of the TTS answer
	// (Bun: SAMPLE_RATE 24000).
	speechSampleRate = 24000
)

// ElevenLabs TTS models (ELEVENLABS_MODELS in voice-cloud-speech.ts):
// the map value is the API model_id and whether the request may carry
// a language_code.
var elevenLabsSpeechModels = map[string]struct {
	apiModel     string
	languageCode bool
}{
	"elevenlabs-flash-v2.5":      {apiModel: "eleven_flash_v2_5", languageCode: true},
	"elevenlabs-multilingual-v2": {apiModel: "eleven_multilingual_v2", languageCode: false},
	"elevenlabs-v3":              {apiModel: "eleven_v3", languageCode: true},
	"elevenlabs-v4-turbo":        {apiModel: "eleven_v4_turbo", languageCode: true},
	"elevenlabs-v4":              {apiModel: "eleven_v4", languageCode: true},
}

// ElevenLabs TTS voices (ELEVENLABS_VOICE_IDS in
// voice-cloud-speech.ts): named voices mapped to their ElevenLabs IDs.
var elevenLabsVoices = map[string]string{
	"alice":   "Xb7hH8MSUJpSbSDYk0k2",
	"chris":   "iP95p4xoKVk53GoZ742B",
	"eric":    "cjVigY5qzO86Huf0OWal",
	"george":  "JBFqnCBsd6RMkjVDRZzb",
	"jessica": "cgSgspJ2msm6clMCkdW9",
	"sarah":   "EXAVITQu4vr4xnSDxMaL",
}

// elevenLabsUnlistedLanguages are languages the ElevenLabs TTS request
// must not carry a language_code for (ELEVENLABS_UNLISTED_LANGUAGES).
var elevenLabsUnlistedLanguages = map[string]bool{
	"et": true, "lt": true, "lv": true, "sl": true,
}

// SpeechRequest is one cloud TTS request. Model is a CloudSpeechModelId
// (e.g. "elevenlabs-flash-v2.5"); Voice is a named ElevenLabs voice
// (e.g. "sarah"); Language is a BCP-47 code or "" for none.
type SpeechRequest struct {
	Text     string
	Model    string
	Voice    string
	Language string
}

// SpeechAudio is the TTS answer: raw PCM at SampleRate.
type SpeechAudio struct {
	PCM        []byte
	SampleRate int
}

// SpeechClient is an ElevenLabs cloud TTS client. APIKey is the
// ElevenLabs API key; HTTP is the transport (nil means
// http.DefaultClient).
type SpeechClient struct {
	APIKey string
	HTTP   HTTPDoer
}

// Synthesize renders text to PCM. It mirrors speakInCloud's ElevenLabs
// branch, including the error mapping (key-rejected on 401/403,
// rate-limited on 429, quota-exceeded on a quota_exceeded detail,
// provider-failed otherwise).
func (c *SpeechClient) Synthesize(ctx context.Context, req SpeechRequest) (SpeechAudio, error) {
	if c.APIKey == "" {
		return SpeechAudio{}, ErrKeyRequired("elevenlabs")
	}
	model, ok := elevenLabsSpeechModels[req.Model]
	if !ok {
		return SpeechAudio{}, ErrModelUnavailable(req.Model)
	}
	voiceID, ok := elevenLabsVoices[req.Voice]
	if !ok {
		return SpeechAudio{}, ErrInvalidVoice(req.Voice)
	}
	body := map[string]any{
		"text":     req.Text,
		"model_id": model.apiModel,
	}
	if model.languageCode && req.Language != "" && !elevenLabsUnlistedLanguages[req.Language] {
		body["language_code"] = req.Language
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return SpeechAudio{}, ErrProviderFailed("elevenlabs")
	}
	endpoint := fmt.Sprintf("https://api.elevenlabs.io/v1/text-to-speech/%s?output_format=pcm_%d", voiceID, speechSampleRate)
	ctx, cancel := context.WithTimeout(ctx, speechTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return SpeechAudio{}, ErrProviderFailed("elevenlabs")
	}
	httpReq.Header.Set("xi-api-key", c.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "*/*")

	doer := c.HTTP
	if doer == nil {
		doer = http.DefaultClient
	}
	resp, err := doer.Do(httpReq)
	if err != nil {
		return SpeechAudio{}, ErrProviderUnreachable("elevenlabs")
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, speechBodyLimit+1))
	if err != nil {
		return SpeechAudio{}, ErrProviderFailed("elevenlabs")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SpeechAudio{}, speechErrorForStatus(resp.StatusCode, respBody)
	}
	var pcm []byte
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		var decoded struct {
			Audio string `json:"audio"`
		}
		if err := json.Unmarshal(respBody, &decoded); err != nil || decoded.Audio == "" {
			return SpeechAudio{}, ErrProviderFailed("elevenlabs")
		}
		pcm, err = decodeBase64(decoded.Audio)
		if err != nil {
			return SpeechAudio{}, ErrProviderFailed("elevenlabs")
		}
	} else {
		pcm = respBody
	}
	if len(pcm) < 2 {
		return SpeechAudio{}, ErrProviderFailed("elevenlabs")
	}
	// PCM is 2 bytes per sample; drop a trailing odd byte.
	pcm = pcm[:len(pcm)&^1]
	return SpeechAudio{PCM: pcm, SampleRate: speechSampleRate}, nil
}

// speechErrorForStatus maps a failed TTS HTTP answer to the named
// error, mirroring errorAnswer in voice-cloud-speech.ts: a
// quota_exceeded detail wins, then 401/403 (key-rejected), 429
// (rate-limited), then a provider reason, then provider-failed.
func speechErrorForStatus(status int, body []byte) *Error {
	detail := speechErrorDetail(body)
	if detail.status == "quota_exceeded" {
		return ErrQuotaExceeded("elevenlabs")
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return ErrKeyRejected("elevenlabs")
	}
	if status == http.StatusTooManyRequests {
		return ErrRateLimited("elevenlabs")
	}
	if detail.reason != "" {
		return &Error{Code: "provider-failed", Message: truncateReason(detail.reason), Status: 502}
	}
	return ErrProviderFailed("elevenlabs")
}

// speechErrorDetail extracts the {detail} of an ElevenLabs error body:
// either a plain string (the reason) or an object {status, message}.
func speechErrorDetail(body []byte) (out struct {
	status string
	reason string
}) {
	var decoded struct {
		Detail any `json:"detail"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return out
	}
	switch d := decoded.Detail.(type) {
	case string:
		out.reason = d
	case map[string]any:
		if s, ok := d["status"].(string); ok {
			out.status = s
		}
		if m, ok := d["message"].(string); ok {
			out.reason = m
		}
	}
	return out
}

// truncateReason caps a provider reason at 300 chars (Bun:
// REASON_MAX_LENGTH 300).
func truncateReason(reason string) string {
	if len(reason) > 300 {
		return reason[:300]
	}
	return reason
}

// decodeBase64 decodes standard base64.
func decodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// LocalSpeech is the local TTS adapter (the fork's VoiceSpeechService
// over the sherpa-onnx addon). The Go host ships no addon, so it
// always answers the named runtime-unavailable error — the same honest
// answer the Bun host gives without the addon. It exists so a future
// local runtime can implement the same interface.
type LocalSpeech struct{}

// Synthesize always refuses: no local speech runtime on this host.
func (LocalSpeech) Synthesize(ctx context.Context, req SpeechRequest) (SpeechAudio, error) {
	return SpeechAudio{}, ErrRuntimeUnavailable()
}

// SpeechSynthesizer is anything that can render text to PCM: the cloud
// client or the local adapter.
type SpeechSynthesizer interface {
	Synthesize(ctx context.Context, req SpeechRequest) (SpeechAudio, error)
}
