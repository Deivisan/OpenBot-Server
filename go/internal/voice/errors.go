package voice

import "fmt"

// Error is a voice failure: code + message + HTTP status. It renders as
// the `error` object of the Rust/Team API error frame
// (`{code, message, retryable, status}`, `retryable` when status >= 500),
// the same shape teamapi.Error uses. Codes are the named honest errors
// the Bun host answers with (sourceText keys in the fork, without the
// `error.voice.*` prefix): the route maps configuration refusals to an
// honest 409, never a bare 500.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Retryable reports whether the caller may retry (server-side failure).
func (e *Error) Retryable() bool { return e.Status >= 500 }

// Named honest errors. Statuses mirror the Bun route mapping:
// configuration refusals are 409; auth is 401; quota/rate-limit is 429;
// provider/stream failures are 502.

// ErrKeyRequired is a cloud model selected without its API key
// (error.voice.cloud.keyRequired).
func ErrKeyRequired(provider string) *Error {
	return &Error{Code: "key-required", Message: fmt.Sprintf("no API key configured for %s", provider), Status: 409}
}

// ErrRuntimeUnavailable is a local model selected without the
// sherpa-onnx runtime (error.voice.runtimeUnavailable). The Go host
// ships no addon, so this is the honest answer for every local model.
func ErrRuntimeUnavailable() *Error {
	return &Error{Code: "runtime-unavailable", Message: "no local voice runtime on this host", Status: 409}
}

// ErrModelUnavailable is a selected model that cannot be used
// (error.voice.modelUnavailable).
func ErrModelUnavailable(modelID string) *Error {
	return &Error{Code: "model-unavailable", Message: fmt.Sprintf("voice model %q is not available", modelID), Status: 409}
}

// ErrNotSetUp is no voice model configured at all
// (error.voice.host.notSetUp).
func ErrNotSetUp() *Error {
	return &Error{Code: "not-set-up", Message: "no voice model configured", Status: 409}
}

// ErrPreparing would be a local model downloading in the background
// (error.voice.host.preparing). The Go host has no model downloader, so
// it is never produced; it exists so a future downloader can reuse it.
func ErrPreparing(modelID string) *Error {
	return &Error{Code: "preparing", Message: fmt.Sprintf("voice model %q is downloading", modelID), Status: 409}
}

// ErrKeyRejected is a cloud provider refusing the API key
// (error.voice.cloud.keyRejected).
func ErrKeyRejected(provider string) *Error {
	return &Error{Code: "key-rejected", Message: fmt.Sprintf("%s rejected the API key", provider), Status: 401}
}

// ErrQuotaExceeded is a cloud provider out of quota
// (error.voice.cloud.quotaExceeded).
func ErrQuotaExceeded(provider string) *Error {
	return &Error{Code: "quota-exceeded", Message: fmt.Sprintf("%s quota exceeded", provider), Status: 429}
}

// ErrRateLimited is a cloud provider rate limit
// (error.voice.cloud.rateLimited).
func ErrRateLimited(provider string) *Error {
	return &Error{Code: "rate-limited", Message: fmt.Sprintf("%s rate limited the request", provider), Status: 429}
}

// ErrTermsRequired is a cloud provider requiring accepted terms
// (error.voice.cloud.termsRequired).
func ErrTermsRequired(provider string) *Error {
	return &Error{Code: "terms-required", Message: fmt.Sprintf("%s requires accepted terms", provider), Status: 409}
}

// ErrProviderFailed is a cloud provider failing the request without a
// more specific category (error.voice.speech.providerFailed /
// error.voice.transcriptionFailed).
func ErrProviderFailed(provider string) *Error {
	return &Error{Code: "provider-failed", Message: fmt.Sprintf("%s failed the request", provider), Status: 502}
}

// ErrProviderUnreachable is a cloud provider that could not be reached
// (error.voice.speech.providerUnreachable).
func ErrProviderUnreachable(provider string) *Error {
	return &Error{Code: "provider-unreachable", Message: fmt.Sprintf("%s is unreachable", provider), Status: 502}
}

// ErrTranscriptionFailed is a transcription that failed without a more
// specific category (error.voice.transcriptionFailed).
func ErrTranscriptionFailed() *Error {
	return &Error{Code: "transcription-failed", Message: "voice transcription failed", Status: 502}
}

// ErrStreamEnded is a realtime stream that ended before finishing
// (error.voice.cloud.streamEnded).
func ErrStreamEnded() *Error {
	return &Error{Code: "stream-ended", Message: "voice stream ended", Status: 502}
}

// ErrInvalidVoice is an unknown TTS voice name.
func ErrInvalidVoice(voice string) *Error {
	return &Error{Code: "invalid-voice", Message: fmt.Sprintf("unknown voice %q", voice), Status: 400}
}

// ErrInvalidSpeechInput is a speak request that fails validation
// (empty or over-long text, unknown spoken voice, unknown language).
func ErrInvalidSpeechInput(message string) *Error {
	return &Error{Code: "invalid-speech-input", Message: message, Status: 400}
}

// ErrSpeechFailed is a local speech request that cannot run
// (error.voice.speech.failed): in the Go host this is the null
// language with the local model, which the Bun service refuses
// before touching the model.
func ErrSpeechFailed() *Error {
	return &Error{Code: "speech-failed", Message: "speech failed", Status: 502}
}
