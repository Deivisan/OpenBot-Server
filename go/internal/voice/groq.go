package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// Groq batch transcription, mirroring #transcribeAtGroq +
// transcribeRecording in src/main/voice-transcription-service.ts and
// src/main/voice-server-service.ts (fork, pin e65d5921e7):
// POST https://api.groq.com/openai/v1/audio/transcriptions, multipart
// with file (audio/wav, filename audio.wav), model, response_format=json
// and language (only when not automatic). The Bun strips the 44-byte WAV
// header before upload and sends the raw PCM as audio/wav; it also runs
// a local silence check first (no VAD exists on the Go host, so
// everything is sent — silence comes back as empty text).

const (
	// groqAPIAddress is the Groq OpenAI-compatible base address.
	groqAPIAddress = "https://api.groq.com/openai/v1"
	// groqTranscribeTimeout is the base upload timeout (Bun:
	// TRANSCRIPTION_TIMEOUT_MS 180s).
	groqTranscribeTimeout = 180 * time.Second
	// groqTranscribeTimeoutPerAudioSecond is added per second of audio
	// (Bun: TRANSCRIPTION_TIMEOUT_PER_AUDIO_SECOND_MS 1500ms).
	groqTranscribeTimeoutPerAudioSecond = 1500 * time.Millisecond
	// wavHeaderBytes is the WAV header stripped before upload
	// (Bun: WAV_HEADER_BYTES 44).
	wavHeaderBytes = 44
	// wavBytesPerSecond is 16 kHz 16-bit mono PCM (Bun: BYTES_PER_SECOND
	// 32000).
	wavBytesPerSecond = 32000
	// groqMaxAudioBytes caps a single upload (Bun has no explicit cap
	// here; the route's audio limit is VOICE_AUDIO_LIMITS — the Go
	// client caps at 25 MB, the Groq file limit, to fail fast instead
	// of streaming a file the provider rejects).
	groqMaxAudioBytes = 25 * 1024 * 1024
)

// HTTPDoer is the HTTP client interface, so tests can mock the
// transport (httptest.Server) instead of hitting the network.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// GroqClient is a Groq batch transcription client. APIKey is the Groq
// API key; HTTP is the transport (nil means http.DefaultClient).
type GroqClient struct {
	APIKey string
	HTTP   HTTPDoer
}

// Transcribe sends WAV audio (16 kHz 16-bit mono, WAV container) to
// Groq and returns the transcript text. Language is a BCP-47 code, or
// "" / "auto" for automatic detection (the language field is then
// omitted, like the Bun client). The returned text is trimmed, like
// the Bun client (transcriptWithoutPromptEcho over body.text.trim()).
func (c *GroqClient) Transcribe(ctx context.Context, wav []byte, modelID, language string) (string, error) {
	apiModel, ok := groqAPIModel[modelID]
	if !ok {
		return "", ErrModelUnavailable(modelID)
	}
	if c.APIKey == "" {
		return "", ErrKeyRequired("groq")
	}
	pcm := stripWAVHeader(wav)
	if len(pcm) == 0 {
		return "", nil
	}
	if len(pcm) > groqMaxAudioBytes {
		return "", ErrProviderFailed("groq")
	}
	timeout := groqTranscribeTimeout + time.Duration(len(pcm)/wavBytesPerSecond)*groqTranscribeTimeoutPerAudioSecond
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="audio.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, err := w.CreatePart(h)
	if err != nil {
		return "", ErrTranscriptionFailed()
	}
	if _, err := fw.Write(pcm); err != nil {
		return "", ErrTranscriptionFailed()
	}
	if err := w.WriteField("model", apiModel); err != nil {
		return "", ErrTranscriptionFailed()
	}
	if err := w.WriteField("response_format", "json"); err != nil {
		return "", ErrTranscriptionFailed()
	}
	if language != "" && language != "auto" {
		if err := w.WriteField("language", language); err != nil {
			return "", ErrTranscriptionFailed()
		}
	}
	if err := w.Close(); err != nil {
		return "", ErrTranscriptionFailed()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, groqAPIAddress+"/audio/transcriptions", &body)
	if err != nil {
		return "", ErrTranscriptionFailed()
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", w.FormDataContentType())

	doer := c.HTTP
	if doer == nil {
		doer = http.DefaultClient
	}
	resp, err := doer.Do(req)
	if err != nil {
		return "", ErrProviderUnreachable("groq")
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", ErrTranscriptionFailed()
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", ErrKeyRejected("groq")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", ErrRateLimited("groq")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", ErrProviderFailed("groq")
	}
	var decoded struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBody, &decoded); err != nil {
		return "", ErrTranscriptionFailed()
	}
	return strings.TrimSpace(decoded.Text), nil
}

// stripWAVHeader removes the 44-byte WAV header when the input looks
// like a WAV file (RIFF magic), mirroring audio.slice(WAV_HEADER_BYTES).
// Short or non-WAV input is returned unchanged.
func stripWAVHeader(wav []byte) []byte {
	if len(wav) > wavHeaderBytes && bytes.HasPrefix(wav, []byte("RIFF")) {
		return wav[wavHeaderBytes:]
	}
	return wav
}
